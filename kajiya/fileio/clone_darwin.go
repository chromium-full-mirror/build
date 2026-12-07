// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package fileio

import (
	"os"

	"golang.org/x/sys/unix"
)

// clone implements Clone with clonefile, which needs APFS.
func clone(source, destination string) error {
	if err := unix.Clonefile(source, destination, unix.CLONE_NOFOLLOW); err != nil {
		return &os.LinkError{Op: "clonefile", Old: source, New: destination, Err: err}
	}
	return nil
}

// checkClones implements CheckClones. Only Windows checks.
func checkClones(dir string) error {
	return nil
}
