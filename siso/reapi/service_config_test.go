// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package reapi

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"
)

func TestDialOptionsOmitZeroKeepalive(t *testing.T) {
	if got, want := len(keepaliveDialOptions(keepalive.ClientParameters{})), 0; got != want {
		t.Errorf("len(keepaliveDialOptions(zero keepalive)) = %d; want %d", got, want)
	}
	params := keepalive.ClientParameters{Time: 30 * time.Second, Timeout: 20 * time.Second}
	if got, want := len(keepaliveDialOptions(params)), 1; got != want {
		t.Errorf("len(keepaliveDialOptions(configured keepalive)) = %d; want %d", got, want)
	}
}

// flakyServer answers every unary RPC itself and counts the attempts.
// Retries are transparent to the client, so the attempt count is only
// observable here on the server.
type flakyServer struct {
	// reply returns the error for attempt n (1-based); nil means success.
	reply func(n int) error

	mu       sync.Mutex
	attempts int
}

func (f *flakyServer) intercept(_ context.Context, _ any, info *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
	f.mu.Lock()
	f.attempts++
	n := f.attempts
	f.mu.Unlock()
	if err := f.reply(n); err != nil {
		return nil, err
	}
	switch info.FullMethod {
	case rpb.ContentAddressableStorage_FindMissingBlobs_FullMethodName:
		return &rpb.FindMissingBlobsResponse{}, nil
	case rpb.ActionCache_ListActions_FullMethodName:
		return &rpb.ListActionsResponse{}, nil
	}
	return &rpb.ActionResult{}, nil
}

func (f *flakyServer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.attempts
}

// dialWithServiceConfig serves f over bufconn and dials it with the real
// RE API dial options, so the connection carries the production
// service_config.json and nothing else retries on top of it. It pre-warms
// the connection to Ready so short client timeouts do not expire during dial.
func dialWithServiceConfig(t *testing.T, f *flakyServer) *grpc.ClientConn {
	t.Helper()

	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(grpc.UnaryInterceptor(f.intercept))
	rpb.RegisterActionCacheServer(srv, rpb.UnimplementedActionCacheServer{})
	rpb.RegisterContentAddressableStorageServer(srv, rpb.UnimplementedContentAddressableStorageServer{})
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)

	dopts := append(DialOptions(keepalive.ClientParameters{}),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	conn, err := grpc.NewClient("passthrough:///bufnet", dopts...)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.Connect()
	for s := conn.GetState(); s != connectivity.Ready; s = conn.GetState() {
		if !conn.WaitForStateChange(t.Context(), s) {
			t.Fatalf("grpc conn did not reach Ready (state=%v): %v", s, t.Context().Err())
		}
	}
	return conn
}

func updateActionResult(ctx context.Context, conn *grpc.ClientConn) error {
	_, err := rpb.NewActionCacheClient(conn).UpdateActionResult(ctx, &rpb.UpdateActionResultRequest{})
	return err
}

func getActionResult(ctx context.Context, conn *grpc.ClientConn) error {
	_, err := rpb.NewActionCacheClient(conn).GetActionResult(ctx, &rpb.GetActionResultRequest{})
	return err
}

func listActions(ctx context.Context, conn *grpc.ClientConn) error {
	_, err := rpb.NewActionCacheClient(conn).ListActions(ctx, &rpb.ListActionsRequest{})
	return err
}

func findMissingBlobs(ctx context.Context, conn *grpc.ClientConn) error {
	_, err := rpb.NewContentAddressableStorageClient(conn).FindMissingBlobs(ctx, &rpb.FindMissingBlobsRequest{})
	return err
}

// TestServiceConfigRetries documents what the gRPC method config in
// service_config.json actually does, measured against a real gRPC server.
// The client makes ONE call in each case; every additional attempt the
// server sees came from gRPC itself.
func TestServiceConfigRetries(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(context.Context, *grpc.ClientConn) error
		// reply drives the fake server.
		reply func(n int) error
		// wantAttempts is how many times the server should be hit for a
		// single client call.
		wantAttempts int
		wantCode     codes.Code
	}{
		{
			// The retriable codes are retried transparently: the caller
			// never sees the failures.
			name: "UnavailableThenOK",
			call: updateActionResult,
			reply: func(n int) error {
				if n <= 2 {
					return status.Error(codes.Unavailable, "backend unavailable")
				}
				return nil
			},
			wantAttempts: 3,
			wantCode:     codes.OK,
		},
		{
			// maxAttempts includes the original call, so a permanently
			// failing backend is tried 5 times, not 5 times per retry.
			name:         "UnavailableForever",
			call:         updateActionResult,
			reply:        func(int) error { return status.Error(codes.Unavailable, "backend unavailable") },
			wantAttempts: 5,
			wantCode:     codes.Unavailable,
		},
		{
			name:         "Internal",
			call:         updateActionResult,
			reply:        func(int) error { return status.Error(codes.Internal, "internal") },
			wantAttempts: 5,
			wantCode:     codes.Internal,
		},
		{
			// DeadlineExceeded is NOT in retryableStatusCodes, so gRPC gives
			// up after one attempt.
			name:         "DeadlineExceeded",
			call:         updateActionResult,
			reply:        func(int) error { return status.Error(codes.DeadlineExceeded, "deadline exceeded") },
			wantAttempts: 1,
			wantCode:     codes.DeadlineExceeded,
		},
		{
			// A non-retriable code fails fast.
			name:         "NotFound",
			call:         updateActionResult,
			reply:        func(int) error { return status.Error(codes.NotFound, "not found") },
			wantAttempts: 1,
			wantCode:     codes.NotFound,
		},
		{
			// Client.lookup retries GetActionResult, ListActions and
			// FindMissingBlobs itself. gRPC must not multiply those
			// attempts.
			name:         "GetActionResultUnavailable",
			call:         getActionResult,
			reply:        func(int) error { return status.Error(codes.Unavailable, "backend unavailable") },
			wantAttempts: 1,
			wantCode:     codes.Unavailable,
		},
		{
			name:         "ListActionsUnavailable",
			call:         listActions,
			reply:        func(int) error { return status.Error(codes.Unavailable, "backend unavailable") },
			wantAttempts: 1,
			wantCode:     codes.Unavailable,
		},
		{
			name:         "FindMissingBlobsUnavailable",
			call:         findMissingBlobs,
			reply:        func(int) error { return status.Error(codes.Unavailable, "backend unavailable") },
			wantAttempts: 1,
			wantCode:     codes.Unavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &flakyServer{reply: tc.reply}
			conn := dialWithServiceConfig(t, f)

			err := tc.call(t.Context(), conn)
			if got, want := status.Code(err), tc.wantCode; got != want {
				t.Errorf("code = %v, want %v (err: %v)", got, want, err)
			}
			if got, want := f.count(), tc.wantAttempts; got != want {
				t.Errorf("server attempts = %d, want %d", got, want)
			}
		})
	}
}

// TestServiceConfigRetryThrottling checks that gRPC stops retrying on a
// connection whose calls keep failing, and retries again once enough calls
// have succeeded. retryThrottling in service_config.json gives each
// connection maxTokens tokens: a failed attempt takes one, a successful call
// returns tokenRatio, and gRPC retries only while more than half are left.
func TestServiceConfigRetryThrottling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var down atomic.Bool
		cache := &flakyServer{reply: func(int) error {
			if down.Load() {
				return status.Error(codes.Unavailable, "backend unavailable")
			}
			return nil
		}}
		conn := dialWithServiceConfig(t, cache)
		attempts := func() int {
			t.Helper()
			wantCode := codes.OK
			if down.Load() {
				wantCode = codes.Unavailable
			}
			before := cache.count()
			// UpdateActionResult keeps its gRPC retry policy;
			// Client.lookup retries GetActionResult itself.
			err := updateActionResult(t.Context(), conn)
			if got := status.Code(err); got != wantCode {
				t.Fatalf("UpdateActionResult code = %v, want %v (err: %v)", got, wantCode, err)
			}
			return cache.count() - before
		}

		down.Store(true)
		// 10 failing 5-attempt calls take the 100 tokens down to 50.
		for i := range 10 {
			if got, want := attempts(), 5; got != want {
				t.Errorf("attempts of failing call %d = %d, want %d", i, got, want)
			}
		}
		for i := range 3 {
			if got, want := attempts(), 1; got != want {
				t.Errorf("attempts of failing call %d after the tokens ran out = %d, want %d", i, got, want)
			}
		}

		down.Store(false)
		// 1000 successes fill even an empty bucket: 1000 * 0.1 = 100.
		for i := range 1000 {
			if got, want := attempts(), 1; got != want {
				t.Fatalf("attempts of successful call %d = %d, want %d", i, got, want)
			}
		}

		down.Store(true)
		if got, want := attempts(), 5; got != want {
			t.Errorf("attempts of a failing call after the refill = %d, want %d", got, want)
		}
	})
}
