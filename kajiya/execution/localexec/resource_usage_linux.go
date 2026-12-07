// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build linux

package localexec

import (
	"os"
	"syscall"

	"go.chromium.org/build/kajiya/execution/actionmetrics"
)

// processResourceUsage returns the wait4 resource usage of the exited process
// state, which covers the process and the descendants it waited for. It
// returns false if state is nil or carries no rusage.
//
//nolint:unconvert // The rusage counters are int32 on 32-bit platforms.
func processResourceUsage(state *os.ProcessState) (actionmetrics.ResourceUsage, bool) {
	// Find the rusage of state.
	if state == nil {
		return actionmetrics.ResourceUsage{}, false
	}
	usage, ok := state.SysUsage().(*syscall.Rusage)
	if !ok || usage == nil {
		return actionmetrics.ResourceUsage{}, false
	}

	// Convert the counters.
	return actionmetrics.ResourceUsage{
		UserTimeNanos:   usage.Utime.Nano(),
		SystemTimeNanos: usage.Stime.Nano(),
		// Linux reports ru_maxrss in KiB.
		MaxRSSBytes:                int64(usage.Maxrss) * 1024,
		MinorPageFaults:            int64(usage.Minflt),
		MajorPageFaults:            int64(usage.Majflt),
		InputBlocks:                int64(usage.Inblock),
		OutputBlocks:               int64(usage.Oublock),
		VoluntaryContextSwitches:   int64(usage.Nvcsw),
		InvoluntaryContextSwitches: int64(usage.Nivcsw),
	}, true
}
