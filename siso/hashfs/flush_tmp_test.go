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
	"strings"
	"testing"
	"time"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/hashfs/osfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

// TestFlush_SymlinkAtPredictableTempName verifies that flushing neither a
// buf-backed entry (writeFileAtomic) nor a source-backed entry (flushWrite)
// follows a pre-existing symlink at .<base>.siso_tmp. Regression test for
// b/597467537.
func TestFlush_SymlinkAtPredictableTempName(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privilege on windows")
	}
	mtime := time.Unix(1000000000, 0)
	payload := []byte("flushed payload")
	for _, tc := range []struct {
		name string
		put  func(ctx context.Context, hfs *HashFS, root string, rel path.Path) error
	}{
		{
			name: "writeFileAtomic",
			put: func(ctx context.Context, hfs *HashFS, root string, rel path.Path) error {
				return hfs.WriteFile(ctx, root, rel, payload, false, mtime, nil, nil)
			},
		},
		{
			name: "flushWrite",
			put: func(ctx context.Context, hfs *HashFS, root string, rel path.Path) error {
				data := blob.FromBytes(digest.SHA256, string(rel), payload)
				return hfs.Update(ctx, root, []UpdateEntry{
					{
						Name:    rel,
						Entry:   &merkletree.Entry{Name: rel, Data: data},
						Size:    int64(len(payload)),
						Mode:    0o644,
						ModTime: mtime,
					},
				})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			outside := t.TempDir()
			existingTarget := filepath.Join(outside, "existing")
			if err := os.WriteFile(existingTarget, []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
			missingTarget := filepath.Join(outside, "missing")

			genDir := filepath.Join(root, "gen")
			if err := os.MkdirAll(genDir, 0o755); err != nil {
				t.Fatal(err)
			}
			linkA := filepath.Join(genDir, ".a"+tmpFileSuffix)
			linkB := filepath.Join(genDir, ".b"+tmpFileSuffix)
			if err := os.Symlink(existingTarget, linkA); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(missingTarget, linkB); err != nil {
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
			for _, rel := range []path.Path{"gen/a", "gen/b"} {
				if err := tc.put(ctx, hfs, root, rel); err != nil {
					t.Fatalf("put(%s)=%v", rel, err)
				}
			}
			if err := hfs.Flush(ctx, root, []path.Path{"gen/a", "gen/b"}); err != nil {
				t.Fatalf("Flush=%v", err)
			}

			if buf, err := os.ReadFile(existingTarget); err != nil || string(buf) != "keep" {
				t.Errorf("existing outside file=%q, %v; want %q", buf, err, "keep")
			}
			if _, err := os.Lstat(missingTarget); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("missing outside file created: err=%v", err)
			}
			for _, base := range []string{"a", "b"} {
				p := filepath.Join(genDir, base)
				fi, err := os.Lstat(p)
				if err != nil {
					t.Fatalf("Lstat(%s)=%v", p, err)
				}
				if !fi.Mode().IsRegular() {
					t.Errorf("%s mode=%v, want regular file", p, fi.Mode())
				}
				if buf, err := os.ReadFile(p); err != nil || string(buf) != string(payload) {
					t.Errorf("%s content=%q, %v; want %q", p, buf, err, payload)
				}
			}
		})
	}
}

func TestFlush_LongBasename(t *testing.T) {
	mtime := time.Unix(1000000000, 0)
	payload := []byte("long name payload")
	for _, tc := range []struct {
		name string
		base string
	}{
		{name: "ascii_250", base: strings.Repeat("a", 250)},
		{name: "utf8_250_boundary", base: strings.Repeat("a", 227) + "é" + strings.Repeat("b", 21)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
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
			relBuf := path.Path("buf/" + tc.base)
			if err := hfs.WriteFile(ctx, root, relBuf, payload, false, mtime, nil, nil); err != nil {
				t.Fatal(err)
			}
			relSrc := path.Path("src/" + tc.base)
			data := blob.FromBytes(digest.SHA256, string(relSrc), payload)
			if err := hfs.Update(ctx, root, []UpdateEntry{
				{
					Name:    relSrc,
					Entry:   &merkletree.Entry{Name: relSrc, Data: data},
					Size:    int64(len(payload)),
					Mode:    0o644,
					ModTime: mtime,
				},
			}); err != nil {
				t.Fatal(err)
			}
			if err := hfs.Flush(ctx, root, []path.Path{relBuf, relSrc}); err != nil {
				t.Fatalf("Flush(len=%d)=%v", len(tc.base), err)
			}
			for _, sub := range []string{"buf", "src"} {
				p := filepath.Join(root, sub, tc.base)
				if buf, err := os.ReadFile(p); err != nil || string(buf) != string(payload) {
					t.Errorf("ReadFile(%s)=%q, %v; want %q", p, buf, err, payload)
				}
				assertNoTempFiles(t, filepath.Join(root, sub))
			}
		})
	}
}

func TestFlush_RemovesTempOnRenameError(t *testing.T) {
	ctx := t.Context()
	ofs := osfs.New(ctx, "test", osfs.Option{})

	for _, tc := range []struct {
		name string
		run  func(dst string) error
	}{
		{
			name: "writeFileAtomic",
			run: func(dst string) error {
				return writeFileAtomic(ctx, dst, ofs, tmpFileSuffix, []byte("data"), 0o644, "")
			},
		},
		{
			name: "flushWrite",
			run: func(dst string) error {
				data := blob.FromBytes(digest.SHA256, dst, []byte("data"))
				e := &entry{
					size: int64(len("data")),
					mode: 0o644,
					src:  data,
					d:    data.Digest(),
				}
				return e.flushWrite(ctx, dst, ofs, tmpFileSuffix, time.Now(), time.Minute, "")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			dst := filepath.Join(dir, "dst")
			if err := os.MkdirAll(filepath.Join(dst, "blocker"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := tc.run(dst); err == nil {
				t.Fatalf("%s unexpectedly succeeded over non-empty directory", tc.name)
			}
			assertNoTempFiles(t, dir)
		})
	}
}

func TestReadDir_SkipsRandomizedTempFile(t *testing.T) {
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	genDir := filepath.Join(root, "gen")
	if err := os.MkdirAll(genDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(genDir, "real"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(genDir, ".0123456789abcdef"+tmpFileSuffix), []byte("tmp"), 0o644); err != nil {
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
	entries, err := hfs.ReadDir(ctx, root, "gen")
	if err != nil {
		t.Fatalf("ReadDir=%v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "real" {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("ReadDir entries=%v, want [real]", names)
	}
}

func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), tmpFileSuffix) {
			t.Errorf("leftover temp file in %s: %s", dir, e.Name())
		}
	}
}
