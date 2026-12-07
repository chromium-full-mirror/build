// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"context"
	"errors"
	"flag"
	"net"
	"os"
	"runtime"
	"slices"
	"strconv"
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

	"go.chromium.org/build/kajiya/execution/routingexec"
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

// TestSplitList checks that splitList trims the items of a comma-separated
// list and drops empty ones.
func TestSplitList(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want []string
	}{
		{name: "empty", in: "", want: nil},
		{name: "single", in: "CppLink", want: []string{"CppLink"}},
		{name: "several", in: "CppLink,SolibSymlink", want: []string{"CppLink", "SolibSymlink"}},
		{name: "spaces_trimmed", in: " CppLink , SolibSymlink ", want: []string{"CppLink", "SolibSymlink"}},
		{name: "empty_items_dropped", in: ",CppLink,, ,", want: []string{"CppLink"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, want := splitList(tc.in), tc.want; !slices.Equal(got, want) {
				t.Errorf("splitList(%q) = %q, want %q", tc.in, got, want)
			}
		})
	}
}

// TestParsePlatformProperties checks that parsePlatformProperties splits each
// item at its first "=" and rejects items without a name.
func TestParsePlatformProperties(t *testing.T) {
	for _, tc := range []struct {
		name    string
		in      string
		want    []routingexec.PlatformProperty
		wantErr bool
	}{
		{name: "empty", in: "", want: nil},
		{
			name: "several",
			in:   "pool=large, OSFamily=Linux",
			want: []routingexec.PlatformProperty{{Name: "pool", Value: "large"}, {Name: "OSFamily", Value: "Linux"}},
		},
		{name: "empty_value", in: "pool=", want: []routingexec.PlatformProperty{{Name: "pool", Value: ""}}},
		{name: "value_with_equals", in: "label=a=b", want: []routingexec.PlatformProperty{{Name: "label", Value: "a=b"}}},
		{name: "missing_equals", in: "pool=large,dockerNetwork", wantErr: true},
		{name: "missing_name", in: "=large", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parsePlatformProperties(tc.in)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Fatalf("parsePlatformProperties(%q) error = %v, want error %t", tc.in, err, tc.wantErr)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("parsePlatformProperties(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// TestCheckLocalJobsFlag checks that checkLocalJobsFlag accepts 0 (default)
// and positive values, and rejects negative ones.
func TestCheckLocalJobsFlag(t *testing.T) {
	for _, tc := range []struct {
		name    string
		n       int
		wantErr bool
	}{
		{name: "negative", n: -1, wantErr: true},
		{name: "zero", n: 0, wantErr: false},
		{name: "positive", n: 8, wantErr: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkLocalJobsFlag(tc.n)
			if got, want := err != nil, tc.wantErr; got != want {
				t.Errorf("checkLocalJobsFlag(%d) = %v, want error %t", tc.n, err, want)
			}
		})
	}
}

// TestActionNUMASchedulingFlag checks that NUMA scheduling of local actions
// is on by default exactly on Linux, the only platform that supports it.
func TestActionNUMASchedulingFlag(t *testing.T) {
	f := flag.Lookup("action_numa_scheduling")
	if f == nil {
		t.Fatal("-action_numa_scheduling is not registered")
	}
	if got, want := f.DefValue, strconv.FormatBool(runtime.GOOS == "linux"); got != want {
		t.Errorf("-action_numa_scheduling default = %q, want %q", got, want)
	}
}

// fakeNUMAScheduler records the NUMA scheduling setting that it was given,
// simulates single-node skip when singleNode is set, and fails if failEnable
// is set.
type fakeNUMAScheduler struct {
	failEnable bool
	singleNode bool
	enabled    bool
}

// SetActionNUMAScheduling records enabled, skips pinning on a single node, or
// fails for true if failEnable is set.
func (f *fakeNUMAScheduler) SetActionNUMAScheduling(enabled bool) (bool, error) {
	if enabled && f.failEnable {
		return false, errors.New("no NUMA topology")
	}
	if enabled && f.singleNode {
		f.enabled = false
		return false, nil
	}
	f.enabled = enabled
	return enabled, nil
}

// TestSetActionNUMAScheduling checks that a failure to enable NUMA
// scheduling fails only for an explicit -action_numa_scheduling, and
// otherwise leaves the scheduling off.
func TestSetActionNUMAScheduling(t *testing.T) {
	for _, tc := range []struct {
		name        string
		failEnable  bool
		singleNode  bool
		enabled     bool
		explicit    bool
		wantErr     bool
		wantEnabled bool
	}{
		{name: "default_on", enabled: true, wantEnabled: true},
		{name: "default_on_single_node", singleNode: true, enabled: true, wantEnabled: false},
		{name: "default_on_failing", failEnable: true, enabled: true},
		{name: "explicit_on", enabled: true, explicit: true, wantEnabled: true},
		{name: "explicit_on_single_node", singleNode: true, enabled: true, explicit: true, wantEnabled: false},
		{name: "explicit_on_failing", failEnable: true, enabled: true, explicit: true, wantErr: true},
		{name: "explicit_off", failEnable: true, explicit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			le := &fakeNUMAScheduler{failEnable: tc.failEnable, singleNode: tc.singleNode}
			gotEnabled, err := setActionNUMAScheduling(le, tc.enabled, tc.explicit)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Fatalf("setActionNUMAScheduling(%t, explicit %t) error = %v, want error: %t", tc.enabled, tc.explicit, err, tc.wantErr)
			}
			if err == nil && (le.enabled != tc.wantEnabled || gotEnabled != tc.wantEnabled) {
				t.Errorf("NUMA scheduling enabled = (%t, returned %t), want %t", le.enabled, gotEnabled, tc.wantEnabled)
			}
		})
	}
}
