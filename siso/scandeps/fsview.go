// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package scandeps

import (
	"context"
	"errors"
	"hash/maphash"
	"io/fs"
	"log/slog"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"go.chromium.org/build/siso/o11y/trace"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/sync/semaphore"
)

var CPPScanSema = semaphore.New("cppscan", runtime.GOMAXPROCS(0))

// fsview is a view of filesystem per scandeps process.
// It will reduce unnecessary contention to filesystem.
type fsview struct {
	fs            *filesystem
	workspaceRoot string
	inputDeps     map[string][]string

	// debug caches whether slog.LevelDebug is enabled, checked once per scan.
	debug bool

	// precomputed trees for this include dirs (framework, sysroots).
	precomputedTrees []path.Path

	// pt numbers the dirs of this scan.
	pt *PathTable

	// search path: i.e. -I
	searchPaths []dirRef

	// quote search path: i.e. -iquote
	quotePaths []dirRef

	// framework search path: i.e. -F
	frameworkPaths []dirRef

	// true:exist false:notExist noEntry:not-checked-yet
	dirs  map[path.Path]bool
	files map[path.Path]*scanResult

	// rootFiles is the shared cache of scan results for workspaceRoot.
	rootFiles *rootFiles

	// list is the shared searchList of searchPaths, or nil if the scan
	// checks every dir.
	list *searchList

	// readDirErr is whether any addDir in this scan hit a non-ErrNotExist
	// ReadDir error (such as context cancellation), so the scan must not
	// publish its dir snapshot into searchLists.
	readDirErr bool

	// read holds the dirs read for this scan, by the dirs' index in pt;
	// nil if unread, skipped, missing, or failed.
	read []*dircache

	// result
	visited map[path.Path]bool

	// missing is Request.Missing of the scan.
	missing func(path.Path) bool

	// order holds the paths in the order the scan visited them.
	// unvisited is whether the scan marked a path that it had visited as
	// not found; then order may hold paths that aren't visited anymore,
	// or a path twice.
	order     []path.Path
	unvisited bool
}

func (fv *fsview) reset(ctx context.Context, fs *filesystem, workspaceRoot string, inputDeps map[string][]string, precomputedTrees []path.Path) {
	fv.fs = fs
	fv.workspaceRoot = workspaceRoot
	fv.rootFiles = nil
	if fs != nil {
		fv.rootFiles = fs.filesUnder(workspaceRoot)
	}
	fv.list = nil
	fv.readDirErr = false
	fv.inputDeps = inputDeps
	fv.debug = slog.Default().Enabled(ctx, slog.LevelDebug)
	fv.precomputedTrees = precomputedTrees
	fv.pt.Reset()
	fv.searchPaths = fv.searchPaths[:0]
	fv.quotePaths = fv.quotePaths[:0]
	fv.frameworkPaths = fv.frameworkPaths[:0]
	clear(fv.dirs)
	clear(fv.files)
	clear(fv.read)
	fv.read = fv.read[:0]
	clear(fv.visited)
	fv.missing = nil
	clear(fv.order)
	fv.order = fv.order[:0]
	fv.unvisited = false
}

// dirRef is a dir of a scan with its index in the scan's PathTable.
type dirRef struct {
	path path.Path
	idx  uint32
}

// appendDir appends dir to dirs unless dirs has it already, and returns
// dir's index in pt and whether it was appended.
func (fv *fsview) appendDir(dirs []dirRef, dir path.Path) ([]dirRef, uint32, bool) {
	if i := slices.IndexFunc(dirs, func(d dirRef) bool { return d.path == dir }); i >= 0 {
		return dirs, dirs[i].idx, false
	}
	idx := fv.pt.Index(string(dir))
	return append(dirs, dirRef{path: dir, idx: idx}), idx, true
}

type searchPathType int

const (
	noSearchPath searchPathType = iota
	includeSearchPath
	quoteSearchPath
	frameworkSearchPath
)

func (fv *fsview) addDir(ctx context.Context, dir path.Path, searchPath searchPathType) {
	if _, ok := fv.fs.headersDirs[string(dir)]; ok {
		// use precomputed subtree for this directory,
		// so no need to handle this dir.
		return
	}
	var sysinc path.Path
	for _, sysinc = range fv.precomputedTrees {
		if dir == sysinc || (
		// Avoid strings.HasPrefix(dir, sysinc+"/") to reduce allocation in string concat.
		len(dir) > len(sysinc) && dir[len(sysinc)] == '/' && dir[:len(sysinc)] == sysinc) {
			// use precomputed subtree (sysroot or framework)
			// for this directory, so no need to handle this dir.
			return
		}
	}
	var idx uint32
	switch searchPath {
	case noSearchPath:
	case includeSearchPath:
		// dir may be added to dir stack, but not in searchPaths yet?
		var added bool
		fv.searchPaths, idx, added = fv.appendDir(fv.searchPaths, dir)
		if added {
			fv.list = nil
		}
		if added && fv.debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "add dir",
				slog.Int("count", len(fv.searchPaths)),
				slog.String("dir", string(dir)))
		}
	case quoteSearchPath:
		var added bool
		fv.quotePaths, idx, added = fv.appendDir(fv.quotePaths, dir)
		if added && fv.debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "add quote dir",
				slog.Int("count", len(fv.quotePaths)),
				slog.String("dir", string(dir)))
		}
	case frameworkSearchPath:
		var added bool
		fv.frameworkPaths, idx, added = fv.appendDir(fv.frameworkPaths, dir)
		if added && fv.debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "add framework dir",
				slog.Int("count", len(fv.frameworkPaths)),
				slog.String("dir", string(dir)))
		}
	}
	if fv.debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "add dir readdir", slog.String("dir", string(dir)))
	}
	dc, err := fv.fs.ReadDir(ctx, fv.workspaceRoot, dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			fv.readDirErr = true
			slog.WarnContext(ctx, "failed in readdir", "dir", string(dir), "err", err)
		}
		return
	}
	// need to add the dir, and its symlinks.
	fv.markVisited(dir)
	for _, sl := range dc.symlinkTargets {
		fv.markVisited(path.FromClean(sl))
	}
	if searchPath == noSearchPath {
		idx = fv.pt.Index(string(dir))
	}
	i := int(idx)
	if i >= len(fv.read) {
		fv.read = slices.Grow(fv.read, i+1-len(fv.read))[:i+1]
	}
	fv.read[i] = dc
}

// visitDir does what addDir does for d with noSearchPath, but without
// reading d again if the scan read it already.
func (fv *fsview) visitDir(ctx context.Context, d dirRef) {
	dc := fv.dirCache(d.idx)
	if dc == nil {
		fv.addDir(ctx, d.path, noSearchPath)
		return
	}
	fv.markVisited(d.path)
	for _, sl := range dc.symlinkTargets {
		fv.markVisited(path.FromClean(sl))
	}
}

// dirCache returns the dir with index idx in pt as the scan read it, or
// nil if the scan hasn't read it, skipped it, or reading it failed.
func (fv *fsview) dirCache(idx uint32) *dircache {
	if uint(idx) >= uint(len(fv.read)) {
		return nil
	}
	return fv.read[idx]
}

// useSearchList looks up the shared searchList for searchPaths, recording a
// lightweight sentinel on the first scan of a key and promoting it to a
// *searchList on the second scan (up to maxSearchLists active entries per
// staticGen generation). gen must be snapshotted from fs.staticGen before
// addDir runs.
func (fv *fsview) useSearchList(ctx context.Context, gen int64) {
	if fv.fs == nil || fv.fs.buildPrefix == "" || len(fv.searchPaths) == 0 || fv.readDirErr || ctx.Err() != nil {
		return
	}
	if fv.fs.staticGen.Load() != gen {
		return
	}

	// When buildPrefix equals the workspace root (e.g. BaseDir is "." or ""),
	// every local search path is inside the build dir and nothing is static.
	if fv.fs.buildPrefix == fv.rootFiles.prefix {
		allLocal := true
		for _, d := range fv.searchPaths {
			if d.path != "" && d.path != "." && (d.path.IsAbs() || !filepath.IsLocal(string(d.path))) {
				allLocal = false
				break
			}
		}
		if allLocal {
			return
		}
	}

	// Build the cache key from the workspace prefix and NUL-separated -I dirs.
	keyLen := len(fv.rootFiles.prefix) + 1
	for _, d := range fv.searchPaths {
		keyLen += len(d.path) + 1
	}
	var key strings.Builder
	key.Grow(keyLen)
	key.WriteString(fv.rootFiles.prefix)
	key.WriteByte(0)
	for _, d := range fv.searchPaths {
		key.WriteString(string(d.path))
		key.WriteByte(0)
	}
	keyStr := key.String()

	c := &fv.fs.searchLists

	// Fast path: return an already-active searchList under RLock, or bail out
	// if this generation is stale or already at capacity.
	c.mu.RLock()
	if c.gen == gen {
		if sl, ok := c.entries[keyStr]; ok {
			c.mu.RUnlock()
			fv.list = sl
			return
		}
		if len(c.entries) >= maxSearchLists {
			c.mu.RUnlock()
			return
		}
	} else if c.gen > gen {
		c.mu.RUnlock()
		return
	}
	c.mu.RUnlock()

	// Slow path: record a first-scan hash or promote a seen key to a
	// *searchList under the write lock.
	c.mu.Lock()
	defer c.mu.Unlock()
	if fv.fs.staticGen.Load() != gen || c.gen > gen {
		return
	}
	if c.gen < gen {
		c.entries = nil
		c.seen = nil
		c.gen = gen
	}
	if sl, ok := c.entries[keyStr]; ok {
		fv.list = sl
		return
	}
	if len(c.entries) >= maxSearchLists {
		return
	}

	// Skip caching when no search path is static (all build-dir or framework).
	hasStatic := false
	for _, d := range fv.searchPaths {
		if fv.fs.isStatic(path.JoinRoot(fv.workspaceRoot, d.path)) && !strings.HasSuffix(string(d.path), ".framework/Headers") {
			hasStatic = true
			break
		}
	}
	if !hasStatic {
		return
	}

	keyHash := maphash.String(searchListHashSeed, keyStr)
	if _, seen := c.seen[keyHash]; !seen {
		if len(c.seen) < maxSearchListSeen {
			if c.seen == nil {
				c.seen = make(map[uint64]struct{})
			}
			c.seen[keyHash] = struct{}{}
		}
		return
	}

	sl := &searchList{
		fs:   fv.fs,
		gen:  gen,
		dirs: make([]*dircache, len(fv.searchPaths)),
	}
	for i, d := range fv.searchPaths {
		if !fv.fs.isStatic(path.JoinRoot(fv.workspaceRoot, d.path)) || strings.HasSuffix(string(d.path), ".framework/Headers") {
			sl.dynamic = append(sl.dynamic, i)
			continue
		}
		sl.dirs[i] = fv.dirCache(d.idx)
	}
	if c.entries == nil {
		c.entries = make(map[string]*searchList)
	}
	c.entries[keyStr] = sl
	delete(c.seen, keyHash)
	if len(c.entries) >= maxSearchLists {
		// Cache is full for this generation; drop remaining first-scan hashes.
		c.seen = nil
	}
	fv.list = sl
}

func (fv *fsview) get(ctx context.Context, d dirRef, name string) (path.Path, *scanResult, error) {
	dir := d.path
	top := topElem(name)
	var dc *dircache
	// don't check topEnt for framework headers
	// since it would not work well because framework headers
	// uses symlinks.
	if top != ".." && !strings.HasSuffix(string(dir), ".framework/Headers") {
		dc = fv.dirCache(d.idx)
		if dc == nil {
			if fv.debug {
				slog.LogAttrs(ctx, slog.LevelDebug, "no dir for top",
					slog.String("dir", string(dir)),
					slog.String("top", top))
			}
			return "", nil, fs.ErrNotExist
		}
		if !dc.has(top) {
			if fv.debug {
				slog.LogAttrs(ctx, slog.LevelDebug, "top not found in dir",
					slog.String("dir", string(dir)),
					slog.String("top", top))
			}
			return "", nil, fs.ErrNotExist
		}
	}
	incpath, local := joinCached(dc, dir, name)
	if fv.debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "find path",
			slog.String("dir", string(dir)),
			slog.String("name", name),
			slog.String("incpath", string(incpath)))
	}
	if !local {
		// out of exxecroot?
		if fv.debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "find not local")
		}
		return "", nil, fs.ErrNotExist
	}
	visited, seen := fv.visited[incpath]
	if seen && !visited {
		if fv.debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "find visited not found")
		}
		return "", nil, fs.ErrNotExist
	}
	sr, err := fv.scanFile(ctx, incpath)
	if fv.debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "scanFile",
			slog.String("path", string(incpath)),
			slog.Any("result", sr),
			slog.Any("err", err))
	}
	if err != nil {
		if visited {
			fv.unvisited = true
		}
		fv.visited[incpath] = false
		return "", nil, err
	}
	if fv.missing != nil {
		for _, sl := range sr.symlinkTargets {
			if p := path.FromClean(sl); p != incpath && fv.missing(p) {
				if visited {
					fv.unvisited = true
				}
				fv.visited[incpath] = false
				return "", nil, fs.ErrNotExist
			}
		}
	}
	if !visited {
		fv.markPending(fv.visit(incpath, nil))
	}
	for _, sl := range sr.symlinkTargets {
		fv.markVisited(path.FromClean(sl))
	}
	return incpath, sr, err
}

func (fv *fsview) scanFile(ctx context.Context, fname path.Path) (*scanResult, error) {
	sr, err := fv.scanResult(ctx, fname)
	if err != nil {
		return sr, err
	}
	if fv.missing != nil && fv.missing(fname) {
		return nil, fs.ErrNotExist
	}
	sr.mu.Lock()
	defer sr.mu.Unlock()
	if sr.done {
		return sr, sr.err
	}
	ctx, span := trace.NewSpan(ctx, "scanFile")
	defer span.Close(nil)

	buf, visited, err := fv.fs.readFile(ctx, fv.workspaceRoot, fname)
	if fv.debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "scanFile readfile",
			slog.String("path", string(fname)),
			slog.Any("visited", visited),
			slog.Any("err", err))
	}
	if err != nil {
		// Return an isolated empty result, not the shared un-done sr: a
		// coalesced sibling may re-scan sr under sr.mu, so handing it back for
		// an unlocked read would race. The shared sr stays un-done for retry.
		return &scanResult{}, nil
	}
	var includes []string
	var defines map[string][]string
	err = CPPScanSema.Do(ctx, func(ctx context.Context) error {
		var err error
		includes, defines, err = CPPScan(ctx, string(fname), buf)
		return err
	})
	if err != nil && ctx.Err() != nil {
		// Caller's context was canceled: transient. Don't poison the shared
		// scanResult; leave it un-done so another live scan retries.
		return sr, err
	}
	sr.err = err
	sr.includes = make([]string, 0, len(includes))
	for _, incname := range includes {
		inc := fv.fs.intern(incname)
		sr.includes = append(sr.includes, inc)
		if isMacro(inc) {
			sr.macros = append(sr.macros, inc)
		}
	}
	sr.defines = make([]macroDef, 0, len(defines))
	for k, v := range defines {
		values := make([]string, 0, len(v))
		for _, val := range v {
			values = append(values, fv.fs.intern(val))
		}
		sr.defines = append(sr.defines, macroDef{name: fv.fs.intern(k), values: values})
	}
	sr.symlinkTargets = visited
	sr.done = true
	return sr, sr.err
}

func (fv *fsview) scanResult(ctx context.Context, incpath path.Path) (*scanResult, error) {
	sr, ok := fv.getFile(incpath)
	if ok {
		if fv.debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "scanResult getFile",
				slog.String("path", string(incpath)),
				slog.Any("result", sr))
		}
		if sr == nil {
			return nil, fs.ErrNotExist
		}
		return sr, nil
	}
	if strings.Contains(string(incpath), ".framework/Headers/") {
		// framework headers are symlinks to the framework bundle.
		// so we don't need to check the directory existence.
		if fv.debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "scanResult for framework", slog.String("path", string(incpath)))
		}
	} else {
		s := string(incpath)
		i := -1
		for {
			j := strings.IndexByte(s[i+1:], '/')
			if j < 0 {
				break
			}
			i += 1 + j
			dirname := path.FromClean(s[:i])
			exist, ok := fv.checkDir(dirname)
			if ok {
				if exist {
					continue
				}
				if fv.debug {
					slog.LogAttrs(ctx, slog.LevelDebug, "scanResult checkDir not exist",
						slog.String("path", string(incpath)),
						slog.String("dir", string(dirname)))
				}
				return nil, fs.ErrNotExist
			}
			fi, err := fv.fs.statFollowSymlink(ctx, fv.workspaceRoot, dirname)
			if err != nil {
				fv.setDir(dirname, false)
				if fv.debug {
					slog.LogAttrs(ctx, slog.LevelDebug, "scanResult stat dir not exist",
						slog.String("path", string(incpath)),
						slog.String("dir", string(dirname)))
				}
				return nil, fs.ErrNotExist
			}
			if !fi.IsDir() {
				fv.setDir(dirname, false)
				if fv.debug {
					slog.LogAttrs(ctx, slog.LevelDebug, "scanResult dir not a directory",
						slog.String("path", string(incpath)),
						slog.String("dir", string(dirname)),
						slog.String("mode", fi.Mode().String()))
				}
				return nil, fs.ErrNotExist
			}
			fv.setDir(dirname, true)
		}
	}
	fi, err := fv.fs.statFollowSymlink(ctx, fv.workspaceRoot, incpath)
	if fv.debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "scanResult stat",
			slog.String("path", string(incpath)),
			slog.Any("err", err))
	}
	if err != nil {
		fv.setFile(incpath, nil)
		return nil, fs.ErrNotExist
	}
	if fv.debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "scanResult stat mode",
			slog.String("path", string(incpath)),
			slog.String("mode", fi.Mode().String()))
	}
	if fi.Mode().IsDir() {
		fv.setDir(incpath, true)
		fv.setFile(incpath, nil)
		return nil, fs.ErrInvalid
	}
	if !fi.Mode().IsRegular() {
		fv.setFile(incpath, nil)
		return nil, fs.ErrInvalid
	}
	sr = &scanResult{}
	// adopt the shared winner so racing fsviews read the file once.
	sr = fv.setFile(incpath, sr)
	if strings.Contains(string(incpath), ".framework/Headers/") {
		fv.setDir(incpath.Dir(), true)
	}
	return sr, nil
}

func (fv *fsview) checkDir(dname path.Path) (exist, ok bool) {
	exist, ok = fv.dirs[dname]
	if ok {
		return exist, ok
	}
	exist, ok = fv.fs.getDir(fv.workspaceRoot, dname)
	if ok {
		fv.dirs[dname] = exist
		return exist, true
	}
	return false, false
}

func (fv *fsview) setDir(dname path.Path, exist bool) {
	fv.dirs[dname] = exist
	fv.fs.setDir(fv.workspaceRoot, dname, exist)
}

func (fv *fsview) getFile(fname path.Path) (*scanResult, bool) {
	sr, ok := fv.files[fname]
	if ok {
		return sr, ok
	}
	sr, ok = fv.rootFiles.get(fname)
	if !ok {
		return nil, false
	}
	fv.files[fname] = sr
	return sr, true
}

// setFile delegates to rootFiles.set and caches the shared winner;
// callers must use the returned value.
func (fv *fsview) setFile(fname path.Path, sr *scanResult) *scanResult {
	actual := fv.rootFiles.set(fname, sr)
	fv.files[fname] = actual
	return actual
}

func (fv *fsview) markVisited(v path.Path) {
	if fv.visited[v] {
		return
	}
	fv.markPending(fv.visit(v, nil))
}

// visit marks v, which the scan hasn't visited, as visited, and appends
// the inputDeps of v to pending.
func (fv *fsview) visit(v path.Path, pending []path.Path) []path.Path {
	fv.visited[v] = true
	fv.order = append(fv.order, v)
	for _, dep := range fv.inputDeps[string(v)] {
		pending = append(pending, path.FromClean(dep))
	}
	return pending
}

// markPending marks the paths in pending and their inputDeps as visited.
func (fv *fsview) markPending(pending []path.Path) {
	for len(pending) > 0 {
		n := len(pending) - 1
		v := pending[n]
		pending = pending[:n]
		if fv.visited[v] {
			continue
		}
		pending = fv.visit(v, pending)
	}
}

func (fv *fsview) results() []path.Path {
	results := make([]path.Path, 0, len(fv.order))
	for _, k := range fv.order {
		if k == "" || strings.Contains(string(k), ":") {
			continue
		}
		if fv.unvisited && !fv.visited[k] {
			continue
		}
		results = append(results, k)
	}
	slices.Sort(results)
	if fv.unvisited {
		results = slices.Compact(results)
	}
	return results
}

func topElem(name string) string {
	name = strings.TrimPrefix(name, "./")
	i := strings.IndexByte(name, '/')
	if i > 0 {
		return name[:i]
	}
	return name
}

// isCleanLocalRel reports whether s is a non-empty, already-clean,
// forward-slash relative path without ".", "..", empty segments, or '\'.
// On POSIX, such a path is unchanged by path.New and satisfies filepath.IsLocal.
func isCleanLocalRel(s string) bool {
	if len(s) == 0 || s[0] == '/' || s[len(s)-1] == '/' {
		return false
	}
	segStart := 0
	for i := range len(s) {
		switch s[i] {
		case '\\':
			return false
		case '/':
			seg := s[segStart:i]
			if len(seg) == 0 || seg == "." || seg == ".." {
				return false
			}
			segStart = i + 1
		}
	}
	seg := s[segStart:]
	return seg != "." && seg != ".."
}

// joinCached returns the normalized path of name in dir and whether it
// is local, caching local results in dc.joins when dc matches dir.
func joinCached(dc *dircache, dir path.Path, name string) (path.Path, bool) {
	if dir == "" || dir == "." {
		return pathJoinLocal(dir, name)
	}
	if dc != nil && dc.joinDir != "" && dc.joinDir == dir {
		if incpath, ok := dc.joins.Load(name); ok {
			return incpath, true
		}
		incpath, local := pathJoinLocal(dir, name)
		if !local {
			return incpath, false
		}
		var key string
		if strings.HasSuffix(string(incpath), name) {
			key = string(incpath[len(incpath)-len(name):])
		} else {
			key = strings.Clone(name)
		}
		dc.joins.LoadOrStore(key, incpath)
		return incpath, true
	}
	return pathJoinLocal(dir, name)
}

// pathJoinLocal joins dir and fname, normalizing with path.New when needed,
// and reports whether the resulting path is local.
func pathJoinLocal(dir path.Path, fname string) (path.Path, bool) {
	// fname comes verbatim from an #include directive. In headers generated
	// on Windows it can contain backslashes or redundant slashes, so
	// normalize non-clean paths with path.New. A non-clean path here would
	// end up in the remote input tree, where the compiler cannot resolve
	// the include.
	if dir == "" || dir == "." {
		if isCleanLocalRel(fname) {
			incpath := path.FromClean(fname)
			if runtime.GOOS != "windows" {
				return incpath, true
			}
			return incpath, filepath.IsLocal(fname)
		}
		incpath := path.New(fname)
		return incpath, filepath.IsLocal(string(incpath))
	}
	if isCleanLocalRel(string(dir)) && isCleanLocalRel(fname) {
		joined := string(dir) + "/" + fname
		incpath := path.FromClean(joined)
		if runtime.GOOS != "windows" {
			return incpath, true
		}
		return incpath, filepath.IsLocal(joined)
	}
	incpath := path.New(string(dir) + "/" + fname)
	return incpath, filepath.IsLocal(string(incpath))
}

// getHmap returns hmap excluding files that aren't under workspaceRoot.
func (fv *fsview) getHmap(ctx context.Context, hmap path.Path) (map[string]string, bool) {
	m, ok := fv.fs.getHmap(ctx, fv.workspaceRoot, hmap)
	mm := make(map[string]string)
	for k, v := range m {
		if filepath.IsAbs(v) {
			rel, err := filepath.Rel(fv.workspaceRoot, v)
			if err != nil || !filepath.IsLocal(rel) {
				slog.WarnContext(ctx, "unacceptable dir in hmap", "key", k, "hmap", string(hmap), "value", v, "err", err)
				continue
			}
			v = rel
		}
		mm[k] = v
	}
	return mm, ok
}
