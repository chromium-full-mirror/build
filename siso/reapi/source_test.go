// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package reapi

import (
	"bytes"
	"context"
	"io"
	"net"
	"slices"
	"sync"
	"testing"

	bpb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/auth/cred"
)

// methodLog records the methods called on one connection.
type methodLog struct {
	mu      sync.Mutex
	methods []string
}

func (l *methodLog) add(method string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.methods = append(l.methods, method)
}

func (l *methodLog) count(method string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, m := range l.methods {
		if m == method {
			n++
		}
	}
	return n
}

func (l *methodLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.methods)
}

func (l *methodLog) dialOptions() []grpc.DialOption {
	return []grpc.DialOption{
		grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			l.add(method)
			return invoker(ctx, method, req, reply, cc, opts...)
		}),
		grpc.WithStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
			l.add(method)
			return streamer(ctx, desc, cc, method, opts...)
		}),
	}
}

func TestCacheStoreSource_ByteStreamOnDataConn(t *testing.T) {
	ctx := t.Context()
	small := []byte("an output of a step that ran in this build")
	smallDigest := digest.SHA256.FromBytes(small)
	fakeCAS := &fakeChunkCAS{
		blobs: map[digest.Digest][]byte{smallDigest: small},
	}
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	rpb.RegisterContentAddressableStorageServer(srv, fakeCAS)
	bpb.RegisterByteStreamServer(srv, fakeCAS)
	rpb.RegisterCapabilitiesServer(srv, &fakeCapabilities{
		capabilities: &rpb.ServerCapabilities{
			CacheCapabilities: &rpb.CacheCapabilities{
				DigestFunctions: []rpb.DigestFunction_Value{
					rpb.DigestFunction_SHA256,
				},
			},
		},
	})
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)

	dial := func(l *methodLog) *grpc.ClientConn {
		t.Helper()
		conn, err := grpc.NewClient("passthrough:///bufnet", append([]grpc.DialOption{
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
				return lis.DialContext(ctx)
			}),
			grpc.WithTransportCredentials(insecure.NewCredentials()),
		}, l.dialOptions()...)...)
		if err != nil {
			t.Fatalf("grpc.NewClient: %v", err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	var control, data methodLog
	controlConn := dial(&control)
	client, err := NewFromConn(ctx, Option{
		Instance:                "projects/test/instances/default",
		ByteStreamReadThreshold: 1024 * 1024,
	}, cred.Cred{}, controlConn, controlConn, dial(&data))
	if err != nil {
		t.Fatalf("NewFromConn: %v", err)
	}
	t.Cleanup(func() { client.Close() })
	if err := client.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}

	const (
		byteStreamRead = "/google.bytestream.ByteStream/Read"
		batchReadBlobs = "/build.bazel.remote.execution.v2.ContentAddressableStorage/BatchReadBlobs"
	)

	t.Run("Source", func(t *testing.T) {
		r, err := client.CacheStore().Source(ctx, smallDigest, "out/small").Open(ctx)
		if err != nil {
			t.Fatalf("Source.Open: %v", err)
		}
		got, err := io.ReadAll(r)
		if cerr := r.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if !bytes.Equal(got, small) {
			t.Errorf("Source content = %q, want %q", got, small)
		}
		if n := data.count(byteStreamRead); n != 1 {
			t.Errorf("ByteStream.Read calls on the data connection = %d, want 1", n)
		}
		if n := control.count(byteStreamRead) + control.count(batchReadBlobs); n != 0 {
			t.Errorf("reads on the control connection = %d, want 0: %q", n, control.snapshot())
		}
	})

	t.Run("SourceEmpty", func(t *testing.T) {
		before := data.count(byteStreamRead)
		readsBefore := client.IOMetrics().Stats().ROps
		r, err := client.CacheStore().Source(ctx, digest.SHA256.FromBytes(nil), "out/empty").Open(ctx)
		if err != nil {
			t.Fatalf("Source.Open: %v", err)
		}
		got, err := io.ReadAll(r)
		if cerr := r.Close(); err == nil {
			err = cerr
		}
		if err != nil || len(got) != 0 {
			t.Errorf("read = %q, %v; want empty, nil", got, err)
		}
		if n := data.count(byteStreamRead) - before; n != 0 {
			t.Errorf("ByteStream.Read calls for the empty blob = %d, want 0", n)
		}
		if n := client.IOMetrics().Stats().ROps - readsBefore; n != 0 {
			t.Errorf("reads recorded for the empty blob = %d, want 0", n)
		}
	})

	t.Run("Get", func(t *testing.T) {
		before := data.count(byteStreamRead)
		got, err := client.Get(ctx, smallDigest, "out/small")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if !bytes.Equal(got, small) {
			t.Errorf("Get content = %q, want %q", got, small)
		}
		if n := control.count(batchReadBlobs); n != 1 {
			t.Errorf("BatchReadBlobs calls on the control connection = %d, want 1", n)
		}
		if n := data.count(byteStreamRead) - before; n != 0 {
			t.Errorf("ByteStream.Read calls on the data connection = %d, want 0", n)
		}
	})
}
