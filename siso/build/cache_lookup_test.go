// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/reapi/reapitest"
)

const getActionResultMethod = rpb.ActionCache_GetActionResult_FullMethodName

// cacheLookupTest is a builder with one remote step, and a fake REAPI
// server whose action cache answers as the test decides.
type cacheLookupTest struct {
	env     *racingTestEnv
	b       *Builder
	calls   *reapitest.Calls
	stepDef fakeStepDef
	// outPath is the step's output on disk. Only a local run of the
	// step's command creates it.
	outPath string
}

// answerLookups returns a reapitest.Calls.Answer that answers request n
// (1-based) of GetActionResult with f, and leaves the other methods to
// the fake server.
func answerLookups(f func(ctx context.Context, n int) error) func(context.Context, string, int) error {
	return func(ctx context.Context, method string, n int) error {
		if method != getActionResultMethod {
			return nil
		}
		return f(ctx, n)
	}
}

// newCacheLookupTest must run in a synctest bubble. answer is the fake
// server's reapitest.Calls.Answer, and mod adjusts the builder's options.
func newCacheLookupTest(t *testing.T, answer func(ctx context.Context, method string, n int) error, mod func(*Options)) *cacheLookupTest {
	t.Helper()
	ctx := t.Context()
	calls := &reapitest.Calls{Answer: answer}
	env := newRacingTestEnv(t, &reapitest.Fake{
		Bufconn:       true,
		ServerOptions: calls.ServerOptions(),
	})
	cache, err := NewCache(ctx, CacheOptions{
		Store:      env.reclient.CacheStore(),
		EnableRead: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	b := env.newBuilder(t, func(opts *Options) {
		opts.Cache = cache
		opts.RECacheEnableRead = true
		if mod != nil {
			mod(opts)
		}
	})
	b.plan = &plan{closed: true}
	b.stats = newStats(1)

	outRel := "out/siso/out.txt"
	if err := os.MkdirAll(filepath.Join(env.dir, "out/siso"), 0755); err != nil {
		t.Fatal(err)
	}
	return &cacheLookupTest{
		env:   env,
		b:     b,
		calls: calls,
		stepDef: fakeStepDef{
			actionName: "gen",
			command:    "touch out.txt",
			outputs:    []path.Path{path.Path(outRel)},
			pure:       true,
			platform:   map[string]string{"container-image": "docker://ubuntu"},
		},
		outPath: filepath.Join(env.dir, outRel),
	}
}

// seedActionCache stores a result for the step in the fake server's
// action cache.
func (lt *cacheLookupTest) seedActionCache(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	manifest := lt.b.newStepManifest(ctx, lt.stepDef)
	cmd := newCmd(ctx, lt.b, lt.stepDef, manifest)
	ds := blob.NewStore()
	actionDigest, err := cmd.Digest(ctx, ds)
	if err != nil {
		t.Fatal(err)
	}
	output := blob.FromBytes(lt.env.hashFS.DigestFunction(), "out.txt", []byte("cached output"))
	ds.Set(output)
	if _, err := lt.env.reclient.UploadAll(ctx, ds); err != nil {
		t.Fatal(err)
	}
	err = lt.env.reclient.UpdateActionResult(ctx, actionDigest, &rpb.ActionResult{
		OutputFiles: []*rpb.OutputFile{{Path: "out.txt", Digest: output.Digest().Proto()}},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func (lt *cacheLookupTest) runStep(t *testing.T) (*Step, error) {
	t.Helper()
	step := &Step{
		state: &stepState{},
		def:   lt.stepDef,
	}
	return step, lt.b.runStep(t.Context(), step)
}

func hangingCache(ctx context.Context, _ int) error {
	<-ctx.Done()
	return status.FromContextError(ctx.Err()).Err()
}

func unavailableCache(context.Context, int) error {
	return status.Error(codes.Unavailable, "backend unavailable")
}

// cacheLookupStrategies are the ways in which a builder runs a remote
// step after a cache miss.
var cacheLookupStrategies = []struct {
	name string
	mod  func(*Options)
	// racing runs the step with runRacing.
	racing bool
}{
	{name: "remote"},
	{name: "fast_local", mod: func(opts *Options) { opts.Limits.FastLocal = 1 }},
	{name: "racing", racing: true},
	{name: "cache_only", mod: func(opts *Options) { opts.REExecEnable = false }},
}

// When the action cache gives no answer, the step fails with a message
// that says so. It must not run remotely or locally, and it must not
// send anything but lookups.
func TestRunStep_CacheLookupWithoutAnswer(t *testing.T) {
	for _, strategy := range cacheLookupStrategies {
		for _, tc := range []struct {
			name        string
			answer      func(ctx context.Context, n int) error
			maxRequests int
		}{
			{name: "hangs", answer: hangingCache, maxRequests: 7},
			{name: "unavailable", answer: unavailableCache, maxRequests: 11},
		} {
			t.Run(strategy.name+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					lt := newCacheLookupTest(t, answerLookups(tc.answer), strategy.mod)
					lt.b.racingEnabled = strategy.racing

					start := time.Now()
					_, err := lt.runStep(t)
					elapsed := time.Since(start)

					if _, ok := errors.AsType[reapi.LookupError](err); !ok {
						t.Fatalf("runStep error = %v, want a LookupError", err)
					}
					for _, want := range []string{"the action cache at ", " did not answer in ", "check the network connection"} {
						if !strings.Contains(err.Error(), want) {
							t.Errorf("runStep error = %q, want it to contain %q", err, want)
						}
					}
					if elapsed > 60*time.Second {
						t.Errorf("runStep took %s, want at most 60s", elapsed)
					}
					if got, want := lt.calls.Methods(), []string{getActionResultMethod}; !slices.Equal(got, want) {
						t.Errorf("the server got requests for %v, want only %v", got, want)
					}
					if got := lt.calls.Count(getActionResultMethod); got > tc.maxRequests {
						t.Errorf("the server got %d lookups, want at most %d", got, tc.maxRequests)
					}
					if _, err := os.Lstat(lt.outPath); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("Lstat(%q) = %v, want no output, because the step must not run locally", lt.outPath, err)
					}
				})
			})
		}
	}
}

// unansweredDeps is a depsProcessor whose check of a subtree in the CAS
// gets no answer.
type unansweredDeps struct{ depsDepfile }

func (unansweredDeps) DepsCmd(context.Context, *Builder, *Step) ([]path.Path, error) {
	return nil, reapi.LookupError{Service: "CAS", Address: "fake", Attempts: 6, Elapsed: time.Minute, Err: context.DeadlineExceeded}
}

// When the CAS gives no answer while a step collects its inputs, the
// step fails like one whose cache lookup got none: it must not run
// locally, and it must not send anything.
func TestRunStep_InputsWithoutAnswer(t *testing.T) {
	depsProcessors["unanswered"] = unansweredDeps{}
	t.Cleanup(func() { delete(depsProcessors, "unanswered") })
	for _, strategy := range cacheLookupStrategies {
		t.Run(strategy.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lt := newCacheLookupTest(t, nil, strategy.mod)
				lt.b.racingEnabled = strategy.racing
				lt.stepDef.bindings = map[string]string{"deps": "unanswered"}

				_, err := lt.runStep(t)

				if _, ok := errors.AsType[reapi.LookupError](err); !ok {
					t.Fatalf("runStep error = %v, want a LookupError", err)
				}
				if got := lt.calls.Methods(); len(got) != 0 {
					t.Errorf("the server got requests for %v, want none", got)
				}
				if _, err := os.Lstat(lt.outPath); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("Lstat(%q) = %v, want no output, because the step must not run locally", lt.outPath, err)
				}
			})
		})
	}
}

// A lookup that the action cache answers on a later attempt is a cache
// hit like any other.
func TestRunStep_CacheLookupAnswersOnThirdAttempt(t *testing.T) {
	for _, strategy := range cacheLookupStrategies {
		t.Run(strategy.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lt := newCacheLookupTest(t, answerLookups(func(ctx context.Context, n int) error {
					if n < 3 {
						return unavailableCache(ctx, n)
					}
					return nil
				}), strategy.mod)
				lt.b.racingEnabled = strategy.racing
				lt.seedActionCache(t)

				step, err := lt.runStep(t)
				if err != nil {
					t.Fatalf("runStep: %v", err)
				}
				if !step.metrics.Cached {
					t.Errorf("step.metrics.Cached = false, want a cache hit")
				}
				if got := lt.calls.Count(getActionResultMethod); got != 3 {
					t.Errorf("the server got %d lookups, want 3", got)
				}
				if got := lt.calls.Count(rpb.Execution_Execute_FullMethodName); got != 0 {
					t.Errorf("the server got %d Execute requests, want 0", got)
				}
				if got, err := os.ReadFile(lt.outPath); err != nil || string(got) != "cached output" {
					t.Errorf("ReadFile(%q) = %q, %v, want the cached output", lt.outPath, got, err)
				}
			})
		})
	}
}

// An answer such as PermissionDenied fails the step at once, with the
// service's own message.
func TestRunStep_CacheLookupDenied(t *testing.T) {
	for _, strategy := range cacheLookupStrategies {
		t.Run(strategy.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lt := newCacheLookupTest(t, answerLookups(func(context.Context, int) error {
					return status.Error(codes.PermissionDenied, "no permission for the instance")
				}), strategy.mod)
				lt.b.racingEnabled = strategy.racing

				start := time.Now()
				_, err := lt.runStep(t)
				if !isLookupFailure(err) || status.Code(err) != codes.PermissionDenied || !strings.Contains(err.Error(), "no permission for the instance") {
					t.Errorf("runStep error = %v, want the lookup's PermissionDenied", err)
				}
				if elapsed := time.Since(start); elapsed > time.Second {
					t.Errorf("runStep took %s, want at most 1s", elapsed)
				}
				if got, want := lt.calls.Methods(), []string{getActionResultMethod}; !slices.Equal(got, want) {
					t.Errorf("the server got requests for %v, want only %v", got, want)
				}
				if _, err := os.Lstat(lt.outPath); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("Lstat(%q) = %v, want no output, because the step must not run locally", lt.outPath, err)
				}
			})
		})
	}
}

// A racing step with cache_disabled="true" sets SkipCacheLookup and must not
// query the action cache (which would fail on lookup errors).
func TestRunRacing_CacheDisabledSkipsLookup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the step's command needs touch")
	}
	ctx := t.Context()
	calls := &reapitest.Calls{Answer: answerLookups(unavailableCache)}
	env := newRacingTestEnv(t, &reapitest.Fake{
		ServerOptions: calls.ServerOptions(),
	})
	cache, err := NewCache(ctx, CacheOptions{
		Store:      env.reclient.CacheStore(),
		EnableRead: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	b := env.newBuilder(t, func(opts *Options) {
		opts.Cache = cache
		opts.RECacheEnableRead = true
		opts.REExecEnable = false
	})
	b.plan = &plan{closed: true}
	b.stats = newStats(1)
	b.racingEnabled = true

	outRel := "out/siso/out.txt"
	if err := os.MkdirAll(filepath.Join(env.dir, "out/siso"), 0755); err != nil {
		t.Fatal(err)
	}
	step := &Step{
		state: &stepState{},
		def: fakeStepDef{
			actionName: "gen",
			command:    "touch out.txt",
			outputs:    []path.Path{path.Path(outRel)},
			pure:       true,
			platform:   map[string]string{"container-image": "docker://ubuntu"},
			bindings:   map[string]string{"cache_disabled": "true"},
		},
	}
	if err := b.runStep(ctx, step); err != nil {
		t.Fatalf("runStep: %v", err)
	}
	if got := calls.Count(getActionResultMethod); got != 0 {
		t.Errorf("GetActionResult calls = %d, want 0 when cache_disabled=true", got)
	}
	if _, err := os.Lstat(filepath.Join(env.dir, outRel)); err != nil {
		t.Errorf("Lstat(%q) = %v, want local output", outRel, err)
	}
}

// When ctx is canceled during runRacing's cache lookup, runRacing returns the
// cancellation cause immediately without treating it as a lookup failure or
// falling through to execution.
func TestRunRacing_CanceledDuringCacheLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wantCause := errors.New("build canceled during cache lookup")
		ctx, cancel := context.WithCancelCause(t.Context())
		lt := newCacheLookupTest(t, answerLookups(func(callCtx context.Context, _ int) error {
			cancel(wantCause)
			<-callCtx.Done()
			return status.FromContextError(callCtx.Err()).Err()
		}), nil)
		lt.b.racingEnabled = true

		step := &Step{
			state: &stepState{},
			def:   lt.stepDef,
		}
		err := lt.b.runStep(ctx, step)
		if !errors.Is(err, wantCause) {
			t.Errorf("runStep error = %v, want %v", err, wantCause)
		}
		if isLookupFailure(err) {
			t.Errorf("isLookupFailure(%v) = true, want false on cancellation", err)
		}
		if got := lt.calls.Count(rpb.Execution_Execute_FullMethodName); got != 0 {
			t.Errorf("Execute calls = %d, want 0", got)
		}
	})
}

// After a cache miss, the step uploads its inputs for Execute. When
// FindMissingBlobs gets no answer, the step fails like after a lookup of
// the action cache: nothing is uploaded or executed, and the step does
// not fall back to a local run.
func TestRunStep_FindMissingBlobsWithoutAnswer(t *testing.T) {
	const findMissingBlobsMethod = rpb.ContentAddressableStorage_FindMissingBlobs_FullMethodName
	synctest.Test(t, func(t *testing.T) {
		lt := newCacheLookupTest(t, func(ctx context.Context, method string, n int) error {
			if method != findMissingBlobsMethod {
				return nil
			}
			return unavailableCache(ctx, n)
		}, nil)

		start := time.Now()
		_, err := lt.runStep(t)
		if _, ok := errors.AsType[reapi.LookupError](err); !ok || !strings.Contains(err.Error(), "the CAS at ") {
			t.Fatalf("runStep error = %v, want a LookupError of the CAS", err)
		}
		if elapsed := time.Since(start); elapsed > 60*time.Second {
			t.Errorf("runStep took %s, want at most 60s", elapsed)
		}
		if got, want := lt.calls.Methods(), []string{getActionResultMethod, findMissingBlobsMethod}; !slices.Equal(got, want) {
			t.Errorf("the server got requests for %v, want only %v", got, want)
		}
		if got := lt.calls.Count(findMissingBlobsMethod); got != 11 {
			t.Errorf("the server got %d FindMissingBlobs requests, want 11", got)
		}
		if _, err := os.Lstat(lt.outPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Lstat(%q) = %v, want no output, because the step must not run locally", lt.outPath, err)
		}
	})
}

// When ListActions gets no answer, a step with two-phase caching fails.
// It must not proceed as if the action cache had no candidates.
func TestTwoPhaseCachingLookup_ListActionsWithoutAnswer(t *testing.T) {
	const listActionsMethod = rpb.ActionCache_ListActions_FullMethodName
	synctest.Test(t, func(t *testing.T) {
		lt := newCacheLookupTest(t, func(ctx context.Context, method string, n int) error {
			if method != listActionsMethod {
				return nil
			}
			return unavailableCache(ctx, n)
		}, func(opts *Options) { opts.Limits.TwoPhaseCache = 1 })
		lt.b.twoPhaseCaching = reapiTwoPhaseCaching{b: lt.b, actionCacheMap: lt.env.reclient.ActionCacheMap()}
		step := newRacingTestStep(newShRacingCmd(lt.env, "true"), []string{"out/siso/out.txt"})

		done, err := lt.b.twoPhaseCachingLookup(t.Context(), step)
		if _, ok := errors.AsType[reapi.LookupError](err); !done || !ok {
			t.Errorf("twoPhaseCachingLookup = %t, %v, want true and a LookupError", done, err)
		}
		if got, want := lt.calls.Methods(), []string{listActionsMethod}; !slices.Equal(got, want) {
			t.Errorf("the server got requests for %v, want only %v", got, want)
		}
		if got := lt.calls.Count(listActionsMethod); got != 11 {
			t.Errorf("the server got %d ListActions requests, want 11", got)
		}
	})
}
