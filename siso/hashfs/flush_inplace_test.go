// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"go.chromium.org/build/siso/hashfs/osfs"
	"go.chromium.org/build/siso/path"
)

// TestFlush_WriteFileInPlace checks content, mode, mtime, and stale-file
// replacement when flushing files written by WriteFileInPlace or WriteFile.
func TestFlush_WriteFileInPlace(t *testing.T) {
	const name = "gen/out.rsp"
	const content = "new content"
	mtime := time.Unix(1000000000, 0)

	// Derive the expected permission bits from os.WriteFile so the test
	// respects the process umask on Unix and Windows's default mode.
	ref := filepath.Join(t.TempDir(), "ref")
	if err := os.WriteFile(ref, nil, 0644); err != nil {
		t.Fatal(err)
	}
	refInfo, err := os.Lstat(ref)
	if err != nil {
		t.Fatal(err)
	}
	wantMode := refInfo.Mode().Perm()

	for _, tc := range []struct {
		name    string
		inPlace bool
		// onDisk is the existing file on disk, if any.
		onDisk string
		// hardlink makes the existing file a hardlink.
		hardlink bool
		// wantWErrs is the expected write-error count (CreateFile ErrExist fallback).
		wantWErrs int64
	}{
		{name: "in_place_absent", inPlace: true},
		{name: "in_place_stale_file", inPlace: true, onDisk: "stale", wantWErrs: 1},
		{name: "in_place_stale_hardlink", inPlace: true, onDisk: "stale", hardlink: true, wantWErrs: 1},
		{name: "atomic_absent"},
		{name: "atomic_stale_file", onDisk: "stale"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.hardlink && runtime.GOOS == "windows" {
				t.Skip("no hardlink test on windows")
			}
			ctx := t.Context()
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			fname := filepath.Join(root, name)
			if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
				t.Fatal(err)
			}
			other := filepath.Join(root, "other")
			var oldFI os.FileInfo
			if tc.onDisk != "" {
				if err := os.WriteFile(fname, []byte(tc.onDisk), 0644); err != nil {
					t.Fatal(err)
				}
				oldFI = statFile(t, fname)
				if tc.hardlink {
					if err := os.Link(fname, other); err != nil {
						t.Fatal(err)
					}
				}
			}
			hfs, err := New(ctx, Option{})
			if err != nil {
				t.Fatal(err)
			}
			write := hfs.WriteFile
			if tc.inPlace {
				write = hfs.WriteFileInPlace
			}
			if err := write(ctx, root, path.Path(name), []byte(content), false, mtime, nil, nil); err != nil {
				t.Fatal(err)
			}
			before := hfs.OS.Stats()
			err = hfs.Flush(ctx, root, []path.Path{path.Path(name)})
			after := hfs.OS.Stats()
			if cerr := hfs.Close(context.WithoutCancel(ctx)); cerr != nil {
				t.Errorf("Close=%v", cerr)
			}
			if err != nil {
				t.Fatalf("Flush=%v", err)
			}
			if gotWErrs := after.WErrs - before.WErrs; gotWErrs != tc.wantWErrs {
				t.Errorf("WErrs=%d, want %d", gotWErrs, tc.wantWErrs)
			}
			buf, err := os.ReadFile(fname)
			if err != nil || string(buf) != content {
				t.Errorf("content=%q, %v; want %q", buf, err, content)
			}
			fi, err := os.Lstat(fname)
			if err != nil {
				t.Fatal(err)
			}
			if !fi.ModTime().Equal(mtime) {
				t.Errorf("mtime=%v; want %v", fi.ModTime(), mtime)
			}
			if fi.Mode().Perm() != wantMode {
				t.Errorf("mode=%v; want %v", fi.Mode().Perm(), wantMode)
			}
			if oldFI != nil && os.SameFile(oldFI, statFile(t, fname)) {
				t.Errorf("expected stale file to be replaced atomically, got same file")
			}
			entries, err := os.ReadDir(filepath.Dir(fname))
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 || entries[0].Name() != filepath.Base(name) {
				t.Errorf("unexpected dir entries: %v", entries)
			}
			if tc.hardlink {
				buf, err := os.ReadFile(other)
				if err != nil || string(buf) != tc.onDisk {
					t.Errorf("other link content=%q, %v; want %q unchanged", buf, err, tc.onDisk)
				}
			}
		})
	}
}

// statFile returns FileInfo via (*os.File).Stat rather than os.Lstat so that
// on Windows the file ID is populated eagerly instead of lazily reopening the
// path inside os.SameFile (which would read a replacement file after Flush).
func statFile(t *testing.T, fname string) os.FileInfo {
	t.Helper()
	f, err := os.Open(fname)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := f.Stat()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		t.Fatal(err)
	}
	return fi
}

func flushAbsentOps(t *testing.T, inPlace bool) int64 {
	t.Helper()
	const name = "gen/out.rsp"
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "gen"), 0755); err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cerr := hfs.Close(context.WithoutCancel(ctx)); cerr != nil {
			t.Errorf("Close=%v", cerr)
		}
	}()
	write := hfs.WriteFile
	if inPlace {
		write = hfs.WriteFileInPlace
	}
	if err := write(ctx, root, name, []byte("new content"), false, time.Unix(1000000000, 0), nil, nil); err != nil {
		t.Fatal(err)
	}
	before := hfs.OS.Stats()
	if err := hfs.Flush(ctx, root, []path.Path{name}); err != nil {
		t.Fatalf("Flush=%v", err)
	}
	return hfs.OS.Stats().Ops - before.Ops
}

func TestFlush_WriteFileInPlace_SkipsRenameWhenAbsent(t *testing.T) {
	inPlaceOps := flushAbsentOps(t, true)
	atomicOps := flushAbsentOps(t, false)
	if atomicOps != inPlaceOps+1 {
		t.Errorf("atomic Ops=%d, in-place Ops=%d; want atomic = in-place + 1 (Rename)", atomicOps, inPlaceOps)
	}
}

func TestOSFSCreateFile(t *testing.T) {
	ctx := t.Context()
	ofs := osfs.New(ctx, "test", osfs.Option{})
	dir := t.TempDir()
	fname := filepath.Join(dir, "f")
	if err := ofs.CreateFile(ctx, fname, []byte("data"), 0644); err != nil {
		t.Fatalf("CreateFile=%v", err)
	}
	if buf, err := os.ReadFile(fname); err != nil || string(buf) != "data" {
		t.Errorf("content=%q, %v; want %q", buf, err, "data")
	}
	err := ofs.CreateFile(ctx, fname, []byte("other"), 0644)
	if !errors.Is(err, fs.ErrExist) {
		t.Errorf("CreateFile on existing file=%v; want %v", err, fs.ErrExist)
	}
	if buf, err := os.ReadFile(fname); err != nil || string(buf) != "data" {
		t.Errorf("content after failed CreateFile=%q, %v; want %q", buf, err, "data")
	}
}
