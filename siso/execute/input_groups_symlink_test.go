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
