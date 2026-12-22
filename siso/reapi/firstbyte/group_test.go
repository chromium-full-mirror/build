// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package firstbyte

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	bpb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func tagRPC(ctx context.Context) context.Context {
	return Handler.TagRPC(ctx, &stats.RPCTagInfo{FullMethodName: "/google.bytestream.ByteStream/Read"})
}

func TestGroup_ShareIsBytesPerRPCInFlight(t *testing.T) {
	var g Group
	ctxA, a := g.WithSignal(t.Context())
	ctxB, b := g.WithSignal(t.Context())
	if _, _, ok := a.Share(); ok {
		t.Error("Share is ok before the Signal's RPC began")
	}
	rpcA := tagRPC(ctxA)
	if share, alone, ok := a.Share(); share != 0 || !alone || !ok {
		t.Errorf("only RPC: Share() = %d, %t, %t; want 0, true, true", share, alone, ok)
	}
	rpcB := tagRPC(ctxB)
	Handler.HandleRPC(rpcA, &stats.InPayload{Length: 1000, WireLength: 1000})
	if share, alone, ok := b.Share(); share != 500 || alone || !ok {
		t.Errorf("after the other RPC's message: Share() = %d, %t, %t; want 500, false, true", share, alone, ok)
	}
	if share, _, _ := a.Share(); share != 0 {
		t.Errorf("after its own message: Share() = %d, want 0", share)
	}
	Handler.HandleRPC(rpcB, &stats.InPayload{Length: 1, WireLength: 1})
	Handler.HandleRPC(rpcB, &stats.InPayload{Length: 1, WireLength: 1})
	if share, _, _ := a.Share(); share != 1 {
		t.Errorf("after two messages of one byte: Share() = %d, want 1", share)
	}
	Handler.HandleRPC(rpcA, &stats.End{})
	if share, alone, ok := a.Share(); share != 1 || alone || !ok {
		t.Errorf("between two RPCs of the Signal: Share() = %d, %t, %t; want 1, false, true", share, alone, ok)
	}
	if _, alone, ok := b.Share(); !alone || !ok {
		t.Errorf("after the other RPC ended: alone = %t, ok = %t; want true, true", alone, ok)
	}
	Handler.HandleRPC(rpcB, &stats.End{})
	if n := g.open.Load(); n != 0 {
		t.Errorf("%d RPCs in flight after all ended", n)
	}
}

func TestGroup_ShareWhileReceiving(t *testing.T) {
	const messages, wire = 200_000, 1000
	var g Group
	ctx, sig := g.WithSignal(t.Context())
	rpc := tagRPC(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		in := &stats.InPayload{Length: wire, WireLength: wire}
		for range messages {
			Handler.HandleRPC(rpc, in)
		}
	}()
	for {
		select {
		case <-done:
			return
		default:
		}
		if share, _, _ := sig.Share(); share > messages*wire {
			t.Fatalf("Share() = %d, but the RPC receives only %d bytes", share, messages*wire)
		}
	}
}

func TestGroup_ShareAloneConcurrentEnd(t *testing.T) {
	var g Group
	peerCtx, _ := g.WithSignal(t.Context())
	peerRPC := tagRPC(peerCtx)
	defer Handler.HandleRPC(peerRPC, &stats.End{})

	ctx, sig := g.WithSignal(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 50_000 {
			rpc := tagRPC(ctx)
			Handler.HandleRPC(rpc, &stats.End{})
		}
	}()
	for {
		select {
		case <-done:
			return
		default:
		}
		if _, alone, ok := sig.Share(); ok && alone {
			t.Fatal("Share() reported alone = true while peer RPC remained in flight")
		}
	}
}

// Empty keepalive messages fire the Signal, but don't count as progress.
func TestGroup_MessageWithoutDataIsNoProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const d = 30 * time.Second
		var g Group
		ctxA, a := g.WithSignal(t.Context())
		ctxB, _ := g.WithSignal(t.Context())
		rpcA := tagRPC(ctxA)
		rpcB := tagRPC(ctxB)
		Handler.HandleRPC(rpcB, &stats.InPayload{Length: 1000, WireLength: 1000})
		time.Sleep(d)
		Handler.HandleRPC(rpcA, &stats.InPayload{WireLength: 5})
		select {
		case <-a.Fired():
		default:
			t.Error("the Signal did not fire")
		}
		if share, _, _ := a.Share(); share != 500 {
			t.Errorf("Share() = %d, want 500 as before the message", share)
		}
		if got := a.LargestMessage(); got != 1000 {
			t.Errorf("LargestMessage() = %d, want 1000", got)
		}
		if ok, _ := a.GiveUpSilent(d); !ok {
			t.Errorf("GiveUpSilent(%s) = false %s after the last data", d, d)
		}
	})
}

func TestGroup_SignalWithSeveralRPCsIsAlone(t *testing.T) {
	var g Group
	ctx, sig := g.WithSignal(t.Context())
	tagRPC(ctx)
	tagRPC(ctx)
	if _, alone, ok := sig.Share(); !alone || !ok {
		t.Errorf("alone = %t, ok = %t; want true, true", alone, ok)
	}
}

func TestSignalWithoutGroupHasNoShare(t *testing.T) {
	ctx, sig := WithSignal(t.Context())
	rpc := tagRPC(ctx)
	Handler.HandleRPC(rpc, &stats.InPayload{Length: 1000, WireLength: 1000})
	if _, _, ok := sig.Share(); ok {
		t.Error("Share is ok without a Group")
	}
	Handler.HandleRPC(rpc, &stats.End{})
}

func TestGroup_LargestMessage(t *testing.T) {
	var g Group
	ctxA, a := g.WithSignal(t.Context())
	_, b := g.WithSignal(t.Context())
	if got := a.LargestMessage(); got != 0 {
		t.Errorf("before any message: LargestMessage() = %d, want 0", got)
	}
	rpc := tagRPC(ctxA)
	for _, n := range []int{100, 3000, 200} {
		Handler.HandleRPC(rpc, &stats.InPayload{Length: n, WireLength: n})
	}
	Handler.HandleRPC(rpc, &stats.End{})
	if got := b.LargestMessage(); got != 3000 {
		t.Errorf("another Signal of the Group: LargestMessage() = %d, want 3000", got)
	}
	if _, sig := WithSignal(t.Context()); sig.LargestMessage() != 0 {
		t.Error("LargestMessage is not 0 without a Group")
	}
}

func TestGroup_GiveUpSilentCountsFromFirstRPC(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const d = 30 * time.Second
		var g Group
		ctx, sig := g.WithSignal(t.Context())
		tagRPC(ctx)
		if ok, retryIn := sig.GiveUpSilent(d); ok || retryIn != d {
			t.Errorf("right after the first RPC began: %t, %s; want false, %s", ok, retryIn, d)
		}
		time.Sleep(d)
		if ok, _ := sig.GiveUpSilent(d); !ok {
			t.Errorf("no %s after the first RPC began", d)
		}
	})
}

func TestGroup_SecondEndIsIgnored(t *testing.T) {
	var g Group
	ctx, sig := g.WithSignal(t.Context())
	rpc := tagRPC(ctx)
	Handler.HandleRPC(rpc, &stats.End{})
	Handler.HandleRPC(rpc, &stats.End{})
	if n, m := g.open.Load(), sig.open.Load(); n != 0 || m != 0 {
		t.Errorf("RPCs in flight after two Ends of one: Group %d, Signal %d; want 0, 0", n, m)
	}
}

func TestGroup_GiveUpSilentSaysYesOncePerInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const d = 30 * time.Second
		var g Group
		ctxA, a := g.WithSignal(t.Context())
		ctxB, b := g.WithSignal(t.Context())
		if ok, _ := a.GiveUpSilent(d); ok {
			t.Error("yes before the Signal's RPC began")
		}
		rpcA, rpcB := tagRPC(ctxA), tagRPC(ctxB)
		Handler.HandleRPC(rpcA, &stats.InPayload{Length: 1, WireLength: 1})
		time.Sleep(d - time.Second)
		if ok, retryIn := b.GiveUpSilent(d); ok || retryIn != time.Second {
			t.Errorf("29 s after a message: %t, %s; want false, 1s", ok, retryIn)
		}
		time.Sleep(time.Second)
		if ok, _ := b.GiveUpSilent(d); !ok {
			t.Error("no 30 s after the last message")
		}
		if ok, retryIn := a.GiveUpSilent(d); ok || retryIn != d {
			t.Errorf("right after the Group gave up an RPC: %t, %s; want false, %s", ok, retryIn, d)
		}
		time.Sleep(d)
		if ok, _ := a.GiveUpSilent(d); !ok {
			t.Error("no 30 s after the Group last gave up an RPC")
		}
		time.Sleep(d)
		Handler.HandleRPC(rpcB, &stats.InPayload{Length: 1, WireLength: 1})
		if ok, retryIn := a.GiveUpSilent(d); ok || retryIn != d {
			t.Errorf("right after a message: %t, %s; want false, %s", ok, retryIn, d)
		}
		Handler.HandleRPC(rpcA, &stats.End{})
		Handler.HandleRPC(rpcB, &stats.End{})
		time.Sleep(d)
		if ok, _ := a.GiveUpSilent(d); ok {
			t.Error("yes after the Signal's RPC ended")
		}
		_, lone := WithSignal(t.Context())
		if ok, _ := lone.GiveUpSilent(d); ok {
			t.Error("yes without a Group")
		}
	})
}

func TestGroup_GiveUpSilentHasOneWinner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g Group
		var sigs []*Signal
		for range 100 {
			ctx, sig := g.WithSignal(t.Context())
			tagRPC(ctx)
			sigs = append(sigs, sig)
		}
		time.Sleep(time.Hour)
		var yes atomic.Int64
		var wg sync.WaitGroup
		for _, sig := range sigs {
			wg.Go(func() {
				if ok, _ := sig.GiveUpSilent(time.Hour); ok {
					yes.Add(1)
				}
			})
		}
		wg.Wait()
		if got := yes.Load(); got != 1 {
			t.Errorf("%d callers got a yes, want 1", got)
		}
	})
}

// readServer sends chunks, then waits for release (if set) and ends
// with err. With failFirst, its first call fails with Unavailable.
type readServer struct {
	bpb.UnimplementedByteStreamServer
	chunks    int
	release   chan struct{}
	err       error
	failFirst bool
	calls     atomic.Int32
}

func (s *readServer) Read(_ *bpb.ReadRequest, stream bpb.ByteStream_ReadServer) error {
	if s.calls.Add(1) == 1 && s.failFirst {
		return status.Error(codes.Unavailable, "try again")
	}
	for range s.chunks {
		if err := stream.Send(&bpb.ReadResponse{Data: make([]byte, 1000)}); err != nil {
			return err
		}
	}
	if s.release != nil {
		select {
		case <-s.release:
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}
	return s.err
}

func dial(t *testing.T, srv *readServer, opts ...grpc.DialOption) bpb.ByteStreamClient {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	bpb.RegisterByteStreamServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet", append([]grpc.DialOption{
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithStatsHandler(Handler)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return bpb.NewByteStreamClient(conn)
}

func TestGroup_RealRPCsLeaveTheCount(t *testing.T) {
	for _, tc := range []struct {
		name   string
		srv    func() *readServer
		cancel bool
		want   codes.Code
	}{
		{"success", func() *readServer { return &readServer{chunks: 3} }, false, codes.OK},
		{"server error", func() *readServer { return &readServer{chunks: 1, err: status.Error(codes.Unavailable, "gone")} }, false, codes.Unavailable},
		{"cancel before the first message", func() *readServer { return &readServer{release: make(chan struct{})} }, true, codes.Canceled},
		{"cancel after a message", func() *readServer { return &readServer{chunks: 2, release: make(chan struct{})} }, true, codes.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := tc.srv()
				client := dial(t, srv)
				var g Group
				ctx, sig := g.WithSignal(t.Context())
				ctx, cancel := context.WithCancel(ctx)
				defer cancel()
				// A second RPC in flight, so that shares are halved.
				otherCtx, other := g.WithSignal(t.Context())
				otherRPC := tagRPC(otherCtx)

				stream, err := client.Read(ctx, &bpb.ReadRequest{ResourceName: "blob"})
				if err != nil {
					t.Fatal(err)
				}
				for range srv.chunks {
					if _, err := stream.Recv(); err != nil {
						t.Fatalf("Recv: %v", err)
					}
				}
				if srv.chunks > 0 {
					if share, _, _ := other.Share(); share < int64(srv.chunks)*500 || share > int64(srv.chunks)*520 {
						t.Errorf("the other RPC's share is %d after %d messages of 1000 bytes for two RPCs", share, srv.chunks)
					}
				}
				if _, alone, ok := sig.Share(); alone || !ok {
					t.Errorf("in flight: alone = %t, ok = %t; want false, true", alone, ok)
				}
				if tc.cancel {
					cancel()
				}
				_, err = stream.Recv()
				if tc.want == codes.OK {
					if !errors.Is(err, io.EOF) {
						t.Errorf("Recv: %v, want EOF", err)
					}
				} else if status.Code(err) != tc.want {
					t.Errorf("Recv: %v, want %s", err, tc.want)
				}
				synctest.Wait()
				if n := sig.open.Load(); n != 0 {
					t.Errorf("the Signal still has %d RPCs in flight", n)
				}
				Handler.HandleRPC(otherRPC, &stats.End{})
				if n := g.open.Load(); n != 0 {
					t.Errorf("%d RPCs in flight after all ended", n)
				}
			})
		})
	}
}

// grpc-go tags every retry attempt as an RPC of its own, so between two
// attempts the Signal has no RPC in flight. Its share must still count.
func TestGroup_ShareCountsBetweenRetryAttempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := &readServer{chunks: 1, failFirst: true}
		client := dial(t, srv, grpc.WithDefaultServiceConfig(`{"methodConfig": [{
			"name": [{"service": "google.bytestream.ByteStream"}],
			"retryPolicy": {"maxAttempts": 2, "initialBackoff": "10s", "maxBackoff": "10s",
				"backoffMultiplier": 1, "retryableStatusCodes": ["UNAVAILABLE"]}}]}`))
		var g Group
		ctx, sig := g.WithSignal(t.Context())
		otherCtx, _ := g.WithSignal(t.Context())
		otherRPC := tagRPC(otherCtx)
		done := make(chan error)
		go func() {
			stream, err := client.Read(ctx, &bpb.ReadRequest{ResourceName: "blob"})
			if err == nil {
				_, err = stream.Recv()
			}
			done <- err
		}()
		synctest.Wait()
		if n := srv.calls.Load(); n != 1 {
			t.Fatalf("%d attempts before the backoff, want 1", n)
		}
		if n := sig.open.Load(); n != 0 {
			t.Fatalf("%d RPCs of the Signal in flight during the backoff, want 0", n)
		}
		if _, alone, ok := sig.Share(); alone || !ok {
			t.Errorf("during the backoff: alone = %t, ok = %t; want false, true", alone, ok)
		}
		if err := <-done; err != nil {
			t.Errorf("Recv after the retry: %v", err)
		}
		if n := srv.calls.Load(); n != 2 {
			t.Errorf("%d attempts, want 2", n)
		}
		Handler.HandleRPC(otherRPC, &stats.End{})
	})
}

func TestGroup_AbandonedRPCLeavesTheCount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := dial(t, &readServer{release: make(chan struct{})})
		var g Group
		ctx, cancel := context.WithCancel(t.Context())
		ctx, _ = g.WithSignal(ctx)
		if _, err := client.Read(ctx, &bpb.ReadRequest{ResourceName: "blob"}); err != nil {
			t.Fatal(err)
		}
		if n := g.open.Load(); n != 1 {
			t.Fatalf("%d RPCs in flight, want 1", n)
		}
		cancel()
		synctest.Wait()
		if n := g.open.Load(); n != 0 {
			t.Errorf("%d RPCs in flight after the caller's cancel", n)
		}
	})
}

func BenchmarkHandleInPayload(b *testing.B) {
	for _, bc := range []struct {
		name  string
		group *Group
	}{
		{"signal only", nil},
		{"group", &Group{}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.RunParallel(func(pb *testing.PB) {
				ctx, _ := WithSignal(b.Context())
				if bc.group != nil {
					ctx, _ = bc.group.WithSignal(b.Context())
				}
				rpc := tagRPC(ctx)
				in := &stats.InPayload{Length: 16 << 10, WireLength: 16 << 10}
				for pb.Next() {
					Handler.HandleRPC(rpc, in)
				}
				Handler.HandleRPC(rpc, &stats.End{})
			})
		})
	}
}
