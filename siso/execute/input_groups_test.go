// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package execute

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"

	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
)

// writeFiles writes the files (with their names as contents) in dir.
func writeFiles(tb testing.TB, dir string, files ...path.Path) {
	tb.Helper()
	for _, f := range files {
		fname := filepath.Join(dir, string(f))
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(fname, []byte(f), 0644); err != nil {
			tb.Fatal(err)
		}
	}
}

// writeSymlinks creates symlinks {target, name} in dir.
func writeSymlinks(tb testing.TB, dir string, links ...[2]string) {
	tb.Helper()
	for _, l := range links {
		fname := filepath.Join(dir, l[1])
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			tb.Fatal(err)
		}
		if err := os.Symlink(l[0], fname); err != nil {
			tb.Fatal(err)
		}
	}
}

// runConcurrently runs f(0)..f(n-1) in parallel starting together.
func runConcurrently(n int, f func(i int)) {
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Go(func() {
			<-start
			f(i)
		})
	}
	close(start)
	wg.Wait()
}

func newTestHashFS(tb testing.TB) *hashfs.HashFS {
	tb.Helper()
	ctx := tb.Context()
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { hashFS.Close(context.WithoutCancel(ctx)) })
	if err := hashFS.WaitReady(ctx); err != nil {
		tb.Fatal(err)
	}
	return hashFS
}

// TestCmdDigestInputGroups checks that Digest without a blob store gives the
// same digest with InputGroups as with the group paths in Inputs, whether
// the group subtree is used or not.
func TestCmdDigestInputGroups(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses symlinks")
	}
	ctx := t.Context()
	dir := t.TempDir()
	write := func(f string) {
		t.Helper()
		fname := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fname, []byte(f), 0644); err != nil {
			t.Fatal(err)
		}
	}
	symlink := func(target, f string) {
		t.Helper()
		fname := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, fname); err != nil {
			t.Fatal(err)
		}
	}
	tc := "prebuilts/clang/host/clang-r1"
	var toolchain []path.Path
	for i := range 40 {
		f := fmt.Sprintf("%s/lib/clang/include/sub%d/h%d.h", tc, i%5, i)
		write(f)
		toolchain = append(toolchain, path.Path(f))
	}
	write(tc + "/bin/clang")
	toolchain = append(toolchain, path.Path(tc+"/bin/clang"))
	symlink("clang", tc+"/bin/clang++")
	toolchain = append(toolchain, path.Path(tc+"/bin/clang++"))
	write(tc + "/lib/libc++.so.1")
	symlink("libc++.so.1", tc+"/lib/libc++.so")
	toolchain = append(toolchain, path.Path(tc+"/lib/libc++.so.1"), path.Path(tc+"/lib/libc++.so"))
	// a group whose symlink leaves its common dir.
	write("other/x/a.h")
	symlink("../../prebuilts/clang/host/clang-r1/bin/clang", "other/x/cc")
	escaping := []path.Path{"other/x/a.h", "other/x/cc"}

	// symlinked dir listed after files under it (phony DFS order).
	write("tc2/lib/clang/21/include/stddef.h")
	symlink("21", "tc2/lib/clang/current")
	write("tc2/bin/clang")
	dirOrder := []path.Path{"tc2/lib/clang/current/include/stddef.h", "tc2/lib/clang/current", "tc2/bin/clang"}
	// symlink that leaves the group dir and comes back.
	write("tc3/lib/a.h")
	write("tc3/bin/x")
	symlink("../../tc3/lib", "tc3/bin/cur")
	outAndBack := []path.Path{"tc3/bin/cur", "tc3/bin/cur/a.h", "tc3/lib/a.h", "tc3/bin/x"}

	// symlink to the group dir itself.
	write("tc4/bin/x")
	write("tc4/y")
	symlink("..", "tc4/bin/self")
	selfLink := []path.Path{"tc4/bin/self", "tc4/bin/self/y", "tc4/y", "tc4/bin/x"}

	write("src/a.cc")
	write("src/b.h")
	write("src/c.cc")
	write(tc + "/extra.txt")
	write(tc + "/lib/notmember.h")
	symlink("a.cc", "src/link.cc")
	// an own dir symlink into the toolchain, used with a path through
	// it, and a group under a dir symlink.
	symlink("../"+tc+"/lib", "src/tclib")
	symlink("tc2", "tc2link")
	write("tc2/lib/clang/21/include/x.h")
	underLink := []path.Path{"tc2link/lib/clang/21/include/stddef.h", "tc2link/lib/clang/21/include/x.h"}
	write("out/gen/g.h")
	// a group with a non-member in its dir, found only via the
	// directory input lib/.
	write("lib/inc/x.h")
	write("lib/inc/y.h")
	write("lib/inc/z.h")

	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	if err := hashFS.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	tcGroup := InputGroup{Key: "toolchain", Paths: toolchain}
	libInc := InputGroup{Key: "lib-inc", Paths: []path.Path{"lib/inc/x.h", "lib/inc/y.h"}}
	gc := NewInputGroupCache("")
	for _, tt := range []struct {
		name     string
		workDir  path.Path
		inputs   []path.Path
		groups   []InputGroup
		wantHits int64 // subtree used
		// wantPartial is 1 if only some of the groups are used.
		wantPartial int64
		// wantSpliced are the keys of the groups whose subtrees are
		// used, if not nil.
		wantSpliced []any
	}{
		{
			name:     "source_and_group",
			inputs:   []path.Path{"src/a.cc", "src/b.h"},
			groups:   []InputGroup{tcGroup},
			wantHits: 1,
		},
		{
			name:     "own_input_in_group",
			inputs:   []path.Path{"src/a.cc", path.Path(tc + "/bin/clang++")},
			groups:   []InputGroup{tcGroup},
			wantHits: 1,
		},
		{
			// extra.txt splits the group: its subdirs are spliced.
			name:        "own_input_under_group_dir",
			inputs:      []path.Path{"src/a.cc", path.Path(tc + "/extra.txt")},
			groups:      []InputGroup{tcGroup},
			wantHits:    1,
			wantPartial: 1,
		},
		{
			// src/c.cc is in the src group's dir but not a member, so
			// only the toolchain group is used.
			name:        "own_input_under_second_group_dir",
			inputs:      []path.Path{"src/c.cc"},
			groups:      []InputGroup{tcGroup, {Key: "src-b", Paths: []path.Path{"src/b.h", "src/a.cc"}}},
			wantHits:    1,
			wantPartial: 1,
		},
		{
			// lib/inc/z.h is found only among the entries of lib/. It
			// splits lib-inc, whose paths are all in lib/inc, so no
			// subtree of it is left.
			name:        "own_dir_input_above_second_group_dir",
			inputs:      []path.Path{"src/a.cc", "lib/"},
			groups:      []InputGroup{libInc, tcGroup},
			wantHits:    1,
			wantPartial: 1,
			wantSpliced: []any{"toolchain"},
		},
		{
			name:     "own_dir_input_above_only_group_dir",
			inputs:   []path.Path{"src/a.cc", "lib/"},
			groups:   []InputGroup{libInc},
			wantHits: 0,
		},
		{
			// the toolchain group, which has symlinks, is split.
			name:        "split_group_with_symlink",
			inputs:      []path.Path{"src/a.cc", path.Path(tc + "/extra.txt")},
			groups:      []InputGroup{tcGroup, libInc},
			wantHits:    1,
			wantPartial: 1,
			wantSpliced: []any{"toolchain", "lib-inc"},
		},
		{
			name:     "own_dir_input_above_group",
			inputs:   []path.Path{"src/a.cc", "prebuilts/clang"},
			groups:   []InputGroup{tcGroup},
			wantHits: 1,
		},
		{
			// Entries expands the directory target to its files, and
			// extra.txt is not a group member, so the group is split.
			name:        "own_dir_target_above_group",
			inputs:      []path.Path{"src/a.cc", "prebuilts/clang/"},
			groups:      []InputGroup{tcGroup},
			wantHits:    1,
			wantPartial: 1,
		},
		{
			// the tree doesn't follow a symlink without entries
			// under it.
			name:     "own_symlink",
			inputs:   []path.Path{"src/link.cc"},
			groups:   []InputGroup{tcGroup},
			wantHits: 1,
		},
		{
			name:     "own_dir_symlink",
			inputs:   []path.Path{"src/a.cc", "src/tclib"},
			groups:   []InputGroup{tcGroup},
			wantHits: 1,
		},
		{
			// the tree merges the entries under the symlink into
			// its target in the group dir.
			name:     "own_dir_symlink_with_path_through",
			inputs:   []path.Path{"src/a.cc", "src/tclib", "src/tclib/notmember.h"},
			groups:   []InputGroup{tcGroup},
			wantHits: 0,
		},
		{
			name:     "own_symlink_over_group_dir",
			inputs:   []path.Path{"src/a.cc", "tc2link"},
			groups:   []InputGroup{{Key: "under-link", Paths: underLink}},
			wantHits: 0,
		},
		{
			name:     "group_under_dir_symlink",
			inputs:   []path.Path{"src/a.cc"},
			groups:   []InputGroup{{Key: "under-link", Paths: underLink}},
			wantHits: 1,
		},
		{
			name:     "escaping_symlink_group",
			inputs:   []path.Path{"src/a.cc"},
			groups:   []InputGroup{{Key: "escaping", Paths: escaping}},
			wantHits: 0,
		},
		{
			name:     "workdir_in_group",
			workDir:  path.Path(tc + "/bin"),
			inputs:   []path.Path{"src/a.cc"},
			groups:   []InputGroup{tcGroup},
			wantHits: 0,
		},
		{
			name:     "two_groups",
			inputs:   []path.Path{"src/a.cc", "out/gen/g.h"},
			groups:   []InputGroup{tcGroup, {Key: "src", Paths: []path.Path{"src/b.h", "src/a.cc"}}},
			wantHits: 1,
		},
		{
			name:     "symlink_dir_after_files",
			inputs:   []path.Path{"src/a.cc"},
			groups:   []InputGroup{{Key: "dirOrder", Paths: dirOrder}},
			wantHits: 1,
		},
		{
			name:     "symlink_out_and_back",
			inputs:   []path.Path{"src/a.cc"},
			groups:   []InputGroup{{Key: "outAndBack", Paths: outAndBack}},
			wantHits: 0,
		},
		{
			name:     "symlink_to_group_root",
			inputs:   []path.Path{"src/a.cc"},
			groups:   []InputGroup{{Key: "selfLink", Paths: selfLink}},
			wantHits: 0,
		},
		{
			name:     "unclean_own_input_into_group",
			inputs:   []path.Path{"src/a.cc", path.Path("src/../" + tc + "/extra.txt")},
			groups:   []InputGroup{tcGroup},
			wantHits: 0,
		},
		{
			name:     "dir_target_group",
			inputs:   []path.Path{"src/a.cc"},
			groups:   []InputGroup{{Key: "dirTarget", Paths: []path.Path{"tc3/lib/", "tc3/bin/x"}}},
			wantHits: 0,
		},
		{
			// tc-bin's entries are all in the toolchain, so it is
			// dropped.
			name:     "subset_group",
			inputs:   []path.Path{"src/a.cc"},
			groups:   []InputGroup{tcGroup, {Key: "tc-bin", Paths: []path.Path{path.Path(tc + "/bin/clang")}}},
			wantHits: 1,
		},
		{
			// the toolchain is split around tc-lib's dir, where
			// the merged subtree is used.
			name:     "overlapping_groups_merged",
			inputs:   []path.Path{"src/a.cc"},
			groups:   []InputGroup{tcGroup, {Key: "tc-lib", Paths: []path.Path{path.Path(tc + "/lib/libc++.so.1"), path.Path(tc + "/lib/notmember.h")}}},
			wantHits: 1,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			workDir := tt.workDir
			if workDir == "" {
				workDir = "out"
			}
			c := &Cmd{
				ID:              tt.name,
				Args:            []string{"cc"},
				WorkspaceRoot:   dir,
				WorkDir:         workDir,
				Pure:            true,
				HashFS:          hashFS,
				Inputs:          tt.inputs,
				InputGroups:     tt.groups,
				InputGroupCache: gc,
			}
			st0 := gc.Stats()
			got, err := c.Digest(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			st1 := gc.Stats()
			if hits := st1.Spliced - st0.Spliced; hits != tt.wantHits {
				t.Errorf("subtree used %d times; want %d", hits, tt.wantHits)
			}
			if partial := st1.Partial - st0.Partial; partial != tt.wantPartial {
				t.Errorf("partial=%d; want %d", partial, tt.wantPartial)
			}
			if keys := st1.Spliced + st1.Fallbacks - st0.Spliced - st0.Fallbacks; keys != 1 {
				t.Errorf("spliced+fallbacks=%d; want 1", keys)
			}
			if tt.wantSpliced != nil {
				var keys []any
				for _, g := range c.GroupSplice().Groups {
					keys = append(keys, g.Key)
				}
				if !slices.Equal(keys, tt.wantSpliced) {
					t.Errorf("spliced group keys=%v; want %v", keys, tt.wantSpliced)
				}
			}
			fc := &Cmd{
				ID:            tt.name,
				Args:          []string{"cc"},
				WorkspaceRoot: dir,
				WorkDir:       workDir,
				Pure:          true,
				HashFS:        hashFS,
				Inputs:        c.flattenInputGroups(),
			}
			want, err := fc.Digest(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("Digest with groups=%v; flat %v", got, want)
			}
		})
	}
}

// TestInputGroupsCanceled checks that a group examined with a canceled
// context is not cached, so a later step can still use it.
func TestInputGroupsCanceled(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	var paths []path.Path
	for i := range 10 {
		f := fmt.Sprintf("tc/d%d/f%d.h", i%3, i)
		fname := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fname, []byte(f), 0644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path.Path(f))
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	if err := hashFS.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	c := &Cmd{WorkspaceRoot: dir, WorkDir: ".", HashFS: hashFS}
	g := InputGroup{Key: "tc", Paths: paths}
	gc := NewInputGroupCache("")
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if st, err := gc.subtree(cctx, c, g); st != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: subtree %v, %v; want nil, %v", st, err, context.Canceled)
	}
	// a canceled and a live caller at the same time.
	var wg sync.WaitGroup
	var live *groupSubtree
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = gc.subtree(cctx, c, g)
	}()
	go func() {
		defer wg.Done()
		var err error
		live, err = gc.subtree(ctx, c, g)
		if err != nil {
			t.Error(err)
		}
	}()
	wg.Wait()
	if live == nil || live.dir != "tc" {
		t.Fatalf("live: %v; want subtree at tc", live)
	}
	if st, err := gc.subtree(ctx, c, g); st != live || err != nil {
		t.Errorf("later: %p, %v; want cached %p", st, err, live)
	}
}

// TestInputGroupsCanceledDigest checks that Digest with a canceled context
// returns its error, rather than a fallback to the flat inputs, both when
// a group subtree is cold and when it is already cached.
func TestInputGroupsCanceledDigest(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	paths := []path.Path{"tc/a/x.h", "tc/b/y.h"}
	writeFiles(t, dir, append(slices.Clone(paths), "src/a.cc")...)
	hashFS := newTestHashFS(t)
	// with the entries in HashFS, the flat computation doesn't need ctx.
	if _, err := hashFS.Entries(ctx, dir, append(slices.Clone(paths), "src/a.cc")); err != nil {
		t.Fatal(err)
	}
	g := InputGroup{Key: "tc", Name: "tc", Paths: paths}
	gc := NewInputGroupCache("")
	newCmd := func() *Cmd {
		return &Cmd{ID: "cc", Args: []string{"cc"}, WorkspaceRoot: dir, WorkDir: ".", Pure: true, HashFS: hashFS, Inputs: []path.Path{"src/a.cc"}, InputGroups: []InputGroup{g}, InputGroupCache: gc}
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if d, err := newCmd().Digest(cctx, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("cold Digest=%s, %v; want %v", d, err, context.Canceled)
	}
	if st := gc.Stats(); st != (InputGroupStats{}) {
		t.Errorf("cold stats %+v; want none", st)
	}
	if gc.Unusable(g.Key) {
		t.Errorf("Unusable=true; want false")
	}
	// warm the group subtree, then call Digest with a canceled context.
	if _, err := newCmd().Digest(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if d, err := newCmd().Digest(cctx, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("warm Digest=%s, %v; want %v", d, err, context.Canceled)
	}
	if st := gc.Stats(); st != (InputGroupStats{Spliced: 1}) {
		t.Errorf("warm stats %+v; want spliced=1", st)
	}
}

// TestInputGroupsSymlinkUnderSymlink checks that a group with a symlink
// under another symlink is not used as a subtree: Build moves the inner
// symlink into the target dir of the outer one, where its target may leave
// the group dir, or resolve to it.
func TestInputGroupsSymlinkUnderSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses symlinks")
	}
	for _, tc := range []struct {
		name   string
		target string
		extra  path.Path
	}{
		{name: "leaves_group_dir", target: "../../other", extra: "tc/b/inner/s/x.h"},
		{name: "resolves_to_group_dir", target: "..", extra: "tc/b/inner/b/y.h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			writeFiles(t, dir, "other/s/x.h", "tc/b/y.h", "src/a.cc")
			// tc/b/inner is at depth 1 under tc/b, but at depth 2 as
			// tc/a/link/inner, where symlinkStaysIn checks it.
			writeSymlinks(t, dir, [2]string{"../b", "tc/a/link"}, [2]string{tc.target, "tc/b/inner"})
			hashFS := newTestHashFS(t)
			g := InputGroup{Key: "tc", Name: "tc", Paths: []path.Path{"tc/a/link", "tc/a/link/inner", tc.extra}}
			gc := NewInputGroupCache("")
			c := &Cmd{ID: "cc", Args: []string{"cc"}, WorkspaceRoot: dir, WorkDir: ".", Pure: true, HashFS: hashFS, Inputs: []path.Path{"src/a.cc"}, InputGroups: []InputGroup{g}, InputGroupCache: gc}
			got, err := c.Digest(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			fc := &Cmd{ID: "cc", Args: []string{"cc"}, WorkspaceRoot: dir, WorkDir: ".", Pure: true, HashFS: hashFS, Inputs: c.flattenInputGroups()}
			want, err := fc.Digest(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("Digest with groups=%v; flat %v", got, want)
			}
			if st := gc.Stats(); st.Spliced != 0 || st.Fallbacks != 1 {
				t.Errorf("stats=%+v; want 1 fallback", st)
			}
		})
	}
}

// TestInputGroupCachesIndependent checks that two caches (of two builds)
// don't share subtrees, exclude dirs or verification state.
func TestInputGroupCachesIndependent(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	var paths []path.Path
	for i := range 4 {
		f := fmt.Sprintf("tc/d%d/f%d.h", i%2, i)
		fname := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fname, []byte(f), 0644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path.Path(f))
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	if err := hashFS.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	groups := []InputGroup{{Key: "tc", Paths: paths}}
	excluded := NewInputGroupCache("tc")
	gc := NewInputGroupCache("")
	for _, c := range []*InputGroupCache{excluded, gc} {
		cmd := &Cmd{Args: []string{"cc"}, WorkspaceRoot: dir, WorkDir: ".", Pure: true, HashFS: hashFS, InputGroups: groups, InputGroupCache: c}
		if _, err := cmd.Digest(ctx, nil); err != nil {
			t.Fatal(err)
		}
	}
	if st := excluded.Stats(); st.Spliced != 0 || st.Fallbacks != 1 {
		t.Errorf("excluded: %+v; want 1 fallback", st)
	}
	if st := gc.Stats(); st.Spliced != 1 || st.Fallbacks != 0 {
		t.Errorf("gc: %+v; want 1 spliced", st)
	}
	if !excluded.SkipUnusable(groups) || gc.SkipUnusable(groups) {
		t.Errorf("SkipUnusable: excluded %t, gc %t; want true, false", excluded.SkipUnusable(groups), gc.SkipUnusable(groups))
	}
	excluded.ReportMismatch(ctx, "step", groups, "a", "b")
	if !excluded.Broken() || gc.Broken() {
		t.Errorf("Broken: excluded %t, gc %t; want true, false", excluded.Broken(), gc.Broken())
	}
}

func TestSymlinkStaysIn(t *testing.T) {
	for _, tc := range []struct {
		reldir, target string
		want           bool
	}{
		{"bin", "clang", true},
		{"bin", "../lib/x", true},
		{"lib/clang", "21", true},
		{"bin", "../../tc/lib", false},
		{".", "../x", false},
		{"bin", "/abs", false},
		{"bin", `..\x`, false},
		{"a/b", "../../c", true},
		{"a/b", "../../../c", false},
		{".", ".", false},
		{"bin", "..", false},
		{"a/b", "../..", false},
		{".", "clang", true},
		// drive-relative on Windows.
		{"bin", "C:x", runtime.GOOS != "windows"},
	} {
		if got := symlinkStaysIn(tc.reldir, tc.target); got != tc.want {
			t.Errorf("symlinkStaysIn(%q, %q)=%t; want %t", tc.reldir, tc.target, got, tc.want)
		}
	}
}

func TestSymlinkStackUnder(t *testing.T) {
	type ent struct {
		name string
		want string
	}
	for _, ents := range [][]ent{
		{{"a/l", ""}, {"a/l/s", "a/l"}},
		// "-" sorts before "/".
		{{"a/l", ""}, {"a/l-x", ""}, {"a/l/s", "a/l"}},
		{{"a/l", ""}, {"a/l-x", ""}, {"a/l-x/s", "a/l-x"}},
		{{"a/l", ""}, {"a/l0", ""}, {"a/l0/s", "a/l0"}},
		{{"a/l", ""}, {"a/m", ""}, {"b/l/s", ""}},
		{{"a/l", ""}, {"a/l", ""}, {"a/l/s", "a/l"}},
	} {
		var s symlinkStack
		for _, e := range ents {
			if got := s.under(e.name); got != e.want {
				t.Errorf("%v: under(%q)=%q; want %q", ents, e.name, got, e.want)
			}
		}
	}
}

// TestSubdirTreeSymlinkUnderSymlink checks that subdirTree doesn't use a
// subdir with a symlink under another symlink, which Build moves into
// the target dir of the other symlink, from where its target leaves the
// subdir. newSubtree rejects such a group, but HashFS may have changed
// since.
func TestSubdirTreeSymlinkUnderSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses symlinks")
	}
	ctx := t.Context()
	dir := t.TempDir()
	writeFiles(t, dir, "tc/other/s/x.h", "tc/c/z.h")
	writeSymlinks(t, dir, [2]string{"../b", "tc/sub/a/link"}, [2]string{"../../other", "tc/sub/b/to_other"})
	members := []path.Path{"tc/c/z.h", "tc/sub/a/link", "tc/sub/a/link/to_other", "tc/sub/b/to_other/s/x.h"}
	gt := &groupSubtree{dir: "tc", members: members}
	gc := NewInputGroupCache("")
	c := &Cmd{WorkspaceRoot: dir, WorkDir: ".", HashFS: newTestHashFS(t)}
	d, ok, err := gc.subdirTree(ctx, c, gt, "tc/sub")
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Errorf("subdirTree=%s, true; want false", d)
	}
}

// TestSubdirTreeCanceled checks that a subdir examined with a canceled
// context returns ctx's error and is not cached, so a later live call
// succeeds.
func TestSubdirTreeCanceled(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	members := []path.Path{"tc/sub/a.h", "tc/sub/b.h"}
	writeFiles(t, dir, members...)
	gt := &groupSubtree{dir: "tc", members: members}
	gc := NewInputGroupCache("")
	c := &Cmd{WorkspaceRoot: dir, WorkDir: ".", HashFS: newTestHashFS(t)}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if d, ok, err := gc.subdirTree(cctx, c, gt, "tc/sub"); !d.IsZero() || ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: subdirTree=%s, %t, %v; want zero, false, %v", d, ok, err, context.Canceled)
	}
	d, ok, err := gc.subdirTree(ctx, c, gt, "tc/sub")
	if err != nil || !ok || d.IsZero() {
		t.Fatalf("live: subdirTree=%s, %t, %v; want non-zero, true, nil", d, ok, err)
	}
	// second live call hits the cached entry.
	if d2, ok2, err2 := gc.subdirTree(ctx, c, gt, "tc/sub"); err2 != nil || !ok2 || d2 != d {
		t.Errorf("cached: subdirTree=%s, %t, %v; want %s, true, nil", d2, ok2, err2, d)
	}
}

// TestInputGroupCacheTreeNamesCap checks that concurrent new subtrees
// don't hold more than maxGroupTreeNames names.
func TestInputGroupCacheTreeNamesCap(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	const n, size = 24, 100
	var all []path.Path
	groups := make([]InputGroup, n)
	for i := range groups {
		var ps []path.Path
		for f := range size {
			ps = append(ps, path.Path(fmt.Sprintf("g%02d/d%d/f%03d.h", i, f%4, f)))
		}
		all = append(all, ps...)
		groups[i] = InputGroup{Key: i, Name: fmt.Sprintf("g%02d", i), Paths: ps}
	}
	writeFiles(t, dir, all...)
	t.Run("subtree", func(t *testing.T) {
		gc := NewInputGroupCache("")
		c := &Cmd{WorkspaceRoot: dir, WorkDir: ".", HashFS: newTestHashFS(t)}
		// room for one group.
		gc.treeNames.Store(maxGroupTreeNames - size)
		runConcurrently(n, func(i int) {
			if _, err := gc.subtree(ctx, c, groups[i]); err != nil {
				t.Error(err)
			}
		})
		if got := gc.treeNames.Load(); got != maxGroupTreeNames {
			t.Errorf("treeNames=%d; want %d", got, maxGroupTreeNames)
		}
	})
	t.Run("subdirTree", func(t *testing.T) {
		gc := NewInputGroupCache("")
		c := &Cmd{WorkspaceRoot: dir, WorkDir: ".", HashFS: newTestHashFS(t)}
		gt := &groupSubtree{dir: ".", members: slices.Sorted(slices.Values(all))}
		for range 20 {
			gc.treeNames.Store(maxGroupTreeNames - 1)
			gt.subs.Clear()
			runConcurrently(n, func(i int) {
				if _, _, err := gc.subdirTree(ctx, c, gt, path.Path(fmt.Sprintf("g%02d", i))); err != nil {
					t.Error(err)
				}
			})
			if got := gc.treeNames.Load(); got != maxGroupTreeNames {
				t.Fatalf("treeNames=%d; want %d", got, maxGroupTreeNames)
			}
		}
	})
}

func TestCommonDir(t *testing.T) {
	for _, tc := range []struct{ a, b, want string }{
		{"a/b/c", "a/b/c", "a/b/c"},
		{"a/b/c", "a/b/d", "a/b"},
		{"a/b", "a/b/c/d", "a/b"},
		{"a/bc", "a/b", "a"},
		{"a", "b", "."},
		{"x/y", "x", "x"},
	} {
		if got := CommonDir(tc.a, tc.b); got != tc.want {
			t.Errorf("CommonDir(%q, %q)=%q; want %q", tc.a, tc.b, got, tc.want)
		}
	}
}

// BenchmarkDigestInputGroups compares the two-phase cache key computation
// for a compile-like step (a source file plus an 8000-file toolchain) with
// the toolchain as plain inputs, as an input group, and as an input group
// that can't be used as a subtree.
func BenchmarkDigestInputGroups(b *testing.B) {
	if runtime.GOOS == "windows" {
		b.Skip("uses symlinks")
	}
	ctx := b.Context()
	dir := b.TempDir()
	tc := "prebuilts/clang/host/linux-x86/clang-r1"
	var toolchain []path.Path
	for i := range 8000 {
		f := fmt.Sprintf("%s/lib/clang/21/include/d%d/e%d/h%d.h", tc, i%40, i%7, i)
		fname := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(fname, []byte(f), 0644); err != nil {
			b.Fatal(err)
		}
		toolchain = append(toolchain, path.Path(f))
	}
	var srcs []path.Path
	for i := range 64 {
		f := fmt.Sprintf("frameworks/base/libs/hwui/f%d.cpp", i)
		fname := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(fname, []byte(f), 0644); err != nil {
			b.Fatal(err)
		}
		srcs = append(srcs, path.Path(f))
	}
	// a toolchain file that is not in the group, and a symlink.
	for _, f := range []string{tc + "/extra.txt", tc + "/bin/clang"} {
		fname := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(fname, []byte(f), 0644); err != nil {
			b.Fatal(err)
		}
	}
	if err := os.Symlink("clang", filepath.Join(dir, tc, "bin/clang++")); err != nil {
		b.Fatal(err)
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		b.Fatal(err)
	}
	defer hashFS.Close(ctx)
	if err := hashFS.WaitReady(ctx); err != nil {
		b.Fatal(err)
	}
	// compute the file digests before the first mode.
	warm := &Cmd{ID: "warm", Args: []string{"clang++"}, WorkspaceRoot: dir, WorkDir: ".", Pure: true, HashFS: hashFS, Inputs: append(slices.Clone(srcs), toolchain...)}
	if _, err := warm.Digest(ctx, nil); err != nil {
		b.Fatal(err)
	}
	group := InputGroup{Key: "tc", Paths: toolchain}
	// the toolchain with a symlink, and an include group whose dir holds
	// the step's own source, like the BoringSSL modules.
	tcLink := InputGroup{Key: "tc-link", Paths: append(slices.Clone(toolchain), path.Path(tc+"/bin/clang"), path.Path(tc+"/bin/clang++"))}
	inc := InputGroup{Key: "inc", Paths: srcs[len(srcs)/2:]}
	gc := NewInputGroupCache("")
	// a cache in which the group is unusable.
	excluded := NewInputGroupCache(path.Path(tc))
	for _, mode := range []string{"flat", "groups", "fallback", "partial", "split_symlink"} {
		b.Run(mode, func(b *testing.B) {
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				c := &Cmd{
					ID:            "cc",
					Args:          []string{"clang++", "-c", string(srcs[i%len(srcs)])},
					WorkspaceRoot: dir,
					WorkDir:       ".",
					Pure:          true,
					HashFS:        hashFS,
				}
				switch mode {
				case "flat":
					c.Inputs = append([]path.Path{srcs[i%len(srcs)]}, toolchain...)
				case "groups":
					c.Inputs = []path.Path{srcs[i%len(srcs)]}
					c.InputGroups = []InputGroup{group}
					c.InputGroupCache = gc
				case "fallback":
					c.Inputs = []path.Path{srcs[i%len(srcs)]}
					c.InputGroups = []InputGroup{group}
					c.InputGroupCache = excluded
				case "partial":
					// the source isn't in inc, so only the
					// toolchain is spliced.
					c.Inputs = []path.Path{srcs[i%(len(srcs)/2)]}
					c.InputGroups = []InputGroup{group, inc}
					c.InputGroupCache = gc
				case "split_symlink":
					// extra.txt splits tc-link, which has a
					// symlink; the source is in inc.
					c.Inputs = []path.Path{srcs[len(srcs)/2+i%(len(srcs)/2)], path.Path(tc + "/extra.txt")}
					c.InputGroups = []InputGroup{tcLink, inc}
					c.InputGroupCache = gc
				}
				if _, err := c.Digest(ctx, nil); err != nil {
					b.Fatal(err)
				}
				i++
			}
		})
	}
}

// TestShouldVerifyKeySplicedGroups checks that only the groups a key
// spliced use up their verification budget.
func TestShouldVerifyKeySplicedGroups(t *testing.T) {
	saved := verifyInputGroups
	verifyInputGroups = false
	t.Cleanup(func() { verifyInputGroups = saved })
	gc := NewInputGroupCache("")
	a := InputGroup{Key: "a"}
	b := InputGroup{Key: "b"}
	// keys that dropped a and spliced b.
	sb := GroupSplice{Groups: []InputGroup{b}, mode: splicePartial}
	for i := range verifyFirstGroupUses {
		if !gc.ShouldVerifyKey(sb) {
			t.Errorf("key %d splicing b: ShouldVerifyKey=false; want true", i)
		}
	}
	gc.KeyVerified(sb)
	if gc.ShouldVerifyKey(sb) {
		t.Errorf("key %d splicing b: ShouldVerifyKey=true; want false", verifyFirstGroupUses)
	}
	if !gc.ShouldVerifyKey(GroupSplice{Groups: []InputGroup{a}, mode: splicePartial}) {
		t.Errorf("first key splicing a: ShouldVerifyKey=false; want true")
	}
}

// TestShouldVerifyKeyPerMode checks that lookup keys are verified per
// group and splice mode, and until a verification of a key like them
// passed.
func TestShouldVerifyKeyPerMode(t *testing.T) {
	saved := verifyInputGroups
	verifyInputGroups = false
	t.Cleanup(func() { verifyInputGroups = saved })
	gc := NewInputGroupCache("")
	a := InputGroup{Key: "a"}
	plain := GroupSplice{Groups: []InputGroup{a}}
	for i := range verifyFirstGroupUses {
		if !gc.ShouldVerifyKey(plain) {
			t.Errorf("plain key %d: ShouldVerifyKey=false; want true", i)
		}
	}
	gc.KeyVerified(plain)
	if gc.ShouldVerifyKey(plain) {
		t.Errorf("plain key %d: ShouldVerifyKey=true; want false", verifyFirstGroupUses)
	}
	for _, mode := range []spliceMode{splicePartial, spliceCanonicalized, splicePartial | spliceCanonicalized} {
		if !gc.ShouldVerifyKey(GroupSplice{Groups: []InputGroup{a}, mode: mode}) {
			t.Errorf("first key in mode %b: ShouldVerifyKey=false; want true", mode)
		}
	}
	// no key in a mode is used unverified before one was verified.
	partial := GroupSplice{Groups: []InputGroup{a}, mode: splicePartial}
	for range verifyFirstGroupUses {
		gc.ShouldVerifyKey(partial)
	}
	if !gc.ShouldVerifyKey(partial) {
		t.Errorf("unconfirmed partial key: ShouldVerifyKey=false; want true")
	}
	gc.KeyVerified(partial)
	if gc.ShouldVerifyKey(partial) {
		t.Errorf("confirmed partial key: ShouldVerifyKey=true; want false")
	}
}

// TestInputGroupsSameKey checks that a step with two groups with the same
// key, as interned groups can be, splices one of them, and that they
// count once toward the verification of the first keys.
func TestInputGroupsSameKey(t *testing.T) {
	saved := verifyInputGroups
	verifyInputGroups = false
	t.Cleanup(func() { verifyInputGroups = saved })
	ctx := t.Context()
	dir := t.TempDir()
	writeFiles(t, dir, "src/a.cc", "tc/a/x.h", "tc/b/y.h")
	hashFS := newTestHashFS(t)
	gc := NewInputGroupCache("")
	group := InputGroup{Key: "tc", Name: "tc", Paths: []path.Path{"tc/a/x.h", "tc/b/y.h"}}
	for i := range verifyFirstGroupUses + 1 {
		c := &Cmd{ID: "cc", Args: []string{"cc"}, WorkspaceRoot: dir, WorkDir: ".", Pure: true, HashFS: hashFS, Inputs: []path.Path{"src/a.cc"}, InputGroups: []InputGroup{group, group}, InputGroupCache: gc}
		if _, err := c.Digest(ctx, nil); err != nil {
			t.Fatal(err)
		}
		s := c.GroupSplice()
		if s.mode != spliceSubset {
			t.Fatalf("key %d: splice mode %b; want subset", i, s.mode)
		}
		if got, want := gc.ShouldVerifyKey(s), i < verifyFirstGroupUses; got != want {
			t.Errorf("key %d: ShouldVerifyKey=%t; want %t", i, got, want)
		}
		gc.KeyVerified(s)
	}
	if n := gc.pairs.Load(); n != 0 {
		t.Errorf("%d group pairs cached; want 0", n)
	}
}

// TestInputGroupsNestedReason checks that the lookup keys and action
// digests that splice a nested group are counted as nested.
func TestInputGroupsNestedReason(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	writeFiles(t, dir, "src/a.cc", "tc/a/x.h", "tc/b/y.h")
	hashFS := newTestHashFS(t)
	gc := NewInputGroupCache("")
	for _, nested := range []bool{false, true} {
		group := InputGroup{Key: nested, Name: "tc", Paths: []path.Path{"tc/a/x.h", "tc/b/y.h"}, Nested: nested}
		newCmd := func() *Cmd {
			return &Cmd{ID: "cc", Args: []string{"cc"}, WorkspaceRoot: dir, WorkDir: ".", Pure: true, HashFS: hashFS, Inputs: []path.Path{"src/a.cc"}, InputGroups: []InputGroup{group}, InputGroupCache: gc}
		}
		if _, err := newCmd().Digest(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := newCmd().DigestWithInputGroups(ctx); err != nil || !ok {
			t.Fatalf("DigestWithInputGroups=%t, %v; want spliced", ok, err)
		}
	}
	for _, s := range []*groupStats{&gc.key, &gc.action} {
		if rc := s.reasonCounts(); !slices.Equal(rc, []string{"nested=1"}) {
			t.Errorf("reasons %q; want nested=1", rc)
		}
	}
}
