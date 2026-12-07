// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec_test

import (
	"fmt"
	"testing"
	"time"

	"go.chromium.org/build/hashigo/digest"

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
