// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build linux

package localexec

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// linuxCPUSetSize is the number of CPUs that a unix.CPUSet can hold. CPUs with
// higher numbers can't be pinned to.
const linuxCPUSetSize = 1024

// hostNUMACPUDomains discovers the host's NUMA CPU domains for Kajiya's
// allowed CPUs. Tests replace it.
var hostNUMACPUDomains = func() ([]cpuDomain, error) {
	allowed, err := allowedCPUs()
	if err != nil {
		return nil, err
	}
	return discoverNUMACPUDomains("/sys/devices/system", allowed)
}

// newHostActionCPUScheduler returns a scheduler with parallelism slots split
// among the host's NUMA nodes, or (nil, nil) when only one node is available.
func newHostActionCPUScheduler(parallelism int) (*actionCPUScheduler, error) {
	domains, err := hostNUMACPUDomains()
	if err != nil {
		return nil, err
	}
	if len(domains) <= 1 {
		return nil, nil
	}
	return newActionCPUScheduler(domains, parallelism)
}

// allowedCPUs returns the sorted CPUs that the calling thread may run on.
// Unless the thread is pinned, these are the CPUs of Kajiya's affinity mask.
func allowedCPUs() ([]int, error) {
	var set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &set); err != nil {
		return nil, fmt.Errorf("read Kajiya CPU affinity: %w", err)
	}
	var cpus []int
	for cpu := range linuxCPUSetSize {
		if set.IsSet(cpu) {
			cpus = append(cpus, cpu)
		}
	}
	if len(cpus) == 0 {
		return nil, errors.New("kajiya has no allowed CPUs")
	}
	return cpus, nil
}

// hostPhysicalCores counts the physical cores of the CPUs that the calling
// thread may run on. Tests replace it.
var hostPhysicalCores = func() (int, error) {
	allowed, err := allowedCPUs()
	if err != nil {
		return 0, err
	}
	return discoverPhysicalCoreCount("/sys/devices/system", allowed)
}

// defaultMaxParallelism returns min(physical cores, GOMAXPROCS) to limit SMT
// contention while honoring cgroup quotas and GOMAXPROCS, falling back to
// GOMAXPROCS with a warning if topology lookup fails.
func defaultMaxParallelism() int {
	gomaxprocs := runtime.GOMAXPROCS(0)
	cores, err := hostPhysicalCores()
	if err != nil {
		slog.Warn("can't count the physical CPU cores; defaulting the action concurrency to GOMAXPROCS",
			"gomaxprocs", gomaxprocs,
			"error", err)
		return gomaxprocs
	}
	return min(gomaxprocs, cores)
}

// discoverPhysicalCoreCount counts distinct SMT sibling lists under sysfsRoot
// for allowed CPUs (more reliable than package/core IDs on device-tree hosts).
// It fails if allowed is empty or any sibling list is missing or empty.
func discoverPhysicalCoreCount(sysfsRoot string, allowed []int) (int, error) {
	cores := make(map[string]struct{}, len(allowed))
	for _, cpu := range allowed {
		siblings, err := readCoreCPUList(sysfsRoot, cpu)
		if err != nil {
			return 0, err
		}
		cores[siblings] = struct{}{}
	}
	if len(cores) == 0 {
		return 0, errors.New("no allowed CPUs to count the physical cores of")
	}
	return len(cores), nil
}

// readCoreCPUList returns the list of the CPUs of the core that cpu belongs
// to, cpu included, from the sysfs tree at sysfsRoot. The kernel formats the
// lists of a core's CPUs alike, so equal lists mean the same core. It fails
// if the list can't be read or is empty.
func readCoreCPUList(sysfsRoot string, cpu int) (string, error) {
	// Read core_cpus_list, or its older name thread_siblings_list on kernels
	// before 5.3, which lack it.
	topologyDir := filepath.Join(sysfsRoot, "cpu", fmt.Sprintf("cpu%d", cpu), "topology")
	path := filepath.Join(topologyDir, "core_cpus_list")
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		path = filepath.Join(topologyDir, "thread_siblings_list")
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return "", fmt.Errorf("read the core CPU list of CPU %d: %w", cpu, err)
	}

	// Check that the list names at least one CPU.
	siblings := strings.TrimSpace(string(data))
	if siblings == "" {
		return "", fmt.Errorf("%q is empty", path)
	}
	return siblings, nil
}

// discoverNUMACPUDomains reads NUMA node CPU lists from sysfsRoot, intersects
// them with allowed, validates full disjoint coverage, and orders domains by
// first CPU.
func discoverNUMACPUDomains(sysfsRoot string, allowed []int) ([]cpuDomain, error) {
	// Read the CPU list of each NUMA node.
	pattern := filepath.Join(sysfsRoot, "node", "node*", "cpulist")
	paths, err := filepath.Glob(pattern)
	if err != nil {
		return nil, fmt.Errorf("glob %q: %w", pattern, err)
	}
	if len(paths) == 0 {
		return nil, errors.New("no NUMA CPU domains found under sysfs")
	}
	domains := make([]cpuDomain, 0, len(paths))
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read %q: %w", path, err)
		}
		// A node without CPUs, such as CXL memory or PMem onlined as system
		// RAM, has an empty CPU list, which parseCPUList rejects.
		cpuList := strings.TrimSpace(string(data))
		if cpuList == "" {
			continue
		}
		cpus, err := parseCPUList(cpuList)
		if err != nil {
			return nil, fmt.Errorf("parse %q: %w", path, err)
		}
		name := filepath.Base(filepath.Dir(path))
		domains = append(domains, cpuDomain{name: name, cpus: cpus})
	}

	// Keep only the allowed CPUs, and check that each of them is in exactly
	// one domain.
	domains = intersectCPUDomains(domains, allowed)
	if err := validateCPUDomains(domains, allowed); err != nil {
		return nil, fmt.Errorf("NUMA CPU domains: %w", err)
	}

	// Order the domains by their first CPU, because Glob sorts node10 before
	// node2, and format their CPU lists for logs and errors.
	slices.SortFunc(domains, func(a, b cpuDomain) int { return cmp.Compare(a.cpus[0], b.cpus[0]) })
	for i := range domains {
		domains[i].cpuList = formatCPUList(domains[i].cpus)
	}
	return domains, nil
}

// intersectCPUDomains returns copies of domains with their CPUs restricted to
// allowed, leaving out the domains that have none of them.
func intersectCPUDomains(domains []cpuDomain, allowed []int) []cpuDomain {
	// Index the allowed CPUs.
	allowedSet := make(map[int]bool, len(allowed))
	for _, cpu := range allowed {
		allowedSet[cpu] = true
	}

	// Restrict each domain to them, dropping the domains left empty.
	result := make([]cpuDomain, 0, len(domains))
	for _, domain := range domains {
		var cpus []int
		for _, cpu := range domain.cpus {
			if allowedSet[cpu] {
				cpus = append(cpus, cpu)
			}
		}
		if len(cpus) > 0 {
			domain.cpus = cpus
			result = append(result, domain)
		}
	}
	return result
}

// validateCPUDomains sorts the CPUs of each domain, and checks that there is
// at least one domain, that no domain is empty or has a CPU outside allowed,
// and that each allowed CPU is in exactly one domain.
func validateCPUDomains(domains []cpuDomain, allowed []int) error {
	// Require at least one domain.
	if len(domains) == 0 {
		return errors.New("no non-empty domains")
	}

	// Index the allowed CPUs.
	allowedSet := make(map[int]bool, len(allowed))
	for _, cpu := range allowed {
		allowedSet[cpu] = true
	}

	// Check that each domain is non-empty and has only allowed CPUs, none of
	// them in an earlier domain.
	seen := make(map[int]string, len(allowed))
	for i := range domains {
		if len(domains[i].cpus) == 0 {
			return fmt.Errorf("domain %q is empty", domains[i].name)
		}
		slices.Sort(domains[i].cpus)
		for _, cpu := range domains[i].cpus {
			if !allowedSet[cpu] {
				return fmt.Errorf("domain %q contains CPU %d, which Kajiya is not allowed to use", domains[i].name, cpu)
			}
			if previous, ok := seen[cpu]; ok {
				return fmt.Errorf("CPU %d appears in both %q and %q", cpu, previous, domains[i].name)
			}
			seen[cpu] = domains[i].name
		}
	}

	// Check that every allowed CPU is in a domain.
	var missing []int
	for _, cpu := range allowed {
		if _, ok := seen[cpu]; !ok {
			missing = append(missing, cpu)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("CPUs %s are not assigned to a domain", formatCPUList(missing))
	}
	return nil
}

// parseCPUList parses a CPU list in the kernel's cpulist format, such as
// "0-3,8", and returns its CPUs sorted and without duplicates. It rejects
// CPUs that a unix.CPUSet can't hold.
func parseCPUList(s string) ([]int, error) {
	if s == "" {
		return nil, errors.New("CPU list is empty")
	}
	var cpus []int
	for part := range strings.SplitSeq(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("CPU list %q contains an empty element", s)
		}
		firstStr, lastStr, isRange := strings.Cut(part, "-")
		first, err := strconv.Atoi(firstStr)
		if err != nil || first < 0 || first >= linuxCPUSetSize {
			return nil, fmt.Errorf("invalid CPU %q", firstStr)
		}
		last := first
		if isRange {
			last, err = strconv.Atoi(lastStr)
			if err != nil || last < first || last >= linuxCPUSetSize {
				return nil, fmt.Errorf("invalid CPU range %q", part)
			}
		}
		for cpu := first; cpu <= last; cpu++ {
			cpus = append(cpus, cpu)
		}
	}
	slices.Sort(cpus)
	return slices.Compact(cpus), nil
}

// formatCPUList formats sorted, distinct CPUs in the kernel's cpulist format,
// such as "0-3,8". It is the inverse of parseCPUList.
func formatCPUList(cpus []int) string {
	if len(cpus) == 0 {
		return ""
	}
	result := make([]string, 0, len(cpus))
	for start := 0; start < len(cpus); {
		end := start
		for end+1 < len(cpus) && cpus[end+1] == cpus[end]+1 {
			end++
		}
		if start == end {
			result = append(result, strconv.Itoa(cpus[start]))
		} else {
			result = append(result, fmt.Sprintf("%d-%d", cpus[start], cpus[end]))
		}
		start = end + 1
	}
	return strings.Join(result, ",")
}

// schedSetaffinity is a seam for tests that need to fail a specific
// SchedSetaffinity call.
var schedSetaffinity = unix.SchedSetaffinity

// startWithCPUAffinity runs start with the launch thread pinned to the
// domain's CPUs so the child inherits that affinity, or just runs start if
// domain is nil. A non-nil return means the child did not start; the caller
// relies on this to decide whether it must still Wait on the process.
func startWithCPUAffinity(domain *cpuDomain, start func() error) error {
	if domain == nil {
		return start()
	}

	// Pin the launch thread to the domain's CPUs, keeping its previous mask.
	// Locking the thread keeps other goroutines off it while it is pinned; if
	// restoring the mask fails (or start panics), skip UnlockOSThread so the
	// Go runtime terminates the tainted OS thread when this goroutine exits.
	runtime.LockOSThread()
	restored := true
	defer func() {
		if restored {
			runtime.UnlockOSThread()
		}
	}()
	var previous unix.CPUSet
	if err := unix.SchedGetaffinity(0, &previous); err != nil {
		return fmt.Errorf("read launch-thread CPU affinity: %w", err)
	}
	var assigned unix.CPUSet
	for _, cpu := range domain.cpus {
		assigned.Set(cpu)
	}
	if err := schedSetaffinity(0, &assigned); err != nil {
		return fmt.Errorf("set launch-thread affinity to domain %q (%s): %w", domain.name, domain.cpuList, err)
	}
	restored = false

	// Start the child, which inherits the launch thread's mask.
	startErr := start()

	// Restore the launch thread's mask before other goroutines can run on it.
	// If restoring fails, leave restored false so Go terminates the locked OS
	// thread instead of widening its mask beyond the process affinity limit.
	if err := schedSetaffinity(0, &previous); err != nil {
		restoreErr := fmt.Errorf("restore launch-thread CPU affinity: %w", err)
		if startErr != nil {
			return errors.Join(startErr, restoreErr)
		}
		// The child is running: failing the action now would leak it
		// without a Wait, so only log the restore failure.
		slog.Error("failed to restore launch-thread CPU affinity after starting action",
			"domain", domain.name, "error", restoreErr)
	} else {
		restored = true
	}
	return startErr
}
