// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package scandeps

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"os"
	"path/filepath"
	"runtime"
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
	fv.reset(fsys, dir, nil, nil)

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

	if _, _, err := fsys.ReadDir(ctx, root, dname); !errors.Is(err, context.Canceled) {
		t.Errorf("ReadDir before the directory is read: err=%v; want %v", err, context.Canceled)
	}
	close(dc.wait)
	dc.ready.Store(true)
	m, _, err := fsys.ReadDir(ctx, root, dname)
	if m != &dc.m || err != nil {
		t.Errorf("ReadDir after the directory is read: %p, %v; want %p, nil", m, err, &dc.m)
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

// TestSetFileNegativeDoesNotWinOverRegular: setFile caches nil for not-found
// paths. A regular-file scan that adopts the shared pointer must not get a
// previously-cached nil, which would nil-deref in scanFile.
func TestSetFileNegativeDoesNotWinOverRegular(t *testing.T) {
	fsys := &filesystem{}
	const root, fname = "/work", "out/gen/header.h"
	// A not-found / non-regular scan caches a negative entry first.
	fsys.setFile(root, fname, nil)
	// A later scan stats the file as regular and adopts the shared pointer.
	got := fsys.setFile(root, fname, &scanResult{})
	if got == nil {
		t.Fatal("setFile returned nil after a negative entry was cached; scanFile would nil-deref on sr.mu.Lock()")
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
	fv.reset(fsys, root, nil, nil)
	fv.addDir(ctx, "d0", noSearchPath)
	fv.addDir(ctx, "d1", noSearchPath)
	if fv.dirEnts(0) == nil || fv.dirEnts(1) == nil {
		t.Fatalf("before reset: dirEnts(0)=%v dirEnts(1)=%v; want non-nil", fv.dirEnts(0), fv.dirEnts(1))
	}
	capBefore := cap(fv.ents)

	fv.reset(fsys, root, nil, nil)
	if got := fv.pt.Index("unread"); got != 0 {
		t.Fatalf("pt.Index(unread)=%d; want 0", got)
	}
	fv.addDir(ctx, "d1", noSearchPath)
	if cap(fv.ents) != capBefore {
		t.Errorf("cap(ents)=%d; want reused cap %d", cap(fv.ents), capBefore)
	}
	if fv.dirEnts(0) != nil {
		t.Errorf("dirEnts(0)=%v after reset; want nil", fv.dirEnts(0))
	}
	if fv.dirEnts(1) == nil {
		t.Errorf("dirEnts(1)=nil; want non-nil")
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
	if _, _, err := fsys.ReadDir(ctx, dir, ""); err != nil {
		b.Fatal(err)
	}
	for _, d := range dirs {
		if _, _, err := fsys.ReadDir(ctx, dir, d); err != nil {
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
		if _, _, err := fsys.ReadDir(ctx, dir, dirs[0]); err != nil {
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
								if _, _, err := fsys.ReadDir(ctx, dir, d); err != nil {
									b.Error(err)
									return
								}
							}
							return
						}
						i := int(workerID.Add(1))
						for pb.Next() {
							if _, _, err := fsys.ReadDir(ctx, dir, dc.dirs[i%len(dc.dirs)]); err != nil {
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
