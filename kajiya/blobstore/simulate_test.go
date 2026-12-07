// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blobstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/klauspost/compress/zstd"
	bspb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/server"
)

// startSimulateTestServer is like startTestServer, but the services answer
// from vp.
func startSimulateTestServer(t testing.TB, cas *ContentAddressableStorage, cfg server.Config, vp *VirtualPresence) *bufconn.Listener {
	t.Helper()
	lis := bufconn.Listen(bufferSize)
	s := grpc.NewServer(grpc.MaxRecvMsgSize(cfg.RecommendedMaxRecvMsgSize()))
	Register(s, cas, cfg, ServiceOptions{Presence: vp})
	go func() {
		if err := s.Serve(lis); err != nil {
			t.Errorf("Failed to serve gRPC server: %v", err)
		}
	}()
	t.Cleanup(func() {
		s.Stop()
		_ = lis.Close()
	})
	return lis
}

// dialSimulateClients returns ByteStream and CAS clients connected to lis
// that accept messages up to the size that cfg recommends.
func dialSimulateClients(t testing.TB, lis *bufconn.Listener, cfg server.Config) (bspb.ByteStreamClient, repb.ContentAddressableStorageClient) {
	t.Helper()
	conn, err := grpc.NewClient("passthrough://bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return lis.Dial()
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(cfg.RecommendedMaxRecvMsgSize())),
	)
	if err != nil {
		t.Fatalf("dial bufnet: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return bspb.NewByteStreamClient(conn), repb.NewContentAddressableStorageClient(conn)
}

// withInvocation returns a context derived from t.Context() whose outgoing
// RPCs carry a RequestMetadata with tool_invocation_id invID.
func withInvocation(t testing.TB, invID string) context.Context {
	t.Helper()
	bmd, err := proto.Marshal(&repb.RequestMetadata{ToolInvocationId: invID})
	if err != nil {
		t.Fatalf("marshal RequestMetadata: %v", err)
	}
	return metadata.AppendToOutgoingContext(t.Context(), "build.bazel.remote.execution.v2.requestmetadata-bin", string(bmd))
}

// setupSimulateTest starts services over an empty SHA-256 CAS that answer
// from a new VirtualPresence, with instance isolation if isolateInstances is
// true, and returns clients of them, the CAS, and the VirtualPresence.
func setupSimulateTest(t testing.TB, isolateInstances bool) (bspb.ByteStreamClient, repb.ContentAddressableStorageClient, *ContentAddressableStorage, *VirtualPresence) {
	t.Helper()
	cfg := server.Config{}
	cas, err := New(t.Context(), t.TempDir())
	if err != nil {
		t.Fatalf("create CAS: %v", err)
	}
	vp := NewVirtualPresence(t.Context(), isolateInstances)
	lis := startSimulateTestServer(t, cas, cfg, vp)
	bs, casCli := dialSimulateClients(t, lis, cfg)
	return bs, casCli, cas, vp
}

// writeBlob uploads data to the ByteStream resource resName with a single
// WriteRequest and returns the server's response.
func writeBlob(ctx context.Context, t *testing.T, bs bspb.ByteStreamClient, resName string, data []byte) (*bspb.WriteResponse, error) {
	t.Helper()
	stream, err := bs.Write(ctx)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := stream.Send(&bspb.WriteRequest{ResourceName: resName, FinishWrite: true, Data: data}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	return stream.CloseAndRecv()
}

// TestSimulateFindMissingBlobsHidesStoredBlobs checks that FindMissingBlobs
// reports a blob that the CAS has as missing until the invocation uploads it.
func TestSimulateFindMissingBlobsHidesStoredBlobs(t *testing.T) {
	// Store a blob in the CAS, as a previous build would have.
	_, casCli, cas, _ := setupSimulateTest(t, false)
	data := []byte("already-on-disk")
	d, err := cas.Put(digest.SHA256, data)
	if err != nil {
		t.Fatalf("seed CAS: %v", err)
	}

	// Check that it is missing.
	ctx := withInvocation(t, "inv-fresh")
	missing := func() int {
		t.Helper()
		resp, err := casCli.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{BlobDigests: []*repb.Digest{d.Proto()}})
		if err != nil {
			t.Fatalf("FindMissingBlobs: %v", err)
		}
		return len(resp.MissingBlobDigests)
	}
	if got, want := missing(), 1; got != want {
		t.Errorf("got %d missing blobs before upload, want %d", got, want)
	}

	// Upload it, and check that it isn't missing any more.
	if _, err := casCli.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{
		Requests: []*repb.BatchUpdateBlobsRequest_Request{{Digest: d.Proto(), Data: data}},
	}); err != nil {
		t.Fatalf("BatchUpdateBlobs: %v", err)
	}
	if got, want := missing(), 0; got != want {
		t.Errorf("got %d missing blobs after upload, want %d", got, want)
	}
}

// TestSimulateQueryWriteStatusHidesStoredBlobs checks that QueryWriteStatus
// reports the upload of a blob that the CAS has as not started until the blob
// is present for the invocation.
func TestSimulateQueryWriteStatusHidesStoredBlobs(t *testing.T) {
	// Store a blob in the CAS.
	bs, _, cas, vp := setupSimulateTest(t, false)
	d, err := cas.Put(digest.SHA256, []byte("query-me"))
	if err != nil {
		t.Fatalf("seed CAS: %v", err)
	}

	// Check that its upload is reported as not started.
	ctx := withInvocation(t, "inv-qws")
	resName := fmt.Sprintf("test-instance/uploads/%s/blobs/%s/%d", uuid.New(), d.Hash, d.SizeBytes)
	resp, err := bs.QueryWriteStatus(ctx, &bspb.QueryWriteStatusRequest{ResourceName: resName})
	if err != nil {
		t.Fatalf("QueryWriteStatus: %v", err)
	}
	if got, want := resp.Complete, false; got != want {
		t.Errorf("Complete before upload = %t, want %t", got, want)
	}

	// Make the blob present and check that its upload is complete.
	vp.MarkPresent("inv-qws", "test-instance", digest.SHA256, d)
	resp, err = bs.QueryWriteStatus(ctx, &bspb.QueryWriteStatusRequest{ResourceName: resName})
	if err != nil {
		t.Fatalf("QueryWriteStatus after upload: %v", err)
	}
	if got, want := resp.Complete, true; got != want {
		t.Errorf("Complete after upload = %t, want %t", got, want)
	}
	if got, want := resp.CommittedSize, d.SizeBytes; got != want {
		t.Errorf("CommittedSize = %d, want %d", got, want)
	}
}

// TestSimulateBatchUpdateBlobsKeepsStoredBlob checks that BatchUpdateBlobs of
// a blob that the CAS has succeeds without writing the blob again, and makes
// it present for the invocation.
func TestSimulateBatchUpdateBlobsKeepsStoredBlob(t *testing.T) {
	// Store a blob in the CAS and record its file.
	_, casCli, cas, vp := setupSimulateTest(t, false)
	data := []byte("duplicate-payload")
	d, err := cas.Put(digest.SHA256, data)
	if err != nil {
		t.Fatalf("seed CAS: %v", err)
	}
	path := cas.Path(digest.SHA256, d)
	infoBefore, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat before: %v", err)
	}

	// Upload it.
	resp, err := casCli.BatchUpdateBlobs(withInvocation(t, "inv-dup"), &repb.BatchUpdateBlobsRequest{
		Requests: []*repb.BatchUpdateBlobsRequest_Request{{Digest: d.Proto(), Data: data}},
	})
	if err != nil {
		t.Fatalf("BatchUpdateBlobs: %v", err)
	}
	if got, want := len(resp.Responses), 1; got != want {
		t.Fatalf("got %d responses, want %d", got, want)
	}
	if got, want := codes.Code(resp.Responses[0].Status.Code), codes.OK; got != want {
		t.Errorf("response status = %v, want %v", got, want)
	}

	// Check that the file wasn't written again, which would rename a new
	// file over it, and that the blob is present.
	infoAfter, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat after: %v", err)
	}
	if !os.SameFile(infoBefore, infoAfter) {
		t.Errorf("%s was replaced by a new file, want the stored one kept", path)
	}
	if got, want := vp.Has("inv-dup", "", digest.SHA256, d), true; got != want {
		t.Errorf("Has(inv-dup) = %t, want %t", got, want)
	}
}

// TestSimulateBatchReadBlobsGated checks that BatchReadBlobs reports a blob
// that the CAS has as missing until the invocation uploads it.
func TestSimulateBatchReadBlobsGated(t *testing.T) {
	// Store a blob in the CAS.
	_, casCli, cas, _ := setupSimulateTest(t, false)
	data := []byte("readme")
	d, err := cas.Put(digest.SHA256, data)
	if err != nil {
		t.Fatalf("seed CAS: %v", err)
	}

	// Check that reading it fails.
	ctx := withInvocation(t, "inv-r")
	resp, err := casCli.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{Digests: []*repb.Digest{d.Proto()}})
	if err != nil {
		t.Fatalf("BatchReadBlobs: %v", err)
	}
	if got, want := codes.Code(resp.Responses[0].Status.Code), codes.NotFound; got != want {
		t.Errorf("status before upload = %v, want %v", got, want)
	}

	// Upload it, and check that reading it succeeds.
	if _, err := casCli.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{
		Requests: []*repb.BatchUpdateBlobsRequest_Request{{Digest: d.Proto(), Data: data}},
	}); err != nil {
		t.Fatalf("BatchUpdateBlobs: %v", err)
	}
	resp, err = casCli.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{Digests: []*repb.Digest{d.Proto()}})
	if err != nil {
		t.Fatalf("BatchReadBlobs after upload: %v", err)
	}
	if got, want := codes.Code(resp.Responses[0].Status.Code), codes.OK; got != want {
		t.Errorf("status after upload = %v, want %v", got, want)
	}
	if got, want := string(resp.Responses[0].Data), string(data); got != want {
		t.Errorf("Data = %q, want %q", got, want)
	}
}

// TestSimulateReadGated checks that a ByteStream Read of a blob that the CAS
// has fails with NotFound until the blob is present for the invocation.
func TestSimulateReadGated(t *testing.T) {
	// Store a blob in the CAS.
	bs, _, cas, vp := setupSimulateTest(t, false)
	data := []byte("stream-me")
	d, err := cas.Put(digest.SHA256, data)
	if err != nil {
		t.Fatalf("seed CAS: %v", err)
	}

	// Check that reading it fails.
	ctx := withInvocation(t, "inv-read")
	resName := fmt.Sprintf("test-instance/blobs/%s/%d", d.Hash, d.SizeBytes)
	read := func() ([]byte, error) {
		stream, err := bs.Read(ctx, &bspb.ReadRequest{ResourceName: resName})
		if err != nil {
			return nil, err
		}
		var got []byte
		for {
			resp, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				return got, nil
			}
			if err != nil {
				return nil, err
			}
			got = append(got, resp.Data...)
		}
	}
	if _, err := read(); status.Code(err) != codes.NotFound {
		t.Errorf("Read before marking: err = %v, want code %v", err, codes.NotFound)
	}

	// Make the blob present, and check that reading it succeeds.
	vp.MarkPresent("inv-read", "test-instance", digest.SHA256, d)
	got, err := read()
	if err != nil {
		t.Fatalf("Read after marking: %v", err)
	}
	if got, want := string(got), string(data); got != want {
		t.Errorf("Read = %q, want %q", got, want)
	}
}

// TestSimulateGetTreeGated checks that GetTree fails with NotFound for a root
// that the CAS has until the root is present for the invocation, and with
// FailedPrecondition and one MISSING violation while a subdirectory that the
// root references twice isn't present for the invocation.
func TestSimulateGetTreeGated(t *testing.T) {
	// Store a root Directory with a subdirectory under two names in the CAS.
	_, casCli, cas, vp := setupSimulateTest(t, false)
	sub, err := cas.Put(digest.SHA256, marshalDir(t, &repb.Directory{Files: []*repb.FileNode{emptyFile("a")}}))
	if err != nil {
		t.Fatalf("seed CAS: %v", err)
	}
	root, err := cas.Put(digest.SHA256, marshalDir(t, &repb.Directory{Directories: []*repb.DirectoryNode{
		{Name: "sub", Digest: sub.Proto()},
		{Name: "sub_copy", Digest: sub.Proto()},
	}}))
	if err != nil {
		t.Fatalf("seed CAS: %v", err)
	}

	// Check that GetTree fails.
	ctx := withInvocation(t, "inv-tree")
	if _, err := getTree(ctx, t, casCli, root.Proto()); status.Code(err) != codes.NotFound {
		t.Errorf("GetTree before marking: err = %v, want code %v", err, codes.NotFound)
	}

	// Make the root present, and check that GetTree fails on the
	// subdirectory and names it once.
	vp.MarkPresent("inv-tree", "", digest.SHA256, root)
	_, err = getTree(ctx, t, casCli, root.Proto())
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("GetTree after marking the root: err = %v, want code %v", err, codes.FailedPrecondition)
	}
	var subjects []string
	for _, detail := range status.Convert(err).Details() {
		if pf, ok := detail.(*errdetails.PreconditionFailure); ok {
			for _, v := range pf.GetViolations() {
				subjects = append(subjects, v.GetSubject())
			}
		}
	}
	if got, want := subjects, []string{fmt.Sprintf("blobs/%s/%d", sub.Hash, sub.SizeBytes)}; !slices.Equal(got, want) {
		t.Errorf("GetTree after marking the root: violation subjects = %q, want %q", got, want)
	}

	// Make the subdirectory present too, and check that GetTree returns the
	// root and the subdirectory once per name.
	vp.MarkPresent("inv-tree", "", digest.SHA256, sub)
	dirs, err := getTree(ctx, t, casCli, root.Proto())
	if err != nil {
		t.Fatalf("GetTree after marking the subdirectory: %v", err)
	}
	if got, want := len(dirs), 3; got != want {
		t.Errorf("got %d directories after marking the subdirectory, want %d", got, want)
	}
}

// TestSimulatePerInvocationIsolation checks that a blob that one invocation
// uploaded is still missing for another.
func TestSimulatePerInvocationIsolation(t *testing.T) {
	// Store a blob in the CAS.
	_, casCli, cas, _ := setupSimulateTest(t, false)
	data := []byte("shared")
	d, err := cas.Put(digest.SHA256, data)
	if err != nil {
		t.Fatalf("seed CAS: %v", err)
	}

	// Upload it in invocation A.
	if _, err := casCli.BatchUpdateBlobs(withInvocation(t, "inv-A"), &repb.BatchUpdateBlobsRequest{
		Requests: []*repb.BatchUpdateBlobsRequest_Request{{Digest: d.Proto(), Data: data}},
	}); err != nil {
		t.Fatalf("BatchUpdateBlobs(A): %v", err)
	}

	// Check that it is missing in invocation B.
	resp, err := casCli.FindMissingBlobs(withInvocation(t, "inv-B"), &repb.FindMissingBlobsRequest{
		BlobDigests: []*repb.Digest{d.Proto()},
	})
	if err != nil {
		t.Fatalf("FindMissingBlobs(B): %v", err)
	}
	if got, want := len(resp.MissingBlobDigests), 1; got != want {
		t.Errorf("got %d missing blobs in B, want %d", got, want)
	}
}

// simulatedPresence reports, for each of FindMissingBlobs, BatchReadBlobs,
// Read, QueryWriteStatus and GetTree, whether it reports d as present in the
// view of the invocation that ctx carries and of the instance name instance.
// d must be the digest of a Directory, so that GetTree can read it.
func simulatedPresence(ctx context.Context, t *testing.T, bs bspb.ByteStreamClient, casCli repb.ContentAddressableStorageClient, instance string, d digest.Digest) map[string]bool {
	t.Helper()
	present := make(map[string]bool)

	// Look the blob up.
	fresp, err := casCli.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{InstanceName: instance, BlobDigests: []*repb.Digest{d.Proto()}})
	if err != nil {
		t.Fatalf("FindMissingBlobs: %v", err)
	}
	present["FindMissingBlobs"] = len(fresp.MissingBlobDigests) == 0

	// Read the blob, in a batch and as a stream.
	bresp, err := casCli.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{InstanceName: instance, Digests: []*repb.Digest{d.Proto()}})
	if err != nil {
		t.Fatalf("BatchReadBlobs: %v", err)
	}
	present["BatchReadBlobs"] = found(t, "BatchReadBlobs", status.ErrorProto(bresp.Responses[0].Status))
	rstream, err := bs.Read(ctx, &bspb.ReadRequest{ResourceName: fmt.Sprintf("%s/blobs/%s/%d", instance, d.Hash, d.SizeBytes)})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	_, err = rstream.Recv()
	present["Read"] = found(t, "Read", err)

	// Ask for the status of an upload of the blob.
	qresp, err := bs.QueryWriteStatus(ctx, &bspb.QueryWriteStatusRequest{ResourceName: fmt.Sprintf("%s/uploads/%s/blobs/%s/%d", instance, uuid.New(), d.Hash, d.SizeBytes)})
	if err != nil {
		t.Fatalf("QueryWriteStatus: %v", err)
	}
	present["QueryWriteStatus"] = qresp.Complete

	// Read the tree that the blob is the root of.
	_, err = getTreeResponses(ctx, t, casCli, &repb.GetTreeRequest{InstanceName: instance, RootDigest: d.Proto()})
	present["GetTree"] = found(t, "GetTree", err)

	return present
}

// found reports whether err, the error of an RPC that reads a blob, means
// that the blob was found. It fails the test unless err is nil or a NotFound
// error.
func found(t *testing.T, rpc string, err error) bool {
	t.Helper()
	if code := status.Code(err); code != codes.OK && code != codes.NotFound {
		t.Fatalf("%s: %v", rpc, err)
	}
	return err == nil
}

// TestSimulateInstanceNames checks that a blob that a client uploads or
// splices under one instance name is present under every instance name of
// the invocation by default, and only under that instance name with instance
// isolation. It uploads with ByteStream Write, both a new blob and one that
// the CAS already has, and with BatchUpdateBlobs.
func TestSimulateInstanceNames(t *testing.T) {
	// Prepare a root Directory, and ways to upload it under instance-a.
	data := marshalDir(t, &repb.Directory{Files: []*repb.FileNode{emptyFile("a")}})
	d := digest.SHA256.FromBytes(data)
	batchUpdate := func(ctx context.Context, t *testing.T, casCli repb.ContentAddressableStorageClient, blobs ...[]byte) {
		t.Helper()
		for _, b := range blobs {
			if _, err := casCli.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{
				InstanceName: "instance-a",
				Requests:     []*repb.BatchUpdateBlobsRequest_Request{{Digest: digest.SHA256.FromBytes(b).Proto(), Data: b}},
			}); err != nil {
				t.Fatalf("BatchUpdateBlobs: %v", err)
			}
		}
	}
	write := func(ctx context.Context, t *testing.T, bs bspb.ByteStreamClient, _ repb.ContentAddressableStorageClient) {
		resName := fmt.Sprintf("instance-a/uploads/%s/blobs/%s/%d", uuid.New(), d.Hash, d.SizeBytes)
		if _, err := writeBlob(ctx, t, bs, resName, data); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	batch := func(ctx context.Context, t *testing.T, _ bspb.ByteStreamClient, casCli repb.ContentAddressableStorageClient) {
		batchUpdate(ctx, t, casCli, data)
	}
	splice := func(ctx context.Context, t *testing.T, _ bspb.ByteStreamClient, casCli repb.ContentAddressableStorageClient) {
		chunks := [][]byte{data[:len(data)/2], data[len(data)/2:]}
		batchUpdate(ctx, t, casCli, chunks...)
		var chunkDigests []*repb.Digest
		for _, c := range chunks {
			chunkDigests = append(chunkDigests, digest.SHA256.FromBytes(c).Proto())
		}
		if _, err := casCli.SpliceBlob(ctx, &repb.SpliceBlobRequest{InstanceName: "instance-a", BlobDigest: d.Proto(), ChunkDigests: chunkDigests}); err != nil {
			t.Fatalf("SpliceBlob: %v", err)
		}
	}

	for _, tc := range []struct {
		name             string
		isolateInstances bool
		stored           bool
		upload           func(context.Context, *testing.T, bspb.ByteStreamClient, repb.ContentAddressableStorageClient)
	}{
		{name: "shared_write", upload: write},
		{name: "shared_write_stored", stored: true, upload: write},
		{name: "shared_batch_update", upload: batch},
		{name: "shared_splice", upload: splice},
		{name: "isolated_write", isolateInstances: true, upload: write},
		{name: "isolated_write_stored", isolateInstances: true, stored: true, upload: write},
		{name: "isolated_batch_update", isolateInstances: true, upload: batch},
		{name: "isolated_splice", isolateInstances: true, upload: splice},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Upload the blob under instance-a, after storing it in the CAS
			// if the case asks for it.
			bs, casCli, cas, _ := setupSimulateTest(t, tc.isolateInstances)
			if tc.stored {
				if _, err := cas.Put(digest.SHA256, data); err != nil {
					t.Fatalf("seed CAS: %v", err)
				}
			}
			ctx := withInvocation(t, "inv")
			tc.upload(ctx, t, bs, casCli)

			// Check where each RPC reports it as present.
			for _, instance := range []string{"instance-a", "instance-b"} {
				want := instance == "instance-a" || !tc.isolateInstances
				for rpc, got := range simulatedPresence(ctx, t, bs, casCli, instance, d) {
					if got != want {
						t.Errorf("%s under %s: present = %t, want %t", rpc, instance, got, want)
					}
				}
			}
		})
	}
}

// TestSimulateSpliceAndSplitInstanceNames checks that SpliceBlob and SplitBlob
// look the blob and its chunks up in the view of the request's instance name,
// and that SpliceBlob makes the blob present in that view: with instance
// isolation, another instance name of the invocation can neither splice the
// chunks nor split the blob.
func TestSimulateSpliceAndSplitInstanceNames(t *testing.T) {
	for _, tc := range []struct {
		name             string
		isolateInstances bool
		wantOther        codes.Code
	}{
		{name: "shared", isolateInstances: false, wantOther: codes.OK},
		{name: "isolated", isolateInstances: true, wantOther: codes.NotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Upload the chunks of a blob under instance-a.
			_, casCli, _, _ := setupSimulateTest(t, tc.isolateInstances)
			ctx := withInvocation(t, "inv")
			var chunkDigests []*repb.Digest
			for _, c := range [][]byte{[]byte("spliced "), []byte("blob")} {
				d := digest.SHA256.FromBytes(c)
				chunkDigests = append(chunkDigests, d.Proto())
				if _, err := casCli.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{
					InstanceName: "instance-a",
					Requests:     []*repb.BatchUpdateBlobsRequest_Request{{Digest: d.Proto(), Data: c}},
				}); err != nil {
					t.Fatalf("BatchUpdateBlobs: %v", err)
				}
			}
			blobDigest := digest.SHA256.FromBytes([]byte("spliced blob")).Proto()
			splice := func(instance string) error {
				_, err := casCli.SpliceBlob(ctx, &repb.SpliceBlobRequest{InstanceName: instance, BlobDigest: blobDigest, ChunkDigests: chunkDigests})
				return err
			}
			split := func(instance string) error {
				_, err := casCli.SplitBlob(ctx, &repb.SplitBlobRequest{InstanceName: instance, BlobDigest: blobDigest})
				return err
			}

			// Splice the chunks under instance-a, and check that the blob
			// can be split there.
			if err := splice("instance-a"); err != nil {
				t.Fatalf("SpliceBlob(instance-a): %v", err)
			}
			if err := split("instance-a"); err != nil {
				t.Errorf("SplitBlob(instance-a): %v", err)
			}

			// Check whether instance-b can split the blob and splice the
			// chunks.
			if got, want := status.Code(split("instance-b")), tc.wantOther; got != want {
				t.Errorf("SplitBlob(instance-b) code = %v, want %v", got, want)
			}
			if got, want := status.Code(splice("instance-b")), tc.wantOther; got != want {
				t.Errorf("SpliceBlob(instance-b) code = %v, want %v", got, want)
			}
		})
	}
}

// TestSimulateWriteAcceptsStoredBlob checks that a ByteStream Write of a blob
// that the CAS has receives every request of the upload, compressed or not,
// reports the blob's size as committed, doesn't write the blob again, and
// makes it readable in the invocation.
func TestSimulateWriteAcceptsStoredBlob(t *testing.T) {
	data := []byte("write-me write-me write-me")
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatalf("zstd.NewWriter: %v", err)
	}
	for _, tc := range []struct {
		name    string
		segment string
		payload []byte
	}{
		{name: "identity", segment: "blobs", payload: data},
		{name: "zstd", segment: "compressed-blobs/zstd", payload: enc.EncodeAll(data, nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Store the blob in the CAS and record its file.
			cas, err := New(t.Context(), t.TempDir())
			if err != nil {
				t.Fatalf("create CAS: %v", err)
			}
			s := newSimulateService(cas, NewVirtualPresence(t.Context(), false))
			d, err := cas.Put(digest.SHA256, data)
			if err != nil {
				t.Fatalf("seed CAS: %v", err)
			}
			path := cas.Path(digest.SHA256, d)
			infoBefore, err := os.Stat(path)
			if err != nil {
				t.Fatalf("stat before: %v", err)
			}

			// Upload it in two requests.
			ctx := incomingInvocation(t, "inv-w")
			half := len(tc.payload) / 2
			stream := &scriptedWriteServer{
				ctx: ctx,
				reqs: []*bspb.WriteRequest{
					{
						ResourceName: fmt.Sprintf("test-instance/uploads/%s/%s/%s/%d", uuid.New(), tc.segment, d.Hash, d.SizeBytes),
						Data:         tc.payload[:half],
					},
					{WriteOffset: int64(half), Data: tc.payload[half:], FinishWrite: true},
				},
			}
			if err := s.Write(stream); err != nil {
				t.Fatalf("Write: %v", err)
			}

			// Check that the service received both requests before it
			// answered, and the response.
			if got, want := stream.sent, len(stream.reqs); got != want {
				t.Errorf("Write received %d requests, want %d", got, want)
			}
			if got, want := stream.resp.GetCommittedSize(), d.SizeBytes; got != want {
				t.Errorf("CommittedSize = %d, want %d", got, want)
			}

			// Check that the file wasn't written again, which would rename a
			// new file over it, and that the blob is readable.
			infoAfter, err := os.Stat(path)
			if err != nil {
				t.Fatalf("stat after: %v", err)
			}
			if !os.SameFile(infoBefore, infoAfter) {
				t.Errorf("%s was replaced by a new file, want the stored one kept", path)
			}
			rresp, err := s.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{InstanceName: "test-instance", Digests: []*repb.Digest{d.Proto()}})
			if err != nil {
				t.Fatalf("BatchReadBlobs: %v", err)
			}
			if got, want := codes.Code(rresp.Responses[0].Status.Code), codes.OK; got != want {
				t.Errorf("BatchReadBlobs status = %v, want %v", got, want)
			}
		})
	}
}

// TestSimulateWriteRejectsMismatch checks that a ByteStream Write of a blob
// that the CAS has still verifies the upload, and reports a short upload as a
// size mismatch.
func TestSimulateWriteRejectsMismatch(t *testing.T) {
	good := []byte("the-real-content")
	for _, tc := range []struct {
		name     string
		payload  []byte
		wantDesc string
	}{
		{name: "different_content", payload: []byte("different-bytes!"), wantDesc: "hash mismatch"},
		{name: "short_upload", payload: good[:4], wantDesc: "size mismatch"},
		{name: "long_upload", payload: append(good, '!'), wantDesc: "size mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Store the blob in the CAS.
			bs, _, cas, vp := setupSimulateTest(t, false)
			d, err := cas.Put(digest.SHA256, good)
			if err != nil {
				t.Fatalf("seed CAS: %v", err)
			}

			// Upload other content under its digest, and check the error.
			resName := fmt.Sprintf("test-instance/uploads/%s/blobs/%s/%d", uuid.New(), d.Hash, d.SizeBytes)
			_, err = writeBlob(withInvocation(t, "inv-mismatch"), t, bs, resName, tc.payload)
			if got, want := status.Code(err), codes.InvalidArgument; got != want {
				t.Fatalf("Write: code = %v, want %v (err = %v)", got, want, err)
			}
			if got, want := status.Convert(err).Message(), tc.wantDesc; !strings.Contains(got, want) {
				t.Errorf("Write: message = %q, want it to contain %q", got, want)
			}
			if got, want := vp.Has("inv-mismatch", "test-instance", digest.SHA256, d), false; got != want {
				t.Errorf("Has(inv-mismatch, test-instance) = %t, want %t", got, want)
			}
		})
	}
}

// TestSimulateWriteAcceptsStoredBlobNonSHA256 checks that Write verifies the
// upload of a stored blob with the request's digest function, not SHA-256.
func TestSimulateWriteAcceptsStoredBlobNonSHA256(t *testing.T) {
	// Start services over a CAS that holds a BLAKE3 blob.
	blake3Fn, err := digest.Lookup(repb.DigestFunction_BLAKE3)
	if err != nil {
		t.Fatal(err)
	}
	fns := []digest.Function{digest.SHA256, blake3Fn}
	cfg := server.Config{DigestFunctions: fns}
	cas, err := NewWithOpts(t.Context(), t.TempDir(), Options{DigestFunctions: fns})
	if err != nil {
		t.Fatalf("create CAS: %v", err)
	}
	vp := NewVirtualPresence(t.Context(), false)
	bs, _ := dialSimulateClients(t, startSimulateTestServer(t, cas, cfg, vp), cfg)
	data := []byte("blake3 duplicate payload")
	d, err := cas.Put(blake3Fn, data)
	if err != nil {
		t.Fatalf("seed CAS: %v", err)
	}

	// Upload it, and check that the upload succeeds.
	resName := fmt.Sprintf("test-instance/uploads/%s/blobs/blake3/%s/%d", uuid.New(), d.Hash, d.SizeBytes)
	resp, err := writeBlob(withInvocation(t, "inv-b3"), t, bs, resName, data)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got, want := resp.CommittedSize, d.SizeBytes; got != want {
		t.Errorf("CommittedSize = %d, want %d", got, want)
	}
	if got, want := vp.Has("inv-b3", "test-instance", blake3Fn, d), true; got != want {
		t.Errorf("Has(inv-b3, test-instance) = %t, want %t", got, want)
	}
}

// newSimulateService returns a Service over cas that answers from vp, for
// tests that call its Write method with a scriptedWriteServer. It can decode
// zstd uploads but not encode zstd downloads.
func newSimulateService(cas *ContentAddressableStorage, vp *VirtualPresence) *Service {
	return &Service{
		cas: cas,
		vp:  vp,
		decoderPool: sync.Pool{
			New: func() any {
				d, err := zstd.NewReader(nil, zstdDecoderOpts...)
				if err != nil {
					panic(err)
				}
				return d
			},
		},
	}
}

// scriptedWriteServer is the server side of a ByteStream Write stream whose
// client sends reqs and runs pause once between sending the first and the
// second request, possibly on a goroutine other than the one that called
// Write. It records the response. Its other methods panic.
type scriptedWriteServer struct {
	bspb.ByteStream_WriteServer
	ctx   context.Context
	reqs  []*bspb.WriteRequest
	pause func()

	sent int
	resp *bspb.WriteResponse
}

// Context returns s.ctx.
func (s *scriptedWriteServer) Context() context.Context {
	return s.ctx
}

// Recv returns the next request of s.reqs, or io.EOF after the last one.
func (s *scriptedWriteServer) Recv() (*bspb.WriteRequest, error) {
	if s.sent == 1 && s.pause != nil {
		s.pause()
	}
	if s.sent == len(s.reqs) {
		return nil, io.EOF
	}
	s.sent++
	return s.reqs[s.sent-1], nil
}

// SendAndClose records resp.
func (s *scriptedWriteServer) SendAndClose(resp *bspb.WriteResponse) error {
	s.resp = resp
	return nil
}

// incomingInvocation returns a context derived from t.Context() for an
// incoming RPC whose RequestMetadata has tool_invocation_id invID.
func incomingInvocation(t *testing.T, invID string) context.Context {
	t.Helper()
	bmd, err := proto.Marshal(&repb.RequestMetadata{ToolInvocationId: invID})
	if err != nil {
		t.Fatalf("marshal RequestMetadata: %v", err)
	}
	return metadata.NewIncomingContext(t.Context(), metadata.Pairs("build.bazel.remote.execution.v2.requestmetadata-bin", string(bmd)))
}

// TestSimulateWriteConcurrentUpload checks that a ByteStream Write that
// another invocation's upload of the same blob overtakes in the middle still
// makes the blob present for its own invocation, and reports the blob's size
// as committed, compressed or not, as for an upload that it finished itself.
func TestSimulateWriteConcurrentUpload(t *testing.T) {
	data := []byte(strings.Repeat("uploaded twice at once ", 64))
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatalf("zstd.NewWriter: %v", err)
	}
	for _, tc := range []struct {
		name    string
		segment string
		payload []byte
	}{
		{name: "identity", segment: "blobs", payload: data},
		{name: "zstd", segment: "compressed-blobs/zstd", payload: enc.EncodeAll(data, nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Create a service with virtual presence over an empty CAS.
			cas, err := New(t.Context(), t.TempDir())
			if err != nil {
				t.Fatalf("create CAS: %v", err)
			}
			vp := NewVirtualPresence(t.Context(), false)
			s := newSimulateService(cas, vp)

			// Upload the blob in invocation A in two requests, and let
			// invocation B upload all of it in between.
			d := digest.SHA256.FromBytes(data)
			half := len(tc.payload) / 2
			ctxB := incomingInvocation(t, "inv-B")
			stream := &scriptedWriteServer{
				ctx: incomingInvocation(t, "inv-A"),
				reqs: []*bspb.WriteRequest{
					{
						ResourceName: fmt.Sprintf("test-instance/uploads/%s/%s/%s/%d", uuid.New(), tc.segment, d.Hash, d.SizeBytes),
						Data:         tc.payload[:half],
					},
					{WriteOffset: int64(half), Data: tc.payload[half:], FinishWrite: true},
				},
				pause: func() {
					resp, err := s.BatchUpdateBlobs(ctxB, &repb.BatchUpdateBlobsRequest{
						Requests: []*repb.BatchUpdateBlobsRequest_Request{{Digest: d.Proto(), Data: data}},
					})
					if err != nil {
						t.Errorf("BatchUpdateBlobs(B): %v", err)
						return
					}
					if got, want := codes.Code(resp.Responses[0].Status.Code), codes.OK; got != want {
						t.Errorf("BatchUpdateBlobs(B) status = %v, want %v", got, want)
					}
				},
			}
			if err := s.Write(stream); err != nil {
				t.Fatalf("Write(A): %v", err)
			}

			// Check A's response, and that the blob is present for A.
			if got, want := stream.resp.GetCommittedSize(), d.SizeBytes; got != want {
				t.Errorf("CommittedSize = %d, want %d", got, want)
			}
			if got, want := vp.Has("inv-A", "test-instance", digest.SHA256, d), true; got != want {
				t.Errorf("Has(inv-A, test-instance) = %t, want %t", got, want)
			}
		})
	}
}

// TestSimulateSpliceAndSplitGated checks that SpliceBlob and SplitBlob treat
// a blob or chunk that the invocation can't see as missing, even if the CAS
// has it, and that a spliced blob becomes present for the invocation that
// spliced it.
func TestSimulateSpliceAndSplitGated(t *testing.T) {
	// Prepare a blob of two chunks.
	_, casCli, _, _ := setupSimulateTest(t, false)
	chunks := [][]byte{[]byte("spliced "), []byte("blob")}
	blob := []byte("spliced blob")
	var chunkDigests []*repb.Digest
	for _, c := range chunks {
		chunkDigests = append(chunkDigests, digest.SHA256.FromBytes(c).Proto())
	}
	blobDigest := digest.SHA256.FromBytes(blob).Proto()
	upload := func(ctx context.Context, data ...[]byte) {
		t.Helper()
		for _, b := range data {
			if _, err := casCli.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{
				Requests: []*repb.BatchUpdateBlobsRequest_Request{{Digest: digest.SHA256.FromBytes(b).Proto(), Data: b}},
			}); err != nil {
				t.Fatalf("BatchUpdateBlobs: %v", err)
			}
		}
	}
	splice := func(ctx context.Context) error {
		_, err := casCli.SpliceBlob(ctx, &repb.SpliceBlobRequest{BlobDigest: blobDigest, ChunkDigests: chunkDigests})
		return err
	}
	split := func(ctx context.Context) error {
		_, err := casCli.SplitBlob(ctx, &repb.SplitBlobRequest{BlobDigest: blobDigest})
		return err
	}

	// Upload the chunks in invocation A, splice them, and check that A can
	// read and split the blob.
	ctxA := withInvocation(t, "inv-A")
	upload(ctxA, chunks...)
	if err := splice(ctxA); err != nil {
		t.Fatalf("SpliceBlob(A): %v", err)
	}
	resp, err := casCli.BatchReadBlobs(ctxA, &repb.BatchReadBlobsRequest{Digests: []*repb.Digest{blobDigest}})
	if err != nil {
		t.Fatalf("BatchReadBlobs(A): %v", err)
	}
	if got, want := codes.Code(resp.Responses[0].Status.Code), codes.OK; got != want {
		t.Errorf("BatchReadBlobs(A) status = %v, want %v", got, want)
	}
	if err := split(ctxA); err != nil {
		t.Errorf("SplitBlob(A): %v", err)
	}

	// Check that invocation B, which sees none of the blobs, can't splice
	// the chunks, and once it uploaded them, can split the blob only after
	// it uploaded the blob too.
	ctxB := withInvocation(t, "inv-B")
	if got, want := status.Code(splice(ctxB)), codes.NotFound; got != want {
		t.Errorf("SpliceBlob(B) code = %v, want %v", got, want)
	}
	upload(ctxB, chunks...)
	if got, want := status.Code(split(ctxB)), codes.NotFound; got != want {
		t.Errorf("SplitBlob(B) without the blob: code = %v, want %v", got, want)
	}
	upload(ctxB, blob)
	if err := split(ctxB); err != nil {
		t.Errorf("SplitBlob(B) with the blob: %v", err)
	}

	// Check that invocation C, which uploads only the blob, can't split it.
	ctxC := withInvocation(t, "inv-C")
	upload(ctxC, blob)
	if got, want := status.Code(split(ctxC)), codes.NotFound; got != want {
		t.Errorf("SplitBlob(C) without the chunks: code = %v, want %v", got, want)
	}
}

// TestDiscardUpload_TruncatedZstd checks that truncated or corrupt zstd uploads
// with finish_write=true fail with InvalidArgument under -simulate_empty_cas.
func TestDiscardUpload_TruncatedZstd(t *testing.T) {
	// Seed a blob in the CAS so Write takes the discardUpload path.
	data := []byte(strings.Repeat("compressed payload for truncation test ", 16))
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatalf("zstd.NewWriter: %v", err)
	}
	compressed := enc.EncodeAll(data, nil)
	if len(compressed) < 8 {
		t.Fatalf("compressed payload unexpectedly short: %d bytes", len(compressed))
	}
	truncated := compressed[:len(compressed)/2]

	for _, tc := range []struct {
		name        string
		payload     []byte
		finishWrite bool
		wantCode    codes.Code
	}{
		{name: "truncated_zstd_finish_write", payload: truncated, finishWrite: true, wantCode: codes.InvalidArgument},
		{name: "corrupt_zstd_finish_write", payload: []byte("not-a-zstd-frame"), finishWrite: true, wantCode: codes.InvalidArgument},
		{name: "truncated_zstd_aborted_stream", payload: truncated, finishWrite: false, wantCode: codes.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cas := newCAS(t)
			d, err := cas.Put(digest.SHA256, data)
			if err != nil {
				t.Fatalf("seed CAS: %v", err)
			}
			s := newSimulateService(cas, &VirtualPresence{})

			// Send the scripted upload and verify the gRPC status code.
			resName := fmt.Sprintf("test-instance/uploads/%s/compressed-blobs/zstd/%s/%d", uuid.New(), d.Hash, d.SizeBytes)
			stream := &scriptedWriteServer{
				ctx: incomingInvocation(t, "inv-trunc"),
				reqs: []*bspb.WriteRequest{
					{ResourceName: resName, Data: tc.payload, FinishWrite: tc.finishWrite},
				},
			}
			err = s.Write(stream)
			if got := status.Code(err); got != tc.wantCode {
				t.Errorf("Write code = %v, want %v (err = %v)", got, tc.wantCode, err)
			}
		})
	}
}
