// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package reapi_test

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/auth/cred"
	"go.chromium.org/build/siso/o11y/monitoring"
	"go.chromium.org/build/siso/reapi"
)

// lookupServer is an action cache whose answers the test decides. It
// counts the requests of every method.
type lookupServer struct {
	// answer returns the error for request n (1-based) of a method, or
	// nil for the method's normal answer. To simulate a hanging service,
	// block until ctx is done.
	answer func(ctx context.Context, n int) error

	mu       sync.Mutex
	requests map[string]int
}

func (s *lookupServer) intercept(ctx context.Context, _ any, info *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
	s.mu.Lock()
	if s.requests == nil {
		s.requests = make(map[string]int)
	}
	s.requests[info.FullMethod]++
	n := s.requests[info.FullMethod]
	s.mu.Unlock()
	if err := s.answer(ctx, n); err != nil {
		return nil, err
	}
	return &rpb.ActionResult{
		OutputFiles: []*rpb.OutputFile{{Path: "out.o", Digest: digest.SHA256.Empty().Proto()}},
	}, nil
}

func (s *lookupServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests[rpb.ActionCache_GetActionResult_FullMethodName]
}

// newLookupClient serves s over bufconn and returns a client that dials
// it with the production service config. Call it inside a synctest
// bubble.
func newLookupClient(t *testing.T, s *lookupServer) *reapi.Client {
	t.Helper()
	return newLookupClientWith(t, s, reapi.Option{Address: "bufnet"})
}

func newLookupClientWith(t *testing.T, s *lookupServer, opt reapi.Option) *reapi.Client {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(grpc.UnaryInterceptor(s.intercept))
	rpb.RegisterActionCacheServer(srv, rpb.UnimplementedActionCacheServer{})
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)

	dopts := append(reapi.DialOptions(keepalive.ClientParameters{}),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	conn, err := grpc.NewClient("passthrough:///bufnet", dopts...)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	client, err := reapi.NewFromConn(t.Context(), opt, cred.Cred{}, conn, conn, conn)
	if err != nil {
		t.Fatalf("NewFromConn: %v", err)
	}
	t.Cleanup(func() { client.Close() })
	return client
}

func hang(ctx context.Context, _ int) error {
	<-ctx.Done()
	return status.FromContextError(ctx.Err()).Err()
}

func unavailable(context.Context, int) error {
	return status.Error(codes.Unavailable, "backend unavailable")
}

func TestGetActionResult_Lookup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(ctx context.Context, n int) error

		// wantErr is a substring of the LookupError, or "" for a hit.
		wantErr string
		// wantCode is the code of an error that is not a LookupError.
		wantCode                   codes.Code
		minRequests, maxRequests   int
		minDuration, maxDuration   time.Duration
		wantLookupErrorLastErrCode codes.Code
	}{
		{
			name:        "hit",
			answer:      func(context.Context, int) error { return nil },
			minRequests: 1,
			maxRequests: 1,
		},
		{
			name:        "miss",
			answer:      func(context.Context, int) error { return status.Error(codes.NotFound, "no result") },
			wantCode:    codes.NotFound,
			minRequests: 1,
			maxRequests: 1,
		},
		{
			// The attempts start at 0 s (cut at 2 s) and then at the
			// end of the attempt before plus a backoff: with 10 s per
			// attempt, the sixth or seventh runs into the 60 s.
			name:                       "hangs",
			answer:                     hang,
			wantErr:                    "the action cache at bufnet did not answer in 60s",
			minRequests:                6,
			maxRequests:                7,
			minDuration:                60 * time.Second,
			maxDuration:                60 * time.Second,
			wantLookupErrorLastErrCode: codes.DeadlineExceeded,
		},
		{
			// One request and ten retries. The delays double from
			// 0.2 s up to 10 s, less up to 40% jitter.
			name:                       "unavailable",
			answer:                     unavailable,
			wantErr:                    "the action cache at bufnet did not answer in ",
			minRequests:                11,
			maxRequests:                11,
			minDuration:                6 * time.Second,
			maxDuration:                60 * time.Second,
			wantLookupErrorLastErrCode: codes.Unavailable,
		},
		{
			name: "answers_on_the_third_attempt",
			answer: func(ctx context.Context, n int) error {
				if n < 3 {
					return unavailable(ctx, n)
				}
				return nil
			},
			minRequests: 3,
			maxRequests: 3,
			maxDuration: 2 * time.Second,
		},
		{
			// Slower than the first-attempt timeout, so the lookup
			// must retry and succeed.
			name: "answers_after_5_s",
			answer: func(ctx context.Context, n int) error {
				select {
				case <-time.After(5 * time.Second):
					return nil
				case <-ctx.Done():
					return status.FromContextError(ctx.Err()).Err()
				}
			},
			minRequests: 2,
			maxRequests: 2,
			minDuration: 7 * time.Second,
			maxDuration: 8 * time.Second,
		},
		{
			// Backend returns DeadlineExceeded immediately on attempt 1
			// before the 2 s local timeout fires; lookup still retries.
			name: "fast_backend_deadline",
			answer: func(_ context.Context, n int) error {
				if n == 1 {
					return status.Error(codes.DeadlineExceeded, "backend deadline")
				}
				return nil
			},
			minRequests: 2,
			maxRequests: 2,
			maxDuration: time.Second,
		},
		{
			// One retry, in case the token had expired.
			name:        "permission_denied",
			answer:      func(context.Context, int) error { return status.Error(codes.PermissionDenied, "no permission") },
			wantCode:    codes.PermissionDenied,
			minRequests: 2,
			maxRequests: 2,
			maxDuration: time.Second,
		},
		{
			name:        "invalid_argument",
			answer:      func(context.Context, int) error { return status.Error(codes.InvalidArgument, "bad digest") },
			wantCode:    codes.InvalidArgument,
			minRequests: 1,
			maxRequests: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &lookupServer{answer: tc.answer}
				client := newLookupClient(t, s)

				start := time.Now()
				result, err := client.GetActionResult(t.Context(), digest.SHA256.Empty())
				elapsed := time.Since(start)

				lerr, isLookupError := errors.AsType[reapi.LookupError](err)
				switch {
				case tc.wantErr != "":
					if !isLookupError || !strings.Contains(err.Error(), tc.wantErr) {
						t.Fatalf("GetActionResult error = %v, want a LookupError with %q", err, tc.wantErr)
					}
					if got := status.Code(lerr.Err); got != tc.wantLookupErrorLastErrCode {
						t.Errorf("last error = %v, want code %v", lerr.Err, tc.wantLookupErrorLastErrCode)
					}
					if got := s.count(); lerr.Attempts != got {
						t.Errorf("LookupError.Attempts = %d, but the server got %d requests", lerr.Attempts, got)
					}
					if code := status.Code(err); code != codes.Unknown {
						t.Errorf("status.Code(LookupError) = %v, want %v, or retry loops take it for a transient error", code, codes.Unknown)
					}
				case tc.wantCode != codes.OK:
					if isLookupError || status.Code(err) != tc.wantCode {
						t.Fatalf("GetActionResult error = %v, want code %v", err, tc.wantCode)
					}
				default:
					if err != nil {
						t.Fatalf("GetActionResult: %v", err)
					}
					if len(result.GetOutputFiles()) != 1 {
						t.Errorf("GetActionResult = %v, want the server's result", result)
					}
				}
				if got := s.count(); got < tc.minRequests || got > tc.maxRequests {
					t.Errorf("the server got %d requests, want %d to %d", got, tc.minRequests, tc.maxRequests)
				}
				if elapsed < tc.minDuration || elapsed > tc.maxDuration {
					t.Errorf("GetActionResult took %s, want %s to %s", elapsed, tc.minDuration, tc.maxDuration)
				}
			})
		})
	}
}

// A lookup stops immediately when the caller's context is canceled or hits
// its own deadline shorter than the 60 s lookup timeout.
func TestGetActionResult_LookupCanceled(t *testing.T) {
	t.Run("during_attempt", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &lookupServer{answer: hang}
			client := newLookupClient(t, s)

			ctx, cancel := context.WithCancel(t.Context())
			time.AfterFunc(15*time.Second, cancel)
			start := time.Now()
			_, err := client.GetActionResult(ctx, digest.SHA256.Empty())
			if _, ok := errors.AsType[reapi.LookupError](err); ok || err == nil {
				t.Errorf("GetActionResult error = %v, want the cancellation", err)
			}
			if elapsed := time.Since(start); elapsed != 15*time.Second {
				t.Errorf("GetActionResult took %s, want 15s", elapsed)
			}
		})
	})
	t.Run("during_backoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &lookupServer{answer: unavailable}
			client := newLookupClient(t, s)

			ctx, cancel := context.WithCancel(t.Context())
			// Attempt 1 fails immediately and sleeps at least 200 ms.
			time.AfterFunc(100*time.Millisecond, cancel)
			start := time.Now()
			_, err := client.GetActionResult(ctx, digest.SHA256.Empty())
			if _, ok := errors.AsType[reapi.LookupError](err); ok || !errors.Is(err, context.Canceled) {
				t.Errorf("GetActionResult error = %v, want context.Canceled", err)
			}
			if elapsed := time.Since(start); elapsed != 100*time.Millisecond {
				t.Errorf("GetActionResult took %s, want 100ms", elapsed)
			}
			if got := s.count(); got != 1 {
				t.Errorf("the server got %d requests, want 1", got)
			}
		})
	})
	t.Run("parent_deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &lookupServer{answer: hang}
			client := newLookupClient(t, s)

			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			start := time.Now()
			_, err := client.GetActionResult(ctx, digest.SHA256.Empty())
			if _, ok := errors.AsType[reapi.LookupError](err); ok {
				t.Errorf("GetActionResult error = %v, want parent deadline, not LookupError", err)
			}
			if status.Code(err) != codes.DeadlineExceeded && !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("GetActionResult error = %v, want DeadlineExceeded", err)
			}
			if elapsed := time.Since(start); elapsed != 15*time.Second {
				t.Errorf("GetActionResult took %s, want 15s", elapsed)
			}
		})
	})
}

// Disabling GetActionResultTimeout lets the first attempt run up to the full
// per-attempt deadline without a 2 s cut.
func TestGetActionResult_FirstAttemptTimeoutDisabled(t *testing.T) {
	orig := reapi.GetActionResultTimeout
	reapi.GetActionResultTimeout = 0
	t.Cleanup(func() { reapi.GetActionResultTimeout = orig })

	synctest.Test(t, func(t *testing.T) {
		s := &lookupServer{answer: func(ctx context.Context, _ int) error {
			select {
			case <-time.After(5 * time.Second):
				return nil
			case <-ctx.Done():
				return status.FromContextError(ctx.Err()).Err()
			}
		}}
		client := newLookupClient(t, s)

		start := time.Now()
		result, err := client.GetActionResult(t.Context(), digest.SHA256.Empty())
		if err != nil {
			t.Fatalf("GetActionResult: %v", err)
		}
		if len(result.GetOutputFiles()) != 1 {
			t.Errorf("GetActionResult = %v, want the server's result", result)
		}
		if got := s.count(); got != 1 {
			t.Errorf("the server got %d requests, want 1", got)
		}
		if elapsed := time.Since(start); elapsed != 5*time.Second {
			t.Errorf("GetActionResult took %s, want 5s", elapsed)
		}
	})
}

var (
	lookupMetricsOnce   sync.Once
	lookupMetricsReader *sdkmetric.ManualReader
	lookupMetricsErr    error
)

func initLookupMetrics(t *testing.T) *sdkmetric.ManualReader {
	t.Helper()
	lookupMetricsOnce.Do(func() {
		lookupMetricsReader = sdkmetric.NewManualReader()
		mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(lookupMetricsReader))
		otel.SetMeterProvider(mp)
		_, lookupMetricsErr = monitoring.Setup(context.WithoutCancel(t.Context()), "test", nil)
	})
	if lookupMetricsErr != nil {
		t.Fatalf("monitoring.Setup: %v", lookupMetricsErr)
	}
	return lookupMetricsReader
}

func collectCacheCheckMetrics(t *testing.T, reader *sdkmetric.ManualReader) (map[string]int64, map[string]uint64) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.WithoutCancel(t.Context()), &rm); err != nil {
		t.Fatalf("reader.Collect: %v", err)
	}
	cancellations := make(map[string]int64)
	retryDurations := make(map[string]uint64)
	attrStr := func(set attribute.Set, key string) string {
		v, ok := set.Value(attribute.Key(key))
		if !ok {
			return ""
		}
		return v.AsString()
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case "reapi.cancellations":
				sum, ok := m.Data.(metricdata.Sum[int64])
				if !ok {
					continue
				}
				for _, dp := range sum.DataPoints {
					if attrStr(dp.Attributes, "call") == "cache-check" {
						cancellations[attrStr(dp.Attributes, "reason")] += dp.Value
					}
				}
			case "reapi.retry.duration":
				hist, ok := m.Data.(metricdata.Histogram[float64])
				if !ok {
					continue
				}
				for _, dp := range hist.DataPoints {
					if attrStr(dp.Attributes, "call") == "cache-check" {
						retryDurations[attrStr(dp.Attributes, "outcome")] += dp.Count
					}
				}
			}
		}
	}
	return cancellations, retryDurations
}

// GetActionResult records pre_first_byte (and retry duration) only when its
// own first-attempt timeout fires, pre_first_byte_deadline when the backend
// returns DeadlineExceeded on attempt 1, and deadline on later attempts.
func TestGetActionResult_CancellationMetrics(t *testing.T) {
	reader := initLookupMetrics(t)
	for _, tc := range []struct {
		name               string
		answer             func(ctx context.Context, n int) error
		wantPreFirstByte   int64
		wantPreFirstDeadln int64
		wantDeadline       int64
		wantRetryOK        uint64
		wantRetryErr       uint64
	}{
		{
			name: "local_first_attempt_cut",
			answer: func(ctx context.Context, n int) error {
				if n == 1 {
					return hang(ctx, n)
				}
				return nil
			},
			wantPreFirstByte: 1,
			wantRetryOK:      1,
		},
		{
			name: "fast_backend_deadline_on_attempt_1",
			answer: func(_ context.Context, n int) error {
				if n == 1 {
					return status.Error(codes.DeadlineExceeded, "backend deadline")
				}
				return nil
			},
			wantPreFirstDeadln: 1,
		},
		{
			name: "local_cut_then_attempt_2_deadline",
			answer: func(ctx context.Context, n int) error {
				switch n {
				case 1:
					return hang(ctx, n)
				case 2:
					return status.Error(codes.DeadlineExceeded, "backend deadline")
				default:
					return nil
				}
			},
			wantPreFirstByte: 1,
			wantDeadline:     1,
			wantRetryErr:     1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			beforeC, beforeR := collectCacheCheckMetrics(t, reader)
			synctest.Test(t, func(t *testing.T) {
				s := &lookupServer{answer: tc.answer}
				client := newLookupClient(t, s)
				if _, err := client.GetActionResult(t.Context(), digest.SHA256.Empty()); err != nil {
					t.Fatalf("GetActionResult: %v", err)
				}
			})
			afterC, afterR := collectCacheCheckMetrics(t, reader)
			if got := afterC["pre_first_byte"] - beforeC["pre_first_byte"]; got != tc.wantPreFirstByte {
				t.Errorf("pre_first_byte delta = %d, want %d", got, tc.wantPreFirstByte)
			}
			if got := afterC["pre_first_byte_deadline"] - beforeC["pre_first_byte_deadline"]; got != tc.wantPreFirstDeadln {
				t.Errorf("pre_first_byte_deadline delta = %d, want %d", got, tc.wantPreFirstDeadln)
			}
			if got := afterC["deadline"] - beforeC["deadline"]; got != tc.wantDeadline {
				t.Errorf("deadline delta = %d, want %d", got, tc.wantDeadline)
			}
			if got := afterR["ok"] - beforeR["ok"]; got != tc.wantRetryOK {
				t.Errorf("retry.duration ok delta = %d, want %d", got, tc.wantRetryOK)
			}
			if got := afterR["err"] - beforeR["err"]; got != tc.wantRetryErr {
				t.Errorf("retry.duration err delta = %d, want %d", got, tc.wantRetryErr)
			}
		})
	}
}

func TestGetActionResult_LookupErrorNamesCASAddress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &lookupServer{answer: unavailable}
		client := newLookupClientWith(t, s, reapi.Option{Address: "bufnet", CASAddress: "casnet"})
		_, err := client.GetActionResult(t.Context(), digest.SHA256.Empty())
		if lerr, ok := errors.AsType[reapi.LookupError](err); !ok || lerr.Address != "casnet" {
			t.Errorf("GetActionResult error = %v, want a LookupError of casnet", err)
		}
	})
}
