// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build !darwin && !windows

package fileio

import (
	"io"
	"os"
)

// clone implements Clone with io.Copy, which uses copy_file_range on Linux.
// That reflinks the file on XFS and btrfs and copies its bytes elsewhere.
func clone(source, destination string) (err error) {
	src, err := os.Open(source)
	if err != nil {
		return err
	}
	defer src.Close()
	fi, err := src.Stat()
	if err != nil {
		return err
	}
	dst, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		dst.Close()
		if err != nil {
			os.Remove(destination)
		}
	}()

	// Copy the content, then set the mode on the file, which the umask
	// doesn't affect.
	if _, err := io.Copy(dst, src); err != nil {
		return err
	}
	if err := dst.Chmod(fi.Mode().Perm()); err != nil {
		return err
	}
	return dst.Close()
}

// checkClones implements CheckClones. Only Windows checks.
func checkClones(dir string) error {
	return nil
}
