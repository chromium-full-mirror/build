// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package actioncache

import (
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
)

// TestUpdateActionResult_RejectsIncompleteRequest checks that
// UpdateActionResult rejects a request without an action result or without
// an action digest with INVALID_ARGUMENT.
func TestUpdateActionResult_RejectsIncompleteRequest(t *testing.T) {
	// Create a service with an empty action cache, and store an action in
	// its CAS so that only the missing field is wrong with each request.
	cas, err := blobstore.NewWithOpts(t.Context(), t.TempDir(), blobstore.Options{})
	if err != nil {
		t.Fatalf("blobstore.NewWithOpts: %v", err)
	}
	ac, err := New(t.Context(), t.TempDir(), cas)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	svc := &Service{ac: ac, cas: cas}
	action, err := proto.Marshal(&repb.Action{})
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	actionDigest, err := cas.Put(digest.SHA256, action)
	if err != nil {
		t.Fatalf("cas.Put: %v", err)
	}

	// Send each incomplete request and check that it is rejected.
	for _, tc := range []struct {
		name string
		req  *repb.UpdateActionResultRequest
	}{
		{
			name: "missing_action_result",
			req:  &repb.UpdateActionResultRequest{ActionDigest: actionDigest.Proto()},
		},
		{
			name: "missing_action_digest",
			req:  &repb.UpdateActionResultRequest{ActionResult: &repb.ActionResult{}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.UpdateActionResult(t.Context(), tc.req)
			if got, want := status.Code(err), codes.InvalidArgument; got != want {
				t.Errorf("UpdateActionResult: code %v (%v), want %v", got, err, want)
			}
		})
	}
}

// newServiceForTest returns a Service with an empty action cache and CAS in
// temporary directories, and the CAS.
func newServiceForTest(t *testing.T) (*Service, *blobstore.ContentAddressableStorage) {
	t.Helper()
	cas := newTestCAS(t)
	ac, err := New(t.Context(), t.TempDir(), cas)
	if err != nil {
		t.Fatalf("actioncache.New: %v", err)
	}
	return &Service{ac: ac, cas: cas}, cas
}

// putBlob stores the serialized m in cas and returns its SHA-256 digest.
func putBlob(t *testing.T, cas *blobstore.ContentAddressableStorage, m proto.Message) *repb.Digest {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	return putBytes(t, cas, b)
}

// putAction stores an empty Action in cas and returns its digest, which
// UpdateActionResult accepts as an action digest.
func putAction(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.Digest {
	t.Helper()
	return putBlob(t, cas, &repb.Action{})
}

// TestGetActionResult_InlinesPerRequest checks that GetActionResult inlines
// the stdout and output files that the request asks for, and nothing for a
// request that asks for nothing.
func TestGetActionResult_InlinesPerRequest(t *testing.T) {
	// Cache a result whose stdout and output file are in the CAS.
	svc, cas := newServiceForTest(t)
	actionDigest := putAction(t, cas)
	if _, err := svc.UpdateActionResult(t.Context(), &repb.UpdateActionResultRequest{
		ActionDigest: actionDigest,
		ActionResult: &repb.ActionResult{
			OutputFiles:  []*repb.OutputFile{{Path: "out/result.txt", Digest: putBytes(t, cas, []byte("file-content"))}},
			StdoutDigest: putBytes(t, cas, []byte("stdout-content")),
		},
	}); err != nil {
		t.Fatalf("UpdateActionResult: %v", err)
	}

	for _, tc := range []struct {
		name       string
		req        *repb.GetActionResultRequest
		wantStdout string
		wantFile   string
	}{
		{
			name: "inline",
			req: &repb.GetActionResultRequest{
				ActionDigest:      actionDigest,
				InlineStdout:      true,
				InlineOutputFiles: []string{"out/result.txt"},
			},
			wantStdout: "stdout-content",
			wantFile:   "file-content",
		},
		{
			name: "digest_only",
			req:  &repb.GetActionResultRequest{ActionDigest: actionDigest},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Get the result.
			ar, err := svc.GetActionResult(t.Context(), tc.req)
			if err != nil {
				t.Fatalf("GetActionResult: %v", err)
			}
			if got, want := len(ar.GetOutputFiles()), 1; got != want {
				t.Fatalf("len(OutputFiles) = %d, want %d", got, want)
			}

			// Check the inlined content and the digests next to it.
			if got, want := string(ar.GetStdoutRaw()), tc.wantStdout; got != want {
				t.Errorf("StdoutRaw = %q, want %q", got, want)
			}
			if got, want := string(ar.GetOutputFiles()[0].GetContents()), tc.wantFile; got != want {
				t.Errorf("OutputFiles[0].Contents = %q, want %q", got, want)
			}
			if ar.GetStdoutDigest() == nil || ar.GetOutputFiles()[0].GetDigest() == nil {
				t.Error("digests are unset, want them in every result")
			}
		})
	}
}

// TestGetActionResult_SanitizesStoredRawBytes checks that GetActionResult
// serves the contents of a cached output file inline only to a client that
// asks for them, even if a stored cache entry carries raw bytes.
func TestGetActionResult_SanitizesStoredRawBytes(t *testing.T) {
	// Write an entry with inline output file contents directly into the
	// action cache, bypassing UpdateActionResult.
	svc, cas := newServiceForTest(t)
	actionDigest := putAction(t, cas)
	ad, err := digest.SHA256.FromProto(actionDigest)
	if err != nil {
		t.Fatalf("FromProto: %v", err)
	}
	stored := &repb.ActionResult{
		OutputFiles: []*repb.OutputFile{{
			Path:     "out/result.txt",
			Digest:   putBytes(t, cas, []byte("stored-file")),
			Contents: []byte("stored-file"),
		}},
	}
	if err := svc.ac.Put(digest.SHA256, ad, stored); err != nil {
		t.Fatalf("ActionCache.Put: %v", err)
	}

	for _, tc := range []struct {
		name         string
		inlineFiles  []string
		wantContents string
	}{
		{name: "digest_only"},
		{name: "inline", inlineFiles: []string{"out/result.txt"}, wantContents: "stored-file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Get the result.
			ar, err := svc.GetActionResult(t.Context(), &repb.GetActionResultRequest{
				ActionDigest:      actionDigest,
				InlineOutputFiles: tc.inlineFiles,
			})
			if err != nil {
				t.Fatalf("GetActionResult: %v", err)
			}
			if got, want := len(ar.GetOutputFiles()), 1; got != want {
				t.Fatalf("len(OutputFiles) = %d, want %d", got, want)
			}

			// Check the contents and the digest next to them.
			if got, want := string(ar.GetOutputFiles()[0].GetContents()), tc.wantContents; got != want {
				t.Errorf("OutputFiles[0].Contents = %q, want %q", got, want)
			}
			if ar.GetOutputFiles()[0].GetDigest() == nil {
				t.Error("OutputFiles[0].Digest is unset")
			}
		})
	}
}

// TestUpdateActionResult_RejectsInlineFileContents checks that
// UpdateActionResult rejects an output file with inline contents as
// InvalidArgument, as it rejects inline stdout and stderr.
func TestUpdateActionResult_RejectsInlineFileContents(t *testing.T) {
	svc, cas := newServiceForTest(t)
	_, err := svc.UpdateActionResult(t.Context(), &repb.UpdateActionResultRequest{
		ActionDigest: putAction(t, cas),
		ActionResult: &repb.ActionResult{
			OutputFiles: []*repb.OutputFile{{
				Path:     "out/result.txt",
				Digest:   putBytes(t, cas, []byte("hello")),
				Contents: []byte("hello"),
			}},
		},
	})
	if got, want := status.Code(err), codes.InvalidArgument; got != want {
		t.Errorf("status code = %v, want %v (err: %v)", got, want, err)
	}
}
