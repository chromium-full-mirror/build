// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build linux

package localexec_test

import (
	"fmt"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"go.chromium.org/build/kajiya/execution/localexec"
)

// TestExecuteHandlesLargeArgv checks that an action with 3 MiB of arguments
// runs. Linux limits the arguments and environment of an exec to a quarter of
// the soft RLIMIT_STACK, and to 6 MiB at most, so at the common 8 MiB default,
// starting nsjail for such an action fails with E2BIG unless localexec.New
// raises the limit.
func TestExecuteHandlesLargeArgv(t *testing.T) {
	localexec.SkipUnlessNsjailWorks(t)

	// Pin the soft limit to 8 MiB, so that the test doesn't depend on the
	// ambient limit. Skip if the hard limit keeps New from raising the soft
	// limit to 24 MiB, the lowest that allows 6 MiB.
	var orig unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_STACK, &orig); err != nil {
		t.Fatalf("Getrlimit: %v", err)
	}
	if orig.Max != unix.RLIM_INFINITY && orig.Max < 24<<20 {
		t.Skipf("hard RLIMIT_STACK of %d bytes is too low", orig.Max)
	}
	pinned := orig
	pinned.Cur = 8 << 20
	if err := unix.Setrlimit(unix.RLIMIT_STACK, &pinned); err != nil {
		t.Fatalf("Setrlimit: %v", err)
	}
	t.Cleanup(func() { _ = unix.Setrlimit(unix.RLIMIT_STACK, &orig) })

	// Build 3 MiB of arguments for /bin/true, which ignores them.
	const wantBytes = 3 << 20
	args := []string{"/bin/true"}
	total := len(args[0]) + 1
	for i := 0; total < wantBytes; i++ {
		a := fmt.Sprintf("arg-%010d-padding-padding-padding", i)
		args = append(args, a)
		total += len(a) + 1
	}

	// Run the action with an executor that New created after the pinning.
	cas := newTestCAS(t)
	executor := newTestExecutor(t, cas, time.Minute)
	action := loadAction(t, cas, putCommandAction(t, cas, args, nil))
	ar, err := executor.Execute(action)
	if err != nil {
		t.Fatalf("Execute with %d arguments (%d bytes): %v", len(args), total, err)
	}
	if got, want := ar.GetExitCode(), int32(0); got != want {
		t.Errorf("exit code = %d, want %d", got, want)
	}
}
