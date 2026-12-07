// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"io/fs"
	"syscall"
)

// isOverlayWhiteout reports whether fi is a Linux overlayfs whiteout entry
// (a character device with major 0 and minor 0).
func isOverlayWhiteout(fi fs.FileInfo) bool {
	if fi.Mode()&(fs.ModeDevice|fs.ModeCharDevice) != fs.ModeDevice|fs.ModeCharDevice {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Rdev == 0
}
