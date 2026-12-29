// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package scandeps

import (
	"context"
	"fmt"
	"hash/maphash"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"

	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/sync/readmap"
	"go.chromium.org/build/siso/sync/shardmap"
)

// filesystem is mirror of hashfs to optimize for scandeps access pattern.
// it is shared for all scandeps processes.
// without this, hashfs would have lots of negative caches for non-existing
// header files for every include directory.
type filesystem struct {
	hashfs *hashfs.HashFS

	dirs  shardmap.Map[path.Path, dirState] // full path of a dir -> whether it exists
	files sync.Map                          // workspace root -> *rootFiles

	dircache sync.Map // dir -> base -> bool

	hmaps sync.Map // hmap path -> *hmapresult

	// sharded by maphash to reduce lock contention. A typed
	// map[string]string + RWMutex avoids boxing string keys into
	// interface{}, which a sync.Map does per access (~104M allocs
	// per cache-cold build, top of the alloc profile).
	symtab  [256]internShard  // for incname, macros
	pathtab [4096]internShard // for pathname
	seed    maphash.Seed

	// buildPrefix is the build dir with a trailing slash, or "" if
	// unknown. Dirs outside it are static: no step writes to them.
	buildPrefix string

	// staticGen counts changes that FS recorded affecting static dirs,
	// which make cached search lists stale. Incremented after updatePath
	// finishes mutating dircache and rootFiles so readers observing a new
	// generation see all prior updates.
	staticGen atomic.Int64

	// searchLists caches a *searchList per (workspace root, -I dirs) key,
	// joined by NUL bytes, for the current staticGen generation.
	searchLists searchListCache

	// headersDirs holds the directories with a ":headers" entry in
	// InputDeps, so addDir looks up by dir instead of building
	// dir+":headers" per call (~17M string allocs per cache-cold
	// build). Read-only after ScanDeps.New, so no lock is needed.
	headersDirs map[string]struct{}
}

type dircache struct {
	// when ready is true, wait is already closed and other fields are
	// ready to use.
	ready atomic.Bool
	// wait waits for setting up other fields.
	wait chan struct{}

	// joinDir is the workspace-relative dir path for which joins caches
	// (include name -> local joined path). Immutable after creation.
	joinDir path.Path
	joins   readmap.Map[string, path.Path] // include name -> local joined path

	// initial holds the entries read by ReadDir. Populated once before
	// close(wait) and ready.Store(true), and strictly read-only afterward.
	initial map[string]struct{}

	// hasAdded and added record entries added later by update.
	// Writers store into added before setting hasAdded so readers observing
	// hasAdded == true see the entry.
	hasAdded atomic.Bool
	added    sync.Map // name -> struct{}

	symlinkTargets []string
	err            error
}

// has reports whether name is in the directory cache.
// Must only be called after dc is ready.
func (dc *dircache) has(name string) bool {
	if _, ok := dc.initial[name]; ok {
		return true
	}
	if !dc.hasAdded.Load() {
		return false
	}
	_, ok := dc.added.Load(name)
	return ok
}

// add records name in the directory cache and reports whether it was newly
// added (not already present in initial or added).
// Must only be called after dc is ready.
func (dc *dircache) add(name string) bool {
	if _, ok := dc.initial[name]; ok {
		return false
	}
	_, loaded := dc.added.LoadOrStore(name, struct{}{})
	dc.hasAdded.Store(true)
	return !loaded
}

const (
	// maxSearchLists caps the number of active *searchList entries cached
	// per staticGen generation.
	maxSearchLists = 4096
	// maxSearchListSeen caps the number of first-scan key hashes tracked per
	// staticGen generation.
	maxSearchListSeen = 16384
)

// searchListHashSeed hashes searchList keys for the first-scan admission set.
var searchListHashSeed = maphash.MakeSeed()

// searchListCache caches shared *searchList instances for the current
// staticGen generation. Keys are recorded by 64-bit hash on their first scan
// and promoted to a *searchList on their second scan, avoiding both full key
// string retention and per-list readmap allocations for one-off -I lists.
// Advancing staticGen clears all cached entries, and reaching maxSearchLists
// drops the remaining seen hashes immediately.
type searchListCache struct {
	mu      sync.RWMutex
	gen     int64
	entries map[string]*searchList
	seen    map[uint64]struct{}
}

// clearSearchLists drops cached search lists from generations older than gen.
func (fsys *filesystem) clearSearchLists(gen int64) {
	c := &fsys.searchLists
	c.mu.Lock()
	if c.gen < gen {
		c.entries = nil
		c.seen = nil
		c.gen = gen
	}
	c.mu.Unlock()
}

// isStatic reports whether no step writes to fullpath, because it is
// outside the build dir.
func (fsys *filesystem) isStatic(fullpath path.Path) bool {
	return fsys.buildPrefix != "" && !strings.HasPrefix(string(fullpath)+"/", fsys.buildPrefix)
}

// searchList is a list of -I dirs that scans share, with the positions of
// the static dirs that have an include's first path element.
type searchList struct {
	fs  *filesystem
	gen int64 // staticGen when the list was made
	// dynamic holds the positions of the dirs that scans check every
	// time: dirs in the build dir and framework dirs.
	dynamic []int
	dirs    []*dircache                // dircaches of the static dirs; nil if missing
	hits    readmap.Map[string, []int] // first element -> []int, ascending positions
}

// hitsOf returns the positions of the static dirs that have top.
func (sl *searchList) hitsOf(top string) []int {
	if hits, ok := sl.hits.Load(top); ok {
		return hits
	}
	var hits []int
	for i, dc := range sl.dirs {
		if dc == nil {
			continue
		}
		if dc.has(top) {
			hits = append(hits, i)
		}
	}
	if sl.fs.staticGen.Load() != sl.gen {
		return hits
	}
	actual, _ := sl.hits.LoadOrStore(strings.Clone(top), hits)
	return actual
}

// update updates filesystem modification by fi.
func (fsys *filesystem) update(ctx context.Context, fi *hashfs.FileInfo) {
	fsys.updatePath(ctx, fi.Path(), fi.IsDir())
}

// updatePath updates cached state after fname is created or modified.
func (fsys *filesystem) updatePath(ctx context.Context, fname path.Path, isDir bool) {
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "scandeps fs update",
			slog.String("path", string(fname)),
			slog.Bool("dir", isDir))
	}
	touchedStatic := fsys.isStatic(fname)
	var dname path.Path
	var base string
	if !isDir {
		fsys.forgetFile(fname)
		base = string(fname.Base())
		dname = fname.Dir()
	} else {
		dname = fname
	}
	// fix dircache
	for dname := dname; dname != "" && dname != "." && !strings.HasSuffix(string(dname), "/"); {
		v, ok := fsys.dircache.Load(dname)
		if !ok {
			base = string(dname.Base())
			dname = dname.Dir()
			continue
		}
		dc := v.(*dircache)
		select {
		case <-dc.wait:
		default:
			if debug {
				slog.LogAttrs(ctx, slog.LevelDebug, "update race with ReadDir", slog.String("path", string(fname)))
			}
			fsys.dircache.Delete(dname)
			if fsys.isStatic(dname) {
				touchedStatic = true
			}
			base = string(dname.Base())
			dname = dname.Dir()
			continue
		}
		if dc.err != nil {
			// negative cache?
			if debug {
				slog.LogAttrs(ctx, slog.LevelDebug, "update clear negative cache",
					slog.String("path", string(fname)),
					slog.Any("err", dc.err))
			}
			fsys.dircache.Delete(dname)
			if fsys.isStatic(dname) {
				touchedStatic = true
			}
			base = string(dname.Base())
			dname = dname.Dir()
			continue
		}
		if base != "" {
			if dc.add(base) && fsys.isStatic(dname) {
				touchedStatic = true
			}
		}
		base = string(dname.Base())
		dname = dname.Dir()
	}
	for dname != "" && dname != "." && !strings.HasSuffix(string(dname), "/") {
		if fsys.markDirExists(dname) {
			break
		}
		dname = dname.Dir()
	}
	// Advance staticGen after all dircache, file, and dir updates are visible
	// so any scan observing the new generation cannot cache stale dir entries,
	// then drop older-generation search lists immediately.
	if touchedStatic {
		fsys.clearSearchLists(fsys.staticGen.Add(1))
	}
}

// rootFiles holds the scan results of the files under one workspace root,
// by their paths relative to it.
type rootFiles struct {
	prefix string                                     // the root with a trailing slash, as FS notifies paths
	m      readmap.ShardedMap[path.Path, *scanResult] // relative path -> *scanResult; nil if not found
}

// filesUnder returns the shared scan result cache for workspaceRoot.
func (fsys *filesystem) filesUnder(workspaceRoot string) *rootFiles {
	if v, ok := fsys.files.Load(workspaceRoot); ok {
		return v.(*rootFiles)
	}
	prefix := string(path.New(workspaceRoot))
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	v, _ := fsys.files.LoadOrStore(workspaceRoot, &rootFiles{prefix: prefix})
	return v.(*rootFiles)
}

// forgetFile drops the scan result of fname, a full path.
func (fsys *filesystem) forgetFile(fname path.Path) {
	fsys.files.Range(func(_, v any) bool {
		rf := v.(*rootFiles)
		if rel, ok := strings.CutPrefix(string(fname), rf.prefix); ok {
			rf.m.Delete(path.FromClean(rel))
		}
		return true
	})
}

// dirState is whether a dir exists, as the filesystem knows.
type dirState uint8

const (
	dirUnknown dirState = iota
	dirExists
	dirMissing
)

// markDirExists records that dname, a full path, exists, and reports
// whether the filesystem knew it.
func (fsys *filesystem) markDirExists(dname path.Path) bool {
	if st, _ := fsys.dirs.Load(dname); st == dirExists {
		return true
	}
	fsys.dirs.Store(dname, dirExists)
	return false
}

// ReadDir returns the shared dircache of dname under workspaceRoot, once
// the dir has been read.
func (fsys *filesystem) ReadDir(ctx context.Context, workspaceRoot string, dname path.Path) (*dircache, error) {
	fullpath := path.JoinRoot(workspaceRoot, dname)

	// To avoid allocation of `dircache` in LoadOrStore, call Load first here.
	dv, loaded := fsys.dircache.Load(fullpath)
	if !loaded {
		dv, loaded = fsys.dircache.LoadOrStore(fullpath, &dircache{
			wait:    make(chan struct{}),
			joinDir: dname,
		})
	}

	dc := dv.(*dircache)
	if !loaded {
		go func() {
			debug := slog.Default().Enabled(ctx, slog.LevelDebug)
			if debug {
				slog.LogAttrs(ctx, slog.LevelDebug, "fsys readdir", slog.String("dir", string(dname)))
			}
			var dents []hashfs.DirEntry
			var visited []string
			var err error
			hfsys := fsys.hashfs.FileSystem(ctx, workspaceRoot)
			fi, err := hfsys.Stat(string(dname))
			if err == nil {
				if len(hfsys.Visited(fi)) > 1 {
					visited = hfsys.ExpandSymlinks(string(dname))
				}
				des, err := hfsys.ReadDir(string(dname))
				if err == nil {
					dents = make([]hashfs.DirEntry, 0, len(des))
					for _, de := range des {
						dents = append(dents, de.(hashfs.DirEntry))
					}
				}
			}
			dc.err = err
			dc.symlinkTargets = visited
			if len(dents) > 0 {
				m := make(map[string]struct{}, len(dents))
				for _, de := range dents {
					if debug {
						slog.LogAttrs(ctx, slog.LevelDebug, "dirent",
							slog.String("dir", string(fullpath)),
							slog.String("name", de.Name()))
					}
					m[fsys.pathIntern(de.Name())] = struct{}{}
				}
				dc.initial = m
			}
			walkName := fullpath
			for !strings.HasSuffix(string(walkName), "/") {
				if fsys.markDirExists(walkName) {
					break
				}
				walkName = walkName.Dir()
			}
			close(dc.wait)
			dc.ready.Store(true)
		}()
	}
	// skip to select to reduce lock contention in channels.
	if !dc.ready.Load() {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("readdirnames[wait]: %w", context.Cause(ctx))
		case <-dc.wait:
		}
	}
	if dc.err != nil {
		return nil, dc.err
	}
	return dc, nil
}

// internShard is one shard of a typed string interning table. The
// typed map avoids the per-access interface-boxing allocation a
// sync.Map would pay on the hot scandeps intern paths.
type internShard struct {
	mu sync.RWMutex
	m  map[string]string
}

// get returns the canonical interned string for v, storing it on first
// sight. clone controls whether v is cloned before storing; pass false
// for callers holding a stable Go string (e.g. filepath.Base/Dir).
func (s *internShard) get(v string, clone bool) string {
	s.mu.RLock()
	if existing, ok := s.m[v]; ok {
		s.mu.RUnlock()
		return existing
	}
	s.mu.RUnlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.m[v]; ok {
		return existing
	}
	if s.m == nil {
		s.m = make(map[string]string)
	}
	if clone {
		v = strings.Clone(v)
	}
	s.m[v] = v
	return v
}

func (fsys *filesystem) intern(v string) string {
	i := int(maphash.String(fsys.seed, v) % uint64(len(fsys.symtab)))
	return fsys.symtab[i].get(v, true)
}

func (fsys *filesystem) pathIntern(v string) string {
	i := int(maphash.String(fsys.seed, v) % uint64(len(fsys.pathtab)))
	return fsys.pathtab[i].get(v, false)
}

func (fsys *filesystem) getDir(workspaceRoot string, dname path.Path) (exist, ok bool) {
	st, _ := fsys.dirs.Load(path.JoinRoot(workspaceRoot, dname))
	return st == dirExists, st != dirUnknown
}

func (fsys *filesystem) setDir(workspaceRoot string, dname path.Path, exist bool) {
	st := dirMissing
	if exist {
		st = dirExists
	}
	fsys.dirs.Store(path.JoinRoot(workspaceRoot, dname), st)
}

// get returns the scan result of fname, relative to the root.
func (rf *rootFiles) get(fname path.Path) (*scanResult, bool) {
	return rf.m.Load(fname)
}

// set caches sr for fname and returns the shared winner; racing callers
// must adopt the return. sr == nil is a negative (not-found) entry: a real
// *scanResult wins over nil and nil never overwrites one, so a regular-file
// scan never adopts a nil and nil-derefs.
func (rf *rootFiles) set(fname path.Path, sr *scanResult) *scanResult {
	if sr == nil {
		actual, _ := rf.m.LoadOrStore(fname, nil)
		return actual
	}
	actual, loaded := rf.m.LoadOrStore(fname, sr)
	if !loaded || actual != nil {
		return actual
	}
	return rf.m.Update(fname, func(cur *scanResult, ok bool) (*scanResult, bool) {
		if ok && cur != nil {
			return cur, false
		}
		return sr, true
	})
}

type hmapresult struct {
	mu sync.Mutex
	// done indicates if it has already been computed or not.
	done bool
	// ok indicates if the hmap was successfully parsed or not.
	ok bool
	// hmap entries: include -> file path.
	m map[string]string
}

// getHmap returns hmap and success flag.
// If the same hamp has been computed, the results are returned from cache.
func (fsys *filesystem) getHmap(ctx context.Context, workspaceRoot string, fname path.Path) (map[string]string, bool) {
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "check hmap", slog.String("path", string(fname)))
	}
	v, _ := fsys.hmaps.LoadOrStore(path.JoinRoot(workspaceRoot, fname), new(hmapresult))
	hr := v.(*hmapresult)
	hr.mu.Lock()
	defer hr.mu.Unlock()
	defer func() { hr.done = true }()
	if hr.done {
		if debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "reuse cached hmap",
				slog.String("path", string(fname)),
				slog.Bool("ok", hr.ok))
		}
		return hr.m, hr.ok
	}
	buf, err := fsys.hashfs.ReadFile(ctx, workspaceRoot, fname)
	if err != nil {
		slog.WarnContext(ctx, "missing hmap", "path", string(fname), "err", err)
		return nil, false
	}
	m, err := ParseHeaderMap(ctx, buf)
	if err != nil {
		slog.WarnContext(ctx, "failed to parse hmap", "path", string(fname), "err", err)
		return nil, false
	}
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "parsed hmap",
			slog.String("path", string(fname)),
			slog.Int("bytes", len(buf)),
			slog.Any("entries", m))
	}
	hr.m = m
	hr.ok = true
	return hr.m, hr.ok
}

func (fsys *filesystem) readFile(ctx context.Context, root string, fname path.Path) ([]byte, []string, error) {
	hfsys := fsys.hashfs.FileSystem(ctx, root)
	fi, err := hfsys.StatMtime(string(fname))
	if err != nil {
		return nil, nil, err
	}
	var visited []string
	if len(hfsys.VisitedPaths(fi)) > 1 {
		visited = hfsys.ExpandSymlinks(string(fname))
	}
	buf, err := hfsys.ReadFile(string(fname))
	if err != nil {
		return nil, nil, err
	}
	return buf, visited, nil
}

func (fsys *filesystem) statFollowSymlink(ctx context.Context, root string, fname path.Path) (hashfs.FileInfo, error) {
	hfsys := fsys.hashfs.FileSystem(ctx, root)
	fi, err := hfsys.StatMtime(string(fname))
	if err != nil {
		return hashfs.FileInfo{}, err
	}
	return fi.(hashfs.FileInfo), err
}
