// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestReadDir_ReadsNEntries(t *testing.T) {
	cmpOpts := []cmp.Option{
		cmp.AllowUnexported(DirEntry{}),
		cmp.AllowUnexported(FileInfo{}),
	}
	makeDir := func() *Dir {
		return &Dir{
			ents: []DirEntry{
				{fi: FileInfo{fname: "foo"}},
				{fi: FileInfo{fname: "bar"}},
				{fi: FileInfo{fname: "baz"}},
				{fi: FileInfo{fname: "qux"}},
				{fi: FileInfo{fname: "quux"}},
			},
		}
	}
	allEntries := []fs.DirEntry{
		DirEntry{fi: FileInfo{fname: "foo"}},
		DirEntry{fi: FileInfo{fname: "bar"}},
		DirEntry{fi: FileInfo{fname: "baz"}},
		DirEntry{fi: FileInfo{fname: "qux"}},
		DirEntry{fi: FileInfo{fname: "quux"}},
	}

	// Read all with n = 0.
	entries, err := makeDir().ReadDir(0)

	if err != nil {
		t.Fatalf("dir.ReadDir(0)=_, %v; want nil err", err)
	}
	if diff := cmp.Diff(allEntries, entries, cmpOpts...); diff != "" {
		t.Errorf("dir.ReadDir(0) diff -want +got:\n%s", diff)
	}

	// Read all with n = -1.
	entries, err = makeDir().ReadDir(-1)

	if err != nil {
		t.Fatalf("dir.ReadDir(-1)=_, %v; want nil err", err)
	}
	if diff := cmp.Diff(allEntries, entries, cmpOpts...); diff != "" {
		t.Errorf("dir.ReadDir(-1) diff -want +got:\n%s", diff)
	}

	// Read len(allEntries).
	entries, err = makeDir().ReadDir(5)

	if err != nil {
		t.Fatalf("dir.ReadDir(5)=_, %v; want nil err", err)
	}
	if diff := cmp.Diff(allEntries, entries, cmpOpts...); diff != "" {
		t.Errorf("dir.ReadDir(5) diff -want +got:\n%s", diff)
	}

	// Read n > len(allEntries) should still return n.
	entries, err = makeDir().ReadDir(6)

	if err != nil {
		t.Fatalf("dir.ReadDir(6)=_, %v; want nil err", err)
	}
	if diff := cmp.Diff(allEntries, entries, cmpOpts...); diff != "" {
		t.Errorf("dir.ReadDir(6) diff -want +got:\n%s", diff)
	}
}

func TestReadDir_ReadsRemainingEntries(t *testing.T) {
	cmpOpts := []cmp.Option{
		cmp.AllowUnexported(DirEntry{}),
		cmp.AllowUnexported(FileInfo{}),
	}
	dir := &Dir{
		ents: []DirEntry{
			{fi: FileInfo{fname: "foo"}},
			{fi: FileInfo{fname: "bar"}},
			{fi: FileInfo{fname: "baz"}},
			{fi: FileInfo{fname: "qux"}},
			{fi: FileInfo{fname: "quux"}},
		},
	}
	allEntries := []fs.DirEntry{
		DirEntry{fi: FileInfo{fname: "foo"}},
		DirEntry{fi: FileInfo{fname: "bar"}},
		DirEntry{fi: FileInfo{fname: "baz"}},
		DirEntry{fi: FileInfo{fname: "qux"}},
		DirEntry{fi: FileInfo{fname: "quux"}},
	}

	// Read n where n < len(allEntries).
	entries, err := dir.ReadDir(3)

	if err != nil {
		t.Fatalf("dir.ReadDir(3)=_, %v; want nil err", err)
	}
	if diff := cmp.Diff(allEntries[0:3], entries, cmpOpts...); diff != "" {
		t.Errorf("dir.ReadDir(3) diff -want +got:\n%s", diff)
	}

	// Read remaining len(allEntries) - n.
	entries, err = dir.ReadDir(2)

	if err != nil {
		t.Fatalf("dir.ReadDir(2)=_, %v; want nil err", err)
	}
	if diff := cmp.Diff(allEntries[3:], entries, cmpOpts...); diff != "" {
		t.Errorf("dir.ReadDir(2) diff -want +got:\n%s", diff)
	}

	// Read again when n > 0 should be EOF.
	entries, err = dir.ReadDir(1)

	if len(entries) != 0 {
		t.Fatalf("len(entries) = %d; want 0", len(entries))
	}
	if !errors.Is(err, io.EOF) {
		t.Fatalf("err = %v; want io.EOF", err)
	}

	// Read again when n = 0 should be nil.
	entries, err = dir.ReadDir(0)

	if err != nil {
		t.Fatalf("dir.ReadDir(0)=_, %v; want nil err", err)
	}
	if len(entries) != 0 {
		t.Fatalf("len(entries) = %d; want 0", len(entries))
	}

	// Read again when n = -1 should be nil.
	entries, err = dir.ReadDir(-1)

	if err != nil {
		t.Fatalf("dir.ReadDir(0)=_, %v; want nil err", err)
	}
	if len(entries) != 0 {
		t.Fatalf("len(entries) = %d; want 0", len(entries))
	}
}

func TestReadDir_ErrIfEmptyDir(t *testing.T) {
	emptyDir := &Dir{}

	// Read empty.
	entries, err := emptyDir.ReadDir(3)

	if len(entries) != 0 {
		t.Fatalf("len(emptyDir.ReadDir(3)) = %d; want 0", len(entries))
	}
	if !errors.Is(err, io.EOF) {
		t.Fatalf("err = %v; want io.EOF", err)
	}
}

func TestFilesystemSub_SymlinkDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink test on windows")
		return
	}
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatalf("New=%v", err)
	}
	defer func() {
		err := hfs.Close(ctx)
		if err != nil {
			t.Errorf("hfs.Close=%v", err)
		}
	}()

	setupDir := func(dirname string) {
		t.Helper()
		fullpath := filepath.Join(dir, dirname)
		err := os.MkdirAll(fullpath, 0755)
		if err != nil {
			t.Fatalf("os.MkdirAll(%q,0755)=%v; want nil err", fullpath, err)
		}
	}
	setupFile := func(fname string) {
		t.Helper()
		setupDir(filepath.Dir(fname))
		fullpath := filepath.Join(dir, fname)
		err := os.WriteFile(fullpath, nil, 0644)
		if err != nil {
			t.Fatalf("os.WriteFile(%q, nil, 0644)=%v; want nil err", fullpath, err)
		}
	}
	setupSymlink := func(symlink, target string) {
		t.Helper()
		setupDir(filepath.Dir(symlink))
		fullpath := filepath.Join(dir, symlink)
		err := os.Symlink(target, fullpath)
		if err != nil {
			t.Fatalf("os.Symlink(%q, %q)=%v; want nil err", target, fullpath, err)
		}
	}

	setupFile("chrome-sdk/tarballs/sysroots/usr/include/stdio.h")
	setupSymlink("chrome-sdk/symlinks/sysroots", "../tarballs/sysroots")

	fsys := hfs.FileSystem(ctx, dir)

	subdir := "chrome-sdk/symlinks/sysroots"
	sub, err := fsys.Sub(subdir)
	if err != nil {
		t.Fatalf("fsys.Sub(%q)=_, %v; want nil err", subdir, err)
	}
	fname := "usr/include/stdio.h"
	_, err = fs.Stat(sub, fname)
	if err != nil {
		t.Errorf("sub.Stat(%q)=_, %v; want nil err", fname, err)
	}

	otherDir := t.TempDir()
	setupDirInOtherDir := func(dirname string) {
		t.Helper()
		fullpath := filepath.Join(otherDir, dirname)
		err := os.MkdirAll(fullpath, 0755)
		if err != nil {
			t.Fatalf("os.MkdirAll(%q,0755)=%v; want nil err", fullpath, err)
		}
	}
	setupFileInOtherDir := func(fname string) {
		t.Helper()
		setupDirInOtherDir(filepath.Dir(fname))
		fullpath := filepath.Join(otherDir, fname)
		err := os.WriteFile(fullpath, nil, 0644)
		if err != nil {
			t.Fatalf("os.WriteFile(%q, nil, 0644)=%v; want nil err", fullpath, err)
		}
	}

	setupFileInOtherDir("MacOSX.sdk/SDKSettings.json")
	setupSymlink("build/xcode_links/MacOSX.sdk", filepath.Join(otherDir, "MacOSX.sdk"))

	subdir = "build/xcode_links/MacOSX.sdk"
	sub, err = fsys.Sub(subdir)
	if err != nil {
		t.Fatalf("fsys.Sub(%q)=_, %v; want nil err", subdir, err)
	}
	fname = "SDKSettings.json"
	_, err = fs.Stat(sub, fname)
	if err != nil {
		t.Errorf("sub.Stat(%q)=_, %v; want nil err", fname, err)
	}
}

func TestResolveSymlinkPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink not available on windows")
		return
	}
	for _, tc := range []struct {
		root, path, target string
		want               string
	}{
		{
			root:   "/b/w",
			path:   "/b/w/foo/bar",
			target: "baz",
			want:   "foo/baz",
		},
		{
			root:   "/b/w",
			path:   "/b/w/foo/bar",
			target: "../baz",
			want:   "baz",
		},
		{
			root:   "/b/w",
			path:   "/b/w/foo/bar",
			target: "../../baz",
			want:   "/b/baz",
		},
		{
			root:   "/b/w",
			path:   "/b/w/foo/bar",
			target: "/b/w/baz",
			want:   "baz",
		},
		{
			root:   "/b/w",
			path:   "/b/w/foo/bar",
			target: "/b/baz",
			want:   "/b/baz",
		},
		{
			root:   "/b/w",
			path:   "/b/x",
			target: "baz",
			want:   "/b/baz",
		},
		{
			root:   "/b/w/build/cros_cache/chrome-sdk/symlinks/sysroot.tar.xz",
			path:   ".",
			target: "../tarballs/sysroot.tar.xz",
			want:   "/b/w/build/cros_cache/chrome-sdk/tarballs/sysroot.tar.xz",
		},
	} {
		got := resolveSymlinkPath(tc.root, tc.path, tc.target)
		if got != tc.want {
			t.Errorf("resolveSymlinkPath(%q,%q,%q)=%q; want=%q", tc.root, tc.path, tc.target, got, tc.want)
		}
	}
}

func TestExpandSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink test on windows")
		return
	}
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatalf("New=%v", err)
	}
	defer func() {
		err := hfs.Close(ctx)
		if err != nil {
			t.Errorf("hfs.Close=%v", err)
		}
	}()

	setupDir := func(base, dirname string) {
		t.Helper()
		fullpath := filepath.Join(base, dirname)
		err := os.MkdirAll(fullpath, 0755)
		if err != nil {
			t.Fatalf("os.MkdirAll(%q, 0755)=%v; want nil err", fullpath, err)
		}
	}
	setupFile := func(base, fname string) {
		t.Helper()
		setupDir(base, filepath.Dir(fname))
		fullpath := filepath.Join(base, fname)
		err := os.WriteFile(fullpath, nil, 0644)
		if err != nil {
			t.Fatalf("os.WriteFile(%q, nil, 0644)=%v; want nil err", fullpath, err)
		}
	}
	setupSymlink := func(base, symlink, target string) {
		t.Helper()
		setupDir(base, filepath.Dir(symlink))
		fullpath := filepath.Join(base, symlink)
		err := os.Symlink(target, fullpath)
		if err != nil {
			t.Fatalf("os.Symlink(%q, %q)=%v; want nil err", target, fullpath, err)
		}
	}

	setupFile(dir, "a/b/c.h")
	setupSymlink(dir, "a/b/link.h", "c.h")

	setupSymlink(dir, "system/core/include/utils", "../libutils/include/utils/")
	setupSymlink(dir, "system/core/libutils/include/utils/Errors.h", "../../binder/include/utils/Errors.h")
	setupFile(dir, "system/core/libutils/binder/include/utils/Errors.h")

	otherDir := t.TempDir()
	otherDir, err = filepath.EvalSymlinks(otherDir)
	if err != nil {
		t.Fatal(err)
	}
	setupFile(otherDir, "MacOSX.sdk/SDKSettings.json")
	setupSymlink(dir, "build/xcode_links/MacOSX.sdk", filepath.Join(otherDir, "MacOSX.sdk"))

	setupSymlink(dir, "sub/escaped_sdk", "../../other_sdk")

	fsys := hfs.FileSystem(ctx, dir)

	for _, tc := range []struct {
		name string
		path string
		want []string
	}{
		{
			name: "regular",
			path: "a/b/c.h",
			want: []string{
				"a/b/c.h",
			},
		},
		{
			name: "symlink_file",
			path: "a/b/link.h",
			want: []string{
				"a/b/link.h",
				"a/b/c.h",
			},
		},
		{
			name: "intermediate_symlink_dir",
			path: "system/core/include/utils/Errors.h",
			want: []string{
				"system/core/include/utils",
				"system/core/libutils/include/utils/Errors.h",
				"system/core/libutils/binder/include/utils/Errors.h",
			},
		},
		{
			name: "abs_escaped_symlink",
			path: "build/xcode_links/MacOSX.sdk/SDKSettings.json",
			want: []string{
				"build/xcode_links/MacOSX.sdk",
				"build/xcode_links/MacOSX.sdk/SDKSettings.json",
			},
		},
		{
			name: "rel_escaped_symlink",
			path: "sub/escaped_sdk/foo.h",
			want: []string{
				"sub/escaped_sdk",
				"sub/escaped_sdk/foo.h",
			},
		},
		{
			name: "nonexistent",
			path: "nonexistent/foo.h",
			want: []string{
				"nonexistent/foo.h",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := fsys.ExpandSymlinks(tc.path)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("fsys.ExpandSymlinks(%q) diff -want +got:\n%s", tc.path, diff)
			}
		})
	}
}

func TestExpandInputs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink test on windows")
		return
	}
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatalf("New=%v", err)
	}
	defer func() {
		if err := hfs.Close(ctx); err != nil {
			t.Errorf("hfs.Close=%v", err)
		}
	}()

	setupFile := func(fname string) {
		t.Helper()
		fullpath := filepath.Join(dir, fname)
		if err := os.MkdirAll(filepath.Dir(fullpath), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fullpath, nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
	setupSymlink := func(symlink, target string) {
		t.Helper()
		fullpath := filepath.Join(dir, symlink)
		if err := os.MkdirAll(filepath.Dir(fullpath), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, fullpath); err != nil {
			t.Fatal(err)
		}
	}

	setupFile("frameworks/native/libs/gui/include/gui/AdditionalOptions.h")
	setupSymlink("frameworks/native/include/gui", "../libs/gui/include/gui")
	setupFile("system/libbase/include/android-base/errors.h")
	setupSymlink("system/core/libutils/include/utils/Errors.h", "../../../../../system/libbase/include/android-base/errors.h")
	setupSymlink("system/core/include/utils", "../libutils/include/utils/")
	setupFile("other/foo.h")
	setupSymlink("b/real/sub", "../../other")
	setupSymlink("a/sym1", "../b/real")
	setupSymlink("b/chain2", "../other")
	setupSymlink("a/chain1", "../b/chain2")

	otherDir := t.TempDir()
	setupSymlink("a/abs_sym", otherDir)
	setupSymlink("a/escape_sym", "../../outside")
	setupSymlink("a/dangling_sym", "nonexistent_target")

	fsys := hfs.FileSystem(ctx, dir)

	for _, tc := range []struct {
		name   string
		inputs []string
		want   []string
	}{
		{
			name: "child_file_before_symlink_dir_b579246632",
			inputs: []string{
				"frameworks/native/include/gui/AdditionalOptions.h",
				"frameworks/native/include/gui",
			},
			want: []string{
				"frameworks/native/include/gui",
				"frameworks/native/libs/gui/include/gui/AdditionalOptions.h",
				"frameworks/native/include/gui",
			},
		},
		{
			name: "unlisted_intermediate_symlink_dir",
			inputs: []string{
				"frameworks/native/include/gui/AdditionalOptions.h",
			},
			want: []string{
				"frameworks/native/include/gui",
				"frameworks/native/libs/gui/include/gui/AdditionalOptions.h",
			},
		},
		{
			name: "symlink_dir_and_symlink_file",
			inputs: []string{
				"system/core/include/utils",
				"system/core/include/utils/Errors.h",
				"system/core/libutils/include/utils/Errors.h",
				"system/libbase/include/android-base/errors.h",
			},
			want: []string{
				"system/core/include/utils",
				"system/core/include/utils",
				"system/core/libutils/include/utils/Errors.h",
				"system/core/libutils/include/utils/Errors.h",
				"system/libbase/include/android-base/errors.h",
			},
		},
		{
			name: "nested_symlink_dirs_reverse_order",
			inputs: []string{
				"a/sym1/sub/foo.h",
				"a/sym1/sub",
				"a/sym1",
			},
			want: []string{
				"a/sym1",
				"b/real/sub",
				"other/foo.h",
				"a/sym1",
				"b/real/sub",
				"a/sym1",
			},
		},
		{
			name: "nested_symlink_dirs_intermediate_unlisted",
			inputs: []string{
				"a/sym1/sub/foo.h",
			},
			want: []string{
				"a/sym1",
				"b/real/sub",
				"other/foo.h",
			},
		},
		{
			name: "chained_symlink_dirs_intermediate_unlisted",
			inputs: []string{
				"a/chain1/foo.h",
				"a/chain1",
			},
			want: []string{
				"a/chain1",
				"b/chain2",
				"other/foo.h",
				"a/chain1",
			},
		},
		{
			name: "real_dir_with_symlink_resolving_outside_dir",
			inputs: []string{
				"b/real",
				"b/real/sub/foo.h",
			},
			want: []string{
				"b/real",
				"b/real/sub",
				"other/foo.h",
			},
		},
		{
			name: "leaf_symlinks_with_abs_nonlocal_or_dangling_target",
			inputs: []string{
				"a/abs_sym",
				"a/escape_sym",
				"a/dangling_sym",
			},
			want: []string{
				"a/abs_sym",
				"a/escape_sym",
				"a/dangling_sym",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := fsys.ExpandInputs(tc.inputs)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("fsys.ExpandInputs(%v) diff -want +got:\n%s", tc.inputs, diff)
			}
		})
	}
}

func TestVisitedPaths(t *testing.T) {
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir = filepath.ToSlash(dir)
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatalf("New=%v", err)
	}
	defer func() {
		err := hfs.Close(ctx)
		if err != nil {
			t.Errorf("hfs.Close=%v", err)
		}
	}()
	if err := os.MkdirAll(filepath.Join(dir, "a/b"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a/b/c.h"), nil, 0644); err != nil {
		t.Fatal(err)
	}

	cases := map[string][]string{
		"a/b/c.h":   {"a/b/c.h"},
		"a/./b/c.h": {"a/b/c.h"},
		"missing.h": nil,
	}
	if runtime.GOOS != "windows" {
		for symlink, target := range map[string]string{
			"a/b/link.h":     "c.h",
			"a/b/link2.h":    "link.h",
			"a/b/out.h":      "../../../outside.h",
			"a/link":         "b",
			"a/b/dangling.h": "missing.h",
		} {
			if err := os.Symlink(target, filepath.Join(dir, symlink)); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(filepath.Dir(dir), "outside.h"), nil, 0644); err != nil {
			t.Fatal(err)
		}
		cases["a/b/link.h"] = []string{"a/b/link.h", "a/b/c.h"}
		cases["a/b/link2.h"] = []string{"a/b/link2.h", "a/b/link.h", "a/b/c.h"}
		cases["a/b/out.h"] = []string{"a/b/out.h"}
		cases["a/link/c.h"] = []string{"a/link/c.h"}
		cases["a/b/dangling.h"] = []string{"a/b/dangling.h"}
	}

	fsys := hfs.FileSystem(ctx, dir)
	for name, want := range cases {
		fi, _ := fsys.Stat(name)
		if diff := cmp.Diff(want, fsys.VisitedPaths(fi)); diff != "" {
			t.Errorf("VisitedPaths(Stat(%q)) diff -want +got:\n%s", name, diff)
		}
	}

	fi, err := fsys.Stat("a/b/c.h")
	if err != nil {
		t.Fatal(err)
	}
	// AllocsPerRun also counts allocations of background hashfs digester
	// goroutines, so take the minimum of a few attempts.
	allocs := testing.AllocsPerRun(100, func() {
		fsys.VisitedPaths(fi)
	})
	for i := 0; i < 10 && allocs > 1; i++ {
		allocs = min(allocs, testing.AllocsPerRun(100, func() {
			fsys.VisitedPaths(fi)
		}))
	}
	if allocs > 1 {
		t.Errorf("VisitedPaths(Stat(%q)) allocs=%v; want <= 1", "a/b/c.h", allocs)
	}
	osfi, err := os.Stat(filepath.Join(dir, "a/b/c.h"))
	if err != nil {
		t.Fatal(err)
	}
	if got := fsys.VisitedPaths(osfi); got != nil {
		t.Errorf("VisitedPaths(os.Stat(...))=%q; want nil", got)
	}
}
