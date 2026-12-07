// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blobstore

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	bspb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/kajiya/server"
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

// waitFor calls cond until it returns true, and fails the test if that takes
// longer than 10 seconds. what describes the awaited condition.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// TestWriteRetryAfterClientDisconnect checks that a client that disconnects
// mid-upload can retry the upload with the same upload ID right away, while
// the server may still be handling the interrupted attempt, and that the
// server removes the interrupted attempt's staging file.
func TestWriteRetryAfterClientDisconnect(t *testing.T) {
	// Start a server, and count the staging files of an upload.
	cas := newCAS(t)
	bs, _ := dialSimulateClients(t, startTestServer(t, cas, server.Config{}), server.Config{})
	data, d := randomBlob(t, 300)
	uploadID := uuid.New()
	resName := fmt.Sprintf("test-instance/uploads/%s/blobs/%s/%d", uploadID, d.Hash, d.SizeBytes)
	stagingFiles := func() int {
		t.Helper()
		m, err := filepath.Glob(filepath.Join(cas.tmpDir, uploadID.String()+"*"))
		if err != nil {
			t.Fatalf("Glob: %v", err)
		}
		return len(m)
	}

	// Send the first chunk of the upload, and disconnect once the server has
	// staged it.
	streamCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream, err := bs.Write(streamCtx)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := stream.Send(&bspb.WriteRequest{ResourceName: resName, Data: data[:100]}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	waitFor(t, "the server to stage the upload", func() bool { return stagingFiles() > 0 })
	cancel()

	// Retry the upload.
	resp, err := writeBlob(t.Context(), t, bs, resName, data)
	if err != nil {
		t.Fatalf("retry: Write: %v", err)
	}
	if got, want := resp.CommittedSize, d.SizeBytes; got != want {
		t.Errorf("retry: CommittedSize = %d, want %d", got, want)
	}

	// Check that no staging file is left.
	waitFor(t, "the server to remove the staging files", func() bool { return stagingFiles() == 0 })
}

// TestSplitResourceName checks that splitResourceName splits resource names
// as the parsers of Read and Write resource names do.
func TestSplitResourceName(t *testing.T) {
	for _, tc := range []struct {
		name         string
		resName      string
		markers      []string
		wantInstance string
		wantRest     []string
	}{
		{name: "read", resName: "inst/blobs/h/1", markers: readResourceMarkers, wantInstance: "inst", wantRest: []string{"blobs", "h", "1"}},
		{name: "read_compressed", resName: "inst/compressed-blobs/zstd/h/1", markers: readResourceMarkers, wantInstance: "inst", wantRest: []string{"compressed-blobs", "zstd", "h", "1"}},
		{name: "read_nested_instance", resName: "projects/p/instances/i/blobs/h/1", markers: readResourceMarkers, wantInstance: "projects/p/instances/i", wantRest: []string{"blobs", "h", "1"}},
		{name: "read_empty_instance", resName: "blobs/h/1", markers: readResourceMarkers, wantInstance: "", wantRest: []string{"blobs", "h", "1"}},
		{name: "read_uploads_in_instance", resName: "uploads/blobs/h/1", markers: readResourceMarkers, wantInstance: "uploads", wantRest: []string{"blobs", "h", "1"}},
		{name: "read_without_marker", resName: "inst/h/1", markers: readResourceMarkers, wantInstance: "", wantRest: []string{"inst", "h", "1"}},
		{name: "write", resName: "inst/uploads/u/blobs/h/1", markers: []string{writeResourceMarker}, wantInstance: "inst", wantRest: []string{"uploads", "u", "blobs", "h", "1"}},
		{name: "write_blobs_in_instance", resName: "blobs/uploads/u/blobs/h/1", markers: []string{writeResourceMarker}, wantInstance: "blobs", wantRest: []string{"uploads", "u", "blobs", "h", "1"}},
		{name: "write_empty_instance", resName: "uploads/u/blobs/h/1", markers: []string{writeResourceMarker}, wantInstance: "", wantRest: []string{"uploads", "u", "blobs", "h", "1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			instance, rest := splitResourceName(tc.resName, tc.markers...)
			if got, want := instance, tc.wantInstance; got != want {
				t.Errorf("instance = %q, want %q", got, want)
			}
			if got, want := rest, tc.wantRest; !slices.Equal(got, want) {
				t.Errorf("rest = %q, want %q", got, want)
			}
		})
	}
}
