// Copyright 2025 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution/model"
	"go.chromium.org/build/kajiya/fileio"
)

// MaterializeDirectory materializes the input directory d into the empty
// directory at the given path, and creates the parent directories of outputs,
// which are named relative to path. The input files are hardlinks of CAS
// files, so the caller must keep actions from changing them, as an overlay
// does.
func MaterializeDirectory(cas *blobstore.ContentAddressableStorage, fn digest.Function, path string, d *model.KajiyaDirectory, outputs []model.KajiyaOutput) error {
	return materializeDirectory(cas, fn, path, d, outputs, os.Link)
}

// copyDirectory is like MaterializeDirectory, but gives every input file its
// own inode, so that an action can change its inputs without changing the CAS.
func copyDirectory(cas *blobstore.ContentAddressableStorage, fn digest.Function, path string, d *model.KajiyaDirectory, outputs []model.KajiyaOutput) error {
	return materializeDirectory(cas, fn, path, d, outputs, fileio.Clone)
}

// materializeDirectory implements MaterializeDirectory and copyDirectory. It
// calls place to put each input file into the directory.
func materializeDirectory(cas *blobstore.ContentAddressableStorage, fn digest.Function, path string, d *model.KajiyaDirectory, outputs []model.KajiyaOutput, place func(source, destination string) error) error {
	// Materialize all regular input files into the directory.
	for _, f := range d.Files {
		filePath := filepath.Join(path, f.Name)
		if err := materializeFile(cas, fn, filePath, f, place); err != nil {
			return err
		}
	}

	// Create all symlinks.
	for _, sl := range d.Symlinks {
		slPath := filepath.Join(path, sl.Name)
		if err := os.Symlink(sl.Target, slPath); err != nil {
			return fmt.Errorf("failed to create input symlink: %w", err)
		}
	}

	// Create all subdirectories.
	for _, sd := range d.Dirs {
		if err := os.Mkdir(filepath.Join(path, sd), 0755); err != nil {
			return fmt.Errorf("failed to create input directory: %w", err)
		}
	}

	// Create the parent directories of the outputs, if any.
	if len(outputs) > 0 {
		if err := CreateOutputDirectories(path, outputs); err != nil {
			return err
		}
	}

	// Finally, make the directory 0755. It may have any initial mode, such as
	// 0700 for a directory from the tree repository.
	if err := os.Chmod(path, 0755); err != nil {
		return fmt.Errorf("failed to set mode: %w", err)
	}

	return nil
}

// CreateOutputDirectories creates the parent directories of outputs under
// path. The outputs are named relative to path.
func CreateOutputDirectories(path string, outputs []model.KajiyaOutput) error {
	seen := map[string]bool{".": true}
	for _, output := range outputs {
		outputDir := filepath.Dir(output.Name)
		if _, ok := seen[outputDir]; ok {
			continue
		}
		// Create all parent directories.
		parts := strings.Split(filepath.ToSlash(outputDir), "/")
		dirName := ""
		for _, part := range parts {
			dirName = filepath.Join(dirName, part)
			if _, ok := seen[dirName]; ok {
				continue
			}
			if err := os.Mkdir(filepath.Join(path, dirName), 0755); err != nil {
				return fmt.Errorf("failed to create output directory: %w", err)
			}
			seen[dirName] = true
		}
	}
	return nil
}

// MaterializeFile links the file f from the CAS to filePath with f's mode.
func MaterializeFile(cas *blobstore.ContentAddressableStorage, fn digest.Function, filePath string, f model.KajiyaFile) error {
	return materializeFile(cas, fn, filePath, f, os.Link)
}

// materializeFile puts the file f from the CAS at filePath with f's mode. It
// calls place with a CAS file that has the mode.
func materializeFile(cas *blobstore.ContentAddressableStorage, fn digest.Function, filePath string, f model.KajiyaFile, place func(source, destination string) error) error {
	// Find a CAS file with the mode and place it.
	src, err := cas.InputPath(fn, f.Digest, f.Executable)
	if err != nil {
		return fmt.Errorf("failed to find file in CAS: %w", err)
	}
	if err := place(src, filePath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if _, statErr := os.Lstat(src); errors.Is(statErr, fs.ErrNotExist) {
				err = &blobstore.MissingBlobsError{Fn: fn, Blobs: []digest.Digest{f.Digest}}
			}
		}
		return fmt.Errorf("failed to materialize file from CAS: %w", err)
	}
	return nil
}
