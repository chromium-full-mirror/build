// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution/model"
)

// TestResolveProgram checks how resolveProgram looks up a program name
// without a slash in an image and in the input tree.
func TestResolveProgram(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symlinks and executable bits")
	}

	// Build an image with programs and absolute symlinks.
	image := t.TempDir()
	for _, dir := range []string{"usr/bin", "usr/local/bin", "opt/tool/bin", "noexec", "tmp", "loop"} {
		if err := os.MkdirAll(filepath.Join(image, dir), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
	}
	writeProgram := func(rel string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(image, rel), []byte("#!/bin/sh\n"), mode); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}
	writeProgram("usr/bin/cc", 0o755)
	writeProgram("opt/tool/bin/tool", 0o755)
	writeProgram("noexec/cc", 0o644)
	writeProgram("tmp/cc", 0o755)
	symlink := func(target, rel string) {
		t.Helper()
		if err := os.Symlink(target, filepath.Join(image, rel)); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
	}
	symlink("/opt/tool/bin/tool", "usr/local/bin/tool")
	symlink("/bin/sh", "usr/local/bin/hostsh")
	symlink("/loop/b", "loop/a")
	symlink("/loop/a", "loop/b")
	symlink("usr/bin", "bin")

	// Build an input tree with programs and a relative symlink.
	trie := makeTrie(map[string]*model.KajiyaDirectory{
		"": {
			Dirs:  []string{"bin", "tools"},
			Files: []model.KajiyaFile{{Name: "local", Executable: true}},
		},
		"bin/": {
			Files:    []model.KajiyaFile{{Name: "gen", Executable: true}, {Name: "data"}},
			Symlinks: []model.KajiyaSymlink{{Name: "linked", Target: "../tools/real"}, {Name: "toolsdir", Target: "../tools"}},
		},
		"tools/": {
			Files: []model.KajiyaFile{{Name: "real", Executable: true}},
		},
	})

	tests := []struct {
		name string
		args []string
		// path is the action's PATH, if not nil.
		path *string
		// workDir is the working directory, relative to the input root.
		workDir string
		want    string
		// wantErr is whether it returns an *model.InvalidActionError.
		wantErr bool
	}{
		{name: "slash", args: []string{"./local"}},
		{name: "default_path", args: []string{"cc"}, want: "/usr/bin/cc"},
		{name: "symlinked_dir", args: []string{"cc"}, path: new("/bin"), want: "/bin/cc"},
		{name: "action_path", args: []string{"cc"}, path: new("/opt/tool/bin:/usr/bin"), want: "/usr/bin/cc"},
		{name: "skips_non_executable", args: []string{"cc"}, path: new("/noexec:/usr/bin"), want: "/usr/bin/cc"},
		{name: "absolute_symlink_in_image", args: []string{"tool"}, want: "/usr/local/bin/tool"},
		{name: "absolute_symlink_to_host", args: []string{"hostsh"}, wantErr: true},
		{name: "symlink_loop", args: []string{"a"}, path: new("/loop"), wantErr: true},
		{name: "system_mount_hides_image", args: []string{"cc"}, path: new("/tmp"), wantErr: true},
		{name: "input_tree", args: []string{"gen"}, path: new("/usr/bin:/mnt/bin"), want: "/mnt/bin/gen"},
		{name: "input_tree_non_executable", args: []string{"data"}, path: new("/mnt/bin"), wantErr: true},
		{name: "input_tree_symlink", args: []string{"linked"}, path: new("/mnt/bin"), want: "/mnt/bin/linked"},
		{name: "relative_entry", args: []string{"gen"}, path: new("bin:/usr/bin"), want: "bin/gen"},
		{name: "trailing_slash_entry", args: []string{"cc"}, path: new("/usr/bin/"), want: "/usr/bin/cc"},
		{name: "trailing_slash_relative_entry", args: []string{"gen"}, path: new("bin/"), want: "bin/gen"},
		{name: "dot_relative_entry", args: []string{"gen"}, path: new("./bin"), want: "./bin/gen"},
		{name: "relative_entry_in_working_directory", args: []string{"real"}, path: new("../tools"), workDir: "bin", want: "../tools/real"},
		{name: "dotdot_after_symlink", args: []string{"real"}, path: new("bin/toolsdir/../tools"), want: "bin/toolsdir/../tools/real"},
		{name: "empty_entry", args: []string{"local"}, path: new("/usr/bin:"), want: "local"},
		{name: "dot_entry", args: []string{"local"}, path: new("."), want: "./local"},
		{name: "not_in_working_directory", args: []string{"local"}, wantErr: true},
		{name: "empty_path", args: []string{"cc"}, path: new(""), wantErr: true},
		{name: "empty_path_skips_working_directory", args: []string{"local"}, path: new(""), wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			action := &model.Action{Args: tc.args, InputTrie: trie}
			if tc.path != nil {
				action.EnvVars = []model.EnvVar{{Name: "HOME", Value: "/home"}, {Name: "PATH", Value: *tc.path}}
			}
			workDir := path.Join(model.DefaultInputRootAbsolutePath, tc.workDir)
			got, err := resolveProgram(action, image, model.DefaultInputRootAbsolutePath, workDir)
			if tc.wantErr {
				if _, ok := errors.AsType[*model.InvalidActionError](err); !ok {
					t.Errorf("resolveProgram = %q, %v, want an *InvalidActionError", got, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveProgram: %v", err)
			}
			if got != tc.want {
				t.Errorf("resolveProgram = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestResolveProgramMountPointAncestors checks that resolveProgram sees the
// directories that the sandbox creates down to the input root.
func TestResolveProgramMountPointAncestors(t *testing.T) {
	trie := makeTrie(map[string]*model.KajiyaDirectory{
		"": {Files: []model.KajiyaFile{{Name: "gen", Executable: true}}},
	})
	action := &model.Action{
		Args:      []string{"gen"},
		EnvVars:   []model.EnvVar{{Name: "PATH", Value: "/build/work"}},
		InputTrie: trie,
	}
	got, err := resolveProgram(action, t.TempDir(), "/build/work", "/build/work")
	if err != nil {
		t.Fatalf("resolveProgram: %v", err)
	}
	if want := "/build/work/gen"; got != want {
		t.Errorf("resolveProgram = %q, want %q", got, want)
	}
}

// TestResolveWindowsProgram checks how resolveWindowsProgram looks up a bare
// program name on Windows using PATH and PATHEXT.
func TestResolveWindowsProgram(t *testing.T) {
	// Set up a workspace with system and relative bin directories.
	root := t.TempDir()
	sysDir := filepath.Join(root, "sys")
	workDir := filepath.Join(root, "work")
	relBin := filepath.Join(workDir, "bin")
	dirTrap := filepath.Join(root, "dirtrap")
	nested := filepath.Join(root, "parent", "child")
	for _, d := range []string{sysDir, workDir, relBin, filepath.Join(dirTrap, "tool.exe"), nested} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
	}
	writeFile := func(p string) {
		t.Helper()
		if err := os.WriteFile(p, []byte("exe"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}
	writeFile(filepath.Join(sysDir, "tool.exe"))
	writeFile(filepath.Join(sysDir, "my.tool.exe"))
	writeFile(filepath.Join(sysDir, "script.cmd"))
	writeFile(filepath.Join(sysDir, "custom.py"))
	writeFile(filepath.Join(relBin, "local.exe"))
	writeFile(filepath.Join(root, "parent", "child.exe"))
	writeFile(filepath.Join(root, "parent.exe"))

	t.Setenv("PATH", sysDir)
	t.Setenv("PATHEXT", ".COM;.EXE;.BAT;.CMD")

	tests := []struct {
		name    string
		args    []string
		env     []model.EnvVar
		want    string
		wantErr bool
	}{
		{name: "forward_slash", args: []string{"./tool"}},
		{name: "backslash", args: []string{`.\tool`}},
		{name: "drive_qualified", args: []string{`C:tool`}},
		{name: "default_host_path", args: []string{"tool"}, want: filepath.Join(sysDir, "tool.exe")},
		{name: "case_insensitive_path", args: []string{"script"}, env: []model.EnvVar{{Name: "Path", Value: sysDir}}, want: filepath.Join(sysDir, "script.cmd")},
		{name: "explicit_extension", args: []string{"tool.exe"}, env: []model.EnvVar{{Name: "PATH", Value: sysDir}}, want: filepath.Join(sysDir, "tool.exe")},
		{name: "dotted_name_with_pathext", args: []string{"my.tool"}, env: []model.EnvVar{{Name: "PATH", Value: sysDir}}, want: filepath.Join(sysDir, "my.tool.exe")},
		{name: "custom_pathext", args: []string{"custom"}, env: []model.EnvVar{{Name: "PATH", Value: sysDir}, {Name: "pathext", Value: ".PY;.EXE"}}, want: filepath.Join(sysDir, "custom.py")},
		{name: "relative_entry", args: []string{"local"}, env: []model.EnvVar{{Name: "PATH", Value: "bin;" + sysDir}}, want: filepath.Join(relBin, "local.exe")},
		{name: "quoted_entry", args: []string{"tool"}, env: []model.EnvVar{{Name: "PATH", Value: `"` + sysDir + `"`}}, want: filepath.Join(sysDir, "tool.exe")},
		{name: "skips_directory", args: []string{"tool"}, env: []model.EnvVar{{Name: "PATH", Value: dirTrap + ";" + sysDir}}, want: filepath.Join(sysDir, "tool.exe")},
		{name: "not_found", args: []string{"missing"}, env: []model.EnvVar{{Name: "PATH", Value: sysDir}}, wantErr: true},
		{name: "empty_path", args: []string{"tool"}, env: []model.EnvVar{{Name: "PATH", Value: ""}}, wantErr: true},
		{name: "empty_name", args: []string{""}, env: []model.EnvVar{{Name: "PATH", Value: nested}}, wantErr: true},
		{name: "dot_name", args: []string{"."}, env: []model.EnvVar{{Name: "PATH", Value: nested}}, wantErr: true},
		{name: "dotdot_name", args: []string{".."}, env: []model.EnvVar{{Name: "PATH", Value: nested}}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			action := &model.Action{Args: tc.args, EnvVars: tc.env}
			got, err := resolveWindowsProgram(action, workDir)
			if tc.wantErr {
				if _, ok := errors.AsType[*model.InvalidActionError](err); !ok {
					t.Errorf("resolveWindowsProgram = %q, %v, want an *InvalidActionError", got, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveWindowsProgram: %v", err)
			}
			if got != tc.want {
				t.Errorf("resolveWindowsProgram = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestExecuteLooksUpProgramInActionPath checks in every sandbox strategy that
// a program name is looked up in the action's PATH, and that a script gets the
// path that execvp would execute as its $0.
func TestExecuteLooksUpProgramInActionPath(t *testing.T) {
	skipUnlessNsjailWorks(t)
	forEachSandboxStrategy(t, func(t *testing.T, strategy SandboxStrategy) {
		cas, err := blobstore.New(t.Context(), filepath.Join(t.TempDir(), "cas"))
		if err != nil {
			t.Fatalf("blobstore.New: %v", err)
		}
		executor, err := New(filepath.Join(t.TempDir(), "exec"), cas, strategy, true, false, false, time.Minute, 0)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() {
			if err := executor.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		})

		// Store programs that print their $0 in bin and the working directory.
		putProgram := func(name string) *repb.FileNode {
			script := "#!/bin/sh\necho \"$0\"\n"
			return &repb.FileNode{Name: name, Digest: putTestBlob(t, cas, []byte(script)).Proto(), IsExecutable: true}
		}
		root := putTestMessage(t, cas, &repb.Directory{
			Files: []*repb.FileNode{putProgram("local")},
			Directories: []*repb.DirectoryNode{{
				Name:   "bin",
				Digest: putTestMessage(t, cas, &repb.Directory{Files: []*repb.FileNode{putProgram("gen")}}),
			}},
		})

		for _, tc := range []struct {
			name    string
			program string
			path    string
			workDir string
			// want is the program's stdout, its $0.
			want string
			// wantInvalid is whether Execute rejects the action.
			wantInvalid bool
		}{
			{name: "input_tree", program: "gen", path: model.DefaultInputRootAbsolutePath + "/bin:/usr/bin:/bin", want: "/mnt/bin/gen\n"},
			{name: "host", program: "sh", path: "/usr/bin:/bin"},
			{name: "working_directory", program: "local", path: "/usr/bin:/bin", wantInvalid: true},
			{name: "relative_entry", program: "gen", path: "bin:/usr/bin:/bin", want: "bin/gen\n"},
			{name: "dot_entry_in_working_directory", program: "gen", path: ".", workDir: "bin", want: "./gen\n"},
			{name: "empty_entry", program: "local", path: "/usr/bin:/bin:", want: "local\n"},
			{name: "empty_path", program: "local", path: "", wantInvalid: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Run the program. sh reads an empty stdin and exits.
				actionDigest, err := digest.SHA256.FromProto(putTestMessage(t, cas, &repb.Action{
					CommandDigest: putTestMessage(t, cas, &repb.Command{
						Arguments:            []string{tc.program},
						EnvironmentVariables: []*repb.Command_EnvironmentVariable{{Name: "PATH", Value: tc.path}},
						WorkingDirectory:     tc.workDir,
					}),
					InputRootDigest: root,
				}))
				if err != nil {
					t.Fatalf("FromProto: %v", err)
				}
				action, err := model.LoadAction(digest.SHA256, actionDigest, cas)
				if err != nil {
					t.Fatalf("model.LoadAction: %v", err)
				}
				ar, err := executor.Execute(action)

				// Check the outcome.
				if tc.wantInvalid {
					if _, ok := errors.AsType[*model.InvalidActionError](err); !ok {
						t.Errorf("Execute = %v, %v, want an error that wraps an *InvalidActionError", ar, err)
					}
					return
				}
				if err != nil {
					t.Fatalf("Execute: %v", err)
				}
				if ar.ExitCode != 0 {
					t.Fatalf("action exited with code %d, stderr: %s", ar.ExitCode, readTestBlob(t, cas, ar.StderrDigest))
				}
				if got := readTestBlob(t, cas, ar.StdoutDigest); got != tc.want {
					t.Errorf("stdout = %q, want %q", got, tc.want)
				}
			})
		}
	})
}
