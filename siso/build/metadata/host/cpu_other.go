// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build !windows && !linux

package host

import "github.com/klauspost/cpuid/v2"

// Internal implementation of [CPUCores] on non-Windows and non-Linux.
// On most platforms we default to cpuid.
func cpuCores() (int, int, error) {
	return cpuid.CPU.PhysicalCores, cpuid.CPU.LogicalCores, nil
}
