// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/o11y/trace"
)

type raceResultType int

const (
	raceRemote raceResultType = iota
	raceLocal
	raceCanceled
	raceRemoteFallback
)

type raceResult struct {
	resultType raceResultType
	err        error
}

// runRacing runs a step with local and remote execution in parallel.
// Whichever finishes first wins; the loser is cancelled.
// If the remote side fails (during execution or while post-processing
// its result: downloading outputs, updating deps, or flushing outputs
// to the local disk), it falls back to local execution when
// remoteClaimFallbackIfAllowed permits; otherwise the step fails.
func (b *Builder) runRacing(ctx context.Context, step *Step) error {
	ctx, span := trace.NewSpan(ctx, "racing")
	defer span.Close(nil)

	// for local action, two phase caching is done in execLocal.
	if b.allowRemote(step) && b.allowTwoPhaseCaching(step) {
		ok, err := b.twoPhaseCachingLookup(ctx, step)
		if ok {
			return err
		}
		if ce, ok := errors.AsType[twoPhaseCacheExecError](err); ok && b.cacheHitFailed(ce.err) {
			return b.fallbackLocal(ctx, step, ce.err)
		}
	}
	preprocErr := preprocCmd(ctx, b, step)
	if isLookupFailure(preprocErr) {
		return preprocErr
	}
	if preprocErr != nil {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		// Can't determine inputs for remote - just run locally.
		slog.InfoContext(ctx, "racing: preproc failed, local only", "err", preprocErr)
		return b.execLocal(ctx, step)
	}
	dedupInputs(ctx, step.cmd)

	// Check remote cache with full deps.
	if b.cache != nil && b.reCacheEnableRead && !step.cmd.SkipCacheLookup {
		err := b.execRemoteCache(ctx, step)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		logCacheCheckError(ctx, err)
		if isLookupFailure(err) {
			return err
		}
		if b.cacheHitFailed(err) {
			// Execute would return the same result.
			return b.fallbackLocal(ctx, step, err)
		}
	}
	if ctx.Err() != nil {
		// The step can't run, and execRemoteCache leaves the inputs
		// of a step with DirTrees unexpanded then, so don't clone it
		// to race it.
		return context.Cause(ctx)
	}

	if !b.reExecEnable {
		// Remote execution disabled - just run locally.
		return b.execLocal(ctx, step)
	}

	step.metrics.Racing = true

	// Clone the step for the local racer so the two sides don't
	// interfere with each other's mutable state.
	localStep := step.Clone()

	raceCtx, raceCancel := context.WithCancel(ctx)
	defer raceCancel()
	ch := make(chan raceResult, 2)

	// Remote goroutine - only the execution phase (no updateDeps/outputs).
	// Post-processing runs after the race is decided to avoid hashFS
	// races with the local goroutine's RecordOutputsFromLocal.
	go func() {
		// raceCtx is canceled when the race decides. CAS input uploads
		// are owned by the reapi client (not by this goroutine), so
		// cancellation returns promptly without waiting for, or
		// poisoning, uploads shared with other steps. b/565765743
		err := b.execRemoteExecute(raceCtx, step)
		if isContextCanceledErr(err) {
			ch <- raceResult{resultType: raceCanceled, err: err}
			return
		}
		if err == nil {
			if result, _ := step.cmd.ActionResult(); result != nil && result.GetExitCode() != 0 {
				err = execute.ExitError{ExitCode: int(result.GetExitCode())}
			}
		}
		ch <- raceResult{resultType: raceRemote, err: err}
	}()

	// Local goroutine - full execLocal (including post-processing).
	go func() {
		err := b.execLocal(raceCtx, localStep)
		if isContextCanceledErr(err) {
			ch <- raceResult{resultType: raceCanceled, err: err}
			return
		}
		ch <- raceResult{resultType: raceLocal, err: err}
	}()

	// Wait for the first non-canceled result.
	first := <-ch
	if first.resultType == raceRemote && first.err != nil {
		if ok, err := b.remoteClaimFallbackIfAllowed(ctx, step, first.err); ok {
			b.setupFallback(ctx, step, first.err)
			first.resultType = raceRemoteFallback
		} else {
			first.err = err
		}
	}

	// Determine the winner.
	var winner raceResult
	switch first.resultType {
	case raceCanceled:
		// First result was a cancellation (e.g. couldn't acquire
		// semaphore, or the build is shutting down).
		// Wait for the second result instead.
		winner = <-ch
		// Both goroutines have now sent their results;
		// defer raceCancel() handles cleanup.
	case raceRemoteFallback:
		// Remote failed, and we are falling back to local.
		// Do not cancel local, wait for it to finish.
		winner = <-ch
	default:
		if first.resultType == raceLocal && isKilledBySignal(first.err) {
			// The local racer was killed by a signal, most likely by the
			// kernel OOM killer (with the oom-score-adj experiment, local
			// actions run with oom_score_adj=1000, so they are picked before
			// siso). The remote racer is unaffected, so let it finish instead
			// of failing the step. b/571235311
			slog.WarnContext(ctx, "racing: local killed, waiting for remote", "err", first.err)
			second := <-ch
			switch {
			case second.resultType == raceRemote && second.err == nil:
				winner = second
			case second.resultType == raceRemote && ctx.Err() == nil:
				// Remote failed too: same policy as any other remote failure.
				ok, ferr := b.remoteClaimFallbackIfAllowed(ctx, step, second.err)
				if !ok {
					winner = raceResult{resultType: raceRemote, err: ferr}
					break
				}
				b.setupFallback(ctx, step, second.err)
				// The local racer already died above, so re-run the step
				// locally as the fallback.
				return b.execLocal(ctx, step)
			default:
				winner = first
			}
			break
		}
		// Cancel the loser.
		raceCancel()
		// Wait for the second goroutine to finish before returning,
		// so we don't leak goroutines that hold semaphore slots.
		<-ch
		winner = first
	}

	switch winner.resultType {
	case raceRemote:
		step.metrics.RacingWinner = "remote"
		slog.InfoContext(ctx, "racing: remote won")

		if winner.err != nil {
			// The remote goroutine already ran remoteClaimFallbackIfAllowed
			// and was denied fallback. Fetch stdout/stderr for the failure
			// report and fail the step.
			return b.execRemoteDownload(ctx, step, winner.err)
		}

		// Post-process the remote result. Any failure here (downloading
		// outputs, updating deps, missing outputs, or flushing outputs to
		// the local disk) falls back to local execution, like runRemote does.

		// Download outputs and stdout/stderr now.
		if err := b.execRemoteDownload(ctx, step, nil); err != nil {
			return b.fallbackLocal(ctx, step, err)
		}
		// Re-record the remote outputs so updateDeps and b.outputs see the
		// correct state. RecordOutputs forgets them first, discarding any
		// stale on-disk state left by the canceled local racer.
		if err := step.cmd.RecordOutputs(ctx, step.cmd.HashFS.DataSource(), time.Now()); err != nil {
			return b.fallbackLocal(ctx, step, err)
		}
		// Update deps from the remote result (gcc depsfile / msvc showIncludes).
		if err := b.updateDeps(ctx, step); err != nil {
			return b.fallbackLocal(ctx, step, err)
		}
		// Flush the outputs to the local disk.
		if err := b.outputs(ctx, step); err != nil {
			return b.fallbackLocal(ctx, step, err)
		}
		if ctx.Err() == nil && b.allowCacheWrite(step) && step.metrics.TwoPhaseCachingKey != "" {
			err := b.twoPhaseCaching.Add(ctx, step.metrics.TwoPhaseCachingKey, step)
			if err != nil {
				slog.WarnContext(ctx, "two phase caching: add", "err", err)
			}
		}
		return nil

	case raceLocal:
		step.metrics.RacingWinner = "local"
		step.metrics.IsRemote = false
		step.metrics.IsLocal = true
		if step.metrics.Fallback {
			slog.InfoContext(ctx, "racing: local fallback finished")
		} else {
			slog.InfoContext(ctx, "racing: local won")
		}
		// Copy stdout/stderr and action result even if it failed,
		// so the caller can report the failure details.
		if stdout := localStep.cmd.Stdout(); len(stdout) > 0 {
			step.cmd.StdoutWriter().Write(stdout)
		}
		if stderr := localStep.cmd.Stderr(); len(stderr) > 0 {
			step.cmd.StderrWriter().Write(stderr)
		}
		step.adoptRacingLocalResult(localStep)
		result, cached := localStep.cmd.ActionResult()
		step.cmd.SetActionResult(result, cached)

		if winner.err != nil {
			return winner.err
		}
		// Local outputs are already on disk - no need to call
		// b.outputs(), b.updateDeps(), or b.checkLocalOutputs()
		// since execLocal already did all of that on localStep.
		return nil

	default:
		// Both were canceled - parent context was canceled.
		slog.WarnContext(ctx, "racing: both sides canceled")
		return winner.err
	}
}

// adoptRacingLocalResult copies the local racer clone's execution result
// back onto the original step after the local side wins a race. The
// weighted duration is derived from the original step, which is the one
// the progress ticker accumulated it on.
func (step *Step) adoptRacingLocalResult(localStep *Step) {
	step.metrics.copyExecResult(&localStep.metrics)
	step.state.copyExecResult(localStep.state)
	step.metrics.WeightedDuration = IntervalMetric(step.getWeightedDuration())
}

// isContextCanceledErr reports whether err wraps context.Canceled or
// a gRPC status with code Canceled.  gRPC wraps context.Canceled into
// a status error whose Is method does not match context.Canceled, so
// errors.Is alone is insufficient.  This also catches cancellation
// errors propagated through shared infrastructure (e.g. CAS upload
// ops) where a different goroutine's context was canceled.
func isContextCanceledErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	// Unwrap through fmt.Errorf %w chains to find a gRPC status error.
	var se interface{ GRPCStatus() *status.Status }
	if errors.As(err, &se) {
		return se.GRPCStatus().Code() == codes.Canceled
	}
	return false
}

// isKilledBySignal reports whether err is a local command exit caused by a
// signal, e.g. SIGKILL from the kernel OOM killer. localexec and sandbox
// wrappers such as nsjail exit with 128+signal (137 for SIGKILL).
func isKilledBySignal(err error) bool {
	eerr, ok := errors.AsType[execute.ExitError](err)
	if !ok {
		return false
	}
	return eerr.ExitCode == -1 || eerr.ExitCode == 128+9 // 9: SIGKILL
}
