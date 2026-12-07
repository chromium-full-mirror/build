// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package upstreamexec implements an execution backend that forwards the
// REAPI Execute call to an upstream REAPI service, such as Google RBE,
// instead of running the action locally.
//
// The executor uploads any inputs the upstream is missing, calls Execute,
// then downloads every output blob into the local CAS, so that later action
// cache hits served by execution.Service need no upstream contact.
package upstreamexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	bspb "google.golang.org/genproto/googleapis/bytestream"
	errdetailpb "google.golang.org/genproto/googleapis/rpc/errdetails"
	rpcstatuspb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution/model"
)

// defaultMaxBatchSize caps the total payload of a BatchUpdateBlobs or
// BatchReadBlobs request. It applies when GetCapabilities is unimplemented,
// omits a limit, or reports a larger one; 3 MiB leaves headroom for proto
// framing under the default 4 MiB gRPC message limit of the upstream server.
const defaultMaxBatchSize = 3 * 1024 * 1024

// Executor implements execution.ExecutorInterface by forwarding Execute to
// an upstream REAPI service. Inputs are uploaded from the local CAS to the
// upstream CAS as needed; outputs are downloaded back into the local CAS
// before the result is returned to the caller. It is safe for concurrent use.
type Executor struct {
	cas          *blobstore.ContentAddressableStorage
	instanceName string

	casClient  repb.ContentAddressableStorageClient
	execClient repb.ExecutionClient
	bsClient   bspb.ByteStreamClient

	// maxBatchSize is the smaller of the upstream's advertised batch limit
	// and defaultMaxBatchSize.
	maxBatchSize int64

	// fns lists the negotiated functions, which are the locally configured
	// digest functions that the upstream supports for both its cache and
	// its execution service. Execute translates actions under other
	// functions to fns[0] (see resolveExecFn).
	fns []digest.Function

	// knownPresent is the presence cache. It maps an fnDigest to true once
	// its presence in the upstream CAS is confirmed (reported present or
	// uploaded by Execute), or to a *uploadOp while one goroutine is
	// establishing presence. Missing entries are unknown. Skipping
	// known-present digests avoids most FindMissingBlobs traffic. Entries go
	// stale when the upstream drops blobs (e.g. TTL eviction). Once the
	// upstream reports blobs of an action missing, Execute removes the
	// confirmed entries of all of the action's inputs and checks them again,
	// leaving in-flight *uploadOp entries for their owners to settle.
	knownPresent sync.Map

	// dirTranslations remembers the input directories that
	// translateDirectory translated.
	dirTranslations dirTranslationMemo
}

// New constructs an Executor over an existing gRPC connection. The connection
// is owned by the caller and is not closed by the Executor.
//
// instanceName is the REAPI instance name to forward (e.g.
// "projects/foo/instances/default_instance"). It may be empty for backends
// that don't use instance names (some local REAPI servers).
//
// localFns is the digest function set this server advertises to its own
// clients; empty defaults to SHA-256 only. From it, New negotiates the
// digest functions to execute under, which are the locally configured
// functions that the upstream supports for both cache and execution (see
// DigestFunctions). Execute translates actions under the other functions of
// the local CAS to the first of those, and the local CAS stores the blobs that
// the proxy downloads under every function it is configured with.
//
// New calls GetCapabilities on the upstream and fails if the call fails,
// unless the upstream does not implement it, so that missing credentials or
// a wrong endpoint fail at startup rather than on every Execute.
func New(ctx context.Context, conn *grpc.ClientConn, cas *blobstore.ContentAddressableStorage, instanceName string, localFns []digest.Function) (*Executor, error) {
	// Validate the arguments.
	if conn == nil {
		return nil, errors.New("upstreamexec.New: conn must not be nil")
	}
	if cas == nil {
		return nil, errors.New("upstreamexec.New: cas must not be nil")
	}
	if len(localFns) == 0 {
		localFns = []digest.Function{digest.SHA256}
	}
	e := &Executor{
		cas:          cas,
		instanceName: instanceName,
		casClient:    repb.NewContentAddressableStorageClient(conn),
		execClient:   repb.NewExecutionClient(conn),
		bsClient:     bspb.NewByteStreamClient(conn),
		maxBatchSize: defaultMaxBatchSize,
	}

	// Probe the upstream's capabilities. Unimplemented is tolerated because
	// some minimal REAPI servers have no Capabilities service. For such an
	// upstream, New uses defaultMaxBatchSize, which is safe for it, and
	// negotiates as if it supported only SHA-256.
	caps, err := repb.NewCapabilitiesClient(conn).GetCapabilities(ctx, &repb.GetCapabilitiesRequest{
		InstanceName: instanceName,
	})
	switch {
	case err == nil:
		if limit := caps.GetCacheCapabilities().GetMaxBatchTotalSizeBytes(); limit > 0 {
			e.maxBatchSize = min(limit, defaultMaxBatchSize)
		}
	case status.Code(err) == codes.Unimplemented:
		slog.Warn("upstreamexec: upstream does not implement GetCapabilities; using default batch size", "error", err)
		caps = nil
	default:
		return nil, fmt.Errorf("upstreamexec.New: GetCapabilities probe failed: %w", err)
	}

	// Negotiate the digest functions.
	e.fns, err = negotiateDigestFunctions(localFns, caps)
	if err != nil {
		return nil, fmt.Errorf("upstreamexec.New: %w", err)
	}
	return e, nil
}

// DigestFunctions returns the negotiated digest functions in localFns order.
// The returned slice is shared and must not be modified.
func (e *Executor) DigestFunctions() []digest.Function {
	return e.fns
}

// negotiateDigestFunctions returns the locally configured digest functions
// that the upstream supports for both its cache and its execution service.
// The cache set matters because the proxy uploads inputs and downloads
// outputs, not only calls Execute. A nil caps or an absent/empty capability
// set conservatively counts as SHA-256 only. It fails if the upstream
// disables execution or the set is empty.
func negotiateDigestFunctions(localFns []digest.Function, caps *repb.ServerCapabilities) ([]digest.Function, error) {
	// Determine the upstream's cache set.
	cacheFns := []repb.DigestFunction_Value{repb.DigestFunction_SHA256}
	if cc := caps.GetCacheCapabilities(); len(cc.GetDigestFunctions()) > 0 {
		cacheFns = cc.GetDigestFunctions()
	}

	// Determine the upstream's execution set.
	execFns := []repb.DigestFunction_Value{repb.DigestFunction_SHA256}
	if ec := caps.GetExecutionCapabilities(); ec != nil {
		if !ec.GetExecEnabled() {
			return nil, errors.New("upstream advertises exec_enabled=false; it does not accept Execute requests")
		}
		switch {
		case len(ec.GetDigestFunctions()) > 0:
			execFns = ec.GetDigestFunctions()
		case ec.GetDigestFunction() != repb.DigestFunction_UNKNOWN:
			execFns = []repb.DigestFunction_Value{ec.GetDigestFunction()}
		}
	}

	// Intersect both with the local set.
	var out []digest.Function
	for _, fn := range localFns {
		if slices.Contains(cacheFns, fn.Value()) && slices.Contains(execFns, fn.Value()) {
			out = append(out, fn)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no digest function is supported by both this server and the upstream: local %s, upstream cache %v, upstream execution %v", fnNames(localFns), cacheFns, execFns)
	}
	return out, nil
}

// fnNames formats a digest function set for error messages.
func fnNames(fns []digest.Function) string {
	names := make([]string, len(fns))
	for i, fn := range fns {
		names[i] = fn.String()
	}
	return strings.Join(names, ",")
}

// MaxParallelism returns 0, which means no limit: actions run on the
// upstream, which schedules them on its own workers.
func (e *Executor) MaxParallelism() int { return 0 }

// Execute implements execution.ExecutorInterface. It uploads any blobs the
// upstream is missing, calls Execute upstream, and pulls every output blob
// into the local CAS before returning. An action that the upstream reports
// as timed out fails with a *model.TimeoutError that carries the upstream's
// partial result, whose blobs are in the local CAS too.
//
// An action whose digest function is outside DigestFunctions runs upstream
// translated to the first function in DigestFunctions, and its result is
// translated back. Such an action fails with InvalidArgument if the local CAS
// isn't configured with its digest function either.
func (e *Executor) Execute(action *model.Action) (*repb.ActionResult, error) {
	// Choose the digest function to execute under up front, instead of
	// failing deep inside the upload phase.
	execFn, err := e.resolveExecFn(action.Fn)
	if err != nil {
		return nil, err
	}

	// Run the upstream calls under a background context, because a client
	// hangup must not cancel an execution that merged requests share, or
	// whose result a retrying client can find in the local action cache.
	ctx := context.Background()

	// Prepare the action to forward and the blobs that it needs.
	fwd, inputs, err := e.prepareUpstreamAction(action, execFn)
	if err != nil {
		return nil, err
	}

	// Ensure the upstream has every blob this action needs.
	if err := e.ensurePresent(ctx, fwd.Fn, inputs); err != nil {
		return nil, err
	}

	// Forward Execute and wait for the final ExecuteResponse. If the upstream
	// reports blobs missing, typically because it evicted a blob whose
	// presence the proxy memoized, restore the inputs from the local CAS and
	// retry once. Any other failure is returned.
	ar, err := e.executeAndWait(ctx, fwd.Fn, fwd.ActionDigest.Proto(), action.SkipCacheLookup)
	if mbErr, ok := errors.AsType[*upstreamMissingBlobsError](err); ok {
		ar, err = e.recoverMissingAndRetry(ctx, fwd, inputs, mbErr)
	}
	if toErr, ok := errors.AsType[*model.TimeoutError](err); ok && toErr.Result != nil {
		// Pull the blobs of a timed-out action's partial result, such as
		// its stdout and stderr, into the local CAS too, and translate the
		// result to the client's digest function, so that the client can
		// read them. If that download fails, still report the timeout
		// without the partial result so clients don't retry it as Internal.
		if derr := e.downloadOutputs(ctx, fwd.Fn, action.Fn, toErr.Result); derr != nil {
			slog.Warn("failed to download outputs of timed-out action", "action", action.ActionDigest, "error", derr)
			return nil, &model.TimeoutError{Timeout: toErr.Timeout}
		}
	}
	if err != nil {
		return nil, err
	}

	// Pull every blob the result references into the local CAS so future
	// calls can hit the local action cache without the upstream, and
	// translate the result to the client's digest function.
	if err := e.downloadOutputs(ctx, fwd.Fn, action.Fn, ar); err != nil {
		return nil, fmt.Errorf("download outputs: %w", err)
	}
	return ar, nil
}

// resolveExecFn returns clientFn if the upstream supports it, or e.fns[0]
// to translate to when the local CAS supports clientFn, failing with
// InvalidArgument otherwise.
func (e *Executor) resolveExecFn(clientFn digest.Function) (digest.Function, error) {
	if slices.Contains(e.fns, clientFn) {
		return clientFn, nil
	}
	if !slices.Contains(e.cas.Functions(), clientFn) {
		return digest.Function{}, status.Errorf(codes.InvalidArgument,
			"digest function %s is neither supported by the upstream (%s) nor configured locally (%s)", clientFn, fnNames(e.fns), fnNames(e.cas.Functions()))
	}
	return e.fns[0], nil
}

// prepareUpstreamAction returns action unchanged if execFn == action.Fn, or
// a copy whose Command, input root, and Action are translated and stored in
// the local CAS under execFn, along with its required input digests.
func (e *Executor) prepareUpstreamAction(action *model.Action, execFn digest.Function) (*model.Action, []digest.Digest, error) {
	// Forward action as it is if the upstream supports its function.
	if execFn == action.Fn {
		return action, collectInputDigests(action), nil
	}

	// Find the Command and the input root under execFn. The Command is the
	// same blob under every function, because it contains no digests.
	cmdDigest, err := e.cas.TranslateDigest(action.Fn, action.CommandDigest, execFn)
	if err != nil {
		return nil, nil, fmt.Errorf("translate Command digest: %w", err)
	}
	inputRoot, err := e.translateDirectory(action.Fn, action.InputRootDigest, execFn)
	if err != nil {
		return nil, nil, fmt.Errorf("translate input root: %w", err)
	}

	// Store a copy of the Action that refers to them.
	act, err := e.cas.Action(action.Fn, action.ActionDigest)
	if err != nil {
		return nil, nil, fmt.Errorf("load Action to forward: %w", err)
	}
	act.CommandDigest = cmdDigest.Proto()
	act.InputRootDigest = inputRoot.Proto()
	actBytes, err := proto.Marshal(act)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal Action to forward: %w", err)
	}
	actDigest, err := e.cas.Put(execFn, actBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("store Action to forward: %w", err)
	}

	// Return a copy of action that refers to them, and the blobs that it
	// needs.
	fwd := *action
	fwd.Fn = execFn
	fwd.ActionDigest = actDigest
	fwd.CommandDigest = cmdDigest
	fwd.InputRootDigest = inputRoot
	fwd.InputTrie = nil
	inputs, err := e.collectTranslatedInputDigests(action, &fwd)
	if err != nil {
		return nil, nil, err
	}
	return &fwd, inputs, nil
}

// ensurePresent uploads every blob in digests that the upstream CAS lacks,
// trusting the presence cache for the digests it confirms. Each digest falls
// into one of three buckets:
//   - confirmed present by the presence cache: nothing to do.
//   - claimed by another goroutine: wait for its check or upload.
//   - claimed by this call: FindMissingBlobs, then upload as needed.
//
// Concurrent calls with overlapping digests therefore don't duplicate
// FindMissingBlobs RPCs or uploads.
func (e *Executor) ensurePresent(ctx context.Context, fn digest.Function, digests []digest.Digest) error {
	// Claim the digests. Claims still in newBlobs at return were never
	// resolved, typically because an RPC failed; settle them as failed so
	// that waiters don't block.
	newBlobs, pendingBlobs := e.claimDigests(fn, digests)
	defer e.settleAll(fn, newBlobs, errUploadAborted)

	// Check and upload the claimed digests, then wait for the others.
	if err := e.uploadClaimed(ctx, fn, newBlobs); err != nil {
		return err
	}
	return e.waitPending(ctx, pendingBlobs)
}

// uploadClaimed runs FindMissingBlobs over every digest the caller owns
// (newBlobs), uploads the ones the upstream reports as missing, and settles
// the corresponding uploadOps with success, removing them from newBlobs.
// Digests that turn out to be present upstream are settled without an
// upload, so waiters in other goroutines can proceed.
//
// On error, the claims not yet settled stay in newBlobs, and the caller must
// settle them as failed so that waiters see an error instead of blocking.
func (e *Executor) uploadClaimed(ctx context.Context, fn digest.Function, newBlobs map[digest.Digest]*uploadOp) error {
	if len(newBlobs) == 0 {
		return nil
	}

	// Ask the upstream which claimed digests it is missing.
	toCheck := slices.Collect(maps.Keys(newBlobs))
	missing, err := e.findMissing(ctx, fn, toCheck)
	if err != nil {
		return fmt.Errorf("find missing inputs: %w", err)
	}

	// Settle the digests the upstream already has.
	missingSet := make(map[digest.Digest]struct{}, len(missing))
	for _, d := range missing {
		missingSet[d] = struct{}{}
	}
	for d, uop := range newBlobs {
		if _, m := missingSet[d]; !m {
			e.settleClaim(fn, d, uop, nil)
			delete(newBlobs, d)
		}
	}
	if len(missing) == 0 {
		return nil
	}

	// Upload the missing digests and settle their claims.
	slog.Info("upstreamexec: uploading missing inputs",
		"count", len(missing), "claimed", len(toCheck))
	if err := e.upload(ctx, fn, missing); err != nil {
		return fmt.Errorf("upload missing inputs: %w", err)
	}
	e.settleAll(fn, newBlobs, nil)
	return nil
}

// executeAndWait submits an Execute request and reads the operation stream
// until the final Done operation arrives, then unwraps the ExecuteResponse.
// Missing blobs yield *upstreamMissingBlobsError, whether the upstream reports
// them in the ExecuteResponse or as the status of the call.
//
// If the stream to the upstream breaks mid-action, the error is returned and
// the client retries the whole Execute; the upstream operation is not resumed
// with WaitExecution.
func (e *Executor) executeAndWait(ctx context.Context, fn digest.Function, actionDigest *repb.Digest, skipCacheLookup bool) (*repb.ActionResult, error) {
	// Open the stream under a cancelable context, so that drainStream can
	// unblock a server that never closes it and the deferred cancel tears it
	// down once the result is in hand.
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := e.execClient.Execute(streamCtx, &repb.ExecuteRequest{
		InstanceName:    e.instanceName,
		ActionDigest:    actionDigest,
		SkipCacheLookup: skipCacheLookup,
		DigestFunction:  fn.Value(),
	})
	if err != nil {
		return nil, executeCallError(fn, "Execute", err)
	}

	// Read operations until the final one.
	for {
		op, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil, errors.New("Execute stream ended without a Done operation")
		}
		if err != nil {
			return nil, executeCallError(fn, "Execute recv", err)
		}
		if !op.GetDone() {
			// Non-final operations only carry progress metadata; there is
			// nothing to act on.
			continue
		}

		// Drain the stream so that gRPC sees the server's trailers and EOF
		// and reports a clean close instead of Canceled when the deferred
		// cancel fires. Any operation after Done violates the protocol, but
		// the valid final operation is already in hand, so only warn.
		extra := 0
		clean := drainStream(defaultStreamDrainTimeout, cancel, func() {
			for {
				if _, err := stream.Recv(); err != nil {
					return
				}
				extra++
			}
		})
		if !clean {
			slog.Warn("upstreamexec: stream drain after Execute Done timed out",
				"name", op.GetName(), "timeout", defaultStreamDrainTimeout)
		}
		if extra > 0 {
			slog.Warn("upstreamexec: server sent extra operations after Done",
				"name", op.GetName(), "extra", extra)
		}
		return unwrapExecuteResponse(fn, op)
	}
}

// executeCallError converts an error of the upstream Execute call into the
// error executeAndWait returns: *upstreamMissingBlobsError if its status
// reports missing blobs under fn, and otherwise err wrapped with what.
func executeCallError(fn digest.Function, what string, err error) error {
	if st, ok := status.FromError(err); ok {
		if mb := parseMissingBlobsStatus(fn, st.Proto()); mb != nil {
			return mb
		}
	}
	return fmt.Errorf("%s: %w", what, err)
}

// unwrapExecuteResponse extracts the ActionResult from a Done Operation. An
// action that ran and exited non-zero is a successful result. A failure in
// Operation.error yields that status as an error. A failed
// ExecuteResponse.status yields *upstreamMissingBlobsError if it reports
// missing blobs under fn, a *model.TimeoutError with the partial result if it
// is DEADLINE_EXCEEDED, and otherwise a gRPC status error with the upstream's
// code.
func unwrapExecuteResponse(fn digest.Function, op *longrunningpb.Operation) (*repb.ActionResult, error) {
	// Reject a failed operation. REAPI forbids an upstream to set
	// Operation.error, but keep the code of one that does.
	if errStatus := op.GetError(); errStatus != nil {
		return nil, status.ErrorProto(errStatus)
	}

	// Decode the ExecuteResponse.
	respAny := op.GetResponse()
	if respAny == nil {
		return nil, errors.New("upstream Execute Done operation had no response")
	}
	var resp repb.ExecuteResponse
	if err := proto.Unmarshal(respAny.Value, &resp); err != nil {
		return nil, fmt.Errorf("unmarshal ExecuteResponse: %w", err)
	}

	// Map a failed status. Missing upstream blobs get their own error type
	// so that Execute can re-upload them; it must not be a
	// *blobstore.MissingBlobsError, which reports blobs missing from the
	// local CAS to the client.
	if resp.Status != nil && codes.Code(resp.Status.Code) != codes.OK {
		if mb := parseMissingBlobsStatus(fn, resp.Status); mb != nil {
			return nil, mb
		}
		// Pass a timeout on as a *model.TimeoutError, so that the execution
		// service reports it like a local one.
		if codes.Code(resp.Status.Code) == codes.DeadlineExceeded {
			return nil, &model.TimeoutError{Result: resp.Result}
		}
		return nil, status.Errorf(codes.Code(resp.Status.Code),
			"upstream Execute failed: %s", resp.Status.Message)
	}
	if resp.Result == nil {
		return nil, errors.New("upstream ExecuteResponse missing Result")
	}
	return resp.Result, nil
}

// upstreamMissingBlobsError is returned when the upstream rejected Execute
// because it doesn't have one or more referenced blobs. Unlike
// blobstore.MissingBlobsError, which reports blobs missing from the local
// CAS and becomes FAILED_PRECONDITION for the client, it never leaves the
// package. Execute restores the action's inputs from the local CAS and
// retries once, and recoverMissingAndRetry turns a second report into an
// Internal error.
type upstreamMissingBlobsError struct {
	blobs []digest.Digest
	msg   string
}

// Error implements error.
func (e *upstreamMissingBlobsError) Error() string {
	return fmt.Sprintf("upstream missing %d blob(s): %s", len(e.blobs), e.msg)
}

// parseMissingBlobsStatus extracts digests from a FAILED_PRECONDITION
// status whose details carry one or more PreconditionFailure entries with
// MISSING violations. It returns nil if the status doesn't match this shape.
func parseMissingBlobsStatus(fn digest.Function, s *rpcstatuspb.Status) *upstreamMissingBlobsError {
	if codes.Code(s.GetCode()) != codes.FailedPrecondition {
		return nil
	}
	var blobs []digest.Digest
	for _, det := range s.GetDetails() {
		var pf errdetailpb.PreconditionFailure
		if err := det.UnmarshalTo(&pf); err != nil {
			continue
		}
		for _, v := range pf.GetViolations() {
			if v.GetType() != "MISSING" {
				continue
			}
			d, ok := parseBlobSubject(fn, v.GetSubject())
			if !ok {
				continue
			}
			blobs = append(blobs, d)
		}
	}
	if len(blobs) == 0 {
		return nil
	}
	return &upstreamMissingBlobsError{blobs: blobs, msg: s.GetMessage()}
}

// parseBlobSubject parses a "blobs/{digest_function/}{hash}/{size}"
// PreconditionFailure Subject into a digest under fn. The digest-function
// segment is optional even for the non-legacy functions (servers differ);
// when present it must name fn. It returns ok=false if the format doesn't
// match.
func parseBlobSubject(fn digest.Function, subject string) (digest.Digest, bool) {
	parts := strings.Split(subject, "/")
	if len(parts) == 4 && parts[1] == fn.String() {
		parts = append(parts[:1], parts[2:]...)
	}
	if len(parts) != 3 || parts[0] != "blobs" {
		return digest.Digest{}, false
	}
	size, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return digest.Digest{}, false
	}
	d, err := fn.Validate(parts[1], size)
	if err != nil {
		return digest.Digest{}, false
	}
	return d, true
}

// recoverMissingAndRetry handles an upstream report of missing blobs by
// restoring inputs, the blobs that the upstream needs to run the forwarded
// action fwd (see prepareUpstreamAction), in the upstream CAS and retrying
// Execute of fwd once. A report may name only some of the missing blobs:
// Kajiya, for example, reports a missing Action or Command alone, and leaves
// out what lies below a missing directory. So recovery drops what the
// presence cache confirms about every input, checks them all with
// FindMissingBlobs, and uploads the missing ones.
//
// If the local CAS lacks a reported blob too, it fails without retrying,
// because neither a retry nor passing the condition through would help. If
// the retry reports missing blobs again, it fails with codes.Internal. The
// upstream has just reported every input present or accepted its upload, so
// passing FAILED_PRECONDITION through would make the client re-upload blobs
// that the local CAS already has.
//
// The recheck goes through the same claim protocol as Execute's upload phase,
// so concurrent Execute calls recovering from the same eviction share each
// check and upload.
func (e *Executor) recoverMissingAndRetry(ctx context.Context, fwd *model.Action, inputs []digest.Digest, mbErr *upstreamMissingBlobsError) (*repb.ActionResult, error) {
	// Check that the local CAS has every reported blob.
	var stillMissing []digest.Digest
	for _, d := range mbErr.blobs {
		if !e.cas.Has(fwd.Fn, d) {
			stillMissing = append(stillMissing, d)
		}
	}
	if len(stillMissing) > 0 {
		return nil, fmt.Errorf("upstream Execute missing %d blob(s) that the local CAS lacks too: %v",
			len(stillMissing), stillMissing)
	}
	slog.Warn("upstreamexec: upstream reported blobs missing; restoring the inputs",
		"reported", len(mbErr.blobs), "inputs", len(inputs), "action", fwd.ActionDigest)

	// Forget the confirmed presence of the inputs and establish it again.
	// Only a confirmed entry is removed: an in-flight *uploadOp belongs to
	// another Execute that is establishing presence right now, and removing
	// it would let this call upload the same blob a second time. If a
	// concurrent Execute recovers too, only one of them wins each digest's
	// LoadOrStore and the others wait on the winner's uploadOp.
	for _, d := range inputs {
		e.knownPresent.CompareAndDelete(fnDigest{fwd.Fn, d}, true)
	}
	if err := e.ensurePresent(ctx, fwd.Fn, inputs); err != nil {
		return nil, fmt.Errorf("restore inputs after upstream missing-blobs: %w", err)
	}

	// Retry Execute.
	ar, err := e.executeAndWait(ctx, fwd.Fn, fwd.ActionDigest.Proto(), fwd.SkipCacheLookup)
	if mbErr, ok := errors.AsType[*upstreamMissingBlobsError](err); ok {
		return nil, status.Errorf(codes.Internal, "upstream still reports blobs missing after the proxy restored the inputs: %v", mbErr)
	}
	return ar, err
}
