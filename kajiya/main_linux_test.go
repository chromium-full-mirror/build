// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// goMaxProcsHelperEnv is the environment variable that makes
// TestGoMaxProcsUpdateHelperProcess run.
const goMaxProcsHelperEnv = "KAJIYA_GOMAXPROCS_UPDATE_HELPER"

// TestConfigureGoMaxProcsKeepsUpdates checks that configureGoMaxProcs leaves
// alone a GOMAXPROCS that the cap doesn't lower, so that the runtime still
// lowers it when the CPU affinity of the process shrinks. The check
// restricts the CPU affinity of its whole process, so it runs in a new one.
func TestConfigureGoMaxProcsKeepsUpdates(t *testing.T) {
	// Run TestGoMaxProcsUpdateHelperProcess with the runtime's GOMAXPROCS
	// updates on, whatever GODEBUG says.
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestGoMaxProcsUpdateHelperProcess$", "-test.v")
	cmd.Env = append(os.Environ(), goMaxProcsHelperEnv+"=1", "GODEBUG="+os.Getenv("GODEBUG")+",updatemaxprocs=1")
	output, err := cmd.CombinedOutput()

	// Check that the helper ran and saw the update.
	if strings.Contains(string(output), "--- SKIP") {
		t.Skipf("helper skipped:\n%s", output)
	}
	if err != nil {
		t.Fatalf("helper failed: %v\n%s", err, output)
	}
}

// TestGoMaxProcsUpdateHelperProcess calls configureGoMaxProcs(0) with the
// runtime's default GOMAXPROCS, restricts its process to one CPU, and fails
// unless the runtime lowers GOMAXPROCS to 1 within 10 seconds. It does
// nothing unless goMaxProcsHelperEnv is set.
func TestGoMaxProcsUpdateHelperProcess(t *testing.T) {
	if os.Getenv(goMaxProcsHelperEnv) != "1" {
		return
	}

	// Return to the default GOMAXPROCS and its updates, as at the start of
	// Kajiya, which the testing package stops by setting GOMAXPROCS. Then
	// configure it with the cap, which must not lower it.
	runtime.SetDefaultGOMAXPROCS()
	if start := runtime.GOMAXPROCS(0); start < 2 || start > defaultGoMaxProcsCap {
		t.Skipf("default GOMAXPROCS is %d; the check needs 2 to %d", start, defaultGoMaxProcsCap)
	}
	configureGoMaxProcs(0)

	// Pick the lowest CPU that the process may run on.
	var allowed, one unix.CPUSet
	if err := unix.SchedGetaffinity(0, &allowed); err != nil {
		t.Fatalf("SchedGetaffinity: %v", err)
	}
	cpu := 0
	for !allowed.IsSet(cpu) {
		cpu++
	}
	one.Set(cpu)

	// Restrict every thread to that CPU, again on each poll to catch the
	// threads that started meanwhile, until the runtime, which checks about
	// once a second, adjusts GOMAXPROCS.
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		restrictThreads(t, &one)
		if runtime.GOMAXPROCS(0) == 1 {
			return
		}
	}
	t.Errorf("GOMAXPROCS = %d after restricting the process to one CPU, want 1", runtime.GOMAXPROCS(0))
}

// restrictThreads sets the CPU affinity of every thread of the process to
// set. Threads that exit meanwhile don't matter.
func restrictThreads(t *testing.T, set *unix.CPUSet) {
	t.Helper()
	tasks, err := os.ReadDir("/proc/self/task")
	if err != nil {
		t.Fatalf("list threads: %v", err)
	}
	for _, task := range tasks {
		tid, err := strconv.Atoi(task.Name())
		if err != nil {
			t.Fatalf("parse thread ID %q: %v", task.Name(), err)
		}
		if err := unix.SchedSetaffinity(tid, set); err != nil && err != unix.ESRCH {
			t.Fatalf("set the CPU affinity of thread %d: %v", tid, err)
		}
	}
}

// TestKeepPprofAfterShutdownOnTerminal checks that keepPprofAfterShutdown
// keeps pprof alive after shutdown when stdin is a terminal.
func TestKeepPprofAfterShutdownOnTerminal(t *testing.T) {
	if got, want := keepPprofAfterShutdown(openPTY(t)), true; got != want {
		t.Errorf("keepPprofAfterShutdown = %t, want %t", got, want)
	}
}

// openPTY returns the terminal end of a new pseudo-terminal. It skips the test
// if the system can't create one.
func openPTY(t *testing.T) *os.File {
	t.Helper()

	// Create a pseudo-terminal.
	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("can't create a pseudo-terminal: %v", err)
	}
	t.Cleanup(func() { _ = ptmx.Close() })

	// Unlock its terminal end and look up its number.
	if err := unix.IoctlSetPointerInt(int(ptmx.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatalf("unlock pseudo-terminal: %v", err)
	}
	n, err := unix.IoctlGetUint32(int(ptmx.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatalf("get pseudo-terminal number: %v", err)
	}

	// Open the terminal end without making it the test's controlling
	// terminal.
	pts, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("open pseudo-terminal: %v", err)
	}
	t.Cleanup(func() { _ = pts.Close() })
	return pts
}
