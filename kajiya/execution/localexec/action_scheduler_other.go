// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build !linux

package localexec

import (
	"errors"
	"runtime"
)

// defaultMaxParallelism returns GOMAXPROCS: counting the physical cores
// needs the CPU topology in Linux's sysfs.
func defaultMaxParallelism() int {
	return runtime.GOMAXPROCS(0)
}

// newHostActionCPUScheduler fails: NUMA scheduling needs Linux.
func newHostActionCPUScheduler(parallelism int) (*actionCPUScheduler, error) {
	return nil, errors.New("action NUMA scheduling is only supported on Linux")
}

// startWithCPUAffinity calls start if domain is nil, and otherwise fails
// without calling it, because CPU domains need Linux.
func startWithCPUAffinity(domain *cpuDomain, start func() error) error {
	if domain != nil {
		return errors.New("action CPU domains are only supported on Linux")
	}
	return start()
}
