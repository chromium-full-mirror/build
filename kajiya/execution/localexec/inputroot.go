// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"go.chromium.org/build/kajiya/execution/model"
)

// systemMountPoints lists the directories at which nsjail mounts file systems
// after the input root: buildNsjailConfig mounts tmpfs at /dev and /tmp, and
// nsjail mounts procfs at /proc by default. Each hides an input root mounted
// at or below it, and the action's root file system needs a directory at
// each.
var systemMountPoints = []string{"/dev", "/proc", "/tmp"}

// checkInputRootAbsolutePath returns an *model.InvalidActionError if the
// sandbox can't mount the input root of action at its InputRootAbsolutePath.
func (e *Executor) checkInputRootAbsolutePath(action *model.Action) error {
	p := action.InputRootAbsolutePath
	if p == "" {
		return nil
	}

	// Without nsjail, the action runs in its sandbox directory on the host.
	if e.nsjailPath == "" {
		return model.InvalidActionErrorf("platform property InputRootAbsolutePath %q is unsupported on %s, where actions run without nsjail", p, runtime.GOOS)
	}

	// Require an absolute, clean POSIX path for the Linux sandbox.
	if !path.IsAbs(p) {
		return model.InvalidActionErrorf("platform property InputRootAbsolutePath must be an absolute path, got %q", p)
	}
	if p != path.Clean(p) {
		return model.InvalidActionErrorf("platform property InputRootAbsolutePath must be a clean path, wanted %q, got %q", path.Clean(p), p)
	}

	// Reject the root directory. The input root would replace the whole
	// root file system, and the sandbox's own mount points would land in it
	// among the action's outputs.
	if p == "/" {
		return model.InvalidActionErrorf("platform property InputRootAbsolutePath must not be %q", p)
	}

	// Reject a path that a later mount would hide.
	for _, mp := range systemMountPoints {
		if p == mp || strings.HasPrefix(p, mp+"/") {
			return model.InvalidActionErrorf("platform property InputRootAbsolutePath %q is hidden by the sandbox's mount at %s", p, mp)
		}
	}

	// Reject a path that the host's root file system lacks, or that a
	// symlink leads to, if the action runs on it. nsjail would have to
	// create a missing mount point on the host, which fails where Kajiya's
	// user can't write and changes the host elsewhere.
	if action.ContainerImage == "" && e.allowHostFS {
		if err := checkHostDir("/", p); err != nil {
			return model.InvalidActionErrorf("platform property InputRootAbsolutePath %q must be a directory on the host for an action without a container image: %v", p, err)
		}
	}
	return nil
}

// checkHostDir returns an error unless p, an absolute, clean,
// slash-separated path, names a directory below root that no symlink leads
// to. nsjail follows a symlink on the way to a mount point. The action would
// then find its input root at the link's target instead of p, where it hides
// whatever the host has, such as /usr/bin for a merged-usr host's /bin.
func checkHostDir(root, p string) error {
	names := pathNames(p)
	n, err := existingDirs(root, names)
	if err != nil {
		return err
	}
	if n < len(names) {
		return fmt.Errorf("/%s doesn't exist", path.Join(names[:n+1]...))
	}
	return nil
}

// pathNames splits p, an absolute, clean, slash-separated path, into its
// names. "/" has none.
func pathNames(p string) []string {
	if p == "/" {
		return nil
	}
	return strings.Split(strings.TrimPrefix(p, "/"), "/")
}

// nonDirError reports a symlink or another non-directory on the way to a
// mount point.
type nonDirError struct {
	// path is the absolute, slash-separated path of the entry, as the
	// sandbox sees it.
	path string
	mode fs.FileMode
}

// Error describes the entry at e.path.
func (e *nonDirError) Error() string {
	if e.mode&fs.ModeSymlink != 0 {
		return e.path + " is a symlink"
	}
	return e.path + " is not a directory"
}

// existingDirs returns how many of names, the names of a path below root
// from the top, exist below root, without following symlinks. It returns a
// *nonDirError for the first of them that exists but is a symlink or
// another non-directory.
func existingDirs(root string, names []string) (int, error) {
	for i := range names {
		fi, err := os.Lstat(filepath.Join(root, filepath.Join(names[:i+1]...)))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return i, nil
		case err != nil:
			return 0, err
		case !fi.IsDir():
			return 0, &nonDirError{path: "/" + path.Join(names[:i+1]...), mode: fi.Mode()}
		}
	}
	return len(names), nil
}

// createMountPoints populates layerDir with any mountPoints missing from
// imageDir (matching image modes/mtimes where present) for an overlay root,
// returning *model.InvalidActionError if any path traverses a non-directory.
func createMountPoints(layerDir, imageDir string, mountPoints []string) (bool, error) {
	// Map each directory that the layer needs to the image directory whose
	// attributes it gets, both relative and slash-separated.
	dirs := map[string]string{}
	for _, mp := range mountPoints {
		// Follow mp down the image to the first name that the image lacks.
		names := pathNames(mp)
		n, err := existingDirs(imageDir, names)
		if nd, ok := errors.AsType[*nonDirError](err); ok {
			return false, model.InvalidActionErrorf("container image can't hold the mount point %s: %v", mp, nd)
		}
		if err != nil {
			return false, err
		}
		if n == len(names) {
			continue
		}

		// Recreate the image's directories down to the first missing name,
		// and add the missing ones below them.
		parent := path.Join(append([]string{"."}, names[:n]...)...)
		for d := parent; d != "."; d = path.Dir(d) {
			dirs[d] = d
		}
		dirs["."] = "."
		missing := parent
		for _, name := range names[n:] {
			missing = path.Join(missing, name)
			dirs[missing] = parent
		}
	}
	if len(dirs) == 0 {
		return false, nil
	}

	// Create the directories, then give them their attributes, deepest
	// first: creating a directory changes its parent's modification time,
	// and the image's mode may deny Kajiya access to a parent.
	for d := range dirs {
		if err := os.MkdirAll(filepath.Join(layerDir, filepath.FromSlash(d)), 0755); err != nil {
			return true, err
		}
	}
	depth := func(d string) int {
		if d == "." {
			return -1
		}
		return strings.Count(d, "/")
	}
	sorted := slices.SortedFunc(maps.Keys(dirs), func(a, b string) int { return depth(b) - depth(a) })
	for _, d := range sorted {
		from := dirs[d]
		fi, err := os.Stat(filepath.Join(imageDir, filepath.FromSlash(from)))
		if err != nil {
			return true, err
		}
		mode := fs.FileMode(0755)
		if d == from {
			mode = fi.Mode()
		}
		layerPath := filepath.Join(layerDir, filepath.FromSlash(d))
		if err := os.Chmod(layerPath, mode); err != nil {
			return true, err
		}
		if err := os.Chtimes(layerPath, fi.ModTime(), fi.ModTime()); err != nil {
			return true, err
		}
	}
	return true, nil
}
