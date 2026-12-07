// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package blobstore implements the REAPI ContentAddressableStorage and ByteStream services.
package blobstore

import (
	"bufio"
	"sync"

	"github.com/klauspost/compress/zstd"
	bspb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"

	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/server"
)

const (
	// The maximum chunk size to write back to the client in Send calls.
	maxChunkSize int = 2 * 1024 * 1024

	// freshDecoderThreshold is the uncompressed size at which acquireDecoder
	// uses an unpooled decoder, preventing pooled decoders from pinning large
	// frame history or DecodeAll output buffers (encoders have fixed history).
	freshDecoderThreshold = 4 * 1024 * 1024
)

// zstdEncoderOpts and zstdDecoderOpts keep each codec single-threaded (RPC
// concurrency provides parallelism without per-codec worker buffers) and
// bound DecodeAll output to the destination buffer capacity.
var (
	zstdEncoderOpts = []zstd.EOption{zstd.WithEncoderConcurrency(1)}
	zstdDecoderOpts = []zstd.DOption{zstd.WithDecoderConcurrency(1), zstd.WithDecodeAllCapLimit(true)}
)

// Service implements the REAPI ContentAddressableStorage and ByteStream services.
type Service struct {
	repb.UnimplementedContentAddressableStorageServer
	bspb.UnimplementedByteStreamServer

	cas *ContentAddressableStorage

	config server.Config

	// vp, if not nil, holds the clients' views of the CAS; see
	// ServiceOptions.Presence.
	vp *VirtualPresence

	// dc, if not nil, records the blobs that each client invocation looks
	// up and uploads; see ServiceOptions.Dedupe.
	dc *DedupeChecker

	encoderPool   sync.Pool
	decoderPool   sync.Pool
	bufWriterPool sync.Pool
}

// ServiceOptions holds the optional settings of the CAS and ByteStream
// services. Its zero value selects the defaults.
type ServiceOptions struct {
	// Presence, if not nil, hides nonempty blobs per client view until uploaded
	// or produced, verifying already-stored uploads without rewriting them.
	Presence *VirtualPresence

	// Dedupe, if not nil, logs an error on repeated blob lookups or uploads
	// within a client invocation without affecting responses.
	Dedupe *DedupeChecker
}

// Register creates a Service with the optional settings in opts and registers
// it with s as the CAS and the ByteStream service.
func Register(s *grpc.Server, cas *ContentAddressableStorage, cfg server.Config, opts ServiceOptions) {
	service := &Service{
		cas:    cas,
		config: cfg,
		vp:     opts.Presence,
		dc:     opts.Dedupe,
		encoderPool: sync.Pool{
			New: func() any {
				e, err := zstd.NewWriter(nil, zstdEncoderOpts...)
				if err != nil {
					panic(err)
				}
				return e
			},
		},
		decoderPool: sync.Pool{
			New: func() any {
				d, err := zstd.NewReader(nil, zstdDecoderOpts...)
				if err != nil {
					panic(err)
				}
				return d
			},
		},
		bufWriterPool: sync.Pool{
			New: func() any {
				return bufio.NewWriterSize(nil, maxChunkSize)
			},
		},
	}

	bspb.RegisterByteStreamServer(s, service)
	repb.RegisterContentAddressableStorageServer(s, service)
}

// acquireDecoder returns a zstd decoder for a blob of the given uncompressed
// size, and whether it comes from the pool. The caller passes both to
// releaseDecoder once it no longer uses the decoder.
func (s *Service) acquireDecoder(size int64) (dec *zstd.Decoder, pooled bool) {
	if size >= freshDecoderThreshold {
		d, err := zstd.NewReader(nil, zstdDecoderOpts...)
		if err != nil {
			panic(err)
		}
		return d, false
	}
	return s.decoderPool.Get().(*zstd.Decoder), true
}

// releaseDecoder returns dec to the pool if pooled is true, and otherwise
// closes it.
func (s *Service) releaseDecoder(dec *zstd.Decoder, pooled bool) {
	if pooled {
		// Drop the decoder's reference to its input, which the pool would
		// otherwise keep alive.
		_ = dec.Reset(nil)
		s.decoderPool.Put(dec)
		return
	}
	dec.Close()
}
