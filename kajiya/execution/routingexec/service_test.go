// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package routingexec

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution"
	"go.chromium.org/build/kajiya/execution/model"
	"go.chromium.org/build/kajiya/server"
)

// largePool selects the actions of the service tests for local execution.
var largePool = PlatformProperty{Name: "pool", Value: "large"}

// treeExecutor is a local executor for the service tests. It records whether
// each action that it runs has its input tree, and if gate is set, it waits
// for a value from gate before it returns.
type treeExecutor struct {
	gate chan struct{}

	mu       sync.Mutex
	withTree []bool
}

// Execute records whether action has its input tree, waits on gate if it is
// set, and returns an empty result.
func (x *treeExecutor) Execute(action *model.Action) (*repb.ActionResult, error) {
	_, ok := action.InputTrie.Get([]byte(""))
	x.mu.Lock()
	x.withTree = append(x.withTree, ok)
	x.mu.Unlock()
	if x.gate != nil {
		<-x.gate
	}
	return &repb.ActionResult{}, nil
}

// MaxParallelism returns 1, so that one local action holds the only local
// slot.
func (x *treeExecutor) MaxParallelism() int { return 1 }

// calls returns, for each action that x ran so far, whether it had its input
// tree.
func (x *treeExecutor) calls() []bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return append([]bool(nil), x.withTree...)
}

// opStream is the server side of an Execute stream, which sends every
// Operation message to ops. Of the grpc.ServerStream methods, only Context is
// implemented.
type opStream struct {
	grpc.ServerStream
	ctx context.Context
	ops chan *longrunningpb.Operation
}

// Context returns the stream's context.
func (s *opStream) Context() context.Context { return s.ctx }

// Send delivers op to s.ops.
func (s *opStream) Send(op *longrunningpb.Operation) error {
	s.ops <- op
	return nil
}

// startedOp is an Execute call of a service test.
type startedOp struct {
	stream *opStream
	done   chan struct{}
}

// startExecute starts an Execute call of svc for the action with digest d,
// in a goroutine.
func startExecute(t *testing.T, svc *execution.Service, d digest.Digest) *startedOp {
	op := &startedOp{
		stream: &opStream{ctx: t.Context(), ops: make(chan *longrunningpb.Operation, 16)},
		done:   make(chan struct{}),
	}
	go func() {
		defer close(op.done)
		if err := svc.Execute(&repb.ExecuteRequest{ActionDigest: d.Proto()}, op.stream); err != nil {
			t.Errorf("Execute: %v", err)
		}
	}()
	return op
}

// finished reports whether the Execute call returned.
func (op *startedOp) finished() bool {
	select {
	case <-op.done:
		return true
	default:
		return false
	}
}

// stages returns the execution stages of the messages that the call sent
// since the last call of stages.
func (op *startedOp) stages(t *testing.T) []repb.ExecutionStage_Value {
	t.Helper()
	var stages []repb.ExecutionStage_Value
	for len(op.stream.ops) > 0 {
		var md repb.ExecuteOperationMetadata
		if err := (<-op.stream.ops).GetMetadata().UnmarshalTo(&md); err != nil {
			t.Fatalf("unmarshal ExecuteOperationMetadata: %v", err)
		}
		stages = append(stages, md.GetStage())
	}
	return stages
}

// status waits for the call to return and returns the status of its
// ExecuteResponse.
func (op *startedOp) status(t *testing.T) *status.Status {
	t.Helper()
	<-op.done
	var last *longrunningpb.Operation
	for len(op.stream.ops) > 0 {
		last = <-op.stream.ops
	}
	if !last.GetDone() {
		t.Fatal("Execute returned before the operation finished")
	}
	var resp repb.ExecuteResponse
	if err := last.GetResponse().UnmarshalTo(&resp); err != nil {
		t.Fatalf("unmarshal ExecuteResponse: %v (error = %v)", err, last.GetError())
	}
	return status.FromProto(resp.GetStatus())
}

// newServiceTestCAS returns an empty CAS in a temporary directory.
func newServiceTestCAS(t *testing.T) *blobstore.ContentAddressableStorage {
	t.Helper()
	cas, err := blobstore.New(t.Context(), filepath.Join(t.TempDir(), "cas"))
	if err != nil {
		t.Fatalf("blobstore.New: %v", err)
	}
	return cas
}

// putProto stores m in cas, unless store is false, and returns its digest.
func putProto(t *testing.T, cas *blobstore.ContentAddressableStorage, m proto.Message, store bool) digest.Digest {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	if !store {
		return digest.SHA256.FromBytes(b)
	}
	d, err := cas.Put(digest.SHA256, b)
	if err != nil {
		t.Fatalf("cas.Put: %v", err)
	}
	return d
}

// putRoutedAction stores an action that runs locally if local is set, with
// the input root root, and returns its digest. It stores root only if
// storeRoot is set. name makes the action distinct, so that the service
// doesn't merge it with another one.
func putRoutedAction(t *testing.T, cas *blobstore.ContentAddressableStorage, name string, local bool, root *repb.Directory, storeRoot bool) digest.Digest {
	t.Helper()
	action := &repb.Action{
		CommandDigest:   putProto(t, cas, &repb.Command{Arguments: []string{"/bin/true", name}}, true).Proto(),
		InputRootDigest: putProto(t, cas, root, storeRoot).Proto(),
	}
	if local {
		action.Platform = &repb.Platform{Properties: []*repb.Platform_Property{{Name: largePool.Name, Value: largePool.Value}}}
	}
	return putProto(t, cas, action, true)
}

// newRoutingService returns an execution service over a routing executor
// that runs the actions in largePool on local and forwards the rest to
// upstream, and that waits for local slots under ctx.
func newRoutingService(t *testing.T, ctx context.Context, cas *blobstore.ContentAddressableStorage, local, upstream execution.ExecutorInterface) *execution.Service {
	t.Helper()
	e, err := New(ctx, local, upstream, nil, []PlatformProperty{largePool})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	svc, err := execution.NewService(t.Context(), e, nil, cas, server.Config{}, execution.ServiceOptions{})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

// TestServiceLoadsLocalInputTreeInLocalSlot checks that a local action that
// waits for a local slot doesn't report EXECUTING or load its input tree
// until it gets the slot, and that forwarded actions run meanwhile.
func TestServiceLoadsLocalInputTreeInLocalSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Take the only local slot with an action that blocks.
		cas := newServiceTestCAS(t)
		local := &treeExecutor{gate: make(chan struct{})}
		upstream := &fakeExecutor{label: "upstream"}
		svc := newRoutingService(t, t.Context(), cas, local, upstream)
		running := putRoutedAction(t, cas, "running", true, &repb.Directory{}, true)
		runningOp := startExecute(t, svc, running)
		synctest.Wait()

		// Queue a local action whose input root isn't in the CAS yet, and
		// check that it waits without reporting EXECUTING. Loading its
		// input tree would fail it.
		root := &repb.Directory{Files: []*repb.FileNode{{Name: "in", Digest: putProto(t, cas, &repb.Command{}, true).Proto()}}}
		queued := putRoutedAction(t, cas, "queued", true, root, false)
		queuedOp := startExecute(t, svc, queued)
		synctest.Wait()
		if queuedOp.finished() {
			t.Fatalf("queued local action finished before it got a local slot: %v", queuedOp.status(t))
		}
		for _, stage := range queuedOp.stages(t) {
			if stage == repb.ExecutionStage_EXECUTING {
				t.Error("queued local action reported EXECUTING before it got a local slot")
			}
		}

		// Check that a forwarded action runs meanwhile.
		forwarded := putRoutedAction(t, cas, "forwarded", false, &repb.Directory{}, true)
		if got, want := startExecute(t, svc, forwarded).status(t).Code(), codes.OK; got != want {
			t.Errorf("forwarded action: status code = %s, want %s", got, want)
		}

		// Store the input root and free the slot, and check that the queued
		// action runs with its input tree.
		putProto(t, cas, root, true)
		local.gate <- struct{}{}
		local.gate <- struct{}{}
		for name, op := range map[string]*startedOp{"running": runningOp, "queued": queuedOp} {
			if got, want := op.status(t).Code(), codes.OK; got != want {
				t.Errorf("%s action: status code = %s, want %s", name, got, want)
			}
		}
		if got, want := local.calls(), []bool{true, true}; !slices.Equal(got, want) {
			t.Errorf("local actions had their input tree: %v, want %v", got, want)
		}
	})
}

// TestServiceReleasesLocalSlotAfterMissingInputs checks that a local action
// whose input tree fails to load gives its local slot back, so that the next
// local action runs.
func TestServiceReleasesLocalSlotAfterMissingInputs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Run a local action whose input root is missing.
		cas := newServiceTestCAS(t)
		local := &treeExecutor{}
		svc := newRoutingService(t, t.Context(), cas, local, &fakeExecutor{label: "upstream"})
		root := &repb.Directory{Files: []*repb.FileNode{{Name: "in", Digest: putProto(t, cas, &repb.Command{}, true).Proto()}}}
		missing := putRoutedAction(t, cas, "missing", true, root, false)
		if got, want := startExecute(t, svc, missing).status(t).Code(), codes.FailedPrecondition; got != want {
			t.Errorf("action with missing inputs: status code = %s, want %s", got, want)
		}

		// Check that the next local action gets the only local slot.
		next := putRoutedAction(t, cas, "next", true, &repb.Directory{}, true)
		if got, want := startExecute(t, svc, next).status(t).Code(), codes.OK; got != want {
			t.Errorf("next local action: status code = %s, want %s", got, want)
		}
		if got, want := local.calls(), []bool{true}; !slices.Equal(got, want) {
			t.Errorf("local actions had their input tree: %v, want %v", got, want)
		}
	})
}

// TestServiceFailsLocalWaitAtShutdown checks that a local action that waits
// for a local slot fails with UNAVAILABLE, without running, once the context
// of the routing executor is done.
func TestServiceFailsLocalWaitAtShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Take the only local slot, and queue another local action.
		cas := newServiceTestCAS(t)
		ctx, cancel := context.WithCancel(t.Context())
		local := &treeExecutor{gate: make(chan struct{})}
		svc := newRoutingService(t, ctx, cas, local, &fakeExecutor{label: "upstream"})
		running := putRoutedAction(t, cas, "running", true, &repb.Directory{}, true)
		runningOp := startExecute(t, svc, running)
		synctest.Wait()
		queued := putRoutedAction(t, cas, "queued", true, &repb.Directory{}, true)
		queuedOp := startExecute(t, svc, queued)
		synctest.Wait()

		// Shut down, and check that the queued action fails.
		cancel()
		if got, want := queuedOp.status(t).Code(), codes.Unavailable; got != want {
			t.Errorf("queued local action: status code = %s, want %s", got, want)
		}

		// Let the running action finish, and check that only it ran.
		local.gate <- struct{}{}
		if got, want := runningOp.status(t).Code(), codes.OK; got != want {
			t.Errorf("running local action: status code = %s, want %s", got, want)
		}
		if got, want := len(local.calls()), 1; got != want {
			t.Errorf("local actions run = %d, want %d", got, want)
		}
	})
}
