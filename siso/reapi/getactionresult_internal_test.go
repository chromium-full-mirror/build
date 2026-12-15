// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package reapi

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/o11y/iometrics"
	"go.chromium.org/build/siso/o11y/monitoring"
)

// firedTimeoutCtx returns a WithTimeoutCause context whose deadline has
// already elapsed, so context.Cause(ctx) == cause. Models our watchdog
// having fired by the time keepFirstAttempt runs.
func firedTimeoutCtx(t *testing.T, cause error) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeoutCause(t.Context(), time.Nanosecond, cause)
	t.Cleanup(cancel)
	<-ctx.Done()
	return ctx
}

// TestKeepFirstAttempt pins the local-watchdog detection against the
// deadline race: a completed attempt (cache hit, final error, or parent
// deadline) returns true; only one cut off by our own timeoutCause
// returns false.
func TestKeepFirstAttempt(t *testing.T) {
	cause := status.Error(codes.Aborted, "GetActionResult first-byte timeout")
	deadlineErr := status.Error(codes.DeadlineExceeded, "context deadline exceeded")

	// liveCtx never reaches its deadline: context.Cause(ctx) == nil.
	liveCtx, cancelLive := context.WithTimeoutCause(t.Context(), time.Hour, cause)
	t.Cleanup(cancelLive)

	// parentExpiredCtx: the parent's own deadline expired, not ours, so
	// the cause is the parent's, not ours, even after the child fires.
	parentExpired := func() context.Context {
		parent, cancelParent := context.WithTimeoutCause(t.Context(), time.Nanosecond, errors.New("parent deadline"))
		t.Cleanup(cancelParent)
		<-parent.Done()
		child, cancelChild := context.WithTimeoutCause(parent, time.Hour, cause)
		t.Cleanup(cancelChild)
		return child
	}()

	for _, tc := range []struct {
		name    string
		ctx     context.Context
		callErr error
		want    bool // keep the first attempt's result?
	}{
		{
			// The watchdog genuinely interrupted the in-flight call.
			name:    "watchdog_deadline_exceeded",
			ctx:     firedTimeoutCtx(t, cause),
			callErr: deadlineErr,
			want:    false, // fall back to a fresh attempt
		},
		{
			// The cache hit returned just as the deadline fired. The
			// regression: this result must not be discarded.
			name:    "cache_hit_raced_deadline",
			ctx:     firedTimeoutCtx(t, cause),
			callErr: nil,
			want:    true,
		},
		{
			// A definitive NotFound returned just as the deadline fired.
			// Keep it rather than redo the lookup (whose fallback could
			// itself fail and surface a worse error).
			name:    "final_error_raced_deadline",
			ctx:     firedTimeoutCtx(t, cause),
			callErr: status.Error(codes.NotFound, "no action result"),
			want:    true,
		},
		{
			name:    "deadline_never_fired",
			ctx:     liveCtx,
			callErr: nil,
			want:    true,
		},
		{
			// DeadlineExceeded, but from the parent's deadline, not ours.
			// Falling back under an already-expired parent is pointless.
			name:    "parent_deadline_exceeded",
			ctx:     parentExpired,
			callErr: deadlineErr,
			want:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := keepFirstAttempt(tc.ctx, cause, tc.callErr); got != tc.want {
				t.Errorf("keepFirstAttempt() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCtxErr(t *testing.T) {
	origTimeUntil := timeUntil
	t.Cleanup(func() { timeUntil = origTimeUntil })

	for _, tc := range []struct {
		name      string
		timeUntil func(time.Time) time.Duration
		newCtx    func(t *testing.T) context.Context
		want      error
	}{
		{
			name: "live_no_deadline",
			newCtx: func(t *testing.T) context.Context {
				return t.Context()
			},
			want: nil,
		},
		{
			name: "live_future_deadline",
			newCtx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
				t.Cleanup(cancel)
				return ctx
			},
			want: nil,
		},
		{
			name: "canceled",
			newCtx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				return ctx
			},
			want: context.Canceled,
		},
		{
			name:      "canceled_takes_precedence_over_elapsed_deadline",
			timeUntil: func(time.Time) time.Duration { return -time.Second },
			newCtx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
				cancel()
				return ctx
			},
			want: context.Canceled,
		},
		{
			name: "expired_deadline",
			newCtx: func(t *testing.T) context.Context {
				return firedTimeoutCtx(t, context.DeadlineExceeded)
			},
			want: context.DeadlineExceeded,
		},
		{
			name:      "elapsed_deadline_before_timer",
			timeUntil: func(time.Time) time.Duration { return 0 },
			newCtx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
				t.Cleanup(cancel)
				return ctx
			},
			want: context.DeadlineExceeded,
		},
		{
			name:      "past_deadline_before_timer",
			timeUntil: func(time.Time) time.Duration { return -time.Millisecond },
			newCtx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
				t.Cleanup(cancel)
				return ctx
			},
			want: context.DeadlineExceeded,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.timeUntil != nil {
				timeUntil = tc.timeUntil
			} else {
				timeUntil = origTimeUntil
			}
			if got := ctxErr(tc.newCtx(t)); !errors.Is(got, tc.want) {
				t.Errorf("ctxErr() = %v, want %v", got, tc.want)
			}
		})
	}
}

var (
	testMetricsOnce   sync.Once
	testMetricsReader *sdkmetric.ManualReader
	testMetricsErr    error
)

// initTestMetrics initializes monitoring once with an in-memory ManualReader
// so tests can assert per-subtest deltas on reapi.cancellations and
// reapi.retry.duration.
func initTestMetrics(t *testing.T) *sdkmetric.ManualReader {
	t.Helper()
	testMetricsOnce.Do(func() {
		testMetricsReader = sdkmetric.NewManualReader()
		mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(testMetricsReader))
		otel.SetMeterProvider(mp)
		_, testMetricsErr = monitoring.Setup(context.WithoutCancel(t.Context()), "test", nil)
	})
	if testMetricsErr != nil {
		t.Fatalf("monitoring.Setup: %v", testMetricsErr)
	}
	return testMetricsReader
}

type cacheCheckMetrics struct {
	Cancellations map[string]int64
	RetryDuration map[string]uint64
}

func attrString(set attribute.Set, key string) string {
	v, ok := set.Value(attribute.Key(key))
	if !ok {
		return ""
	}
	return v.AsString()
}

func collectCacheCheckMetrics(t *testing.T, reader *sdkmetric.ManualReader) cacheCheckMetrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("reader.Collect: %v", err)
	}
	res := cacheCheckMetrics{
		Cancellations: make(map[string]int64),
		RetryDuration: make(map[string]uint64),
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case "reapi.cancellations":
				sum, ok := m.Data.(metricdata.Sum[int64])
				if !ok {
					t.Fatalf("reapi.cancellations data type = %T, want Sum[int64]", m.Data)
				}
				for _, dp := range sum.DataPoints {
					if attrString(dp.Attributes, "call") == "cache-check" {
						res.Cancellations[attrString(dp.Attributes, "reason")] += dp.Value
					}
				}
			case "reapi.retry.duration":
				hist, ok := m.Data.(metricdata.Histogram[float64])
				if !ok {
					t.Fatalf("reapi.retry.duration data type = %T, want Histogram[float64]", m.Data)
				}
				for _, dp := range hist.DataPoints {
					if attrString(dp.Attributes, "call") == "cache-check" {
						res.RetryDuration[attrString(dp.Attributes, "outcome")] += dp.Count
					}
				}
			}
		}
	}
	return res
}

func diffCacheCheckMetrics(before, after cacheCheckMetrics) cacheCheckMetrics {
	var diff cacheCheckMetrics
	for k, v := range after.Cancellations {
		if d := v - before.Cancellations[k]; d != 0 {
			if diff.Cancellations == nil {
				diff.Cancellations = make(map[string]int64)
			}
			diff.Cancellations[k] = d
		}
	}
	for k, v := range after.RetryDuration {
		if d := v - before.RetryDuration[k]; d != 0 {
			if diff.RetryDuration == nil {
				diff.RetryDuration = make(map[string]uint64)
			}
			diff.RetryDuration[k] = d
		}
	}
	return diff
}

const testAttempt0MetadataKey = "x-test-attempt0"

func isTestAttempt0(ctx context.Context) bool {
	md, ok := metadata.FromIncomingContext(ctx)
	return ok && len(md.Get(testAttempt0MetadataKey)) > 0
}

// watchdogAttempt0Interceptor forwards the first RPC without the client's
// short deadline so the server's grpc-timeout timer cannot race with
// Client.GetActionResult's local watchdog. When the client deadline fires, it
// waits for started (if non-nil) so attempt 0 is guaranteed to have reached
// the server handler before canceling the server RPC, then optionally runs
// onClientTimeout before returning.
func watchdogAttempt0Interceptor(started <-chan struct{}, onClientTimeout func()) grpc.UnaryClientInterceptor {
	var calls atomic.Int32
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if calls.Add(1) != 1 {
			return invoker(ctx, method, req, reply, cc, opts...)
		}
		serverCtx, serverCancel := context.WithCancel(context.WithoutCancel(ctx))
		defer serverCancel()
		serverCtx = metadata.AppendToOutgoingContext(serverCtx, testAttempt0MetadataKey, "1")
		done := make(chan error, 1)
		go func() {
			done <- invoker(serverCtx, method, req, reply, cc, opts...)
		}()
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			if started != nil {
				select {
				case <-started:
				case err := <-done:
					return err
				}
			}
			serverCancel()
			<-done
			if onClientTimeout != nil {
				onClientTimeout()
			}
			return status.FromContextError(ctx.Err()).Err()
		}
	}
}

// watchdogAttempt0Setup wraps reply and returns a DialOption so attempt 0 is
// guaranteed to reach the server handler before the client watchdog cancels it.
func watchdogAttempt0Setup(reply func(ctx context.Context, n int) error, onClientTimeout func()) (func(ctx context.Context, n int) error, grpc.DialOption) {
	started := make(chan struct{})
	var markStarted sync.Once
	wrapped := func(ctx context.Context, n int) error {
		if isTestAttempt0(ctx) {
			markStarted.Do(func() { close(started) })
		}
		return reply(ctx, n)
	}
	return wrapped, grpc.WithUnaryInterceptor(watchdogAttempt0Interceptor(started, onClientTimeout))
}

func newTestClient(t *testing.T, cache *flakyActionCache, extraOpts ...grpc.DialOption) *Client {
	t.Helper()
	return &Client{
		opt:      Option{Instance: "projects/test/instances/default_instance"},
		digestFn: digest.SHA256,
		casConn:  dialWithServiceConfig(t, cache, extraOpts...),
		m:        iometrics.New("test"),
	}
}

func TestGetActionResultRetryBackoff(t *testing.T) {
	for _, tc := range []struct {
		attempt int
		minWant time.Duration
		maxWant time.Duration
	}{
		{attempt: 1, minWant: 120 * time.Millisecond, maxWant: 200 * time.Millisecond},
		{attempt: 2, minWant: 240 * time.Millisecond, maxWant: 400 * time.Millisecond},
	} {
		seen := make(map[time.Duration]bool)
		for range 50 {
			d := getActionResultRetryBackoff(tc.attempt)
			if d < tc.minWant || d > tc.maxWant {
				t.Fatalf("getActionResultRetryBackoff(%d) = %s, want within [%s, %s]", tc.attempt, d, tc.minWant, tc.maxWant)
			}
			seen[d] = true
		}
		if len(seen) < 2 {
			t.Errorf("getActionResultRetryBackoff(%d) produced no jitter across 50 samples: %v", tc.attempt, seen)
		}
	}
}

func TestClientGetActionResult_DeadlineRetries(t *testing.T) {
	reader := initTestMetrics(t)

	origTimeout := GetActionResultTimeout
	origBackoff := getActionResultRetryBackoff
	t.Cleanup(func() {
		GetActionResultTimeout = origTimeout
		getActionResultRetryBackoff = origBackoff
	})

	d := digest.SHA256.FromBytes([]byte("action"))

	for _, tc := range []struct {
		name              string
		firstTimeout      time.Duration
		watchdogTest      bool
		reply             func(ctx context.Context, n int) error
		wantAttempts      int
		wantCode          codes.Code
		wantCancellations map[string]int64
		wantRetryDuration map[string]uint64
		wantBackoff       []int
	}{
		{
			name:         "watchdog_then_ok",
			firstTimeout: 50 * time.Millisecond,
			watchdogTest: true,
			reply: func(ctx context.Context, _ int) error {
				if isTestAttempt0(ctx) {
					<-ctx.Done()
					return status.FromContextError(ctx.Err()).Err()
				}
				return nil
			},
			wantAttempts:      2,
			wantCode:          codes.OK,
			wantCancellations: map[string]int64{"pre_first_byte": 1},
			wantRetryDuration: map[string]uint64{"ok": 1},
		},
		{
			name:         "watchdog_then_deadline_then_ok",
			firstTimeout: 50 * time.Millisecond,
			watchdogTest: true,
			reply: func(ctx context.Context, n int) error {
				if isTestAttempt0(ctx) {
					<-ctx.Done()
					return status.FromContextError(ctx.Err()).Err()
				}
				if n == 2 {
					return status.Error(codes.DeadlineExceeded, "deadline exceeded")
				}
				return nil
			},
			wantAttempts:      3,
			wantCode:          codes.OK,
			wantCancellations: map[string]int64{"pre_first_byte": 1, "deadline": 1},
			wantRetryDuration: map[string]uint64{"err": 1},
			wantBackoff:       []int{1},
		},
		{
			name:         "watchdog_then_all_deadline_exceeded",
			firstTimeout: 50 * time.Millisecond,
			watchdogTest: true,
			reply: func(ctx context.Context, _ int) error {
				if isTestAttempt0(ctx) {
					<-ctx.Done()
					return status.FromContextError(ctx.Err()).Err()
				}
				return status.Error(codes.DeadlineExceeded, "deadline exceeded")
			},
			// 1 watchdog-cut attempt + 1 fallback + 2 retries.
			wantAttempts:      4,
			wantCode:          codes.DeadlineExceeded,
			wantCancellations: map[string]int64{"pre_first_byte": 1, "deadline": 2},
			wantRetryDuration: map[string]uint64{"err": 1},
			wantBackoff:       []int{1, 2},
		},
		{
			name:         "watchdog_disabled_all_deadline_exceeded",
			firstTimeout: 0,
			reply: func(_ context.Context, _ int) error {
				return status.Error(codes.DeadlineExceeded, "deadline exceeded")
			},
			// 1 initial attempt + 2 retries.
			wantAttempts:      3,
			wantCode:          codes.DeadlineExceeded,
			wantCancellations: map[string]int64{"deadline": 2},
			wantBackoff:       []int{1, 2},
		},
		{
			name:         "server_deadline_then_ok",
			firstTimeout: 30 * time.Second,
			reply: func(_ context.Context, n int) error {
				if n == 1 {
					return status.Error(codes.DeadlineExceeded, "backend deadline")
				}
				return nil
			},
			// 1 attempt-0 backend deadline + 1 immediate full-deadline recovery.
			wantAttempts:      2,
			wantCode:          codes.OK,
			wantCancellations: map[string]int64{"pre_first_byte_deadline": 1},
		},
		{
			name:         "server_deadline_before_watchdog",
			firstTimeout: 30 * time.Second,
			reply: func(_ context.Context, _ int) error {
				return status.Error(codes.DeadlineExceeded, "backend deadline")
			},
			// 1 first attempt + 1 full-deadline fallback + 2 retries.
			wantAttempts:      4,
			wantCode:          codes.DeadlineExceeded,
			wantCancellations: map[string]int64{"pre_first_byte_deadline": 1, "deadline": 2},
			wantBackoff:       []int{1, 2},
		},
		{
			// gRPC method config already retries Unavailable up to 5 times;
			// Client.GetActionResult must not stack another retry loop on top.
			name:         "unavailable_not_multiplied_with_watchdog",
			firstTimeout: 30 * time.Second,
			reply: func(_ context.Context, _ int) error {
				return status.Error(codes.Unavailable, "unavailable")
			},
			wantAttempts: 5,
			wantCode:     codes.Unavailable,
		},
		{
			name:         "unavailable_not_multiplied_without_watchdog",
			firstTimeout: 0,
			reply: func(_ context.Context, _ int) error {
				return status.Error(codes.Unavailable, "unavailable")
			},
			wantAttempts: 5,
			wantCode:     codes.Unavailable,
		},
		{
			name:         "not_found_not_retried",
			firstTimeout: 30 * time.Second,
			reply: func(_ context.Context, _ int) error {
				return status.Error(codes.NotFound, "not found")
			},
			wantAttempts: 1,
			wantCode:     codes.NotFound,
		},
		{
			name:         "unauthenticated_then_ok",
			firstTimeout: 30 * time.Second,
			reply: func(_ context.Context, n int) error {
				if n == 1 {
					return status.Error(codes.Unauthenticated, "token expired")
				}
				return nil
			},
			wantAttempts: 2,
			wantCode:     codes.OK,
			wantBackoff:  []int{1},
		},
		{
			name:         "unauthenticated_persists",
			firstTimeout: 30 * time.Second,
			reply: func(_ context.Context, _ int) error {
				return status.Error(codes.Unauthenticated, "token expired")
			},
			wantAttempts: 2,
			wantCode:     codes.Unauthenticated,
			wantBackoff:  []int{1},
		},
		{
			name:         "watchdog_disabled_unauthenticated_then_ok",
			firstTimeout: 0,
			reply: func(_ context.Context, n int) error {
				if n == 1 {
					return status.Error(codes.Unauthenticated, "token expired")
				}
				return nil
			},
			wantAttempts: 2,
			wantCode:     codes.OK,
			wantBackoff:  []int{1},
		},
		{
			name:         "watchdog_disabled_unauthenticated_persists",
			firstTimeout: 0,
			reply: func(_ context.Context, _ int) error {
				return status.Error(codes.Unauthenticated, "token expired")
			},
			wantAttempts: 2,
			wantCode:     codes.Unauthenticated,
			wantBackoff:  []int{1},
		},
		{
			name:         "watchdog_then_unauthenticated_then_ok",
			firstTimeout: 50 * time.Millisecond,
			watchdogTest: true,
			reply: func(ctx context.Context, n int) error {
				if isTestAttempt0(ctx) {
					<-ctx.Done()
					return status.FromContextError(ctx.Err()).Err()
				}
				if n == 2 {
					return status.Error(codes.Unauthenticated, "token expired")
				}
				return nil
			},
			wantAttempts:      3,
			wantCode:          codes.OK,
			wantCancellations: map[string]int64{"pre_first_byte": 1},
			wantRetryDuration: map[string]uint64{"err": 1},
			wantBackoff:       []int{1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			GetActionResultTimeout = tc.firstTimeout
			var gotBackoff []int
			getActionResultRetryBackoff = func(attempt int) time.Duration {
				gotBackoff = append(gotBackoff, attempt)
				return 0
			}
			reply := tc.reply
			var opts []grpc.DialOption
			if tc.watchdogTest {
				var opt grpc.DialOption
				reply, opt = watchdogAttempt0Setup(reply, nil)
				opts = append(opts, opt)
			}
			cache := &flakyActionCache{reply: reply}
			cli := newTestClient(t, cache, opts...)

			before := collectCacheCheckMetrics(t, reader)
			res, err := cli.GetActionResult(t.Context(), d)
			after := collectCacheCheckMetrics(t, reader)

			if got := status.Code(err); got != tc.wantCode {
				t.Errorf("GetActionResult code = %v, want %v (err: %v)", got, tc.wantCode, err)
			}
			if wantRes := tc.wantCode == codes.OK; (res != nil) != wantRes {
				t.Errorf("GetActionResult result non-nil = %v, want %v", res != nil, wantRes)
			}
			if got := cli.m.Stats().Ops; got != 1 {
				t.Errorf("iometrics Ops = %d, want 1", got)
			}
			if got := cache.count(); got != tc.wantAttempts {
				t.Errorf("server attempts = %d, want %d", got, tc.wantAttempts)
			}
			if !slices.Equal(gotBackoff, tc.wantBackoff) {
				t.Errorf("backoff called for attempts %v, want %v", gotBackoff, tc.wantBackoff)
			}
			wantMetrics := cacheCheckMetrics{
				Cancellations: tc.wantCancellations,
				RetryDuration: tc.wantRetryDuration,
			}
			if diff := cmp.Diff(wantMetrics, diffCacheCheckMetrics(before, after)); diff != "" {
				t.Errorf("cache-check metrics mismatch (-want +got):\n%s", diff)
			}
		})
	}

	t.Run("parent_ctx_expired_no_retry", func(t *testing.T) {
		GetActionResultTimeout = 30 * time.Second
		getActionResultRetryBackoff = func(int) time.Duration { return 0 }
		cache := &flakyActionCache{
			reply: func(_ context.Context, _ int) error {
				return status.Error(codes.DeadlineExceeded, "deadline exceeded")
			},
		}
		cli := newTestClient(t, cache)

		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		before := collectCacheCheckMetrics(t, reader)
		res, err := cli.GetActionResult(ctx, d)
		after := collectCacheCheckMetrics(t, reader)
		if got := status.Code(err); got != codes.DeadlineExceeded {
			t.Errorf("GetActionResult code = %v, want %v (err: %v)", got, codes.DeadlineExceeded, err)
		}
		if res != nil {
			t.Errorf("GetActionResult result = %v, want nil", res)
		}
		if got := cli.m.Stats().Ops; got != 1 {
			t.Errorf("iometrics Ops = %d, want 1", got)
		}
		if got := cache.count(); got != 0 {
			t.Errorf("server attempts = %d, want 0", got)
		}
		if diff := cmp.Diff(cacheCheckMetrics{}, diffCacheCheckMetrics(before, after)); diff != "" {
			t.Errorf("cache-check metrics mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("parent_deadline_expired_in_flight", func(t *testing.T) {
		GetActionResultTimeout = 30 * time.Second
		var gotBackoff []int
		getActionResultRetryBackoff = func(attempt int) time.Duration {
			gotBackoff = append(gotBackoff, attempt)
			return 0
		}
		cache := &flakyActionCache{
			reply: func(ctx context.Context, _ int) error {
				<-ctx.Done()
				return status.FromContextError(ctx.Err()).Err()
			},
		}
		cli := newTestClient(t, cache)

		before := collectCacheCheckMetrics(t, reader)
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		res, err := cli.GetActionResult(ctx, d)
		after := collectCacheCheckMetrics(t, reader)
		if got := status.Code(err); got != codes.DeadlineExceeded {
			t.Errorf("GetActionResult code = %v, want %v (err: %v)", got, codes.DeadlineExceeded, err)
		}
		if res != nil {
			t.Errorf("GetActionResult result = %v, want nil", res)
		}
		if got := cli.m.Stats().Ops; got != 1 {
			t.Errorf("iometrics Ops = %d, want 1", got)
		}
		if got := cache.count(); got != 1 {
			t.Errorf("server attempts = %d, want 1", got)
		}
		if len(gotBackoff) != 0 {
			t.Errorf("backoff called for attempts %v, want none", gotBackoff)
		}
		if diff := cmp.Diff(cacheCheckMetrics{}, diffCacheCheckMetrics(before, after)); diff != "" {
			t.Errorf("cache-check metrics mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("parent_canceled_after_watchdog", func(t *testing.T) {
		GetActionResultTimeout = 50 * time.Millisecond
		getActionResultRetryBackoff = func(int) time.Duration { return 0 }
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		reply, opt := watchdogAttempt0Setup(func(ctx context.Context, _ int) error {
			if isTestAttempt0(ctx) {
				<-ctx.Done()
				return status.FromContextError(ctx.Err()).Err()
			}
			return nil
		}, cancel)
		cache := &flakyActionCache{reply: reply}
		// Cancel parent right after the 50ms watchdog fires, before
		// GetActionResult evaluates whether to launch the fallback RPC.
		cli := newTestClient(t, cache, opt)

		before := collectCacheCheckMetrics(t, reader)
		res, err := cli.GetActionResult(ctx, d)
		after := collectCacheCheckMetrics(t, reader)
		if got := status.Code(err); got != codes.DeadlineExceeded {
			t.Errorf("GetActionResult code = %v, want %v (err: %v)", got, codes.DeadlineExceeded, err)
		}
		if res != nil {
			t.Errorf("GetActionResult result = %v, want nil", res)
		}
		if got := cli.m.Stats().Ops; got != 1 {
			t.Errorf("iometrics Ops = %d, want 1", got)
		}
		if got := cache.count(); got != 1 {
			t.Errorf("server attempts = %d, want 1", got)
		}
		if diff := cmp.Diff(cacheCheckMetrics{}, diffCacheCheckMetrics(before, after)); diff != "" {
			t.Errorf("cache-check metrics mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("parent_canceled_during_watchdog_retry", func(t *testing.T) {
		GetActionResultTimeout = 50 * time.Millisecond
		getActionResultRetryBackoff = func(int) time.Duration { return 0 }
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		reply, opt := watchdogAttempt0Setup(func(ctx context.Context, _ int) error {
			if isTestAttempt0(ctx) {
				<-ctx.Done()
				return status.FromContextError(ctx.Err()).Err()
			}
			// Cancel parent while the post-watchdog fallback is in flight.
			cancel()
			<-ctx.Done()
			return status.FromContextError(ctx.Err()).Err()
		}, nil)
		cache := &flakyActionCache{reply: reply}
		cli := newTestClient(t, cache, opt)

		before := collectCacheCheckMetrics(t, reader)
		res, err := cli.GetActionResult(ctx, d)
		after := collectCacheCheckMetrics(t, reader)
		if got := status.Code(err); got != codes.Canceled {
			t.Errorf("GetActionResult code = %v, want %v (err: %v)", got, codes.Canceled, err)
		}
		if res != nil {
			t.Errorf("GetActionResult result = %v, want nil", res)
		}
		if got := cli.m.Stats().Ops; got != 1 {
			t.Errorf("iometrics Ops = %d, want 1", got)
		}
		if got := cache.count(); got != 2 {
			t.Errorf("server attempts = %d, want 2", got)
		}
		wantMetrics := cacheCheckMetrics{Cancellations: map[string]int64{"pre_first_byte": 1}}
		if diff := cmp.Diff(wantMetrics, diffCacheCheckMetrics(before, after)); diff != "" {
			t.Errorf("cache-check metrics mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("parent_canceled_during_backoff", func(t *testing.T) {
		GetActionResultTimeout = 0
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		inBackoff := make(chan struct{})
		var gotBackoff []int
		getActionResultRetryBackoff = func(attempt int) time.Duration {
			gotBackoff = append(gotBackoff, attempt)
			close(inBackoff)
			return 10 * time.Second
		}
		cache := &flakyActionCache{
			reply: func(_ context.Context, _ int) error {
				return status.Error(codes.DeadlineExceeded, "deadline exceeded")
			},
		}
		cli := newTestClient(t, cache)

		go func() {
			select {
			case <-inBackoff:
				cancel()
			case <-t.Context().Done():
			}
		}()

		before := collectCacheCheckMetrics(t, reader)
		res, err := cli.GetActionResult(ctx, d)
		after := collectCacheCheckMetrics(t, reader)
		if got := status.Code(err); got != codes.Canceled {
			t.Errorf("GetActionResult code = %v, want %v (err: %v)", got, codes.Canceled, err)
		}
		if res != nil {
			t.Errorf("GetActionResult result = %v, want nil", res)
		}
		if got := cli.m.Stats().Ops; got != 1 {
			t.Errorf("iometrics Ops = %d, want 1", got)
		}
		if got := cache.count(); got != 1 {
			t.Errorf("server attempts = %d, want 1", got)
		}
		if want := []int{1}; !slices.Equal(gotBackoff, want) {
			t.Errorf("backoff called for attempts %v, want %v", gotBackoff, want)
		}
		if diff := cmp.Diff(cacheCheckMetrics{}, diffCacheCheckMetrics(before, after)); diff != "" {
			t.Errorf("cache-check metrics mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("backoff_waits_before_retry", func(t *testing.T) {
		GetActionResultTimeout = 0
		const delay = 20 * time.Millisecond
		getActionResultRetryBackoff = func(int) time.Duration { return delay }
		cache := &flakyActionCache{
			reply: func(_ context.Context, n int) error {
				if n == 1 {
					return status.Error(codes.DeadlineExceeded, "deadline exceeded")
				}
				return nil
			},
		}
		cli := newTestClient(t, cache)

		before := collectCacheCheckMetrics(t, reader)
		start := time.Now()
		res, err := cli.GetActionResult(t.Context(), d)
		elapsed := time.Since(start)
		after := collectCacheCheckMetrics(t, reader)

		if got := status.Code(err); got != codes.OK {
			t.Errorf("GetActionResult code = %v, want %v (err: %v)", got, codes.OK, err)
		}
		if res == nil {
			t.Errorf("GetActionResult result = nil, want non-nil")
		}
		if got := cli.m.Stats().Ops; got != 1 {
			t.Errorf("iometrics Ops = %d, want 1", got)
		}
		if elapsed < delay {
			t.Errorf("elapsed = %s, want >= %s", elapsed, delay)
		}
		if got := cache.count(); got != 2 {
			t.Errorf("server attempts = %d, want 2", got)
		}
		wantMetrics := cacheCheckMetrics{Cancellations: map[string]int64{"deadline": 1}}
		if diff := cmp.Diff(wantMetrics, diffCacheCheckMetrics(before, after)); diff != "" {
			t.Errorf("cache-check metrics mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("parent_canceled_during_auth_backoff", func(t *testing.T) {
		GetActionResultTimeout = 30 * time.Second
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		inBackoff := make(chan struct{})
		var gotBackoff []int
		getActionResultRetryBackoff = func(attempt int) time.Duration {
			gotBackoff = append(gotBackoff, attempt)
			close(inBackoff)
			return 10 * time.Second
		}
		cache := &flakyActionCache{
			reply: func(_ context.Context, _ int) error {
				return status.Error(codes.Unauthenticated, "token expired")
			},
		}
		cli := newTestClient(t, cache)

		go func() {
			select {
			case <-inBackoff:
				cancel()
			case <-t.Context().Done():
			}
		}()

		before := collectCacheCheckMetrics(t, reader)
		res, err := cli.GetActionResult(ctx, d)
		after := collectCacheCheckMetrics(t, reader)
		if got := status.Code(err); got != codes.Canceled {
			t.Errorf("GetActionResult code = %v, want %v (err: %v)", got, codes.Canceled, err)
		}
		if res != nil {
			t.Errorf("GetActionResult result = %v, want nil", res)
		}
		if got := cli.m.Stats().Ops; got != 1 {
			t.Errorf("iometrics Ops = %d, want 1", got)
		}
		if got := cache.count(); got != 1 {
			t.Errorf("server attempts = %d, want 1", got)
		}
		if want := []int{1}; !slices.Equal(gotBackoff, want) {
			t.Errorf("backoff called for attempts %v, want %v", gotBackoff, want)
		}
		if diff := cmp.Diff(cacheCheckMetrics{}, diffCacheCheckMetrics(before, after)); diff != "" {
			t.Errorf("cache-check metrics mismatch (-want +got):\n%s", diff)
		}
	})
}

// setupGetActionResultDeadlineTest configures GetActionResultTimeout,
// getActionResultRetryBackoff, and timeUntil for a test and restores them via
// t.Cleanup. Calling the returned expire function makes timeUntil report 0 for
// any deadline while leaving ctx.Err() unchanged.
func setupGetActionResultDeadlineTest(t *testing.T, firstTimeout time.Duration, backoff func(int) time.Duration) (expire func()) {
	t.Helper()
	origTimeout := GetActionResultTimeout
	origBackoff := getActionResultRetryBackoff
	origTimeUntil := timeUntil
	t.Cleanup(func() {
		GetActionResultTimeout = origTimeout
		getActionResultRetryBackoff = origBackoff
		timeUntil = origTimeUntil
	})
	GetActionResultTimeout = firstTimeout
	getActionResultRetryBackoff = backoff
	var expired atomic.Bool
	timeUntil = func(dl time.Time) time.Duration {
		if expired.Load() {
			return 0
		}
		return origTimeUntil(dl)
	}
	return func() { expired.Store(true) }
}

func TestClientGetActionResult_ParentDeadlineElapsedBeforeCtxErr(t *testing.T) {
	reader := initTestMetrics(t)
	d := digest.SHA256.FromBytes([]byte("action"))

	for _, tc := range []struct {
		name         string
		firstTimeout time.Duration
	}{
		{name: "with_watchdog", firstTimeout: 30 * time.Second},
		{name: "without_watchdog", firstTimeout: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotBackoff []int
			expire := setupGetActionResultDeadlineTest(t, tc.firstTimeout, func(attempt int) time.Duration {
				gotBackoff = append(gotBackoff, attempt)
				return 0
			})
			ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
			defer cancel()
			cache := &flakyActionCache{
				reply: func(_ context.Context, _ int) error {
					expire()
					return status.Error(codes.DeadlineExceeded, "context deadline exceeded")
				},
			}
			cli := newTestClient(t, cache)

			before := collectCacheCheckMetrics(t, reader)
			res, err := cli.GetActionResult(ctx, d)
			after := collectCacheCheckMetrics(t, reader)
			if got := status.Code(err); got != codes.DeadlineExceeded {
				t.Errorf("GetActionResult code = %v, want %v (err: %v)", got, codes.DeadlineExceeded, err)
			}
			if res != nil {
				t.Errorf("GetActionResult result = %v, want nil", res)
			}
			if got := cli.m.Stats().Ops; got != 1 {
				t.Errorf("iometrics Ops = %d, want 1", got)
			}
			if got := cache.count(); got != 1 {
				t.Errorf("server attempts = %d, want 1", got)
			}
			if len(gotBackoff) != 0 {
				t.Errorf("backoff called for attempts %v, want none", gotBackoff)
			}
			if diff := cmp.Diff(cacheCheckMetrics{}, diffCacheCheckMetrics(before, after)); diff != "" {
				t.Errorf("cache-check metrics mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestClientGetActionResult_ParentDeadlineElapsedDuringBackoff(t *testing.T) {
	reader := initTestMetrics(t)
	d := digest.SHA256.FromBytes([]byte("action"))

	var gotBackoff []int
	var expire func()
	expire = setupGetActionResultDeadlineTest(t, 0, func(attempt int) time.Duration {
		gotBackoff = append(gotBackoff, attempt)
		expire()
		return 0
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	cache := &flakyActionCache{
		reply: func(_ context.Context, _ int) error {
			return status.Error(codes.DeadlineExceeded, "deadline exceeded")
		},
	}
	cli := newTestClient(t, cache)

	before := collectCacheCheckMetrics(t, reader)
	res, err := cli.GetActionResult(ctx, d)
	after := collectCacheCheckMetrics(t, reader)
	if got := status.Code(err); got != codes.DeadlineExceeded {
		t.Errorf("GetActionResult code = %v, want %v (err: %v)", got, codes.DeadlineExceeded, err)
	}
	if res != nil {
		t.Errorf("GetActionResult result = %v, want nil", res)
	}
	if got := cli.m.Stats().Ops; got != 1 {
		t.Errorf("iometrics Ops = %d, want 1", got)
	}
	if got := cache.count(); got != 1 {
		t.Errorf("server attempts = %d, want 1", got)
	}
	if want := []int{1}; !slices.Equal(gotBackoff, want) {
		t.Errorf("backoff called for attempts %v, want %v", gotBackoff, want)
	}
	if diff := cmp.Diff(cacheCheckMetrics{}, diffCacheCheckMetrics(before, after)); diff != "" {
		t.Errorf("cache-check metrics mismatch (-want +got):\n%s", diff)
	}
}

func TestClientGetActionResult_ParentDeadlineElapsedDuringWatchdogRetry(t *testing.T) {
	reader := initTestMetrics(t)
	d := digest.SHA256.FromBytes([]byte("action"))

	var gotBackoff []int
	expire := setupGetActionResultDeadlineTest(t, 50*time.Millisecond, func(attempt int) time.Duration {
		gotBackoff = append(gotBackoff, attempt)
		return 0
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	reply, opt := watchdogAttempt0Setup(func(sctx context.Context, _ int) error {
		if isTestAttempt0(sctx) {
			<-sctx.Done()
			return status.FromContextError(sctx.Err()).Err()
		}
		expire()
		return status.Error(codes.DeadlineExceeded, "context deadline exceeded")
	}, nil)
	cache := &flakyActionCache{reply: reply}
	cli := newTestClient(t, cache, opt)

	before := collectCacheCheckMetrics(t, reader)
	res, err := cli.GetActionResult(ctx, d)
	after := collectCacheCheckMetrics(t, reader)
	if got := status.Code(err); got != codes.DeadlineExceeded {
		t.Errorf("GetActionResult code = %v, want %v (err: %v)", got, codes.DeadlineExceeded, err)
	}
	if res != nil {
		t.Errorf("GetActionResult result = %v, want nil", res)
	}
	if got := cli.m.Stats().Ops; got != 1 {
		t.Errorf("iometrics Ops = %d, want 1", got)
	}
	if got := cache.count(); got != 2 {
		t.Errorf("server attempts = %d, want 2", got)
	}
	if len(gotBackoff) != 0 {
		t.Errorf("backoff called for attempts %v, want none", gotBackoff)
	}
	wantMetrics := cacheCheckMetrics{Cancellations: map[string]int64{"pre_first_byte": 1}}
	if diff := cmp.Diff(wantMetrics, diffCacheCheckMetrics(before, after)); diff != "" {
		t.Errorf("cache-check metrics mismatch (-want +got):\n%s", diff)
	}
}
