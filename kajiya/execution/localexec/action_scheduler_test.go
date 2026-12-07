// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"slices"
	"strconv"
	"testing"
	"testing/synctest"
	"time"
)

// TestNewActionCPUScheduler checks that newActionCPUScheduler splits the
// slots among domains in proportion to their CPU counts, rounding by the
// largest remainder method, and seeds one token per slot.
func TestNewActionCPUScheduler(t *testing.T) {
	for _, tc := range []struct {
		name        string
		domainCPUs  []int // the number of CPUs in each domain
		parallelism int
		wantSlots   []int
	}{
		{name: "proportional", domainCPUs: []int{2, 6}, parallelism: 12, wantSlots: []int{3, 9}},
		{name: "one_slot_per_cpu", domainCPUs: []int{4, 4}, parallelism: 8, wantSlots: []int{4, 4}},
		{name: "largest_remainder", domainCPUs: []int{1, 2}, parallelism: 2, wantSlots: []int{1, 1}},
		{name: "equal_remainders", domainCPUs: []int{1, 1, 1}, parallelism: 4, wantSlots: []int{2, 1, 1}},
		{name: "tiny_domain_gets_no_slot", domainCPUs: []int{1, 15}, parallelism: 4, wantSlots: []int{0, 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Create the scheduler for domains with the given CPU counts.
			var domains []cpuDomain
			cpu := 0
			for i, n := range tc.domainCPUs {
				d := cpuDomain{name: strconv.Itoa(i)}
				for range n {
					d.cpus = append(d.cpus, cpu)
					cpu++
				}
				domains = append(domains, d)
			}
			s, err := newActionCPUScheduler(domains, tc.parallelism)
			if err != nil {
				t.Fatalf("newActionCPUScheduler: %v", err)
			}

			// Check the slots and the tokens of each domain.
			gotSlots := make([]int, len(s.domains))
			for i := range s.domains {
				gotSlots[i] = s.domains[i].slots
			}
			if !slices.Equal(gotSlots, tc.wantSlots) {
				t.Errorf("slots = %v, want %v", gotSlots, tc.wantSlots)
			}
			gotTokens := make([]int, len(s.domains))
			for range tc.parallelism {
				i, err := strconv.Atoi(s.acquire().name)
				if err != nil {
					t.Fatal(err)
				}
				gotTokens[i]++
			}
			if !slices.Equal(gotTokens, tc.wantSlots) {
				t.Errorf("tokens = %v, want %v", gotTokens, tc.wantSlots)
			}
		})
	}
}

// TestNewActionCPUSchedulerRejectsInvalid checks that newActionCPUScheduler
// rejects arguments that leave an action without a CPU or a slot.
func TestNewActionCPUSchedulerRejectsInvalid(t *testing.T) {
	for _, tc := range []struct {
		name        string
		domains     []cpuDomain
		parallelism int
	}{
		{name: "no_domains", parallelism: 1},
		{name: "empty_domain", domains: []cpuDomain{{name: "a", cpus: []int{0}}, {name: "b"}}, parallelism: 1},
		{name: "zero_parallelism", domains: []cpuDomain{{name: "a", cpus: []int{0}}}, parallelism: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := newActionCPUScheduler(tc.domains, tc.parallelism); err == nil {
				t.Error("newActionCPUScheduler succeeded, want error")
			}
		})
	}
}

// TestActionCPUSchedulerRecordsWait checks that the scheduler counts every
// acquire and records how long it waited for a slot.
func TestActionCPUSchedulerRecordsWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Make a second acquire wait 20ms for the only slot.
		s, err := newActionCPUScheduler([]cpuDomain{{name: "only", cpus: []int{0}}}, 1)
		if err != nil {
			t.Fatalf("newActionCPUScheduler: %v", err)
		}
		held := s.acquire()
		done := make(chan *cpuDomain)
		go func() { done <- s.acquire() }()
		time.Sleep(20 * time.Millisecond)
		s.release(held)
		s.release(<-done)

		// Check the statistics.
		stats := s.stats()
		if got, want := stats.actions, int64(2); got != want {
			t.Errorf("actions = %d, want %d", got, want)
		}
		if got, want := stats.wait, 20*time.Millisecond; got != want {
			t.Errorf("wait = %s, want %s", got, want)
		}
		if got, want := stats.maxWait, 20*time.Millisecond; got != want {
			t.Errorf("maxWait = %s, want %s", got, want)
		}
	})
}

// BenchmarkActionCPUScheduler measures an uncontended acquire and release on
// a host with 24 single-CPU domains and 16 slots per CPU.
func BenchmarkActionCPUScheduler(b *testing.B) {
	domains := make([]cpuDomain, 24)
	for i := range domains {
		domains[i] = cpuDomain{name: strconv.Itoa(i), cpus: []int{i}}
	}
	s, err := newActionCPUScheduler(domains, 384)
	if err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		d := s.acquire()
		s.release(d)
	}
}
