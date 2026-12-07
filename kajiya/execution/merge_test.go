// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package execution

import (
	"testing"
	"testing/synctest"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"
)

// TestExecutionGroupPanicFailsEveryCall checks that a panic in an execution's
// function fails every call that shares it with Internal.
func TestExecutionGroupPanicFailsEveryCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Start a call whose function panics once released.
		var g executionGroup
		release := make(chan struct{})
		errs := make(chan error, 2)
		go func() {
			_, err := g.do("key", func() {}, func(func()) (*repb.ActionResult, error) {
				<-release
				panic("boom")
			})
			errs <- err
		}()
		synctest.Wait()

		// Merge a second call into it, and let the function panic.
		go func() {
			_, err := g.do("key", func() {}, func(func()) (*repb.ActionResult, error) {
				t.Error("the merged call ran its own function")
				return &repb.ActionResult{}, nil
			})
			errs <- err
		}()
		synctest.Wait()
		close(release)

		// Check that both calls fail with Internal.
		for i := range 2 {
			err := <-errs
			if got, want := status.Code(err), codes.Internal; got != want {
				t.Errorf("call %d: code = %v, want %v (err = %v)", i+1, got, want, err)
			}
		}
	})
}

// TestExecutionGroupRunsAgainAfterDone checks that a call that comes after the
// execution for its key finished runs a new execution, rather than getting
// the earlier outcome.
func TestExecutionGroupRunsAgainAfterDone(t *testing.T) {
	// Run two calls with the same key, one after the other.
	var g executionGroup
	var outcomes []int32
	for i := range 2 {
		ar, err := g.do("key", func() {}, func(started func()) (*repb.ActionResult, error) {
			started()
			return &repb.ActionResult{ExitCode: int32(i)}, nil
		})
		if err != nil {
			t.Fatalf("call %d: %v", i+1, err)
		}
		outcomes = append(outcomes, ar.GetExitCode())
	}

	// Check that each got the outcome of its own function.
	for i, got := range outcomes {
		if want := int32(i); got != want {
			t.Errorf("call %d: ExitCode = %d, want %d", i+1, got, want)
		}
	}
}

// TestExecutionGroupOnStartedNeedsStart checks that a call's onStarted runs
// only once the execution calls started.
func TestExecutionGroupOnStartedNeedsStart(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start bool
	}{
		{name: "started", start: true},
		{name: "not_started", start: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Run a call whose function calls started or not.
			var g executionGroup
			ran := false
			if _, err := g.do("key", func() { ran = true }, func(started func()) (*repb.ActionResult, error) {
				if tc.start {
					started()
				}
				return &repb.ActionResult{}, nil
			}); err != nil {
				t.Fatalf("do: %v", err)
			}

			// Check whether onStarted ran.
			if got, want := ran, tc.start; got != want {
				t.Errorf("onStarted ran = %t, want %t", got, want)
			}
		})
	}
}
