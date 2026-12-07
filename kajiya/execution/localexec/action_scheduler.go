// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"
)

// cpuDomain is one disjoint set of CPUs on which action process trees may run.
type cpuDomain struct {
	name    string // such as "node0"; only for logs and errors
	cpus    []int  // sorted and non-empty
	cpuList string // cpus in the kernel's cpulist format, such as "0-3,8"
	slots   int    // the number of actions that may run on cpus at once
}

// actionCPUScheduler assigns each admitted action a CPU domain. The channel
// contains one token per action slot, so domains cannot exceed their share of
// the executor's total parallelism. It is safe for concurrent use.
type actionCPUScheduler struct {
	domains   []cpuDomain
	available chan *cpuDomain
	actions   atomic.Int64
	waitNanos atomic.Int64
	maxWait   atomic.Int64
}

// actionCPUSchedulerStats summarizes how long actions waited for a slot.
type actionCPUSchedulerStats struct {
	actions int64         // the number of acquired slots
	wait    time.Duration // the total time spent waiting for them
	maxWait time.Duration // the longest single wait
}

// newActionCPUScheduler returns a scheduler with parallelism slots, split
// among domains in proportion to their CPU counts. A domain whose share
// rounds down to zero gets no slot. It fails if domains is empty or contains
// an empty domain, or if parallelism is not positive.
func newActionCPUScheduler(domains []cpuDomain, parallelism int) (*actionCPUScheduler, error) {
	// Validate the arguments and count the CPUs.
	if len(domains) == 0 {
		return nil, errors.New("at least one CPU domain is required")
	}
	if parallelism <= 0 {
		return nil, fmt.Errorf("parallelism must be positive, got %d", parallelism)
	}
	totalCPUs := 0
	for i := range domains {
		if len(domains[i].cpus) == 0 {
			return nil, fmt.Errorf("CPU domain %q is empty", domains[i].name)
		}
		totalCPUs += len(domains[i].cpus)
	}

	// Give each domain the integer part of its proportional share, then hand
	// the remaining slots to the domains with the largest fractional parts
	// (the largest remainder method), so that the shares add up to
	// parallelism.
	s := &actionCPUScheduler{
		domains:   slices.Clone(domains),
		available: make(chan *cpuDomain, parallelism),
	}
	remainders := make([]int, len(s.domains))
	assigned := 0
	for i := range s.domains {
		product := parallelism * len(s.domains[i].cpus)
		s.domains[i].slots = product / totalCPUs
		remainders[i] = product % totalCPUs
		assigned += s.domains[i].slots
	}
	for ; assigned < parallelism; assigned++ {
		best := 0
		for i := 1; i < len(remainders); i++ {
			if remainders[i] > remainders[best] {
				best = i
			}
		}
		s.domains[best].slots++
		remainders[best] = -1
	}

	// Seed one token per slot. Seeding round-robin spreads the first wave of
	// actions, which takes the tokens in this order, across all domains.
	remaining := make([]int, len(s.domains))
	for i := range s.domains {
		remaining[i] = s.domains[i].slots
	}
	for len(s.available) < cap(s.available) {
		for i := range s.domains {
			if remaining[i] == 0 {
				continue
			}
			s.available <- &s.domains[i]
			remaining[i]--
		}
	}
	return s, nil
}

// acquire waits for a free slot and returns its domain. The caller must
// release the domain when its action has finished.
func (s *actionCPUScheduler) acquire() *cpuDomain {
	// Wait for a slot.
	start := time.Now()
	domain := <-s.available
	wait := time.Since(start).Nanoseconds()

	// Record the wait, raising maxWait unless a concurrent acquire has
	// recorded a longer one.
	s.actions.Add(1)
	s.waitNanos.Add(wait)
	for old := s.maxWait.Load(); wait > old && !s.maxWait.CompareAndSwap(old, wait); old = s.maxWait.Load() {
	}
	return domain
}

// release returns the slot of a domain that acquire returned.
func (s *actionCPUScheduler) release(domain *cpuDomain) {
	s.available <- domain
}

// stats returns the wait statistics of all acquire calls so far.
func (s *actionCPUScheduler) stats() actionCPUSchedulerStats {
	return actionCPUSchedulerStats{
		actions: s.actions.Load(),
		wait:    time.Duration(s.waitNanos.Load()),
		maxWait: time.Duration(s.maxWait.Load()),
	}
}

// SetActionNUMAScheduling configures per-action NUMA CPU pinning for local
// execution and reports whether pinning is active. It must be called before
// serving requests; hosts with a single NUMA domain skip pinning cleanly.
func (e *Executor) SetActionNUMAScheduling(enabled bool) (bool, error) {
	// Configure the action CPU scheduler.
	if !enabled {
		e.actionCPUScheduler = nil
		return false, nil
	}
	scheduler, err := newHostActionCPUScheduler(e.MaxParallelism())
	if err != nil {
		return false, err
	}
	e.actionCPUScheduler = scheduler
	if scheduler == nil {
		slog.Info("skipping action NUMA scheduling: only one NUMA domain is available")
		return false, nil
	}

	// Log the domains, so that the split of the slots shows in the log.
	for i := range scheduler.domains {
		domain := &scheduler.domains[i]
		slog.Info("action CPU domain configured",
			"domain", domain.name,
			"cpus", domain.cpuList,
			"slots", domain.slots)
	}
	return true, nil
}
