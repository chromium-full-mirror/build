// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/scandeps"
	"go.chromium.org/build/siso/toolsupport/msvcutil"
)

func TestDepsExpandInputs(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)

	setupFile := func(fname string) {
		t.Helper()
		fullpath := filepath.Join(dir, fname)
		err := os.MkdirAll(filepath.Dir(fullpath), 0755)
		if err != nil {
			t.Fatal(err)
		}
		err = os.WriteFile(fullpath, nil, 0644)
		if err != nil {
			t.Fatal(err)
		}
	}
	setupFile("components/file1")
	setupFile("components/file2")

	b := &Builder{
		hashFS: hfs,
		path:   NewPath(dir, "out/siso"),
	}
	step := &Step{
		def: &fakeStepDef{
			expandedInputs: func(context.Context) []path.Path {
				return []path.Path{
					"components/file1",
					"components/file2",
				}
			},
		},
		cmd: &execute.Cmd{
			Inputs: []path.Path{
				"components:label",
				"non-existing-file",
			},
		},
	}
	depsExpandInputs(ctx, b, step)

	// expanded and no label and no existing file
	want := []path.Path{
		"components/file1",
		"components/file2",
	}
	if diff := cmp.Diff(step.cmd.Inputs, want); diff != "" {
		t.Errorf("depsExpandInputs: diff -want +got:\n%s", diff)
	}
}

func TestCheckDeps_EnforceDepfileOnlyPromotes(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)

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
	setupFile("declared.h")
	setupFile("undeclared.h")
	setupFile("dir/a.h")
	setupFile("dir/sub/b.h")
	setupFile("dir2/c.h")

	b := &Builder{
		hashFS: hfs,
		path:   NewPath(dir, "out/siso"),
	}

	tests := []struct {
		name           string
		sandbox        map[string]string
		expandedInputs []path.Path
		deps           []string
		wantErr        error
	}{
		{
			name:    "no_sandbox_allows_undeclared",
			sandbox: nil,
			deps:    []string{"../../declared.h", "../../undeclared.h"},
		},
		{
			name:    "landlock_allows_declared",
			sandbox: map[string]string{"backend": "landlock"},
			deps:    []string{"../../declared.h"},
		},
		{
			name:    "landlock_rejects_undeclared",
			sandbox: map[string]string{"backend": "landlock"},
			deps:    []string{"../../declared.h", "../../undeclared.h"},
			wantErr: DepsError{UnsandboxedInputs: []string{"../../undeclared.h"}},
		},
		{
			name:           "landlock_allows_file_under_dir_input",
			sandbox:        map[string]string{"backend": "landlock"},
			expandedInputs: []path.Path{"dir/"},
			deps:           []string{"../../dir", "../../dir/a.h", "../../dir/sub/b.h"},
		},
		{
			name:           "landlock_rejects_file_under_dir_without_trailing_slash",
			sandbox:        map[string]string{"backend": "landlock"},
			expandedInputs: []path.Path{"dir"},
			deps:           []string{"../../dir/a.h"},
			wantErr:        DepsError{UnsandboxedInputs: []string{"../../dir/a.h"}},
		},
		{
			name:           "landlock_rejects_sibling_dir_with_same_prefix",
			sandbox:        map[string]string{"backend": "landlock"},
			expandedInputs: []path.Path{"dir/"},
			deps:           []string{"../../dir/a.h", "../../dir2/c.h"},
			wantErr:        DepsError{UnsandboxedInputs: []string{"../../dir2/c.h"}},
		},
		{
			name: "landlock_disabled_allows_undeclared",
			sandbox: map[string]string{
				"backend":                       "landlock",
				"enforce_depfile_only_promotes": "false",
			},
			deps: []string{"../../declared.h", "../../undeclared.h"},
		},
		{
			name:    "nsjail_rejects_undeclared",
			sandbox: map[string]string{"backend": "nsjail"},
			deps:    []string{"../../undeclared.h"},
			wantErr: DepsError{UnsandboxedInputs: []string{"../../undeclared.h"}},
		},
		{
			name: "nsjail_disabled_allows_undeclared",
			sandbox: map[string]string{
				"backend":                       "nsjail",
				"enforce_depfile_only_promotes": "false",
			},
			deps: []string{"../../undeclared.h"},
		},
		{
			name:    "file_access_trace_default_allows_undeclared",
			sandbox: map[string]string{"backend": "file-access-trace"},
			deps:    []string{"../../undeclared.h"},
		},
		{
			name: "file_access_trace_enabled_rejects_undeclared",
			sandbox: map[string]string{
				"backend":                       "file-access-trace",
				"enforce_depfile_only_promotes": "true",
			},
			deps:    []string{"../../undeclared.h"},
			wantErr: DepsError{UnsandboxedInputs: []string{"../../undeclared.h"}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			expInputs := tc.expandedInputs
			if expInputs == nil {
				expInputs = []path.Path{"declared.h"}
			}
			step := &Step{
				def: &fakeStepDef{
					sandbox: tc.sandbox,
					expandedInputs: func(context.Context) []path.Path {
						return expInputs
					},
				},
				cmd: &execute.Cmd{
					Outputs: []path.Path{"out/siso/foo.o"},
				},
			}
			step.enforceDepfileOnlyPromotes = b.enforceDepfileOnlyPromotes(ctx, step.def)
			err := checkDeps(ctx, b, step, tc.deps)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("checkDeps() got err %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("checkDeps() got err %v, want %v", err, tc.wantErr)
			}
		})
	}

	t.Run("skip_expanded_inputs_when_not_enforced", func(t *testing.T) {
		step := &Step{
			def: &fakeStepDef{
				sandbox: map[string]string{"backend": "landlock"},
				expandedInputs: func(context.Context) []path.Path {
					t.Fatal("ExpandedInputs should not be called when enforceDepfileOnlyPromotes is false")
					return nil
				},
			},
			cmd: &execute.Cmd{
				Outputs: []path.Path{"out/siso/foo.o"},
			},
			enforceDepfileOnlyPromotes: false,
		}
		if err := checkDeps(ctx, b, step, []string{"../../undeclared.h"}); err != nil {
			t.Fatalf("checkDeps() got err %v, want nil", err)
		}
	})
}

func TestWithEnforceDepfileOnlyPromotesSalt(t *testing.T) {
	base := []byte("base")
	if got := withEnforceDepfileOnlyPromotesSalt(base, false); string(got) != "base" {
		t.Errorf("withEnforceDepfileOnlyPromotesSalt(base, false) = %q, want %q", got, "base")
	}
	got := withEnforceDepfileOnlyPromotesSalt(base, true)
	if string(got) == "base" {
		t.Errorf("withEnforceDepfileOnlyPromotesSalt(base, true) = %q, want distinct salt", got)
	}
	if string(base) != "base" {
		t.Errorf("base salt mutated: got %q, want %q", base, "base")
	}
}

func TestAppendStderr(t *testing.T) {
	tests := []struct {
		name string
		init string
		msg  string
		want string
	}{
		{
			name: "empty",
			init: "",
			msg:  "note: omitted",
			want: "note: omitted\n",
		},
		{
			name: "trailing_newline",
			init: "fatal error: foo.h not found\n",
			msg:  "note: omitted",
			want: "fatal error: foo.h not found\nnote: omitted\n",
		},
		{
			name: "no_trailing_newline",
			init: "fatal error: foo.h not found",
			msg:  "note: omitted",
			want: "fatal error: foo.h not found\nnote: omitted\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			step := &Step{cmd: &execute.Cmd{}}
			if tc.init != "" {
				step.cmd.StderrWriter().WriteString(tc.init)
			}
			appendStderr(step, tc.msg)
			if got := string(step.cmd.Stderr()); got != tc.want {
				t.Errorf("Stderr() = %q; want %q", got, tc.want)
			}
		})
	}
}

func TestFormatUnreachableGeneratedNote(t *testing.T) {
	ctx := t.Context()
	bpath := NewPath("/ws", "out/Default")
	got := formatUnreachableGeneratedNote(ctx, bpath, []path.Path{
		"out/Default/gen/a.h",
		"out/Default/gen/b.h",
	})
	want := "note: scandeps omitted generated files not reachable from this step's Ninja dependencies: [gen/a.h, gen/b.h]"
	if got != want {
		t.Errorf("got %q; want %q", got, want)
	}

	// Ensure msvcutil.ParseShowIncludes does not mistake a trailing .cc
	// filename in the note for cl.exe's echoed source filename.
	gotCC := formatUnreachableGeneratedNote(ctx, bpath, []path.Path{
		"out/Default/gen/a.cc",
	})
	if _, filtered := msvcutil.ParseShowIncludes([]byte(gotCC + "\n")); string(filtered) != gotCC+"\n" {
		t.Errorf("ParseShowIncludes stripped note: got %q; want %q", filtered, gotCC+"\n")
	}

	gotTrunc := formatUnreachableGeneratedNote(ctx, bpath, []path.Path{
		"out/Default/gen/1.h",
		"out/Default/gen/2.h",
		"out/Default/gen/3.h",
		"out/Default/gen/4.h",
		"out/Default/gen/5.h",
		"out/Default/gen/6.h",
		"out/Default/gen/7.h",
	})
	wantTrunc := "note: scandeps omitted generated files not reachable from this step's Ninja dependencies: [gen/1.h, gen/2.h, gen/3.h, gen/4.h, gen/5.h] (+2 more)"
	if gotTrunc != wantTrunc {
		t.Errorf("got %q; want %q", gotTrunc, wantTrunc)
	}
}

func TestScanReachable(t *testing.T) {
	SetExperimentForTest("scandeps-drop-unreachable-generated")
	t.Cleanup(func() { SetExperimentForTest("") })

	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	for rel, content := range map[string]string{
		"base/foo.cc": `#include "gen/kept.h"
#include "gen/other/unreach.h"
#include "gen/nonexistent.h"
`,
		"out/Default/gen/kept.h": "",
		"out/Default/gen/other/unreach.h": `#include "gen/only.h"
`,
		"out/Default/gen/only.h": "",
	} {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)

	sd := scandeps.New(ctx, hfs, scandeps.Options{})

	isUnreachable := func(p path.Path) bool {
		return p == "out/Default/gen/other/unreach.h" || p == "out/Default/gen/nonexistent.h"
	}

	t.Run("drops_unreachable_and_ignores_nonexistent", func(t *testing.T) {
		b := &Builder{
			hashFS:   hfs,
			path:     NewPath(dir, "out/Default"),
			scanDeps: sd,
		}
		step := &Step{
			def: fakeStepDef{unreachableGenerated: isUnreachable},
		}
		req := scandeps.Request{
			Sources: []path.Path{"base/foo.cc"},
			Dirs:    []path.Path{"out/Default", ""},
		}
		got, err := scanReachable(ctx, b, step, dir, req)
		if err != nil {
			t.Fatalf("scanReachable() err = %v", err)
		}
		wantGot := []path.Path{
			"base",
			"base/foo.cc",
			"out/Default",
			"out/Default/gen",
			"out/Default/gen/kept.h",
		}
		if diff := cmp.Diff(wantGot, got); diff != "" {
			t.Errorf("scanned diff -want +got:\n%s", diff)
		}
		// gen/nonexistent.h must not be recorded since it does not exist on disk.
		wantDropped := []path.Path{
			"out/Default/gen/other/unreach.h",
		}
		if diff := cmp.Diff(wantDropped, step.droppedUnreachableGenerated); diff != "" {
			t.Errorf("droppedUnreachableGenerated diff -want +got:\n%s", diff)
		}
	})

	t.Run("skips_when_base_dir_is_dot", func(t *testing.T) {
		b := &Builder{
			hashFS:   hfs,
			path:     NewPath(dir, "."),
			scanDeps: sd,
		}
		step := &Step{
			def: fakeStepDef{
				unreachableGenerated: func(path.Path) bool {
					t.Fatal("UnreachableGeneratedFunc must not be called when BaseDir is '.'")
					return false
				},
			},
		}
		req := scandeps.Request{
			Sources: []path.Path{"base/foo.cc"},
			Dirs:    []path.Path{"out/Default", ""},
		}
		got, err := scanReachable(ctx, b, step, dir, req)
		if err != nil {
			t.Fatalf("scanReachable() err = %v", err)
		}
		if len(step.droppedUnreachableGenerated) != 0 {
			t.Errorf("droppedUnreachableGenerated = %q; want empty", step.droppedUnreachableGenerated)
		}
		if !slices.Contains(got, "out/Default/gen/other/unreach.h") {
			t.Errorf("scanned = %q; want out/Default/gen/other/unreach.h kept", got)
		}
	})

	t.Run("skips_when_workspace_root_differs", func(t *testing.T) {
		b := &Builder{
			hashFS:   hfs,
			path:     NewPath(filepath.Join(dir, "other"), "out/Default"),
			scanDeps: sd,
		}
		step := &Step{
			def: fakeStepDef{
				unreachableGenerated: func(path.Path) bool {
					t.Fatal("UnreachableGeneratedFunc must not be called when workspaceRoot differs")
					return false
				},
			},
		}
		req := scandeps.Request{
			Sources: []path.Path{"base/foo.cc"},
			Dirs:    []path.Path{"out/Default", ""},
		}
		got, err := scanReachable(ctx, b, step, dir, req)
		if err != nil {
			t.Fatalf("scanReachable() err = %v", err)
		}
		if !slices.Contains(got, "out/Default/gen/other/unreach.h") {
			t.Errorf("scanned = %q; want out/Default/gen/other/unreach.h kept", got)
		}
	})
}

func TestCheckDeps_DirOutputRejected(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()

	genDir := filepath.Join(dir, "out/Default/gen")
	if err := os.MkdirAll(genDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(genDir, "a.txt"), []byte("a"), 0644); err != nil {
		t.Fatal(err)
	}

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)

	b := &Builder{
		hashFS: hfs,
		path:   NewPath(dir, "out/Default"),
		graph: fakeGraph{
			dirOutputs: map[path.Path]bool{
				"out/Default/gen": true,
			},
		},
	}

	for _, tc := range []struct {
		name    string
		dep     string
		promote bool
	}{
		{name: "bare", dep: "gen"},
		{name: "dot_prefix", dep: "./gen"},
		{name: "trailing_slash", dep: "gen/"},
		{name: "parent_traversal", dep: "sub/../gen"},
		{name: "abs_path", dep: genDir},
		{name: "sandbox_promote", dep: "gen", promote: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step := &Step{
				def:                        fakeStepDef{},
				enforceDepfileOnlyPromotes: tc.promote,
				cmd: &execute.Cmd{
					Outputs: []path.Path{"out/Default/out.txt"},
				},
			}
			err := checkDeps(ctx, b, step, []string{tc.dep})
			if err == nil {
				t.Fatalf("checkDeps([%q]) = nil; want DepsError", tc.dep)
			}
			de, ok := errors.AsType[DepsError](err)
			if !ok {
				t.Fatalf("checkDeps([%q]) err = %v (%T); want DepsError", tc.dep, err, err)
			}
			if len(de.UnsandboxedInputs) != 0 {
				t.Errorf("UnsandboxedInputs = %v; want empty (dir output error should precede sandbox check)", de.UnsandboxedInputs)
			}
			if !strings.Contains(err.Error(), "is directory output") {
				t.Errorf("checkDeps([%q]) err = %v; want it to contain %q", tc.dep, err, "is directory output")
			}
		})
	}

	t.Run("member_file_allowed", func(t *testing.T) {
		step := &Step{
			def: fakeStepDef{},
			cmd: &execute.Cmd{
				Outputs: []path.Path{"out/Default/out.txt"},
			},
		}
		if err := checkDeps(ctx, b, step, []string{"gen/a.txt"}); err != nil {
			t.Errorf("checkDeps([gen/a.txt]) = %v; want nil", err)
		}
	})
}
