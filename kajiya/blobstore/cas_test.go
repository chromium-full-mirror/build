// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blobstore

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/server"
)

// TestFindMissingBlobsLogsOriginalRequestSize checks that FindMissingBlobs
// logs how many blobs the request asked about, not how many of them are
// missing, even though it filters the request's digests in place.
func TestFindMissingBlobsLogsOriginalRequestSize(t *testing.T) {
	// Store one of two blobs.
	cas, err := New(t.Context(), t.TempDir())
	if err != nil {
		t.Fatalf("create CAS: %v", err)
	}
	present, err := cas.Put(digest.SHA256, []byte("present"))
	if err != nil {
		t.Fatalf("store present blob: %v", err)
	}
	missing := digest.SHA256.FromBytes([]byte("missing"))

	// Capture the log.
	var logBuf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	// Ask about both blobs, and check the response and the log.
	s := &Service{cas: cas, config: server.Config{}}
	resp, err := s.FindMissingBlobs(t.Context(), &repb.FindMissingBlobsRequest{
		DigestFunction: repb.DigestFunction_SHA256,
		BlobDigests:    []*repb.Digest{present.Proto(), missing.Proto()},
	})
	if err != nil {
		t.Fatalf("FindMissingBlobs: %v", err)
	}
	if got, want := len(resp.MissingBlobDigests), 1; got != want {
		t.Fatalf("missing blobs = %d, want %d", got, want)
	}
	if got, want := logBuf.String(), "blobs=2 missing=1"; !strings.Contains(got, want) {
		t.Errorf("FindMissingBlobs log = %q, want it to contain %q", got, want)
	}
}
