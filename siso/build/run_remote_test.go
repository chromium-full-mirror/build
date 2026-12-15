// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/build/cachestore"
	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/path"
	rbepb "go.chromium.org/build/siso/reapi/proto"
	"go.chromium.org/build/siso/reapi/reapitest"
)

// failLookups fails every GetActionResult call the way RBE does when the
// lookup runs out of its deadline, incrementing count on each call when non-nil.
func failLookups(count *atomic.Int32) grpc.DialOption {
	return grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if method == rpb.ActionCache_GetActionResult_FullMethodName {
			if count != nil {
				count.Add(1)
			}
			return status.Error(codes.DeadlineExceeded, "Deadline expired before operation could complete.")
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	})
}

func TestRunRemote_FailedCacheLookup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test runs /bin/sh")
	}
	content := []byte("output content")
	for _, tc := range []struct {
		name            string
		lookupFails     bool
		skipCacheLookup bool
		mod             func(*Options)
		noFallback      bool
		wantErr         bool
		wantExecutes    int32
		wantFallback    bool
		wantZeroLookups bool
	}{
		{
			name:         "miss_executes_remotely",
			wantExecutes: 1,
		},
		{
			name:         "remote_falls_back_to_local",
			lookupFails:  true,
			wantFallback: true,
		},
		{
			name:        "remote_without_fallback_fails",
			lookupFails: true,
			mod:         func(opts *Options) { opts.StrictRemote = true },
			wantErr:     true,
		},
		{
			name:         "fast_local_falls_back_to_local",
			lookupFails:  true,
			mod:          func(opts *Options) { opts.Limits.FastLocal = 1 },
			wantFallback: true,
		},
		{
			name:        "fast_local_without_fallback_fails",
			lookupFails: true,
			mod:         func(opts *Options) { opts.Limits.FastLocal = 1 },
			noFallback:  true,
			wantErr:     true,
		},
		{
			name:        "remote_cache_only_runs_locally",
			lookupFails: true,
			mod:         func(opts *Options) { opts.REExecEnable = false },
		},
		{
			name:            "skip_cache_lookup_executes_remotely",
			lookupFails:     true,
			skipCacheLookup: true,
			mod:             func(opts *Options) { opts.StrictRemote = true },
			wantExecutes:    1,
			wantZeroLookups: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var executes, lookups atomic.Int32
			fakere := &reapitest.Fake{
				ExecuteFunc: func(fakere *reapitest.Fake, action *rpb.Action) (*rpb.ActionResult, error) {
					executes.Add(1)
					d, err := fakere.Put(t.Context(), content)
					if err != nil {
						return nil, err
					}
					return &rpb.ActionResult{
						OutputFiles: []*rpb.OutputFile{{Path: "out.txt", Digest: d}},
					}, nil
				},
			}
			var dialOpts []grpc.DialOption
			if tc.lookupFails {
				dialOpts = append(dialOpts, failLookups(&lookups))
			}
			env := newRacingTestEnv(t, fakere, dialOpts...)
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
				if tc.mod != nil {
					tc.mod(opts)
				}
			})
			if tc.noFallback {
				b.maxFallbackAllowed = 0
			}
			cmd := &execute.Cmd{
				Args:            []string{"/bin/sh", "-c", "printf 'output content' > out.txt"},
				Outputs:         []path.Path{"out.txt"},
				WorkspaceRoot:   env.dir,
				HashFS:          env.hashFS,
				Platform:        map[string]string{"container-image": "docker://ubuntu"},
				Pure:            true,
				SkipCacheLookup: tc.skipCacheLookup,
				CmdHash:         []byte("cmdhash"),
			}
			cmd.InitOutputs()
			step := newRacingTestStep(cmd, []string{"out.txt"})

			err = b.runRemote(ctx, step)
			if tc.wantErr {
				if _, ok := errors.AsType[TooManyFallbackError](err); !ok || !strings.Contains(err.Error(), "action cache lookup failed") {
					t.Fatalf("runRemote=%v; want a no-fallback error for the failed lookup", err)
				}
			} else if err != nil {
				t.Fatalf("runRemote=%v; want nil err", err)
			}
			if tc.wantZeroLookups && lookups.Load() != 0 {
				t.Errorf("GetActionResult calls=%d; want 0", lookups.Load())
			}
			if got := executes.Load(); got != tc.wantExecutes {
				t.Errorf("Execute calls=%d; want %d", got, tc.wantExecutes)
			}
			if got := step.metrics.Fallback; got != tc.wantFallback {
				t.Errorf("metrics.Fallback=%t; want %t", got, tc.wantFallback)
			}
			if err != nil {
				return
			}
			got, err := os.ReadFile(filepath.Join(env.dir, "out.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, content) {
				t.Errorf("out.txt=%q; want %q", got, content)
			}
		})
	}
}

// TestRunRacing_FailedCacheLookupStillRaces checks that racing builds keep
// treating a failed lookup as a miss.
func TestRunRacing_FailedCacheLookupStillRaces(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test runs /bin/sh")
	}
	ctx := t.Context()
	content := []byte("output content")
	fakere := &reapitest.Fake{
		ExecuteFunc: func(fakere *reapitest.Fake, action *rpb.Action) (*rpb.ActionResult, error) {
			d, err := fakere.Put(t.Context(), content)
			if err != nil {
				return nil, err
			}
			return &rpb.ActionResult{
				OutputFiles: []*rpb.OutputFile{{Path: "out.txt", Digest: d}},
			}, nil
		},
	}
	env := newRacingTestEnv(t, fakere, failLookups(nil))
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
	})
	cmd := &execute.Cmd{
		Args:          []string{"/bin/sh", "-c", "printf 'output content' > out.txt"},
		Outputs:       []path.Path{"out.txt"},
		WorkspaceRoot: env.dir,
		HashFS:        env.hashFS,
		Platform:      map[string]string{"container-image": "docker://ubuntu"},
		Pure:          true,
		CmdHash:       []byte("cmdhash"),
	}
	cmd.InitOutputs()
	step := newRacingTestStep(cmd, []string{"out.txt"})

	if err := b.runRacing(ctx, step); err != nil {
		t.Fatalf("runRacing=%v; want nil err", err)
	}
	if !step.metrics.Racing {
		t.Errorf("metrics.Racing=false; want true")
	}
	if step.metrics.Fallback {
		t.Errorf("metrics.Fallback=true; want false")
	}
}

// TestRunRemote_PostHitFlushFailureNotMislabeled checks that an error
// flushing outputs after a cache hit is not mislabeled as a lookup failure
// and clears metrics.Cached when falling back to local execution.
func TestRunRemote_PostHitFlushFailureNotMislabeled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test runs /bin/sh")
	}
	content := []byte("output content")
	outDigest := digest.SHA256.FromBytes(content).Proto()

	failCASRead := []grpc.DialOption{
		grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			if method == rpb.ContentAddressableStorage_BatchReadBlobs_FullMethodName {
				return status.Error(codes.DataLoss, "corrupt cas blob")
			}
			return invoker(ctx, method, req, reply, cc, opts...)
		}),
		grpc.WithChainStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
			if method == "/google.bytestream.ByteStream/Read" {
				return nil, status.Error(codes.DataLoss, "corrupt cas stream")
			}
			return streamer(ctx, desc, cc, method, opts...)
		}),
	}

	for _, tc := range []struct {
		name         string
		strictRemote bool
	}{
		{name: "fallback_clears_cached"},
		{name: "strict_remote_preserves_flush_error", strictRemote: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			fakere := &reapitest.Fake{}
			env := newRacingTestEnv(t, fakere, failCASRead...)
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
				opts.StrictRemote = tc.strictRemote
			})
			cmd := &execute.Cmd{
				Args:          []string{"/bin/sh", "-c", "printf 'output content' > out.txt"},
				Outputs:       []path.Path{"out.txt"},
				WorkspaceRoot: env.dir,
				HashFS:        env.hashFS,
				Platform:      map[string]string{"container-image": "docker://ubuntu"},
				Pure:          true,
				CmdHash:       []byte("cmdhash"),
			}
			cmd.InitOutputs()
			ds := blob.NewStore()
			ds.Set(blob.FromBytes(digest.SHA256, "out.txt", content))
			actionDigest, err := cmd.Digest(ctx, ds)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := env.reclient.UploadAll(ctx, ds); err != nil {
				t.Fatal(err)
			}
			staleTime := time.Now().Add(-time.Hour)
			poolAny, err := anypb.New(&rbepb.AuxiliaryMetadata{Pool: "stale-pool"})
			if err != nil {
				t.Fatal(err)
			}
			if err := env.reclient.UpdateActionResult(ctx, actionDigest, &rpb.ActionResult{
				OutputFiles: []*rpb.OutputFile{{Path: "out.txt", Digest: outDigest}},
				ExecutionMetadata: &rpb.ExecutedActionMetadata{
					QueuedTimestamp:             timestamppb.New(staleTime),
					WorkerStartTimestamp:        timestamppb.New(staleTime.Add(time.Second)),
					ExecutionStartTimestamp:     timestamppb.New(staleTime.Add(2 * time.Second)),
					ExecutionCompletedTimestamp: timestamppb.New(staleTime.Add(4 * time.Second)),
					WorkerCompletedTimestamp:    timestamppb.New(staleTime.Add(6 * time.Second)),
					AuxiliaryMetadata:           []*anypb.Any{poolAny},
				},
			}); err != nil {
				t.Fatal(err)
			}
			step := newRacingTestStep(cmd, []string{"out.txt"})

			err = b.runRemote(ctx, step)
			if tc.strictRemote {
				tmfe, ok := errors.AsType[TooManyFallbackError](err)
				if !ok || !errors.Is(tmfe.Err, errFlushOutput) {
					t.Fatalf("runRemote=%v; want TooManyFallbackError wrapping errFlushOutput", err)
				}
				if strings.Contains(err.Error(), "action cache lookup failed") {
					t.Errorf("runRemote=%v; must not be labeled as action cache lookup failed", err)
				}
				if ar, cached := step.cmd.ActionResult(); ar != nil || cached {
					t.Errorf("ActionResult()=(%v, %t); want (nil, false)", ar, cached)
				}
				// Mirror runStep's deferred metrics.done.
				step.metrics.done(ctx, b, step, b.start)
				if step.metrics.Cached {
					t.Errorf("metrics.Cached=true; want false")
				}
				if step.metrics.WorkerPool != "" {
					t.Errorf("metrics.WorkerPool=%q; want empty", step.metrics.WorkerPool)
				}
				if step.metrics.WorkerTime != 0 {
					t.Errorf("metrics.WorkerTime=%v; want 0", step.metrics.WorkerTime)
				}
				return
			}
			if err != nil {
				t.Fatalf("runRemote=%v; want nil err", err)
			}
			if !step.metrics.Fallback {
				t.Errorf("metrics.Fallback=false; want true")
			}
			if step.metrics.Cached {
				t.Errorf("metrics.Cached=true; want false after fallback")
			}
			if step.metrics.WorkerPool != "" {
				t.Errorf("metrics.WorkerPool=%q; want empty after fallback", step.metrics.WorkerPool)
			}
			if step.metrics.WorkerTime != 0 {
				t.Errorf("metrics.WorkerTime=%v; want 0 after fallback", step.metrics.WorkerTime)
			}
		})
	}
}

// TestRunRemote_PostHitGetActionResultCASFailure checks that a CAS error
// while fetching stdout after a cache hit is not mislabeled as an action
// cache lookup failure and clears ActionResult so metrics.Cached stays false.
func TestRunRemote_PostHitGetActionResultCASFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test runs /bin/sh")
	}
	content := []byte("output content")
	outDigest := digest.SHA256.FromBytes(content).Proto()
	stdoutDigest := digest.SHA256.FromBytes([]byte("cached stdout")).Proto()

	failCASRead := []grpc.DialOption{
		grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			if method == rpb.ContentAddressableStorage_BatchReadBlobs_FullMethodName {
				return status.Error(codes.DataLoss, "corrupt cas blob")
			}
			return invoker(ctx, method, req, reply, cc, opts...)
		}),
		grpc.WithChainStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
			if method == "/google.bytestream.ByteStream/Read" {
				return nil, status.Error(codes.DataLoss, "corrupt cas stream")
			}
			return streamer(ctx, desc, cc, method, opts...)
		}),
	}

	for _, tc := range []struct {
		name         string
		strictRemote bool
	}{
		{name: "fallback_clears_cached"},
		{name: "strict_remote_not_mislabeled_and_clears_cached", strictRemote: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var executes atomic.Int32
			fakere := &reapitest.Fake{
				ExecuteFunc: func(fakere *reapitest.Fake, action *rpb.Action) (*rpb.ActionResult, error) {
					executes.Add(1)
					return nil, status.Error(codes.Internal, "unexpected execute")
				},
			}
			env := newRacingTestEnv(t, fakere, failCASRead...)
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
				opts.StrictRemote = tc.strictRemote
			})
			cmd := &execute.Cmd{
				Args:          []string{"/bin/sh", "-c", "printf 'output content' > out.txt"},
				Outputs:       []path.Path{"out.txt"},
				WorkspaceRoot: env.dir,
				HashFS:        env.hashFS,
				Platform:      map[string]string{"container-image": "docker://ubuntu"},
				Pure:          true,
				CmdHash:       []byte("cmdhash"),
			}
			cmd.InitOutputs()
			stdoutContent := []byte("cached stdout")
			ds := blob.NewStore()
			ds.Set(blob.FromBytes(digest.SHA256, "out.txt", content))
			ds.Set(blob.FromBytes(digest.SHA256, "stdout", stdoutContent))
			actionDigest, err := cmd.Digest(ctx, ds)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := env.reclient.UploadAll(ctx, ds); err != nil {
				t.Fatal(err)
			}
			if err := env.reclient.UpdateActionResult(ctx, actionDigest, &rpb.ActionResult{
				OutputFiles:  []*rpb.OutputFile{{Path: "out.txt", Digest: outDigest}},
				StdoutDigest: stdoutDigest,
			}); err != nil {
				t.Fatal(err)
			}
			step := newRacingTestStep(cmd, []string{"out.txt"})

			err = b.runRemote(ctx, step)
			if got := executes.Load(); got != 0 {
				t.Errorf("Execute calls=%d; want 0", got)
			}
			if tc.strictRemote {
				tmfe, ok := errors.AsType[TooManyFallbackError](err)
				if !ok || status.Code(tmfe.Err) != codes.DataLoss {
					t.Fatalf("runRemote=%v; want TooManyFallbackError wrapping DataLoss", err)
				}
				if strings.Contains(err.Error(), "action cache lookup failed") {
					t.Errorf("runRemote=%v; must not be labeled as action cache lookup failed", err)
				}
				if ar, cached := step.cmd.ActionResult(); ar != nil || cached {
					t.Errorf("ActionResult()=(%v, %t); want (nil, false)", ar, cached)
				}
				// Mirror runStep's deferred metrics.done.
				step.metrics.done(ctx, b, step, b.start)
				if step.metrics.Cached {
					t.Errorf("metrics.Cached=true; want false")
				}
				return
			}
			if err != nil {
				t.Fatalf("runRemote=%v; want nil err", err)
			}
			if !step.metrics.Fallback {
				t.Errorf("metrics.Fallback=false; want true")
			}
			if step.metrics.Cached {
				t.Errorf("metrics.Cached=true; want false after fallback")
			}
		})
	}
}

// TestExecRemoteCache_RejectedHitClearsActionResult checks that rejecting
// a cache hit (simulated miss or invalid empty action result) clears the
// ActionResult installed by Cache.GetActionResult.
func TestExecRemoteCache_RejectedHitClearsActionResult(t *testing.T) {
	content := []byte("output content")
	outDigest := digest.SHA256.FromBytes(content).Proto()

	for _, tc := range []struct {
		name       string
		experiment string
		result     *rpb.ActionResult
	}{
		{
			name:   "invalid_no_outputs",
			result: &rpb.ActionResult{},
		},
		{
			name:       "simulate_remote_cache_misses",
			experiment: "simulate-remote-cache-misses",
			result: &rpb.ActionResult{
				OutputFiles: []*rpb.OutputFile{{Path: "out.txt", Digest: outDigest}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.experiment != "" {
				SetExperimentForTest(tc.experiment)
				t.Cleanup(func() { SetExperimentForTest("") })
			}
			ctx := t.Context()
			fakere := &reapitest.Fake{}
			env := newRacingTestEnv(t, fakere)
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
			})
			cmd := &execute.Cmd{
				Args:          []string{"/bin/sh", "-c", "printf 'output content' > out.txt"},
				Outputs:       []path.Path{"out.txt"},
				WorkspaceRoot: env.dir,
				HashFS:        env.hashFS,
				Platform:      map[string]string{"container-image": "docker://ubuntu"},
				Pure:          true,
				CmdHash:       []byte("cmdhash"),
			}
			cmd.InitOutputs()
			ds := blob.NewStore()
			ds.Set(blob.FromBytes(digest.SHA256, "out.txt", content))
			actionDigest, err := cmd.Digest(ctx, ds)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := env.reclient.UploadAll(ctx, ds); err != nil {
				t.Fatal(err)
			}
			if err := env.reclient.UpdateActionResult(ctx, actionDigest, tc.result); err != nil {
				t.Fatal(err)
			}
			step := newRacingTestStep(cmd, []string{"out.txt"})

			err = b.execRemoteCache(ctx, step)
			if status.Code(err) != codes.NotFound {
				t.Fatalf("execRemoteCache=%v; want NotFound", err)
			}
			if ar, cached := step.cmd.ActionResult(); ar != nil || cached {
				t.Errorf("ActionResult()=(%v, %t); want (nil, false)", ar, cached)
			}
		})
	}
}

// countingCacheStore wraps a CacheStore and intercepts GetActionResult to
// count calls and inject per-attempt errors without gRPC retry delays.
type countingCacheStore struct {
	cachestore.CacheStore
	calls   atomic.Int32
	onGetAR func(call int32, d digest.Digest) (*rpb.ActionResult, error, bool)
}

func (s *countingCacheStore) GetActionResult(ctx context.Context, d digest.Digest) (*rpb.ActionResult, error) {
	n := s.calls.Add(1)
	if s.onGetAR != nil {
		if ar, err, handled := s.onGetAR(n, d); handled {
			return ar, err
		}
	}
	return s.CacheStore.GetActionResult(ctx, d)
}

// TestRunRemote_TwoPhaseCacheFailedLookup checks that a non-NotFound
// execRemoteCache failure inside two-phase caching stops iterating
// candidates, skips scandeps and a second lookup in runRemote, and does
// not re-run 2PC lookup when falling back to execLocal.
func TestRunRemote_TwoPhaseCacheFailedLookup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test runs /bin/sh")
	}
	SetExperimentForTest("two-phase-caching")
	t.Cleanup(func() { SetExperimentForTest("") })
	content := []byte("output content")
	depfileContent := []byte("out.txt:\n")

	for _, tc := range []struct {
		name         string
		candidates   int
		mod          func(*Options)
		onGetAR      func(call int32, d digest.Digest) (*rpb.ActionResult, error, bool)
		wantErr      bool
		wantLookups  int32
		wantExecutes int32
		wantFallback bool
		wantTPCHit   bool
	}{
		{
			name:       "fallback_stops_after_first_failed_candidate",
			candidates: 2,
			onGetAR: func(int32, digest.Digest) (*rpb.ActionResult, error, bool) {
				return nil, status.Error(codes.DeadlineExceeded, "deadline exceeded"), true
			},
			wantLookups:  1,
			wantFallback: true,
		},
		{
			name:       "strict_remote_fails_after_first_failed_candidate",
			candidates: 2,
			mod:        func(opts *Options) { opts.StrictRemote = true },
			onGetAR: func(int32, digest.Digest) (*rpb.ActionResult, error, bool) {
				return nil, status.Error(codes.DeadlineExceeded, "deadline exceeded"), true
			},
			wantErr:     true,
			wantLookups: 1,
		},
		{
			name:       "fast_local_fallback_stops_after_first_failed_candidate",
			candidates: 2,
			mod:        func(opts *Options) { opts.Limits.FastLocal = 1 },
			onGetAR: func(int32, digest.Digest) (*rpb.ActionResult, error, bool) {
				return nil, status.Error(codes.DeadlineExceeded, "deadline exceeded"), true
			},
			wantLookups:  1,
			wantFallback: true,
		},
		{
			name:       "first_candidate_not_found_hits_second",
			candidates: 2,
			onGetAR: func(call int32, _ digest.Digest) (*rpb.ActionResult, error, bool) {
				if call == 1 {
					return nil, status.Error(codes.NotFound, "miss"), true
				}
				return nil, nil, false
			},
			wantLookups: 2,
			wantTPCHit:  true,
		},
		{
			name:         "miss_falls_through_to_remote_exec",
			candidates:   0,
			wantLookups:  1,
			wantExecutes: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var executes atomic.Int32
			fakere := &reapitest.Fake{
				ExecuteFunc: func(fakere *reapitest.Fake, action *rpb.Action) (*rpb.ActionResult, error) {
					executes.Add(1)
					d, err := fakere.Put(t.Context(), content)
					if err != nil {
						return nil, err
					}
					dd, err := fakere.Put(t.Context(), depfileContent)
					if err != nil {
						return nil, err
					}
					return &rpb.ActionResult{
						OutputFiles: []*rpb.OutputFile{
							{Path: "out.txt", Digest: d},
							{Path: "out.d", Digest: dd},
						},
					}, nil
				},
			}
			env := newRacingTestEnv(t, fakere)
			store := &countingCacheStore{
				CacheStore: env.reclient.CacheStore(),
				onGetAR:    tc.onGetAR,
			}
			cache, err := NewCache(ctx, CacheOptions{
				Store:      store,
				EnableRead: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			b := env.newBuilder(t, func(opts *Options) {
				opts.Cache = cache
				opts.RECacheEnableRead = true
				opts.Limits.TwoPhaseCache = 1
				opts.Limits.ScanDeps = 1
				if tc.mod != nil {
					tc.mod(opts)
				}
			})

			const runScript = `#!/bin/sh
printf 'output content' > out.txt
printf 'out.txt:\n' > out.d
`
			if err := os.WriteFile(filepath.Join(env.dir, "run.sh"), []byte(runScript), 0755); err != nil {
				t.Fatal(err)
			}
			cmd := &execute.Cmd{
				Args:          []string{"/bin/sh", "run.sh"},
				Inputs:        []path.Path{"run.sh"},
				Outputs:       []path.Path{"out.txt"},
				Deps:          "gcc",
				Depfile:       "out.d",
				WorkspaceRoot: env.dir,
				HashFS:        env.hashFS,
				Platform:      map[string]string{"container-image": "docker://ubuntu"},
				Pure:          true,
				CmdHash:       []byte("cmdhash"),
			}
			cmd.InitOutputs()

			// Build a matching Action candidate and upload its input root and
			// cached outputs to the fake CAS.
			probe := cmd.Clone()
			ds := blob.NewStore()
			actionDigest, err := probe.Digest(ctx, ds)
			if err != nil {
				t.Fatal(err)
			}
			actionData, ok := ds.Get(actionDigest)
			if !ok {
				t.Fatalf("action %s not in store", actionDigest)
			}
			actionBuf, err := blob.DataToBytes(ctx, actionData)
			if err != nil {
				t.Fatal(err)
			}
			candidate := &rpb.Action{}
			if err := proto.Unmarshal(actionBuf, candidate); err != nil {
				t.Fatal(err)
			}
			if _, err := env.reclient.UploadAll(ctx, ds); err != nil {
				t.Fatal(err)
			}
			if tc.wantTPCHit {
				outD, err := fakere.Put(ctx, content)
				if err != nil {
					t.Fatal(err)
				}
				depD, err := fakere.Put(ctx, depfileContent)
				if err != nil {
					t.Fatal(err)
				}
				if err := env.reclient.UpdateActionResult(ctx, actionDigest, &rpb.ActionResult{
					OutputFiles: []*rpb.OutputFile{
						{Path: "out.txt", Digest: outD},
						{Path: "out.d", Digest: depD},
					},
				}); err != nil {
					t.Fatal(err)
				}
			}
			var actions []*rpb.Action
			for range tc.candidates {
				actions = append(actions, candidate)
			}
			b.twoPhaseCaching = reapiTwoPhaseCaching{
				b:              b,
				actionCacheMap: fakeActionCacheMap{actions: actions},
			}

			step := newRacingTestStep(cmd, []string{"out.txt"})
			err = b.runRemote(ctx, step)
			if tc.wantErr {
				if _, ok := errors.AsType[TooManyFallbackError](err); !ok || !strings.Contains(err.Error(), "action cache lookup failed") {
					t.Fatalf("runRemote=%v; want TooManyFallbackError for failed lookup", err)
				}
			} else if err != nil {
				t.Fatalf("runRemote=%v; want nil err", err)
			}
			if got := store.calls.Load(); got != tc.wantLookups {
				t.Errorf("GetActionResult calls=%d; want %d", got, tc.wantLookups)
			}
			if got := executes.Load(); got != tc.wantExecutes {
				t.Errorf("Execute calls=%d; want %d", got, tc.wantExecutes)
			}
			if got := step.metrics.Fallback; got != tc.wantFallback {
				t.Errorf("metrics.Fallback=%t; want %t", got, tc.wantFallback)
			}
			if got := step.metrics.TwoPhaseCacheHit; got != tc.wantTPCHit {
				t.Errorf("metrics.TwoPhaseCacheHit=%t; want %t", got, tc.wantTPCHit)
			}
			if err != nil {
				return
			}
			got, err := os.ReadFile(filepath.Join(env.dir, "out.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, content) {
				t.Errorf("out.txt=%q; want %q", got, content)
			}
		})
	}
}

// TestRunRemote_TwoPhaseCacheFallbackWithoutTap checks that falling back to
// execLocal after a 2PC lookup failure (with TwoPhaseCachingKey set but
// step.cmd.Tap false) does not clear step.cmd.Inputs or fall through to the
// non-2PC allowCacheWrite branch.
func TestRunRemote_TwoPhaseCacheFallbackWithoutTap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test runs /bin/sh")
	}
	SetExperimentForTest("two-phase-caching,expand-phony-trigger-inputs")
	t.Cleanup(func() { SetExperimentForTest("") })

	ctx := t.Context()
	var updateCalls atomic.Int32
	countUpdates := grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if method == rpb.ActionCache_UpdateActionResult_FullMethodName {
			updateCalls.Add(1)
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	})
	env := newRacingTestEnv(t, &reapitest.Fake{}, countUpdates)
	store := &countingCacheStore{
		CacheStore: env.reclient.CacheStore(),
		onGetAR: func(int32, digest.Digest) (*rpb.ActionResult, error, bool) {
			return nil, status.Error(codes.DeadlineExceeded, "deadline exceeded"), true
		},
	}
	cache, err := NewCache(ctx, CacheOptions{
		Store:      store,
		EnableRead: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	b := env.newBuilder(t, func(opts *Options) {
		opts.Cache = cache
		opts.RECacheEnableRead = true
		opts.Limits.TwoPhaseCache = 1
		opts.Limits.ScanDeps = 1
	})
	b.reCacheEnableWrite = true

	const runScript = `#!/bin/sh
printf 'output content' > out.txt
printf 'out.txt:\n' > out.d
`
	if err := os.WriteFile(filepath.Join(env.dir, "run.sh"), []byte(runScript), 0755); err != nil {
		t.Fatal(err)
	}
	cmd := &execute.Cmd{
		Args:          []string{"/bin/sh", "run.sh"},
		Inputs:        []path.Path{"run.sh"},
		Outputs:       []path.Path{"out.txt"},
		Deps:          "gcc",
		Depfile:       "out.d",
		WorkspaceRoot: env.dir,
		HashFS:        env.hashFS,
		Platform:      map[string]string{"container-image": "docker://ubuntu"},
		Pure:          true,
		CmdHash:       []byte("cmdhash"),
	}
	cmd.InitOutputs()

	probe := cmd.Clone()
	ds := blob.NewStore()
	actionDigest, err := probe.Digest(ctx, ds)
	if err != nil {
		t.Fatal(err)
	}
	actionData, ok := ds.Get(actionDigest)
	if !ok {
		t.Fatalf("action %s not in store", actionDigest)
	}
	actionBuf, err := blob.DataToBytes(ctx, actionData)
	if err != nil {
		t.Fatal(err)
	}
	candidate := &rpb.Action{}
	if err := proto.Unmarshal(actionBuf, candidate); err != nil {
		t.Fatal(err)
	}
	if _, err := env.reclient.UploadAll(ctx, ds); err != nil {
		t.Fatal(err)
	}
	b.twoPhaseCaching = reapiTwoPhaseCaching{
		b:              b,
		actionCacheMap: fakeActionCacheMap{actions: []*rpb.Action{candidate}},
	}

	step := newRacingTestStep(cmd, []string{"out.txt"})
	if err := b.runRemote(ctx, step); err != nil {
		t.Fatalf("runRemote=%v; want nil err", err)
	}
	if step.metrics.TwoPhaseCachingKey == "" {
		t.Errorf("metrics.TwoPhaseCachingKey=%q; want non-empty", step.metrics.TwoPhaseCachingKey)
	}
	if !step.metrics.Fallback {
		t.Errorf("metrics.Fallback=false; want true")
	}
	if step.cmd.Tap {
		t.Errorf("cmd.Tap=true; want false")
	}
	if len(step.cmd.Inputs) == 0 {
		t.Errorf("cmd.Inputs is empty; want inputs preserved when Tap is false")
	}
	if step.metrics.Inputs == 0 {
		t.Errorf("metrics.Inputs=0; want > 0")
	}
	if got := updateCalls.Load(); got != 0 {
		t.Errorf("UpdateActionResult calls=%d; want 0", got)
	}
}

// TestRunRemote_FastLocalDepfileRunsNonFallbackLocal checks that a fastLocal
// step with deps=depfile (which sets Pure=false in preprocCmd) skips the
// remote cache lookup and runs as non-fallback fast local.
func TestRunRemote_FastLocalDepfileRunsNonFallbackLocal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test runs /bin/sh")
	}
	ctx := t.Context()
	var executes, lookups atomic.Int32
	fakere := &reapitest.Fake{
		ExecuteFunc: func(_ *reapitest.Fake, _ *rpb.Action) (*rpb.ActionResult, error) {
			executes.Add(1)
			return nil, errors.New("unexpected remote execute")
		},
	}
	env := newRacingTestEnv(t, fakere, failLookups(&lookups))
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
		opts.Limits.FastLocal = 1
	})
	b.maxFallbackAllowed = 0

	const runScript = `#!/bin/sh
printf 'output content' > out.txt
printf 'out.txt:\n' > out.d
`
	if err := os.WriteFile(filepath.Join(env.dir, "run.sh"), []byte(runScript), 0755); err != nil {
		t.Fatal(err)
	}
	cmd := &execute.Cmd{
		Args:          []string{"/bin/sh", "run.sh"},
		Inputs:        []path.Path{"run.sh"},
		Outputs:       []path.Path{"out.txt"},
		Deps:          "depfile",
		Depfile:       "out.d",
		WorkspaceRoot: env.dir,
		HashFS:        env.hashFS,
		Platform:      map[string]string{"container-image": "docker://ubuntu"},
		Pure:          true,
		CmdHash:       []byte("cmdhash"),
	}
	cmd.InitOutputs()

	step := newRacingTestStep(cmd, []string{"out.txt"})
	if err := b.runRemote(ctx, step); err != nil {
		t.Fatalf("runRemote=%v; want nil err", err)
	}
	if got := lookups.Load(); got != 0 {
		t.Errorf("GetActionResult calls=%d; want 0", got)
	}
	if got := executes.Load(); got != 0 {
		t.Errorf("Execute calls=%d; want 0", got)
	}
	if !step.metrics.FastLocal {
		t.Errorf("metrics.FastLocal=false; want true")
	}
	if step.metrics.Fallback {
		t.Errorf("metrics.Fallback=true; want false")
	}
	got, err := os.ReadFile(filepath.Join(env.dir, "out.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []byte("output content"); !bytes.Equal(got, want) {
		t.Errorf("out.txt=%q; want %q", got, want)
	}
}
