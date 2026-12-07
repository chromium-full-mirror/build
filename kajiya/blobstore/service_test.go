// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blobstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"uuid"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/klauspost/compress/zstd"
	bspb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/server"
)

// bufferSize is the size of the in-memory buffer.
const bufferSize = 1024 * 1024

var (
	encoder *zstd.Encoder
	decoder *zstd.Decoder
)

// startTestServer sets up a gRPC server listening on a bufconn listener.
// It returns the listener (to dial to) and a cleanup function.
func startTestServer(t testing.TB, cas *ContentAddressableStorage, cfg server.Config) *bufconn.Listener {
	t.Helper()

	// Create an in-memory listener
	lis := bufconn.Listen(bufferSize)

	// Create a standard gRPC server
	s := grpc.NewServer(grpc.MaxRecvMsgSize(cfg.RecommendedMaxRecvMsgSize()))

	// Register the service implementation
	Register(s, cas, cfg, ServiceOptions{})

	// Start serving in a background goroutine
	go func() {
		if err := s.Serve(lis); err != nil {
			t.Errorf("Failed to serve gRPC server: %v", err)
		}
	}()

	t.Cleanup(func() {
		s.Stop()
		if err := lis.Close(); err != nil {
			t.Errorf("Failed to close bufnet listener: %v", err)
		}
	})

	return lis
}

func setupTest(ctx context.Context, t testing.TB, cfg server.Config) (bspb.ByteStreamClient, repb.ContentAddressableStorageClient) {
	t.Helper()

	// Setup CAS, provisioned for the digest functions the server advertises.
	dataDir := t.TempDir()
	cas, err := NewWithOpts(ctx, dataDir, Options{DigestFunctions: cfg.AdvertisedDigestFunctions()})
	if err != nil {
		t.Fatalf("Failed to create CAS: %v", err)
	}

	// Start the server
	lis := startTestServer(t, cas, cfg)

	// Create a client that dials the in-memory listener
	conn, err := grpc.NewClient("passthrough://bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return lis.Dial()
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(cfg.RecommendedMaxRecvMsgSize())),
	)
	if err != nil {
		t.Fatalf("Failed to dial bufnet: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// Create zstd encoder and decoder
	encoder, err = zstd.NewWriter(nil)
	if err != nil {
		t.Fatalf("Failed to create zstd encoder: %v", err)
	}
	decoder, err = zstd.NewReader(nil)
	if err != nil {
		t.Fatalf("Failed to create zstd decoder: %v", err)
	}
	t.Cleanup(func() {
		if err := encoder.Close(); err != nil {
			t.Fatalf("Failed to close zstd encoder: %v", err)
		}
		decoder.Close()
	})

	return bspb.NewByteStreamClient(conn), repb.NewContentAddressableStorageClient(conn)
}

func randomBlob(t testing.TB, size int) ([]byte, *repb.Digest) {
	blobData := make([]byte, size)
	if _, err := rand.Read(blobData); err != nil {
		t.Fatalf("Failed to generate random data: %v", err)
	}
	d := digest.SHA256.FromBytes(blobData).Proto()
	return blobData, d
}

func randomBlobs(t testing.TB, size, num int) ([][]byte, []*repb.Digest) {
	blobs := make([][]byte, num)
	digests := make([]*repb.Digest, num)
	for i := range num {
		blobs[i], digests[i] = randomBlob(t, size)
	}
	return blobs, digests
}

// TestReadWrite verifies basic ByteStream Write and Read of a 5 MB blob,
// ensuring chunked uploads and downloads round-trip correctly.
func TestReadWrite(t *testing.T) {
	ctx := t.Context()
	client, _ := setupTest(ctx, t, server.Config{})

	// Generate random data larger than maxChunkSize (5 MiB) to force chunking
	blobData, d := randomBlob(t, 5*1024*1024)

	// --- Test Write ---
	uploadID := uuid.New()
	writeResourceName := fmt.Sprintf("test-instance/uploads/%s/blobs/%s/%d", uploadID, d.Hash, d.SizeBytes)

	stream, err := client.Write(ctx)
	if err != nil {
		t.Fatalf("Failed to create Write stream: %v", err)
	}

	// Send data in 1MB chunks
	chunkSize := int64(1024 * 1024)
	offset := int64(0)
	for offset < d.SizeBytes {
		end := min(offset+chunkSize, d.SizeBytes)
		req := &bspb.WriteRequest{
			ResourceName: writeResourceName,
			WriteOffset:  offset,
			FinishWrite:  end == d.SizeBytes,
			Data:         blobData[offset:end],
		}

		if err := stream.Send(req); err != nil {
			t.Fatalf("Failed to send chunk at offset %d: %v", offset, err)
		}
		offset = end
	}

	resp, err := stream.CloseAndRecv()
	if err != nil {
		t.Fatalf("Failed to CloseAndRecv: %v", err)
	}
	if got, want := resp.CommittedSize, d.SizeBytes; got != want {
		t.Errorf("CommittedSize = %d, want %d", got, want)
	}

	// --- Test Read ---
	readResourceName := fmt.Sprintf("test-instance/blobs/%s/%d", d.Hash, d.SizeBytes)
	readStream, err := client.Read(ctx, &bspb.ReadRequest{
		ResourceName: readResourceName,
	})
	if err != nil {
		t.Fatalf("Failed to create Read stream: %v", err)
	}

	var readBuf bytes.Buffer
	for {
		chunk, err := readStream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Failed to Recv read chunk: %v", err)
		}
		readBuf.Write(chunk.Data)
	}

	if !bytes.Equal(readBuf.Bytes(), blobData) {
		t.Errorf("Read data mismatch")
	}
}

// TestBlake3EndToEnd drives the server with the BLAKE3 digest function over the
// real REAPI: ByteStream Write/Read using a "blobs/blake3/{hash}/{size}"
// resource name (exactly what Siso's resourceName produces) plus
// FindMissingBlobs/BatchUpdateBlobs/BatchReadBlobs carrying
// DigestFunction=BLAKE3. It is the cross-binary contract check for non-sha256.
func TestBlake3EndToEnd(t *testing.T) {
	ctx := t.Context()
	bs, cas := setupTest(ctx, t, server.Config{
		MaxBatchTotalSizeBytes: 4 * 1024 * 1024,
		DigestFunctions:        []digest.Function{digest.SHA256, mustFn(t, repb.DigestFunction_BLAKE3)},
	})

	blob := []byte("blake3 end-to-end content")
	d := mustFn(t, repb.DigestFunction_BLAKE3).FromBytes(blob)

	// --- ByteStream Write with the blake3 resource-name segment ---
	uploadID := uuid.New()
	writeName := fmt.Sprintf("test-instance/uploads/%s/blobs/blake3/%s/%d", uploadID, d.Hash, d.SizeBytes)
	stream, err := bs.Write(ctx)
	if err != nil {
		t.Fatalf("Write stream: %v", err)
	}
	if err := stream.Send(&bspb.WriteRequest{ResourceName: writeName, FinishWrite: true, Data: blob}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	resp, err := stream.CloseAndRecv()
	if err != nil {
		t.Fatalf("CloseAndRecv: %v", err)
	}
	if got, want := resp.CommittedSize, d.SizeBytes; got != want {
		t.Errorf("CommittedSize = %d, want %d", got, want)
	}

	// --- ByteStream Read it back ---
	readName := fmt.Sprintf("test-instance/blobs/blake3/%s/%d", d.Hash, d.SizeBytes)
	readStream, err := bs.Read(ctx, &bspb.ReadRequest{ResourceName: readName})
	if err != nil {
		t.Fatalf("Read stream: %v", err)
	}
	var readBuf bytes.Buffer
	for {
		chunk, err := readStream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		readBuf.Write(chunk.Data)
	}
	if !bytes.Equal(readBuf.Bytes(), blob) {
		t.Errorf("Read data mismatch: got %q, want %q", readBuf.Bytes(), blob)
	}

	// --- FindMissingBlobs with DigestFunction=BLAKE3 ---
	other := mustFn(t, repb.DigestFunction_BLAKE3).FromBytes([]byte("not uploaded"))
	fmResp, err := cas.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{
		InstanceName:   "test-instance",
		BlobDigests:    []*repb.Digest{d.Proto(), other.Proto()},
		DigestFunction: repb.DigestFunction_BLAKE3,
	})
	if err != nil {
		t.Fatalf("FindMissingBlobs: %v", err)
	}
	if len(fmResp.MissingBlobDigests) != 1 || fmResp.MissingBlobDigests[0].Hash != other.Hash {
		t.Errorf("FindMissingBlobs missing = %v, want only %s", fmResp.MissingBlobDigests, other.Hash)
	}

	// --- BatchUpdateBlobs + BatchReadBlobs with DigestFunction=BLAKE3 ---
	batchBlob := []byte("batched blake3 blob")
	bd := mustFn(t, repb.DigestFunction_BLAKE3).FromBytes(batchBlob)
	if _, err := cas.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{
		InstanceName:   "test-instance",
		DigestFunction: repb.DigestFunction_BLAKE3,
		Requests:       []*repb.BatchUpdateBlobsRequest_Request{{Digest: bd.Proto(), Data: batchBlob}},
	}); err != nil {
		t.Fatalf("BatchUpdateBlobs: %v", err)
	}
	brResp, err := cas.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{
		InstanceName:   "test-instance",
		DigestFunction: repb.DigestFunction_BLAKE3,
		Digests:        []*repb.Digest{bd.Proto()},
	})
	if err != nil {
		t.Fatalf("BatchReadBlobs: %v", err)
	}
	if len(brResp.Responses) != 1 || !bytes.Equal(brResp.Responses[0].Data, batchBlob) {
		t.Errorf("BatchReadBlobs returned %v, want one blob %q", brResp.Responses, batchBlob)
	}

	// --- A sha1 digest must be rejected as wrong-length when read under blake3 ---
	sha1D := mustFn(t, repb.DigestFunction_SHA1).FromBytes(blob)
	badName := fmt.Sprintf("test-instance/blobs/blake3/%s/%d", sha1D.Hash, sha1D.SizeBytes)
	badStream, err := bs.Read(ctx, &bspb.ReadRequest{ResourceName: badName})
	if err == nil {
		_, err = badStream.Recv()
	}
	if err == nil {
		t.Error("reading a 40-hex sha1 hash under blake3 should fail, got nil error")
	}
}

// TestSHA1NoSegmentEndToEnd drives the server with the SHA-1 digest function
// using spec-compliant resource names that OMIT the function segment (exactly
// what Siso produces for SHA-1, since the segment is reserved for newer
// functions). The server must infer SHA-1 from the 40-char hash length.
func TestSHA1NoSegmentEndToEnd(t *testing.T) {
	ctx := t.Context()
	bs, cas := setupTest(ctx, t, server.Config{
		MaxBatchTotalSizeBytes: 4 * 1024 * 1024,
		DigestFunctions:        []digest.Function{digest.SHA256, mustFn(t, repb.DigestFunction_SHA1)},
	})

	blob := []byte("sha1 end-to-end content")
	d := mustFn(t, repb.DigestFunction_SHA1).FromBytes(blob)
	if got, want := len(d.Hash), 40; got != want {
		t.Fatalf("sha1 hash length = %d, want %d", got, want)
	}

	// --- ByteStream Write with NO function segment ---
	uploadID := uuid.New()
	writeName := fmt.Sprintf("test-instance/uploads/%s/blobs/%s/%d", uploadID, d.Hash, d.SizeBytes)
	stream, err := bs.Write(ctx)
	if err != nil {
		t.Fatalf("Write stream: %v", err)
	}
	if err := stream.Send(&bspb.WriteRequest{ResourceName: writeName, FinishWrite: true, Data: blob}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	resp, err := stream.CloseAndRecv()
	if err != nil {
		t.Fatalf("CloseAndRecv: %v", err)
	}
	if got, want := resp.CommittedSize, d.SizeBytes; got != want {
		t.Errorf("CommittedSize = %d, want %d", got, want)
	}

	// --- ByteStream Read it back with NO function segment ---
	readName := fmt.Sprintf("test-instance/blobs/%s/%d", d.Hash, d.SizeBytes)
	readStream, err := bs.Read(ctx, &bspb.ReadRequest{ResourceName: readName})
	if err != nil {
		t.Fatalf("Read stream: %v", err)
	}
	var readBuf bytes.Buffer
	for {
		chunk, err := readStream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		readBuf.Write(chunk.Data)
	}
	if !bytes.Equal(readBuf.Bytes(), blob) {
		t.Errorf("Read data mismatch: got %q, want %q", readBuf.Bytes(), blob)
	}

	// --- FindMissingBlobs with DigestFunction=SHA1 sees the uploaded blob ---
	other := mustFn(t, repb.DigestFunction_SHA1).FromBytes([]byte("not uploaded"))
	fmResp, err := cas.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{
		InstanceName:   "test-instance",
		BlobDigests:    []*repb.Digest{d.Proto(), other.Proto()},
		DigestFunction: repb.DigestFunction_SHA1,
	})
	if err != nil {
		t.Fatalf("FindMissingBlobs: %v", err)
	}
	if len(fmResp.MissingBlobDigests) != 1 || fmResp.MissingBlobDigests[0].Hash != other.Hash {
		t.Errorf("FindMissingBlobs missing = %v, want only %s", fmResp.MissingBlobDigests, other.Hash)
	}
}

// TestMurmur3NoSegmentEndToEnd drives a server that advertises MURMUR3 with
// spec-compliant resource names that OMIT the function segment (mandatory for
// MURMUR3, like MD5). MD5 and MURMUR3 hashes are both 32 hex chars, so the
// omitted segment is only resolvable because the advertised set contains
// exactly one of them.
func TestMurmur3NoSegmentEndToEnd(t *testing.T) {
	ctx := t.Context()
	bs, cas := setupTest(ctx, t, server.Config{
		MaxBatchTotalSizeBytes: 4 * 1024 * 1024,
		DigestFunctions:        []digest.Function{digest.SHA256, mustFn(t, repb.DigestFunction_MURMUR3)},
	})

	blob := []byte("murmur3 end-to-end content")
	d := mustFn(t, repb.DigestFunction_MURMUR3).FromBytes(blob)
	if got, want := len(d.Hash), 32; got != want {
		t.Fatalf("murmur3 hash length = %d, want %d", got, want)
	}

	// --- ByteStream Write with NO function segment ---
	uploadID := uuid.New()
	writeName := fmt.Sprintf("test-instance/uploads/%s/blobs/%s/%d", uploadID, d.Hash, d.SizeBytes)
	stream, err := bs.Write(ctx)
	if err != nil {
		t.Fatalf("Write stream: %v", err)
	}
	if err := stream.Send(&bspb.WriteRequest{ResourceName: writeName, FinishWrite: true, Data: blob}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	resp, err := stream.CloseAndRecv()
	if err != nil {
		t.Fatalf("CloseAndRecv: %v", err)
	}
	if got, want := resp.CommittedSize, d.SizeBytes; got != want {
		t.Errorf("CommittedSize = %d, want %d", got, want)
	}

	// --- ByteStream Read it back with NO function segment ---
	readName := fmt.Sprintf("test-instance/blobs/%s/%d", d.Hash, d.SizeBytes)
	readStream, err := bs.Read(ctx, &bspb.ReadRequest{ResourceName: readName})
	if err != nil {
		t.Fatalf("Read stream: %v", err)
	}
	var readBuf bytes.Buffer
	for {
		chunk, err := readStream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		readBuf.Write(chunk.Data)
	}
	if !bytes.Equal(readBuf.Bytes(), blob) {
		t.Errorf("Read data mismatch: got %q, want %q", readBuf.Bytes(), blob)
	}

	// --- FindMissingBlobs with DigestFunction=MURMUR3 sees the uploaded blob ---
	other := mustFn(t, repb.DigestFunction_MURMUR3).FromBytes([]byte("not uploaded"))
	fmResp, err := cas.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{
		InstanceName:   "test-instance",
		BlobDigests:    []*repb.Digest{d.Proto(), other.Proto()},
		DigestFunction: repb.DigestFunction_MURMUR3,
	})
	if err != nil {
		t.Fatalf("FindMissingBlobs: %v", err)
	}
	if len(fmResp.MissingBlobDigests) != 1 || fmResp.MissingBlobDigests[0].Hash != other.Hash {
		t.Errorf("FindMissingBlobs missing = %v, want only %s", fmResp.MissingBlobDigests, other.Hash)
	}
}

// TestNonAdvertisedFunctionRejected verifies that a server rejects requests
// using a digest function outside its advertised set (default: SHA-256 only),
// both as an explicit resource-name segment / request enum and as an omitted
// segment whose hash length matches no advertised function.
func TestNonAdvertisedFunctionRejected(t *testing.T) {
	ctx := t.Context()
	bs, cas := setupTest(ctx, t, server.Config{MaxBatchTotalSizeBytes: 4 * 1024 * 1024})

	blob := []byte("non-advertised function content")
	blake3Digest := mustFn(t, repb.DigestFunction_BLAKE3).FromBytes(blob)
	sha1Digest := mustFn(t, repb.DigestFunction_SHA1).FromBytes(blob)

	// Explicit blake3 segment in a ByteStream read.
	readName := fmt.Sprintf("test-instance/blobs/blake3/%s/%d", blake3Digest.Hash, blake3Digest.SizeBytes)
	readStream, err := bs.Read(ctx, &bspb.ReadRequest{ResourceName: readName})
	if err == nil {
		_, err = readStream.Recv()
	}
	if got, want := status.Code(err), codes.InvalidArgument; got != want {
		t.Errorf("Read with blake3 segment: status = %v (%v), want %v", got, err, want)
	}

	// Omitted segment with a 40-hex (SHA-1) hash: no advertised function matches.
	readName = fmt.Sprintf("test-instance/blobs/%s/%d", sha1Digest.Hash, sha1Digest.SizeBytes)
	readStream, err = bs.Read(ctx, &bspb.ReadRequest{ResourceName: readName})
	if err == nil {
		_, err = readStream.Recv()
	}
	if got, want := status.Code(err), codes.InvalidArgument; got != want {
		t.Errorf("Read with omitted sha1-length hash: status = %v (%v), want %v", got, err, want)
	}

	// Explicit non-advertised enum in a batch request.
	_, err = cas.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{
		InstanceName:   "test-instance",
		BlobDigests:    []*repb.Digest{blake3Digest.Proto()},
		DigestFunction: repb.DigestFunction_BLAKE3,
	})
	if got, want := status.Code(err), codes.InvalidArgument; got != want {
		t.Errorf("FindMissingBlobs with blake3: status = %v (%v), want %v", got, err, want)
	}
}

// TestBatchUpdateBlobsSHA1InferredFunction verifies that a spec-compliant SHA-1
// BatchUpdateBlobs request with DigestFunction UNKNOWN (the function is inferred
// from the 40-char hash) is stored under SHA-1, not canonicalized to SHA-256.
func TestBatchUpdateBlobsSHA1InferredFunction(t *testing.T) {
	ctx := t.Context()
	_, casClient := setupTest(ctx, t, server.Config{
		MaxBatchTotalSizeBytes: 4 * 1024 * 1024,
		DigestFunctions:        []digest.Function{digest.SHA256, mustFn(t, repb.DigestFunction_SHA1)},
	})

	blob := []byte("sha1 inferred-function batch content")
	d := mustFn(t, repb.DigestFunction_SHA1).FromBytes(blob)
	if got, want := len(d.Hash), 40; got != want {
		t.Fatalf("sha1 hash length = %d, want %d", got, want)
	}

	// DigestFunction is left UNKNOWN: a spec-compliant client may omit it for
	// SHA-1, relying on hash-length inference.
	resp, err := casClient.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{
		Requests: []*repb.BatchUpdateBlobsRequest_Request{
			{Digest: d.Proto(), Data: blob},
		},
	})
	if err != nil {
		t.Fatalf("BatchUpdateBlobs: %v", err)
	}
	if len(resp.Responses) != 1 {
		t.Fatalf("got %d responses, want 1", len(resp.Responses))
	}
	if got, want := resp.Responses[0].Status.Code, int32(codes.OK); got != want {
		t.Errorf("response status = %v, want OK", resp.Responses[0].Status)
	}
}

// TestReadWriteZstd verifies ByteStream Write and Read with zstd compression,
// ensuring that compressed uploads are stored correctly and can be read back
// as compressed data that decompresses to the original content.
func TestReadWriteZstd(t *testing.T) {
	ctx := t.Context()
	client, _ := setupTest(ctx, t, server.Config{})

	// Generate random data
	blobData, d := randomBlob(t, 1*1024*1024)

	// --- Test Write (Compressed) ---
	uploadID := uuid.New()
	// Resource name format: {instance_name}/uploads/{uuid}/compressed-blobs/zstd/{uncompressed_hash}/{uncompressed_size}
	writeResourceName := fmt.Sprintf("test-instance/uploads/%s/compressed-blobs/zstd/%s/%d", uploadID, d.Hash, d.SizeBytes)

	stream, err := client.Write(ctx)
	if err != nil {
		t.Fatalf("Failed to create Write stream: %v", err)
	}

	// Send compressed data
	if err := stream.Send(&bspb.WriteRequest{
		ResourceName: writeResourceName,
		WriteOffset:  0,
		FinishWrite:  true,
		Data:         encoder.EncodeAll(blobData, nil),
	}); err != nil {
		t.Fatalf("Failed to send compressed data: %v", err)
	}

	resp, err := stream.CloseAndRecv()
	if err != nil {
		t.Fatalf("Failed to CloseAndRecv: %v", err)
	}
	// CommittedSize should be the size of the uncompressed data (or -1 if blob already exists).
	if got, want := resp.CommittedSize, d.SizeBytes; got != want {
		t.Errorf("CommittedSize = %d, want %d", got, want)
	}

	// --- Test Read (Compressed) ---
	// Resource name format: {instance_name}/compressed-blobs/zstd/{uncompressed_hash}/{uncompressed_size}
	readResourceName := fmt.Sprintf("test-instance/compressed-blobs/zstd/%s/%d", d.Hash, d.SizeBytes)
	readStream, err := client.Read(ctx, &bspb.ReadRequest{
		ResourceName: readResourceName,
	})
	if err != nil {
		t.Fatalf("Failed to create Read stream: %v", err)
	}

	var readBuf bytes.Buffer
	for {
		chunk, err := readStream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Failed to Recv read chunk: %v", err)
		}
		readBuf.Write(chunk.Data)
	}

	// Verify we got compressed data back
	decompressedData, err := decoder.DecodeAll(readBuf.Bytes(), nil)
	if err != nil {
		t.Fatalf("Failed to decompress read data: %v", err)
	}

	if !bytes.Equal(decompressedData, blobData) {
		t.Errorf("Read data mismatch after decompression")
	}
}

// TestReadLimit checks how ByteStream.Read applies read_offset and read_limit
// to plain and compressed reads.
func TestReadLimit(t *testing.T) {
	// Store a blob to read.
	ctx := t.Context()
	client, casClient := setupTest(ctx, t, server.Config{})
	blob := []byte("0123456789")
	d := putBlob(ctx, t, casClient, blob)

	for _, tc := range []struct {
		name       string
		compressed bool
		offset     int64
		limit      int64
		wantCode   codes.Code
		wantData   string
	}{
		{name: "within_blob", offset: 2, limit: 3, wantData: "234"},
		{name: "past_end", limit: 20, wantData: "0123456789"},
		{name: "past_end_from_offset", offset: 7, limit: 5, wantData: "789"},
		{name: "negative_limit", limit: -1, wantCode: codes.InvalidArgument},
		{name: "compressed_with_limit", compressed: true, limit: 3, wantCode: codes.InvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Read the blob.
			resourceName := fmt.Sprintf("test-instance/blobs/%s/%d", d.Hash, d.SizeBytes)
			if tc.compressed {
				resourceName = fmt.Sprintf("test-instance/compressed-blobs/zstd/%s/%d", d.Hash, d.SizeBytes)
			}
			stream, err := client.Read(ctx, &bspb.ReadRequest{
				ResourceName: resourceName,
				ReadOffset:   tc.offset,
				ReadLimit:    tc.limit,
			})
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			var buf bytes.Buffer
			for {
				resp, err := stream.Recv()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					if got, want := status.Code(err), tc.wantCode; got != want {
						t.Fatalf("Read: code = %v, want %v (err: %v)", got, want, err)
					}
					return
				}
				buf.Write(resp.Data)
			}

			// Check that it returned the expected bytes.
			if tc.wantCode != codes.OK {
				t.Fatalf("Read succeeded, want code %v", tc.wantCode)
			}
			data := buf.Bytes()
			if tc.compressed {
				if data, err = decoder.DecodeAll(data, nil); err != nil {
					t.Fatalf("DecodeAll: %v", err)
				}
			}
			if got, want := string(data), tc.wantData; got != want {
				t.Errorf("Read = %q, want %q", got, want)
			}
		})
	}
}

// TestZstdUploadAroundFreshDecoderThreshold checks that zstd-compressed
// uploads over ByteStream and BatchUpdateBlobs store the blob for sizes just
// below and at freshDecoderThreshold, which decode with a pooled and a new
// decoder respectively.
func TestZstdUploadAroundFreshDecoderThreshold(t *testing.T) {
	for _, tc := range []struct {
		name string
		size int
	}{
		{name: "pooled_decoder", size: freshDecoderThreshold - 1},
		{name: "fresh_decoder", size: freshDecoderThreshold},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Start a server whose batch limit admits one blob of the size.
			ctx := t.Context()
			bsClient, casClient := setupTest(ctx, t, server.Config{MaxBatchTotalSizeBytes: freshDecoderThreshold})

			// Upload a blob over ByteStream, compressed in one frame and sent
			// in chunks that fit in a gRPC message.
			bsData, bsDigest := randomBlob(t, tc.size)
			resName := fmt.Sprintf("uploads/%s/compressed-blobs/zstd/%s/%d", uuid.New(), bsDigest.Hash, bsDigest.SizeBytes)
			compressed := encoder.EncodeAll(bsData, nil)
			stream, err := bsClient.Write(ctx)
			if err != nil {
				t.Fatalf("ByteStream Write: %v", err)
			}
			const chunkSize = 1024 * 1024
			for off := 0; off < len(compressed); off += chunkSize {
				end := min(off+chunkSize, len(compressed))
				if err := stream.Send(&bspb.WriteRequest{
					ResourceName: resName,
					WriteOffset:  int64(off),
					FinishWrite:  end == len(compressed),
					Data:         compressed[off:end],
				}); err != nil {
					t.Fatalf("Send: %v", err)
				}
			}
			if _, err := stream.CloseAndRecv(); err != nil {
				t.Fatalf("ByteStream Write: %v", err)
			}

			// Upload another compressed blob with BatchUpdateBlobs.
			batchData, batchDigest := randomBlob(t, tc.size)
			resp, err := casClient.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{
				Requests: []*repb.BatchUpdateBlobsRequest_Request{{
					Digest:     batchDigest,
					Data:       encoder.EncodeAll(batchData, nil),
					Compressor: repb.Compressor_ZSTD,
				}},
				DigestFunction: repb.DigestFunction_SHA256,
			})
			if err != nil {
				t.Fatalf("BatchUpdateBlobs: %v", err)
			}
			if got, want := len(resp.Responses), 1; got != want {
				t.Fatalf("BatchUpdateBlobs returned %d responses, want %d", got, want)
			}
			if got, want := codes.Code(resp.Responses[0].GetStatus().GetCode()), codes.OK; got != want {
				t.Fatalf("BatchUpdateBlobs status = %v, want %v", resp.Responses[0].GetStatus(), want)
			}

			// Check that the CAS has both blobs.
			for _, b := range []struct {
				data   []byte
				digest *repb.Digest
			}{{bsData, bsDigest}, {batchData, batchDigest}} {
				resp, err := casClient.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{Digests: []*repb.Digest{b.digest}})
				if err != nil {
					t.Fatalf("BatchReadBlobs: %v", err)
				}
				if got, want := len(resp.Responses), 1; got != want {
					t.Fatalf("BatchReadBlobs returned %d responses, want %d", got, want)
				}
				if got, want := resp.Responses[0].Data, b.data; !bytes.Equal(got, want) {
					t.Errorf("blob %s: read %d bytes that differ from the %d uploaded", b.digest.Hash, len(got), len(want))
				}
			}
		})
	}
}

// TestWriteAlreadyExistingBlob verifies that re-uploading a blob that already
// exists in the CAS causes the server to close the stream early, both for
// uncompressed and zstd-compressed uploads. This proves the server avoids
// consuming redundant data.
func TestWriteAlreadyExistingBlob(t *testing.T) {
	ctx := t.Context()
	client, _ := setupTest(ctx, t, server.Config{})

	// Generate a 20MB random blob.
	blobData, d := randomBlob(t, 20*1024*1024)

	// Upload the blob for the first time.
	uploadID := uuid.New()
	resourceName := fmt.Sprintf("test-instance/uploads/%s/blobs/%s/%d", uploadID, d.Hash, d.SizeBytes)
	stream, err := client.Write(ctx)
	if err != nil {
		t.Fatalf("Failed to create Write stream: %v", err)
	}
	chunkSize := int64(4096)
	for offset := int64(0); offset < d.SizeBytes; offset += chunkSize {
		end := min(offset+chunkSize, d.SizeBytes)
		if err := stream.Send(&bspb.WriteRequest{
			ResourceName: resourceName,
			WriteOffset:  offset,
			FinishWrite:  end == d.SizeBytes,
			Data:         blobData[offset:end],
		}); err != nil {
			t.Fatalf("Failed to send data: %v", err)
		}
	}
	resp, err := stream.CloseAndRecv()
	if err != nil {
		t.Fatalf("First upload failed: %v", err)
	}
	if got, want := resp.CommittedSize, d.SizeBytes; got != want {
		t.Errorf("First upload: CommittedSize = %d, want %d", got, want)
	}

	// Upload the same blob again in 4KB chunks. Per the REAPI spec, the server
	// should close the stream immediately when the blob already exists. Due to
	// transport buffering and Go routine scheduling, we will not immediately get
	// notified that the server closed the stream, so gRPC will allow us to send
	// a few more messages afterwards that will simply be discarded on the server
	// side. However, with a 20MB blob, we expect Send to fail with io.EOF well
	// before all chunks are sent, proving that the server did not consume the
	// entire upload. In practice, we're able to send around ~50 chunks out of
	// total ~5000 before our stream.Send() fails with io.EOF.
	uploadID = uuid.New()
	resourceName = fmt.Sprintf("test-instance/uploads/%s/blobs/%s/%d", uploadID, d.Hash, d.SizeBytes)
	stream, err = client.Write(ctx)
	if err != nil {
		t.Fatalf("Failed to create second Write stream: %v", err)
	}
	totalChunks := (d.SizeBytes + chunkSize - 1) / chunkSize
	sentChunks := int64(0)
	for offset := int64(0); offset < d.SizeBytes; offset += chunkSize {
		end := min(offset+chunkSize, d.SizeBytes)
		if err := stream.Send(&bspb.WriteRequest{
			ResourceName: resourceName,
			WriteOffset:  offset,
			FinishWrite:  end == d.SizeBytes,
			Data:         blobData[offset:end],
		}); err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("Second upload failed (expected io.EOF): %v", err)
			}
			break
		}
		sentChunks++
	}
	t.Logf("Sent %d out of %d chunks", sentChunks, totalChunks)
	if sentChunks == totalChunks {
		t.Errorf("Server did not close stream early: all %d chunks were sent", totalChunks)
	}
	resp, err = stream.CloseAndRecv()
	if err != nil {
		t.Fatalf("Second upload failed (expected success): %v", err)
	}
	if got, want := resp.CommittedSize, d.SizeBytes; got != want {
		t.Errorf("Second upload: CommittedSize = %d, want %d", got, want)
	}

	// Compress the data for the third upload.
	compressedData := encoder.EncodeAll(blobData, nil)
	compressedSize := int64(len(compressedData))

	// Upload the same blob again using compression in 4KB chunks. Per the REAPI
	// spec, the server should close the stream immediately when the blob already
	// exists. With a 20MB blob, we expect Send to fail with io.EOF well before
	// all chunks are sent, proving that the server did not consume the entire
	// upload. The committed_size should be -1 for compressed uploads.
	uploadID = uuid.New()
	resourceName = fmt.Sprintf("test-instance/uploads/%s/compressed-blobs/zstd/%s/%d", uploadID, d.Hash, d.SizeBytes)
	stream, err = client.Write(ctx)
	if err != nil {
		t.Fatalf("Failed to create second Write stream: %v", err)
	}
	totalChunks = (compressedSize + chunkSize - 1) / chunkSize
	sentChunks = int64(0)
	for offset := int64(0); offset < compressedSize; offset += chunkSize {
		end := min(offset+chunkSize, compressedSize)
		if err := stream.Send(&bspb.WriteRequest{
			ResourceName: resourceName,
			WriteOffset:  offset,
			FinishWrite:  end == compressedSize,
			Data:         compressedData[offset:end],
		}); err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("Second upload failed (expected io.EOF): %v", err)
			}
			break
		}
		sentChunks++
	}
	t.Logf("Sent %d out of %d chunks", sentChunks, totalChunks)
	if sentChunks == totalChunks {
		t.Errorf("Server did not close stream early: all %d chunks were sent", totalChunks)
	}
	resp, err = stream.CloseAndRecv()
	if err != nil {
		t.Fatalf("Third upload failed: %v", err)
	}
	if got, want := resp.CommittedSize, int64(-1); got != want {
		t.Errorf("Third upload: CommittedSize = %d, want %d", got, want)
	}
}

// TestWriteConcurrentUpload verifies that when two streams upload the same blob
// concurrently, the server correctly handles the race: the first stream to
// complete wins, and the other stream is terminated gracefully with the correct
// committed_size.
func TestWriteConcurrentUpload(t *testing.T) {
	ctx := t.Context()
	client, _ := setupTest(ctx, t, server.Config{})

	// Create a blob that we'll upload via two concurrent streams.
	blobData, d := randomBlob(t, 300)
	chunkSize := 100

	// Start stream A and send only the first chunk.
	uploadIDA := uuid.New()
	resourceNameA := fmt.Sprintf("test-instance/uploads/%s/blobs/%s/%d", uploadIDA, d.Hash, d.SizeBytes)
	streamA, err := client.Write(ctx)
	if err != nil {
		t.Fatalf("Failed to create Write stream A: %v", err)
	}
	if err := streamA.Send(&bspb.WriteRequest{
		ResourceName: resourceNameA,
		WriteOffset:  0,
		FinishWrite:  false,
		Data:         blobData[:chunkSize],
	}); err != nil {
		t.Fatalf("Stream A: failed to send first chunk: %v", err)
	}

	// Complete stream B - upload the entire blob in one shot.
	// After this completes, the blob is in the CAS.
	uploadIDB := uuid.New()
	resourceNameB := fmt.Sprintf("test-instance/uploads/%s/blobs/%s/%d", uploadIDB, d.Hash, d.SizeBytes)
	streamB, err := client.Write(ctx)
	if err != nil {
		t.Fatalf("Failed to create Write stream B: %v", err)
	}
	if err := streamB.Send(&bspb.WriteRequest{
		ResourceName: resourceNameB,
		WriteOffset:  0,
		FinishWrite:  true,
		Data:         blobData,
	}); err != nil {
		t.Fatalf("Stream B: failed to send data: %v", err)
	}
	respB, err := streamB.CloseAndRecv()
	if err != nil {
		t.Fatalf("Stream B: CloseAndRecv failed: %v", err)
	}
	if got, want := respB.CommittedSize, d.SizeBytes; got != want {
		t.Errorf("Stream B: CommittedSize = %d, want %d", got, want)
	}

	// Now send the next chunk on stream A. The server should detect that the blob
	// was already uploaded by stream B and terminate the upload immediately.
	if err := streamA.Send(&bspb.WriteRequest{
		WriteOffset: int64(chunkSize),
		FinishWrite: false,
		Data:        blobData[chunkSize : 2*chunkSize],
	}); err != nil {
		// Send may fail if the server already closed the stream, which is acceptable.
		t.Logf("Stream A: send after concurrent completion returned (expected): %v", err)
	}
	// Even though we have not uploaded the full blob and set FinishWrite to
	// true in this stream, we expect a successful response due to the other
	// stream completing the upload.
	respA, err := streamA.CloseAndRecv()
	if err != nil {
		t.Fatalf("Stream A: CloseAndRecv failed (expected success): %v", err)
	}
	// Per REAPI spec: for an uncompressed upload, committed_size should be the
	// full size of the blob when another client already completed the upload.
	if got, want := respA.CommittedSize, d.SizeBytes; got != want {
		t.Errorf("Stream A: CommittedSize = %d, want %d", got, want)
	}
}

// TestWriteWrongDigest verifies that uploading data whose content does not
// match the declared digest results in an INVALID_ARGUMENT error per the REAPI
// spec.
func TestWriteWrongDigest(t *testing.T) {
	ctx := t.Context()
	client, _ := setupTest(ctx, t, server.Config{})

	// Create two blobs of the same size but with different content,
	// so only the hash differs (not the size).
	blobData := bytes.Repeat([]byte("a"), 100)
	wrongData := bytes.Repeat([]byte("b"), 100)
	wrongDigest := digest.SHA256.FromBytes(wrongData)

	// Upload blobData but claim it has wrongDigest's hash.
	uploadID := uuid.New()
	resourceName := fmt.Sprintf("test-instance/uploads/%s/blobs/%s/%d", uploadID, wrongDigest.Hash, wrongDigest.SizeBytes)
	stream, err := client.Write(ctx)
	if err != nil {
		t.Fatalf("Failed to create Write stream: %v", err)
	}
	if err := stream.Send(&bspb.WriteRequest{
		ResourceName: resourceName,
		WriteOffset:  0,
		FinishWrite:  true,
		Data:         blobData,
	}); err != nil {
		t.Fatalf("Failed to send data: %v", err)
	}
	_, err = stream.CloseAndRecv()
	if err == nil {
		t.Fatal("Expected INVALID_ARGUMENT error, got nil")
	}
	// Per REAPI spec: if the digest does not match, an INVALID_ARGUMENT error is returned.
	if got, want := status.Code(err), codes.InvalidArgument; got != want {
		t.Errorf("Error code = %v, want %v (error: %v)", got, want, err)
	}
}

// TestBatchOperations exercises FindMissingBlobs, BatchUpdateBlobs, and
// BatchReadBlobs in sequence, verifying that blobs can be uploaded, discovered,
// and read back correctly, and that missing blobs are reported as NOT_FOUND.
func TestBatchOperations(t *testing.T) {
	ctx := t.Context()
	_, casClient := setupTest(ctx, t, server.Config{MaxBatchTotalSizeBytes: 3000})

	// Create some blobs
	blobs, digests := randomBlobs(t, 1000, 4)

	// 1. Test FindMissingBlobs - all should be missing
	missingResp, err := casClient.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{
		BlobDigests: digests,
	})
	if err != nil {
		t.Fatalf("FindMissingBlobs failed: %v", err)
	}
	if got, want := len(missingResp.MissingBlobDigests), len(digests); got != want {
		t.Errorf("Got %d missing blobs, want %d", got, want)
	}

	// 2. Test BatchUpdateBlobs - upload all four (this should fail due to batch size limit)
	_, err = casClient.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{
		Requests: []*repb.BatchUpdateBlobsRequest_Request{
			{Digest: digests[0], Data: blobs[0]},
			{Digest: digests[1], Data: blobs[1]},
			{Digest: digests[2], Data: blobs[2]},
			{Digest: digests[3], Data: blobs[3]},
		},
		DigestFunction: repb.DigestFunction_SHA256,
	})
	if err == nil {
		t.Fatalf("BatchUpdateBlobs succeeded, wanted INVALID_ARGUMENT")
	}
	if got, want := status.Code(err), codes.InvalidArgument; got != want {
		t.Errorf("Error code = %v, want %v (error: %v)", got, want, err)
	}

	// 2b. Test BatchUpdateBlobs - upload the first three (this should succeed)
	updateResp, err := casClient.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{
		Requests: []*repb.BatchUpdateBlobsRequest_Request{
			{Digest: digests[0], Data: blobs[0]},
			{Digest: digests[1], Data: blobs[1]},
			{Digest: digests[2], Data: blobs[2]},
		},
		DigestFunction: repb.DigestFunction_SHA256,
	})
	if err != nil {
		t.Fatalf("BatchUpdateBlobs failed: %v", err)
	}
	for _, r := range updateResp.Responses {
		if r.Status.Code != 0 {
			t.Errorf("BatchUpdateBlobs response error for %s: %v", r.Digest.Hash, r.Status)
		}
	}

	// 3. Test FindMissingBlobs again - only the fourth should be missing
	missingResp, err = casClient.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{
		BlobDigests: digests,
	})
	if err != nil {
		t.Fatalf("FindMissingBlobs failed: %v", err)
	}
	if got, want := len(missingResp.MissingBlobDigests), 1; got != want {
		t.Errorf("Got %d missing blobs, want %d", got, want)
	}
	if got, want := missingResp.MissingBlobDigests[0].Hash, digests[3].Hash; got != want {
		t.Errorf("Hash of missing blob is %v, want %v", got, want)
	}

	// 4. Test BatchReadBlobs - read all four (this should fail due to batch size limit)
	_, err = casClient.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{
		Digests: digests,
	})
	if err == nil {
		t.Fatalf("BatchReadBlobs succeeded, wanted INVALID_ARGUMENT")
	}
	if got, want := status.Code(err), codes.InvalidArgument; got != want {
		t.Errorf("Error code = %v, want %v (error: %v)", got, want, err)
	}

	// 4b. Test BatchReadBlobs - read the first two and the last one (this should succeed)
	readResp, err := casClient.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{
		Digests: []*repb.Digest{digests[0], digests[1], digests[3]},
	})
	if err != nil {
		t.Fatalf("BatchReadBlobs failed: %v", err)
	}
	if got, want := len(readResp.Responses), 3; got != want {
		t.Fatalf("Got %d responses, want %d", got, want)
	}
	for i, r := range readResp.Responses {
		if i < 2 {
			if got, want := codes.Code(r.Status.Code), codes.OK; got != want {
				t.Errorf("Response code for blob %d got %v, want %v", i, got, want)
			}
			if got, want := r.Data, blobs[i]; !bytes.Equal(got, want) {
				t.Errorf("Data for blob %d does not match uploaded data", i)
			}
		} else {
			if got, want := codes.Code(r.Status.Code), codes.NotFound; got != want {
				t.Errorf("Response code for blob %d got %v, want %v", i, got, want)
			}
		}
	}
}

// TestReadWrongSizeIsNotFound checks that reads of a stored blob's hash with
// another size report the blob as missing.
func TestReadWrongSizeIsNotFound(t *testing.T) {
	ctx := t.Context()
	bsClient, casClient := setupTest(ctx, t, server.Config{})

	// Store a blob.
	blobs, digests := randomBlobs(t, 100, 1)
	resp, err := casClient.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{
		Requests: []*repb.BatchUpdateBlobsRequest_Request{{Digest: digests[0], Data: blobs[0]}},
	})
	if err != nil {
		t.Fatalf("BatchUpdateBlobs: %v", err)
	}
	if got, want := codes.Code(resp.Responses[0].Status.Code), codes.OK; got != want {
		t.Fatalf("BatchUpdateBlobs status = %v, want %v", got, want)
	}

	for _, size := range []int64{99, 101} {
		wrong := &repb.Digest{Hash: digests[0].Hash, SizeBytes: size}

		// Read it with ByteStream.
		stream, err := bsClient.Read(ctx, &bspb.ReadRequest{
			ResourceName: fmt.Sprintf("test-instance/blobs/%s/%d", wrong.Hash, wrong.SizeBytes),
		})
		if err == nil {
			_, err = stream.Recv()
		}
		if got, want := status.Code(err), codes.NotFound; got != want {
			t.Errorf("Read of size %d: code = %v, want %v (error: %v)", size, got, want, err)
		}

		// Read it with BatchReadBlobs.
		readResp, err := casClient.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{
			Digests: []*repb.Digest{wrong},
		})
		if err != nil {
			t.Fatalf("BatchReadBlobs: %v", err)
		}
		if got, want := codes.Code(readResp.Responses[0].Status.Code), codes.NotFound; got != want {
			t.Errorf("BatchReadBlobs of size %d: code = %v, want %v", size, got, want)
		}
	}
}

// TestBatchOperationsZstd verifies BatchUpdateBlobs and BatchReadBlobs with
// zstd compression, and that BatchReadBlobs compresses only from
// minBatchReadCompressSize on.
func TestBatchOperationsZstd(t *testing.T) {
	ctx := t.Context()
	_, casClient := setupTest(ctx, t, server.Config{})

	// Create a blob just below the compression threshold and one at it.
	small, smallDigest := randomBlob(t, minBatchReadCompressSize-1)
	large, largeDigest := randomBlob(t, minBatchReadCompressSize)
	blobs := [][]byte{small, large}
	digests := []*repb.Digest{smallDigest, largeDigest}
	wantCompressors := []repb.Compressor_Value{repb.Compressor_IDENTITY, repb.Compressor_ZSTD}

	// 1. Test BatchUpdateBlobs with zstd
	updateResp, err := casClient.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{
		Requests: []*repb.BatchUpdateBlobsRequest_Request{{
			Digest:     digests[0],
			Data:       encoder.EncodeAll(blobs[0], nil),
			Compressor: repb.Compressor_ZSTD,
		}, {
			Digest:     digests[1],
			Data:       encoder.EncodeAll(blobs[1], nil),
			Compressor: repb.Compressor_ZSTD,
		}},
		DigestFunction: repb.DigestFunction_SHA256,
	})
	if err != nil {
		t.Fatalf("BatchUpdateBlobs failed: %v", err)
	}
	for _, r := range updateResp.Responses {
		if r.Status.Code != 0 {
			t.Errorf("BatchUpdateBlobs response error for %s: %v", r.Digest.Hash, r.Status)
		}
	}

	// 2. Test BatchReadBlobs with zstd requested
	readResp, err := casClient.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{
		Digests:               digests,
		AcceptableCompressors: []repb.Compressor_Value{repb.Compressor_ZSTD},
	})
	if err != nil {
		t.Fatalf("BatchReadBlobs failed: %v", err)
	}
	if got, want := len(readResp.Responses), 2; got != want {
		t.Fatalf("Got %d responses, want %d", got, want)
	}

	for i, r := range readResp.Responses {
		if got, want := codes.Code(r.Status.Code), codes.OK; got != want {
			t.Errorf("Response code for blob %d got %v, want %v", i, got, want)
		}

		// Check compressor field
		if got, want := r.Compressor, wantCompressors[i]; got != want {
			t.Errorf("Compressor for blob %d got %v, want %v", i, got, want)
		}

		// Decompress and verify data
		decompressed := r.Data
		if r.Compressor == repb.Compressor_ZSTD {
			decompressed, err = decoder.DecodeAll(r.Data, nil)
			if err != nil {
				t.Errorf("Failed to decompress blob %d: %v", i, err)
			}
		}
		if got, want := decompressed, blobs[i]; !bytes.Equal(got, want) {
			t.Errorf("Data for blob %d got %v, want %v", i, got, want)
		}
	}
}

// TestBatchOperationsBlobsLargeBlobs verifies that large blobs can be uploaded
// and read back correctly after configuring a large enough MaxBatchTotalSizeBytes.
// It also checks the error codes returned when going over the limit.
func TestBatchOperationsBlobsLargeBlobs(t *testing.T) {
	ctx := t.Context()
	const limit = 10 * 1024 * 1024 // 10 MB
	_, casClient := setupTest(ctx, t, server.Config{MaxBatchTotalSizeBytes: limit})

	// Upload a single large blob exactly at the size limit.
	blobData, d := randomBlob(t, limit)
	_, err := casClient.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{
		Requests: []*repb.BatchUpdateBlobsRequest_Request{{
			Digest: d,
			Data:   blobData,
		}},
		DigestFunction: repb.DigestFunction_SHA256,
	})
	if err != nil {
		t.Fatalf("Failed to upload blob: %v", err)
	}

	// Cross-check: The upload should fail if we exceed the size limit by even
	// a single byte.
	tooLargeBlobData := append(blobData, 0)
	_, err = casClient.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{
		Requests: []*repb.BatchUpdateBlobsRequest_Request{{
			Digest: digest.SHA256.FromBytes(tooLargeBlobData).Proto(),
			Data:   tooLargeBlobData,
		}},
		DigestFunction: repb.DigestFunction_SHA256,
	})
	if err == nil {
		t.Fatalf("Expected upload to fail due to size limit, but it succeeded")
	}
	if got, want := status.Code(err), codes.InvalidArgument; got != want {
		t.Errorf("Error code = %v, want %v (error: %v)", got, want, err)
	}

	// Verify that we can download our successfully stored blob again.
	readResp, err := casClient.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{
		Digests: []*repb.Digest{d},
	})
	if err != nil {
		t.Fatalf("Failed to read blob: %v", err)
	}
	if got, want := len(readResp.Responses), 1; got != want {
		t.Fatalf("Got %d responses, want %d", got, want)
	}
	if got, want := readResp.Responses[0].Status.Code, int32(codes.OK); got != want {
		t.Errorf("Read blob status = %v, want %v", got, want)
	}
	if got, want := readResp.Responses[0].Data, blobData; !bytes.Equal(got, want) {
		t.Errorf("Data for blob does not match uploaded data")
	}
}

// TestBatchBlobsRejectsNilDigest verifies that BatchUpdateBlobs and
// BatchReadBlobs reject a blob without a digest when the batch size is
// limited, which makes them add up the blobs' sizes first. BatchUpdateBlobs
// fails that blob's response with InvalidArgument, and BatchReadBlobs fails
// the call with InvalidArgument.
func TestBatchBlobsRejectsNilDigest(t *testing.T) {
	// Start a server with a batch size limit, and create a service with the
	// same limit to call directly. BatchUpdateBlobs goes over gRPC, because
	// a client can omit a blob's digest on the wire. gRPC decodes a nil
	// element of BatchReadBlobs' digest list as an empty digest, so only an
	// in-process caller can pass one.
	cfg := server.Config{MaxBatchTotalSizeBytes: 3000}
	_, client := setupTest(t.Context(), t, cfg)
	cas, err := NewWithOpts(t.Context(), t.TempDir(), Options{})
	if err != nil {
		t.Fatalf("NewWithOpts: %v", err)
	}
	s := &Service{cas: cas, config: cfg}

	// Call each method with a blob that has no digest and check the code.
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{
			name: "batch_update_blobs",
			call: func() error {
				resp, err := client.BatchUpdateBlobs(t.Context(), &repb.BatchUpdateBlobsRequest{
					Requests:       []*repb.BatchUpdateBlobsRequest_Request{{Data: []byte("no digest")}},
					DigestFunction: repb.DigestFunction_SHA256,
				})
				if err != nil {
					// Drop the status (%v), so that a call-level
					// InvalidArgument doesn't pass for a per-blob one.
					return fmt.Errorf("call failed: %v", err)
				}
				if got, want := len(resp.Responses), 1; got != want {
					return fmt.Errorf("got %d responses, want %d", got, want)
				}
				return status.ErrorProto(resp.Responses[0].Status)
			},
		},
		{
			name: "batch_read_blobs",
			call: func() error {
				_, err := s.BatchReadBlobs(t.Context(), &repb.BatchReadBlobsRequest{
					Digests:        []*repb.Digest{nil},
					DigestFunction: repb.DigestFunction_SHA256,
				})
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, want := status.Code(tc.call()), codes.InvalidArgument; got != want {
				t.Errorf("status code = %v, want %v", got, want)
			}
		})
	}
}

// marshalDir encodes d in the wire format that the CAS stores Directory
// messages in.
func marshalDir(t *testing.T, d *repb.Directory) []byte {
	t.Helper()
	b, err := proto.Marshal(d)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	return b
}

// putBlob uploads data to the CAS with BatchUpdateBlobs and returns its
// SHA-256 digest.
func putBlob(ctx context.Context, t *testing.T, casClient repb.ContentAddressableStorageClient, data []byte) *repb.Digest {
	t.Helper()

	// Upload the blob.
	d := digest.SHA256.FromBytes(data).Proto()
	resp, err := casClient.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{
		Requests: []*repb.BatchUpdateBlobsRequest_Request{{Digest: d, Data: data}},
	})
	if err != nil {
		t.Fatalf("BatchUpdateBlobs: %v", err)
	}

	// Check that the CAS stored it.
	if got, want := codes.Code(resp.Responses[0].Status.Code), codes.OK; got != want {
		t.Fatalf("BatchUpdateBlobs status = %v, want %v", got, want)
	}
	return d
}

// getTree reads the whole GetTree stream for root and returns the directories
// of all responses in order, or the error that ended the stream.
func getTree(ctx context.Context, t *testing.T, casClient repb.ContentAddressableStorageClient, root *repb.Digest) ([]*repb.Directory, error) {
	t.Helper()
	resps, err := getTreeResponses(ctx, t, casClient, &repb.GetTreeRequest{RootDigest: root})
	return getTreeDirs(resps), err
}

// getTreeResponses reads the whole GetTree stream for request and returns its
// responses in order, or the error that ended the stream and the responses
// before it.
func getTreeResponses(ctx context.Context, t *testing.T, casClient repb.ContentAddressableStorageClient, request *repb.GetTreeRequest) ([]*repb.GetTreeResponse, error) {
	t.Helper()

	// Start the stream.
	stream, err := casClient.GetTree(ctx, request)
	if err != nil {
		return nil, err
	}

	// Collect every response until the stream ends.
	var resps []*repb.GetTreeResponse
	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return resps, nil
		}
		if err != nil {
			return resps, err
		}
		resps = append(resps, resp)
	}
}

// getTreeDirs returns the directories of resps in order.
func getTreeDirs(resps []*repb.GetTreeResponse) []*repb.Directory {
	var dirs []*repb.Directory
	for _, resp := range resps {
		dirs = append(dirs, resp.Directories...)
	}
	return dirs
}

// TestGetTreeMissingDescendants verifies that GetTree fails with
// FailedPrecondition and a MISSING violation for each missing Directory that
// the present part of the tree refers to, and sends no directories.
func TestGetTreeMissingDescendants(t *testing.T) {
	// Start a CAS server.
	ctx := t.Context()
	_, casClient := setupTest(ctx, t, server.Config{})

	// Upload root -> {kept -> {gone, leaf}, lost -> {orphan}}, where gone and
	// lost are missing. orphan is missing too, but only lost refers to it.
	fileDigest := digest.SHA256.FromBytes([]byte("file")).Proto()
	orphan := &repb.Directory{Files: []*repb.FileNode{{Name: "orphan.txt", Digest: fileDigest}}}
	lost := &repb.Directory{Directories: []*repb.DirectoryNode{{Name: "orphan", Digest: digest.SHA256.FromBytes(marshalDir(t, orphan)).Proto()}}}
	leaf := &repb.Directory{Files: []*repb.FileNode{{Name: "leaf.txt", Digest: fileDigest}}}
	gone := digest.SHA256.FromBytes([]byte("never uploaded"))
	kept := &repb.Directory{Directories: []*repb.DirectoryNode{
		{Name: "gone", Digest: gone.Proto()},
		{Name: "leaf", Digest: putBlob(ctx, t, casClient, marshalDir(t, leaf))},
	}}
	lostDigest := digest.SHA256.FromBytes(marshalDir(t, lost))
	root := &repb.Directory{Directories: []*repb.DirectoryNode{
		{Name: "kept", Digest: putBlob(ctx, t, casClient, marshalDir(t, kept))},
		{Name: "lost", Digest: lostDigest.Proto()},
	}}
	rootDigest := putBlob(ctx, t, casClient, marshalDir(t, root))

	// Fetch the tree and check that the call fails without directories.
	dirs, err := getTree(ctx, t, casClient, rootDigest)
	if got, want := status.Code(err), codes.FailedPrecondition; got != want {
		t.Fatalf("GetTree: status code = %v, want %v (err: %v)", got, want, err)
	}
	if len(dirs) != 0 {
		t.Errorf("GetTree sent %d directories before failing, want none", len(dirs))
	}

	// Check that the violations name exactly gone and lost.
	var got []string
	for _, detail := range status.Convert(err).Details() {
		pf, ok := detail.(*errdetails.PreconditionFailure)
		if !ok {
			continue
		}
		for _, v := range pf.GetViolations() {
			if v.GetType() != "MISSING" {
				t.Errorf("violation type = %q, want MISSING", v.GetType())
			}
			got = append(got, v.GetSubject())
		}
	}
	want := []string{
		fmt.Sprintf("blobs/%s/%d", gone.Hash, gone.SizeBytes),
		fmt.Sprintf("blobs/%s/%d", lostDigest.Hash, lostDigest.SizeBytes),
	}
	if diff := cmp.Diff(want, got, cmpopts.SortSlices(func(a, b string) bool { return a < b })); diff != "" {
		t.Errorf("MISSING subjects mismatch (-want +got):\n%s", diff)
	}
}

// TestGetTreeRootMissing verifies that GetTree fails with NotFound when the
// root Directory is not in the CAS.
func TestGetTreeRootMissing(t *testing.T) {
	// Start a CAS server.
	ctx := t.Context()
	_, casClient := setupTest(ctx, t, server.Config{})

	// Fetch a tree whose root was never uploaded.
	_, err := getTree(ctx, t, casClient, digest.SHA256.FromBytes([]byte("never uploaded")).Proto())
	if got, want := status.Code(err), codes.NotFound; got != want {
		t.Errorf("GetTree: status code = %v, want %v (err: %v)", got, want, err)
	}
}

// TestGetTreeMalformedDirectory verifies that GetTree fails with
// InvalidArgument, rather than omitting the Directory, when the root or a
// descendant is in the CAS but doesn't parse as a Directory message, or has a
// FileNode or DirectoryNode whose digest is missing or malformed.
func TestGetTreeMalformedDirectory(t *testing.T) {
	// notADirectory never parses: its first byte, 'n', is a field tag with
	// the undefined wire type 6.
	notADirectory := []byte("not a Directory")
	fileWithoutDigest := &repb.Directory{Files: []*repb.FileNode{{Name: "f"}}}
	dirWithoutDigest := &repb.Directory{Directories: []*repb.DirectoryNode{{Name: "d"}}}
	fileWithShortHash := &repb.Directory{Files: []*repb.FileNode{{Name: "f", Digest: &repb.Digest{Hash: "abc", SizeBytes: 3}}}}
	dirWithNegativeSize := &repb.Directory{Directories: []*repb.DirectoryNode{{Name: "d", Digest: &repb.Digest{Hash: digest.SHA256.Empty().Hash, SizeBytes: -1}}}}

	for _, tc := range []struct {
		name string
		// bad is the malformed blob.
		bad []byte
		// descendant puts bad below a valid root instead of making it the
		// root.
		descendant bool
	}{
		{name: "root_not_a_directory", bad: notADirectory},
		{name: "descendant_not_a_directory", bad: notADirectory, descendant: true},
		{name: "root_file_without_digest", bad: marshalDir(t, fileWithoutDigest)},
		{name: "descendant_directory_without_digest", bad: marshalDir(t, dirWithoutDigest), descendant: true},
		{name: "root_file_with_malformed_digest", bad: marshalDir(t, fileWithShortHash)},
		{name: "descendant_directory_with_malformed_digest", bad: marshalDir(t, dirWithNegativeSize), descendant: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Start a CAS server and upload the malformed blob, and a root
			// that lists it as subdirectory "bad" if it is a descendant.
			ctx := t.Context()
			_, casClient := setupTest(ctx, t, server.Config{})
			root := putBlob(ctx, t, casClient, tc.bad)
			if tc.descendant {
				root = putBlob(ctx, t, casClient, marshalDir(t, &repb.Directory{
					Directories: []*repb.DirectoryNode{{Name: "bad", Digest: root}},
				}))
			}

			// Fetch the tree and check that the call fails.
			dirs, err := getTree(ctx, t, casClient, root)
			if got, want := status.Code(err), codes.InvalidArgument; got != want {
				t.Errorf("GetTree returned %d directories and status code %v, want %v (err: %v)", len(dirs), got, want, err)
			}
		})
	}
}

// TestGetTreeUnreadableDirectory verifies that GetTree fails with Internal,
// rather than omitting the Directory or blaming the request, when reading the
// root or a descendant from the CAS fails.
func TestGetTreeUnreadableDirectory(t *testing.T) {
	for _, tc := range []struct {
		name string
		// descendant puts the unreadable blob below a valid root instead of
		// making it the root.
		descendant bool
	}{
		{name: "root"},
		{name: "descendant", descendant: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Start a CAS server, and put a directory where the CAS expects
			// the file of a blob, which makes reading the blob fail with an
			// I/O error.
			ctx := t.Context()
			cas := newCAS(t)
			_, casClient := dialSimulateClients(t, startTestServer(t, cas, server.Config{}), server.Config{})
			unreadable := digest.SHA256.FromBytes([]byte("unreadable"))
			if err := os.MkdirAll(cas.Path(digest.SHA256, unreadable), 0o755); err != nil {
				t.Fatalf("os.MkdirAll: %v", err)
			}

			// Upload a root that lists the blob as subdirectory "bad" if it
			// is a descendant.
			root := unreadable.Proto()
			if tc.descendant {
				root = putBlob(ctx, t, casClient, marshalDir(t, &repb.Directory{
					Directories: []*repb.DirectoryNode{{Name: "bad", Digest: root}},
				}))
			}

			// Fetch the tree and check that the call fails.
			dirs, err := getTree(ctx, t, casClient, root)
			if got, want := status.Code(err), codes.Internal; got != want {
				t.Errorf("GetTree returned %d directories and status code %v, want %v (err: %v)", len(dirs), got, want, err)
			}
		})
	}
}

// fanOutRoot returns a Directory that references children as dir0, dir1, and
// so on.
func fanOutRoot(t *testing.T, children []*repb.Directory) *repb.Directory {
	t.Helper()
	root := &repb.Directory{}
	for i, child := range children {
		root.Directories = append(root.Directories, &repb.DirectoryNode{
			Name:   fmt.Sprintf("dir%d", i),
			Digest: digest.SHA256.FromBytes(marshalDir(t, child)).Proto(),
		})
	}
	return root
}

// putFanOut uploads children and the fanOutRoot that references them, and
// returns the root's digest and the tree's directories in breadth-first order.
func putFanOut(ctx context.Context, t *testing.T, casClient repb.ContentAddressableStorageClient, children ...*repb.Directory) (*repb.Digest, []*repb.Directory) {
	t.Helper()
	for _, child := range children {
		putBlob(ctx, t, casClient, marshalDir(t, child))
	}
	root := fanOutRoot(t, children)
	return putBlob(ctx, t, casClient, marshalDir(t, root)), append([]*repb.Directory{root}, children...)
}

// putSmallTree uploads a tree of five directories whose breadth-first and
// depth-first orders differ, and returns the root's digest and the
// directories in breadth-first order.
func putSmallTree(ctx context.Context, t *testing.T, casClient repb.ContentAddressableStorageClient) (*repb.Digest, []*repb.Directory) {
	t.Helper()

	// Upload two directories that each hold a different leaf directory.
	_, a := putFanOut(ctx, t, casClient, &repb.Directory{Files: []*repb.FileNode{emptyFile("a")}})
	_, b := putFanOut(ctx, t, casClient, &repb.Directory{Files: []*repb.FileNode{emptyFile("b")}})

	// Upload the root that holds both.
	root, dirs := putFanOut(ctx, t, casClient, a[0], b[0])
	return root, append(dirs, a[1], b[1])
}

// sizedDir returns a Directory that holds one file whose name is size copies
// of c, so that its encoding is less than 100 bytes longer than size.
func sizedDir(c byte, size int) *repb.Directory {
	return &repb.Directory{Files: []*repb.FileNode{emptyFile(strings.Repeat(string(c), size))}}
}

// emptyFile returns a FileNode named name for the empty SHA-256 blob.
func emptyFile(name string) *repb.FileNode {
	return &repb.FileNode{Name: name, Digest: digest.SHA256.Empty().Proto()}
}

// getTreePageLens returns the number of directories in each of resps.
func getTreePageLens(resps []*repb.GetTreeResponse) []int {
	lens := make([]int, len(resps))
	for i, resp := range resps {
		lens[i] = len(resp.Directories)
	}
	return lens
}

// checkTreeDirs reports an error unless got and want hold equal directories in
// the same order. It reports only their counts, as a diff of directories
// that are megabytes in size is useless.
func checkTreeDirs(t *testing.T, got, want []*repb.Directory) {
	t.Helper()
	equal := func(a, b *repb.Directory) bool { return proto.Equal(a, b) }
	if !slices.EqualFunc(got, want, equal) {
		t.Errorf("GetTree returned %d directories, want the %d directories of the tree in breadth-first order", len(got), len(want))
	}
}

// checkPageTokens reports an error unless every response in resps but the last
// has a next_page_token.
func checkPageTokens(t *testing.T, resps []*repb.GetTreeResponse) {
	t.Helper()
	for i, resp := range resps {
		if got, want := resp.NextPageToken != "", i < len(resps)-1; got != want {
			t.Errorf("response %d of %d: next_page_token = %q, want it set on all but the last response", i+1, len(resps), resp.NextPageToken)
		}
	}
}

// TestGetTreeSingleResponse verifies that GetTree sends a small tree in one
// response without a next_page_token.
func TestGetTreeSingleResponse(t *testing.T) {
	// Start a CAS server and upload a small tree.
	ctx := t.Context()
	_, casClient := setupTest(ctx, t, server.Config{})
	root, dirs := putSmallTree(ctx, t, casClient)

	// Fetch the tree.
	resps, err := getTreeResponses(ctx, t, casClient, &repb.GetTreeRequest{RootDigest: root})
	if err != nil {
		t.Fatalf("GetTree: %v", err)
	}

	// Check that one response holds all of it.
	if got, want := len(resps), 1; got != want {
		t.Fatalf("got %d responses, want %d", got, want)
	}
	checkTreeDirs(t, getTreeDirs(resps), dirs)
	checkPageTokens(t, resps)
}

// TestGetTreePageSize verifies that GetTree splits the tree into pages of
// page_size directories, in breadth-first order.
func TestGetTreePageSize(t *testing.T) {
	// Start a CAS server and upload a small tree.
	ctx := t.Context()
	_, casClient := setupTest(ctx, t, server.Config{})
	root, dirs := putSmallTree(ctx, t, casClient)

	// Fetch the tree in pages of two directories.
	resps, err := getTreeResponses(ctx, t, casClient, &repb.GetTreeRequest{RootDigest: root, PageSize: 2})
	if err != nil {
		t.Fatalf("GetTree: %v", err)
	}

	// Check the page boundaries and that the pages hold the whole tree.
	if got, want := getTreePageLens(resps), []int{2, 2, 1}; !slices.Equal(got, want) {
		t.Errorf("directories per response = %v, want %v", got, want)
	}
	checkTreeDirs(t, getTreeDirs(resps), dirs)
	checkPageTokens(t, resps)
}

// TestGetTreeByteBudget verifies that GetTree splits a tree that is larger
// than a gRPC client accepts in one message into responses of at most
// getTreeMaxResponseBytes.
func TestGetTreeByteBudget(t *testing.T) {
	// Start a CAS server and upload a tree of about 5 MiB.
	ctx := t.Context()
	_, casClient := setupTest(ctx, t, server.Config{})
	var children []*repb.Directory
	for c := range byte(5) {
		children = append(children, sizedDir('a'+c, 1<<20))
	}
	root, dirs := putFanOut(ctx, t, casClient, children...)

	// Fetch it and check that every response with more than one directory
	// fits in the budget.
	resps, err := getTreeResponses(ctx, t, casClient, &repb.GetTreeRequest{RootDigest: root})
	if err != nil {
		t.Fatalf("GetTree: %v", err)
	}
	for i, resp := range resps {
		size := proto.Size(&repb.GetTreeResponse{Directories: resp.Directories})
		if len(resp.Directories) > 1 && size > getTreeMaxResponseBytes {
			t.Errorf("response %d holds %d bytes of directories, want at most %d", i+1, size, getTreeMaxResponseBytes)
		}
	}
	checkTreeDirs(t, getTreeDirs(resps), dirs)
	checkPageTokens(t, resps)
}

// TestGetTreeByteBudgetCountsFraming verifies that GetTree charges each
// Directory's field tag and length prefix in the response to
// getTreeMaxResponseBytes, not only its encoded size: directories whose
// encoded sizes add up to exactly the budget don't fit in one response.
func TestGetTreeByteBudgetCountsFraming(t *testing.T) {
	// Size three children so that their encoded sizes and the root's add up
	// to exactly getTreeMaxResponseBytes. Shrinking the last child by a few
	// bytes keeps the encoded length of its digest, and with it the root's
	// size.
	children := []*repb.Directory{sizedDir('a', 1<<20), sizedDir('b', 1<<20), sizedDir('c', 1<<20)}
	treeSize := func() int {
		size := proto.Size(fanOutRoot(t, children))
		for _, child := range children {
			size += proto.Size(child)
		}
		return size
	}
	children[2] = sizedDir('c', 1<<20-(treeSize()-getTreeMaxResponseBytes))
	if got, want := treeSize(), getTreeMaxResponseBytes; got != want {
		t.Fatalf("encoded size of the tree = %d, want %d", got, want)
	}

	// Start a CAS server and upload the tree.
	ctx := t.Context()
	_, casClient := setupTest(ctx, t, server.Config{})
	root, dirs := putFanOut(ctx, t, casClient, children...)

	// Fetch it and check that the last child goes out in a response of its
	// own.
	resps, err := getTreeResponses(ctx, t, casClient, &repb.GetTreeRequest{RootDigest: root})
	if err != nil {
		t.Fatalf("GetTree: %v", err)
	}
	if got, want := getTreePageLens(resps), []int{3, 1}; !slices.Equal(got, want) {
		t.Errorf("directories per response = %v, want %v", got, want)
	}
	checkTreeDirs(t, getTreeDirs(resps), dirs)
	checkPageTokens(t, resps)
}

// TestGetTreeOversizeDirectory verifies that GetTree sends a Directory larger
// than getTreeMaxResponseBytes in a response of its own.
func TestGetTreeOversizeDirectory(t *testing.T) {
	// Start a CAS server and upload a tree with a Directory between the budget
	// and the 4 MiB that the client accepts.
	ctx := t.Context()
	_, casClient := setupTest(ctx, t, server.Config{})
	root, dirs := putFanOut(ctx, t, casClient,
		sizedDir('a', 1),
		sizedDir('b', getTreeMaxResponseBytes+(1<<19)),
		sizedDir('c', 1),
	)

	// Fetch it and check that the big Directory has a response to itself.
	resps, err := getTreeResponses(ctx, t, casClient, &repb.GetTreeRequest{RootDigest: root})
	if err != nil {
		t.Fatalf("GetTree: %v", err)
	}
	if got, want := getTreePageLens(resps), []int{2, 1, 1}; !slices.Equal(got, want) {
		t.Errorf("directories per response = %v, want %v", got, want)
	}
	checkTreeDirs(t, getTreeDirs(resps), dirs)
	checkPageTokens(t, resps)
}

// TestGetTreeResumeWithPageToken verifies that a client can resume an
// interrupted GetTree stream by passing the last next_page_token it received
// as page_token.
func TestGetTreeResumeWithPageToken(t *testing.T) {
	// Start a CAS server and upload a small tree.
	ctx := t.Context()
	_, casClient := setupTest(ctx, t, server.Config{})
	root, dirs := putSmallTree(ctx, t, casClient)

	// Read the first response, then abandon the stream.
	firstCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := casClient.GetTree(firstCtx, &repb.GetTreeRequest{RootDigest: root, PageSize: 2})
	if err != nil {
		t.Fatalf("GetTree: %v", err)
	}
	first, err := stream.Recv()
	if err != nil {
		t.Fatalf("GetTree: Recv: %v", err)
	}
	cancel()
	if first.NextPageToken == "" {
		t.Fatalf("first response has no next_page_token")
	}

	// Resume from its next_page_token and read the rest.
	rest, err := getTreeResponses(ctx, t, casClient, &repb.GetTreeRequest{RootDigest: root, PageSize: 2, PageToken: first.NextPageToken})
	if err != nil {
		t.Fatalf("GetTree: %v", err)
	}

	// Check that both streams together delivered the whole tree.
	checkTreeDirs(t, getTreeDirs(append([]*repb.GetTreeResponse{first}, rest...)), dirs)
}

// TestGetTreeInvalidPageToken verifies that GetTree rejects a page_token that
// isn't an index into the tree with InvalidArgument.
func TestGetTreeInvalidPageToken(t *testing.T) {
	// Start a CAS server and upload a small tree.
	ctx := t.Context()
	_, casClient := setupTest(ctx, t, server.Config{})
	root, dirs := putSmallTree(ctx, t, casClient)

	// Fetch the tree with each page_token and check the error.
	for _, tc := range []struct {
		name  string
		token string
	}{
		{name: "not_a_number", token: "not-a-number"},
		{name: "negative", token: "-1"},
		{name: "end_of_tree", token: strconv.Itoa(len(dirs))},
		{name: "past_end_of_tree", token: strconv.Itoa(len(dirs) + 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := getTreeResponses(ctx, t, casClient, &repb.GetTreeRequest{RootDigest: root, PageToken: tc.token})
			if got, want := status.Code(err), codes.InvalidArgument; got != want {
				t.Errorf("GetTree: status code = %s, want %s (err: %v)", got, want, err)
			}
		})
	}
}

// TestGetTreeNegativePageSize verifies that GetTree rejects a negative
// page_size with InvalidArgument.
func TestGetTreeNegativePageSize(t *testing.T) {
	ctx := t.Context()
	_, casClient := setupTest(ctx, t, server.Config{})
	root, _ := putSmallTree(ctx, t, casClient)

	_, err := getTreeResponses(ctx, t, casClient, &repb.GetTreeRequest{RootDigest: root, PageSize: -1})
	if got, want := status.Code(err), codes.InvalidArgument; got != want {
		t.Errorf("GetTree: status code = %s, want %s (err: %v)", got, want, err)
	}
}

// TestBatchUpdateBlobs_PerBlobFailure verifies that BatchUpdateBlobs reports a
// blob that it can't store in that blob's response, and stores the other blobs
// of the batch.
func TestBatchUpdateBlobs_PerBlobFailure(t *testing.T) {
	// Start a CAS server.
	ctx := t.Context()
	_, casClient := setupTest(ctx, t, server.Config{})

	// Upload a batch with each kind of failing blob.
	for _, tc := range []struct {
		name string
		// bad returns the request for the blob that fails.
		bad func(t *testing.T) *repb.BatchUpdateBlobsRequest_Request
	}{
		{
			name: "digest_mismatch",
			bad: func(t *testing.T) *repb.BatchUpdateBlobsRequest_Request {
				data, _ := randomBlob(t, 100)
				_, otherDigest := randomBlob(t, 100)
				return &repb.BatchUpdateBlobsRequest_Request{Digest: otherDigest, Data: data}
			},
		},
		{
			name: "corrupt_zstd",
			bad: func(t *testing.T) *repb.BatchUpdateBlobsRequest_Request {
				// Claim the digest of the uncompressed data, so that only
				// the decompression of the truncated frame fails.
				data, d := randomBlob(t, 100)
				compressed := encoder.EncodeAll(data, nil)
				return &repb.BatchUpdateBlobsRequest_Request{Digest: d, Data: compressed[:len(compressed)/2], Compressor: repb.Compressor_ZSTD}
			},
		},
		{
			name: "zstd_larger_than_digest",
			bad: func(t *testing.T) *repb.BatchUpdateBlobsRequest_Request {
				// Claim the digest of a prefix of the data.
				data := make([]byte, 1<<20)
				return &repb.BatchUpdateBlobsRequest_Request{Digest: digest.SHA256.FromBytes(data[:100]).Proto(), Data: encoder.EncodeAll(data, nil), Compressor: repb.Compressor_ZSTD}
			},
		},
		{
			name: "zstd_larger_than_digest_without_content_size",
			bad: func(t *testing.T) *repb.BatchUpdateBlobsRequest_Request {
				data := make([]byte, 1<<20)
				return &repb.BatchUpdateBlobsRequest_Request{Digest: digest.SHA256.FromBytes(data[:100]).Proto(), Data: zstdStream(t, data), Compressor: repb.Compressor_ZSTD}
			},
		},
		{
			name: "zstd_size_out_of_reach",
			bad: func(t *testing.T) *repb.BatchUpdateBlobsRequest_Request {
				// Claim a size that the server can't allocate.
				data, d := randomBlob(t, 100)
				d.SizeBytes = 1 << 60
				return &repb.BatchUpdateBlobsRequest_Request{Digest: d, Data: encoder.EncodeAll(data, nil), Compressor: repb.Compressor_ZSTD}
			},
		},
		{
			name: "unsupported_compressor",
			bad: func(t *testing.T) *repb.BatchUpdateBlobsRequest_Request {
				data, d := randomBlob(t, 100)
				return &repb.BatchUpdateBlobsRequest_Request{Digest: d, Data: data, Compressor: repb.Compressor_DEFLATE}
			},
		},
		{
			name: "invalid_digest",
			bad: func(t *testing.T) *repb.BatchUpdateBlobsRequest_Request {
				return &repb.BatchUpdateBlobsRequest_Request{Digest: &repb.Digest{Hash: "abc", SizeBytes: 3}, Data: []byte("abc")}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Upload the failing blob between two valid ones, one of them
			// compressed.
			good1, good1Digest := randomBlob(t, 100)
			good2, good2Digest := randomBlob(t, 100)
			reqs := []*repb.BatchUpdateBlobsRequest_Request{
				{Digest: good1Digest, Data: good1},
				tc.bad(t),
				{Digest: good2Digest, Data: encoder.EncodeAll(good2, nil), Compressor: repb.Compressor_ZSTD},
			}
			resp, err := casClient.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{Requests: reqs})
			if err != nil {
				t.Fatalf("BatchUpdateBlobs: %v", err)
			}

			// Check that each response belongs to its blob and has its outcome.
			if got, want := len(resp.Responses), len(reqs); got != want {
				t.Fatalf("got %d responses, want %d", got, want)
			}
			for i, wantCode := range []codes.Code{codes.OK, codes.InvalidArgument, codes.OK} {
				r := resp.Responses[i]
				if !proto.Equal(r.Digest, reqs[i].Digest) {
					t.Errorf("response %d: digest = %v, want %v", i, r.Digest, reqs[i].Digest)
				}
				if got, want := codes.Code(r.Status.GetCode()), wantCode; got != want {
					t.Errorf("response %d: status = %v, want %v (%s)", i, got, want, r.Status.GetMessage())
				}
			}

			// Check that the valid blobs were stored.
			readResp, err := casClient.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{
				Digests: []*repb.Digest{good1Digest, good2Digest},
			})
			if err != nil {
				t.Fatalf("BatchReadBlobs: %v", err)
			}
			for i, data := range [][]byte{good1, good2} {
				r := readResp.Responses[i]
				if got, want := codes.Code(r.Status.GetCode()), codes.OK; got != want {
					t.Errorf("read of valid blob %d: status = %v, want %v", i, got, want)
				}
				if !bytes.Equal(r.Data, data) {
					t.Errorf("read of valid blob %d: data differs from the uploaded data", i)
				}
			}
		})
	}
}

// TestBatchSizeLimitRejectsNegativeAndOverflow checks that neither negative
// digest sizes nor int64 overflow can bypass MaxBatchTotalSizeBytes.
func TestBatchSizeLimitRejectsNegativeAndOverflow(t *testing.T) {
	ctx := t.Context()
	_, casClient := setupTest(ctx, t, server.Config{MaxBatchTotalSizeBytes: 1024})
	zeroHash := digest.SHA256.Empty().Hash

	for _, tc := range []struct {
		name    string
		digests []*repb.Digest
	}{
		{
			name: "negative_offsets_positive",
			digests: []*repb.Digest{
				{Hash: zeroHash, SizeBytes: 2048},
				{Hash: zeroHash, SizeBytes: -2048},
			},
		},
		{
			name: "int64_overflow",
			digests: []*repb.Digest{
				{Hash: zeroHash, SizeBytes: 1<<63 - 1},
				{Hash: zeroHash, SizeBytes: 1<<63 - 1},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reqs := make([]*repb.BatchUpdateBlobsRequest_Request, len(tc.digests))
			for i, d := range tc.digests {
				reqs[i] = &repb.BatchUpdateBlobsRequest_Request{Digest: d}
			}
			if _, err := casClient.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{Requests: reqs}); status.Code(err) != codes.InvalidArgument {
				t.Errorf("BatchUpdateBlobs: status = %s, want InvalidArgument (err: %v)", status.Code(err), err)
			}
			if _, err := casClient.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{Digests: tc.digests}); status.Code(err) != codes.InvalidArgument {
				t.Errorf("BatchReadBlobs: status = %s, want InvalidArgument (err: %v)", status.Code(err), err)
			}
		})
	}
}

// TestBatchUpdateBlobsZstdWithoutContentSize checks that BatchUpdateBlobs
// stores a blob from a zstd frame without a content size.
func TestBatchUpdateBlobsZstdWithoutContentSize(t *testing.T) {
	ctx := t.Context()
	_, casClient := setupTest(ctx, t, server.Config{})

	// Upload a compressible blob of several blocks.
	data := bytes.Repeat([]byte("kajiya "), 1<<18)
	d := digest.SHA256.FromBytes(data).Proto()
	resp, err := casClient.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{
		Requests: []*repb.BatchUpdateBlobsRequest_Request{{Digest: d, Data: zstdStream(t, data), Compressor: repb.Compressor_ZSTD}},
	})
	if err != nil {
		t.Fatalf("BatchUpdateBlobs: %v", err)
	}
	if got, want := codes.Code(resp.Responses[0].Status.GetCode()), codes.OK; got != want {
		t.Fatalf("BatchUpdateBlobs: status = %v, want %v (%s)", got, want, resp.Responses[0].Status.GetMessage())
	}

	// Check that it reads back.
	readResp, err := casClient.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{Digests: []*repb.Digest{d}})
	if err != nil {
		t.Fatalf("BatchReadBlobs: %v", err)
	}
	if !bytes.Equal(readResp.Responses[0].Data, data) {
		t.Errorf("BatchReadBlobs returned other data than the upload")
	}
}

// TestBatchUpdateBlobsBoundsDecompression checks that BatchUpdateBlobs
// allocates little for zstd data that decompresses past its digest's size.
func TestBatchUpdateBlobsBoundsDecompression(t *testing.T) {
	ctx := t.Context()
	_, casClient := setupTest(ctx, t, server.Config{})

	for _, tc := range []struct {
		name string
		data []byte
	}{
		// A frame that claims 1 GiB of content.
		{name: "content_size", data: rleZstdFrame(1, 1<<30)},
		// A frame of 64 MiB of zeros in 2 KiB, without a content size.
		{name: "no_content_size", data: rleZstdFrame(512, -1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Upload the frame as 100 zero bytes, counting allocations.
			d := digest.SHA256.FromBytes(make([]byte, 100)).Proto()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			resp, err := casClient.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{
				Requests: []*repb.BatchUpdateBlobsRequest_Request{{Digest: d, Data: tc.data, Compressor: repb.Compressor_ZSTD}},
			})
			runtime.ReadMemStats(&after)
			if err != nil {
				t.Fatalf("BatchUpdateBlobs: %v", err)
			}

			// Check that it failed with little memory.
			if got, want := codes.Code(resp.Responses[0].Status.GetCode()), codes.InvalidArgument; got != want {
				t.Errorf("BatchUpdateBlobs: status = %v, want %v", got, want)
			}
			if got, limit := after.TotalAlloc-before.TotalAlloc, uint64(16<<20); got > limit {
				t.Errorf("BatchUpdateBlobs allocated %d bytes, want at most %d", got, limit)
			}
		})
	}
}

// rleZstdFrame returns a zstd frame of RLE blocks of 128 KiB of zeros,
// claiming contentSize bytes unless that is negative.
func rleZstdFrame(blocks int, contentSize int64) []byte {
	// The magic number, the frame header and a 128 KiB window descriptor.
	frame := []byte{0x28, 0xb5, 0x2f, 0xfd}
	if contentSize < 0 {
		frame = append(frame, 0x00, 0x38)
	} else {
		frame = append(frame, 0xc0, 0x38)
		frame = binary.LittleEndian.AppendUint64(frame, uint64(contentSize))
	}

	// A 3-byte header with size, type 1 (RLE) and last flag, then the byte.
	for i := range blocks {
		header := uint32(128<<10)<<3 | 1<<1
		if i == blocks-1 {
			header |= 1
		}
		frame = append(frame, byte(header), byte(header>>8), byte(header>>16), 0)
	}
	return frame
}

// zstdStream compresses data into a frame without a content size.
func zstdStream(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatalf("zstd.NewWriter: %v", err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	header := zstd.Header{}
	if err := header.Decode(buf.Bytes()); err != nil {
		t.Fatalf("Header.Decode: %v", err)
	}
	if header.HasFCS {
		t.Fatalf("streaming encoder recorded the content size")
	}
	return buf.Bytes()
}

// TestBatchUpdateBlobs_DigestMismatchNotStored verifies that BatchUpdateBlobs
// stores a blob whose data doesn't match its digest under neither the claimed
// digest nor the digest of its data.
func TestBatchUpdateBlobs_DigestMismatchNotStored(t *testing.T) {
	// Start a CAS server.
	ctx := t.Context()
	_, casClient := setupTest(ctx, t, server.Config{})

	// Upload data under the digest of other data.
	data, dataDigest := randomBlob(t, 100)
	_, claimedDigest := randomBlob(t, 100)
	resp, err := casClient.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{
		Requests: []*repb.BatchUpdateBlobsRequest_Request{{Digest: claimedDigest, Data: data}},
	})
	if err != nil {
		t.Fatalf("BatchUpdateBlobs: %v", err)
	}
	if got, want := codes.Code(resp.Responses[0].Status.GetCode()), codes.InvalidArgument; got != want {
		t.Fatalf("BatchUpdateBlobs: status = %v, want %v", got, want)
	}

	// Check that the CAS has neither digest.
	for _, tc := range []struct {
		name   string
		digest *repb.Digest
	}{
		{name: "claimed_digest", digest: claimedDigest},
		{name: "data_digest", digest: dataDigest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			readResp, err := casClient.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{Digests: []*repb.Digest{tc.digest}})
			if err != nil {
				t.Fatalf("BatchReadBlobs: %v", err)
			}
			if got, want := codes.Code(readResp.Responses[0].Status.GetCode()), codes.NotFound; got != want {
				t.Errorf("BatchReadBlobs: status = %v, want %v", got, want)
			}
		})
	}
}

// TestBatchUpdateCrossFunctionRead checks that a server with several digest
// functions serves a blob that a client uploaded with BatchUpdateBlobs under
// SHA-256 to BatchReadBlobs under GITSHA1.
func TestBatchUpdateCrossFunctionRead(t *testing.T) {
	ctx := t.Context()
	gitFn := mustFn(t, repb.DigestFunction_GITSHA1)
	_, casClient := setupTest(ctx, t, server.Config{
		DigestFunctions: []digest.Function{digest.SHA256, gitFn},
	})
	data := []byte("abc")

	// Upload the blob under SHA-256.
	upResp, err := casClient.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{
		DigestFunction: repb.DigestFunction_SHA256,
		Requests: []*repb.BatchUpdateBlobsRequest_Request{
			{Digest: digest.SHA256.FromBytes(data).Proto(), Data: data},
		},
	})
	if err != nil {
		t.Fatalf("BatchUpdateBlobs: %v", err)
	}
	if got, want := codes.Code(upResp.Responses[0].Status.GetCode()), codes.OK; got != want {
		t.Fatalf("BatchUpdateBlobs status = %v, want %v", got, want)
	}

	// Read it back under GITSHA1.
	rdResp, err := casClient.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{
		DigestFunction: repb.DigestFunction_GITSHA1,
		Digests:        []*repb.Digest{gitFn.FromBytes(data).Proto()},
	})
	if err != nil {
		t.Fatalf("BatchReadBlobs: %v", err)
	}
	r := rdResp.Responses[0]
	if got, want := codes.Code(r.Status.GetCode()), codes.OK; got != want {
		t.Fatalf("BatchReadBlobs status = %v, want %v", got, want)
	}
	if got, want := r.Data, data; !bytes.Equal(got, want) {
		t.Errorf("BatchReadBlobs data = %q, want %q", got, want)
	}
}
