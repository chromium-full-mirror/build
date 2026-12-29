// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package scandeps

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
)

// tempDir returns real path of temp dir.
// mac uses /tmp -> private/tmp symlink, so TempDir may contains
// symlink in the path, which confuses hashfs, so use EvalSymlinks
// to make it real path.
func tempDir(tb testing.TB) string {
	tb.Helper()
	dir := tb.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		tb.Fatal(err)
	}
	return dir
}

func TestScanDeps(t *testing.T) {
	ctx := t.Context()
	dir := tempDir(t)

	for fname, content := range map[string]string{
		"base/base.h": `
#include <atomic>

#include "base/extra.h"
#include "base/allocator/allocator_extension.h"
`,
		"base/extra.h": `
#include <map>
#include <string>

#include "base/base_export.h"
`,
		"base/base_export.h": `
`,
		"base/allocator/allocator_extension.h": `
#include "base/base_export.h"
`,
		"apps/apps.h": `
#include <string>
#include "base/base.h"
`,
		"apps/apps.cc": `
#include <unistd.h>

#include <string>
#include "apps/apps.h"
#include "glog/logging.h"
`,
		"third_party/glog/src/glog/logging.h": `
#include <string>
#include <vector>
#include "glog/export.h"
`,
		"third_party/glog/src/glog/export.h": `
`,
		"build/third_party/libc++/trunk/include/__config": "",
		"build/third_party/libc++/trunk/include/atomic":   "",
		"build/third_party/libc++/trunk/include/string":   "",
		"build/third_party/libc++/trunk/include/vector":   "",
		"build/third_party/libc++/trunk/__config_site":    "",
	} {
		fname := filepath.Join(dir, fname)
		err := os.MkdirAll(filepath.Dir(fname), 0755)
		if err != nil {
			t.Fatal(err)
		}
		err = os.WriteFile(fname, []byte(content), 0644)
		if err != nil {
			t.Fatal(err)
		}
	}

	inputDeps := map[string][]string{
		"build/linux/debian_bullseye_amd64-sysroot:headers": {
			"build/linux/debian_bullseye_amd64-sysroot/usr/include/unistd.h",
		},
		"build/third_party/libc++/trunk/include:headers": {
			"build/third_party/libc++/trunk/include/__config",
			"build/third_party/libc++/trunk/include/atomic",
			"build/third_party/libc++/trunk/include/string",
			"build/third_party/libc++/trunk/include/vector",
		},
		"build/third_party/libc++:headers": {
			"build/third_party/libc++/trunk/__config_site",
			"build/third_party/libc++/trunk/include:headers",
		},
	}

	req := Request{
		Sources: []path.Path{
			"apps/apps.cc",
		},
		Dirs: []path.Path{
			"",
			"third_party/glog/src",
			"build/third_party/libc++",
			"build/third_party/libc++/trunk/include",
		},
		Sysroots: []path.Path{
			"build/linux/debian_bullseye_amd64-sysroot",
		},
	}

	want := []path.Path{
		"apps",
		"apps/apps.cc",
		"apps/apps.h",
		"base",
		"base/allocator",
		"base/allocator/allocator_extension.h",
		"base/base.h",
		"base/base_export.h",
		"base/extra.h",
		"third_party/glog/src",
		"third_party/glog/src/glog",
		"third_party/glog/src/glog/export.h",
		"third_party/glog/src/glog/logging.h",
	}
	// With a build dir, the first scan records a sentinel, the second promotes
	// it to a shared search list, and the third hits the cached list.
	for _, buildDir := range []string{"", filepath.Join(dir, "out/siso")} {
		hashFS, err := hashfs.New(ctx, hashfs.Option{})
		if err != nil {
			t.Fatal(err)
		}
		defer hashFS.Close(ctx)
		scanDeps := New(ctx, hashFS, Options{InputDeps: inputDeps, BuildDir: buildDir})
		for i := range 3 {
			got, err := scanDeps.Scan(ctx, dir, req)
			if err != nil {
				t.Errorf("build dir %q, scan %d: scandeps()=%v, %v; want nil err", buildDir, i, got, err)
			}
			if diff := cmp.Diff(want, got, cmpopts.SortSlices(func(a, b path.Path) bool { return a < b })); diff != "" {
				t.Errorf("build dir %q, scan %d: scandeps diff -want +got:\n%s", buildDir, i, diff)
			}
		}
	}
}

// TestScanDeps_SearchListSeesNewFiles checks that scans that share a
// search list find headers written after the list was made: in the build
// dir, and outside it.
func TestScanDeps_SearchListSeesNewFiles(t *testing.T) {
	ctx := t.Context()
	dir := tempDir(t)
	for _, d := range []string{"src", "include", "out/siso/gen"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "src/a.cc"), []byte("#include \"gen.h\"\n#include \"late.h\"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	scanDeps := New(ctx, hashFS, Options{BuildDir: filepath.Join(dir, "out/siso")})
	req := Request{
		Sources: []path.Path{"src/a.cc"},
		Dirs:    []path.Path{"out/siso/gen", "include"},
	}
	scan := func(want ...path.Path) {
		t.Helper()
		got, err := scanDeps.Scan(ctx, dir, req)
		if err != nil {
			t.Fatalf("Scan: %v", err)
		}
		want = append([]path.Path{"include", "out/siso/gen", "src", "src/a.cc"}, want...)
		if diff := cmp.Diff(want, got, cmpopts.SortSlices(func(a, b path.Path) bool { return a < b })); diff != "" {
			t.Errorf("scandeps diff -want +got:\n%s", diff)
		}
	}
	// Run two scans so the shared searchList is promoted and active before
	// files are created.
	scan()
	scan()
	if err := hashFS.WriteFile(ctx, dir, "out/siso/gen/gen.h", nil, false, time.Now(), nil, nil); err != nil {
		t.Fatal(err)
	}
	scan("out/siso/gen/gen.h")
	if err := hashFS.WriteFile(ctx, dir, "include/late.h", nil, false, time.Now(), nil, nil); err != nil {
		t.Fatal(err)
	}
	scan("out/siso/gen/gen.h", "include/late.h")
}

// TestScanDeps_SearchListMultiWorkspaceRoot checks that searchList entries
// are isolated per workspace root even when relative -I dirs are identical.
func TestScanDeps_SearchListMultiWorkspaceRoot(t *testing.T) {
	ctx := t.Context()
	dir1 := tempDir(t)
	dir2 := tempDir(t)
	writeFiles(t, dir1, map[string]string{
		"src/a.cc":        "#include \"only1.h\"\n#include \"only2.h\"\n",
		"include/only1.h": "",
	})
	writeFiles(t, dir2, map[string]string{
		"src/a.cc":        "#include \"only1.h\"\n#include \"only2.h\"\n",
		"include/only2.h": "",
	})
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	scanDeps := New(ctx, hashFS, Options{BuildDir: filepath.Join(dir1, "out/siso")})
	req := Request{
		Sources: []path.Path{"src/a.cc"},
		Dirs:    []path.Path{"include"},
	}

	want1 := []path.Path{"include", "include/only1.h", "src", "src/a.cc"}
	for i := range 2 {
		got1, err := scanDeps.Scan(ctx, dir1, req)
		if err != nil {
			t.Fatalf("Scan(dir1) #%d: %v", i, err)
		}
		if diff := cmp.Diff(want1, got1, cmpopts.SortSlices(func(a, b path.Path) bool { return a < b })); diff != "" {
			t.Errorf("dir1 #%d diff -want +got:\n%s", i, diff)
		}
	}
	if n := len(scanDeps.fs.searchLists.entries); n != 1 {
		t.Fatalf("after 2 scans of dir1: searchLists.entries=%d; want 1", n)
	}

	want2 := []path.Path{"include", "include/only2.h", "src", "src/a.cc"}
	for i := range 2 {
		got2, err := scanDeps.Scan(ctx, dir2, req)
		if err != nil {
			t.Fatalf("Scan(dir2) #%d: %v", i, err)
		}
		if diff := cmp.Diff(want2, got2, cmpopts.SortSlices(func(a, b path.Path) bool { return a < b })); diff != "" {
			t.Errorf("dir2 #%d diff -want +got:\n%s", i, diff)
		}
	}
	if n := len(scanDeps.fs.searchLists.entries); n != 2 {
		t.Fatalf("after 2 scans of dir2: searchLists.entries=%d; want 2", n)
	}

	got1, err := scanDeps.Scan(ctx, dir1, req)
	if err != nil {
		t.Fatalf("Scan(dir1) after dir2: %v", err)
	}
	if diff := cmp.Diff(want1, got1, cmpopts.SortSlices(func(a, b path.Path) bool { return a < b })); diff != "" {
		t.Errorf("dir1 after dir2 diff -want +got:\n%s", diff)
	}
}

// TestScanDeps_SearchListCanceledReadDir checks that a scan whose context
// is canceled during ReadDir does not publish a poisoned searchList that
// hides headers from subsequent healthy scans.
func TestScanDeps_SearchListCanceledReadDir(t *testing.T) {
	ctx := t.Context()
	dir := tempDir(t)
	writeFiles(t, dir, map[string]string{
		"src/a.cc":    "#include \"h.h\"\n",
		"include/h.h": "",
	})
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	scanDeps := New(ctx, hashFS, Options{BuildDir: filepath.Join(dir, "out/siso")})

	// Warm src/a.cc before canceling so only the -I dir ReadDir is canceled.
	if _, err := scanDeps.Scan(ctx, dir, Request{Sources: []path.Path{"src/a.cc"}}); err != nil {
		t.Fatalf("warmup Scan: %v", err)
	}

	// Install an in-flight dircache for include so a canceled scan hits
	// context.Canceled in ReadDir.
	dc := &dircache{wait: make(chan struct{})}
	scanDeps.fs.dircache.Store(path.JoinRoot(dir, "include"), dc)

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	req := Request{
		Sources: []path.Path{"src/a.cc"},
		Dirs:    []path.Path{"include"},
	}
	// Run two canceled scans to cross the two-scan admission threshold and
	// verify neither entries nor seen hashes are populated.
	for range 2 {
		_, _ = scanDeps.Scan(cctx, dir, req)
	}
	if entries, seen := len(scanDeps.fs.searchLists.entries), len(scanDeps.fs.searchLists.seen); entries != 0 || seen != 0 {
		t.Fatalf("after canceled scans: entries=%d seen=%d; want 0, 0", entries, seen)
	}

	// Finish populating the dircache and run two healthy scans to confirm
	// the healthy searchList is promoted and finds h.h.
	dc.initial = map[string]struct{}{"h.h": {}}
	close(dc.wait)
	dc.ready.Store(true)

	want := []path.Path{"include", "include/h.h", "src", "src/a.cc"}
	for i := range 2 {
		got, err := scanDeps.Scan(ctx, dir, req)
		if err != nil {
			t.Fatalf("healthy Scan #%d: %v", i, err)
		}
		if diff := cmp.Diff(want, got, cmpopts.SortSlices(func(a, b path.Path) bool { return a < b })); diff != "" {
			t.Errorf("healthy Scan #%d diff -want +got:\n%s", i, diff)
		}
	}
}

// TestScanDeps_SearchListConcurrentUpdate stresses concurrent Scan and
// static-dir updates under -race and verifies that no stale searchList
// remains cached after all updates finish.
func TestScanDeps_SearchListConcurrentUpdate(t *testing.T) {
	ctx := t.Context()
	dir := tempDir(t)
	const nFiles = 32
	var src strings.Builder
	for i := range nFiles {
		fmt.Fprintf(&src, "#include \"h%d.h\"\n", i)
	}
	writeFiles(t, dir, map[string]string{
		"src/a.cc": src.String(),
	})
	if err := os.MkdirAll(filepath.Join(dir, "include"), 0755); err != nil {
		t.Fatal(err)
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	scanDeps := New(ctx, hashFS, Options{BuildDir: filepath.Join(dir, "out/siso")})
	req := Request{
		Sources: []path.Path{"src/a.cc"},
		Dirs:    []path.Path{"include", "late_dir"},
	}

	// Prime searchList (two scans for promotion) while include is empty and
	// late_dir does not exist.
	for range 2 {
		if _, err := scanDeps.Scan(ctx, dir, req); err != nil {
			t.Fatalf("initial Scan: %v", err)
		}
	}

	done := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
					if _, err := scanDeps.Scan(ctx, dir, req); err != nil {
						t.Errorf("concurrent Scan: %v", err)
						return
					}
				}
			}
		})
	}

	if err := hashFS.Mkdir(ctx, dir, "late_dir", nil, nil); err != nil {
		t.Fatal(err)
	}
	for i := range nFiles {
		subdir := "include"
		if i%2 == 1 {
			subdir = "late_dir"
		}
		fname := path.FromClean(fmt.Sprintf("%s/h%d.h", subdir, i))
		if err := hashFS.WriteFile(ctx, dir, fname, nil, false, time.Now(), nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	close(done)
	wg.Wait()

	got, err := scanDeps.Scan(ctx, dir, req)
	if err != nil {
		t.Fatalf("final Scan: %v", err)
	}
	want := []path.Path{"include", "late_dir", "src", "src/a.cc"}
	for i := range nFiles {
		subdir := "include"
		if i%2 == 1 {
			subdir = "late_dir"
		}
		want = append(want, path.FromClean(fmt.Sprintf("%s/h%d.h", subdir, i)))
	}
	if diff := cmp.Diff(want, got, cmpopts.SortSlices(func(a, b path.Path) bool { return a < b })); diff != "" {
		t.Errorf("final Scan diff -want +got:\n%s", diff)
	}
}

// TestScanDeps_Missing checks that a scan finds neither the files that
// Request.Missing reports as missing nor the headers that only they
// include, and that it looks for a missing file's name in the later dirs.
func TestScanDeps_Missing(t *testing.T) {
	ctx := t.Context()
	dir := tempDir(t)

	for fname, content := range map[string]string{
		"apps/apps.cc": `
#include "gen/unreachable.h"
#include "gen/kept.h"
#include "gen/nonexistent.h"
`,
		"out/gen/unreachable.h": `
#include "gen/only.h"
#include "base/static.h"
`,
		"out/gen/only.h":             ``,
		"out/gen/kept.h":             ``,
		"base/static.h":              ``,
		"fallback/gen/unreachable.h": ``,
	} {
		fname := filepath.Join(dir, fname)
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fname, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	scanDeps := New(ctx, hashFS, Options{})
	scan := func(missing ...path.Path) ([]path.Path, []path.Path) {
		t.Helper()
		req := Request{
			Sources: []path.Path{"apps/apps.cc"},
			Dirs:    []path.Path{"out", "fallback", ""},
		}
		var probed []path.Path
		if len(missing) > 0 {
			req.Missing = func(f path.Path) bool {
				probed = append(probed, f)
				return slices.Contains(missing, f)
			}
		}
		got, err := scanDeps.Scan(ctx, dir, req)
		if err != nil {
			t.Fatalf("Scan(missing=%q)=%v; want nil err", missing, err)
		}
		return got, probed
	}
	check := func(got []path.Path, want, notWant []path.Path) {
		t.Helper()
		for _, f := range want {
			if !slices.Contains(got, f) {
				t.Errorf("Scan()=%q; want %q in it", got, f)
			}
		}
		for _, f := range notWant {
			if slices.Contains(got, f) {
				t.Errorf("Scan()=%q; don't want %q in it", got, f)
			}
		}
	}
	all := []path.Path{"out/gen/unreachable.h", "out/gen/only.h", "base/static.h", "out/gen/kept.h"}
	got, _ := scan()
	check(got, all, []path.Path{"fallback/gen/unreachable.h"})
	got, probed := scan("out/gen/unreachable.h", "out/gen/nonexistent.h")
	check(got,
		[]path.Path{"out/gen/kept.h", "fallback/gen/unreachable.h"},
		[]path.Path{"out/gen/unreachable.h", "out/gen/only.h", "base/static.h"})
	if slices.Contains(probed, "out/gen/nonexistent.h") {
		t.Errorf("Request.Missing was called for non-existent file out/gen/nonexistent.h (probed=%q)", probed)
	}
	// The next scan doesn't keep the missing files of the one before.
	got, _ = scan()
	check(got, all, nil)
}

// TestScanDeps_MissingConcurrent exercises concurrent scans where some
// callers treat a shared header as missing while others scan it, ensuring
// the shared fs.files cache stays race-free and isolated per scan.
func TestScanDeps_MissingConcurrent(t *testing.T) {
	ctx := t.Context()
	dir := tempDir(t)

	for fname, content := range map[string]string{
		"apps/apps.cc":          `#include "gen/shared.h"` + "\n",
		"out/gen/shared.h":      `#include "base/static.h"` + "\n",
		"base/static.h":         ``,
		"fallback/gen/shared.h": ``,
	} {
		full := filepath.Join(dir, fname)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)

	for round := range 5 {
		scanDeps := New(ctx, hashFS, Options{})
		var wg sync.WaitGroup
		for g := range 8 {
			markMissing := g%2 == 0
			wg.Go(func() {
				req := Request{
					Sources: []path.Path{"apps/apps.cc"},
					Dirs:    []path.Path{"out", "fallback", ""},
				}
				if markMissing {
					req.Missing = func(f path.Path) bool { return f == "out/gen/shared.h" }
				}
				got, err := scanDeps.Scan(ctx, dir, req)
				if err != nil {
					t.Errorf("round %d g %d: Scan() err = %v", round, g, err)
					return
				}
				if markMissing {
					if slices.Contains(got, "out/gen/shared.h") || slices.Contains(got, "base/static.h") {
						t.Errorf("round %d g %d (missing): got %q; unexpected out/gen/shared.h or base/static.h", round, g, got)
					}
					if !slices.Contains(got, "fallback/gen/shared.h") {
						t.Errorf("round %d g %d (missing): got %q; want fallback/gen/shared.h", round, g, got)
					}
					return
				}
				if !slices.Contains(got, "out/gen/shared.h") || !slices.Contains(got, "base/static.h") {
					t.Errorf("round %d g %d (present): got %q; want out/gen/shared.h and base/static.h", round, g, got)
				}
				if slices.Contains(got, "fallback/gen/shared.h") {
					t.Errorf("round %d g %d (present): got %q; unexpected fallback/gen/shared.h", round, g, got)
				}
			})
		}
		wg.Wait()
	}
}

// TestScanDeps_MissingSymlinkTarget checks that a symlink whose resolved
// target is rejected by Request.Missing is treated as missing (omitting the
// symlink, its target, and its transitive includes, and falling through to
// later include dirs) without poisoning a subsequent scan without Missing.
func TestScanDeps_MissingSymlinkTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink test on windows")
	}
	ctx := t.Context()
	dir := tempDir(t)

	for fname, content := range map[string]string{
		"apps/apps.cc": `#include "gen/link.h"
`,
		"out/gen/real/unreach.h": `#include "base/only.h"
`,
		"base/only.h":         ``,
		"fallback/gen/link.h": ``,
	} {
		fname := filepath.Join(dir, fname)
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fname, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("real/unreach.h", filepath.Join(dir, "out/gen/link.h")); err != nil {
		t.Fatal(err)
	}

	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	scanDeps := New(ctx, hashFS, Options{})

	got, err := scanDeps.Scan(ctx, dir, Request{
		Sources: []path.Path{"apps/apps.cc"},
		Dirs:    []path.Path{"out", "fallback", ""},
		Missing: func(f path.Path) bool { return f == "out/gen/real/unreach.h" },
	})
	if err != nil {
		t.Fatalf("Scan(missing)=%v; want nil err", err)
	}
	for _, unwanted := range []path.Path{"out/gen/link.h", "out/gen/real/unreach.h", "base/only.h"} {
		if slices.Contains(got, unwanted) {
			t.Errorf("Scan(missing)=%q; unexpected %q", got, unwanted)
		}
	}
	if !slices.Contains(got, "fallback/gen/link.h") {
		t.Errorf("Scan(missing)=%q; want fallback/gen/link.h", got)
	}

	gotPresent, err := scanDeps.Scan(ctx, dir, Request{
		Sources: []path.Path{"apps/apps.cc"},
		Dirs:    []path.Path{"out", "fallback", ""},
	})
	if err != nil {
		t.Fatalf("Scan(present)=%v; want nil err", err)
	}
	for _, want := range []path.Path{"out/gen/link.h", "out/gen/real/unreach.h", "base/only.h"} {
		if !slices.Contains(gotPresent, want) {
			t.Errorf("Scan(present)=%q; want %q", gotPresent, want)
		}
	}
	if slices.Contains(gotPresent, "fallback/gen/link.h") {
		t.Errorf("Scan(present)=%q; unexpected fallback/gen/link.h", gotPresent)
	}
}

// TestScanDeps_BackslashInclude verifies that an #include path containing a
// backslash separator or a redundant slash resolves to a clean forward-slash
// dependency path. Headers generated on Windows contain such paths. A
// non-normalized path would be placed under a wrong directory in the remote
// input tree, so the remote compiler could not find the header.
func TestScanDeps_BackslashInclude(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("backslashes are only path separators on Windows")
	}
	ctx := t.Context()
	dir := tempDir(t)

	for fname, content := range map[string]string{
		// Mimics a generated header: os.path.join produced the backslash and
		// string concatenation produced the redundant "//".
		"gen/forward.h": `
#include "base//nested\header.h"
`,
		"base/nested/header.h": ``,
		"apps/apps.cc": `
#include "gen/forward.h"
`,
	} {
		fname := filepath.Join(dir, fname)
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fname, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	scanDeps := New(ctx, hashFS, Options{})
	req := Request{
		Sources: []path.Path{"apps/apps.cc"},
		Dirs:    []path.Path{""},
	}
	got, err := scanDeps.Scan(ctx, dir, req)
	if err != nil {
		t.Fatalf("Scan()=%v; want nil err", err)
	}

	// The backslash+redundant-slash include must resolve to a clean path.
	const want = path.Path("base/nested/header.h")
	if !slices.Contains(got, want) {
		t.Errorf("scandeps did not resolve backslash include to %q; got %q", want, got)
	}
	// No returned dependency may retain a backslash or a redundant slash.
	for _, p := range got {
		if strings.ContainsRune(string(p), '\\') || strings.Contains(string(p), "//") {
			t.Errorf("scandeps returned non-normalized path %q", p)
		}
	}
}

// TestScanDeps_BackslashFirstInclude verifies that #include paths whose
// first separator is a backslash resolve to clean forward-slash paths on
// Windows.
func TestScanDeps_BackslashFirstInclude(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("backslashes are only path separators on Windows")
	}
	ctx := t.Context()
	dir := tempDir(t)

	for fname, content := range map[string]string{
		"apps/apps.cc": `
#include "gen\forward.h"
#include ".\local.h"
#include "..\lib\sibling.h"
`,
		"apps/local.h":  ``,
		"gen/forward.h": ``,
		"lib/sibling.h": ``,
	} {
		fname := filepath.Join(dir, fname)
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fname, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	scanDeps := New(ctx, hashFS, Options{})
	req := Request{
		Sources: []path.Path{"apps/apps.cc"},
		Dirs:    []path.Path{""},
	}
	got, err := scanDeps.Scan(ctx, dir, req)
	if err != nil {
		t.Fatalf("Scan()=%v; want nil err", err)
	}

	for _, want := range []path.Path{"apps/local.h", "gen/forward.h", "lib/sibling.h"} {
		if !slices.Contains(got, want) {
			t.Errorf("scandeps did not resolve backslash include to %q; got %q", want, got)
		}
	}
	for _, p := range got {
		if strings.ContainsRune(string(p), '\\') {
			t.Errorf("scandeps returned non-normalized path %q", p)
		}
	}
}

func TestScanDeps_SelfIncludeInCommentAndMacroInclude(t *testing.T) {
	ctx := t.Context()
	dir := tempDir(t)

	for fname, content := range map[string]string{
		"third_party/vulkan-deps/vulkan-validation-layers/src/layers/external/vma/vk_mem_alloc.h": `

#ifndef AMD_VULKAN_MEMORY_ALLOCATOR_H
#define AMD_VULKAN_MEMORY_ALLOCATOR_H

/*
    #include "vk_mem_alloc.h"
*/
#if !defined(VMA_CONFIGURATION_USER_INCLUDES_H)
    #include <mutex>
#else
    #include VMA_CONFIGURATION_USER_INCLUDES_H
#endif

#endif
`,
		"apps/apps.cc": `
#include "vma/vk_mem_alloc.h"
`,
	} {
		fname := filepath.Join(dir, fname)
		err := os.MkdirAll(filepath.Dir(fname), 0755)
		if err != nil {
			t.Fatal(err)
		}
		err = os.WriteFile(fname, []byte(content), 0644)
		if err != nil {
			t.Fatal(err)
		}
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	scanDeps := New(ctx, hashFS, Options{})

	req := Request{
		Sources: []path.Path{
			"apps/apps.cc",
		},
		Dirs: []path.Path{
			"",
			"third_party/vulkan-deps/vulkan-validation-layers/src/layers/external",
		},
	}
	got, err := scanDeps.Scan(ctx, dir, req)
	if err != nil {
		t.Errorf("scandeps()=%v, %v; want nil err", got, err)
	}

	want := []path.Path{
		"apps",
		"apps/apps.cc",
		"third_party/vulkan-deps/vulkan-validation-layers/src/layers/external",
		"third_party/vulkan-deps/vulkan-validation-layers/src/layers/external/vma",
		"third_party/vulkan-deps/vulkan-validation-layers/src/layers/external/vma/vk_mem_alloc.h",
	}
	if diff := cmp.Diff(want, got, cmpopts.SortSlices(func(a, b path.Path) bool { return a < b })); diff != "" {
		t.Errorf("scandeps diff -want +got:\n%s", diff)
	}
}

func TestScanDeps_IncludeByDifferentMacroValue(t *testing.T) {
	ctx := t.Context()
	dir := tempDir(t)

	for fname, content := range map[string]string{
		"third_party/harfbuzz-ng/src/src/hb-subset.cc": `
#include "hb-ot-post-table.hh"
#include "hb-ot-cff1-table.hh"
`,
		"third_party/harfbuzz-ng/src/src/hb-ot-post-table.hh": `
#ifndef HB_OT_POST_TABLE_HH
#define HB_OT_POST_TABLE_HH

#define HB_STRING_ARRAY_NAME format1_names
#define HB_STRING_ARRAY_LIST "hb-ot-post-macroman.hh"
#include "hb-string-array.hh"
#undef HB_STRING_ARRAY_LIST
#undef HB_STRING_ARRAY_NAME

#endif
`,
		"third_party/harfbuzz-ng/src/src/hb-ot-cff1-table.hh": `
#ifndef HB_OT_CFF1_TABLE_HH
#define HB_OT_CFF1_TABLE_HH

#define HB_STRING_ARRAY_NAME cff1_std_strings
#define HB_STRING_ARRAY_LIST "hb-ot-cff1-std-str.hh"
#include "hb-string-array.hh"
#undef HB_STRING_ARRAY_LIST
#undef HB_STRING_ARRAY_NAME

#endif
`,
		"third_party/harfbuzz-ng/src/src/hb-string-array.hh": `
#ifndef HB_STRING_ARRAY_HH
#if 0 /* Make checks happy. */
#define HB_STRING_ARRAY_HH
#endif

#include HB_STRING_ARRAY_LIST

#endif
`,
		"third_party/harfbuzz-ng/src/src/hb-ot-post-macroman.hh": "",
		"third_party/harfbuzz-ng/src/src/hb-ot-cff1-std-str.hh":  "",
	} {
		fname := filepath.Join(dir, fname)
		err := os.MkdirAll(filepath.Dir(fname), 0755)
		if err != nil {
			t.Fatal(err)
		}
		err = os.WriteFile(fname, []byte(content), 0644)
		if err != nil {
			t.Fatal(err)
		}
	}

	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	scanDeps := New(ctx, hashFS, Options{})

	req := Request{
		Sources: []path.Path{
			"third_party/harfbuzz-ng/src/src/hb-subset.cc",
		},
		Dirs: []path.Path{
			"",
			"third_party/harfbuzz-ng/src/src",
		},
	}
	got, err := scanDeps.Scan(ctx, dir, req)
	if err != nil {
		t.Errorf("scandeps()=%v, %v; want nil err", got, err)
	}

	want := []path.Path{
		"third_party/harfbuzz-ng/src/src",
		"third_party/harfbuzz-ng/src/src/hb-subset.cc",
		"third_party/harfbuzz-ng/src/src/hb-ot-post-table.hh",
		"third_party/harfbuzz-ng/src/src/hb-ot-cff1-table.hh",
		"third_party/harfbuzz-ng/src/src/hb-string-array.hh",
		"third_party/harfbuzz-ng/src/src/hb-ot-post-macroman.hh",
		"third_party/harfbuzz-ng/src/src/hb-ot-cff1-std-str.hh",
	}
	if diff := cmp.Diff(want, got, cmpopts.SortSlices(func(a, b path.Path) bool { return a < b })); diff != "" {
		t.Errorf("scandeps diff -want +got:\n%s", diff)
	}
}

func TestScanDeps_Framework(t *testing.T) {
	ctx := t.Context()
	dir := tempDir(t)

	for fname, content := range map[string]string{
		"app/app.mm": `
#import <Foo/Bar.h>
`,
		"out/siso/Foo.framework/Versions/A/Headers/Bar.h": `
// Bar.h
#import "Baz.h"
`,
		"out/siso/Foo.framework/Versions/A/Headers/Baz.h": `
// Baz.h
`,
	} {
		fname := filepath.Join(dir, fname)
		err := os.MkdirAll(filepath.Dir(fname), 0755)
		if err != nil {
			t.Fatal(err)
		}
		err = os.WriteFile(fname, []byte(content), 0644)
		if err != nil {
			t.Fatal(err)
		}
	}
	err := os.Symlink("Versions/Current/Headers", filepath.Join(dir, "out/siso/Foo.framework/Headers"))
	if err != nil {
		t.Fatal(err)
	}
	err = os.Symlink("A", filepath.Join(dir, "out/siso/Foo.framework/Versions/Current"))
	if err != nil {
		t.Fatal(err)
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	scanDeps := New(ctx, hashFS, Options{})

	req := Request{
		Sources: []path.Path{
			"app/app.mm",
		},
		Dirs: []path.Path{},
		Frameworks: []path.Path{
			"out/siso",
		},
		Sysroots: []path.Path{},
	}
	got, err := scanDeps.Scan(ctx, dir, req)
	if err != nil {
		t.Errorf("scandeps()=%v, %v; want nil err", got, err)
	}

	// symlink to dir (Foo.framework/Headers) and real dir
	// for the symlink (Foo.framework/Versions/Current/Headers).
	want := []path.Path{
		"app",
		"app/app.mm",
		"out/siso",
		"out/siso/Foo.framework/Headers",
		"out/siso/Foo.framework/Headers/Bar.h",
		"out/siso/Foo.framework/Headers/Baz.h",
		"out/siso/Foo.framework/Versions/A/Headers",
		"out/siso/Foo.framework/Versions/Current",
	}
	if diff := cmp.Diff(want, got, cmpopts.SortSlices(func(a, b path.Path) bool { return a < b })); diff != "" {
		t.Errorf("scandeps diff -want +got:\n%s", diff)
	}
}

func TestScanDeps_IQuoteDirs(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		want  []path.Path
	}{
		{
			name: "DoubleQuoteInclude",
			files: map[string]string{
				"a.cc": `
#include "header.h"
`,
				"i/header.h": `
`,
				"iquote/header.h": `
`,
				"iquote2/header.h": `
`,
			},
			want: []path.Path{
				".",
				"a.cc",
				"i",
				"iquote",
				"iquote/header.h",
				"iquote2",
			},
		},
		{
			name: "AngleBracketInclude",
			files: map[string]string{
				"a.cc": `
#include <header.h>
`,
				"i/header.h": `
`,
				"iquote/header.h": `
`,
			},
			want: []path.Path{
				".",
				"a.cc",
				"i",
				"i/header.h",
				"iquote",
			},
		},
		{
			name: "BothStyleInclude",
			files: map[string]string{
				"a.cc": `
#include "header.h"
`,
				"i/header.h": `
`,
				"iquote/header.h": `
#include <header.h>
`,
			},
			want: []path.Path{
				".",
				"a.cc",
				"i",
				"i/header.h",
				"iquote",
				"iquote/header.h",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			dir := tempDir(t)

			for fname, content := range tt.files {
				fname := filepath.Join(dir, fname)
				err := os.MkdirAll(filepath.Dir(fname), 0755)
				if err != nil {
					t.Fatal(err)
				}
				err = os.WriteFile(fname, []byte(content), 0644)
				if err != nil {
					t.Fatal(err)
				}
			}

			hashFS, err := hashfs.New(ctx, hashfs.Option{})
			if err != nil {
				t.Fatal(err)
			}
			scanDeps := New(ctx, hashFS, Options{})

			req := Request{
				Sources: []path.Path{
					"a.cc",
				},
				Dirs: []path.Path{
					"i",
				},
				QuoteDirs: []path.Path{
					"iquote",
					"iquote2",
				},
			}

			got, err := scanDeps.Scan(ctx, dir, req)
			if err != nil {
				t.Errorf("scandeps()=%v, %v; want nil err", got, err)
			}

			if diff := cmp.Diff(tt.want, got, cmpopts.SortSlices(func(a, b path.Path) bool { return a < b })); diff != "" {
				t.Errorf("scandeps diff -want +got:\n%s", diff)
			}
		})
	}
}

func TestScanDeps_AbsPath(t *testing.T) {
	ctx := t.Context()
	dir := tempDir(t)

	for fname, content := range map[string]string{
		"app/app.mm": `
#include "popup_swift.h"
`,
		"ios/popup_swift_bridge.h": `
#include "ios/ios_string.h"
`,
		"ios/ios_string.h": `
// ios_string.h
`,
		// A generator writes the OS-native absolute path into the header,
		// so on Windows the include contains single backslashes.
		"out/siso/gen/popup_swift.h": `
// generated by swiftc.py
` + fmt.Sprintf("#import \"%s\"\n", filepath.Join(dir, "ios/popup_swift_bridge.h")),
	} {
		fname := filepath.Join(dir, fname)
		err := os.MkdirAll(filepath.Dir(fname), 0755)
		if err != nil {
			t.Fatal(err)
		}
		err = os.WriteFile(fname, []byte(content), 0644)
		if err != nil {
			t.Fatal(err)
		}
	}

	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	scanDeps := New(ctx, hashFS, Options{})

	req := Request{
		Sources: []path.Path{
			"app/app.mm",
		},
		Dirs: []path.Path{
			"",
			"out/siso/gen",
		},
		Sysroots: []path.Path{},
	}
	got, err := scanDeps.Scan(ctx, dir, req)
	if err != nil {
		t.Errorf("scandeps()=%v, %v; want nil err", got, err)
	}

	want := []path.Path{
		".",
		"app",
		"app/app.mm",
		"ios",
		"ios/ios_string.h",
		"ios/popup_swift_bridge.h",
		"out/siso/gen",
		"out/siso/gen/popup_swift.h",
	}
	if diff := cmp.Diff(want, got, cmpopts.SortSlices(func(a, b path.Path) bool { return a < b })); diff != "" {
		t.Errorf("scandeps diff -want +got:\n%s", diff)
	}
}

// TestScanDeps_AbsPathMacroInclude verifies that a header reached via an
// absolute include path may contain an #include MACRO line, and that doing
// so does not break later relative includes of the same header after the
// macro is redefined.
func TestScanDeps_AbsPathMacroInclude(t *testing.T) {
	ctx := t.Context()
	dir := tempDir(t)

	for fname, content := range map[string]string{
		"apps/apps.cc": `
#define FOO_H "foo.h"
` + fmt.Sprintf("#include \"%s\"\n", filepath.Join(dir, "config.h")) + `
#include "config.h"
#include "redef.h"
#include "config.h"
`,
		"config.h": `
#include FOO_H
`,
		"redef.h": `
#define FOO_H "bar.h"
`,
		"foo.h": ``,
		"bar.h": ``,
	} {
		fname := filepath.Join(dir, fname)
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fname, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	scanDeps := New(ctx, hashFS, Options{})
	req := Request{
		Sources: []path.Path{"apps/apps.cc"},
		Dirs:    []path.Path{"."},
	}
	got, err := scanDeps.Scan(ctx, dir, req)
	if err != nil {
		t.Fatalf("Scan()=%v; want nil err", err)
	}

	for _, want := range []path.Path{"config.h", "foo.h", "redef.h", "bar.h"} {
		if !slices.Contains(got, want) {
			t.Errorf("scandeps did not resolve %q; got %q", want, got)
		}
	}
}

func TestScanDeps_SymlinkDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("no symlink on windows")
		return
	}

	ctx := t.Context()
	dir := tempDir(t)

	for fname, content := range map[string]string{
		"x/logging.cc": `
#include "base/logging.h"
`,
		"src/base/logging.h": `
#ifndef BASE_LOGGING_H_
#define BASE_LOGGING_H_

#include <stddef.h>

#endif
`,
	} {
		fname := filepath.Join(dir, fname)
		err := os.MkdirAll(filepath.Dir(fname), 0755)
		if err != nil {
			t.Fatal(err)
		}
		err = os.WriteFile(fname, []byte(content), 0644)
		if err != nil {
			t.Fatal(err)
		}
	}
	err := os.Symlink("../x", filepath.Join(dir, "src/symlink_to_code"))
	if err != nil {
		t.Fatal(err)
	}

	inputDeps := map[string][]string{
		"build/linux/debian_bullseye_amd64-sysroot:headers": {
			"build/linux/debian_bullseye_amd64-sysroot/usr/include/unistd.h",
		},
		"build/third_party/libc++/trunk/include:headers": {
			"build/third_party/libc++/trunk/include/__config",
			"build/third_party/libc++/trunk/include/atomic",
			"build/third_party/libc++/trunk/include/string",
			"build/third_party/libc++/trunk/include/vector",
		},
		"build/third_party/libc++:headers": {
			"build/third_party/libc++/trunk/__config_site",
			"build/third_party/libc++/trunk/include:headers",
		},
	}

	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	scanDeps := New(ctx, hashFS, Options{InputDeps: inputDeps})

	req := Request{
		Sources: []path.Path{
			"symlink_to_code/logging.cc",
		},
		Dirs: []path.Path{
			"",
			"build/third_party/libc++",
			"build/third_party/libc++/trunk/include",
		},
		Sysroots: []path.Path{
			"build/linux/debian_bullseye_amd64-sysroot",
		},
	}

	got, err := scanDeps.Scan(ctx, filepath.Join(dir, "src"), req)
	if err != nil {
		t.Errorf("scandeps()=%v, %v; want nil err", got, err)
	}

	// symlink_to_code is symlink but to outside of workspace.
	// hashfs Entries will resolve it as real one (i.e. directory)
	// when it goes outside of workspace.
	want := []path.Path{
		"base",
		"base/logging.h",
		"symlink_to_code",
		"symlink_to_code/logging.cc",
	}
	if diff := cmp.Diff(want, got, cmpopts.SortSlices(func(a, b path.Path) bool { return a < b })); diff != "" {
		t.Errorf("scandeps diff -want +got:\n%s", diff)
	}
}

func TestScanDeps_SymlinkIntermediateDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("no symlink on windows")
		return
	}
	ctx := t.Context()
	dir := tempDir(t)

	for fname, content := range map[string]string{
		"src/source.cc": `
#include <android/log.h>
`,
		"include/android/log.h": ``,
	} {
		fname := filepath.Join(dir, fname)
		err := os.MkdirAll(filepath.Dir(fname), 0755)
		if err != nil {
			t.Fatal(err)
		}
		err = os.WriteFile(fname, []byte(content), 0644)
		if err != nil {
			t.Fatal(err)
		}
	}
	err := os.MkdirAll(filepath.Join(dir, "include_vndk"), 0755)
	if err != nil {
		t.Fatal(err)
	}
	err = os.Symlink("../include/android", filepath.Join(dir, "include_vndk/android"))
	if err != nil {
		t.Fatal(err)
	}
	inputDeps := map[string][]string{
		"prebuilts/clang/host/linux-x86/clang-r563880:headers": {
			"prebuilts/clang/host/linux-x86/clang-r563880/bin/clang",
		},
		"prebuilts/gcc/linux-x86/host/x86_64-linux-glibc2.17-4.8/sysroot:headers": {
			"prebuilts/gcc/linux-x86/host/x86_64-linux-glibc2.17-4.8/sysroot/usr/include/unistd.h",
		},
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	scanDeps := New(ctx, hashFS, Options{InputDeps: inputDeps})
	req := Request{
		Sources: []path.Path{
			"src/source.cc",
		},
		Dirs: []path.Path{
			"include_vndk",
		},
		Sysroots: []path.Path{
			"prebuilts/clang/host/linux-x86/clang-r563880:headers",
			"prebuilts/gcc/linux-x86/host/x86_64-linux-glibc2.17-4.8/sysroot:headers",
		},
	}
	got, err := scanDeps.Scan(ctx, dir, req)
	if err != nil {
		t.Errorf("scandeps()=%v, %v; want nil err", got, err)
	}

	want := []path.Path{
		"include/android",
		"include_vndk",
		"include_vndk/android",
		"include_vndk/android/log.h",
		"src",
		"src/source.cc",
	}
	if diff := cmp.Diff(want, got, cmpopts.SortSlices(func(a, b path.Path) bool { return a < b })); diff != "" {
		t.Errorf("scandeps diff -want +got:\n%s", diff)
	}
}

func TestScanDeps_SymlinkDirSymlinkIntermediateDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("no symlink on windows")
		return
	}
	ctx := t.Context()
	dir := tempDir(t)

	for fname, content := range map[string]string{
		"src/source.cc": `
#include <utils/RWLock.h>
`,
		"system/core/libutils/include/utils/RWLock.h": `
#include <utils/Errors.h>
`,
		"system/core/libutils/binder/include/utils/Errors.h": ``,
	} {
		fname := filepath.Join(dir, fname)
		err := os.MkdirAll(filepath.Dir(fname), 0755)
		if err != nil {
			t.Fatal(err)
		}
		err = os.WriteFile(fname, []byte(content), 0644)
		if err != nil {
			t.Fatal(err)
		}
	}
	err := os.MkdirAll(filepath.Join(dir, "system/core/include"), 0755)
	if err != nil {
		t.Fatal(err)
	}
	err = os.Symlink("../libutils/include/utils/", filepath.Join(dir, "system/core/include/utils"))
	if err != nil {
		t.Fatal(err)
	}
	err = os.Symlink("../../binder/include/utils/Errors.h", filepath.Join(dir, "system/core/libutils/include/utils/Errors.h"))
	if err != nil {
		t.Fatal(err)
	}
	inputDeps := map[string][]string{
		"prebuilts/clang/host/linux-x86/clang-r563880:headers": {
			"prebuilts/clang/host/linux-x86/clang-r563880/bin/clang",
		},
		"prebuilts/gcc/linux-x86/host/x86_64-linux-glibc2.17-4.8/sysroot:headers": {
			"prebuilts/gcc/linux-x86/host/x86_64-linux-glibc2.17-4.8/sysroot/usr/include/unistd.h",
		},
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	scanDeps := New(ctx, hashFS, Options{InputDeps: inputDeps})
	req := Request{
		Sources: []path.Path{
			"src/source.cc",
		},
		Dirs: []path.Path{
			"system/core/include",
		},
		Sysroots: []path.Path{
			"prebuilts/clang/host/linux-x86/clang-r563880:headers",
			"prebuilts/gcc/linux-x86/host/x86_64-linux-glibc2.17-4.8/sysroot:headers",
		},
	}
	got, err := scanDeps.Scan(ctx, dir, req)
	if err != nil {
		t.Errorf("scandeps()=%v, %v; want nil err", got, err)
	}

	want := []path.Path{
		"src",
		"src/source.cc",
		"system/core/include",
		"system/core/include/utils",
		"system/core/include/utils/Errors.h",
		"system/core/include/utils/RWLock.h",
		"system/core/libutils/binder/include/utils/Errors.h",
		"system/core/libutils/include/utils",
		"system/core/libutils/include/utils/Errors.h",
	}
	if diff := cmp.Diff(want, got, cmpopts.SortSlices(func(a, b path.Path) bool { return a < b })); diff != "" {
		t.Errorf("scandeps diff -want +got:\n%s", diff)
	}
}

func TestScanDeps_SymlinkFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("no symlink on windows")
		return
	}
	ctx := t.Context()
	dir := tempDir(t)

	for fname, content := range map[string]string{
		"src/source.cc": `
#include <log/log_id.h>
`,
		"include/log/log_id.h": ``,
	} {
		fname := filepath.Join(dir, fname)
		err := os.MkdirAll(filepath.Dir(fname), 0755)
		if err != nil {
			t.Fatal(err)
		}
		err = os.WriteFile(fname, []byte(content), 0644)
		if err != nil {
			t.Fatal(err)
		}
	}
	err := os.MkdirAll(filepath.Join(dir, "include_vndk/log"), 0755)
	if err != nil {
		t.Fatal(err)
	}
	err = os.Symlink("../../include/log/log_id.h", filepath.Join(dir, "include_vndk/log/log_id.h"))
	if err != nil {
		t.Fatal(err)
	}
	inputDeps := map[string][]string{
		"prebuilts/clang/host/linux-x86/clang-r563880:headers": {
			"prebuilts/clang/host/linux-x86/clang-r563880/bin/clang",
		},
		"prebuilts/gcc/linux-x86/host/x86_64-linux-glibc2.17-4.8/sysroot:headers": {
			"prebuilts/gcc/linux-x86/host/x86_64-linux-glibc2.17-4.8/sysroot/usr/include/unistd.h",
		},
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	scanDeps := New(ctx, hashFS, Options{InputDeps: inputDeps})
	req := Request{
		Sources: []path.Path{
			"src/source.cc",
		},
		Dirs: []path.Path{
			"include_vndk",
		},
		Sysroots: []path.Path{
			"prebuilts/clang/host/linux-x86/clang-r563880:headers",
			"prebuilts/gcc/linux-x86/host/x86_64-linux-glibc2.17-4.8/sysroot:headers",
		},
	}
	got, err := scanDeps.Scan(ctx, dir, req)
	if err != nil {
		t.Errorf("scandeps()=%v, %v; want nil err", got, err)
	}

	want := []path.Path{
		"include/log/log_id.h",
		"include_vndk",
		"include_vndk/log",
		"include_vndk/log/log_id.h",
		"src",
		"src/source.cc",
	}
	if diff := cmp.Diff(want, got, cmpopts.SortSlices(func(a, b path.Path) bool { return a < b })); diff != "" {
		t.Errorf("scandeps diff -want +got:\n%s", diff)
	}

}

func TestScanDeps_MacroDefinedIncludeFlag(t *testing.T) {
	ctx := t.Context()
	dir := tempDir(t)
	for fname, content := range map[string]string{
		"config.h": `
#define RGX_BVNC_CORE_HEADER "cores/rgxcore_71.2.2448.1212.h"
`,
		"foo.cc": `
#include RGX_BVNC_CORE_HEADER
`,
		"cores/rgxcore_71.2.2448.1212.h": "",
	} {
		fname := filepath.Join(dir, fname)
		err := os.MkdirAll(filepath.Dir(fname), 0755)
		if err != nil {
			t.Fatal(err)
		}
		err = os.WriteFile(fname, []byte(content), 0644)
		if err != nil {
			t.Fatal(err)
		}
	}
	inputDeps := map[string][]string{}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	scanDeps := New(ctx, hashFS, Options{InputDeps: inputDeps})

	req := Request{
		Sources: []path.Path{
			"foo.cc",
		},
		Dirs: []path.Path{
			".",
		},
		Includes: []path.Path{
			"config.h",
		},
	}
	got, err := scanDeps.Scan(ctx, dir, req)
	if err != nil {
		t.Errorf("scandeps()=%v, %v; want nil err", got, err)
	}
	want := []path.Path{
		".",
		"config.h",
		"cores",
		"cores/rgxcore_71.2.2448.1212.h",
		"foo.cc",
	}
	if diff := cmp.Diff(want, got, cmpopts.SortSlices(func(a, b path.Path) bool { return a < b })); diff != "" {
		t.Errorf("scandeps diff -want +got:\n%s", diff)
	}
}

func TestScanDeps_PrematurePopDir(t *testing.T) {
	ctx := t.Context()
	dir := tempDir(t)

	for fname, content := range map[string]string{
		"apps/apps.cc": `
#include "check.h"
`,
		"redirect.h": `
#include "sub/sub.h"
`,
		"sub/sub.h": `
`,
		"OOPClasses/check.h": `
`,
	} {
		fname := filepath.Join(dir, fname)
		err := os.MkdirAll(filepath.Dir(fname), 0755)
		if err != nil {
			t.Fatal(err)
		}
		err = os.WriteFile(fname, []byte(content), 0644)
		if err != nil {
			t.Fatal(err)
		}
	}

	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	scanDeps := New(ctx, hashFS, Options{})

	req := Request{
		Sources: []path.Path{
			"apps/apps.cc",
		},
		Includes: []path.Path{
			"redirect.h",
		},
		Dirs: []path.Path{
			"",
			"OOPClasses",
		},
	}

	got, err := scanDeps.Scan(ctx, dir, req)
	if err != nil {
		t.Errorf("scandeps()=%v, %v; want nil err", got, err)
	}

	want := []path.Path{
		".",
		"apps",
		"apps/apps.cc",
		"redirect.h",
		"sub",
		"sub/sub.h",
		"OOPClasses",
		"OOPClasses/check.h",
	}
	if diff := cmp.Diff(want, got, cmpopts.SortSlices(func(a, b path.Path) bool { return a < b })); diff != "" {
		t.Errorf("scandeps diff -want +got:\n%s", diff)
	}
}

func setupScanDepsBench(b *testing.B) (*ScanDeps, string, Request) {
	b.Helper()
	ctx := b.Context()
	dir := tempDir(b)

	const numDirs = 64
	dirs := make([]path.Path, 0, numDirs+1)
	dirs = append(dirs, "")
	for i := range numDirs {
		d := fmt.Sprintf("inc%02d", i)
		full := filepath.Join(dir, d)
		if err := os.MkdirAll(full, 0755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(full, fmt.Sprintf("h%02d.h", i)), nil, 0644); err != nil {
			b.Fatal(err)
		}
		dirs = append(dirs, path.FromClean(d))
	}

	for fname, content := range map[string]string{
		"apps/apps.cc": `#include "apps/apps.h"
#include "h00.h"
#include "h01.h"
#include "h02.h"
`,
		"apps/apps.h": `#include "h03.h"
`,
	} {
		full := filepath.Join(dir, fname)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0644); err != nil {
			b.Fatal(err)
		}
	}

	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := hashFS.Close(context.WithoutCancel(ctx)); err != nil {
			b.Errorf("hashFS.Close: %v", err)
		}
	})
	scanDeps := New(ctx, hashFS, Options{})

	req := Request{
		Sources: []path.Path{"apps/apps.cc"},
		Dirs:    dirs,
	}

	// Warm up dircache and scanResult cache.
	if _, err := scanDeps.Scan(ctx, dir, req); err != nil {
		b.Fatal(err)
	}
	return scanDeps, dir, req
}

func BenchmarkScanDepsSerial(b *testing.B) {
	scanDeps, dir, req := setupScanDepsBench(b)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := scanDeps.Scan(ctx, dir, req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkScanDepsParallel(b *testing.B) {
	scanDeps, dir, req := setupScanDepsBench(b)
	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := scanDeps.Scan(ctx, dir, req); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func TestRecordGroup(t *testing.T) {
	s := scannerPool.New().(*scanner)
	for _, tc := range []struct {
		name string
		dur  time.Duration
	}{
		{`"b0_lo.h"`, 0},
		{`"b0_hi.h"`, 10*time.Millisecond - 1},
		{`"b1_lo.h"`, 10 * time.Millisecond},
		{`"b1_hi.h"`, 100*time.Millisecond - 1},
		{`"b2_lo.h"`, 100 * time.Millisecond},
		{`"b2_hi.h"`, time.Second - 1},
		{`"b3_lo.h"`, time.Second},
		{`"b3_hi.h"`, 10*time.Second - 1},
		{`"b4_lo.h"`, 10 * time.Second},
		{`"b4_hi.h"`, time.Minute - 1},
		{`<first_max.h>`, time.Minute},
		{`<tie_max.h>`, time.Minute},
		{`"faster.h"`, time.Second},
	} {
		s.recordGroup(tc.name, tc.dur)
	}
	wantDurs := [6]int{2, 2, 2, 3, 2, 2}
	if s.groupDurs != wantDurs {
		t.Errorf("groupDurs=%v; want %v", s.groupDurs, wantDurs)
	}
	if s.slowest != `<tie_max.h>` || s.slowestDur != time.Minute {
		t.Errorf("slowest=%q %s; want %q %s", s.slowest, s.slowestDur, `<tie_max.h>`, time.Minute)
	}
	wantStats := "ds:0 i:0 n:0 groups of 64 includes:2 10ms 2 100ms 2 1s 3 10s 2 1m 2 slowest up to <tie_max.h>:1m0s"
	if got := s.stats(); got != wantStats {
		t.Errorf("stats()=%q; want %q", got, wantStats)
	}
	s.reset(t.Context(), nil, "", nil, nil)
	if s.groupDurs != ([6]int{}) || s.slowest != "" || s.slowestDur != 0 {
		t.Errorf("after reset: groupDurs=%v slowest=%q %s; want zero", s.groupDurs, s.slowest, s.slowestDur)
	}
	wantZeroStats := "ds:0 i:0 n:0 groups of 64 includes:0 10ms 0 100ms 0 1s 0 10s 0 1m 0 slowest up to :0s"
	if got := s.stats(); got != wantZeroStats {
		t.Errorf("stats() after reset=%q; want %q", got, wantZeroStats)
	}
}

// TestScanDeps_IncludeOfDir checks that a dir that a file includes as if
// it were a header stays in the results when the scan finds a header in
// that dir again afterwards.
func TestScanDeps_IncludeOfDir(t *testing.T) {
	ctx := t.Context()
	dir := tempDir(t)
	writeFiles(t, dir, map[string]string{
		"src/a.cc": `
#include "foo/x.h"
#include "foo"
#include "foo/y.h"
`,
		"src/foo/x.h": "",
		"src/foo/y.h": "",
	})
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	scanDeps := New(ctx, hashFS, Options{})
	got, err := scanDeps.Scan(ctx, dir, Request{Sources: []path.Path{"src/a.cc"}})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	want := []path.Path{"src", "src/a.cc", "src/foo", "src/foo/x.h", "src/foo/y.h"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("scandeps diff -want +got:\n%s", diff)
	}
}

func TestScannerResetNameStates(t *testing.T) {
	s := scannerPool.New().(*scanner)

	// Run 1: allocate 3 nameStates and populate all fields.
	s.pushes = 5
	for i, name := range []string{"a.h", "b.h", "c.h"} {
		ns := s.state(name)
		ns.tried.Set(uint32(i))
		ns.tried.Set(65 + uint32(i))
		ns.next = i + 1
		ns.macroDirs = append(ns.macroDirs, dirRef{path: "inc", idx: uint32(i)})
		ns.stackTried = i + 2
	}
	if s.nstates != 3 || len(s.states) != 3 {
		t.Fatalf("after run 1: nstates=%d len(states)=%d; want 3, 3", s.nstates, len(s.states))
	}
	orig := slices.Clone(s.states)

	// Run 2 (shrink): reset and use only 1 nameState.
	s.reset(t.Context(), nil, "", nil, nil)
	if s.nstates != 0 || len(s.nameStates) != 0 || len(s.states) != 3 || s.pushes != 0 {
		t.Fatalf("after reset 1: nstates=%d len(nameStates)=%d len(states)=%d pushes=%d; want 0, 0, 3, 0", s.nstates, len(s.nameStates), len(s.states), s.pushes)
	}
	ns0 := s.state("x.h")
	if ns0 != orig[0] {
		t.Errorf("run 2 state(x.h)=%p; want reused %p", ns0, orig[0])
	}
	if ns0.tried.Contains(0) || ns0.tried.Contains(65) || ns0.next != 0 || len(ns0.macroDirs) != 0 || ns0.stackTried != 0 {
		t.Errorf("run 2 state(x.h) not clean: next=%d macroDirs=%v stackTried=%d", ns0.next, ns0.macroDirs, ns0.stackTried)
	}
	s.pushes = 2
	ns0.tried.Set(7)
	ns0.next = 4
	ns0.macroDirs = append(ns0.macroDirs, dirRef{path: "inc2", idx: 7})
	ns0.stackTried = 3

	// Run 3 (regrow past previous high-water mark): all entries must start clean.
	s.reset(t.Context(), nil, "", nil, nil)
	if s.pushes != 0 {
		t.Errorf("after reset 2: pushes=%d; want 0", s.pushes)
	}
	for i, name := range []string{"p.h", "q.h", "r.h", "s.h"} {
		ns := s.state(name)
		if i < len(orig) && ns != orig[i] {
			t.Errorf("run 3 state(%q)=%p; want reused %p", name, ns, orig[i])
		}
		if ns.tried.Contains(uint32(i)) || ns.tried.Contains(65+uint32(i)) || ns.tried.Contains(7) || ns.next != 0 || len(ns.macroDirs) != 0 || ns.stackTried != 0 {
			t.Errorf("run 3 state(%q) not clean: next=%d macroDirs=%v stackTried=%d", name, ns.next, ns.macroDirs, ns.stackTried)
		}
	}
	if s.nstates != 4 || len(s.states) != 4 {
		t.Errorf("after run 3: nstates=%d len(states)=%d; want 4, 4", s.nstates, len(s.states))
	}
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for fname, content := range files {
		fname := filepath.Join(dir, fname)
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fname, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestScanDeps_RepeatedInclude checks that each include of a name finds
// the next -I dir that has it, as #include_next does, until no dir is
// left.
func TestScanDeps_RepeatedInclude(t *testing.T) {
	ctx := t.Context()
	dir := tempDir(t)
	writeFiles(t, dir, map[string]string{
		"src/a.cc": `#include "x.h"
#include "y.h"
#include <foo.h>
`,
		"src/x.h": "#include <foo.h>\n",
		"src/y.h": `#include <foo.h>
#include <foo.h>
#include <foo.h>
`,
		"inc1/foo.h": "",
		"inc2/foo.h": "",
		"inc3/foo.h": "",
		"inc4/bar.h": "",
	})
	req := Request{
		Sources: []path.Path{"src/a.cc"},
		Dirs:    []path.Path{"inc1", "inc2", "inc4", "inc3"},
	}
	want := []path.Path{"inc1", "inc1/foo.h", "inc2", "inc2/foo.h", "inc3", "inc3/foo.h", "inc4", "src", "src/a.cc", "src/x.h", "src/y.h"}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	scanDeps := New(ctx, hashFS, Options{})
	for i := range 2 {
		got, err := scanDeps.Scan(ctx, dir, req)
		if err != nil {
			t.Fatalf("Scan: %v", err)
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("scan %d: scandeps diff -want +got:\n%s", i, diff)
		}
	}
}

func TestScannerSearchPathCursor(t *testing.T) {
	t.Run("misses_stay_at_end", func(t *testing.T) {
		ctx := t.Context()
		dir := tempDir(t)
		writeFiles(t, dir, map[string]string{
			"src/a.cc":   "",
			"inc1/foo.h": "",
			"inc2/foo.h": "",
			"inc3/foo.h": "",
			"inc4/bar.h": "",
		})
		hashFS, err := hashfs.New(ctx, hashfs.Option{})
		if err != nil {
			t.Fatal(err)
		}
		defer hashFS.Close(ctx)
		sd := New(ctx, hashFS, Options{})
		s := sd.fs.scanner(ctx, dir, nil, nil)
		defer s.Close()
		s.pushDir(ctx, "src")
		for _, d := range []path.Path{"inc1", "inc2", "inc4", "inc3"} {
			s.addDir(ctx, d)
		}

		wantPaths := []path.Path{"inc1/foo.h", "inc2/foo.h", "inc3/foo.h"}
		wantNext := []int{1, 2, 4}
		for i, want := range wantPaths {
			got, err := s.find(ctx, "<foo.h>")
			if err != nil || got != want {
				t.Fatalf("find %d: got %q, %v; want %q, nil", i, got, err, want)
			}
			if gotNext := s.state("foo.h").next; gotNext != wantNext[i] {
				t.Errorf("after find %d: next=%d; want %d", i, gotNext, wantNext[i])
			}
		}
		for _, inc := range []string{"<foo.h>", `"foo.h"`, `"foo.h"`} {
			if got, err := s.find(ctx, inc); err == nil {
				t.Fatalf("find(%s)=%q; want miss", inc, got)
			}
			if gotNext, want := s.state("foo.h").next, len(s.fsview.searchPaths); gotNext != want {
				t.Errorf("after miss %s: next=%d; want %d", inc, gotNext, want)
			}
		}
		for i := range 3 {
			if got, err := s.find(ctx, `"missing.h"`); err == nil {
				t.Fatalf("find missing %d=%q; want miss", i, got)
			}
			if gotNext, want := s.state("missing.h").next, len(s.fsview.searchPaths); gotNext != want {
				t.Errorf("after missing %d: next=%d; want %d", i, gotNext, want)
			}
		}
	})

	t.Run("macro_retry_and_exhaust", func(t *testing.T) {
		ctx := t.Context()
		dir := tempDir(t)
		writeFiles(t, dir, map[string]string{
			"inc1/other.h": "",
			"inc2/foo.h":   "#include MACRO\n",
			"inc2/bar.h":   "#include MACRO2\n",
			"inc2/m1.h":    "",
			"inc2/m2.h":    "",
			"inc3/baz.h":   "",
		})
		hashFS, err := hashfs.New(ctx, hashfs.Option{})
		if err != nil {
			t.Fatal(err)
		}
		defer hashFS.Close(ctx)
		sd := New(ctx, hashFS, Options{})
		s := sd.fs.scanner(ctx, dir, nil, nil)
		defer s.Close()
		for _, d := range []path.Path{"inc1", "inc2", "inc3"} {
			s.addDir(ctx, d)
		}

		// Trigger the macroInclude alias case: inc2/foo.h is first seen via
		// "./foo.h", so "foo.h" does not get inc2 appended to macroDirs and
		// relies on ns.next staying at inc2's index while inc2 is untried.
		s.setMacros(map[string]string{"MACRO": `"m1.h"`, "MACRO2": `"m1.h"`})
		if got, err := s.find(ctx, `"./foo.h"`); err != nil || got != "inc2/foo.h" {
			t.Fatalf("find(./foo.h)=%q, %v; want inc2/foo.h, nil", got, err)
		}
		s.macros["MACRO"] = append(s.macros["MACRO"], `"m2.h"`)
		if got, err := s.find(ctx, "<foo.h>"); err != nil || got != "inc2/foo.h" {
			t.Fatalf("find(<foo.h>) 1=%q, %v; want inc2/foo.h, nil", got, err)
		}
		if gotNext := s.state("foo.h").next; gotNext != 1 {
			t.Errorf("after macro match with untried dir: next=%d; want 1", gotNext)
		}
		// Second lookup still reaches inc2/foo.h via tail, then advances past inc2.
		if got, err := s.find(ctx, "<foo.h>"); err != nil || got != "inc2/foo.h" {
			t.Fatalf("find(<foo.h>) 2=%q, %v; want inc2/foo.h, nil", got, err)
		}
		if gotNext := s.state("foo.h").next; gotNext != 2 {
			t.Errorf("after macro match exhausted: next=%d; want 2", gotNext)
		}
		for i := range 2 {
			if got, err := s.find(ctx, "<foo.h>"); err == nil {
				t.Fatalf("find(<foo.h>) miss %d=%q; want miss", i, got)
			}
			if gotNext, want := s.state("foo.h").next, len(s.fsview.searchPaths); gotNext != want {
				t.Errorf("after macro miss %d: next=%d; want %d", i, gotNext, want)
			}
		}

		// Standard macroDirs retry path also stays at len(searchPaths) once exhausted.
		if got, err := s.find(ctx, "<bar.h>"); err != nil || got != "inc2/bar.h" {
			t.Fatalf("find(<bar.h>) 1=%q, %v; want inc2/bar.h, nil", got, err)
		}
		s.macros["MACRO2"] = append(s.macros["MACRO2"], `"m2.h"`)
		if got, err := s.find(ctx, "<bar.h>"); err != nil || got != "inc2/bar.h" {
			t.Fatalf("find(<bar.h>) 2=%q, %v; want inc2/bar.h, nil", got, err)
		}
		if got, err := s.find(ctx, "<bar.h>"); err != nil || got != "inc2/bar.h" {
			t.Fatalf("find(<bar.h>) 3=%q, %v; want inc2/bar.h, nil", got, err)
		}
		for i := range 2 {
			if got, err := s.find(ctx, "<bar.h>"); err == nil {
				t.Fatalf("find(<bar.h>) miss %d=%q; want miss", i, got)
			}
			if gotNext, want := s.state("bar.h").next, len(s.fsview.searchPaths); gotNext != want {
				t.Errorf("after bar.h miss %d: next=%d; want %d", i, gotNext, want)
			}
		}
	})

	t.Run("abs_include_appends_dot", func(t *testing.T) {
		ctx := t.Context()
		dir := tempDir(t)
		writeFiles(t, dir, map[string]string{
			"foo.h":      "",
			"abs.h":      "",
			"inc1/foo.h": "",
			"inc2/bar.h": "",
		})
		hashFS, err := hashfs.New(ctx, hashfs.Option{})
		if err != nil {
			t.Fatal(err)
		}
		defer hashFS.Close(ctx)
		sd := New(ctx, hashFS, Options{})
		s := sd.fs.scanner(ctx, dir, nil, nil)
		defer s.Close()
		for _, d := range []path.Path{"inc1", "inc2"} {
			s.addDir(ctx, d)
		}

		if got, err := s.find(ctx, "<foo.h>"); err != nil || got != "inc1/foo.h" {
			t.Fatalf("find 1=%q, %v; want inc1/foo.h, nil", got, err)
		}
		if got, err := s.find(ctx, "<foo.h>"); err == nil {
			t.Fatalf("find 2=%q; want miss", got)
		}
		if gotNext, want := s.state("foo.h").next, len(s.fsview.searchPaths); gotNext != want {
			t.Fatalf("before abs include: next=%d; want %d", gotNext, want)
		}

		absInc := `"` + filepath.Join(dir, "abs.h") + `"`
		if got, err := s.find(ctx, absInc); err != nil || got != "abs.h" {
			t.Fatalf("find(%s)=%q, %v; want abs.h, nil", absInc, got, err)
		}
		if len(s.fsview.searchPaths) != 3 {
			t.Fatalf("len(searchPaths)=%d; want 3 after abs include appended '.'", len(s.fsview.searchPaths))
		}
		if got, err := s.find(ctx, "<foo.h>"); err != nil || got != "foo.h" {
			t.Fatalf("find after abs include=%q, %v; want foo.h, nil", got, err)
		}
		if gotNext, want := s.state("foo.h").next, len(s.fsview.searchPaths); gotNext != want {
			t.Errorf("after dot match: next=%d; want %d", gotNext, want)
		}
	})
}

// TestScanDeps_IncludeOfDirDropped checks that a dir included as a header
// and never visited again is dropped from results.
func TestScanDeps_IncludeOfDirDropped(t *testing.T) {
	ctx := t.Context()
	dir := tempDir(t)
	writeFiles(t, dir, map[string]string{
		"src/a.cc": `#include "foo/x.h"
#include "foo"
`,
		"src/foo/x.h": "",
	})
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	scanDeps := New(ctx, hashFS, Options{})
	got, err := scanDeps.Scan(ctx, dir, Request{Sources: []path.Path{"src/a.cc"}})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	want := []path.Path{"src", "src/a.cc", "src/foo/x.h"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("scandeps diff -want +got:\n%s", diff)
	}
}

// TestScanDeps_UnvisitPreVisitedMissingSymlink checks that a file already
// marked visited via InputDeps is dropped from results when opened as an
// include whose symlink target is rejected by Request.Missing.
func TestScanDeps_UnvisitPreVisitedMissingSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink test on windows")
	}
	ctx := t.Context()
	dir := tempDir(t)
	writeFiles(t, dir, map[string]string{
		"src/a.cc":     "#include \"link.h\"\n",
		"src/target.h": "",
	})
	if err := os.Symlink("target.h", filepath.Join(dir, "src/link.h")); err != nil {
		t.Fatal(err)
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	scanDeps := New(ctx, hashFS, Options{
		InputDeps: map[string][]string{
			"src": {"src/link.h"},
		},
	})
	got, err := scanDeps.Scan(ctx, dir, Request{
		Sources: []path.Path{"src/a.cc"},
		Missing: func(f path.Path) bool { return f == "src/target.h" },
	})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	want := []path.Path{"src", "src/a.cc"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("scandeps diff -want +got:\n%s", diff)
	}
}

// TestFSViewResultsUnvisitedAndReset checks that revisiting a dir after it was
// dropped compacts duplicates in results, and that reset clears unvisited.
func TestFSViewResultsUnvisitedAndReset(t *testing.T) {
	ctx := t.Context()
	dir := tempDir(t)
	writeFiles(t, dir, map[string]string{
		"src/a.cc": `#include "foo/x.h"
#include "foo"
#include "foo/y.h"
`,
		"src/b.cc":    "#include \"foo/x.h\"\n",
		"src/foo/x.h": "",
		"src/foo/y.h": "",
	})
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	sd := New(ctx, hashFS, Options{})

	scanSource := func(s *scanner, src path.Path) []path.Path {
		s.addSource(ctx, src)
		for s.hasInputs() {
			names, err := s.nextInputs(ctx)
			if err != nil {
				t.Fatalf("nextInputs(%s): %v", src, err)
			}
			for _, name := range names {
				_, _ = s.find(ctx, name)
			}
		}
		return s.results()
	}

	// Run 1: visit src/foo, drop it via #include "foo", then revisit it via foo/y.h.
	s := scannerPool.New().(*scanner)
	s.reset(ctx, sd.fs, dir, nil, nil)
	got := scanSource(s, "src/a.cc")
	if !s.fsview.unvisited {
		t.Fatalf("run 1: unvisited=false; want true")
	}
	fooCount := 0
	for _, p := range s.fsview.order {
		if p == "src/foo" {
			fooCount++
		}
	}
	if fooCount != 2 {
		t.Fatalf("run 1: src/foo count in order=%d; want 2 (order=%q)", fooCount, s.fsview.order)
	}
	want := []path.Path{"src", "src/a.cc", "src/foo", "src/foo/x.h", "src/foo/y.h"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("run 1 results diff -want +got:\n%s", diff)
	}

	// Reset must clear unvisited and order before the next scan reuses s.
	s.reset(ctx, sd.fs, dir, nil, nil)
	if s.fsview.unvisited {
		t.Errorf("after reset: unvisited=true; want false")
	}
	if len(s.fsview.order) != 0 {
		t.Errorf("after reset: len(order)=%d; want 0", len(s.fsview.order))
	}

	// Run 2: scan without unvisiting anything on the same reset scanner.
	got = scanSource(s, "src/b.cc")
	if s.fsview.unvisited {
		t.Errorf("run 2: unvisited=true; want false")
	}
	want = []path.Path{"src", "src/b.cc", "src/foo", "src/foo/x.h"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("run 2 results diff -want +got:\n%s", diff)
	}
}

// TestScanDeps_QuoteIncludeOnDirStack checks that a scan looks for a name
// that it looked for before in the dirs that were pushed on the dir stack
// since, and again in the dirs below the dir where it found the name.
func TestScanDeps_QuoteIncludeOnDirStack(t *testing.T) {
	ctx := t.Context()
	dir := tempDir(t)
	writeFiles(t, dir, map[string]string{
		"src/a.cc": `#include <p.h>
#include "x.h"
#include <sub/q.h>
`,
		"src/x.h": "",
		"inc1/p.h": `#include "x.h"
#include "y.h"
`,
		"inc1/x.h":     "",
		"inc1/sub/q.h": "#include \"y.h\"\n",
		"inc1/sub/y.h": "",
		"inc2/y.h":     "",
	})
	req := Request{
		Sources: []path.Path{"src/a.cc"},
		Dirs:    []path.Path{"inc1", "inc2"},
	}
	want := []path.Path{"inc1", "inc1/p.h", "inc1/sub", "inc1/sub/q.h", "inc1/sub/y.h", "inc1/x.h", "inc2", "inc2/y.h", "src", "src/a.cc", "src/x.h"}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	scanDeps := New(ctx, hashFS, Options{})
	for i := range 2 {
		got, err := scanDeps.Scan(ctx, dir, req)
		if err != nil {
			t.Fatalf("Scan: %v", err)
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("scan %d: scandeps diff -want +got:\n%s", i, diff)
		}
	}
}

// TestScannerFindInStackWatermark checks that findInStack updates stackTried
// monotonically across pops and that macroCheck resets stackTried for a
// macro-aliased dirstack hit so the next lookup retries it.
func TestScannerFindInStackWatermark(t *testing.T) {
	ctx := t.Context()
	dir := tempDir(t)
	writeFiles(t, dir, map[string]string{
		"d1/h.h":  "#include MACRO\n",
		"d1/m1.h": "",
		"d1/m2.h": "",
		"d2/a.h":  "",
	})
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	sd := New(ctx, hashFS, Options{})
	s := sd.fs.scanner(ctx, dir, nil, nil)
	defer s.Close()
	s.setMacros(map[string]string{"MACRO": `"m1.h"`})

	// Push d2 (push 1) and miss "h.h" to advance stackTried to 1.
	s.pushDir(ctx, "d2")
	if got, err := s.find(ctx, `"h.h"`); err == nil {
		t.Fatalf("find(\"h.h\") on d2=%q; want miss", got)
	}
	ns := s.state("h.h")
	if ns.stackTried != 1 {
		t.Fatalf("after miss on d2: stackTried=%d; want 1", ns.stackTried)
	}

	// Push d1 (push 2) and hit d1/h.h via "./h.h" so s.macroInclude[d1/h.h] is set.
	s.pushDir(ctx, "d1")
	if got, err := s.find(ctx, `"./h.h"`); err != nil || got != "d1/h.h" {
		t.Fatalf("find(\"./h.h\")=%q, %v; want d1/h.h, nil", got, err)
	}
	s.popDir(ctx) // undo pushInputsWithDir from the "./h.h" hit

	// Add a new MACRO value and hit d1/h.h via "h.h". Because macroInclude already
	// tracks d1/h.h, macroDirs stays empty and macroCheck must reset stackTried.
	s.macros["MACRO"] = append(s.macros["MACRO"], `"m2.h"`)
	if got, err := s.find(ctx, `"h.h"`); err != nil || got != "d1/h.h" {
		t.Fatalf("find(\"h.h\") 1=%q, %v; want d1/h.h, nil", got, err)
	}
	s.popDir(ctx)
	if len(ns.macroDirs) != 0 {
		t.Errorf("after macro-aliased hit: macroDirs=%v; want empty", ns.macroDirs)
	}
	if ns.stackTried != 0 {
		t.Errorf("after macro-aliased hit: stackTried=%d; want 0", ns.stackTried)
	}

	// Retry "h.h": findInStack must hit d1/h.h again with macroDirs empty.
	if got, err := s.find(ctx, `"h.h"`); err != nil || got != "d1/h.h" {
		t.Fatalf("find(\"h.h\") 2=%q, %v; want d1/h.h, nil", got, err)
	}
	s.popDir(ctx)

	// Next lookup misses both d1 and d2 and advances stackTried to d1's push (2).
	if got, err := s.find(ctx, `"h.h"`); err == nil {
		t.Fatalf("find(\"h.h\") 3=%q; want miss", got)
	}
	if ns.stackTried != 2 {
		t.Fatalf("after miss on d1+d2: stackTried=%d; want 2", ns.stackTried)
	}

	// Pop d1 (leaving d2 at push 1) and miss again: stackTried must not decrease.
	s.popDir(ctx)
	if got, err := s.find(ctx, `"h.h"`); err == nil {
		t.Fatalf("find(\"h.h\") after pop=%q; want miss", got)
	}
	if ns.stackTried != 2 {
		t.Errorf("after pop and miss: stackTried=%d; want 2", ns.stackTried)
	}
}

// TestScanDeps_CancelStopsSlowScan checks that a slow scan checks the
// clock every includesPerClockRead includes for cancellation and timeout,
// names the slowest group, and does not misattribute empty macro groups.
func TestScanDeps_CancelStopsSlowScan(t *testing.T) {
	ctx := t.Context()
	dir := tempDir(t)
	files := map[string]string{}
	var src strings.Builder
	for i := range 2 * includesPerClockRead {
		fmt.Fprintf(&src, "#include \"h%d.h\"\n", i)
		files[fmt.Sprintf("src/h%d.h", i)] = ""
	}
	files["src/a.cc"] = src.String()

	// Build a second source whose middle group of includesPerClockRead
	// includes consists entirely of undefined macros (empty nextInputs batches).
	var emptyGroupSrc strings.Builder
	emptyGroupSrc.WriteString("#include \"h0.h\"\n")
	for range includesPerClockRead - 2 {
		emptyGroupSrc.WriteString("#include UNDEF_MACRO\n")
	}
	for range includesPerClockRead {
		emptyGroupSrc.WriteString("#include UNDEF_MACRO\n")
	}
	emptyGroupSrc.WriteString("#include \"h1.h\"\n")
	for range includesPerClockRead {
		emptyGroupSrc.WriteString("#include \"h2.h\"\n")
	}
	files["src/empty_group.cc"] = emptyGroupSrc.String()
	writeFiles(t, dir, files)

	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	scanDeps := New(ctx, hashFS, Options{})

	// Warm caches outside synctest so no ReadDir or CPPScanSema work runs
	// inside the virtual-clock bubble.
	for _, s := range []path.Path{"src/a.cc", "src/empty_group.cc"} {
		if _, err := scanDeps.Scan(ctx, dir, Request{Sources: []path.Path{s}}); err != nil {
			t.Fatalf("warmup Scan(%s): %v", s, err)
		}
	}

	slowestRe := regexp.MustCompile(`slowest up to (\S+):(\S+)`)

	t.Run("cancel", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			const wait = 600 * time.Millisecond
			_, err := scanDeps.Scan(cctx, dir, Request{
				Sources: []path.Path{"src/a.cc"},
				Missing: func(p path.Path) bool {
					if p == "src/h0.h" {
						time.Sleep(wait)
						cancel()
					}
					return false
				},
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Scan=%v; want %v", err, context.Canceled)
			}
			if want := fmt.Sprintf(" i:%d ", includesPerClockRead); !strings.Contains(err.Error(), want) {
				t.Errorf("Scan=%v; want error after %d includes", err, includesPerClockRead)
			}
			m := slowestRe.FindStringSubmatch(err.Error())
			if m == nil {
				t.Fatalf("Scan=%v; want slowest group", err)
			}
			if dur, err := time.ParseDuration(m[2]); err != nil || dur < wait {
				t.Errorf("slowest group took %s; want at least %s", m[2], wait)
			}
		})
	})

	t.Run("timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const wait = 61 * time.Second
			_, err := scanDeps.Scan(t.Context(), dir, Request{
				Sources: []path.Path{"src/a.cc"},
				Missing: func(p path.Path) bool {
					if p == "src/h0.h" {
						time.Sleep(wait)
					}
					return false
				},
			})
			if !errors.Is(err, ErrTooSlow) {
				t.Fatalf("Scan=%v; want %v", err, ErrTooSlow)
			}
			if want := fmt.Sprintf(" i:%d ", includesPerClockRead); !strings.Contains(err.Error(), want) {
				t.Errorf("Scan=%v; want error after %d includes", err, includesPerClockRead)
			}
			m := slowestRe.FindStringSubmatch(err.Error())
			if m == nil {
				t.Fatalf("Scan=%v; want slowest group", err)
			}
			if dur, err := time.ParseDuration(m[2]); err != nil || dur < wait {
				t.Errorf("slowest group took %s; want at least %s", m[2], wait)
			}
		})
	})

	t.Run("empty_group", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			const wait = 600 * time.Millisecond
			_, err := scanDeps.Scan(cctx, dir, Request{
				Sources: []path.Path{"src/empty_group.cc"},
				Missing: func(p path.Path) bool {
					if p == "src/h1.h" {
						time.Sleep(wait)
						cancel()
					}
					return false
				},
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Scan=%v; want %v", err, context.Canceled)
			}
			// Group 1 had h0.h (<10ms), group 2 was all undefined macros
			// (not recorded), and group 3 had h1.h (600ms, <1s).
			wantBuckets := fmt.Sprintf("groups of %d includes:1 10ms 0 100ms 1 1s", includesPerClockRead)
			if !strings.Contains(err.Error(), wantBuckets) {
				t.Errorf("Scan=%v; want %q", err, wantBuckets)
			}
		})
	})
}
