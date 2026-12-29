// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package reapi

import (
	"bytes"
	"cmp"
	"compress/flate"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"maps"
	"path"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/sync/errgroup"
	xsemaphore "golang.org/x/sync/semaphore"
	bpb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/o11y/monitoring"
	"go.chromium.org/build/siso/o11y/trace"
	"go.chromium.org/build/siso/reapi/bytestreamio"
	"go.chromium.org/build/siso/reapi/fetch"
	"go.chromium.org/build/siso/reapi/firstbyte"
	"go.chromium.org/build/siso/reapi/retry"
	"go.chromium.org/build/siso/sync/semaphore"
)

// FileSemaphore limits concurrent file access to create BatchUpdateBlobgs to protect from runtime thread exhaustion.
var FileSemaphore = semaphore.New("reapi-cas-file", runtime.GOMAXPROCS(0))

const (
	// defaultBatchUpdateByteLimit is bytes limit for cas BatchUpdateBlobs.
	defaultBatchUpdateByteLimit = 4 * 1024 * 1024

	// defaultBatchReadByteLimit is bytes limit for cas BatchReadBlobs.
	defaultBatchReadByteLimit = 4 * 1024 * 1024

	// batchBlobUploadLimit is max number of blobs in BatchUpdateBlobs.
	batchBlobUploadLimit = 1000
)

// uploadConcurrency is the per-UploadAll cap for batch and stream RPCs.
// Defaults to 1 (serial) so callers must opt into parallel upload.
func (c *Client) uploadConcurrency() int {
	if c.opt.UploadConcurrency > 0 {
		return c.opt.UploadConcurrency
	}
	return 1
}

func selectCompressor(serverSupported []rpb.Compressor_Value) rpb.Compressor_Value {
	if len(serverSupported) == 0 {
		// No compressor support.
		return rpb.Compressor_IDENTITY
	}
	for _, c := range []rpb.Compressor_Value{
		rpb.Compressor_ZSTD,
		rpb.Compressor_DEFLATE,
		rpb.Compressor_IDENTITY,
	} {
		if slices.Contains(serverSupported, c) {
			return c
		}
	}
	return rpb.Compressor_IDENTITY
}

type uploadOp struct {
	c   *Client
	d   digest.Digest
	ch  chan struct{}
	err error
}

func newUploadOp(c *Client, d digest.Digest) *uploadOp {
	return &uploadOp{
		c:  c,
		d:  d,
		ch: make(chan struct{}),
	}
}

// done completes the uploadOp if not already completed, updating knownDigests
// and notifying any Persister sources on success before closing ch so any
// waiting callers observe the updated state upon waking up.
// Each uploadOp is owned by a single uploadNewBlobs call (completed when the
// blob finishes or in defer for any remaining blobs), so done is never called
// concurrently.
func (u *uploadOp) done(ctx context.Context, ds *blob.Store, err error) {
	select {
	case <-u.ch:
		return
	default:
	}
	u.err = err
	if err == nil {
		u.c.knownDigests.CompareAndSwap(u.d, u, true)
		ds.Persist(ctx, u.d)
	} else {
		u.c.knownDigests.CompareAndDelete(u.d, u)
	}
	close(u.ch)
}

func (u *uploadOp) wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-u.ch:
		return u.err
	}
}

var (
	errUploadNotFinished = errors.New("upload not finished")
	errUploadNoResponse  = status.Error(codes.Unavailable, "upload no response")
)

// ErrClientClosed is the error upload requests fail with when the Client
// is closed while they are waiting or in flight.
var ErrClientClosed = errors.New("reapi: client closed")

// compressor returns a compressor for ByteStream Read/Write APIs.
func (c *Client) compressor(d digest.Digest) rpb.Compressor_Value {
	c.mu.Lock()
	defer c.mu.Unlock()
	if d.SizeBytes < c.opt.CompressedBlob {
		return rpb.Compressor_IDENTITY
	}
	return c.opt.compressor
}

// compressorForBatchUpdate returns a compressor for BatchUpdateBlobs API.
func (c *Client) compressorForBatchUpdate(d digest.Digest) rpb.Compressor_Value {
	c.mu.Lock()
	defer c.mu.Unlock()
	if d.SizeBytes < c.opt.BatchCompressedBlob {
		return rpb.Compressor_IDENTITY
	}
	return c.opt.compressorForBatchUpdateBlobs
}

// acceptableCompressors returns acceptable compressors for BatchReadBlobs API.
// If blob-level compression is disabled or the blob is too small, it returns nil.
func (c *Client) acceptableCompressors(d digest.Digest) []rpb.Compressor_Value {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.opt.BatchCompressedBlob == 0 || d.SizeBytes < c.opt.BatchCompressedBlob {
		return nil
	}
	return []rpb.Compressor_Value{
		rpb.Compressor_ZSTD,
		rpb.Compressor_DEFLATE,
	}
}

// resourceName constructs a resource name for reading the blob identified by the digest.
// For uncompressed blob. the format is
//
//	`{instance_name}/blobs/{hash}/{size}`
//
// For compressed blob, the format is
//
//	`{instance_name}/compressed-blobs/{compressor}/{uncompressed_hash}/{uncompressed_size}`
//
// See also the API document.
// https://github.com/bazelbuild/remote-apis/blob/64cc5e9e422c93e1d7f0545a146fd84fcc0e8b47/build/bazel/remote/execution/v2/remote_execution.proto#L285-L292
func (c *Client) resourceName(d digest.Digest) string {
	if compressor := c.compressor(d); compressor != rpb.Compressor_IDENTITY {
		return path.Join(c.opt.Instance, "compressed-blobs",
			strings.ToLower(compressor.String()), c.digestFunctionSegment(),
			d.Hash, strconv.FormatInt(d.SizeBytes, 10))
	}
	return path.Join(c.opt.Instance, "blobs", c.digestFunctionSegment(),
		d.Hash, strconv.FormatInt(d.SizeBytes, 10))
}

// digestFunctionSegment returns the resource-name path segment for the client's
// digest function, or "" when REAPI omits it (sha256 and sha1, inferred by the
// server from the hash length). path.Join drops empty segments.
func (c *Client) digestFunctionSegment() string {
	return c.digestFn.ResourceNameSegment()
}

// probeSize is the largest compressed blob size that takes the sync
// DecodeAll path.
const probeSize = 128 * 1024

// freshDecoderThreshold (decompressed bytes) routes blobs at or above
// this size that fit in the probe to a fresh, non-pooled decoder, so
// the decoded copy that sync DecodeAll keeps (syncStream.dstBuf) can't
// end up in the pool. Smaller blobs share pool decoders.
const freshDecoderThreshold = 4 * 1024 * 1024

// zstdDecoderOpts is the shared decoder configuration. Concurrency(1)
// avoids the per-decoder GOMAXPROCS worker fanout; siso's outer
// parallelism saturates CPUs. WithDecodeBuffersBelow(probeSize+1)
// makes the decoder take the sync path for any *bytes.Buffer with
// Len() <= probeSize.
var zstdDecoderOpts = []zstd.DOption{
	zstd.WithDecoderConcurrency(1),
	zstd.WithDecodeBuffersBelow(probeSize + 1),
}

var probeBufPool = sync.Pool{
	New: func() any { return bytes.NewBuffer(make([]byte, 0, probeSize+1+bytes.MinRead)) },
}

// streamDecoderGrace is how long a streaming zstd download keeps its
// already-probed ByteStream.Read open while waiting for a decoder slot.
// Shorter waits reuse the open stream without extra RPCs; longer waits
// close the parked stream, recycle the probe buffer, stay in place in
// the FIFO semaphore queue, and reopen a fresh stream once a slot frees.
const streamDecoderGrace = 15 * time.Second

// StreamDecoderSemaphore limits the zstd decoders that stream blobs
// larger than the probe. Each one holds a buffer of the frame's window
// size, whatever the size of the blob: 4 MiB for RBE's frames, 8 MiB
// for Kajiya's.
var StreamDecoderSemaphore = semaphore.New("reapi-zstd-stream", max(runtime.GOMAXPROCS(0), 16))

var streamDecoders = &decoderPool{sema: StreamDecoderSemaphore, grace: streamDecoderGrace}

// streamReopener opens a fresh ByteStream.Read after a long decoder wait
// closed the initial probed stream.
type streamReopener func(context.Context) (io.Reader, context.CancelFunc, error)

// openByteStreamDecoder opens a ByteStream.Read for d and wraps it in a
// decoder. For zstd blobs, the stream runs on a child context with a
// BytestreamWaitTracker so long waits for a stream decoder can exclude
// queue time from body_download and close/reopen the RPC without parking
// idle server streams.
func (c *Client) openByteStreamDecoder(ctx context.Context, d digest.Digest) (io.ReadCloser, error) {
	bsClient := bpb.NewByteStreamClient(c.casDataConn)
	resName := c.resourceName(d)
	comp := c.compressor(d)
	if comp != rpb.Compressor_ZSTD {
		r, err := bytestreamio.Open(ctx, bsClient, resName)
		if err != nil {
			return nil, err
		}
		rd, err := c.newDecoderForCompressor(ctx, r, d, comp)
		if err != nil {
			_ = r.Close()
			return nil, err
		}
		if rd != r {
			return &multiReadCloser{r: rd, first: rd, second: r}, nil
		}
		return rd, nil
	}

	// Open stream #1 on its own cancelable context with a wait tracker so
	// decoderPool can exclude local queue wait from body_download or close
	// the parked stream after streamDecoderGrace without canceling ctx.
	sctx, cancelStream := context.WithCancel(ctx)
	sctx, wt := monitoring.WithBytestreamWaitTracker(sctx)
	r, err := bytestreamio.Open(sctx, bsClient, resName)
	if err != nil {
		cancelStream()
		return nil, err
	}
	closeStream := func() {
		_ = r.Close()
		cancelStream()
	}
	// Stream #2 (reopen) runs only after a decoder slot is already held,
	// so it never waits on the semaphore and needs no wait tracker.
	reopen := func(parent context.Context) (io.Reader, context.CancelFunc, error) {
		rctx, cancel2 := context.WithCancel(parent)
		r2, err := bytestreamio.Open(rctx, bsClient, resName)
		if err != nil {
			cancel2()
			return nil, nil, err
		}
		return r2, func() {
			_ = r2.Close()
			cancel2()
		}, nil
	}
	return c.newZstdDecoder(ctx, r, d, closeStream, wt, reopen)
}

func (c *Client) newDecoder(ctx context.Context, r io.Reader, d digest.Digest) (io.ReadCloser, error) {
	return c.newDecoderForCompressor(ctx, r, d, c.compressor(d))
}

// newDecoderForCompressor returns a decoder for the given compressor value.
func (c *Client) newDecoderForCompressor(ctx context.Context, r io.Reader, d digest.Digest, compressor rpb.Compressor_Value) (io.ReadCloser, error) {
	switch compressor {
	case rpb.Compressor_IDENTITY:
		if rc, ok := r.(io.ReadCloser); ok {
			return rc, nil
		}
		return io.NopCloser(r), nil
	case rpb.Compressor_ZSTD:
		return c.newZstdDecoder(ctx, r, d, nil, nil, nil)
	case rpb.Compressor_DEFLATE:
		return flate.NewReader(r), nil
	default:
		return nil, fmt.Errorf("unsupported compressor %q", compressor)
	}
}

// newZstdDecoder probes up to probeSize+1 bytes of r to pick between the
// ring-free sync DecodeAll path and the pooled streaming decoder path.
// It takes ownership of cancelStream on every exit path.
func (c *Client) newZstdDecoder(ctx context.Context, r io.Reader, d digest.Digest, cancelStream context.CancelFunc, wt *monitoring.BytestreamWaitTracker, reopen streamReopener) (io.ReadCloser, error) {
	buf := probeBufPool.Get().(*bytes.Buffer)
	buf.Reset()

	// Read probeSize+1 so a reader holding exactly probeSize bytes
	// (gRPC delivers EOF only on the read past the last byte) returns
	// io.EOF here and is detected as fitting.
	_, err := io.CopyN(buf, r, probeSize+1)
	switch {
	case errors.Is(err, io.EOF):
		// Entire compressed blob fits in buf. The stream already reached
		// EOF, so clean up its child context immediately.
		if cancelStream != nil {
			cancelStream()
		}
	case err == nil:
		// Probe filled, more data remains. MultiReader replays the
		// probed bytes and is not a byter, so zstd uses streaming.
		// Taking the decoder only now keeps the RPC's latency out
		// of the time the download holds it.
		return streamDecoders.newReader(ctx, io.MultiReader(buf, r), buf, cancelStream, wt, reopen)
	default:
		if cancelStream != nil {
			cancelStream()
		}
		probeBufPool.Put(buf)
		return nil, err
	}

	if d.SizeBytes < freshDecoderThreshold {
		return c.newPooledBufferedDecoder(buf)
	}
	sd, err := zstd.NewReader(buf, zstdDecoderOpts...)
	if err != nil {
		probeBufPool.Put(buf)
		return nil, err
	}
	return &discardableDecoder{Decoder: sd, buf: buf}, nil
}

// newPooledBufferedDecoder takes a pooled decoder, points it at the
// probe buf, and pairs it with buf so the buf is recycled on Close.
func (c *Client) newPooledBufferedDecoder(buf *bytes.Buffer) (io.ReadCloser, error) {
	dec := c.zstdDecoderPool.Get().(*pooledDecoder)
	if err := dec.Reset(buf); err != nil {
		probeBufPool.Put(buf)
		return nil, err
	}
	return &bufferedDecoder{pooledDecoder: dec, buf: buf}, nil
}

// discardableDecoder is dropped on Close (not pooled) so the
// syncStream.dstBuf a highly-compressible sync DecodeAll retains can't
// end up in the pool.
type discardableDecoder struct {
	*zstd.Decoder
	buf *bytes.Buffer
}

func (s *discardableDecoder) Close() error {
	if s.buf == nil {
		return nil
	}
	s.Decoder.Close()
	probeBufPool.Put(s.buf)
	s.buf = nil
	return nil
}

// decoderPool lends out zstd decoders, at most as many at a time as
// its semaphore allows, and reuses returned ones with their buffers.
// When grace > 0 and reopen is supplied, a waiter blocked longer than
// grace closes its parked stream and recycles its probe buffer while
// keeping its FIFO place on sema, then reopens once a decoder frees.
type decoderPool struct {
	sema     *semaphore.Semaphore
	grace    time.Duration
	decoders sync.Pool
}

// newReader waits for a decoder and returns it reading src. Its Close
// gives the decoder back, cancels the stream if owned, and recycles buf
// when src still references it.
func (p *decoderPool) newReader(ctx context.Context, src io.Reader, buf *bytes.Buffer, cancelStream context.CancelFunc, wt *monitoring.BytestreamWaitTracker, reopen streamReopener) (io.ReadCloser, error) {
	// Reject an already-canceled context before trying the fast path.
	if ctx.Err() != nil {
		if cancelStream != nil {
			cancelStream()
		}
		probeBufPool.Put(buf)
		return nil, context.Cause(ctx)
	}

	// Fast uncontended path: avoid timers, watchdog pauses, and wait tracking.
	_, done, err := p.sema.TryAcquire(ctx)
	if err == nil {
		return p.attach(src, buf, cancelStream, done)
	}

	// Contended path: pause the flush no_ops watchdog and track local queue
	// time so waiting for a decoder neither aborts nor inflates body_download.
	resumeWatchdog := firstbyte.PauseWatchdog(ctx)
	defer resumeWatchdog()
	wt.BeginWait()

	// Arm a grace timer that closes the parked stream and frees the probe
	// buffer if waiting lasts past grace, without leaving the FIFO queue.
	var dropMu sync.Mutex
	dropped := false
	var dropTimer *time.Timer
	var dropDone chan struct{}
	if reopen != nil && p.grace > 0 {
		dropDone = make(chan struct{})
		dropTimer = time.AfterFunc(p.grace, func() {
			defer close(dropDone)
			dropMu.Lock()
			defer dropMu.Unlock()
			if !dropped {
				dropped = true
				wt.SkipBodyDownload()
				if cancelStream != nil {
					cancelStream()
				}
				probeBufPool.Put(buf)
			}
		})
	}

	_, done, err = p.sema.WaitAcquire(ctx)
	stopped := true
	if dropTimer != nil {
		stopped = dropTimer.Stop()
	}
	dropMu.Lock()
	wasDropped := dropped
	dropped = true
	dropMu.Unlock()
	if !stopped {
		<-dropDone
	}

	if err != nil {
		if !wasDropped {
			wt.EndWait()
			if cancelStream != nil {
				cancelStream()
			}
			probeBufPool.Put(buf)
		}
		return nil, err
	}

	if wasDropped {
		// Resume the no_ops watchdog before reopening so a genuinely stalled
		// second ByteStream.Read still aborts after timeout.
		resumeWatchdog()
		r2, cancel2, err := reopen(ctx)
		if err != nil {
			done(err)
			return nil, err
		}
		return p.attach(r2, nil, cancel2, done)
	}

	wt.EndWait()
	resumeWatchdog()
	return p.attach(src, buf, cancelStream, done)
}

// attach resets a pooled or newly created zstd decoder onto src and binds it
// to the acquired semaphore slot, optional probe buffer, and stream cancel.
func (p *decoderPool) attach(src io.Reader, buf *bytes.Buffer, cancelStream context.CancelFunc, done func(error)) (io.ReadCloser, error) {
	dec, ok := p.decoders.Get().(*zstd.Decoder)
	var err error
	if !ok {
		dec, err = zstd.NewReader(nil, zstdDecoderOpts...)
	}
	if err == nil {
		err = dec.Reset(src)
	}
	if err != nil {
		done(err)
		if cancelStream != nil {
			cancelStream()
		}
		if buf != nil {
			probeBufPool.Put(buf)
		}
		return nil, err
	}
	return &streamDecoder{
		Decoder: dec,
		pool:    p,
		done:    done,
		buf:     buf,
		cancel:  cancelStream,
	}, nil
}

// streamDecoder is a decoder lent out by a decoderPool.
type streamDecoder struct {
	*zstd.Decoder
	pool *decoderPool
	done func(error)
	// buf is held alive while the MultiReader fed to the decoder still references it;
	// nil when the stream was reopened directly into the decoder after a grace drop.
	buf    *bytes.Buffer
	cancel context.CancelFunc
}

func (s *streamDecoder) Close() error {
	if s.done == nil {
		return nil
	}
	// Reset(nil) drops the reader, and fails only on a closed decoder.
	if s.Reset(nil) == nil {
		s.pool.decoders.Put(s.Decoder)
	}
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	s.done(nil)
	s.done = nil
	if s.buf != nil {
		probeBufPool.Put(s.buf)
		s.buf = nil
	}
	return nil
}

type pooledDecoder struct {
	*zstd.Decoder
	pool *sync.Pool
}

func (d *pooledDecoder) Close() error {
	// Drop the io.Reader reference held by the decoder.
	if err := d.Reset(nil); err != nil {
		d.Decoder.Close()
		return err
	}
	d.pool.Put(d)
	return nil
}

// bufferedDecoder pairs a pooled decoder with the probe buf that
// must outlive the decoder's reads.
type bufferedDecoder struct {
	*pooledDecoder
	buf *bytes.Buffer
}

func (b *bufferedDecoder) Close() error {
	if b.buf == nil {
		return nil
	}
	err := b.pooledDecoder.Close()
	probeBufPool.Put(b.buf)
	b.buf = nil
	return err
}

// Get fetches the content of blob from CAS by digest.
// For small blobs, it uses BatchReadBlobs.
// For large blobs, it uses Read method of the ByteStream API
func (c *Client) Get(ctx context.Context, d digest.Digest, name string) ([]byte, error) {
	if c == nil {
		return nil, fmt.Errorf("reapi is not configured")
	}
	if d.SizeBytes == 0 {
		return nil, nil
	}

	ctx, span := trace.NewSpan(ctx, "reapi-get")
	defer span.Close(nil)
	span.SetAttr("sizebytes", d.SizeBytes)

	var buf []byte
	var err error
	if d.SizeBytes < c.opt.ByteStreamReadThreshold {
		buf, err = c.getWithBatchReadBlobs(ctx, d, name)
	} else {
		buf, err = c.getWithByteStream(ctx, d, name)
	}
	if err != nil {
		return nil, err
	}
	return buf, nil
}

// getWithBatchReadBlobs fetches the content of blob using BatchReadBlobs rpc of CAS.
func (c *Client) getWithBatchReadBlobs(ctx context.Context, d digest.Digest, name string) ([]byte, error) {
	started := time.Now()
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.LogAttrs(ctx, slog.LevelDebug, "getWithBatchReadBlobs", slog.Any("digest", d))
	}
	if c.opt.LocalCache != nil && c.opt.LocalCache.HasContent(ctx, d) {
		return c.opt.LocalCache.GetContent(ctx, d, name)
	}
	casClient := rpb.NewContentAddressableStorageClient(c.casConn)
	var resp *rpb.BatchReadBlobsResponse
	err := retry.Do(ctx, func() error {
		var err error
		resp, err = casClient.BatchReadBlobs(ctx, &rpb.BatchReadBlobsRequest{
			InstanceName:          c.opt.Instance,
			Digests:               []*rpb.Digest{d.Proto()},
			AcceptableCompressors: c.acceptableCompressors(d),
			DigestFunction:        c.digestFn.Value(),
		})
		if err != nil {
			return err
		}
		if len(resp.GetResponses()) != 1 {
			return fmt.Errorf("responses=%d", len(resp.GetResponses()))
		}
		if st := status.FromProto(resp.Responses[0].GetStatus()); st.Code() != codes.OK {
			return st.Err()
		}
		return err
	})
	if err != nil {
		c.m.ReadDone(0, err)
		return nil, fmt.Errorf("failed to read blobs %s for %s in %s: %w", d, name, time.Since(started), err)
	}
	data, err := c.decodeForBatchRead(ctx, d, resp.Responses[0].Data, resp.Responses[0].Compressor)
	if err != nil {
		c.m.ReadDone(0, err)
		return nil, fmt.Errorf("failed to decompress blobs %s for %s in %s: %w", d, name, time.Since(started), err)
	}
	c.m.ReadDone(len(data), nil)
	if c.opt.LocalCache != nil {
		err := c.opt.LocalCache.SetContent(ctx, d, name, data)
		if err != nil {
			slog.WarnContext(ctx, "failed to write digest to local cache", "digest", d, "err", err)
		}
	}
	return data, nil
}

// decodeForBatchRead decompresses data from a BatchReadBlobs response.
func (c *Client) decodeForBatchRead(ctx context.Context, d digest.Digest, data []byte, compressor rpb.Compressor_Value) ([]byte, error) {
	r, err := c.newDecoderForCompressor(ctx, bytes.NewReader(data), d, compressor)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	buf := make([]byte, d.SizeBytes)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	if err := expectEOF(r); err != nil {
		return nil, fmt.Errorf("decompressed data exceeds expected size %d", d.SizeBytes)
	}
	return buf, nil
}

// expectEOF verifies that r yields no more data before EOF. After a blob of
// known size has been fully read, the stream must be at EOF; a trailing byte
// means the server sent more than the digest declares, i.e. a blob that does
// not match the requested digest.
func expectEOF(r io.Reader) error {
	switch n, err := io.CopyN(io.Discard, r, 1); {
	case n > 0:
		return errors.New("stream has trailing data past digest size")
	case errors.Is(err, io.EOF):
		return nil
	default:
		return err
	}
}

func (c *Client) bytestreamioOpen(ctx context.Context, d digest.Digest, fname string) (io.ReadCloser, error) {
	if d.SizeBytes == 0 {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	if d.SizeBytes > c.opt.ChunkedBlobsThreshold {
		c.mu.Lock()
		splitBlobSupport := c.capabilities.GetCacheCapabilities().GetSplitBlobSupport()
		c.mu.Unlock()
		if splitBlobSupport {
			// chunkReader would use LocalCache for chunk data.
			r, err := c.chunkReader(ctx, d, fname)
			if err == nil {
				return r, nil
			}
			slog.WarnContext(ctx, "failed chunkReader", "digest", d, "path", fname, "err", err)
		}
		// not supported, or chunkReader failed. fallback.
	}
	if c.opt.LocalCache != nil && c.opt.LocalCache.HasContent(ctx, d) {
		return c.opt.LocalCache.Source(ctx, d, fname).Open(ctx)
	}
	rd, err := c.openByteStreamDecoder(ctx, d)
	if err != nil {
		return nil, err
	}
	if c.opt.LocalCache != nil {
		w, err := c.opt.LocalCache.ContentSink(ctx, d, fname)
		if err != nil {
			slog.WarnContext(ctx, "failed to write digest to local cache", "digest", d, "err", err)
		} else if w != nil {
			tr := io.TeeReader(rd, w)
			return &multiReadCloser{r: tr, first: rd, second: w}, nil
		}
	}
	return rd, nil
}

type multiReadCloser struct {
	r      io.Reader
	first  io.Closer
	second io.Closer
}

func (r *multiReadCloser) Read(p []byte) (n int, err error) {
	return r.r.Read(p)
}

func (r *multiReadCloser) Close() error {
	err := r.first.Close()
	if err2 := r.second.Close(); err == nil {
		err = err2
	}
	return err
}

// getWithByteStream fetches the content of blob using the ByteStream API
func (c *Client) getWithByteStream(ctx context.Context, d digest.Digest, name string) ([]byte, error) {
	started := time.Now()
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.LogAttrs(ctx, slog.LevelDebug, "getWithByteStream",
			slog.Any("digest", d),
			slog.String("resource", c.resourceName(d)))
	}
	buf := make([]byte, d.SizeBytes)
	err := retry.Do(ctx, func() error {
		ctx, cancel := fetch.ContextWithTimeout(ctx, d)
		defer cancel()
		r, err := c.bytestreamioOpen(ctx, d, name)
		if err != nil {
			c.m.ReadDone(0, err)
			return err
		}
		defer r.Close()
		n, err := io.ReadFull(r, buf)
		c.m.ReadDone(n, err)
		if err != nil {
			return err
		}
		if err := expectEOF(r); err != nil {
			slog.WarnContext(ctx, "expected EOF after blob", "digest", d, "name", name, "err", err)
		}
		return nil
	})
	if err != nil {
		return buf, fmt.Errorf("failed to read stream %s for %s in %s: %w", d, name, time.Since(started), err)
	}
	return buf, nil
}

// Missing returns digests of missing blobs.
func (c *Client) Missing(ctx context.Context, blobs []digest.Digest) ([]digest.Digest, error) {
	if len(blobs) == 0 {
		return nil, nil
	}
	blobspb := make([]*rpb.Digest, 0, len(blobs))
	for _, b := range blobs {
		blobspb = append(blobspb, b.Proto())
	}
	cas := rpb.NewContentAddressableStorageClient(c.casConn)

	// Limit each *rpb.FindMissingBlobsRequest under gRPC's default 4MiB message
	// size. Each repeated Digest costs its hex hash plus a small constant of
	// proto framing (sub-message tag/length, hash field tag/length, and the
	// size_bytes field). Derive the batch from the current function's hash length
	// so long hashes (e.g. 128 hex bytes for SHA-512) still stay under the limit;
	// the reserve leaves room for the request's instance_name and digest_function
	// fields.
	const maxRequestBytes = 4 << 20
	const reserveBytes = 4 << 10
	const perDigestOverhead = 16
	maxBlobs := (maxRequestBytes - reserveBytes) / (c.digestFn.HexLen() + perDigestOverhead)

	var ret []digest.Digest
	for len(blobspb) > 0 {
		var remain []*rpb.Digest
		if len(blobspb) > maxBlobs {
			remain = blobspb[maxBlobs:]
			blobspb = blobspb[:maxBlobs]
		}
		var resp *rpb.FindMissingBlobsResponse
		err := c.lookup(ctx, "CAS", func(ctx context.Context, _ int) error {
			var err error
			resp, err = cas.FindMissingBlobs(ctx, &rpb.FindMissingBlobsRequest{
				InstanceName:   c.opt.Instance,
				BlobDigests:    blobspb,
				DigestFunction: c.digestFn.Value(),
			})
			c.m.OpsDone(err)
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("find missing: %w", err)
		}
		for _, b := range resp.GetMissingBlobDigests() {
			ret = append(ret, digest.FromProto(b))
		}
		blobspb = remain
	}
	return ret, nil
}

// UploadAll uploads all blobs specified in ds that are still missing in the CAS.
//
// The upload itself is detached from ctx: blobs not yet known to be in
// the CAS are handed as one request to the Client's upload workers,
// which run with the Client's lifetime context (canceled by Close), so
// that other callers waiting on the same blobs are not affected when
// this caller's ctx is canceled. Outgoing gRPC metadata (such as REAPI
// RequestMetadata, including per-action fields) and OpenTelemetry trace
// context are copied from ctx onto the upload request, though other
// actions waiting on the same blobs may share the request. ctx only
// bounds how long this call waits for the result. If ctx is canceled,
// UploadAll returns the cancellation error immediately while the
// request is still processed in the background.
func (c *Client) UploadAll(ctx context.Context, ds *blob.Store) (numUploaded int, err error) {
	return c.uploadAll(ctx, ds, true)
}

// uploadAll implements UploadAll.
//
// When detach is false, the call runs inline on the caller's goroutine
// with ctx and never waits on an upload owned by someone else: blobs
// that are pending in another request are uploaded again by this call
// (CAS uploads are idempotent). This is used for nested uploads issued
// from inside an upload worker (chunkUpload); waiting there on a request
// that is still queued for a worker could deadlock the bounded pool.
func (c *Client) uploadAll(ctx context.Context, ds *blob.Store, detach bool) (numUploaded int, err error) {
	if c.casConn == nil {
		return 0, status.Error(codes.FailedPrecondition, "conn is not configured")
	}

	ctx, span := trace.NewSpan(ctx, "upload-all")
	defer span.Close(nil)
	blobs := ds.List()
	span.SetAttr("blobs", len(blobs))

	// First, partition the "blobs" list into three possible cases.
	newBlobs := make(map[digest.Digest]*uploadOp)
	pendingBlobs := make(map[digest.Digest]*uploadOp)
	skippedBlobs := 0
	for _, d := range blobs {
		uop, loaded := c.knownDigests.LoadOrStore(d, newUploadOp(c, d))
		if loaded {
			switch v := uop.(type) {
			case bool:
				// Case 1: This blob is already present in the CAS, we're done.
				ds.Persist(ctx, d)
				skippedBlobs++
			case *uploadOp:
				if !detach {
					// Inline: upload it ourselves rather than wait.
					// This op is not registered in knownDigests, so
					// its done() leaves the owner's entry untouched.
					newBlobs[d] = newUploadOp(c, d)
					continue
				}
				// Case 2: We need to wait for another upload operation to upload this blob.
				pendingBlobs[d] = v
			default:
				panic(fmt.Sprintf("unknown type %T", v))
			}
			continue
		}
		// Case 3: We need to upload this blob after confirming that it's missing.
		newBlobs[d] = uop.(*uploadOp)
	}
	span.SetAttr("upload", len(newBlobs))
	span.SetAttr("pending", len(pendingBlobs))
	span.SetAttr("skipped", skippedBlobs)

	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	var durWaitUpload time.Duration
	if len(newBlobs) > 0 {
		var t time.Time
		if debug {
			t = time.Now()
		}
		if detach {
			req := c.uploader.submit(ctx, ds, newBlobs)
			numUploaded, err = req.wait(ctx)
		} else {
			numUploaded, err = c.uploadNewBlobs(ctx, ds, newBlobs, span)
		}
		if debug {
			durWaitUpload = time.Since(t)
		}
		if err != nil {
			return numUploaded, fmt.Errorf("upload %d blobs: %w", len(newBlobs), err)
		}
	}

	// Finally, wait for any blobs that are being uploaded by other upload operations, before we return.
	var durWaitPending time.Duration
	if len(pendingBlobs) > 0 {
		var t time.Time
		if debug {
			t = time.Now()
		}
		for d, uop := range pendingBlobs {
			if err := uop.wait(ctx); err != nil {
				return numUploaded, fmt.Errorf("wait for digest=%s: %w", d, err)
			}
			ds.Persist(ctx, d)
		}
		if debug {
			durWaitPending = time.Since(t)
		}
	}
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "upload all",
			slog.Int("blobs", len(blobs)),
			slog.Int("uploaded", numUploaded),
			slog.Int("pending", len(pendingBlobs)),
			slog.Int("skipped", skippedBlobs),
			slog.Duration("wait_upload", durWaitUpload.Round(time.Microsecond)),
			slog.Duration("wait_pending", durWaitPending.Round(time.Microsecond)))
	}

	return numUploaded, nil
}

// uploadNewBlobs checks which blobs in newBlobs are missing in the remote CAS
// and uploads them. On return, all uploadOps in newBlobs are guaranteed to be
// completed.
func (c *Client) uploadNewBlobs(ctx context.Context, ds *blob.Store, newBlobs map[digest.Digest]*uploadOp, span *trace.Span) (numUploaded int, err error) {
	var foundBlobs map[digest.Digest]*uploadOp
	var missingBlobs []digest.Digest
	var durFindMissing, durUpload time.Duration
	defer func() {
		for _, uop := range newBlobs {
			uop.done(ctx, ds, cmp.Or(err, errUploadNotFinished))
		}
		if err != nil {
			slog.InfoContext(ctx, "upload new blobs",
				"new", len(newBlobs),
				"uploaded", numUploaded,
				"missing", len(missingBlobs),
				"found", len(foundBlobs),
				"find_missing", durFindMissing.Round(time.Microsecond),
				"upload", durUpload.Round(time.Microsecond),
				"err", err)
		} else if slog.Default().Enabled(ctx, slog.LevelDebug) {
			slog.LogAttrs(ctx, slog.LevelDebug, "upload new blobs",
				slog.Int("new", len(newBlobs)),
				slog.Int("uploaded", numUploaded),
				slog.Int("missing", len(missingBlobs)),
				slog.Int("found", len(foundBlobs)),
				slog.Duration("find_missing", durFindMissing.Round(time.Microsecond)),
				slog.Duration("upload", durUpload.Round(time.Microsecond)))
		}
	}()

	// For all "new" blobs, use FindMissingBlobs to ask the remote CAS which of them are
	// really still missing - they might already be present and we just don't know about it yet.
	t := time.Now()
	missingBlobs, err = c.Missing(ctx, slices.Collect(maps.Keys(newBlobs)))
	if err != nil {
		return 0, err
	}
	// All "new" blobs that the remote CAS did *not* report as missing are by inverse confirmed
	// to be present, so we can memoize this in the knownDigests map and notify any other
	// threads waiting for them.
	foundBlobs = maps.Clone(newBlobs)
	for _, d := range missingBlobs {
		delete(foundBlobs, d)
	}
	for _, uop := range foundBlobs {
		uop.done(ctx, ds, nil)
	}
	span.SetAttr("missing", len(missingBlobs))
	span.SetAttr("founds", len(foundBlobs))
	durFindMissing = time.Since(t)

	// Let's upload the blobs that we know are still missing.
	if len(missingBlobs) > 0 {
		t := time.Now()
		numUploaded, err = c.upload(ctx, ds, missingBlobs, newBlobs)
		if err != nil {
			return numUploaded, fmt.Errorf("upload: %w", err)
		}
		span.SetAttr("uploaded", numUploaded)
		durUpload = time.Since(t)
	}
	return numUploaded, nil
}

// CheckWritable checks reapi instance writable permission.
func (c *Client) CheckWritable(ctx context.Context) error {
	// TODO(crbug.com/587969386): Set ToolInvocationId for the writable probe.
	// Bazel always sets this field in RequestMetadata.
	// Identify the writable probe for server-side accounting and compatibility
	// with services that expect CAS writes to be action-scoped.
	probeCtx := NewContext(ctx, &rpb.RequestMetadata{
		ActionId:       "check-writable-" + uuid.New().String(),
		ActionMnemonic: "CheckWritable",
	})
	defer trace.Begin(probeCtx, "reapi.CheckWritable").End()
	if c.casConn == nil {
		return status.Error(codes.FailedPrecondition, "conn is not configured")
	}
	data := blob.FromBytes(c.digestFn, "empty", nil)
	ds := blob.NewStore()
	ds.Set(data)
	blobs := []digest.Digest{data.Digest()}
	uploads := map[digest.Digest]*uploadOp{
		data.Digest(): newUploadOp(c, data.Digest()),
	}
	_, err := c.upload(probeCtx, ds, blobs, uploads)
	if err != nil {
		return fmt.Errorf("failed to check writable: %w", err)
	}
	return nil
}

var errBlobNotInReq = errors.New("blob not in request")

type missingBlob struct {
	Digest digest.Digest
	Err    error
}

type missingBlobs struct {
	mu    sync.Mutex
	blobs []missingBlob
}

func (m *missingBlobs) append(mb missingBlob) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.blobs = append(m.blobs, mb)
}

func (m *missingBlobs) Size() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.blobs)
}

func (m *missingBlobs) get() []missingBlob {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.blobs
}

type missingError struct {
	Blobs []missingBlob
}

func (e missingError) Error() string {
	var firstErr error
	var n int
	for _, b := range e.Blobs {
		if b.Err != nil {
			if firstErr == nil {
				firstErr = b.Err
			}
			n++
		}
	}
	if n == 0 {
		return "missing 0 blobs"
	}
	return fmt.Sprintf("missing %d blobs: %v", n, firstErr)
}

func (e missingError) Unwrap() []error {
	errs := make([]error, 0, len(e.Blobs))
	for _, b := range e.Blobs {
		if b.Err != nil {
			errs = append(errs, b.Err)
		}
	}
	return errs
}

// upload uploads blobs in digest stores.
func (c *Client) upload(ctx context.Context, ds *blob.Store, blobs []digest.Digest, uploads map[digest.Digest]*uploadOp) (int, error) {
	ctx, span := trace.NewSpan(ctx, "upload")
	defer span.Close(nil)

	byteLimit := int64(defaultBatchUpdateByteLimit)
	c.mu.Lock()
	if max := c.capabilities.GetCacheCapabilities().GetMaxBatchTotalSizeBytes(); max > 0 {
		byteLimit = max
	}
	c.mu.Unlock()

	// Separate small blobs and large blobs because they are going to use different RPCs.
	smalls, larges := separateBlobs(c.opt.Instance, c.digestFn, blobs, byteLimit)
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.LogAttrs(ctx, slog.LevelDebug, "upload by batch",
			slog.Int("small", len(smalls)),
			slog.Int("total", len(blobs)))
	}
	span.SetAttr("small", len(smalls))
	span.SetAttr("large", len(larges))

	// Upload small blobs with BatchUpdateBlobs rpc.
	var missing missingError
	if len(smalls) > 0 {
		missingBlobs, err := c.uploadWithBatchUpdateBlobs(ctx, smalls, uploads, ds, byteLimit)
		if err != nil {
			return 0, fmt.Errorf("upload batch: %w", err)
		}
		missing.Blobs = missingBlobs
	}

	// Upload large blobs with ByteStream API.
	if len(larges) > 0 {
		missingBlobs, err := c.uploadWithByteStream(ctx, larges, uploads, ds)
		if err != nil {
			return 0, fmt.Errorf("upload stream: %w", err)
		}
		missing.Blobs = append(missing.Blobs, missingBlobs...)
	}

	if len(missing.Blobs) > 0 {
		return len(blobs) - len(missing.Blobs), missing
	}
	return len(blobs), nil
}

// separateBlobs separates blobs to two groups.
// One group is for small blobs that can fit in BatchUpdateBlobsRequest, and the other is for large blobs.
// TODO(b/273884978): simplify and optimize the code.
func separateBlobs(instance string, fn digest.Function, blobs []digest.Digest, byteLimit int64) (smalls, larges []digest.Digest) {
	if len(blobs) == 0 {
		return nil, nil
	}
	sort.Slice(blobs, func(i, j int) bool {
		return blobs[i].SizeBytes < blobs[j].SizeBytes
	})
	maxSizeBytes := min(blobs[len(blobs)-1].SizeBytes, byteLimit)
	// Prepare a dummy request message to calculate the size of the BatchUpdateBlobsRequest accurately.
	dummyReq := &rpb.BatchUpdateBlobsRequest{
		InstanceName:   instance,
		DigestFunction: fn.Value(),
		Requests: []*rpb.BatchUpdateBlobsRequest_Request{
			{Data: make([]byte, 0, maxSizeBytes)},
		},
	}
	i := sort.Search(len(blobs), func(i int) bool {
		if blobs[i].SizeBytes >= byteLimit {
			return true
		}
		// When the BatchUpdateBlobsRequest with the single blob already exceeds the size limit.
		// It can't send the blob via BatchUpdateBlobsRequest.
		dummyReq.Requests[0].Digest = blobs[i].Proto()
		dummyReq.Requests[0].Data = dummyReq.Requests[0].Data[:blobs[i].SizeBytes]
		return int64(proto.Size(dummyReq)) >= byteLimit
	})
	if i < len(blobs) {
		return blobs[:i], blobs[i:]
	}
	return blobs, nil
}

// uploadWithBatchUpdateBlobs uploads blobs using BatchUpdateBlobs RPC.
// The blobs will be bundled into multiple batches that fit in the size limit.
func (c *Client) uploadWithBatchUpdateBlobs(ctx context.Context, digests []digest.Digest, uploads map[digest.Digest]*uploadOp, ds *blob.Store, byteLimit int64) ([]missingBlob, error) {
	eg, gctx := errgroup.WithContext(ctx)
	eg.SetLimit(c.uploadConcurrency())
	blobReqs, missingBlobs := c.blobsToUpload(gctx, digests, ds, byteLimit)

	// Bundle the blobs to multiple batch requests.
	batchReqs := createBatchUpdateBlobsRequests(c.opt.Instance, c.digestFn, blobReqs, byteLimit, batchBlobUploadLimit)
	casClient := rpb.NewContentAddressableStorageClient(c.casConn)

	for batchReq := range batchReqs {
		if gctx.Err() != nil {
			break
		}
		eg.Go(func() error {
			return c.processBatchUpdateBlobsReq(gctx, casClient, batchReq, uploads, ds, missingBlobs)
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	return missingBlobs.get(), nil
}

// processBatchUpdateBlobsReq sends one BatchUpdateBlobs RPC and reconciles the
// response, retrying transient RPC and per-blob errors for any blobs not yet
// uploaded.
//
// gRPC's service_config retry cannot replace this loop: grpc-go's default
// per-RPC retry buffer is 256 KiB (batches reach 4 MiB, committing on SendMsg
// with no gRPC retry), and per-blob failures arrive inside an OK RPC response.
func (c *Client) processBatchUpdateBlobsReq(ctx context.Context, casClient rpb.ContentAddressableStorageClient, batchReq *rpb.BatchUpdateBlobsRequest, uploads map[digest.Digest]*uploadOp, ds *blob.Store, missingBlobs *missingBlobs) error {
	curReq := batchReq
	var retryBlobErrs map[digest.Digest]error

	backoff := retry.ExponentialBackoff{
		MaxRetries: c.opt.MaxRetries,
	}

	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	err := backoff.Do(ctx, func() error {
		retryBlobErrs = nil
		batchResp, err := casClient.BatchUpdateBlobs(ctx, curReq)
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		checkBlobs := make(map[digest.Digest]*rpb.BatchUpdateBlobsRequest_Request, len(curReq.Requests))
		for _, req := range curReq.Requests {
			checkBlobs[digest.FromProto(req.Digest)] = req
		}
		var retryReqs []*rpb.BatchUpdateBlobsRequest_Request
		var nextRetryErrs map[digest.Digest]error
		var retryErr error
		addRetry := func(d digest.Digest, req *rpb.BatchUpdateBlobsRequest_Request, berr, triggerErr error) {
			if nextRetryErrs == nil {
				nextRetryErrs = make(map[digest.Digest]error)
			}
			retryReqs = append(retryReqs, req)
			nextRetryErrs[d] = berr
			if retryErr == nil {
				retryErr = triggerErr
			}
		}

		for _, res := range batchResp.GetResponses() {
			blob := digest.FromProto(res.Digest)
			req, inReq := checkBlobs[blob]
			delete(checkBlobs, blob)
			data, ok := ds.Get(blob)
			if !ok {
				slog.WarnContext(ctx, "blob not found in store", "digest", blob)
				missingBlobs.append(missingBlob{
					Digest: blob,
					Err:    errBlobNotInReq,
				})
				continue
			}
			if !inReq {
				slog.WarnContext(ctx, "unexpected or duplicate batch-update response", "digest", blob)
				continue
			}
			st := status.FromProto(res.GetStatus())
			if st.Code() != codes.OK {
				err := status.Errorf(st.Code(), "batch update blobs: %v", res.Status)
				if retry.RetriableCode(st.Code()) {
					slog.WarnContext(ctx, "transient failure to batch-update blob (will retry)", "data", data, "status", st)
					addRetry(blob, req, err, err)
					continue
				}
				slog.WarnContext(ctx, "failed to batch-update blob", "data", data, "status", st)
				missingBlobs.append(missingBlob{
					Digest: blob,
					Err:    err,
				})
				c.m.WriteDone(int(blob.SizeBytes), err)
				uploads[blob].done(ctx, ds, err)
				continue
			}
			if debug {
				slog.LogAttrs(ctx, slog.LevelDebug, "uploaded in batch", slog.Any("data", data))
			}
			c.m.WriteDone(int(blob.SizeBytes), nil)
			uploads[blob].done(ctx, ds, nil)
		}
		if debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "upload by batch done",
				slog.Int("requested", len(curReq.Requests)),
				slog.Int("responses", len(batchResp.GetResponses())),
				slog.Int("noresp", len(checkBlobs)),
				slog.Int("retry", len(retryReqs)),
				slog.Int("missing", missingBlobs.Size()))
		}
		if len(checkBlobs) > 0 {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			// check again if digest is missing in batchResp.
			checks := slices.Collect(maps.Keys(checkBlobs))
			slog.WarnContext(ctx, "batch no response", "digests", checks)
			missings, err := c.Missing(ctx, checks)
			if err != nil {
				if ctx.Err() != nil {
					return context.Cause(ctx)
				}
				slog.WarnContext(ctx, "recheck missing failed", "digests", checks, "err", err)
				for _, d := range checks {
					c.m.WriteDone(int(d.SizeBytes), err)
					uploads[d].done(ctx, ds, err)
					missingBlobs.append(missingBlob{
						Digest: d,
						Err:    err,
					})
				}
				if _, ok := errors.AsType[LookupError](err); ok {
					return err
				}
			} else {
				for _, d := range missings {
					req, ok := checkBlobs[d]
					if !ok {
						continue
					}
					slog.WarnContext(ctx, "recheck missing: not uploaded (will retry)", "digest", d)
					addRetry(d, req, errUploadNoResponse, errUploadNoResponse)
					delete(checkBlobs, d)
				}
				// checkBlobs has blobs that are not reported in BatchUpdateBlobsResponse,
				// but not reported as missing by FindMissing, so we can believe them
				// exists in CAS.
				for d := range checkBlobs {
					slog.WarnContext(ctx, "recheck missing: exists", "digest", d)
					c.m.WriteDone(int(d.SizeBytes), nil)
					uploads[d].done(ctx, ds, nil)
				}
			}
		}
		if len(retryReqs) == 0 {
			return nil
		}
		curReq = &rpb.BatchUpdateBlobsRequest{
			InstanceName:   batchReq.InstanceName,
			DigestFunction: batchReq.DigestFunction,
			Requests:       retryReqs,
		}
		retryBlobErrs = nextRetryErrs
		return retryErr
	})
	if err != nil {
		if ctx.Err() != nil {
			cerr := context.Cause(ctx)
			c.m.WriteDone(0, cerr)
			return fmt.Errorf("batch update blobs: %w", cerr)
		}
		if _, ok := errors.AsType[LookupError](err); ok {
			return fmt.Errorf("batch update blobs: %w", err)
		}
		if len(retryBlobErrs) == 0 {
			c.m.WriteDone(0, err)
			return fmt.Errorf("batch update blobs: %w", err)
		}
		for _, req := range curReq.Requests {
			blob := digest.FromProto(req.Digest)
			berr := retryBlobErrs[blob]
			if berr == nil {
				berr = err
			}
			slog.WarnContext(ctx, "failed to batch-update blob", "digest", blob, "err", err, "blob_err", berr)
			missingBlobs.append(missingBlob{
				Digest: blob,
				Err:    berr,
			})
			c.m.WriteDone(int(blob.SizeBytes), berr)
			uploads[blob].done(ctx, ds, berr)
		}
	}
	return nil
}

// blobsToUpload returns a list of blobs to upload by looking up the digest store.
func (c *Client) blobsToUpload(ctx context.Context, blobs []digest.Digest, ds *blob.Store, byteLimit int64) (iter.Seq[*rpb.BatchUpdateBlobsRequest_Request], *missingBlobs) {
	var missings missingBlobs
	ch := make(chan *rpb.BatchUpdateBlobsRequest_Request)

	go func() {
		defer close(ch)
		// allocate for at most 2 BatchUpdateBlobsRequest messages.
		sema := xsemaphore.NewWeighted(byteLimit * 2)
		var wg sync.WaitGroup
		for _, blob := range blobs {
			err := sema.Acquire(ctx, blob.SizeBytes)
			if err != nil {
				if ctx.Err() != nil {
					break
				}
				missings.append(missingBlob{
					Digest: blob,
					Err:    err,
				})
				slog.WarnContext(ctx, "failed to acquire upload semaphore", "size", blob.SizeBytes, "err", err)
				continue
			}
			wg.Go(func() {
				defer sema.Release(blob.SizeBytes)
				data, ok := ds.Get(blob)
				if !ok {
					missings.append(missingBlob{
						Digest: blob,
						Err:    errBlobNotInReq,
					})
					slog.WarnContext(ctx, "missing blob to upload", "digest", blob, "err", errBlobNotInReq)
					return
				}
				var req *rpb.BatchUpdateBlobsRequest_Request
				err := FileSemaphore.Do(ctx, func(ctx context.Context) error {
					var err error
					req, err = c.encodeForBatchUpload(ctx, data)
					return err
				})
				if err != nil {
					missings.append(missingBlob{
						Digest: blob,
						Err:    err,
					})
					slog.WarnContext(ctx, "failed to read blob to upload", "digest", blob, "err", err)
					return
				}
				select {
				case ch <- req:
				case <-ctx.Done():
				}
			})
		}
		wg.Wait()
	}()
	return func(yield func(*rpb.BatchUpdateBlobsRequest_Request) bool) {
		for req := range ch {
			if !yield(req) {
				return
			}
		}
	}, &missings
}

// encodeForBatchUpload reads blob data and optionally compresses it for batch upload.
func (c *Client) encodeForBatchUpload(ctx context.Context, data blob.Data) (*rpb.BatchUpdateBlobsRequest_Request, error) {
	d := data.Digest()
	compressor := c.compressorForBatchUpdate(d)
	b, err := blob.DataToBytes(ctx, data)
	if err != nil {
		return nil, err
	}
	if compressor == rpb.Compressor_IDENTITY {
		return &rpb.BatchUpdateBlobsRequest_Request{
			Digest: d.Proto(),
			Data:   b,
		}, nil
	}
	var buf bytes.Buffer
	w, err := newEncoderForCompressor(&buf, compressor)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(b); err != nil {
		w.Close()
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return &rpb.BatchUpdateBlobsRequest_Request{
		Digest:     d.Proto(),
		Data:       buf.Bytes(),
		Compressor: compressor,
	}, nil
}

// createBatchUpdateBlobsRequests bundles blobs into multiple batch requests.
func createBatchUpdateBlobsRequests(instance string, fn digest.Function, blobReqs iter.Seq[*rpb.BatchUpdateBlobsRequest_Request], byteLimit int64, numLimit int) iter.Seq[*rpb.BatchUpdateBlobsRequest] {
	return func(yield func(*rpb.BatchUpdateBlobsRequest) bool) {
		// Initial batch request size without blobs: the instance name plus
		// the digest_function field, which every emitted request carries.
		batchReqNoReqsSize := int64(proto.Size(&rpb.BatchUpdateBlobsRequest{
			InstanceName:   instance,
			DigestFunction: fn.Value(),
		}))
		size := batchReqNoReqsSize
		// totalSizeBytes tracks the sum of uncompressed Digest.SizeBytes
		// in the current batch. Some backends interpret
		// MaxBatchTotalSizeBytes as this sum rather than the proto size,
		// so both constraints must be satisfied.
		var totalSizeBytes int64
		var reqs []*rpb.BatchUpdateBlobsRequest_Request
		for req := range blobReqs {
			reqs = append(reqs, req)
			nextSize := size + int64(proto.Size(&rpb.BatchUpdateBlobsRequest{Requests: reqs[len(reqs)-1:]}))
			nextTotalSizeBytes := totalSizeBytes + req.Digest.SizeBytes
			switch {
			case byteLimit > 0 && (nextSize > byteLimit || nextTotalSizeBytes > byteLimit):
				// When the batch request exceeds the size limit, it starts creating a new batch request.
				if !yield(&rpb.BatchUpdateBlobsRequest{
					InstanceName:   instance,
					Requests:       reqs[:len(reqs)-1],
					DigestFunction: fn.Value(),
				}) {
					return
				}
				size = batchReqNoReqsSize + nextSize - size
				totalSizeBytes = req.Digest.SizeBytes
				reqs = []*rpb.BatchUpdateBlobsRequest_Request{req}

			case len(reqs) == numLimit:
				// When the batch request exceeds the number of blobs. it start creating a new batch request.
				if !yield(&rpb.BatchUpdateBlobsRequest{
					InstanceName:   instance,
					Requests:       reqs,
					DigestFunction: fn.Value(),
				}) {
					return
				}
				size = batchReqNoReqsSize
				totalSizeBytes = 0
				reqs = nil
			default:
				size = nextSize
				totalSizeBytes = nextTotalSizeBytes
			}
		}
		if len(reqs) > 0 {
			yield(&rpb.BatchUpdateBlobsRequest{
				InstanceName:   instance,
				Requests:       reqs,
				DigestFunction: fn.Value(),
			})
		}
	}
}

func (c *Client) uploadWithByteStream(ctx context.Context, digests []digest.Digest, uploads map[digest.Digest]*uploadOp, ds *blob.Store) ([]missingBlob, error) {
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "upload by streaming", slog.Int("count", len(digests)))
	}

	var (
		mu      sync.Mutex
		missing []missingBlob
	)
	addMissing := func(mb missingBlob) {
		mu.Lock()
		missing = append(missing, mb)
		mu.Unlock()
	}

	eg, gctx := errgroup.WithContext(ctx)
	eg.SetLimit(c.uploadConcurrency())
	for _, d := range digests {
		if gctx.Err() != nil {
			break
		}
		eg.Go(func() error {
			return c.streamOneBlob(gctx, d, uploads, ds, addMissing)
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	if len(missing) > 0 {
		slog.InfoContext(ctx, "uploaded by streaming", "count", len(digests), "missing", len(missing))
	} else if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "uploaded by streaming",
			slog.Int("count", len(digests)),
			slog.Int("missing", 0))
	}
	return missing, nil
}

func (c *Client) bytestreamioUpload(ctx context.Context, d digest.Digest, fname string, rd io.Reader) error {
	if d.SizeBytes > c.opt.ChunkedBlobsThreshold {
		c.mu.Lock()
		spliceBlobSupport := c.capabilities.GetCacheCapabilities().GetSpliceBlobSupport()
		c.mu.Unlock()
		if spliceBlobSupport {
			err := c.chunkUpload(ctx, d, fname, rd)
			if err == nil {
				return nil
			}
			if _, ok := errors.AsType[LookupError](err); ok {
				return err
			}
			slog.WarnContext(ctx, "failed chunkUpload", "digest", d, "path", fname, "err", err)
		}
		// not supported, or chunkUpload failed, fallback.

	}
	bsClient := bpb.NewByteStreamClient(c.casDataConn)
	wr, err := bytestreamio.Create(ctx, bsClient, c.uploadResourceName(d), fname)
	if err != nil {
		return err
	}
	cwr, err := c.newEncoder(wr, d)
	if err != nil {
		wr.Close()
		return err
	}
	_, err = io.Copy(cwr, rd)
	if err != nil {
		cwr.Close()
		wr.Close()
		return err
	}
	err = cwr.Close()
	if err != nil {
		wr.Close()
		return err
	}
	return wr.Close()
}

// streamOneBlob uploads one blob via ByteStream. Per-blob failures go to
// addMissing, while LookupError and context cancellation propagate to stop
// sibling uploads immediately.
func (c *Client) streamOneBlob(ctx context.Context, d digest.Digest, uploads map[digest.Digest]*uploadOp, ds *blob.Store, addMissing func(missingBlob)) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	started := time.Now()
	data, ok := ds.Get(d)
	if !ok {
		slog.WarnContext(ctx, "blob not found in store", "digest", d)
		addMissing(missingBlob{Digest: d, Err: errBlobNotInReq})
		return nil
	}
	err := retry.Do(ctx, func() error {
		ctx, cancel := fetch.ContextWithTimeout(ctx, d)
		defer cancel()
		rd, err := data.Open(ctx)
		if err != nil {
			return err
		}
		defer rd.Close()
		if slog.Default().Enabled(ctx, slog.LevelDebug) {
			slog.LogAttrs(ctx, slog.LevelDebug, "bytestream put", slog.String("resource", c.uploadResourceName(d)))
		}
		err = c.bytestreamioUpload(ctx, d, data.String(), rd)
		if err != nil {
			if _, ok := errors.AsType[LookupError](err); ok {
				// The CAS didn't respond during chunked upload; don't recheck or retry.
				return err
			}
			// Some REAPI backends may return non-standard committed size,
			// or error in CloseAndRecv. Check via FindMissingBlobs whether
			// the blob is already uploaded or not.
			ds, merr := c.Missing(ctx, []digest.Digest{d})
			if merr == nil && len(ds) == 0 {
				slog.InfoContext(ctx, "bytestreamioUpload failed but blob exists in CAS", "digest", d, "err", err)
				return nil
			}
			slog.WarnContext(ctx, "bytestreamioUpload failed", "err", err, "missing", ds, "missing_err", merr)
			if _, ok := errors.AsType[LookupError](merr); ok {
				// The CAS didn't respond; don't retry the upload.
				return merr
			}
			return status.Errorf(codes.Internal, "%v", err)
		}
		return nil
	})
	c.m.WriteDone(int(d.SizeBytes), err)
	uploads[d].done(ctx, ds, err)
	if err != nil {
		slog.WarnContext(ctx, "failed to stream blob", "data", data, "elapsed", time.Since(started), "err", err)
		if _, ok := errors.AsType[LookupError](err); ok {
			return err
		}
		addMissing(missingBlob{Digest: d, Err: err})
		return nil
	}
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.LogAttrs(ctx, slog.LevelDebug, "uploaded streaming",
			slog.Any("data", data),
			slog.Duration("elapsed", time.Since(started)))
	}
	return nil
}

// resourceName constructs a resource name for uploading the blob identified by the digest.
// For uncompressed blob. the format is
//
// `{instance_name}/uploads/{uuid}/blobs/{digest_function/}{hash}/{size}`
//
// # For compressed blob, the format is
//
// `{instance_name}/uploads/{uuid}/compressed-blobs/{compressor}/{digest_function/}{uncompressed_hash}/{uncompressed_size}`
//
// The digest_function segment is omitted for sha256 (per spec); path.Join drops
// empty segments.
//
// See also the API document.
// https://github.com/bazelbuild/remote-apis/blob/64cc5e9e422c93e1d7f0545a146fd84fcc0e8b47/build/bazel/remote/execution/v2/remote_execution.proto#L211-L239
func (c *Client) uploadResourceName(d digest.Digest) string {
	if compressor := c.compressor(d); compressor != rpb.Compressor_IDENTITY {
		return path.Join(c.opt.Instance, "uploads", uuid.New().String(),
			"compressed-blobs",
			strings.ToLower(compressor.String()),
			c.digestFunctionSegment(),
			d.Hash,
			strconv.FormatInt(d.SizeBytes, 10))
	}
	return path.Join(c.opt.Instance, "uploads", uuid.New().String(), "blobs", c.digestFunctionSegment(), d.Hash, strconv.FormatInt(d.SizeBytes, 10))
}

// FileURI returns bytestream URI for digest.
func (c *Client) FileURI(d digest.Digest) string {
	// compressed-blobs is not supported?
	return fmt.Sprintf("bytestream://%s/%s", c.opt.Address, path.Join(c.opt.Instance, "blobs", c.digestFunctionSegment(), d.Hash, strconv.FormatInt(d.SizeBytes, 10)))
}

// newEncoder returns an encoder to compress blob.
// For uncompressed blob, it returns a nop closer.
func (c *Client) newEncoder(w io.Writer, d digest.Digest) (io.WriteCloser, error) {
	return newEncoderForCompressor(w, c.compressor(d))
}

// newEncoderForCompressor returns an encoder for the given compressor value.
func newEncoderForCompressor(w io.Writer, compressor rpb.Compressor_Value) (io.WriteCloser, error) {
	switch compressor {
	case rpb.Compressor_IDENTITY:
		return nopWriteCloser{w}, nil
	case rpb.Compressor_ZSTD:
		return zstd.NewWriter(w)
	case rpb.Compressor_DEFLATE:
		return flate.NewWriter(w, flate.DefaultCompression)
	default:
		return nil, fmt.Errorf("unsupported compressor %q", compressor)
	}
}

type nopWriteCloser struct {
	io.Writer
}

func (nopWriteCloser) Close() error { return nil }
