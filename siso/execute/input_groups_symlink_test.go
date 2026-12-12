// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package execute

import (
	"cmp"
	"fmt"
	stdpath "path"
	"runtime"
	"slices"
	"testing"

	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

// symlinkCase is a workspace with own symlink inputs for
// testSymlinkCases.
type symlinkCase struct {
	name string
	// files are written with their names as contents, and links are
	// symlinks {target, name}.
	files []path.Path
	links [][2]string
	// workDir is "out" if empty.
	workDir      path.Path
	canonicalize bool
	inputs       []path.Path
	groups       []InputGroup
	// spliced is whether the digest must use the groups; if false, it
	// may or may not.
	spliced bool
}

// testSymlinkCases checks that the action digest and the lookup key with
// the groups of each case are the flat ones.
func testSymlinkCases(t *testing.T, cases []symlinkCase) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses symlinks")
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			writeFiles(t, dir, tc.files...)
			writeSymlinks(t, dir, tc.links...)
			hashFS := newTestHashFS(t)
			workDir := cmp.Or(tc.workDir, "out")
			newCmd := func() *Cmd {
				return &Cmd{
					ID:              tc.name,
					Args:            []string{"cc"},
					WorkspaceRoot:   dir,
					WorkDir:         workDir,
					Pure:            true,
					HashFS:          hashFS,
					CanonicalizeDir: tc.canonicalize,
				}
			}
			fc := newCmd()
			fc.Inputs = slices.Clone(tc.inputs)
			for _, g := range tc.groups {
				fc.Inputs = append(fc.Inputs, g.Paths...)
			}
			want, err := fc.Digest(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			gc := NewInputGroupCache("")
			c := newCmd()
			c.Inputs, c.InputGroups, c.InputGroupCache = slices.Clone(tc.inputs), tc.groups, gc
			got, ok, err := c.DigestWithInputGroups(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if ok && got != want {
				t.Errorf("DigestWithInputGroups %s; want flat %s", got, want)
			}
			if tc.spliced && !ok {
				t.Errorf("DigestWithInputGroups didn't splice: %+v", gc.ActionStats())
			}
			kc := newCmd()
			kc.Inputs, kc.InputGroups, kc.InputGroupCache = slices.Clone(tc.inputs), tc.groups, gc
			key, err := kc.Digest(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if key != want {
				t.Errorf("Digest with groups %s (spliced=%t); want flat %s", key, len(kc.GroupSplice().Groups) > 0, want)
			}
			if tc.spliced && len(kc.GroupSplice().Groups) == 0 {
				t.Errorf("Digest didn't splice: %+v", gc.Stats())
			}
		})
	}
}

// tcGroupFiles returns the files of a group in tc, and the group.
func tcGroupFiles() ([]path.Path, InputGroup) {
	files := []path.Path{"tc/lib/a.h", "tc/lib/b.h", "tc/inc/c.h", "tc/inc/d.h", "src/a.cc", "other/x.h"}
	return files, InputGroup{Key: "tc", Name: "tc", Paths: files[:4]}
}

// TestInputGroupsOwnSymlinks checks own symlink inputs that the tree
// resolves (entries under them, also after canonicalizeDir) or that
// share their name with a directory entry, such as the working dir.
func TestInputGroupsOwnSymlinks(t *testing.T) {
	files, tc := tcGroupFiles()
	var many []path.Path
	for i := range 100 {
		many = append(many, path.Path(fmt.Sprintf("src/f%03d.h", i)))
	}
	files = append(files, many...)
	groups := []InputGroup{tc}
	var cases []symlinkCase
	// The working dir is an own symlink, so there is a dir entry
	// and a symlink with the same name, whose order the unstable sort
	// may change with the number of entries.
	for _, n := range []int{0, 13, 20, 50, 100} {
		for _, target := range []string{"../tc/lib", "../tc/newdir", "../other"} {
			cases = append(cases, symlinkCase{
				name:    fmt.Sprintf("workdir_is_symlink_to_%s_%d_inputs", stdpath.Base(target), n),
				files:   files,
				links:   [][2]string{{target, "src/wd"}},
				workDir: "src/wd",
				inputs:  append([]path.Path{"src/a.cc", "src/wd"}, many[:n]...),
				groups:  groups,
			})
		}
	}
	testSymlinkCases(t, append(cases, []symlinkCase{
		{
			// canonicalizeDir moves the symlink above an own entry.
			name:         "canonicalized_symlink_in_workdir_entry_in_cdir",
			files:        append(slices.Clone(files), "out/x/sub/extra.h"),
			links:        [][2]string{{"../../tc/lib", "out/Release/sub"}},
			workDir:      "out/Release",
			canonicalize: true,
			inputs:       []path.Path{"src/a.cc", "out/Release/sub", "out/x/sub/extra.h"},
			groups:       groups,
		},
		{
			name:         "canonicalized_symlink_to_group_dir",
			files:        append(slices.Clone(files), "out/x/link/extra.h"),
			links:        [][2]string{{"../../tc", "out/Default/link"}},
			workDir:      "out/Default",
			canonicalize: true,
			inputs:       []path.Path{"src/a.cc", "out/Default/link", "out/x/link/extra.h"},
			groups:       groups,
		},
		{
			// canonicalizeDir moves an own entry under the symlink.
			name:         "canonicalized_symlink_in_cdir_entry_in_workdir",
			files:        append(slices.Clone(files), "out/z/rev/extra.h"),
			links:        [][2]string{{"../../tc/lib", "out/x/rev"}},
			workDir:      "out/z",
			canonicalize: true,
			inputs:       []path.Path{"src/a.cc", "out/x/rev", "out/z/rev/extra.h"},
			groups:       groups,
		},
		{
			name:         "canonicalized_entry_under_symlink_above_cdir",
			files:        append(slices.Clone(files), "zbuild/Default/extra.h"),
			links:        [][2]string{{"tc/lib", "out"}},
			workDir:      "zbuild/Default",
			canonicalize: true,
			inputs:       []path.Path{"src/a.cc", "out", "zbuild/Default/extra.h"},
			groups:       groups,
		},
		{
			// the working dir entry is moved to the symlink.
			name:         "canonicalized_workdir_is_symlink",
			files:        files,
			links:        [][2]string{{"../tc/newdir", "out/x"}},
			workDir:      "z/Default",
			canonicalize: true,
			inputs:       []path.Path{"src/a.cc", "out/x"},
			groups:       groups,
		},
		{
			// a harmless symlink sorts before one with a non-member
			// under it.
			name:   "second_symlink_with_input_under_it",
			files:  append(slices.Clone(files), "tc/lib/extra.h"),
			links:  [][2]string{{"a.cc", "src/link.cc"}, {"../tc/lib", "src/tclib"}},
			inputs: []path.Path{"src/a.cc", "src/link.cc", "src/tclib", "src/tclib/extra.h"},
			groups: groups,
		},
		{
			// a sibling that sorts between the symlink and the
			// entries under it.
			name:   "sibling_sorts_between_symlink_and_input_under_it",
			files:  append(slices.Clone(files), "tc/lib/extra.h", "src/tclib.bak"),
			links:  [][2]string{{"../tc/lib", "src/tclib"}},
			inputs: []path.Path{"src/a.cc", "src/tclib", "src/tclib.bak", "src/tclib/extra.h"},
			groups: groups,
		},
		{
			// the symlink's name is a string prefix of the group
			// dir, but the group dir isn't under it.
			name:    "symlink_name_prefix_of_group_dir",
			files:   files,
			links:   [][2]string{{"other", "t"}},
			inputs:  []path.Path{"src/a.cc", "t"},
			groups:  groups,
			spliced: true,
		},
		{
			name:    "symlinks_without_entries_under_them",
			files:   files,
			links:   [][2]string{{"a.cc", "src/link.cc"}, {"../tc/lib", "src/tclib"}},
			inputs:  []path.Path{"src/a.cc", "src/link.cc", "src/tclib"},
			groups:  groups,
			spliced: true,
		},
	}...))
}

// TestInputGroupsOwnSymlinksWithEntries checks own symlinks with entries
// under them, which the tree merges into their target dirs, with split
// groups: chained symlinks, symlinks under the target dir, and
// canonicalizeDir.
func TestInputGroupsOwnSymlinksWithEntries(t *testing.T) {
	files, tc := tcGroupFiles()
	groups := []InputGroup{tc}
	g := InputGroup{Key: "g", Name: "g", Paths: []path.Path{"g/a.h", "g/sub2/c.h"}}
	bgrp := InputGroup{Key: "bgrp", Name: "bgrp", Paths: []path.Path{"b/grp/m1.h", "b/grp/m2.h"}}
	// a group with chained symlinks, split by tc2/extra.txt. tc2/c/z.h
	// is a member only through them.
	tc2 := InputGroup{Key: "tc2", Name: "tc2", Paths: []path.Path{"tc2/a/link1", "tc2/a/link1/sub/z.h", "tc2/b/sub", "tc2/c/x.h", "tc2/c/y.h", "tc2/d/e.h"}}
	testSymlinkCases(t, []symlinkCase{
		{
			// a/link resolves to pre, a strict ancestor of the
			// spliced subtree pre/tc.
			name:   "symlink_target_above_group",
			files:  []path.Path{"src/a.cc", "pre/tc/a.h", "pre/tc/b.h", "pre/tc/extra.h"},
			links:  [][2]string{{"../pre", "a/link"}},
			inputs: []path.Path{"src/a.cc", "a/link", "a/link/tc/extra.h"},
			groups: []InputGroup{{Key: "pretc", Name: "pretc", Paths: []path.Path{"pre/tc/a.h", "pre/tc/b.h"}}},
		},
		{
			// a/link/sub/extra.h is merged into b/sub, which is a
			// symlink to the group dir.
			name:   "symlink_under_target",
			files:  append(slices.Clone(files), "g/a.h", "g/sub2/c.h", "g/extra.h"),
			links:  [][2]string{{"../b", "a/link"}, {"../g", "b/sub"}},
			inputs: []path.Path{"src/a.cc", "a/link", "a/link/sub/extra.h", "b/sub"},
			groups: []InputGroup{g},
		},
		{
			// the subtree b/grp makes the tree visit b before a.
			name:   "symlink_under_target_visited_first",
			files:  append(slices.Clone(files), "b/grp/m1.h", "b/grp/m2.h", "b/target/t.h", "other/s.h"),
			links:  [][2]string{{"../b/target", "a/link"}, {"../../other", "b/target/s"}},
			inputs: []path.Path{"src/a.cc", "a/link", "a/link/s/s.h", "b/target/s"},
			groups: []InputGroup{bgrp},
		},
		{
			name:   "target_under_symlink",
			files:  append(slices.Clone(files), "other/sub/y.h"),
			links:  [][2]string{{"../b/sub", "a/link"}, {"../other", "b"}},
			inputs: []path.Path{"src/a.cc", "a/link", "a/link/y.h", "b"},
			groups: groups,
		},
		{
			// the subtree z/grp makes the tree visit z before a, so
			// it resolves z/b only if a is merged into it first.
			name:   "target_under_symlink_visited_first",
			files:  append(slices.Clone(files), "z/grp/m1.h", "z/grp/m2.h", "other/sub/f.h"),
			links:  [][2]string{{"../z/b/sub", "a/link"}, {"../other", "z/b"}},
			inputs: []path.Path{"src/a.cc", "a/link", "a/link/f.h", "z/b"},
			groups: []InputGroup{{Key: "zgrp", Name: "zgrp", Paths: []path.Path{"z/grp/m1.h", "z/grp/m2.h"}}},
		},
		{
			name:   "target_is_parent",
			files:  files,
			links:  [][2]string{{".", "src/self"}},
			inputs: []path.Path{"src/a.cc", "src/self", "src/self/a.cc"},
			groups: groups,
		},
		{
			// the split group's symlinks leave their subdirs, so
			// they are own entries, and chain.
			name:   "split_group_chained_symlinks",
			files:  append(slices.Clone(files), "tc2/c/x.h", "tc2/c/y.h", "tc2/c/z.h", "tc2/d/e.h", "tc2/extra.txt"),
			links:  [][2]string{{"../b", "tc2/a/link1"}, {"../c", "tc2/b/sub"}},
			inputs: []path.Path{"src/a.cc", "tc2/extra.txt"},
			groups: []InputGroup{tc2},
		},
		{
			// the target is outside the groups, also after
			// canonicalizeDir.
			name:         "canonicalized_symlink_target_outside_groups",
			files:        append(slices.Clone(files), "out/x/sub/extra.h", "other/extra.h"),
			links:        [][2]string{{"../../other", "out/Release/sub"}},
			workDir:      "out/Release",
			canonicalize: true,
			inputs:       []path.Path{"src/a.cc", "out/Release/sub", "out/x/sub/extra.h"},
			groups:       groups,
			spliced:      true,
		},
		{
			name:    "symlink_target_outside_groups",
			files:   append(slices.Clone(files), "other/y.h"),
			links:   [][2]string{{"../other", "src/olink"}},
			inputs:  []path.Path{"src/a.cc", "src/olink", "src/olink/y.h", "other/x.h"},
			groups:  groups,
			spliced: true,
		},
	})
}

// TestSymlinkConflictTarget checks that an own symlink with an entry
// under it is only resolved if its target stays in the tree
// (symlinkStaysIn), also for a drive-relative target on Windows.
func TestSymlinkConflictTarget(t *testing.T) {
	for _, tc := range []struct {
		target string
		ok     bool
	}{
		{target: "../other", ok: true},
		{target: "../../x", ok: false},
		{target: "..", ok: false},
		{target: "/abs", ok: false},
		{target: `..\x`, ok: false},
		// a plain name elsewhere.
		{target: "C:x", ok: runtime.GOOS != "windows"},
	} {
		kept := []merkletree.Entry{
			{Name: "src/a.cc"},
			{Name: "src/l", Target: tc.target},
			{Name: "src/l/f.h"},
		}
		reason, resolved := symlinkConflict(kept, nil)
		if ok := reason == ""; ok != tc.ok || ok != resolved {
			t.Errorf("target %q: symlinkConflict=%q, %t; want ok=%t", tc.target, reason, resolved, tc.ok)
		}
	}
}
