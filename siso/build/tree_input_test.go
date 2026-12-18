// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	statuspb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/execute"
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

func newTreeInputTestEnv(ctx context.Context, t *testing.T, dialOpts ...grpc.DialOption) *treeInputTestEnv {
	t.Helper()
	return newTreeInputTestEnvWithOption(ctx, t, reapi.Option{}, dialOpts...)
}

func newTreeInputTestEnvWithOption(ctx context.Context, t *testing.T, opt reapi.Option, dialOpts ...grpc.DialOption) *treeInputTestEnv {
	t.Helper()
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
		if err := hfs.Close(context.WithoutCancel(ctx)); err != nil {
			t.Errorf("hashfs.Close: %v", err)
		}
	})

	fake := &reapitest.Fake{}
	cl := reapitest.NewWithOption(ctx, t, fake, opt, dialOpts...)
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
	b.subtreeUploader.start(reapi.NewContext(ctx, nil))
	t.Cleanup(b.subtreeUploader.stop)

	return &treeInputTestEnv{
		b:    b,
		fake: fake,
		dir:  "sdk",
	}
}

// buildExpectedSubtree computes the merkletree root digest and root directory
// bytes for env.dir so tests can pre-populate only the root digest in CAS.
func (e *treeInputTestEnv) buildExpectedSubtree(ctx context.Context, t *testing.T) (digest.Digest, []byte) {
	t.Helper()
	ents, err := e.b.hashFS.Entries(ctx, filepath.Join(e.b.path.WorkspaceRoot, e.dir), path.Paths([]string{"include/bar.h", "include/foo.h"}))
	if err != nil {
		t.Fatalf("hashFS.Entries: %v", err)
	}
	ds := blob.NewStore()
	mt := merkletree.NewPooled(e.b.hashFS.DigestFunction(), ds)
	defer mt.Release()
	for _, ent := range ents {
		if err := mt.Set(ent); err != nil {
			t.Fatalf("mt.Set(%v): %v", ent, err)
		}
	}
	rootDigest, err := mt.Build(ctx)
	if err != nil {
		t.Fatalf("mt.Build: %v", err)
	}
	data, ok := ds.Get(rootDigest)
	if !ok {
		t.Fatalf("root digest %s missing from store", rootDigest)
	}
	raw, err := blob.DataToBytes(ctx, data)
	if err != nil {
		t.Fatalf("blob.DataToBytes: %v", err)
	}
	return rootDigest, raw
}

func (e *treeInputTestEnv) checkSubtreeInCAS(ctx context.Context, ti merkletree.TreeEntry) error {
	tree := reapitest.InputTree{CAS: e.fake.CAS, Root: ti.Digest.Proto()}
	var errs []error
	for _, name := range []string{"include/foo.h", "include/bar.h"} {
		if _, err := tree.LookupFileNode(ctx, name); err != nil {
			errs = append(errs, fmt.Errorf("LookupFileNode(%q): %w", name, err))
		}
	}
	return errors.Join(errs...)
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

	env := newTreeInputTestEnv(ctx, t, interceptor)
	ti1, err := env.b.treeInput(ctx, env.dir, ":headers", nil, nil)
	if err != nil {
		t.Fatalf("first treeInput() = %v; want nil", err)
	}
	if ti1.Name != path.Path(env.dir) {
		t.Errorf("TreeEntry.Name = %q; want %q", ti1.Name, env.dir)
	}
	if err := env.checkSubtreeInCAS(ctx, ti1); err != nil {
		t.Errorf("checkSubtreeInCAS(%s) = %v; want nil", ti1.Digest, err)
	}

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

// TestTreeInput_FirstCallerCancel verifies that canceling the first caller's
// context while subtree initialization is in flight does not cancel or poison
// st.init for subsequent callers.
func TestTreeInput_FirstCallerCancel(t *testing.T) {
	ctx := t.Context()
	gate := reapitest.NewRPCGate(rpb.ContentAddressableStorage_BatchUpdateBlobs_FullMethodName)
	t.Cleanup(gate.Release)

	env := newTreeInputTestEnv(ctx, t, gate.DialOption())

	ctx1, cancel1 := context.WithCancelCause(ctx)
	errCh1 := make(chan error, 1)
	go func() {
		_, err := env.b.treeInput(ctx1, env.dir, ":headers", nil, nil)
		errCh1 <- err
	}()

	gate.WaitEntered(ctx, t)
	wantCause := errors.New("first step canceled")
	cancel1(wantCause)

	if err := <-errCh1; !errors.Is(err, wantCause) {
		t.Fatalf("first treeInput() err = %v; want %v", err, wantCause)
	}

	// Second caller shares the in-flight *subtree and succeeds once the upload finishes.
	type result struct {
		ti  merkletree.TreeEntry
		err error
	}
	resCh2 := make(chan result, 1)
	go func() {
		ti, err := env.b.treeInput(ctx, env.dir, ":headers", nil, nil)
		resCh2 <- result{ti: ti, err: err}
	}()

	gate.Release()
	res2 := <-resCh2
	if res2.err != nil {
		t.Fatalf("second treeInput() err = %v; want nil", res2.err)
	}
	if res2.ti.Name != path.Path(env.dir) {
		t.Errorf("TreeEntry.Name = %q; want %q", res2.ti.Name, env.dir)
	}
	if err := env.checkSubtreeInCAS(ctx, res2.ti); err != nil {
		t.Errorf("checkSubtreeInCAS(%s) = %v; want nil", res2.ti.Digest, err)
	}
}

// TestTreeInput_FirstCallerCancelThenInitFailsEvicts verifies that if the
// first caller cancels while st.init is in flight and st.init subsequently
// fails, st is evicted from b.trees so the next healthy caller gets a fresh
// attempt instead of observing the stale error.
func TestTreeInput_FirstCallerCancelThenInitFailsEvicts(t *testing.T) {
	ctx := t.Context()
	gate := reapitest.NewRPCGate(rpb.ContentAddressableStorage_BatchUpdateBlobs_FullMethodName)
	t.Cleanup(gate.Release)

	var failUpload atomic.Bool
	failUpload.Store(true)
	failInterceptor := grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if method == rpb.ContentAddressableStorage_BatchUpdateBlobs_FullMethodName && failUpload.Load() {
			return status.Error(codes.DeadlineExceeded, "simulated upload timeout")
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	})

	env := newTreeInputTestEnv(ctx, t, gate.DialOption(), failInterceptor)

	ctx1, cancel1 := context.WithCancelCause(ctx)
	errCh1 := make(chan error, 1)
	go func() {
		_, err := env.b.treeInput(ctx1, env.dir, ":headers", nil, nil)
		errCh1 <- err
	}()

	gate.WaitEntered(ctx, t)
	wantCause := errors.New("first step canceled")
	cancel1(wantCause)

	if err := <-errCh1; !errors.Is(err, wantCause) {
		t.Fatalf("first treeInput() err = %v; want %v", err, wantCause)
	}

	// Let the first st.init finish failing and evict itself from b.trees.
	gate.Release()
	env.b.subtreeUploader.wg.Wait()
	if _, loaded := env.b.trees.Load(env.dir); loaded {
		t.Fatal("failed subtree was not evicted from b.trees")
	}

	// Next caller with a healthy context must start fresh and succeed.
	failUpload.Store(false)
	ti2, err := env.b.treeInput(ctx, env.dir, ":headers", nil, nil)
	if err != nil {
		t.Fatalf("second treeInput() err = %v; want nil", err)
	}
	if ti2.Name != path.Path(env.dir) {
		t.Errorf("TreeEntry.Name = %q; want %q", ti2.Name, env.dir)
	}
	if err := env.checkSubtreeInCAS(ctx, ti2); err != nil {
		t.Errorf("checkSubtreeInCAS(%s) = %v; want nil", ti2.Digest, err)
	}
}

// TestTreeInput_BackgroundFullUploadFailureEvictsWithoutPoisoning verifies that
// when the root digest is already in CAS and the background fullUpload fails
// with a transient error, st is evicted without setting st.err so callers never
// observe a poisoned error and drop the subtree (b/591812413).
func TestTreeInput_BackgroundFullUploadFailureEvictsWithoutPoisoning(t *testing.T) {
	ctx := t.Context()
	const maxRetries = 1
	var batchCalls atomic.Int32
	bgFailed := make(chan struct{})
	var bgFailedOnce sync.Once
	interceptor := grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if method == rpb.ContentAddressableStorage_BatchUpdateBlobs_FullMethodName {
			if n := batchCalls.Add(1); n <= 1+maxRetries {
				// Return a per-blob Unavailable error across all internal
				// BatchUpdateBlobs retries so the background fullUpload fails
				// with a transient error.
				if n == 1+maxRetries {
					defer bgFailedOnce.Do(func() { close(bgFailed) })
				}
				breq := req.(*rpb.BatchUpdateBlobsRequest)
				bresp := reply.(*rpb.BatchUpdateBlobsResponse)
				for _, r := range breq.Requests {
					bresp.Responses = append(bresp.Responses, &rpb.BatchUpdateBlobsResponse_Response{
						Digest: r.Digest,
						Status: &statuspb.Status{
							Code:    int32(codes.Unavailable),
							Message: "simulated transient bg upload failure",
						},
					})
				}
				return nil
			}
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	})

	env := newTreeInputTestEnvWithOption(ctx, t, reapi.Option{MaxRetries: maxRetries}, interceptor)
	rootDigest, rootBytes := env.buildExpectedSubtree(ctx, t)

	// Pre-populate ONLY the root digest in CAS (leaf blobs still missing) so
	// st.init sees 0 missing root digests, closes readyToUse, and runs
	// fullUpload in the background.
	if _, err := env.fake.Put(ctx, rootBytes); err != nil {
		t.Fatalf("fake.Put(root): %v", err)
	}

	ti1, err := env.b.treeInput(ctx, env.dir, ":headers", nil, nil)
	if err != nil {
		t.Fatalf("first treeInput() = %v; want nil", err)
	}
	if ti1.Digest != rootDigest {
		t.Fatalf("first TreeEntry.Digest = %s; want %s", ti1.Digest, rootDigest)
	}
	v1, ok := env.b.trees.Load(env.dir)
	if !ok {
		// It may already have been evicted if the background goroutine finished fast.
		t.Log("first subtree already evicted")
	}

	// Wait for the background upload failure to run and evict the first *subtree.
	select {
	case <-bgFailed:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for background upload failure: %v", context.Cause(ctx))
	}
	if ok {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			cur, loaded := env.b.trees.Load(env.dir)
			if !loaded || cur != v1 {
				break
			}
			// Even before eviction completes, treeInput must not fail with a poisoned st.err.
			tiMid, err := env.b.treeInput(ctx, env.dir, ":headers", nil, nil)
			if err != nil || tiMid.Digest != rootDigest {
				t.Fatalf("concurrent treeInput() = %v, %v; want %s, nil", tiMid, err, rootDigest)
			}
			time.Sleep(time.Millisecond)
		}
		if cur, loaded := env.b.trees.Load(env.dir); loaded && cur == v1 {
			t.Fatal("failed background subtree was not evicted from b.trees")
		}
	}

	// Next caller creates a fresh *subtree whose background fullUpload succeeds
	// and uploads the missing leaf blobs.
	ti2, err := env.b.treeInput(ctx, env.dir, ":headers", nil, nil)
	if err != nil {
		t.Fatalf("second treeInput() = %v; want nil", err)
	}
	if ti2.Digest != rootDigest {
		t.Errorf("second TreeEntry.Digest = %s; want %s", ti2.Digest, rootDigest)
	}

	// Wait for the second background fullUpload to finish without canceling it.
	env.b.subtreeUploader.wg.Wait()
	if err := env.checkSubtreeInCAS(ctx, ti2); err != nil {
		t.Errorf("checkSubtreeInCAS(%s) = %v; want nil", ti2.Digest, err)
	}
}

// TestTreeInput_BackgroundFullUploadPermanentFailureKeepsSubtree verifies that
// when the root digest is already in CAS and the background fullUpload fails
// with a permanent error, st remains cached in b.trees with st.err == nil so
// subsequent callers reuse it without dropping the subtree or triggering
// rebuild/re-upload churn.
func TestTreeInput_BackgroundFullUploadPermanentFailureKeepsSubtree(t *testing.T) {
	ctx := t.Context()
	var findMissingCalls, batchCalls atomic.Int32
	interceptor := grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		switch method {
		case rpb.ContentAddressableStorage_FindMissingBlobs_FullMethodName:
			findMissingCalls.Add(1)
		case rpb.ContentAddressableStorage_BatchUpdateBlobs_FullMethodName:
			batchCalls.Add(1)
			return status.Error(codes.InvalidArgument, "simulated permanent bg upload failure")
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	})

	env := newTreeInputTestEnv(ctx, t, interceptor)
	rootDigest, rootBytes := env.buildExpectedSubtree(ctx, t)
	if _, err := env.fake.Put(ctx, rootBytes); err != nil {
		t.Fatalf("fake.Put(root): %v", err)
	}

	ti1, err := env.b.treeInput(ctx, env.dir, ":headers", nil, nil)
	if err != nil {
		t.Fatalf("first treeInput() = %v; want nil", err)
	}
	if ti1.Digest != rootDigest {
		t.Fatalf("first TreeEntry.Digest = %s; want %s", ti1.Digest, rootDigest)
	}
	v1, loaded := env.b.trees.Load(env.dir)
	if !loaded {
		t.Fatal("subtree missing from b.trees after first treeInput")
	}

	// Wait for background fullUpload to finish failing without evicting or
	// replacing st.
	env.b.subtreeUploader.wg.Wait()
	if cur, loaded := env.b.trees.Load(env.dir); !loaded || cur != v1 {
		t.Errorf("b.trees entry was evicted or replaced after permanent bg failure")
	}
	fmAfterFirst := findMissingCalls.Load()
	batchAfterFirst := batchCalls.Load()

	// Subsequent callers should reuse the cached subtree without
	// rebuilding or issuing additional CAS RPCs.
	ti2, err := env.b.treeInput(ctx, env.dir, ":headers", nil, nil)
	if err != nil {
		t.Fatalf("second treeInput() = %v; want nil", err)
	}
	if ti2.Digest != rootDigest {
		t.Errorf("second TreeEntry.Digest = %s; want %s", ti2.Digest, rootDigest)
	}
	if got := findMissingCalls.Load(); got != fmAfterFirst {
		t.Errorf("FindMissingBlobs calls after permanent bg failure = %d; want %d", got, fmAfterFirst)
	}
	if got := batchCalls.Load(); got != batchAfterFirst {
		t.Errorf("BatchUpdateBlobs calls after permanent bg failure = %d; want %d", got, batchAfterFirst)
	}
}

// TestTreeInput_StopCancelsInflight verifies that subtreeUploader.stop cancels
// in-flight subtree initialization promptly,
// and calling treeInput after stop fails cleanly without panicking.
func TestTreeInput_StopCancelsInflight(t *testing.T) {
	ctx := t.Context()
	gate := reapitest.NewRPCGate(rpb.ContentAddressableStorage_BatchUpdateBlobs_FullMethodName)

	env := newTreeInputTestEnv(ctx, t, gate.DialOption())
	t.Cleanup(gate.Release)

	errCh := make(chan error, 1)
	go func() {
		_, err := env.b.treeInput(ctx, env.dir, ":headers", nil, nil)
		errCh <- err
	}()

	gate.WaitEntered(ctx, t)

	// Stopping the uploader must cancel the in-flight init and unblock the caller
	// without waiting for gate.Release().
	env.b.subtreeUploader.stop()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("treeInput() after stop = %v; want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("treeInput() did not return after subtreeUploader.stop()")
	}

	// A treeInput call after stop must also fail cleanly without panicking.
	if _, err := env.b.treeInput(ctx, env.dir, ":headers", nil, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("treeInput() post-stop = %v; want context.Canceled", err)
	}
}

// TestTreeInput_StopConcurrentRun verifies that concurrent treeInput calls and
// subtreeUploader.stop neither race on WaitGroup nor leave callers blocked on
// readyToUse when their own contexts are not canceled.
func TestTreeInput_StopConcurrentRun(t *testing.T) {
	ctx := t.Context()
	env := newTreeInputTestEnv(ctx, t)

	const numDirs = 8
	dirs := make([]string, numDirs)
	fg := env.b.graph.(fakeGraph)
	for i := range numDirs {
		dir := fmt.Sprintf("sdk%d", i)
		file := dir + "/a.h"
		full := filepath.Join(env.b.path.WorkspaceRoot, file)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("// a.h\n"), 0644); err != nil {
			t.Fatal(err)
		}
		fg.inputDeps[dir+":headers"] = []string{file}
		dirs[i] = dir
	}

	for range 20 {
		env.b.trees.Clear()
		env.b.subtreeUploader.start(reapi.NewContext(ctx, nil))

		startCh := make(chan struct{})
		var callersWG sync.WaitGroup
		errCh := make(chan error, numDirs)
		for _, dir := range dirs {
			callersWG.Go(func() {
				<-startCh
				_, err := env.b.treeInput(ctx, dir, ":headers", nil, nil)
				errCh <- err
			})
		}

		var stopWG sync.WaitGroup
		stopWG.Go(func() {
			<-startCh
			env.b.subtreeUploader.stop()
		})

		close(startCh)

		done := make(chan struct{})
		go func() {
			callersWG.Wait()
			stopWG.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("treeInput or stop hung during concurrent run/stop")
		}
		close(errCh)
		for err := range errCh {
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("concurrent treeInput() = %v; want nil or context.Canceled", err)
			}
		}
	}
}

// TestTreeInput_FullUploadRetryDeadlineExceeded verifies that fullUpload
// retries when BatchUpdateBlobs fails with DeadlineExceeded (e.g., CAS timeout
// from service_config.json).
func TestTreeInput_FullUploadRetryDeadlineExceeded(t *testing.T) {
	ctx := t.Context()
	var batchCalls atomic.Int32
	interceptor := grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if method == rpb.ContentAddressableStorage_BatchUpdateBlobs_FullMethodName {
			if batchCalls.Add(1) == 1 {
				return status.Error(codes.DeadlineExceeded, "simulated 5m CAS timeout")
			}
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	})

	env := newTreeInputTestEnv(ctx, t, interceptor)
	ti, err := env.b.treeInput(ctx, env.dir, ":headers", nil, nil)
	if err != nil {
		t.Fatalf("treeInput() = %v; want nil after DeadlineExceeded retry", err)
	}
	if got := batchCalls.Load(); got < 3 {
		t.Errorf("BatchUpdateBlobs calls = %d; want >= 3", got)
	}
	if err := env.checkSubtreeInCAS(ctx, ti); err != nil {
		t.Errorf("checkSubtreeInCAS(%s) = %v; want nil", ti.Digest, err)
	}
}

// TestTreeInput_FullUploadRetryMissingError verifies that fullUpload retries
// when UploadAll returns a missingError wrapping DeadlineExceeded in
// BatchUpdateBlobsResponse.
func TestTreeInput_FullUploadRetryMissingError(t *testing.T) {
	ctx := t.Context()
	var batchCalls, dataFindMissingCalls atomic.Int32
	interceptor := grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		switch method {
		case rpb.ContentAddressableStorage_FindMissingBlobs_FullMethodName:
			if fbreq := req.(*rpb.FindMissingBlobsRequest); len(fbreq.BlobDigests) > 1 {
				dataFindMissingCalls.Add(1)
			}
		case rpb.ContentAddressableStorage_BatchUpdateBlobs_FullMethodName:
			if batchCalls.Add(1) == 1 {
				breq := req.(*rpb.BatchUpdateBlobsRequest)
				bresp := reply.(*rpb.BatchUpdateBlobsResponse)
				for _, r := range breq.Requests {
					bresp.Responses = append(bresp.Responses, &rpb.BatchUpdateBlobsResponse_Response{
						Digest: r.Digest,
						Status: &statuspb.Status{
							Code:    int32(codes.DeadlineExceeded),
							Message: "simulated per-blob failure",
						},
					})
				}
				return nil
			}
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	})

	env := newTreeInputTestEnv(ctx, t, interceptor)
	ti, err := env.b.treeInput(ctx, env.dir, ":headers", nil, nil)
	if err != nil {
		t.Fatalf("treeInput() = %v; want nil after missingError(DeadlineExceeded) retry", err)
	}
	if got := dataFindMissingCalls.Load(); got != 2 {
		t.Errorf("data FindMissingBlobs calls = %d; want 2 (1 initial + 1 outer retry)", got)
	}
	if got := batchCalls.Load(); got != 3 {
		t.Errorf("BatchUpdateBlobs calls = %d; want 3", got)
	}
	if err := env.checkSubtreeInCAS(ctx, ti); err != nil {
		t.Errorf("checkSubtreeInCAS(%s) = %v; want nil", ti.Digest, err)
	}
}

// TestTreeInput_FullUploadNoOuterRetryForOtherRetriableErrors verifies that
// fullUpload's ExponentialBackoff only retries DeadlineExceeded and does not
// retry other gRPC errors (Unavailable, Internal, Canceled), while preserving
// the original gRPC status code and evicting the failed entry.
func TestTreeInput_FullUploadNoOuterRetryForOtherRetriableErrors(t *testing.T) {
	const maxRetries = 1
	for _, tc := range []struct {
		code           codes.Code
		wantBatchCalls int32
	}{
		{code: codes.Unavailable, wantBatchCalls: 1 + maxRetries},
		{code: codes.Internal, wantBatchCalls: 1 + maxRetries},
		{code: codes.Canceled, wantBatchCalls: 1},
	} {
		t.Run(tc.code.String(), func(t *testing.T) {
			ctx := t.Context()
			var batchCalls, dataFindMissingCalls atomic.Int32
			interceptor := grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
				switch method {
				case rpb.ContentAddressableStorage_FindMissingBlobs_FullMethodName:
					if fbreq := req.(*rpb.FindMissingBlobsRequest); len(fbreq.BlobDigests) > 1 {
						dataFindMissingCalls.Add(1)
					}
				case rpb.ContentAddressableStorage_BatchUpdateBlobs_FullMethodName:
					if batchCalls.Add(1) <= tc.wantBatchCalls {
						breq := req.(*rpb.BatchUpdateBlobsRequest)
						bresp := reply.(*rpb.BatchUpdateBlobsResponse)
						for _, r := range breq.Requests {
							bresp.Responses = append(bresp.Responses, &rpb.BatchUpdateBlobsResponse_Response{
								Digest: r.Digest,
								Status: &statuspb.Status{
									Code:    int32(tc.code),
									Message: "simulated per-blob failure",
								},
							})
						}
						return nil
					}
				}
				return invoker(ctx, method, req, reply, cc, opts...)
			})

			env := newTreeInputTestEnvWithOption(ctx, t, reapi.Option{MaxRetries: maxRetries}, interceptor)
			_, err := env.b.treeInput(ctx, env.dir, ":headers", nil, nil)
			if err == nil {
				t.Fatalf("treeInput() = nil; want %v error", tc.code)
			}
			if got := status.Code(err); got != tc.code {
				t.Errorf("status.Code(%v) = %v; want %v", err, got, tc.code)
			}
			if got := dataFindMissingCalls.Load(); got != 1 {
				t.Errorf("data FindMissingBlobs calls = %d; want 1 (no outer retry in fullUpload)", got)
			}
			if got := batchCalls.Load(); got != tc.wantBatchCalls {
				t.Errorf("BatchUpdateBlobs calls = %d; want %d (no outer retry in fullUpload)", got, tc.wantBatchCalls)
			}

			// Transient gRPC error should still have evicted the subtree entry
			// so a subsequent treeInput call succeeds.
			ti, err := env.b.treeInput(ctx, env.dir, ":headers", nil, nil)
			if err != nil {
				t.Fatalf("second treeInput() = %v; want nil after transient eviction", err)
			}
			if err := env.checkSubtreeInCAS(ctx, ti); err != nil {
				t.Errorf("checkSubtreeInCAS(%s) = %v; want nil", ti.Digest, err)
			}
		})
	}
}

// TestTreeInput_NonGRPCUploadErrorEvicts verifies that a non-gRPC transient
// error from UploadAll (e.g. io.ErrUnexpectedEOF) is not cached permanently
// in b.trees and a subsequent treeInput call succeeds.
func TestTreeInput_NonGRPCUploadErrorEvicts(t *testing.T) {
	ctx := t.Context()
	var failed atomic.Bool
	interceptor := grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if method == rpb.ContentAddressableStorage_FindMissingBlobs_FullMethodName {
			fbreq := req.(*rpb.FindMissingBlobsRequest)
			if len(fbreq.BlobDigests) > 1 && failed.CompareAndSwap(false, true) {
				return io.ErrUnexpectedEOF
			}
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	})

	env := newTreeInputTestEnv(ctx, t, interceptor)
	_, err := env.b.treeInput(ctx, env.dir, ":headers", nil, nil)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("first treeInput() = %v; want %v", err, io.ErrUnexpectedEOF)
	}
	if _, ok := status.FromError(err); ok {
		t.Fatalf("status.FromError(%v) ok = true; want false (non-gRPC error)", err)
	}

	ti, err := env.b.treeInput(ctx, env.dir, ":headers", nil, nil)
	if err != nil {
		t.Fatalf("second treeInput() = %v; want nil after non-gRPC error eviction", err)
	}
	if err := env.checkSubtreeInCAS(ctx, ti); err != nil {
		t.Errorf("checkSubtreeInCAS(%s) = %v; want nil", ti.Digest, err)
	}
}

// TestTreeInput_MissingFallbackAfterUploadAllFailure verifies that when
// BatchUpdateBlobs commits blobs in CAS and then fails with DeadlineExceeded,
// retrying UploadAll discovers the blobs via FindMissingBlobs and skips
// re-uploading them.
func TestTreeInput_MissingFallbackAfterUploadAllFailure(t *testing.T) {
	ctx := t.Context()
	var batchCalls atomic.Int32
	interceptor := grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if method == rpb.ContentAddressableStorage_BatchUpdateBlobs_FullMethodName {
			batchCalls.Add(1)
			// Let the real server commit the blobs, then return DeadlineExceeded
			// so retry must find them in CAS without re-uploading.
			if err := invoker(ctx, method, req, reply, cc, opts...); err != nil {
				return err
			}
			return status.Error(codes.DeadlineExceeded, "simulated post-commit error")
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	})

	env := newTreeInputTestEnv(ctx, t, interceptor)
	ti, err := env.b.treeInput(ctx, env.dir, ":headers", nil, nil)
	if err != nil {
		t.Fatalf("treeInput() = %v; want nil after post-commit DeadlineExceeded retry", err)
	}
	// Expect exactly 2 BatchUpdateBlobs calls: 1 for leaf blobs, 1 for root blob.
	if got := batchCalls.Load(); got != 2 {
		t.Errorf("BatchUpdateBlobs calls = %d; want 2 (1 leaf + 1 root, retry skips already-committed blobs)", got)
	}
	if err := env.checkSubtreeInCAS(ctx, ti); err != nil {
		t.Errorf("checkSubtreeInCAS(%s) = %v; want nil", ti.Digest, err)
	}
}

// TestTreeInput_NonRetriableErrorNotRetried verifies that permanent upload
// errors (InvalidArgument, PermissionDenied) are not retried by fullUpload.
func TestTreeInput_NonRetriableErrorNotRetried(t *testing.T) {
	tests := []struct {
		name     string
		code     codes.Code
		maxCalls int32
	}{
		{
			name:     "invalid_argument",
			code:     codes.InvalidArgument,
			maxCalls: 1,
		},
		{
			name: "permission_denied",
			code: codes.PermissionDenied,
			// At most 1 authRetry in processBatchUpdateBlobsReq (2 calls),
			// and 0 outer retries in fullUpload.
			maxCalls: 2,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var batchCalls atomic.Int32
			interceptor := grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
				if method == rpb.ContentAddressableStorage_BatchUpdateBlobs_FullMethodName {
					batchCalls.Add(1)
					return status.Error(tc.code, "permanent error")
				}
				return invoker(ctx, method, req, reply, cc, opts...)
			})

			env := newTreeInputTestEnv(ctx, t, interceptor)
			_, err := env.b.treeInput(ctx, env.dir, ":headers", nil, nil)
			if err == nil {
				t.Fatalf("first treeInput() = nil; want %v error", tc.code)
			}
			if got := status.Code(err); got != tc.code {
				t.Errorf("first status.Code(%v) = %v; want %v", err, got, tc.code)
			}
			callsAfterFirst := batchCalls.Load()
			if callsAfterFirst > tc.maxCalls {
				t.Errorf("BatchUpdateBlobs calls = %d; want <= %d", callsAfterFirst, tc.maxCalls)
			}

			// Permanent foreground error should stay cached in b.trees without
			// re-uploading on subsequent treeInput calls.
			_, err = env.b.treeInput(ctx, env.dir, ":headers", nil, nil)
			if got := status.Code(err); got != tc.code {
				t.Errorf("second status.Code(%v) = %v; want %v", err, got, tc.code)
			}
			if got := batchCalls.Load(); got != callsAfterFirst {
				t.Errorf("BatchUpdateBlobs calls after cached error = %d; want %d", got, callsAfterFirst)
			}
		})
	}
}

// TestTreeInput_BackgroundFullUploadRetryDeadlineExceeded verifies that when
// the root digest is already in CAS (len(missings) == 0) and the background
// fullUpload hits DeadlineExceeded, it retries and uploads the missing leaf
// blobs without evicting the cached subtree (b/591812413).
func TestTreeInput_BackgroundFullUploadRetryDeadlineExceeded(t *testing.T) {
	ctx := t.Context()
	var batchCalls atomic.Int32
	interceptor := grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if method == rpb.ContentAddressableStorage_BatchUpdateBlobs_FullMethodName {
			if batchCalls.Add(1) == 1 {
				return status.Error(codes.DeadlineExceeded, "simulated 5m CAS timeout")
			}
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	})

	env := newTreeInputTestEnv(ctx, t, interceptor)
	rootDigest, rootBytes := env.buildExpectedSubtree(ctx, t)
	if _, err := env.fake.Put(ctx, rootBytes); err != nil {
		t.Fatalf("fake.Put(root): %v", err)
	}

	ti, err := env.b.treeInput(ctx, env.dir, ":headers", nil, nil)
	if err != nil {
		t.Fatalf("treeInput() = %v; want nil", err)
	}
	if ti.Digest != rootDigest {
		t.Fatalf("TreeEntry.Digest = %s; want %s", ti.Digest, rootDigest)
	}
	v1, loaded := env.b.trees.Load(env.dir)
	if !loaded {
		t.Fatal("subtree missing from b.trees after treeInput")
	}

	// Wait for background fullUpload to retry and succeed.
	env.b.subtreeUploader.wg.Wait()
	if got := batchCalls.Load(); got < 2 {
		t.Errorf("BatchUpdateBlobs calls = %d; want >= 2 (1 failed + 1 retry)", got)
	}
	if cur, loaded := env.b.trees.Load(env.dir); !loaded || cur != v1 {
		t.Errorf("b.trees entry was evicted or replaced after successful background retry")
	}
	if err := env.checkSubtreeInCAS(ctx, ti); err != nil {
		t.Errorf("checkSubtreeInCAS(%s) = %v; want nil", ti.Digest, err)
	}
}

// TestTreeInput_PropagatesRequestMetadata verifies that FindMissingBlobs and
// BatchUpdateBlobs RPCs issued from subtreeUploader carry the submitting
// caller's REAPI RequestMetadata (replacing the base metadata rather than
// duplicating it).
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

	env := newTreeInputTestEnv(ctx, t, interceptor)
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
	if err := env.checkSubtreeInCAS(ctx, ti); err != nil {
		t.Errorf("checkSubtreeInCAS(%s) = %v; want nil", ti.Digest, err)
	}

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

func TestLabelInputDeps(t *testing.T) {
	long := strings.Repeat("d/", 200) + "include"
	inputDeps := map[string][]string{
		"third_party/libc++/src/include:headers": {"third_party/libc++/src/include/vector"},
		long + ":headers":                        {long + "/a.h"},
	}
	for _, tc := range []struct {
		dir  string
		want []string
		ok   bool
	}{
		{dir: "third_party/libc++/src/include", want: []string{"third_party/libc++/src/include/vector"}, ok: true},
		{dir: long, want: []string{long + "/a.h"}, ok: true},
		{dir: "third_party/libc++/src"},
		{dir: "third_party/libc++/src/include:headers"},
	} {
		got, ok := labelInputDeps(inputDeps, tc.dir, ":headers")
		if ok != tc.ok || !slices.Equal(got, tc.want) {
			t.Errorf("labelInputDeps(%q)=%q, %t; want %q, %t", tc.dir, got, ok, tc.want, tc.ok)
		}
	}
	allocs := testing.AllocsPerRun(100, func() {
		labelInputDeps(inputDeps, "third_party/libc++/src", ":headers")
	})
	if allocs != 0 {
		t.Errorf("labelInputDeps allocs=%v; want 0", allocs)
	}
}

func TestTreeInputs(t *testing.T) {
	lookupErr := reapi.LookupError{Service: "CAS", Address: "fake", Attempts: 6, Err: context.DeadlineExceeded}
	for _, tc := range []struct {
		name string
		errs map[string]error
		want []merkletree.TreeEntry
		// wantLookupError says that treeInputs fails with lookupErr.
		wantLookupError bool
	}{
		{
			name: "all",
			want: []merkletree.TreeEntry{{Name: "sysroot"}, {Name: "include"}},
		},
		{
			name: "dir_without_subtree",
			errs: map[string]error{"include": errors.New("not in input_deps")},
			want: []merkletree.TreeEntry{{Name: "sysroot"}},
		},
		{
			name:            "cas_without_answer_for_precomputed_dir",
			errs:            map[string]error{"sysroot": lookupErr},
			wantLookupError: true,
		},
		{
			name:            "cas_without_answer_for_dir",
			errs:            map[string]error{"include": fmt.Errorf("subtree: %w", lookupErr)},
			wantLookupError: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fn := func(_ context.Context, dir string) (merkletree.TreeEntry, error) {
				if err := tc.errs[dir]; err != nil {
					return merkletree.TreeEntry{}, err
				}
				return merkletree.TreeEntry{Name: path.Path(dir)}, nil
			}
			got, err := treeInputs(t.Context(), fn, []string{"sysroot"}, []string{"include"})
			if _, ok := errors.AsType[reapi.LookupError](err); ok != tc.wantLookupError || (err != nil && !ok) {
				t.Errorf("treeInputs error = %v, want a LookupError: %t", err, tc.wantLookupError)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("treeInputs diff -want +got:\n%s", diff)
			}
		})
	}
}

// When the CAS gives no answer for a subtree, the deps processors fail
// to collect the step's inputs. They must not go on without the subtree.
func TestFixCmdInputs_SubtreeWithoutAnswer(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	b := &Builder{
		path:   NewPath(dir, "out/siso"),
		hashFS: hashFS,
		graph:  fakeGraph{},
	}
	treeInput := func(context.Context, string) (merkletree.TreeEntry, error) {
		return merkletree.TreeEntry{}, reapi.LookupError{Service: "CAS", Address: "fake", Attempts: 6, Err: context.DeadlineExceeded}
	}
	for _, tc := range []struct {
		name         string
		args         []string
		fixCmdInputs func(context.Context, *Builder, *execute.Cmd) ([]string, error)
	}{
		{
			name:         "gcc",
			args:         []string{"clang", "-I../../include", "-c", "../../a.cc", "-o", "a.o"},
			fixCmdInputs: depsGCC{treeInput: treeInput}.fixCmdInputs,
		},
		{
			name:         "msvc",
			args:         []string{"clang-cl.exe", "/I../../include", "/c", "../../a.cc", "/Foa.obj"},
			fixCmdInputs: depsMSVC{treeInput: treeInput}.fixCmdInputs,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := &execute.Cmd{Args: tc.args, WorkspaceRoot: dir, WorkDir: "out/siso"}
			_, err := tc.fixCmdInputs(ctx, b, cmd)
			if _, ok := errors.AsType[reapi.LookupError](err); !ok {
				t.Errorf("fixCmdInputs error = %v, want a LookupError", err)
			}
			if len(cmd.TreeInputs) != 0 {
				t.Errorf("cmd.TreeInputs = %v, want none", cmd.TreeInputs)
			}
		})
	}
}
