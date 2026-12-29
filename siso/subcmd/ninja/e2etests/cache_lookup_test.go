// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package e2etests

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/build/cachestore"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/reapi/reapitest"
	"go.chromium.org/build/siso/sync/syncbuf"
)

// silentCacheStore is a cache store whose action cache gives no answer.
// Once slots lookups are in flight, the first giveUp lookups fail and the
// rest block until canceled.
type silentCacheStore struct {
	cachestore.CacheStore
	slots      int32
	giveUp     int32
	lookups    atomic.Int32
	slotsTaken chan struct{}
}

func (s *silentCacheStore) GetActionResult(ctx context.Context, _ digest.Digest) (*rpb.ActionResult, error) {
	n := s.lookups.Add(1)
	if n == s.slots {
		close(s.slotsTaken)
	}
	if n > s.giveUp {
		<-ctx.Done()
		return nil, context.Cause(ctx)
	}
	select {
	case <-s.slotsTaken:
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
	return nil, reapi.LookupError{
		Service:  "action cache",
		Address:  "fake",
		Attempts: 7,
		Elapsed:  time.Minute,
		Err:      context.DeadlineExceeded,
	}
}

// When the action cache gives no answer, the build ends with the first
// step whose lookup fails, whatever -k allows. It reports that step
// only, cancels the steps that wait for their lookups and starts no
// other step, and no step runs remotely or locally.
func TestBuild_KeepGoing_CacheWithoutAnswer(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	buildWithSilentCache(t, false, false)
}

// Lookups that started together give up together. The build still
// reports only one of their steps.
func TestBuild_KeepGoing_CacheWithoutAnswer_Together(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	buildWithSilentCache(t, true, false)
}

// When the steps whose lookups give up together are the last ones of
// the build, the build still reports the lookup's failure, even though
// the remaining steps exit as canceled and leave nothing else running.
func TestBuild_KeepGoing_CacheWithoutAnswer_LastSteps(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	buildWithSilentCache(t, true, true)
}

// buildWithSilentCache builds 30 steps with a silentCacheStore. together
// makes the lookups of all step slots give up at the same time. lastSteps
// builds only as many steps as there are step slots, so that no step is
// left to start.
func buildWithSilentCache(t *testing.T, together, lastSteps bool) {
	// A build that waits for a hanging lookup ends with ctx.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	dir := tempDir(t)
	setupFiles(t, dir, "TestBuild_KeepGoing_CacheWithoutAnswer", nil)

	var calls reapitest.Calls
	var ds build.DataSource
	ds.Client = reapitest.New(ctx, t, &reapitest.Fake{ServerOptions: calls.ServerOptions()})
	defer func() {
		if err := ds.Close(context.WithoutCancel(ctx)); err != nil {
			t.Error(err)
		}
	}()
	opt, graph, cleanup := setupBuild(ctx, t, dir, hashfs.Option{DataSource: ds})
	defer cleanup()
	targets := []string{"all"}
	if lastSteps {
		opt.Limits.Step = 2
		targets = nil
		for i := range opt.Limits.Step {
			targets = append(targets, fmt.Sprintf("gen/out%d", i+1))
		}
	}
	store := &silentCacheStore{
		CacheStore: ds.Client.CacheStore(),
		slots:      int32(opt.Limits.Step),
		giveUp:     1,
		slotsTaken: make(chan struct{}),
	}
	if together {
		store.giveUp = store.slots
	}
	cache, err := build.NewCache(ctx, build.CacheOptions{
		Store:      store,
		EnableRead: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	opt.REAPIClient = ds.Client
	opt.Cache = cache
	opt.RECacheEnableRead = true
	opt.FailuresAllowed = math.MaxInt
	var outputLog syncbuf.Buffer
	opt.OutputLogWriter = &outputLog

	b, err := build.New(ctx, graph, opt)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	err = b.Build(ctx, "build", targets...)
	if _, ok := errors.AsType[reapi.LookupError](err); !ok {
		t.Errorf("Build error = %v, want a LookupError", err)
	}
	if got := store.lookups.Load(); got != store.slots {
		t.Errorf("the build looked up %d steps, want %d, one per step slot", got, store.slots)
	}
	if got := b.Stats().Fail; got != 1 {
		t.Errorf("stats.Fail = %d, want 1", got)
	}
	if got := strings.Count(outputLog.String(), " did not answer in "); got != 1 {
		t.Errorf("the output log names the lookup's failure %d times, want once:\n%s", got, outputLog.String())
	}
	if got := calls.Methods(); len(got) != 0 {
		t.Errorf("the server got requests for %v, want none", got)
	}
}
