// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build !windows

package runtimex

import "runtime"

// availableCPUs returns Go's default GOMAXPROCS, which follows the
// process's CPU affinity and cgroup CPU limit, ignoring the GOMAXPROCS
// environment variable.
func availableCPUs(envSet bool) int {
	if !envSet {
		return runtime.GOMAXPROCS(0)
	}

	// Briefly reset to Go's runtime default so cgroup and affinity limits are
	// observed even when GOMAXPROCS is set, then restore the caller's setting.
	orig := runtime.GOMAXPROCS(0)
	runtime.SetDefaultGOMAXPROCS()
	n := runtime.GOMAXPROCS(0)
	runtime.GOMAXPROCS(orig)
	return n
}
