// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package reapi

import (
	"bytes"
	"compress/flate"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/klauspost/compress/zstd"
	bpb "google.golang.org/genproto/googleapis/bytestream"
	statuspb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/auth/cred"
	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/o11y/iometrics"
	"go.chromium.org/build/siso/o11y/monitoring"
	"go.chromium.org/build/siso/reapi/firstbyte"
	"go.chromium.org/build/siso/sync/semaphore"
)

// errReader returns err on every Read.
type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func TestExpectEOF(t *testing.T) {
	sentinel := errors.New("read failed")
	for _, tc := range []struct {
		name     string
		r        io.Reader
		wantEOF  bool  // expectEOF should report a clean EOF (nil)
		wantErrs error // if non-nil, expectEOF's error must match via errors.Is
	}{
		{
			name:    "clean_eof",
			r:       bytes.NewReader(nil),
			wantEOF: true,
		},
		{
			name: "trailing_data",
			r:    bytes.NewReader([]byte("x")),
		},
		{
			name:     "read_error",
			r:        errReader{err: sentinel},
			wantErrs: sentinel,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := expectEOF(tc.r)
			switch {
			case tc.wantEOF:
				if err != nil {
					t.Errorf("expectEOF=%v; want nil", err)
				}
			case tc.wantErrs != nil:
				if !errors.Is(err, tc.wantErrs) {
					t.Errorf("expectEOF=%v; want %v", err, tc.wantErrs)
				}
			default:
				if err == nil {
					t.Errorf("expectEOF=nil; want trailing-data error")
				}
			}
		})
	}
}

func TestCreateBatchUpdateBlobsRequests(t *testing.T) {
	ctx := t.Context()
	rnd := rand.NewChaCha8([32]byte{})
	ds := blob.NewStore()
	testdata := func(s string, n int64) blob.Data {
		buf := make([]byte, n)
		rnd.Read(buf)
		return blob.FromBytes(digest.SHA256, s, buf)
	}
	ds.Set(testdata("data 0", 512*1024))
	for i := 1; i < 15; i++ {
		ds.Set(testdata(fmt.Sprintf("data %d", i), 1024*1024))
	}
	sizeLimit := int64(10 * 1024 * 1024)
	numLimit := 10
	c := &Client{}
	blobsReqs, missingBlobs := c.blobsToUpload(ctx, ds.List(), ds, sizeLimit)
	batchReqs := createBatchUpdateBlobsRequests("projects/test/instances/default_instannce", digest.SHA256, blobsReqs, sizeLimit, numLimit)
	nBatches := 0
	for batchReq := range batchReqs {
		size := int64(proto.Size(batchReq))
		num := len(batchReq.Requests)
		t.Logf("size=%d num=%d", size, num)
		if size > sizeLimit || num > numLimit {
			t.Errorf("size=%d num=%d; exceeds limit size=%d num=%d", size, num, sizeLimit, numLimit)
		}
		nBatches++
	}
	if nBatches != 2 {
		t.Errorf("too many batch requests %d; want 2", nBatches)
	}
	if m := missingBlobs.Size(); m != 0 {
		t.Errorf("missingBlobs=%d; want=0", m)
	}
}

// TestCreateBatchUpdateBlobsRequestsDigestFunctionOverhead fills a batch to
// the brim: byteLimit is exactly the encoded size of one request holding all
// blobs but no digest_function field. The emitted requests carry
// digest_function, so their actual proto size must still stay within
// byteLimit (the batching must account for the field's encoded size).
func TestCreateBatchUpdateBlobsRequestsDigestFunctionOverhead(t *testing.T) {
	const instance = "projects/test/instances/default_instance"
	fn := digest.SHA256
	newReq := func(i byte) *rpb.BatchUpdateBlobsRequest_Request {
		data := bytes.Repeat([]byte{i}, 100)
		return &rpb.BatchUpdateBlobsRequest_Request{
			Digest: fn.FromBytes(data).Proto(),
			Data:   data,
		}
	}
	reqs := []*rpb.BatchUpdateBlobsRequest_Request{newReq(1), newReq(2)}
	byteLimit := int64(proto.Size(&rpb.BatchUpdateBlobsRequest{
		InstanceName: instance,
		Requests:     reqs,
	}))
	var nBatches, nReqs int
	for batchReq := range createBatchUpdateBlobsRequests(instance, fn, slices.Values(reqs), byteLimit, 100) {
		nBatches++
		nReqs += len(batchReq.Requests)
		if got := int64(proto.Size(batchReq)); got > byteLimit {
			t.Errorf("proto.Size(batch %d) = %d; want <= %d", nBatches, got, byteLimit)
		}
		if got, want := batchReq.DigestFunction, fn.Value(); got != want {
			t.Errorf("batch %d DigestFunction = %v; want %v", nBatches, got, want)
		}
	}
	if got, want := nReqs, len(reqs); got != want {
		t.Errorf("emitted %d blob requests across %d batches; want %d", got, nBatches, want)
	}
}

// newZstdTestClient builds a Client wired for newDecoder testing
// only: just the zstd decoder pool and an Option that selects ZSTD
// for any blob size. It is not safe for any RPC-using method.
func newZstdTestClient() *Client {
	pool := &sync.Pool{}
	pool.New = func() any {
		dec, err := zstd.NewReader(nil, zstdDecoderOpts...)
		if err != nil {
			panic(err)
		}
		return &pooledDecoder{Decoder: dec, pool: pool}
	}
	return &Client{
		opt: Option{
			compressor:     rpb.Compressor_ZSTD,
			CompressedBlob: 0,
		},
		zstdDecoderPool: pool,
	}
}

func zstdEncode(t *testing.T, data []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	enc, err := zstd.NewWriter(&out)
	if err != nil {
		t.Fatalf("zstd.NewWriter: %v", err)
	}
	if _, err := enc.Write(data); err != nil {
		t.Fatalf("encode write: %v", err)
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("encode close: %v", err)
	}
	return out.Bytes()
}

// zstdBlobOfCompressedSize returns a valid zstd stream of exactly
// target bytes plus the payload it decompresses to. A small data
// frame is followed by a skippable frame padded to the requested
// total length.
func zstdBlobOfCompressedSize(t *testing.T, target int, seed [32]byte) (compressed, payload []byte) {
	t.Helper()
	rnd := rand.NewChaCha8(seed)
	payload = make([]byte, 64)
	rnd.Read(payload)
	base := zstdEncode(t, payload)
	if len(base) > target {
		t.Fatalf("base compressed %d > target %d", len(base), target)
	}
	pad := target - len(base)
	if pad != 0 && pad < 8 {
		t.Fatalf("padding %d cannot fit a skippable frame header (8 bytes)", pad)
	}
	if pad == 0 {
		return base, payload
	}
	frame := make([]byte, pad)
	// 0x184D2A50 is one of zstd's skippable-frame magic numbers; the
	// decoder skips the frame's contents.
	binary.LittleEndian.PutUint32(frame[0:4], 0x184D2A50)
	binary.LittleEndian.PutUint32(frame[4:8], uint32(pad-8))
	rnd.Read(frame[8:])
	return append(base, frame...), payload
}

// Random data; compressed bytes stay under probeSize.
func TestNewDecoder_ZSTDPreBufferRoundTrip(t *testing.T) {
	c := newZstdTestClient()
	rnd := rand.NewChaCha8([32]byte{1})
	payload := make([]byte, probeSize/4)
	rnd.Read(payload)
	compressed := zstdEncode(t, payload)

	d := digest.Digest{Hash: "test-prebuffer", SizeBytes: int64(len(payload))}
	rd, err := c.newDecoder(t.Context(), bytes.NewReader(compressed), d)
	if err != nil {
		t.Fatalf("newDecoder: %v", err)
	}
	t.Cleanup(func() { rd.Close() })

	if _, ok := rd.(*bufferedDecoder); !ok {
		t.Errorf("got %T; want *bufferedDecoder for blob below probe", rd)
	}
	got, err := io.ReadAll(rd)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("decoded mismatch: got %d bytes, want %d", len(got), len(payload))
	}
}

// Random data; compressed bytes exceed probeSize so the MultiReader path streams.
func TestNewDecoder_ZSTDStreamingRoundTrip(t *testing.T) {
	c := newZstdTestClient()
	rnd := rand.NewChaCha8([32]byte{2})
	payload := make([]byte, freshDecoderThreshold+probeSize)
	rnd.Read(payload)
	compressed := zstdEncode(t, payload)

	d := digest.Digest{Hash: "test-streaming", SizeBytes: int64(len(payload))}
	rd, err := c.newDecoder(t.Context(), bytes.NewReader(compressed), d)
	if err != nil {
		t.Fatalf("newDecoder: %v", err)
	}
	t.Cleanup(func() { rd.Close() })

	if _, ok := rd.(*streamDecoder); !ok {
		t.Errorf("got %T; want *streamDecoder for blob above probe", rd)
	}
	got, err := io.ReadAll(rd)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("decoded mismatch: got %d bytes, want %d", len(got), len(payload))
	}
}

// Highly compressible blob: compressed bytes fit in the probe, but
// decompressed size meets freshDecoderThreshold. Must take the
// discardable path so the decoder's syncStream.dstBuf, which holds
// the entire decoded output after sync DecodeAll, can't end up in
// the pool.
func TestNewDecoder_ZSTDHighlyCompressibleLargeBlob(t *testing.T) {
	c := newZstdTestClient()
	payload := make([]byte, freshDecoderThreshold+probeSize)
	compressed := zstdEncode(t, payload)
	if len(compressed) > probeSize {
		t.Fatalf("expected compressed bytes <= probeSize; got %d", len(compressed))
	}

	d := digest.Digest{Hash: "test-compressible-large", SizeBytes: int64(len(payload))}
	rd, err := c.newDecoder(t.Context(), bytes.NewReader(compressed), d)
	if err != nil {
		t.Fatalf("newDecoder: %v", err)
	}
	t.Cleanup(func() { rd.Close() })

	if _, ok := rd.(*discardableDecoder); !ok {
		t.Errorf("got %T; want *discardableDecoder for compressed<=probe but decoded>=threshold", rd)
	}
	got, err := io.ReadAll(rd)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("decoded mismatch: got %d bytes, want %d", len(got), len(payload))
	}
}

// Discardable decoders must drop, not pool: the decoded copy in
// syncStream.dstBuf would poison the pool. sync.Pool exposes no Put
// hook, so this test uses an indirect proxy: pooledDecoder.Close calls
// Reset(nil), leaving the underlying *zstd.Decoder usable;
// discardableDecoder.Close calls Decoder.Close, after which Reset(nil)
// returns ErrDecoderClosed.
func TestNewDecoder_DiscardableDoesNotPool(t *testing.T) {
	c := newZstdTestClient()
	payload := make([]byte, freshDecoderThreshold+probeSize)
	compressed := zstdEncode(t, payload)

	d := digest.Digest{Hash: "test-no-pool", SizeBytes: int64(len(payload))}
	rd, err := c.newDecoder(t.Context(), bytes.NewReader(compressed), d)
	if err != nil {
		t.Fatalf("newDecoder: %v", err)
	}
	sd, ok := rd.(*discardableDecoder)
	if !ok {
		t.Fatalf("got %T; want *discardableDecoder", rd)
	}
	underlying := sd.Decoder

	if _, err := io.ReadAll(rd); err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if err := rd.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if err := underlying.Reset(nil); err == nil {
		t.Errorf("discardable decoder usable after Close; expected ErrDecoderClosed (would mean it was pooled, not dropped)")
	}
}

// Sync-path decoder must remain reusable after Close (i.e., return
// to the pool, not be dropped). sync.Pool exposes no Put hook, so
// this test uses the same indirect proxy as TestNewDecoder_DiscardableDoesNotPool:
// after Close, Reset(nil) on the underlying *zstd.Decoder must succeed
// (a Closed decoder would return ErrDecoderClosed).
func TestNewDecoder_PreBufferReturnsToPool(t *testing.T) {
	c := newZstdTestClient()
	payload := []byte("small payload, decoder should be pooled back")
	compressed := zstdEncode(t, payload)

	d := digest.Digest{Hash: "test-pool", SizeBytes: int64(len(payload))}
	rd, err := c.newDecoder(t.Context(), bytes.NewReader(compressed), d)
	if err != nil {
		t.Fatalf("newDecoder: %v", err)
	}
	bd, ok := rd.(*bufferedDecoder)
	if !ok {
		t.Fatalf("got %T; want *bufferedDecoder", rd)
	}
	underlying := bd.Decoder

	if _, err := io.ReadAll(rd); err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if err := rd.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if err := underlying.Reset(nil); err != nil {
		t.Errorf("pre-buffer decoder Closed after Close; should remain pool-usable: %v", err)
	}
}

func TestNewDecoder_IdentityPassthrough(t *testing.T) {
	c := newZstdTestClient()
	c.opt.compressor = rpb.Compressor_IDENTITY

	payload := []byte("hello world")
	d := digest.Digest{Hash: "test-identity", SizeBytes: int64(len(payload))}
	rd, err := c.newDecoder(t.Context(), bytes.NewReader(payload), d)
	if err != nil {
		t.Fatalf("newDecoder: %v", err)
	}
	t.Cleanup(func() { rd.Close() })

	got, err := io.ReadAll(rd)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("passthrough mismatch: got %q, want %q", got, payload)
	}
}

func TestBufferedDecoder_CloseReleasesBuffer(t *testing.T) {
	c := newZstdTestClient()
	payload := []byte("small payload for lifetime check")
	compressed := zstdEncode(t, payload)

	d := digest.Digest{Hash: "test-lifetime", SizeBytes: int64(len(payload))}
	rd, err := c.newDecoder(t.Context(), bytes.NewReader(compressed), d)
	if err != nil {
		t.Fatalf("newDecoder: %v", err)
	}
	bd, ok := rd.(*bufferedDecoder)
	if !ok {
		t.Fatalf("got %T; want *bufferedDecoder", rd)
	}
	if bd.buf == nil {
		t.Fatal("bufferedDecoder.buf is nil before Close")
	}
	if _, err := io.ReadAll(rd); err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if err := rd.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if bd.buf != nil {
		t.Errorf("bufferedDecoder.buf not nilled by Close; got %p", bd.buf)
	}
}

// A blob whose compressed length equals probeSize must take the sync
// path. CopyN with a probeSize limit would never see EOF on a reader
// holding exactly that many bytes; reading probeSize+1 catches it.
func TestNewDecoder_ZSTDExactProbeSize(t *testing.T) {
	c := newZstdTestClient()
	compressed, payload := zstdBlobOfCompressedSize(t, probeSize, [32]byte{99})
	if len(compressed) != probeSize {
		t.Fatalf("blob length %d != probeSize %d", len(compressed), probeSize)
	}

	d := digest.Digest{Hash: "test-exact-probe", SizeBytes: int64(len(payload))}
	rd, err := c.newDecoder(t.Context(), bytes.NewReader(compressed), d)
	if err != nil {
		t.Fatalf("newDecoder: %v", err)
	}
	t.Cleanup(func() { rd.Close() })

	if _, ok := rd.(*bufferedDecoder); !ok {
		t.Errorf("got %T; want *bufferedDecoder for compressed size = probeSize", rd)
	}
	got, err := io.ReadAll(rd)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("decoded mismatch: got %d bytes, want %d", len(got), len(payload))
	}
}

// A blob one byte over probeSize must take the streaming branch, even
// with d.SizeBytes far below freshDecoderThreshold: a streaming decoder
// holds a window-sized buffer whatever the blob's size.
func TestNewDecoder_ZSTDProbeSizePlusOne(t *testing.T) {
	c := newZstdTestClient()
	compressed, payload := zstdBlobOfCompressedSize(t, probeSize+1, [32]byte{100})
	if len(compressed) != probeSize+1 {
		t.Fatalf("blob length %d != probeSize+1 %d", len(compressed), probeSize+1)
	}

	d := digest.Digest{Hash: "test-probe-plus-one", SizeBytes: int64(len(payload))}
	rd, err := c.newDecoder(t.Context(), bytes.NewReader(compressed), d)
	if err != nil {
		t.Fatalf("newDecoder: %v", err)
	}
	t.Cleanup(func() { rd.Close() })

	if _, ok := rd.(*streamDecoder); !ok {
		t.Errorf("got %T; want *streamDecoder for compressed size = probeSize+1", rd)
	}
	got, err := io.ReadAll(rd)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("decoded mismatch: got %d bytes, want %d", len(got), len(payload))
	}
}

// errAfterReader returns data then a custom error on the next Read.
// Used to drive the io.CopyN error branch in newDecoder.
type errAfterReader struct {
	data []byte
	err  error
	off  int
}

func (r *errAfterReader) Read(p []byte) (int, error) {
	if r.off >= len(r.data) {
		return 0, r.err
	}
	n := copy(p, r.data[r.off:])
	r.off += n
	return n, nil
}

// A non-EOF error from the source mid-probe must propagate from
// newDecoder. Probe buf is recycled even on this path.
func TestNewDecoder_ZSTDProbeReadError(t *testing.T) {
	c := newZstdTestClient()
	payload := []byte("payload that won't be reached")
	compressed := zstdEncode(t, payload)
	wantErr := errors.New("synthetic mid-probe read error")
	r := &errAfterReader{data: compressed[:len(compressed)/2], err: wantErr}

	d := digest.Digest{Hash: "test-probe-error", SizeBytes: int64(len(payload))}
	rd, err := c.newDecoder(t.Context(), r, d)
	if rd != nil {
		t.Errorf("got non-nil decoder %T on error path", rd)
	}
	if !errors.Is(err, wantErr) {
		t.Errorf("got err=%v; want %v", err, wantErr)
	}
}

// Close must be idempotent: callers may double-Close in error/defer
// paths and a second call must not double-Put the pooled decoder or
// NPE on the recycled buf.
func TestNewDecoder_DoubleCloseBuffered(t *testing.T) {
	c := newZstdTestClient()
	payload := []byte("small payload, idempotent Close check")
	compressed := zstdEncode(t, payload)

	d := digest.Digest{Hash: "test-double-close-buffered", SizeBytes: int64(len(payload))}
	rd, err := c.newDecoder(t.Context(), bytes.NewReader(compressed), d)
	if err != nil {
		t.Fatalf("newDecoder: %v", err)
	}
	if _, ok := rd.(*bufferedDecoder); !ok {
		t.Fatalf("got %T; want *bufferedDecoder", rd)
	}
	if _, err := io.ReadAll(rd); err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if err := rd.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := rd.Close(); err != nil {
		t.Errorf("second Close should be a safe no-op; got %v", err)
	}
}

func TestNewDecoder_DoubleCloseDiscardable(t *testing.T) {
	c := newZstdTestClient()
	payload := make([]byte, freshDecoderThreshold+probeSize)
	compressed := zstdEncode(t, payload)

	d := digest.Digest{Hash: "test-double-close-discardable", SizeBytes: int64(len(payload))}
	rd, err := c.newDecoder(t.Context(), bytes.NewReader(compressed), d)
	if err != nil {
		t.Fatalf("newDecoder: %v", err)
	}
	if _, ok := rd.(*discardableDecoder); !ok {
		t.Fatalf("got %T; want *discardableDecoder", rd)
	}
	if _, err := io.ReadAll(rd); err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if err := rd.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := rd.Close(); err != nil {
		t.Errorf("second Close should be a safe no-op; got %v", err)
	}
}

func TestCreateBatchUpdateBlobsRequestsWithCompression(t *testing.T) {
	ctx := t.Context()
	rnd := rand.NewChaCha8([32]byte{})
	ds := blob.NewStore()
	testdata := func(s string, n int64) blob.Data {
		buf := make([]byte, n)
		rnd.Read(buf)
		return blob.FromBytes(digest.SHA256, s, buf)
	}
	ds.Set(testdata("data 0", 1023))
	ds.Set(testdata("data 1", 1024))
	ds.Set(testdata("data 2", 1025))
	sizeLimit := int64(3*1024 - 1)
	numLimit := 10
	c := &Client{
		opt: Option{
			BatchCompressedBlob:           1024,
			compressorForBatchUpdateBlobs: rpb.Compressor_ZSTD,
		},
	}
	blobsReqsTemp, missingBlobs := c.blobsToUpload(ctx, ds.List(), ds, sizeLimit)
	blobsReqsSlice := slices.Collect(blobsReqsTemp)
	numBlobsReqs := len(blobsReqsSlice)
	blobsReqs := slices.Values(blobsReqsSlice)
	batchReqs := createBatchUpdateBlobsRequests("projects/test/instances/default_instannce", digest.SHA256, blobsReqs, sizeLimit, numLimit)
	var blobsPerBatch []int
	numCompressedBlobs := 0
	for batchReq := range batchReqs {
		blobsPerBatch = append(blobsPerBatch, len(batchReq.Requests))
		for _, req := range batchReq.Requests {
			if req.Compressor == rpb.Compressor_ZSTD {
				numCompressedBlobs++
			}
		}
	}
	numBatches := len(blobsPerBatch)
	if numBlobsReqs != 3 {
		t.Errorf("numBlobsReqs=%d, want=3", numBlobsReqs)
	}
	if numBatches != 2 {
		t.Errorf("numBatches=%d, want=2", numBatches)
	}
	if blobsPerBatch[0] != 2 {
		t.Errorf("blobsPerBatch[0]=%d, want=2", blobsPerBatch[0])
	}
	if blobsPerBatch[1] != 1 {
		t.Errorf("blobsPerBatch[1]=%d, want=1", blobsPerBatch[1])
	}
	if numCompressedBlobs != 2 {
		t.Errorf("numCompressedBlobs=%d, want=2", numCompressedBlobs)
	}
	if m := missingBlobs.Size(); m != 0 {
		t.Errorf("missingBlobs=%d; want=0", m)
	}
}

type fakeBatchReadCAS struct {
	rpb.UnimplementedContentAddressableStorageServer

	mu   sync.Mutex
	reqs []*rpb.BatchReadBlobsRequest
	fn   func(ctx context.Context, req *rpb.BatchReadBlobsRequest, call int) (*rpb.BatchReadBlobsResponse, error)
}

func (f *fakeBatchReadCAS) BatchReadBlobs(ctx context.Context, req *rpb.BatchReadBlobsRequest) (*rpb.BatchReadBlobsResponse, error) {
	f.mu.Lock()
	call := len(f.reqs)
	f.reqs = append(f.reqs, req)
	fn := f.fn
	f.mu.Unlock()
	return fn(ctx, req, call)
}

func (f *fakeBatchReadCAS) requests() []*rpb.BatchReadBlobsRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reqs)
}

func newBatchReadTestClient(ctx context.Context, t *testing.T, casSrv rpb.ContentAddressableStorageServer, opt Option, dialOpts ...grpc.DialOption) *Client {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	rpb.RegisterContentAddressableStorageServer(srv, casSrv)
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)

	dopts := []grpc.DialOption{
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	}
	dopts = append(dopts, dialOpts...)
	conn, err := grpc.NewClient("passthrough:///bufnet", dopts...)
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	if opt.Instance == "" {
		opt.Instance = "projects/test/instances/default"
	}
	c, err := NewFromConn(ctx, opt, cred.Cred{}, conn, conn, conn)
	if err != nil {
		conn.Close()
		t.Fatalf("NewFromConn: %v", err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("Client.Close: %v", err)
		}
	})
	return c
}

func flateEncode(t *testing.T, data []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w, err := flate.NewWriter(&out, flate.DefaultCompression)
	if err != nil {
		t.Fatalf("flate.NewWriter: %v", err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatalf("flate write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("flate close: %v", err)
	}
	return out.Bytes()
}

func TestGetWithBatchReadBlobs(t *testing.T) {
	payload := []byte("hello batch read blobs test payload")
	d := digest.SHA256.FromBytes(payload)
	zstdData := zstdEncode(t, payload)
	deflateData := flateEncode(t, payload)

	for _, tc := range []struct {
		name            string
		opt             Option
		fn              func(ctx context.Context, req *rpb.BatchReadBlobsRequest, call int) (*rpb.BatchReadBlobsResponse, error)
		wantCalls       int
		wantCompressors []rpb.Compressor_Value
	}{
		{
			name: "identity_nil_status",
			fn: func(_ context.Context, req *rpb.BatchReadBlobsRequest, _ int) (*rpb.BatchReadBlobsResponse, error) {
				return &rpb.BatchReadBlobsResponse{
					Responses: []*rpb.BatchReadBlobsResponse_Response{
						{
							Digest:     req.Digests[0],
							Data:       payload,
							Compressor: rpb.Compressor_IDENTITY,
						},
					},
				}, nil
			},
			wantCalls: 1,
		},
		{
			name: "zstd",
			opt: Option{
				BatchCompressedBlob: 1,
			},
			fn: func(_ context.Context, req *rpb.BatchReadBlobsRequest, _ int) (*rpb.BatchReadBlobsResponse, error) {
				return &rpb.BatchReadBlobsResponse{
					Responses: []*rpb.BatchReadBlobsResponse_Response{
						{
							Digest:     req.Digests[0],
							Data:       zstdData,
							Compressor: rpb.Compressor_ZSTD,
							Status:     &statuspb.Status{Code: int32(codes.OK)},
						},
					},
				}, nil
			},
			wantCalls:       1,
			wantCompressors: []rpb.Compressor_Value{rpb.Compressor_ZSTD, rpb.Compressor_DEFLATE},
		},
		{
			name: "deflate",
			opt: Option{
				BatchCompressedBlob: 1,
			},
			fn: func(_ context.Context, req *rpb.BatchReadBlobsRequest, _ int) (*rpb.BatchReadBlobsResponse, error) {
				return &rpb.BatchReadBlobsResponse{
					Responses: []*rpb.BatchReadBlobsResponse_Response{
						{
							Digest:     req.Digests[0],
							Data:       deflateData,
							Compressor: rpb.Compressor_DEFLATE,
							Status:     &statuspb.Status{Code: int32(codes.OK)},
						},
					},
				}, nil
			},
			wantCalls:       1,
			wantCompressors: []rpb.Compressor_Value{rpb.Compressor_ZSTD, rpb.Compressor_DEFLATE},
		},
		{
			name: "rpc_error_retriable_then_ok",
			fn: func(_ context.Context, req *rpb.BatchReadBlobsRequest, call int) (*rpb.BatchReadBlobsResponse, error) {
				if call == 0 {
					return nil, status.Error(codes.Unavailable, "transient error")
				}
				return &rpb.BatchReadBlobsResponse{
					Responses: []*rpb.BatchReadBlobsResponse_Response{
						{
							Digest: req.Digests[0],
							Data:   payload,
							Status: &statuspb.Status{Code: int32(codes.OK)},
						},
					},
				}, nil
			},
			wantCalls: 2,
		},
		{
			name: "response_status_retriable_then_ok",
			fn: func(_ context.Context, req *rpb.BatchReadBlobsRequest, call int) (*rpb.BatchReadBlobsResponse, error) {
				if call == 0 {
					return &rpb.BatchReadBlobsResponse{
						Responses: []*rpb.BatchReadBlobsResponse_Response{
							{
								Digest: req.Digests[0],
								Status: &statuspb.Status{
									Code:    int32(codes.Unavailable),
									Message: "temporarily unavailable",
								},
							},
						},
					}, nil
				}
				return &rpb.BatchReadBlobsResponse{
					Responses: []*rpb.BatchReadBlobsResponse_Response{
						{
							Digest: req.Digests[0],
							Data:   payload,
							Status: &statuspb.Status{Code: int32(codes.OK)},
						},
					},
				}, nil
			},
			wantCalls: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			fake := &fakeBatchReadCAS{fn: tc.fn}
			c := newBatchReadTestClient(ctx, t, fake, tc.opt)

			got, err := c.getWithBatchReadBlobs(ctx, d, "test-blob")
			if err != nil {
				t.Fatalf("getWithBatchReadBlobs() error = %v; want nil", err)
			}
			if !bytes.Equal(got, payload) {
				t.Errorf("getWithBatchReadBlobs() = %q; want %q", got, payload)
			}

			reqs := fake.requests()
			if len(reqs) != tc.wantCalls {
				t.Fatalf("BatchReadBlobs calls = %d; want %d", len(reqs), tc.wantCalls)
			}
			req := reqs[0]
			if req.GetInstanceName() != c.opt.Instance {
				t.Errorf("InstanceName = %q; want %q", req.GetInstanceName(), c.opt.Instance)
			}
			if len(req.GetDigests()) != 1 || digest.FromProto(req.Digests[0]) != d {
				t.Errorf("Digests = %v; want [%v]", req.GetDigests(), d)
			}
			if req.GetDigestFunction() != c.digestFn.Value() {
				t.Errorf("DigestFunction = %v; want %v", req.GetDigestFunction(), c.digestFn.Value())
			}
			if !slices.Equal(req.GetAcceptableCompressors(), tc.wantCompressors) {
				t.Errorf("AcceptableCompressors = %v; want %v", req.GetAcceptableCompressors(), tc.wantCompressors)
			}

			stats := c.m.Stats()
			if stats.ROps != 1 || stats.RErrs != 0 || stats.RBytes != int64(len(payload)) {
				t.Errorf("iometrics = (ROps=%d, RErrs=%d, RBytes=%d); want (1, 0, %d)", stats.ROps, stats.RErrs, stats.RBytes, len(payload))
			}
		})
	}
}

func TestGetWithBatchReadBlobs_Error(t *testing.T) {
	payload := []byte("hello batch read blobs test payload")
	d := digest.SHA256.FromBytes(payload)

	for _, tc := range []struct {
		name            string
		fn              func(ctx context.Context, req *rpb.BatchReadBlobsRequest, call int) (*rpb.BatchReadBlobsResponse, error)
		wantCode        codes.Code
		wantErrIs       error
		wantErrContains string
	}{
		{
			name: "rpc_error_non_retriable",
			fn: func(_ context.Context, _ *rpb.BatchReadBlobsRequest, _ int) (*rpb.BatchReadBlobsResponse, error) {
				return nil, status.Error(codes.InvalidArgument, "bad request")
			},
			wantCode: codes.InvalidArgument,
		},
		{
			name: "empty_responses",
			fn: func(_ context.Context, _ *rpb.BatchReadBlobsRequest, _ int) (*rpb.BatchReadBlobsResponse, error) {
				return &rpb.BatchReadBlobsResponse{}, nil
			},
			wantCode:        codes.Unknown,
			wantErrContains: "responses=0",
		},
		{
			name: "too_many_responses",
			fn: func(_ context.Context, req *rpb.BatchReadBlobsRequest, _ int) (*rpb.BatchReadBlobsResponse, error) {
				entry := &rpb.BatchReadBlobsResponse_Response{
					Digest: req.Digests[0],
					Data:   payload,
				}
				return &rpb.BatchReadBlobsResponse{
					Responses: []*rpb.BatchReadBlobsResponse_Response{entry, entry},
				}, nil
			},
			wantCode:        codes.Unknown,
			wantErrContains: "responses=2",
		},
		{
			name: "response_status_not_found",
			fn: func(_ context.Context, req *rpb.BatchReadBlobsRequest, _ int) (*rpb.BatchReadBlobsResponse, error) {
				return &rpb.BatchReadBlobsResponse{
					Responses: []*rpb.BatchReadBlobsResponse_Response{
						{
							Digest: req.Digests[0],
							Status: &statuspb.Status{
								Code:    int32(codes.NotFound),
								Message: "blob not found",
							},
						},
					},
				}, nil
			},
			wantCode: codes.NotFound,
		},
		{
			name: "response_status_error_with_data",
			fn: func(_ context.Context, req *rpb.BatchReadBlobsRequest, _ int) (*rpb.BatchReadBlobsResponse, error) {
				return &rpb.BatchReadBlobsResponse{
					Responses: []*rpb.BatchReadBlobsResponse_Response{
						{
							Digest: req.Digests[0],
							Data:   payload,
							Status: &statuspb.Status{
								Code:    int32(codes.FailedPrecondition),
								Message: "precondition failed",
							},
						},
					},
				}, nil
			},
			wantCode: codes.FailedPrecondition,
		},
		{
			name: "decode_truncated_data",
			fn: func(_ context.Context, req *rpb.BatchReadBlobsRequest, _ int) (*rpb.BatchReadBlobsResponse, error) {
				return &rpb.BatchReadBlobsResponse{
					Responses: []*rpb.BatchReadBlobsResponse_Response{
						{
							Digest: req.Digests[0],
							Data:   payload[:len(payload)-1],
							Status: &statuspb.Status{Code: int32(codes.OK)},
						},
					},
				}, nil
			},
			wantCode:  codes.Unknown,
			wantErrIs: io.ErrUnexpectedEOF,
		},
		{
			name: "decode_trailing_data",
			fn: func(_ context.Context, req *rpb.BatchReadBlobsRequest, _ int) (*rpb.BatchReadBlobsResponse, error) {
				return &rpb.BatchReadBlobsResponse{
					Responses: []*rpb.BatchReadBlobsResponse_Response{
						{
							Digest: req.Digests[0],
							Data:   append(slices.Clone(payload), '!'),
							Status: &statuspb.Status{Code: int32(codes.OK)},
						},
					},
				}, nil
			},
			wantCode:        codes.Unknown,
			wantErrContains: "exceeds expected size",
		},
		{
			name: "decode_corrupt_zstd",
			fn: func(_ context.Context, req *rpb.BatchReadBlobsRequest, _ int) (*rpb.BatchReadBlobsResponse, error) {
				return &rpb.BatchReadBlobsResponse{
					Responses: []*rpb.BatchReadBlobsResponse_Response{
						{
							Digest:     req.Digests[0],
							Data:       []byte("not valid zstd data"),
							Compressor: rpb.Compressor_ZSTD,
							Status:     &statuspb.Status{Code: int32(codes.OK)},
						},
					},
				}, nil
			},
			wantCode:        codes.Unknown,
			wantErrContains: "failed to decompress blobs",
		},
		{
			name: "decode_unsupported_compressor",
			fn: func(_ context.Context, req *rpb.BatchReadBlobsRequest, _ int) (*rpb.BatchReadBlobsResponse, error) {
				return &rpb.BatchReadBlobsResponse{
					Responses: []*rpb.BatchReadBlobsResponse_Response{
						{
							Digest:     req.Digests[0],
							Data:       payload,
							Compressor: rpb.Compressor_Value(99),
							Status:     &statuspb.Status{Code: int32(codes.OK)},
						},
					},
				}, nil
			},
			wantCode:        codes.Unknown,
			wantErrContains: "unsupported compressor",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			fake := &fakeBatchReadCAS{fn: tc.fn}
			c := newBatchReadTestClient(ctx, t, fake, Option{})

			got, err := c.getWithBatchReadBlobs(ctx, d, "test-blob")
			if err == nil {
				t.Fatalf("getWithBatchReadBlobs() = %q, nil; want error", got)
			}
			if reqs := fake.requests(); len(reqs) != 1 {
				t.Errorf("BatchReadBlobs calls = %d; want 1", len(reqs))
			}
			if status.Code(err) != tc.wantCode {
				t.Errorf("status.Code(err) = %v (err=%v); want %v", status.Code(err), err, tc.wantCode)
			}
			if tc.wantErrIs != nil && !errors.Is(err, tc.wantErrIs) {
				t.Errorf("err = %v; want errors.Is(_, %v)", err, tc.wantErrIs)
			}
			if tc.wantErrContains != "" && !strings.Contains(err.Error(), tc.wantErrContains) {
				t.Errorf("err = %q; want substring %q", err.Error(), tc.wantErrContains)
			}
			if stats := c.m.Stats(); stats.ROps != 1 || stats.RErrs != 1 || stats.RBytes != 0 {
				t.Errorf("iometrics = (ROps=%d, RErrs=%d, RBytes=%d); want (1, 1, 0)", stats.ROps, stats.RErrs, stats.RBytes)
			}
		})
	}
}

func TestGetWithBatchReadBlobs_LocalCache(t *testing.T) {
	ctx := t.Context()
	payload := []byte("cached batch read payload")
	d := digest.SHA256.FromBytes(payload)
	missing := digest.SHA256.FromBytes([]byte("missing blob"))

	fake := &fakeBatchReadCAS{
		fn: func(_ context.Context, req *rpb.BatchReadBlobsRequest, _ int) (*rpb.BatchReadBlobsResponse, error) {
			if digest.FromProto(req.Digests[0]) == d {
				return &rpb.BatchReadBlobsResponse{
					Responses: []*rpb.BatchReadBlobsResponse_Response{
						{
							Digest: req.Digests[0],
							Data:   payload,
							Status: &statuspb.Status{Code: int32(codes.OK)},
						},
					},
				}, nil
			}
			return &rpb.BatchReadBlobsResponse{
				Responses: []*rpb.BatchReadBlobsResponse_Response{
					{
						Digest: req.Digests[0],
						Status: &statuspb.Status{
							Code:    int32(codes.NotFound),
							Message: "not found",
						},
					},
				},
			}, nil
		},
	}

	lc, err := NewLocalCache(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalCache: %v", err)
	}
	c := newBatchReadTestClient(ctx, t, fake, Option{LocalCache: lc})

	// Cache miss: fetches from CAS and populates local cache.
	got, err := c.getWithBatchReadBlobs(ctx, d, "cached-blob")
	if err != nil {
		t.Fatalf("first getWithBatchReadBlobs: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("first getWithBatchReadBlobs = %q; want %q", got, payload)
	}
	if calls := len(fake.requests()); calls != 1 {
		t.Fatalf("BatchReadBlobs calls after miss = %d; want 1", calls)
	}
	if !lc.HasContent(ctx, d) {
		t.Errorf("LocalCache.HasContent(%s) = false; want true", d)
	}

	// Cache hit: served from local cache without another RPC.
	got, err = c.getWithBatchReadBlobs(ctx, d, "cached-blob")
	if err != nil {
		t.Fatalf("second getWithBatchReadBlobs: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("second getWithBatchReadBlobs = %q; want %q", got, payload)
	}
	if calls := len(fake.requests()); calls != 1 {
		t.Errorf("BatchReadBlobs calls after hit = %d; want 1", calls)
	}

	// Error response: not written to local cache.
	if _, err := c.getWithBatchReadBlobs(ctx, missing, "missing-blob"); status.Code(err) != codes.NotFound {
		t.Errorf("getWithBatchReadBlobs(missing) = %v; want NotFound", err)
	}
	if lc.HasContent(ctx, missing) {
		t.Errorf("LocalCache.HasContent(%s) = true after error; want false", missing)
	}
}

func TestMissingErrorUnwrap_GRPCStatus(t *testing.T) {
	d := digest.SHA256.FromBytes([]byte("blob"))
	for _, tc := range []struct {
		name     string
		blobErr  error
		wantCode codes.Code
	}{
		{
			name:     "deadline_exceeded",
			blobErr:  status.Error(codes.DeadlineExceeded, "timed out"),
			wantCode: codes.DeadlineExceeded,
		},
		{
			name:     "permission_denied",
			blobErr:  status.Error(codes.PermissionDenied, "denied"),
			wantCode: codes.PermissionDenied,
		},
		{
			name:     "upload_no_response",
			blobErr:  errUploadNoResponse,
			wantCode: codes.Unavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := fmt.Errorf("upload: %w", missingError{
				Blobs: []missingBlob{{Digest: d, Err: tc.blobErr}},
			})
			if !errors.Is(err, tc.blobErr) {
				t.Errorf("errors.Is(%v, %v) = false; want true", err, tc.blobErr)
			}
			if got := status.Code(err); got != tc.wantCode {
				t.Errorf("status.Code(%v) = %v; want %v", err, got, tc.wantCode)
			}
		})
	}
}

func TestMissingErrorUnwrap_LocalError(t *testing.T) {
	d1 := digest.SHA256.FromBytes([]byte("blob1"))
	d2 := digest.SHA256.FromBytes([]byte("blob2"))
	localErr := errors.New("disk read error")
	err := fmt.Errorf("upload: %w", missingError{
		Blobs: []missingBlob{
			{Digest: d1, Err: errBlobNotInReq},
			{Digest: d2, Err: localErr},
		},
	})
	if !errors.Is(err, errBlobNotInReq) {
		t.Errorf("errors.Is(%v, errBlobNotInReq) = false; want true", err)
	}
	if !errors.Is(err, localErr) {
		t.Errorf("errors.Is(%v, localErr) = false; want true", err)
	}
	if _, ok := status.FromError(err); ok {
		t.Errorf("status.FromError(%v) ok = true; want false", err)
	}
	want := fmt.Sprintf("upload: missing 2 blobs: %v", errBlobNotInReq)
	if got := err.Error(); got != want {
		t.Errorf("err.Error() = %q; want %q", got, want)
	}
}

type fakeBatchUpdateCAS struct {
	rpb.UnimplementedContentAddressableStorageServer

	mu          sync.Mutex
	updateReqs  []*rpb.BatchUpdateBlobsRequest
	missingReqs []*rpb.FindMissingBlobsRequest
	updateFn    func(ctx context.Context, req *rpb.BatchUpdateBlobsRequest, call int) (*rpb.BatchUpdateBlobsResponse, error)
	missingFn   func(ctx context.Context, req *rpb.FindMissingBlobsRequest, call int) (*rpb.FindMissingBlobsResponse, error)
}

func (f *fakeBatchUpdateCAS) BatchUpdateBlobs(ctx context.Context, req *rpb.BatchUpdateBlobsRequest) (*rpb.BatchUpdateBlobsResponse, error) {
	f.mu.Lock()
	call := len(f.updateReqs)
	f.updateReqs = append(f.updateReqs, req)
	fn := f.updateFn
	f.mu.Unlock()
	return fn(ctx, req, call)
}

func (f *fakeBatchUpdateCAS) FindMissingBlobs(ctx context.Context, req *rpb.FindMissingBlobsRequest) (*rpb.FindMissingBlobsResponse, error) {
	f.mu.Lock()
	call := len(f.missingReqs)
	f.missingReqs = append(f.missingReqs, req)
	fn := f.missingFn
	f.mu.Unlock()
	if fn == nil {
		return &rpb.FindMissingBlobsResponse{}, nil
	}
	return fn(ctx, req, call)
}

func (f *fakeBatchUpdateCAS) updateDigestBatches() [][]digest.Digest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]digest.Digest, len(f.updateReqs))
	for i, req := range f.updateReqs {
		ds := make([]digest.Digest, len(req.GetRequests()))
		for j, r := range req.GetRequests() {
			ds[j] = digest.FromProto(r.GetDigest())
		}
		out[i] = ds
	}
	return out
}

func (f *fakeBatchUpdateCAS) missingCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.missingReqs)
}

type batchUpdateTestEnv struct {
	c         *Client
	casClient rpb.ContentAddressableStorageClient
	batchReq  *rpb.BatchUpdateBlobsRequest
	uploads   map[digest.Digest]*uploadOp
	ds        *blob.Store
	missing   *missingBlobs
}

func newBatchUpdateTestEnv(ctx context.Context, t *testing.T, fake *fakeBatchUpdateCAS, opt Option, payloads ...[]byte) *batchUpdateTestEnv {
	t.Helper()
	c := newBatchReadTestClient(ctx, t, fake, opt)
	ds := blob.NewStore()
	uploads := make(map[digest.Digest]*uploadOp, len(payloads))
	batchReq := &rpb.BatchUpdateBlobsRequest{
		InstanceName:   c.opt.Instance,
		DigestFunction: c.digestFn.Value(),
	}
	for i, p := range payloads {
		data := blob.FromBytes(digest.SHA256, fmt.Sprintf("blob-%d", i), p)
		d := data.Digest()
		ds.Set(data)
		uop := newUploadOp(c, d)
		uploads[d] = uop
		c.knownDigests.Store(d, uop)
		batchReq.Requests = append(batchReq.Requests, &rpb.BatchUpdateBlobsRequest_Request{
			Digest: d.Proto(),
			Data:   p,
		})
	}
	return &batchUpdateTestEnv{
		c:         c,
		casClient: rpb.NewContentAddressableStorageClient(c.casConn),
		batchReq:  batchReq,
		uploads:   uploads,
		ds:        ds,
		missing:   &missingBlobs{},
	}
}

func (e *batchUpdateTestEnv) process(ctx context.Context) error {
	return e.c.processBatchUpdateBlobsReq(ctx, e.casClient, e.batchReq, e.uploads, e.ds, e.missing)
}

func (e *batchUpdateTestEnv) uploadOpState(d digest.Digest) uploadOpState {
	return inspectUploadOp(e.c, e.uploads, d)
}

func batchUpdateRespEntry(d digest.Digest, code codes.Code, msg string) *rpb.BatchUpdateBlobsResponse_Response {
	return &rpb.BatchUpdateBlobsResponse_Response{
		Digest: d.Proto(),
		Status: &statuspb.Status{Code: int32(code), Message: msg},
	}
}

type uploadOpState struct {
	done  bool
	code  codes.Code
	known string
}

func inspectUploadOp(c *Client, uploads map[digest.Digest]*uploadOp, d digest.Digest) uploadOpState {
	uop := uploads[d]
	st := uploadOpState{known: "absent"}
	select {
	case <-uop.ch:
		st.done = true
		st.code = status.Code(uop.err)
	default:
	}
	if v, ok := c.knownDigests.Load(d); ok {
		switch v.(type) {
		case bool:
			st.known = "known"
		case *uploadOp:
			st.known = "pending"
		default:
			st.known = fmt.Sprintf("%T", v)
		}
	}
	return st
}

func TestProcessBatchUpdateBlobsReq_PerBlobTransientRetry(t *testing.T) {
	t.Parallel()
	pA, pB, pC := []byte("blob-a"), []byte("blob-bb"), []byte("blob-ccc")
	dA := digest.SHA256.FromBytes(pA)
	dB := digest.SHA256.FromBytes(pB)
	dC := digest.SHA256.FromBytes(pC)

	fake := &fakeBatchUpdateCAS{
		updateFn: func(_ context.Context, _ *rpb.BatchUpdateBlobsRequest, call int) (*rpb.BatchUpdateBlobsResponse, error) {
			switch call {
			case 0:
				return &rpb.BatchUpdateBlobsResponse{
					Responses: []*rpb.BatchUpdateBlobsResponse_Response{
						batchUpdateRespEntry(dA, codes.OK, ""),
						batchUpdateRespEntry(dB, codes.Unavailable, "transient b"),
						batchUpdateRespEntry(dC, codes.Aborted, "aborted c"),
					},
				}, nil
			case 1:
				return &rpb.BatchUpdateBlobsResponse{
					Responses: []*rpb.BatchUpdateBlobsResponse_Response{
						batchUpdateRespEntry(dB, codes.OK, ""),
						batchUpdateRespEntry(dC, codes.Internal, "internal c"),
					},
				}, nil
			default:
				return &rpb.BatchUpdateBlobsResponse{
					Responses: []*rpb.BatchUpdateBlobsResponse_Response{
						batchUpdateRespEntry(dC, codes.OK, ""),
					},
				}, nil
			}
		},
	}
	ctx := t.Context()
	env := newBatchUpdateTestEnv(ctx, t, fake, Option{MaxRetries: 3}, pA, pB, pC)

	if err := env.process(ctx); err != nil {
		t.Fatalf("processBatchUpdateBlobsReq() = %v, want nil", err)
	}
	if got := env.missing.get(); len(got) != 0 {
		t.Errorf("processBatchUpdateBlobsReq() missingBlobs = %v, want empty", got)
	}
	wantBatches := [][]digest.Digest{
		{dA, dB, dC},
		{dB, dC},
		{dC},
	}
	if diff := cmp.Diff(wantBatches, fake.updateDigestBatches()); diff != "" {
		t.Errorf("BatchUpdateBlobs digest batches mismatch (-want +got):\n%s", diff)
	}
	wantOK := uploadOpState{done: true, code: codes.OK, known: "known"}
	for _, d := range []digest.Digest{dA, dB, dC} {
		if got := env.uploadOpState(d); got != wantOK {
			t.Errorf("uploadOp[%s] = %+v, want %+v", d, got, wantOK)
		}
	}
	stats := env.c.m.Stats()
	wantBytes := int64(len(pA) + len(pB) + len(pC))
	if stats.WOps != 3 || stats.WErrs != 0 || stats.WBytes != wantBytes {
		t.Errorf("iometrics = (WOps=%d, WErrs=%d, WBytes=%d), want (3, 0, %d)", stats.WOps, stats.WErrs, stats.WBytes, wantBytes)
	}
}

func TestProcessBatchUpdateBlobsReq_PerBlobDeadlineExceededNotRetried(t *testing.T) {
	t.Parallel()
	pA, pB := []byte("ok-blob"), []byte("timeout-blob")
	dA := digest.SHA256.FromBytes(pA)
	dB := digest.SHA256.FromBytes(pB)

	fake := &fakeBatchUpdateCAS{
		updateFn: func(_ context.Context, _ *rpb.BatchUpdateBlobsRequest, _ int) (*rpb.BatchUpdateBlobsResponse, error) {
			return &rpb.BatchUpdateBlobsResponse{
				Responses: []*rpb.BatchUpdateBlobsResponse_Response{
					batchUpdateRespEntry(dA, codes.OK, ""),
					batchUpdateRespEntry(dB, codes.DeadlineExceeded, "per-blob timeout"),
				},
			}, nil
		},
	}
	ctx := t.Context()
	env := newBatchUpdateTestEnv(ctx, t, fake, Option{MaxRetries: 2}, pA, pB)

	if err := env.process(ctx); err != nil {
		t.Fatalf("processBatchUpdateBlobsReq() = %v, want nil", err)
	}
	if diff := cmp.Diff([][]digest.Digest{{dA, dB}}, fake.updateDigestBatches()); diff != "" {
		t.Errorf("BatchUpdateBlobs digest batches mismatch (-want +got):\n%s", diff)
	}
	mbs := env.missing.get()
	if len(mbs) != 1 || mbs[0].Digest != dB || status.Code(mbs[0].Err) != codes.DeadlineExceeded {
		t.Errorf("processBatchUpdateBlobsReq() missingBlobs = %v, want [{%s DeadlineExceeded}]", mbs, dB)
	}
	wantStates := map[digest.Digest]uploadOpState{
		dA: {done: true, code: codes.OK, known: "known"},
		dB: {done: true, code: codes.DeadlineExceeded, known: "absent"},
	}
	for d, want := range wantStates {
		if got := env.uploadOpState(d); got != want {
			t.Errorf("uploadOp[%s] = %+v, want %+v", d, got, want)
		}
	}
}

func TestProcessBatchUpdateBlobsReq_MixedPermanentAndTransient(t *testing.T) {
	t.Parallel()
	pA, pB, pC := []byte("ok-blob"), []byte("bad-blob"), []byte("retry-blob")
	dA := digest.SHA256.FromBytes(pA)
	dB := digest.SHA256.FromBytes(pB)
	dC := digest.SHA256.FromBytes(pC)

	fake := &fakeBatchUpdateCAS{
		updateFn: func(_ context.Context, _ *rpb.BatchUpdateBlobsRequest, call int) (*rpb.BatchUpdateBlobsResponse, error) {
			if call == 0 {
				return &rpb.BatchUpdateBlobsResponse{
					Responses: []*rpb.BatchUpdateBlobsResponse_Response{
						batchUpdateRespEntry(dA, codes.OK, ""),
						batchUpdateRespEntry(dB, codes.InvalidArgument, "digest mismatch"),
						batchUpdateRespEntry(dC, codes.ResourceExhausted, "throttled"),
					},
				}, nil
			}
			return &rpb.BatchUpdateBlobsResponse{
				Responses: []*rpb.BatchUpdateBlobsResponse_Response{
					batchUpdateRespEntry(dC, codes.OK, ""),
				},
			}, nil
		},
	}
	ctx := t.Context()
	env := newBatchUpdateTestEnv(ctx, t, fake, Option{MaxRetries: 2}, pA, pB, pC)

	if err := env.process(ctx); err != nil {
		t.Fatalf("processBatchUpdateBlobsReq() = %v, want nil", err)
	}
	wantBatches := [][]digest.Digest{
		{dA, dB, dC},
		{dC},
	}
	if diff := cmp.Diff(wantBatches, fake.updateDigestBatches()); diff != "" {
		t.Errorf("BatchUpdateBlobs digest batches mismatch (-want +got):\n%s", diff)
	}
	mbs := env.missing.get()
	if len(mbs) != 1 || mbs[0].Digest != dB || status.Code(mbs[0].Err) != codes.InvalidArgument {
		t.Errorf("processBatchUpdateBlobsReq() missingBlobs = %v, want [{%s InvalidArgument}]", mbs, dB)
	}
	wantStates := map[digest.Digest]uploadOpState{
		dA: {done: true, code: codes.OK, known: "known"},
		dB: {done: true, code: codes.InvalidArgument, known: "absent"},
		dC: {done: true, code: codes.OK, known: "known"},
	}
	for d, want := range wantStates {
		if got := env.uploadOpState(d); got != want {
			t.Errorf("uploadOp[%s] = %+v, want %+v", d, got, want)
		}
	}
	stats := env.c.m.Stats()
	if stats.WOps != 3 || stats.WErrs != 1 {
		t.Errorf("iometrics = (WOps=%d, WErrs=%d), want (3, 1)", stats.WOps, stats.WErrs)
	}
}

func TestProcessBatchUpdateBlobsReq_NoResponseMissingRetries(t *testing.T) {
	t.Parallel()
	pA, pB := []byte("acked"), []byte("omitted")
	dA := digest.SHA256.FromBytes(pA)
	dB := digest.SHA256.FromBytes(pB)

	fake := &fakeBatchUpdateCAS{
		updateFn: func(_ context.Context, _ *rpb.BatchUpdateBlobsRequest, call int) (*rpb.BatchUpdateBlobsResponse, error) {
			if call == 0 {
				return &rpb.BatchUpdateBlobsResponse{
					Responses: []*rpb.BatchUpdateBlobsResponse_Response{
						batchUpdateRespEntry(dA, codes.OK, ""),
					},
				}, nil
			}
			return &rpb.BatchUpdateBlobsResponse{
				Responses: []*rpb.BatchUpdateBlobsResponse_Response{
					batchUpdateRespEntry(dB, codes.OK, ""),
				},
			}, nil
		},
		missingFn: func(_ context.Context, req *rpb.FindMissingBlobsRequest, _ int) (*rpb.FindMissingBlobsResponse, error) {
			return &rpb.FindMissingBlobsResponse{
				MissingBlobDigests: req.GetBlobDigests(),
			}, nil
		},
	}
	ctx := t.Context()
	env := newBatchUpdateTestEnv(ctx, t, fake, Option{MaxRetries: 2}, pA, pB)

	if err := env.process(ctx); err != nil {
		t.Fatalf("processBatchUpdateBlobsReq() = %v, want nil", err)
	}
	if got := env.missing.get(); len(got) != 0 {
		t.Errorf("processBatchUpdateBlobsReq() missingBlobs = %v, want empty", got)
	}
	wantBatches := [][]digest.Digest{
		{dA, dB},
		{dB},
	}
	if diff := cmp.Diff(wantBatches, fake.updateDigestBatches()); diff != "" {
		t.Errorf("BatchUpdateBlobs digest batches mismatch (-want +got):\n%s", diff)
	}
	if got := fake.missingCallCount(); got != 1 {
		t.Errorf("FindMissingBlobs calls = %d, want 1", got)
	}
	wantOK := uploadOpState{done: true, code: codes.OK, known: "known"}
	for _, d := range []digest.Digest{dA, dB} {
		if got := env.uploadOpState(d); got != wantOK {
			t.Errorf("uploadOp[%s] = %+v, want %+v", d, got, wantOK)
		}
	}
}

func TestProcessBatchUpdateBlobsReq_NoResponseExistsSkipsRetry(t *testing.T) {
	t.Parallel()
	pA, pB := []byte("acked"), []byte("exists-in-cas")
	dA := digest.SHA256.FromBytes(pA)
	dB := digest.SHA256.FromBytes(pB)

	fake := &fakeBatchUpdateCAS{
		updateFn: func(_ context.Context, _ *rpb.BatchUpdateBlobsRequest, _ int) (*rpb.BatchUpdateBlobsResponse, error) {
			return &rpb.BatchUpdateBlobsResponse{
				Responses: []*rpb.BatchUpdateBlobsResponse_Response{
					batchUpdateRespEntry(dA, codes.OK, ""),
				},
			}, nil
		},
		missingFn: func(_ context.Context, _ *rpb.FindMissingBlobsRequest, _ int) (*rpb.FindMissingBlobsResponse, error) {
			return &rpb.FindMissingBlobsResponse{}, nil
		},
	}
	ctx := t.Context()
	env := newBatchUpdateTestEnv(ctx, t, fake, Option{MaxRetries: 2}, pA, pB)

	if err := env.process(ctx); err != nil {
		t.Fatalf("processBatchUpdateBlobsReq() = %v, want nil", err)
	}
	if got := env.missing.get(); len(got) != 0 {
		t.Errorf("processBatchUpdateBlobsReq() missingBlobs = %v, want empty", got)
	}
	if diff := cmp.Diff([][]digest.Digest{{dA, dB}}, fake.updateDigestBatches()); diff != "" {
		t.Errorf("BatchUpdateBlobs digest batches mismatch (-want +got):\n%s", diff)
	}
	wantOK := uploadOpState{done: true, code: codes.OK, known: "known"}
	for _, d := range []digest.Digest{dA, dB} {
		if got := env.uploadOpState(d); got != wantOK {
			t.Errorf("uploadOp[%s] = %+v, want %+v", d, got, wantOK)
		}
	}
	stats := env.c.m.Stats()
	wantBytes := int64(len(pA) + len(pB))
	if stats.WOps != 2 || stats.WErrs != 0 || stats.WBytes != wantBytes {
		t.Errorf("iometrics = (WOps=%d, WErrs=%d, WBytes=%d), want (2, 0, %d)", stats.WOps, stats.WErrs, stats.WBytes, wantBytes)
	}
}

func TestProcessBatchUpdateBlobsReq_NoResponseRecheckTimeoutRetries(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		pA, pB := []byte("acked"), []byte("recheck-timeout")
		dA := digest.SHA256.FromBytes(pA)
		dB := digest.SHA256.FromBytes(pB)

		fake := &fakeBatchUpdateCAS{
			updateFn: func(_ context.Context, _ *rpb.BatchUpdateBlobsRequest, _ int) (*rpb.BatchUpdateBlobsResponse, error) {
				return &rpb.BatchUpdateBlobsResponse{
					Responses: []*rpb.BatchUpdateBlobsResponse_Response{
						batchUpdateRespEntry(dA, codes.OK, ""),
					},
				}, nil
			},
			missingFn: func(_ context.Context, _ *rpb.FindMissingBlobsRequest, _ int) (*rpb.FindMissingBlobsResponse, error) {
				return nil, status.Error(codes.DeadlineExceeded, "find missing timed out")
			},
		}
		ctx := t.Context()
		env := newBatchUpdateTestEnv(ctx, t, fake, Option{MaxRetries: 2}, pA, pB)

		err := env.process(ctx)
		if _, ok := errors.AsType[LookupError](err); !ok {
			t.Fatalf("processBatchUpdateBlobsReq() = %v, want LookupError", err)
		}
		gotMissing := env.missing.get()
		if len(gotMissing) != 1 || gotMissing[0].Digest != dB {
			t.Fatalf("processBatchUpdateBlobsReq() missingBlobs = %v, want 1 entry for %s", gotMissing, dB)
		}
		if _, ok := errors.AsType[LookupError](gotMissing[0].Err); !ok {
			t.Errorf("missingBlobs[0].Err = %v, want LookupError", gotMissing[0].Err)
		}
		wantBatches := [][]digest.Digest{
			{dA, dB},
		}
		if diff := cmp.Diff(wantBatches, fake.updateDigestBatches()); diff != "" {
			t.Errorf("BatchUpdateBlobs digest batches mismatch (-want +got):\n%s", diff)
		}
		if got, want := env.uploadOpState(dA), (uploadOpState{done: true, code: codes.OK, known: "known"}); got != want {
			t.Errorf("uploadOp[%s] = %+v, want %+v", dA, got, want)
		}
		if got, want := env.uploadOpState(dB), (uploadOpState{done: true, code: codes.Unknown, known: "absent"}); got != want {
			t.Errorf("uploadOp[%s] = %+v, want %+v", dB, got, want)
		}
	})
}

func TestProcessBatchUpdateBlobsReq_NoResponseRecheckNonRetriable(t *testing.T) {
	t.Parallel()
	pA, pB := []byte("acked"), []byte("recheck-invalid")
	dA := digest.SHA256.FromBytes(pA)
	dB := digest.SHA256.FromBytes(pB)

	fake := &fakeBatchUpdateCAS{
		updateFn: func(_ context.Context, _ *rpb.BatchUpdateBlobsRequest, _ int) (*rpb.BatchUpdateBlobsResponse, error) {
			return &rpb.BatchUpdateBlobsResponse{
				Responses: []*rpb.BatchUpdateBlobsResponse_Response{
					batchUpdateRespEntry(dA, codes.OK, ""),
				},
			}, nil
		},
		missingFn: func(_ context.Context, _ *rpb.FindMissingBlobsRequest, _ int) (*rpb.FindMissingBlobsResponse, error) {
			return nil, status.Error(codes.InvalidArgument, "bad request")
		},
	}
	ctx := t.Context()
	env := newBatchUpdateTestEnv(ctx, t, fake, Option{MaxRetries: 2}, pA, pB)

	if err := env.process(ctx); err != nil {
		t.Fatalf("processBatchUpdateBlobsReq() = %v, want nil", err)
	}
	if diff := cmp.Diff([][]digest.Digest{{dA, dB}}, fake.updateDigestBatches()); diff != "" {
		t.Errorf("BatchUpdateBlobs digest batches mismatch (-want +got):\n%s", diff)
	}
	mbs := env.missing.get()
	if len(mbs) != 1 || mbs[0].Digest != dB || status.Code(mbs[0].Err) != codes.InvalidArgument {
		t.Errorf("processBatchUpdateBlobsReq() missingBlobs = %v, want [{%s InvalidArgument}]", mbs, dB)
	}
	wantStates := map[digest.Digest]uploadOpState{
		dA: {done: true, code: codes.OK, known: "known"},
		dB: {done: true, code: codes.InvalidArgument, known: "absent"},
	}
	for d, want := range wantStates {
		if got := env.uploadOpState(d); got != want {
			t.Errorf("uploadOp[%s] = %+v, want %+v", d, got, want)
		}
	}
}

func TestProcessBatchUpdateBlobsReq_PerBlobRetryExhausted(t *testing.T) {
	t.Parallel()
	pA, pB := []byte("ok-once"), []byte("always-unavailable")
	dA := digest.SHA256.FromBytes(pA)
	dB := digest.SHA256.FromBytes(pB)

	fake := &fakeBatchUpdateCAS{
		updateFn: func(_ context.Context, req *rpb.BatchUpdateBlobsRequest, _ int) (*rpb.BatchUpdateBlobsResponse, error) {
			resp := &rpb.BatchUpdateBlobsResponse{}
			for _, r := range req.GetRequests() {
				d := digest.FromProto(r.GetDigest())
				if d == dA {
					resp.Responses = append(resp.Responses, batchUpdateRespEntry(d, codes.OK, ""))
				} else {
					resp.Responses = append(resp.Responses, batchUpdateRespEntry(d, codes.Unavailable, "still unavailable"))
				}
			}
			return resp, nil
		},
	}
	ctx := t.Context()
	env := newBatchUpdateTestEnv(ctx, t, fake, Option{MaxRetries: 2}, pA, pB)

	if err := env.process(ctx); err != nil {
		t.Fatalf("processBatchUpdateBlobsReq() = %v, want nil", err)
	}
	wantBatches := [][]digest.Digest{
		{dA, dB},
		{dB},
		{dB},
	}
	if diff := cmp.Diff(wantBatches, fake.updateDigestBatches()); diff != "" {
		t.Errorf("BatchUpdateBlobs digest batches mismatch (-want +got):\n%s", diff)
	}
	mbs := env.missing.get()
	if len(mbs) != 1 || mbs[0].Digest != dB || status.Code(mbs[0].Err) != codes.Unavailable {
		t.Errorf("processBatchUpdateBlobsReq() missingBlobs = %v, want [{%s Unavailable}]", mbs, dB)
	}
	wantStates := map[digest.Digest]uploadOpState{
		dA: {done: true, code: codes.OK, known: "known"},
		dB: {done: true, code: codes.Unavailable, known: "absent"},
	}
	for d, want := range wantStates {
		if got := env.uploadOpState(d); got != want {
			t.Errorf("uploadOp[%s] = %+v, want %+v", d, got, want)
		}
	}
	stats := env.c.m.Stats()
	if stats.WOps != 2 || stats.WErrs != 1 {
		t.Errorf("iometrics = (WOps=%d, WErrs=%d), want (2, 1)", stats.WOps, stats.WErrs)
	}
}

func TestProcessBatchUpdateBlobsReq_NoResponseRetryExhausted(t *testing.T) {
	t.Parallel()
	pA := []byte("always-omitted")
	dA := digest.SHA256.FromBytes(pA)

	fake := &fakeBatchUpdateCAS{
		updateFn: func(_ context.Context, _ *rpb.BatchUpdateBlobsRequest, _ int) (*rpb.BatchUpdateBlobsResponse, error) {
			return &rpb.BatchUpdateBlobsResponse{}, nil
		},
		missingFn: func(_ context.Context, req *rpb.FindMissingBlobsRequest, _ int) (*rpb.FindMissingBlobsResponse, error) {
			return &rpb.FindMissingBlobsResponse{
				MissingBlobDigests: req.GetBlobDigests(),
			}, nil
		},
	}
	ctx := t.Context()
	env := newBatchUpdateTestEnv(ctx, t, fake, Option{MaxRetries: 2}, pA)

	if err := env.process(ctx); err != nil {
		t.Fatalf("processBatchUpdateBlobsReq() = %v, want nil", err)
	}
	wantBatches := [][]digest.Digest{
		{dA},
		{dA},
		{dA},
	}
	if diff := cmp.Diff(wantBatches, fake.updateDigestBatches()); diff != "" {
		t.Errorf("BatchUpdateBlobs digest batches mismatch (-want +got):\n%s", diff)
	}
	mbs := env.missing.get()
	if len(mbs) != 1 || mbs[0].Digest != dA || !errors.Is(mbs[0].Err, errUploadNoResponse) {
		t.Errorf("processBatchUpdateBlobsReq() missingBlobs = %v, want [{%s %v}]", mbs, dA, errUploadNoResponse)
	}
	want := uploadOpState{done: true, code: codes.Unavailable, known: "absent"}
	if got := env.uploadOpState(dA); got != want {
		t.Errorf("uploadOp[%s] = %+v, want %+v", dA, got, want)
	}
}

func TestProcessBatchUpdateBlobsReq_RPCUnavailableThenOK(t *testing.T) {
	t.Parallel()
	pA, pB := []byte("a"), []byte("b")
	dA := digest.SHA256.FromBytes(pA)
	dB := digest.SHA256.FromBytes(pB)

	fake := &fakeBatchUpdateCAS{
		updateFn: func(_ context.Context, _ *rpb.BatchUpdateBlobsRequest, call int) (*rpb.BatchUpdateBlobsResponse, error) {
			if call == 0 {
				return nil, status.Error(codes.Unavailable, "transient rpc error")
			}
			return &rpb.BatchUpdateBlobsResponse{
				Responses: []*rpb.BatchUpdateBlobsResponse_Response{
					batchUpdateRespEntry(dA, codes.OK, ""),
					batchUpdateRespEntry(dB, codes.OK, ""),
				},
			}, nil
		},
	}
	ctx := t.Context()
	env := newBatchUpdateTestEnv(ctx, t, fake, Option{MaxRetries: 2}, pA, pB)

	if err := env.process(ctx); err != nil {
		t.Fatalf("processBatchUpdateBlobsReq() = %v, want nil", err)
	}
	wantBatches := [][]digest.Digest{
		{dA, dB},
		{dA, dB},
	}
	if diff := cmp.Diff(wantBatches, fake.updateDigestBatches()); diff != "" {
		t.Errorf("BatchUpdateBlobs digest batches mismatch (-want +got):\n%s", diff)
	}
	wantOK := uploadOpState{done: true, code: codes.OK, known: "known"}
	for _, d := range []digest.Digest{dA, dB} {
		if got := env.uploadOpState(d); got != wantOK {
			t.Errorf("uploadOp[%s] = %+v, want %+v", d, got, wantOK)
		}
	}
}

func TestProcessBatchUpdateBlobsReq_RPCError(t *testing.T) {
	for _, tc := range []struct {
		name       string
		maxRetries int
		rpcCode    codes.Code
		wantCalls  int
	}{
		{
			name:       "non_retriable",
			maxRetries: 2,
			rpcCode:    codes.InvalidArgument,
			wantCalls:  1,
		},
		{
			name:       "auth_retried_once",
			maxRetries: 5,
			rpcCode:    codes.PermissionDenied,
			wantCalls:  2,
		},
		{
			name:       "deadline_exceeded_not_retried",
			maxRetries: 2,
			rpcCode:    codes.DeadlineExceeded,
			wantCalls:  1,
		},
		{
			name:       "unavailable_exhausted",
			maxRetries: 2,
			rpcCode:    codes.Unavailable,
			wantCalls:  3,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := &fakeBatchUpdateCAS{
				updateFn: func(_ context.Context, _ *rpb.BatchUpdateBlobsRequest, _ int) (*rpb.BatchUpdateBlobsResponse, error) {
					return nil, status.Error(tc.rpcCode, "rpc failure")
				},
			}
			ctx := t.Context()
			env := newBatchUpdateTestEnv(ctx, t, fake, Option{MaxRetries: tc.maxRetries}, []byte("a"))

			err := env.process(ctx)
			if got := status.Code(err); got != tc.rpcCode {
				t.Errorf("processBatchUpdateBlobsReq() err = %v (code=%v), want code %v", err, got, tc.rpcCode)
			}
			if got := len(fake.updateDigestBatches()); got != tc.wantCalls {
				t.Errorf("BatchUpdateBlobs calls for %v = %d, want %d", tc.rpcCode, got, tc.wantCalls)
			}
		})
	}
}

func TestProcessBatchUpdateBlobsReq_PartialOKThenRPCError(t *testing.T) {
	t.Parallel()
	pA, pB := []byte("first-ok"), []byte("second-rpc-fail")
	dA := digest.SHA256.FromBytes(pA)
	dB := digest.SHA256.FromBytes(pB)

	fake := &fakeBatchUpdateCAS{
		updateFn: func(_ context.Context, _ *rpb.BatchUpdateBlobsRequest, call int) (*rpb.BatchUpdateBlobsResponse, error) {
			if call == 0 {
				return &rpb.BatchUpdateBlobsResponse{
					Responses: []*rpb.BatchUpdateBlobsResponse_Response{
						batchUpdateRespEntry(dA, codes.OK, ""),
						batchUpdateRespEntry(dB, codes.Unavailable, "retry b"),
					},
				}, nil
			}
			return nil, status.Error(codes.InvalidArgument, "rpc failure on retry")
		},
	}
	ctx := t.Context()
	env := newBatchUpdateTestEnv(ctx, t, fake, Option{MaxRetries: 2}, pA, pB)

	err := env.process(ctx)
	if got := status.Code(err); got != codes.InvalidArgument {
		t.Errorf("processBatchUpdateBlobsReq() = %v (code=%v), want code InvalidArgument", err, got)
	}
	wantBatches := [][]digest.Digest{
		{dA, dB},
		{dB},
	}
	if diff := cmp.Diff(wantBatches, fake.updateDigestBatches()); diff != "" {
		t.Errorf("BatchUpdateBlobs digest batches mismatch (-want +got):\n%s", diff)
	}
	// Blob A already succeeded in attempt 0 and must remain done.
	wantA := uploadOpState{done: true, code: codes.OK, known: "known"}
	if got := env.uploadOpState(dA); got != wantA {
		t.Errorf("uploadOp[%s] = %+v, want %+v", dA, got, wantA)
	}
}

func TestProcessBatchUpdateBlobsReq_ContextCanceledAfterResponse(t *testing.T) {
	t.Parallel()
	pA := []byte("cancel-after-response")
	dA := digest.SHA256.FromBytes(pA)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	fake := &fakeBatchUpdateCAS{
		updateFn: func(_ context.Context, _ *rpb.BatchUpdateBlobsRequest, _ int) (*rpb.BatchUpdateBlobsResponse, error) {
			return &rpb.BatchUpdateBlobsResponse{
				Responses: []*rpb.BatchUpdateBlobsResponse_Response{
					batchUpdateRespEntry(dA, codes.Unavailable, "transient"),
				},
			}, nil
		},
	}
	interceptor := grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		err := invoker(ctx, method, req, reply, cc, opts...)
		if method == rpb.ContentAddressableStorage_BatchUpdateBlobs_FullMethodName {
			cancel()
		}
		return err
	})
	c := newBatchReadTestClient(t.Context(), t, fake, Option{MaxRetries: 5}, interceptor)
	ds := blob.NewStore()
	ds.Set(blob.FromBytes(digest.SHA256, "blob-0", pA))
	uop := newUploadOp(c, dA)
	uploads := map[digest.Digest]*uploadOp{dA: uop}
	c.knownDigests.Store(dA, uop)
	batchReq := &rpb.BatchUpdateBlobsRequest{
		InstanceName:   c.opt.Instance,
		DigestFunction: c.digestFn.Value(),
		Requests:       []*rpb.BatchUpdateBlobsRequest_Request{{Digest: dA.Proto(), Data: pA}},
	}
	missing := &missingBlobs{}

	err := c.processBatchUpdateBlobsReq(ctx, rpb.NewContentAddressableStorageClient(c.casConn), batchReq, uploads, ds, missing)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("processBatchUpdateBlobsReq() = %v, want context.Canceled", err)
	}
	if got := len(fake.updateDigestBatches()); got != 1 {
		t.Errorf("BatchUpdateBlobs calls = %d, want 1", got)
	}
	if got := missing.get(); len(got) != 0 {
		t.Errorf("processBatchUpdateBlobsReq() missingBlobs = %v, want empty", got)
	}
	want := uploadOpState{done: false, known: "pending"}
	if got := inspectUploadOp(c, uploads, dA); got != want {
		t.Errorf("uploadOp[%s] = %+v, want %+v", dA, got, want)
	}
}

func TestProcessBatchUpdateBlobsReq_ContextCanceledDuringBackoff(t *testing.T) {
	t.Parallel()
	pA := []byte("cancel-during-backoff")
	dA := digest.SHA256.FromBytes(pA)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	fake := &fakeBatchUpdateCAS{
		updateFn: func(_ context.Context, _ *rpb.BatchUpdateBlobsRequest, _ int) (*rpb.BatchUpdateBlobsResponse, error) {
			return &rpb.BatchUpdateBlobsResponse{
				Responses: []*rpb.BatchUpdateBlobsResponse_Response{
					batchUpdateRespEntry(dA, codes.Unavailable, "transient"),
				},
			}, nil
		},
	}
	interceptor := grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		err := invoker(ctx, method, req, reply, cc, opts...)
		if method == rpb.ContentAddressableStorage_BatchUpdateBlobs_FullMethodName {
			time.AfterFunc(50*time.Millisecond, cancel)
		}
		return err
	})
	c := newBatchReadTestClient(t.Context(), t, fake, Option{MaxRetries: 5}, interceptor)
	ds := blob.NewStore()
	ds.Set(blob.FromBytes(digest.SHA256, "blob-0", pA))
	uop := newUploadOp(c, dA)
	uploads := map[digest.Digest]*uploadOp{dA: uop}
	c.knownDigests.Store(dA, uop)
	batchReq := &rpb.BatchUpdateBlobsRequest{
		InstanceName:   c.opt.Instance,
		DigestFunction: c.digestFn.Value(),
		Requests:       []*rpb.BatchUpdateBlobsRequest_Request{{Digest: dA.Proto(), Data: pA}},
	}
	missing := &missingBlobs{}

	err := c.processBatchUpdateBlobsReq(ctx, rpb.NewContentAddressableStorageClient(c.casConn), batchReq, uploads, ds, missing)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("processBatchUpdateBlobsReq() = %v, want context.Canceled", err)
	}
	if got := len(fake.updateDigestBatches()); got != 1 {
		t.Errorf("BatchUpdateBlobs calls = %d, want 1", got)
	}
}

// TestProcessBatchUpdateBlobsReq_LargeBatchRPCErrorWithServiceConfig verifies
// that batches larger than grpc-go's 256 KiB default maxRetryRPCBufferSize
// (which gRPC commits on SendMsg and does not retry via service_config.json)
// are still retried by processBatchUpdateBlobsReq.
func TestProcessBatchUpdateBlobsReq_LargeBatchRPCErrorWithServiceConfig(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	payload := bytes.Repeat([]byte("x"), 512*1024)
	d := digest.SHA256.FromBytes(payload)

	fake := &fakeBatchUpdateCAS{
		updateFn: func(_ context.Context, _ *rpb.BatchUpdateBlobsRequest, call int) (*rpb.BatchUpdateBlobsResponse, error) {
			if call == 0 {
				return nil, status.Error(codes.Unavailable, "transient error on large batch")
			}
			return &rpb.BatchUpdateBlobsResponse{
				Responses: []*rpb.BatchUpdateBlobsResponse_Response{
					batchUpdateRespEntry(d, codes.OK, ""),
				},
			}, nil
		},
	}

	lis := bufconn.Listen(2 << 20)
	srv := grpc.NewServer()
	rpb.RegisterContentAddressableStorageServer(srv, fake)
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)

	var clientCalls atomic.Int32
	countInterceptor := grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if method == rpb.ContentAddressableStorage_BatchUpdateBlobs_FullMethodName {
			clientCalls.Add(1)
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	})
	dopts := append(DialOptions(keepalive.ClientParameters{}),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		countInterceptor,
	)
	conn, err := grpc.NewClient("passthrough:///bufnet", dopts...)
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	c, err := NewFromConn(ctx, Option{
		Instance:   "projects/test/instances/default",
		MaxRetries: 2,
	}, cred.Cred{}, conn, conn, conn)
	if err != nil {
		conn.Close()
		t.Fatalf("NewFromConn: %v", err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("Client.Close: %v", err)
		}
	})

	ds := blob.NewStore()
	data := blob.FromBytes(digest.SHA256, "large-batch-blob", payload)
	ds.Set(data)
	uop := newUploadOp(c, d)
	uploads := map[digest.Digest]*uploadOp{d: uop}
	c.knownDigests.Store(d, uop)
	batchReq := &rpb.BatchUpdateBlobsRequest{
		InstanceName:   c.opt.Instance,
		DigestFunction: c.digestFn.Value(),
		Requests: []*rpb.BatchUpdateBlobsRequest_Request{
			{Digest: d.Proto(), Data: payload},
		},
	}
	missing := &missingBlobs{}
	casClient := rpb.NewContentAddressableStorageClient(c.casConn)

	if err := c.processBatchUpdateBlobsReq(ctx, casClient, batchReq, uploads, ds, missing); err != nil {
		t.Fatalf("processBatchUpdateBlobsReq() = %v, want nil", err)
	}
	if got := missing.get(); len(got) != 0 {
		t.Errorf("processBatchUpdateBlobsReq() missingBlobs = %v, want empty", got)
	}
	if got := clientCalls.Load(); got != 2 {
		t.Errorf("client BatchUpdateBlobs calls = %d, want 2 (retried by processBatchUpdateBlobsReq, not service config)", got)
	}
	if got := len(fake.updateDigestBatches()); got != 2 {
		t.Errorf("server BatchUpdateBlobs calls = %d, want 2", got)
	}
	want := uploadOpState{done: true, code: codes.OK, known: "known"}
	if got := inspectUploadOp(c, uploads, d); got != want {
		t.Errorf("uploadOp[%s] = %+v, want %+v", d, got, want)
	}
}

// TestProbeBufFitsProbe checks that reading a full probe into a pooled
// probe buffer doesn't grow it: every in-flight download holds one.
func TestProbeBufFitsProbe(t *testing.T) {
	buf := probeBufPool.New().(*bytes.Buffer)
	before := buf.Cap()
	if _, err := io.CopyN(buf, bytes.NewReader(make([]byte, 2*probeSize)), probeSize+1); err != nil {
		t.Fatal(err)
	}
	if got := buf.Cap(); got != before {
		t.Errorf("probe buffer capacity after a full probe = %d; want %d", got, before)
	}
}

// streamTestBlob returns a zstd stream too large for the probe, and its
// payload.
func streamTestBlob(t *testing.T) (compressed, payload []byte) {
	t.Helper()
	rnd := rand.NewChaCha8([32]byte{5})
	payload = make([]byte, 2*probeSize)
	rnd.Read(payload)
	return zstdEncode(t, payload), payload
}

// openStream takes a decoder from p for r. newReader only recycles the
// probe buf, so an empty one stands in for a filled one.
func openStream(ctx context.Context, p *decoderPool, r io.Reader) (*streamDecoder, error) {
	buf := probeBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	rd, err := p.newReader(ctx, r, buf, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	return rd.(*streamDecoder), nil
}

func TestDecoderPool_WaitsForClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &decoderPool{sema: semaphore.New("test-zstd-stream", 2)}
		compressed, payload := streamTestBlob(t)
		var held []*streamDecoder
		for range 2 {
			sd, err := openStream(t.Context(), p, bytes.NewReader(compressed))
			if err != nil {
				t.Fatalf("openStream: %v", err)
			}
			held = append(held, sd)
		}

		got := make(chan []byte)
		go func() {
			sd, err := openStream(t.Context(), p, bytes.NewReader(compressed))
			if err != nil {
				t.Errorf("third openStream: %v", err)
				close(got)
				return
			}
			defer sd.Close()
			b, err := io.ReadAll(sd)
			if err != nil {
				t.Errorf("ReadAll: %v", err)
			}
			got <- b
		}()
		synctest.Wait()
		select {
		case <-got:
			t.Fatal("third stream got a decoder while two of two are lent out")
		default:
		}
		if n := p.sema.NumWaits(); n != 1 {
			t.Errorf("waiting streams = %d; want 1", n)
		}

		held[0].Close()
		if b := <-got; !bytes.Equal(b, payload) {
			t.Errorf("third stream decoded %d bytes; want %d", len(b), len(payload))
		}
		held[1].Close()
		synctest.Wait()
		if n := p.sema.NumServs(); n != 0 {
			t.Errorf("decoders lent out after Close = %d; want 0", n)
		}
	})
}

func TestDecoderPool_CanceledWhileWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &decoderPool{sema: semaphore.New("test-zstd-stream", 1)}
		compressed, _ := streamTestBlob(t)
		held, err := openStream(t.Context(), p, bytes.NewReader(compressed))
		if err != nil {
			t.Fatalf("openStream: %v", err)
		}

		ctx, cancel := context.WithCancelCause(t.Context())
		errc := make(chan error)
		go func() {
			sd, err := openStream(ctx, p, bytes.NewReader(compressed))
			if sd != nil {
				sd.Close()
			}
			errc <- err
		}()
		synctest.Wait()
		wantErr := errors.New("flush watchdog fired")
		cancel(wantErr)
		if err := <-errc; !errors.Is(err, wantErr) {
			t.Errorf("openStream canceled while waiting: err=%v; want %v", err, wantErr)
		}

		ctx, cancel2 := context.WithTimeout(t.Context(), time.Minute)
		defer cancel2()
		if sd, err := openStream(ctx, p, bytes.NewReader(compressed)); !errors.Is(err, context.DeadlineExceeded) {
			if sd != nil {
				sd.Close()
			}
			t.Errorf("openStream with a deadline: err=%v; want %v", err, context.DeadlineExceeded)
		}

		held.Close()
		if n := p.sema.NumServs(); n != 0 {
			t.Errorf("decoders lent out after Close = %d; want 0", n)
		}
	})
}

func TestDecoderPool_ReusesDecoders(t *testing.T) {
	p := &decoderPool{sema: semaphore.New("test-zstd-stream", 1)}
	compressed, payload := streamTestBlob(t)
	decoders := make(map[*zstd.Decoder]bool)
	const n = 100
	for range n {
		sd, err := openStream(t.Context(), p, bytes.NewReader(compressed))
		if err != nil {
			t.Fatalf("openStream: %v", err)
		}
		got, err := io.ReadAll(sd)
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("ReadAll: %d bytes, %v; want %d bytes", len(got), err, len(payload))
		}
		decoders[sd.Decoder] = true
		sd.Close()
	}
	// sync.Pool may drop a returned decoder, and with the race detector
	// it drops a quarter of them on purpose.
	if len(decoders) > n/2 {
		t.Errorf("%d streams used %d decoders; want most decoders reused", n, len(decoders))
	}
}

// A stream that fails mid-way must still give its decoder back, and the
// decoder must decode the next stream correctly.
func TestDecoderPool_ReleasesOnError(t *testing.T) {
	p := &decoderPool{sema: semaphore.New("test-zstd-stream", 1)}
	compressed, payload := streamTestBlob(t)
	for _, tc := range []struct {
		name string
		r    io.Reader
	}{
		{"truncated", bytes.NewReader(compressed[:len(compressed)/2])},
		{"read error", &errAfterReader{data: compressed[:len(compressed)/2], err: errors.New("stream reset")}},
	} {
		sd, err := openStream(t.Context(), p, tc.r)
		if err != nil {
			t.Fatalf("%s: openStream: %v", tc.name, err)
		}
		if _, err := io.Copy(io.Discard, sd); err == nil {
			t.Errorf("%s: decoding succeeded; want an error", tc.name)
		}
		sd.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		sd, err = openStream(ctx, p, bytes.NewReader(compressed))
		cancel()
		if err != nil {
			t.Fatalf("%s: openStream after a failed stream: %v", tc.name, err)
		}
		got, err := io.ReadAll(sd)
		if err != nil || !bytes.Equal(got, payload) {
			t.Errorf("%s: next stream decoded %d bytes, %v; want %d bytes", tc.name, len(got), err, len(payload))
		}
		sd.Close()
	}
}

// A second Close must not give the decoder back again: that would let
// one more decoder than the limit be lent out.
func TestDecoderPool_DoubleClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &decoderPool{sema: semaphore.New("test-zstd-stream", 1)}
		compressed, _ := streamTestBlob(t)
		first, err := openStream(t.Context(), p, bytes.NewReader(compressed))
		if err != nil {
			t.Fatalf("openStream: %v", err)
		}
		first.Close()
		second, err := openStream(t.Context(), p, bytes.NewReader(compressed))
		if err != nil {
			t.Fatalf("openStream: %v", err)
		}
		defer second.Close()
		if err := first.Close(); err != nil {
			t.Errorf("second Close: %v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		if sd, err := openStream(ctx, p, bytes.NewReader(compressed)); err == nil {
			sd.Close()
			t.Error("got a second decoder from a pool of one after a double Close")
		}
	})
}

func TestDecoderPool_ManyStreams(t *testing.T) {
	const limit = 3
	p := &decoderPool{sema: semaphore.New("test-zstd-stream", limit)}
	compressed, payload := streamTestBlob(t)
	var lent, maxLent atomic.Int32
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			sd, err := openStream(t.Context(), p, bytes.NewReader(compressed))
			if err != nil {
				t.Errorf("openStream: %v", err)
				return
			}
			n := lent.Add(1)
			for m := maxLent.Load(); n > m && !maxLent.CompareAndSwap(m, n); m = maxLent.Load() {
			}
			got, err := io.ReadAll(sd)
			if err != nil || !bytes.Equal(got, payload) {
				t.Errorf("ReadAll: %d bytes, %v; want %d bytes", len(got), err, len(payload))
			}
			lent.Add(-1)
			sd.Close()
		})
	}
	wg.Wait()
	if m := maxLent.Load(); m > limit {
		t.Errorf("decoders lent out at once = %d; want at most %d", m, limit)
	}
}

// Client streams through the shared pool and gives the decoder back on
// Close.
func TestNewDecoder_StreamGivesDecoderBack(t *testing.T) {
	c := newZstdTestClient()
	compressed, payload := streamTestBlob(t)
	d := digest.Digest{Hash: "test-stream-pool", SizeBytes: int64(len(payload))}
	before := StreamDecoderSemaphore.NumServs()
	rd, err := c.newDecoder(t.Context(), bytes.NewReader(compressed), d)
	if err != nil {
		t.Fatalf("newDecoder: %v", err)
	}
	if n := StreamDecoderSemaphore.NumServs(); n != before+1 {
		t.Errorf("stream decoders lent out = %d; want %d", n, before+1)
	}
	if _, err := io.Copy(io.Discard, rd); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	rd.Close()
	if n := StreamDecoderSemaphore.NumServs(); n != before {
		t.Errorf("stream decoders lent out after Close = %d; want %d", n, before)
	}
}

// When a waiter acquires a stream decoder within the grace period, it
// keeps the initial stream open without calling reopen and closes that
// stream only when the returned decoder closes.
func TestDecoderPool_GraceWaitKeepsStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &decoderPool{sema: semaphore.New("test-zstd-stream", 1), grace: 15 * time.Second}
		compressed, payload := streamTestBlob(t)
		held, err := openStream(t.Context(), p, bytes.NewReader(compressed))
		if err != nil {
			t.Fatalf("openStream: %v", err)
		}

		var canceled1, reopened atomic.Int32
		ctx, sig := firstbyte.WithSignal(t.Context())
		ctx, wt := monitoring.WithBytestreamWaitTracker(ctx)

		got := make(chan []byte, 1)
		go func() {
			buf := probeBufPool.Get().(*bytes.Buffer)
			buf.Reset()
			rd, err := p.newReader(ctx, bytes.NewReader(compressed), buf,
				func() { canceled1.Add(1) },
				wt,
				func(context.Context) (io.Reader, context.CancelFunc, error) {
					reopened.Add(1)
					return bytes.NewReader(compressed), func() {}, nil
				})
			if err != nil {
				t.Errorf("newReader: %v", err)
				close(got)
				return
			}
			if canceled1.Load() != 0 {
				t.Errorf("stream #1 canceled before Close; want kept open")
			}
			b, err := io.ReadAll(rd)
			if err != nil {
				t.Errorf("ReadAll: %v", err)
			}
			rd.Close()
			got <- b
		}()

		time.Sleep(5 * time.Second)
		if _, paused, _ := sig.PauseState(); !paused {
			t.Error("watchdog should be paused while waiting for decoder")
		}
		if canceled1.Load() != 0 {
			t.Error("stream #1 canceled before grace elapsed")
		}

		held.Close()
		b := <-got
		if !bytes.Equal(b, payload) {
			t.Errorf("decoded %d bytes; want %d", len(b), len(payload))
		}
		if reopened.Load() != 0 {
			t.Errorf("reopened = %d; want 0 for wait within grace", reopened.Load())
		}
		if canceled1.Load() != 1 {
			t.Errorf("stream #1 cancel count after Close = %d; want 1", canceled1.Load())
		}
		if _, paused, _ := sig.PauseState(); paused {
			t.Error("watchdog remained paused after acquire")
		}
		if wt.Skipped() {
			t.Error("wt.Skipped() = true; want false for wait within grace")
		}
		if gotWait := wt.LocalWait(); gotWait != 5*time.Second {
			t.Errorf("wt.LocalWait() = %s; want 5s", gotWait)
		}
	})
}

// When waiting lasts past grace, the parked stream closes at grace while
// keeping its FIFO place on the semaphore, then reopens once a decoder
// frees. Double Close on a reopened decoder (buf == nil) must not double
// release the semaphore slot.
func TestDecoderPool_GraceExpiredClosesAndReopens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &decoderPool{sema: semaphore.New("test-zstd-stream", 1), grace: 15 * time.Second}
		compressed, payload := streamTestBlob(t)
		held, err := openStream(t.Context(), p, bytes.NewReader(compressed))
		if err != nil {
			t.Fatalf("openStream: %v", err)
		}

		var canceled1, canceled2, reopened atomic.Int32
		var pausedAtReopen atomic.Bool
		ctx, sig := firstbyte.WithSignal(t.Context())
		ctx, wt := monitoring.WithBytestreamWaitTracker(ctx)

		sdCh := make(chan *streamDecoder, 1)
		go func() {
			buf := probeBufPool.Get().(*bytes.Buffer)
			buf.Reset()
			rd, err := p.newReader(ctx, bytes.NewReader(compressed), buf,
				func() { canceled1.Add(1) },
				wt,
				func(context.Context) (io.Reader, context.CancelFunc, error) {
					reopened.Add(1)
					_, paused, _ := sig.PauseState()
					pausedAtReopen.Store(paused)
					return bytes.NewReader(compressed), func() { canceled2.Add(1) }, nil
				})
			if err != nil {
				t.Errorf("newReader: %v", err)
				close(sdCh)
				return
			}
			sdCh <- rd.(*streamDecoder)
		}()

		// Advance past the 15 s grace window: stream #1 must close while the
		// waiter remains queued on the semaphore.
		time.Sleep(15 * time.Second)
		synctest.Wait()
		if canceled1.Load() != 1 {
			t.Errorf("stream #1 cancel count at grace = %d; want 1", canceled1.Load())
		}
		if !wt.Skipped() {
			t.Error("wt.Skipped() = false after grace expiry; want true")
		}
		if n := p.sema.NumWaits(); n != 1 {
			t.Errorf("waiting streams after grace = %d; want 1", n)
		}
		if reopened.Load() != 0 {
			t.Errorf("reopened before slot freed = %d; want 0", reopened.Load())
		}

		// Keep waiting past 60 s, then release the held slot.
		time.Sleep(45 * time.Second)
		held.Close()
		sd := <-sdCh
		if sd == nil {
			t.Fatal("nil streamDecoder after reopen")
		}
		if pausedAtReopen.Load() {
			t.Error("watchdog was still paused during reopen; want resumed so stalled stream #2 can abort")
		}
		if reopened.Load() != 1 {
			t.Errorf("reopened = %d; want 1", reopened.Load())
		}
		if sd.buf != nil {
			t.Error("reopened streamDecoder.buf != nil; want nil (probe buf already recycled at grace)")
		}
		got, err := io.ReadAll(sd)
		if err != nil || !bytes.Equal(got, payload) {
			t.Errorf("ReadAll: %d bytes, %v; want %d bytes", len(got), err, len(payload))
		}
		sd.Close()
		if canceled2.Load() != 1 {
			t.Errorf("stream #2 cancel count = %d; want 1", canceled2.Load())
		}

		// Re-acquire and verify a second Close on the reopened sd (buf == nil)
		// does not release the slot held by third.
		third, err := openStream(t.Context(), p, bytes.NewReader(compressed))
		if err != nil {
			t.Fatalf("third openStream: %v", err)
		}
		defer third.Close()
		sd.Close() // must be a no-op
		tctx, tcancel := context.WithTimeout(t.Context(), time.Minute)
		defer tcancel()
		if extra, err := openStream(tctx, p, bytes.NewReader(compressed)); err == nil {
			extra.Close()
			t.Error("got a second decoder after double Close on a reopened streamDecoder")
		}
	})
}

// Waiters that exceed grace stay in the semaphore's FIFO queue rather
// than dropping out and rejoining behind newer arrivals.
func TestDecoderPool_GracePreservesFIFO(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &decoderPool{sema: semaphore.New("test-zstd-stream", 1), grace: 15 * time.Second}
		compressed, _ := streamTestBlob(t)
		held, err := openStream(t.Context(), p, bytes.NewReader(compressed))
		if err != nil {
			t.Fatalf("openStream: %v", err)
		}

		order := make(chan string, 2)
		startWaiter := func(name string) {
			go func() {
				buf := probeBufPool.Get().(*bytes.Buffer)
				buf.Reset()
				rd, err := p.newReader(t.Context(), bytes.NewReader(compressed), buf,
					func() {},
					nil,
					func(context.Context) (io.Reader, context.CancelFunc, error) {
						return bytes.NewReader(compressed), func() {}, nil
					})
				if err != nil {
					t.Errorf("%s newReader: %v", name, err)
					return
				}
				order <- name
				rd.Close()
			}()
		}

		startWaiter("first")
		synctest.Wait()
		time.Sleep(10 * time.Second)
		startWaiter("second")
		synctest.Wait()

		// At t=15s "first" drops its stream, while "second" is still inside
		// grace until t=25s. Release the holder at t=20s: "first" must still
		// win because it never left the FIFO queue.
		time.Sleep(10 * time.Second)
		held.Close()
		got1, got2 := <-order, <-order
		if got1 != "first" || got2 != "second" {
			t.Errorf("acquisition order = [%s, %s]; want [first, second]", got1, got2)
		}
	})
}

// If reopening fails after grace expiry, the semaphore slot must be
// released rather than leaked.
func TestDecoderPool_ReopenErrorReleasesSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &decoderPool{sema: semaphore.New("test-zstd-stream", 1), grace: 15 * time.Second}
		compressed, _ := streamTestBlob(t)
		held, err := openStream(t.Context(), p, bytes.NewReader(compressed))
		if err != nil {
			t.Fatalf("openStream: %v", err)
		}

		wantErr := errors.New("reopen unavailable")
		errc := make(chan error, 1)
		go func() {
			buf := probeBufPool.Get().(*bytes.Buffer)
			buf.Reset()
			_, err := p.newReader(t.Context(), bytes.NewReader(compressed), buf,
				func() {},
				nil,
				func(context.Context) (io.Reader, context.CancelFunc, error) {
					return nil, nil, wantErr
				})
			errc <- err
		}()

		time.Sleep(20 * time.Second)
		held.Close()
		if err := <-errc; !errors.Is(err, wantErr) {
			t.Fatalf("newReader err = %v; want %v", err, wantErr)
		}
		if n := p.sema.NumServs(); n != 0 {
			t.Errorf("decoders lent out after reopen error = %d; want 0", n)
		}
	})
}

// fakeGraceByteStream serves a single zstd blob larger than probeSize and
// tracks concurrent open streams and total opens.
type fakeGraceByteStream struct {
	bpb.UnimplementedByteStreamServer
	data       []byte
	opens      atomic.Int32
	active     atomic.Int32
	streamDone chan struct{}
}

func (f *fakeGraceByteStream) Read(_ *bpb.ReadRequest, stream bpb.ByteStream_ReadServer) error {
	openNum := f.opens.Add(1)
	f.active.Add(1)
	defer func() {
		f.active.Add(-1)
		select {
		case f.streamDone <- struct{}{}:
		default:
		}
	}()
	// Send probeSize+1 first so the client's probe fills immediately.
	first := min(probeSize+1, len(f.data))
	if err := stream.Send(&bpb.ReadResponse{Data: f.data[:first]}); err != nil {
		return err
	}
	if openNum == 1 {
		// Hold stream #1 open until the client's grace timer cancels it.
		<-stream.Context().Done()
		return stream.Context().Err()
	}
	if first < len(f.data) {
		if err := stream.Send(&bpb.ReadResponse{Data: f.data[first:]}); err != nil {
			return err
		}
	}
	return nil
}

// End-to-end test over gRPC: openByteStreamDecoder closes a parked
// ByteStream.Read after grace and reopens it once a stream decoder frees.
func TestOpenByteStreamDecoder_GraceReopenOverGRPC(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		origPool := streamDecoders
		pool := &decoderPool{sema: semaphore.New("test-zstd-grpc", 1), grace: 15 * time.Second}
		streamDecoders = pool
		t.Cleanup(func() { streamDecoders = origPool })

		compressed, payload := streamTestBlob(t)
		lis := bufconn.Listen(1 << 20)
		srv := grpc.NewServer()
		bs := &fakeGraceByteStream{data: compressed, streamDone: make(chan struct{}, 4)}
		bpb.RegisterByteStreamServer(srv, bs)
		go srv.Serve(lis)
		t.Cleanup(srv.Stop)

		conn, err := grpc.NewClient(
			"passthrough:///bufnet",
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
				return lis.DialContext(ctx)
			}),
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithStatsHandler(monitoring.BytestreamStatsHandler()),
			grpc.WithStatsHandler(firstbyte.Handler),
		)
		if err != nil {
			t.Fatalf("grpc.NewClient: %v", err)
		}
		t.Cleanup(func() { conn.Close() })

		c, err := NewFromConn(t.Context(), Option{
			Instance:       "projects/test/instances/default_instance",
			CompressedBlob: 1024,
		}, cred.Cred{}, conn, conn, conn)
		if err != nil {
			t.Fatalf("NewFromConn: %v", err)
		}
		c.opt.compressor = rpb.Compressor_ZSTD

		// Pin the single decoder slot.
		held, err := openStream(t.Context(), pool, bytes.NewReader(compressed))
		if err != nil {
			t.Fatalf("openStream held: %v", err)
		}

		d := digest.Digest{Hash: "grace-grpc", SizeBytes: int64(len(payload))}
		gotCh := make(chan []byte, 1)
		go func() {
			rd, err := c.openByteStreamDecoder(t.Context(), d)
			if err != nil {
				t.Errorf("openByteStreamDecoder: %v", err)
				close(gotCh)
				return
			}
			b, err := io.ReadAll(rd)
			if err != nil {
				t.Errorf("ReadAll: %v", err)
			}
			if err := rd.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
			gotCh <- b
		}()

		// Advance past 15 s grace: stream #1 should be canceled on the server.
		time.Sleep(15 * time.Second)
		<-bs.streamDone
		if got := bs.opens.Load(); got != 1 {
			t.Errorf("opens at grace = %d; want 1", got)
		}
		if got := bs.active.Load(); got != 0 {
			t.Errorf("active server streams after grace = %d; want 0", got)
		}

		// Release the decoder slot: openByteStreamDecoder reopens stream #2
		// and decodes the full payload.
		held.Close()
		got := <-gotCh
		if !bytes.Equal(got, payload) {
			t.Errorf("decoded %d bytes; want %d", len(got), len(payload))
		}
		if opens := bs.opens.Load(); opens != 2 {
			t.Errorf("total ByteStream.Read opens = %d; want 2 (probed + reopened)", opens)
		}
		if n := pool.sema.NumServs(); n != 0 {
			t.Errorf("decoders lent out after Close = %d; want 0", n)
		}
	})
}

// Canceling ctx while waiting (both before and after grace expiry) must
// cancel stream #1 exactly once, skip reopen, resume the watchdog, and
// leave no leaked slots.
func TestDecoderPool_GraceCanceledBeforeAndAfterExpiry(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cancelAfter time.Duration
		wantSkipped bool
		wantMinWait time.Duration
	}{
		{"before_grace", 5 * time.Second, false, 5 * time.Second},
		{"after_grace", 25 * time.Second, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &decoderPool{sema: semaphore.New("test-zstd-cancel", 1), grace: 15 * time.Second}
				compressed, _ := streamTestBlob(t)
				held, err := openStream(t.Context(), p, bytes.NewReader(compressed))
				if err != nil {
					t.Fatalf("openStream: %v", err)
				}
				defer held.Close()

				wantErr := errors.New("caller canceled")
				ctx, cancel := context.WithCancelCause(t.Context())
				ctx, sig := firstbyte.WithSignal(ctx)
				ctx, wt := monitoring.WithBytestreamWaitTracker(ctx)

				var canceled1, reopened atomic.Int32
				errc := make(chan error, 1)
				go func() {
					buf := probeBufPool.Get().(*bytes.Buffer)
					buf.Reset()
					_, err := p.newReader(ctx, bytes.NewReader(compressed), buf,
						func() { canceled1.Add(1) },
						wt,
						func(context.Context) (io.Reader, context.CancelFunc, error) {
							reopened.Add(1)
							return bytes.NewReader(compressed), func() {}, nil
						})
					errc <- err
				}()

				time.Sleep(tc.cancelAfter)
				cancel(wantErr)
				if err := <-errc; !errors.Is(err, wantErr) {
					t.Fatalf("newReader err = %v; want %v", err, wantErr)
				}
				if got := canceled1.Load(); got != 1 {
					t.Errorf("stream #1 cancel count = %d; want 1", got)
				}
				if got := reopened.Load(); got != 0 {
					t.Errorf("reopened = %d; want 0", got)
				}
				if got := wt.Skipped(); got != tc.wantSkipped {
					t.Errorf("wt.Skipped() = %v; want %v", got, tc.wantSkipped)
				}
				if tc.wantMinWait > 0 && wt.LocalWait() < tc.wantMinWait {
					t.Errorf("wt.LocalWait() = %s; want >= %s", wt.LocalWait(), tc.wantMinWait)
				}
				if _, paused, _ := sig.PauseState(); paused {
					t.Error("watchdog remained paused after cancel")
				}
			})
		})
	}
}

// An already-canceled ctx entering newReader when a slot is free must
// not acquire the slot and must cancel the stream immediately.
func TestDecoderPool_AlreadyCanceledSkipsAcquire(t *testing.T) {
	p := &decoderPool{sema: semaphore.New("test-zstd-precanceled", 1), grace: 15 * time.Second}
	compressed, _ := streamTestBlob(t)
	ctx, cancel := context.WithCancelCause(t.Context())
	wantErr := errors.New("already canceled")
	cancel(wantErr)

	var canceled atomic.Int32
	buf := probeBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	rd, err := p.newReader(ctx, bytes.NewReader(compressed), buf, func() { canceled.Add(1) }, nil, nil)
	if rd != nil || !errors.Is(err, wantErr) {
		t.Fatalf("newReader = (%v, %v); want (nil, %v)", rd, err, wantErr)
	}
	if got := canceled.Load(); got != 1 {
		t.Errorf("cancelStream count = %d; want 1", got)
	}
	if n := p.sema.NumServs(); n != 0 {
		t.Errorf("decoders lent out = %d; want 0", n)
	}
}

// newZstdDecoder must cancel stream #1 immediately both when a small blob
// fits in the probe (io.EOF) and when probing fails with an error.
func TestNewZstdDecoder_CancelsStreamOnProbeEOFAndError(t *testing.T) {
	c := newZstdTestClient()
	smallPayload := bytes.Repeat([]byte("a"), 1024)
	smallCompressed := zstdEncode(t, smallPayload)
	d := digest.Digest{Hash: "small-cancel", SizeBytes: int64(len(smallPayload))}

	var eofCanceled atomic.Int32
	rd, err := c.newZstdDecoder(t.Context(), bytes.NewReader(smallCompressed), d, func() { eofCanceled.Add(1) }, nil, nil)
	if err != nil {
		t.Fatalf("newZstdDecoder EOF path: %v", err)
	}
	if got := eofCanceled.Load(); got != 1 {
		t.Errorf("cancelStream count after probe EOF = %d; want 1", got)
	}
	got, err := io.ReadAll(rd)
	rd.Close()
	if err != nil || !bytes.Equal(got, smallPayload) {
		t.Errorf("ReadAll = %d bytes, %v; want %d bytes", len(got), err, len(smallPayload))
	}

	var errCanceled atomic.Int32
	wantErr := errors.New("probe read reset")
	rd, err = c.newZstdDecoder(t.Context(), errReader{err: wantErr}, d, func() { errCanceled.Add(1) }, nil, nil)
	if rd != nil || !errors.Is(err, wantErr) {
		t.Fatalf("newZstdDecoder error path = (%v, %v); want (nil, %v)", rd, err, wantErr)
	}
	if got := errCanceled.Load(); got != 1 {
		t.Errorf("cancelStream count after probe error = %d; want 1", got)
	}
}

// Stress the exact grace-expiry boundary concurrently against slot
// release and context cancellation under the race detector.
func TestDecoderPool_GraceBoundaryRace(t *testing.T) {
	p := &decoderPool{sema: semaphore.New("test-zstd-race", 1), grace: time.Millisecond}
	compressed, payload := streamTestBlob(t)
	for range 40 {
		held, err := openStream(t.Context(), p, bytes.NewReader(compressed))
		if err != nil {
			t.Fatalf("openStream: %v", err)
		}
		var canceled1, canceled2 atomic.Int32
		ctx, wt := monitoring.WithBytestreamWaitTracker(t.Context())
		done := make(chan error, 1)
		go func() {
			buf := probeBufPool.Get().(*bytes.Buffer)
			buf.Reset()
			rd, err := p.newReader(ctx, bytes.NewReader(compressed), buf,
				func() { canceled1.Add(1) },
				wt,
				func(context.Context) (io.Reader, context.CancelFunc, error) {
					return bytes.NewReader(compressed), func() { canceled2.Add(1) }, nil
				})
			if err != nil {
				done <- err
				return
			}
			got, err := io.ReadAll(rd)
			rd.Close()
			if err == nil && !bytes.Equal(got, payload) {
				err = fmt.Errorf("got %d bytes; want %d", len(got), len(payload))
			}
			done <- err
		}()
		time.Sleep(time.Millisecond)
		held.Close()
		if err := <-done; err != nil {
			t.Fatalf("grace boundary run failed: %v", err)
		}
		if got := canceled1.Load(); got != 1 {
			t.Fatalf("stream #1 cancel count = %d; want 1", got)
		}
		if n := p.sema.NumServs(); n != 0 {
			t.Fatalf("decoders lent out = %d; want 0", n)
		}
	}
}

// When the parent ctx is already canceled before workers run (or between
// batches/blobs), uploadWithBatchUpdateBlobs and uploadWithByteStream must
// return the cancellation cause rather than reporting success with 0 missing.
func TestUpload_CanceledContextReturnsError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{name: "batch_small_blob", data: []byte("small")},
		{name: "stream_large_blob", data: make([]byte, defaultBatchUpdateByteLimit+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wantCause := errors.New("parent context canceled")
			ctx, cancel := context.WithCancelCause(t.Context())
			cancel(wantCause)

			c := &Client{
				digestFn: digest.SHA256,
				m:        iometrics.New("reapi"),
			}
			b := blob.FromBytes(digest.SHA256, tc.name, tc.data)
			d := b.Digest()
			ds := blob.NewStore()
			ds.Set(b)
			uploads := map[digest.Digest]*uploadOp{
				d: newUploadOp(c, d),
			}

			n, err := c.upload(ctx, ds, []digest.Digest{d}, uploads)
			if !errors.Is(err, wantCause) {
				t.Errorf("upload() = %d, %v; want error wrapping %v", n, err, wantCause)
			}
			if n != 0 {
				t.Errorf("upload() uploaded = %d; want 0", n)
			}
		})
	}
}
