// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"syscall"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/scandeps"
)

var errNeedPreproc = errors.New("need to preproc")
var errRemoteExecDisabled = errors.New("remote exec disabled")

// ToomanyFallbackError is an error when it detects too many fallback, exceeding the limit.
type TooManyFallbackError struct {
	Action    digest.Digest
	Fallbacks int64
	Limit     int64
	Err       error
}

func (e TooManyFallbackError) Error() string {
	if e.Limit == 0 {
		return fmt.Sprintf("%s no-fallback: %v", e.Action, e.Err)
	}
	return fmt.Sprintf("%s fallback %d exceeds limit %d: %v", e.Action, e.Fallbacks, e.Limit, e.Err)
}

func (e TooManyFallbackError) Unwrap() error {
	return e.Err
}

func (b *Builder) remoteClaimFallbackIfAllowed(ctx context.Context, step *Step, err error) (bool, error) {
	output := step.outputPaths[0]
	var fallbackReported bool
	fallbackReport := func(category string) {
		if fallbackReported {
			return
		}
		slog.ErrorContext(ctx, "remote-exec failed, fallback to local",
			"category", category,
			"digest", step.cmd.ActionDigest(),
			"output", output,
			"siso_config", step.def.RuleName(),
			"gn_target", step.def.Binding("gn_target"),
			"err", err)
		fallbackReported = true
	}
	if errors.Is(err, context.Canceled) || ctx.Err() != nil {
		return false, err
	}
	if isLookupFailure(err) {
		return false, err
	}
	if errors.Is(err, reapi.ErrBadPlatformContainerImage) {
		return false, fmt.Errorf("remote-exec %s failed: %w", step.cmd.ActionDigest(), err)
	}
	switch errCode := status.Code(err); errCode {
	case codes.PermissionDenied,
		codes.Unauthenticated,
		codes.InvalidArgument,
		codes.FailedPrecondition:
		return false, fmt.Errorf("remote-exec %s failed: %w", step.cmd.ActionDigest(), err)
	case codes.Canceled:
		if errors.Is(ctx.Err(), context.Canceled) {
			return false, fmt.Errorf("remote-exec %s canceled: %w", step.cmd.ActionDigest(), err)
		}
	case codes.Unknown:
	default:
		fallbackReport(fmt.Sprintf("fallback-on-%s", errCode))
	}
	if errors.Is(err, context.DeadlineExceeded) {
		fallbackReport("fallback-on-deadline-exceeded")
	}
	if errors.Is(err, errNotRelocatable) {
		slog.ErrorContext(ctx, "not relocatable", "err", err)
		return false, fmt.Errorf("remote-exec %s failed: %w", step.cmd.ActionDigest(), err)
	}
	if errors.Is(err, errNotInsideWorkspace) {
		slog.ErrorContext(ctx, "not remote executable: use use_system_inputs or put them inside workspace", "err", err)
		return false, fmt.Errorf("remote-exec %s failed: %w", step.cmd.ActionDigest(), err)
	}
	if _, ok := errors.AsType[DepsError](err); ok {
		slog.ErrorContext(ctx, "deps error", "err", err)
		return false, fmt.Errorf("remote-exec %s failed: %w", step.cmd.ActionDigest(), err)
	}
	if eerr, ok := errors.AsType[execute.ExitError](err); ok {
		// report compile fail early to developers.
		preferNoFallbackOnExecErr := len(step.cmd.Stdout())+len(step.cmd.Stderr()) > 0
		switch {
		case eerr.ExitCode == 137:
			// we still see unexpected SIGKILL (OOM?)
			fallbackReport("fallback-on-SIGKILL")
		case experiments.Enabled("fallback-on-exec-error", "remote exec %s failed: %v", step.cmd.ActionDigest(), err):
		case preferNoFallbackOnExecErr:
			return false, fmt.Errorf("remote-exec %s failed: %w", step.cmd.ActionDigest(), err)
		}
		fallbackReport(fmt.Sprintf("fallback-on-exec-error-%d", eerr.ExitCode))
	}
	if errors.Is(err, scandeps.ErrTooSlow) {
		fallbackReport("fallback-on-scandeps-slow")
	}
	if errors.Is(err, syscall.ENOSPC) {
		return false, fmt.Errorf("remote-exec %s failed: out-of-disk-space: %w", step.cmd.ActionDigest(), err)
	}
	if errors.Is(err, errFlushOutput) {
		fallbackReport("fallback-on-output-error")
	}
	fallbackReport("fallback-on-other")
	if n := b.numFallback.Add(1); n >= b.maxFallbackAllowed {
		return false, fmt.Errorf("remote-exec %w", TooManyFallbackError{
			Action:    step.cmd.ActionDigest(),
			Fallbacks: n,
			Limit:     b.maxFallbackAllowed,
			Err:       err,
		})
	}
	return true, nil
}

// fallbackLocal falls back to local execution after remote failure err
// if remoteClaimFallbackIfAllowed permits; otherwise it returns the
// step failure error.
func (b *Builder) fallbackLocal(ctx context.Context, step *Step, err error) error {
	ok, ferr := b.remoteClaimFallbackIfAllowed(ctx, step, err)
	if !ok {
		return ferr
	}
	b.setupFallback(ctx, step, err)
	return b.execLocal(ctx, step)
}

func (b *Builder) setupFallback(ctx context.Context, step *Step, err error) {
	b.progressStepFallback(step)
	step.metrics.IsRemote = false
	step.metrics.Cached = false
	step.metrics.Fallback = true
	res := cmdOutput(ctx, cmdOutputResultFALLBACK, step.cmd, b.reapiclient.Instance(), step.def.Binding("command"), step.def.RuleName(), err)
	b.logOutput(res, false)
	// Preserve remote action result and error.
	ar, _ := step.cmd.ActionResult()
	step.cmd.SetRemoteFallbackResult(ar, err)
	step.cmd.AuxiliaryOutputDigests = nil
}

// allowFastLocal reports whether step may use fast-local execution.
// When a weights file is loaded and more remote-eligible steps are active
// than fastLocalSema can run locally, steps whose intrinsic weight exceeds
// fastLocalMaxWeight stay on remote execution, except previously-failed
// targets marked with math.MaxInt (> maxStepWeight). Small interactive
// edit-compile loops within fastLocalSema.Capacity() keep fast-local even
// for heavy steps.
func (b *Builder) allowFastLocal(step *Step) bool {
	if b.fastLocalSema == nil {
		return false
	}
	if b.fastLocalMaxWeight > 0 &&
		int(b.activeRemote.Load()) > b.fastLocalSema.Capacity() &&
		step.ownWeight > b.fastLocalMaxWeight &&
		step.ownWeight <= maxStepWeight {
		return false
	}
	return true
}

// cacheHitFailed reports whether a non-lookup error from execRemoteCache
// means a cache hit had unusable outputs and Execute should be skipped
// (since Execute would return the same cached result). Remote-cache-only
// builds treat it as a miss and run locally.
func (b *Builder) cacheHitFailed(err error) bool {
	return b.reExecEnable && !isCacheMiss(err)
}

// runRemote runs step with using remote apis.
//
//  1. for initial steps of startLocal, run locally.
//  2. Check remote cache with deps log if available.
//  3. If local resource is idle, run locally.
//  4. Otherwise, try running a remote execution with deps log.
//  5. If it failed, it will retry a remote execution with deps scan.
//  6. If it still failed, it will fallback to local execution.
//
// - Before each remote exec, it checks remote cache before running.
// - The fallbacks can be disabled via experiment flags.
func (b *Builder) runRemote(ctx context.Context, step *Step) error {
	b.activeRemote.Add(1)
	defer b.activeRemote.Add(-1)

	preprocErr := errNeedPreproc
	needCheckCache := true
	cacheCheck := b.cache != nil && b.reCacheEnableRead && !step.cmd.SkipCacheLookup
	strictRemote := step.def.Binding("strict_remote") == "true"
	startLocal := !strictRemote && b.startLocalCounter.Add(-1) >= 0
	if startLocal {
		// no cacheCheck as startlocal for incremental build
		// will build modified code, and not expect cache hit (?)
		slog.InfoContext(ctx, "start local", "desc", step.cmd.Desc)
		err := b.execLocal(ctx, step)
		step.metrics.StartLocal = true
		return err
	} else if !strictRemote && b.fastLocalSema != nil && int(b.progress.numLocal.Load()) < b.fastLocalSema.Capacity() {
		// TODO: skip check cache when step is too new and can't expect cache hit?
		if cacheCheck {
			if b.allowTwoPhaseCaching(step) {
				ok, err := b.twoPhaseCachingLookup(ctx, step)
				if ok {
					return err
				}
				if ce, ok := errors.AsType[twoPhaseCacheExecError](err); ok && b.cacheHitFailed(ce.err) {
					return b.fallbackLocal(ctx, step, ce.err)
				}
			}
			slog.InfoContext(ctx, "check cache before fast local")
			preprocErr = preprocCmd(ctx, b, step)
			if isLookupFailure(preprocErr) {
				return preprocErr
			}
			if step.cmd.Pure && len(step.cmd.Platform) > 0 && preprocErr == nil {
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
				needCheckCache = false
			}
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if b.allowFastLocal(step) {
			if ctx, done, err := b.fastLocalSema.TryAcquire(ctx); err == nil {
				var err error
				defer func() { done(err) }()
				slog.InfoContext(ctx, "fast local", "desc", step.cmd.Desc)
				// TODO: detach remote for future cache hit.
				err = b.execLocal(ctx, step)
				step.metrics.FastLocal = true
				return err
			}
		}
	}
	if errors.Is(preprocErr, errNeedPreproc) {
		if cacheCheck && b.allowTwoPhaseCaching(step) {
			ok, err := b.twoPhaseCachingLookup(ctx, step)
			if ok {
				return err
			}
			if ce, ok := errors.AsType[twoPhaseCacheExecError](err); ok && b.cacheHitFailed(ce.err) {
				return b.fallbackLocal(ctx, step, ce.err)
			}
		}
		preprocErr = preprocCmd(ctx, b, step)
	}
	err := preprocErr
	if err == nil {
		err = b.runRemoteStep(ctx, step, needCheckCache && cacheCheck)
	}
	if err != nil {
		if errors.Is(err, errRemoteExecDisabled) {
			return b.execLocal(ctx, step)
		}
		return b.fallbackLocal(ctx, step, err)
	}
	if ctx.Err() == nil && b.allowCacheWrite(step) && step.metrics.TwoPhaseCachingKey != "" {
		err := b.twoPhaseCaching.Add(ctx, step.metrics.TwoPhaseCachingKey, step)
		if err != nil {
			slog.WarnContext(ctx, "two phase caching: add", "err", err)
		}
	}
	return nil
}

func (b *Builder) runRemoteStep(ctx context.Context, step *Step, cacheCheck bool) error {
	if len(step.cmd.Platform) == 0 {
		return fmt.Errorf("no remote available (missing platform property)")
	}
	if cacheCheck {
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
			return err
		}
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if !b.reExecEnable {
		return errRemoteExecDisabled
	}
	return b.execRemote(ctx, step)
}
