// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build linux

package mmapfile

import "golang.org/x/sys/unix"

// hugePageSize is the standard 2 MiB transparent huge page size on Linux.
const hugePageSize = 2 << 20

// adviseHugePages asks the kernel to back data with transparent huge pages,
// even where they are only enabled for regions that ask for them. Mappings
// smaller than hugePageSize are skipped so touching a few pages does not
// trigger hugepage promotion across merged VMAs.
func adviseHugePages(data []byte) {
	if len(data) < hugePageSize {
		return
	}
	_ = unix.Madvise(data, unix.MADV_HUGEPAGE)
}
