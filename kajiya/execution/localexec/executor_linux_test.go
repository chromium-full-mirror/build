// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec_test

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/kajiya/execution/actionmetrics"
	"go.chromium.org/build/kajiya/execution/localexec"
)

// TestExecuteRunsActionOnCPUDomain checks that an action, started through
// nsjail, runs on the CPUs of the domain that the executor assigns to it.
func TestExecuteRunsActionOnCPUDomain(t *testing.T) {
	localexec.SkipUnlessNsjailWorks(t)

	// Run an action that prints its CPU affinity, on a single-CPU domain.
	cas := newTestCAS(t)
	executor := newTestExecutor(t, cas, time.Hour)
	cpu := localexec.PinActionsToOneCPUForTest(t, executor)
	args := []string{"/bin/sh", "-c", "grep Cpus_allowed_list: /proc/self/status"}
	ar, err := executor.Execute(loadAction(t, cas, putCommandAction(t, cas, args, nil)))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got, want := ar.GetExitCode(), int32(0); got != want {
		t.Fatalf("exit code = %d, want %d", got, want)
	}

	// Check that the action ran only on that CPU.
	d, err := digest.SHA256.FromProto(ar.GetStdoutDigest())
	if err != nil {
		t.Fatalf("stdout digest %v: %v", ar.GetStdoutDigest(), err)
	}
	stdout, err := cas.Get(digest.SHA256, d)
	if err != nil {
		t.Fatalf("cas.Get: %v", err)
	}
	if got, want := string(stdout), fmt.Sprintf("Cpus_allowed_list:\t%d\n", cpu); got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
}

// clone3HelperEnv makes the test binary act as the helper of
// TestExecuteWithoutClone3.
const clone3HelperEnv = "KAJIYA_TEST_CLONE3_HELPER"

// TestExecuteWithoutClone3 checks that, where a seccomp filter makes clone3
// fail with ENOSYS or EPERM, actions still run without cgroups and telemetry.
// Go needs clone3 to start a process in a cgroup. The filter can't be removed
// again, so each case runs in a copy of the test binary.
func TestExecuteWithoutClone3(t *testing.T) {
	localexec.SkipUnlessNsjailWorks(t)

	// As the helper, block clone3 with the requested errno and run two actions.
	if mode := os.Getenv(clone3HelperEnv); mode != "" {
		switch mode {
		case "ENOSYS":
			runWithoutClone3(t, unix.ENOSYS)
		case "EPERM":
			runWithoutClone3(t, unix.EPERM)
		default:
			t.Fatalf("unexpected %s=%q", clone3HelperEnv, mode)
		}
		return
	}

	// Run one helper per errno and pass on its result.
	for _, tc := range []struct {
		name  string
		errno string
	}{
		{name: "enosys", errno: "ENOSYS"},
		{name: "eperm", errno: "EPERM"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestExecuteWithoutClone3$", "-test.v")
			cmd.Env = append(os.Environ(), clone3HelperEnv+"="+tc.errno)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("helper: %v\n%s", err, out)
			}
			if skipped, ok := strings.CutPrefix(string(out), "=== RUN   TestExecuteWithoutClone3\n"); ok && strings.Contains(skipped, "--- SKIP") {
				t.Skipf("helper skipped:\n%s", out)
			}
		})
	}
}

// runWithoutClone3 installs a seccomp filter that makes clone3 fail with
// blockErrno in this process and every process it starts, and checks that an
// executor with action cgroups runs two actions without them.
func runWithoutClone3(t *testing.T, blockErrno unix.Errno) {
	// Create an executor that runs actions in cgroups.
	cas := newTestCAS(t)
	executor := newTestExecutor(t, cas, time.Hour)
	if !executor.ActionCgroupTelemetryEnabled() {
		t.Skip("action cgroups need a delegated cgroup v2 subtree, which the test process lacks")
	}

	// Block clone3. PR_SET_NO_NEW_PRIVS applies to the calling thread, which
	// must also be the one that installs the filter.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		t.Fatalf("PR_SET_NO_NEW_PRIVS: %v", err)
	}
	filter := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0}, // seccomp_data.nr
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 0, Jf: 1, K: unix.SYS_CLONE3},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(blockErrno)},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	}
	prog := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	if _, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&prog))); errno != 0 {
		t.Fatalf("seccomp: %v", errno)
	}

	// Run two actions, the first of which finds clone3 blocked, and check
	// that both succeed without telemetry.
	for i := range 2 {
		ar, err := executor.Execute(loadAction(t, cas, putCommandAction(t, cas, []string{"/bin/sh", "-c", fmt.Sprintf("exit %d", i)}, nil)))
		if err != nil {
			t.Fatalf("Execute of action %d: %v", i, err)
		}
		if got, want := ar.GetExitCode(), int32(i); got != want {
			t.Errorf("exit code of action %d = %d, want %d", i, got, want)
		}
		if _, found, _ := actionmetrics.TelemetryFromAuxiliaryMetadata(ar.GetExecutionMetadata().GetAuxiliaryMetadata()); found {
			t.Errorf("action %d has cgroup telemetry, want none", i)
		}
	}
	if executor.ActionCgroupTelemetryEnabled() {
		t.Error("ActionCgroupTelemetryEnabled = true after clone3 failed, want false")
	}
}
