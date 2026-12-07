// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"log/slog"
	"syscall"
)

// maxOpenFileSoftLimit caps the soft RLIMIT_NOFILE inherited by child actions
// so huge hard limits (such as 2^30-8 under systemd/Docker) do not stall tools
// that close every FD up to rlim_cur.
const maxOpenFileSoftLimit uint64 = 512 * 1024

// targetOpenFileSoftLimit returns the soft RLIMIT_NOFILE to apply for lim and
// whether Setrlimit should be called. Go raises a lower soft limit to Max-1 at
// startup (restoring the original limit in children), so Cur >= Max means Go
// left it untouched and children already inherit it.
func targetOpenFileSoftLimit(lim syscall.Rlimit) (uint64, bool) {
	if lim.Cur >= lim.Max {
		return 0, false
	}
	return min(lim.Max, maxOpenFileSoftLimit), true
}

// raiseOpenFileLimit sets soft RLIMIT_NOFILE via syscall.Setrlimit (capped at
// maxOpenFileSoftLimit) so child actions inherit a raised limit instead of
// Go's restored startup soft limit. Failures only log a warning.
func raiseOpenFileLimit() {
	// Read the current limits.
	var lim syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
		slog.Warn("could not read RLIMIT_NOFILE", "error", err)
		return
	}

	// Raise the soft limit up to min(hard, maxOpenFileSoftLimit) if Go raised
	// it from a lower startup value.
	target, ok := targetOpenFileSoftLimit(lim)
	if !ok {
		return
	}
	lim.Cur = target
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
		slog.Warn("could not raise RLIMIT_NOFILE for actions", "error", err, "target", target, "hard", lim.Max)
		return
	}
	slog.Info("raised the open-file limit for actions", "limit", target)
}
