// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package scandeps

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
)

// TestScanFileDoesNotCacheContextCancel: a scan canceled while waiting on
// CPPScanSema must not store the context error on the shared scanResult and
// mark it done, or other scans adopt it and miss the header's deps.
func TestScanFileDoesNotCacheContextCancel(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	fsys := &filesystem{hashfs: hfs, seed: maphash.MakeSeed()}
	if err := os.WriteFile(filepath.Join(dir, "h.h"), []byte("#include <stdio.h>\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := hfs.Stat(ctx, dir, "h.h"); err != nil {
		t.Fatal(err)
	}
	fv := &fsview{
		pt:      NewPathTable(),
		visited: map[path.Path]bool{},
		dirs:    map[path.Path]bool{},
		files:   map[path.Path]*scanResult{},
	}
	fv.reset(ctx, fsys, dir, nil, nil)

	// Acquire CPPScanSema's full capacity so scanFile blocks in WaitAcquire;
	// canceling then makes CPPScanSema.Do return Canceled.
	var releases []func(error)
	for range CPPScanSema.Capacity() {
		_, rel, err := CPPScanSema.WaitAcquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, rel)
	}

	cctx, cancel := context.WithCancel(ctx)
	type result struct {
		sr  *scanResult
		err error
	}
	ch := make(chan result, 1)
	go func() {
		sr, err := fv.scanFile(cctx, "h.h")
		ch <- result{sr, err}
	}()
	// Wait until scanFile parks in WaitAcquire (one waiter) instead of sleeping.
	deadline := time.Now().Add(5 * time.Second)
	for CPPScanSema.NumWaits() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("scanFile never reached CPPScanSema")
		}
		runtime.Gosched()
	}
	cancel()
	got := <-ch
	for _, rel := range releases {
		rel(nil)
	}

	if got.sr == nil {
		t.Fatalf("scanFile returned nil sr (err=%v); did not reach the CPPScan stage", got.err)
	}
	got.sr.mu.Lock()
	done, srErr := got.sr.done, got.sr.err
	got.sr.mu.Unlock()
	if done && errors.Is(srErr, context.Canceled) {
		t.Fatal("scanFile cached a context-canceled error in the shared scanResult; later scans would treat the header as failed and miss deps")
	}
}

func TestReadDirCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	const root = "/work"
	dname := path.New("out/gen")
	fsys := &filesystem{}
	dc := &dircache{wait: make(chan struct{})}
	fsys.dircache.Store(path.JoinRoot(root, dname), dc)

	if _, err := fsys.ReadDir(ctx, root, dname); !errors.Is(err, context.Canceled) {
		t.Errorf("ReadDir before the directory is read: err=%v; want %v", err, context.Canceled)
	}
	close(dc.wait)
	dc.ready.Store(true)
	got, err := fsys.ReadDir(ctx, root, dname)
	if got != dc || err != nil {
		t.Errorf("ReadDir after the directory is read: %p, %v; want %p, nil", got, err, dc)
	}
}

func TestFilesystemUpdate(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}

	fsys := &filesystem{
		hashfs: hashFS,
		seed:   maphash.MakeSeed(),
	}
	hashFS.Notify(fsys.update)

	done := make(chan struct{})
	go func() {
		err := hashFS.Mkdir(ctx, dir, path.New("out/siso/gen"), nil, nil)
		if err != nil {
			t.Errorf("hashFS.Mkdir(ctx, %q, %q)=%v; want nil err", dir, "out/siso/gen", err)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatalf("too slow hashFS.Mkdir")
	}
}

// TestSetFileNegativeDoesNotWinOverRegular: set caches nil for not-found
// paths. A regular-file scan that adopts the shared pointer must not get a
// previously-cached nil, which would nil-deref in scanFile.
func TestSetFileNegativeDoesNotWinOverRegular(t *testing.T) {
	fsys := &filesystem{}
	const root, fname = "/work", "out/gen/header.h"
	rf := fsys.filesUnder(root)
	// A not-found / non-regular scan caches a negative entry first.
	rf.set(fname, nil)
	// A later scan stats the file as regular and adopts the shared pointer.
	want := &scanResult{}
	got := rf.set(fname, want)
	if got != want {
		t.Fatalf("set returned %p after a negative entry was cached; want %p", got, want)
	}
	// A subsequent negative entry must not overwrite the regular entry.
	if got := rf.set(fname, nil); got != want {
		t.Fatalf("set(nil) returned %p; want existing %p", got, want)
	}
}

// TestUpdateForgetsFile checks that an update of a file's full path drops
// the scan result cached for its path relative to the workspace root.
func TestUpdateForgetsFile(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		root   string
		update path.Path
	}{
		{root: "/work", update: "/work/out/gen/header.h"},
		{root: "/work/", update: "/work/out/gen/header.h"},
		{root: "/", update: "/out/gen/header.h"},
		{root: "", update: "out/gen/header.h"},
	} {
		fsys := &filesystem{}
		const fname = "out/gen/header.h"
		fsys.filesUnder(tc.root).set(fname, &scanResult{})
		fsys.filesUnder(tc.root).set("out/gen/other.h", &scanResult{})
		fsys.updatePath(ctx, tc.update, false)
		if _, ok := fsys.filesUnder(tc.root).get(fname); ok {
			t.Errorf("root %q: get(%q) after update: found, want forgotten", tc.root, fname)
		}
		if _, ok := fsys.filesUnder(tc.root).get("out/gen/other.h"); !ok {
			t.Errorf("root %q: get(%q) after another file's update: forgotten, want found", tc.root, "out/gen/other.h")
		}
	}
}

func TestDirState(t *testing.T) {
	fsys := &filesystem{}
	const root = "/work"
	const dir path.Path = "out/gen"

	if exist, ok := fsys.getDir(root, dir); exist || ok {
		t.Fatalf("getDir on empty map = %t, %t; want false, false", exist, ok)
	}
	fsys.setDir(root, dir, false)
	if exist, ok := fsys.getDir(root, dir); exist || !ok {
		t.Fatalf("getDir after setDir(false) = %t, %t; want false, true", exist, ok)
	}
	if existed := fsys.markDirExists(path.JoinRoot(root, dir)); existed {
		t.Fatalf("markDirExists after missing = true; want false")
	}
	if existed := fsys.markDirExists(path.JoinRoot(root, dir)); !existed {
		t.Fatalf("markDirExists second call = false; want true")
	}
	if exist, ok := fsys.getDir(root, dir); !exist || !ok {
		t.Fatalf("getDir after markDirExists = %t, %t; want true, true", exist, ok)
	}
}

// TestUseSearchListAbortsOnStaticGenChange checks that if a static dir
// updates between snapshotting staticGen before addDir and calling
// useSearchList, the stale snapshot is not published into searchLists.
func TestUseSearchListAbortsOnStaticGenChange(t *testing.T) {
	ctx := t.Context()
	const root = "/work"
	const dir path.Path = "include"

	dcMissing := &dircache{wait: make(chan struct{}), err: fs.ErrNotExist}
	close(dcMissing.wait)
	dcMissing.ready.Store(true)

	fsys := &filesystem{buildPrefix: "/work/out/siso/"}
	fsys.dircache.Store(path.JoinRoot(root, dir), dcMissing)

	fv1 := &fsview{
		pt:      NewPathTable(),
		visited: map[path.Path]bool{},
		dirs:    map[path.Path]bool{},
		files:   map[path.Path]*scanResult{},
	}
	fv1.reset(ctx, fsys, root, nil, nil)
	gen1 := fsys.staticGen.Load()
	fv1.addDir(ctx, dir, includeSearchPath)

	// Simulate an update to the static dir before fv1 calls useSearchList.
	fsys.updatePath(ctx, path.JoinRoot(root, "include/late.h"), false)
	fv1.useSearchList(ctx, gen1)
	if fv1.list != nil {
		t.Fatalf("fv1.list = %v after staticGen advanced; want nil", fv1.list)
	}

	// Populate the dir and verify subsequent scans record a sentinel on the
	// first scan, promote to a searchList on the second scan, and see late.h.
	dcReady := &dircache{
		wait:    make(chan struct{}),
		initial: map[string]struct{}{"late.h": {}},
	}
	close(dcReady.wait)
	dcReady.ready.Store(true)
	fsys.dircache.Store(path.JoinRoot(root, dir), dcReady)

	newFV := func() *fsview {
		fv := &fsview{
			pt:      NewPathTable(),
			visited: map[path.Path]bool{},
			dirs:    map[path.Path]bool{},
			files:   map[path.Path]*scanResult{},
		}
		fv.reset(ctx, fsys, root, nil, nil)
		return fv
	}

	gen2 := fsys.staticGen.Load()
	fv2 := newFV()
	fv2.addDir(ctx, dir, includeSearchPath)
	fv2.useSearchList(ctx, gen2)
	if fv2.list != nil {
		t.Fatalf("first scan fv2.list = %v; want nil (seen hash only)", fv2.list)
	}
	if len(fsys.searchLists.entries) != 0 || len(fsys.searchLists.seen) != 1 {
		t.Fatalf("after first scan: entries=%d seen=%d; want 0, 1", len(fsys.searchLists.entries), len(fsys.searchLists.seen))
	}

	fv3 := newFV()
	fv3.addDir(ctx, dir, includeSearchPath)
	fv3.useSearchList(ctx, gen2)
	if fv3.list == nil {
		t.Fatal("second scan fv3.list = nil; want non-nil searchList")
	}
	if len(fsys.searchLists.entries) != 1 || len(fsys.searchLists.seen) != 0 {
		t.Fatalf("after second scan: entries=%d seen=%d; want 1, 0", len(fsys.searchLists.entries), len(fsys.searchLists.seen))
	}
	if hits := fv3.list.hitsOf("late.h"); !slices.Equal(hits, []int{0}) {
		t.Errorf("hitsOf(late.h) = %v; want [0]", hits)
	}

	// Third scan reuses the same searchList pointer.
	fv4 := newFV()
	fv4.addDir(ctx, dir, includeSearchPath)
	fv4.useSearchList(ctx, gen2)
	if fv4.list != fv3.list {
		t.Errorf("third scan fv4.list = %p; want %p", fv4.list, fv3.list)
	}

	// Advancing staticGen clears cached search lists immediately.
	fsys.updatePath(ctx, path.JoinRoot(root, "include/another.h"), false)
	if len(fsys.searchLists.entries) != 0 || len(fsys.searchLists.seen) != 0 {
		t.Errorf("after staticGen rollover: entries=%d seen=%d; want 0, 0", len(fsys.searchLists.entries), len(fsys.searchLists.seen))
	}
}

// TestUseSearchListSkipsAllDynamicAndRespectsCap verifies that degenerate
// all-dynamic search paths (including BaseDir == "." where buildPrefix equals
// the workspace root) are never cached, and that active lists stop at maxSearchLists.
func TestUseSearchListSkipsAllDynamicAndRespectsCap(t *testing.T) {
	ctx := t.Context()
	const root = "/work"
	makeDC := func() *dircache {
		dc := &dircache{wait: make(chan struct{}), initial: map[string]struct{}{"a.h": {}}}
		close(dc.wait)
		dc.ready.Store(true)
		return dc
	}
	newFV := func(fsys *filesystem) *fsview {
		fv := &fsview{
			pt:      NewPathTable(),
			visited: map[path.Path]bool{},
			dirs:    map[path.Path]bool{},
			files:   map[path.Path]*scanResult{},
		}
		fv.reset(ctx, fsys, root, nil, nil)
		return fv
	}

	// BuildDir == workspace root (Android/Soong BaseDir "."): skip without caching.
	fsysRootBuild := &filesystem{buildPrefix: "/work/"}
	fsysRootBuild.dircache.Store(path.JoinRoot(root, "inc"), makeDC())
	for range 3 {
		fv := newFV(fsysRootBuild)
		fv.addDir(ctx, "inc", includeSearchPath)
		fv.useSearchList(ctx, fsysRootBuild.staticGen.Load())
		if fv.list != nil {
			t.Fatalf("root buildDir: fv.list = %v; want nil", fv.list)
		}
	}
	if len(fsysRootBuild.searchLists.entries) != 0 || len(fsysRootBuild.searchLists.seen) != 0 {
		t.Errorf("root buildDir: cached entries=%d seen=%d; want 0, 0", len(fsysRootBuild.searchLists.entries), len(fsysRootBuild.searchLists.seen))
	}

	// All -I dirs under buildPrefix: skip without recording a seen hash.
	fsysOutBuild := &filesystem{buildPrefix: "/work/out/siso/"}
	fsysOutBuild.dircache.Store(path.JoinRoot(root, "out/siso/gen"), makeDC())
	for range 3 {
		fv := newFV(fsysOutBuild)
		fv.addDir(ctx, "out/siso/gen", includeSearchPath)
		fv.useSearchList(ctx, fsysOutBuild.staticGen.Load())
		if fv.list != nil {
			t.Fatalf("all-dynamic: fv.list = %v; want nil", fv.list)
		}
	}
	if len(fsysOutBuild.searchLists.entries) != 0 || len(fsysOutBuild.searchLists.seen) != 0 {
		t.Errorf("all-dynamic: cached entries=%d seen=%d; want 0, 0", len(fsysOutBuild.searchLists.entries), len(fsysOutBuild.searchLists.seen))
	}

	// Active cap: once entries reaches maxSearchLists, new keys are neither
	// promoted nor added to seen.
	fsysOutBuild.dircache.Store(path.JoinRoot(root, "inc"), makeDC())
	fsysOutBuild.searchLists.entries = make(map[string]*searchList, maxSearchLists)
	for i := range maxSearchLists {
		fsysOutBuild.searchLists.entries[fmt.Sprintf("k%d", i)] = &searchList{}
	}
	for range 3 {
		fv := newFV(fsysOutBuild)
		fv.addDir(ctx, "inc", includeSearchPath)
		fv.useSearchList(ctx, fsysOutBuild.staticGen.Load())
		if fv.list != nil {
			t.Fatalf("at cap: fv.list = %v; want nil", fv.list)
		}
	}
	if len(fsysOutBuild.searchLists.entries) != maxSearchLists || len(fsysOutBuild.searchLists.seen) != 0 {
		t.Errorf("at cap: entries=%d seen=%d; want %d, 0", len(fsysOutBuild.searchLists.entries), len(fsysOutBuild.searchLists.seen), maxSearchLists)
	}
}

func TestPathJoinLocalMatchesReference(t *testing.T) {
	refJoin := func(dir path.Path, fname string) (path.Path, bool) {
		var incpath path.Path
		if dir == "" || dir == "." {
			incpath = path.New(fname)
		} else {
			incpath = path.New(string(dir) + "/" + fname)
		}
		return incpath, filepath.IsLocal(string(incpath))
	}

	dirs := []path.Path{
		"",
		".",
		"..",
		"a",
		"a/b",
		"out/siso/gen",
		".hidden",
		"../outside",
		"/abs/dir",
		"a//b",
		"a/b/",
	}
	fnames := []string{
		"",
		".",
		"..",
		"foo.h",
		"bar/baz.h",
		".hidden.h",
		"..dots.h",
		"a/.hidden/b.h",
		"./foo.h",
		"../foo.h",
		"../../foo.h",
		"../../../foo.h",
		"a/../b.h",
		"a/./b.h",
		"a//b.h",
		"/abs.h",
		"foo/",
		"a/.",
		"a/..",
		`a\b.h`,
	}

	for _, dir := range dirs {
		for _, fname := range fnames {
			gotPath, gotLocal := pathJoinLocal(dir, fname)
			wantPath, wantLocal := refJoin(dir, fname)
			if gotPath != wantPath || gotLocal != wantLocal {
				t.Errorf("pathJoinLocal(%q, %q) = (%q, %t); want (%q, %t)",
					dir, fname, gotPath, gotLocal, wantPath, wantLocal)
			}
		}
	}
}

func TestJoinCached(t *testing.T) {
	dc := &dircache{joinDir: "out/gen"}

	// First call populates dc.joins; subsequent calls return the cached result.
	gotPath, gotLocal := joinCached(dc, "out/gen", "sub/foo.h")
	if gotPath != "out/gen/sub/foo.h" || !gotLocal {
		t.Fatalf("joinCached = (%q, %t); want (%q, true)", gotPath, gotLocal, "out/gen/sub/foo.h")
	}

	// Non-local paths return local=false and are not stored in dc.joins.
	gotPath, gotLocal = joinCached(dc, "out/gen", "../../../escape.h")
	if gotPath != "../escape.h" || gotLocal {
		t.Fatalf("joinCached escape = (%q, %t); want (%q, false)", gotPath, gotLocal, "../escape.h")
	}
	if _, ok := dc.joins.Load("../../../escape.h"); ok {
		t.Errorf("dc.joins unexpectedly cached non-local path")
	}

	// A mismatched dir (e.g. from another workspace root sharing dc) must not
	// read or pollute dc.joins.
	gotPath, gotLocal = joinCached(dc, "gen", "sub/foo.h")
	if gotPath != "gen/sub/foo.h" || !gotLocal {
		t.Fatalf("joinCached mismatched dir = (%q, %t); want (%q, true)", gotPath, gotLocal, "gen/sub/foo.h")
	}
	gotPath, gotLocal = joinCached(dc, "out/gen", "sub/foo.h")
	if gotPath != "out/gen/sub/foo.h" || !gotLocal {
		t.Fatalf("joinCached after mismatch = (%q, %t); want (%q, true)", gotPath, gotLocal, "out/gen/sub/foo.h")
	}

	// Warm hits and root-dir clean joins must not allocate.
	if allocs := testing.AllocsPerRun(100, func() {
		p, ok := joinCached(dc, "out/gen", "sub/foo.h")
		if p != "out/gen/sub/foo.h" || !ok {
			t.Fatal("unexpected cached join")
		}
		p, ok = joinCached(nil, "", "sub/foo.h")
		if p != "sub/foo.h" || !ok {
			t.Fatal("unexpected root join")
		}
		p, ok = joinCached(nil, ".", "sub/foo.h")
		if p != "sub/foo.h" || !ok {
			t.Fatal("unexpected dot join")
		}
	}); allocs != 0 {
		t.Errorf("joinCached warm hit / root join allocs = %v; want 0", allocs)
	}
}

func TestDirEntsResetReusedCapacity(t *testing.T) {
	ctx := t.Context()
	const root = "/work"
	makeDC := func() *dircache {
		dc := &dircache{wait: make(chan struct{})}
		close(dc.wait)
		dc.ready.Store(true)
		return dc
	}
	fsys := &filesystem{}
	fsys.dircache.Store(path.JoinRoot(root, "d0"), makeDC())
	fsys.dircache.Store(path.JoinRoot(root, "d1"), makeDC())

	fv := &fsview{
		pt:      NewPathTable(),
		visited: map[path.Path]bool{},
		dirs:    map[path.Path]bool{},
		files:   map[path.Path]*scanResult{},
	}
	fv.reset(ctx, fsys, root, nil, nil)
	fv.addDir(ctx, "d0", noSearchPath)
	fv.addDir(ctx, "d1", noSearchPath)
	if fv.dirCache(0) == nil || fv.dirCache(1) == nil {
		t.Fatalf("before reset: dirCache(0)=%v dirCache(1)=%v; want non-nil", fv.dirCache(0), fv.dirCache(1))
	}
	capBefore := cap(fv.read)

	fv.reset(ctx, fsys, root, nil, nil)
	if got := fv.pt.Index("unread"); got != 0 {
		t.Fatalf("pt.Index(unread)=%d; want 0", got)
	}
	fv.addDir(ctx, "d1", noSearchPath)
	if cap(fv.read) != capBefore {
		t.Errorf("cap(read)=%d; want reused cap %d", cap(fv.read), capBefore)
	}
	if fv.dirCache(0) != nil {
		t.Errorf("dirCache(0)=%v after reset; want nil", fv.dirCache(0))
	}
	if fv.dirCache(1) == nil {
		t.Errorf("dirCache(1)=nil; want non-nil")
	}
}

func TestVisitDirCacheHit(t *testing.T) {
	ctx := t.Context()
	const root = "/work"
	const dir path.Path = "link_dir"
	const target path.Path = "real_dir"

	dotDC := &dircache{
		wait: make(chan struct{}),
		initial: map[string]struct{}{
			string(dir):    {},
			string(target): {},
		},
	}
	close(dotDC.wait)
	dotDC.ready.Store(true)

	dc := &dircache{
		wait:           make(chan struct{}),
		symlinkTargets: []string{string(target)},
	}
	close(dc.wait)
	dc.ready.Store(true)

	fsys := &filesystem{}
	fsys.dircache.Store(path.JoinRoot(root, "."), dotDC)
	fsys.dircache.Store(path.JoinRoot(root, dir), dc)

	fv := &fsview{
		pt:      NewPathTable(),
		visited: map[path.Path]bool{},
		dirs:    map[path.Path]bool{},
		files:   map[path.Path]*scanResult{},
	}
	fv.reset(ctx, fsys, root, nil, nil)
	fv.addDir(ctx, ".", noSearchPath)
	fv.addDir(ctx, dir, noSearchPath)

	// Mark dir and target not found through get (like including a dir as a
	// header) so fsview's visited/order invariants stay intact.
	fv.files[dir] = nil
	fv.files[target] = nil
	dot := dirRef{path: ".", idx: fv.pt.Index(".")}
	if _, _, err := fv.get(ctx, dot, string(dir)); err == nil {
		t.Fatalf("get(%q)=nil; want error", dir)
	}
	if _, _, err := fv.get(ctx, dot, string(target)); err == nil {
		t.Fatalf("get(%q)=nil; want error", target)
	}

	// Drop fs so visitDir would panic if it called fs.ReadDir again.
	fv.fs = nil

	fv.visitDir(ctx, dirRef{path: dir, idx: fv.pt.Index(string(dir))})
	if !fv.visited[dir] {
		t.Errorf("visited[%q]=false; want true", dir)
	}
	if !fv.visited[target] {
		t.Errorf("visited[%q]=false; want true", target)
	}
	want := []path.Path{".", dir, target}
	if got := fv.results(); !slices.Equal(got, want) {
		t.Errorf("results()=%q; want %q", got, want)
	}
}

func TestVisitDirMissRetryAfterError(t *testing.T) {
	ctx := t.Context()
	const root = "/work"
	const dir path.Path = "late_dir"
	const target path.Path = "late_real"

	dcErr := &dircache{wait: make(chan struct{}), err: fs.ErrNotExist}
	close(dcErr.wait)
	dcErr.ready.Store(true)

	fsys := &filesystem{}
	fsys.dircache.Store(path.JoinRoot(root, dir), dcErr)

	fv := &fsview{
		pt:      NewPathTable(),
		visited: map[path.Path]bool{},
		dirs:    map[path.Path]bool{},
		files:   map[path.Path]*scanResult{},
	}
	fv.reset(ctx, fsys, root, nil, nil)

	d := dirRef{path: dir, idx: fv.pt.Index(string(dir))}
	fv.visitDir(ctx, d)
	if fv.dirCache(d.idx) != nil {
		t.Fatalf("dirCache after error=%v; want nil", fv.dirCache(d.idx))
	}
	if fv.visited[dir] {
		t.Errorf("visited[%q]=true after error; want false", dir)
	}

	dcOK := &dircache{
		wait:           make(chan struct{}),
		symlinkTargets: []string{string(target)},
	}
	close(dcOK.wait)
	dcOK.ready.Store(true)
	fsys.dircache.Store(path.JoinRoot(root, dir), dcOK)

	fv.visitDir(ctx, d)
	if got := fv.dirCache(d.idx); got != dcOK {
		t.Errorf("dirCache after retry=%p; want %p", got, dcOK)
	}
	if !fv.visited[dir] || !fv.visited[target] {
		t.Errorf("visited[%q]=%t visited[%q]=%t; want both true", dir, fv.visited[dir], target, fv.visited[target])
	}
}

func TestDircacheInitialAndAdded(t *testing.T) {
	dc := &dircache{
		wait: make(chan struct{}),
		initial: map[string]struct{}{
			"a.h": {},
			"b.h": {},
		},
	}
	close(dc.wait)
	dc.ready.Store(true)

	// Initial entries are found without touching added.
	if !dc.has("a.h") || !dc.has("b.h") {
		t.Fatalf("has(initial) = false; want true")
	}
	if dc.has("c.h") {
		t.Fatalf("has(c.h) before add = true; want false")
	}
	if dc.hasAdded.Load() {
		t.Fatalf("hasAdded before add = true; want false")
	}

	// Adding an already-initial entry returns false and keeps hasAdded false.
	if dc.add("a.h") {
		t.Fatalf("add(a.h) = true; want false")
	}
	if dc.hasAdded.Load() {
		t.Fatalf("hasAdded after add(initial) = true; want false")
	}

	// Adding a new entry returns true once, then false on duplicate add.
	if !dc.add("c.h") {
		t.Fatalf("add(c.h) = false; want true")
	}
	if !dc.has("c.h") {
		t.Fatalf("has(c.h) after add = false; want true")
	}
	if dc.add("c.h") {
		t.Fatalf("duplicate add(c.h) = true; want false")
	}
}

func TestDircacheConcurrent(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "init.h"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := hfs.Close(context.WithoutCancel(ctx)); err != nil {
			t.Errorf("hfs.Close: %v", err)
		}
	})
	fsys := &filesystem{hashfs: hfs, seed: maphash.MakeSeed()}
	hfs.Notify(fsys.update)

	dc, err := fsys.ReadDir(ctx, dir, ".")
	if err != nil {
		t.Fatal(err)
	}
	if !dc.has("init.h") {
		t.Fatal("ReadDir missing init.h")
	}

	// Concurrently read initial and added names while adding new names.
	const n = 200
	var addedCount [n]atomic.Int32
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range n {
				name := fmt.Sprintf("gen%d.h", i)
				if g%2 == 0 {
					if dc.add(name) {
						addedCount[i].Add(1)
					}
					if !dc.has(name) {
						t.Errorf("has(%s) after add = false; want true", name)
					}
				} else {
					if !dc.has("init.h") {
						t.Errorf("has(init.h) = false; want true")
					}
					_ = dc.has(name)
				}
			}
		})
	}
	wg.Wait()
	for i := range n {
		if got := addedCount[i].Load(); got != 1 {
			t.Errorf("gen%d.h reported added %d times; want 1", i, got)
		}
		if !dc.has(fmt.Sprintf("gen%d.h", i)) {
			t.Errorf("gen%d.h missing after concurrent adds", i)
		}
	}
}

func setupReadDirBench(b *testing.B) (*filesystem, string, []path.Path) {
	b.Helper()
	ctx := b.Context()
	dir := tempDir(b)

	const numDirs = 64
	dirs := make([]path.Path, numDirs)
	for i := range numDirs {
		d := fmt.Sprintf("inc%02d", i)
		full := filepath.Join(dir, d)
		if err := os.MkdirAll(full, 0755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(full, "h.h"), nil, 0644); err != nil {
			b.Fatal(err)
		}
		dirs[i] = path.FromClean(d)
	}

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := hfs.Close(context.WithoutCancel(ctx)); err != nil {
			b.Errorf("hfs.Close: %v", err)
		}
	})
	fsys := &filesystem{
		hashfs: hfs,
		seed:   maphash.MakeSeed(),
	}

	// Warm up dircache so every measured call hits the cached ready path.
	if _, err := fsys.ReadDir(ctx, dir, ""); err != nil {
		b.Fatal(err)
	}
	for _, d := range dirs {
		if _, err := fsys.ReadDir(ctx, dir, d); err != nil {
			b.Fatal(err)
		}
	}
	return fsys, dir, dirs
}

func BenchmarkReadDirSerial(b *testing.B) {
	fsys, dir, dirs := setupReadDirBench(b)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := fsys.ReadDir(ctx, dir, dirs[0]); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkReadDirParallel measures concurrent cached filesystem.ReadDir calls
// across directory access patterns (workspace root "" bypasses path.JoinRoot's
// sharded RWMutex, same_dir hits one subdir, multi_dir cycles across 64 dirs)
// and context sharing modes (shared_ctx models concurrent scandeps workers
// sharing the build context; per_worker_ctx isolates contention to dircache).
func BenchmarkReadDirParallel(b *testing.B) {
	fsys, dir, dirs := setupReadDirBench(b)
	dirCases := []struct {
		name string
		dirs []path.Path
	}{
		{name: "root", dirs: []path.Path{""}},
		{name: "same_dir", dirs: dirs[:1]},
		{name: "multi_dir", dirs: dirs},
	}
	ctxCases := []struct {
		name      string
		perWorker bool
	}{
		{name: "shared_ctx", perWorker: false},
		{name: "per_worker_ctx", perWorker: true},
	}
	for _, dc := range dirCases {
		b.Run(dc.name, func(b *testing.B) {
			for _, cc := range ctxCases {
				b.Run(cc.name, func(b *testing.B) {
					var workerID atomic.Int64
					b.ReportAllocs()
					b.ResetTimer()
					b.RunParallel(func(pb *testing.PB) {
						ctx := b.Context()
						if cc.perWorker {
							var cancel context.CancelFunc
							ctx, cancel = context.WithCancel(ctx)
							defer cancel()
						}
						if len(dc.dirs) == 1 {
							d := dc.dirs[0]
							for pb.Next() {
								if _, err := fsys.ReadDir(ctx, dir, d); err != nil {
									b.Error(err)
									return
								}
							}
							return
						}
						i := int(workerID.Add(1))
						for pb.Next() {
							if _, err := fsys.ReadDir(ctx, dir, dc.dirs[i%len(dc.dirs)]); err != nil {
								b.Error(err)
								return
							}
							i++
						}
					})
				})
			}
		})
	}
}
