// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package runtimex adjusts Go runtime defaults on startup.
//
// Unless the GOMAXPROCS environment variable is set, importing this package
// caps GOMAXPROCS at maxProcs. NumCPU reports every CPU available to the
// process, ignoring GOMAXPROCS, for the limits on processes and remote actions.
//
// On Windows, Go's runtime counts only the current process's primary processor
// group when initializing GOMAXPROCS (https://go.dev/issue/6296). Until
// https://go.dev/cl/857241 lands in the Go toolchain used by Siso, this
// package counts processors across all groups available to the process.
package runtimex

import (
	"os"
	"runtime"
	"strconv"
)

// maxProcs is the most Ps that Siso uses unless GOMAXPROCS is set.
const maxProcs = 128

var numCPU = setProcs()

// NumCPU returns the number of CPUs available to the process, independent of
// GOMAXPROCS. It can differ from runtime.GOMAXPROCS(0), which this package
// caps at maxProcs unless the GOMAXPROCS environment variable is set.
func NumCPU() int {
	return numCPU
}

// setProcs caps GOMAXPROCS at maxProcs when the GOMAXPROCS environment
// variable is unset, and returns the uncapped available CPU count.
func setProcs() int {
	// Match Go runtime's parsing of GOMAXPROCS in runtime/proc.go.
	v, err := strconv.ParseInt(os.Getenv("GOMAXPROCS"), 10, 32)
	envSet := err == nil && v > 0

	// Query OS/cgroup CPU availability independent of the GOMAXPROCS env var.
	n := availableCPUs(envSet)
	if envSet {
		return n
	}

	// Without a call, the runtime keeps following changes of the
	// process's CPU limits.
	if procs := min(n, maxProcs); procs != runtime.GOMAXPROCS(0) {
		runtime.GOMAXPROCS(procs)
	}
	return n
}
