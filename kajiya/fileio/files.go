// Copyright 2024 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package fileio provides file operations that are used in various places in
// Kajiya.
package fileio

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// WriteFile writes data to a file named by filename with mode perm by first
// writing to a temporary file in the same directory, then renaming it to the
// final name.
func WriteFile(filename string, data []byte, perm fs.FileMode) error {
	fileClosed := false
	f, err := os.CreateTemp(filepath.Dir(filename), "tmp_")
	if err != nil {
		return err
	}

	// Best effort cleanup in case something goes wrong.
	defer func() {
		if err != nil {
			if !fileClosed {
				if err := f.Close(); err != nil {
					fmt.Printf("Failed to close temporary file %q: %v\n", f.Name(), err)
				}
			}
			if err := os.Remove(f.Name()); err != nil {
				fmt.Printf("Failed to remove temporary file %q: %v\n", f.Name(), err)
			}
		}
	}()

	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Chmod(perm); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	fileClosed = true
	if err = os.Rename(f.Name(), filename); err != nil {
		return err
	}

	return nil
}
