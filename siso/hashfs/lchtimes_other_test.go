// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build !unix

package hashfs_test

import (
	"os"
	"time"
)

func lchtimes(path string, mtime time.Time) error {
	return os.Chtimes(path, mtime, mtime)
}
