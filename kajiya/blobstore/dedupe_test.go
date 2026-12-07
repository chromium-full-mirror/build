// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blobstore

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	bspb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/server"
)

// syncBuffer is a bytes.Buffer that is safe for concurrent use.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write appends p to the buffer.
func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns the content of the buffer.
func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// startDedupeTestServer starts services over an empty SHA-256 CAS that
// record client invocations with a new DedupeChecker, and with a new
// VirtualPresence if presence is set. It returns clients of the services, and
// a function that stops the services and returns the error logs that the
// test wrote meanwhile.
func startDedupeTestServer(t *testing.T, presence bool) (bspb.ByteStreamClient, repb.ContentAddressableStorageClient, func() string) {
	t.Helper()

	// Send error logs to a buffer until the end of the test.
	logs := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	// Start the services.
	cfg := server.Config{}
	cas, err := New(t.Context(), t.TempDir())
	if err != nil {
		t.Fatalf("create CAS: %v", err)
	}
	opts := ServiceOptions{Dedupe: NewDedupeChecker(t.Context())}
	if presence {
		opts.Presence = NewVirtualPresence(t.Context(), false)
	}
	lis := bufconn.Listen(bufferSize)
	s := grpc.NewServer(grpc.MaxRecvMsgSize(cfg.RecommendedMaxRecvMsgSize()))
	Register(s, cas, cfg, opts)
	go func() {
		if err := s.Serve(lis); err != nil {
			t.Errorf("Failed to serve gRPC server: %v", err)
		}
	}()
	t.Cleanup(func() {
		s.Stop()
		_ = lis.Close()
	})

	// Connect the clients. Stop the services before reading the logs: Write
	// records an upload after it has answered the client.
	bs, casCli := dialSimulateClients(t, lis, cfg)
	return bs, casCli, func() string {
		s.GracefulStop()
		return logs.String()
	}
}

// TestDedupeCheckerNotes checks that NoteQuery and NoteUpload report only
// the first lookup or upload of a blob by an invocation, and that lookups,
// uploads, invocations, digest functions and sizes are recorded separately.
func TestDedupeCheckerNotes(t *testing.T) {
	blake3Fn, err := digest.Lookup(repb.DigestFunction_BLAKE3)
	if err != nil {
		t.Fatal(err)
	}
	d := NewDedupeChecker(t.Context())
	dg := digest.SHA256.FromBytes([]byte("x"))
	otherSize := digest.Digest{Hash: dg.Hash, SizeBytes: dg.SizeBytes + 1}
	for _, step := range []struct {
		name  string
		note  func(invID string, fn digest.Function, dg digest.Digest) bool
		invID string
		fn    digest.Function
		dg    digest.Digest
		want  bool
	}{
		{name: "first_query", note: d.NoteQuery, invID: "a", fn: digest.SHA256, dg: dg, want: true},
		{name: "repeated_query", note: d.NoteQuery, invID: "a", fn: digest.SHA256, dg: dg, want: false},
		{name: "first_upload_after_query", note: d.NoteUpload, invID: "a", fn: digest.SHA256, dg: dg, want: true},
		{name: "repeated_upload", note: d.NoteUpload, invID: "a", fn: digest.SHA256, dg: dg, want: false},
		{name: "query_by_other_invocation", note: d.NoteQuery, invID: "b", fn: digest.SHA256, dg: dg, want: true},
		{name: "upload_by_other_invocation", note: d.NoteUpload, invID: "b", fn: digest.SHA256, dg: dg, want: true},
		{name: "query_under_other_function", note: d.NoteQuery, invID: "a", fn: blake3Fn, dg: dg, want: true},
		{name: "upload_under_other_function", note: d.NoteUpload, invID: "a", fn: blake3Fn, dg: dg, want: true},
		{name: "query_with_other_size", note: d.NoteQuery, invID: "a", fn: digest.SHA256, dg: otherSize, want: true},
		{name: "upload_with_other_size", note: d.NoteUpload, invID: "a", fn: digest.SHA256, dg: otherSize, want: true},
	} {
		if got, want := step.note(step.invID, step.fn, step.dg), step.want; got != want {
			t.Errorf("%s: got %t, want %t", step.name, got, want)
		}
	}
}

// TestDedupeCheckerSweepDropsIdleRecords checks that the sweeper drops the
// record of an invocation that wasn't seen for virtualPresenceTTL, and keeps
// the record of one that was seen since.
func TestDedupeCheckerSweepDropsIdleRecords(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Record an upload by one invocation, and later by another.
		d := NewDedupeChecker(t.Context())
		dg := digest.SHA256.FromBytes([]byte("x"))
		d.NoteUpload("idle", digest.SHA256, dg)
		time.Sleep(virtualPresenceTTL / 2)
		d.NoteUpload("recent", digest.SHA256, dg)

		// Wait until the first sweep after the first record expired has run.
		time.Sleep(virtualPresenceTTL/2 + virtualPresenceSweepInterval + time.Second)

		// Check that only the second record is left.
		if got, want := d.NoteUpload("idle", digest.SHA256, dg), true; got != want {
			t.Errorf("NoteUpload(idle) = %t, want %t", got, want)
		}
		if got, want := d.NoteUpload("recent", digest.SHA256, dg), false; got != want {
			t.Errorf("NoteUpload(recent) = %t, want %t", got, want)
		}
	})
}

// dedupeCall makes the client of a dedupe test look up or upload data in
// ctx.
type dedupeCall func(ctx context.Context, t *testing.T, bs bspb.ByteStreamClient, casCli repb.ContentAddressableStorageClient, data []byte)

// queryCall looks data up with FindMissingBlobs.
func queryCall(ctx context.Context, t *testing.T, _ bspb.ByteStreamClient, casCli repb.ContentAddressableStorageClient, data []byte) {
	t.Helper()
	d := digest.SHA256.FromBytes(data)
	if _, err := casCli.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{BlobDigests: []*repb.Digest{d.Proto()}}); err != nil {
		t.Fatalf("FindMissingBlobs: %v", err)
	}
}

// batchUploadCall uploads data with BatchUpdateBlobs.
func batchUploadCall(ctx context.Context, t *testing.T, _ bspb.ByteStreamClient, casCli repb.ContentAddressableStorageClient, data []byte) {
	t.Helper()
	d := digest.SHA256.FromBytes(data)
	if _, err := casCli.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{
		Requests: []*repb.BatchUpdateBlobsRequest_Request{{Digest: d.Proto(), Data: data}},
	}); err != nil {
		t.Fatalf("BatchUpdateBlobs: %v", err)
	}
}

// writeCall uploads data with a ByteStream Write.
func writeCall(ctx context.Context, t *testing.T, bs bspb.ByteStreamClient, _ repb.ContentAddressableStorageClient, data []byte) {
	t.Helper()
	d := digest.SHA256.FromBytes(data)
	resName := fmt.Sprintf("test-instance/uploads/%s/blobs/%s/%d", uuid.New(), d.Hash, d.SizeBytes)
	if _, err := writeBlob(ctx, t, bs, resName, data); err != nil {
		t.Fatalf("Write: %v", err)
	}
}

// TestDedupeLogsRepeats checks that the services log a blob that an
// invocation looks up or uploads again, which for a Write is the upload of a
// blob that the CAS already has, and that they don't log a blob that another
// invocation looked up or uploaded. With virtual presence, a repeated Write
// takes the path that verifies the upload without storing it.
func TestDedupeLogsRepeats(t *testing.T) {
	for _, tc := range []struct {
		name string
		call dedupeCall
		// presence makes the services answer from virtual presence.
		presence  bool
		invIDs    []string
		wantLog   string
		wantCount int
	}{
		{name: "find_missing_blobs_repeat", call: queryCall, invIDs: []string{"a", "a"}, wantLog: "FindMissingBlobs queried same blob twice", wantCount: 1},
		{name: "find_missing_blobs_repeat_with_presence", call: queryCall, presence: true, invIDs: []string{"a", "a"}, wantLog: "FindMissingBlobs queried same blob twice", wantCount: 1},
		{name: "find_missing_blobs_other_invocation", call: queryCall, invIDs: []string{"a", "b"}, wantLog: "strict dedupe", wantCount: 0},
		{name: "batch_update_blobs_repeat", call: batchUploadCall, invIDs: []string{"a", "a"}, wantLog: "BatchUpdateBlobs uploaded same blob twice", wantCount: 1},
		{name: "batch_update_blobs_other_invocation", call: batchUploadCall, invIDs: []string{"a", "b"}, wantLog: "strict dedupe", wantCount: 0},
		{name: "write_repeat", call: writeCall, invIDs: []string{"a", "a"}, wantLog: "ByteStream Write uploaded same blob twice", wantCount: 1},
		{name: "write_repeat_with_presence", call: writeCall, presence: true, invIDs: []string{"a", "a"}, wantLog: "ByteStream Write uploaded same blob twice", wantCount: 1},
		{name: "write_other_invocation", call: writeCall, invIDs: []string{"a", "b"}, wantLog: "strict dedupe", wantCount: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Make the calls, one per invocation in invIDs.
			bs, casCli, stop := startDedupeTestServer(t, tc.presence)
			for _, invID := range tc.invIDs {
				tc.call(withInvocation(t, invID), t, bs, casCli, []byte("payload"))
			}

			// Check the logs.
			logs := stop()
			if got, want := strings.Count(logs, tc.wantLog), tc.wantCount; got != want {
				t.Errorf("%q logged %d times, want %d; logs:\n%s", tc.wantLog, got, want, logs)
			}
		})
	}
}

// TestDedupeCheckerBatchAndEmpty checks NoteQueries, NoteUploads, and that
// fn.Empty() is skipped without recording or reporting duplicates.
func TestDedupeCheckerBatchAndEmpty(t *testing.T) {
	d := NewDedupeChecker(t.Context())
	empty := digest.SHA256.Empty()
	d1 := digest.SHA256.FromBytes([]byte("one"))
	d2 := digest.SHA256.FromBytes([]byte("two"))

	// Single-digest methods always allow the empty blob.
	for i := range 2 {
		if !d.NoteQuery("a", digest.SHA256, empty) {
			t.Errorf("NoteQuery(empty) call %d = false, want true", i+1)
		}
		if !d.NoteUpload("a", digest.SHA256, empty) {
			t.Errorf("NoteUpload(empty) call %d = false, want true", i+1)
		}
	}

	// Batch queries report intra-batch and cross-batch repeats, skipping empty.
	if got := d.NoteQueries("a", digest.SHA256, []digest.Digest{empty, d1, d2, empty, d1}); !slices.Equal(got, []digest.Digest{d1}) {
		t.Errorf("NoteQueries first batch dupes = %v, want [%v]", got, d1)
	}
	if got := d.NoteQueries("a", digest.SHA256, []digest.Digest{d2, empty}); !slices.Equal(got, []digest.Digest{d2}) {
		t.Errorf("NoteQueries second batch dupes = %v, want [%v]", got, d2)
	}
	if got := d.NoteQueries("b", digest.SHA256, []digest.Digest{d1, d2}); len(got) != 0 {
		t.Errorf("NoteQueries other invocation dupes = %v, want none", got)
	}

	// Batch uploads track independently of queries and skip empty.
	if got := d.NoteUploads("a", digest.SHA256, []digest.Digest{empty, d1, d1, empty}); !slices.Equal(got, []digest.Digest{d1}) {
		t.Errorf("NoteUploads first batch dupes = %v, want [%v]", got, d1)
	}
	if got := d.NoteUploads("a", digest.SHA256, []digest.Digest{d1, d2}); !slices.Equal(got, []digest.Digest{d1}) {
		t.Errorf("NoteUploads second batch dupes = %v, want [%v]", got, d1)
	}
}

// TestDedupeMalformedFindMissingBlobsDoesNotRecord checks that a malformed
// digest in FindMissingBlobs fails before recording earlier valid digests.
func TestDedupeMalformedFindMissingBlobsDoesNotRecord(t *testing.T) {
	_, casCli, stop := startDedupeTestServer(t, false)
	ctx := withInvocation(t, "inv-malformed")
	valid := digest.SHA256.FromBytes([]byte("valid-blob"))
	bad := &repb.Digest{Hash: "not-a-valid-hash", SizeBytes: 1}

	// Reject a request containing a valid digest followed by a malformed one.
	_, err := casCli.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{
		BlobDigests: []*repb.Digest{valid.Proto(), bad},
	})
	if got := status.Code(err); got != codes.InvalidArgument {
		t.Fatalf("FindMissingBlobs malformed code = %v, want InvalidArgument (err = %v)", got, err)
	}

	// Querying the valid digest afterward must not trigger a duplicate error.
	if _, err := casCli.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{
		BlobDigests: []*repb.Digest{valid.Proto()},
	}); err != nil {
		t.Fatalf("FindMissingBlobs follow-up: %v", err)
	}
	if logs := stop(); strings.Contains(logs, "strict dedupe") {
		t.Errorf("unexpected strict dedupe log after malformed request:\n%s", logs)
	}
}

// TestDedupeEmptyBlobNotLogged checks that repeated lookups and uploads of the
// empty blob do not log strict dedupe errors.
func TestDedupeEmptyBlobNotLogged(t *testing.T) {
	bs, casCli, stop := startDedupeTestServer(t, false)
	ctx := withInvocation(t, "inv-empty")

	// Query and upload the empty blob twice through every path.
	for range 2 {
		queryCall(ctx, t, bs, casCli, nil)
		batchUploadCall(ctx, t, bs, casCli, nil)
		writeCall(ctx, t, bs, casCli, nil)
	}
	if logs := stop(); strings.Contains(logs, "strict dedupe") {
		t.Errorf("unexpected strict dedupe log for empty blob:\n%s", logs)
	}
}
