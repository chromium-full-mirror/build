// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blobstore

import (
	"bufio"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	bspb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.chromium.org/build/hashigo/digest"
)

// failingReadServer is a ByteStream_ReadServer whose Send always fails with
// err. Its other methods panic.
type failingReadServer struct {
	bspb.ByteStream_ReadServer
	err error
}

// Send returns s.err.
func (s *failingReadServer) Send(*bspb.ReadResponse) error {
	return s.err
}

// TestRead_FlushErrorKeepsCause checks that the error Read returns when the
// deferred flush of its send buffer fails carries the cause. A blob smaller
// than the buffer is sent only by that flush.
func TestRead_FlushErrorKeepsCause(t *testing.T) {
	// Store a blob and create a service that can read it.
	cas := newCAS(t)
	d, err := cas.Put(digest.SHA256, []byte("smaller than the send buffer"))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	s := &Service{
		cas: cas,
		bufWriterPool: sync.Pool{
			New: func() any { return bufio.NewWriterSize(nil, maxChunkSize) },
		},
	}

	// Read the blob through a stream that cannot send.
	sendErr := errors.New("connection reset by peer")
	req := &bspb.ReadRequest{ResourceName: fmt.Sprintf("blobs/%s/%d", d.Hash, d.SizeBytes)}
	err = s.Read(req, &failingReadServer{err: sendErr})

	// Check that the error carries the send error.
	if got, want := status.Code(err), codes.Internal; got != want {
		t.Errorf("Read error code = %v, want %v (error: %v)", got, want, err)
	}
	if err == nil || !strings.Contains(err.Error(), sendErr.Error()) {
		t.Errorf("Read error = %v, want it to contain %q", err, sendErr)
	}
}
