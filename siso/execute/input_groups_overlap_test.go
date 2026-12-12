// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package execute

import (
	"fmt"
	"runtime"
	"slices"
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
		{
			// extra.rs is not in the toolchain.
			name:    "not_subset",
			own:     own,
			groups:  [][]path.Path{toolchain, append(slices.Clone(srcs), "prebuilts/rust/src/extra.rs")},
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
