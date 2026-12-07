// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package execution implements the REAPI Execution service.
package execution

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"sync"
	"time"
	"uuid"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"golang.org/x/sync/semaphore"
	errpb "google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/actioncache"
	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution/model"
	"go.chromium.org/build/kajiya/server"
)

// completedOpTTL is how long WaitExecution and GetOperation find an operation
// after it finished. Clients reconnect within a minute, Siso's default stream
// timeout, so this leaves room for several failed reconnects.
const completedOpTTL = 15 * time.Minute

// Service implements the REAPI Execution service and the GetOperation method
// of google.longrunning.Operations. Operations run detached from the RPCs
// that start them, so a client can reconnect with WaitExecution.
type Service struct {
	repb.UnimplementedExecutionServer
	longrunningpb.UnimplementedOperationsServer

	executor    ExecutorInterface
	actionCache *actioncache.ActionCache
	cas         *blobstore.ContentAddressableStorage
	vp          *blobstore.VirtualPresence
	sem         *semaphore.Weighted
	config      server.Config

	// executions merges concurrent requests for the same action.
	executions executionGroup

	// simulateExecutionTime makes a cache hit take as long as the cached
	// execution did; see ServiceOptions.SimulateExecutionTime.
	simulateExecutionTime bool

	// inputDirs keeps parsed input directories for the actions to share.
	// Input roots differ between most actions, but the directories below
	// them mostly don't.
	inputDirs *model.DirectoryCache

	// trackers maps the names ("operations/<uuid>") of running operations and
	// up to maxCompletedOps recently completed ones to their *opTracker.
	trackers trackerStore

	// workRoot is the context under which operations wait for an execution
	// slot; see NewService.
	workRoot context.Context

	// operations counts the operations whose worker hasn't returned yet; see
	// Wait.
	operations sync.WaitGroup
}

// ExecutorInterface runs actions for a Service after LoadInputTree sets
// InputTrie. Execute returns an ActionResult (referencing CAS blobs by digest
// or raw stdout/stderr) or a *model.TimeoutError with a partial result.
type ExecutorInterface interface {
	Execute(*model.Action) (*repb.ActionResult, error)

	// MaxParallelism returns the maximum number of Execute calls that may
	// run at once, or a value <= 0 for no limit. NewService calls it once.
	MaxParallelism() int
}

// SlotAcquirer is an optional ExecutorInterface hook for executors that bound a
// subset of actions with their own slots. The Service acquires a slot before
// loading the input tree and reporting EXECUTING, and releases it after Execute.
type SlotAcquirer interface {
	AcquireSlot(*model.Action) (release func(), err error)
}

// ServiceOptions holds the optional settings of the execution service. Its
// zero value selects the defaults.
type ServiceOptions struct {
	// Presence, if not nil, marks blobs referenced by Execute results present in
	// the client's view while still reading action inputs from the full CAS.
	Presence *blobstore.VirtualPresence

	// SimulateExecutionTime makes Execute hold a slot for the cached result's
	// worker duration and report cached_result=false with refreshed timestamps.
	// It affects only Execute; pair with HideCacheHits for GetActionResult clients.
	SimulateExecutionTime bool
}

// NewService returns a Service backed by executor, ac (optional), and cas with
// settings from opts. Operations wait for slots under ctx: canceling ctx fails
// queued operations with UNAVAILABLE while running ones finish before Wait.
func NewService(ctx context.Context, executor ExecutorInterface, ac *actioncache.ActionCache, cas *blobstore.ContentAddressableStorage, cfg server.Config, opts ServiceOptions) (*Service, error) {
	if ctx == nil {
		return nil, errors.New("ctx must be set")
	}
	if executor == nil {
		return nil, fmt.Errorf("executor must be set")
	}

	if cas == nil {
		return nil, fmt.Errorf("cas must be set")
	}

	// Limit concurrent Execute calls as the executor asks. A limit far above
	// any realistic number of concurrent actions stands in for no limit.
	parallelism := executor.MaxParallelism()
	if parallelism <= 0 {
		parallelism = 1 << 20
	}
	slog.Info("execution service parallelism", "max", parallelism)

	// Create the service.
	return &Service{
		executor:              executor,
		actionCache:           ac,
		cas:                   cas,
		vp:                    opts.Presence,
		sem:                   semaphore.NewWeighted(int64(parallelism)),
		config:                cfg,
		simulateExecutionTime: opts.SimulateExecutionTime,
		inputDirs:             model.NewDirectoryCache(),
		workRoot:              ctx,
	}, nil
}

// Register registers s with r as the Execution and the Operations service.
func (s *Service) Register(r grpc.ServiceRegistrar) {
	repb.RegisterExecutionServer(r, s)
	longrunningpb.RegisterOperationsServer(r, s)
}

// Wait blocks until every operation has finished, including those that no
// client follows anymore. Cancel the context passed to NewService first, or
// Wait also waits for the queued operations to get a slot. Call Wait only once
// no new Execute call can start, such as after grpc.Server.GracefulStop
// returned.
func (s *Service) Wait() {
	s.operations.Wait()
}

// metadataAttrs returns slog key/value pairs for the non-empty fields of md
// that identify the client's invocation, action, target, and configuration.
// It returns nil if md is nil or has none of them.
func metadataAttrs(md *repb.RequestMetadata) []any {
	var attrs []any
	for _, f := range []struct{ key, value string }{
		{"tool_invocation_id", md.GetToolInvocationId()},
		{"action_mnemonic", md.GetActionMnemonic()},
		{"target_id", md.GetTargetId()},
		{"configuration_id", md.GetConfigurationId()},
		{"correlated_invocations_id", md.GetCorrelatedInvocationsId()},
		{"tool_name", md.GetToolDetails().GetToolName()},
		{"tool_version", md.GetToolDetails().GetToolVersion()},
	} {
		if f.value != "" {
			attrs = append(attrs, f.key, f.value)
		}
	}
	return attrs
}

// Execute starts an operation that runs the requested action and streams its
// progress. The operation keeps running if the client goes away, and the
// client can reconnect with WaitExecution.
func (s *Service) Execute(request *repb.ExecuteRequest, executeServer repb.Execution_ExecuteServer) error {
	// Validate the request before creating an operation for it.
	reqMD, err := server.RequestMetadata(executeServer.Context())
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "request contained invalid metadata: %v", err)
	}
	fn, actionDigest, err := s.config.ResolveDigest(request.DigestFunction, request.ActionDigest)
	if err != nil {
		return err
	}

	// Create the operation, run it, and stream its progress to the client.
	tr, opName, err := s.newOperation(request)
	if err != nil {
		return err
	}
	s.operations.Go(func() { s.runExecution(tr, request, opName, fn, actionDigest, reqMD) })
	return tr.streamTo(executeServer.Context(), executeServer.Send)
}

// newOperation creates and registers the tracker of a new operation for
// request. The operation starts in CACHE_CHECK if runExecution will look the
// action up in the action cache, and in QUEUED otherwise. The caller must
// then call runExecution with the tracker, or the operation never finishes.
func (s *Service) newOperation(request *repb.ExecuteRequest) (*opTracker, uuid.UUID, error) {
	// Build the operation's first message.
	opName := uuid.NewV7()
	firstStage := repb.ExecutionStage_QUEUED
	if s.actionCache != nil && !request.SkipCacheLookup {
		firstStage = repb.ExecutionStage_CACHE_CHECK
	}
	initialOp, err := executionStage(request.ActionDigest, opName, firstStage)
	if err != nil {
		return nil, uuid.Nil(), err
	}

	// Create and register its tracker.
	tr := newOpTracker(initialOp.GetName(), initialOp)
	s.trackers.add(tr)
	return tr, opName, nil
}

// runExecution runs the operation tracked by tr through
// [CACHE_CHECK ->] QUEUED -> EXECUTING -> COMPLETED and keeps tr registered
// for completedOpTTL after completion so WaitExecution and GetOperation can
// find it. Every path, including a panic, finishes the operation and maps
// errors to gRPC statuses; log lines emitted here are tagged with reqMD.
func (s *Service) runExecution(tr *opTracker, request *repb.ExecuteRequest, opName uuid.UUID, fn digest.Function, actionDigest digest.Digest, reqMD *repb.RequestMetadata) {
	start := time.Now()
	defer s.trackers.markCompleted(tr.name, completedOpTTL)

	// Log with the action digest and the request's RequestMetadata.
	lg := slog.With("action", request.ActionDigest).With(metadataAttrs(reqMD)...)

	// Fail the operation if a panic or a code path without finalize would
	// leave it unfinished.
	defer func() {
		if r := recover(); r != nil {
			tr.advance(nil, true, status.Errorf(codes.Internal, "execution panicked: %v", r))
			lg.Error("Execute", "panic", r)
			return
		}
		if _, done, _, _ := tr.snapshot(); !done {
			tr.advance(nil, true, status.Error(codes.Internal, "execution aborted without completion"))
		}
	}()

	// Inline requested outputs lazily on read so retained trackers never hold
	// inlined blob bytes for completedOpTTL.
	if prepare := s.inlineOperation(fn, request); prepare != nil {
		tr.setPrepareFinal(prepare)
	}

	// finalize finishes the operation with op, or with err converted to a
	// gRPC status, and logs the outcome.
	finalize := func(op *longrunningpb.Operation, err error) {
		duration := time.Since(start)
		if err != nil {
			if toErr, ok := errors.AsType[*model.TimeoutError](err); ok {
				// Make the blobs of the partial result present in this
				// request's view, as the ExecuteResponse references them.
				s.markProduced(fn, reqMD, request.InstanceName, toErr.Result)

				// Keep the stored Operation digest-only; prepareFinal inlines on read.
				digestOnly := &model.TimeoutError{
					Result:  stripInlineOutputs(toErr.Result),
					Timeout: toErr.Timeout,
				}
				doneOp, oerr := executionTimedOut(request.ActionDigest, opName, digestOnly)
				if oerr != nil {
					oerr = status.Errorf(codes.Internal, "failed to build timeout response: %v", oerr)
					lg.Error("Execute", "duration", duration, "error", oerr)
					tr.advance(nil, true, oerr)
					return
				}
				// Tag the timeout, and include the limit when the executor
				// knows it (an upstream server doesn't report it).
				attrs := []any{"duration", duration, "timed_out", true}
				if toErr.Timeout > 0 {
					attrs = append(attrs, "timeout", toErr.Timeout)
				}
				lg.Info("Execute", attrs...)
				tr.advance(doneOp, true, nil)
				return
			}
			if mberr, ok := errors.AsType[*blobstore.MissingBlobsError](err); ok {
				err = mberr.Status().Err()
			} else if verr, ok := errors.AsType[*model.OutputShapeViolationError](err); ok {
				err = formatOutputShapeViolationError(verr)
			} else if _, ok := errors.AsType[*model.InvalidActionError](err); ok {
				// Client-supplied Action/Command was malformed or unsupported on
				// this server. Use InvalidArgument so clients do not retry, and
				// keep the context that wraps the error, such as the path of
				// an invalid input directory.
				err = status.Error(codes.InvalidArgument, err.Error())
			} else if _, ok := status.FromError(err); !ok {
				// Any error that reaches this point and is not already a gRPC status is an
				// unexpected internal error and not due to client input. We wrap it in a
				// status error with the Internal code to ensure we signal this condition
				// correctly to the client.
				err = status.Errorf(codes.Internal, "failed to execute action: %v", err)
			}
			lg.Error("Execute", "duration", duration, "error", err)
			tr.advance(nil, true, err)
			return
		}
		lg.Info("Execute", "duration", duration)
		tr.advance(op, true, nil)
	}

	// Look the action up in the action cache. On a hit, make the cached
	// result's blobs present in this request's view, and finish with the
	// result and the content that this request asked to receive inline.
	if s.actionCache != nil && !request.SkipCacheLookup {
		ar, err := s.actionCache.Get(fn, actionDigest)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			finalize(nil, fmt.Errorf("failed to get action from cache: %w", err))
			return
		}
		if ar != nil {
			// With simulated execution time, transition through QUEUED and
			// EXECUTING while holding a slot for the cached worker duration,
			// merging concurrent hits and reporting cached_result=false.
			cached := true
			if s.simulateExecutionTime {
				queuedAt := time.Now()
				queuedOp, err := executionStage(request.ActionDigest, opName, repb.ExecutionStage_QUEUED)
				if err != nil {
					finalize(nil, err)
					return
				}
				tr.advance(queuedOp, false, nil)

				executingOp, err := executionStage(request.ActionDigest, opName, repb.ExecutionStage_EXECUTING)
				if err != nil {
					finalize(nil, err)
					return
				}
				reportExecuting := func() { tr.advance(executingOp, false, nil) }
				ar, err = s.executions.do(dedupKey(fn, actionDigest, opName, false, false), reportExecuting, func(started func()) (*repb.ActionResult, error) {
					return s.simulateCacheHit(s.workRoot, ar, queuedAt, started)
				})
				if err != nil {
					finalize(nil, err)
					return
				}
				cached = false
			}

			s.markProduced(fn, reqMD, request.InstanceName, ar)
			ar = stripInlineOutputs(ar)
			doneOp, err := executionComplete(request.ActionDigest, opName, ar, cached)
			if err != nil {
				finalize(nil, err)
				return
			}
			finalize(doneOp, nil)
			return
		}
	}

	// Load only action metadata and report QUEUED; the full input tree is loaded
	// after acquiring an execution slot (and SlotAcquirer slot, if any).
	action, err := model.LoadActionMetadata(fn, actionDigest, s.cas)
	if err != nil {
		finalize(nil, err)
		return
	}
	action.SkipCacheLookup = request.SkipCacheLookup
	action.ActionMnemonic = reqMD.GetActionMnemonic()

	action.QueuedTimestamp = time.Now()
	queuedOp, err := executionStage(request.ActionDigest, opName, repb.ExecutionStage_QUEUED)
	if err != nil {
		finalize(nil, err)
		return
	}
	tr.advance(queuedOp, false, nil)

	// Run the action. Concurrent requests for the same action share one
	// execution, unless DoNotCache is set. Each request still has its own
	// operation.
	executingOp, err := executionStage(request.ActionDigest, opName, repb.ExecutionStage_EXECUTING)
	if err != nil {
		finalize(nil, err)
		return
	}
	reportExecuting := func() { tr.advance(executingOp, false, nil) }
	result, err := s.executions.do(dedupKey(fn, actionDigest, opName, action.DoNotCache, action.SkipCacheLookup), reportExecuting, func(started func()) (*repb.ActionResult, error) {
		// Wait for an execution slot under workRoot, not the RPC's context:
		// the operation keeps running after its client disconnects. Acquire
		// fails only once workRoot is done, at shutdown.
		if err := s.sem.Acquire(s.workRoot, 1); err != nil {
			return nil, status.Errorf(codes.Unavailable, "server is shutting down: %v", err)
		}
		defer s.sem.Release(1)

		// Wait for a slot of the executor's own, if it bounds the action.
		if a, ok := s.executor.(SlotAcquirer); ok {
			release, err := a.AcquireSlot(action)
			if err != nil {
				return nil, err
			}
			defer release()
		}

		// Load the action's input tree.
		if err := action.LoadInputTree(s.cas, s.inputDirs); err != nil {
			return nil, err
		}

		// Report EXECUTING to every request merged into this execution.
		started()

		// Execute the action, and move raw stdout and stderr of its result
		// into the CAS.
		ar, err := s.executor.Execute(action)
		if toErr, ok := errors.AsType[*model.TimeoutError](err); ok {
			partial, serr := s.storeStdOutErr(fn, toErr.Result)
			if serr != nil {
				return nil, serr
			}
			return nil, &model.TimeoutError{Result: partial, Timeout: toErr.Timeout}
		}
		if err != nil {
			return nil, err
		}
		if ar, err = s.storeStdOutErr(fn, ar); err != nil {
			return nil, err
		}

		// Cache only successful results: a non-zero exit may be transient.
		if !action.DoNotCache && s.actionCache != nil && ar.ExitCode == 0 {
			if perr := s.actionCache.Put(fn, action.ActionDigest, ar); perr != nil {
				lg.Error("failed to put action into cache", "error", perr)
			}
		}
		return ar, nil
	})
	if err != nil {
		finalize(nil, err)
		return
	}

	// Make the result's blobs present in this request's view. Each merged
	// request marks them in its own view.
	s.markProduced(fn, reqMD, request.InstanceName, result)

	// Finish the operation with a digest-only result; prepareFinal inlines
	// requested outputs per caller on read.
	ar := stripInlineOutputs(result)
	doneOp, err := executionComplete(request.ActionDigest, opName, ar, false)
	if err != nil {
		finalize(nil, err)
		return
	}
	finalize(doneOp, nil)
}

// storeStdOutErr returns ar without raw stdout and stderr. It stores raw
// bytes that have no digest in the CAS and sets their digest, and it drops
// raw bytes that have one. It doesn't modify ar. If ar carries no raw bytes,
// it returns ar itself, and otherwise a copy.
func (s *Service) storeStdOutErr(fn digest.Function, ar *repb.ActionResult) (*repb.ActionResult, error) {
	// Leave a result without raw bytes alone.
	if ar.GetStdoutRaw() == nil && ar.GetStderrRaw() == nil {
		return ar, nil
	}

	// Store the raw bytes that have no digest in a copy of ar.
	store := func(raw []byte, d *repb.Digest) (*repb.Digest, error) {
		if raw == nil || d != nil {
			return d, nil
		}
		stored, err := s.cas.Put(fn, raw)
		if err != nil {
			return nil, err
		}
		return stored.Proto(), nil
	}
	out := proto.Clone(ar).(*repb.ActionResult)
	var err error
	if out.StdoutDigest, err = store(out.StdoutRaw, out.StdoutDigest); err != nil {
		return nil, fmt.Errorf("failed to store stdout: %w", err)
	}
	if out.StderrDigest, err = store(out.StderrRaw, out.StderrDigest); err != nil {
		return nil, fmt.Errorf("failed to store stderr: %w", err)
	}

	// Drop the raw bytes.
	out.StdoutRaw = nil
	out.StderrRaw = nil
	return out, nil
}

// inlineOperation returns a prepareFinal callback that lazily populates the
// inline outputs requested by request from CAS on read, or nil if no inline
// outputs were requested.
func (s *Service) inlineOperation(fn digest.Function, request *repb.ExecuteRequest) func(*longrunningpb.Operation) (*longrunningpb.Operation, error) {
	hints := actioncache.InlineHints{
		Stdout:      request.InlineStdout,
		Stderr:      request.InlineStderr,
		OutputFiles: slices.Clone(request.InlineOutputFiles),
	}
	if !hints.Stdout && !hints.Stderr && len(hints.OutputFiles) == 0 {
		return nil
	}
	return func(op *longrunningpb.Operation) (*longrunningpb.Operation, error) {
		// Unmarshal the digest-only ExecuteResponse stored in op.
		var resp repb.ExecuteResponse
		if err := op.GetResponse().UnmarshalTo(&resp); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to unmarshal response: %v", err)
		}
		if resp.Result == nil {
			return op, nil
		}

		// Inline requested outputs from CAS into a fresh Operation copy so the
		// retained digest-only Operation stays untouched.
		resp.Result = actioncache.InlineOutputs(s.cas, fn, resp.Result, hints)
		respAny, err := anypb.New(&resp)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to marshal response: %v", err)
		}
		return &longrunningpb.Operation{
			Name:     op.GetName(),
			Metadata: op.GetMetadata(),
			Done:     op.GetDone(),
			Result:   &longrunningpb.Operation_Response{Response: respAny},
		}, nil
	}
}

// stripInlineOutputs returns ar without raw inline bytes (StdoutRaw, StderrRaw,
// or OutputFiles[i].Contents), cloning only when raw bytes are present.
func stripInlineOutputs(ar *repb.ActionResult) *repb.ActionResult {
	if ar == nil {
		return nil
	}
	hasRaw := ar.StdoutRaw != nil || ar.StderrRaw != nil
	if !hasRaw {
		for _, of := range ar.OutputFiles {
			if of.Contents != nil {
				hasRaw = true
				break
			}
		}
	}
	if !hasRaw {
		return ar
	}
	out := proto.Clone(ar).(*repb.ActionResult)
	out.StdoutRaw = nil
	out.StderrRaw = nil
	for _, of := range out.OutputFiles {
		of.Contents = nil
	}
	return out
}

// markProduced marks all blobs referenced by ar present in the client view for
// reqMD and instance (logging a warning if listing fails). ar may be nil.
func (s *Service) markProduced(fn digest.Function, reqMD *repb.RequestMetadata, instance string, ar *repb.ActionResult) {
	// List the blobs.
	if s.vp == nil || ar == nil {
		return
	}
	blobs, err := actioncache.ReferencedBlobs(s.cas, fn, ar)
	if err != nil {
		slog.Warn("failed to list the blobs of an action result", "error", err)
		return
	}

	// Mark them.
	s.vp.MarkPresent(reqMD.GetToolInvocationId(), instance, fn, blobs...)
}

// dedupKey returns the key under which Service.executions merges an Execute
// request with the requests in flight for the same action. Cacheable requests
// merge on the action digest, namespaced by digest function so two requests
// sharing a hash string under different functions don't merge and return the
// wrong ActionResult. Uncacheable requests (DoNotCache) get the unique
// operation name so they never merge.
func dedupKey(fn digest.Function, actionDigest digest.Digest, opName uuid.UUID, doNotCache, skipCacheLookup bool) string {
	if doNotCache {
		return opName.String()
	}
	key := blobstore.DigestKey(fn, actionDigest)

	// Ensure that requests with skip_cache_lookup merge only with each other.
	if skipCacheLookup {
		key += "/skip_cache_lookup"
	}
	return key
}

// formatOutputShapeViolationError returns the outputs in e as a
// FailedPrecondition status error with a PreconditionFailure detail. The
// message is e's description, which names the outputs, as clients may show the
// message but not the details.
func formatOutputShapeViolationError(e *model.OutputShapeViolationError) error {
	st, err := status.New(codes.FailedPrecondition, e.Error()).WithDetails(&errpb.PreconditionFailure{
		Violations: e.Violations,
	})
	if err != nil {
		return status.Errorf(codes.Internal, "failed to create status: %v", err)
	}
	return st.Err()
}

// executionStage returns an Operation message with an update on the current state of opName
func executionStage(actionDigest *repb.Digest, opName uuid.UUID, stage repb.ExecutionStage_Value) (*longrunningpb.Operation, error) {
	md, err := anypb.New(&repb.ExecuteOperationMetadata{
		ActionDigest: actionDigest,
		Stage:        stage,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal metadata: %w", err)
	}
	return &longrunningpb.Operation{
		Name:     fmt.Sprintf("operations/%s", opName),
		Metadata: md,
		Done:     false,
	}, nil
}

// executionComplete returns an Operation message with the final ExecuteResponse for an action
func executionComplete(actionDigest *repb.Digest, opName uuid.UUID, r *repb.ActionResult, cached bool) (*longrunningpb.Operation, error) {
	op, err := executionStage(actionDigest, opName, repb.ExecutionStage_COMPLETED)
	if err != nil {
		return nil, err
	}

	// Put the action result into an Any-wrapped ExecuteResponse.
	resp, err := anypb.New(&repb.ExecuteResponse{
		Result:       r,
		CachedResult: cached,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal response: %w", err)
	}

	// Wrap the proto in another proto and return it.
	op.Done = true
	op.Result = &longrunningpb.Operation_Response{
		Response: resp,
	}
	return op, nil
}

// timeoutStatusMessage is the message of the DEADLINE_EXCEEDED status of an
// action timeout. It matches RBE's message exactly, because Siso tests for it
// to distinguish an action timeout from a gRPC timeout, which it retries at
// once.
const timeoutStatusMessage = "execution timeout exceeded"

// executionTimedOut returns a finished Operation for an action that exceeded
// its timeout. Its ExecuteResponse carries the partial ActionResult from
// toErr and a DEADLINE_EXCEEDED status. Its message is toErr's description,
// which names the timeout if the executor knows it.
func executionTimedOut(actionDigest *repb.Digest, opName uuid.UUID, toErr *model.TimeoutError) (*longrunningpb.Operation, error) {
	// Report the COMPLETED stage.
	op, err := executionStage(actionDigest, opName, repb.ExecutionStage_COMPLETED)
	if err != nil {
		return nil, err
	}

	// Put the partial result and the timeout into an Any-wrapped
	// ExecuteResponse.
	resp, err := anypb.New(&repb.ExecuteResponse{
		Result:  toErr.Result,
		Status:  status.New(codes.DeadlineExceeded, timeoutStatusMessage).Proto(),
		Message: toErr.Error(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal response: %w", err)
	}

	// Finish the Operation with the response.
	op.Done = true
	op.Result = &longrunningpb.Operation_Response{
		Response: resp,
	}
	return op, nil
}

// simulateCacheHit holds an execution slot for ar's recorded worker duration,
// calling started once the slot is acquired. It aborts with UNAVAILABLE if ctx
// is canceled, and returns a clone of ar with refreshed execution timestamps.
func (s *Service) simulateCacheHit(ctx context.Context, ar *repb.ActionResult, queuedAt time.Time, started func()) (*repb.ActionResult, error) {
	// Read the worker duration recorded in the cached result.
	md := ar.GetExecutionMetadata()
	var workerDuration time.Duration
	if md.GetWorkerStartTimestamp() == nil || md.GetWorkerCompletedTimestamp() == nil {
		slog.Warn("simulate_execution_time: cached result has no worker timestamps, returning immediately")
	} else {
		workerDuration = md.GetWorkerCompletedTimestamp().AsTime().Sub(md.GetWorkerStartTimestamp().AsTime())
		if workerDuration <= 0 {
			slog.Warn("simulate_execution_time: cached result has non-positive worker duration, returning immediately", "duration", workerDuration)
		}
	}

	// Acquire an execution slot and wait out workerDuration unless ctx ends.
	var workerStart time.Time
	if workerDuration > 0 {
		if err := s.sem.Acquire(ctx, 1); err != nil {
			return nil, status.Errorf(codes.Unavailable, "server is shutting down: %v", err)
		}
		defer s.sem.Release(1)

		workerStart = time.Now()
		if started != nil {
			started()
		}

		timer := time.NewTimer(workerDuration)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, status.Errorf(codes.Unavailable, "server is shutting down: %v", ctx.Err())
		}
	} else {
		workerStart = time.Now()
		if started != nil {
			started()
		}
	}

	// Clone the cached result and refresh its execution timestamps.
	workerCompleted := time.Now()
	out := proto.Clone(ar).(*repb.ActionResult)
	if out.ExecutionMetadata == nil {
		out.ExecutionMetadata = &repb.ExecutedActionMetadata{}
	}
	outMD := out.ExecutionMetadata
	outMD.QueuedTimestamp = timestamppb.New(queuedAt)
	outMD.WorkerStartTimestamp = timestamppb.New(workerStart)
	outMD.WorkerCompletedTimestamp = timestamppb.New(workerCompleted)
	innerTimestamps := []**timestamppb.Timestamp{
		&outMD.InputFetchStartTimestamp,
		&outMD.InputFetchCompletedTimestamp,
		&outMD.ExecutionStartTimestamp,
		&outMD.ExecutionCompletedTimestamp,
		&outMD.OutputUploadStartTimestamp,
		&outMD.OutputUploadCompletedTimestamp,
	}
	if workerDuration > 0 {
		shift := workerStart.Sub(md.GetWorkerStartTimestamp().AsTime())
		for _, ts := range innerTimestamps {
			if *ts != nil {
				*ts = timestamppb.New((*ts).AsTime().Add(shift))
			}
		}
	} else {
		for _, ts := range innerTimestamps {
			*ts = nil
		}
	}
	return out, nil
}

// WaitExecution streams the progress of the named operation, as Execute does.
// It returns NotFound for an operation that finished more than completedOpTTL
// ago.
func (s *Service) WaitExecution(request *repb.WaitExecutionRequest, executionServer repb.Execution_WaitExecutionServer) error {
	// Look up the operation.
	tr, ok := s.trackers.get(request.GetName())
	if !ok {
		return status.Errorf(codes.NotFound, "operation %q not found", request.GetName())
	}

	// Stream its progress.
	return tr.streamTo(executionServer.Context(), executionServer.Send)
}

// GetOperation returns the latest Operation message of the named operation.
// The other Operations methods return Unimplemented.
func (s *Service) GetOperation(_ context.Context, request *longrunningpb.GetOperationRequest) (*longrunningpb.Operation, error) {
	// Look up the operation.
	tr, ok := s.trackers.get(request.GetName())
	if !ok {
		return nil, status.Errorf(codes.NotFound, "operation %q not found", request.GetName())
	}

	// Return its latest Operation message, formatting failures and lazily
	// inlining outputs on completed operations.
	return tr.currentOperation()
}

// executionFailed returns the final message of an operation that failed with
// err, given op, the operation's latest message. The result has op's name and
// metadata with the stage set to COMPLETED, is done, and carries an
// ExecuteResponse with err as its status.
func executionFailed(op *longrunningpb.Operation, err error) (*longrunningpb.Operation, error) {
	// Report the COMPLETED stage for the action in op's metadata.
	var md repb.ExecuteOperationMetadata
	if uerr := op.GetMetadata().UnmarshalTo(&md); uerr != nil {
		return nil, status.Errorf(codes.Internal, "failed to unmarshal metadata: %v", uerr)
	}
	md.Stage = repb.ExecutionStage_COMPLETED
	mdAny, merr := anypb.New(&md)
	if merr != nil {
		return nil, status.Errorf(codes.Internal, "failed to marshal metadata: %v", merr)
	}

	// Put the error into an Any-wrapped ExecuteResponse.
	resp, merr := anypb.New(&repb.ExecuteResponse{Status: status.Convert(err).Proto()})
	if merr != nil {
		return nil, status.Errorf(codes.Internal, "failed to marshal response: %v", merr)
	}

	// Finish the Operation with the response.
	return &longrunningpb.Operation{
		Name:     op.GetName(),
		Metadata: mdAny,
		Done:     true,
		Result:   &longrunningpb.Operation_Response{Response: resp},
	}, nil
}
