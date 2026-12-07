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
)

// Service implements the REAPI ContentAddressableStorage and ByteStream services.
type Service struct {
	repb.UnimplementedContentAddressableStorageServer
	bspb.UnimplementedByteStreamServer

	cas *ContentAddressableStorage

	config server.Config

	// vp, if not nil, is the view of the CAS that each client invocation
	// sees; see ServiceOptions.Presence.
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
	// Presence, if not nil, hides each nonempty blob from a client
	// invocation until the invocation uploads or produces it. The upload of
	// a blob that the CAS already has when the upload starts is received in
	// full and verified, but not stored again.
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
				e, err := zstd.NewWriter(nil)
				if err != nil {
					panic(err)
				}
				return e
			},
		},
		decoderPool: sync.Pool{
			New: func() any {
				d, err := zstd.NewReader(nil)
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
