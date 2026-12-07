// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"context"
	"net"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/test/bufconn"
)

// TestKeepPprofAfterShutdownWithoutTerminal checks that
// keepPprofAfterShutdown doesn't keep pprof alive after shutdown when stdin
// is not a terminal, as under a service manager, which connects stdin to
// /dev/null or a pipe.
func TestKeepPprofAfterShutdownWithoutTerminal(t *testing.T) {
	for _, tc := range []struct {
		name string
		open func(t *testing.T) *os.File
	}{
		{
			name: "dev_null",
			open: func(t *testing.T) *os.File {
				f, err := os.Open(os.DevNull)
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				t.Cleanup(func() { _ = f.Close() })
				return f
			},
		},
		{
			name: "pipe",
			open: func(t *testing.T) *os.File {
				r, w, err := os.Pipe()
				if err != nil {
					t.Fatalf("Pipe: %v", err)
				}
				t.Cleanup(func() {
					_ = r.Close()
					_ = w.Close()
				})
				return r
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, want := keepPprofAfterShutdown(tc.open(t)), false; got != want {
				t.Errorf("keepPprofAfterShutdown = %t, want %t", got, want)
			}
		})
	}
}

// TestKeepaliveEnforcementPolicy checks that a server with
// keepaliveEnforcementPolicy keeps the connection of a client that sends
// keepalive pings as often as grpc-go allows, with an idle stream or none, for
// longer than the default policy tolerates such pings.
func TestKeepaliveEnforcementPolicy(t *testing.T) {
	for _, tc := range []struct {
		name       string
		withStream bool
	}{
		{name: "idle_stream", withStream: true},
		{name: "no_stream", withStream: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Run in a bubble, where time passes as soon as the client and
			// the server wait for it.
			synctest.Test(t, func(t *testing.T) {
				// Start a server with a health service, whose Watch RPC
				// streams a first message and then stays idle.
				lis := bufconn.Listen(1 << 20)
				s := grpc.NewServer(grpc.KeepaliveEnforcementPolicy(keepaliveEnforcementPolicy))
				healthpb.RegisterHealthServer(s, health.NewServer())
				go func() { _ = s.Serve(lis) }()
				defer s.Stop()

				// Connect a client that pings every 10 seconds, the
				// shortest interval grpc-go allows, also without a stream.
				conn, err := grpc.NewClient("passthrough:///bufnet",
					grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
					grpc.WithTransportCredentials(insecure.NewCredentials()),
					grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 10 * time.Second, Timeout: 10 * time.Second, PermitWithoutStream: true}),
				)
				if err != nil {
					t.Fatalf("NewClient: %v", err)
				}
				defer func() { _ = conn.Close() }()

				// Open a stream and receive its first message, or make a
				// unary call to establish the connection.
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				client := healthpb.NewHealthClient(conn)
				done := make(chan error, 1)
				if tc.withStream {
					stream, err := client.Watch(ctx, &healthpb.HealthCheckRequest{})
					if err != nil {
						t.Fatalf("Watch: %v", err)
					}
					if _, err := stream.Recv(); err != nil {
						t.Fatalf("Recv: %v", err)
					}
					go func() {
						_, err := stream.Recv()
						done <- err
					}()
				} else if _, err := client.Check(ctx, &healthpb.HealthCheckRequest{}); err != nil {
					t.Fatalf("Check: %v", err)
				}

				// Let the client ping for a minute, and check that the
				// connection and the stream are still open.
				time.Sleep(time.Minute)
				synctest.Wait()
				if got, want := conn.GetState(), connectivity.Ready; got != want {
					t.Errorf("connection state = %v, want %v", got, want)
				}
				select {
				case err := <-done:
					t.Errorf("stream ended: %v", err)
				default:
				}
			})
		})
	}
}
