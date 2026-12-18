// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package execute

import (
	"fmt"
	mathrand "math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

// TestSortPaths checks that sortPaths sorts lists made of sorted runs
// and other paths, returns sorted lists themselves, and reports directory
// inputs accurately.
func TestSortPaths(t *testing.T) {
	rnd := mathrand.New(mathrand.NewPCG(1, 2))
	name := func() path.Path {
		if rnd.IntN(40) == 0 {
			return path.Path(fmt.Sprintf("d%d/dir%d/", rnd.IntN(10), rnd.IntN(10)))
		}
		return path.Path(fmt.Sprintf("d%d/f%d", rnd.IntN(10), rnd.IntN(30)))
	}
	for iter := range 200 {
		var paths []path.Path
		for range rnd.IntN(4) {
			var run []path.Path
			for range rnd.IntN(100) {
				run = append(run, name())
			}
			slices.Sort(run)
			paths = append(paths, run...)
			for range rnd.IntN(5) {
				paths = append(paths, name())
			}
		}
		want := slices.Sorted(slices.Values(paths))
		wantDir := slices.ContainsFunc(paths, isDirInput)
		buf := make([]path.Path, 2*len(paths))
		got, gotDir := sortPaths(buf, slices.Clone(paths))
		if !slices.Equal(got, want) {
			t.Fatalf("iter %d: sortPaths(%q)=%q; want %q", iter, paths, got, want)
		}
		if gotDir != wantDir {
			t.Fatalf("iter %d: sortPaths(%q) hasDirInput=%t; want %t", iter, paths, gotDir, wantDir)
		}
		if slices.IsSorted(paths) && len(paths) > 0 && &got[0] == &buf[0] {
			t.Fatalf("iter %d: sortPaths copied the sorted list %q", iter, paths)
		}
	}
}

// TestInputTreeSorted checks that inputTree returns the entries of the
// working directory and the inputs in the order that sortEntriesByName
// gives them, for inputs in any order, and for inputs that have the
// same name as another entry.
func TestInputTreeSorted(t *testing.T) {
	c := newDigestTestCmd(t, 300)
	ctx := t.Context()
	if err := os.MkdirAll(filepath.Join(c.WorkspaceRoot, "src/dirin/sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"src/dirin/b.h", "src/dirin/sub/a.h", "src/dirin/a.h"} {
		if err := os.WriteFile(filepath.Join(c.WorkspaceRoot, f), []byte(f), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(c.WorkspaceRoot, "out/siso"), 0o755); err != nil {
		t.Fatal(err)
	}
	inputs := c.Inputs
	rnd := mathrand.New(mathrand.NewPCG(1, 2))
	for _, tc := range []struct {
		name   string
		inputs func() []path.Path
	}{
		{"given", func() []path.Path { return inputs }},
		{"sorted", func() []path.Path { return slices.Sorted(slices.Values(inputs)) }},
		{"shuffled", func() []path.Path {
			s := slices.Clone(inputs)
			rnd.Shuffle(len(s), func(i, j int) { s[i], s[j] = s[j], s[i] })
			return s
		}},
		{"tools_first_dirs_last", func() []path.Path {
			s := []path.Path{"src/link", "src/dir9/f9.h"}
			s = append(s, slices.Sorted(slices.Values(inputs))...)
			return append(s, "src/dir3", "out/siso/gen", "src", ".", "missing/x.h")
		}},
		{"duplicate", func() []path.Path { return append(slices.Clone(inputs), inputs[5], inputs[7]) }},
		{"workdir", func() []path.Path { return append(slices.Clone(inputs), "out/siso") }},
		{"dir_input", func() []path.Path { return append(slices.Clone(inputs), "src/dirin/") }},
		{"dir_input_and_file", func() []path.Path { return append(slices.Clone(inputs), "src/dirin/", "src/dirin/a.h") }},
		{"dir_input_contains_workdir", func() []path.Path { return append(slices.Clone(inputs), "out/") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c.Inputs = tc.inputs()
			want, err := c.HashFS.AppendEntries(ctx, []merkletree.Entry{{Name: c.WorkDir}}, c.WorkspaceRoot, c.Inputs)
			if err != nil {
				t.Fatal(err)
			}
			sortEntriesByName(want)
			buf, err := c.inputTree(ctx)
			if err != nil {
				t.Fatal(err)
			}
			got := *buf
			if len(got) != len(want) {
				t.Fatalf("inputTree returned %d entries; want %d", len(got), len(want))
			}
			for i := range want {
				if got[i].Name != want[i].Name || got[i].Target != want[i].Target || got[i].Data.Digest() != want[i].Data.Digest() || got[i].IsExecutable != want[i].IsExecutable {
					t.Errorf("entry %d = %v; want %v", i, got[i], want[i])
				}
			}
			putEntriesBuf(buf)
		})
	}
}
