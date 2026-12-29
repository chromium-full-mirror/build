// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/o11y/trace"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/scandeps"
	"go.chromium.org/build/siso/toolsupport/gccutil"
	"go.chromium.org/build/siso/toolsupport/makeutil"
	"go.chromium.org/build/siso/toolsupport/msvcutil"
)

type depsProcessor interface {
	// fix step.cmd and returns deps inputs.
	// paths are workspace relative.
	DepsCmd(context.Context, *Builder, *Step) ([]path.Path, error)

	// collects deps after cmd run.
	// paths are relative to the out dir.
	DepsAfterRun(context.Context, *Builder, *Step) ([]string, error)

	// cleans up deps file.
	DepsClean(context.Context, *Builder, *Step, error)
}

var depsProcessors = map[string]depsProcessor{
	"depfile": depsDepfile{},
	"gcc":     depsGCC{},
	"msvc":    depsMSVC{},
}

// DepsError is an error type for dependency check failures.
type DepsError struct {
	Err               error
	UnsandboxedInputs []string
}

func (e DepsError) Error() string {
	if len(e.UnsandboxedInputs) > 0 {
		return fmt.Sprintf("sandboxed action has depfile that adds dependencies that are not listed in its inputs. When sandboxing, depfiles can only be used to promote order-only deps to implicit deps. The files are:\n  %s", strings.Join(e.UnsandboxedInputs, "\n  "))
	}
	return fmt.Sprintf("deps error: %v", e.Err)
}

func (e DepsError) Unwrap() error {
	return e.Err
}

func (e DepsError) Is(target error) bool {
	t, ok := target.(DepsError)
	if !ok {
		return false
	}
	if len(e.UnsandboxedInputs) > 0 || len(t.UnsandboxedInputs) > 0 {
		return slices.Equal(e.UnsandboxedInputs, t.UnsandboxedInputs)
	}
	return errors.Is(e.Err, t.Err)
}

// depsExpandInputs expands step.cmd.Inputs.
// result will not contain labels nor non-existing files.
func depsExpandInputs(ctx context.Context, b *Builder, step *Step) {
	ctx, span := trace.NewSpan(ctx, "deps-expand-inputs")
	defer span.Close(nil)

	fsys := b.hashFS.FileSystem(ctx, filepath.Join(step.cmd.WorkspaceRoot, string(step.cmd.WorkDir)))

	oldlen := len(step.cmd.Inputs)
	var expanded []path.Path
	// deps=gcc,msvc with sources doesn't need to expand inputs,
	// but need to use DepsBaseInputs to get expand phony in build graph inputs.
	includeOrderOnly := false
	sandbox, _ := b.selectSandbox(ctx, step.def)
	if sandbox != "" {
		// for sandbox, we need to include order-only files.
		// action will use subset of inputs and record them in depfile.
		includeOrderOnly = true
	}
	switch step.cmd.Deps {
	case "gcc":
		params, err := gccutil.ExtractScanDepsParams(ctx, step.cmd.Args, step.cmd.Env, fsys)
		if err == nil && len(params.Sources) > 0 {
			expanded = step.def.DepsBaseInputs(ctx, step.cmd.ToolInputs, includeOrderOnly)
		} else {
			slog.InfoContext(ctx, "failed to extract scandeps param", "sources", len(params.Sources), "err", err)
			expanded = step.def.ExpandedInputs(ctx)
		}
	case "msvc":
		params, err := msvcutil.ExtractScanDepsParams(ctx, step.cmd.Args, step.cmd.Env, fsys)
		if err == nil && len(params.Sources) > 0 {
			expanded = step.def.DepsBaseInputs(ctx, step.cmd.ToolInputs, includeOrderOnly)
		} else {
			slog.InfoContext(ctx, "failed to extract scandeps param", "sources", len(params.Sources), "err", err)
			expanded = step.def.ExpandedInputs(ctx)
		}
	default:
		expanded = step.def.ExpandedInputs(ctx)
	}
	inputs := mergeExpandedInputs(ctx, b, step.cmd.Inputs, expanded)
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.LogAttrs(ctx, slog.LevelDebug, "deps expands",
			slog.Int("before", oldlen),
			slog.Int("after", len(inputs)))
	}
	step.cmd.Inputs = inputs
}

// mergeExpandedInputs returns cmdInputs and expanded without duplicates,
// labels and paths that don't exist.
func mergeExpandedInputs(ctx context.Context, b *Builder, cmdInputs, expanded []path.Path) []path.Path {
	inputs := make([]path.Path, 0, len(cmdInputs)+len(expanded))
	seen := make(map[path.Path]bool, len(cmdInputs)+len(expanded))
	for _, in := range cmdInputs {
		if seen[in] {
			continue
		}
		seen[in] = true
		// labels are expanded in expanded,
		// so no need to preserve it in inputs.
		ins := string(in)
		if strings.Contains(ins, ":") {
			if runtime.GOOS == "windows" && filepath.IsAbs(ins) {
				if strings.Contains(ins[2:], ":") {
					continue
				}
			} else {
				continue
			}
		}
		if _, err := b.hashFS.Stat(ctx, b.path.WorkspaceRoot, in); err != nil {
			slog.WarnContext(ctx, "deps stat error", "input", in, "err", err)
			continue
		}
		inputs = append(inputs, in)
	}
	for _, in := range expanded {
		if seen[in] {
			continue
		}
		seen[in] = true
		if _, err := b.hashFS.Stat(ctx, b.path.WorkspaceRoot, in); err != nil {
			slog.WarnContext(ctx, "deps stat error", "input", in, "err", err)
			continue
		}
		inputs = append(inputs, in)
	}
	return inputs
}

// scanReachable scans for req and, when the
// scandeps-drop-unreachable-generated experiment is enabled, treats generated
// files in the build dir that no input of the step leads to as missing during
// the scan. Treating those files as missing prevents finding headers that only
// they include, skips adding their header-only dirs, and lets scandeps search
// later -I dirs.
func scanReachable(ctx context.Context, b *Builder, step *Step, workspaceRoot string, req scandeps.Request) ([]path.Path, error) {
	step.droppedUnreachableGenerated = nil
	if !experiments.Enabled("scandeps-drop-unreachable-generated", "scandeps drops unreachable generated files") {
		return b.scanDeps.Scan(ctx, workspaceRoot, req)
	}
	dir := b.path.BaseDir
	if workspaceRoot != b.path.WorkspaceRoot || dir == "" || dir == "." || string(path.New(dir)) != dir {
		return b.scanDeps.Scan(ctx, workspaceRoot, req)
	}
	prefix := dir + "/"
	isUnreachable := step.def.UnreachableGeneratedFunc(ctx)
	var checked map[path.Path]bool
	var missing []path.Path
	req.Missing = func(f path.Path) bool {
		if !strings.HasPrefix(string(f), prefix) {
			return false
		}
		if checked == nil {
			checked = make(map[path.Path]bool)
		}
		unreachable, ok := checked[f]
		if !ok {
			unreachable = isUnreachable(f)
			checked[f] = unreachable
			if unreachable {
				missing = append(missing, f)
			}
		}
		return unreachable
	}
	scanned, err := b.scanDeps.Scan(ctx, workspaceRoot, req)
	if err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		slog.InfoContext(ctx, "scandeps: generated files that no input leads to are missing", "count", len(missing))
		slices.Sort(missing)
		step.droppedUnreachableGenerated = missing
	}
	return scanned, nil
}

// ensureExpanded runs depsExpandInputs and dedupInputs once per step,
// and reports whether it ran them now.
// preprocCmd calls it for steps other than deps=gcc/msvc. For
// deps=gcc/msvc, depsCmd replaces the inputs and marks them expanded,
// and the paths that read the unreplaced inputs call it on demand:
// scandeps without sources, the clang scandeps fallback, and execLocal
// after a scandeps error. execLocal calls it after its two phase cache
// lookup, so a two phase cache hit, which replaces the inputs with the
// matched action's input root, never expands them.
//
// If the step's inputs were prepared with DirTrees (prepareDirTrees), it drops
// them and the action digest computed with them, and expands step.cmd.Inputs
// like any other step.
func ensureExpanded(ctx context.Context, b *Builder, step *Step) bool {
	if step.depsExpanded {
		return false
	}
	step.depsExpanded = true
	if step.dirTreeInputs != nil {
		step.dirTreeInputs = nil
		step.cmd.SetActionDigest(digest.Digest{})
		if b.dirTrees != nil {
			b.dirTrees.CountActionExpanded()
		}
	}
	depsExpandInputs(ctx, b, step)
	dedupInputs(ctx, step.cmd)
	return true
}

// depsFixCmd checks the purity of the command by checking step inputs and deps.
// verified tells which of deps checkDeps has found to exist (see
// canonicalDeps); it may be nil. Only the other deps, and their case
// sensitive variants, are checked again.
func depsFixCmd(ctx context.Context, b *Builder, step *Step, deps []path.Path, verified []bool) {
	depPaths := step.def.ExpandedCaseSensitives(ctx, deps)
	depPaths = unverifiedDeps(deps, verified, depPaths)
	if len(depPaths) > 0 {
		err := checkDepsExist(ctx, b, depPaths)
		if err != nil {
			slog.WarnContext(ctx, "check deps exist", "err", err)
			step.cmd.Pure = false
			return
		}
	}
	step.cmd.Pure = true
}

// unverifiedDeps returns the paths of expanded, which are deps and
// their case sensitive variants, that are not verified to exist.
// verified[i] tells whether deps[i] is verified; it may be nil. If
// expanded has case sensitive variants, it returns all of expanded.
func unverifiedDeps(deps []path.Path, verified []bool, expanded []path.Path) []path.Path {
	if verified == nil || !slices.Equal(expanded, deps) {
		return expanded
	}
	unverified := make([]path.Path, 0, len(deps))
	for i, dep := range deps {
		if !verified[i] {
			unverified = append(unverified, dep)
		}
	}
	return unverified
}

func depsHasCheckedPrefix(checked, deps []string) bool {
	if len(deps) < len(checked) {
		return false
	}
	if len(checked) == 0 || &deps[0] == &checked[0] {
		return true
	}
	return slices.Equal(deps[:len(checked)], checked)
}

// canonicalDeps returns the workspace relative paths of deps, which are
// relative to the out dir, and which of them checkDeps has verified to
// exist. checkDeps has already converted and stat'ed most deps, so this
// takes those paths from step.depsVerified when materialized, and
// depsFixCmd doesn't check verified deps again.
func canonicalDeps(ctx context.Context, b *Builder, step *Step, deps []string) ([]path.Path, []bool) {
	checked, checkedPaths, allVerified := step.depsChecked, step.depsVerified, step.depsAllVerified
	paths := make([]path.Path, len(deps))
	var verified []bool
	for i, dep := range deps {
		if i < len(checked) && checked[i] == dep && (allVerified || (i < len(checkedPaths) && checkedPaths[i] != "")) {
			if verified == nil {
				verified = make([]bool, len(deps))
			}
			if allVerified {
				paths[i] = b.path.FromRelativePath(ctx, dep)
			} else {
				paths[i] = checkedPaths[i]
			}
			verified[i] = true
			continue
		}
		paths[i] = b.path.FromRelativePath(ctx, dep)
	}
	return paths, verified
}

func depsCmd(ctx context.Context, b *Builder, step *Step) error {
	// TODO: change name?
	ctx, span := trace.NewSpan(ctx, spanDepsCmd)
	defer span.Close(nil)

	ds, found := depsProcessors[step.cmd.Deps]
	if found {
		start := time.Now()
		includeOrderOnly := false
		baseInputs := step.def.DepsBaseInputs(ctx, step.cmd.ToolInputs, includeOrderOnly)
		depsIns, err := ds.DepsCmd(ctx, b, step)
		depsInPaths := step.def.ExpandedCaseSensitives(ctx, depsIns)
		inputs := uniquePathFiles(baseInputs, depsInPaths)
		if err != nil {
			slog.InfoContext(ctx, "deps", "type", step.cmd.Deps, "inputs", len(inputs), "elapsed", time.Since(start), "err", err)
			return err
		}
		if slog.Default().Enabled(ctx, slog.LevelDebug) {
			slog.LogAttrs(ctx, slog.LevelDebug, "deps",
				slog.String("type", step.cmd.Deps),
				slog.Int("inputs", len(inputs)),
				slog.Duration("elapsed", time.Since(start)))
			if slog.Default().Enabled(ctx, slog.LevelDebug-1) {
				slog.LogAttrs(ctx, slog.LevelDebug-1, "deps inputs", slog.Any("inputs", inputs))
			}
		}
		step.cmd.Inputs = inputs
		step.depsExpanded = true
		// DepsCmd should set Pure=true or false.
	}
	return nil
}

func depsAfterRun(ctx context.Context, b *Builder, step *Step) ([]string, error) {
	ds, found := depsProcessors[step.cmd.Deps]
	if !found {
		if slog.Default().Enabled(ctx, slog.LevelDebug) {
			slog.LogAttrs(ctx, slog.LevelDebug, "update deps: unexpected deps", slog.String("deps", step.cmd.Deps))
		}
		// deps= is not set, but depfile= is set.
		if step.cmd.Depfile != "" {
			err := checkDepfile(ctx, b, step)
			if err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	deps, err := ds.DepsAfterRun(ctx, b, step)
	if err != nil {
		return nil, err
	}
	return deps, nil
}

func depsClean(ctx context.Context, b *Builder, step *Step, err error) {
	ds, found := depsProcessors[step.cmd.Deps]
	if !found {
		return
	}
	ds.DepsClean(ctx, b, step, err)
}

func checkDepsExist(ctx context.Context, b *Builder, depsIns []path.Path) error {
	ctx, span := trace.NewSpan(ctx, "check-deps-exist")
	defer span.Close(nil)

	span.SetAttr("deps-inputs", len(depsIns))
	entries, err := b.hashFS.Entries(ctx, b.path.WorkspaceRoot, depsIns)
	if err != nil {
		return fmt.Errorf("failed to get entries: %w", err)
	}
	if len(entries) < len(depsIns) {
		// if deps inputs disappeared, it would be problematic to use the depsIns.
		// don't use .siso_deps, but fallback to scandeps to collect actual include files.
		return fmt.Errorf("missing files in deps %d: %w", len(depsIns)-len(entries), fs.ErrNotExist)
	}

	return nil
}

func checkDepfile(ctx context.Context, b *Builder, step *Step) error {
	// Read directly from HashFS instead of flushing first; outputs() flushes
	// non-depslog depfiles alongside the step's other outputs (b/355099718)
	// so remote cache hits do not wait on FlushSemaphore twice in series.
	buf, release, err := b.hashFS.ReadFilePooled(ctx, b.path.WorkspaceRoot, step.cmd.Depfile)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return DepsError{Err: fmt.Errorf("failed to parse depfile %q: %w", step.cmd.Depfile, err)}
		}
		return fmt.Errorf("failed to fetch depfile %q: %w", step.cmd.Depfile, err)
	}
	deps, err := makeutil.ParseDeps(ctx, buf)
	release()
	if err != nil {
		return DepsError{Err: fmt.Errorf("failed to parse depfile %q: %w", step.cmd.Depfile, err)}
	}
	err = checkDeps(ctx, b, step, deps)
	if err != nil {
		return fmt.Errorf("error in depfile %q: %w", step.cmd.Depfile, err)
	}
	return nil
}

// hasEnforcedDeps reports whether a step collects deps checked by checkDeps,
// either from a depfile or from MSVC /showIncludes output.
func hasEnforcedDeps(depfile path.Path, deps string) bool {
	return depfile != "" || deps == "msvc"
}

func enforceDepfileOnlyPromotes(sandbox string, sandboxOption map[string]string) bool {
	switch sandbox {
	case "nsjail", "landlock":
		return sandboxOption["enforce_depfile_only_promotes"] != "false"
	case "file-access-trace":
		// Normally, file-access-trace doesn't do any enforcement. But it's the more
		// convenient sandbox to use in tests, so we allow enabling depfile enforcement.
		return sandboxOption["enforce_depfile_only_promotes"] == "true"
	default:
		return false
	}
}

var enforceDepfileOnlyPromotesSalt = []byte("enforce_depfile_only_promotes")

func withEnforceDepfileOnlyPromotesSalt(base []byte, enforce bool) []byte {
	if !enforce {
		return base
	}
	return slices.Concat(base, enforceDepfileOnlyPromotesSalt)
}

func (b *Builder) enforceDepfileOnlyPromotes(ctx context.Context, stepDef StepDef) bool {
	sandbox, sandboxOption := b.selectSandbox(ctx, stepDef)
	return enforceDepfileOnlyPromotes(sandbox, sandboxOption)
}

const maxPooledDepDirCursors = 1024

// depDirCursorPool pools per-call directory cursor maps for checkDeps.
// Callers must not retain a map after returning it; putDepDirCursors clears
// entries so depfile strings and hashfs directories are not pinned.
var depDirCursorPool = sync.Pool{
	New: func() any { return make(map[string]hashfs.DirCursor, 32) },
}

func putDepDirCursors(m map[string]hashfs.DirCursor) {
	if m == nil || len(m) > maxPooledDepDirCursors {
		return
	}
	clear(m)
	depDirCursorPool.Put(m)
}

// isCleanBase reports whether s is a single clean relative path element
// (neither empty, ".", nor "..", and on Windows free of '\' and ':').
func isCleanBase(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	if runtime.GOOS == "windows" {
		return !strings.ContainsAny(s, `\:`)
	}
	return true
}

// isCleanNoDotRel reports whether s is a clean, non-empty, forward-slash
// relative path containing no "." or ".." segments. On Windows it also
// rejects '\' and ':' so backslash and drive-qualified paths take the slow
// path.
func isCleanNoDotRel(s string) bool {
	if len(s) == 0 || s[0] == '/' || s[len(s)-1] == '/' {
		return false
	}
	segStart := 0
	for i := range len(s) {
		c := s[i]
		if c == '/' {
			if i == segStart {
				return false
			}
			segStart = i + 1
			continue
		}
		if c == '.' && i == segStart {
			if i+1 == len(s) || s[i+1] == '/' {
				return false
			}
			if s[i+1] == '.' && (i+2 == len(s) || s[i+2] == '/') {
				return false
			}
		}
		if runtime.GOOS == "windows" && (c == '\\' || c == ':') {
			return false
		}
	}
	return true
}

func baseDirUpPrefix(baseDir string) (string, bool) {
	if baseDir == "" || baseDir == "." {
		return "", true
	}
	if !isCleanNoDotRel(baseDir) {
		return "", false
	}
	return strings.Repeat("../", strings.Count(baseDir, "/")+1), true
}

func lookupDirCached(root hashfs.DirCursor, cache map[string]hashfs.DirCursor, dir string) (hashfs.DirCursor, bool) {
	if cur, ok := cache[dir]; ok {
		return cur, cur.Valid()
	}
	parent := root
	elem := dir
	if before, after, ok := strings.CutLast(dir, "/"); ok {
		parent, ok = lookupDirCached(root, cache, before)
		if !ok {
			cache[dir] = hashfs.DirCursor{}
			return hashfs.DirCursor{}, false
		}
		elem = after
	}
	cur, ok := parent.ChildDirByName(elem)
	if !ok {
		cache[dir] = hashfs.DirCursor{}
		return hashfs.DirCursor{}, false
	}
	cache[dir] = cur
	return cur, true
}

// depCursorCache resolves clean relative dep paths against live HashFS
// directory cursors for a single checkDeps call.
type depCursorCache struct {
	upPrefix     string
	rootCur      hashfs.DirCursor
	baseCur      hashfs.DirCursor
	rootDirs     map[string]hashfs.DirCursor
	baseDirs     map[string]hashfs.DirCursor
	lastDir      string
	lastFromRoot bool
	lastCur      hashfs.DirCursor
}

func newDepCursorCache(ctx context.Context, b *Builder) (depCursorCache, bool) {
	upPrefix, ok := baseDirUpPrefix(b.path.BaseDir)
	if !ok {
		return depCursorCache{}, false
	}
	rootCur, ok := b.hashFS.LookupDirCursor(ctx, hashfs.MakeFullpath(b.path.WorkspaceRoot, ""))
	if !ok {
		return depCursorCache{}, false
	}
	dc := depCursorCache{
		upPrefix: upPrefix,
		rootCur:  rootCur,
	}
	if upPrefix == "" {
		dc.baseCur = rootCur
		return dc, true
	}
	cur := rootCur
	for elem := range strings.SplitSeq(b.path.BaseDir, "/") {
		cur, ok = cur.ChildDirByName(elem)
		if !ok {
			return dc, true
		}
	}
	dc.baseCur = cur
	return dc, true
}

func (dc *depCursorCache) release() {
	putDepDirCursors(dc.rootDirs)
	putDepDirCursors(dc.baseDirs)
	dc.rootDirs = nil
	dc.baseDirs = nil
}

func (dc *depCursorCache) lookupDir(dir string, fromRoot bool) (hashfs.DirCursor, bool) {
	if dc.lastDir != "" && fromRoot == dc.lastFromRoot && dir == dc.lastDir {
		return dc.lastCur, dc.lastCur.Valid()
	}
	root := dc.rootCur
	dirs := &dc.rootDirs
	if !fromRoot {
		if !dc.baseCur.Valid() {
			return hashfs.DirCursor{}, false
		}
		root = dc.baseCur
		dirs = &dc.baseDirs
	}
	if dir == "" {
		return root, true
	}
	// Only clean relative dirs are stored in *dirs, so a cache hit also
	// proves isCleanNoDotRel(dir). Zero DirCursor values cache misses
	// (e.g. symlinked or unpopulated directories).
	if *dirs != nil {
		if cur, ok := (*dirs)[dir]; ok {
			dc.lastDir = dir
			dc.lastFromRoot = fromRoot
			dc.lastCur = cur
			return cur, cur.Valid()
		}
	}
	if !isCleanNoDotRel(dir) {
		return hashfs.DirCursor{}, false
	}
	if *dirs == nil {
		*dirs = depDirCursorPool.Get().(map[string]hashfs.DirCursor)
	}
	cur, ok := lookupDirCached(root, *dirs, dir)
	dc.lastDir = dir
	dc.lastFromRoot = fromRoot
	dc.lastCur = cur
	return cur, ok
}

// hasReadyFile reports whether dep is a clean relative path resolving to a
// recorded regular file with a known digest, without crossing symlinks, and
// whose basename does not match any step output.
func (dc *depCursorCache) hasReadyFile(dep string, requireSource bool, outBase0 string, outBases []string) (rel string, fromRoot, ok bool) {
	if dc.upPrefix != "" && strings.HasPrefix(dep, dc.upPrefix) {
		rel = dep[len(dc.upPrefix):]
		fromRoot = true
	} else {
		rel = dep
		fromRoot = dc.upPrefix == ""
	}
	dir, base, hasSlash := strings.CutLast(rel, "/")
	if !hasSlash {
		dir, base = "", rel
	} else if dir == "" {
		return "", false, false
	}
	if !isCleanBase(base) || base == outBase0 || (len(outBases) > 0 && slices.Contains(outBases, base)) {
		return "", false, false
	}
	dirCur, ok := dc.lookupDir(dir, fromRoot)
	if !ok || !dirCur.HasReadyFile(base, requireSource) {
		return "", false, false
	}
	return rel, fromRoot, true
}

func checkDeps(ctx context.Context, b *Builder, step *Step, deps []string) error {
	// TODO: implement check that deps output (target in depfile "<target>: <dependencyList>") matches build graph's output.

	step.depsChecked = nil
	step.depsVerified = nil
	step.depsAllVerified = false

	if len(step.cmd.Outputs) == 0 {
		return fmt.Errorf("check deps: no cmd outputs")
	}

	var ninjaInputs map[path.Path]bool
	var ninjaDirInputs map[path.Path]bool
	if step.enforceDepfileOnlyPromotes {
		expInputs := step.def.ExpandedInputs(ctx)
		ninjaInputs = make(map[path.Path]bool, len(expInputs))
		for _, in := range expInputs {
			if IsDirTarget(string(in)) {
				if ninjaDirInputs == nil {
					ninjaDirInputs = make(map[path.Path]bool)
				}
				p := path.New(DirTargetPath(string(in)))
				ninjaDirInputs[p] = true
				ninjaInputs[p] = true
			} else {
				ninjaInputs[path.New(string(in))] = true
			}
		}
	}
	isDeclaredInput := func(input path.Path) bool {
		if ninjaInputs[input] {
			return true
		}
		if len(ninjaDirInputs) == 0 {
			return false
		}
		for d := input.Dir(); d != "." && d != "/"; {
			if ninjaDirInputs[d] {
				return true
			}
			next := d.Dir()
			if next == d {
				break
			}
			d = next
		}
		return false
	}

	missingDepsCheckEnabled := b.missingDepsCheckEnabled()
	var inputsToCheckMissingDeps []path.Path
	var unsandboxed []string

	var dc depCursorCache
	var canFast bool
	var outBase0 string
	var outBases []string
	var outBasesBuf [4]string
	if !step.enforceDepfileOnlyPromotes && len(deps) > 0 {
		dc, canFast = newDepCursorCache(ctx, b)
		if canFast {
			defer dc.release()
			outBase0 = string(step.cmd.Outputs[0].Base())
			if len(step.cmd.Outputs) > 1 {
				outBases = outBasesBuf[:0]
				for _, out := range step.cmd.Outputs[1:] {
					outBases = append(outBases, string(out.Base()))
				}
			}
		}
	}

	// Lazily materialize verified paths only when a dep cannot be verified
	// directly, so the common all-verified case avoids allocating the slice.
	var verified []path.Path
	markUnverified := func(upto int) {
		if verified != nil {
			return
		}
		verified = make([]path.Path, len(deps))
		for j := range upto {
			verified[j] = b.path.FromRelativePath(ctx, deps[j])
		}
	}

	platform := step.cmd.Platform
	relocatableReq := platform["InputRootAbsolutePath"] == ""
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	for i, dep := range deps {
		if canFast {
			if rel, fromRoot, ok := dc.hasReadyFile(dep, missingDepsCheckEnabled, outBase0, outBases); ok {
				if verified != nil {
					if fromRoot {
						verified[i] = path.FromClean(rel)
					} else {
						verified[i] = b.path.FromRelativePath(ctx, dep)
					}
				}
				continue
			}
		}
		relDep := dep
		// remote relocatableReq should not have absolute path dep.
		if filepath.IsAbs(dep) {
			if relocatableReq {
				slog.WarnContext(ctx, "check deps: abs path in deps", "dep", dep, "platform", platform)
				if platform != nil {
					return fmt.Errorf("absolute path in deps %q of %q: use input_root_absolute_path=true for %q (siso config: %s): %w", dep, step, step.cmd.PrimaryOutput, step.def.RuleName(), errNotRelocatable)
				}
			}
			rel, err := filepath.Rel(b.path.WorkspaceRoot, dep)
			if err != nil {
				// unable to make relative, consider as non-local b/542224263
				markUnverified(i)
				continue
			}
			if !filepath.IsLocal(rel) {
				// dependency on system file? ignore
				markUnverified(i)
				continue
			}
			relDep, err = filepath.Rel(b.path.BaseDir, rel)
			if err != nil {
				return fmt.Errorf("failed to make dir relpath %q: %w", rel, err)
			}
			if debug {
				slog.LogAttrs(ctx, slog.LevelDebug, "relativized dep",
					slog.String("dep", dep),
					slog.String("rel", relDep))
			}
		}
		// all dep (== inputs) should exist just after step ran.
		input := path.New(b.path.MaybeFromRelative(ctx, relDep))

		// A depfile entry carries no trailing slash, so a directory output
		// recorded here would be tracked by its own mtime and miss nested
		// changes. Reject it before sandbox promotion checks so actions with an
		// order-only dir input get this specific error.
		if b.graph != nil && b.graph.IsDirOutput(input) {
			return DepsError{Err: fmt.Errorf("deps input %q is directory output %q; declare the directory as an explicit/implicit input (with a trailing slash) in the build graph, or list the individual files read inside it in the depfile", dep, input)}
		}

		// Sandboxed actions can only use depfiles to promote order-only to implicit deps
		// (or files under a declared directory input).
		if step.enforceDepfileOnlyPromotes && !isDeclaredInput(input) {
			unsandboxed = append(unsandboxed, dep)
			continue
		}

		fi, err := b.hashFS.Stat(ctx, b.path.WorkspaceRoot, input)
		if errors.Is(err, fs.ErrNotExist) {
			// file may be read by handler and not found
			// and generated after that (e.g. gn_logs.txt)
			// forget and check again.
			b.hashFS.Forget(ctx, b.path.WorkspaceRoot, []path.Path{input})
			fi, err = b.hashFS.Stat(ctx, b.path.WorkspaceRoot, input)
		}
		if err != nil {
			return DepsError{Err: fmt.Errorf("deps input %q not exist: %w", dep, err)}
		}
		// input should not be output.
		if slices.Contains(step.cmd.Outputs, input) {
			return DepsError{Err: fmt.Errorf("deps input %q is output", dep)}
		}
		// checkDepsExist would find it with Entries without
		// computing a digest or resolving a symlink. Keep empty inputs
		// (e.g. blank /showIncludes lines) unverified.
		if input != "" && (fi.IsDir() || (fi.Mode().IsRegular() && fi.HasDigest())) {
			if verified != nil {
				verified[i] = input
			}
		} else {
			markUnverified(i)
		}
		if len(fi.CmdHash()) == 0 {
			// source, not generated file
			// ok to be in deps even if it is not in step's input.
			continue
		}
		if dep == "build.ninja" {
			// build.ninja should have been updated at the beginning of the build.
			continue
		}
		if !missingDepsCheckEnabled {
			continue
		}
		inputsToCheckMissingDeps = append(inputsToCheckMissingDeps, input)
	}
	if len(unsandboxed) > 0 {
		slices.Sort(unsandboxed)
		return DepsError{UnsandboxedInputs: unsandboxed}
	}
	if missingDepsCheckEnabled {
		err := checkMissingDeps(ctx, b, step, inputsToCheckMissingDeps)
		if err != nil {
			return DepsError{Err: err}
		}
	}
	step.depsChecked = deps
	if verified == nil {
		step.depsAllVerified = true
	} else {
		step.depsVerified = verified
	}
	return nil
}

func checkMissingDeps(ctx context.Context, b *Builder, step *Step, inputs []path.Path) error {
	if len(inputs) == 0 {
		return nil
	}
	known, err := step.def.CheckMissingDeps(ctx, inputs)
	if err == nil {
		return nil
	}
	slog.WarnContext(ctx, "missing deps", "err", err)

	if known {
		printStderr(step, fmt.Sprintf("missing deps warn: %s", err))
		return nil
	}

	mode := b.missingDepsMode()
	switch mode {
	case MissingDepsFatal:
		return fmt.Errorf("%w: missing deps error: %w", ErrMissingDepsViolation, err)
	case MissingDepsError:
		// Defer build failure to the end so remaining steps can continue
		// and report any additional missing dependency violations.
		b.hasDeferredMissingDepsErrors.Store(true)
		fallthrough
	case MissingDepsWarn:
		printStderr(step, fmt.Sprintf("missing deps %s: %s", mode, err))
	}
	return nil
}

func printStderr(step *Step, msg string) {
	stderr := step.cmd.Stderr()
	w := step.cmd.StderrWriter()
	if len(stderr) != 0 && !bytes.HasSuffix(stderr, []byte("\n")) {
		fmt.Fprintf(w, "\n")
	}
	fmt.Fprintf(w, "%s\n", msg)
}

// appendStderr appends msg as a line to step.cmd's stderr buffer while
// preserving any existing stderr output.
func appendStderr(step *Step, msg string) {
	prev := slices.Clone(step.cmd.Stderr())
	w := step.cmd.StderrWriter()
	w.Write(prev)
	if len(prev) > 0 && prev[len(prev)-1] != '\n' {
		w.WriteByte('\n')
	}
	fmt.Fprintf(w, "%s\n", msg)
}

// formatUnreachableGeneratedNote formats a diagnostic note listing
// generated files omitted by scandeps because no input of the step leads
// to them.
func formatUnreachableGeneratedNote(ctx context.Context, bpath *Path, files []path.Path) string {
	const maxListed = 5
	limit := min(len(files), maxListed)
	rels := make([]string, limit)
	for i := range limit {
		rels[i] = bpath.MaybeToRelative(ctx, string(files[i]))
	}
	msg := "note: scandeps omitted generated files not reachable from this step's Ninja dependencies: [" + strings.Join(rels, ", ") + "]"
	if len(files) > maxListed {
		msg += fmt.Sprintf(" (+%d more)", len(files)-maxListed)
	}
	return msg
}
