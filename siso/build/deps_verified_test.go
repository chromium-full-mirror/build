// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/o11y/trace"
	"go.chromium.org/build/siso/path"
)

// depsTestSetup creates a workspace with out dir "out/siso", a step
// with deps=gcc whose depfile lists deps, and the files of the
// workspace in hashfs.
type depsTestSetup struct {
	dir  string
	hfs  *hashfs.HashFS
	b    *Builder
	step *Step
}

func newDepsTestSetup(t testing.TB, depfile string) *depsTestSetup {
	t.Helper()
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hfs.Close(context.WithoutCancel(ctx)) })
	now := time.Now()
	err = hfs.WriteFile(ctx, dir, "out/siso/foo.o", []byte("obj"), false, now, []byte("cmdhash"), nil)
	if err != nil {
		t.Fatal(err)
	}
	err = hfs.WriteFile(ctx, dir, "out/siso/foo.o.d", []byte(depfile), false, now, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := &Builder{
		path:   NewPath(dir, "out/siso"),
		hashFS: hfs,
	}
	step := &Step{
		def:         fakeStepDef{},
		outputPaths: []string{"foo.o"},
		cmd: &execute.Cmd{
			WorkspaceRoot: dir,
			Outputs:       []path.Path{"out/siso/foo.o"},
			Deps:          "gcc",
			Depfile:       "out/siso/foo.o.d",
		},
	}
	return &depsTestSetup{dir: dir, hfs: hfs, b: b, step: step}
}

// writeFile writes a file in hashfs, so its digest is known.
func (s *depsTestSetup) writeFile(t testing.TB, fname string) {
	t.Helper()
	err := s.hfs.WriteFile(t.Context(), s.dir, path.New(fname), []byte(fname), false, time.Now(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
}

// writeDiskFile writes a file on disk only, so hashfs doesn't know its
// digest until it computes it.
func writeDiskFile(t testing.TB, fname string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fname, []byte(fname), mode); err != nil {
		t.Fatal(err)
	}
}

// checkDepsExistInputs returns the deps-inputs attribute of each
// check-deps-exist span.
func checkDepsExistInputs(tc *trace.Context) []int {
	var inputs []int
	for _, s := range tc.Spans() {
		if s.Name != "check-deps-exist" {
			continue
		}
		n, _ := s.Attrs["deps-inputs"].(int)
		inputs = append(inputs, n)
	}
	return inputs
}

// TestUpdateDeps_verifiedDeps checks that updateDeps doesn't check
// again that the deps checkDeps has found exist, but still checks the
// others.
func TestUpdateDeps_verifiedDeps(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside.h")
	writeDiskFile(t, outside, 0644)
	s := newDepsTestSetup(t, fmt.Sprintf("foo.o: ../../src/a.h ../../src/b.h ../../src/./c.h ../../src/link.h %s\n", outside))
	ctx := t.Context()
	s.writeFile(t, "src/a.h")
	s.writeFile(t, "src/b.h")
	s.writeFile(t, "src/c.h")
	err := s.hfs.Symlink(ctx, s.dir, "a.h", "src/link.h", time.Now(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	tc := trace.New(ctx, "01234567-89ab-cdef-0123-456789abcdef")
	ctx = trace.NewContext(ctx, tc)
	err = s.b.updateDeps(ctx, s.step)
	if err != nil {
		t.Fatalf("updateDeps: %v", err)
	}
	if !s.step.cmd.Pure {
		t.Errorf("Pure=false; want true")
	}
	// src/link.h is a symlink, and the dep outside the workspace
	// isn't stat'ed by checkDeps.
	if diff := cmp.Diff([]int{2}, checkDepsExistInputs(tc)); diff != "" {
		t.Errorf("check-deps-exist deps-inputs: diff -want +got:\n%s", diff)
	}
	if s.step.depsChecked != nil || s.step.depsVerified != nil {
		t.Errorf("depsChecked=%q depsVerified=%q; want nil", s.step.depsChecked, s.step.depsVerified)
	}
}

// TestUpdateDeps_allVerified checks that updateDeps doesn't call
// checkDepsExist when checkDeps has found all deps.
func TestUpdateDeps_allVerified(t *testing.T) {
	s := newDepsTestSetup(t, "foo.o: ../../src/a.h ../../src/b.h gen/gen.h\n")
	s.writeFile(t, "src/a.h")
	s.writeFile(t, "src/b.h")
	err := s.hfs.WriteFile(t.Context(), s.dir, "out/siso/gen/gen.h", []byte("gen"), false, time.Now(), []byte("gen-cmdhash"), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	tc := trace.New(ctx, "01234567-89ab-cdef-0123-456789abcdef")
	ctx = trace.NewContext(ctx, tc)
	err = s.b.updateDeps(ctx, s.step)
	if err != nil {
		t.Fatalf("updateDeps: %v", err)
	}
	if !s.step.cmd.Pure {
		t.Errorf("Pure=false; want true")
	}
	if got := checkDepsExistInputs(tc); len(got) != 0 {
		t.Errorf("check-deps-exist deps-inputs=%v; want no check", got)
	}
}

// TestUpdateDeps_undigestable checks that a dep that checkDeps can
// stat, but whose digest can't be computed, still makes the step
// impure, as it did when checkDepsExist checked all deps.
func TestUpdateDeps_undigestable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod 0 does not block reads on windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root can read the unreadable file")
	}
	s := newDepsTestSetup(t, "foo.o: ../../src/a.h ../../src/unreadable.h\n")
	s.writeFile(t, "src/a.h")
	writeDiskFile(t, filepath.Join(s.dir, "src/unreadable.h"), 0)
	err := s.b.updateDeps(t.Context(), s.step)
	if err != nil {
		t.Fatalf("updateDeps: %v", err)
	}
	if s.step.cmd.Pure {
		t.Errorf("Pure=true; want false")
	}
}

// TestCanonicalDeps checks that the paths canonicalDeps takes from
// checkDeps are the paths FromRelativePath returns for the deps.
func TestCanonicalDeps(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside.h")
	writeDiskFile(t, outside, 0644)
	s := newDepsTestSetup(t, "")
	ctx := t.Context()
	for _, f := range []string{"src/a.h", "src/b/c.h", "out/siso/gen/gen.h", "out/siso/obj/x.h"} {
		s.writeFile(t, f)
	}
	if err := os.MkdirAll(filepath.Join(s.dir, "src/dir"), 0755); err != nil {
		t.Fatal(err)
	}
	deps := []string{
		"../../src/a.h",
		"../../src/./a.h",
		"../../src//b/c.h",
		"../../src/b/../a.h",
		"gen/gen.h",
		"./obj/x.h",
		"obj/../obj/x.h",
		filepath.Join(s.dir, "src/b/c.h"),
		filepath.Join(s.dir, "out/siso/gen/gen.h"),
		"../../src/dir",
		outside,
	}
	err := checkDeps(ctx, s.b, s.step, deps)
	if err != nil {
		t.Fatalf("checkDeps: %v", err)
	}
	got, verified := canonicalDeps(ctx, s.b, s.step, deps)
	var want []path.Path
	for _, dep := range deps {
		want = append(want, s.b.path.FromRelativePath(ctx, dep))
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("canonicalDeps: diff -want +got:\n%s", diff)
	}
	wantVerified := make([]bool, len(deps))
	for i := range deps {
		// all but the dep outside the workspace.
		wantVerified[i] = deps[i] != outside
	}
	if diff := cmp.Diff(wantVerified, verified); diff != "" {
		t.Errorf("canonicalDeps verified: diff -want +got:\n%s", diff)
	}

	// A different list (e.g. msvc appends the source) uses
	// checkDeps' paths only for the deps it checked.
	err = checkDeps(ctx, s.b, s.step, deps[:2])
	if err != nil {
		t.Fatalf("checkDeps: %v", err)
	}
	other := []string{deps[0], "../../src/b/c.h", deps[2]}
	got, verified = canonicalDeps(ctx, s.b, s.step, other)
	want = []path.Path{"src/a.h", "src/b/c.h", "src/b/c.h"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("canonicalDeps(other): diff -want +got:\n%s", diff)
	}
	if diff := cmp.Diff([]bool{true, false, false}, verified); diff != "" {
		t.Errorf("canonicalDeps(other) verified: diff -want +got:\n%s", diff)
	}
}

func TestUnverifiedDeps(t *testing.T) {
	deps := []path.Path{"a", "B", "c", "d"}
	for _, tc := range []struct {
		name     string
		verified []bool
		expanded []path.Path
		want     []path.Path
	}{
		{
			name:     "none_verified",
			expanded: deps,
			want:     deps,
		},
		{
			name:     "same_slice",
			verified: []bool{true, false, true, false},
			expanded: deps,
			want:     []path.Path{"B", "d"},
		},
		{
			name:     "all_verified",
			verified: []bool{true, true, true, true},
			expanded: deps,
			want:     []path.Path{},
		},
		{
			name:     "case_variants",
			verified: []bool{true, true, true, false},
			expanded: []path.Path{"a", "A", "B", "b", "c", "d"},
			want:     []path.Path{"a", "A", "B", "b", "c", "d"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := unverifiedDeps(deps, tc.verified, tc.expanded)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("unverifiedDeps: diff -want +got:\n%s", diff)
			}
		})
	}
}

// BenchmarkUpdateDeps measures updateDeps of a cache hit with a depfile
// of 500 headers whose digests are known.
func BenchmarkUpdateDeps(b *testing.B) {
	var sb strings.Builder
	sb.WriteString("foo.o: ../../src/foo.cc")
	var files []string
	files = append(files, "src/foo.cc")
	for i := range 500 {
		f := fmt.Sprintf("third_party/lib%d/include/lib%d/header%d.h", i%20, i%20, i)
		files = append(files, f)
		fmt.Fprintf(&sb, " \\\n  ../../%s", f)
	}
	sb.WriteString("\n")
	s := newDepsTestSetup(b, sb.String())
	for _, f := range files {
		s.writeFile(b, f)
	}
	ctx := b.Context()
	for b.Loop() {
		err := s.b.updateDeps(ctx, s.step)
		if err != nil {
			b.Fatal(err)
		}
	}
}
