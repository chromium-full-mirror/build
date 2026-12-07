// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package actioncache

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	errpb "google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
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

// TestGetActionResult_MarksReferencedBlobsPresent checks that, with virtual
// presence, a cache hit makes the blobs that the result references present in
// the view of the client's invocation, and in no other, and with instance
// isolation only under the request's instance name.
func TestGetActionResult_MarksReferencedBlobsPresent(t *testing.T) {
	for _, tc := range []struct {
		name             string
		isolateInstances bool
	}{
		{name: "shared_instances", isolateInstances: false},
		{name: "isolated_instances", isolateInstances: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Cache a result whose stdout and output file are in the CAS, on
			// a service with virtual presence.
			svc, cas := newServiceForTest(t)
			vp := blobstore.NewVirtualPresence(t.Context(), tc.isolateInstances)
			svc.vp = vp
			actionDigest := putAction(t, cas)
			blobs := []*repb.Digest{
				putBytes(t, cas, []byte("file-content")),
				putBytes(t, cas, []byte("stdout-content")),
			}
			if _, err := svc.UpdateActionResult(t.Context(), &repb.UpdateActionResultRequest{
				ActionDigest: actionDigest,
				ActionResult: &repb.ActionResult{
					OutputFiles:  []*repb.OutputFile{{Path: "out/result.txt", Digest: blobs[0]}},
					StdoutDigest: blobs[1],
				},
			}); err != nil {
				t.Fatalf("UpdateActionResult: %v", err)
			}

			// Get the result in an invocation, under an instance name.
			bin, err := proto.Marshal(&repb.RequestMetadata{ToolInvocationId: "inv"})
			if err != nil {
				t.Fatalf("proto.Marshal: %v", err)
			}
			ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs("build.bazel.remote.execution.v2.requestmetadata-bin", string(bin)))
			if _, err := svc.GetActionResult(ctx, &repb.GetActionResultRequest{InstanceName: "instance-a", ActionDigest: actionDigest}); err != nil {
				t.Fatalf("GetActionResult: %v", err)
			}

			// Check where the blobs are present.
			for _, b := range blobs {
				d, err := digest.SHA256.FromProto(b)
				if err != nil {
					t.Fatalf("FromProto: %v", err)
				}
				for _, c := range []struct {
					invID, instance string
					want            bool
				}{
					{invID: "inv", instance: "instance-a", want: true},
					{invID: "inv", instance: "instance-b", want: !tc.isolateInstances},
					{invID: "other", instance: "instance-a", want: false},
				} {
					if got, want := vp.Has(c.invID, c.instance, digest.SHA256, d), c.want; got != want {
						t.Errorf("Has(%s, %s, %v) = %t, want %t", c.invID, c.instance, d, got, want)
					}
				}
			}
		})
	}
}

// TestGetActionResult_HideCacheHits checks that, when hiding cache hits,
// GetActionResult reports a cached action as a miss while the action cache
// keeps the entry for Execute to find.
func TestGetActionResult_HideCacheHits(t *testing.T) {
	// Cache a result on a service that hides cache hits.
	svc, cas := newServiceForTest(t)
	svc.hideHits = true
	actionDigest := putAction(t, cas)
	ar := &repb.ActionResult{StdoutDigest: putBytes(t, cas, []byte("stdout"))}
	d, err := digest.SHA256.FromProto(actionDigest)
	if err != nil {
		t.Fatalf("digest.SHA256.FromProto: %v", err)
	}
	if err := svc.ac.Put(digest.SHA256, d, ar); err != nil {
		t.Fatalf("ac.Put: %v", err)
	}

	// Check that GetActionResult reports a miss.
	_, err = svc.GetActionResult(t.Context(), &repb.GetActionResultRequest{ActionDigest: actionDigest})
	if got, want := status.Code(err), codes.NotFound; got != want {
		t.Errorf("GetActionResult: code = %v, want %v", got, want)
	}

	// Check that the action cache still has the result.
	got, err := svc.ac.Get(digest.SHA256, d)
	if err != nil {
		t.Fatalf("ac.Get: %v", err)
	}
	if !proto.Equal(got, ar) {
		t.Errorf("ac.Get = %v, want %v", got, ar)
	}
}

// TestGetActionResult_ReturnsStoredResult checks that GetActionResult returns
// the result that UpdateActionResult stored for the action.
func TestGetActionResult_ReturnsStoredResult(t *testing.T) {
	// Store a result.
	svc, cas := newServiceForTest(t)
	actionDigest := putAction(t, cas)
	stored := &repb.ActionResult{
		OutputFiles: []*repb.OutputFile{{Path: "out/result.txt", Digest: putBytes(t, cas, []byte("hello"))}},
	}
	if _, err := svc.UpdateActionResult(t.Context(), &repb.UpdateActionResultRequest{
		ActionDigest: actionDigest,
		ActionResult: stored,
	}); err != nil {
		t.Fatalf("UpdateActionResult: %v", err)
	}

	// Check that GetActionResult returns it.
	got, err := svc.GetActionResult(t.Context(), &repb.GetActionResultRequest{ActionDigest: actionDigest})
	if err != nil {
		t.Fatalf("GetActionResult: %v", err)
	}
	if !proto.Equal(got, stored) {
		t.Errorf("GetActionResult = %v, want %v", got, stored)
	}
}

// TestGetActionResult_NotFound checks that GetActionResult reports an action
// without a stored result as NotFound.
func TestGetActionResult_NotFound(t *testing.T) {
	svc, _ := newServiceForTest(t)
	_, err := svc.GetActionResult(t.Context(), &repb.GetActionResultRequest{ActionDigest: missingDigest("action")})
	if got, want := status.Code(err), codes.NotFound; got != want {
		t.Errorf("GetActionResult: code = %v, want %v (err: %v)", got, want, err)
	}
}

// TestGetActionResult_DigestFunction checks that GetActionResult accepts the
// advertised digest function, SHA-256 by default, explicitly or as UNKNOWN,
// and rejects other functions as InvalidArgument.
func TestGetActionResult_DigestFunction(t *testing.T) {
	// Store a result.
	svc, cas := newServiceForTest(t)
	actionDigest := putAction(t, cas)
	if _, err := svc.UpdateActionResult(t.Context(), &repb.UpdateActionResultRequest{
		ActionDigest: actionDigest,
		ActionResult: &repb.ActionResult{},
	}); err != nil {
		t.Fatalf("UpdateActionResult: %v", err)
	}

	// Look the result up with each digest function.
	for _, tc := range []struct {
		name     string
		fn       repb.DigestFunction_Value
		wantCode codes.Code
	}{
		{name: "unknown", fn: repb.DigestFunction_UNKNOWN, wantCode: codes.OK},
		{name: "sha256", fn: repb.DigestFunction_SHA256, wantCode: codes.OK},
		{name: "md5", fn: repb.DigestFunction_MD5, wantCode: codes.InvalidArgument},
		{name: "blake3", fn: repb.DigestFunction_BLAKE3, wantCode: codes.InvalidArgument},
		{name: "sha1", fn: repb.DigestFunction_SHA1, wantCode: codes.InvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.GetActionResult(t.Context(), &repb.GetActionResultRequest{
				ActionDigest:   actionDigest,
				DigestFunction: tc.fn,
			})
			if got, want := status.Code(err), tc.wantCode; got != want {
				t.Errorf("GetActionResult: code = %v, want %v (err: %v)", got, want, err)
			}
		})
	}
}

// TestGetActionResult_RejectsMalformedDigest checks that GetActionResult
// reports a malformed action digest as InvalidArgument.
func TestGetActionResult_RejectsMalformedDigest(t *testing.T) {
	svc, _ := newServiceForTest(t)
	for _, tc := range []struct {
		name   string
		digest *repb.Digest
	}{
		{name: "non_hex", digest: &repb.Digest{Hash: strings.Repeat("z", 64), SizeBytes: 1}},
		{name: "wrong_length", digest: &repb.Digest{Hash: "abcd", SizeBytes: 1}},
		{name: "negative_size", digest: &repb.Digest{Hash: digest.SHA256.FromBytes([]byte("x")).Hash, SizeBytes: -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.GetActionResult(t.Context(), &repb.GetActionResultRequest{ActionDigest: tc.digest})
			if got, want := status.Code(err), codes.InvalidArgument; got != want {
				t.Errorf("GetActionResult: code = %v, want %v (err: %v)", got, want, err)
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

// missingDigest returns a well-formed SHA-256 digest, distinct for each name,
// of a blob that no test stores in the CAS.
func missingDigest(name string) *repb.Digest {
	return digest.SHA256.FromBytes([]byte("not uploaded: " + name)).Proto()
}

// TestUpdateActionResult_AcceptsPresentBlobs checks that UpdateActionResult
// stores and returns a result whose referenced blobs are all in the CAS.
func TestUpdateActionResult_AcceptsPresentBlobs(t *testing.T) {
	for _, tc := range []struct {
		name string
		ar   func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.ActionResult
	}{
		{
			name: "files_and_logs",
			ar: func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.ActionResult {
				return &repb.ActionResult{
					OutputFiles:  []*repb.OutputFile{{Path: "out/result.txt", Digest: putBytes(t, cas, []byte("hello"))}},
					StdoutDigest: putBytes(t, cas, []byte("stdout")),
					StderrDigest: putBytes(t, cas, []byte("stderr")),
				}
			},
		},
		{
			name: "tree",
			ar: func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.ActionResult {
				tree := &repb.Tree{
					Root: &repb.Directory{
						Files: []*repb.FileNode{{Name: "root.txt", Digest: putBytes(t, cas, []byte("root file"))}},
					},
					Children: []*repb.Directory{{
						Files: []*repb.FileNode{{Name: "child.txt", Digest: putBytes(t, cas, []byte("child file"))}},
					}},
				}
				return &repb.ActionResult{
					OutputDirectories: []*repb.OutputDirectory{{Path: "out", TreeDigest: putBlob(t, cas, tree)}},
				}
			},
		},
		{
			// Clients don't upload the empty blob, but the CAS always has
			// it.
			name: "empty_blobs",
			ar: func(*testing.T, *blobstore.ContentAddressableStorage) *repb.ActionResult {
				empty := digest.SHA256.Empty().Proto()
				return &repb.ActionResult{
					OutputFiles:  []*repb.OutputFile{{Path: "out/empty", Digest: empty}},
					StdoutDigest: empty,
					StderrDigest: empty,
				}
			},
		},
		{
			name: "root_directory",
			ar: func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.ActionResult {
				sub := putBlob(t, cas, &repb.Directory{
					Files: []*repb.FileNode{{Name: "leaf.txt", Digest: putBytes(t, cas, []byte("leaf file"))}},
				})
				root := putBlob(t, cas, &repb.Directory{
					Directories: []*repb.DirectoryNode{{Name: "sub", Digest: sub}},
				})
				return &repb.ActionResult{
					OutputDirectories: []*repb.OutputDirectory{{Path: "out", RootDirectoryDigest: root}},
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Upload a result whose blobs are in the CAS.
			svc, cas := newServiceForTest(t)
			ar := tc.ar(t, cas)
			got, err := svc.UpdateActionResult(t.Context(), &repb.UpdateActionResultRequest{
				ActionDigest: putAction(t, cas),
				ActionResult: ar,
			})
			if err != nil {
				t.Fatalf("UpdateActionResult: %v", err)
			}

			// Check that it returns the result.
			if !proto.Equal(got, ar) {
				t.Errorf("UpdateActionResult returned %v, want %v", got, ar)
			}
		})
	}
}

// TestUpdateActionResult_RejectsMissingBlobs checks that UpdateActionResult
// rejects results with missing blobs as FailedPrecondition without caching them.
func TestUpdateActionResult_RejectsMissingBlobs(t *testing.T) {
	// outDir returns a result with the output directory d.
	outDir := func(d *repb.OutputDirectory) *repb.ActionResult {
		d.Path = "out"
		return &repb.ActionResult{OutputDirectories: []*repb.OutputDirectory{d}}
	}

	for _, tc := range []struct {
		name string
		// missingAction makes the request name an action that is missing
		// from the CAS, as missingDigest("action").
		missingAction bool
		ar            func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.ActionResult
		// wantMissing names the blobs, as passed to missingDigest, that
		// the status must report, in order.
		wantMissing []string
	}{
		{
			name:          "missing_action",
			missingAction: true,
			ar: func(*testing.T, *blobstore.ContentAddressableStorage) *repb.ActionResult {
				return &repb.ActionResult{}
			},
			wantMissing: []string{"action"},
		},
		{
			name: "missing_output_file",
			ar: func(*testing.T, *blobstore.ContentAddressableStorage) *repb.ActionResult {
				return &repb.ActionResult{OutputFiles: []*repb.OutputFile{{Path: "out/missing.txt", Digest: missingDigest("file")}}}
			},
			wantMissing: []string{"file"},
		},
		{
			name: "missing_stdout",
			ar: func(*testing.T, *blobstore.ContentAddressableStorage) *repb.ActionResult {
				return &repb.ActionResult{StdoutDigest: missingDigest("stdout")}
			},
			wantMissing: []string{"stdout"},
		},
		{
			name: "missing_stderr",
			ar: func(*testing.T, *blobstore.ContentAddressableStorage) *repb.ActionResult {
				return &repb.ActionResult{StderrDigest: missingDigest("stderr")}
			},
			wantMissing: []string{"stderr"},
		},
		{
			name: "missing_tree_blob",
			ar: func(*testing.T, *blobstore.ContentAddressableStorage) *repb.ActionResult {
				return outDir(&repb.OutputDirectory{TreeDigest: missingDigest("tree")})
			},
			wantMissing: []string{"tree"},
		},
		{
			name: "missing_file_in_tree_root",
			ar: func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.ActionResult {
				tree := &repb.Tree{Root: &repb.Directory{
					Files: []*repb.FileNode{{Name: "missing.txt", Digest: missingDigest("file")}},
				}}
				return outDir(&repb.OutputDirectory{TreeDigest: putBlob(t, cas, tree)})
			},
			wantMissing: []string{"file"},
		},
		{
			name: "missing_file_in_tree_children",
			ar: func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.ActionResult {
				tree := &repb.Tree{
					Root: &repb.Directory{},
					Children: []*repb.Directory{{
						Files: []*repb.FileNode{{Name: "missing.txt", Digest: missingDigest("file")}},
					}},
				}
				return outDir(&repb.OutputDirectory{TreeDigest: putBlob(t, cas, tree)})
			},
			wantMissing: []string{"file"},
		},
		{
			name: "missing_root_directory_blob",
			ar: func(*testing.T, *blobstore.ContentAddressableStorage) *repb.ActionResult {
				return outDir(&repb.OutputDirectory{RootDirectoryDigest: missingDigest("root")})
			},
			wantMissing: []string{"root"},
		},
		{
			name: "missing_file_in_root_directory",
			ar: func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.ActionResult {
				root := putBlob(t, cas, &repb.Directory{
					Files: []*repb.FileNode{{Name: "missing.txt", Digest: missingDigest("file")}},
				})
				return outDir(&repb.OutputDirectory{RootDirectoryDigest: root})
			},
			wantMissing: []string{"file"},
		},
		{
			name: "missing_nested_directory_blob",
			ar: func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.ActionResult {
				root := putBlob(t, cas, &repb.Directory{
					Directories: []*repb.DirectoryNode{{Name: "sub", Digest: missingDigest("sub")}},
				})
				return outDir(&repb.OutputDirectory{RootDirectoryDigest: root})
			},
			wantMissing: []string{"sub"},
		},
		{
			name: "missing_file_in_nested_directory",
			ar: func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.ActionResult {
				sub := putBlob(t, cas, &repb.Directory{
					Files: []*repb.FileNode{{Name: "leaf.txt", Digest: missingDigest("file")}},
				})
				root := putBlob(t, cas, &repb.Directory{
					Directories: []*repb.DirectoryNode{{Name: "sub", Digest: sub}},
				})
				return outDir(&repb.OutputDirectory{RootDirectoryDigest: root})
			},
			wantMissing: []string{"file"},
		},
		{
			name: "several_missing_blobs_in_root_directory",
			ar: func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.ActionResult {
				present := putBlob(t, cas, &repb.Directory{
					Files: []*repb.FileNode{{Name: "leaf.txt", Digest: missingDigest("leaf")}},
				})
				root := putBlob(t, cas, &repb.Directory{
					Files: []*repb.FileNode{{Name: "missing.txt", Digest: missingDigest("file")}},
					Directories: []*repb.DirectoryNode{
						{Name: "present", Digest: present},
						{Name: "sub1", Digest: missingDigest("sub1")},
						{Name: "sub2", Digest: missingDigest("sub2")},
					},
				})
				return &repb.ActionResult{
					OutputFiles:       []*repb.OutputFile{{Path: "out/missing.txt", Digest: missingDigest("output")}},
					OutputDirectories: []*repb.OutputDirectory{{Path: "dir", RootDirectoryDigest: root}},
				}
			},
			wantMissing: []string{"output", "sub1", "sub2", "file", "leaf"},
		},
		{
			name:          "several_missing_blobs",
			missingAction: true,
			ar: func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.ActionResult {
				tree := &repb.Tree{Root: &repb.Directory{
					Files: []*repb.FileNode{{Name: "again.txt", Digest: missingDigest("file")}},
				}}
				return &repb.ActionResult{
					OutputFiles:       []*repb.OutputFile{{Path: "out/missing.txt", Digest: missingDigest("file")}},
					StdoutDigest:      missingDigest("stdout"),
					StderrDigest:      putBytes(t, cas, []byte("stderr")),
					OutputDirectories: []*repb.OutputDirectory{{Path: "dir", TreeDigest: putBlob(t, cas, tree)}},
				}
			},
			wantMissing: []string{"action", "file", "stdout"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Upload the result.
			svc, cas := newServiceForTest(t)
			actionDigest := putAction(t, cas)
			if tc.missingAction {
				actionDigest = missingDigest("action")
			}
			_, err := svc.UpdateActionResult(t.Context(), &repb.UpdateActionResultRequest{
				ActionDigest: actionDigest,
				ActionResult: tc.ar(t, cas),
			})

			// Check that UpdateActionResult reported the missing blobs.
			st := status.Convert(err)
			if got, want := st.Code(), codes.FailedPrecondition; got != want {
				t.Fatalf("UpdateActionResult: code = %v, want %v (err: %v)", got, want, err)
			}
			var got []string
			for _, detail := range st.Details() {
				if pf, ok := detail.(*errpb.PreconditionFailure); ok {
					for _, v := range pf.Violations {
						got = append(got, v.Type+" "+v.Subject)
					}
				}
			}
			var want []string
			for _, name := range tc.wantMissing {
				d := missingDigest(name)
				want = append(want, fmt.Sprintf("MISSING blobs/%s/%d", d.Hash, d.SizeBytes))
			}
			if !slices.Equal(got, want) {
				t.Errorf("violations = %q, want %q", got, want)
			}

			// Check that it didn't cache the result.
			_, err = svc.GetActionResult(t.Context(), &repb.GetActionResultRequest{ActionDigest: actionDigest})
			if got, want := status.Code(err), codes.NotFound; got != want {
				t.Errorf("GetActionResult: code = %v, want %v (err: %v)", got, want, err)
			}
		})
	}
}

// TestUpdateActionResult_RejectsMalformedResult checks that
// UpdateActionResult rejects a result with a malformed output directory as
// InvalidArgument and doesn't cache it.
func TestUpdateActionResult_RejectsMalformedResult(t *testing.T) {
	for _, tc := range []struct {
		name   string
		outDir func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.OutputDirectory
	}{
		{
			name: "neither_directory_digest",
			outDir: func(*testing.T, *blobstore.ContentAddressableStorage) *repb.OutputDirectory {
				return &repb.OutputDirectory{Path: "out"}
			},
		},
		{
			name: "tree_blob_not_a_tree",
			outDir: func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.OutputDirectory {
				return &repb.OutputDirectory{Path: "out", TreeDigest: putBytes(t, cas, []byte("not a Tree"))}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Upload a result with the output directory.
			svc, cas := newServiceForTest(t)
			actionDigest := putAction(t, cas)
			_, err := svc.UpdateActionResult(t.Context(), &repb.UpdateActionResultRequest{
				ActionDigest: actionDigest,
				ActionResult: &repb.ActionResult{OutputDirectories: []*repb.OutputDirectory{tc.outDir(t, cas)}},
			})

			// Check that UpdateActionResult rejected it and didn't cache it.
			if got, want := status.Code(err), codes.InvalidArgument; got != want {
				t.Errorf("UpdateActionResult: code = %v, want %v (err: %v)", got, want, err)
			}
			_, err = svc.GetActionResult(t.Context(), &repb.GetActionResultRequest{ActionDigest: actionDigest})
			if got, want := status.Code(err), codes.NotFound; got != want {
				t.Errorf("GetActionResult: code = %v, want %v (err: %v)", got, want, err)
			}
		})
	}
}

// TestUpdateActionResult_UnreadableBlobIsInternal checks that
// UpdateActionResult fails with Internal, not InvalidArgument, if it can't
// read a Directory blob that the result references, and doesn't cache the
// result.
func TestUpdateActionResult_UnreadableBlobIsInternal(t *testing.T) {
	// Put a directory where the CAS keeps the result's root Directory blob,
	// so that reading the blob fails.
	svc, cas := newServiceForTest(t)
	actionDigest := putAction(t, cas)
	rootDigest := missingDigest("root")
	d, err := digest.SHA256.FromProto(rootDigest)
	if err != nil {
		t.Fatalf("FromProto: %v", err)
	}
	if err := os.MkdirAll(cas.Path(digest.SHA256, d), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	// Upload a result with that output directory.
	_, err = svc.UpdateActionResult(t.Context(), &repb.UpdateActionResultRequest{
		ActionDigest: actionDigest,
		ActionResult: &repb.ActionResult{OutputDirectories: []*repb.OutputDirectory{{Path: "out", RootDirectoryDigest: rootDigest}}},
	})

	// Check that UpdateActionResult failed with Internal and didn't cache it.
	if got, want := status.Code(err), codes.Internal; got != want {
		t.Errorf("UpdateActionResult: code = %v, want %v (err: %v)", got, want, err)
	}
	_, err = svc.GetActionResult(t.Context(), &repb.GetActionResultRequest{ActionDigest: actionDigest})
	if got, want := status.Code(err), codes.NotFound; got != want {
		t.Errorf("GetActionResult: code = %v, want %v (err: %v)", got, want, err)
	}
}

// TestUpdateActionResult_RejectsMissingDigests checks that UpdateActionResult
// rejects a result with InvalidArgument, and doesn't cache it, if an output
// file, or a FileNode or DirectoryNode of an output directory, has no digest.
func TestUpdateActionResult_RejectsMissingDigests(t *testing.T) {
	// outDir returns a result with the output directory d.
	outDir := func(d *repb.OutputDirectory) *repb.ActionResult {
		d.Path = "out"
		return &repb.ActionResult{OutputDirectories: []*repb.OutputDirectory{d}}
	}

	// Upload each result, and check that it was rejected.
	for _, tc := range []struct {
		name string
		ar   func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.ActionResult
	}{
		{
			name: "output_file",
			ar: func(*testing.T, *blobstore.ContentAddressableStorage) *repb.ActionResult {
				return &repb.ActionResult{OutputFiles: []*repb.OutputFile{{Path: "out/no-digest.txt"}}}
			},
		},
		{
			name: "file_in_tree",
			ar: func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.ActionResult {
				tree := &repb.Tree{Root: &repb.Directory{Files: []*repb.FileNode{{Name: "no-digest.txt"}}}}
				return outDir(&repb.OutputDirectory{TreeDigest: putBlob(t, cas, tree)})
			},
		},
		{
			name: "file_in_root_directory",
			ar: func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.ActionResult {
				root := putBlob(t, cas, &repb.Directory{Files: []*repb.FileNode{{Name: "no-digest.txt"}}})
				return outDir(&repb.OutputDirectory{RootDirectoryDigest: root})
			},
		},
		{
			name: "directory_in_root_directory",
			ar: func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.ActionResult {
				root := putBlob(t, cas, &repb.Directory{Directories: []*repb.DirectoryNode{{Name: "no-digest"}}})
				return outDir(&repb.OutputDirectory{RootDirectoryDigest: root})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Upload the result.
			svc, cas := newServiceForTest(t)
			actionDigest := putAction(t, cas)
			_, err := svc.UpdateActionResult(t.Context(), &repb.UpdateActionResultRequest{
				ActionDigest: actionDigest,
				ActionResult: tc.ar(t, cas),
			})

			// Check that UpdateActionResult rejected it and didn't cache it.
			if got, want := status.Code(err), codes.InvalidArgument; got != want {
				t.Errorf("UpdateActionResult: code = %v, want %v (err: %v)", got, want, err)
			}
			if got, want := status.Convert(err).Message(), "has no digest"; !strings.Contains(got, want) {
				t.Errorf("UpdateActionResult: message = %q, want it to contain %q", got, want)
			}
			_, err = svc.GetActionResult(t.Context(), &repb.GetActionResultRequest{ActionDigest: actionDigest})
			if got, want := status.Code(err), codes.NotFound; got != want {
				t.Errorf("GetActionResult: code = %v, want %v (err: %v)", got, want, err)
			}
		})
	}
}
