// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package execution

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"golang.org/x/sync/semaphore"
	errpb "google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/actioncache"
	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution/model"
	"go.chromium.org/build/kajiya/server"
)

// mustFn returns the digest.Function for the given enum value, failing the
// test on unsupported values.
func mustFn(t testing.TB, v repb.DigestFunction_Value) digest.Function {
	t.Helper()
	fn, err := digest.Lookup(v)
	if err != nil {
		t.Fatal(err)
	}
	return fn
}

// TestDedupKey checks which in-flight Execute requests share a merge key:
// requests for the same action under the same digest function do, unless one
// of them is DoNotCache or only one of them sets skip_cache_lookup.
func TestDedupKey(t *testing.T) {
	const hash = "a9993e364706816aba3e25717850c26c9cd0d89d"
	d := digest.Digest{Hash: hash, SizeBytes: 3}
	sha1Fn := mustFn(t, repb.DigestFunction_SHA1)
	gitFn := mustFn(t, repb.DigestFunction_GITSHA1)
	op := uuid.New()

	// Same hash under different functions must not collide.
	if got, want := dedupKey(sha1Fn, d, op, false, false), "sha1/"+hash; got != want {
		t.Errorf("dedupKey(sha1) = %q, want %q", got, want)
	}
	if got, want := dedupKey(gitFn, d, op, false, false), "gitsha1/"+hash; got != want {
		t.Errorf("dedupKey(gitsha1) = %q, want %q", got, want)
	}
	if dedupKey(sha1Fn, d, op, false, false) == dedupKey(gitFn, d, op, false, false) {
		t.Errorf("dedupKey collides for sha1 and gitsha1 sharing hash %q", hash)
	}

	// DoNotCache uses the unique operation name so requests never merge.
	if got, want := dedupKey(sha1Fn, d, op, true, false), op.String(); got != want {
		t.Errorf("dedupKey(DoNotCache) = %q, want %q", got, want)
	}
	if got, want := dedupKey(sha1Fn, d, op, true, true), op.String(); got != want {
		t.Errorf("dedupKey(DoNotCache, skip_cache_lookup) = %q, want %q", got, want)
	}

	// skip_cache_lookup requests merge with each other but not with requests
	// that allow a cache lookup.
	other := uuid.New()
	if got, want := dedupKey(sha1Fn, d, op, false, true), dedupKey(sha1Fn, d, other, false, true); got != want {
		t.Errorf("dedupKey(skip_cache_lookup) = %q for one operation and %q for another, want equal", got, want)
	}
	if dedupKey(sha1Fn, d, op, false, true) == dedupKey(sha1Fn, d, other, false, false) {
		t.Errorf("dedupKey is %q with and without skip_cache_lookup, want different keys", dedupKey(sha1Fn, d, op, false, true))
	}
}

// TestExecutePassesSkipCacheLookup checks that the service hands each
// request's skip_cache_lookup to the executor in the Action.
func TestExecutePassesSkipCacheLookup(t *testing.T) {
	for _, tc := range []struct {
		name            string
		skipCacheLookup bool
	}{
		{name: "skip_cache_lookup", skipCacheLookup: true},
		{name: "cache_lookup", skipCacheLookup: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Start a service whose executor records the actions it gets.
			exec := &recordingExecutor{}
			client, cas := startTestService(t, exec)
			actionDigest := putTrivialAction(t, cas)

			// Execute the action and read the stream to its end.
			stream, err := client.Execute(t.Context(), &repb.ExecuteRequest{
				ActionDigest:    actionDigest.Proto(),
				SkipCacheLookup: tc.skipCacheLookup,
			})
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			for {
				_, err := stream.Recv()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("Recv: %v", err)
				}
			}

			// Check the Action of the single executor call.
			calls := exec.calls()
			if got, want := len(calls), 1; got != want {
				t.Fatalf("got %d executor calls, want %d", got, want)
			}
			if got, want := calls[0].SkipCacheLookup, tc.skipCacheLookup; got != want {
				t.Errorf("Action.SkipCacheLookup = %t, want %t", got, want)
			}
		})
	}
}

// TestExecuteSkipCacheLookupDoesNotMerge checks that a skip_cache_lookup
// request for an action that a request without the flag is executing gets an
// execution of its own, with SkipCacheLookup set, instead of joining the
// running one, whose executor may serve it a result from before the request.
func TestExecuteSkipCacheLookupDoesNotMerge(t *testing.T) {
	// Start a service whose executor blocks every execution until released.
	exec := &gatedExecutor{
		entered: make(chan *model.Action, 2),
		release: make(chan struct{}),
	}
	client, cas := startTestService(t, exec)
	release := sync.OnceFunc(func() { close(exec.release) })
	t.Cleanup(release)
	actionDigest := putTrivialAction(t, cas)

	// Start executing the action without skip_cache_lookup and wait until the
	// executor runs it.
	first, err := client.Execute(t.Context(), &repb.ExecuteRequest{
		ActionDigest: actionDigest.Proto(),
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got, want := exec.waitEntered(t).SkipCacheLookup, false; got != want {
		t.Errorf("first execution: SkipCacheLookup = %t, want %t", got, want)
	}

	// Request the same action with skip_cache_lookup while the first
	// execution is blocked. The request reaches the executor only if it did
	// not join that execution.
	second, err := client.Execute(t.Context(), &repb.ExecuteRequest{
		ActionDigest:    actionDigest.Proto(),
		SkipCacheLookup: true,
	})
	if err != nil {
		t.Fatalf("Execute(skip_cache_lookup): %v", err)
	}
	if got, want := exec.waitEntered(t).SkipCacheLookup, true; got != want {
		t.Errorf("second execution: SkipCacheLookup = %t, want %t", got, want)
	}

	// Let both executions finish and check that both requests complete.
	release()
	for _, stream := range []repb.Execution_ExecuteClient{first, second} {
		var last *longrunningpb.Operation
		for {
			op, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("Recv: %v", err)
			}
			last = op
		}
		if got, want := last.GetDone(), true; got != want {
			t.Errorf("last operation Done = %t, want %t", got, want)
		}
	}
}

// TestNewOperationStage checks that an operation starts in CACHE_CHECK only
// if the service looks the action up in the action cache, and that
// GetOperation finds it right away. It checks the operation before it runs,
// because a stream's first message may already show a later stage.
func TestNewOperationStage(t *testing.T) {
	for _, tc := range []struct {
		name            string
		actionCache     bool
		skipCacheLookup bool
		want            repb.ExecutionStage_Value
	}{
		{name: "no_action_cache", want: repb.ExecutionStage_QUEUED},
		{name: "cache_lookup", actionCache: true, want: repb.ExecutionStage_CACHE_CHECK},
		{name: "skip_cache_lookup", actionCache: true, skipCacheLookup: true, want: repb.ExecutionStage_QUEUED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Create a service with or without an action cache.
			cas := newTestCAS(t)
			var ac *actioncache.ActionCache
			if tc.actionCache {
				var err error
				ac, err = actioncache.New(t.Context(), filepath.Join(t.TempDir(), "ac"), cas)
				if err != nil {
					t.Fatalf("actioncache.New: %v", err)
				}
			}
			svc := newTestService(t, &recordingExecutor{}, ac, cas)

			// Create an operation and check its stage.
			tr, _, err := svc.newOperation(&repb.ExecuteRequest{
				ActionDigest:    putTrivialAction(t, cas).Proto(),
				SkipCacheLookup: tc.skipCacheLookup,
			})
			if err != nil {
				t.Fatalf("newOperation: %v", err)
			}
			op, _, _, _ := tr.snapshot()
			if got, want := stageOf(t, op), tc.want; got != want {
				t.Errorf("first stage = %v, want %v", got, want)
			}

			// Check that GetOperation finds it.
			got, err := svc.GetOperation(t.Context(), &longrunningpb.GetOperationRequest{Name: op.GetName()})
			if err != nil {
				t.Fatalf("GetOperation: %v", err)
			}
			if got != op {
				t.Errorf("GetOperation returned %v, want the operation's first message %v", got, op)
			}
		})
	}
}

// TestMergedExecuteReportsStagesTogether checks that two requests merged into
// one execution report EXECUTING only once it holds an execution slot, whether
// the second request joins before or after that, and that both complete with
// the result of the single executor call.
func TestMergedExecuteReportsStagesTogether(t *testing.T) {
	for _, tc := range []struct {
		name string
		// joinWhileQueued makes the second request join while the execution
		// waits for a slot; otherwise it joins while the action runs.
		joinWhileQueued bool
	}{
		{name: "join_while_queued", joinWhileQueued: true},
		{name: "join_while_executing", joinWhileQueued: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Create a CAS that holds the action.
			cas := newTestCAS(t)
			req := &repb.ExecuteRequest{ActionDigest: putTrivialAction(t, cas).Proto()}
			synctest.Test(t, func(t *testing.T) {
				// Create a service with a single execution slot, which the
				// test takes, and an executor that blocks until released.
				exec := newControlledExecutor()
				svc := newTestService(t, exec, nil, cas)
				svc.sem = semaphore.NewWeighted(1)
				if err := svc.sem.Acquire(t.Context(), 1); err != nil {
					t.Fatalf("Acquire: %v", err)
				}

				// observe waits until every goroutine is blocked, collects the
				// messages that each request's stream received in received,
				// and returns the latest stage of each request.
				streams := []*fakeOpStream{newFakeOpStream(t.Context()), newFakeOpStream(t.Context())}
				received := make([][]*longrunningpb.Operation, len(streams))
				observe := func() []repb.ExecutionStage_Value {
					synctest.Wait()
					latest := make([]repb.ExecutionStage_Value, len(streams))
					for i, stream := range streams {
						received[i] = append(received[i], receivedOps(stream)...)
						if n := len(received[i]); n > 0 {
							latest[i] = stageOf(t, received[i][n-1])
						}
					}
					return latest
				}

				// Start the first request, and start the second one before or
				// after freeing the slot. Check that both report EXECUTING
				// only once the slot is free.
				errcs := []chan error{make(chan error, 1), make(chan error, 1)}
				execute := func(i int) {
					go func() { errcs[i] <- svc.Execute(req, streams[i]) }()
				}
				execute(0)
				if tc.joinWhileQueued {
					execute(1)
					want := []repb.ExecutionStage_Value{repb.ExecutionStage_QUEUED, repb.ExecutionStage_QUEUED}
					if got := observe(); !slices.Equal(got, want) {
						t.Errorf("before the slot is free: latest stages = %v, want %v", got, want)
					}
					svc.sem.Release(1)
				} else {
					svc.sem.Release(1)
					observe()
					execute(1)
				}
				want := []repb.ExecutionStage_Value{repb.ExecutionStage_EXECUTING, repb.ExecutionStage_EXECUTING}
				if got := observe(); !slices.Equal(got, want) {
					t.Errorf("while the action runs: latest stages = %v, want %v", got, want)
				}

				// Let the single executor call finish, and check that both
				// requests complete with its result, after stages in order. A
				// stream may skip a stage that was replaced before it sent it,
				// such as QUEUED of a request that joins a running execution.
				exec.releaseOnce(&repb.ActionResult{ExitCode: 3})
				for i, errc := range errcs {
					if err := <-errc; err != nil {
						t.Errorf("request %d: Execute: %v", i+1, err)
					}
				}
				observe()
				for i, ops := range received {
					var stages []repb.ExecutionStage_Value
					for _, op := range ops {
						stages = append(stages, stageOf(t, op))
					}
					// ExecutionStage values increase in stage order.
					if len(stages) == 0 || !slices.IsSorted(stages) || stages[len(stages)-1] != repb.ExecutionStage_COMPLETED {
						t.Errorf("request %d: stages = %v, want them in order, ending with %v", i+1, stages, repb.ExecutionStage_COMPLETED)
						continue
					}
					if got, want := unwrapResponse(t, ops[len(ops)-1]).GetResult().GetExitCode(), int32(3); got != want {
						t.Errorf("request %d: ExitCode = %d, want %d", i+1, got, want)
					}
				}
			})
		})
	}
}

// TestExecuteLoadsInputTreeInSlot checks that an operation loads its action's
// input tree only once it holds an execution slot, so that a queued action
// doesn't hold its input tree.
func TestExecuteLoadsInputTreeInSlot(t *testing.T) {
	// Store an action whose input root isn't in the CAS yet.
	cas := newTestCAS(t)
	rootBytes, err := proto.Marshal(&repb.Directory{Files: []*repb.FileNode{{Name: "in", Digest: putBlob(t, cas, []byte("in"))}}})
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	cmdBytes, err := proto.Marshal(&repb.Command{Arguments: []string{"/bin/true"}})
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	actionBytes, err := proto.Marshal(&repb.Action{
		CommandDigest:   putBlob(t, cas, cmdBytes),
		InputRootDigest: digest.SHA256.FromBytes(rootBytes).Proto(),
	})
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	req := &repb.ExecuteRequest{ActionDigest: putBlob(t, cas, actionBytes)}

	synctest.Test(t, func(t *testing.T) {
		// Create a service with a single execution slot, and take the slot.
		exec := &recordingExecutor{}
		svc := newTestService(t, exec, nil, cas)
		svc.sem = semaphore.NewWeighted(1)
		if err := svc.sem.Acquire(t.Context(), 1); err != nil {
			t.Fatalf("Acquire: %v", err)
		}

		// Start an operation, and let it wait for the slot.
		errc := make(chan error, 1)
		go func() { errc <- svc.Execute(req, newFakeOpStream(t.Context())) }()
		synctest.Wait()

		// Store the input root, free the slot, and check that the executor
		// runs the action with its input tree.
		putBlob(t, cas, rootBytes)
		svc.sem.Release(1)
		if err := <-errc; err != nil {
			t.Fatalf("Execute: %v", err)
		}
		actions := exec.calls()
		if got, want := len(actions), 1; got != want {
			t.Fatalf("got %d executor calls, want %d", got, want)
		}
		if _, ok := actions[0].InputTrie.Get([]byte("")); !ok {
			t.Error("executed action's InputTrie lacks the input root")
		}
	})
}

// TestExecuteInputTreeErrorDoesNotReportExecuting checks that actions whose
// input tree is missing or invalid fail without transitioning to EXECUTING.
func TestExecuteInputTreeErrorDoesNotReportExecuting(t *testing.T) {
	for _, tc := range []struct {
		name     string
		setup    func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.Digest
		wantCode codes.Code
	}{
		{
			name: "missing_input_root",
			setup: func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.Digest {
				rootBytes, err := proto.Marshal(&repb.Directory{Files: []*repb.FileNode{{Name: "in", Digest: putBlob(t, cas, []byte("in"))}}})
				if err != nil {
					t.Fatal(err)
				}
				cmdBytes, err := proto.Marshal(&repb.Command{Arguments: []string{"/bin/true"}})
				if err != nil {
					t.Fatal(err)
				}
				actionBytes, err := proto.Marshal(&repb.Action{
					CommandDigest:   putBlob(t, cas, cmdBytes),
					InputRootDigest: digest.SHA256.FromBytes(rootBytes).Proto(),
				})
				if err != nil {
					t.Fatal(err)
				}
				return putBlob(t, cas, actionBytes)
			},
			wantCode: codes.FailedPrecondition,
		},
		{
			name: "missing_working_directory",
			setup: func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.Digest {
				rootBytes, err := proto.Marshal(&repb.Directory{})
				if err != nil {
					t.Fatal(err)
				}
				cmdBytes, err := proto.Marshal(&repb.Command{
					Arguments:        []string{"/bin/true"},
					WorkingDirectory: "nonexistent",
				})
				if err != nil {
					t.Fatal(err)
				}
				actionBytes, err := proto.Marshal(&repb.Action{
					CommandDigest:   putBlob(t, cas, cmdBytes),
					InputRootDigest: putBlob(t, cas, rootBytes),
				})
				if err != nil {
					t.Fatal(err)
				}
				return putBlob(t, cas, actionBytes)
			},
			wantCode: codes.InvalidArgument,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Run Execute and inspect all streamed operations.
			cas := newTestCAS(t)
			exec := &recordingExecutor{}
			svc := newTestService(t, exec, nil, cas)
			stream := newFakeOpStream(t.Context())
			if err := svc.Execute(&repb.ExecuteRequest{ActionDigest: tc.setup(t, cas)}, stream); err != nil {
				t.Fatalf("Execute: %v", err)
			}

			// Verify EXECUTING was never reported and final status matches wantCode.
			ops := receivedOps(stream)
			if len(ops) == 0 {
				t.Fatal("received no operations")
			}
			for _, op := range ops {
				if stage := stageOf(t, op); stage == repb.ExecutionStage_EXECUTING {
					t.Errorf("operation reported EXECUTING before input tree validation failed")
				}
			}
			if got := executeStatus(t, ops[len(ops)-1]).Code(); got != tc.wantCode {
				t.Errorf("final ExecuteResponse status = %v, want %v", got, tc.wantCode)
			}
			if got := len(exec.calls()); got != 0 {
				t.Errorf("executor received %d calls, want 0", got)
			}
		})
	}
}

// TestExecutePassesQueuedTimestamp checks that the service hands the executor
// the time it queued the action, not the later time the action got an
// execution slot.
func TestExecutePassesQueuedTimestamp(t *testing.T) {
	// Store an action and build a request for it.
	cas := newTestCAS(t)
	req := &repb.ExecuteRequest{ActionDigest: putTrivialAction(t, cas).Proto()}

	// Run the request in a bubble, whose fake clock makes the queued time
	// exact.
	synctest.Test(t, func(t *testing.T) {
		// Create a service with a single execution slot, and take the slot.
		exec := &recordingExecutor{}
		svc := newTestService(t, exec, nil, cas)
		svc.sem = semaphore.NewWeighted(1)
		if err := svc.sem.Acquire(t.Context(), 1); err != nil {
			t.Fatalf("Acquire: %v", err)
		}

		// Start an operation, let it queue, and free the slot a minute later.
		// The bubble's clock stands still until every goroutine blocks, so
		// the operation queued at the time that synctest.Wait returns.
		errc := make(chan error, 1)
		go func() { errc <- svc.Execute(req, newFakeOpStream(t.Context())) }()
		synctest.Wait()
		queuedAt := time.Now()
		time.Sleep(time.Minute)
		svc.sem.Release(1)
		if err := <-errc; err != nil {
			t.Fatalf("Execute: %v", err)
		}

		// Check that the executor got the time the operation queued.
		calls := exec.calls()
		if got, want := len(calls), 1; got != want {
			t.Fatalf("got %d executor calls, want %d", got, want)
		}
		if got, want := calls[0].QueuedTimestamp, queuedAt; !got.Equal(want) {
			t.Errorf("Action.QueuedTimestamp = %v, want %v", got, want)
		}
	})
}

// TestExecutePassesActionMnemonic checks that the service hands the executor
// the action mnemonic from the request's RequestMetadata.
func TestExecutePassesActionMnemonic(t *testing.T) {
	// Create a service whose executor records the actions it gets.
	cas := newTestCAS(t)
	exec := &recordingExecutor{}
	svc := newTestService(t, exec, nil, cas)

	// Execute an action with a mnemonic in the request metadata.
	bin, err := proto.Marshal(&repb.RequestMetadata{ActionMnemonic: "CppLink"})
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs(server.RequestMetadataKey, string(bin)))
	req := &repb.ExecuteRequest{ActionDigest: putTrivialAction(t, cas).Proto()}
	if err := svc.Execute(req, newFakeOpStream(ctx)); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	// Check the mnemonic of the recorded action.
	calls := exec.calls()
	if got, want := len(calls), 1; got != want {
		t.Fatalf("got %d executor calls, want %d", got, want)
	}
	if got, want := calls[0].ActionMnemonic, "CppLink"; got != want {
		t.Errorf("Action.ActionMnemonic = %q, want %q", got, want)
	}
}

// TestExecuteRespectsMaxParallelism checks that the service runs at most as
// many actions at once as the executor's MaxParallelism allows, and starts a
// queued action when a running one finishes.
func TestExecuteRespectsMaxParallelism(t *testing.T) {
	// Upload distinct actions, which the service doesn't merge.
	const numActions = 5
	cas := newTestCAS(t)
	var reqs []*repb.ExecuteRequest
	for i := range numActions {
		reqs = append(reqs, &repb.ExecuteRequest{ActionDigest: putTrivialAction(t, cas, fmt.Sprint(i)).Proto()})
	}

	synctest.Test(t, func(t *testing.T) {
		// Start every action on a service whose executor allows two at once,
		// and wait until each operation runs or waits for a slot.
		exec := newControlledExecutor()
		exec.maxParallelism = 2
		svc := newTestService(t, exec, nil, cas)
		errc := make(chan error, numActions)
		for _, req := range reqs {
			go func() { errc <- svc.Execute(req, newFakeOpStream(t.Context())) }()
		}
		synctest.Wait()
		if got, want := exec.started.Load(), int32(2); got != want {
			t.Fatalf("got %d running executor calls, want %d", got, want)
		}

		// Finish one action, and check that a queued one takes its slot.
		exec.releaseOnce(&repb.ActionResult{})
		synctest.Wait()
		if got, want := exec.started.Load(), int32(3); got != want {
			t.Fatalf("got %d executor calls after one finished, want %d", got, want)
		}

		// Finish the remaining actions.
		for range numActions - 1 {
			exec.releaseOnce(&repb.ActionResult{})
		}
		for range numActions {
			if err := <-errc; err != nil {
				t.Errorf("Execute: %v", err)
			}
		}
		if got, want := exec.started.Load(), int32(numActions); got != want {
			t.Errorf("got %d executor calls, want %d", got, want)
		}
	})
}

// TestExecuteMarksResultBlobsPresent checks that, with virtual presence, the
// blobs that an executed or cached result, or the partial result of a
// timed-out action, references become present in the view of the invocation
// that requested the execution, also without an action cache, and with
// instance isolation only under the request's instance name.
func TestExecuteMarksResultBlobsPresent(t *testing.T) {
	executed := func(t *testing.T, ac *actioncache.ActionCache, exec *controlledExecutor, actionDigest digest.Digest, ar *repb.ActionResult) {
		exec.releaseOnce(ar)
	}
	cacheHit := func(t *testing.T, ac *actioncache.ActionCache, exec *controlledExecutor, actionDigest digest.Digest, ar *repb.ActionResult) {
		if err := ac.Put(digest.SHA256, actionDigest, ar); err != nil {
			t.Fatalf("ActionCache.Put: %v", err)
		}
	}
	timedOut := func(t *testing.T, ac *actioncache.ActionCache, exec *controlledExecutor, actionDigest digest.Digest, ar *repb.ActionResult) {
		exec.releaseErr(&model.TimeoutError{Result: ar, Timeout: time.Second})
	}
	for _, tc := range []struct {
		name string
		// withCache gives the service an action cache.
		withCache bool
		// isolateInstances gives each instance name a view of its own.
		isolateInstances bool
		// serve makes the action cache or exec return ar for the action.
		serve func(t *testing.T, ac *actioncache.ActionCache, exec *controlledExecutor, actionDigest digest.Digest, ar *repb.ActionResult)
		// wantCode is the status code of the ExecuteResponse.
		wantCode codes.Code
		// wantPresent is whether ar's stdout is present afterwards.
		wantPresent bool
	}{
		{name: "executed", withCache: true, serve: executed, wantCode: codes.OK, wantPresent: true},
		{name: "executed_without_action_cache", withCache: false, serve: executed, wantCode: codes.OK, wantPresent: true},
		{name: "cache_hit", withCache: true, serve: cacheHit, wantCode: codes.OK, wantPresent: true},
		{name: "timed_out", withCache: false, serve: timedOut, wantCode: codes.DeadlineExceeded, wantPresent: true},
		{name: "executed_isolated_instances", withCache: true, isolateInstances: true, serve: executed, wantCode: codes.OK, wantPresent: true},
		{name: "cache_hit_isolated_instances", withCache: true, isolateInstances: true, serve: cacheHit, wantCode: codes.OK, wantPresent: true},
		{name: "timed_out_isolated_instances", withCache: false, isolateInstances: true, serve: timedOut, wantCode: codes.DeadlineExceeded, wantPresent: true},
		{
			name:      "timed_out_without_partial_result",
			withCache: false,
			serve: func(t *testing.T, ac *actioncache.ActionCache, exec *controlledExecutor, actionDigest digest.Digest, ar *repb.ActionResult) {
				exec.releaseErr(&model.TimeoutError{})
			},
			wantCode:    codes.DeadlineExceeded,
			wantPresent: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Create a service with virtual presence, and with an action
			// cache if the case asks for one.
			cas := newTestCAS(t)
			var ac *actioncache.ActionCache
			if tc.withCache {
				var err error
				ac, err = actioncache.New(t.Context(), filepath.Join(t.TempDir(), "ac"), cas)
				if err != nil {
					t.Fatalf("actioncache.New: %v", err)
				}
			}
			vp := blobstore.NewVirtualPresence(t.Context(), tc.isolateInstances)
			exec := newControlledExecutor()
			svc, err := NewService(t.Context(), exec, ac, cas, server.Config{}, ServiceOptions{Presence: vp})
			if err != nil {
				t.Fatalf("NewService: %v", err)
			}

			// Have the cache or the executor return a result whose stdout is
			// in the CAS.
			actionDigest := putTrivialAction(t, cas)
			stdout := putBlob(t, cas, []byte("stdout"))
			tc.serve(t, ac, exec, actionDigest, &repb.ActionResult{StdoutDigest: stdout})

			// Execute the action in an invocation, under an instance name,
			// and check how the operation finished.
			bin, err := proto.Marshal(&repb.RequestMetadata{ToolInvocationId: "inv"})
			if err != nil {
				t.Fatalf("proto.Marshal: %v", err)
			}
			stream := newFakeOpStream(metadata.NewIncomingContext(t.Context(), metadata.Pairs(server.RequestMetadataKey, string(bin))))
			if err := svc.Execute(&repb.ExecuteRequest{InstanceName: "instance-a", ActionDigest: actionDigest.Proto()}, stream); err != nil {
				t.Fatalf("Execute: %v", err)
			}
			var last *longrunningpb.Operation
			for len(stream.ops) > 0 {
				last = <-stream.ops
			}
			if got, want := executeStatus(t, last).Code(), tc.wantCode; got != want {
				t.Errorf("ExecuteResponse status code = %v, want %v", got, want)
			}

			// Check where stdout is present.
			d, err := digest.SHA256.FromProto(stdout)
			if err != nil {
				t.Fatalf("FromProto: %v", err)
			}
			for _, c := range []struct {
				invID, instance string
				want            bool
			}{
				{invID: "inv", instance: "instance-a", want: tc.wantPresent},
				{invID: "inv", instance: "instance-b", want: tc.wantPresent && !tc.isolateInstances},
				{invID: "other", instance: "instance-a", want: false},
			} {
				if got, want := vp.Has(c.invID, c.instance, digest.SHA256, d), c.want; got != want {
					t.Errorf("Has(%s, %s) = %t, want %t", c.invID, c.instance, got, want)
				}
			}
		})
	}
}

// TestExecuteCancelThenWaitExecution checks that an operation keeps running
// after its client cancels the Execute stream, and that WaitExecution with the
// operation name from the stream's first message delivers the result.
func TestExecuteCancelThenWaitExecution(t *testing.T) {
	// Start an operation whose action blocks in the executor.
	exec := newControlledExecutor()
	client, cas := startTestService(t, exec)
	actionDigest := putTrivialAction(t, cas)
	execCtx, execCancel := context.WithCancel(t.Context())
	stream, err := client.Execute(execCtx, &repb.ExecuteRequest{
		ActionDigest:    actionDigest.Proto(),
		SkipCacheLookup: true,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	// Read the operation name from the first message, then cancel the stream
	// and wait for it to end.
	op, err := stream.Recv()
	if err != nil {
		t.Fatalf("first Recv: %v", err)
	}
	opName := op.GetName()
	if opName == "" {
		t.Fatal("first message has an empty operation name")
	}
	execCancel()
	for {
		if _, err := stream.Recv(); err != nil {
			break
		}
	}

	// Reconnect with WaitExecution, let the action finish, and check that the
	// new stream delivers its result.
	waitStream, err := client.WaitExecution(t.Context(), &repb.WaitExecutionRequest{Name: opName})
	if err != nil {
		t.Fatalf("WaitExecution: %v", err)
	}
	exec.releaseOnce(&repb.ActionResult{ExitCode: 42})
	final := drainToDone(t, waitStream)
	if got, want := final.GetName(), opName; got != want {
		t.Errorf("final operation name = %q, want %q", got, want)
	}
	if got, want := unwrapResponse(t, final).GetResult().GetExitCode(), int32(42); got != want {
		t.Errorf("ExitCode = %d, want %d", got, want)
	}
}

// TestExecuteTimeoutBecomesDeadlineExceeded checks that an action timeout
// completes the operation with a DEADLINE_EXCEEDED status that Siso recognizes
// as a timeout. The ExecuteResponse carries the partial ActionResult, and its
// message names the timeout. The partial result inlines the stdout and stderr
// that the request asked for, so the client sees what the action wrote before
// it was killed.
func TestExecuteTimeoutBecomesDeadlineExceeded(t *testing.T) {
	// Execute an action whose executor reports a timeout, with a partial
	// result whose stdout and stderr are in the CAS.
	exec := newControlledExecutor()
	client, cas := startTestService(t, exec)
	actionDigest := putTrivialAction(t, cas)
	stream, err := client.Execute(t.Context(), &repb.ExecuteRequest{
		ActionDigest:    actionDigest.Proto(),
		SkipCacheLookup: true,
		InlineStdout:    true,
		InlineStderr:    true,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	exec.releaseErr(&model.TimeoutError{
		Result: &repb.ActionResult{
			ExitCode:     -1,
			StdoutDigest: putBlob(t, cas, []byte("partial-out")),
			StderrDigest: putBlob(t, cas, []byte("partial-err")),
		},
		Timeout: 250 * time.Millisecond,
	})

	// Check the response.
	resp := unwrapResponse(t, drainToDone(t, stream))
	if got, want := codes.Code(resp.GetStatus().GetCode()), codes.DeadlineExceeded; got != want {
		t.Errorf("Status.Code = %v, want %v", got, want)
	}
	if got, want := resp.GetStatus().GetMessage(), "execution timeout exceeded"; got != want {
		t.Errorf("Status.Message = %q, want %q", got, want)
	}
	if got, want := resp.GetMessage(), "250ms"; !strings.Contains(got, want) {
		t.Errorf("Message = %q, want it to contain %q", got, want)
	}
	if got, want := resp.GetResult().GetExitCode(), int32(-1); got != want {
		t.Errorf("ExitCode = %d, want %d", got, want)
	}
	if got, want := string(resp.GetResult().GetStdoutRaw()), "partial-out"; got != want {
		t.Errorf("StdoutRaw = %q, want %q", got, want)
	}
	if got, want := string(resp.GetResult().GetStderrRaw()), "partial-err"; got != want {
		t.Errorf("StderrRaw = %q, want %q", got, want)
	}
}

// TestExecuteInlinesPerRequest checks that two requests merged into one
// execution each get the inline content that they asked for.
func TestExecuteInlinesPerRequest(t *testing.T) {
	// Store an action and the stdout that its result refers to.
	cas := newTestCAS(t)
	actionDigest := putTrivialAction(t, cas).Proto()
	stdoutDigest := putBlob(t, cas, []byte("stdout-content"))

	// Run the requests in a bubble, where synctest.Wait tells when the
	// first one blocks in the executor.
	synctest.Test(t, func(t *testing.T) {
		// Start an operation that asks for inline stdout, whose action blocks
		// in the executor, and merge a second one that asks for nothing
		// inline into it. A second executor call would block forever, as the
		// executor gets only one release.
		exec := newControlledExecutor()
		svc := newTestService(t, exec, nil, cas)
		reqs := []*repb.ExecuteRequest{
			{ActionDigest: actionDigest, InlineStdout: true},
			{ActionDigest: actionDigest},
		}
		streams := []*fakeOpStream{newFakeOpStream(t.Context()), newFakeOpStream(t.Context())}
		errc := make(chan error, len(reqs))
		for i := range reqs {
			go func() { errc <- svc.Execute(reqs[i], streams[i]) }()
			synctest.Wait()
		}

		// Let the executor call finish with a result that refers to stdout by
		// digest only.
		exec.releaseOnce(&repb.ActionResult{StdoutDigest: stdoutDigest})
		for range reqs {
			if err := <-errc; err != nil {
				t.Fatalf("Execute: %v", err)
			}
		}

		// Check that only the first response inlines stdout, and that both
		// keep its digest.
		for i, wantStdout := range []string{"stdout-content", ""} {
			var final *longrunningpb.Operation
			for len(streams[i].ops) > 0 {
				final = <-streams[i].ops
			}
			result := unwrapResponse(t, final).GetResult()
			if got, want := string(result.GetStdoutRaw()), wantStdout; got != want {
				t.Errorf("operation %d: StdoutRaw = %q, want %q", i+1, got, want)
			}
			if result.GetStdoutDigest() == nil {
				t.Errorf("operation %d: StdoutDigest is unset", i+1)
			}
		}
	})
}

// TestExecuteInlinesOnCacheHit checks that a request served from the action
// cache gets the cached result with the inline content that it asked for.
func TestExecuteInlinesOnCacheHit(t *testing.T) {
	for _, tc := range []struct {
		name         string
		inlineStdout bool
		wantStdout   string
	}{
		{name: "inline", inlineStdout: true, wantStdout: "cached-stdout"},
		{name: "digest_only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Cache a result whose stdout is in the CAS.
			cas := newTestCAS(t)
			ac, err := actioncache.New(t.Context(), filepath.Join(t.TempDir(), "ac"), cas)
			if err != nil {
				t.Fatalf("actioncache.New: %v", err)
			}
			actionDigest := putTrivialAction(t, cas)
			if err := ac.Put(digest.SHA256, actionDigest, &repb.ActionResult{StdoutDigest: putBlob(t, cas, []byte("cached-stdout"))}); err != nil {
				t.Fatalf("ActionCache.Put: %v", err)
			}

			// Execute the action.
			exec := &recordingExecutor{}
			svc := newTestService(t, exec, ac, cas)
			stream := newFakeOpStream(t.Context())
			if err := svc.Execute(&repb.ExecuteRequest{ActionDigest: actionDigest.Proto(), InlineStdout: tc.inlineStdout}, stream); err != nil {
				t.Fatalf("Execute: %v", err)
			}

			// Check that the cached result answered the request, with the
			// requested inline stdout next to its digest.
			if got, want := len(exec.calls()), 0; got != want {
				t.Errorf("got %d executor calls, want %d", got, want)
			}
			ops := receivedOps(stream)
			if len(ops) == 0 {
				t.Fatal("Execute sent no operations")
			}
			resp := unwrapResponse(t, ops[len(ops)-1])
			if !resp.GetCachedResult() {
				t.Error("CachedResult = false, want true")
			}
			if got, want := string(resp.GetResult().GetStdoutRaw()), tc.wantStdout; got != want {
				t.Errorf("StdoutRaw = %q, want %q", got, want)
			}
			if resp.GetResult().GetStdoutDigest() == nil {
				t.Error("StdoutDigest is unset")
			}
		})
	}
}

// TestExecuteWrongSizeMissesCache checks that Execute doesn't answer a digest
// with a cached action's hash but another size from the action cache.
func TestExecuteWrongSizeMissesCache(t *testing.T) {
	// Cache a result.
	cas := newTestCAS(t)
	ac, err := actioncache.New(t.Context(), filepath.Join(t.TempDir(), "ac"), cas)
	if err != nil {
		t.Fatalf("actioncache.New: %v", err)
	}
	actionDigest := putTrivialAction(t, cas)
	if err := ac.Put(digest.SHA256, actionDigest, &repb.ActionResult{}); err != nil {
		t.Fatalf("ActionCache.Put: %v", err)
	}

	// Execute the action with the wrong size.
	svc := newTestService(t, &recordingExecutor{}, ac, cas)
	stream := newFakeOpStream(t.Context())
	wrongSize := &repb.Digest{Hash: actionDigest.Hash, SizeBytes: actionDigest.SizeBytes + 1}
	if err := svc.Execute(&repb.ExecuteRequest{ActionDigest: wrongSize}, stream); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	// Check that the cached result didn't answer it. The CAS has no Action
	// of that size, so Execute reports it as missing.
	ops := receivedOps(stream)
	if len(ops) == 0 {
		t.Fatal("Execute sent no operations")
	}
	if got, want := executeStatus(t, ops[len(ops)-1]).Code(), codes.FailedPrecondition; got != want {
		t.Errorf("Execute: code = %v, want %v", got, want)
	}
}

// TestExecuteInlineRespectsMessageSizeLimit checks that inlining counts the
// whole serialized result against its budget, not just the inlined content.
// The result has over 2 MiB of output file metadata, and the client asks to
// inline its 2.5 MiB stdout. The result still reaches the client through the
// default 4 MiB gRPC message size limit.
func TestExecuteInlineRespectsMessageSizeLimit(t *testing.T) {
	// Execute an action and ask for its stdout inline.
	exec := newControlledExecutor()
	client, cas := startTestService(t, exec)
	stream, err := client.Execute(t.Context(), &repb.ExecuteRequest{
		ActionDigest: putTrivialAction(t, cas).Proto(),
		InlineStdout: true,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	// Let the action finish with 2.5 MiB of stdout and 2048 output files with
	// 1 KiB paths.
	fileDigest := putBlob(t, cas, []byte("tiny"))
	dir := strings.Repeat("p", 1024)
	files := make([]*repb.OutputFile, 0, 2048)
	for i := range 2048 {
		files = append(files, &repb.OutputFile{Path: fmt.Sprintf("%s/%d", dir, i), Digest: fileDigest})
	}
	exec.releaseOnce(&repb.ActionResult{
		OutputFiles:  files,
		StdoutDigest: putBlob(t, cas, bytes.Repeat([]byte{'s'}, 2560*1024)),
	})

	// Check that the whole result arrived, with stdout left in the CAS.
	result := unwrapResponse(t, drainToDone(t, stream)).GetResult()
	if got, want := len(result.GetOutputFiles()), 2048; got != want {
		t.Errorf("len(OutputFiles) = %d, want %d", got, want)
	}
	if got, want := len(result.GetStdoutRaw()), 0; got != want {
		t.Errorf("len(StdoutRaw) = %d, want %d", got, want)
	}
	if result.GetStdoutDigest() == nil {
		t.Error("StdoutDigest is unset")
	}
}

// TestExecuteStoresRawStdout checks how the service handles stdout that an
// executor returns as raw bytes without a digest. The client gets it by a
// digest that the CAS serves. The client also gets it inline if the request
// asked for it. The cache entry refers to it by digest only.
func TestExecuteStoresRawStdout(t *testing.T) {
	for _, tc := range []struct {
		name         string
		inlineStdout bool
		timedOut     bool
		wantStdout   string
	}{
		{name: "inline", inlineStdout: true, wantStdout: "raw-stdout"},
		{name: "digest_only"},
		{name: "timed_out", inlineStdout: true, timedOut: true, wantStdout: "raw-stdout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Create a service with an action cache, whose executor returns
			// stdout as raw bytes only.
			cas := newTestCAS(t)
			ac, err := actioncache.New(t.Context(), filepath.Join(t.TempDir(), "ac"), cas)
			if err != nil {
				t.Fatalf("actioncache.New: %v", err)
			}
			exec := newControlledExecutor()
			ar := &repb.ActionResult{StdoutRaw: []byte("raw-stdout")}
			if tc.timedOut {
				exec.releaseErr(&model.TimeoutError{Result: ar, Timeout: time.Second})
			} else {
				exec.releaseOnce(ar)
			}
			svc := newTestService(t, exec, ac, cas)

			// Execute the action.
			actionDigest := putTrivialAction(t, cas)
			stream := newFakeOpStream(t.Context())
			if err := svc.Execute(&repb.ExecuteRequest{ActionDigest: actionDigest.Proto(), InlineStdout: tc.inlineStdout}, stream); err != nil {
				t.Fatalf("Execute: %v", err)
			}

			// Check that the response inlines stdout as asked, and refers to
			// it by a digest that the CAS serves.
			ops := receivedOps(stream)
			if len(ops) == 0 {
				t.Fatal("Execute sent no operations")
			}
			result := unwrapResponse(t, ops[len(ops)-1]).GetResult()
			if got, want := string(result.GetStdoutRaw()), tc.wantStdout; got != want {
				t.Errorf("StdoutRaw = %q, want %q", got, want)
			}
			d, err := digest.SHA256.FromProto(result.GetStdoutDigest())
			if err != nil {
				t.Fatalf("StdoutDigest: %v", err)
			}
			b, err := cas.Get(digest.SHA256, d)
			if err != nil {
				t.Fatalf("cas.Get(StdoutDigest): %v", err)
			}
			if got, want := string(b), "raw-stdout"; got != want {
				t.Errorf("stdout in the CAS = %q, want %q", got, want)
			}

			// Check that the cache entry of a completed action has the same
			// digest and no raw bytes.
			if tc.timedOut {
				return
			}
			cached, err := ac.Get(digest.SHA256, actionDigest)
			if err != nil {
				t.Fatalf("ActionCache.Get: %v", err)
			}
			if got, want := cached.GetStdoutDigest(), result.GetStdoutDigest(); !proto.Equal(got, want) {
				t.Errorf("cached StdoutDigest = %v, want %v", got, want)
			}
			if got, want := len(cached.GetStdoutRaw()), 0; got != want {
				t.Errorf("len(cached StdoutRaw) = %d, want %d", got, want)
			}
		})
	}
}

// TestExecuteLazyInlinesWithoutRetainingBytes checks that completed opTrackers
// store only digest-only Operations while Execute, WaitExecution, and
// GetOperation still return the requested inline outputs lazily from CAS.
func TestExecuteLazyInlinesWithoutRetainingBytes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cacheHit bool
		timedOut bool
	}{
		{name: "executed"},
		{name: "cache_hit", cacheHit: true},
		{name: "timed_out", timedOut: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Prepare a CAS with stdout, stderr, and an output file, plus an
			// action cache populated for the cache_hit case.
			cas := newTestCAS(t)
			ac, err := actioncache.New(t.Context(), filepath.Join(t.TempDir(), "ac"), cas)
			if err != nil {
				t.Fatalf("actioncache.New: %v", err)
			}
			actionDigest := putTrivialAction(t, cas)
			wantStdout := "lazy-stdout-bytes"
			wantStderr := "lazy-stderr-bytes"
			wantFile := "lazy-file-bytes"
			ar := &repb.ActionResult{
				StdoutDigest: putBlob(t, cas, []byte(wantStdout)),
				StderrDigest: putBlob(t, cas, []byte(wantStderr)),
				OutputFiles: []*repb.OutputFile{
					{Path: "out.txt", Digest: putBlob(t, cas, []byte(wantFile))},
				},
			}
			exec := newControlledExecutor()
			switch {
			case tc.cacheHit:
				if err := ac.Put(digest.SHA256, actionDigest, ar); err != nil {
					t.Fatalf("ActionCache.Put: %v", err)
				}
			case tc.timedOut:
				exec.releaseErr(&model.TimeoutError{Result: ar, Timeout: time.Second})
			default:
				exec.releaseOnce(ar)
			}
			svc := newTestService(t, exec, ac, cas)

			// Execute the action requesting all outputs inline.
			execStream := newFakeOpStream(t.Context())
			if err := svc.Execute(&repb.ExecuteRequest{
				ActionDigest:      actionDigest.Proto(),
				InlineStdout:      true,
				InlineStderr:      true,
				InlineOutputFiles: []string{"out.txt"},
			}, execStream); err != nil {
				t.Fatalf("Execute: %v", err)
			}
			ops := receivedOps(execStream)
			if len(ops) == 0 {
				t.Fatal("Execute sent no operations")
			}
			finalOp := ops[len(ops)-1]
			opName := finalOp.GetName()

			checkInlined := func(label string, op *longrunningpb.Operation) {
				t.Helper()
				res := unwrapResponse(t, op).GetResult()
				if got := string(res.GetStdoutRaw()); got != wantStdout {
					t.Errorf("%s: StdoutRaw = %q, want %q", label, got, wantStdout)
				}
				if got := string(res.GetStderrRaw()); got != wantStderr {
					t.Errorf("%s: StderrRaw = %q, want %q", label, got, wantStderr)
				}
				if len(res.GetOutputFiles()) != 1 || string(res.GetOutputFiles()[0].GetContents()) != wantFile {
					t.Errorf("%s: OutputFiles = %v, want out.txt=%q", label, res.GetOutputFiles(), wantFile)
				}
			}

			// Verify Execute received the inlined outputs.
			checkInlined("Execute", finalOp)

			// Verify the retained opTracker stores a digest-only Operation.
			tr, ok := svc.trackers.get(opName)
			if !ok {
				t.Fatalf("tracker %q not retained", opName)
			}
			checkStoredDigestOnly := func(when string) {
				t.Helper()
				storedOp, done, _, _ := tr.snapshot()
				if !done {
					t.Fatalf("%s: stored op is not done", when)
				}
				storedRes := unwrapResponse(t, storedOp).GetResult()
				if got := len(storedRes.GetStdoutRaw()); got != 0 {
					t.Errorf("%s: retained tracker holds %d bytes of StdoutRaw, want 0", when, got)
				}
				if got := len(storedRes.GetStderrRaw()); got != 0 {
					t.Errorf("%s: retained tracker holds %d bytes of StderrRaw, want 0", when, got)
				}
				if len(storedRes.GetOutputFiles()) != 1 || len(storedRes.GetOutputFiles()[0].GetContents()) != 0 {
					t.Errorf("%s: retained tracker holds inline output file bytes: %v", when, storedRes.GetOutputFiles())
				}
			}
			checkStoredDigestOnly("after Execute")

			// Verify WaitExecution still returns inlined outputs lazily.
			waitStream := newFakeOpStream(t.Context())
			if err := svc.WaitExecution(&repb.WaitExecutionRequest{Name: opName}, waitStream); err != nil {
				t.Fatalf("WaitExecution: %v", err)
			}
			waitOps := receivedOps(waitStream)
			if len(waitOps) == 0 {
				t.Fatal("WaitExecution sent no operations")
			}
			checkInlined("WaitExecution", waitOps[len(waitOps)-1])

			// Verify GetOperation still returns inlined outputs lazily.
			gotOp, err := svc.GetOperation(t.Context(), &longrunningpb.GetOperationRequest{Name: opName})
			if err != nil {
				t.Fatalf("GetOperation: %v", err)
			}
			checkInlined("GetOperation", gotOp)

			// Verify reading via WaitExecution and GetOperation did not mutate
			// the retained digest-only Operation.
			checkStoredDigestOnly("after WaitExecution and GetOperation")
		})
	}
}

// TestExecuteDoesNotCacheTimeout checks that the action cache gets the result
// of an action that completed, but not the partial result of an action that
// exceeded its timeout.
func TestExecuteDoesNotCacheTimeout(t *testing.T) {
	for _, tc := range []struct {
		name       string
		result     execResult
		wantCached bool
	}{
		{
			name:       "completed",
			result:     execResult{ar: &repb.ActionResult{}},
			wantCached: true,
		},
		{
			// The partial result exits 0, so only the timeout keeps it out
			// of the cache.
			name: "timed_out",
			result: execResult{err: &model.TimeoutError{
				Result:  &repb.ActionResult{ExitCode: 0},
				Timeout: time.Second,
			}},
			wantCached: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Create a service with an action cache, whose executor returns
			// tc.result.
			cas := newTestCAS(t)
			ac, err := actioncache.New(t.Context(), filepath.Join(t.TempDir(), "ac"), cas)
			if err != nil {
				t.Fatalf("actioncache.New: %v", err)
			}
			exec := newControlledExecutor()
			exec.releases <- tc.result
			svc := newTestService(t, exec, ac, cas)

			// Execute the action.
			actionDigest := putTrivialAction(t, cas)
			if err := svc.Execute(&repb.ExecuteRequest{ActionDigest: actionDigest.Proto()}, newFakeOpStream(t.Context())); err != nil {
				t.Fatalf("Execute: %v", err)
			}

			// Check whether the action cache has a result for it.
			ar, err := ac.Get(digest.SHA256, actionDigest)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("ActionCache.Get: %v", err)
			}
			if got, want := ar != nil, tc.wantCached; got != want {
				t.Errorf("cached = %t, want %t", got, want)
			}
		})
	}
}

// TestWaitExecutionUnknownReturnsNotFound checks that WaitExecution reports
// NotFound for an operation name that the service doesn't know, which tells
// the client to start over with Execute.
func TestWaitExecutionUnknownReturnsNotFound(t *testing.T) {
	// Start a service that knows no operations.
	client, _ := startTestService(t, newControlledExecutor())

	// Wait for an unknown operation and check the error.
	stream, err := client.WaitExecution(t.Context(), &repb.WaitExecutionRequest{
		Name: "operations/does-not-exist",
	})
	if err != nil {
		t.Fatalf("WaitExecution: %v", err)
	}
	_, err = stream.Recv()
	if got, want := status.Code(err), codes.NotFound; got != want {
		t.Errorf("Recv: code = %v, want %v (err = %v)", got, want, err)
	}
}

// TestWaitExecutionConcurrent checks that a WaitExecution stream that attaches
// while the Execute stream is still open receives the same result.
func TestWaitExecutionConcurrent(t *testing.T) {
	// Start an operation whose action blocks in the executor, and read its
	// name from the first message.
	exec := newControlledExecutor()
	client, cas := startTestService(t, exec)
	actionDigest := putTrivialAction(t, cas)
	stream1, err := client.Execute(t.Context(), &repb.ExecuteRequest{
		ActionDigest:    actionDigest.Proto(),
		SkipCacheLookup: true,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	op, err := stream1.Recv()
	if err != nil {
		t.Fatalf("first Recv: %v", err)
	}

	// Attach a second stream, and wait until it has received the unfinished
	// operation.
	stream2, err := client.WaitExecution(t.Context(), &repb.WaitExecutionRequest{Name: op.GetName()})
	if err != nil {
		t.Fatalf("WaitExecution: %v", err)
	}
	if op, err := stream2.Recv(); err != nil {
		t.Fatalf("first WaitExecution Recv: %v", err)
	} else if op.GetDone() {
		t.Fatal("WaitExecution's first message is done, want the running operation")
	}

	// Let the action finish, and check that both streams deliver its result.
	exec.releaseOnce(&repb.ActionResult{ExitCode: 7})
	for i, stream := range []opStream{stream1, stream2} {
		if got, want := unwrapResponse(t, drainToDone(t, stream)).GetResult().GetExitCode(), int32(7); got != want {
			t.Errorf("stream %d: ExitCode = %d, want %d", i+1, got, want)
		}
	}
}

// TestGetOperationUnknownReturnsNotFound checks that the server serves
// GetOperation and that it reports NotFound for an operation name that the
// service doesn't know.
func TestGetOperationUnknownReturnsNotFound(t *testing.T) {
	// Start a service that knows no operations.
	conn, _ := startTestConn(t, newControlledExecutor())
	ops := longrunningpb.NewOperationsClient(conn)

	// Get an unknown operation and check the error.
	_, err := ops.GetOperation(t.Context(), &longrunningpb.GetOperationRequest{
		Name: "operations/does-not-exist",
	})
	if got, want := status.Code(err), codes.NotFound; got != want {
		t.Errorf("GetOperation: code = %v, want %v (err = %v)", got, want, err)
	}
}

// TestGetOperationReturnsLatestSnapshot checks that GetOperation returns an
// unfinished Operation while the action runs, and the finished Operation with
// the ExecuteResponse once it completed.
func TestGetOperationReturnsLatestSnapshot(t *testing.T) {
	// Start an operation whose action blocks in the executor, and read its
	// name from the first message.
	exec := newControlledExecutor()
	conn, cas := startTestConn(t, exec)
	actionDigest := putTrivialAction(t, cas)
	execClient := repb.NewExecutionClient(conn)
	ops := longrunningpb.NewOperationsClient(conn)
	stream, err := execClient.Execute(t.Context(), &repb.ExecuteRequest{
		ActionDigest:    actionDigest.Proto(),
		SkipCacheLookup: true,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	op, err := stream.Recv()
	if err != nil {
		t.Fatalf("first Recv: %v", err)
	}
	opName := op.GetName()

	// Check that GetOperation reports the running operation as unfinished.
	got, err := ops.GetOperation(t.Context(), &longrunningpb.GetOperationRequest{Name: opName})
	if err != nil {
		t.Fatalf("GetOperation while running: %v", err)
	}
	if got, want := got.GetName(), opName; got != want {
		t.Errorf("GetOperation while running: name = %q, want %q", got, want)
	}
	if got, want := got.GetDone(), false; got != want {
		t.Errorf("GetOperation while running: Done = %t, want %t", got, want)
	}

	// Let the action finish, and check that GetOperation reports its result.
	exec.releaseOnce(&repb.ActionResult{ExitCode: 9})
	drainToDone(t, stream)
	got, err = ops.GetOperation(t.Context(), &longrunningpb.GetOperationRequest{Name: opName})
	if err != nil {
		t.Fatalf("GetOperation after completion: %v", err)
	}
	if got, want := got.GetDone(), true; got != want {
		t.Errorf("GetOperation after completion: Done = %t, want %t", got, want)
	}
	if got, want := unwrapResponse(t, got).GetResult().GetExitCode(), int32(9); got != want {
		t.Errorf("ExitCode = %d, want %d", got, want)
	}
}

// TestGetOperationReportsFailure checks that GetOperation returns the final
// message of a failed operation that its Execute stream ended with.
func TestGetOperationReportsFailure(t *testing.T) {
	// Run an operation whose executor fails, and take the stream's last
	// message.
	exec := newControlledExecutor()
	exec.releaseErr(errors.New("executor failed"))
	cas := newTestCAS(t)
	svc := newTestService(t, exec, nil, cas)
	stream := newFakeOpStream(t.Context())
	if err := svc.Execute(&repb.ExecuteRequest{ActionDigest: putTrivialAction(t, cas).Proto()}, stream); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var final *longrunningpb.Operation
	for len(stream.ops) > 0 {
		final = <-stream.ops
	}
	if got, want := executeStatus(t, final).Code(), codes.Internal; got != want {
		t.Fatalf("stream: ExecuteResponse.status code = %v, want %v", got, want)
	}

	// Check that GetOperation reports the same message.
	op, err := svc.GetOperation(t.Context(), &longrunningpb.GetOperationRequest{Name: final.GetName()})
	if err != nil {
		t.Fatalf("GetOperation: %v", err)
	}
	if !proto.Equal(op, final) {
		t.Errorf("GetOperation = %v, want the stream's last message %v", op, final)
	}
	if got, want := stageOf(t, op), repb.ExecutionStage_COMPLETED; got != want {
		t.Errorf("stage = %v, want %v", got, want)
	}
	if op.GetError() != nil {
		t.Errorf("Operation.error = %v, want none", op.GetError())
	}
}

// TestWaitExecutionAfterFailure checks that the Execute stream of a failed
// operation, and a later WaitExecution stream, end without an error after a
// final message whose ExecuteResponse carries the error.
func TestWaitExecutionAfterFailure(t *testing.T) {
	// Run an operation whose executor fails.
	exec := newControlledExecutor()
	exec.releaseErr(errors.New("executor failed"))
	client, cas := startTestService(t, exec)
	stream, err := client.Execute(t.Context(), &repb.ExecuteRequest{
		ActionDigest:    putTrivialAction(t, cas).Proto(),
		SkipCacheLookup: true,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	// Check how the Execute stream ends, then reconnect with WaitExecution
	// and check how that stream ends.
	final := drainToDone(t, stream)
	waitStream, err := client.WaitExecution(t.Context(), &repb.WaitExecutionRequest{Name: final.GetName()})
	if err != nil {
		t.Fatalf("WaitExecution: %v", err)
	}
	for _, tc := range []struct {
		name   string
		stream opStream
		final  *longrunningpb.Operation
	}{
		{name: "execute", stream: stream, final: final},
		{name: "wait_execution", stream: waitStream, final: drainToDone(t, waitStream)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := executeStatus(t, tc.final)
			if got, want := st.Code(), codes.Internal; got != want {
				t.Errorf("ExecuteResponse.status code = %v, want %v", got, want)
			}
			if got, want := st.Message(), "executor failed"; !strings.Contains(got, want) {
				t.Errorf("ExecuteResponse.status message = %q, want it to contain %q", got, want)
			}
			if _, err := tc.stream.Recv(); !errors.Is(err, io.EOF) {
				t.Errorf("Recv after the done Operation: err = %v, want %v", err, io.EOF)
			}
		})
	}
}

// TestShutdownFailsQueuedOperations checks that canceling the service's
// context fails a queued operation with UNAVAILABLE, while an operation that
// holds an execution slot runs to completion.
func TestShutdownFailsQueuedOperations(t *testing.T) {
	// Create a CAS that holds two actions that don't merge.
	cas := newTestCAS(t)
	runningAction := putTrivialAction(t, cas, "running")
	queuedAction := putTrivialAction(t, cas, "queued")
	synctest.Test(t, func(t *testing.T) {
		// Create a service with a single execution slot, whose executor
		// blocks until released.
		workCtx, shutdown := context.WithCancel(t.Context())
		exec := newControlledExecutor()
		svc, err := NewService(workCtx, exec, nil, cas, server.Config{}, ServiceOptions{})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		svc.sem = semaphore.NewWeighted(1)

		// Start an operation that takes the slot, then one that waits for
		// it.
		runningStream, queuedStream := newFakeOpStream(t.Context()), newFakeOpStream(t.Context())
		runningErr, queuedErr := make(chan error, 1), make(chan error, 1)
		go func() {
			runningErr <- svc.Execute(&repb.ExecuteRequest{ActionDigest: runningAction.Proto()}, runningStream)
		}()
		synctest.Wait()
		go func() {
			queuedErr <- svc.Execute(&repb.ExecuteRequest{ActionDigest: queuedAction.Proto()}, queuedStream)
		}()
		synctest.Wait()

		// Shut down, and check that the waiting operation fails.
		shutdown()
		if err := <-queuedErr; err != nil {
			t.Fatalf("waiting operation: %v", err)
		}
		var queuedFinal *longrunningpb.Operation
		for len(queuedStream.ops) > 0 {
			queuedFinal = <-queuedStream.ops
		}
		if got, want := executeStatus(t, queuedFinal).Code(), codes.Unavailable; got != want {
			t.Errorf("waiting operation: ExecuteResponse.status code = %v, want %v", got, want)
		}

		// Let the action that holds the slot finish, and check that its
		// operation completes with the action's result.
		exec.releaseOnce(&repb.ActionResult{ExitCode: 5})
		if err := <-runningErr; err != nil {
			t.Fatalf("running operation: %v", err)
		}
		var final *longrunningpb.Operation
		for len(runningStream.ops) > 0 {
			final = <-runningStream.ops
		}
		if got, want := unwrapResponse(t, final).GetResult().GetExitCode(), int32(5); got != want {
			t.Errorf("running operation: ExitCode = %d, want %d", got, want)
		}
	})
}

// TestWaitWaitsForRunningOperations checks that after the service's context
// is canceled, Wait returns only once a running operation whose client went
// away has finished, while a queued operation fails right away.
func TestWaitWaitsForRunningOperations(t *testing.T) {
	// Create a CAS that holds two actions that don't merge.
	cas := newTestCAS(t)
	runningAction := putTrivialAction(t, cas, "running")
	queuedAction := putTrivialAction(t, cas, "queued")
	synctest.Test(t, func(t *testing.T) {
		// Create a service with a single execution slot, whose executor
		// blocks until released.
		workCtx, shutdown := context.WithCancel(t.Context())
		exec := newControlledExecutor()
		svc, err := NewService(workCtx, exec, nil, cas, server.Config{}, ServiceOptions{})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		svc.sem = semaphore.NewWeighted(1)

		// Start an operation that takes the slot and whose client goes away,
		// then one that waits for the slot.
		clientCtx, disconnect := context.WithCancel(t.Context())
		runningErr := make(chan error, 1)
		go func() {
			runningErr <- svc.Execute(&repb.ExecuteRequest{ActionDigest: runningAction.Proto()}, newFakeOpStream(clientCtx))
		}()
		synctest.Wait()
		disconnect()
		if got, want := status.Code(<-runningErr), codes.Canceled; got != want {
			t.Fatalf("Execute of the running operation: code = %v, want %v", got, want)
		}
		queuedErr := make(chan error, 1)
		go func() {
			queuedErr <- svc.Execute(&repb.ExecuteRequest{ActionDigest: queuedAction.Proto()}, newFakeOpStream(t.Context()))
		}()
		synctest.Wait()

		// Shut down and wait, and check that the waiting operation finished
		// while Wait still waits for the running one.
		shutdown()
		waited := make(chan struct{})
		go func() {
			svc.Wait()
			close(waited)
		}()
		synctest.Wait()
		if err := <-queuedErr; err != nil {
			t.Errorf("Execute of the waiting operation: %v", err)
		}
		select {
		case <-waited:
			t.Fatal("Wait returned while an action was running")
		default:
		}

		// Let the running action finish, and check that Wait returns.
		exec.releaseOnce(&repb.ActionResult{})
		<-waited
	})
}

// TestExecuteOutputShapeViolationIsFailedPrecondition checks that an executor
// error wrapping a *model.OutputShapeViolationError completes the operation
// with a FailedPrecondition status whose message names every output and whose
// PreconditionFailure detail lists every violation.
func TestExecuteOutputShapeViolationIsFailedPrecondition(t *testing.T) {
	// Run an operation whose executor reports two violations.
	violations := []*errpb.PreconditionFailure_Violation{
		{Type: "INVALID_ARGUMENT", Subject: "a", Description: `output "a" is a directory`},
		{Type: "INVALID_ARGUMENT", Subject: "b", Description: `output "b" is a file`},
	}
	exec := newControlledExecutor()
	exec.releaseErr(fmt.Errorf("failed to upload outputs: %w", &model.OutputShapeViolationError{Violations: violations}))
	client, cas := startTestService(t, exec)
	stream, err := client.Execute(t.Context(), &repb.ExecuteRequest{
		ActionDigest:    putTrivialAction(t, cas).Proto(),
		SkipCacheLookup: true,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	// Check the status of the ExecuteResponse.
	st := executeStatus(t, drainToDone(t, stream))
	if got, want := st.Code(), codes.FailedPrecondition; got != want {
		t.Fatalf("ExecuteResponse.status code = %v, want %v (%v)", got, want, st)
	}
	for _, v := range violations {
		if got, want := st.Message(), v.Description; !strings.Contains(got, want) {
			t.Errorf("ExecuteResponse.status message = %q, want it to contain %q", got, want)
		}
	}
	var got []*errpb.PreconditionFailure_Violation
	for _, d := range st.Details() {
		if pf, ok := d.(*errpb.PreconditionFailure); ok {
			got = append(got, pf.GetViolations()...)
		}
	}
	if !slices.EqualFunc(got, violations, func(a, b *errpb.PreconditionFailure_Violation) bool { return proto.Equal(a, b) }) {
		t.Errorf("violations = %v, want %v", got, violations)
	}
}

// TestExecuteInvalidInputDirectoryBlob checks that malformed input directories
// fail with INVALID_ARGUMENT naming the path while CAS read errors stay INTERNAL.
func TestExecuteInvalidInputDirectoryBlob(t *testing.T) {
	for _, tc := range []struct {
		name string
		// src stores the blob that the input root lists as directory "src"
		// and returns its digest.
		src      func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.Digest
		wantCode codes.Code
		wantMsgs []string
	}{
		{
			name: "not_a_directory",
			src: func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.Digest {
				// A file whose first byte, 'n', is a field tag with the
				// undefined wire type 6, so it never parses.
				return putBlob(t, cas, []byte("not a Directory"))
			},
			wantCode: codes.InvalidArgument,
			wantMsgs: []string{`directory "src": blob `, "is not a valid Directory message"},
		},
		{
			name: "file_without_digest",
			src: func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.Digest {
				b, err := proto.Marshal(&repb.Directory{Files: []*repb.FileNode{{Name: "f"}}})
				if err != nil {
					t.Fatalf("proto.Marshal: %v", err)
				}
				return putBlob(t, cas, b)
			},
			wantCode: codes.InvalidArgument,
			wantMsgs: []string{`directory "src": blob `, `FileNode "f" has no digest`},
		},
		{
			name: "file_with_malformed_digest",
			src: func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.Digest {
				b, err := proto.Marshal(&repb.Directory{Files: []*repb.FileNode{{Name: "f", Digest: &repb.Digest{Hash: "abc", SizeBytes: 3}}}})
				if err != nil {
					t.Fatalf("proto.Marshal: %v", err)
				}
				return putBlob(t, cas, b)
			},
			wantCode: codes.InvalidArgument,
			wantMsgs: []string{`directory "src": blob `, `FileNode "f" has an invalid digest`},
		},
		{
			name: "directory_with_malformed_digest",
			src: func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.Digest {
				b, err := proto.Marshal(&repb.Directory{Directories: []*repb.DirectoryNode{{Name: "d", Digest: &repb.Digest{Hash: digest.SHA256.Empty().Hash, SizeBytes: -1}}}})
				if err != nil {
					t.Fatalf("proto.Marshal: %v", err)
				}
				return putBlob(t, cas, b)
			},
			wantCode: codes.InvalidArgument,
			wantMsgs: []string{`directory "src": blob `, `DirectoryNode "d" has an invalid digest`},
		},
		{
			name: "unreadable",
			src: func(t *testing.T, cas *blobstore.ContentAddressableStorage) *repb.Digest {
				// A directory where the CAS expects the blob's file makes
				// reading it fail with an I/O error.
				d := digest.SHA256.FromBytes([]byte("unreadable"))
				if err := os.MkdirAll(cas.Path(digest.SHA256, d), 0o755); err != nil {
					t.Fatalf("os.MkdirAll: %v", err)
				}
				return d.Proto()
			},
			wantCode: codes.Internal,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Store an action whose input root lists the blob as directory
			// src.
			client, cas := startTestService(t, &recordingExecutor{})
			put := func(m proto.Message) *repb.Digest {
				t.Helper()
				b, err := proto.Marshal(m)
				if err != nil {
					t.Fatalf("proto.Marshal: %v", err)
				}
				return putBlob(t, cas, b)
			}
			action := put(&repb.Action{
				CommandDigest:   put(&repb.Command{Arguments: []string{"/bin/true"}}),
				InputRootDigest: put(&repb.Directory{Directories: []*repb.DirectoryNode{{Name: "src", Digest: tc.src(t, cas)}}}),
			})

			// Run the action, and check the status of the ExecuteResponse.
			stream, err := client.Execute(t.Context(), &repb.ExecuteRequest{ActionDigest: action})
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			st := executeStatus(t, drainToDone(t, stream))
			if got, want := st.Code(), tc.wantCode; got != want {
				t.Fatalf("ExecuteResponse.status code = %v, want %v (%v)", got, want, st)
			}
			for _, want := range tc.wantMsgs {
				if got := st.Message(); !strings.Contains(got, want) {
					t.Errorf("ExecuteResponse.status message = %q, want it to contain %q", got, want)
				}
			}
		})
	}
}

// TestExecuteInvalidActionOrCommandBlob checks that malformed Action/Command
// blobs, missing command_digest, or empty args fail with INVALID_ARGUMENT.
func TestExecuteInvalidActionOrCommandBlob(t *testing.T) {
	// notAMessage never parses: its first byte, 'n', is a field tag with the
	// undefined wire type 6.
	notAMessage := []byte("not a message")
	bad := digest.SHA256.FromBytes(notAMessage)

	// stored holds the digests of the blobs that an Action can reference: a
	// valid Command and input root, notAMessage, and a blob that can't be
	// read.
	type stored struct {
		cmd, root, bad, unreadable *repb.Digest
	}
	for _, tc := range []struct {
		name string
		// action returns the digest of the Action to run, storing it with
		// put if it is a message.
		action   func(put func(proto.Message) *repb.Digest, s stored) *repb.Digest
		wantCode codes.Code
		wantMsgs []string
	}{
		{
			name:     "action_not_an_action",
			action:   func(_ func(proto.Message) *repb.Digest, s stored) *repb.Digest { return s.bad },
			wantCode: codes.InvalidArgument,
			wantMsgs: []string{"blob " + bad.String() + " is not a valid Action message"},
		},
		{
			name: "command_not_a_command",
			action: func(put func(proto.Message) *repb.Digest, s stored) *repb.Digest {
				return put(&repb.Action{CommandDigest: s.bad, InputRootDigest: s.root})
			},
			wantCode: codes.InvalidArgument,
			wantMsgs: []string{"blob " + bad.String() + " is not a valid Command message"},
		},
		{
			name: "no_command_digest",
			action: func(put func(proto.Message) *repb.Digest, s stored) *repb.Digest {
				return put(&repb.Action{InputRootDigest: s.root})
			},
			wantCode: codes.InvalidArgument,
			wantMsgs: []string{"invalid command_digest"},
		},
		{
			name: "no_arguments",
			action: func(put func(proto.Message) *repb.Digest, s stored) *repb.Digest {
				return put(&repb.Action{CommandDigest: put(&repb.Command{}), InputRootDigest: s.root})
			},
			wantCode: codes.InvalidArgument,
			wantMsgs: []string{"command has no arguments"},
		},
		{
			name:     "action_unreadable",
			action:   func(_ func(proto.Message) *repb.Digest, s stored) *repb.Digest { return s.unreadable },
			wantCode: codes.Internal,
		},
		{
			name: "command_unreadable",
			action: func(put func(proto.Message) *repb.Digest, s stored) *repb.Digest {
				return put(&repb.Action{CommandDigest: s.unreadable, InputRootDigest: s.root})
			},
			wantCode: codes.Internal,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Store the blobs that the Action can reference, and the Action.
			// A directory where the CAS expects a blob's file makes reading
			// the blob fail with an I/O error.
			client, cas := startTestService(t, &recordingExecutor{})
			put := func(m proto.Message) *repb.Digest {
				t.Helper()
				b, err := proto.Marshal(m)
				if err != nil {
					t.Fatalf("proto.Marshal: %v", err)
				}
				return putBlob(t, cas, b)
			}
			s := stored{
				cmd:  put(&repb.Command{Arguments: []string{"/bin/true"}}),
				root: put(&repb.Directory{}),
				bad:  putBlob(t, cas, notAMessage),
			}
			unreadable := digest.SHA256.FromBytes([]byte("unreadable"))
			if err := os.MkdirAll(cas.Path(digest.SHA256, unreadable), 0o755); err != nil {
				t.Fatalf("os.MkdirAll: %v", err)
			}
			s.unreadable = unreadable.Proto()
			action := tc.action(put, s)

			// Run the action, and check the status of the ExecuteResponse.
			stream, err := client.Execute(t.Context(), &repb.ExecuteRequest{ActionDigest: action})
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			st := executeStatus(t, drainToDone(t, stream))
			if got, want := st.Code(), tc.wantCode; got != want {
				t.Fatalf("ExecuteResponse.status code = %v, want %v (%v)", got, want, st)
			}
			for _, want := range tc.wantMsgs {
				if got := st.Message(); !strings.Contains(got, want) {
					t.Errorf("ExecuteResponse.status message = %q, want it to contain %q", got, want)
				}
			}
		})
	}
}

// TestExecuteInvalidInputDirectoryNamesPath checks that an action with an
// invalid directory in its input tree fails with INVALID_ARGUMENT, and that
// the status message names the directory's path.
func TestExecuteInvalidInputDirectoryNamesPath(t *testing.T) {
	// Store an action whose input directory src has a symlink with an
	// absolute target, which Kajiya rejects.
	client, cas := startTestService(t, &recordingExecutor{})
	put := func(m proto.Message) *repb.Digest {
		t.Helper()
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatalf("proto.Marshal: %v", err)
		}
		return putBlob(t, cas, b)
	}
	src := put(&repb.Directory{Symlinks: []*repb.SymlinkNode{{Name: "link", Target: "/etc/passwd"}}})
	action := put(&repb.Action{
		CommandDigest:   put(&repb.Command{Arguments: []string{"/bin/true"}}),
		InputRootDigest: put(&repb.Directory{Directories: []*repb.DirectoryNode{{Name: "src", Digest: src}}}),
	})

	// Run the action, and check the status of the ExecuteResponse.
	stream, err := client.Execute(t.Context(), &repb.ExecuteRequest{ActionDigest: action})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	st := executeStatus(t, drainToDone(t, stream))
	if got, want := st.Code(), codes.InvalidArgument; got != want {
		t.Fatalf("ExecuteResponse.status code = %v, want %v (%v)", got, want, st)
	}
	if got, want := st.Message(), `directory "src"`; !strings.Contains(got, want) {
		t.Errorf("ExecuteResponse.status message = %q, want it to contain %q", got, want)
	}
}

// TestFinishedOperationExpires checks that WaitExecution and GetOperation find
// a finished operation until completedOpTTL after it finished, and report
// NotFound afterwards.
func TestFinishedOperationExpires(t *testing.T) {
	// Create a CAS that holds the action.
	cas := newTestCAS(t)
	actionDigest := putTrivialAction(t, cas)
	synctest.Test(t, func(t *testing.T) {
		// Run an operation to completion and wait for its worker to exit.
		svc := newTestService(t, &recordingExecutor{}, nil, cas)
		stream := newFakeOpStream(t.Context())
		if err := svc.Execute(&repb.ExecuteRequest{ActionDigest: actionDigest.Proto()}, stream); err != nil {
			t.Fatalf("Execute: %v", err)
		}
		name := (<-stream.ops).GetName()
		synctest.Wait()

		// Check that the operation is still found just before completedOpTTL
		// has passed.
		time.Sleep(completedOpTTL - time.Nanosecond)
		synctest.Wait()
		if _, err := svc.GetOperation(t.Context(), &longrunningpb.GetOperationRequest{Name: name}); err != nil {
			t.Fatalf("GetOperation before expiry: %v", err)
		}

		// Check that it is gone once completedOpTTL has passed.
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		_, err := svc.GetOperation(t.Context(), &longrunningpb.GetOperationRequest{Name: name})
		if got, want := status.Code(err), codes.NotFound; got != want {
			t.Errorf("GetOperation after expiry: code = %v, want %v (err = %v)", got, want, err)
		}
		err = svc.WaitExecution(&repb.WaitExecutionRequest{Name: name}, newFakeOpStream(t.Context()))
		if got, want := status.Code(err), codes.NotFound; got != want {
			t.Errorf("WaitExecution after expiry: code = %v, want %v (err = %v)", got, want, err)
		}
	})
}

// workerMetadata returns execution metadata whose worker ran for d.
func workerMetadata(d time.Duration) *repb.ExecutedActionMetadata {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return &repb.ExecutedActionMetadata{
		WorkerStartTimestamp:     timestamppb.New(start),
		WorkerCompletedTimestamp: timestamppb.New(start.Add(d)),
	}
}

// TestSimulateCacheHitWaits checks that simulateCacheHit waits for the recorded
// duration, refreshes timestamps without mutating input, and skips <=0 durations.
func TestSimulateCacheHitWaits(t *testing.T) {
	for _, tc := range []struct {
		name string
		md   *repb.ExecutedActionMetadata
		want time.Duration
	}{
		{name: "worker_duration", md: workerMetadata(time.Minute), want: time.Minute},
		{name: "no_metadata", md: nil, want: 0},
		{name: "no_timestamps", md: &repb.ExecutedActionMetadata{}, want: 0},
		{name: "zero_duration", md: func() *repb.ExecutedActionMetadata {
			md := workerMetadata(0)
			md.ExecutionStartTimestamp = md.WorkerStartTimestamp
			return md
		}(), want: 0},
		{name: "negative_duration", md: workerMetadata(-time.Second), want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &Service{sem: semaphore.NewWeighted(1)}
				in := &repb.ActionResult{ExecutionMetadata: tc.md}
				if in.ExecutionMetadata != nil {
					in.ExecutionMetadata.Worker = "cached-worker"
				}
				origStart := in.GetExecutionMetadata().GetWorkerStartTimestamp().AsTime()
				start := time.Now()
				startedCalled := false
				out, err := s.simulateCacheHit(t.Context(), in, start, func() { startedCalled = true })
				if err != nil {
					t.Fatalf("simulateCacheHit: %v", err)
				}
				if got, want := time.Since(start), tc.want; got != want {
					t.Errorf("simulateCacheHit took %v, want %v", got, want)
				}
				if !startedCalled {
					t.Error("started callback was not called")
				}
				gotMD := out.GetExecutionMetadata()
				if got := gotMD.GetQueuedTimestamp().AsTime(); !got.Equal(start) {
					t.Errorf("QueuedTimestamp = %v, want %v", got, start)
				}
				if got := gotMD.GetWorkerStartTimestamp().AsTime(); !got.Equal(start) {
					t.Errorf("WorkerStartTimestamp = %v, want %v", got, start)
				}
				if got, want := gotMD.GetWorkerCompletedTimestamp().AsTime(), start.Add(tc.want); !got.Equal(want) {
					t.Errorf("WorkerCompletedTimestamp = %v, want %v", got, want)
				}
				if tc.want == 0 && gotMD.GetExecutionStartTimestamp() != nil {
					t.Errorf("ExecutionStartTimestamp = %v, want nil when worker duration <= 0", gotMD.GetExecutionStartTimestamp())
				}
				if tc.md != nil && gotMD.GetWorker() != "cached-worker" {
					t.Errorf("Worker = %q, want %q", gotMD.GetWorker(), "cached-worker")
				}
				if tc.md != nil && !in.GetExecutionMetadata().GetWorkerStartTimestamp().AsTime().Equal(origStart) {
					t.Error("simulateCacheHit mutated input ActionResult")
				}
			})
		})
	}
}

// TestSimulateCacheHitHoldsSlot checks that simulateCacheHit waits for an
// execution slot, calls started only after acquiring it, and releases it after.
func TestSimulateCacheHitHoldsSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Take the only execution slot, and start simulating a hit of a
		// minute-long execution.
		s := &Service{sem: semaphore.NewWeighted(1)}
		if err := s.sem.Acquire(t.Context(), 1); err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		start := time.Now()
		var started atomic.Bool
		type simResult struct {
			ar  *repb.ActionResult
			err error
		}
		resc := make(chan simResult, 1)
		go func() {
			ar, err := s.simulateCacheHit(t.Context(), &repb.ActionResult{ExecutionMetadata: workerMetadata(time.Minute)}, start, func() {
				started.Store(true)
			})
			resc <- simResult{ar: ar, err: err}
		}()

		// Check that started has not run while blocked on the slot.
		synctest.Wait()
		if started.Load() {
			t.Fatal("started called before execution slot was acquired")
		}

		// Free the slot a second later, and check that the simulation takes
		// it and invokes started.
		time.Sleep(time.Second)
		s.sem.Release(1)
		synctest.Wait()
		if !started.Load() {
			t.Fatal("started not called after execution slot was acquired")
		}
		if s.sem.TryAcquire(1) {
			t.Fatal("execution slot is free during the simulated execution")
		}

		// Check that the simulation ends a minute after it took the slot,
		// refreshes timestamps, and frees the slot.
		res := <-resc
		if res.err != nil {
			t.Fatalf("simulateCacheHit: %v", res.err)
		}
		if got, want := time.Since(start), time.Second+time.Minute; got != want {
			t.Errorf("simulateCacheHit took %v, want %v", got, want)
		}
		md := res.ar.GetExecutionMetadata()
		if got, want := md.GetQueuedTimestamp().AsTime(), start; !got.Equal(want) {
			t.Errorf("QueuedTimestamp = %v, want %v", got, want)
		}
		if got, want := md.GetWorkerStartTimestamp().AsTime(), start.Add(time.Second); !got.Equal(want) {
			t.Errorf("WorkerStartTimestamp = %v, want %v", got, want)
		}
		if got, want := md.GetWorkerCompletedTimestamp().AsTime(), start.Add(time.Second+time.Minute); !got.Equal(want) {
			t.Errorf("WorkerCompletedTimestamp = %v, want %v", got, want)
		}
		if !s.sem.TryAcquire(1) {
			t.Error("execution slot is taken after the simulated execution")
		}
	})
}

// TestSimulateCacheHitWhenContextDone checks that simulateCacheHit aborts
// promptly with UNAVAILABLE when ctx is canceled, whether waiting or running.
func TestSimulateCacheHitWhenContextDone(t *testing.T) {
	for _, tc := range []struct {
		name      string
		slotTaken bool
	}{
		{name: "waiting_for_slot", slotTaken: true},
		{name: "holding_slot", slotTaken: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Simulate a hit of a minute-long execution with a context
				// that ends after a second.
				s := &Service{sem: semaphore.NewWeighted(1)}
				if tc.slotTaken {
					if err := s.sem.Acquire(t.Context(), 1); err != nil {
						t.Fatalf("Acquire: %v", err)
					}
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				start := time.Now()
				_, err := s.simulateCacheHit(ctx, &repb.ActionResult{ExecutionMetadata: workerMetadata(time.Minute)}, start, nil)

				// Check that cancellation aborted immediately with UNAVAILABLE.
				if got, want := status.Code(err), codes.Unavailable; got != want {
					t.Errorf("simulateCacheHit = %v, want code %v", err, want)
				}
				if got, want := time.Since(start), time.Second; got != want {
					t.Errorf("simulateCacheHit took %v, want %v", got, want)
				}
				if !tc.slotTaken && !s.sem.TryAcquire(1) {
					t.Error("execution slot was not released after cancellation")
				}
			})
		})
	}
}

// TestExecuteSimulatesExecutionTime checks that Execute answers a cache hit
// at once and as cached, and with simulated execution time, after the worker
// duration that the cached result records and as not cached.
func TestExecuteSimulatesExecutionTime(t *testing.T) {
	for _, tc := range []struct {
		name       string
		simulate   bool
		wantTime   time.Duration
		wantCached bool
	}{
		{name: "simulated", simulate: true, wantTime: time.Minute, wantCached: false},
		{name: "not_simulated", simulate: false, wantTime: 0, wantCached: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Cache a result of a minute-long execution.
			cas := newTestCAS(t)
			ac, err := actioncache.New(t.Context(), filepath.Join(t.TempDir(), "ac"), cas)
			if err != nil {
				t.Fatalf("actioncache.New: %v", err)
			}
			actionDigest := putTrivialAction(t, cas)
			if err := ac.Put(digest.SHA256, actionDigest, &repb.ActionResult{ExecutionMetadata: workerMetadata(time.Minute)}); err != nil {
				t.Fatalf("ActionCache.Put: %v", err)
			}

			synctest.Test(t, func(t *testing.T) {
				// Execute the action.
				svc, err := NewService(t.Context(), &recordingExecutor{}, ac, cas, server.Config{}, ServiceOptions{SimulateExecutionTime: tc.simulate})
				if err != nil {
					t.Fatalf("NewService: %v", err)
				}
				stream := newFakeOpStream(t.Context())
				start := time.Now()
				if err := svc.Execute(&repb.ExecuteRequest{ActionDigest: actionDigest.Proto()}, stream); err != nil {
					t.Fatalf("Execute: %v", err)
				}

				// Check how long it took and how it reported the result.
				if got, want := time.Since(start), tc.wantTime; got != want {
					t.Errorf("Execute took %v, want %v", got, want)
				}
				var final *longrunningpb.Operation
				for len(stream.ops) > 0 {
					final = <-stream.ops
				}
				if got, want := unwrapResponse(t, final).GetCachedResult(), tc.wantCached; got != want {
					t.Errorf("CachedResult = %t, want %t", got, want)
				}
			})
		})
	}
}

// TestExecuteSimulatedHitMarksBlobsPresentWhenDone checks that, with virtual
// presence and simulated execution time, the blobs of a cached result become
// present for the invocation only once the simulated execution finishes.
func TestExecuteSimulatedHitMarksBlobsPresentWhenDone(t *testing.T) {
	// Cache the result of a minute-long execution whose stdout is in the CAS.
	cas := newTestCAS(t)
	ac, err := actioncache.New(t.Context(), filepath.Join(t.TempDir(), "ac"), cas)
	if err != nil {
		t.Fatalf("actioncache.New: %v", err)
	}
	actionDigest := putTrivialAction(t, cas)
	stdout := putBlob(t, cas, []byte("stdout"))
	if err := ac.Put(digest.SHA256, actionDigest, &repb.ActionResult{StdoutDigest: stdout, ExecutionMetadata: workerMetadata(time.Minute)}); err != nil {
		t.Fatalf("ActionCache.Put: %v", err)
	}
	d, err := digest.SHA256.FromProto(stdout)
	if err != nil {
		t.Fatalf("FromProto: %v", err)
	}
	bin, err := proto.Marshal(&repb.RequestMetadata{ToolInvocationId: "inv"})
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}

	synctest.Test(t, func(t *testing.T) {
		// Start executing the action in an invocation, on a service with
		// virtual presence that simulates execution time.
		vp := blobstore.NewVirtualPresence(t.Context(), false)
		svc, err := NewService(t.Context(), &recordingExecutor{}, ac, cas, server.Config{}, ServiceOptions{Presence: vp, SimulateExecutionTime: true})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		stream := newFakeOpStream(metadata.NewIncomingContext(t.Context(), metadata.Pairs(server.RequestMetadataKey, string(bin))))
		errc := make(chan error, 1)
		go func() {
			errc <- svc.Execute(&repb.ExecuteRequest{ActionDigest: actionDigest.Proto()}, stream)
		}()

		// Check that stdout isn't present during the simulated execution.
		time.Sleep(time.Second)
		synctest.Wait()
		if vp.Has("inv", "", digest.SHA256, d) {
			t.Error("stdout is present during the simulated execution")
		}

		// Check that it is present once Execute returns.
		if err := <-errc; err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if !vp.Has("inv", "", digest.SHA256, d) {
			t.Error("stdout isn't present after the simulated execution")
		}
	})
}

// TestShutdownCancelsSimulatedExecutions checks that canceling workRoot aborts
// both queued and running simulated cache hits promptly with UNAVAILABLE.
func TestShutdownCancelsSimulatedExecutions(t *testing.T) {
	// Cache the results of two minute-long executions of distinct actions.
	cas := newTestCAS(t)
	ac, err := actioncache.New(t.Context(), filepath.Join(t.TempDir(), "ac"), cas)
	if err != nil {
		t.Fatalf("actioncache.New: %v", err)
	}
	runningAction := putTrivialAction(t, cas, "running")
	queuedAction := putTrivialAction(t, cas, "queued")
	for _, d := range []digest.Digest{runningAction, queuedAction} {
		if err := ac.Put(digest.SHA256, d, &repb.ActionResult{ExitCode: 5, ExecutionMetadata: workerMetadata(time.Minute)}); err != nil {
			t.Fatalf("ActionCache.Put: %v", err)
		}
	}

	synctest.Test(t, func(t *testing.T) {
		// Create a service with a single execution slot that simulates
		// execution time.
		workCtx, shutdown := context.WithCancel(t.Context())
		svc, err := NewService(workCtx, &recordingExecutor{}, ac, cas, server.Config{}, ServiceOptions{SimulateExecutionTime: true})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		svc.sem = semaphore.NewWeighted(1)

		// Start a hit that takes the slot, then one that waits for it.
		start := time.Now()
		runningStream, queuedStream := newFakeOpStream(t.Context()), newFakeOpStream(t.Context())
		runningErr, queuedErr := make(chan error, 1), make(chan error, 1)
		go func() {
			runningErr <- svc.Execute(&repb.ExecuteRequest{ActionDigest: runningAction.Proto()}, runningStream)
		}()
		synctest.Wait()
		go func() {
			queuedErr <- svc.Execute(&repb.ExecuteRequest{ActionDigest: queuedAction.Proto()}, queuedStream)
		}()
		synctest.Wait()

		// Shut down and verify both operations abort immediately with UNAVAILABLE.
		shutdown()
		waited := make(chan struct{})
		go func() {
			svc.Wait()
			close(waited)
		}()
		for _, item := range []struct {
			name   string
			errc   chan error
			stream *fakeOpStream
		}{
			{name: "waiting_hit", errc: queuedErr, stream: queuedStream},
			{name: "running_hit", errc: runningErr, stream: runningStream},
		} {
			if err := <-item.errc; err != nil {
				t.Fatalf("%s: %v", item.name, err)
			}
			var final *longrunningpb.Operation
			for len(item.stream.ops) > 0 {
				final = <-item.stream.ops
			}
			if got, want := executeStatus(t, final).Code(), codes.Unavailable; got != want {
				t.Errorf("%s: ExecuteResponse.status code = %v, want %v", item.name, got, want)
			}
		}
		<-waited
		if got := time.Since(start); got != 0 {
			t.Errorf("Wait returned after %v, want immediately", got)
		}
	})
}

// TestExecuteSimulatesExecutionTimeLifecycleAndTimestamps checks QUEUED ->
// EXECUTING -> COMPLETED transitions and refreshed execution timestamps.
func TestExecuteSimulatesExecutionTimeLifecycleAndTimestamps(t *testing.T) {
	// Cache a result with stale 2026-01-01 timestamps and a worker name.
	cas := newTestCAS(t)
	ac, err := actioncache.New(t.Context(), filepath.Join(t.TempDir(), "ac"), cas)
	if err != nil {
		t.Fatalf("actioncache.New: %v", err)
	}
	actionDigest := putTrivialAction(t, cas)
	staleMD := workerMetadata(time.Minute)
	staleMD.Worker = "original-worker"
	staleStart := staleMD.GetWorkerStartTimestamp().AsTime()
	staleMD.InputFetchStartTimestamp = timestamppb.New(staleStart.Add(5 * time.Second))
	staleMD.InputFetchCompletedTimestamp = timestamppb.New(staleStart.Add(15 * time.Second))
	staleMD.ExecutionStartTimestamp = timestamppb.New(staleStart.Add(15 * time.Second))
	staleMD.ExecutionCompletedTimestamp = timestamppb.New(staleStart.Add(50 * time.Second))
	staleMD.OutputUploadStartTimestamp = timestamppb.New(staleStart.Add(50 * time.Second))
	staleMD.OutputUploadCompletedTimestamp = timestamppb.New(staleStart.Add(55 * time.Second))
	if err := ac.Put(digest.SHA256, actionDigest, &repb.ActionResult{ExecutionMetadata: staleMD}); err != nil {
		t.Fatalf("ActionCache.Put: %v", err)
	}

	synctest.Test(t, func(t *testing.T) {
		// Hold the single slot initially so QUEUED is observable.
		svc, err := NewService(t.Context(), &recordingExecutor{}, ac, cas, server.Config{}, ServiceOptions{SimulateExecutionTime: true})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		svc.sem = semaphore.NewWeighted(1)
		if err := svc.sem.Acquire(t.Context(), 1); err != nil {
			t.Fatalf("Acquire: %v", err)
		}

		// Start Execute and verify it reaches QUEUED while waiting for the slot.
		start := time.Now()
		stream := newFakeOpStream(t.Context())
		errc := make(chan error, 1)
		go func() {
			errc <- svc.Execute(&repb.ExecuteRequest{ActionDigest: actionDigest.Proto()}, stream)
		}()
		synctest.Wait()
		var stages []repb.ExecutionStage_Value
		for _, op := range receivedOps(stream) {
			stages = append(stages, stageOf(t, op))
		}
		if len(stages) == 0 || stages[len(stages)-1] != repb.ExecutionStage_QUEUED {
			t.Fatalf("stages while waiting for slot = %v, want latest QUEUED", stages)
		}

		// Release the slot after 1s and verify it reaches EXECUTING.
		time.Sleep(time.Second)
		svc.sem.Release(1)
		synctest.Wait()
		for _, op := range receivedOps(stream) {
			stages = append(stages, stageOf(t, op))
		}
		if stages[len(stages)-1] != repb.ExecutionStage_EXECUTING {
			t.Fatalf("stages after slot release = %v, want latest EXECUTING", stages)
		}

		// Wait for completion and verify final stage and refreshed timestamps.
		if err := <-errc; err != nil {
			t.Fatalf("Execute: %v", err)
		}
		var final *longrunningpb.Operation
		for _, op := range receivedOps(stream) {
			stages = append(stages, stageOf(t, op))
			final = op
		}
		if stages[len(stages)-1] != repb.ExecutionStage_COMPLETED {
			t.Fatalf("final stages = %v, want latest COMPLETED", stages)
		}
		resp := unwrapResponse(t, final)
		if resp.GetCachedResult() {
			t.Error("CachedResult = true, want false")
		}
		gotMD := resp.GetResult().GetExecutionMetadata()
		workerStart := start.Add(time.Second)
		wantTimes := []struct {
			name string
			got  *timestamppb.Timestamp
			want time.Time
		}{
			{"QueuedTimestamp", gotMD.GetQueuedTimestamp(), start},
			{"WorkerStartTimestamp", gotMD.GetWorkerStartTimestamp(), workerStart},
			{"InputFetchStartTimestamp", gotMD.GetInputFetchStartTimestamp(), workerStart.Add(5 * time.Second)},
			{"InputFetchCompletedTimestamp", gotMD.GetInputFetchCompletedTimestamp(), workerStart.Add(15 * time.Second)},
			{"ExecutionStartTimestamp", gotMD.GetExecutionStartTimestamp(), workerStart.Add(15 * time.Second)},
			{"ExecutionCompletedTimestamp", gotMD.GetExecutionCompletedTimestamp(), workerStart.Add(50 * time.Second)},
			{"OutputUploadStartTimestamp", gotMD.GetOutputUploadStartTimestamp(), workerStart.Add(50 * time.Second)},
			{"OutputUploadCompletedTimestamp", gotMD.GetOutputUploadCompletedTimestamp(), workerStart.Add(55 * time.Second)},
			{"WorkerCompletedTimestamp", gotMD.GetWorkerCompletedTimestamp(), workerStart.Add(time.Minute)},
		}
		var prev time.Time
		for _, tc := range wantTimes {
			got := tc.got.AsTime()
			if !got.Equal(tc.want) {
				t.Errorf("%s = %v, want %v", tc.name, got, tc.want)
			}
			if !prev.IsZero() && got.Before(prev) {
				t.Errorf("%s (%v) < previous timestamp (%v)", tc.name, got, prev)
			}
			prev = got
		}
		if got, want := gotMD.GetWorker(), "original-worker"; got != want {
			t.Errorf("Worker = %q, want %q", got, want)
		}
	})
}

// TestExecuteSimulatesExecutionTimeMergesConcurrent checks that concurrent
// Execute calls for the same simulated cache hit share one slot and wait.
func TestExecuteSimulatesExecutionTimeMergesConcurrent(t *testing.T) {
	cas := newTestCAS(t)
	ac, err := actioncache.New(t.Context(), filepath.Join(t.TempDir(), "ac"), cas)
	if err != nil {
		t.Fatalf("actioncache.New: %v", err)
	}
	actionDigest := putTrivialAction(t, cas)
	if err := ac.Put(digest.SHA256, actionDigest, &repb.ActionResult{ExecutionMetadata: workerMetadata(time.Minute)}); err != nil {
		t.Fatalf("ActionCache.Put: %v", err)
	}

	synctest.Test(t, func(t *testing.T) {
		svc, err := NewService(t.Context(), &recordingExecutor{}, ac, cas, server.Config{}, ServiceOptions{SimulateExecutionTime: true})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		svc.sem = semaphore.NewWeighted(1)

		// Start two concurrent requests for the same cached action.
		start := time.Now()
		streams := []*fakeOpStream{newFakeOpStream(t.Context()), newFakeOpStream(t.Context())}
		errcs := []chan error{make(chan error, 1), make(chan error, 1)}
		for i := range streams {
			go func() {
				errcs[i] <- svc.Execute(&repb.ExecuteRequest{ActionDigest: actionDigest.Proto()}, streams[i])
			}()
		}

		// Both should finish in 1 minute (merged) rather than 2 minutes.
		for i, errc := range errcs {
			if err := <-errc; err != nil {
				t.Fatalf("request %d: Execute: %v", i+1, err)
			}
		}
		if got, want := time.Since(start), time.Minute; got != want {
			t.Errorf("concurrent simulated Execute took %v, want %v", got, want)
		}
	})
}

// testBufSize is the buffer size of the in-memory listener that test
// services serve on.
const testBufSize = 4 * 1024 * 1024

// startTestService starts an in-memory gRPC server hosting an Execution
// service backed by exec and its own CAS, without an action cache, and returns
// a client connected to it along with the CAS. The server stops when the test
// ends.
func startTestService(t *testing.T, exec ExecutorInterface) (repb.ExecutionClient, *blobstore.ContentAddressableStorage) {
	t.Helper()
	conn, cas := startTestConn(t, exec)
	return repb.NewExecutionClient(conn), cas
}

// startTestConn is like startTestService but returns the client connection,
// for tests that also need a client of the Operations service.
func startTestConn(t *testing.T, exec ExecutorInterface) (*grpc.ClientConn, *blobstore.ContentAddressableStorage) {
	t.Helper()

	// Serve the services on an in-memory listener.
	cas := newTestCAS(t)
	lis := bufconn.Listen(testBufSize)
	srv := grpc.NewServer()
	svc, err := NewService(t.Context(), exec, nil, cas, server.Config{}, ServiceOptions{})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	svc.Register(srv)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() { srv.Stop(); _ = lis.Close() })

	// Connect a client to it.
	conn, err := grpc.NewClient("passthrough://bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return lis.Dial()
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	return conn, cas
}

// newTestCAS returns an empty CAS in a temporary directory.
func newTestCAS(t *testing.T) *blobstore.ContentAddressableStorage {
	t.Helper()
	cas, err := blobstore.New(t.Context(), filepath.Join(t.TempDir(), "cas"))
	if err != nil {
		t.Fatalf("blobstore.New: %v", err)
	}
	return cas
}

// newTestService returns a Service for exec, ac and cas, without serving it.
// Its operations wait for an execution slot under t.Context().
func newTestService(t *testing.T, exec ExecutorInterface, ac *actioncache.ActionCache, cas *blobstore.ContentAddressableStorage) *Service {
	t.Helper()
	svc, err := NewService(t.Context(), exec, ac, cas, server.Config{}, ServiceOptions{})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

// fakeOpStream is the server side of an Execute or WaitExecution stream. It
// delivers every Operation message sent on it to ops. Of the grpc.ServerStream
// methods, only Context is implemented.
type fakeOpStream struct {
	grpc.ServerStream
	ctx context.Context
	ops chan *longrunningpb.Operation
}

// newFakeOpStream returns a fakeOpStream with context ctx. Its ops channel
// buffers more messages than one operation sends.
func newFakeOpStream(ctx context.Context) *fakeOpStream {
	return &fakeOpStream{ctx: ctx, ops: make(chan *longrunningpb.Operation, 16)}
}

// Context returns the stream's context.
func (f *fakeOpStream) Context() context.Context {
	return f.ctx
}

// Send delivers op to f.ops.
func (f *fakeOpStream) Send(op *longrunningpb.Operation) error {
	f.ops <- op
	return nil
}

// putTrivialAction uploads the smallest Action that model.LoadAction accepts,
// a no-op command over an empty input root, and returns its digest. The
// command passes extraArgs to /bin/true, so different extraArgs give actions
// with different digests, which the service doesn't merge.
func putTrivialAction(t *testing.T, cas *blobstore.ContentAddressableStorage, extraArgs ...string) digest.Digest {
	t.Helper()
	put := func(m proto.Message) *repb.Digest {
		t.Helper()
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatalf("proto.Marshal: %v", err)
		}
		d, err := cas.Put(digest.SHA256, b)
		if err != nil {
			t.Fatalf("cas.Put: %v", err)
		}
		return d.Proto()
	}
	rootDigest := put(&repb.Directory{})
	cmdDigest := put(&repb.Command{Arguments: append([]string{"/bin/true"}, extraArgs...)})
	d, err := digest.SHA256.FromProto(put(&repb.Action{CommandDigest: cmdDigest, InputRootDigest: rootDigest}))
	if err != nil {
		t.Fatalf("action digest: %v", err)
	}
	return d
}

// putBlob stores b in cas and returns its SHA-256 digest.
func putBlob(t *testing.T, cas *blobstore.ContentAddressableStorage, b []byte) *repb.Digest {
	t.Helper()
	d, err := cas.Put(digest.SHA256, b)
	if err != nil {
		t.Fatalf("cas.Put: %v", err)
	}
	return d.Proto()
}

// recordingExecutor is an ExecutorInterface that records the Action of every
// Execute call and returns an empty ActionResult. It is safe for concurrent
// use.
type recordingExecutor struct {
	mu      sync.Mutex
	actions []*model.Action
}

// Execute records action and returns an empty ActionResult.
func (r *recordingExecutor) Execute(action *model.Action) (*repb.ActionResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.actions = append(r.actions, action)
	return &repb.ActionResult{}, nil
}

// MaxParallelism returns 0, which means no limit.
func (r *recordingExecutor) MaxParallelism() int {
	return 0
}

// calls returns the Action of every Execute call so far, in call order.
func (r *recordingExecutor) calls() []*model.Action {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.actions)
}

// gatedExecutor is an ExecutorInterface whose Execute calls report their
// Action on entered and then block until release is closed. entered must have
// room for every call the test makes.
type gatedExecutor struct {
	entered chan *model.Action
	release chan struct{}
}

// MaxParallelism returns 2, so that two executions can block at once.
func (g *gatedExecutor) MaxParallelism() int {
	return 2
}

// Execute sends action to entered, waits for release to close, and returns an
// empty ActionResult.
func (g *gatedExecutor) Execute(action *model.Action) (*repb.ActionResult, error) {
	g.entered <- action
	<-g.release
	return &repb.ActionResult{}, nil
}

// waitEntered returns the Action of the next Execute call. It fails the test
// if no call starts within 10 seconds, far longer than a request that nothing
// blocks takes to reach the executor.
func (g *gatedExecutor) waitEntered(t *testing.T) *model.Action {
	t.Helper()
	select {
	case action := <-g.entered:
		return action
	case <-time.After(10 * time.Second):
		t.Fatal("no Execute call started within 10 seconds")
		return nil
	}
}

// controlledExecutor is an ExecutorInterface whose Execute calls block until
// the test releases them, one call per releaseOnce or releaseErr.
type controlledExecutor struct {
	releases chan execResult

	// maxParallelism is what MaxParallelism returns. The zero value means no
	// limit.
	maxParallelism int

	// started counts the Execute calls so far, including blocked ones.
	started atomic.Int32
}

// execResult is the result that a released Execute call returns.
type execResult struct {
	ar  *repb.ActionResult
	err error
}

// newControlledExecutor returns a controlledExecutor that buffers one
// release, so a test can release a call before it starts.
func newControlledExecutor() *controlledExecutor {
	return &controlledExecutor{releases: make(chan execResult, 1)}
}

// MaxParallelism returns c.maxParallelism.
func (c *controlledExecutor) MaxParallelism() int {
	return c.maxParallelism
}

// Execute blocks until the next release and returns its result.
func (c *controlledExecutor) Execute(*model.Action) (*repb.ActionResult, error) {
	c.started.Add(1)
	r := <-c.releases
	return r.ar, r.err
}

// releaseOnce lets one Execute call return ar.
func (c *controlledExecutor) releaseOnce(ar *repb.ActionResult) {
	c.releases <- execResult{ar: ar}
}

// releaseErr lets one Execute call fail with err.
func (c *controlledExecutor) releaseErr(err error) {
	c.releases <- execResult{err: err}
}

// opStream is the client side of an Execute or WaitExecution stream.
type opStream interface {
	Recv() (*longrunningpb.Operation, error)
}

// drainToDone receives from stream until it gets a finished Operation and
// returns it. It fails the test if the stream ends first.
func drainToDone(t *testing.T, stream opStream) *longrunningpb.Operation {
	t.Helper()
	for {
		op, err := stream.Recv()
		if err != nil {
			t.Fatalf("stream ended before the operation finished: %v", err)
		}
		if op.GetDone() {
			return op
		}
	}
}

// unwrapResponse returns the ExecuteResponse of a finished Operation. It fails
// the test unless the response has a result.
func unwrapResponse(t *testing.T, op *longrunningpb.Operation) *repb.ExecuteResponse {
	t.Helper()
	if op.GetResponse() == nil {
		t.Fatalf("finished Operation has no response (error = %v)", op.GetError())
	}
	var resp repb.ExecuteResponse
	if err := op.GetResponse().UnmarshalTo(&resp); err != nil {
		t.Fatalf("unmarshal ExecuteResponse: %v", err)
	}
	if resp.GetResult() == nil {
		t.Fatal("ExecuteResponse has no result")
	}
	return &resp
}

// receivedOps removes the messages that stream holds and returns them in the
// order they were sent.
func receivedOps(stream *fakeOpStream) []*longrunningpb.Operation {
	var ops []*longrunningpb.Operation
	for len(stream.ops) > 0 {
		ops = append(ops, <-stream.ops)
	}
	return ops
}

// stageOf returns the execution stage in op's metadata.
func stageOf(t *testing.T, op *longrunningpb.Operation) repb.ExecutionStage_Value {
	t.Helper()
	var md repb.ExecuteOperationMetadata
	if err := op.GetMetadata().UnmarshalTo(&md); err != nil {
		t.Fatalf("unmarshal ExecuteOperationMetadata: %v", err)
	}
	return md.GetStage()
}

// executeStatus returns the status of the ExecuteResponse of op, and fails
// the test unless op is done and carries an ExecuteResponse.
func executeStatus(t *testing.T, op *longrunningpb.Operation) *status.Status {
	t.Helper()
	if !op.GetDone() {
		t.Fatalf("Operation %q is not done", op.GetName())
	}
	var resp repb.ExecuteResponse
	if err := op.GetResponse().UnmarshalTo(&resp); err != nil {
		t.Fatalf("unmarshal ExecuteResponse: %v (error = %v)", err, op.GetError())
	}
	return status.FromProto(resp.GetStatus())
}
