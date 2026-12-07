// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package fileio

import "os"

// LinkCount reports false on Windows, where os.FileInfo doesn't hold the
// number of directory entries that share an inode.
func LinkCount(fi os.FileInfo) (uint64, bool) {
	return 0, false
}
