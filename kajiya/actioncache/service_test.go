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
	"go.chromium.org/build/kajiya/server"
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

// TestGetActionResult_WrongSize checks that GetActionResult reports a digest
// with a stored action's hash but another size as NotFound.
func TestGetActionResult_WrongSize(t *testing.T) {
	// Store a result.
	svc, cas := newServiceForTest(t)
	actionDigest := putAction(t, cas)
	if _, err := svc.UpdateActionResult(t.Context(), &repb.UpdateActionResultRequest{
		ActionDigest: actionDigest,
		ActionResult: &repb.ActionResult{},
	}); err != nil {
		t.Fatalf("UpdateActionResult: %v", err)
	}

	// Look it up with the wrong size.
	wrongSize := &repb.Digest{Hash: actionDigest.Hash, SizeBytes: actionDigest.SizeBytes + 1}
	_, err := svc.GetActionResult(t.Context(), &repb.GetActionResultRequest{ActionDigest: wrongSize})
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

// putActionWithSalt stores an Action in cas whose salt makes its digest
// unique. It caches an empty result for the Action in svc's action cache, so
// that ListActions lists it, and returns its digest and the Action.
func putActionWithSalt(t *testing.T, svc *Service, cas *blobstore.ContentAddressableStorage, salt string) (*repb.Digest, *repb.Action) {
	t.Helper()
	action := &repb.Action{Salt: []byte(salt)}
	d := putBlob(t, cas, action)
	putResult(t, svc, d)
	return d, action
}

// putResult caches an empty result in svc's action cache for the action with
// SHA-256 digest d.
func putResult(t *testing.T, svc *Service, d *repb.Digest) {
	t.Helper()
	dd, err := digest.SHA256.FromProto(d)
	if err != nil {
		t.Fatalf("FromProto: %v", err)
	}
	if err := svc.ac.Put(digest.SHA256, dd, &repb.ActionResult{}); err != nil {
		t.Fatalf("ActionCache.Put: %v", err)
	}
}

// lookupKey is the lookup key that the ListActions and AddActionLookup tests
// use.
const lookupKey = "some-key"

// addLookups associates each of digests with lookupKey through svc, in order.
func addLookups(t *testing.T, svc *Service, digests ...*repb.Digest) {
	t.Helper()
	for _, d := range digests {
		if _, err := svc.AddActionLookup(t.Context(), &repb.AddActionLookupRequest{
			LookupKey:    lookupKey,
			ActionDigest: d,
		}); err != nil {
			t.Fatalf("AddActionLookup(%v): %v", d, err)
		}
	}
}

// putLookupActions stores one Action per salt in cas, associates them with
// lookupKey in order, and returns their digests.
func putLookupActions(t *testing.T, svc *Service, cas *blobstore.ContentAddressableStorage, salts ...string) []*repb.Digest {
	t.Helper()
	var digests []*repb.Digest
	for _, salt := range salts {
		d, _ := putActionWithSalt(t, svc, cas, salt)
		digests = append(digests, d)
	}
	addLookups(t, svc, digests...)
	return digests
}

// deleteBlob removes the blob with SHA-256 digest d from cas.
func deleteBlob(t *testing.T, cas *blobstore.ContentAddressableStorage, d *repb.Digest) {
	t.Helper()
	dd, err := digest.SHA256.FromProto(d)
	if err != nil {
		t.Fatalf("FromProto: %v", err)
	}
	if err := cas.Delete(digest.SHA256, dd); err != nil {
		t.Fatalf("cas.Delete: %v", err)
	}
}

// listAllPages calls ListActions for lookupKey with page_size 1, following
// the returned tokens, and returns the actions of all pages in order. It fails
// the test if the last page doesn't arrive within maxPages calls.
func listAllPages(t *testing.T, svc *Service, maxPages int) []*repb.Action {
	t.Helper()
	var actions []*repb.Action
	token := ""
	for range maxPages {
		resp, err := svc.ListActions(t.Context(), &repb.ListActionsRequest{
			LookupKey: lookupKey,
			PageSize:  1,
			PageToken: token,
		})
		if err != nil {
			t.Fatalf("ListActions(token=%q): %v", token, err)
		}
		if got := len(resp.Actions); got > 1 {
			t.Fatalf("len(Actions) = %d, want <= 1 (token %q)", got, token)
		}
		actions = append(actions, resp.Actions...)
		token = resp.NextPageToken
		if token == "" {
			return actions
		}
	}
	t.Fatalf("ListActions returned next_page_token %q after %d pages, want the last page", token, maxPages)
	return nil
}

// actionSalts returns the salts of actions, which identify the actions that
// putActionWithSalt stored.
func actionSalts(actions []*repb.Action) []string {
	var s []string
	for _, a := range actions {
		s = append(s, string(a.Salt))
	}
	return s
}

// TestAddActionLookup_ThenListActions_HappyPath checks that ListActions
// returns the full Actions added to a key, newest first, on one page.
func TestAddActionLookup_ThenListActions_HappyPath(t *testing.T) {
	// Add two actions to a key.
	svc, cas := newServiceForTest(t)
	digestA, actionA := putActionWithSalt(t, svc, cas, "a")
	digestB, actionB := putActionWithSalt(t, svc, cas, "b")
	addLookups(t, svc, digestA, digestB)

	// List them.
	resp, err := svc.ListActions(t.Context(), &repb.ListActionsRequest{LookupKey: lookupKey})
	if err != nil {
		t.Fatalf("ListActions: %v", err)
	}
	if got, want := len(resp.Actions), 2; got != want {
		t.Fatalf("len(Actions) = %d, want %d", got, want)
	}
	if !proto.Equal(resp.Actions[0], actionB) {
		t.Errorf("Actions[0] = %v, want %v", resp.Actions[0], actionB)
	}
	if !proto.Equal(resp.Actions[1], actionA) {
		t.Errorf("Actions[1] = %v, want %v", resp.Actions[1], actionA)
	}
	if got, want := resp.NextPageToken, ""; got != want {
		t.Errorf("NextPageToken = %q, want %q", got, want)
	}
}

// TestAddActionLookup_RejectsInvalidRequests checks the status codes of
// AddActionLookup requests that it must reject.
func TestAddActionLookup_RejectsInvalidRequests(t *testing.T) {
	// Store a valid Action, a blob that doesn't parse as an Action because
	// its first byte, 'n', is a field tag with the undefined wire type 6,
	// and a directory where the CAS expects the file of a third blob, which
	// makes reading that blob fail with an I/O error.
	svc, cas := newServiceForTest(t)
	actionDigest := putAction(t, cas)
	malformed, err := cas.Put(digest.SHA256, []byte("not an Action"))
	if err != nil {
		t.Fatalf("cas.Put: %v", err)
	}
	unreadable := digest.SHA256.FromBytes([]byte("unreadable"))
	if err := os.MkdirAll(cas.Path(digest.SHA256, unreadable), 0o755); err != nil {
		t.Fatalf("os.MkdirAll: %v", err)
	}

	// Send each request and check its status code.
	for _, tc := range []struct {
		name string
		req  *repb.AddActionLookupRequest
		want codes.Code
	}{
		{
			name: "empty_key",
			req:  &repb.AddActionLookupRequest{ActionDigest: actionDigest},
			want: codes.InvalidArgument,
		},
		{
			name: "missing_action",
			req:  &repb.AddActionLookupRequest{LookupKey: lookupKey, ActionDigest: digest.SHA256.FromBytes([]byte("not-uploaded")).Proto()},
			want: codes.FailedPrecondition,
		},
		{
			name: "action_with_wrong_size",
			req: &repb.AddActionLookupRequest{
				LookupKey:    lookupKey,
				ActionDigest: &repb.Digest{Hash: actionDigest.Hash, SizeBytes: actionDigest.SizeBytes + 1},
			},
			want: codes.FailedPrecondition,
		},
		{
			name: "malformed_action",
			req:  &repb.AddActionLookupRequest{LookupKey: lookupKey, ActionDigest: malformed.Proto()},
			want: codes.InvalidArgument,
		},
		{
			name: "unreadable_action",
			req:  &repb.AddActionLookupRequest{LookupKey: lookupKey, ActionDigest: unreadable.Proto()},
			want: codes.Internal,
		},
		{
			name: "unsupported_digest_function",
			req: &repb.AddActionLookupRequest{
				LookupKey:      lookupKey,
				ActionDigest:   actionDigest,
				DigestFunction: repb.DigestFunction_MD5,
			},
			want: codes.InvalidArgument,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.AddActionLookup(t.Context(), tc.req)
			if got := status.Code(err); got != tc.want {
				t.Errorf("status code = %s, want %s (err: %v)", got, tc.want, err)
			}
		})
	}
}

// TestAddActionLookup_Idempotent checks that adding the same action to a key
// repeatedly lists it once.
func TestAddActionLookup_Idempotent(t *testing.T) {
	// Add one action three times.
	svc, cas := newServiceForTest(t)
	actionDigest, _ := putActionWithSalt(t, svc, cas, "a")
	addLookups(t, svc, actionDigest, actionDigest, actionDigest)

	// List it.
	resp, err := svc.ListActions(t.Context(), &repb.ListActionsRequest{LookupKey: lookupKey})
	if err != nil {
		t.Fatalf("ListActions: %v", err)
	}
	if got, want := len(resp.Actions), 1; got != want {
		t.Errorf("len(Actions) = %d, want %d", got, want)
	}
}

// TestListActions_RejectsInvalidRequests checks the status codes of
// ListActions requests that it must reject, against a key with one action.
func TestListActions_RejectsInvalidRequests(t *testing.T) {
	svc, cas := newServiceForTest(t)
	putLookupActions(t, svc, cas, "a")
	for _, tc := range []struct {
		name string
		req  *repb.ListActionsRequest
		want codes.Code
	}{
		{
			name: "unknown_key",
			req:  &repb.ListActionsRequest{LookupKey: "no-such-key"},
			want: codes.NotFound,
		},
		{
			name: "empty_key",
			req:  &repb.ListActionsRequest{},
			want: codes.InvalidArgument,
		},
		{
			name: "negative_page_size",
			req:  &repb.ListActionsRequest{LookupKey: lookupKey, PageSize: -1},
			want: codes.InvalidArgument,
		},
		{
			name: "unsupported_digest_function",
			req:  &repb.ListActionsRequest{LookupKey: lookupKey, DigestFunction: repb.DigestFunction_MD5},
			want: codes.InvalidArgument,
		},
		{
			name: "page_token_not_a_number",
			req:  &repb.ListActionsRequest{LookupKey: lookupKey, PageToken: "next"},
			want: codes.InvalidArgument,
		},
		{
			name: "page_token_negative",
			req:  &repb.ListActionsRequest{LookupKey: lookupKey, PageToken: "-1"},
			want: codes.InvalidArgument,
		},
		{
			name: "page_token_out_of_range",
			req:  &repb.ListActionsRequest{LookupKey: lookupKey, PageToken: "1"},
			want: codes.InvalidArgument,
		},
		{
			// 2^31 doesn't fit in a 32-bit int.
			name: "page_token_above_int32",
			req:  &repb.ListActionsRequest{LookupKey: lookupKey, PageToken: "2147483648"},
			want: codes.InvalidArgument,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.ListActions(t.Context(), tc.req)
			if got := status.Code(err); got != tc.want {
				t.Errorf("status code = %s, want %s (err: %v)", got, tc.want, err)
			}
		})
	}
}

// TestListActions_OmitsMissingActions checks that ListActions omits an entry
// whose Action blob is gone from the CAS and lists the others.
func TestListActions_OmitsMissingActions(t *testing.T) {
	// Add two actions to a key and remove the older one's Action blob.
	svc, cas := newServiceForTest(t)
	digests := putLookupActions(t, svc, cas, "a", "b")
	deleteBlob(t, cas, digests[0])

	// List the key.
	resp, err := svc.ListActions(t.Context(), &repb.ListActionsRequest{LookupKey: lookupKey})
	if err != nil {
		t.Fatalf("ListActions: %v", err)
	}
	if got, want := actionSalts(resp.Actions), []string{"b"}; !slices.Equal(got, want) {
		t.Errorf("salts of listed actions = %q, want %q", got, want)
	}
}

// TestListActions_AllActionsMissing checks that ListActions reports a key
// whose Action blobs are all gone from the CAS as NotFound.
func TestListActions_AllActionsMissing(t *testing.T) {
	// Add an action to a key and remove its Action blob.
	svc, cas := newServiceForTest(t)
	digests := putLookupActions(t, svc, cas, "a")
	deleteBlob(t, cas, digests[0])

	// List the key.
	_, err := svc.ListActions(t.Context(), &repb.ListActionsRequest{LookupKey: lookupKey})
	if got, want := status.Code(err), codes.NotFound; got != want {
		t.Errorf("status code = %s, want %s (err: %v)", got, want, err)
	}
}

// TestListActions_PageSize checks that ListActions returns at most page_size
// actions, with a next_page_token if and only if more entries remain.
func TestListActions_PageSize(t *testing.T) {
	svc, cas := newServiceForTest(t)
	putLookupActions(t, svc, cas, "a", "b", "c")
	for _, tc := range []struct {
		name      string
		pageSize  int32
		wantSalts []string
		wantToken bool
	}{
		{name: "unset_returns_all", pageSize: 0, wantSalts: []string{"c", "b", "a"}},
		{name: "smaller_than_entries", pageSize: 2, wantSalts: []string{"c", "b"}, wantToken: true},
		{name: "equal_to_entries", pageSize: 3, wantSalts: []string{"c", "b", "a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := svc.ListActions(t.Context(), &repb.ListActionsRequest{
				LookupKey: lookupKey,
				PageSize:  tc.pageSize,
			})
			if err != nil {
				t.Fatalf("ListActions: %v", err)
			}
			if got := actionSalts(resp.Actions); !slices.Equal(got, tc.wantSalts) {
				t.Errorf("salts of listed actions = %q, want %q", got, tc.wantSalts)
			}
			if got, want := resp.NextPageToken != "", tc.wantToken; got != want {
				t.Errorf("NextPageToken = %q, want a token: %t", resp.NextPageToken, want)
			}
		})
	}
}

// TestListActions_PagesThroughAllEntries checks that following the tokens of
// ListActions with page_size 1 returns every entry of a key once, newest
// first.
func TestListActions_PagesThroughAllEntries(t *testing.T) {
	// Add three actions to a key.
	svc, cas := newServiceForTest(t)
	putLookupActions(t, svc, cas, "a", "b", "c")

	// Page through the key.
	if got, want := actionSalts(listAllPages(t, svc, 4)), []string{"c", "b", "a"}; !slices.Equal(got, want) {
		t.Errorf("salts of listed actions = %q, want %q", got, want)
	}
}

// TestListActions_PagingSkipsMissingBlobs checks that paging with page_size 1
// skips an entry whose Action blob is gone without losing or duplicating the
// entries around it.
func TestListActions_PagingSkipsMissingBlobs(t *testing.T) {
	// Add three actions to a key and remove the middle one's Action blob.
	svc, cas := newServiceForTest(t)
	digests := putLookupActions(t, svc, cas, "a", "b", "c")
	deleteBlob(t, cas, digests[1])

	// Page through the key.
	if got, want := actionSalts(listAllPages(t, svc, 4)), []string{"c", "a"}; !slices.Equal(got, want) {
		t.Errorf("salts of listed actions = %q, want %q", got, want)
	}
}

// TestListActions_HideHits verifies that -simulate_action_cache_misses also
// hides the lookup index: the follow-up GetActionResult would be a forced
// miss, so returning candidates would only waste client-side verification.
func TestListActions_HideHits(t *testing.T) {
	// Add an action to a key, then hide cache hits.
	svc, cas := newServiceForTest(t)
	putLookupActions(t, svc, cas, "a")
	svc.hideHits = true

	// List the key.
	_, err := svc.ListActions(t.Context(), &repb.ListActionsRequest{LookupKey: lookupKey})
	if got, want := status.Code(err), codes.NotFound; got != want {
		t.Errorf("status code = %s, want %s (err: %v)", got, want, err)
	}
}

// TestListActions_SimulateEmptyCAS checks that, with virtual presence,
// ListActions lists only the Actions in the view of the client's invocation,
// and with instance isolation in that of the request's instance name, and
// reports a key without any as NotFound.
func TestListActions_SimulateEmptyCAS(t *testing.T) {
	for _, tc := range []struct {
		name             string
		isolateInstances bool
		invID            string
		instance         string
		wantCode         codes.Code
		wantSalts        []string
	}{
		{name: "shared_same_instance", invID: "inv", instance: "instance-a", wantCode: codes.OK, wantSalts: []string{"b"}},
		{name: "shared_other_instance", invID: "inv", instance: "instance-b", wantCode: codes.OK, wantSalts: []string{"b"}},
		{name: "shared_other_invocation", invID: "other", instance: "instance-a", wantCode: codes.NotFound},
		{name: "isolated_same_instance", isolateInstances: true, invID: "inv", instance: "instance-a", wantCode: codes.OK, wantSalts: []string{"b"}},
		{name: "isolated_other_instance", isolateInstances: true, invID: "inv", instance: "instance-b", wantCode: codes.NotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Add two actions to a key, and make the newer one present in the
			// view of invocation "inv" under instance-a.
			svc, cas := newServiceForTest(t)
			digests := putLookupActions(t, svc, cas, "a", "b")
			vp := blobstore.NewVirtualPresence(t.Context(), tc.isolateInstances)
			svc.vp = vp
			d, err := digest.SHA256.FromProto(digests[1])
			if err != nil {
				t.Fatalf("FromProto: %v", err)
			}
			vp.MarkPresent("inv", "instance-a", digest.SHA256, d)

			// List the key in the case's invocation, under its instance name.
			bin, err := proto.Marshal(&repb.RequestMetadata{ToolInvocationId: tc.invID})
			if err != nil {
				t.Fatalf("proto.Marshal: %v", err)
			}
			ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs("build.bazel.remote.execution.v2.requestmetadata-bin", string(bin)))
			resp, err := svc.ListActions(ctx, &repb.ListActionsRequest{InstanceName: tc.instance, LookupKey: lookupKey})

			// Check the listed actions.
			if got, want := status.Code(err), tc.wantCode; got != want {
				t.Fatalf("status code = %s, want %s (err: %v)", got, want, err)
			}
			if got, want := actionSalts(resp.GetActions()), tc.wantSalts; !slices.Equal(got, want) {
				t.Errorf("salts of listed actions = %q, want %q", got, want)
			}
		})
	}
}

// TestListActions_OmitsMissingResults checks that ListActions omits an entry
// whose ActionResult is absent from the action cache, and lists the others.
func TestListActions_OmitsMissingResults(t *testing.T) {
	// Add two actions to a key, then remove the older one's cached result.
	svc, cas := newServiceForTest(t)
	digests := putLookupActions(t, svc, cas, "a", "b")
	older, err := digest.SHA256.FromProto(digests[0])
	if err != nil {
		t.Fatalf("FromProto: %v", err)
	}
	if err := os.Remove(svc.ac.path(digest.SHA256, older)); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if got, want := svc.ac.Has(digest.SHA256, older), false; got != want {
		t.Fatalf("Has(older) after removal = %t, want %t", got, want)
	}

	// List the key.
	resp, err := svc.ListActions(t.Context(), &repb.ListActionsRequest{LookupKey: lookupKey})
	if err != nil {
		t.Fatalf("ListActions: %v", err)
	}
	if got, want := actionSalts(resp.Actions), []string{"b"}; !slices.Equal(got, want) {
		t.Errorf("salts of listed actions = %q, want %q", got, want)
	}
}

// TestListActions_UnsetDigestFunction checks that AddActionLookup and
// ListActions without a digest function agree on the function of a SHA-256
// client's index even if the server advertises a function first that clients
// must name, such as BLAKE3.
func TestListActions_UnsetDigestFunction(t *testing.T) {
	// Create a service that advertises BLAKE3 before SHA-256.
	blake3Fn, err := digest.Lookup(repb.DigestFunction_BLAKE3)
	if err != nil {
		t.Fatal(err)
	}
	fns := []digest.Function{blake3Fn, digest.SHA256}
	cas, err := blobstore.NewWithOpts(t.Context(), t.TempDir(), blobstore.Options{DigestFunctions: fns})
	if err != nil {
		t.Fatalf("blobstore.NewWithOpts: %v", err)
	}
	ac, err := NewWithOpts(t.Context(), t.TempDir(), cas, Options{DigestFunctions: fns})
	if err != nil {
		t.Fatalf("actioncache.NewWithOpts: %v", err)
	}
	svc := &Service{ac: ac, cas: cas, config: server.Config{DigestFunctions: fns}}

	// Add a SHA-256 action to a key without naming the function.
	putLookupActions(t, svc, cas, "a")

	// List the key without naming the function.
	resp, err := svc.ListActions(t.Context(), &repb.ListActionsRequest{LookupKey: lookupKey})
	if err != nil {
		t.Fatalf("ListActions: %v", err)
	}
	if got, want := actionSalts(resp.Actions), []string{"a"}; !slices.Equal(got, want) {
		t.Errorf("salts of listed actions = %q, want %q", got, want)
	}
}

// TestListActions_UnsetDigestFunctionNotOmittable checks that ListActions
// without a digest function fails with INVALID_ARGUMENT if the server
// advertises no function that clients may leave unset.
func TestListActions_UnsetDigestFunctionNotOmittable(t *testing.T) {
	// Create a service that advertises only BLAKE3.
	blake3Fn, err := digest.Lookup(repb.DigestFunction_BLAKE3)
	if err != nil {
		t.Fatal(err)
	}
	svc, _ := newServiceForTest(t)
	svc.config = server.Config{DigestFunctions: []digest.Function{blake3Fn}}

	// List a key without naming the function.
	_, err = svc.ListActions(t.Context(), &repb.ListActionsRequest{LookupKey: lookupKey})
	if got, want := status.Code(err), codes.InvalidArgument; got != want {
		t.Errorf("status code = %s, want %s (err: %v)", got, want, err)
	}
}

// TestUpdateActionResult_StoresInlineOutputs checks that UpdateActionResult
// moves inlined content into the CAS and caches the result without it.
func TestUpdateActionResult_StoresInlineOutputs(t *testing.T) {
	sha := func(s string) *repb.Digest { return digest.SHA256.FromBytes([]byte(s)).Proto() }
	for _, tc := range []struct {
		name string
		ar   *repb.ActionResult
	}{
		{
			name: "without_digests",
			ar: &repb.ActionResult{
				StdoutRaw:   []byte("stdout"),
				StderrRaw:   []byte("stderr"),
				OutputFiles: []*repb.OutputFile{{Path: "out/a.txt", Contents: []byte("file")}},
			},
		},
		{
			// The CAS lacks the blobs, which the raw bytes provide.
			name: "with_digests",
			ar: &repb.ActionResult{
				StdoutRaw:    []byte("stdout"),
				StdoutDigest: sha("stdout"),
				StderrRaw:    []byte("stderr"),
				StderrDigest: sha("stderr"),
				OutputFiles:  []*repb.OutputFile{{Path: "out/a.txt", Digest: sha("file"), Contents: []byte("file")}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Upload the result.
			svc, cas := newServiceForTest(t)
			actionDigest := putAction(t, cas)
			resp, err := svc.UpdateActionResult(t.Context(), &repb.UpdateActionResultRequest{
				ActionDigest: actionDigest,
				ActionResult: tc.ar,
			})
			if err != nil {
				t.Fatalf("UpdateActionResult: %v", err)
			}

			// Check the response and the cached result.
			cached, err := svc.GetActionResult(t.Context(), &repb.GetActionResultRequest{ActionDigest: actionDigest})
			if err != nil {
				t.Fatalf("GetActionResult: %v", err)
			}
			want := &repb.ActionResult{
				StdoutDigest: sha("stdout"),
				StderrDigest: sha("stderr"),
				OutputFiles:  []*repb.OutputFile{{Path: "out/a.txt", Digest: sha("file")}},
			}
			for name, ar := range map[string]*repb.ActionResult{"response": resp, "cached result": cached} {
				if !proto.Equal(ar, want) {
					t.Errorf("%s = %v, want %v", name, ar, want)
				}
			}

			// Check that the CAS has the content.
			for _, content := range []string{"stdout", "stderr", "file"} {
				if !cas.Has(digest.SHA256, digest.SHA256.FromBytes([]byte(content))) {
					t.Errorf("CAS lacks %q", content)
				}
			}
		})
	}
}

// TestUpdateActionResult_SharedInlineDigest checks that UpdateActionResult
// accepts a result when one field supplies a blob inline and another field
// references the same digest without repeating the bytes.
func TestUpdateActionResult_SharedInlineDigest(t *testing.T) {
	shared := []byte("shared-content")
	sharedDigest := digest.SHA256.FromBytes(shared)

	for _, tc := range []struct {
		name string
		ar   *repb.ActionResult
		want *repb.ActionResult
	}{
		{
			name: "stdout_raw_and_stderr_digest",
			ar: &repb.ActionResult{
				StdoutRaw:    shared,
				StderrDigest: sharedDigest.Proto(),
			},
			want: &repb.ActionResult{
				StdoutDigest: sharedDigest.Proto(),
				StderrDigest: sharedDigest.Proto(),
			},
		},
		{
			name: "two_output_files_one_inline",
			ar: &repb.ActionResult{
				OutputFiles: []*repb.OutputFile{
					{Path: "out/a.txt", Contents: shared},
					{Path: "out/b.txt", Digest: sharedDigest.Proto()},
				},
			},
			want: &repb.ActionResult{
				OutputFiles: []*repb.OutputFile{
					{Path: "out/a.txt", Digest: sharedDigest.Proto()},
					{Path: "out/b.txt", Digest: sharedDigest.Proto()},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Upload the result when the shared blob is not yet in the CAS.
			svc, cas := newServiceForTest(t)
			actionDigest := putAction(t, cas)
			resp, err := svc.UpdateActionResult(t.Context(), &repb.UpdateActionResultRequest{
				ActionDigest: actionDigest,
				ActionResult: tc.ar,
			})
			if err != nil {
				t.Fatalf("UpdateActionResult: %v", err)
			}

			// Verify the response, cached result, and stored CAS blob.
			cached, err := svc.GetActionResult(t.Context(), &repb.GetActionResultRequest{ActionDigest: actionDigest})
			if err != nil {
				t.Fatalf("GetActionResult: %v", err)
			}
			for name, ar := range map[string]*repb.ActionResult{"response": resp, "cached result": cached} {
				if !proto.Equal(ar, tc.want) {
					t.Errorf("%s = %v, want %v", name, ar, tc.want)
				}
			}
			got, err := cas.Get(digest.SHA256, sharedDigest)
			if err != nil {
				t.Fatalf("cas.Get: %v", err)
			}
			if string(got) != string(shared) {
				t.Errorf("cas.Get = %q, want %q", got, shared)
			}
		})
	}
}

// TestUpdateActionResult_InlineLeafInOutputDirectory checks that an already
// cached OutputDirectory whose leaf file shares a digest with an inline field
// still succeeds and passes ReferencedBlobs afterward.
func TestUpdateActionResult_InlineLeafInOutputDirectory(t *testing.T) {
	shared := []byte("shared-leaf-content")
	sharedDigest := digest.SHA256.FromBytes(shared)

	for _, tc := range []struct {
		name string
		ar   func(t *testing.T, cas *blobstore.ContentAddressableStorage) (input, want *repb.ActionResult)
	}{
		{
			name: "tree_leaf_matches_stdout_raw",
			ar: func(t *testing.T, cas *blobstore.ContentAddressableStorage) (*repb.ActionResult, *repb.ActionResult) {
				treeDigest := putBlob(t, cas, &repb.Tree{
					Root: &repb.Directory{
						Files: []*repb.FileNode{{Name: "root.txt", Digest: sharedDigest.Proto()}},
					},
					Children: []*repb.Directory{{
						Files: []*repb.FileNode{{Name: "child.txt", Digest: sharedDigest.Proto()}},
					}},
				})
				dirs := []*repb.OutputDirectory{{Path: "out", TreeDigest: treeDigest}}
				return &repb.ActionResult{
					StdoutRaw:         shared,
					OutputDirectories: dirs,
				}, &repb.ActionResult{
					StdoutDigest:      sharedDigest.Proto(),
					OutputDirectories: dirs,
				}
			},
		},
		{
			name: "root_directory_leaf_matches_stdout_raw",
			ar: func(t *testing.T, cas *blobstore.ContentAddressableStorage) (*repb.ActionResult, *repb.ActionResult) {
				sub := putBlob(t, cas, &repb.Directory{
					Files: []*repb.FileNode{{Name: "leaf.txt", Digest: sharedDigest.Proto()}},
				})
				root := putBlob(t, cas, &repb.Directory{
					Directories: []*repb.DirectoryNode{{Name: "sub", Digest: sub}},
				})
				dirs := []*repb.OutputDirectory{{Path: "out", RootDirectoryDigest: root}}
				return &repb.ActionResult{
					StdoutRaw:         shared,
					OutputDirectories: dirs,
				}, &repb.ActionResult{
					StdoutDigest:      sharedDigest.Proto(),
					OutputDirectories: dirs,
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Upload a result whose OutputDirectory structure is cached while
			// its leaf file is supplied inline via StdoutRaw.
			svc, cas := newServiceForTest(t)
			actionDigest := putAction(t, cas)
			input, want := tc.ar(t, cas)
			resp, err := svc.UpdateActionResult(t.Context(), &repb.UpdateActionResultRequest{
				ActionDigest: actionDigest,
				ActionResult: input,
			})
			if err != nil {
				t.Fatalf("UpdateActionResult: %v", err)
			}

			// Verify the response, cached result, stored CAS blob, and startup validation.
			cached, err := svc.GetActionResult(t.Context(), &repb.GetActionResultRequest{ActionDigest: actionDigest})
			if err != nil {
				t.Fatalf("GetActionResult: %v", err)
			}
			for name, ar := range map[string]*repb.ActionResult{"response": resp, "cached result": cached} {
				if !proto.Equal(ar, want) {
					t.Errorf("%s = %v, want %v", name, ar, want)
				}
			}
			got, err := cas.Get(digest.SHA256, sharedDigest)
			if err != nil {
				t.Fatalf("cas.Get: %v", err)
			}
			if string(got) != string(shared) {
				t.Errorf("cas.Get = %q, want %q", got, shared)
			}
			if _, err := ReferencedBlobs(cas, digest.SHA256, cached); err != nil {
				t.Errorf("ReferencedBlobs after UpdateActionResult: %v", err)
			}
		})
	}
}

// TestUpdateActionResult_RejectsInlineForOutputDirectoryStructure checks that
// inline payloads cannot satisfy uncached OutputDirectory structural blobs
// (TreeDigest, RootDirectoryDigest, or a missing nested child Directory), and
// that the rejected request writes zero inline blobs to the CAS.
func TestUpdateActionResult_RejectsInlineForOutputDirectoryStructure(t *testing.T) {
	for _, tc := range []struct {
		name           string
		ar             func(t *testing.T, cas *blobstore.ContentAddressableStorage) (result *repb.ActionResult, wantMissing digest.Digest)
		absentPayloads []string
	}{
		{
			name: "uncached_tree_digest_matching_stdout_raw",
			ar: func(*testing.T, *blobstore.ContentAddressableStorage) (*repb.ActionResult, digest.Digest) {
				d := digest.SHA256.FromBytes([]byte("not-a-tree"))
				return &repb.ActionResult{
					StdoutRaw:         []byte("not-a-tree"),
					StderrRaw:         []byte("extra-stderr"),
					OutputDirectories: []*repb.OutputDirectory{{Path: "out", TreeDigest: d.Proto()}},
				}, d
			},
			absentPayloads: []string{"not-a-tree", "extra-stderr"},
		},
		{
			name: "uncached_root_directory_digest_matching_output_file",
			ar: func(*testing.T, *blobstore.ContentAddressableStorage) (*repb.ActionResult, digest.Digest) {
				d := digest.SHA256.FromBytes([]byte("not-a-root-dir"))
				return &repb.ActionResult{
					StdoutRaw:         []byte("extra-stdout"),
					OutputFiles:       []*repb.OutputFile{{Path: "out/a.txt", Contents: []byte("not-a-root-dir")}},
					OutputDirectories: []*repb.OutputDirectory{{Path: "out/dir", RootDirectoryDigest: d.Proto()}},
				}, d
			},
			absentPayloads: []string{"not-a-root-dir", "extra-stdout"},
		},
		{
			name: "uncached_nested_directory_digest_matching_stdout_raw",
			ar: func(t *testing.T, cas *blobstore.ContentAddressableStorage) (*repb.ActionResult, digest.Digest) {
				sub := digest.SHA256.FromBytes([]byte("not-a-sub-dir"))
				root := putBlob(t, cas, &repb.Directory{
					Directories: []*repb.DirectoryNode{{Name: "sub", Digest: sub.Proto()}},
				})
				return &repb.ActionResult{
					StdoutRaw:         []byte("not-a-sub-dir"),
					OutputFiles:       []*repb.OutputFile{{Path: "out/a.txt", Contents: []byte("extra-file")}},
					OutputDirectories: []*repb.OutputDirectory{{Path: "out/dir", RootDirectoryDigest: root}},
				}, sub
			},
			absentPayloads: []string{"not-a-sub-dir", "extra-file"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Send the request whose structural directory digest matches an inline blob.
			svc, cas := newServiceForTest(t)
			actionDigest := putAction(t, cas)
			ar, wantMissing := tc.ar(t, cas)
			_, err := svc.UpdateActionResult(t.Context(), &repb.UpdateActionResultRequest{
				ActionDigest: actionDigest,
				ActionResult: ar,
			})

			// Verify FailedPrecondition reporting the structural digest as missing.
			st := status.Convert(err)
			if got, want := st.Code(), codes.FailedPrecondition; got != want {
				t.Fatalf("UpdateActionResult: code = %v, want %v (err: %v)", got, want, err)
			}
			var gotViolations []string
			for _, detail := range st.Details() {
				if pf, ok := detail.(*errpb.PreconditionFailure); ok {
					for _, v := range pf.Violations {
						gotViolations = append(gotViolations, v.Type+" "+v.Subject)
					}
				}
			}
			wantViolations := []string{fmt.Sprintf("MISSING blobs/%s/%d", wantMissing.Hash, wantMissing.SizeBytes)}
			if !slices.Equal(gotViolations, wantViolations) {
				t.Errorf("violations = %q, want %q", gotViolations, wantViolations)
			}

			// Verify neither the result nor any inline blob was written.
			_, err = svc.GetActionResult(t.Context(), &repb.GetActionResultRequest{ActionDigest: actionDigest})
			if got, want := status.Code(err), codes.NotFound; got != want {
				t.Errorf("GetActionResult: code = %v, want %v (err: %v)", got, want, err)
			}
			for _, payload := range tc.absentPayloads {
				if cas.Has(digest.SHA256, digest.SHA256.FromBytes([]byte(payload))) {
					t.Errorf("CAS unexpectedly contains inline blob %q after rejected UpdateActionResult", payload)
				}
			}
		})
	}
}

// TestUpdateActionResult_RejectsInvalidInlineDigests checks that
// UpdateActionResult rejects raw bytes with a wrong digest and caches nothing.
func TestUpdateActionResult_RejectsInvalidInlineDigests(t *testing.T) {
	other := digest.SHA256.FromBytes([]byte("other")).Proto()
	malformed := &repb.Digest{Hash: "abc", SizeBytes: 5}
	for _, tc := range []struct {
		name string
		ar   *repb.ActionResult
	}{
		{name: "stdout_mismatch", ar: &repb.ActionResult{StdoutRaw: []byte("stdout"), StdoutDigest: other}},
		{name: "stderr_mismatch", ar: &repb.ActionResult{StderrRaw: []byte("stderr"), StderrDigest: other}},
		{name: "file_mismatch", ar: &repb.ActionResult{OutputFiles: []*repb.OutputFile{{Path: "out/a.txt", Digest: other, Contents: []byte("file")}}}},
		{name: "malformed", ar: &repb.ActionResult{StdoutRaw: []byte("stdout"), StdoutDigest: malformed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, cas := newServiceForTest(t)
			actionDigest := putAction(t, cas)
			_, err := svc.UpdateActionResult(t.Context(), &repb.UpdateActionResultRequest{
				ActionDigest: actionDigest,
				ActionResult: tc.ar,
			})
			if got, want := status.Code(err), codes.InvalidArgument; got != want {
				t.Errorf("UpdateActionResult: code %v (%v), want %v", got, err, want)
			}
			_, err = svc.GetActionResult(t.Context(), &repb.GetActionResultRequest{ActionDigest: actionDigest})
			if got, want := status.Code(err), codes.NotFound; got != want {
				t.Errorf("GetActionResult: code %v (%v), want %v", got, err, want)
			}
		})
	}
}

// TestUpdateActionResult_RejectedDoesNotWriteInlineBlobs checks that a
// rejected UpdateActionResult leaves zero inline blobs written in the CAS.
func TestUpdateActionResult_RejectedDoesNotWriteInlineBlobs(t *testing.T) {
	other := digest.SHA256.FromBytes([]byte("other")).Proto()
	for _, tc := range []struct {
		name          string
		missingAction bool
		ar            *repb.ActionResult
		wantCode      codes.Code
		absentBlobs   []string
	}{
		{
			name: "later_inline_digest_mismatch",
			ar: &repb.ActionResult{
				StdoutRaw:    []byte("stdout-before-bad-stderr"),
				StderrRaw:    []byte("stderr-bad"),
				StderrDigest: other,
			},
			wantCode:    codes.InvalidArgument,
			absentBlobs: []string{"stdout-before-bad-stderr", "stderr-bad"},
		},
		{
			name: "output_file_inline_mismatch",
			ar: &repb.ActionResult{
				StdoutRaw:   []byte("stdout-before-bad-file"),
				StderrRaw:   []byte("stderr-before-bad-file"),
				OutputFiles: []*repb.OutputFile{{Path: "out/a.txt", Digest: other, Contents: []byte("file-bad")}},
			},
			wantCode:    codes.InvalidArgument,
			absentBlobs: []string{"stdout-before-bad-file", "stderr-before-bad-file", "file-bad"},
		},
		{
			name:          "missing_action_digest",
			missingAction: true,
			ar: &repb.ActionResult{
				StdoutRaw:   []byte("stdout-with-missing-action"),
				OutputFiles: []*repb.OutputFile{{Path: "out/a.txt", Contents: []byte("file-with-missing-action")}},
			},
			wantCode:    codes.FailedPrecondition,
			absentBlobs: []string{"stdout-with-missing-action", "file-with-missing-action"},
		},
		{
			name: "missing_referenced_blob",
			ar: &repb.ActionResult{
				StdoutRaw:   []byte("stdout-with-missing-file"),
				OutputFiles: []*repb.OutputFile{{Path: "out/missing.txt", Digest: missingDigest("file")}},
			},
			wantCode:    codes.FailedPrecondition,
			absentBlobs: []string{"stdout-with-missing-file"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Send the rejected UpdateActionResult request.
			svc, cas := newServiceForTest(t)
			actionDigest := putAction(t, cas)
			if tc.missingAction {
				actionDigest = missingDigest("action")
			}
			_, err := svc.UpdateActionResult(t.Context(), &repb.UpdateActionResultRequest{
				ActionDigest: actionDigest,
				ActionResult: tc.ar,
			})
			if got := status.Code(err); got != tc.wantCode {
				t.Errorf("UpdateActionResult: code %v (%v), want %v", got, err, tc.wantCode)
			}

			// Verify neither the action result nor any inline blob was stored.
			_, err = svc.GetActionResult(t.Context(), &repb.GetActionResultRequest{ActionDigest: actionDigest})
			if got, want := status.Code(err), codes.NotFound; got != want {
				t.Errorf("GetActionResult: code %v (%v), want %v", got, err, want)
			}
			for _, content := range tc.absentBlobs {
				if cas.Has(digest.SHA256, digest.SHA256.FromBytes([]byte(content))) {
					t.Errorf("CAS unexpectedly contains inline blob %q after rejected UpdateActionResult", content)
				}
			}
		})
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
