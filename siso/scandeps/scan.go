// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package scandeps

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kelindar/bitmap"

	sisopath "go.chromium.org/build/siso/path"
)

// scanner is a C++ dependency scanner per request.
type scanner struct {
	fsview *fsview

	// debug caches whether slog.LevelDebug is enabled, checked once per scan.
	debug bool

	// dir stack for #include "...", and the number of dirs pushed on it.
	dirstack    []stackDir
	maxDirstack int
	pushes      int

	// input stack
	inputs []string

	// macros for "xxx" or <xxx>.
	// macro may have various values
	// e.g.
	// #ifdef NDEBUG
	// # define MACRO X
	// #else
	// # define MACRO Y
	// #endif
	//  MACRO -> [X, Y]
	macros map[string][]string

	// what the scan knows about each include name. The scan uses the first
	// nstates entries of states, and keeps the rest cleared for reuse.
	nameStates map[string]*nameState
	states     []*nameState
	nstates    int

	// macro name -> value -> used?
	macroUsed map[string]map[string]bool

	// filename -> has #include MACRO
	macroInclude map[sisopath.Path]bool

	// hmap data: incpath -> filenames.
	hmaps map[string][]sisopath.Path

	// allocation
	names []string

	// stats
	nextInputsCount int // count of nextInputs call
	findCount       int // count of find call
	// duration buckets of groups of includesPerClockRead includes:
	// [<10ms][<100ms][<1s][<10s][<1m][>=1m]
	groupDurs  [6]int
	slowest    string // last include name of the slowest group
	slowestDur time.Duration
}

// includesPerClockRead is how many includes Scan handles between two
// reads of the clock.
const includesPerClockRead = 64

// recordGroup records that the last group of includes took dur. name
// names the last include in the group.
func (s *scanner) recordGroup(name string, dur time.Duration) {
	if dur >= s.slowestDur {
		s.slowest = name
		s.slowestDur = dur
	}
	switch {
	case dur < 10*time.Millisecond:
		s.groupDurs[0]++
	case dur < 100*time.Millisecond:
		s.groupDurs[1]++
	case dur < 1*time.Second:
		s.groupDurs[2]++
	case dur < 10*time.Second:
		s.groupDurs[3]++
	case dur < 1*time.Minute:
		s.groupDurs[4]++
	default:
		s.groupDurs[5]++
	}
}

func (s *scanner) stats() string {
	return fmt.Sprintf("ds:%d i:%d n:%d groups of %d includes:%d 10ms %d 100ms %d 1s %d 10s %d 1m %d slowest up to %s:%s",
		s.maxDirstack,
		s.nextInputsCount, s.findCount, includesPerClockRead,
		s.groupDurs[0], s.groupDurs[1], s.groupDurs[2], s.groupDurs[3], s.groupDurs[4], s.groupDurs[5],
		s.slowest, s.slowestDur)
}

// nameState is what a scan knows about an include name.
type nameState struct {
	// tried holds the dirs that the scan looked for the name in, by
	// their index in pt.
	tried bitmap.Bitmap

	// next is the position in the search paths where the next search
	// for the name starts.
	next int

	// macroDirs are the dirs to look for the name in again, because
	// the file found there includes a macro, which may have changed.
	macroDirs []dirRef

	// stackTried is a push number: the scan looked for the name in each
	// dir on the dir stack whose push number is at most stackTried.
	stackTried int
}

// state returns what the scan knows about the include name.
func (s *scanner) state(name string) *nameState {
	if ns, ok := s.nameStates[name]; ok {
		return ns
	}
	if s.nstates == len(s.states) {
		s.states = append(s.states, &nameState{})
	}
	ns := s.states[s.nstates]
	s.nstates++
	s.nameStates[name] = ns
	return ns
}

func (s *scanner) reset(ctx context.Context, fsys *filesystem, workspaceRoot string, inputDeps map[string][]string, precomputedTrees []sisopath.Path) {
	s.fsview.reset(ctx, fsys, workspaceRoot, inputDeps, precomputedTrees)
	s.debug = s.fsview.debug
	s.dirstack = s.dirstack[:0]
	s.maxDirstack = 0
	s.pushes = 0
	s.inputs = s.inputs[:0]
	clear(s.macros)
	for _, ns := range s.states[:s.nstates] {
		ns.tried.Clear()
		clear(ns.macroDirs)
		*ns = nameState{tried: ns.tried, macroDirs: ns.macroDirs[:0]}
	}
	s.nstates = 0
	clear(s.nameStates)
	clear(s.macroUsed)
	clear(s.macroInclude)
	clear(s.hmaps)
	s.names = s.names[:0]
	s.nextInputsCount = 0
	s.findCount = 0
	s.groupDurs = [6]int{}
	s.slowest = ""
	s.slowestDur = 0
}

var scannerPool = sync.Pool{
	New: func() any {
		return &scanner{
			fsview: &fsview{
				pt:      NewPathTable(),
				visited: make(map[sisopath.Path]bool),
				dirs:    make(map[sisopath.Path]bool),
				files:   make(map[sisopath.Path]*scanResult),
			},
			macros:       make(map[string][]string),
			nameStates:   make(map[string]*nameState),
			macroUsed:    make(map[string]map[string]bool),
			macroInclude: make(map[sisopath.Path]bool),
			hmaps:        make(map[string][]sisopath.Path),
		}
	},
}

// scanResult contains includes, defines directives required for scandeps
// for an include file.
type scanResult struct {
	mu sync.Mutex

	done     bool
	includes []string
	macros   []string // the includes that are macros
	defines  []macroDef

	// symlinkTargets are file paths used to access the file
	// resolving symlinks, so need these paths to get access
	// to the requesting include file.
	symlinkTargets []string

	err error
}

func (s *scanResult) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fmt.Sprintf("done=%t includes=%q defines=%q symlinkTargets=%q: %v", s.done, s.includes, s.defines, s.symlinkTargets, s.err)
}

func (fsys *filesystem) scanner(ctx context.Context, workspaceRoot string, inputDeps map[string][]string, precomputedTrees []sisopath.Path) *scanner {
	s := scannerPool.Get().(*scanner)
	s.reset(ctx, fsys, workspaceRoot, inputDeps, precomputedTrees)
	for _, dir := range precomputedTrees {
		s.fsview.addDir(ctx, dir, noSearchPath)
	}
	return s
}

func (s *scanner) Close() {
	s.fsview.missing = nil
	scannerPool.Put(s)
}

func (s *scanner) pushInputs(ins ...string) {
	for _, in := range slices.Backward(ins) {
		s.inputs = append(s.inputs, in)
	}
}

func (s *scanner) pushInputsWithDir(ctx context.Context, dir sisopath.Path, ins ...string) {
	s.pushDir(ctx, dir)
	s.inputs = append(s.inputs, "") // "" will trigger popDir
	s.pushInputs(ins...)
}

// pushMacroInputs pushes dir and the includes in macros, which are
// macros. It doesn't push the other includes of the file again.
func (s *scanner) pushMacroInputs(ctx context.Context, dir sisopath.Path, macros []string) {
	s.pushDir(ctx, dir)
	s.inputs = append(s.inputs, "") // pop dir
	s.pushInputs(macros...)
}

func (s *scanner) hasInputs() bool {
	return len(s.inputs) > 0
}

func (s *scanner) popInput() string {
	in := s.inputs[len(s.inputs)-1]
	s.inputs = s.inputs[:len(s.inputs)-1]
	return in
}

func (s *scanner) nextInputs(ctx context.Context) ([]string, error) {
	s.nextInputsCount++
	for s.hasInputs() {
		incname := s.popInput()
		if incname == "" {
			s.popDir(ctx)
			continue
		}
		s.names = s.names[:0]
		var err error
		s.names, err = cppExpandMacrosWithDebug(ctx, s.names, incname, s.macros, s.debug)
		return s.names, err
	}
	return nil, nil
}

func (s *scanner) addInputs(ins ...string) {
	s.inputs = slices.Concat(ins, s.inputs)
}

func (s *scanner) setMacros(macros map[string]string) {
	for k, v := range macros {
		s.macros[k] = append(s.macros[k], v)
	}
}

// macroDef is a macro that a file defines, with its values in order.
type macroDef struct {
	name   string
	values []string
}

// updateMacros adds the values of defs that the scan doesn't have yet to
// its macros.
func (s *scanner) updateMacros(defs []macroDef) {
	for _, d := range defs {
		values := s.macros[d.name]
		n := len(values)
		for _, v := range d.values {
			if !slices.Contains(values, v) {
				values = append(values, v)
			}
		}
		if len(values) > n {
			s.macros[d.name] = values
		}
	}
}

func (s *scanner) addInclude(ctx context.Context, fname sisopath.Path) {
	// -include or /FI is equivalent with `#include "filename"`
	s.pushInputs(`"` + string(fname) + `"`)
	if s.debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "add include", slog.String("path", string(fname)))
	}
}

func (s *scanner) addSource(ctx context.Context, fname sisopath.Path) {
	// add dir and include as if #include "basename".
	base := string(fname.Base())
	s.pushInputsWithDir(ctx, fname.Dir(), `"`+base+`"`)
	if s.debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "add source", slog.String("path", string(fname)))
	}
}

func (s *scanner) addDir(ctx context.Context, dir sisopath.Path) {
	s.fsview.addDir(ctx, dir, includeSearchPath)
}

func (s *scanner) addQuoteDir(ctx context.Context, dir sisopath.Path) {
	s.fsview.addDir(ctx, dir, quoteSearchPath)
}

func (s *scanner) addFrameworkDir(ctx context.Context, dir sisopath.Path) {
	s.fsview.addDir(ctx, dir, frameworkSearchPath)
}

// stackDir is a dir on the dir stack, with its push number.
type stackDir struct {
	dirRef
	push int
}

func (s *scanner) pushDir(ctx context.Context, dir sisopath.Path) {
	d := dirRef{path: dir, idx: s.fsview.pt.Index(string(dir))}
	s.pushes++
	s.dirstack = append(s.dirstack, stackDir{dirRef: d, push: s.pushes})
	if len(s.dirstack) > s.maxDirstack {
		s.maxDirstack = len(s.dirstack)
	}
	s.fsview.visitDir(ctx, d)
	if s.debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "push dir", slog.String("dir", string(dir)))
	}
}

func (s *scanner) popDir(ctx context.Context) {
	if len(s.dirstack) == 0 {
		return
	}
	dir := s.dirstack[len(s.dirstack)-1].path
	s.dirstack = s.dirstack[:len(s.dirstack)-1]
	if s.debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "pop dir", slog.String("dir", string(dir)))
	}
}

func (s *scanner) addHmap(ctx context.Context, hmap sisopath.Path) bool {
	m, ok := s.fsview.getHmap(ctx, hmap)
	if !ok {
		return false
	}
	for k, v := range m {
		// hmap values are untrusted external data and may carry
		// OS-native separators; normalize, don't cast.
		s.hmaps[k] = append(s.hmaps[k], sisopath.New(v))
	}
	return true
}

func (s *scanner) find(ctx context.Context, name string) (sisopath.Path, error) {
	s.findCount++
	if name == "" {
		return "", io.EOF
	}
	form := name[0] // '"' or '<'
	name = name[1 : len(name)-1]
	if filepath.IsAbs(name) {
		rel, err := filepath.Rel(s.fsview.workspaceRoot, name)
		if err != nil || !filepath.IsLocal(rel) {
			return "", fmt.Errorf("unacceptable abs include path %q: %w", name, err)
		}
		rel = filepath.ToSlash(rel)
		dot := dirRef{path: ".", idx: s.fsview.pt.Index(".")}
		if s.fsview.dirCache(dot.idx) == nil {
			s.fsview.addDir(ctx, ".", includeSearchPath)
		}
		incpath, sr, err := s.fsview.get(ctx, dot, rel)
		if err != nil {
			return "", err
		}
		dir := incpath.Dir()
		s.updateMacros(sr.defines)
		s.pushInputsWithDir(ctx, dir, sr.includes...)
		return incpath, nil
	}
	name = filepath.ToSlash(name)
	ns := s.state(name)

	// Dirs in search order: for "...", the includers' dirs and the
	// -iquote dirs, then the dirs to retry for macros, then the -I dirs
	// after where name was found last (tail).
	ndirs := len(ns.macroDirs)
	if form == '"' {
		ndirs += len(s.dirstack) + len(s.fsview.quotePaths)
	}
	tail := s.fsview.searchPaths[ns.next:]
	if ndirs+len(tail) > 0 {
		if s.debug {
			var stack, quote []dirRef
			if form == '"' {
				for _, d := range slices.Backward(s.dirstack) {
					stack = append(stack, d.dirRef)
				}
				quote = s.fsview.quotePaths
			}
			slog.LogAttrs(ctx, slog.LevelDebug, "find include",
				slog.String("name", name),
				slog.Int("dirs", ndirs+len(tail)))
			slog.LogAttrs(ctx, slog.LevelDebug, "find search dirs",
				slog.Any("stack", dirPaths(stack)),
				slog.Any("quote", dirPaths(quote)),
				slog.Any("macro", dirPaths(ns.macroDirs)),
				slog.Any("search", dirPaths(tail)))
		}
		// TODO: lookup hmap appropriately.
		if form == '"' {
			// `#include "xx"` in incpath may include "xx"
			// from the dir of incpath.
			if incpath, sr, ok := s.findInStack(ctx, ns, name); ok {
				s.pushInputsWithDir(ctx, incpath.Dir(), sr.includes...)
				return incpath, nil
			}
			for _, d := range s.fsview.quotePaths {
				if incpath, sr, ok := s.findIn(ctx, ns, d, name); ok {
					s.pushInputsWithDir(ctx, incpath.Dir(), sr.includes...)
					return incpath, nil
				}
			}
		}
		for _, d := range ns.macroDirs {
			if incpath, sr, ok := s.findIn(ctx, ns, d, name); ok {
				s.pushMacroInputs(ctx, incpath.Dir(), sr.macros)
				return incpath, nil
			}
		}
		if len(tail) > 0 {
			start := ns.next
			if top := topElem(name); s.fsview.list != nil && top != ".." {
				// Only the dynamic dirs and the static dirs that have top
				// can have name.
				hits, dyn := s.fsview.list.hitsOf(top), s.fsview.list.dynamic
				for len(hits) > 0 || len(dyn) > 0 {
					var p int
					if len(dyn) == 0 || (len(hits) > 0 && hits[0] < dyn[0]) {
						p, hits = hits[0], hits[1:]
					} else {
						p, dyn = dyn[0], dyn[1:]
					}
					if p < start {
						continue
					}
					if incpath, ok := s.findInSearchPath(ctx, ns, name, p); ok {
						return incpath, nil
					}
				}
			} else {
				for p := start; p < len(s.fsview.searchPaths); p++ {
					if incpath, ok := s.findInSearchPath(ctx, ns, name, p); ok {
						return incpath, nil
					}
				}
			}
			ns.next = len(s.fsview.searchPaths)
		}
	}
	if len(s.fsview.frameworkPaths) > 0 {
		fwdir, base, found := strings.Cut(name, "/")
		if found {
			// framework import "Foo/Bar.h" -> "Foo.framework/Headers/Bar.h"
			fwname := path.Join(fwdir+".framework", "Headers", base)
			if s.debug {
				slog.LogAttrs(ctx, slog.LevelDebug, "check framework",
					slog.String("name", name),
					slog.String("fwname", fwname),
					slog.Any("framework_paths", dirPaths(s.fsview.frameworkPaths)))
			}
			for _, d := range s.fsview.frameworkPaths {
				incpath, sr, ok := s.findIn(ctx, ns, d, fwname)
				if !ok {
					continue
				}
				// `#include "xx"` in incpath may include "xx"
				// from the dir of incpath.
				s.pushInputsWithDir(ctx, incpath.Dir(), sr.includes...)
				return incpath, nil
			}
		}
	}
	if s.debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "find not found",
			slog.String("name", name),
			slog.Any("err", fs.ErrNotExist))
	}
	return "", fs.ErrNotExist
}

// findInStack looks for name in the dirs on the dir stack, from the top
// down to the dirs where the scan looked for the name of ns already.
func (s *scanner) findInStack(ctx context.Context, ns *nameState, name string) (sisopath.Path, *scanResult, bool) {
	for i := len(s.dirstack) - 1; i >= 0 && s.dirstack[i].push > ns.stackTried; i-- {
		d := s.dirstack[i].dirRef
		if ns.tried.Contains(d.idx) {
			// findIn would return at once, but the call costs more.
			continue
		}
		if incpath, sr, ok := s.findIn(ctx, ns, d, name); ok {
			return incpath, sr, true
		}
	}
	if len(s.dirstack) > 0 {
		ns.stackTried = max(ns.stackTried, s.dirstack[len(s.dirstack)-1].push)
	}
	return "", nil, false
}

// findInSearchPath looks for name in the -I dir at position p of the
// search paths, and advances ns.next past p (or to p if d was removed
// from ns.tried for macro re-scanning) when it finds name there.
func (s *scanner) findInSearchPath(ctx context.Context, ns *nameState, name string, p int) (sisopath.Path, bool) {
	d := s.fsview.searchPaths[p]
	incpath, sr, ok := s.findIn(ctx, ns, d, name)
	if !ok {
		return "", false
	}
	s.pushInputsWithDir(ctx, incpath.Dir(), sr.includes...)
	if ns.tried.Contains(d.idx) {
		ns.next = p + 1
	} else {
		ns.next = p
	}
	return incpath, true
}

// findIn looks for fname in dir d, unless the scan looked for the name of
// ns in d already. When it finds the file, it records the file's macros.
func (s *scanner) findIn(ctx context.Context, ns *nameState, d dirRef, fname string) (sisopath.Path, *scanResult, bool) {
	if ns.tried.Contains(d.idx) {
		return "", nil, false
	}
	ns.tried.Set(d.idx)
	if s.debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "find check",
			slog.String("dir", string(d.path)),
			slog.String("name", fname))
	}
	incpath, sr, err := s.fsview.get(ctx, d, fname)
	if s.debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "fsview get",
			slog.String("dir", string(d.path)),
			slog.String("name", fname),
			slog.String("incpath", string(incpath)),
			slog.Any("err", err))
	}
	if err != nil {
		return "", nil, false
	}
	s.macroCheck(ctx, ns, d, incpath, sr.macros)
	if s.debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "find match",
			slog.String("path", string(incpath)),
			slog.Any("includes", sr.includes),
			slog.Any("defines", sr.defines))
	}
	s.updateMacros(sr.defines)
	return incpath, sr, true
}

func dirPaths(dirs []dirRef) []sisopath.Path {
	paths := make([]sisopath.Path, len(dirs))
	for i, d := range dirs {
		paths[i] = d.path
	}
	return paths
}

// macroCheck makes the scan look for the name of ns in d again, if a macro
// in macros, the macro includes of incpath, has values that the scan
// hasn't included yet.
func (s *scanner) macroCheck(ctx context.Context, ns *nameState, d dirRef, incpath sisopath.Path, macros []string) {
	for _, iname := range macros {
		if !s.macroAllUsed(ctx, iname) {
			// incname uses macro.
			// need to try include again
			// because macro value may have been changed.
			if !s.macroInclude[incpath] {
				ns.macroDirs = append(ns.macroDirs, d)
			}
			s.macroInclude[incpath] = true
			ns.tried.Remove(d.idx)
			ns.stackTried = 0
			return
		}
	}
}

func (s *scanner) macroAllUsed(ctx context.Context, macro string) bool {
	if s.macroUsed[macro] == nil {
		s.macroUsed[macro] = make(map[string]bool)
	}
	values, ok := s.macros[macro]
	if !ok {
		return true
	}
	allUsed := true
	for _, v := range values {
		if !s.macroUsed[macro][v] {
			if s.debug {
				slog.LogAttrs(ctx, slog.LevelDebug, "macro value not used yet",
					slog.String("macro", macro),
					slog.String("value", v))
			}
			s.macroUsed[macro][v] = true
			allUsed = false
		}
	}
	return allUsed
}

func (s *scanner) results() []sisopath.Path {
	res := s.fsview.results()
	// add all files referred by hmap
	// TODO: add only used header in hmap.
	for _, v := range s.hmaps {
		res = append(res, v...)
	}
	return res
}
