// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/o11y/trace"
	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/reapi/retry"
)

// execRemoteExecute runs the remote execution phase without post-processing.
// It handles retry, semaphore acquisition, and remote execution,
// but does NOT download outputs or stdout/stderr.
//
// Canceling ctx (e.g. when the local racer wins) makes this return
// promptly even while CAS input uploads are in flight; the uploads are
// owned by the reapi client and keep running for other steps.
func (b *Builder) execRemoteExecute(ctx context.Context, step *Step) error {
	ctx, span := trace.NewSpan(ctx, "exec-remote-execute")
	defer span.Close(nil)
	if step.dirTreeInputs != nil {
		// The remote execution uploads the input tree of the flat
		// inputs.
		ensureExpanded(ctx, b, step)
	}
	noFallback := !b.localFallbackEnabled(step)
	var timeout time.Duration
	if noFallback {
		// In no-fallback mode, remote execution will be tried 4 times at most.
		// Since an execution sets cmd.Timeout * 2 as action timeout, the 2nd try might be deduplicated by RBE scheduler. 3rd or 4th try should successfully restart a new execution.
		// Alternatively, Siso could avoid extending action timeout in no-fallback mode.
		// However, this will lose the opportunity to cache long actions.
		timeout = step.cmd.Timeout * 4
	}
	slog.LogAttrs(ctx, slog.LevelInfo, "exec remote execute", slog.String("desc", step.cmd.Desc))
	phase := stepRemoteRun
	var reExecDur time.Duration
	var backoff retry.ExponentialBackoff
	if b.reapiclient != nil {
		backoff.MaxRetries = b.reapiclient.MaxRetries()
	}
	return backoff.Do(ctx, func() error {
		step.setPhase(phase.wait())
		// When and how long the attempt took.
		// Stays zero if sema is never entered (e.g. due to cancel)
		var attemptStart time.Time
		var attemptDur time.Duration
		err := b.remoteSema.Do(ctx, step.weight, func(ctx context.Context) error {
			step.setPhase(phase)
			if phase == stepRetryRun {
				step.metrics.RemoteRetry++
				b.progressStepRetry(step)
			}
			attemptStart = time.Now()
			b.actionStartedTime(step, attemptStart)
			slog.LogAttrs(ctx, slog.LevelInfo, "step state: remote exec", slog.String("phase", phase.String()))
			phase = stepRetryRun
			result, cached, err := b.remoteExec.Execute(ctx, step.cmd)
			step.setPhase(stepOutput)
			step.metrics.IsRemote = true
			if !cached {
				b.updateREStat(result, err)
			}
			if err == nil && !validateRemoteActionResult(result) {
				slog.ErrorContext(ctx, "no outputs in action result; retry without cache lookup", "bug", "b/350360391")
				res := cmdOutput(ctx, cmdOutputResultRETRY, step.cmd, b.reapiclient.Instance(), step.def.Binding("command"), step.def.RuleName(), err)
				b.logOutput(res, false)
				step.metrics.RemoteRetry++
				step.cmd.SkipCacheLookup = true
				step.setPhase(phase)
				result, cached, err = b.remoteExec.Execute(ctx, step.cmd)
				step.setPhase(stepOutput)
				step.metrics.IsRemote = true
				if !cached {
					b.updateREStat(result, err)
				}
				if err == nil && !validateRemoteActionResult(result) {
					slog.ErrorContext(ctx, "no outputs in action result again", "bug", "b/350360391")
				}
			}
			if cached {
				step.metrics.Cached = true
			}
			step.enforceDepfileOnlyPromotes = b.enforceDepfileOnlyPromotes(ctx, step.def)
			// Simulates cache miss by sleeping for the remote execution time.
			// This is to match the total execution time with the actual remote execution
			// even when it hits the cache in RBE.
			if cached && experiments.Enabled("simulate-remote-cache-misses", "simulate cache miss") {
				step.metrics.Cached = false
				md := result.GetExecutionMetadata()
				if md != nil {
					execDur := md.GetWorkerCompletedTimestamp().AsTime().Sub(md.GetWorkerStartTimestamp().AsTime())
					elapsed := time.Since(attemptStart)
					sleepDur := execDur - elapsed
					if sleepDur > 0 {
						slog.InfoContext(ctx, "simulate cache miss in execRemote", "sleep", sleepDur)
						select {
						case <-ctx.Done():
							return context.Cause(ctx)
						case <-time.After(sleepDur):
						}
					}
				} else {
					slog.WarnContext(ctx, "simulate cache miss: missing execution metadata in action result")
				}
			}
			attemptEnd := time.Now()
			attemptDur = attemptEnd.Sub(attemptStart)
			span.Add(ctx, trace.SpanData{
				Name:  spanExecRemoteExecAttempt,
				Start: attemptStart,
				End:   attemptEnd,
			})
			step.metrics.done(ctx, b, step, b.start)
			return err
		})
		reExecDur += attemptDur
		if code := status.Code(err); noFallback && (code == codes.DeadlineExceeded || errors.Is(err, context.DeadlineExceeded)) && reExecDur < timeout {
			slog.WarnContext(ctx, "exec remote timed out", "duration", reExecDur, "timeout", timeout, "err", err)
			err = status.Errorf(codes.Unavailable, "reapi timedout %v", err)
		}
		return err
	})
}

// execRemoteDownload downloads the results from the remote execution.
func (b *Builder) execRemoteDownload(ctx context.Context, step *Step, execErr error) error {
	ctx, span := trace.NewSpan(ctx, "exec-remote-download")
	defer span.Close(nil)
	result, cached := step.cmd.ActionResult()
	return b.remoteExec.ProcessResult(ctx, step.cmd, result, cached, execErr)
}

func (b *Builder) updateREStat(result *rpb.ActionResult, err error) {
	md := result.GetExecutionMetadata()
	if md == nil {
		return
	}
	var queueDur, workerDur, inputDur, execDur, outputDur time.Duration
	queued := md.GetQueuedTimestamp()
	workerStarted := md.GetWorkerStartTimestamp()
	if queued != nil && workerStarted != nil {
		queueDur = workerStarted.AsTime().Sub(queued.AsTime())
	}
	workerCompleted := md.GetWorkerCompletedTimestamp()
	if workerStarted != nil && workerCompleted != nil {
		workerDur = workerCompleted.AsTime().Sub(workerStarted.AsTime())
	}
	inputFetchStarted := md.GetInputFetchStartTimestamp()
	inputFetchCompleted := md.GetInputFetchCompletedTimestamp()
	if inputFetchStarted != nil && inputFetchCompleted != nil {
		inputDur = inputFetchCompleted.AsTime().Sub(inputFetchStarted.AsTime())
	}
	execStarted := md.GetExecutionStartTimestamp()
	execCompleted := md.GetExecutionCompletedTimestamp()
	if execStarted != nil && execCompleted != nil {
		execDur = execCompleted.AsTime().Sub(execStarted.AsTime())
	}
	outputUploadStarted := md.GetOutputUploadStartTimestamp()
	outputUploadCompleted := md.GetOutputUploadCompletedTimestamp()
	if outputUploadStarted != nil && outputUploadCompleted != nil {
		outputDur = outputUploadCompleted.AsTime().Sub(outputUploadStarted.AsTime())
	}
	b.reStatMu.Lock()
	defer b.reStatMu.Unlock()
	b.reSchedStat.Update(queueDur, workerDur, err != nil)
	b.reWorkerStat.Update(inputDur+outputDur, execDur, err != nil)
}

func (b *Builder) execRemote(ctx context.Context, step *Step) error {
	execErr := b.execRemoteExecute(ctx, step)

	ctx, span := trace.NewSpan(ctx, spanExecRemoteExecPostProc)
	defer span.Close(nil)

	downloadErr := b.execRemoteDownload(ctx, step, execErr)
	if downloadErr != nil {
		return downloadErr
	}
	// Record the remote outputs in hashfs.
	if err := step.cmd.RecordOutputs(ctx, step.cmd.HashFS.DataSource(), time.Now()); err != nil {
		return err
	}
	// need to update deps for remote exec for deps=gcc with depsfile,
	// or deps=msvc with showIncludes
	if err := b.updateDeps(ctx, step); err != nil {
		return err
	}
	return b.outputs(ctx, step)
}

// isCacheMiss reports whether err from execRemoteCache means that the
// cache has no result for the step. Other errors (such as timeouts) don't
// indicate a cache miss.
func isCacheMiss(err error) bool {
	return status.Code(err) == codes.NotFound
}

// cacheLookupError wraps a cache lookup failure. Because it's unknown
// whether a cached result exists, the step must not proceed.
type cacheLookupError struct {
	err error
}

func (e cacheLookupError) Error() string {
	return fmt.Sprintf("cache lookup failed: %v", e.err)
}

func (e cacheLookupError) Unwrap() error {
	return e.err
}

// isLookupFailure reports whether err is a cache or CAS lookup failure
// (no response or a non-NotFound error). Such steps must fail rather than
// fall through as a cache miss.
func isLookupFailure(err error) bool {
	if _, ok := errors.AsType[cacheLookupError](err); ok {
		return true
	}
	_, ok := errors.AsType[reapi.LookupError](err)
	return ok
}

// repeatsLookupError reports whether another step has already claimed
// reporting of a reapi.LookupError. The first caller claims it and gets
// false.
func (b *Builder) repeatsLookupError(err error) bool {
	_, ok := errors.AsType[reapi.LookupError](err)
	return ok && b.lookupErrorReported.Swap(true)
}

// logCacheCheckError logs why execRemoteCache did not return a cached result.
func logCacheCheckError(ctx context.Context, err error) {
	if isCacheMiss(err) {
		slog.LogAttrs(ctx, slog.LevelInfo, "cmd cache miss", slog.Any("err", err))
		return
	}
	slog.WarnContext(ctx, "cmd cache check failed", "err", err)
}

func (b *Builder) execRemoteCache(ctx context.Context, step *Step) (retErr error) {
	ctx, span := trace.NewSpan(ctx, spanExecRemoteCache)
	defer span.Close(nil)
	defer func() {
		if retErr != nil && step.dirTreeInputs != nil && ctx.Err() == nil {
			// The caller runs the step then (or clones it to race
			// it), which needs the flat inputs. Steps without
			// DirTrees may not be preprocessed yet (two-phase
			// cache), so they are not expanded here. Neither is a
			// step whose ctx is canceled, which can't run; the
			// paths that run steps expand them.
			ensureExpanded(ctx, b, step)
		}
	}()
	var runSpan *trace.Span
	var start time.Time
	err := b.cacheSema.Do(ctx, step.weight, func(ctx context.Context) error {
		start = time.Now()
		b.actionStartedSilent(step)
		ctx, runSpan = trace.NewSpan(ctx, spanExecRemoteCacheCheck)
		defer runSpan.Close(nil)
		if err := b.actionDigestWithDirTrees(ctx, step); err != nil {
			return err
		}
		err := b.cache.GetActionResult(ctx, step.cmd)
		if err != nil {
			if errors.Is(err, execute.ErrOutputKindMismatch) {
				slog.ErrorContext(ctx, "invalid cached action result; ignore cache lookup", "err", err)
				step.cmd.SkipCacheLookup = true
				step.cmd.SetActionResult(nil, false)
				return status.Errorf(codes.NotFound, "invalid cached action result: %v", err)
			}
			return err
		}
		if experiments.Enabled("simulate-remote-cache-misses", "simulate cache miss") {
			slog.InfoContext(ctx, "simulate cache miss in execRemoteCache")
			step.cmd.SetActionResult(nil, false)
			return status.Errorf(codes.NotFound, "simulate cache miss")
		}
		result, _ := step.cmd.ActionResult()
		// result may be nil if GetActionResult detects
		// "skip: no need to update", i.e. all outputs
		// generated by the same action digest.
		if result != nil && !validateRemoteActionResult(result) {
			slog.ErrorContext(ctx, "no outputs in action result; ignore cache lookup", "bug", "b/350360391")
			step.cmd.SkipCacheLookup = true
			step.cmd.SetActionResult(nil, false)
			return status.Error(codes.NotFound, "no output in action result")
		}
		b.progressStepCacheHit(step)
		step.metrics.Cached = true
		return nil
	})
	if err != nil {
		// An error at this point means that we will run this step, so we are still not done.
		return err
	}

	// Beyond this point, we should be marking the step done.  Do that as we leave the function.
	// TODO(b/520207778): Refactor actionStartedTime. Better to decide "real start time"
	// at the end of step so that it's easier to understand how the metrics are decided.
	// Otherwise, need to manually trace every execution strategy to understand how metrics
	// are decided for each step which is error-prone.
	actionStarted := start
	if runSpan != nil {
		actionStarted = runSpan.Start()
	}
	b.actionStartedTime(step, actionStarted)
	defer func() {
		span.Add(ctx, trace.SpanData{
			Name:  spanExecRemoteCacheRun,
			Start: start,
			End:   time.Now(),
		})
		step.metrics.done(ctx, b, step, b.start)
	}()

	// need to update deps for cache hit for deps=gcc, msvc.
	// even if cache hit, deps should be updated with gcc depsfile,
	// or with msvc showIncludes outputs.
	if err = b.updateDeps(ctx, step); err != nil {
		step.cmd.SetActionResult(nil, false)
		return err
	}
	if err = b.outputs(ctx, step); err != nil {
		step.cmd.SetActionResult(nil, false)
		return err
	}
	return nil
}
