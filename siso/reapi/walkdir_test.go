// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package reapi_test

import (
	"context"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/experimental"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/auth/cred"
	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/reapi/merkletree"
)

// casSpy counts the CAS reads WalkTree makes.
type casSpy struct {
	reads atomic.Int32
}

func (s *casSpy) dialOptions() []grpc.DialOption {
	return []grpc.DialOption{
		grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			err := invoker(ctx, method, req, reply, cc, opts...)
			if strings.HasSuffix(method, "/BatchReadBlobs") {
				s.reads.Add(1)
			}
			return err
		}),
		grpc.WithChainStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
			if strings.HasSuffix(method, "/GetTree") {
				s.reads.Add(1)
			}
			return streamer(ctx, desc, cc, method, opts...)
		}),
	}
}

func uploadTree(ctx context.Context, t *testing.T, cl *reapi.Client, files ...string) digest.Digest {
	t.Helper()
	ds := blob.NewStore()
	tree := merkletree.New(digest.SHA256, ds)
	for _, s := range files {
		tree.Set(merkletree.Entry{
			Name: path.Path(s),
			Data: blob.FromBytes(digest.SHA256, "empty", nil),
		})
	}
	d, err := tree.Build(ctx)
	if err != nil {
		t.Fatal(err)
	}
	n, err := cl.UploadAll(ctx, ds)
	if err != nil {
		t.Fatalf("UploadAll()=%d, %v; want _, nil", n, err)
	}
	return d
}

// treeCAS is a CAS server that serves only GetTree, from trees.
type treeCAS struct {
	rpb.UnimplementedContentAddressableStorageServer

	// trees has the responses to send for each root digest.
	trees map[digest.Digest][]*rpb.GetTreeResponse
	// first, if set, is the only response to the first call.
	first *rpb.GetTreeResponse
	// failAfterPages, if > 0, makes the first call fail with Unavailable after
	// sending that many responses. Subsequent calls resume after the response
	// whose NextPageToken matches req.PageToken.
	failAfterPages int
	calls          atomic.Int32
	mu             sync.Mutex
	pageTokens     []string
}

func (s *treeCAS) GetTree(req *rpb.GetTreeRequest, stream grpc.ServerStreamingServer[rpb.GetTreeResponse]) error {
	// RBE rejects other content-types, e.g. "application/grpc+proto",
	// which WalkTree's GetTree codec must not cause.
	md, _ := metadata.FromIncomingContext(stream.Context())
	if ct := md.Get("content-type"); len(ct) != 1 || ct[0] != "application/grpc" {
		return status.Errorf(codes.Unimplemented, "unexpected content-type %q", ct)
	}
	s.mu.Lock()
	s.pageTokens = append(s.pageTokens, req.PageToken)
	s.mu.Unlock()
	callNum := s.calls.Add(1)
	if callNum == 1 && s.first != nil {
		return stream.Send(s.first)
	}
	resps, ok := s.trees[digest.FromProto(req.RootDigest)]
	if !ok {
		return status.Errorf(codes.NotFound, "no tree %v", req.RootDigest)
	}
	start := 0
	if req.PageToken != "" {
		for i, resp := range resps {
			if resp.NextPageToken == req.PageToken {
				start = i + 1
				break
			}
		}
	}
	sent := 0
	for _, resp := range resps[start:] {
		if callNum == 1 && s.failAfterPages > 0 && sent >= s.failAfterPages {
			return status.Error(codes.Unavailable, "injected mid-stream failure")
		}
		if err := stream.Send(resp); err != nil {
			return err
		}
		sent++
	}
	return nil
}

// poisonPool is a mem.BufferPool that overwrites buffers returned to it,
// so that reading a buffer after it was freed gives garbage.
type poisonPool struct{}

func (poisonPool) Get(n int) *[]byte {
	b := make([]byte, n)
	return &b
}

func (poisonPool) Put(b *[]byte) {
	for i := range *b {
		(*b)[i] = 0xff
	}
}

// newTreeClient returns a client that walks with GetTree on cas, and
// whose received buffers are overwritten once grpc frees them.
func newTreeClient(t *testing.T, cas *treeCAS) *reapi.Client {
	t.Helper()
	return newTreeClientWithOption(t, cas, reapi.Option{WalkDirStream: true})
}

// newTreeClientWithOption is like newTreeClient, with opt.
func newTreeClientWithOption(t *testing.T, cas *treeCAS, opt reapi.Option) *reapi.Client {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	rpb.RegisterContentAddressableStorageServer(srv, cas)
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		experimental.WithBufferPool(poisonPool{}),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	cl, err := reapi.NewFromConn(t.Context(), opt, cred.Cred{}, conn, conn, conn)
	if err != nil {
		t.Fatalf("NewFromConn: %v", err)
	}
	t.Cleanup(func() { cl.Close() })
	return cl
}

// fileNodes returns empty files with names.
func fileNodes(names ...string) []*rpb.FileNode {
	var files []*rpb.FileNode
	for _, name := range names {
		files = append(files, &rpb.FileNode{Name: name, Digest: digest.SHA256.Empty().Proto()})
	}
	return files
}

// dirDigest returns the digest of dir.
func dirDigest(t *testing.T, dir *rpb.Directory) digest.Digest {
	t.Helper()
	b, err := proto.Marshal(dir)
	if err != nil {
		t.Fatal(err)
	}
	return digest.SHA256.FromBytes(b)
}

// dirNode returns the node for dir named name.
func dirNode(t *testing.T, name string, dir *rpb.Directory) *rpb.DirectoryNode {
	t.Helper()
	return &rpb.DirectoryNode{Name: name, Digest: dirDigest(t, dir).Proto()}
}
