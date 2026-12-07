// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build !linux

package localexec

import "io/fs"

// isOverlayWhiteout reports whether fi is a Linux overlayfs whiteout entry;
// overlayfs is Linux-only, so it always returns false on other platforms.
func isOverlayWhiteout(fs.FileInfo) bool {
	return false
}
