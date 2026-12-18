// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.chromium.org/build/siso/path"
)

// TestStatCachedDirStale checks that Stat doesn't answer from a cached
// directory after the tree changes under it.
func TestStatCachedDirStale(t *testing.T) {
	ctx := t.Context()
	setup := func(t *testing.T, files map[string]string, symlinks map[string]string) (*HashFS, string) {
		t.Helper()
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		dir = filepath.ToSlash(dir)
		for name, content := range files {
			fname := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(fname), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(fname, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		for name, target := range symlinks {
			if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		}
		hfs, err := New(ctx, Option{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { hfs.Close(ctx) })
		return hfs, dir
	}
	// statSize stats fname twice, because only a stat that finds the
	// directory in hashfs caches it. It uses StatMtime, so that no digest
	// computation fails on a stale entry and hides it.
	statSize := func(t *testing.T, hfs *HashFS, root string, fname path.Path, want int64) {
		t.Helper()
		for range 2 {
			fi, err := hfs.StatMtime(ctx, root, fname)
			if err != nil {
				t.Fatalf("StatMtime(%q, %q) = _, %v; want nil", root, fname, err)
			}
			if fi.Size() != want {
				t.Fatalf("StatMtime(%q, %q) = size %d; want %d", root, fname, fi.Size(), want)
			}
		}
	}
	retarget := func(t *testing.T, hfs *HashFS, dir, link, target string) {
		t.Helper()
		if err := os.Remove(filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
		if err := hfs.Symlink(ctx, dir, target, path.Path(link), time.Now(), nil, nil); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("RemoveAll", func(t *testing.T) {
		hfs, dir := setup(t, map[string]string{"a/b/x.h": "x"}, nil)
		statSize(t, hfs, dir, "a/b/x.h", 1)
		key, _ := dirKeyOf(dir, "a/b/x.h")
		if _, ok := hfs.dirs.Load(key); !ok {
			t.Fatalf("dirs.Load(%+v) = false; want cached entry before RemoveAll", key)
		}
		if err := hfs.RemoveAll(ctx, dir, "a/b"); err != nil {
			t.Fatal(err)
		}
		if _, err := hfs.StatMtime(ctx, dir, "a/b/x.h"); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("StatMtime(a/b/x.h) after RemoveAll(a/b) = %v; want %v", err, fs.ErrNotExist)
		}
		if _, ok := hfs.dirs.Load(key); ok {
			t.Errorf("dirs.Load(%+v) = true after detached hit; want deleted", key)
		}
	})

	t.Run("ResetDirOutput", func(t *testing.T) {
		hfs, dir := setup(t, map[string]string{"out/d/x.h": "x"}, nil)
		statSize(t, hfs, dir, "out/d/x.h", 1)
		if err := hfs.ResetDirOutput(ctx, dir, "out/d"); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "out/d"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "out/d/x.h"), []byte("xx"), 0o644); err != nil {
			t.Fatal(err)
		}
		statSize(t, hfs, dir, "out/d/x.h", 2)
	})

	t.Run("file_replaces_dir", func(t *testing.T) {
		hfs, dir := setup(t, map[string]string{"a/b/x.h": "x"}, nil)
		statSize(t, hfs, dir, "a/b/x.h", 1)
		if err := hfs.WriteFile(ctx, dir, "a/b", []byte("b"), false, time.Now(), nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := hfs.StatMtime(ctx, dir, "a/b/x.h"); err == nil {
			t.Errorf("StatMtime(a/b/x.h) after WriteFile(a/b) = nil error; want an error")
		}
	})

	t.Run("ancestor_dir_replaced_by_symlink", func(t *testing.T) {
		hfs, dir := setup(t, map[string]string{"a/b/x.h": "x", "other/b/x.h": "xx"}, nil)
		statSize(t, hfs, dir, "a/b/x.h", 1)
		if err := os.RemoveAll(filepath.Join(dir, "a")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("other", filepath.Join(dir, "a")); err != nil {
			t.Fatal(err)
		}
		if err := hfs.Symlink(ctx, dir, "other", "a", time.Now(), nil, nil); err != nil {
			t.Fatal(err)
		}
		statSize(t, hfs, dir, "a/b/x.h", 2)
	})

	t.Run("Refresh", func(t *testing.T) {
		hfs, dir := setup(t, map[string]string{"a/x.h": "x"}, nil)
		statSize(t, hfs, dir, "a/x.h", 1)
		if err := hfs.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		if err := hfs.WriteFile(ctx, dir, "a/x.h", []byte("xx"), false, time.Now(), nil, nil); err != nil {
			t.Fatal(err)
		}
		statSize(t, hfs, dir, "a/x.h", 2)
	})

	t.Run("symlink_retargeted", func(t *testing.T) {
		hfs, dir := setup(t, map[string]string{"d1/x.h": "x", "d2/x.h": "xx"}, map[string]string{"link": "d1"})
		statSize(t, hfs, dir, "link/x.h", 1)
		retarget(t, hfs, dir, "link", "d2")
		statSize(t, hfs, dir, "link/x.h", 2)
	})

	t.Run("root_through_symlink_retargeted", func(t *testing.T) {
		hfs, dir := setup(t, map[string]string{"d1/src/x.h": "x", "d2/src/x.h": "xx"}, map[string]string{"link": "d1"})
		root := filepath.ToSlash(filepath.Join(dir, "link", "src"))
		statSize(t, hfs, root, "x.h", 1)
		retarget(t, hfs, dir, "link", "d2")
		statSize(t, hfs, root, "x.h", 2)
	})
}
