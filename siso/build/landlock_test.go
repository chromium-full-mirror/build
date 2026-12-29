// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/path"
)

func TestIsAncestor(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("These tests only work on linux (windows absolute paths are different)")
	}
	for _, tc := range []struct {
		p1   string
		p2   string
		want bool
	}{
		{p1: "/a", p2: "/a/b", want: true},
		{p1: "/a/b", p2: "/a/b", want: true},
		{p1: "/a", p2: "/a/b/c/d", want: true},
		{p1: "/a", p2: "/ab", want: false},
		{p1: "/a", p2: "/a", want: true},
		{p1: "/foo", p2: "/fooo/bar", want: false},
		{p1: "/a/b", p2: "/a", want: false},
		{p1: "/a/b", p2: "/c/d", want: false},
		{p1: "/a", p2: "/b", want: false},
		{p1: "/", p2: "/a", want: true},
		{p1: "/", p2: "/", want: true},
	} {
		t.Run(fmt.Sprintf("%s_in_%s", tc.p1, tc.p2), func(t *testing.T) {
			got := isAncestor(tc.p1, tc.p2)
			if got != tc.want {
				t.Errorf("isAncestor(%q, %q) = %v; want %v", tc.p1, tc.p2, got, tc.want)
			}
		})
	}
}

type fakeExecutor struct {
	req landlockRequest
}

func (f *fakeExecutor) Run(ctx context.Context, cmd *execute.Cmd) error {
	if len(cmd.Args) != 3 || cmd.Args[1] != "landlock" {
		return fmt.Errorf("unexpected command args: %v", cmd.Args)
	}
	// localexec runs the landlock helper in WorkspaceRoot/WorkDir, so a
	// relative config path would be resolved there rather than Siso's cwd.
	cfgPath := cmd.Args[2]
	if !filepath.IsAbs(cfgPath) {
		cfgPath = filepath.Join(cmd.WorkspaceRoot, string(cmd.WorkDir), cfgPath)
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, &f.req)
}

func TestLandlockExecutor_OutputDirs(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Landlock is only supported on linux")
	}
	// RWDirs depends on $TMPDIR.
	t.Setenv("TMPDIR", "")
	for _, tc := range []struct {
		name          string
		outputs       []string
		workspaceRoot string
		wantRWDirs    []string
	}{
		{
			name:          "exact_duplicates",
			outputs:       []string{"out/gen/foo.h", "out/gen/bar.h"},
			workspaceRoot: "/workspace",
			wantRWDirs:    []string{"/workspace/out/gen", "/tmp"},
		},
		{
			name:          "ancestor_first_descendant_later",
			outputs:       []string{"out/gen/foo.h", "out/gen/sub/bar.h", "out/gen/sub/nested/baz.h"},
			workspaceRoot: "/workspace",
			wantRWDirs:    []string{"/workspace/out/gen", "/tmp"},
		},
		{
			name:          "descendant_first_ancestor_later",
			outputs:       []string{"out/gen/sub/bar.h", "out/gen/sub2/baz.h", "out/gen/foo.h"},
			workspaceRoot: "/workspace",
			wantRWDirs:    []string{"/workspace/out/gen", "/tmp"},
		},
		{
			name:          "deep_hierarchy",
			outputs:       []string{"a/b/c/d/e.o", "a/b/c/d.o", "a/b.o"},
			workspaceRoot: "/workspace",
			wantRWDirs:    []string{"/workspace/a", "/tmp"},
		},
		{
			name:          "multiple_independent_trees",
			outputs:       []string{"tree1/sub1/a.o", "tree2/sub2/sub3/b.o", "tree1/c.o", "tree2/sub2/d.o"},
			workspaceRoot: "/workspace",
			wantRWDirs:    []string{"/workspace/tree1", "/workspace/tree2/sub2", "/tmp"},
		},
		{
			name:          "mixed_relative_and_absolute_retained",
			outputs:       []string{"out/foo", "/workspace/out/gen/bar"},
			workspaceRoot: "/workspace",
			wantRWDirs:    []string{"/workspace/out/gen", "/workspace/out", "/tmp"},
		},
		{
			name:          "workspace_root_under_tmp_does_not_grant_tmp",
			outputs:       []string{"out/gen/foo.h"},
			workspaceRoot: "/tmp/my_test_workspace",
			wantRWDirs:    []string{"/tmp/my_test_workspace/out/gen"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeExecutor{}
			executor := newLandlockExecutor(fake, nil)
			cmd := &execute.Cmd{
				Outputs:       path.Paths(tc.outputs),
				WorkspaceRoot: tc.workspaceRoot,
			}
			ctx := t.Context()
			err := executor.Run(ctx, cmd)
			if err != nil {
				t.Fatalf("executor.Run: %v", err)
			}
			if diff := cmp.Diff(tc.wantRWDirs, fake.req.RWDirs); diff != "" {
				t.Errorf("RWDirs mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestLandlockExecutor_OutputUnderWorkspaceRoot checks that Run refuses any
// output whose directory is the workspace root or an ancestor of it, whatever
// the working directory is.
func TestLandlockExecutor_OutputUnderWorkspaceRoot(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Landlock is only supported on linux")
	}
	// Isolate t.TempDir from any relative or symlinked inherited TMPDIR so
	// workspaceRoot is absolute and testing cleans up the exact tree created.
	t.Setenv("TMPDIR", "")

	// Create a workspace with an output directory to run from, like a build
	// started with -C.
	workspaceRoot := t.TempDir()
	outDir := filepath.Join(workspaceRoot, "out", "default")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}

	badOutputs := []struct {
		name string
		out  string
	}{
		{name: "relative_root_file", out: "foo.o"},
		{name: "relative_parent_escape", out: "../foo.o"},
		{name: "absolute_root_file", out: filepath.Join(workspaceRoot, "foo.o")},
		{name: "absolute_parent_file", out: filepath.Join(filepath.Dir(workspaceRoot), "foo.o")},
		{name: "absolute_filesystem_root", out: "/foo.o"},
	}

	for _, dirCase := range []struct {
		name    string
		cwd     string
		workDir path.Path
	}{
		{name: "cwd_is_workspace_root", cwd: workspaceRoot},
		{name: "cwd_is_out_dir", cwd: outDir, workDir: "out/default"},
	} {
		t.Run(dirCase.name, func(t *testing.T) {
			t.Chdir(dirCase.cwd)
			for _, outCase := range badOutputs {
				t.Run(outCase.name, func(t *testing.T) {
					fake := &fakeExecutor{}
					executor := newLandlockExecutor(fake, nil)
					cmd := &execute.Cmd{
						Outputs:       path.Paths([]string{outCase.out}),
						WorkspaceRoot: workspaceRoot,
						WorkDir:       dirCase.workDir,
					}
					err := executor.Run(t.Context(), cmd)
					if !errors.Is(err, errOutputUnderWorkspaceRoot) {
						t.Errorf(
							"executor.Run = %v, RWDirs %q; want %v",
							err, fake.req.RWDirs, errOutputUnderWorkspaceRoot,
						)
					}
				})
			}
		})
	}
}

// TestLandlockExecutor_RelativeWorkspaceRoot checks that Run rejects a
// non-absolute WorkspaceRoot rather than silently skipping ancestor checks.
func TestLandlockExecutor_RelativeWorkspaceRoot(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Landlock is only supported on linux")
	}
	for _, tc := range []struct {
		name          string
		workspaceRoot string
	}{
		{name: "empty", workspaceRoot: ""},
		{name: "relative", workspaceRoot: "workspace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeExecutor{}
			executor := newLandlockExecutor(fake, nil)
			cmd := &execute.Cmd{
				Outputs:       path.Paths([]string{"out/gen/foo.h"}),
				WorkspaceRoot: tc.workspaceRoot,
			}
			err := executor.Run(t.Context(), cmd)
			if err == nil ||
				!strings.Contains(err.Error(), "workspace root is not an absolute path") {
				t.Errorf(
					"executor.Run = %v, RWDirs %q; want non-absolute workspace root error",
					err, fake.req.RWDirs,
				)
			}
		})
	}
}

// TestLandlockExecutor_RelativeTMPDIR checks that a relative TMPDIR is
// resolved against the action's working directory and that the config path
// passed to the helper remains valid when Siso's cwd differs from WorkDir.
func TestLandlockExecutor_RelativeTMPDIR(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Landlock is only supported on linux")
	}
	// Isolate t.TempDir from any inherited TMPDIR before subtests override it.
	t.Setenv("TMPDIR", "")

	// Run from a nested temp directory so relative TMPDIR values (including
	// "../.." and "lib/..") exist for os.CreateTemp while differing from
	// WorkspaceRoot/WorkDir.
	base := t.TempDir()
	cwd := filepath.Join(base, "a", "b")
	for _, dir := range []string{
		filepath.Join(cwd, "tmp"),
		filepath.Join(cwd, "gen", "tmp"),
		filepath.Join(cwd, "usr", "lib"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("usr/lib", filepath.Join(cwd, "lib")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)

	for _, tc := range []struct {
		name       string
		tmpdir     string
		wantRWDirs []string
	}{
		{
			name:   "separate_dir",
			tmpdir: "tmp",
			wantRWDirs: []string{
				"/workspace/out/default/gen",
				"/workspace/out/default/tmp",
				"/tmp",
			},
		},
		{
			name:       "resolves_to_workspace_root",
			tmpdir:     "../..",
			wantRWDirs: []string{"/workspace/out/default/gen", "/tmp"},
		},
		{
			name:       "under_output_dir",
			tmpdir:     "gen/tmp",
			wantRWDirs: []string{"/workspace/out/default/gen", "/tmp"},
		},
		{
			name:       "relative_symlink_parent",
			tmpdir:     "lib/..",
			wantRWDirs: []string{"/workspace/out/default/gen", "/workspace/out/default", "/tmp"},
		},
		{
			name:       "absolute_symlink_parent",
			tmpdir:     filepath.Join(cwd, "lib") + "/..",
			wantRWDirs: []string{"/workspace/out/default/gen", cwd, "/tmp"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMPDIR", tc.tmpdir)
			fake := &fakeExecutor{}
			executor := newLandlockExecutor(fake, nil)
			cmd := &execute.Cmd{
				Outputs:       path.Paths([]string{"out/default/gen/foo.h"}),
				WorkspaceRoot: "/workspace",
				WorkDir:       "out/default",
			}
			if err := executor.Run(t.Context(), cmd); err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tc.wantRWDirs, fake.req.RWDirs); diff != "" {
				t.Errorf("RWDirs mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestLandlockExecutor_SymlinkedWorkDirTMPDIR checks that a relative TMPDIR
// with ".." is resolved against the physical WorkDir when WorkDir traverses
// a symlink, rather than lexically collapsing WorkDir before symlink lookup.
func TestLandlockExecutor_SymlinkedWorkDirTMPDIR(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Landlock is only supported on linux")
	}
	t.Setenv("TMPDIR", "")

	// Create ws/out/current -> ../cache/active so "../tmp" resolves to
	// ws/cache/tmp rather than ws/out/tmp.
	ws := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(ws); err == nil {
		ws = resolved
	}
	for _, dir := range []string{
		filepath.Join(ws, "cache", "active"),
		filepath.Join(ws, "cache", "tmp"),
		filepath.Join(ws, "out"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	workDir := filepath.Join(ws, "out", "current")
	if err := os.Symlink("../cache/active", workDir); err != nil {
		t.Fatal(err)
	}
	t.Chdir(workDir)

	for _, tc := range []struct {
		name       string
		tmpdir     string
		wantRWDirs []string
	}{
		{
			name:   "sibling_tmp",
			tmpdir: "../tmp",
			wantRWDirs: []string{
				filepath.Join(ws, "out", "current", "gen"),
				filepath.Join(ws, "cache", "tmp"),
			},
		},
		{
			name:       "escapes_to_workspace_root",
			tmpdir:     "../..",
			wantRWDirs: []string{filepath.Join(ws, "out", "current", "gen")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMPDIR", tc.tmpdir)
			fake := &fakeExecutor{}
			executor := newLandlockExecutor(fake, nil)
			cmd := &execute.Cmd{
				Outputs:       path.Paths([]string{"out/current/gen/foo.h"}),
				WorkspaceRoot: ws,
				WorkDir:       "out/current",
			}
			if err := executor.Run(t.Context(), cmd); err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tc.wantRWDirs, fake.req.RWDirs); diff != "" {
				t.Errorf("RWDirs mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestLandlockExecutor_AbsoluteInputsPreserveSymlinks checks that absolute
// inputs containing ".." after a symlink or a trailing slash on a symlinked
// directory are not lexically cleaned before Lstat.
func TestLandlockExecutor_AbsoluteInputsPreserveSymlinks(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Landlock is only supported on linux")
	}
	t.Setenv("TMPDIR", "")

	// Build a merged-usr style tree where root/lib -> usr/lib and a.h lives
	// only at root/usr/include/a.h (not root/include/a.h).
	root := t.TempDir()
	for _, dir := range []string{
		filepath.Join(root, "usr", "lib"),
		filepath.Join(root, "usr", "include"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	header := filepath.Join(root, "usr", "include", "a.h")
	if err := os.WriteFile(header, []byte("// ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("usr/lib", filepath.Join(root, "lib")); err != nil {
		t.Fatal(err)
	}

	dotdotFile := root + "/lib/../include/a.h"
	trailingSlashDir := root + "/lib/"

	fake := &fakeExecutor{}
	executor := newLandlockExecutor(fake, nil)
	cmd := &execute.Cmd{
		Inputs:        []path.Path{path.FromClean(dotdotFile), path.FromClean(trailingSlashDir)},
		Outputs:       path.Paths([]string{"out/gen/foo.o"}),
		WorkspaceRoot: "/workspace",
	}
	if err := executor.Run(t.Context(), cmd); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{dotdotFile}, fake.req.ROFiles); diff != "" {
		t.Errorf("ROFiles mismatch (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{trailingSlashDir}, fake.req.RODirs); diff != "" {
		t.Errorf("RODirs mismatch (-want +got):\n%s", diff)
	}
}

func TestLandlockExecutor_DefaultDirs(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Landlock is only supported on linux")
	}
	// RWDirs depends on $TMPDIR.
	t.Setenv("TMPDIR", "")
	for _, tc := range []struct {
		name          string
		sandboxConfig map[string]string
		wantRODirs    []string
		wantROFiles   []string
		wantRWDirs    []string
	}{
		{
			name:          "default_when_unset",
			sandboxConfig: nil,
			wantRODirs:    []string{},
			wantROFiles:   []string{},
			wantRWDirs:    []string{"/workspace/out/gen", "/tmp"},
		},
		{
			name: "only_default_readable_dirs_set_replaces_both_default_lists",
			sandboxConfig: map[string]string{
				"default_readable_dirs": "/custom/bin:/custom/lib",
			},
			wantRODirs:  []string{"/custom/bin", "/custom/lib"},
			wantROFiles: []string{},
			wantRWDirs:  []string{"/workspace/out/gen", "/tmp"},
		},
		{
			name: "only_default_readable_files_set",
			sandboxConfig: map[string]string{
				"default_readable_files": "/etc/passwd:rel/file",
			},
			wantRODirs:  []string{},
			wantROFiles: []string{"/etc/passwd", "/workspace/rel/file"},
			wantRWDirs:  []string{"/workspace/out/gen", "/tmp"},
		},
		{
			name: "only_default_writable_dirs_set_replaces_both_default_lists",
			sandboxConfig: map[string]string{
				"default_writable_dirs": "/custom/rw1:/custom/rw2",
			},
			wantRODirs:  []string{},
			wantROFiles: []string{},
			wantRWDirs:  []string{"/workspace/out/gen", "/tmp", "/custom/rw1", "/custom/rw2"},
		},
		{
			name: "all_default_readable_and_writable_set",
			sandboxConfig: map[string]string{
				"default_readable_dirs":  "/custom/bin",
				"default_readable_files": "/etc/passwd",
				"default_writable_dirs":  "/custom/rw",
			},
			wantRODirs:  []string{"/custom/bin"},
			wantROFiles: []string{"/etc/passwd"},
			wantRWDirs:  []string{"/workspace/out/gen", "/tmp", "/custom/rw"},
		},
		{
			name: "explicit_empty_default_readable_dirs_clears_defaults",
			sandboxConfig: map[string]string{
				"default_readable_dirs":  "",
				"default_readable_files": "",
			},
			wantRODirs:  []string{},
			wantROFiles: []string{},
			wantRWDirs:  []string{"/workspace/out/gen", "/tmp"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeExecutor{}
			executor := newLandlockExecutor(fake, tc.sandboxConfig)
			cmd := &execute.Cmd{
				Outputs:       path.Paths([]string{"out/gen/foo.h"}),
				WorkspaceRoot: "/workspace",
			}
			ctx := t.Context()
			err := executor.Run(ctx, cmd)
			if err != nil {
				t.Fatalf("executor.Run: %v", err)
			}
			if diff := cmp.Diff(tc.wantRODirs, fake.req.RODirs); diff != "" {
				t.Errorf("RODirs mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantROFiles, fake.req.ROFiles); diff != "" {
				t.Errorf("ROFiles mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantRWDirs, fake.req.RWDirs); diff != "" {
				t.Errorf("RWDirs mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
