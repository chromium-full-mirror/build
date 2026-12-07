// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build linux

package localexec

import (
	"log/slog"

	"golang.org/x/sys/unix"
)

// targetStackLimit is the soft RLIMIT_STACK ensureArgvLimit targets. Linux
// caps exec argv+env at RLIMIT_STACK/4 (up to 6 MiB), so 32 MiB allows the
// full 6 MiB while keeping per-thread default stack reservations bounded.
const targetStackLimit = 32 << 20

// ensureArgvLimit raises the process's soft RLIMIT_STACK up to
// targetStackLimit (capped at the hard limit and never lowered) so inherited
// action executions fit large argument lists.
func ensureArgvLimit() {
	// Read the current limits.
	var lim unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_STACK, &lim); err != nil {
		slog.Warn("could not read RLIMIT_STACK; very large link actions may fail with E2BIG", "error", err)
		return
	}

	// Raise the soft limit, but never above the hard limit. An unlimited hard
	// limit is RLIM_INFINITY, the largest uint64, which leaves the target
	// unchanged.
	target := min(lim.Max, uint64(targetStackLimit))
	if lim.Cur >= target {
		return
	}
	newLim := lim
	newLim.Cur = target
	if err := unix.Setrlimit(unix.RLIMIT_STACK, &newLim); err != nil {
		slog.Warn("could not raise RLIMIT_STACK; very large link actions may fail with E2BIG",
			"error", err, "current", lim.Cur, "target", target)
	}
}
