// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"testing"
	"testing/fstest"
	"time"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

// readDirFailFS wraps an fs.FS and forces ReadDir on a specific path to fail, simulating a mid-walk failure.
type readDirFailFS struct {
	inner    fs.FS
	failOn   string
	failWith error
}

func (f readDirFailFS) Open(name string) (fs.File, error) { return f.inner.Open(name) }

func (f readDirFailFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if name == f.failOn {
		return nil, f.failWith
	}
	return fs.ReadDir(f.inner, name)
}

func (f readDirFailFS) Stat(name string) (fs.FileInfo, error) { return fs.Stat(f.inner, name) }

// TestDirEffectiveMtime_WalkErrorSurfaces verifies dirEffectiveMtime surfaces (does not swallow) an error when the walk fails partway through.
func TestDirEffectiveMtime_WalkErrorSurfaces(t *testing.T) {
	now := time.Now()
	inner := fstest.MapFS{
		"testdir":           {Mode: fs.ModeDir | 0755, ModTime: now},
		"testdir/a.txt":     {Data: []byte("a"), ModTime: now},
		"testdir/sub":       {Mode: fs.ModeDir | 0755, ModTime: now},
		"testdir/sub/b.txt": {Data: []byte("b"), ModTime: now},
	}
	wantErr := errors.New("simulated readdir failure")
	fsys := readDirFailFS{inner: inner, failOn: "testdir/sub", failWith: wantErr}

	_, err := dirEffectiveMtime(fsys, "testdir")
	if err == nil {
		t.Fatal("dirEffectiveMtime: nil err; want walk error surfaced, not swallowed")
	}
	if !errors.Is(err, wantErr) {
		t.Errorf("dirEffectiveMtime err=%v; want wraps %v", err, wantErr)
	}
}

// TestTargetMap_StoreIfMissing verifies that StoreIfMissing populates missing
// keys without overwriting a producer's newer Store entry, including across
// trailing-slash directory key normalization (b/590907111).
func TestTargetMap_StoreIfMissing(t *testing.T) {
	var tm targetMap
	oldTime := time.Now().Add(-1 * time.Hour).Truncate(time.Second)
	newTime := oldTime.Add(10 * time.Minute)

	stale := targetState{mtime: oldTime, changed: false}
	fresh := targetState{mtime: newTime, changed: true}

	// Empty key: StoreIfMissing inserts the initial entry.
	tm.StoreIfMissing("out/siso/gen/a.h", stale)
	got, ok := tm.Load("out/siso/gen/a.h")
	if !ok || got != stale {
		t.Fatalf("Load(a.h) after StoreIfMissing = %+v, %t; want %+v, true", got, ok, stale)
	}

	// Producer Store overwrites an earlier StoreIfMissing entry.
	tm.Store("out/siso/gen/a.h", fresh)
	got, ok = tm.Load("out/siso/gen/a.h")
	if !ok || got != fresh {
		t.Fatalf("Load(a.h) after Store = %+v, %t; want %+v, true", got, ok, fresh)
	}

	// Concurrent consumer's StoreIfMissing must not overwrite the producer's
	// newer Store entry (neither with an older mtime nor with a dirtyErr).
	tm.StoreIfMissing("out/siso/gen/a.h", stale)
	tm.StoreIfMissing("out/siso/gen/a.h", targetState{dirtyErr: fs.ErrNotExist})
	got, ok = tm.Load("out/siso/gen/a.h")
	if !ok || got != fresh {
		t.Errorf("Load(a.h) after StoreIfMissing on existing key = %+v, %t; want %+v, true", got, ok, fresh)
	}

	// Directory targets normalize trailing slashes so Store("dir/") and
	// StoreIfMissing("dir") share the same key.
	tm.Store("out/siso/gen/dir/", fresh)
	tm.StoreIfMissing("out/siso/gen/dir", stale)
	got, ok = tm.Load("out/siso/gen/dir/")
	if !ok || got != fresh {
		t.Errorf("Load(dir/) after StoreIfMissing(dir) = %+v, %t; want %+v, true", got, ok, fresh)
	}
}

func TestInputState_SymlinkTargetMapIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink not available on windows")
	}
	ctx := t.Context()

	setup := func(t *testing.T) *Builder {
		t.Helper()
		ws := t.TempDir()
		target := t.TempDir()
		if err := os.WriteFile(filepath.Join(target, "a.txt"), []byte("ok"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(ws, "linkdir")); err != nil {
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
		return &Builder{
			hashFS: hfs,
			path:   NewPath(ws, "out/siso"),
		}
	}

	t.Run("nondir_then_dir", func(t *testing.T) {
		b := setup(t)
		if _, _, err := inputState(ctx, b, path.Path("linkdir")); err != nil {
			t.Fatalf("inputState(linkdir) = %v; want nil", err)
		}
		if _, _, err := inputState(ctx, b, path.Path("linkdir/")); err == nil {
			t.Fatalf("inputState(linkdir/) after inputState(linkdir) = nil; want symlink error")
		}
	})

	t.Run("dir_then_nondir", func(t *testing.T) {
		b := setup(t)
		if _, _, err := inputState(ctx, b, path.Path("linkdir/")); err == nil {
			t.Fatalf("inputState(linkdir/) = nil; want symlink error")
		}
		if _, _, err := inputState(ctx, b, path.Path("linkdir")); err != nil {
			t.Fatalf("inputState(linkdir) after inputState(linkdir/) = %v; want nil", err)
		}
	})
}

func TestDirEffectiveMtime(t *testing.T) {
	root := t.TempDir()

	dir := filepath.Join(root, "testdir")
	subdir := filepath.Join(dir, "sub")
	err := os.MkdirAll(subdir, 0755)
	if err != nil {
		t.Fatal(err)
	}

	baseTime := time.Now().Truncate(time.Second)
	files := map[string]time.Time{
		"a.txt":     baseTime.Add(-2 * time.Second),
		"b.txt":     baseTime.Add(-1 * time.Second),
		"sub/c.txt": baseTime, // newest file
	}
	for name, mtime := range files {
		p := filepath.Join(dir, name)
		err := os.WriteFile(p, []byte("content"), 0644)
		if err != nil {
			t.Fatal(err)
		}
		err = os.Chtimes(p, mtime, mtime)
		if err != nil {
			t.Fatal(err)
		}
	}

	// Pin the dir mtimes older than every file so the result is driven by the
	// newest file, not the wall-clock mtime MkdirAll stamped on the dirs.
	oldDir := baseTime.Add(-time.Hour)
	for _, d := range []string{subdir, dir} {
		if err := os.Chtimes(d, oldDir, oldDir); err != nil {
			t.Fatal(err)
		}
	}

	got, err := dirEffectiveMtime(os.DirFS(root), "testdir")
	if err != nil {
		t.Fatalf("dirEffectiveMtime: %v", err)
	}

	// The newest file (sub/c.txt) is at baseTime and the directories are
	// older, so the effective mtime must equal baseTime exactly.
	if !got.Equal(baseTime) {
		t.Errorf("dirEffectiveMtime = %v, want %v (newest file mtime)", got, baseTime)
	}
}

func TestDirEffectiveMtime_Empty(t *testing.T) {
	root := t.TempDir()

	dir := filepath.Join(root, "emptydir")
	err := os.MkdirAll(dir, 0755)
	if err != nil {
		t.Fatal(err)
	}
	// Pin the dir's mtime so the assertion checks an exact value, not just "not zero".
	want := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(dir, want, want); err != nil {
		t.Fatal(err)
	}

	got, err := dirEffectiveMtime(os.DirFS(root), "emptydir")
	if err != nil {
		t.Fatalf("dirEffectiveMtime: %v", err)
	}

	// An empty dir has no members, so the effective mtime is the dir's own.
	if !got.Equal(want) {
		t.Errorf("dirEffectiveMtime = %v, want %v (the dir's own mtime)", got, want)
	}
}

func TestDirEffectiveMtime_NestedUpdate(t *testing.T) {
	root := t.TempDir()

	dir := filepath.Join(root, "testdir")
	subdir := filepath.Join(dir, "a", "b")
	err := os.MkdirAll(subdir, 0755)
	if err != nil {
		t.Fatal(err)
	}

	oldTime := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	deepFile := filepath.Join(subdir, "deep.txt")
	err = os.WriteFile(deepFile, []byte("deep"), 0644)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{deepFile, subdir, filepath.Join(dir, "a"), dir} {
		err = os.Chtimes(p, oldTime, oldTime)
		if err != nil {
			t.Fatal(err)
		}
	}

	mtime1, err := dirEffectiveMtime(os.DirFS(root), "testdir")
	if err != nil {
		t.Fatalf("dirEffectiveMtime: %v", err)
	}

	newTime := time.Now().Truncate(time.Second)
	err = os.WriteFile(deepFile, []byte("updated"), 0644)
	if err != nil {
		t.Fatal(err)
	}
	err = os.Chtimes(deepFile, newTime, newTime)
	if err != nil {
		t.Fatal(err)
	}

	mtime2, err := dirEffectiveMtime(os.DirFS(root), "testdir")
	if err != nil {
		t.Fatalf("dirEffectiveMtime: %v", err)
	}

	if !mtime2.After(mtime1) {
		t.Errorf("mtime after update (%v) should be after mtime before update (%v)", mtime2, mtime1)
	}
}

func TestDirEffectiveMtime_FileDeletion(t *testing.T) {
	root := t.TempDir()

	dir := filepath.Join(root, "testdir")
	err := os.MkdirAll(dir, 0755)
	if err != nil {
		t.Fatal(err)
	}

	oldTime := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	file := filepath.Join(dir, "a.txt")
	err = os.WriteFile(file, []byte("content"), 0644)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{file, dir} {
		err = os.Chtimes(p, oldTime, oldTime)
		if err != nil {
			t.Fatal(err)
		}
	}

	mtime1, err := dirEffectiveMtime(os.DirFS(root), "testdir")
	if err != nil {
		t.Fatalf("dirEffectiveMtime: %v", err)
	}

	// Deleting a file updates the parent directory's mtime.
	err = os.Remove(file)
	if err != nil {
		t.Fatal(err)
	}

	mtime2, err := dirEffectiveMtime(os.DirFS(root), "testdir")
	if err != nil {
		t.Fatalf("dirEffectiveMtime: %v", err)
	}

	if !mtime2.After(mtime1) {
		t.Errorf("mtime after deletion (%v) should be after mtime before deletion (%v)", mtime2, mtime1)
	}
}

func TestDirEffectiveMtime_HashFSDeletion(t *testing.T) {
	for _, tc := range []struct {
		name      string
		deleted   string
		removeAll bool
	}{
		{name: "root_file", deleted: "testdir/a.txt"},
		{name: "subdir_file", deleted: "testdir/sub/b.txt"},
		{name: "deep_file", deleted: "testdir/a/b/c.txt"},
		{name: "nested_subdir", deleted: "testdir/a/b", removeAll: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			old := time.Now().Add(-10 * time.Second).Truncate(time.Second)
			for _, name := range []string{"testdir/a.txt", "testdir/sub/b.txt", "testdir/a/b/c.txt"} {
				p := filepath.Join(root, name)
				if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte("content"), 0644); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{
				"testdir/a.txt",
				"testdir/sub/b.txt",
				"testdir/a/b/c.txt",
				"testdir/a/b",
				"testdir/a",
				"testdir/sub",
				"testdir",
			} {
				if err := os.Chtimes(filepath.Join(root, name), old, old); err != nil {
					t.Fatal(err)
				}
			}
			hfs, err := hashfs.New(ctx, hashfs.Option{})
			if err != nil {
				t.Fatal(err)
			}
			defer hfs.Close(ctx)
			fsys := hfs.FileSystem(ctx, root)
			first, err := dirEffectiveMtime(fsys, "testdir")
			if err != nil {
				t.Fatal(err)
			}
			if !first.Equal(old) {
				t.Fatalf("dirEffectiveMtime before deletion = %v; want %v", first, old)
			}

			delPath := filepath.Join(root, tc.deleted)
			if tc.removeAll {
				if err := os.RemoveAll(delPath); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Remove(delPath); err != nil {
					t.Fatal(err)
				}
			}
			got, err := dirEffectiveMtime(fsys, "testdir")
			if err != nil {
				t.Fatal(err)
			}
			if !got.After(first) {
				t.Errorf("dirEffectiveMtime after deletion = %v; want after %v", got, first)
			}
		})
	}

	t.Run("intermediate_symlink_parent", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink not available on windows")
		}
		ctx := t.Context()
		root := t.TempDir()
		old := time.Now().Add(-10 * time.Second).Truncate(time.Second)
		p := filepath.Join(root, "real", "testdir", "sub", "b.txt")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("content"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("real", filepath.Join(root, "link")); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{
			"real/testdir/sub/b.txt",
			"real/testdir/sub",
			"real/testdir",
			"real",
		} {
			if err := os.Chtimes(filepath.Join(root, name), old, old); err != nil {
				t.Fatal(err)
			}
		}
		hfs, err := hashfs.New(ctx, hashfs.Option{})
		if err != nil {
			t.Fatal(err)
		}
		defer hfs.Close(ctx)
		fsys := hfs.FileSystem(ctx, root)
		first, err := dirEffectiveMtime(fsys, "link/testdir")
		if err != nil {
			t.Fatal(err)
		}
		if !first.Equal(old) {
			t.Fatalf("dirEffectiveMtime before deletion = %v; want %v", first, old)
		}

		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		got, err := dirEffectiveMtime(fsys, "link/testdir")
		if err != nil {
			t.Fatal(err)
		}
		if !got.After(first) {
			t.Errorf("dirEffectiveMtime after deletion = %v; want after %v", got, first)
		}
	})
}

func TestDirEffectiveMtime_DotRoot(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	newer := old.Add(30 * time.Minute)
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(sub, "a.txt")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(f, newer, newer); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{sub, root} {
		if err := os.Chtimes(d, old, old); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("os_dirfs", func(t *testing.T) {
		got, err := dirEffectiveMtime(os.DirFS(root), ".")
		if err != nil {
			t.Fatalf("dirEffectiveMtime(os.DirFS, .) = %v; want nil", err)
		}
		if !got.Equal(newer) {
			t.Errorf("dirEffectiveMtime(os.DirFS, .) = %v; want %v", got, newer)
		}
	})

	t.Run("hashfs", func(t *testing.T) {
		hfs, err := hashfs.New(ctx, hashfs.Option{})
		if err != nil {
			t.Fatal(err)
		}
		defer hfs.Close(ctx)
		got, err := dirEffectiveMtime(hfs.FileSystem(ctx, root), ".")
		if err != nil {
			t.Fatalf("dirEffectiveMtime(hashfs, .) = %v; want nil", err)
		}
		if !got.Equal(newer) {
			t.Errorf("dirEffectiveMtime(hashfs, .) = %v; want %v", got, newer)
		}
	})
}

// TestDirEffectiveMtime_HashFSVirtualSubdir verifies that dirEffectiveMtime
// succeeds when a HashFS directory contains a virtual intermediate
// subdirectory (created by storeNewIntermediateDir) that does not exist on
// local disk.
func TestDirEffectiveMtime_HashFSVirtualSubdir(t *testing.T) {
	setupDir := func(t *testing.T) (string, time.Time) {
		t.Helper()
		root := t.TempDir()
		old := time.Now().Add(-time.Hour).Truncate(time.Second)
		genDir := filepath.Join(root, "out", "gen")
		if err := os.MkdirAll(genDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(genDir, old, old); err != nil {
			t.Fatal(err)
		}
		return root, old
	}

	newHashFS := func(t *testing.T, ctx context.Context) *hashfs.HashFS {
		t.Helper()
		hfs, err := hashfs.New(ctx, hashfs.Option{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := hfs.Close(context.WithoutCancel(ctx)); err != nil {
				t.Errorf("hfs.Close: %v", err)
			}
		})
		return hfs
	}

	assertVirtualWalk := func(t *testing.T, ctx context.Context, hfs *hashfs.HashFS, root string, old, minExpected time.Time) {
		t.Helper()
		if _, err := os.Lstat(filepath.Join(root, "out", "gen", "sub")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("os.Lstat(out/gen/sub) err = %v; want fs.ErrNotExist", err)
		}
		got, err := dirEffectiveMtime(hfs.FileSystem(ctx, root), "out/gen")
		if err != nil {
			t.Fatalf("dirEffectiveMtime(out/gen) = %v; want nil", err)
		}
		if !got.After(old) || got.Before(minExpected) {
			t.Errorf("dirEffectiveMtime(out/gen) = %v; want > %v and >= %v", got, old, minExpected)
		}
	}

	fileTime := time.Now().Add(-time.Minute).Truncate(time.Second)

	t.Run("unflushed_writefile", func(t *testing.T) {
		ctx := t.Context()
		root, old := setupDir(t)
		hfs := newHashFS(t, ctx)
		if err := hfs.WriteFile(ctx, root, "out/gen/sub/a.txt", []byte("a"), false, fileTime, nil, nil); err != nil {
			t.Fatal(err)
		}
		assertVirtualWalk(t, ctx, hfs, root, old, fileTime)
	})

	t.Run("unflushed_copy", func(t *testing.T) {
		ctx := t.Context()
		root, old := setupDir(t)
		if err := os.WriteFile(filepath.Join(root, "src.txt"), []byte("src"), 0o644); err != nil {
			t.Fatal(err)
		}
		hfs := newHashFS(t, ctx)
		if err := hfs.Copy(ctx, root, "src.txt", "out/gen/sub/a.txt", fileTime, nil, nil); err != nil {
			t.Fatal(err)
		}
		assertVirtualWalk(t, ctx, hfs, root, old, fileTime)
	})

	t.Run("unflushed_symlink", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink not available on windows")
		}
		ctx := t.Context()
		root, old := setupDir(t)
		hfs := newHashFS(t, ctx)
		if err := hfs.Symlink(ctx, root, "target.txt", "out/gen/sub/link", fileTime, nil, nil); err != nil {
			t.Fatal(err)
		}
		assertVirtualWalk(t, ctx, hfs, root, old, fileTime)
	})

	t.Run("remote_bwob_and_state_reload", func(t *testing.T) {
		ctx := t.Context()
		root, old := setupDir(t)
		hfs := newHashFS(t, ctx)
		content := []byte("remote")
		actionDigest := blob.FromBytes(digest.SHA256, "action", []byte("action")).Digest()
		err := hfs.Update(ctx, root, []hashfs.UpdateEntry{{
			Name: "out/gen/sub/remote.txt",
			Entry: &merkletree.Entry{
				Name: "out/gen/sub/remote.txt",
				Data: blob.FromBytes(digest.SHA256, "out/gen/sub/remote.txt", content),
			},
			Size:        int64(len(content)),
			Mode:        0o644,
			ModTime:     fileTime,
			UpdatedTime: fileTime,
			CmdHash:     []byte("cmd"),
			Action:      actionDigest,
		}})
		if err != nil {
			t.Fatal(err)
		}
		assertVirtualWalk(t, ctx, hfs, root, old, fileTime)

		state := hfs.State(ctx)
		hfs2 := newHashFS(t, ctx)
		if err := hfs2.SetState(ctx, state); err != nil {
			t.Fatal(err)
		}
		if err := hfs2.WaitReady(ctx); err != nil {
			t.Fatal(err)
		}
		assertVirtualWalk(t, ctx, hfs2, root, old, fileTime)
	})
}

func TestDirEffectiveMtime_NonExistent(t *testing.T) {
	root := t.TempDir()

	_, err := dirEffectiveMtime(os.DirFS(root), "nonexistent")
	if err == nil {
		t.Fatal("dirEffectiveMtime should return error for non-existent directory")
	}
}

func TestDirEffectiveMtime_SymlinkRootRejected(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink not available on windows")
	}
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "linkdir")); err != nil {
		t.Fatal(err)
	}

	t.Run("os_dirfs", func(t *testing.T) {
		if _, err := dirEffectiveMtime(os.DirFS(root), "linkdir"); err == nil {
			t.Fatal("dirEffectiveMtime(os.DirFS, linkdir) = nil; want error rejecting symlink root")
		}
	})

	t.Run("hashfs", func(t *testing.T) {
		hfs, err := hashfs.New(ctx, hashfs.Option{})
		if err != nil {
			t.Fatal(err)
		}
		defer hfs.Close(ctx)
		if _, err := dirEffectiveMtime(hfs.FileSystem(ctx, root), "linkdir"); err == nil {
			t.Fatal("dirEffectiveMtime(hashfs, linkdir) = nil; want error rejecting symlink root")
		}
	})
}

// mapTree builds a synthetic directory tree with n regular files spread
// across dirsPer subdirectories, each file with a distinct mtime.
func mapTree(n, dirsPer int, base time.Time) fstest.MapFS {
	fsys := fstest.MapFS{"root": &fstest.MapFile{Mode: fs.ModeDir | 0755, ModTime: base}}
	for i := range n {
		dirPath := fmt.Sprintf("root/sub%04d", i%dirsPer)
		if _, ok := fsys[dirPath]; !ok {
			fsys[dirPath] = &fstest.MapFile{Mode: fs.ModeDir | 0755, ModTime: base}
		}
		fsys[fmt.Sprintf("%s/f%07d.txt", dirPath, i)] = &fstest.MapFile{
			Data:    []byte("x"),
			ModTime: base.Add(time.Duration(i) * time.Millisecond),
		}
	}
	return fsys
}

// BenchmarkDirEffectiveMtime measures how the per-directory tree walk scales with file count, guarding the directory-target up-to-date path against regressions.
func BenchmarkDirEffectiveMtime(b *testing.B) {
	base := time.Now()
	for _, n := range []int{1_000, 10_000, 100_000} {
		fsys := mapTree(n, 200, base)
		b.Run(fmt.Sprintf("files=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := dirEffectiveMtime(fsys, "root"); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkTargetMapStore stores the states of distinct targets, and
// reports the heap objects and scannable bytes that the map keeps per
// target.
func BenchmarkTargetMapStore(b *testing.B) {
	const n = 100000
	targets := make([]string, n)
	for i := range targets {
		targets[i] = fmt.Sprintf("out/soong/.intermediates/dir%d/file%d.o", i%1000, i)
	}
	now := time.Now()
	fill := func() *targetMap {
		m := new(targetMap)
		for _, target := range targets {
			m.Store(target, targetState{mtime: now})
		}
		return m
	}
	objects, scan := liveHeap(func() any { return fill() })
	b.ReportAllocs()
	for b.Loop() {
		fill()
	}
	b.ReportMetric(objects/n, "objects/target")
	b.ReportMetric(scan/n, "scanB/target")
}

// liveHeap returns the number of heap objects and of scannable heap
// bytes that the value returned by f keeps alive. Call it before other
// allocations of the benchmark: the runtime's count of small pointer-free
// objects lags when their spans are reused.
func liveHeap(f func() any) (objects, scanBytes float64) {
	read := func() (uint64, uint64) {
		s := []metrics.Sample{{Name: "/gc/heap/objects:objects"}, {Name: "/gc/scan/heap:bytes"}}
		metrics.Read(s)
		return s[0].Value.Uint64(), s[1].Value.Uint64()
	}
	runtime.GC()
	o0, b0 := read()
	v := f()
	runtime.GC()
	o1, b1 := read()
	runtime.KeepAlive(v)
	return float64(o1) - float64(o0), float64(b1) - float64(b0)
}
