// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blobstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"os"
	"runtime"
	"runtime/metrics"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/klauspost/compress/zstd"
	bspb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/server"
)

// zstdPeakHeapEnv is the environment variable that enables
// BenchmarkZstdPeakHeap.
const zstdPeakHeapEnv = "KAJIYA_BENCH_ZSTD_PEAK_HEAP"

// heapObjectsMetric is the runtime/metrics name of the heap memory that live
// objects and dead ones that the GC hasn't swept yet take.
const heapObjectsMetric = "/memory/classes/heap/objects:bytes"

// BenchmarkZstdPeakHeap measures wall time and peak heap across ~2,000 zstd
// ByteStream/batch requests (4 KiB-12 MiB) at 1 and 128 in-flight RPCs.
// Set KAJIYA_BENCH_ZSTD_PEAK_HEAP=1 to run (peak heap can reach several GiB).
func BenchmarkZstdPeakHeap(b *testing.B) {
	if os.Getenv(zstdPeakHeapEnv) == "" {
		b.Skipf("set %s=1 to run this benchmark, whose peak heap can reach several GiB", zstdPeakHeapEnv)
	}
	for _, inFlight := range []int{1, 128} {
		b.Run(fmt.Sprintf("inflight=%d", inFlight), func(b *testing.B) {
			benchmarkZstdPeakHeap(b, inFlight)
		})
	}
}

// benchmarkZstdPeakHeap runs the workload of BenchmarkZstdPeakHeap with
// inFlight requests in flight, and reports its peak heap.
func benchmarkZstdPeakHeap(b *testing.B, inFlight int) {
	// Keep the services' log line per request out of the output.
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	b.Cleanup(func() { slog.SetDefault(prevLogger) })

	// Start the services, and connect a client to them.
	ctx := b.Context()
	cfg := server.Config{}
	cas, err := NewWithOpts(ctx, b.TempDir(), Options{DigestFunctions: cfg.AdvertisedDigestFunctions()})
	if err != nil {
		b.Fatalf("NewWithOpts: %v", err)
	}
	lis := startTestServer(b, cas, cfg)
	conn, err := grpc.NewClient("passthrough://bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(cfg.RecommendedMaxRecvMsgSize())),
	)
	if err != nil {
		b.Fatalf("grpc.NewClient: %v", err)
	}
	b.Cleanup(func() { _ = conn.Close() })
	bs := bspb.NewByteStreamClient(conn)
	cc := repb.NewContentAddressableStorageClient(conn)

	// Store the blobs that the workload reads, and create the ones that it
	// uploads. The seed makes every run send the same requests.
	gen := newZstdTestBlobGenerator(b)
	var stored, storedSmall, uploads, uploadsSmall []*zstdTestBlob
	for range 400 {
		blob, data := gen.blob(gen.size())
		if _, err := cas.Put(digest.SHA256, data); err != nil {
			b.Fatalf("Put: %v", err)
		}
		stored = append(stored, blob)
		if blob.digest.SizeBytes <= 64<<10 {
			storedSmall = append(storedSmall, blob)
		}
	}
	for range 300 {
		blob, _ := gen.blob(gen.size())
		uploads = append(uploads, blob)
	}
	for range 600 {
		blob, _ := gen.blob([]int{4 << 10, 64 << 10}[gen.rng.IntN(2)])
		uploadsSmall = append(uploadsSmall, blob)
	}

	// List the requests in a random order: every stored blob read three
	// times over ByteStream, every small one three times in batches of four,
	// and the uploads, the small ones in batches of two.
	var requests []func() error
	for range 3 {
		for _, blob := range stored {
			requests = append(requests, func() error { return zstdTestRead(ctx, bs, blob) })
		}
	}
	for _, blob := range uploads {
		requests = append(requests, func() error { return zstdTestWrite(ctx, bs, blob) })
	}
	for i := 0; i+4 <= 3*len(storedSmall); i += 4 {
		var batch []*zstdTestBlob
		for j := range 4 {
			batch = append(batch, storedSmall[(i+j)%len(storedSmall)])
		}
		requests = append(requests, func() error { return zstdTestBatchRead(ctx, cc, batch) })
	}
	for batch := range slices.Chunk(uploadsSmall, 2) {
		requests = append(requests, func() error { return zstdTestBatchUpdate(ctx, cc, batch) })
	}
	gen.rng.Shuffle(len(requests), func(i, j int) { requests[i], requests[j] = requests[j], requests[i] })

	// Measure the heap before the first run, and sample it from now on.
	runtime.GC()
	sample := []metrics.Sample{{Name: heapObjectsMetric}}
	metrics.Read(sample)
	baseline := sample[0].Value.Uint64()
	var peak atomic.Uint64
	stopSampling := make(chan struct{})
	var sampler sync.WaitGroup
	sampler.Go(func() {
		sample := []metrics.Sample{{Name: heapObjectsMetric}}
		ticker := time.NewTicker(500 * time.Microsecond)
		defer ticker.Stop()
		for {
			metrics.Read(sample)
			if v := sample[0].Value.Uint64(); v > peak.Load() {
				peak.Store(v)
			}
			select {
			case <-stopSampling:
				return
			case <-ticker.C:
			}
		}
	})

	// Run the workload. Each run starts without the uploaded blobs, which
	// the services would otherwise not receive again, and with a collected
	// heap.
	var failures atomic.Int64
	var firstErr error
	var firstErrOnce sync.Once
	for b.Loop() {
		b.StopTimer()
		for _, blob := range slices.Concat(uploads, uploadsSmall) {
			d, err := digest.SHA256.FromProto(blob.digest)
			if err != nil {
				b.Fatalf("FromProto: %v", err)
			}
			if err := cas.Delete(digest.SHA256, d); err != nil {
				b.Fatalf("Delete: %v", err)
			}
		}
		runtime.GC()
		b.StartTimer()

		queue := make(chan func() error)
		var workers sync.WaitGroup
		for range inFlight {
			workers.Go(func() {
				for request := range queue {
					if err := request(); err != nil {
						failures.Add(1)
						firstErrOnce.Do(func() { firstErr = err })
					}
				}
			})
		}
		for _, request := range requests {
			queue <- request
		}
		close(queue)
		workers.Wait()
	}

	// Stop sampling, and check the requests and report the peak heap.
	close(stopSampling)
	sampler.Wait()
	if n := failures.Load(); n > 0 {
		b.Fatalf("%d requests failed, the first with: %v", n, firstErr)
	}
	b.ReportMetric((float64(peak.Load())-float64(baseline))/(1<<20), "peak-heap-MiB")
}

// zstdTestBlob is a blob that BenchmarkZstdPeakHeap reads or uploads.
type zstdTestBlob struct {
	digest *repb.Digest
	// compressed is the blob compressed in one zstd frame, as the client
	// uploads it.
	compressed []byte
}

// zstdTestBlobGenerator creates compressible blobs from a seeded random
// source.
type zstdTestBlobGenerator struct {
	rng     *rand.Rand
	words   []string
	encoder *zstd.Encoder
}

// newZstdTestBlobGenerator returns a zstdTestBlobGenerator with a fixed seed.
func newZstdTestBlobGenerator(b *testing.B) *zstdTestBlobGenerator {
	b.Helper()

	// Create a vocabulary of random words.
	rng := rand.New(rand.NewPCG(1, 2))
	words := make([]string, 4096)
	for i := range words {
		word := make([]byte, 3+rng.IntN(8))
		for j := range word {
			word[j] = byte('a' + rng.IntN(26))
		}
		words[i] = string(word)
	}

	// Create the client's encoder.
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if err != nil {
		b.Fatalf("zstd.NewWriter: %v", err)
	}
	return &zstdTestBlobGenerator{rng: rng, words: words, encoder: encoder}
}

// size returns a random blob size: half of the blobs are 4 KiB, and 4% are
// 12 MiB.
func (g *zstdTestBlobGenerator) size() int {
	switch p := g.rng.IntN(100); {
	case p < 50:
		return 4 << 10
	case p < 75:
		return 64 << 10
	case p < 88:
		return 512 << 10
	case p < 96:
		return 2 << 20
	default:
		return 12 << 20
	}
}

// blob returns a blob of size bytes of random words, and its content.
func (g *zstdTestBlobGenerator) blob(size int) (*zstdTestBlob, []byte) {
	var sb strings.Builder
	sb.Grow(size + 16)
	for sb.Len() < size {
		sb.WriteString(g.words[g.rng.IntN(len(g.words))])
		sb.WriteByte(' ')
	}
	data := []byte(sb.String()[:size])
	return &zstdTestBlob{
		digest:     digest.SHA256.FromBytes(data).Proto(),
		compressed: g.encoder.EncodeAll(data, nil),
	}, data
}

// zstdTestRead reads blob compressed over ByteStream.
func zstdTestRead(ctx context.Context, bs bspb.ByteStreamClient, blob *zstdTestBlob) error {
	stream, err := bs.Read(ctx, &bspb.ReadRequest{
		ResourceName: fmt.Sprintf("compressed-blobs/zstd/%s/%d", blob.digest.Hash, blob.digest.SizeBytes),
	})
	if err != nil {
		return err
	}
	for {
		if _, err := stream.Recv(); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
	}
}

// zstdTestWrite uploads blob compressed over ByteStream, in chunks of 1 MiB.
func zstdTestWrite(ctx context.Context, bs bspb.ByteStreamClient, blob *zstdTestBlob) error {
	stream, err := bs.Write(ctx)
	if err != nil {
		return err
	}
	name := fmt.Sprintf("uploads/%s/compressed-blobs/zstd/%s/%d", uuid.New(), blob.digest.Hash, blob.digest.SizeBytes)
	const chunkSize = 1 << 20
	for off := 0; off < len(blob.compressed); off += chunkSize {
		end := min(off+chunkSize, len(blob.compressed))
		if err := stream.Send(&bspb.WriteRequest{
			ResourceName: name,
			WriteOffset:  int64(off),
			FinishWrite:  end == len(blob.compressed),
			Data:         blob.compressed[off:end],
		}); err != nil {
			// CloseAndRecv returns the error that ended the stream.
			break
		}
	}
	_, err = stream.CloseAndRecv()
	return err
}

// zstdTestBatchRead reads blobs with BatchReadBlobs, accepting zstd. It
// returns the first error that the call or a blob gets.
func zstdTestBatchRead(ctx context.Context, cc repb.ContentAddressableStorageClient, blobs []*zstdTestBlob) error {
	// Read the blobs.
	var digests []*repb.Digest
	for _, blob := range blobs {
		digests = append(digests, blob.digest)
	}
	resp, err := cc.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{
		Digests:               digests,
		AcceptableCompressors: []repb.Compressor_Value{repb.Compressor_ZSTD},
	})
	if err != nil {
		return err
	}

	// Check that every blob was read.
	for _, r := range resp.Responses {
		if err := status.ErrorProto(r.Status); err != nil {
			return fmt.Errorf("BatchReadBlobs %s: %w", r.Digest.GetHash(), err)
		}
	}
	return nil
}

// zstdTestBatchUpdate uploads blobs compressed with BatchUpdateBlobs. It
// returns the first error that the call or a blob gets.
func zstdTestBatchUpdate(ctx context.Context, cc repb.ContentAddressableStorageClient, blobs []*zstdTestBlob) error {
	// Upload the blobs.
	var requests []*repb.BatchUpdateBlobsRequest_Request
	for _, blob := range blobs {
		requests = append(requests, &repb.BatchUpdateBlobsRequest_Request{
			Digest:     blob.digest,
			Data:       blob.compressed,
			Compressor: repb.Compressor_ZSTD,
		})
	}
	resp, err := cc.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{Requests: requests})
	if err != nil {
		return err
	}

	// Check that every blob was stored.
	for _, r := range resp.Responses {
		if err := status.ErrorProto(r.Status); err != nil {
			return fmt.Errorf("BatchUpdateBlobs %s: %w", r.Digest.GetHash(), err)
		}
	}
	return nil
}
