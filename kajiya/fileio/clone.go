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
