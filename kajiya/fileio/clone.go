// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package fileio

// Clone creates destination, which must not exist, with the content and mode
// of the regular file source. The new file has its own inode, but shares its
// data with source where the file system can, such as on APFS, ReFS, XFS and
// btrfs.
func Clone(source, destination string) error {
	return clone(source, destination)
}

// CheckClones returns an error if Kajiya can't rely on Clone to share data in
// dir. Only Windows checks: dir must be on a volume that can clone files, such
// as a Dev Drive, and Windows must be build 26100 or later, whose CopyFileW
// clones files by itself.
func CheckClones(dir string) error {
	return checkClones(dir)
}
