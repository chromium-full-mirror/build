// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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
	return newDepsTestSetupWithBase(t, "out/siso", depfile)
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
	if s.step.depsChecked != nil || s.step.depsVerified != nil || s.step.depsAllVerified {
		t.Errorf("depsChecked=%q depsVerified=%q depsAllVerified=%t; want cleared", s.step.depsChecked, s.step.depsVerified, s.step.depsAllVerified)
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
	if s.step.depsChecked != nil || s.step.depsVerified != nil || s.step.depsAllVerified {
		t.Errorf("depsChecked=%q depsVerified=%q depsAllVerified=%t; want cleared", s.step.depsChecked, s.step.depsVerified, s.step.depsAllVerified)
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

	// Cursor hits after an unverified dep must still record the exact
	// workspace path, and empty deps stay unverified.
	afterUnverified := []string{outside, "../../src/a.h", "gen/gen.h", ""}
	if err := checkDeps(ctx, s.b, s.step, afterUnverified); err != nil {
		t.Fatalf("checkDeps(afterUnverified): %v", err)
	}
	got, verified = canonicalDeps(ctx, s.b, s.step, afterUnverified)
	want = make([]path.Path, len(afterUnverified))
	for i, dep := range afterUnverified {
		want[i] = s.b.path.FromRelativePath(ctx, dep)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("canonicalDeps(afterUnverified): diff -want +got:\n%s", diff)
	}
	if diff := cmp.Diff([]bool{false, true, true, false}, verified); diff != "" {
		t.Errorf("canonicalDeps(afterUnverified) verified: diff -want +got:\n%s", diff)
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

func newDepsTestSetupWithBase(t testing.TB, baseDir, depfile string) *depsTestSetup {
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
	outObj := "foo.o"
	outDep := "foo.o.d"
	if baseDir != "" && baseDir != "." {
		outObj = baseDir + "/foo.o"
		outDep = baseDir + "/foo.o.d"
	}
	now := time.Now()
	if err := hfs.WriteFile(ctx, dir, path.New(outObj), []byte("obj"), false, now, []byte("cmdhash"), nil); err != nil {
		t.Fatal(err)
	}
	if err := hfs.WriteFile(ctx, dir, path.New(outDep), []byte(depfile), false, now, nil, nil); err != nil {
		t.Fatal(err)
	}
	b := &Builder{
		path:   NewPath(dir, baseDir),
		hashFS: hfs,
	}
	step := &Step{
		def:         fakeStepDef{},
		outputPaths: []string{"foo.o"},
		cmd: &execute.Cmd{
			WorkspaceRoot: dir,
			Outputs:       []path.Path{path.New(outObj)},
			Deps:          "gcc",
			Depfile:       path.New(outDep),
		},
	}
	return &depsTestSetup{dir: dir, hfs: hfs, b: b, step: step}
}

func TestUpdateDeps_fastPathParity(t *testing.T) {
	t.Run("base_dir_dot", func(t *testing.T) {
		s := newDepsTestSetupWithBase(t, ".", "foo.o: src/a.h out/gen.h\n")
		s.writeFile(t, "src/a.h")
		if err := s.hfs.WriteFile(t.Context(), s.dir, "out/gen.h", []byte("gen"), false, time.Now(), []byte("genhash"), nil); err != nil {
			t.Fatal(err)
		}
		tc := trace.New(t.Context(), "01234567-89ab-cdef-0123-456789abcdef")
		ctx := trace.NewContext(t.Context(), tc)
		if err := s.b.updateDeps(ctx, s.step); err != nil {
			t.Fatalf("updateDeps: %v", err)
		}
		if !s.step.cmd.Pure {
			t.Errorf("Pure=false; want true")
		}
		if got := checkDepsExistInputs(tc); len(got) != 0 {
			t.Errorf("check-deps-exist deps-inputs=%v; want no check", got)
		}
	})

	t.Run("missing_dep", func(t *testing.T) {
		s := newDepsTestSetup(t, "foo.o: ../../src/a.h ../../src/missing.h\n")
		s.writeFile(t, "src/a.h")
		err := s.b.updateDeps(t.Context(), s.step)
		if _, ok := errors.AsType[DepsError](err); !ok {
			t.Errorf("updateDeps=%v; want DepsError", err)
		}
	})

	t.Run("same_subdir_root_and_base", func(t *testing.T) {
		s := newDepsTestSetup(t, "")
		ctx := t.Context()
		s.writeFile(t, "shared/a.h")
		s.writeFile(t, "out/siso/shared/b.h")
		if err := checkDeps(ctx, s.b, s.step, []string{"../../shared/a.h", "shared/a.h"}); err == nil {
			t.Error("checkDeps(missing base shared/a.h) = nil; want DepsError")
		} else if _, ok := errors.AsType[DepsError](err); !ok {
			t.Errorf("checkDeps(missing base shared/a.h) = %v; want DepsError", err)
		}
		if err := checkDeps(ctx, s.b, s.step, []string{"shared/b.h", "../../shared/b.h"}); err == nil {
			t.Error("checkDeps(missing root shared/b.h) = nil; want DepsError")
		} else if _, ok := errors.AsType[DepsError](err); !ok {
			t.Errorf("checkDeps(missing root shared/b.h) = %v; want DepsError", err)
		}
		if err := checkDeps(ctx, s.b, s.step, []string{"../../shared/a.h", "shared/b.h"}); err != nil {
			t.Errorf("checkDeps(both present) = %v; want nil", err)
		}
	})

	t.Run("output_in_deps", func(t *testing.T) {
		s := newDepsTestSetup(t, "")
		ctx := t.Context()
		s.writeFile(t, "src/a.h")
		s.writeFile(t, "src/foo.o")
		s.writeFile(t, "out/siso/xfoo.o")
		if err := s.hfs.WriteFile(ctx, s.dir, "out/siso/bar.o", []byte("bar"), false, time.Now(), []byte("cmdhash"), nil); err != nil {
			t.Fatal(err)
		}
		s.step.cmd.Outputs = []path.Path{"out/siso/foo.o", "out/siso/bar.o"}
		for _, dep := range []string{
			"foo.o",
			"bar.o",
			"./foo.o",
			"obj/../foo.o",
			"../siso/foo.o",
			"../../out/siso/foo.o",
			"foo.o/",
			"foo.o/.",
			"foo.o/x/..",
			filepath.Join(s.dir, "out/siso/foo.o"),
		} {
			err := checkDeps(ctx, s.b, s.step, []string{"../../src/a.h", dep})
			if _, ok := errors.AsType[DepsError](err); !ok {
				t.Errorf("checkDeps(%q) = %v; want DepsError", dep, err)
			}
		}
		if err := checkDeps(ctx, s.b, s.step, []string{"../../src/a.h", "xfoo.o", "../../src/foo.o"}); err != nil {
			t.Errorf("checkDeps(non-outputs) = %v; want nil", err)
		}
	})

	t.Run("escaping_relative_missing", func(t *testing.T) {
		s := newDepsTestSetup(t, "foo.o: ../../src/a.h ../../../nonexistent_escape_dep.h\n")
		s.writeFile(t, "src/a.h")
		err := s.b.updateDeps(t.Context(), s.step)
		if _, ok := errors.AsType[DepsError](err); !ok {
			t.Errorf("updateDeps = %v; want DepsError", err)
		}
	})

	t.Run("missing_deps_checks_generated_only", func(t *testing.T) {
		s := newDepsTestSetup(t, "foo.o: ../../src/a.h gen/gen.h build.ninja\n")
		ctx := t.Context()
		s.writeFile(t, "src/a.h")
		now := time.Now()
		if err := s.hfs.WriteFile(ctx, s.dir, "out/siso/gen/gen.h", []byte("g"), false, now, []byte("genhash"), nil); err != nil {
			t.Fatal(err)
		}
		if err := s.hfs.WriteFile(ctx, s.dir, "out/siso/build.ninja", []byte("n"), false, now, []byte("gnhash"), nil); err != nil {
			t.Fatal(err)
		}
		var gotInputs []path.Path
		s.b.missingDeps = MissingDepsFatal
		s.step.def = fakeStepDef{
			checkMissingDeps: func(_ context.Context, in []path.Path) (bool, error) {
				gotInputs = slices.Clone(in)
				return false, errors.New("missing dep")
			},
		}
		err := s.b.updateDeps(ctx, s.step)
		if _, ok := errors.AsType[DepsError](err); !ok {
			t.Fatalf("updateDeps = %v; want DepsError", err)
		}
		if diff := cmp.Diff([]path.Path{"out/siso/gen/gen.h"}, gotInputs); diff != "" {
			t.Errorf("CheckMissingDeps inputs diff (-want +got):\n%s", diff)
		}
	})

	t.Run("case_sensitives_not_skipped", func(t *testing.T) {
		s := newDepsTestSetup(t, "foo.o: ../../src/a.h\n")
		s.writeFile(t, "src/a.h")
		s.step.def = fakeStepDef{
			expandedCaseSensitives: func(_ context.Context, in []path.Path) []path.Path {
				return append(slices.Clone(in), "src/missing_variant.h")
			},
		}
		if err := s.b.updateDeps(t.Context(), s.step); err != nil {
			t.Fatalf("updateDeps: %v", err)
		}
		if s.step.cmd.Pure {
			t.Errorf("Pure=true; want false")
		}
	})

	t.Run("negative_dir_cursor_cache_symlink_out", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks require elevated privilege on Windows")
		}
		s := newDepsTestSetupWithBase(t, ".", "foo.o: out/gen/a.h out/gen/b.h out/gen/sub/c.h\n")
		writeDiskFile(t, filepath.Join(s.dir, "real_out/gen/a.h"), 0644)
		writeDiskFile(t, filepath.Join(s.dir, "real_out/gen/b.h"), 0644)
		writeDiskFile(t, filepath.Join(s.dir, "real_out/gen/sub/c.h"), 0644)
		if err := os.Symlink("real_out", filepath.Join(s.dir, "out")); err != nil {
			t.Fatal(err)
		}
		if err := s.b.updateDeps(t.Context(), s.step); err != nil {
			t.Fatalf("updateDeps: %v", err)
		}
		if !s.step.cmd.Pure {
			t.Errorf("Pure=false; want true")
		}
		dc, ok := newDepCursorCache(t.Context(), s.b)
		if !ok {
			t.Fatal("newDepCursorCache = false; want true")
		}
		defer dc.release()
		if _, ok := dc.lookupDir("out/gen/sub", true); ok {
			t.Fatal("lookupDir(out/gen/sub) = true; want false across symlink")
		}
		for _, d := range []string{"out", "out/gen", "out/gen/sub"} {
			cur, cached := dc.rootDirs[d]
			if !cached || cur.Valid() {
				t.Errorf("rootDirs[%q] = (%v, cached=%t); want zero cached cursor", d, cur.Valid(), cached)
			}
		}
		if dc.lastDir != "out/gen/sub" || dc.lastCur.Valid() {
			t.Errorf("lastDir=%q lastCur.Valid()=%t; want %q, false", dc.lastDir, dc.lastCur.Valid(), "out/gen/sub")
		}
		if _, ok := dc.lookupDir("out/gen/sub", true); ok {
			t.Fatal("cached lookupDir(out/gen/sub) = true; want false")
		}
	})

	t.Run("msvc_appended_source_checked", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			src      string
			create   bool
			wantPure bool
		}{
			{name: "missing_source", src: "../../src/missing.cc", wantPure: false},
			{name: "present_source", src: "../../src/foo.cc", create: true, wantPure: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := newDepsTestSetup(t, "")
				s.writeFile(t, "src/a.h")
				if tc.create {
					s.writeFile(t, "src/foo.cc")
				}
				s.step.cmd.Deps = "msvc"
				s.step.cmd.Depfile = ""
				s.step.cmd.Args = []string{"cl.exe", "/c", tc.src}
				if _, err := s.step.cmd.StdoutWriter().Write([]byte("Note: including file: ../../src/a.h\r\n")); err != nil {
					t.Fatal(err)
				}
				tr := trace.New(t.Context(), "01234567-89ab-cdef-0123-456789abcdef")
				ctx := trace.NewContext(t.Context(), tr)
				if err := s.b.updateDeps(ctx, s.step); err != nil {
					t.Fatalf("updateDeps: %v", err)
				}
				if s.step.cmd.Pure != tc.wantPure {
					t.Errorf("Pure=%t; want %t", s.step.cmd.Pure, tc.wantPure)
				}
				if diff := cmp.Diff([]int{1}, checkDepsExistInputs(tr)); diff != "" {
					t.Errorf("check-deps-exist deps-inputs diff (-want +got):\n%s", diff)
				}
			})
		}
	})

	t.Run("outside_missing_abs_dep_impure", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "nonexistent", "sys.h")
		s := newDepsTestSetup(t, fmt.Sprintf("foo.o: ../../src/a.h %s\n", missing))
		s.writeFile(t, "src/a.h")
		if err := s.b.updateDeps(t.Context(), s.step); err != nil {
			t.Fatalf("updateDeps: %v", err)
		}
		if s.step.cmd.Pure {
			t.Errorf("Pure=true; want false")
		}
	})

	t.Run("symlink_followed_by_ready_file", func(t *testing.T) {
		s := newDepsTestSetup(t, "foo.o: ../../src/a.h ../../src/link.h ../../src/b.h gen/gen.h\n")
		ctx := t.Context()
		s.writeFile(t, "src/a.h")
		s.writeFile(t, "src/b.h")
		s.writeFile(t, "out/siso/gen/gen.h")
		if err := s.hfs.Symlink(ctx, s.dir, "a.h", "src/link.h", time.Now(), nil, nil); err != nil {
			t.Fatal(err)
		}
		tr := trace.New(ctx, "01234567-89ab-cdef-0123-456789abcdef")
		ctx = trace.NewContext(ctx, tr)
		if err := s.b.updateDeps(ctx, s.step); err != nil {
			t.Fatalf("updateDeps: %v", err)
		}
		if !s.step.cmd.Pure {
			t.Errorf("Pure=false; want true")
		}
		if diff := cmp.Diff([]int{1}, checkDepsExistInputs(tr)); diff != "" {
			t.Errorf("check-deps-exist deps-inputs diff (-want +got):\n%s", diff)
		}
	})

	t.Run("error_clears_verified_state", func(t *testing.T) {
		s := newDepsTestSetup(t, "")
		ctx := t.Context()
		s.writeFile(t, "src/a.h")
		if err := checkDeps(ctx, s.b, s.step, []string{"../../src/a.h"}); err != nil {
			t.Fatalf("checkDeps(ok): %v", err)
		}
		if !s.step.depsAllVerified {
			t.Fatal("depsAllVerified=false; want true")
		}
		if err := checkDeps(ctx, s.b, s.step, []string{"../../src/missing.h"}); err == nil {
			t.Fatal("checkDeps(missing) = nil; want error")
		}
		if s.step.depsChecked != nil || s.step.depsVerified != nil || s.step.depsAllVerified {
			t.Errorf("depsChecked=%q depsVerified=%q depsAllVerified=%t; want cleared", s.step.depsChecked, s.step.depsVerified, s.step.depsAllVerified)
		}
	})

	t.Run("depfile_without_deps", func(t *testing.T) {
		ctx := t.Context()
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		hfs, err := hashfs.New(ctx, hashfs.Option{
			OutputLocal: func(context.Context, string, bool) bool { return false },
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { hfs.Close(context.WithoutCancel(ctx)) })
		now := time.Now()
		for _, f := range []struct {
			rel     string
			data    string
			cmdhash []byte
		}{
			{"out/siso/foo.o", "obj", []byte("cmdhash")},
			{"out/siso/foo.o.d", "foo.o: ../../src/a.h gen/gen.h\n", nil},
			{"src/a.h", "src/a.h", nil},
			{"out/siso/gen/gen.h", "out/siso/gen/gen.h", nil},
		} {
			if err := hfs.WriteFile(ctx, dir, path.New(f.rel), []byte(f.data), false, now, f.cmdhash, nil); err != nil {
				t.Fatal(err)
			}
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
				Depfile:       "out/siso/foo.o.d",
			},
		}
		if err := b.updateDeps(ctx, step); err != nil {
			t.Fatalf("updateDeps: %v", err)
		}
		if !step.cmd.Pure {
			t.Errorf("Pure=false; want true")
		}
		if step.depsChecked != nil || step.depsVerified != nil || step.depsAllVerified {
			t.Errorf("depsChecked=%q depsVerified=%q depsAllVerified=%t; want cleared", step.depsChecked, step.depsVerified, step.depsAllVerified)
		}
		// checkDepfile must not synchronously flush the depfile to disk.
		depDiskPath := filepath.Join(dir, "out/siso/foo.o.d")
		if _, err := os.Stat(depDiskPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("after updateDeps: os.Stat(%s) = %v; want ErrNotExist", depDiskPath, err)
		}
		// outputs() must flush the non-depslog depfile even when OutputLocal returns false (b/355099718).
		if err := b.outputs(ctx, step); err != nil {
			t.Fatalf("outputs: %v", err)
		}
		if _, err := os.Stat(depDiskPath); err != nil {
			t.Errorf("after outputs: os.Stat(%s) = %v; want nil", depDiskPath, err)
		}
		outDiskPath := filepath.Join(dir, "out/siso/foo.o")
		if _, err := os.Stat(outDiskPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("after outputs (OutputLocal=false): os.Stat(%s) = %v; want ErrNotExist", outDiskPath, err)
		}
	})
}

func TestIsCleanNoDotRel(t *testing.T) {
	type testCase struct {
		in   string
		want bool
	}
	tests := []testCase{
		{in: ""},
		{in: "/"},
		{in: "/a"},
		{in: "a/"},
		{in: "."},
		{in: ".."},
		{in: "a//b"},
		{in: "a/./b"},
		{in: "a/../b"},
		{in: "a/."},
		{in: "a/.."},
		{in: "../a"},
		{in: "...", want: true},
		{in: ".hidden", want: true},
		{in: "..hidden", want: true},
		{in: "a.h", want: true},
		{in: "a/b/c.h", want: true},
	}
	if runtime.GOOS == "windows" {
		tests = append(tests,
			testCase{in: `a\b`},
			testCase{in: "C:a"},
			testCase{in: "C:/a"},
		)
	}
	for _, tc := range tests {
		if got := isCleanNoDotRel(tc.in); got != tc.want {
			t.Errorf("isCleanNoDotRel(%q) = %t; want %t", tc.in, got, tc.want)
		}
	}
}

func TestDepCursorCache_rejectsUnclean(t *testing.T) {
	s := newDepsTestSetupWithBase(t, ".", "")
	s.writeFile(t, "a.h")
	s.writeFile(t, "a/b.h")
	dc, ok := newDepCursorCache(t.Context(), s.b)
	if !ok {
		t.Fatal("newDepCursorCache = false; want true")
	}
	defer dc.release()
	// Warm the cache with clean entries first.
	for _, dep := range []string{"a.h", "a/b.h"} {
		if _, _, ok := dc.hasReadyFile(dep, false, "foo.o", nil); !ok {
			t.Errorf("hasReadyFile(%q) = false; want true", dep)
		}
	}
	unclean := []string{
		"", ".", "..", "/", "/a.h", "//a.h", "./a.h", "../a.h",
		"a/", "a/.", "a/..", "a//b.h", "a/./b.h", "a/../a/b.h",
	}
	if runtime.GOOS == "windows" {
		unclean = append(unclean, `a\b.h`, "C:a.h", "C:/a.h")
	}
	for _, dep := range unclean {
		if _, _, ok := dc.hasReadyFile(dep, false, "foo.o", nil); ok {
			t.Errorf("hasReadyFile(%q) = true; want false", dep)
		}
	}
}

func makeBenchDepfile(baseDir string, files []string) string {
	up := ""
	if baseDir != "" && baseDir != "." {
		up = strings.Repeat("../", strings.Count(baseDir, "/")+1)
	}
	var sb strings.Builder
	sb.WriteString("foo.o:")
	for i, f := range files {
		if i == 0 {
			fmt.Fprintf(&sb, " %s%s", up, f)
			continue
		}
		fmt.Fprintf(&sb, " \\\n  %s%s", up, f)
	}
	sb.WriteString("\n")
	return sb.String()
}

func makeRoundRobinHeaders(numHeaders, numDirs int) []string {
	files := make([]string, 0, numHeaders+1)
	files = append(files, "src/foo.cc")
	for i := range numHeaders {
		d := i % numDirs
		files = append(files, fmt.Sprintf("third_party/lib%d/include/lib%d/header%d.h", d, d, i))
	}
	return files
}

// BenchmarkUpdateDeps measures updateDeps across Android and Chromium depfile
// layouts, concurrent shared-header lookups, and local-run variants.
func BenchmarkUpdateDeps(b *testing.B) {
	b.Run("android_realistic_373hdr_28dirs", func(b *testing.B) {
		files := make([]string, 0, 374)
		files = append(files, "src/foo.cc")
		for i := range 373 {
			d := (i / 2) % 28
			files = append(files, fmt.Sprintf("bionic/libc/include/sub%d/header%d.h", d, i))
		}
		s := newDepsTestSetupWithBase(b, ".", makeBenchDepfile(".", files))
		for _, f := range files {
			s.writeFile(b, f)
		}
		ctx := b.Context()
		for b.Loop() {
			if err := s.b.updateDeps(ctx, s.step); err != nil {
				b.Fatal(err)
			}
		}
	})

	for _, bc := range []struct {
		name    string
		baseDir string
		numDirs int
	}{
		{name: "android_dot_20dirs", baseDir: ".", numDirs: 20},
		{name: "chrome_out_20dirs", baseDir: "out/siso", numDirs: 20},
	} {
		b.Run(bc.name, func(b *testing.B) {
			files := makeRoundRobinHeaders(500, bc.numDirs)
			s := newDepsTestSetupWithBase(b, bc.baseDir, makeBenchDepfile(bc.baseDir, files))
			for _, f := range files {
				s.writeFile(b, f)
			}
			ctx := b.Context()
			for b.Loop() {
				if err := s.b.updateDeps(ctx, s.step); err != nil {
					b.Fatal(err)
				}
			}
		})
	}

	b.Run("parallel8_android_dot_100dirs", func(b *testing.B) {
		files := makeRoundRobinHeaders(500, 100)
		s := newDepsTestSetupWithBase(b, ".", makeBenchDepfile(".", files))
		for _, f := range files {
			s.writeFile(b, f)
		}
		ctx := b.Context()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			st := &Step{
				def:         fakeStepDef{},
				outputPaths: []string{"foo.o"},
				cmd: &execute.Cmd{
					WorkspaceRoot: s.dir,
					Outputs:       []path.Path{"foo.o"},
					Deps:          "gcc",
					Depfile:       "foo.o.d",
				},
			}
			for pb.Next() {
				if err := s.b.updateDeps(ctx, st); err != nil {
					b.Error(err)
				}
			}
		})
	})

	b.Run("local_missing_deps", func(b *testing.B) {
		files := makeRoundRobinHeaders(490, 20)
		var sb strings.Builder
		sb.WriteString(strings.TrimSuffix(makeBenchDepfile("out/siso", files), "\n"))
		var genFiles []string
		for i := range 10 {
			rel := fmt.Sprintf("gen/header%d.h", i)
			genFiles = append(genFiles, "out/siso/"+rel)
			fmt.Fprintf(&sb, " \\\n  %s", rel)
		}
		sb.WriteString("\n")
		s := newDepsTestSetupWithBase(b, "out/siso", sb.String())
		for _, f := range files {
			s.writeFile(b, f)
		}
		now := time.Now()
		ctx := b.Context()
		for _, f := range genFiles {
			if err := s.hfs.WriteFile(ctx, s.dir, path.New(f), []byte(f), false, now, []byte("genhash"), nil); err != nil {
				b.Fatal(err)
			}
		}
		s.b.missingDeps = MissingDepsWarn
		for b.Loop() {
			if err := s.b.updateDeps(ctx, s.step); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("local_cold_disk", func(b *testing.B) {
		files := makeRoundRobinHeaders(500, 20)
		s := newDepsTestSetupWithBase(b, "out/siso", makeBenchDepfile("out/siso", files))
		filePaths := make([]path.Path, len(files))
		for i, f := range files {
			writeDiskFile(b, filepath.Join(s.dir, filepath.FromSlash(f)), 0644)
			filePaths[i] = path.New(f)
		}
		ctx := b.Context()
		for b.Loop() {
			b.StopTimer()
			s.hfs.Forget(ctx, s.dir, filePaths)
			b.StartTimer()
			if err := s.b.updateDeps(ctx, s.step); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("local_enforce_promotes", func(b *testing.B) {
		files := makeRoundRobinHeaders(500, 20)
		s := newDepsTestSetupWithBase(b, "out/siso", makeBenchDepfile("out/siso", files))
		filePaths := make([]path.Path, len(files))
		for i, f := range files {
			s.writeFile(b, f)
			filePaths[i] = path.New(f)
		}
		s.step.def = fakeStepDef{
			expandedInputs: func(context.Context) []path.Path {
				return filePaths
			},
		}
		s.step.enforceDepfileOnlyPromotes = true
		ctx := b.Context()
		for b.Loop() {
			if err := s.b.updateDeps(ctx, s.step); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("symlink_dir_500", func(b *testing.B) {
		if runtime.GOOS == "windows" {
			b.Skip("symlinks require elevated privilege on Windows")
		}
		var sb strings.Builder
		sb.WriteString("foo.o:")
		for i := range 500 {
			fmt.Fprintf(&sb, " \\\n  out/d%02d/h%03d.h", i%20, i)
		}
		sb.WriteString("\n")
		s := newDepsTestSetupWithBase(b, ".", sb.String())
		for i := range 500 {
			writeDiskFile(b, filepath.Join(s.dir, fmt.Sprintf("real_out/d%02d/h%03d.h", i%20, i)), 0644)
		}
		if err := os.Symlink("real_out", filepath.Join(s.dir, "out")); err != nil {
			b.Fatal(err)
		}
		ctx := b.Context()
		// Warm HashFS + Path cache once before measuring.
		if err := s.b.updateDeps(ctx, s.step); err != nil {
			b.Fatal(err)
		}
		b.ResetTimer()
		for b.Loop() {
			if err := s.b.updateDeps(ctx, s.step); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("symlink_first_out_500", func(b *testing.B) {
		if runtime.GOOS == "windows" {
			b.Skip("symlinks require elevated privilege on Windows")
		}
		var sb strings.Builder
		sb.WriteString("foo.o: \\\n  first.h")
		for i := range 500 {
			fmt.Fprintf(&sb, " \\\n  gen/d%02d/h%03d.h", i%20, i)
		}
		sb.WriteString("\n")
		s := newDepsTestSetupWithBase(b, "out/siso", sb.String())
		writeDiskFile(b, filepath.Join(s.dir, "out/siso/real_first.h"), 0644)
		if err := os.Symlink("real_first.h", filepath.Join(s.dir, "out/siso/first.h")); err != nil {
			b.Fatal(err)
		}
		for i := range 500 {
			s.writeFile(b, fmt.Sprintf("out/siso/gen/d%02d/h%03d.h", i%20, i))
		}
		ctx := b.Context()
		if err := s.b.updateDeps(ctx, s.step); err != nil {
			b.Fatal(err)
		}
		b.ResetTimer()
		for b.Loop() {
			if err := s.b.updateDeps(ctx, s.step); err != nil {
				b.Fatal(err)
			}
		}
	})
}
