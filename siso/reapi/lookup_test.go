// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package reapi_test

import (
	"context"
	"errors"
	"maps"
	"net"
	"slices"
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
	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/o11y/monitoring"
	"go.chromium.org/build/siso/reapi"
)

// lookupServer is an action cache and a CAS whose answers the test
// decides. It counts the requests of every method.
type lookupServer struct {
	// answer returns the error for request n (1-based) of a method, or
	// nil for the method's normal answer. To simulate a hanging service,
	// block until ctx is done.
	answer func(ctx context.Context, n int) error
	// onRequest, if non-nil, is called before answer with the gRPC method
	// and request message.
	onRequest func(method string, req any)
	// missing makes FindMissingBlobs answer that it has none of the
	// blobs.
	missing bool
	// capabilities, if non-nil, is returned by GetCapabilities without
	// consulting answer.
	capabilities *rpb.ServerCapabilities

	mu       sync.Mutex
	requests map[string]int
}

func (s *lookupServer) intercept(ctx context.Context, req any, info *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
	if info.FullMethod == rpb.Capabilities_GetCapabilities_FullMethodName && s.capabilities != nil {
		return s.capabilities, nil
	}
	s.mu.Lock()
	if s.requests == nil {
		s.requests = make(map[string]int)
	}
	s.requests[info.FullMethod]++
	n := s.requests[info.FullMethod]
	s.mu.Unlock()
	if info.FullMethod == rpb.ContentAddressableStorage_BatchUpdateBlobs_FullMethodName {
		return &rpb.BatchUpdateBlobsResponse{}, nil
	}
	if s.onRequest != nil {
		s.onRequest(info.FullMethod, req)
	}
	if err := s.answer(ctx, n); err != nil {
		return nil, err
	}
	switch info.FullMethod {
	case rpb.ContentAddressableStorage_FindMissingBlobs_FullMethodName:
		resp := &rpb.FindMissingBlobsResponse{}
		if s.missing {
			resp.MissingBlobDigests = req.(*rpb.FindMissingBlobsRequest).GetBlobDigests()
		}
		return resp, nil
	case rpb.ActionCache_ListActions_FullMethodName:
		return &rpb.ListActionsResponse{}, nil
	}
	return &rpb.ActionResult{
		OutputFiles: []*rpb.OutputFile{{Path: "out.o", Digest: digest.SHA256.Empty().Proto()}},
	}, nil
}

// unknown counts the requests to services that s does not serve, such
// as ByteStream.
func (s *lookupServer) unknown(_ any, stream grpc.ServerStream) error {
	method, _ := grpc.MethodFromServerStream(stream)
	s.mu.Lock()
	if s.requests == nil {
		s.requests = make(map[string]int)
	}
	s.requests[method]++
	s.mu.Unlock()
	return status.Error(codes.Unimplemented, "unknown service")
}

func (s *lookupServer) count(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests[method]
}

// methods returns the methods that got a request.
func (s *lookupServer) methods() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.requests))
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
	srv := grpc.NewServer(grpc.UnaryInterceptor(s.intercept), grpc.UnknownServiceHandler(s.unknown))
	rpb.RegisterActionCacheServer(srv, rpb.UnimplementedActionCacheServer{})
	rpb.RegisterContentAddressableStorageServer(srv, rpb.UnimplementedContentAddressableStorageServer{})
	rpb.RegisterCapabilitiesServer(srv, rpb.UnimplementedCapabilitiesServer{})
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
	const method = rpb.ActionCache_GetActionResult_FullMethodName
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
					if got := s.count(method); lerr.Attempts != got {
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
				if got := s.count(method); got < tc.minRequests || got > tc.maxRequests {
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
	const method = rpb.ActionCache_GetActionResult_FullMethodName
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
			if got := s.count(method); got != 1 {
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
	const method = rpb.ActionCache_GetActionResult_FullMethodName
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
		if got := s.count(method); got != 1 {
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

func TestMissing_Lookup(t *testing.T) {
	const method = rpb.ContentAddressableStorage_FindMissingBlobs_FullMethodName
	for _, tc := range []struct {
		name   string
		answer func(ctx context.Context, n int) error

		// wantErr is a substring of the LookupError, or "" when the
		// CAS answers.
		wantErr                  string
		minRequests, maxRequests int
		minDuration, maxDuration time.Duration
	}{
		{
			name:        "answers",
			answer:      func(context.Context, int) error { return nil },
			minRequests: 1,
			maxRequests: 1,
		},
		{
			// Every attempt gets 10 s, so the sixth runs into the
			// 60 s, unless the backoffs before it took too long.
			name:        "hangs",
			answer:      hang,
			wantErr:     "the CAS at bufnet did not answer in 60s",
			minRequests: 5,
			maxRequests: 6,
			minDuration: 60 * time.Second,
			maxDuration: 60 * time.Second,
		},
		{
			name:        "unavailable",
			answer:      unavailable,
			wantErr:     "the CAS at bufnet did not answer in ",
			minRequests: 11,
			maxRequests: 11,
			minDuration: 6 * time.Second,
			maxDuration: 60 * time.Second,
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &lookupServer{answer: tc.answer}
				client := newLookupClient(t, s)
				data := blob.FromBytes(digest.SHA256, "input", []byte("input"))

				start := time.Now()
				missing, err := client.Missing(t.Context(), []digest.Digest{data.Digest()})
				elapsed := time.Since(start)

				if tc.wantErr != "" {
					if _, ok := errors.AsType[reapi.LookupError](err); !ok || !strings.Contains(err.Error(), tc.wantErr) {
						t.Errorf("Missing error = %v, want a LookupError with %q", err, tc.wantErr)
					}
				} else if err != nil || len(missing) != 0 {
					t.Errorf("Missing = %v, %v, want no missing blob", missing, err)
				}
				if got := s.count(method); got < tc.minRequests || got > tc.maxRequests {
					t.Errorf("the server got %d requests, want %d to %d", got, tc.minRequests, tc.maxRequests)
				}
				if elapsed < tc.minDuration || elapsed > tc.maxDuration {
					t.Errorf("Missing took %s, want %s to %s", elapsed, tc.minDuration, tc.maxDuration)
				}
			})
		})
	}
}

// When FindMissingBlobs gets no answer, UploadAll must not take the
// blobs for missing and upload them.
func TestUploadAll_NoUploadWithoutAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(ctx context.Context, n int) error
	}{
		{name: "hangs", answer: hang},
		{name: "unavailable", answer: unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &lookupServer{answer: tc.answer}
				client := newLookupClient(t, s)
				ds := blob.NewStore()
				ds.Set(blob.FromBytes(digest.SHA256, "small", []byte("input")))
				ds.Set(blob.FromBytes(digest.SHA256, "large", make([]byte, 8<<20)))

				start := time.Now()
				n, err := client.UploadAll(t.Context(), ds)
				if _, ok := errors.AsType[reapi.LookupError](err); !ok || n != 0 {
					t.Errorf("UploadAll = %d, %v, want 0 and a LookupError", n, err)
				}
				if elapsed := time.Since(start); elapsed > 60*time.Second {
					t.Errorf("UploadAll took %s, want at most 60s", elapsed)
				}
				want := []string{rpb.ContentAddressableStorage_FindMissingBlobs_FullMethodName}
				if got := s.methods(); !slices.Equal(got, want) {
					t.Errorf("the server got requests for %v, want only %v", got, want)
				}
			})
		})
	}
}

// When an upload fails and the check after it gets no answer, UploadAll
// fails with the LookupError, so that its caller can tell a CAS without
// an answer from a failed upload.
func TestUploadAll_CheckAfterFailedUploadWithoutAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &lookupServer{
			missing: true,
			answer: func(ctx context.Context, n int) error {
				if n == 1 {
					return nil
				}
				return unavailable(ctx, n)
			},
		}
		client := newLookupClient(t, s)
		ds := blob.NewStore()
		ds.Set(blob.FromBytes(digest.SHA256, "large", make([]byte, 8<<20)))

		_, err := client.UploadAll(t.Context(), ds)
		if _, ok := errors.AsType[reapi.LookupError](err); !ok {
			t.Errorf("UploadAll error = %v, want a LookupError", err)
		} else if n := strings.Count(err.Error(), "did not answer"); n != 1 {
			t.Errorf("UploadAll error repeated LookupError %d times: %v", n, err)
		}
	})
}

// When a LookupError happens while streaming one of several large blobs,
// UploadAll stops immediately rather than running a full lookup cycle for each
// remaining blob serially.
func TestUploadAll_MultipleLargeBlobsFailsFastOnLookupError(t *testing.T) {
	const (
		findMissingMethod = rpb.ContentAddressableStorage_FindMissingBlobs_FullMethodName
		byteStreamWrite   = "/google.bytestream.ByteStream/Write"
	)
	synctest.Test(t, func(t *testing.T) {
		s := &lookupServer{
			missing: true,
			answer: func(ctx context.Context, n int) error {
				if n == 1 {
					return nil
				}
				return hang(ctx, n)
			},
		}
		client := newLookupClient(t, s)
		ds := blob.NewStore()
		for i := range byte(3) {
			buf := make([]byte, 5<<20)
			buf[0] = i + 1
			ds.Set(blob.FromBytes(digest.SHA256, "large", buf))
		}

		start := time.Now()
		_, err := client.UploadAll(t.Context(), ds)
		elapsed := time.Since(start)
		if _, ok := errors.AsType[reapi.LookupError](err); !ok {
			t.Fatalf("UploadAll error = %v, want a LookupError", err)
		}
		if elapsed > 60*time.Second {
			t.Errorf("UploadAll took %s, want at most 60s (one lookup cycle)", elapsed)
		}
		if got := s.count(byteStreamWrite); got != 1 {
			t.Errorf("ByteStream Write calls = %d, want 1", got)
		}
		// 1 initial FindMissingBlobs + 5..6 hanging retries for the first blob.
		if got := s.count(findMissingMethod); got < 6 || got > 7 {
			t.Errorf("FindMissingBlobs calls = %d, want 6 to 7", got)
		}
	})
}

// When a batch recheck hits a LookupError, UploadAll returns immediately
// without proceeding to stream large blobs.
func TestUploadAll_BatchRecheckLookupErrorStopsStreamUpload(t *testing.T) {
	const byteStreamWrite = "/google.bytestream.ByteStream/Write"
	synctest.Test(t, func(t *testing.T) {
		s := &lookupServer{
			missing: true,
			answer: func(ctx context.Context, n int) error {
				if n == 1 {
					return nil
				}
				return unavailable(ctx, n)
			},
		}
		client := newLookupClient(t, s)
		ds := blob.NewStore()
		ds.Set(blob.FromBytes(digest.SHA256, "small", []byte("small blob")))
		ds.Set(blob.FromBytes(digest.SHA256, "large", make([]byte, 5<<20)))

		_, err := client.UploadAll(t.Context(), ds)
		if _, ok := errors.AsType[reapi.LookupError](err); !ok {
			t.Fatalf("UploadAll error = %v, want a LookupError", err)
		}
		if got := s.count(byteStreamWrite); got != 0 {
			t.Errorf("ByteStream Write calls = %d, want 0 after batch LookupError", got)
		}
	})
}

// When chunkUpload fails with a LookupError, bytestreamioUpload returns it
// immediately without falling back to ByteStream.Write (on a drained reader)
// or triggering a second FindMissingBlobs cycle in streamOneBlob.
func TestUploadAll_ChunkUploadLookupErrorNoFallbackOrRecheck(t *testing.T) {
	const (
		findMissingMethod = rpb.ContentAddressableStorage_FindMissingBlobs_FullMethodName
		byteStreamWrite   = "/google.bytestream.ByteStream/Write"
	)
	localCache, err := reapi.NewLocalCache(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalCache: %v", err)
	}
	synctest.Test(t, func(t *testing.T) {
		s := &lookupServer{
			missing: true,
			capabilities: &rpb.ServerCapabilities{
				CacheCapabilities: &rpb.CacheCapabilities{
					DigestFunctions:        []rpb.DigestFunction_Value{rpb.DigestFunction_SHA256},
					MaxBatchTotalSizeBytes: 1024,
					SpliceBlobSupport:      true,
					FastCdc_2020Params:     &rpb.FastCdc2020Params{AvgChunkSizeBytes: 1024},
				},
			},
			answer: func(ctx context.Context, n int) error {
				if n == 1 {
					return nil
				}
				return unavailable(ctx, n)
			},
		}
		client := newLookupClientWith(t, s, reapi.Option{
			Address:               "bufnet",
			LocalCache:            localCache,
			ChunkedBlobsThreshold: 100,
		})
		if err := client.Init(t.Context()); err != nil {
			t.Fatalf("client.Init: %v", err)
		}

		buf := make([]byte, 16<<10)
		for i := range buf {
			buf[i] = byte(i*31 + 7)
		}
		ds := blob.NewStore()
		ds.Set(blob.FromBytes(digest.SHA256, "chunked", buf))

		start := time.Now()
		_, err := client.UploadAll(t.Context(), ds)
		elapsed := time.Since(start)
		if _, ok := errors.AsType[reapi.LookupError](err); !ok {
			t.Fatalf("UploadAll error = %v, want a LookupError", err)
		}
		if elapsed > 60*time.Second {
			t.Errorf("UploadAll took %s, want at most 60s (single lookup cycle)", elapsed)
		}
		if got := s.count(byteStreamWrite); got != 0 {
			t.Errorf("ByteStream Write calls = %d, want 0 after chunkUpload LookupError", got)
		}
		// 1 initial FindMissingBlobs for the full blob + 11 attempts for its chunks.
		if got := s.count(findMissingMethod); got != 12 {
			t.Errorf("FindMissingBlobs calls = %d, want 12 (no second recheck in streamOneBlob)", got)
		}
	})
}

func TestMissing_LookupErrorNamesCASAddress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &lookupServer{answer: unavailable}
		client := newLookupClientWith(t, s, reapi.Option{Address: "bufnet", CASAddress: "casnet"})
		data := blob.FromBytes(digest.SHA256, "input", []byte("input"))
		_, err := client.Missing(t.Context(), []digest.Digest{data.Digest()})
		if lerr, ok := errors.AsType[reapi.LookupError](err); !ok || lerr.Address != "casnet" {
			t.Errorf("Missing error = %v, want a LookupError of casnet", err)
		}
	})
}

// listActions returns the error of ActionCacheMap.List, or nil.
func listActions(ctx context.Context, client *reapi.Client) error {
	for _, err := range client.ActionCacheMap().List(ctx, "lookup-key", 10) {
		if err != nil {
			return err
		}
	}
	return nil
}

func TestListActions_Lookup(t *testing.T) {
	const method = rpb.ActionCache_ListActions_FullMethodName
	for _, tc := range []struct {
		name   string
		answer func(ctx context.Context, n int) error

		// wantErr is a substring of the LookupError, or "" when the
		// action cache answers.
		wantErr                  string
		minRequests, maxRequests int
		maxDuration              time.Duration
	}{
		{
			name:        "answers",
			answer:      func(context.Context, int) error { return nil },
			minRequests: 1,
			maxRequests: 1,
		},
		{
			name:        "hangs",
			answer:      hang,
			wantErr:     "the action cache at bufnet did not answer in 60s",
			minRequests: 5,
			maxRequests: 6,
			maxDuration: 60 * time.Second,
		},
		{
			name:        "unavailable",
			answer:      unavailable,
			wantErr:     "the action cache at bufnet did not answer in ",
			minRequests: 11,
			maxRequests: 11,
			maxDuration: 60 * time.Second,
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &lookupServer{answer: tc.answer}
				client := newLookupClient(t, s)

				start := time.Now()
				err := listActions(t.Context(), client)
				elapsed := time.Since(start)

				if tc.wantErr != "" {
					if _, ok := errors.AsType[reapi.LookupError](err); !ok || !strings.Contains(err.Error(), tc.wantErr) {
						t.Errorf("List error = %v, want a LookupError with %q", err, tc.wantErr)
					}
				} else if err != nil {
					t.Errorf("List: %v", err)
				}
				if got := s.count(method); got < tc.minRequests || got > tc.maxRequests {
					t.Errorf("the server got %d requests, want %d to %d", got, tc.minRequests, tc.maxRequests)
				}
				if elapsed > tc.maxDuration {
					t.Errorf("List took %s, want at most %s", elapsed, tc.maxDuration)
				}
			})
		})
	}
}

func TestListActions_LookupErrorNamesCASAddress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &lookupServer{answer: unavailable}
		client := newLookupClientWith(t, s, reapi.Option{Address: "bufnet", CASAddress: "casnet"})
		err := listActions(t.Context(), client)
		if lerr, ok := errors.AsType[reapi.LookupError](err); !ok || lerr.Address != "casnet" {
			t.Errorf("List error = %v, want a LookupError of casnet", err)
		}
	})
}

type noopClientConn struct {
	id int
}

func (*noopClientConn) Invoke(context.Context, string, any, any, ...grpc.CallOption) error {
	return nil
}

func (*noopClientConn) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, nil
}

func (*noopClientConn) Close() error { return nil }

func TestLookupSemaphoreCapacity(t *testing.T) {
	var nilClient *reapi.Client
	if got := nilClient.LookupSemaphore(); got != nil {
		t.Fatalf("(*Client)(nil).LookupSemaphore() = %v, want nil", got)
	}

	for _, tc := range []struct {
		name       string
		opt        reapi.Option
		sharedExec bool
		sharedData bool
		wantCap    int
	}{
		{
			name:       "default_shared_exec",
			opt:        reapi.Option{ConnPool: 25},
			sharedExec: true,
			sharedData: false,
			wantCap:    1600,
		},
		{
			name:       "dedicated_cas",
			opt:        reapi.Option{ConnPool: 25},
			sharedExec: false,
			sharedData: false,
			wantCap:    2000,
		},
		{
			name:       "shared_exec_and_data",
			opt:        reapi.Option{ConnPool: 25},
			sharedExec: true,
			sharedData: true,
			wantCap:    800,
		},
		{
			name:       "dedicated_cas_shared_data",
			opt:        reapi.Option{ConnPool: 25},
			sharedExec: false,
			sharedData: true,
			wantCap:    1200,
		},
		{
			name:       "custom_conn_pool",
			opt:        reapi.Option{ConnPool: 10},
			sharedExec: true,
			sharedData: false,
			wantCap:    640,
		},
		{
			name:       "zero_conn_pool_fallback",
			opt:        reapi.Option{},
			sharedExec: true,
			sharedData: true,
			wantCap:    32,
		},
		{
			name:       "explicit_lookup_limit",
			opt:        reapi.Option{ConnPool: 25, LookupLimit: 42},
			sharedExec: true,
			sharedData: false,
			wantCap:    42,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &noopClientConn{id: 1}
			casConn := conn
			if !tc.sharedExec {
				casConn = &noopClientConn{id: 2}
			}
			casDataConn := casConn
			if !tc.sharedData {
				casDataConn = &noopClientConn{id: 3}
			}
			client, err := reapi.NewFromConn(t.Context(), tc.opt, cred.Cred{}, conn, casConn, casDataConn)
			if err != nil {
				t.Fatalf("NewFromConn: %v", err)
			}
			t.Cleanup(func() { client.Close() })
			if got := client.LookupSemaphore().Capacity(); got != tc.wantCap {
				t.Errorf("LookupSemaphore().Capacity() = %d, want %d", got, tc.wantCap)
			}
		})
	}
}

func TestGetActionResult_LookupQueueDoesNotConsumeTimeout(t *testing.T) {
	const method = rpb.ActionCache_GetActionResult_FullMethodName
	synctest.Test(t, func(t *testing.T) {
		missingStarted := make(chan struct{})
		var holdMissing sync.Once
		s := &lookupServer{
			onRequest: func(m string, _ any) {
				if m == rpb.ContentAddressableStorage_FindMissingBlobs_FullMethodName {
					close(missingStarted)
				}
			},
			answer: func(ctx context.Context, _ int) error {
				delay := 100 * time.Millisecond
				holdMissing.Do(func() {
					delay = 5 * time.Second
				})
				select {
				case <-time.After(delay):
					return nil
				case <-ctx.Done():
					return status.FromContextError(ctx.Err()).Err()
				}
			},
		}
		client := newLookupClientWith(t, s, reapi.Option{Address: "bufnet", LookupLimit: 1})

		var wg sync.WaitGroup
		wg.Go(func() {
			data := blob.FromBytes(digest.SHA256, "in", []byte("in"))
			if _, err := client.Missing(t.Context(), []digest.Digest{data.Digest()}); err != nil {
				t.Errorf("Missing: %v", err)
			}
		})
		<-missingStarted
		synctest.Wait()

		start := time.Now()
		res, err := client.GetActionResult(t.Context(), digest.SHA256.Empty())
		elapsed := time.Since(start)
		wg.Wait()

		if err != nil {
			t.Fatalf("GetActionResult: %v", err)
		}
		if len(res.GetOutputFiles()) != 1 {
			t.Errorf("GetActionResult = %v, want server result", res)
		}
		if got := s.count(method); got != 1 {
			t.Errorf("GetActionResult requests = %d, want 1 (queueing must not trigger 2s timeout retry)", got)
		}
		if elapsed != 5100*time.Millisecond {
			t.Errorf("GetActionResult took %s, want 5.1s", elapsed)
		}
	})
}

func TestGetActionResult_LookupPriorityOrdering(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var gotHashes []string
		s := &lookupServer{
			onRequest: func(m string, req any) {
				if m != rpb.ActionCache_GetActionResult_FullMethodName {
					return
				}
				mu.Lock()
				gotHashes = append(gotHashes, req.(*rpb.GetActionResultRequest).GetActionDigest().GetHash())
				mu.Unlock()
			},
			answer: func(context.Context, int) error { return nil },
		}
		client := newLookupClientWith(t, s, reapi.Option{Address: "bufnet", LookupLimit: 1})

		_, release, err := client.LookupSemaphore().WaitAcquire(t.Context(), 0)
		if err != nil {
			t.Fatalf("WaitAcquire: %v", err)
		}

		dLow := blob.FromBytes(digest.SHA256, "low", []byte("low")).Digest()
		dHigh := blob.FromBytes(digest.SHA256, "high", []byte("high")).Digest()

		var wg sync.WaitGroup
		wg.Go(func() {
			if _, err := client.GetActionResult(reapi.WithLookupPriority(t.Context(), 1), dLow); err != nil {
				t.Errorf("low GetActionResult: %v", err)
			}
		})
		synctest.Wait()

		wg.Go(func() {
			if _, err := client.GetActionResult(reapi.WithLookupPriority(t.Context(), 100), dHigh); err != nil {
				t.Errorf("high GetActionResult: %v", err)
			}
		})
		synctest.Wait()

		release(nil)
		wg.Wait()

		want := []string{dHigh.Hash, dLow.Hash}
		if !slices.Equal(gotHashes, want) {
			t.Errorf("lookup arrival order = %v, want %v", gotHashes, want)
		}
	})
}

func TestLookup_BackoffReleasesSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempt1Done := make(chan struct{})
		var failOnce sync.Once
		s := &lookupServer{
			answer: func(ctx context.Context, n int) error {
				var err error
				failOnce.Do(func() {
					close(attempt1Done)
					err = unavailable(ctx, n)
				})
				return err
			},
		}
		client := newLookupClientWith(t, s, reapi.Option{Address: "bufnet", LookupLimit: 1})

		var wg sync.WaitGroup
		wg.Go(func() {
			if _, err := client.GetActionResult(t.Context(), digest.SHA256.Empty()); err != nil {
				t.Errorf("GetActionResult: %v", err)
			}
		})
		<-attempt1Done
		synctest.Wait()

		// Call 1 is sleeping in backoff (>= 200 ms); Call 2 must acquire the
		// released slot immediately rather than waiting for Call 1's retry.
		start := time.Now()
		data := blob.FromBytes(digest.SHA256, "in", []byte("in"))
		if _, err := client.Missing(t.Context(), []digest.Digest{data.Digest()}); err != nil {
			t.Fatalf("Missing during backoff: %v", err)
		}
		if elapsed := time.Since(start); elapsed != 0 {
			t.Errorf("Missing during backoff took %s, want 0s", elapsed)
		}
		wg.Wait()
	})
}

func TestLookup_RetryTimeoutWaitingForSlot(t *testing.T) {
	const method = rpb.ActionCache_GetActionResult_FullMethodName
	synctest.Test(t, func(t *testing.T) {
		attempt1Done := make(chan struct{})
		s := &lookupServer{
			answer: func(ctx context.Context, n int) error {
				if n == 1 {
					close(attempt1Done)
				}
				return unavailable(ctx, n)
			},
		}
		client := newLookupClientWith(t, s, reapi.Option{Address: "bufnet", LookupLimit: 1})

		errCh := make(chan error, 1)
		go func() {
			_, err := client.GetActionResult(t.Context(), digest.SHA256.Empty())
			errCh <- err
		}()
		<-attempt1Done
		synctest.Wait()

		// Occupy the single lookup slot while call 1 is in backoff so its
		// retry hits the 60 s lookupTimeout waiting for a slot.
		_, release, err := client.LookupSemaphore().WaitAcquire(t.Context(), 0)
		if err != nil {
			t.Fatalf("WaitAcquire: %v", err)
		}
		defer release(nil)

		err = <-errCh
		lerr, ok := errors.AsType[reapi.LookupError](err)
		if !ok {
			t.Fatalf("GetActionResult error = %v, want LookupError", err)
		}
		if lerr.Attempts != 1 || s.count(method) != 1 {
			t.Errorf("Attempts = %d, server requests = %d; want both 1", lerr.Attempts, s.count(method))
		}
	})
}
