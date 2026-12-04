// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"

	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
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

	b := &Builder{
		hashFS: hfs,
		path:   NewPath(dir, "out/siso"),
	}

	tests := []struct {
		name    string
		sandbox map[string]string
		deps    []string
		wantErr error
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
			step := &Step{
				def: &fakeStepDef{
					sandbox: tc.sandbox,
					expandedInputs: func(context.Context) []path.Path {
						return []path.Path{"declared.h"}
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
