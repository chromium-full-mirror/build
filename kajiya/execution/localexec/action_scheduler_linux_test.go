// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build linux

package localexec

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// TestParseCPUList checks that parseCPUList accepts the kernel's cpulist
// format, and that formatCPUList turns the result back into the canonical
// form.
func TestParseCPUList(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		want  string
	}{
		{name: "single_cpu", input: "0", want: "0"},
		{name: "range", input: "0-3", want: "0-3"},
		{name: "unsorted", input: "4,2-3,0-1", want: "0-4"},
		{name: "overlapping", input: "0-2,1-3", want: "0-3"},
		{name: "gaps", input: "0-3,8-11,16", want: "0-3,8-11,16"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cpus, err := parseCPUList(tc.input)
			if err != nil {
				t.Fatalf("parseCPUList(%q): %v", tc.input, err)
			}
			if got, want := formatCPUList(cpus), tc.want; got != want {
				t.Errorf("formatCPUList(parseCPUList(%q)) = %q, want %q", tc.input, got, want)
			}
		})
	}
}

// TestParseCPUListRejectsInvalid checks that parseCPUList rejects malformed
// lists and CPUs that a unix.CPUSet can't hold.
func TestParseCPUListRejectsInvalid(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
	}{
		{name: "empty", input: ""},
		{name: "negative", input: "-1"},
		{name: "open_range", input: "1-"},
		{name: "reversed_range", input: "3-1"},
		{name: "three_bounds", input: "1-2-3"},
		{name: "empty_element", input: "1,,2"},
		{name: "not_a_number", input: "cpu0"},
		{name: "beyond_cpu_set", input: strconv.Itoa(linuxCPUSetSize)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseCPUList(tc.input); err == nil {
				t.Errorf("parseCPUList(%q) succeeded, want error", tc.input)
			}
		})
	}
}

// TestDiscoverNUMACPUDomains checks that discoverNUMACPUDomains restricts the
// nodes in a sysfs tree to the allowed CPUs, orders them by first CPU, and
// rejects a topology that doesn't put each allowed CPU in exactly one node.
func TestDiscoverNUMACPUDomains(t *testing.T) {
	for _, tc := range []struct {
		name    string
		nodes   map[string]string // node name -> cpulist
		allowed string
		want    []string // "name:cpulist" per domain
		wantErr bool
	}{
		{
			name:    "two_nodes",
			nodes:   map[string]string{"node0": "0-1,4-5", "node1": "2-3,6-7"},
			allowed: "0-7",
			want:    []string{"node0:0-1,4-5", "node1:2-3,6-7"},
		},
		{
			name:    "restricted_affinity",
			nodes:   map[string]string{"node0": "0-1,4-5", "node1": "2-3,6-7"},
			allowed: "0-2",
			want:    []string{"node0:0-1", "node1:2"},
		},
		{
			name:    "node_without_allowed_cpus",
			nodes:   map[string]string{"node0": "0-3", "node1": "4-7"},
			allowed: "4-5",
			want:    []string{"node1:4-5"},
		},
		{
			name:    "cpuless_node",
			nodes:   map[string]string{"node0": "0-3", "node1": ""},
			allowed: "0-3",
			want:    []string{"node0:0-3"},
		},
		{
			name:    "ordered_by_first_cpu",
			nodes:   map[string]string{"node2": "0-3", "node10": "4-7"},
			allowed: "0-7",
			want:    []string{"node2:0-3", "node10:4-7"},
		},
		{name: "no_nodes", allowed: "0-7", wantErr: true},
		{
			name:    "cpu_in_two_nodes",
			nodes:   map[string]string{"node0": "0-3", "node1": "3-7"},
			allowed: "0-7",
			wantErr: true,
		},
		{
			name:    "allowed_cpu_in_no_node",
			nodes:   map[string]string{"node0": "0-3"},
			allowed: "0-4",
			wantErr: true,
		},
		{
			name:    "invalid_cpulist",
			nodes:   map[string]string{"node0": "cpu0"},
			allowed: "0",
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Write the topology.
			root := t.TempDir()
			for name, cpuList := range tc.nodes {
				writeTopologyFile(t, root, filepath.Join("node", name, "cpulist"), cpuList+"\n")
			}
			allowed, err := parseCPUList(tc.allowed)
			if err != nil {
				t.Fatal(err)
			}

			// Discover the domains and check them.
			domains, err := discoverNUMACPUDomains(root, allowed)
			if got, want := err != nil, tc.wantErr; got != want {
				t.Fatalf("discoverNUMACPUDomains error = %v, want error %t", err, want)
			}
			var got []string
			for _, d := range domains {
				if want := formatCPUList(d.cpus); d.cpuList != want {
					t.Errorf("domain %q cpuList = %q, want %q", d.name, d.cpuList, want)
				}
				got = append(got, d.name+":"+d.cpuList)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("domains = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestStartWithCPUAffinity checks that start runs on a thread pinned to the
// domain's CPUs, and that a child process started from it inherits them.
func TestStartWithCPUAffinity(t *testing.T) {
	cpu := firstAllowedCPU(t)
	domain := &cpuDomain{name: "test", cpus: []int{cpu}, cpuList: strconv.Itoa(cpu)}
	if err := startWithCPUAffinity(domain, func() error {
		var got unix.CPUSet
		if err := unix.SchedGetaffinity(0, &got); err != nil {
			return err
		}
		if got.Count() != 1 || !got.IsSet(cpu) {
			t.Errorf("callback affinity count = %d, CPU %d set = %t; want only that CPU", got.Count(), cpu, got.IsSet(cpu))
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestAffinityHelperProcess$")
		cmd.Env = append(os.Environ(), "KAJIYA_TEST_CPU_AFFINITY=1")
		output, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("run affinity helper: %w", err)
		}
		if got, want := strings.TrimSpace(string(output)), strconv.Itoa(cpu); got != want {
			t.Errorf("child affinity = %q, want %q", got, want)
		}
		return nil
	}); err != nil {
		t.Fatalf("startWithCPUAffinity: %v", err)
	}
}

// TestAffinityHelperProcess prints the CPUs that it may run on and exits if
// KAJIYA_TEST_CPU_AFFINITY is set, for TestStartWithCPUAffinity. Otherwise
// it does nothing.
func TestAffinityHelperProcess(t *testing.T) {
	if os.Getenv("KAJIYA_TEST_CPU_AFFINITY") == "" {
		return
	}
	cpus, err := allowedCPUs()
	if err != nil {
		t.Fatal(err)
	}
	fmt.Print(formatCPUList(cpus))
	os.Exit(0)
}

// TestNewHostActionCPUSchedulerSkipsSingleNode checks that single-NUMA-node
// hosts install no affinity scheduler, while multi-node hosts do.
func TestNewHostActionCPUSchedulerSkipsSingleNode(t *testing.T) {
	orig := hostNUMACPUDomains
	t.Cleanup(func() { hostNUMACPUDomains = orig })

	// Single-node hosts skip installing a scheduler so actions pay no affinity syscalls.
	hostNUMACPUDomains = func() ([]cpuDomain, error) {
		return []cpuDomain{{name: "node0", cpus: []int{0, 1}, cpuList: "0-1"}}, nil
	}
	s, err := newHostActionCPUScheduler(2)
	if err != nil {
		t.Fatalf("newHostActionCPUScheduler(single node): %v", err)
	}
	if s != nil {
		t.Errorf("newHostActionCPUScheduler(single node) = %v, want nil", s)
	}
	e := &Executor{}
	active, err := e.SetActionNUMAScheduling(true)
	if err != nil {
		t.Fatalf("SetActionNUMAScheduling(single node): %v", err)
	}
	if active || e.actionCPUScheduler != nil {
		t.Errorf("SetActionNUMAScheduling(single node) = active:%t scheduler:%v, want false/nil", active, e.actionCPUScheduler)
	}

	// Multi-node hosts install a scheduler covering each domain.
	hostNUMACPUDomains = func() ([]cpuDomain, error) {
		return []cpuDomain{
			{name: "node0", cpus: []int{0, 1}, cpuList: "0-1"},
			{name: "node1", cpus: []int{2, 3}, cpuList: "2-3"},
		}, nil
	}
	s, err = newHostActionCPUScheduler(4)
	if err != nil {
		t.Fatalf("newHostActionCPUScheduler(two nodes): %v", err)
	}
	if s == nil || len(s.domains) != 2 {
		t.Fatalf("newHostActionCPUScheduler(two nodes) = %v, want 2-domain scheduler", s)
	}
}

// TestStartWithCPUAffinityRestoreFailure verifies that a restore failure does
// not widen the thread mask with all.Fill() and leaves the thread locked so Go
// terminates it when the goroutine exits.
func TestStartWithCPUAffinityRestoreFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		startErr error
		wantErr  bool
	}{
		{name: "start_succeeded", wantErr: false},
		{name: "start_failed", startErr: fmt.Errorf("launch failed"), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Fail the second schedSetaffinity call (the restore call).
			orig := schedSetaffinity
			t.Cleanup(func() { schedSetaffinity = orig })
			calls := 0
			schedSetaffinity = func(pid int, set *unix.CPUSet) error {
				calls++
				if calls == 2 {
					return unix.EINVAL
				}
				return orig(pid, set)
			}

			// Run on a dedicated goroutine so leaving the OS thread locked
			// terminates only that thread when the goroutine exits.
			cpu := firstAllowedCPU(t)
			domain := &cpuDomain{name: "test", cpus: []int{cpu}, cpuList: strconv.Itoa(cpu)}
			done := make(chan struct{})
			var (
				started bool
				err     error
				after   unix.CPUSet
				getErr  error
			)
			go func() {
				defer close(done)
				err = startWithCPUAffinity(domain, func() error {
					started = true
					return tc.startErr
				})
				getErr = unix.SchedGetaffinity(0, &after)
			}()
			<-done

			// Check return value, call count (no all.Fill() fallback), and pinned mask.
			if got, want := err != nil, tc.wantErr; got != want {
				t.Fatalf("startWithCPUAffinity error = %v, want error %t", err, want)
			}
			if !started {
				t.Error("start callback did not run")
			}
			if got, want := calls, 2; got != want {
				t.Errorf("schedSetaffinity calls = %d, want %d (set and failed restore only)", got, want)
			}
			if getErr != nil {
				t.Fatalf("SchedGetaffinity after restore failure: %v", getErr)
			}
			if after.Count() != 1 || !after.IsSet(cpu) {
				t.Errorf("thread affinity after restore failure = count %d (CPU %d set = %t), want still pinned to CPU %d",
					after.Count(), cpu, after.IsSet(cpu), cpu)
			}
		})
	}
}

// BenchmarkStartWithCPUAffinity measures the cost that pinning adds to
// starting an action, with a start function that does nothing.
func BenchmarkStartWithCPUAffinity(b *testing.B) {
	cpu := firstAllowedCPU(b)
	domain := &cpuDomain{name: "test", cpus: []int{cpu}, cpuList: strconv.Itoa(cpu)}
	start := func() error { return nil }
	for b.Loop() {
		if err := startWithCPUAffinity(domain, start); err != nil {
			b.Fatal(err)
		}
	}
}

// PinActionsToOneCPUForTest makes e start every action on one CPU that the
// calling thread may run on, and returns that CPU.
func PinActionsToOneCPUForTest(t *testing.T, e *Executor) int {
	t.Helper()
	cpu := firstAllowedCPU(t)
	s, err := newActionCPUScheduler([]cpuDomain{{name: "test", cpus: []int{cpu}, cpuList: strconv.Itoa(cpu)}}, e.MaxParallelism())
	if err != nil {
		t.Fatalf("newActionCPUScheduler: %v", err)
	}
	e.actionCPUScheduler = s
	return cpu
}

// firstAllowedCPU returns the lowest CPU that the calling thread may run on.
func firstAllowedCPU(tb testing.TB) int {
	tb.Helper()
	cpus, err := allowedCPUs()
	if err != nil {
		tb.Fatalf("allowedCPUs: %v", err)
	}
	return cpus[0]
}

// writeTopologyFile writes contents to the file name under the fake sysfs
// tree root, creating its parent directories.
func writeTopologyFile(t *testing.T, root, name, contents string) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(contents), 0644); err != nil {
		t.Fatalf("WriteFile(%q): %v", path, err)
	}
}
