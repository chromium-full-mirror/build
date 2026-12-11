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

// TestFlush_WriteFileInPlace checks how a file written by
// WriteFileInPlace or WriteFile is flushed. To see which path the flush
// takes, a directory blocks the temp file name, so a flush via temp file
// and rename fails.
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
		// wantAtomic is whether the flush goes via a temp file.
		wantAtomic bool
	}{
		{name: "in_place_absent", inPlace: true},
		{name: "in_place_stale_file", inPlace: true, onDisk: "stale", wantAtomic: true},
		{name: "in_place_stale_hardlink", inPlace: true, onDisk: "stale", hardlink: true, wantAtomic: true},
		{name: "atomic_absent", wantAtomic: true},
		{name: "atomic_stale_file", onDisk: "stale", wantAtomic: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.hardlink && runtime.GOOS == "windows" {
				t.Skip("no hardlink test on windows")
			}
			for _, blockTmp := range []bool{true, false} {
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
				if tc.onDisk != "" {
					if err := os.WriteFile(fname, []byte(tc.onDisk), 0644); err != nil {
						t.Fatal(err)
					}
					if tc.hardlink {
						if err := os.Link(fname, other); err != nil {
							t.Fatal(err)
						}
					}
				}
				tmpname := filepath.Join(filepath.Dir(fname), "."+filepath.Base(fname)+".siso_tmp")
				if blockTmp {
					if err := os.MkdirAll(filepath.Join(tmpname, "blocker"), 0755); err != nil {
						t.Fatal(err)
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
				err = hfs.Flush(ctx, root, []path.Path{path.Path(name)})
				if cerr := hfs.Close(context.WithoutCancel(ctx)); cerr != nil {
					t.Errorf("Close=%v", cerr)
				}
				if blockTmp {
					if gotAtomic := err != nil; gotAtomic != tc.wantAtomic {
						t.Fatalf("blocked tmp: Flush=%v; atomic=%t, want %t", err, gotAtomic, tc.wantAtomic)
					}
					continue
				}
				if err != nil {
					t.Fatalf("Flush=%v", err)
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
				if _, err := os.Lstat(tmpname); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("tmp file left: %v", err)
				}
				if tc.hardlink {
					buf, err := os.ReadFile(other)
					if err != nil || string(buf) != tc.onDisk {
						t.Errorf("other link content=%q, %v; want %q unchanged", buf, err, tc.onDisk)
					}
				}
			}
		})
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
