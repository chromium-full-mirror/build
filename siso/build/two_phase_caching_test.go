// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
	"go.chromium.org/build/siso/reapi/reapitest"
)

func (rt reapiTwoPhaseCaching) matchAction(ctx context.Context, step *Step, action *rpb.Action, localDigest digest.Digest) ([]path.Path, *matchedOutputs, error) {
	inputs, _, outputs, err := rt.matchActionInputs(ctx, step, action, localDigest, true)
	return inputs, outputs, err
}

func (rt reapiTwoPhaseCaching) matchInputRoot(ctx context.Context, inputRootDigest digest.Digest) ([]path.Path, error) {
	inputs, _, err := rt.matchInputRootWalk(ctx, inputRootDigest, true)
	return inputs, err
}

func (rt reapiTwoPhaseCaching) matchInputRootCount(ctx context.Context, inputRootDigest digest.Digest) (int, error) {
	_, nInputs, err := rt.matchInputRootWalk(ctx, inputRootDigest, false)
	return nInputs, err
}

func TestMatchInputRoot(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("two phase caching test is only on linux")
	}
	for _, tc := range []struct {
		name       string
		setup      func(*testing.T, string) []merkletree.Entry
		wantErr    bool
		wantInputs []path.Path
	}{
		{
			// Symlink pointing to a directory when directory is expected (b/527756492 fix).
			name: "symlink_to_dir",
			setup: func(t *testing.T, dir string) []merkletree.Entry {
				t.Helper()
				// Local filesystem setup:
				// prebuilts/clang-tools/linux-x86/lib/clang/22/include/stddef.h
				// prebuilts/clang-tools/linux-x86/clang-headers -> lib/clang/22/include
				incDir := filepath.Join(dir, "prebuilts/clang-tools/linux-x86/lib/clang/22/include")
				err := os.MkdirAll(incDir, 0755)
				if err != nil {
					t.Fatal(err)
				}
				headerContent := []byte("// stddef.h content")
				err = os.WriteFile(filepath.Join(incDir, "stddef.h"), headerContent, 0644)
				if err != nil {
					t.Fatal(err)
				}

				symlinkPath := filepath.Join(dir, "prebuilts/clang-tools/linux-x86/clang-headers")
				err = os.Symlink("lib/clang/22/include", symlinkPath)
				if err != nil {
					t.Fatal(err)
				}
				return []merkletree.Entry{
					{
						Name: path.Path("prebuilts/clang-tools/linux-x86/clang-headers/stddef.h"),
						Data: blob.FromBytes(digest.SHA256, "stddef.h", headerContent),
					},
				}
			},
			wantInputs: []path.Path{
				"prebuilts/clang-tools/linux-x86/clang-headers/stddef.h",
			},
		},
		{
			// Symlink pointing to a file when directory is expected.
			name: "symlink_to_file_when_dir_wanted",
			setup: func(t *testing.T, dir string) []merkletree.Entry {
				t.Helper()
				// Local filesystem setup:
				// prebuilts/clang-tools/linux-x86/somefile.txt
				// prebuilts/clang-tools/linux-x86/clang-headers -> somefile.txt
				baseDir := filepath.Join(dir, "prebuilts/clang-tools/linux-x86")
				err := os.MkdirAll(baseDir, 0755)
				if err != nil {
					t.Fatal(err)
				}
				err = os.WriteFile(filepath.Join(baseDir, "somefile.txt"), []byte("not a dir"), 0644)
				if err != nil {
					t.Fatal(err)
				}
				err = os.Symlink("somefile.txt", filepath.Join(baseDir, "clang-headers"))
				if err != nil {
					t.Fatal(err)
				}
				return []merkletree.Entry{
					{
						Name: path.Path("prebuilts/clang-tools/linux-x86/clang-headers/stddef.h"),
						Data: blob.FromBytes(digest.SHA256, "stddef.h", []byte("content")),
					},
				}
			},
			wantErr: true,
		},
		{
			// Regular directory matching directory.
			name: "regular_dir",
			setup: func(t *testing.T, dir string) []merkletree.Entry {
				t.Helper()
				// Local filesystem setup:
				headersDir := filepath.Join(dir, "prebuilts/clang-tools/linux-x86/clang-headers")
				err := os.MkdirAll(headersDir, 0755)
				if err != nil {
					t.Fatal(err)
				}
				headerContent := []byte("// stddef.h content")
				err = os.WriteFile(filepath.Join(headersDir, "stddef.h"), headerContent, 0644)
				if err != nil {
					t.Fatal(err)
				}
				return []merkletree.Entry{
					{
						Name: path.Path("prebuilts/clang-tools/linux-x86/clang-headers/stddef.h"),
						Data: blob.FromBytes(digest.SHA256, "stddef.h", headerContent),
					},
				}
			},
			wantInputs: []path.Path{
				"prebuilts/clang-tools/linux-x86/clang-headers/stddef.h",
			},
		},
		// File digest mismatch.
		{
			name: "file_digest_mismatch",
			setup: func(t *testing.T, dir string) []merkletree.Entry {
				t.Helper()
				filePath := filepath.Join(dir, "foo.txt")
				err := os.WriteFile(filePath, []byte("local content"), 0644)
				if err != nil {
					t.Fatal(err)
				}
				return []merkletree.Entry{
					{
						Name: path.Path("foo.txt"),
						Data: blob.FromBytes(digest.SHA256, "foo.txt", []byte("remote content")),
					},
				}
			},
			wantErr: true,
		},
		{
			// Symlink target mismatch.
			name: "symlink_target_mismatch",
			setup: func(t *testing.T, dir string) []merkletree.Entry {
				t.Helper()
				symPath := filepath.Join(dir, "link.txt")
				err := os.Symlink("targetA", symPath)
				if err != nil {
					t.Fatal(err)
				}
				return []merkletree.Entry{
					{
						Name:   path.Path("link.txt"),
						Target: "targetB",
					},
				}
			},
			wantErr: true,
		},
		{
			name: "empty_dir",
			setup: func(t *testing.T, dir string) []merkletree.Entry {
				t.Helper()
				filePath := filepath.Join(dir, "bin/toybox")
				err := os.MkdirAll(filepath.Dir(filePath), 0755)
				if err != nil {
					t.Fatal(err)
				}
				err = os.WriteFile(filePath, []byte("toybox"), 0644)
				if err != nil {
					t.Fatal(err)
				}
				libDir := filepath.Join(dir, "lib64")
				err = os.MkdirAll(libDir, 0755)
				if err != nil {
					t.Fatal(err)
				}
				return []merkletree.Entry{
					{
						Name: path.Path("bin/toybox"),
						Data: blob.FromBytes(digest.SHA256, "bin/toybox", []byte("toybox")),
					},
					{
						Name: path.Path("lib64"),
					},
				}
			},
			wantInputs: []path.Path{
				"bin/toybox",
				"lib64",
			},
		},
		{
			// Empty directories at several depths, next to a non-empty
			// directory that only holds an empty directory. Empty
			// directories come last, sorted.
			name: "nested_empty_dirs",
			setup: func(t *testing.T, dir string) []merkletree.Entry {
				t.Helper()
				for _, d := range []string{"z", "a/empty", "a/b/empty", "a/c"} {
					if err := os.MkdirAll(filepath.Join(dir, d), 0755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(dir, "a/c/f"), []byte("f"), 0644); err != nil {
					t.Fatal(err)
				}
				return []merkletree.Entry{
					{Name: "z"},
					{Name: "a/empty"},
					{Name: "a/b/empty"},
					{
						Name: "a/c/f",
						Data: blob.FromBytes(digest.SHA256, "a/c/f", []byte("f")),
					},
				}
			},
			wantInputs: []path.Path{
				"a/c/f",
				"a/b/empty",
				"a/empty",
				"z",
			},
		},
	} {
		ctx := t.Context()
		dir := t.TempDir()
		dir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}

		entries := tc.setup(t, dir)

		// Remote CAS setup:
		// prebuilts/clang-tools/linux-x86/clang-headers/stddef.h (clang-headers recorded as DirectoryNode)
		ds := blob.NewStore()
		tree := merkletree.New(digest.SHA256, ds)
		for _, ent := range entries {
			tree.Set(ent)
		}
		inputRootDigest, err := tree.Build(ctx)
		if err != nil {
			t.Fatal(err)
		}

		fakere := &reapitest.Fake{}
		reclient := reapitest.New(ctx, t, fakere)
		_, err = reclient.UploadAll(ctx, ds)
		if err != nil {
			t.Fatal(err)
		}

		hashFS, err := hashfs.New(ctx, hashfs.Option{})
		if err != nil {
			t.Fatal(err)
		}
		defer hashFS.Close(context.WithoutCancel(ctx))
		err = hashFS.WaitReady(ctx)
		if err != nil {
			t.Fatal(err)
		}

		b := &Builder{
			path:        NewPath(dir, "out/siso"),
			hashFS:      hashFS,
			reapiclient: reclient,
		}
		rt := reapiTwoPhaseCaching{b: b}

		// The second walk reuses what the first one cached in HashFS
		// and walkdirCache, and must agree with it.
		for _, walk := range []string{"first", "second"} {
			inputs, err := rt.matchInputRoot(ctx, inputRootDigest)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Fatalf("%s: %s matchInputRoot: %v; want %v", tc.name, walk, err, tc.wantErr)
			}
			if diff := cmp.Diff(tc.wantInputs, inputs); diff != "" {
				t.Errorf("%s: %s matchInputRoot: inputs -want +got:\n%s", tc.name, walk, diff)
			}
		}
	}
}

// TestMatchActionLocalCommand checks that a candidate Action built from
// the same cmd (as siso builds and records it) matches with the local
// Command, without fetching the candidate's Command from CAS.
func TestMatchActionLocalCommand(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("two phase caching test is only on linux")
	}
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The input root has the working directory.
	if err := os.MkdirAll(filepath.Join(dir, "out/siso"), 0755); err != nil {
		t.Fatal(err)
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(context.WithoutCancel(ctx))
	if err := hashFS.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	cmd := &execute.Cmd{
		ID:            "test",
		Args:          []string{"touch", "foo.o"},
		Env:           []string{"B=2", "A=1"},
		WorkspaceRoot: dir,
		WorkDir:       "out/siso",
		Outputs:       []path.Path{"out/siso/foo.o"},
		Pure:          true,
		HashFS:        hashFS,
	}

	// The candidate: the Action that cmd.Digest builds, with everything
	// but its Command uploaded to CAS.
	ds := blob.NewStore()
	actionDigest, err := cmd.Digest(ctx, ds)
	if err != nil {
		t.Fatal(err)
	}
	actionData, ok := ds.Get(actionDigest)
	if !ok {
		t.Fatalf("action %s not in store", actionDigest)
	}
	buf, err := blob.DataToBytes(ctx, actionData)
	if err != nil {
		t.Fatal(err)
	}
	action := &rpb.Action{}
	if err := proto.Unmarshal(buf, action); err != nil {
		t.Fatal(err)
	}
	cmdDigest := digest.FromProto(action.GetCommandDigest())
	ds.Delete(cmdDigest)
	reclient := reapitest.New(ctx, t, &reapitest.Fake{})
	if _, err := reclient.UploadAll(ctx, ds); err != nil {
		t.Fatal(err)
	}
	rt := reapiTwoPhaseCaching{b: &Builder{
		path:        NewPath(dir, "out/siso"),
		hashFS:      hashFS,
		reapiclient: reclient,
	}}

	localDigest, err := cmd.CommandDigest(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if localDigest != cmdDigest {
		t.Fatalf("CommandDigest digest=%s; want the action's %s", localDigest, cmdDigest)
	}
	_, outputs, err := rt.matchAction(ctx, &Step{cmd: cmd}, action, localDigest)
	if err != nil {
		t.Fatalf("matchAction=%v; want nil", err)
	}
	if outputs != nil {
		t.Errorf("matchAction outputs=%v want nil", outputs)
	}

	// Without the local digest, the Command is fetched, and it is not in CAS.
	_, _, err = rt.matchAction(ctx, &Step{cmd: cmd}, action, digest.Digest{})
	if err == nil || !strings.Contains(err.Error(), "failed to fetch command") {
		t.Errorf("matchAction(other digest)=%v; want fetch error", err)
	}

	// Mismatched ActionSalt should fail before fetching anything.
	cmdWithSalt := cmd.Clone()
	cmdWithSalt.ActionSalt = enforceDepfileOnlyPromotesSalt
	_, _, err = rt.matchAction(ctx, &Step{cmd: cmdWithSalt}, action, localDigest)
	if err == nil || !strings.Contains(err.Error(), "salt mismatch") {
		t.Errorf("matchAction(salt mismatch)=%v; want salt mismatch error", err)
	}
}

// TestMatchInputRootAfterChange checks that a later walk sees a local change
// made through hashfs after an earlier walk matched, now that the earlier
// walk left everything loaded for hashfs.DirCursor.
func TestMatchInputRootAfterChange(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("two phase caching test is only on linux")
	}
	for _, tc := range []struct {
		name    string
		change  func(context.Context, *hashfs.HashFS, string) error
		wantErr bool
	}{
		{
			name: "content",
			change: func(ctx context.Context, hfs *hashfs.HashFS, dir string) error {
				return hfs.WriteFile(ctx, dir, "a/b/g", []byte("new"), false, time.Now(), nil, nil)
			},
			wantErr: true,
		},
		{
			name: "executable",
			change: func(ctx context.Context, hfs *hashfs.HashFS, dir string) error {
				return hfs.WriteFile(ctx, dir, "a/b/g", []byte("g"), true, time.Now(), nil, nil)
			},
			wantErr: true,
		},
		{
			name: "remove_file",
			change: func(ctx context.Context, hfs *hashfs.HashFS, dir string) error {
				return hfs.Remove(ctx, dir, "a/f")
			},
			wantErr: true,
		},
		{
			name: "remove_dir",
			change: func(ctx context.Context, hfs *hashfs.HashFS, dir string) error {
				return hfs.RemoveAll(ctx, dir, "a/b")
			},
			wantErr: true,
		},
		{
			name: "dir_to_symlink",
			change: func(ctx context.Context, hfs *hashfs.HashFS, dir string) error {
				if err := hfs.RemoveAll(ctx, dir, "a"); err != nil {
					return err
				}
				return hfs.Symlink(ctx, dir, "y", "a", time.Now(), nil, nil)
			},
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			for name, data := range map[string]string{"a/f": "f", "a/b/g": "g", "y/b/g": "y", "y/f": "f"} {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0644); err != nil {
					t.Fatal(err)
				}
			}
			ds := blob.NewStore()
			tree := merkletree.New(digest.SHA256, ds)
			for name, data := range map[string]string{"a/f": "f", "a/b/g": "g"} {
				tree.Set(merkletree.Entry{Name: path.Path(name), Data: blob.FromBytes(digest.SHA256, name, []byte(data))})
			}
			inputRootDigest, err := tree.Build(ctx)
			if err != nil {
				t.Fatal(err)
			}
			reclient := reapitest.New(ctx, t, &reapitest.Fake{})
			if _, err := reclient.UploadAll(ctx, ds); err != nil {
				t.Fatal(err)
			}
			hashFS, err := hashfs.New(ctx, hashfs.Option{})
			if err != nil {
				t.Fatal(err)
			}
			defer hashFS.Close(context.WithoutCancel(ctx))
			if err := hashFS.WaitReady(ctx); err != nil {
				t.Fatal(err)
			}
			rt := reapiTwoPhaseCaching{b: &Builder{
				path:        NewPath(dir, "out/siso"),
				hashFS:      hashFS,
				reapiclient: reclient,
			}}

			for _, walk := range []string{"first", "second"} {
				inputs, err := rt.matchInputRoot(ctx, inputRootDigest)
				if err != nil {
					t.Fatalf("%s matchInputRoot: %v; want nil", walk, err)
				}
				if diff := cmp.Diff([]path.Path{"a/f", "a/b/g"}, inputs); diff != "" {
					t.Errorf("%s matchInputRoot: inputs -want +got:\n%s", walk, diff)
				}
			}
			if err := tc.change(ctx, hashFS, dir); err != nil {
				t.Fatal(err)
			}
			inputs, err := rt.matchInputRoot(ctx, inputRootDigest)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("matchInputRoot after change = %q, %v; want err %t", inputs, err, tc.wantErr)
			}
		})
	}
}

func TestMatchAction_EnvVars(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("two phase caching test is only on linux")
	}
	for _, tc := range []struct {
		name      string
		cmdEnv    []string
		actionEnv []*rpb.Command_EnvironmentVariable
		wantErr   bool
	}{
		{
			name: "both_empty",
		},
		{
			name:   "matching_env",
			cmdEnv: []string{"B=2", "A=1"},
			actionEnv: []*rpb.Command_EnvironmentVariable{
				{Name: "A", Value: "1"},
				{Name: "B", Value: "2"},
			},
		},
		{
			name:   "mismatch_value",
			cmdEnv: []string{"A=1", "B=2"},
			actionEnv: []*rpb.Command_EnvironmentVariable{
				{Name: "A", Value: "1"},
				{Name: "B", Value: "different"},
			},
			wantErr: true,
		},
		{
			name:    "missing_in_action",
			cmdEnv:  []string{"A=1"},
			wantErr: true,
		},
		{
			name: "extra_in_action",
			actionEnv: []*rpb.Command_EnvironmentVariable{
				{Name: "A", Value: "1"},
			},
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			dir, err := filepath.EvalSymlinks(dir)
			if err != nil {
				t.Fatal(err)
			}

			ds := blob.NewStore()
			tree := merkletree.New(digest.SHA256, ds)
			inputRootDigest, err := tree.Build(ctx)
			if err != nil {
				t.Fatal(err)
			}

			cmdProto := &rpb.Command{
				Arguments:            []string{"clang", "-c", "foo.c"},
				WorkingDirectory:     "out/siso",
				EnvironmentVariables: tc.actionEnv,
				OutputPaths:          []string{"foo.o"},
			}
			cmdData, err := blob.FromProtoMessage(digest.SHA256, cmdProto)
			if err != nil {
				t.Fatal(err)
			}
			ds.Set(cmdData)

			actionProto := &rpb.Action{
				CommandDigest:   cmdData.Digest().Proto(),
				InputRootDigest: inputRootDigest.Proto(),
			}

			fakere := &reapitest.Fake{}
			reclient := reapitest.New(ctx, t, fakere)
			_, err = reclient.UploadAll(ctx, ds)
			if err != nil {
				t.Fatal(err)
			}

			hashFS, err := hashfs.New(ctx, hashfs.Option{})
			if err != nil {
				t.Fatal(err)
			}
			defer hashFS.Close(context.WithoutCancel(ctx))
			if err := hashFS.WaitReady(ctx); err != nil {
				t.Fatal(err)
			}

			b := &Builder{
				path:        NewPath(dir, "out/siso"),
				hashFS:      hashFS,
				reapiclient: reclient,
			}
			rt := reapiTwoPhaseCaching{b: b}
			step := &Step{
				cmd: &execute.Cmd{
					Args:    []string{"clang", "-c", "foo.c"},
					WorkDir: "out/siso",
					Env:     tc.cmdEnv,
				},
			}

			_, _, err = rt.matchAction(ctx, step, actionProto, digest.Digest{})
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Fatalf("matchAction() err = %v; wantErr %t", err, tc.wantErr)
			}
		})
	}
}

func TestMatchAction_RemoteCommand(t *testing.T) {
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(context.WithoutCancel(ctx))
	if err := hashFS.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	newCmd := func(outputs ...path.Path) *execute.Cmd {
		return &execute.Cmd{
			Args:          []string{"../../host/python3", "gen.py"},
			RemoteCommand: "../../linux-amd64/python3",
			WorkDir:       "out/siso",
			Outputs:       outputs,
			HashFS:        hashFS,
		}
	}

	for _, tc := range []struct {
		name    string
		stored  *execute.Cmd
		wantErr bool
	}{
		{
			// The tap found an undeclared output, so the stored Command
			// differs from the step's Command only in its outputs.
			name:   "discovered_output",
			stored: newCmd("out/siso/gen.h", "out/siso/extra.h"),
		},
		{
			name: "different_arguments",
			stored: func() *execute.Cmd {
				c := newCmd("out/siso/gen.h", "out/siso/extra.h")
				c.Args = []string{"../../host/python3", "other.py"}
				return c
			}(),
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ds := blob.NewStore()
			cmdDigest, err := tc.stored.CommandDigest(ctx, ds)
			if err != nil {
				t.Fatal(err)
			}
			inputRootDigest, err := merkletree.New(digest.SHA256, ds).Build(ctx)
			if err != nil {
				t.Fatal(err)
			}
			reclient := reapitest.New(ctx, t, &reapitest.Fake{})
			if _, err := reclient.UploadAll(ctx, ds); err != nil {
				t.Fatal(err)
			}
			rt := reapiTwoPhaseCaching{b: &Builder{
				path:        NewPath(dir, "out/siso"),
				hashFS:      hashFS,
				reapiclient: reclient,
			}}
			step := &Step{cmd: newCmd("out/siso/gen.h")}
			localDigest, err := step.cmd.CommandDigest(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			action := &rpb.Action{
				CommandDigest:   cmdDigest.Proto(),
				InputRootDigest: inputRootDigest.Proto(),
			}

			_, outputs, err := rt.matchAction(ctx, step, action, localDigest)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Fatalf("matchAction() err = %v; wantErr %t", err, tc.wantErr)
			}
			if err != nil {
				return
			}
			if want := []path.Path{"out/siso/gen.h", "out/siso/extra.h"}; !slices.Equal(outputs.files, want) {
				t.Errorf("matchAction() outputs = %q; want %q", outputs.files, want)
			}
		})
	}
}

func TestMatchAction_WorkDir(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cmdDir    path.Path
		actionDir string
		wantErr   bool
	}{
		{
			name:      "both_dot",
			cmdDir:    ".",
			actionDir: ".",
		},
		{
			name:      "both_empty",
			cmdDir:    "",
			actionDir: "",
		},
		{
			name:      "cmd_dot_action_empty",
			cmdDir:    ".",
			actionDir: "",
		},
		{
			name:      "cmd_empty_action_dot",
			cmdDir:    "",
			actionDir: ".",
		},
		{
			name:      "same_subdir",
			cmdDir:    "out/siso",
			actionDir: "out/siso",
		},
		{
			name:      "different_subdir",
			cmdDir:    "out/siso",
			actionDir: "out/other",
			wantErr:   true,
		},
		{
			name:      "dot_vs_subdir",
			cmdDir:    ".",
			actionDir: "out/siso",
			wantErr:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			dir, err := filepath.EvalSymlinks(dir)
			if err != nil {
				t.Fatal(err)
			}

			ds := blob.NewStore()
			tree := merkletree.New(digest.SHA256, ds)
			inputRootDigest, err := tree.Build(ctx)
			if err != nil {
				t.Fatal(err)
			}

			cmdProto := &rpb.Command{
				Arguments:        []string{"clang", "-c", "foo.c"},
				WorkingDirectory: tc.actionDir,
				OutputPaths:      []string{"foo.o"},
			}
			cmdData, err := blob.FromProtoMessage(digest.SHA256, cmdProto)
			if err != nil {
				t.Fatal(err)
			}
			ds.Set(cmdData)

			actionProto := &rpb.Action{
				CommandDigest:   cmdData.Digest().Proto(),
				InputRootDigest: inputRootDigest.Proto(),
			}

			fakere := &reapitest.Fake{}
			reclient := reapitest.New(ctx, t, fakere)
			_, err = reclient.UploadAll(ctx, ds)
			if err != nil {
				t.Fatal(err)
			}

			hashFS, err := hashfs.New(ctx, hashfs.Option{})
			if err != nil {
				t.Fatal(err)
			}
			defer hashFS.Close(context.WithoutCancel(ctx))
			if err := hashFS.WaitReady(ctx); err != nil {
				t.Fatal(err)
			}

			b := &Builder{
				path:        NewPath(dir, "out/siso"),
				hashFS:      hashFS,
				reapiclient: reclient,
			}
			rt := reapiTwoPhaseCaching{b: b}
			step := &Step{
				cmd: &execute.Cmd{
					Args:    []string{"clang", "-c", "foo.c"},
					WorkDir: tc.cmdDir,
				},
			}

			_, _, err = rt.matchAction(ctx, step, actionProto, digest.Digest{})
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Fatalf("matchAction() err = %v; wantErr %t", err, tc.wantErr)
			}
		})
	}
}

func TestComputeLookupKeyIgnoresTreeInputs(t *testing.T) {
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "out/siso"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src/foo.cc"), []byte("int main() { return 0; }\n"), 0644); err != nil {
		t.Fatal(err)
	}

	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(context.WithoutCancel(ctx))
	if err := hashFS.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	step := &Step{
		def: fakeStepDef{
			triggerInputs: []path.Path{"src/foo.cc"},
		},
		cmd: &execute.Cmd{
			ID:            "test",
			Args:          []string{"clang++", "-c", "../../src/foo.cc", "-o", "foo.o"},
			WorkspaceRoot: dir,
			WorkDir:       "out/siso",
			Outputs:       []path.Path{"out/siso/foo.o"},
			HashFS:        hashFS,
		},
	}

	var rt reapiTwoPhaseCaching
	wantKey, err := rt.ComputeLookupKey(ctx, step)
	if err != nil {
		t.Fatalf("ComputeLookupKey(before TreeInputs) err = %v, want nil", err)
	}

	ds := blob.NewStore()
	subTree := merkletree.New(digest.SHA256, ds)
	if err := subTree.Set(merkletree.Entry{
		Name: "limits.h",
		Data: blob.FromBytes(digest.SHA256, "limits.h", []byte("#define PATH_MAX 4096\n")),
	}); err != nil {
		t.Fatal(err)
	}
	subDigest, err := subTree.Build(ctx)
	if err != nil {
		t.Fatal(err)
	}
	step.cmd.TreeInputs = []merkletree.TreeEntry{
		{
			Name:   "prebuilts/glibc/glibc/include",
			Digest: subDigest,
			Store:  ds,
		},
	}

	gotKey, err := rt.ComputeLookupKey(ctx, step)
	if err != nil {
		t.Fatalf("ComputeLookupKey(after TreeInputs) err = %v, want nil", err)
	}
	if gotKey != wantKey {
		t.Errorf("ComputeLookupKey(after TreeInputs) = %q, want %q", gotKey, wantKey)
	}
	if len(step.cmd.TreeInputs) != 1 {
		t.Errorf("len(step.cmd.TreeInputs) = %d after ComputeLookupKey, want 1", len(step.cmd.TreeInputs))
	}
}

func TestMatchAction_Outputs(t *testing.T) {
	for _, tc := range []struct {
		name              string
		baseDir, builddir string // baseDir defaults to "out/siso"
		// The step's outputs.
		files, dirs []path.Path
		depfile     path.Path
		// The cached Command's outputs.
		outputPaths, outputFiles, outputDirs []string
		wantFiles, wantDirs                  []path.Path
		wantErr                              bool
	}{
		{
			name:        "step_order",
			files:       []path.Path{"out/siso/b.o", "out/siso/a.o"},
			outputPaths: []string{"a.o", "b.o"},
			wantFiles:   []path.Path{"out/siso/b.o", "out/siso/a.o"},
		},
		{
			name:        "cmd_only_outputs_last",
			files:       []path.Path{"out/siso/b.o"},
			outputPaths: []string{"a.o", "b.o", "c.o"},
			wantFiles:   []path.Path{"out/siso/b.o", "out/siso/a.o", "out/siso/c.o"},
		},
		{
			name:        "missing_step_output",
			files:       []path.Path{"out/siso/a.o", "out/siso/c.o"},
			outputPaths: []string{"a.o", "b.o"},
			wantErr:     true,
		},
		{
			name:        "step_dir_not_a_file",
			files:       []path.Path{"out/siso/z.o"},
			dirs:        []path.Path{"out/siso/a"},
			outputPaths: []string{"a", "m.o", "z.o"},
			wantFiles:   []path.Path{"out/siso/z.o", "out/siso/m.o"},
			wantDirs:    []path.Path{"out/siso/a"},
		},
		{
			name:        "missing_step_dir",
			files:       []path.Path{"out/siso/z.o"},
			dirs:        []path.Path{"out/siso/a"},
			outputPaths: []string{"m.o", "z.o"},
			wantErr:     true,
		},
		{
			name:        "deprecated_fields",
			files:       []path.Path{"out/siso/z.o"},
			dirs:        []path.Path{"out/siso/b"},
			outputFiles: []string{"m.o", "z.o"},
			outputDirs:  []string{"a", "b"},
			wantFiles:   []path.Path{"out/siso/z.o", "out/siso/m.o"},
			wantDirs:    []path.Path{"out/siso/b", "out/siso/a"},
		},
		{
			name:        "depfile_not_an_output",
			files:       []path.Path{"out/siso/a.o"},
			depfile:     "out/siso/a.d",
			outputPaths: []string{"a.d", "a.o"},
			wantFiles:   []path.Path{"out/siso/a.o"},
		},
		{
			name:        "missing_depfile",
			files:       []path.Path{"out/siso/a.o"},
			depfile:     "out/siso/a.d",
			outputPaths: []string{"a.o"},
			wantErr:     true,
		},
		{
			name:        "unclean_step_output",
			files:       []path.Path{"out/siso/./gen.h"},
			outputPaths: []string{"gen.h"},
			wantFiles:   []path.Path{"out/siso/gen.h"},
		},
		{
			name:        "reject_extra_outside_basedir",
			files:       []path.Path{"out/siso/a.o"},
			outputPaths: []string{"a.o", "../other/extra.o"},
			wantErr:     true,
		},
		{
			name:        "reject_extra_dotgit",
			files:       []path.Path{"out/siso/a.o"},
			outputPaths: []string{"a.o", "../../.git/hooks/pre-commit"},
			wantErr:     true,
		},
		{
			name:        "reject_extra_basedir_dot",
			files:       []path.Path{"out/siso/a.o"},
			outputPaths: []string{"a.o", "."},
			wantErr:     true,
		},
		{
			name:        "reject_extra_basedir_sibling_prefix",
			files:       []path.Path{"out/siso/a.o"},
			outputPaths: []string{"a.o", "../siso2/extra.o"},
			wantErr:     true,
		},
		{
			name:        "reject_extra_dir_outside_basedir",
			files:       []path.Path{"out/siso/a.o"},
			outputFiles: []string{"a.o"},
			outputDirs:  []string{"../../src"},
			wantErr:     true,
		},
		{
			name:        "declared_outside_basedir_allowed",
			files:       []path.Path{"out/other/a.o"},
			outputPaths: []string{"../other/a.o", "extra.o"},
			wantFiles:   []path.Path{"out/other/a.o", "out/siso/extra.o"},
		},
		{
			name:        "declared_outside_basedir_rejects_extra_sibling",
			files:       []path.Path{"out/other/a.o"},
			outputPaths: []string{"../other/a.o", "../other/extra.o"},
			wantErr:     true,
		},
		{
			name:        "root_basedir_with_builddir_allows_under_builddir",
			baseDir:     ".",
			builddir:    "out",
			files:       []path.Path{"out/soong/a.o"},
			outputPaths: []string{"out/soong/a.o", "out/soong/extra.o"},
			wantFiles:   []path.Path{"out/soong/a.o", "out/soong/extra.o"},
		},
		{
			name:        "root_basedir_with_builddir_rejects_dotgit",
			baseDir:     ".",
			builddir:    "out",
			files:       []path.Path{"out/soong/a.o"},
			outputPaths: []string{"out/soong/a.o", ".git/hooks/pre-commit"},
			wantErr:     true,
		},
		{
			name:        "root_basedir_with_builddir_rejects_outside_builddir",
			baseDir:     ".",
			builddir:    "out",
			files:       []path.Path{"out/soong/a.o"},
			outputPaths: []string{"out/soong/a.o", "src/foo.cc"},
			wantErr:     true,
		},
		{
			name:        "root_basedir_with_builddir_rejects_builddir_itself",
			baseDir:     ".",
			builddir:    "out",
			files:       []path.Path{"out/soong/a.o"},
			outputPaths: []string{"out/soong/a.o", "out"},
			wantErr:     true,
		},
		{
			name:        "root_basedir_with_builddir_rejects_sibling_prefix",
			baseDir:     ".",
			builddir:    "out",
			files:       []path.Path{"out/soong/a.o"},
			outputPaths: []string{"out/soong/a.o", "out2/extra.o"},
			wantErr:     true,
		},
		{
			name:        "in_tree_declared_only_allowed",
			baseDir:     ".",
			files:       []path.Path{"a.o"},
			outputPaths: []string{"a.o"},
			wantFiles:   []path.Path{"a.o"},
		},
		{
			name:        "in_tree_rejects_extra_output",
			baseDir:     ".",
			files:       []path.Path{"a.o"},
			outputPaths: []string{"a.o", "extra.o"},
			wantErr:     true,
		},
		{
			name:        "in_tree_rejects_dotgit",
			baseDir:     ".",
			files:       []path.Path{"a.o"},
			outputPaths: []string{"a.o", ".git/hooks/pre-commit"},
			wantErr:     true,
		},
		{
			name:        "nested_basedir_with_builddir_allows_under_builddir",
			baseDir:     "sub",
			builddir:    "out",
			files:       []path.Path{"sub/out/a.o"},
			outputPaths: []string{"out/a.o", "out/extra.o"},
			wantFiles:   []path.Path{"sub/out/a.o", "sub/out/extra.o"},
		},
		{
			name:        "nested_basedir_with_builddir_rejects_outside_builddir",
			baseDir:     "sub",
			builddir:    "out",
			files:       []path.Path{"sub/out/a.o"},
			outputPaths: []string{"out/a.o", "src/foo.cc"},
			wantErr:     true,
		},
		{
			name:        "nested_basedir_builddir_to_root_rejects_extra",
			baseDir:     "out/siso",
			builddir:    "../..",
			files:       []path.Path{"out/siso/a.o"},
			outputPaths: []string{"a.o", "extra.o"},
			wantErr:     true,
		},
		{
			name:        "reject_workspace_root_dot",
			files:       []path.Path{"out/siso/a.o"},
			outputPaths: []string{"a.o", "../.."},
			wantErr:     true,
		},
		{
			name:        "reject_escape_output_paths",
			files:       []path.Path{"out/siso/a.o"},
			outputPaths: []string{"a.o", "../../../outside.o"},
			wantErr:     true,
		},
		{
			name:        "reject_escape_output_files",
			files:       []path.Path{"out/siso/a.o"},
			outputFiles: []string{"a.o", "../../../outside.o"},
			wantErr:     true,
		},
		{
			name:        "reject_escape_output_dirs",
			files:       []path.Path{"out/siso/a.o"},
			outputFiles: []string{"a.o"},
			outputDirs:  []string{"../../../outside_dir"},
			wantErr:     true,
		},
		{
			name:        "reject_abs_output_path",
			files:       []path.Path{"out/siso/a.o"},
			outputPaths: []string{"a.o", "/etc/passwd"},
			wantErr:     true,
		},
		{
			name:        "reject_windows_abs_output_path",
			files:       []path.Path{"out/siso/a.o"},
			outputPaths: []string{"a.o", "C:/evil"},
			wantErr:     true,
		},
		{
			name:        "reject_backslash_output_path",
			files:       []path.Path{"out/siso/a.o"},
			outputPaths: []string{"a.o", `sub\evil`},
			wantErr:     true,
		},
		{
			name:        "reject_empty_output_path",
			files:       []path.Path{"out/siso/a.o"},
			outputPaths: []string{"a.o", ""},
			wantErr:     true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			dir, err := filepath.EvalSymlinks(dir)
			if err != nil {
				t.Fatal(err)
			}

			ds := blob.NewStore()
			tree := merkletree.New(digest.SHA256, ds)
			inputRootDigest, err := tree.Build(ctx)
			if err != nil {
				t.Fatal(err)
			}

			baseDir := tc.baseDir
			if baseDir == "" {
				baseDir = "out/siso"
			}
			cmdProto := &rpb.Command{
				Arguments:         []string{"clang", "-c", "foo.c"},
				WorkingDirectory:  baseDir,
				OutputPaths:       tc.outputPaths,
				OutputFiles:       tc.outputFiles, //nolint:staticcheck // deprecated field
				OutputDirectories: tc.outputDirs,  //nolint:staticcheck // deprecated field
			}
			cmdData, err := blob.FromProtoMessage(digest.SHA256, cmdProto)
			if err != nil {
				t.Fatal(err)
			}
			ds.Set(cmdData)

			actionProto := &rpb.Action{
				CommandDigest:   cmdData.Digest().Proto(),
				InputRootDigest: inputRootDigest.Proto(),
			}

			fakere := &reapitest.Fake{}
			reclient := reapitest.New(ctx, t, fakere)
			_, err = reclient.UploadAll(ctx, ds)
			if err != nil {
				t.Fatal(err)
			}

			hashFS, err := hashfs.New(ctx, hashfs.Option{})
			if err != nil {
				t.Fatal(err)
			}
			defer hashFS.Close(context.WithoutCancel(ctx))
			if err := hashFS.WaitReady(ctx); err != nil {
				t.Fatal(err)
			}

			b := &Builder{
				path:        NewPath(dir, baseDir),
				hashFS:      hashFS,
				reapiclient: reclient,
			}
			if tc.baseDir != "" || tc.builddir != "" {
				b.graph = builddirGraph{builddir: tc.builddir}
			}
			rt := reapiTwoPhaseCaching{b: b}
			step := &Step{
				cmd: &execute.Cmd{
					Args:       []string{"clang", "-c", "foo.c"},
					WorkDir:    path.New(baseDir),
					Outputs:    tc.files,
					OutputDirs: tc.dirs,
					Depfile:    tc.depfile,
				},
			}

			_, got, err := rt.matchAction(ctx, step, actionProto, digest.Digest{})
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Fatalf("matchAction() err = %v; wantErr %t", err, tc.wantErr)
			}
			if err != nil {
				return
			}
			// Not cmp.Diff, because path.Path.Equal cleans paths.
			if !slices.Equal(got.files, tc.wantFiles) {
				t.Errorf("matchAction() files = %q; want %q", got.files, tc.wantFiles)
			}
			if !slices.Equal(got.dirs, tc.wantDirs) {
				t.Errorf("matchAction() dirs = %q; want %q", got.dirs, tc.wantDirs)
			}
		})
	}
}

func TestResolveCommandOutput_RejectsAbsPathInsideWorkspace(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bp := NewPath(dir, "out/siso")
	abs := filepath.Join(dir, "out/siso/extra.o")
	if got, err := resolveCommandOutput(bp, abs); err == nil {
		t.Errorf("resolveCommandOutput(bp, %q) = %q, nil; want error", abs, got)
	}
}

func TestMatchOutputs_RejectsEscapingExtraOutputs(t *testing.T) {
	cmd := &execute.Cmd{Outputs: []path.Path{"out/siso/a.o"}}
	for _, bad := range []string{"", ".", "out/siso", "out/other/extra.o", "out/siso2/extra.o", ".git/hooks/pre-commit", "../outside.o", "/etc/passwd", "C:/evil", `out/siso\evil`} {
		if got, err := matchOutputs(cmd, "out/siso", []string{"out/siso/a.o", bad}, nil); err == nil {
			t.Errorf("matchOutputs(extra file %q) = %+v, nil; want error", bad, got)
		}
		if got, err := matchOutputs(cmd, "out/siso", []string{"out/siso/a.o"}, []string{bad}); err == nil {
			t.Errorf("matchOutputs(extra dir %q) = %+v, nil; want error", bad, got)
		}
	}
	for _, emptyOutDir := range []path.Path{"", "."} {
		if got, err := matchOutputs(cmd, emptyOutDir, []string{"out/siso/a.o", "out/siso/extra.o"}, nil); err == nil {
			t.Errorf("matchOutputs(outDir=%q, extra file) = %+v, nil; want error", emptyOutDir, got)
		}
	}
}

func TestJoinCleanRelAndBuildDirPath(t *testing.T) {
	for _, tc := range []struct {
		dname, name, want string
	}{
		{"", "frameworks", "frameworks"},
		{"frameworks", "base", "frameworks/base"},
		{"", ".", "."},
		{".", "a", "a"},
		{"a/b", "..", "a"},
		{"a/b", "c/d", "a/b/c/d"},
		{"a/", "b", "a/b"},
		{"a", "", "a"},
	} {
		if got := joinCleanRel(tc.dname, tc.name); got != tc.want {
			t.Errorf("joinCleanRel(%q, %q) = %q; want %q", tc.dname, tc.name, got, tc.want)
		}
	}
	nodes := []matchPathNode{
		{parent: -1, name: "a"},
		{parent: 0, name: "b"},
		{parent: 1, name: "c"},
		{parent: 1, name: ".."},
	}
	if got := buildDirPath(nodes, -1); got != "" {
		t.Errorf("buildDirPath(-1) = %q; want \"\"", got)
	}
	if got := buildDirPath(nodes, 0); got != "a" {
		t.Errorf("buildDirPath(0) = %q; want \"a\"", got)
	}
	if got := buildDirPath(nodes, 2); got != "a/b/c" {
		t.Errorf("buildDirPath(2) = %q; want \"a/b/c\"", got)
	}
	if got := buildDirPath(nodes, 3); got != "a" {
		t.Errorf("buildDirPath(3) = %q; want \"a\"", got)
	}
}

func TestMatchInputRoot_MalformedEntryNames(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("two phase caching test is only on linux")
	}
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "empty"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "other"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "a"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("f"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a", "f"), []byte("f"), 0644); err != nil {
		t.Fatal(err)
	}
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(context.WithoutCancel(ctx))
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	// Pre-warm HashFS so both cold and fast paths are exercised.
	if _, err := hfs.Entries(ctx, dir, []path.Path{"empty", "other", "f", "a/f"}); err != nil {
		t.Fatal(err)
	}

	emptyDirData, err := blob.FromProtoMessage(digest.SHA256, &rpb.Directory{})
	if err != nil {
		t.Fatal(err)
	}
	fileDigest := digest.SHA256.FromBytes([]byte("f")).Proto()

	for _, tc := range []struct {
		name    string
		root    *rpb.Directory
		wantErr string
	}{
		{
			name:    "empty_dir_name",
			root:    &rpb.Directory{Directories: []*rpb.DirectoryNode{{Name: "", Digest: emptyDirData.Digest().Proto()}}},
			wantErr: "invalid directory name",
		},
		{
			name:    "dot_dir_name",
			root:    &rpb.Directory{Directories: []*rpb.DirectoryNode{{Name: ".", Digest: emptyDirData.Digest().Proto()}}},
			wantErr: "invalid directory name",
		},
		{
			name:    "slash_file_name",
			root:    &rpb.Directory{Files: []*rpb.FileNode{{Name: "a/f", Digest: fileDigest}}},
			wantErr: "invalid file name",
		},
		{
			name: "duplicate_file_name",
			root: &rpb.Directory{Files: []*rpb.FileNode{
				{Name: "f", Digest: fileDigest},
				{Name: "f", Digest: fileDigest},
			}},
			wantErr: "duplicate entry",
		},
		{
			name: "duplicate_dir_name",
			root: &rpb.Directory{Directories: []*rpb.DirectoryNode{
				{Name: "empty", Digest: emptyDirData.Digest().Proto()},
				{Name: "empty", Digest: emptyDirData.Digest().Proto()},
			}},
			wantErr: "duplicate entry",
		},
		{
			name: "non_adjacent_duplicate_dir_name",
			root: &rpb.Directory{Directories: []*rpb.DirectoryNode{
				{Name: "empty", Digest: emptyDirData.Digest().Proto()},
				{Name: "other", Digest: emptyDirData.Digest().Proto()},
				{Name: "empty", Digest: emptyDirData.Digest().Proto()},
			}},
			wantErr: "duplicate entry",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ds := blob.NewStore()
			ds.Set(emptyDirData)
			rootData, err := blob.FromProtoMessage(digest.SHA256, tc.root)
			if err != nil {
				t.Fatal(err)
			}
			ds.Set(rootData)
			reclient := reapitest.New(ctx, t, &reapitest.Fake{})
			if _, err := reclient.UploadAll(ctx, ds); err != nil {
				t.Fatal(err)
			}
			rt := reapiTwoPhaseCaching{b: &Builder{
				path:        NewPath(dir, "out/siso"),
				hashFS:      hfs,
				reapiclient: reclient,
			}}
			if _, err := rt.matchInputRoot(ctx, rootData.Digest()); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("matchInputRoot err = %v; want error containing %q", err, tc.wantErr)
			}
			if _, err := rt.matchInputRootCount(ctx, rootData.Digest()); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("matchInputRootCount err = %v; want error containing %q", err, tc.wantErr)
			}
		})
	}
}
