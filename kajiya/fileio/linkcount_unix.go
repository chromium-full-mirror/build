// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build !windows

package fileio

import (
	"os"
	"syscall"
)

// LinkCount returns the number of directory entries that share fi's inode. It
// reports false if fi doesn't hold the count.
func LinkCount(fi os.FileInfo) (uint64, bool) {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Nlink), true //nolint:unconvert // Nlink is narrower than uint64 on darwin.
	}
	return 0, false
}
