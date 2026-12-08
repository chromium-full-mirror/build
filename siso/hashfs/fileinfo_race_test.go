// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs_test

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
)

func newTestHashFS(t *testing.T, opt hashfs.Option) (string, *hashfs.HashFS) {
	t.Helper()
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := hashfs.New(ctx, opt)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if err := hfs.Close(context.WithoutCancel(ctx)); err != nil {
			t.Errorf("hfs.Close: %v", err)
		}
	})
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	return dir, hfs
}

func TestFileInfoAccessorsDoNotBlockDuringReadDir(t *testing.T) {
	ctx := t.Context()
	inIgnore := make(chan struct{})
	release := make(chan struct{})
	var armed atomic.Bool
	var once sync.Once
	dir, hfs := newTestHashFS(t, hashfs.Option{
		Ignore: func(ctx context.Context, fname string) bool {
			if armed.Load() {
				once.Do(func() {
					close(inIgnore)
					select {
					case <-release:
					case <-ctx.Done():
					}
				})
			}
			return false
		},
	})

	d := path.New("d")
	if err := os.MkdirAll(filepath.Join(dir, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "d/a"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	fi, err := hfs.Stat(ctx, dir, d)
	if err != nil {
		t.Fatalf("Stat(%q): %v", d, err)
	}

	armed.Store(true)
	readDirDone := make(chan struct{})
	var readDirErr error
	go func() {
		defer close(readDirDone)
		_, readDirErr = hfs.ReadDir(ctx, dir, d)
	}()

	select {
	case <-inIgnore:
	case <-readDirDone:
		t.Fatalf("ReadDir returned before invoking Ignore (err=%v)", readDirErr)
	}
	released := false
	defer func() {
		if !released {
			close(release)
			<-readDirDone
		}
	}()

	// Verify FileInfo metadata accessors return without blocking while ReadDir
	// holds directory.updateMu inside updateDir.
	_ = fi.ModTime()
	_ = fi.UpdatedTime()
	_ = fi.IsChanged()
	_ = fi.IsDir()
	_ = fi.Mode()
	_ = fi.CmdHash()
	_ = fi.EdgeHash()
	_ = fi.Action()
	_ = fi.Sys()
	// Cached lookups must not block on updateDir holding directory.updateMu.
	sfi, err := hfs.StatIfExists(ctx, dir, d)
	if err != nil {
		t.Fatalf("StatIfExists(%q): %v", d, err)
	}
	if !sfi.IsDir() {
		t.Errorf("StatIfExists(%q).IsDir() = false; want true", d)
	}
	// RawEntries reads e.mu.RLock via e.digest() and must not block on updateDir.
	if _, err := hfs.RawEntries(ctx, dir, []path.Path{d}); err != nil {
		t.Fatalf("RawEntries(%q): %v", d, err)
	}

	close(release)
	released = true
	<-readDirDone
	if readDirErr != nil {
		t.Fatalf("ReadDir(%q): %v", d, readDirErr)
	}
}
