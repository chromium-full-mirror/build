// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build unix

package localexec

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestAddMountPointsToImageCreatesMissingDirectories checks that
// addMountPointsToImage creates every well-known mount point and a mount
// point with a missing parent in an empty image, with mode 0755 whatever
// the umask.
func TestAddMountPointsToImageCreatesMissingDirectories(t *testing.T) {
	// Deny everything but the owner through the umask, which no test of
	// this package runs in parallel with.
	oldUmask := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(oldUmask) })

	// Add the mount points to an empty image.
	image := t.TempDir()
	mountPoints := append(slices.Clone(wellKnownMountPoints), "/build/work")
	if err := addMountPointsToImage(image, mountPoints); err != nil {
		t.Fatalf("addMountPointsToImage: %v", err)
	}

	// Check that the image has exactly those directories, with mode 0755.
	wantEntries := []string{".", "build", "build/work", "dev", "mnt", "proc", "tmp"}
	if got := listTestTree(t, image); !slices.Equal(got, wantEntries) {
		t.Errorf("image entries = %q, want %q", got, wantEntries)
	}
	for _, p := range wantEntries[1:] {
		fi, err := os.Lstat(filepath.Join(image, p))
		if err != nil {
			t.Fatalf("Lstat: %v", err)
		}
		if got, want := fi.Mode(), fs.ModeDir|0o755; got != want {
			t.Errorf("mode of %s = %v, want %v", p, got, want)
		}
	}
}

// TestAddMountPointsToImageKeepsExistingEntries checks that
// addMountPointsToImage leaves an existing directory at a mount point, a
// symlink or a file at or above one, and the target of the symlink
// unchanged, and still creates the next mount point.
func TestAddMountPointsToImageKeepsExistingEntries(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mountPoint string
		// setup creates the image's entries. outside is an empty
		// directory outside the image.
		setup func(t *testing.T, image, outside string)
	}{
		{
			name:       "directory",
			mountPoint: "/tmp",
			setup: func(t *testing.T, image, _ string) {
				dir := filepath.Join(image, "tmp")
				mkdirTest(t, dir)
				if err := os.Chmod(dir, fs.ModeSticky|0o777); err != nil {
					t.Fatalf("Chmod: %v", err)
				}
				mtime := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
				if err := os.Chtimes(dir, mtime, mtime); err != nil {
					t.Fatalf("Chtimes: %v", err)
				}
			},
		},
		{
			name:       "relative_symlink",
			mountPoint: "/tmp",
			setup: func(t *testing.T, image, _ string) {
				mkdirTest(t, filepath.Join(image, "var", "tmp"))
				symlinkTest(t, "var/tmp", filepath.Join(image, "tmp"))
			},
		},
		{
			name:       "absolute_symlink",
			mountPoint: "/tmp",
			setup: func(t *testing.T, image, outside string) {
				symlinkTest(t, outside, filepath.Join(image, "tmp"))
			},
		},
		{
			name:       "dangling_symlink",
			mountPoint: "/tmp",
			setup: func(t *testing.T, image, outside string) {
				symlinkTest(t, filepath.Join(outside, "missing"), filepath.Join(image, "tmp"))
			},
		},
		{
			name:       "file",
			mountPoint: "/mnt",
			setup: func(t *testing.T, image, _ string) {
				if err := os.WriteFile(filepath.Join(image, "mnt"), []byte("content"), 0o644); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
			},
		},
		{
			name:       "symlink_parent",
			mountPoint: "/build/work",
			setup: func(t *testing.T, image, outside string) {
				symlinkTest(t, outside, filepath.Join(image, "build"))
			},
		},
		{
			name:       "file_parent",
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
			before := statTestTree(t, image)

			// Add the mount point and one that the image lacks.
			if err := addMountPointsToImage(image, []string{tc.mountPoint, "/new"}); err != nil {
				t.Fatalf("addMountPointsToImage: %v", err)
			}

			// Check that only the missing mount point was added, which
			// changes the modification time of the image root.
			after := statTestTree(t, image)
			fi, err := os.Lstat(filepath.Join(image, "new"))
			if err != nil {
				t.Fatalf("Lstat: %v", err)
			}
			if got, want := fi.Mode(), fs.ModeDir|0o755; got != want {
				t.Errorf("mode of new = %v, want %v", got, want)
			}
			delete(after, "new")
			delete(before, ".")
			delete(after, ".")
			if !maps.Equal(after, before) {
				t.Errorf("image entries changed from %q to %q", before, after)
			}
			if got := readDirNames(t, outside); len(got) != 0 {
				t.Errorf("directory outside the image has entries %q, want none", got)
			}
		})
	}
}

// TestFetchImageAddsMountPoints checks that FetchImage, given an image that
// lacks some of the well-known mount points, publishes it with them as
// directories with mode 0755, leaves its existing entries unchanged, and
// leaves no temporary directory behind.
func TestFetchImageAddsMountPoints(t *testing.T) {
	// Write the tar archive that docker exports for a container of the
	// image, which has /dev but no /mnt or /tmp, and /proc as a symlink.
	dockerDir := t.TempDir()
	hash := strings.Repeat("ab", 32)
	image := "kajiya.test/image@sha256:" + hash
	container := "kajiya-test-container"
	mtime := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	for _, hdr := range []*tar.Header{
		{Typeflag: tar.TypeDir, Name: "bin/", Mode: 0o755, ModTime: mtime},
		{Typeflag: tar.TypeDir, Name: "dev/", Mode: 0o755, ModTime: mtime},
		{Typeflag: tar.TypeSymlink, Name: "proc", Linkname: "/", ModTime: mtime},
	} {
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("WriteHeader: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	tarPath := filepath.Join(dockerDir, "image.tar")
	if err := os.WriteFile(tarPath, archive.Bytes(), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Write a fake docker that answers the commands with which FetchImage
	// creates a container of the image, exports it, and removes it.
	docker := filepath.Join(dockerDir, "docker")
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
"create %[1]s") echo %[2]s ;;
"export %[2]s") exec cat '%[3]s' ;;
"rm %[2]s") ;;
*) echo "unexpected docker command: $*" >&2; exit 1 ;;
esac
`, image, container, tarPath)
	if err := os.WriteFile(docker, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Fetch the image with the fake docker.
	baseDir := t.TempDir()
	r, err := NewImageRepository(baseDir)
	if err != nil {
		t.Fatalf("NewImageRepository: %v", err)
	}
	r.dockerPath = docker
	imageDir, err := r.FetchImage("docker://" + image)
	if err != nil {
		t.Fatalf("FetchImage: %v", err)
	}

	// Check that the published image has the missing mount points as
	// directories with mode 0755, its own /dev unchanged, and /proc still
	// a symlink.
	if got, want := imageDir, filepath.Join(baseDir, hash); got != want {
		t.Errorf("FetchImage = %q, want %q", got, want)
	}
	if got, want := listTestTree(t, imageDir), []string{".", "bin", "dev", "mnt", "proc", "tmp"}; !slices.Equal(got, want) {
		t.Errorf("image entries = %q, want %q", got, want)
	}
	for _, p := range []string{"dev", "mnt", "tmp"} {
		fi, err := os.Lstat(filepath.Join(imageDir, p))
		if err != nil {
			t.Fatalf("Lstat: %v", err)
		}
		if got, want := fi.Mode(), fs.ModeDir|0o755; got != want {
			t.Errorf("mode of %s = %v, want %v", p, got, want)
		}
		if p == "dev" && !fi.ModTime().Equal(mtime) {
			t.Errorf("modification time of dev = %v, want %v", fi.ModTime(), mtime)
		}
	}
	if got, err := os.Readlink(filepath.Join(imageDir, "proc")); err != nil || got != "/" {
		t.Errorf("Readlink(proc) = %q, %v, want %q", got, err, "/")
	}

	// Check that the base directory holds only the published image.
	if got, want := readDirNames(t, baseDir), []string{hash}; !slices.Equal(got, want) {
		t.Errorf("base directory entries = %q, want %q", got, want)
	}
}

// statTestTree returns the mode, modification time, and symlink target of
// everything below dir, including dir itself as ".", by slash-separated
// path, without following symlinks.
func statTestTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		target := ""
		if fi.Mode()&fs.ModeSymlink != 0 {
			if target, err = os.Readlink(p); err != nil {
				return err
			}
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		tree[filepath.ToSlash(rel)] = fmt.Sprintf("%v %s %q", fi.Mode(), fi.ModTime().UTC().Format(time.RFC3339Nano), target)
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir: %v", err)
	}
	return tree
}
