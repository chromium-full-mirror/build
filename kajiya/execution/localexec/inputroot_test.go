// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build unix

package localexec

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution/model"
)

// TestCheckInputRootAbsolutePath checks that checkInputRootAbsolutePath
// rejects unsupported input root paths as an *model.InvalidActionError, and
// every explicit input root path when nsjail is unavailable.
func TestCheckInputRootAbsolutePath(t *testing.T) {
	for _, tc := range []struct {
		name        string
		noNsjail    bool
		noHostFS    bool
		image       string
		path        string
		wantInvalid bool
	}{
		{name: "unset"},
		{name: "unset_without_nsjail", noNsjail: true},
		{name: "existing_directory_on_host", path: "/usr"},
		{name: "without_nsjail", noNsjail: true, path: "/usr", wantInvalid: true},
		{name: "relative_path", path: "build/work", image: "docker://image", wantInvalid: true},
		{name: "unclean_path", path: "/build/../work", image: "docker://image", wantInvalid: true},
		{name: "trailing_slash", path: "/build/work/", image: "docker://image", wantInvalid: true},
		{name: "windows_path", path: `C:\b\f\w`, image: "docker://image", wantInvalid: true},
		{name: "colon", path: "/a:b", image: "docker://image"},
		{name: "root", path: "/", wantInvalid: true},
		{name: "root_with_image", path: "/", image: "docker://image", wantInvalid: true},
		{name: "tmp", path: "/tmp", wantInvalid: true},
		{name: "below_tmp", path: "/tmp/x", image: "docker://image", wantInvalid: true},
		{name: "below_dev", path: "/dev/shm/x", image: "docker://image", wantInvalid: true},
		{name: "below_proc", path: "/proc/x", image: "docker://image", wantInvalid: true},
		{name: "sibling_of_tmp", path: "/tmpdir", image: "docker://image"},
		{name: "missing_on_host", path: "/kajiya-test-missing", wantInvalid: true},
		{name: "file_on_host", path: "/etc/passwd", wantInvalid: true},
		{name: "missing_on_host_with_image", path: "/kajiya-test-missing", image: "docker://image"},
		// executeCommand refuses such an action with an error of its own.
		{name: "missing_on_host_without_host_fs", noHostFS: true, path: "/kajiya-test-missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Check the path of an action in an executor configured as the
			// case says.
			e := &Executor{nsjailPath: "/usr/bin/nsjail", allowHostFS: !tc.noHostFS}
			if tc.noNsjail {
				e.nsjailPath = ""
			}
			err := e.checkInputRootAbsolutePath(&model.Action{InputRootAbsolutePath: tc.path, ContainerImage: tc.image})

			// Check that it was rejected as an invalid action, or accepted.
			_, invalid := errors.AsType[*model.InvalidActionError](err)
			if err != nil && !invalid {
				t.Fatalf("checkInputRootAbsolutePath(%q) = %v, want nil or an *InvalidActionError", tc.path, err)
			}
			if got, want := invalid, tc.wantInvalid; got != want {
				t.Errorf("checkInputRootAbsolutePath(%q) = %v, want an *InvalidActionError: %t", tc.path, err, want)
			}
		})
	}
}

// TestCreateMountPoints checks that createMountPoints creates the
// directories that the mount points need and the image lacks in the layer,
// gives the layer's directories the attributes that the image's would have,
// and leaves the image unchanged.
func TestCreateMountPoints(t *testing.T) {
	// Create an image with a directory a/, with modes and modification
	// times of their own.
	image := t.TempDir()
	rootTime := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	aTime := time.Date(2021, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Mkdir(filepath.Join(image, "a"), 0o750); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	for _, dir := range []struct {
		path  string
		mode  fs.FileMode
		mtime time.Time
	}{
		{path: filepath.Join(image, "a"), mode: 0o750, mtime: aTime},
		{path: image, mode: 0o751, mtime: rootTime},
	} {
		if err := os.Chmod(dir.path, dir.mode); err != nil {
			t.Fatalf("Chmod: %v", err)
		}
		if err := os.Chtimes(dir.path, dir.mtime, dir.mtime); err != nil {
			t.Fatalf("Chtimes: %v", err)
		}
	}

	// Create the mount points: the root and a/ exist in the image, and
	// a/b/c and new are missing.
	layer := filepath.Join(t.TempDir(), "layer")
	created, err := createMountPoints(layer, image, []string{"/", "/a", "/a/b/c", "/new"})
	if err != nil {
		t.Fatalf("createMountPoints: %v", err)
	}
	if !created {
		t.Fatalf("createMountPoints reported that it created nothing")
	}

	// Check the directories of the layer and their attributes.
	type attrs struct {
		mode  fs.FileMode
		mtime time.Time
	}
	want := map[string]attrs{
		".":     {mode: 0o751, mtime: rootTime},
		"a":     {mode: 0o750, mtime: aTime},
		"a/b":   {mode: 0o755, mtime: aTime},
		"a/b/c": {mode: 0o755, mtime: aTime},
		"new":   {mode: 0o755, mtime: rootTime},
	}
	got := map[string]attrs{}
	err = filepath.WalkDir(layer, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(layer, p)
		if err != nil {
			return err
		}
		got[filepath.ToSlash(rel)] = attrs{mode: fi.Mode() &^ fs.ModeDir, mtime: fi.ModTime().UTC()}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir: %v", err)
	}
	for p, w := range want {
		if g, ok := got[p]; !ok || g != w {
			t.Errorf("layer directory %q = %+v (present: %t), want %+v", p, g, ok, w)
		}
	}
	for p := range got {
		if _, ok := want[p]; !ok {
			t.Errorf("layer has unexpected entry %q", p)
		}
	}

	// Check that the image still has only a/.
	if got, want := readDirNames(t, image), []string{"a"}; !slices.Equal(got, want) {
		t.Errorf("image entries = %q, want %q", got, want)
	}
	if got := readDirNames(t, filepath.Join(image, "a")); len(got) != 0 {
		t.Errorf("image directory a has entries %q, want none", got)
	}
}

// TestCreateMountPointsCreatesNothingForCompleteImage checks that
// createMountPoints doesn't create the layer if the image has every mount
// point.
func TestCreateMountPointsCreatesNothingForCompleteImage(t *testing.T) {
	// Create an image that has the mount point.
	image := t.TempDir()
	if err := os.MkdirAll(filepath.Join(image, "a", "b"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	// Check that createMountPoints creates nothing.
	layer := filepath.Join(t.TempDir(), "layer")
	created, err := createMountPoints(layer, image, []string{"/", "/a/b"})
	if err != nil {
		t.Fatalf("createMountPoints: %v", err)
	}
	if created {
		t.Errorf("createMountPoints reported that it created the layer")
	}
	if _, err := os.Lstat(layer); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Lstat(layer) error = %v, want fs.ErrNotExist", err)
	}
}

// TestCreateMountPointsRejectsNonDirectories checks that createMountPoints
// rejects a mount point that leads through a relative symlink, an absolute
// symlink, or a file in the image as an *model.InvalidActionError, without
// creating the layer or changing the image or the target of the symlink.
func TestCreateMountPointsRejectsNonDirectories(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mountPoint string
		// setup creates the image's entries. outside is an empty
		// directory outside the image.
		setup func(t *testing.T, image, outside string)
	}{
		{
			name:       "relative_symlink",
			mountPoint: "/build/work",
			setup: func(t *testing.T, image, _ string) {
				mkdirTest(t, filepath.Join(image, "srv", "build"))
				symlinkTest(t, "srv/build", filepath.Join(image, "build"))
			},
		},
		{
			name:       "relative_symlink_to_mount_point",
			mountPoint: "/build/work",
			setup: func(t *testing.T, image, _ string) {
				mkdirTest(t, filepath.Join(image, "srv", "build", "work"))
				symlinkTest(t, "srv/build", filepath.Join(image, "build"))
			},
		},
		{
			name:       "symlink_at_mount_point",
			mountPoint: "/build",
			setup: func(t *testing.T, image, _ string) {
				mkdirTest(t, filepath.Join(image, "srv", "build"))
				symlinkTest(t, "srv/build", filepath.Join(image, "build"))
			},
		},
		{
			name:       "absolute_symlink",
			mountPoint: "/build/work",
			setup: func(t *testing.T, image, outside string) {
				symlinkTest(t, outside, filepath.Join(image, "build"))
			},
		},
		{
			name:       "file",
			mountPoint: "/build/work",
			setup: func(t *testing.T, image, _ string) {
				if err := os.WriteFile(filepath.Join(image, "build"), nil, 0o644); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Create the image and the directory outside it.
			image := t.TempDir()
			outside := t.TempDir()
			tc.setup(t, image, outside)
			before := listTestTree(t, image)

			// Create the mount points, one of which the image lacks.
			layer := filepath.Join(t.TempDir(), "layer")
			created, err := createMountPoints(layer, image, []string{tc.mountPoint, "/tmp"})

			// Check that the mount point was rejected and that nothing
			// changed.
			if _, ok := errors.AsType[*model.InvalidActionError](err); !ok {
				t.Errorf("createMountPoints(%q) = %v, want an *InvalidActionError", tc.mountPoint, err)
			}
			if created {
				t.Errorf("createMountPoints reported that it created the layer")
			}
			if _, err := os.Lstat(layer); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("Lstat(layer) error = %v, want fs.ErrNotExist", err)
			}
			if got := listTestTree(t, image); !slices.Equal(got, before) {
				t.Errorf("image changed from %q to %q", before, got)
			}
			if got := readDirNames(t, outside); len(got) != 0 {
				t.Errorf("directory outside the image has entries %q, want none", got)
			}
		})
	}
}

// TestCheckHostDir checks that checkHostDir accepts a directory that no
// symlink leads to, and rejects a path that is missing, is or leads through
// a file, or leads through a relative or an absolute symlink.
func TestCheckHostDir(t *testing.T) {
	// Create a host root with a directory, a file, and symlinks to
	// directories, such as a merged-usr host's /bin.
	root := t.TempDir()
	mkdirTest(t, filepath.Join(root, "usr", "bin"))
	if err := os.WriteFile(filepath.Join(root, "file"), nil, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	symlinkTest(t, "usr/bin", filepath.Join(root, "bin"))
	symlinkTest(t, filepath.Join(root, "usr"), filepath.Join(root, "abs"))

	// Check each path against that host root.
	for _, tc := range []struct {
		name    string
		path    string
		wantErr bool
	}{
		{name: "directory", path: "/usr/bin"},
		{name: "missing", path: "/usr/missing", wantErr: true},
		{name: "file", path: "/file", wantErr: true},
		{name: "below_file", path: "/file/x", wantErr: true},
		{name: "relative_symlink", path: "/bin", wantErr: true},
		{name: "through_absolute_symlink", path: "/abs/bin", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkHostDir(root, tc.path)
			if got, want := err != nil, tc.wantErr; got != want {
				t.Errorf("checkHostDir(%q) = %v, want an error: %t", tc.path, err, want)
			}
		})
	}
}

// TestExecuteRejectsImageSymlinkToInputRoot checks that Execute rejects an
// action whose InputRootAbsolutePath leads through a symlink in its
// container image with an error that wraps an *model.InvalidActionError,
// and leaves the image unchanged.
func TestExecuteRejectsImageSymlinkToInputRoot(t *testing.T) {
	skipUnlessNsjailWorks(t)

	// Create an executor without access to the host's file system.
	cas, err := blobstore.New(t.Context(), filepath.Join(t.TempDir(), "cas"))
	if err != nil {
		t.Fatalf("blobstore.New: %v", err)
	}
	executor, err := New(filepath.Join(t.TempDir(), "exec"), cas, Files, false, false, false, time.Minute, 0)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if err := executor.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	// Put an image with a symlink build -> srv/build where FetchImage
	// finds it without running docker, which it still requires a path for.
	hash := strings.Repeat("ab", 32)
	imageDir := filepath.Join(executor.images.baseDir, hash)
	for _, dir := range []string{"bin", "dev", "proc", "srv/build", "tmp"} {
		mkdirTest(t, filepath.Join(imageDir, dir))
	}
	symlinkTest(t, "srv/build", filepath.Join(imageDir, "build"))
	executor.images.dockerPath = "docker"
	before := listTestTree(t, imageDir)

	// Run an action with the input root at /build/work.
	action := putImageTestAction(t, cas, "docker://kajiya.test/image@sha256:"+hash, "/build/work")
	_, err = executor.Execute(action)

	// Check that it was rejected and that the image is unchanged.
	if _, ok := errors.AsType[*model.InvalidActionError](err); !ok {
		t.Errorf("Execute = %v, want an error that wraps an *InvalidActionError", err)
	}
	if got := listTestTree(t, imageDir); !slices.Equal(got, before) {
		t.Errorf("image changed from %q to %q", before, got)
	}
}

// TestExecuteKeepsContainerImageUnchanged verifies that InputRootAbsolutePath
// works across every sandbox strategy without modifying the shared container image.
func TestExecuteKeepsContainerImageUnchanged(t *testing.T) {
	skipUnlessNsjailWorks(t)

	// Build a program that prints its working directory without needing a
	// C library, which the test images don't have.
	pwd := buildStaticPwd(t)

	for _, image := range []struct {
		name string
		dirs []string
	}{
		{name: "image_lacks_mount_points", dirs: []string{"bin", "dev", "proc"}},
		{name: "image_has_mount_points", dirs: []string{"bin", "build/work", "dev", "proc", "tmp"}},
	} {
		t.Run(image.name, func(t *testing.T) {
			for _, strategy := range []struct {
				name string
				s    SandboxStrategy
			}{
				{name: "files", s: Files},
				{name: "overlayfs", s: OverlayFS},
				{name: "nested_overlayfs", s: NestedOverlayFS},
				{name: "fusefs", s: FuseFS},
			} {
				t.Run(strategy.name, func(t *testing.T) {
					// Skip FuseFS unless FUSE works here.
					if strategy.s == FuseFS {
						skipUnlessFuseWorks(t)
					}

					// Create an executor without access to the host's
					// file system.
					cas, err := blobstore.New(t.Context(), filepath.Join(t.TempDir(), "cas"))
					if err != nil {
						t.Fatalf("blobstore.New: %v", err)
					}
					executor, err := New(filepath.Join(t.TempDir(), "exec"), cas, strategy.s, false, false, false, time.Minute, 0)
					if err != nil {
						t.Fatalf("New: %v", err)
					}
					t.Cleanup(func() {
						if err := executor.Close(); err != nil {
							t.Errorf("Close: %v", err)
						}
					})

					// Put the image where FetchImage finds it without
					// running docker, which it still requires a path for.
					hash := strings.Repeat("ab", 32)
					imageDir := filepath.Join(executor.images.baseDir, hash)
					for _, dir := range image.dirs {
						if err := os.MkdirAll(filepath.Join(imageDir, dir), 0o755); err != nil {
							t.Fatalf("MkdirAll: %v", err)
						}
					}
					if err := os.WriteFile(filepath.Join(imageDir, "bin", "pwd"), pwd, 0o755); err != nil {
						t.Fatalf("WriteFile: %v", err)
					}
					executor.images.dockerPath = "docker"
					before := listTestTree(t, imageDir)

					// Run /bin/pwd from the image with the input root at
					// /build/work.
					action := putImageTestAction(t, cas, "docker://kajiya.test/image@sha256:"+hash, "/build/work")
					ar, err := executor.Execute(action)
					if err != nil {
						t.Fatalf("Execute: %v", err)
					}
					if ar.ExitCode != 0 {
						t.Fatalf("action exited with code %d, stderr: %s", ar.ExitCode, readTestBlob(t, cas, ar.StderrDigest))
					}

					// Check its working directory, the image, and that no
					// layer of mount points is left behind.
					if got, want := readTestBlob(t, cas, ar.StdoutDigest), "/build/work\n"; got != want {
						t.Errorf("working directory = %q, want %q", got, want)
					}
					if got := listTestTree(t, imageDir); !slices.Equal(got, before) {
						t.Errorf("image changed from %q to %q", before, got)
					}
					if got := readDirNames(t, executor.sandboxBase); len(got) != 0 {
						t.Errorf("sandbox directory has entries %q after Execute, want none", got)
					}
				})
			}
		})
	}
}

// buildStaticPwd builds a statically linked program that prints its working
// directory, and returns its content. It skips the test if the go command
// isn't in PATH.
func buildStaticPwd(t *testing.T) []byte {
	t.Helper()
	return buildStaticProgram(t, `package main

import "os"

func main() {
	wd, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	os.Stdout.WriteString(wd + "\n")
}
`)
}

// buildStaticProgram builds source, the Go source of a main package that
// imports only the standard library, into a statically linked program, and
// returns its content. It skips the test if the go command isn't in PATH.
func buildStaticProgram(t *testing.T, source string) []byte {
	t.Helper()

	// Find the go command, which go test puts in PATH.
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go not found in PATH")
	}

	// Write the program outside of any module.
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte(source), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Build it without cgo, which makes it static.
	out := filepath.Join(dir, "main")
	cmd := exec.Command(goTool, "build", "-o", out, src)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOFLAGS=", "GOWORK=off")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, output)
	}
	program, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	return program
}

// putImageTestAction stores an action that runs /bin/pwd in the container
// image with an empty input root at inputRoot in cas, and loads it.
func putImageTestAction(t *testing.T, cas *blobstore.ContentAddressableStorage, image, inputRoot string) *model.Action {
	t.Helper()

	// Store the command and the action. Platform properties are sorted by
	// name.
	actionDigest, err := digest.SHA256.FromProto(putTestMessage(t, cas, &repb.Action{
		CommandDigest:   putTestMessage(t, cas, &repb.Command{Arguments: []string{"/bin/pwd"}}),
		InputRootDigest: putTestMessage(t, cas, &repb.Directory{}),
		Platform: &repb.Platform{Properties: []*repb.Platform_Property{
			{Name: "InputRootAbsolutePath", Value: inputRoot},
			{Name: "container-image", Value: image},
		}},
	}))
	if err != nil {
		t.Fatalf("FromProto: %v", err)
	}

	// Load the action.
	action, err := model.LoadAction(digest.SHA256, actionDigest, cas)
	if err != nil {
		t.Fatalf("model.LoadAction: %v", err)
	}
	return action
}

// listTestTree returns the slash-separated paths of everything below dir,
// sorted.
func listTestTree(t *testing.T, dir string) []string {
	t.Helper()
	var paths []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		paths = append(paths, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir: %v", err)
	}
	return paths
}

// readDirNames returns the names of the entries of dir, sorted.
func readDirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// mkdirTest creates dir and its missing parents.
func mkdirTest(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
}

// symlinkTest creates a symlink at link that points to target.
func symlinkTest(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
}
