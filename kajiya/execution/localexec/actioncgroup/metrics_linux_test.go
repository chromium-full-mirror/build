// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build linux

package actioncgroup

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.chromium.org/build/kajiya/execution/actionmetrics"
)

// TestReadMetrics checks that readMetrics converts the interface files of a
// subgroup, sums io.stat over the devices while ignoring keys it doesn't
// use, and reads the memory peak from the open file it gets rather than
// from the subgroup's memory.peak.
func TestReadMetrics(t *testing.T) {
	// Write the interface files of a subgroup, and a memory.peak elsewhere.
	dir := t.TempDir()
	for name, contents := range map[string]string{
		"cpu.stat": `usage_usec 300000
user_usec 200000
system_usec 100000
nr_periods 10
nr_throttled 2
throttled_usec 7000
`,
		"cpu.pressure":    "some avg10=0.00 avg60=0.00 avg300=0.00 total=4000\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=3000\n",
		"io.stat":         "8:0 rbytes=33554432 wbytes=4194304 rios=8192 wios=1024 dbytes=4096 dios=1 cost.vrate=100.00\n8:16 rbytes=1 wbytes=2 rios=3 wios=4 dbytes=5 dios=6\n",
		"io.pressure":     "some avg10=1.00 avg60=2.00 avg300=3.00 total=900000\nfull avg10=0.50 avg60=1.00 avg300=2.00 total=800000\n",
		"memory.peak":     "1\n",
		"memory.pressure": "some avg10=0.00 avg60=0.00 avg300=0.00 total=2000\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=1000\n",
		"pids.peak":       "17\n",
		"cgroup.events":   "populated 1\nfrozen 0\n",
		"cgroup.procs":    "4242\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	memoryPeak := strings.NewReader("67108864\n")

	// Read them, and check every counter.
	got, err := readMetrics(dir, memoryPeak, 2_000_000_000)
	if err != nil {
		t.Fatalf("readMetrics: %v", err)
	}
	if got.CgroupID == 0 {
		t.Error("CgroupID = 0, want the directory's inode number")
	}
	got.CgroupID = 0
	want := actionmetrics.Telemetry{
		WallTimeNanos:               2_000_000_000,
		CPUUsageNanos:               300_000_000,
		CPUUserNanos:                200_000_000,
		CPUSystemNanos:              100_000_000,
		CPUThrottledNanos:           7_000_000,
		MemoryPeakBytes:             67_108_864,
		PIDsPeak:                    17,
		IOReadBytes:                 33_554_433,
		IOReadOperations:            8195,
		IOWriteBytes:                4_194_306,
		IOWriteOperations:           1028,
		IODiscardBytes:              4101,
		IODiscardOperations:         7,
		IOPressureSomeNanos:         900_000_000,
		IOPressureFullNanos:         800_000_000,
		CPUPressureSomeNanos:        4_000_000,
		CPUPressureFullNanos:        3_000_000,
		MemoryPressureSomeNanos:     2_000_000,
		MemoryPressureFullNanos:     1_000_000,
		ProcessesRemainingAfterWait: true,
	}
	if got != want {
		t.Errorf("readMetrics = %+v, want %+v", got, want)
	}
}

// TestProcessesRemain checks that processesRemain reports a process that
// cgroup.procs lists without waiting. If cgroup.procs is empty while the
// subgroup is populated, as when its tasks are exiting, it must wait for the
// subgroup to empty, and report processes only if the timeout passes first.
func TestProcessesRemain(t *testing.T) {
	const long, short = 10 * time.Second, 50 * time.Millisecond
	for _, tc := range []struct {
		name string

		// populated and procs are the subgroup's populated key in
		// cgroup.events and its cgroup.procs. clearAfter is when a
		// goroutine clears populated, or zero for never.
		populated  bool
		procs      string
		clearAfter time.Duration

		timeout      time.Duration
		want         bool
		wantTimedOut bool
	}{
		{name: "unpopulated", timeout: long},
		{name: "listed_process", populated: true, procs: "4242\n", timeout: long, want: true},
		{name: "exiting_tasks_leave", populated: true, clearAfter: 20 * time.Millisecond, timeout: long},
		{name: "exiting_tasks_stay", populated: true, timeout: short, want: true, wantTimedOut: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Write the interface files of the subgroup.
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte(tc.procs), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := writeCgroupEvents(dir, tc.populated); err != nil {
				t.Fatal(err)
			}

			// Clear populated after clearAfter, as the last exiting task
			// does when it leaves.
			if tc.clearAfter > 0 {
				var wg sync.WaitGroup
				defer wg.Wait()
				wg.Go(func() {
					time.Sleep(tc.clearAfter)
					if err := writeCgroupEvents(dir, false); err != nil {
						t.Error(err)
					}
				})
			}

			// Check the answer, that it comes only once the subgroup is
			// empty if no processes remain, and whether it took the timeout.
			start := time.Now()
			remain, err := processesRemain(dir, tc.timeout)
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("processesRemain: %v", err)
			}
			if got, want := remain, tc.want; got != want {
				t.Errorf("processesRemain = %t, want %t", got, want)
			}
			populated, err := readPopulated(dir)
			if err != nil {
				t.Fatal(err)
			}
			if !remain && populated {
				t.Error("processesRemain = false while the subgroup is populated, want it to wait for the tasks to leave")
			}
			if got, want := elapsed >= tc.timeout, tc.wantTimedOut; got != want {
				t.Errorf("processesRemain took %v with timeout %v, want timed out = %t", elapsed, tc.timeout, want)
			}
		})
	}
}

// writeCgroupEvents replaces the cgroup.events file in dir with one whose
// populated key is populated. It renames a temporary file into place, so
// that a concurrent reader never sees a partial file.
func writeCgroupEvents(dir string, populated bool) error {
	value := 0
	if populated {
		value = 1
	}
	tmp := filepath.Join(dir, "cgroup.events.tmp")
	if err := os.WriteFile(tmp, fmt.Appendf(nil, "populated %d\nfrozen 0\n", value), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "cgroup.events"))
}

// TestDeltaMetrics checks that deltaMetrics subtracts the baseline from each
// cumulative counter, clamped at zero, and keeps the other fields.
func TestDeltaMetrics(t *testing.T) {
	baseline := actionmetrics.Telemetry{
		CgroupID: 7, WallTimeNanos: 1000, MemoryPeakBytes: 1000, PIDsPeak: 50,
		CPUUsageNanos: 10, CPUUserNanos: 8, CPUSystemNanos: 2, CPUThrottledNanos: 1,
		IOReadBytes: 20, IOReadOperations: 2, IOWriteBytes: 30, IOWriteOperations: 3,
		IODiscardBytes: 4, IODiscardOperations: 1,
		IOPressureSomeNanos: 5, IOPressureFullNanos: 4,
		CPUPressureSomeNanos: 3, CPUPressureFullNanos: 2,
		MemoryPressureSomeNanos: 2, MemoryPressureFullNanos: 100,
	}
	current := actionmetrics.Telemetry{
		CgroupID: 7, WallTimeNanos: 100, MemoryPeakBytes: 40, PIDsPeak: 5,
		CPUUsageNanos: 25, CPUUserNanos: 20, CPUSystemNanos: 5, CPUThrottledNanos: 3,
		IOReadBytes: 45, IOReadOperations: 5, IOWriteBytes: 80, IOWriteOperations: 8,
		IODiscardBytes: 10, IODiscardOperations: 2,
		IOPressureSomeNanos: 12, IOPressureFullNanos: 10,
		CPUPressureSomeNanos: 8, CPUPressureFullNanos: 6,
		MemoryPressureSomeNanos: 5, MemoryPressureFullNanos: 3,
		ProcessesRemainingAfterWait: true,
	}
	want := actionmetrics.Telemetry{
		CgroupID: 7, WallTimeNanos: 100, MemoryPeakBytes: 40, PIDsPeak: 5,
		CPUUsageNanos: 15, CPUUserNanos: 12, CPUSystemNanos: 3, CPUThrottledNanos: 2,
		IOReadBytes: 25, IOReadOperations: 3, IOWriteBytes: 50, IOWriteOperations: 5,
		IODiscardBytes: 6, IODiscardOperations: 1,
		IOPressureSomeNanos: 7, IOPressureFullNanos: 6,
		CPUPressureSomeNanos: 5, CPUPressureFullNanos: 4,
		MemoryPressureSomeNanos: 3, MemoryPressureFullNanos: 0,
		ProcessesRemainingAfterWait: true,
	}
	if got := deltaMetrics(current, baseline); got != want {
		t.Errorf("deltaMetrics = %+v, want %+v", got, want)
	}
}

// TestCheckRequiredFiles checks that checkRequiredFiles verifies every
// required interface file exists and is readable (catching psi=0 EOPNOTSUPP).
func TestCheckRequiredFiles(t *testing.T) {
	for _, tc := range []struct {
		name       string
		missing    string
		unreadable string
	}{
		{name: "all_present"},
		{name: "without_memory_peak", missing: "memory.peak"},
		{name: "without_pids_peak", missing: "pids.peak"},
		{name: "without_io_pressure", missing: "io.pressure"},
		{name: "unreadable_cpu_pressure", unreadable: "cpu.pressure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Create the subgroup's files, omitting missing or making
			// unreadable a directory so os.Stat succeeds while ReadFile fails.
			dir := t.TempDir()
			for _, name := range requiredFiles {
				if name == tc.missing {
					continue
				}
				p := filepath.Join(dir, name)
				if name == tc.unreadable {
					if err := os.Mkdir(p, 0o755); err != nil {
						t.Fatal(err)
					}
					continue
				}
				if err := os.WriteFile(p, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}

			// Check them.
			err := checkRequiredFiles(dir)
			wantBad := tc.missing
			if wantBad == "" {
				wantBad = tc.unreadable
			}
			if wantBad == "" {
				if err != nil {
					t.Errorf("checkRequiredFiles: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), wantBad) {
				t.Errorf("checkRequiredFiles error = %v, want one that names %s", err, wantBad)
			}
		})
	}
}
