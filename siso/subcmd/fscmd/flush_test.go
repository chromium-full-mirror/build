// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package fscmd

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bpb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	pb "go.chromium.org/build/siso/hashfs/proto"
	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/reapi/reapitest"
)

// checkStateDigestFunction must reject a state recorded under a different
// digest function than the client's: those blobs are unfetchable from CAS by
// this client, so flush would otherwise report every file as "not found".
func TestCheckStateDigestFunction(t *testing.T) {
	blake3, err := digest.Lookup(rpb.DigestFunction_BLAKE3)
	if err != nil {
		t.Fatal(err)
	}
	entries := []*pb.Entry{{Name: "foo"}}
	for _, tc := range []struct {
		name     string
		st       *pb.State
		clientFn digest.Function
		wantErr  bool
	}{
		{
			name:     "match",
			st:       &pb.State{DigestFunction: int32(rpb.DigestFunction_SHA256), Entries: entries},
			clientFn: digest.SHA256,
		},
		{
			name:     "legacy_unset_means_sha256",
			st:       &pb.State{Entries: entries},
			clientFn: digest.SHA256,
		},
		{
			name:     "match_blake3",
			st:       &pb.State{DigestFunction: int32(rpb.DigestFunction_BLAKE3), Entries: entries},
			clientFn: blake3,
		},
		{
			name:     "mismatch",
			st:       &pb.State{DigestFunction: int32(rpb.DigestFunction_BLAKE3), Entries: entries},
			clientFn: digest.SHA256,
			wantErr:  true,
		},
		{
			name:     "empty_state_has_nothing_to_flush",
			st:       &pb.State{DigestFunction: int32(rpb.DigestFunction_BLAKE3)},
			clientFn: digest.SHA256,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkStateDigestFunction(tc.st, tc.clientFn)
			if got, want := err != nil, tc.wantErr; got != want {
				t.Errorf("checkStateDigestFunction(...)=%v; want err=%t", err, want)
			}
		})
	}

	// The error must name both functions and the flag to pass.
	err = checkStateDigestFunction(&pb.State{DigestFunction: int32(rpb.DigestFunction_BLAKE3), Entries: entries}, digest.SHA256)
	if err == nil {
		t.Fatal("checkStateDigestFunction(mismatch)=nil; want error")
	}
	for _, want := range []string{"blake3", "sha256", "-reapi_digest_function=blake3"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("checkStateDigestFunction(mismatch)=%q; want it to contain %q", err, want)
		}
	}
}

func TestIsDirEnt(t *testing.T) {
	for _, tc := range []struct {
		name string
		ent  *pb.Entry
		want bool
	}{
		{name: "file", ent: &pb.Entry{Digest: &pb.Digest{Hash: "abc", SizeBytes: 3}}, want: false},
		{name: "file_without_digest", ent: &pb.Entry{Kind: pb.Entry_KIND_FILE, Size: 3}, want: false},
		{name: "symlink", ent: &pb.Entry{Target: "foo"}, want: false},
		{name: "legacy_dir", ent: &pb.Entry{CmdHash: []byte("cmd")}, want: true},
		{name: "dir", ent: &pb.Entry{Kind: pb.Entry_KIND_DIR}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDirEnt(tc.ent); got != tc.want {
				t.Errorf("isDirEnt(%v) = %t; want %t", tc.ent, got, tc.want)
			}
		})
	}
}

type failingReadStream struct {
	grpc.ClientStream
	allow int
	seen  int
	err   error
}

func (s *failingReadStream) RecvMsg(m any) error {
	if s.seen >= s.allow {
		return s.err
	}
	if err := s.ClientStream.RecvMsg(m); err != nil {
		return err
	}
	s.seen++
	return nil
}

type recordResourceStream struct {
	grpc.ClientStream
	onRead func(string)
}

func (s *recordResourceStream) SendMsg(m any) error {
	if req, ok := m.(*bpb.ReadRequest); ok {
		s.onRead(req.ResourceName)
	}
	return s.ClientStream.SendMsg(m)
}

func newFlushTestStore(ctx context.Context, t *testing.T, opt reapi.Option, interceptor grpc.StreamClientInterceptor, data []byte) (reapi.CacheStore, digest.Digest) {
	t.Helper()
	fake := &reapitest.Fake{}
	client := reapitest.NewWithOption(ctx, t, fake, opt, grpc.WithStreamInterceptor(interceptor))
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Init(ctx); err != nil {
		t.Fatalf("client.Init: %v", err)
	}
	dp, err := fake.Put(ctx, data)
	if err != nil {
		t.Fatalf("fake.Put: %v", err)
	}
	return client.CacheStore(), digest.FromProto(dp)
}

func TestFlushFileRetry(t *testing.T) {
	mtime := time.Unix(1700000000, 0)
	smallData := []byte("hello world from CAS")
	multiChunkData := bytes.Repeat([]byte("0123456789abcdef"), (2<<20)/16+1) // > 2 MiB so Kajiya sends two chunks
	largeData := bytes.Repeat([]byte("compressible-cas-payload-"), 100)      // > 1024 bytes for zstd
	unavailable := status.Error(codes.Unavailable, "The service is currently unavailable.")

	for _, tc := range []struct {
		name         string
		data         []byte
		compressBlob int64
		failOpen     bool
		allowChunks  int
	}{
		{
			name:     "unavailable_on_open",
			data:     smallData,
			failOpen: true,
		},
		{
			name:        "unavailable_mid_stream",
			data:        multiChunkData,
			allowChunks: 1,
		},
		{
			name:         "unavailable_on_zstd_probe",
			data:         largeData,
			compressBlob: 1024,
			allowChunks:  0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()

			var attempts atomic.Int64
			var sawZstd atomic.Bool
			interceptor := func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
				if method != "/google.bytestream.ByteStream/Read" {
					return streamer(ctx, desc, cc, method, opts...)
				}
				n := attempts.Add(1)
				if n == 1 && tc.failOpen {
					return nil, unavailable
				}
				cs, err := streamer(ctx, desc, cc, method, opts...)
				if err != nil {
					return nil, err
				}
				cs = &recordResourceStream{ClientStream: cs, onRead: func(name string) {
					if strings.Contains(name, "/compressed-blobs/zstd/") {
						sawZstd.Store(true)
					}
				}}
				if n == 1 {
					return &failingReadStream{ClientStream: cs, allow: tc.allowChunks, err: unavailable}, nil
				}
				return cs, nil
			}

			store, d := newFlushTestStore(ctx, t, reapi.Option{CompressedBlob: tc.compressBlob}, interceptor, tc.data)
			fname := filepath.Join(t.TempDir(), "out.bin")
			ent := &pb.Entry{
				Id:   &pb.FileID{ModTime: mtime.UnixNano()},
				Name: fname,
			}

			var cmd flushCommand
			if err := cmd.flushFile(ctx, store, fname, d, ent); err != nil {
				t.Fatalf("flushFile() = %v; want nil", err)
			}
			if got := attempts.Load(); got != 2 {
				t.Errorf("ByteStream.Read attempts = %d; want 2", got)
			}
			if got, want := sawZstd.Load(), tc.compressBlob > 0; got != want {
				t.Errorf("sawZstd = %t; want %t", got, want)
			}
			got, err := os.ReadFile(fname)
			if err != nil {
				t.Fatalf("os.ReadFile(%q): %v", fname, err)
			}
			if !bytes.Equal(got, tc.data) {
				t.Errorf("flushed content len=%d; want len=%d (mismatch)", len(got), len(tc.data))
			}
			fi, err := os.Stat(fname)
			if err != nil {
				t.Fatalf("os.Stat(%q): %v", fname, err)
			}
			if !fi.ModTime().Equal(mtime) {
				t.Errorf("mtime = %v; want %v", fi.ModTime(), mtime)
			}
		})
	}
}

func TestFlushFileNonRetriableError(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	var attempts atomic.Int64
	interceptor := func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		if method != "/google.bytestream.ByteStream/Read" {
			return streamer(ctx, desc, cc, method, opts...)
		}
		attempts.Add(1)
		return nil, status.Error(codes.NotFound, "blob missing")
	}

	store, d := newFlushTestStore(ctx, t, reapi.Option{}, interceptor, []byte("hello world from CAS"))
	fname := filepath.Join(t.TempDir(), "out.bin")
	ent := &pb.Entry{
		Id:   &pb.FileID{ModTime: time.Unix(1700000000, 0).UnixNano()},
		Name: fname,
	}

	var cmd flushCommand
	err := cmd.flushFile(ctx, store, fname, d, ent)
	if got := status.Code(err); got != codes.NotFound {
		t.Fatalf("flushFile() = %v (code %v); want code %v", err, got, codes.NotFound)
	}
	if got := attempts.Load(); got != 1 {
		t.Errorf("ByteStream.Read attempts = %d; want 1", got)
	}
	if _, statErr := os.Stat(fname); !errors.Is(statErr, fs.ErrNotExist) {
		t.Errorf("os.Stat(%q) = %v; want ErrNotExist", fname, statErr)
	}
}
