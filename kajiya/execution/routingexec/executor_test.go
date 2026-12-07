// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package routingexec

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/execution"
	"go.chromium.org/build/kajiya/execution/model"
)

// fakeExecutor counts its Execute calls and returns a result whose stderr is
// its label, so that tests can tell which executor ran an action.
type fakeExecutor struct {
	label string
	calls atomic.Int32

	// maxParallelism is what MaxParallelism returns.
	maxParallelism int

	// gate, if not nil, makes each Execute call wait for a value from it
	// after counting the call, so that tests can hold actions running.
	gate chan struct{}
}

// Execute counts the call, waits on gate if it is set, and returns a result
// whose stderr is f.label.
func (f *fakeExecutor) Execute(_ *model.Action) (*repb.ActionResult, error) {
	f.calls.Add(1)
	if f.gate != nil {
		<-f.gate
	}
	return &repb.ActionResult{StderrRaw: []byte(f.label)}, nil
}

// MaxParallelism returns f.maxParallelism.
func (f *fakeExecutor) MaxParallelism() int { return f.maxParallelism }

// execute runs action on e as the execution service does: a local action
// holds its slot from AcquireSlot while Execute runs.
func execute(e *Executor, action *model.Action) (*repb.ActionResult, error) {
	release, err := e.AcquireSlot(action)
	if err != nil {
		return nil, err
	}
	defer release()
	return e.Execute(action)
}

// TestNewRejectsNilExecutor checks that New fails unless it gets both a local
// and an upstream executor.
func TestNewRejectsNilExecutor(t *testing.T) {
	for _, tc := range []struct {
		name            string
		local, upstream execution.ExecutorInterface
	}{
		{name: "nil_local", upstream: &fakeExecutor{}},
		{name: "nil_upstream", local: &fakeExecutor{maxParallelism: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := New(t.Context(), tc.local, tc.upstream, []string{"CppLink"}, nil); err == nil {
				t.Error("New succeeded, want an error")
			}
		})
	}
}

// TestNewRejectsUnlimitedLocalExecutor checks that New fails if the local
// executor's MaxParallelism reports no limit, from which New can't size its
// local slots.
func TestNewRejectsUnlimitedLocalExecutor(t *testing.T) {
	for _, tc := range []struct {
		name           string
		maxParallelism int
	}{
		{name: "zero", maxParallelism: 0},
		{name: "negative", maxParallelism: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := &fakeExecutor{maxParallelism: tc.maxParallelism}
			if _, err := New(t.Context(), local, &fakeExecutor{}, []string{"CppLink"}, nil); err == nil {
				t.Error("New succeeded, want an error")
			}
		})
	}
}

// TestExecuteRoutes checks which executor runs an action for combinations of
// selectors, action mnemonics and platforms. A matching mnemonic or platform
// property is enough to run an action locally.
func TestExecuteRoutes(t *testing.T) {
	large := []PlatformProperty{{Name: "pool", Value: "large"}}
	for _, tc := range []struct {
		name      string
		mnemonics []string
		props     []PlatformProperty
		mnemonic  string
		platform  map[string][]string
		wantLocal bool
	}{
		{
			name:      "mnemonic_match",
			mnemonics: []string{"CppLink"},
			mnemonic:  "CppLink",
			wantLocal: true,
		},
		{
			name:      "mnemonic_mismatch",
			mnemonics: []string{"CppLink"},
			mnemonic:  "CppCompile",
		},
		{
			name:      "empty_mnemonic_selects_nothing",
			mnemonics: []string{"CppLink", ""},
		},
		{
			name:      "property_match",
			props:     large,
			mnemonic:  "CppLink",
			platform:  map[string][]string{"pool": {"large"}},
			wantLocal: true,
		},
		{
			name:     "property_value_mismatch",
			props:    large,
			mnemonic: "CppLink",
			platform: map[string][]string{"pool": {"default"}},
		},
		{
			name:      "property_match_without_mnemonic_match",
			mnemonics: []string{"CppLink"},
			props:     large,
			mnemonic:  "Genrule",
			platform:  map[string][]string{"pool": {"large"}},
			wantLocal: true,
		},
		{
			name:     "no_selectors",
			mnemonic: "CppLink",
			platform: map[string][]string{"pool": {"large"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Execute one action through executors that count their calls.
			local := &fakeExecutor{label: "local", maxParallelism: 1}
			upstream := &fakeExecutor{label: "upstream"}
			e, err := New(t.Context(), local, upstream, tc.mnemonics, tc.props)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			ar, err := execute(e, &model.Action{Platform: tc.platform, ActionMnemonic: tc.mnemonic})
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}

			// Check that exactly the expected executor ran the action and
			// that its result came back.
			wantLabel, wantLocalCalls, wantUpstreamCalls := "upstream", int32(0), int32(1)
			if tc.wantLocal {
				wantLabel, wantLocalCalls, wantUpstreamCalls = "local", 1, 0
			}
			if got, want := string(ar.StderrRaw), wantLabel; got != want {
				t.Errorf("result from %q executor, want %q", got, want)
			}
			if got, want := local.calls.Load(), wantLocalCalls; got != want {
				t.Errorf("local calls = %d, want %d", got, want)
			}
			if got, want := upstream.calls.Load(), wantUpstreamCalls; got != want {
				t.Errorf("upstream calls = %d, want %d", got, want)
			}
		})
	}
}

// TestLocalExecutorParallelismCap checks that at most the local executor's
// MaxParallelism local actions run at once, that a queued action starts when
// a running one finishes, and that forwarded actions don't wait for a local
// slot.
func TestLocalExecutorParallelismCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Start more local actions than the cap allows. Each one that gets to
		// run blocks until the test releases it.
		const limit, n = 2, 5
		local := &fakeExecutor{label: "local", maxParallelism: limit, gate: make(chan struct{})}
		upstream := &fakeExecutor{label: "upstream"}
		e, err := New(t.Context(), local, upstream, []string{"CppLink"}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		var wg sync.WaitGroup
		for range n {
			wg.Go(func() {
				if _, err := execute(e, &model.Action{ActionMnemonic: "CppLink"}); err != nil {
					t.Errorf("Execute: %v", err)
				}
			})
		}

		// Once every goroutine blocks, only the cap's worth of actions may
		// have reached the local executor.
		synctest.Wait()
		if got, want := local.calls.Load(), int32(limit); got != want {
			t.Errorf("local actions started = %d, want %d", got, want)
		}

		// Check that a forwarded action runs while all local slots are taken.
		if _, err := execute(e, &model.Action{ActionMnemonic: "CppCompile"}); err != nil {
			t.Errorf("Execute: %v", err)
		}
		if got, want := upstream.calls.Load(), int32(1); got != want {
			t.Errorf("upstream calls = %d, want %d", got, want)
		}

		// Finish one local action, which lets exactly one queued action start.
		local.gate <- struct{}{}
		synctest.Wait()
		if got, want := local.calls.Load(), int32(limit+1); got != want {
			t.Errorf("local actions started after one finished = %d, want %d", got, want)
		}

		// Finish the rest.
		for range n - 1 {
			local.gate <- struct{}{}
		}
		wg.Wait()
		if got, want := local.calls.Load(), int32(n); got != want {
			t.Errorf("total local calls = %d, want %d", got, want)
		}
	})
}

// TestLocalWaitFailsWhenContextDone checks that, once the context given to New
// is done, a local action waiting for a slot and one that arrives later, when
// a slot is free, fail with UNAVAILABLE without running.
func TestLocalWaitFailsWhenContextDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Take the only local slot with an action that blocks until released.
		ctx, cancel := context.WithCancel(t.Context())
		local := &fakeExecutor{label: "local", maxParallelism: 1, gate: make(chan struct{})}
		e, err := New(ctx, local, &fakeExecutor{label: "upstream"}, []string{"CppLink"}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		var wg sync.WaitGroup
		wg.Go(func() {
			if _, err := execute(e, &model.Action{ActionMnemonic: "CppLink"}); err != nil {
				t.Errorf("Execute of the running action: %v", err)
			}
		})
		synctest.Wait()

		// Queue a second action, then cancel the context it waits under.
		errc := make(chan error, 1)
		go func() {
			_, err := execute(e, &model.Action{ActionMnemonic: "CppLink"})
			errc <- err
		}()
		synctest.Wait()
		cancel()
		err = <-errc
		if got, want := status.Code(err), codes.Unavailable; got != want {
			t.Errorf("Execute of the queued action: status code = %s, want %s (err: %v)", got, want, err)
		}

		// Release the running action, and start another local action now
		// that its slot is free.
		local.gate <- struct{}{}
		wg.Wait()
		_, err = execute(e, &model.Action{ActionMnemonic: "CppLink"})
		if got, want := status.Code(err), codes.Unavailable; got != want {
			t.Errorf("Execute after the cancellation: status code = %s, want %s (err: %v)", got, want, err)
		}

		// Check that only the first action ran.
		if got, want := local.calls.Load(), int32(1); got != want {
			t.Errorf("local calls = %d, want %d", got, want)
		}
	})
}
