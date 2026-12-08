// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"

	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/reapi/merkletree"
	"go.chromium.org/build/siso/reapi/reapitest"
)

type treeInputTestEnv struct {
	b    *Builder
	fake *reapitest.Fake
	dir  string
}

func newTreeInputTestEnv(t *testing.T, dialOpts ...grpc.DialOption) *treeInputTestEnv {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("sdk/include/foo.h", "// foo.h\n")
	writeFile("sdk/include/bar.h", "// bar.h\n")
	if err := os.MkdirAll(filepath.Join(root, "out/Default"), 0755); err != nil {
		t.Fatal(err)
	}

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := hfs.Close(context.WithoutCancel(t.Context())); err != nil {
			t.Errorf("hashfs.Close: %v", err)
		}
	})

	fake := &reapitest.Fake{}
	cl := reapitest.NewWithOption(ctx, t, fake, reapi.Option{}, dialOpts...)
	t.Cleanup(func() {
		err = cl.Close()
		if err != nil {
			t.Errorf("reapitest Close: %v", err)
		}
	})

	b := &Builder{
		path:   NewPath(root, "out/Default"),
		hashFS: hfs,
		graph: fakeGraph{
			inputDeps: map[string][]string{
				"sdk:headers": {
					"sdk/include/foo.h",
					"sdk/include/bar.h",
				},
			},
		},
		reapiclient: cl,
	}

	return &treeInputTestEnv{
		b:    b,
		fake: fake,
		dir:  "sdk",
	}
}

func (e *treeInputTestEnv) assertSubtreeInCAS(t *testing.T, ti merkletree.TreeEntry) {
	t.Helper()
	ctx := t.Context()
	tree := reapitest.InputTree{CAS: e.fake.CAS, Root: ti.Digest.Proto()}
	for _, name := range []string{"include/foo.h", "include/bar.h"} {
		if _, err := tree.LookupFileNode(ctx, name); err != nil {
			t.Errorf("LookupFileNode(%q) = %v; want nil", name, err)
		}
	}
}

// TestTreeInput_UploadAndReuse verifies that treeInput uploads a subtree to
// CAS on the first call and reuses the cached subtree without issuing
// additional CAS RPCs on subsequent calls.
func TestTreeInput_UploadAndReuse(t *testing.T) {
	ctx := t.Context()
	var findMissingCalls, batchCalls atomic.Int32
	interceptor := grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		switch method {
		case rpb.ContentAddressableStorage_FindMissingBlobs_FullMethodName:
			findMissingCalls.Add(1)
		case rpb.ContentAddressableStorage_BatchUpdateBlobs_FullMethodName:
			batchCalls.Add(1)
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	})

	env := newTreeInputTestEnv(t, interceptor)
	ti1, err := env.b.treeInput(ctx, env.dir, ":headers", nil, nil)
	if err != nil {
		t.Fatalf("first treeInput() = %v; want nil", err)
	}
	if ti1.Name != path.Path(env.dir) {
		t.Errorf("TreeEntry.Name = %q; want %q", ti1.Name, env.dir)
	}
	env.assertSubtreeInCAS(t, ti1)

	fmAfterFirst := findMissingCalls.Load()
	batchAfterFirst := batchCalls.Load()
	if fmAfterFirst == 0 || batchAfterFirst == 0 {
		t.Errorf("RPC counts after first call = (FindMissing=%d, BatchUpdate=%d); want both > 0", fmAfterFirst, batchAfterFirst)
	}

	ti2, err := env.b.treeInput(ctx, env.dir, ":headers", nil, nil)
	if err != nil {
		t.Fatalf("second treeInput() = %v; want nil", err)
	}
	if ti2 != ti1 {
		t.Errorf("second treeInput() = %v; want %v", ti2, ti1)
	}
	if got := findMissingCalls.Load(); got != fmAfterFirst {
		t.Errorf("FindMissingBlobs calls after reuse = %d; want %d", got, fmAfterFirst)
	}
	if got := batchCalls.Load(); got != batchAfterFirst {
		t.Errorf("BatchUpdateBlobs calls after reuse = %d; want %d", got, batchAfterFirst)
	}
}

// TestTreeInput_PropagatesRequestMetadata verifies that FindMissingBlobs and
// BatchUpdateBlobs RPCs issued from treeInput carry the submitting caller's
// REAPI RequestMetadata (replacing any base metadata rather than duplicating
// it).
func TestTreeInput_PropagatesRequestMetadata(t *testing.T) {
	ctx := t.Context()
	type capturedRPC struct {
		method   string
		rmdCount int
		rmd      *rpb.RequestMetadata
	}
	var (
		mu       sync.Mutex
		captured []capturedRPC
	)
	interceptor := grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if method == rpb.ContentAddressableStorage_FindMissingBlobs_FullMethodName ||
			method == rpb.ContentAddressableStorage_BatchUpdateBlobs_FullMethodName {
			md, _ := metadata.FromOutgoingContext(ctx)
			vals := md.Get(reapi.RequestMetadataKey)
			var rmd *rpb.RequestMetadata
			if len(vals) > 0 {
				rmd = &rpb.RequestMetadata{}
				if err := proto.Unmarshal([]byte(vals[0]), rmd); err != nil {
					t.Errorf("%s: unmarshal RequestMetadata: %v", method, err)
				}
			}
			mu.Lock()
			captured = append(captured, capturedRPC{
				method:   method,
				rmdCount: len(vals),
				rmd:      rmd,
			})
			mu.Unlock()
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	})

	env := newTreeInputTestEnv(t, interceptor)
	wantRMD := &rpb.RequestMetadata{
		ActionId:                "step-action-1",
		ToolInvocationId:        "build-inv-1",
		CorrelatedInvocationsId: "job-1",
		ActionMnemonic:          "cxx",
		TargetId:                "obj/foo.o",
	}
	reqCtx := reapi.NewContext(ctx, wantRMD)

	ti, err := env.b.treeInput(reqCtx, env.dir, ":headers", nil, nil)
	if err != nil {
		t.Fatalf("treeInput() = %v; want nil", err)
	}
	env.assertSubtreeInCAS(t, ti)

	mu.Lock()
	defer mu.Unlock()
	var sawFindMissing, sawBatchUpdate bool
	for i, c := range captured {
		switch c.method {
		case rpb.ContentAddressableStorage_FindMissingBlobs_FullMethodName:
			sawFindMissing = true
		case rpb.ContentAddressableStorage_BatchUpdateBlobs_FullMethodName:
			sawBatchUpdate = true
		}
		if c.rmdCount != 1 {
			t.Errorf("RPC[%d] %s: %s entries = %d; want 1", i, c.method, reapi.RequestMetadataKey, c.rmdCount)
			continue
		}
		if c.rmd.GetActionId() != wantRMD.ActionId ||
			c.rmd.GetToolInvocationId() != wantRMD.ToolInvocationId ||
			c.rmd.GetCorrelatedInvocationsId() != wantRMD.CorrelatedInvocationsId ||
			c.rmd.GetActionMnemonic() != wantRMD.ActionMnemonic ||
			c.rmd.GetTargetId() != wantRMD.TargetId {
			t.Errorf("RPC[%d] %s: RequestMetadata = %v; want action/invocation fields from %v", i, c.method, c.rmd, wantRMD)
		}
	}
	if !sawFindMissing {
		t.Error("expected at least one FindMissingBlobs RPC")
	}
	if !sawBatchUpdate {
		t.Error("expected at least one BatchUpdateBlobs RPC")
	}
}
