// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package execute

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/path"
)

// overlapCase is a step with groups whose dirs overlap.
type overlapCase struct {
	name   string
	own    []path.Path
	groups [][]path.Path
	// spliced is false if the digest falls back to the flat inputs.
	spliced bool
	// reasons are the counted reasons, sorted by count and reason.
	reasons []string
	// mode is the splice mode, if spliced.
	mode spliceMode
	// mergedDirs are the dirs of the merged subtrees, if not nil.
	mergedDirs []path.Path
}

// testOverlapCases checks that Digest and DigestWithInputGroups give the
// flat digest for the cases, with the expected reasons.
func testOverlapCases(t *testing.T, dir string, cases []overlapCase) {
	t.Helper()
	ctx := t.Context()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// a new HashFS and cache per case, so each case
			// computes the subtrees.
			hashFS := newTestHashFS(t)
			var groups []InputGroup
			flat := slices.Clone(tc.own)
			for i, paths := range tc.groups {
				groups = append(groups, InputGroup{Key: i, Name: string(rune('a' + i)), Paths: paths})
				flat = append(flat, paths...)
			}
			newCmd := func() *Cmd {
				return &Cmd{ID: tc.name, Args: []string{"cc"}, WorkspaceRoot: dir, WorkDir: "out/Default", Pure: true, HashFS: hashFS}
			}
			fc := newCmd()
			fc.Inputs = flat
			want, err := fc.Digest(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, action := range []bool{false, true} {
				gc := NewInputGroupCache("out/Default")
				c := newCmd()
				c.Inputs, c.InputGroups, c.InputGroupCache = slices.Clone(tc.own), groups, gc
				st := &gc.key
				var got digest.Digest
				var spliced bool
				var err error
				if action {
					st = &gc.action
					got, spliced, err = c.DigestWithInputGroups(ctx)
				} else {
					got, err = c.Digest(ctx, nil)
					spliced = len(c.GroupSplice().Groups) > 0
				}
				if err != nil {
					t.Fatal(err)
				}
				if spliced != tc.spliced {
					t.Fatalf("action=%t: spliced=%t; want %t (reasons %q)", action, spliced, tc.spliced, st.reasonCounts())
				}
				if rc := st.reasonCounts(); !slices.Equal(rc, tc.reasons) {
					t.Errorf("action=%t: reasons %q; want %q", action, rc, tc.reasons)
				}
				if !spliced {
					continue
				}
				if got != want {
					t.Errorf("action=%t: digest %s; want flat %s", action, got, want)
				}
				if mode := c.GroupSplice().mode; mode != tc.mode {
					t.Errorf("action=%t: mode %b; want %b", action, mode, tc.mode)
				}
				// all groups are verified with the spliced ones.
				if n := len(c.GroupSplice().Groups); n != len(groups) {
					t.Errorf("action=%t: %d groups spliced; want %d", action, n, len(groups))
				}
				if tc.mergedDirs != nil {
					var dirs []path.Path
					gc.merged.Range(func(_, v any) bool {
						if st := v.(*groupTree).st; st != nil {
							dirs = append(dirs, st.dir)
						} else {
							t.Errorf("action=%t: nil merged subtree", action)
						}
						return true
					})
					slices.Sort(dirs)
					if !slices.Equal(dirs, tc.mergedDirs) {
						t.Errorf("action=%t: merged subtrees at %q; want %q", action, dirs, tc.mergedDirs)
					}
				}
			}
		})
	}
}

// TestInputGroupsSubset checks steps with a group whose entries are all
// in another group, like rust_srcs_* in rustToolchainImplicits: the
// group is dropped, and the digest is the flat one.
func TestInputGroupsSubset(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses symlinks")
	}
	dir := t.TempDir()
	writeFiles(t, dir,
		"src/a.rs", "out/Default/x.rlib",
		"prebuilts/rust/bin/rustc", "prebuilts/rust/lib/std.rlib", "prebuilts/rust/lib/core.rlib",
		"prebuilts/rust/src/lib.rs", "prebuilts/rust/src/sub/mod.rs", "prebuilts/clang/bin/clang",
		"prebuilts/rust/src/extra.rs")
	writeSymlinks(t, dir, [2]string{"lib.rs", "prebuilts/rust/src/link.rs"})
	toolchain := []path.Path{
		"prebuilts/rust/bin/rustc", "prebuilts/rust/lib/std.rlib", "prebuilts/rust/lib/core.rlib",
		"prebuilts/rust/src/lib.rs", "prebuilts/rust/src/sub/mod.rs", "prebuilts/rust/src/link.rs",
		"prebuilts/clang/bin/clang",
	}
	srcs := []path.Path{"prebuilts/rust/src/sub/mod.rs", "prebuilts/rust/src/lib.rs", "prebuilts/rust/src/link.rs"}
	libs := []path.Path{"prebuilts/rust/lib/core.rlib", "prebuilts/rust/lib/std.rlib"}
	own := []path.Path{"src/a.rs", "out/Default/x.rlib"}
	testOverlapCases(t, dir, []overlapCase{
		{
			name:    "subset_in_subdir",
			own:     own,
			groups:  [][]path.Path{toolchain, srcs},
			spliced: true,
			reasons: []string{"subset=1"},
			mode:    spliceSubset,
		},
		{
			// the inner group comes first.
			name:    "subset_first",
			own:     own,
			groups:  [][]path.Path{srcs, toolchain},
			spliced: true,
			reasons: []string{"subset=1"},
			mode:    spliceSubset,
		},
		{
			// the same paths in another order: the second is
			// dropped.
			name:    "same_paths",
			own:     own,
			groups:  [][]path.Path{srcs, {srcs[2], srcs[0], srcs[1]}},
			spliced: true,
			reasons: []string{"subset=1"},
			mode:    spliceSubset,
		},
		{
			name:    "chain",
			own:     own,
			groups:  [][]path.Path{srcs[:1], toolchain, srcs},
			spliced: true,
			reasons: []string{"subset=1"},
			mode:    spliceSubset,
		},
		{
			// a path of the inner group doesn't exist, so it has
			// no entry.
			name:    "subset_missing_path",
			own:     own,
			groups:  [][]path.Path{toolchain, append(slices.Clone(srcs), "prebuilts/rust/src/missing.rs")},
			spliced: true,
			reasons: []string{"subset=1"},
			mode:    spliceSubset,
		},
		{
			// two subsets of the toolchain in other dirs.
			name:    "two_subsets",
			own:     own,
			groups:  [][]path.Path{srcs, toolchain, libs},
			spliced: true,
			reasons: []string{"subset=1"},
			mode:    spliceSubset,
		},
		{
			// extra.rs is an own input in the toolchain dir, so the
			// toolchain is split.
			name:    "subset_and_split",
			own:     append(slices.Clone(own), "prebuilts/rust/src/extra.rs"),
			groups:  [][]path.Path{toolchain, srcs},
			spliced: true,
			reasons: []string{"split=1", "subset=1"},
			mode:    spliceSubset | splicePartial,
		},
	})
}

// TestInputGroupsOverlapSplit checks steps with a group whose dir is in
// that of another group, but which has entries that the other group
// doesn't have, like the rust, bindgen, header-abi-dumper, aidl and
// bionic groups on Android: the outer group is split around the inner
// group's dir, where the merged subtree of both is spliced, and the
// digest is the flat one.
func TestInputGroupsOverlapSplit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses symlinks")
	}
	dir := t.TempDir()
	const ct = "prebuilts/clang/host/clang-r1"
	writeFiles(t, dir,
		"src/a.rs", "out/Default/x.rlib",
		"prebuilts/rust/bin/rustc", "prebuilts/rust/bin/rustdoc", "prebuilts/rust/lib/std.rlib",
		"prebuilts/rust/src/lib.rs", "prebuilts/rust/src/sub/mod.rs", "prebuilts/rust/src/extra.rs", "prebuilts/rust/src/own.rs",
		"prebuilts/clang/bin/clang", "prebuilts/clang/lib/libclang.so", "prebuilts/clang/lib/x.a",
		ct+"/bin/clang", ct+"/lib/x.so", ct+"/include/c++/v1/vector", ct+"/include/c++/v1/__config", ct+"/include/c++/v1/sub/a.h",
		"frameworks/base/media/M.aidl", "frameworks/base/core/java/A.aidl", "frameworks/base/core/java/B.aidl",
		"frameworks/base/core/java/sub/C.aidl", "frameworks/base/core/java/sub/D.aidl", "frameworks/base/core/java/pkg/E.aidl",
		"bionic/libc/include/stdio.h", "bionic/libc/kernel/uapi/linux/a.h", "bionic/libc/kernel/uapi/asm/b.h")
	writeSymlinks(t, dir,
		// stays in the rust_srcs dir.
		[2]string{"lib.rs", "prebuilts/rust/src/link.rs"},
		// leaves the rust_srcs dir, but stays in prebuilts.
		[2]string{"../lib", "prebuilts/rust/src/up"},
		// into the rust_srcs dir.
		[2]string{"src", "prebuilts/rust/srclink"},
	)
	toolchain := []path.Path{
		"prebuilts/rust/bin/rustc", "prebuilts/rust/lib/std.rlib", "prebuilts/rust/src/lib.rs",
		"prebuilts/clang/bin/clang", "prebuilts/clang/lib/libclang.so",
	}
	srcs := []path.Path{"prebuilts/rust/src/lib.rs", "prebuilts/rust/src/sub/mod.rs", "prebuilts/rust/src/extra.rs", "prebuilts/rust/src/link.rs"}
	bindgenLib := []path.Path{"prebuilts/clang/lib/libclang.so", "prebuilts/clang/lib/x.a"}
	own := []path.Path{"src/a.rs", "out/Default/x.rlib", "prebuilts/rust/bin/rustc"}
	clangTC := []path.Path{ct + "/bin/clang", ct + "/lib/x.so", ct + "/include/c++/v1/vector"}
	libcxx := []path.Path{ct + "/include/c++/v1/vector", ct + "/include/c++/v1/__config", ct + "/include/c++/v1/sub/a.h"}
	testOverlapCases(t, dir, []overlapCase{
		{
			name:       "rust_srcs",
			own:        own,
			groups:     [][]path.Path{toolchain, srcs},
			spliced:    true,
			reasons:    []string{"overlap_split=1"},
			mode:       spliceOverlap,
			mergedDirs: []path.Path{"prebuilts/rust/src"},
		},
		{
			// the inner group comes first.
			name:       "rust_srcs_first",
			own:        own,
			groups:     [][]path.Path{srcs, toolchain},
			spliced:    true,
			reasons:    []string{"overlap_split=1"},
			mode:       spliceOverlap,
			mergedDirs: []path.Path{"prebuilts/rust/src"},
		},
		{
			// rustdoc is an own input in the toolchain dir outside
			// rust_srcs.
			name:    "rust_srcs_split_outer",
			own:     append(slices.Clone(own), "prebuilts/rust/bin/rustdoc"),
			groups:  [][]path.Path{toolchain, srcs},
			spliced: true,
			reasons: []string{"overlap_split=1", "split=1"},
			mode:    spliceOverlap | splicePartial,
		},
		{
			// own.rs is an own input in the rust_srcs dir.
			name:    "rust_srcs_split_merged",
			own:     append(slices.Clone(own), "prebuilts/rust/src/own.rs"),
			groups:  [][]path.Path{toolchain, srcs},
			spliced: true,
			reasons: []string{"overlap_split=1", "split=1"},
			mode:    spliceOverlap | splicePartial,
		},
		{
			name:    "bindgen",
			own:     own,
			groups:  [][]path.Path{toolchain, bindgenLib},
			spliced: true,
			reasons: []string{"overlap_split=1"},
			mode:    spliceOverlap,
		},
		{
			// two groups nested in the toolchain.
			name:       "rust_srcs_and_bindgen",
			own:        own,
			groups:     [][]path.Path{bindgenLib, toolchain, srcs},
			spliced:    true,
			reasons:    []string{"overlap_split=1"},
			mode:       spliceOverlap,
			mergedDirs: []path.Path{"prebuilts/clang/lib", "prebuilts/rust/src"},
		},
		{
			name:    "libcxx",
			own:     []path.Path{"src/a.rs"},
			groups:  [][]path.Path{clangTC, libcxx},
			spliced: true,
			reasons: []string{"overlap_split=1"},
			mode:    spliceOverlap,
		},
		{
			// D.aidl is an own input in the inner group's subdir.
			name:    "aidl",
			own:     []path.Path{"frameworks/base/core/java/sub/D.aidl"},
			groups:  [][]path.Path{{"frameworks/base/media/M.aidl", "frameworks/base/core/java/A.aidl"}, {"frameworks/base/core/java/A.aidl", "frameworks/base/core/java/B.aidl", "frameworks/base/core/java/sub/C.aidl", "frameworks/base/core/java/pkg/E.aidl"}},
			spliced: true,
			reasons: []string{"overlap_split=1", "split=1"},
			mode:    spliceOverlap | splicePartial,
		},
		{
			name:    "bionic",
			own:     []path.Path{"src/a.rs"},
			groups:  [][]path.Path{{"bionic/libc/include/stdio.h", "bionic/libc/kernel/uapi/linux/a.h"}, {"bionic/libc/kernel/uapi/linux/a.h", "bionic/libc/kernel/uapi/asm/b.h"}},
			spliced: true,
			reasons: []string{"overlap_split=1"},
			mode:    spliceOverlap,
		},
		{
			name:    "same_dir",
			own:     own,
			groups:  [][]path.Path{srcs[:2], srcs[1:]},
			spliced: true,
			reasons: []string{"overlap_split=1"},
			mode:    spliceOverlap,
		},
		{
			name:    "same_dir_split",
			own:     append(slices.Clone(own), "prebuilts/rust/src/own.rs"),
			groups:  [][]path.Path{srcs[:2], srcs[1:]},
			spliced: true,
			reasons: []string{"overlap_split=1", "split=1"},
			mode:    spliceOverlap | splicePartial,
		},
		{
			// libs is dropped, rust_srcs merged.
			name:    "subset_and_overlap",
			own:     own,
			groups:  [][]path.Path{toolchain, {"prebuilts/rust/lib/std.rlib", "prebuilts/rust/bin/rustc"}, srcs},
			spliced: true,
			reasons: []string{"overlap_split=1", "subset=1"},
			mode:    spliceOverlap | spliceSubset,
		},
		{
			// up is a toolchain entry in the rust_srcs dir that
			// leaves it.
			name:    "symlink_leaves_merged",
			own:     own,
			groups:  [][]path.Path{append(slices.Clone(toolchain), "prebuilts/rust/src/up"), srcs},
			reasons: []string{"overlap_unusable=1"},
		},
		{
			// srclink, a toolchain entry outside rust_srcs, has a
			// toolchain path through it into rust_srcs.
			name:    "symlink_into_merged",
			own:     own,
			groups:  [][]path.Path{append(slices.Clone(toolchain), "prebuilts/rust/srclink", "prebuilts/rust/srclink/sub/mod.rs"), srcs},
			reasons: []string{"symlink=1"},
		},
		{
			// the toolchain has srclink, a symlink at the dir of
			// the paths through it.
			name:    "outer_symlink_at_inner_dir",
			own:     own,
			groups:  [][]path.Path{append(slices.Clone(toolchain), "prebuilts/rust/srclink"), {"prebuilts/rust/srclink/lib.rs", "prebuilts/rust/srclink/sub/mod.rs"}},
			reasons: []string{"overlap_unusable=1"},
		},
		{
			// libcxx is nested in a group nested in the toolchain.
			name:    "chain",
			own:     own,
			groups:  [][]path.Path{{"prebuilts/rust/bin/rustc", ct + "/bin/clang"}, clangTC, libcxx},
			reasons: []string{"overlapping_groups=1"},
		},
	})
}

// TestInputGroupCacheContainsGroup checks that containsGroup memoizes
// results per pair and enforces the maxGroupPairs cap concurrently while
// still returning accurate answers when the cap is full.
func TestInputGroupCacheContainsGroup(t *testing.T) {
	const n = 16
	var outerMembers []path.Path
	for i := range n {
		outerMembers = append(outerMembers, path.Path(fmt.Sprintf("tc/sub%02d/a.h", i)))
	}
	outer := newGroupSubtree("tc", digest.Digest{Hash: "outer"}, outerMembers)
	inners := make([]*groupSubtree, n)
	for i := range n {
		m := []path.Path{path.Path(fmt.Sprintf("tc/sub%02d/a.h", i))}
		if i%2 == 1 {
			m = append(m, path.Path(fmt.Sprintf("tc/sub%02d/extra.h", i)))
		}
		inners[i] = newGroupSubtree(path.Path(fmt.Sprintf("tc/sub%02d", i)), digest.Digest{Hash: fmt.Sprintf("in%d", i)}, m)
	}

	t.Run("memo", func(t *testing.T) {
		gc := NewInputGroupCache("")
		for _, tc := range []struct {
			inner *groupSubtree
			want  bool
		}{
			{inners[0], true},
			{inners[1], false},
		} {
			if got := gc.containsGroup(outer, tc.inner); got != tc.want {
				t.Fatalf("first containsGroup=%t; want %t", got, tc.want)
			}
		}
		if got := gc.pairs.Load(); got != 2 {
			t.Fatalf("pairs=%d; want 2", got)
		}
		// repeat calls hit the memo without charging pairs again.
		for _, tc := range []struct {
			inner *groupSubtree
			want  bool
		}{
			{inners[0], true},
			{inners[1], false},
		} {
			if got := gc.containsGroup(outer, tc.inner); got != tc.want {
				t.Errorf("memo containsGroup=%t; want %t", got, tc.want)
			}
		}
		if got := gc.pairs.Load(); got != 2 {
			t.Errorf("pairs after memo hits=%d; want 2", got)
		}
	})

	t.Run("cap", func(t *testing.T) {
		gc := NewInputGroupCache("")
		gc.pairs.Store(maxGroupPairs - 1)
		runConcurrently(n, func(i int) {
			if got, want := gc.containsGroup(outer, inners[i]), i%2 == 0; got != want {
				t.Errorf("inner %d: containsGroup=%t; want %t", i, got, want)
			}
		})
		if got := gc.pairs.Load(); got != maxGroupPairs {
			t.Errorf("pairs=%d; want %d", got, maxGroupPairs)
		}
		// subsequent calls when cap is full still compute accurate answers.
		for i := range n {
			if got, want := gc.containsGroup(outer, inners[i]), i%2 == 0; got != want {
				t.Errorf("post-cap inner %d: containsGroup=%t; want %t", i, got, want)
			}
		}
		if got := gc.pairs.Load(); got != maxGroupPairs {
			t.Errorf("pairs after post-cap calls=%d; want %d", got, maxGroupPairs)
		}
	})
}

// TestInputGroupsOverlapSymlinkUnderSymlink checks that groups aren't
// merged if a symlink of one is under a symlink of the other: Build moves
// it into the target dir of the other symlink, from where its target
// leaves the merged dir.
func TestInputGroupsOverlapSymlinkUnderSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses symlinks")
	}
	dir := t.TempDir()
	writeFiles(t, dir, "src/a.cc", "tc/other/s/x.h", "tc/c/z.h", "tc/sub/extra.h")
	writeSymlinks(t, dir, [2]string{"../b", "tc/sub/a/link"}, [2]string{"../../other", "tc/sub/b/to_other"})
	testOverlapCases(t, dir, []overlapCase{
		{
			name: "symlink_under_symlink_of_outer",
			own:  []path.Path{"src/a.cc"},
			groups: [][]path.Path{
				{"tc/sub/a/link", "tc/c/z.h"},
				{"tc/sub/a/link/to_other", "tc/sub/b/to_other/s/x.h", "tc/sub/extra.h"},
			},
			reasons: []string{"overlap_unusable=1"},
		},
	})
}

// TestMergedSubtreeCanceledAndWarm checks that mergedSubtree with a
// canceled context returns ctx's error without caching mt.done, and that
// subsequent live calls build and hit the cached merged subtree.
func TestMergedSubtreeCanceledAndWarm(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	outerPaths := []path.Path{"tc/sub/a.h", "tc/other/b.h"}
	innerPaths := []path.Path{"tc/sub/a.h", "tc/sub/extra.h"}
	writeFiles(t, dir, slices.Concat(outerPaths, innerPaths)...)
	gc := NewInputGroupCache("")
	c := &Cmd{WorkspaceRoot: dir, WorkDir: ".", HashFS: newTestHashFS(t)}
	ost, err := gc.subtree(ctx, c, InputGroup{Key: "outer", Name: "outer", Paths: outerPaths})
	if err != nil || ost == nil {
		t.Fatalf("outer subtree %v, %v", ost, err)
	}
	ist, err := gc.subtree(ctx, c, InputGroup{Key: "inner", Name: "inner", Paths: innerPaths})
	if err != nil || ist == nil {
		t.Fatalf("inner subtree %v, %v", ist, err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if st, err := gc.mergedSubtree(cctx, c, ost, ist); st != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: mergedSubtree=%v, %v; want nil, %v", st, err, context.Canceled)
	}
	live, err := gc.mergedSubtree(ctx, c, ost, ist)
	if err != nil || live == nil || live.dir != "tc/sub" {
		t.Fatalf("live: mergedSubtree=%v, %v; want subtree at tc/sub", live, err)
	}
	if warm, err := gc.mergedSubtree(ctx, c, ost, ist); err != nil || warm != live {
		t.Errorf("warm: mergedSubtree=%p, %v; want cached %p", warm, err, live)
	}
}

// TestInputGroupCacheMergedCaps checks that concurrent new merged
// subtrees don't hold more than maxGroupTreeNames names, or memoize more
// than maxGroupPairs pairs.
func TestInputGroupCacheMergedCaps(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	const n, size = 24, 50
	var outerPaths, all []path.Path
	inner := make([]InputGroup, n)
	for i := range inner {
		shared := path.Path(fmt.Sprintf("ov/sub%02d/shared.h", i))
		outerPaths = append(outerPaths, shared)
		ps := []path.Path{shared}
		for f := range size - 1 {
			ps = append(ps, path.Path(fmt.Sprintf("ov/sub%02d/in%02d.h", i, f)))
		}
		all = append(all, ps...)
		inner[i] = InputGroup{Key: i, Name: fmt.Sprintf("in%02d", i), Paths: ps}
	}
	outer := InputGroup{Key: "outer", Name: "outer", Paths: outerPaths}
	writeFiles(t, dir, all...)
	for _, tc := range []struct {
		name  string
		setup func(gc *InputGroupCache)
		check func(gc *InputGroupCache) error
	}{
		{
			name:  "tree_names",
			setup: func(gc *InputGroupCache) { gc.treeNames.Store(maxGroupTreeNames - size) },
			check: func(gc *InputGroupCache) error {
				if got := gc.treeNames.Load(); got != maxGroupTreeNames {
					return fmt.Errorf("treeNames=%d; want %d", got, maxGroupTreeNames)
				}
				return nil
			},
		},
		{
			name:  "pairs",
			setup: func(gc *InputGroupCache) { gc.pairs.Store(maxGroupPairs - 1) },
			check: func(gc *InputGroupCache) error {
				if got := gc.pairs.Load(); got != maxGroupPairs {
					return fmt.Errorf("pairs=%d; want %d", got, maxGroupPairs)
				}
				return nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gc := NewInputGroupCache("")
			c := &Cmd{WorkspaceRoot: dir, WorkDir: ".", HashFS: newTestHashFS(t)}
			ost, err := gc.subtree(ctx, c, outer)
			if err != nil || ost == nil {
				t.Fatalf("outer subtree %v, %v", ost, err)
			}
			ists := make([]*groupSubtree, n)
			for i := range ists {
				ists[i], err = gc.subtree(ctx, c, inner[i])
				if err != nil || ists[i] == nil {
					t.Fatalf("inner subtree %d: %v, %v", i, ists[i], err)
				}
			}
			tc.setup(gc)
			runConcurrently(n, func(i int) {
				if _, err := gc.mergedSubtree(ctx, c, ost, ists[i]); err != nil {
					t.Error(err)
				}
			})
			if err := tc.check(gc); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestInputGroupCacheConcurrentLookup exercises simultaneous cold-to-warm
// lookups on the same key, pair, and subdir across subtree (with Unusable),
// mergedSubtree, and subdirTree for both usable and unusable entries.
// In each case a lock-free observer synchronizes only on done.Load() before
// reading through the lookup method, so publishing done before the cached
// value is caught deterministically under -race.
func TestInputGroupCacheConcurrentLookup(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	outerPaths := []path.Path{"tc/sub0/f0.h", "tc/sub0/f1.h", "tc/sub1/f2.h", "tc/sub1/f3.h"}
	innerPaths := []path.Path{"tc/sub1/f2.h", "tc/sub1/extra.h"}
	writeFiles(t, dir, slices.Concat(outerPaths, innerPaths)...)
	c := &Cmd{WorkspaceRoot: dir, WorkDir: ".", HashFS: newTestHashFS(t)}
	outer := InputGroup{Key: "outer", Name: "outer", Paths: outerPaths}
	inner := InputGroup{Key: "inner", Name: "inner", Paths: innerPaths}
	bad := InputGroup{Key: "bad", Name: "bad", Paths: []path.Path{"a/x.h", "b/y.h"}}

	// runWithObserver launches workers contending on work plus one observer
	// that waits strictly on ready() (the atomic done bit, without taking mu)
	// and then calls observe. If any worker marks failed, the observer exits
	// immediately.
	runWithObserver := func(workers int, work func(i int, failed *atomic.Bool), ready func() bool, observe func()) {
		var failed atomic.Bool
		var wg sync.WaitGroup
		wg.Go(func() {
			for !ready() {
				if failed.Load() {
					return
				}
				runtime.Gosched()
			}
			observe()
		})
		runConcurrently(workers, func(i int) { work(i, &failed) })
		wg.Wait()
	}

	const rounds, workers = 8, 4
	for round := range rounds {
		gc := NewInputGroupCache("")

		// Usable subtree racing with Unusable.
		sts := make([]*groupSubtree, workers)
		runWithObserver(workers,
			func(i int, failed *atomic.Bool) {
				st, err := gc.subtree(ctx, c, outer)
				if err != nil || st == nil {
					failed.Store(true)
					t.Errorf("round %d worker %d: outer subtree=%v, %v", round, i, st, err)
					return
				}
				sts[i] = st
			},
			func() bool {
				v, ok := gc.trees.Load(outer.Key)
				return ok && v.(*groupTree).done.Load()
			},
			func() {
				if gc.Unusable(outer.Key) {
					t.Errorf("round %d observer: usable outer reported unusable", round)
				}
				if st, err := gc.subtree(ctx, c, outer); err != nil || st == nil {
					t.Errorf("round %d observer: outer subtree=%v, %v", round, st, err)
				}
			},
		)
		ost := sts[0]
		if ost == nil {
			t.Fatalf("round %d: outer subtree is nil", round)
		}
		for i := 1; i < workers; i++ {
			if sts[i] != ost {
				t.Errorf("round %d worker %d: outer subtree %p != %p", round, i, sts[i], ost)
			}
		}

		// Unusable subtree racing with Unusable.
		runWithObserver(workers,
			func(i int, failed *atomic.Bool) {
				if st, err := gc.subtree(ctx, c, bad); err != nil || st != nil {
					failed.Store(true)
					t.Errorf("round %d worker %d: bad subtree=%v, %v; want nil, nil", round, i, st, err)
				}
			},
			func() bool {
				v, ok := gc.trees.Load(bad.Key)
				return ok && v.(*groupTree).done.Load()
			},
			func() {
				if !gc.Unusable(bad.Key) {
					t.Errorf("round %d observer: bad group not marked unusable", round)
				}
				if st, err := gc.subtree(ctx, c, bad); err != nil || st != nil {
					t.Errorf("round %d observer: bad subtree=%v, %v; want nil, nil", round, st, err)
				}
			},
		)

		ist, err := gc.subtree(ctx, c, inner)
		if err != nil || ist == nil {
			t.Fatalf("round %d: inner subtree=%v, %v", round, ist, err)
		}

		// Usable mergedSubtree.
		msts := make([]*groupSubtree, workers)
		pair := subtreePair{outer: ost, inner: ist}
		runWithObserver(workers,
			func(i int, failed *atomic.Bool) {
				st, err := gc.mergedSubtree(ctx, c, ost, ist)
				if err != nil || st == nil || st.dir != "tc/sub1" {
					failed.Store(true)
					t.Errorf("round %d worker %d: mergedSubtree=%v, %v", round, i, st, err)
					return
				}
				msts[i] = st
			},
			func() bool {
				v, ok := gc.merged.Load(pair)
				return ok && v.(*groupTree).done.Load()
			},
			func() {
				if st, err := gc.mergedSubtree(ctx, c, ost, ist); err != nil || st == nil || st.dir != "tc/sub1" {
					t.Errorf("round %d observer: mergedSubtree=%v, %v", round, st, err)
				}
			},
		)
		for i := 1; i < workers; i++ {
			if msts[i] != msts[0] {
				t.Errorf("round %d worker %d: mergedSubtree %p != %p", round, i, msts[i], msts[0])
			}
		}

		// Unusable mergedSubtree (budget full).
		gcFull := NewInputGroupCache("")
		gcFull.treeNames.Store(maxGroupTreeNames)
		runWithObserver(workers,
			func(i int, failed *atomic.Bool) {
				if st, err := gcFull.mergedSubtree(ctx, c, ost, ist); err != nil || st != nil {
					failed.Store(true)
					t.Errorf("round %d worker %d: full mergedSubtree=%v, %v; want nil, nil", round, i, st, err)
				}
			},
			func() bool {
				v, ok := gcFull.merged.Load(pair)
				return ok && v.(*groupTree).done.Load()
			},
			func() {
				if st, err := gcFull.mergedSubtree(ctx, c, ost, ist); err != nil || st != nil {
					t.Errorf("round %d observer: full mergedSubtree=%v, %v; want nil, nil", round, st, err)
				}
			},
		)

		// Usable subdirTree.
		ds := make([]digest.Digest, workers)
		runWithObserver(workers,
			func(i int, failed *atomic.Bool) {
				d, ok, err := gc.subdirTree(ctx, c, ost, "tc/sub0")
				if err != nil || !ok || d.IsZero() {
					failed.Store(true)
					t.Errorf("round %d worker %d: subdirTree=%s, %t, %v", round, i, d, ok, err)
					return
				}
				ds[i] = d
			},
			func() bool {
				v, ok := ost.subs.Load(path.Path("tc/sub0"))
				return ok && v.(*subdirDigest).done.Load()
			},
			func() {
				if d, ok, err := gc.subdirTree(ctx, c, ost, "tc/sub0"); err != nil || !ok || d.IsZero() {
					t.Errorf("round %d observer: subdirTree=%s, %t, %v", round, d, ok, err)
				}
			},
		)
		for i := 1; i < workers; i++ {
			if ds[i] != ds[0] {
				t.Errorf("round %d worker %d: subdirTree digest %s != %s", round, i, ds[i], ds[0])
			}
		}

		// Unusable subdirTree (no members in subdir).
		runWithObserver(workers,
			func(i int, failed *atomic.Bool) {
				if d, ok, err := gc.subdirTree(ctx, c, ost, "tc/empty"); err != nil || ok || !d.IsZero() {
					failed.Store(true)
					t.Errorf("round %d worker %d: empty subdirTree=%s, %t, %v; want zero, false, nil", round, i, d, ok, err)
				}
			},
			func() bool {
				v, ok := ost.subs.Load(path.Path("tc/empty"))
				return ok && v.(*subdirDigest).done.Load()
			},
			func() {
				if d, ok, err := gc.subdirTree(ctx, c, ost, "tc/empty"); err != nil || ok || !d.IsZero() {
					t.Errorf("round %d observer: empty subdirTree=%s, %t, %v; want zero, false, nil", round, d, ok, err)
				}
			},
		)
	}
}

// BenchmarkInputGroupCacheWarmHit measures parallel lookups of cached
// group, merged and subdir subtrees, as many steps with the same groups
// do.
func BenchmarkInputGroupCacheWarmHit(b *testing.B) {
	ctx := b.Context()
	dir := b.TempDir()
	var outerPaths []path.Path
	for i := range 20 {
		outerPaths = append(outerPaths, path.Path(fmt.Sprintf("tc/sub%d/f%d.h", i%4, i)))
	}
	innerPaths := []path.Path{"tc/sub1/f1.h", "tc/sub1/extra.h"}
	writeFiles(b, dir, slices.Concat(outerPaths, innerPaths)...)
	gc := NewInputGroupCache("")
	c := &Cmd{WorkspaceRoot: dir, WorkDir: ".", HashFS: newTestHashFS(b)}
	outer := InputGroup{Key: "outer", Name: "outer", Paths: outerPaths}
	ost, err := gc.subtree(ctx, c, outer)
	if err != nil || ost == nil {
		b.Fatalf("outer subtree %v, %v", ost, err)
	}
	ist, err := gc.subtree(ctx, c, InputGroup{Key: "inner", Name: "inner", Paths: innerPaths})
	if err != nil || ist == nil {
		b.Fatalf("inner subtree %v, %v", ist, err)
	}
	if st, err := gc.mergedSubtree(ctx, c, ost, ist); err != nil || st == nil {
		b.Fatalf("mergedSubtree %v, %v", st, err)
	}
	if _, ok, err := gc.subdirTree(ctx, c, ost, "tc/sub0"); err != nil || !ok {
		b.Fatalf("subdirTree %t, %v", ok, err)
	}
	b.Run("subtree", func(b *testing.B) {
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if st, err := gc.subtree(ctx, c, outer); err != nil || st != ost {
					b.Errorf("subtree %v, %v", st, err)
					return
				}
			}
		})
	})
	b.Run("mergedSubtree", func(b *testing.B) {
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if st, err := gc.mergedSubtree(ctx, c, ost, ist); err != nil || st == nil {
					b.Errorf("mergedSubtree %v, %v", st, err)
					return
				}
			}
		})
	})
	b.Run("subdirTree", func(b *testing.B) {
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if _, ok, err := gc.subdirTree(ctx, c, ost, "tc/sub0"); err != nil || !ok {
					b.Errorf("subdirTree %t, %v", ok, err)
					return
				}
			}
		})
	})
}
