// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package osfs

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	bpb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"go.chromium.org/build/siso/reapi/bytestreamio"
	"go.chromium.org/build/siso/reapi/firstbyte"
)

// scriptedByteStream serves ByteStream.Read by resource name: "busy"
// sends 64 KiB every 100 ms for a minute, "trickle" sends 4 KiB every
// 10 s for 80 s, "late" sends 60 KiB after 70 s, and "hung" sends nothing.
type scriptedByteStream struct {
	bpb.UnimplementedByteStreamServer
}

func (*scriptedByteStream) Read(req *bpb.ReadRequest, stream bpb.ByteStream_ReadServer) error {
	send := func(after time.Duration, n int) error {
		select {
		case <-stream.Context().Done():
			return stream.Context().Err()
		case <-time.After(after):
		}
		return stream.Send(&bpb.ReadResponse{Data: make([]byte, n)})
	}
	switch req.ResourceName {
	case "busy":
		for range 600 {
			if err := send(100*time.Millisecond, 64<<10); err != nil {
				return err
			}
		}
		return nil
	case "trickle":
		for range 8 {
			if err := send(10*time.Second, 4<<10); err != nil {
				return err
			}
		}
		return nil
	case "late":
		return send(70*time.Second, 60<<10)
	default:
		<-stream.Context().Done()
		return stream.Context().Err()
	}
}

// byteStreamSource reads a resource as a cache hit's output is read.
type byteStreamSource struct {
	client   bpb.ByteStreamClient
	resource string
}

func (s byteStreamSource) Open(ctx context.Context) (io.ReadCloser, error) {
	r, err := bytestreamio.Open(ctx, s.client, s.resource)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(r), nil
}

func (s byteStreamSource) String() string { return s.resource }

func dialByteStream(t *testing.T) bpb.ByteStreamClient {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	bpb.RegisterByteStreamServer(gs, &scriptedByteStream{})
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithStatsHandler(firstbyte.Handler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return bpb.NewByteStreamClient(conn)
}

func TestWatchdog_RealStreams_HungReadAmongBusyReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := dialByteStream(t)
		ofs := New(t.Context(), "test", Option{})
		var ds []*download
		for range 4 {
			ds = append(ds, &download{src: byteStreamSource{client, "busy"}, size: 600 * 64 << 10, firstByte: 5 * time.Second})
		}
		hung := &download{src: byteStreamSource{client, "hung"}, size: 200 << 10, firstByte: 5 * time.Second}
		run(t.Context(), t, ofs, append(ds, hung)...)
		if hung.err == nil || !strings.Contains(hung.err.Error(), "no first byte in 5s") || !aborted(hung.err) {
			t.Errorf("err = %v, want Aborted with no first byte in 5s", hung.err)
		}
		if hung.took != 5*time.Second {
			t.Errorf("cancelled after %s, want 5s", hung.took)
		}
		for _, d := range ds {
			if d.err != nil {
				t.Errorf("busy read: %v", d.err)
			}
		}
	})
}

func TestWatchdog_RealStreams_ReadsOnFullLinkFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := dialByteStream(t)
		ofs := New(t.Context(), "test", Option{})
		var ds []*download
		for range 3 {
			ds = append(ds, &download{src: byteStreamSource{client, "late"}, size: 60 << 10, firstByte: 5 * time.Second})
		}
		run(t.Context(), t, ofs, append(ds, &download{src: byteStreamSource{client, "trickle"}, size: 8 * 4 << 10})...)
		for _, d := range ds {
			if d.err != nil {
				t.Errorf("err = %v after %s, want none", d.err, d.took)
			}
		}
	})
}

func TestWatchdog_RealStreams_HungReadsAloneAreGivenUpOneByOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := dialByteStream(t)
		ofs := New(t.Context(), "test", Option{})
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		a := &download{src: byteStreamSource{client, "hung"}, size: 200 << 10}
		b := &download{src: byteStreamSource{client, "hung"}, size: 200 << 10}
		run(ctx, t, ofs, a, b)
		if !aborted(a.err) || !aborted(b.err) {
			t.Errorf("err = %v and %v, want both Aborted", a.err, b.err)
		}
		if first, last := min(a.took, b.took), max(a.took, b.took); first != noProgress || last > 2*noProgress {
			t.Errorf("given up after %s and %s, want %s and at most %s", first, last, noProgress, 2*noProgress)
		}
	})
}

func TestWatchdog_RealStreams_OnlyReadAfterOthersEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := dialByteStream(t)
		ofs := New(t.Context(), "test", Option{})
		ctx, cancel := context.WithCancel(t.Context())
		run(ctx, t, ofs,
			&download{src: byteStreamSource{client, "late"}, size: 60 << 10},
			&download{src: byteStreamSource{client, "hung"}, size: 200 << 10, firstByte: 5 * time.Second})
		cancel()
		synctest.Wait()
		hung := &download{src: byteStreamSource{client, "hung"}, size: 200 << 10, firstByte: 5 * time.Second}
		run(t.Context(), t, ofs, hung)
		if !aborted(hung.err) || hung.took != 5*time.Second {
			t.Errorf("err = %v after %s, want Aborted after 5s", hung.err, hung.took)
		}
	})
}
