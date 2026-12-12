// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/build/cachestore"
	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/reapitest"
)

// cancelPoint cancels the ctx of a step from a hook that the step calls
// during its run, and checks that the step stops there.
type cancelPoint struct {
	ctx        context.Context
	cancel     context.CancelFunc
	step       *Step
	expansions *atomic.Int32

	once     sync.Once
	reached  bool
	phase    stepPhase
	expanded int32
}

func newCancelPoint(t *testing.T, step *Step, expansions *atomic.Int32) *cancelPoint {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	return &cancelPoint{ctx: ctx, cancel: cancel, step: step, expansions: expansions}
}

// cancelNow cancels the ctx and records the step's phase and expansions.
func (c *cancelPoint) cancelNow() {
	c.cancelIn(c.step.phase())
}

// cancelIn is like cancelNow, but records phase as the phase that the
// step stops in, for a hook called just before the step enters it.
func (c *cancelPoint) cancelIn(phase stepPhase) {
	c.once.Do(func() {
		c.reached = true
		c.phase = phase
		c.expanded = c.expansions.Load()
		c.cancel()
	})
}

// check checks that the step reached the cancel point, that its run
// returned err wrapping context.Canceled, and that the step neither
// expanded its inputs again nor moved on to another phase (such as local
// input preparation or remote execution) after the cancellation.
func (c *cancelPoint) check(t *testing.T, err error) {
	t.Helper()
	if !c.reached {
		t.Fatalf("run=%v; didn't reach the cancel point", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("run=%v; want %v", err, context.Canceled)
	}
	if got := c.step.phase(); got != c.phase {
		t.Errorf("phase=%s; want %s", got, c.phase)
	}
	if got := c.expansions.Load(); got != c.expanded {
		t.Errorf("expanded %d times; want %d", got, c.expanded)
	}
}

// cancelingCacheStore is a CacheStore whose GetActionResult calls
// onGet, if set, and fails with the ctx error.
type cancelingCacheStore struct {
	cachestore.CacheStore
	onGet func()
}

func (s *cancelingCacheStore) GetActionResult(ctx context.Context, d digest.Digest) (*rpb.ActionResult, error) {
	if s.onGet == nil {
		return s.CacheStore.GetActionResult(ctx, d)
	}
	s.onGet()
	return nil, context.Cause(ctx)
}

// cancelingTwoPhaseCaching is a twoPhaseCaching whose lookups call
// onCheck and fail with the ctx error.
type cancelingTwoPhaseCaching struct {
	fakeTwoPhaseCaching
	onCheck func()
}

func (c cancelingTwoPhaseCaching) Check(ctx context.Context, _ string, _ *Step) error {
	c.onCheck()
	return context.Cause(ctx)
}

// canceledTest is a remote step that counts how often its inputs are
// expanded, and a Builder with a remote cache and one preproc slot, so
// a test can hold the slot.
type canceledTest struct {
	*cancelPoint
	b     *Builder
	store *cancelingCacheStore
	// onExpand, if set, is called when the step's inputs are expanded.
	onExpand func()
}

func newCanceledTest(t *testing.T, mod func(*Options)) *canceledTest {
	t.Helper()
	env := newRacingTestEnv(t, &reapitest.Fake{})
	store := &cancelingCacheStore{CacheStore: env.cachestore}
	cache, err := NewCache(t.Context(), CacheOptions{Store: store, EnableRead: true})
	if err != nil {
		t.Fatal(err)
	}
	b := env.newBuilder(t, func(opts *Options) {
		opts.Cache = cache
		opts.RECacheEnableRead = true
		opts.Limits.Preproc = 1
		opts.Limits.TwoPhaseCache = 1
		if mod != nil {
			mod(opts)
		}
	})
	cmd := &execute.Cmd{
		Args:          []string{"/bin/sh", "-c", "touch out.txt"},
		Outputs:       []path.Path{"out.txt"},
		WorkspaceRoot: env.dir,
		HashFS:        env.hashFS,
		CmdHash:       []byte("cmdhash"),
		Pure:          true,
		Platform:      map[string]string{"container-image": "docker://ubuntu"},
	}
	cmd.InitOutputs()
	step := newRacingTestStep(cmd, []string{"out.txt"})
	ct := &canceledTest{b: b, store: store}
	expansions := new(atomic.Int32)
	step.def = fakeStepDef{
		actionName: "gen",
		outputs:    path.Paths([]string{"out.txt"}),
		expandedInputs: func(context.Context) []path.Path {
			expansions.Add(1)
			if ct.onExpand != nil {
				ct.onExpand()
			}
			return nil
		},
	}
	ct.cancelPoint = newCancelPoint(t, step, expansions)
	return ct
}

// holdPreproc holds the only preproc slot until the test ends, so that
// preprocCmd fails once ctx is canceled.
func (ct *canceledTest) holdPreproc(t *testing.T) {
	t.Helper()
	_, done, err := ct.b.preprocSema.WaitAcquire(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { done(nil) })
}

// TestRunRemote_CanceledTwoPhaseCacheLookup checks that runRemote
// doesn't go on to preprocCmd when ctx is canceled during the two
// phase cache lookup.
func TestRunRemote_CanceledTwoPhaseCacheLookup(t *testing.T) {
	SetExperimentForTest("two-phase-caching")
	t.Cleanup(func() { SetExperimentForTest("") })
	ct := newCanceledTest(t, nil)
	ct.b.twoPhaseCaching = cancelingTwoPhaseCaching{onCheck: ct.cancelNow}
	// Without sources, preprocCmd would expand the inputs with
	// ExpandedInputs.
	ct.step.cmd.Deps = "gcc"
	ct.step.cmd.Args = []string{"clang++", "-c", "-o", "out.txt"}

	err := ct.b.runRemote(ct.ctx, ct.step)
	ct.check(t, err)
	if got := ct.expansions.Load(); got != 0 {
		t.Errorf("expanded %d times; want 0", got)
	}
}

// TestRunRemote_CanceledCacheLookup checks that runRemote doesn't run
// a step remotely when ctx is canceled during the remote cache lookup.
func TestRunRemote_CanceledCacheLookup(t *testing.T) {
	ct := newCanceledTest(t, nil)
	ct.store.onGet = ct.cancelNow

	err := ct.b.runRemote(ct.ctx, ct.step)
	ct.check(t, err)
}

// TestRunRemote_CanceledCacheLookupCacheOnly checks that runRemote
// with remote execution disabled doesn't run a step locally when ctx
// is canceled during the remote cache lookup.
func TestRunRemote_CanceledCacheLookupCacheOnly(t *testing.T) {
	ct := newCanceledTest(t, func(opts *Options) {
		opts.REExecEnable = false
	})
	ct.store.onGet = ct.cancelNow

	err := ct.b.runRemote(ct.ctx, ct.step)
	ct.check(t, err)
	if ct.step.metrics.IsLocal {
		t.Error("IsLocal=true; want false")
	}
}

// TestRunRemote_CanceledPreprocFastLocal checks that runRemote doesn't
// run a step as fast local when ctx is canceled during preprocCmd.
func TestRunRemote_CanceledPreprocFastLocal(t *testing.T) {
	ct := newCanceledTest(t, func(opts *Options) {
		opts.Limits.FastLocal = 1
	})
	ct.holdPreproc(t)
	// preprocCmd expands the inputs, then waits for the held slot in
	// stepPreproc.
	ct.onExpand = func() { ct.cancelIn(stepPreproc) }

	err := ct.b.runRemote(ct.ctx, ct.step)
	ct.check(t, err)
	if ct.step.metrics.FastLocal {
		t.Error("FastLocal=true; want false")
	}
}

// TestRunRemote_DeadlineExceededNoFallback checks that runRemote
// doesn't expand the inputs of a step or fall back to local execution
// when ctx's deadline has passed.
func TestRunRemote_DeadlineExceededNoFallback(t *testing.T) {
	ct := newCanceledTest(t, nil)

	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	err := ct.b.runRemote(ctx, ct.step)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("runRemote=%v; want %v", err, context.DeadlineExceeded)
	}
	if got := ct.expansions.Load(); got != 0 {
		t.Errorf("expanded %d times; want 0", got)
	}
	if ct.step.metrics.Fallback {
		t.Error("Fallback=true; want false")
	}
}

// TestRunRacing_CanceledPreproc checks that runRacing doesn't run a
// step locally when ctx is canceled during preprocCmd.
func TestRunRacing_CanceledPreproc(t *testing.T) {
	ct := newCanceledTest(t, nil)
	ct.holdPreproc(t)
	// preprocCmd expands the inputs, then waits for the held slot in
	// stepPreproc.
	ct.onExpand = func() { ct.cancelIn(stepPreproc) }

	err := ct.b.runRacing(ct.ctx, ct.step)
	ct.check(t, err)
}

// TestRunRacing_CanceledCacheLookup checks that runRacing doesn't
// start racing when ctx is canceled during the remote cache lookup.
func TestRunRacing_CanceledCacheLookup(t *testing.T) {
	ct := newCanceledTest(t, nil)
	ct.store.onGet = ct.cancelNow

	err := ct.b.runRacing(ct.ctx, ct.step)
	ct.check(t, err)
	if ct.step.metrics.Racing {
		t.Error("Racing=true; want false")
	}
}

// TestExecLocal_Canceled checks that execLocal doesn't expand the
// inputs of a step whose ctx is canceled.
func TestExecLocal_Canceled(t *testing.T) {
	ct := newCanceledTest(t, nil)
	ct.cancelNow()

	err := ct.b.execLocal(ct.ctx, ct.step)
	ct.check(t, err)
}

// TestExecLocal_CanceledTwoPhaseCaching checks that execLocal doesn't
// start the two phase cache lookup of a step whose ctx is canceled:
// the phase stays stepPhaseNone, while the lookup sets stepCacheCheck
// before it waits for a slot.
func TestExecLocal_CanceledTwoPhaseCaching(t *testing.T) {
	SetExperimentForTest("two-phase-caching")
	t.Cleanup(func() { SetExperimentForTest("") })
	ct := newCanceledTest(t, nil)
	ct.b.twoPhaseCaching = fakeTwoPhaseCaching{}
	// A local step, so execLocal does the two phase cache lookup.
	ct.step.cmd.Pure = false
	ct.cancelNow()

	err := ct.b.execLocal(ct.ctx, ct.step)
	ct.check(t, err)
	if got := ct.step.phase(); got != stepPhaseNone {
		t.Errorf("phase=%s; want %s", got, stepPhaseNone)
	}
}

// TestExecLocal_CanceledTwoPhaseCacheLookup checks that execLocal
// doesn't expand the inputs of a step whose ctx is canceled during its
// two phase cache lookup.
func TestExecLocal_CanceledTwoPhaseCacheLookup(t *testing.T) {
	SetExperimentForTest("two-phase-caching")
	t.Cleanup(func() { SetExperimentForTest("") })
	ct := newCanceledTest(t, nil)
	ct.b.twoPhaseCaching = cancelingTwoPhaseCaching{onCheck: ct.cancelNow}
	// A local step, so execLocal does the two phase cache lookup.
	ct.step.cmd.Pure = false

	err := ct.b.execLocal(ct.ctx, ct.step)
	ct.check(t, err)
	if got := ct.expansions.Load(); got != 0 {
		t.Errorf("expanded %d times; want 0", got)
	}
}

// TestPreprocCmd_Canceled checks that preprocCmd doesn't expand the
// inputs of a step whose ctx is canceled.
func TestPreprocCmd_Canceled(t *testing.T) {
	ct := newCanceledTest(t, nil)
	ct.cancelNow()

	err := preprocCmd(ct.ctx, ct.b, ct.step)
	ct.check(t, err)
}
