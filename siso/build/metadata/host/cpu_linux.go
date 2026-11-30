// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build linux

package host

import (
	"bufio"
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strconv"
	"strings"
)

// Internal implementation of [CPUCores] for Linux.
func cpuCores() (int, int, error) {
	return cpuCoresFromFS(os.DirFS("/"))
}

func cpuCoresFromFS(fsys fs.FS) (int, int, error) {
	// Parse /sys/devices/system/cpu/.../topology/core_cpus_list first.
	// Unlike /proc/cpuinfo it's architecture-independent and is structured data,
	// however requires kernel 5.3+.
	physical, logical, sysfsErr := sysfsCPUCores(fsys)
	if sysfsErr == nil {
		return physical, logical, nil
	}

	// Parse /proc/cpuinfo as fallback for kernel <5.3, expected to work on x86 only.
	physical, logical, cpuinfoErr := cpuinfoCPUCores(fsys)
	if cpuinfoErr == nil {
		return physical, logical, nil
	}

	return 0, 0, fmt.Errorf("failed to determine CPU cores: sysfs: %w; /proc/cpuinfo: %w", sysfsErr, cpuinfoErr)
}

// Returns CPU core information by reading /sys/devices/system/cpu/.../topology/core_cpus_list.
func sysfsCPUCores(fsys fs.FS) (int, int, error) {
	// Retrieve logical cores, which are mapped to CPU IDs.
	cpuIDs, err := sysfsCPUIDs(fsys)
	if err != nil {
		return 0, 0, err
	}

	// Retrieve physical cores by counting unique core_cpus_list strings,
	// available in kernel 5.3+ (e.g. Debian 11, Ubuntu 20.04, or later).
	// This handles multi-socket, multi-cluster ARM/RISC-V, hybrid P+E,
	// and offline siblings cleanly. On older kernels this fails, and
	// [cpuCoresFromFS] will fall-through to the next strategy.
	uniqueCores := make(map[string]struct{})
	for _, cpuID := range cpuIDs {
		siblingsContent, err := fs.ReadFile(fsys, fmt.Sprintf("sys/devices/system/cpu/cpu%d/topology/core_cpus_list", cpuID))
		if err != nil {
			// Skip CPUs whose topology is unavailable.
			continue
		}
		siblings := strings.TrimSpace(string(siblingsContent))
		if siblings == "" {
			continue
		}
		uniqueCores[siblings] = struct{}{}
	}

	physicalCores := len(uniqueCores)
	if physicalCores == 0 {
		return 0, 0, fmt.Errorf("no physical cores found under /sys/devices/system/cpu")
	}
	logicalCores := len(cpuIDs)
	return physicalCores, logicalCores, nil
}

// Returns logical core equivalent CPU IDs.
func sysfsCPUIDs(fsys fs.FS) ([]int, error) {
	// Try /sys/devices/system/cpu/online first.
	if onlineContent, err := fs.ReadFile(fsys, "sys/devices/system/cpu/online"); err == nil {
		ids, err := sysfsOnlineCPUIDs(strings.TrimSpace(string(onlineContent)))
		if err == nil && len(ids) > 0 {
			return ids, nil
		}
	}

	// Fallback to reading /sys/devices/system/cpu/cpuN directories.
	// Skip CPUs explicitly marked offline via cpuN/online == "0";
	// cpu0 and non-hotpluggable CPUs may not have an online file.
	matches, err := fs.Glob(fsys, "sys/devices/system/cpu/cpu[0-9]*")
	if err != nil {
		return nil, err
	}
	var ids []int
	for _, match := range matches {
		base := path.Base(match)
		id, errConv := strconv.Atoi(strings.TrimPrefix(base, "cpu"))
		if errConv != nil {
			continue
		}
		if online, err := fs.ReadFile(fsys, fmt.Sprintf("sys/devices/system/cpu/cpu%d/online", id)); err == nil && strings.TrimSpace(string(online)) == "0" {
			continue
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("no CPUs found under /sys/devices/system/cpu")
	}
	return ids, nil
}

// Parses lists like "0-3,5,7-9" into a slice of individual CPU IDs.
func sysfsOnlineCPUIDs(s string) ([]int, error) {
	if s == "" {
		return nil, fmt.Errorf("empty CPU range")
	}
	var cpus []int
	for part := range strings.SplitSeq(s, ",") {
		from, to, isRange := strings.Cut(part, "-")
		if !isRange {
			// Just a number e.g "5".
			val, err := strconv.Atoi(part)
			if err != nil {
				return nil, err
			}
			cpus = append(cpus, val)
			continue
		}
		// It's a range e.g "0-3".
		start, err := strconv.Atoi(from)
		if err != nil {
			return nil, err
		}
		end, err := strconv.Atoi(to)
		if err != nil {
			return nil, err
		}
		if start > end {
			return nil, fmt.Errorf("invalid CPU range %q", part)
		}
		for i := start; i <= end; i++ {
			cpus = append(cpus, i)
		}
	}
	return cpus, nil
}

// Fallback implementation of fetching CPU cores on Linux if /sys/devices/system/cpu failed.
// This needs us to do raw string parsing and is architecture-dependent, so attempt a best-effort.
func cpuinfoCPUCores(fsys fs.FS) (int, int, error) {
	data, err := fs.ReadFile(fsys, "proc/cpuinfo")
	if err != nil {
		return 0, 0, err
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))

	logicalCores := 0
	// Unique set of (package, core ID) mappings.
	uniqueCores := make(map[string]struct{})

	var currentPhysID, currentCoreID string
	var hasPhysID, hasCoreID bool

	// Read through blocks in /proc/cpuinfo.
	//
	// Example block:
	//
	//	processor       : 127
	//	...
	//	physical id     : 0
	//	siblings        : 128
	//	core id         : 63
	//	cpu cores       : 64
	//	...
	//	power management: ...
	//
	// Processor blocks are separated with blank lines.
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			// End of block. Log if "physical id" and "core id" were found.
			if hasPhysID && hasCoreID {
				uniqueCores[currentPhysID+":"+currentCoreID] = struct{}{}
			}
			hasPhysID, hasCoreID = false, false
			continue
		}

		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)

		switch key {
		case "processor":
			logicalCores++
		case "physical id":
			currentPhysID, hasPhysID = strings.TrimSpace(val), true
		case "core id":
			currentCoreID, hasCoreID = strings.TrimSpace(val), true
		}
	}
	if err := scanner.Err(); err != nil {
		return 0, 0, err
	}

	// Last block may not have had a trailing empty line.
	if hasPhysID && hasCoreID {
		uniqueCores[currentPhysID+":"+currentCoreID] = struct{}{}
	}

	if logicalCores == 0 {
		return 0, 0, fmt.Errorf("no processors found in /proc/cpuinfo")
	}
	physicalCores := len(uniqueCores)
	if physicalCores == 0 {
		return 0, 0, fmt.Errorf("no physical core topology found in /proc/cpuinfo")
	}
	return physicalCores, logicalCores, nil
}
