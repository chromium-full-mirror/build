// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"log/slog"
	"os"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi"
)

type actionDirTreesStepDef interface {
	ExpandedDirTrees(context.Context, *execute.DirTreeState) (own []path.Path, trees []execute.DirTreeInput)
}

type dirTreeStepInputs struct {
	own       []path.Path
	trees     []execute.DirTreeInput
	numInputs int // exact distinct merged input count once digested
}

// dirTreeDisabled reports whether DirTree hashing is disabled by
// SISO_EXPERIMENTS=disable-dirtree, SISO_DISABLE_DIRTREE, or the deprecated
// compatibility aliases SISO_DISABLE_INPUT_GROUPS /
// SISO_DISABLE_ACTION_INPUT_GROUPS.
func dirTreeDisabled(ctx context.Context) bool {
	if experiments.Enabled("disable-dirtree", "") || os.Getenv("SISO_DISABLE_DIRTREE") != "" {
		return true
	}
	for _, name := range []string{"SISO_DISABLE_INPUT_GROUPS", "SISO_DISABLE_ACTION_INPUT_GROUPS"} {
		if os.Getenv(name) != "" {
			slog.WarnContext(ctx, "deprecated env var; disabling DirTree (use SISO_EXPERIMENTS=disable-dirtree or SISO_DISABLE_DIRTREE instead)", "env", name)
			return true
		}
	}
	return false
}

// dirTreeVerifyAll reports whether every DirTree digest should be verified
// against the flat digest, via SISO_EXPERIMENTS=verify-dirtree,
// SISO_VERIFY_DIRTREE, or the deprecated alias SISO_VERIFY_INPUT_GROUPS.
func dirTreeVerifyAll(ctx context.Context) bool {
	if experiments.Enabled("verify-dirtree", "") || os.Getenv("SISO_VERIFY_DIRTREE") != "" {
		return true
	}
	if os.Getenv("SISO_VERIFY_INPUT_GROUPS") != "" {
		slog.WarnContext(ctx, "SISO_VERIFY_INPUT_GROUPS is deprecated; verifying DirTree (use SISO_EXPERIMENTS=verify-dirtree or SISO_VERIFY_DIRTREE instead)")
		return true
	}
	return false
}

func (b *Builder) allowActionDirTrees(step *Step) (actionDirTreesStepDef, bool) {
	dtc := b.dirTrees
	cmd := step.cmd
	if dtc == nil || dtc.Broken() || b.cache == nil || !b.reCacheEnableRead ||
		!cmd.Pure || !b.allowRemote(step) || cmd.SkipCacheLookup ||
		cmd.Platform["OSFamily"] == "Windows" ||
		len(cmd.TreeInputs) > 0 || cmd.RemoteChroot() || len(cmd.RemoteInputs) > 0 || cmd.UseSystemInput {
		return nil, false
	}
	if _, ok := depsProcessors[cmd.Deps]; ok {
		return nil, false
	}
	dd, ok := step.def.(actionDirTreesStepDef)
	return dd, ok
}

// prepareDirTrees prepares step's inputs for remote cache lookup using
// persistent DirTrees while leaving step.cmd.Inputs unexpanded so
// ensureExpanded can expand flat on verification, fallback, or cache miss.
func (b *Builder) prepareDirTrees(ctx context.Context, step *Step) bool {
	if step.depsExpanded {
		return false
	}
	if step.dirTreeInputs != nil {
		return true
	}
	dd, ok := b.allowActionDirTrees(step)
	if !ok {
		return false
	}
	own, trees := dd.ExpandedDirTrees(ctx, b.dirTrees)
	if ctx.Err() != nil {
		return false
	}
	inputs := mergeExpandedInputs(ctx, b, step.cmd.Inputs, own)
	if len(trees) == 0 {
		if slog.Default().Enabled(ctx, slog.LevelDebug) {
			slog.LogAttrs(ctx, slog.LevelDebug, "deps expands",
				slog.Int("before", len(step.cmd.Inputs)),
				slog.Int("after", len(inputs)))
		}
		step.depsExpanded = true
		step.cmd.Inputs = inputs
		return true
	}
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.LogAttrs(ctx, slog.LevelDebug, "deps expands",
			slog.Int("before", len(step.cmd.Inputs)),
			slog.Int("after", len(inputs)),
			slog.Int("dirtrees", len(trees)))
	}
	step.dirTreeInputs = &dirTreeStepInputs{own: inputs, trees: trees}
	b.dirTrees.CountActionStep()
	return true
}

// actionDigestWithDirTrees computes and sets step.cmd's action digest from
// step.dirTreeInputs without expanding step.cmd.Inputs. If it falls back,
// DirTree turns off, or verification triggers, it expands inputs flat and
// computes the flat digest.
func (b *Builder) actionDigestWithDirTrees(ctx context.Context, step *Step) (err error) {
	di := step.dirTreeInputs
	if di == nil || step.depsExpanded {
		return nil
	}
	dtc := b.dirTrees
	if dtc.Broken() {
		if err := ctx.Err(); err != nil {
			return err
		}
		ensureExpanded(ctx, b, step)
		return nil
	}
	cmd := step.cmd
	defer func() {
		if err != nil {
			cmd.SetActionDigest(digest.Digest{})
		}
	}()
	var d digest.Digest
	var numInputs int
	var ok bool
	var derr error
	if err = b.digestSema(ctx, func(ctx context.Context) error {
		d, numInputs, ok, derr = cmd.DigestWithDirTrees(ctx, di.own, di.trees, dtc, execute.DirTreeAction)
		return ctx.Err()
	}); err != nil {
		return err
	}
	if derr != nil || !ok || dtc.Broken() {
		cmd.SetActionDigest(digest.Digest{})
		if derr != nil {
			slog.WarnContext(ctx, "action digest with dirtree", "err", derr)
		}
		ensureExpanded(ctx, b, step)
		return nil
	}
	di.numInputs = numInputs
	finish, verify, verr := dtc.BeginVerify(ctx, execute.DirTreeAction, di.trees)
	if verr != nil {
		return verr
	}
	completed, matched := false, false
	if finish != nil {
		defer func() { finish(completed, matched) }()
	}
	if dtc.Broken() {
		cmd.SetActionDigest(digest.Digest{})
		ensureExpanded(ctx, b, step)
		return nil
	}
	if !verify {
		return nil
	}
	ensureExpanded(ctx, b, step)
	var fd digest.Digest
	if err = b.digestSema(ctx, func(ctx context.Context) error {
		var err error
		if fd, err = cmd.Digest(ctx, nil); err != nil {
			return err
		}
		return ctx.Err()
	}); err != nil {
		return err
	}
	completed = true
	matched = d == fd
	if !matched && !dtc.Broken() {
		dtc.ReportMismatch(ctx, execute.DirTreeAction, step.String(), di.trees, d, fd)
	}
	return nil
}

// digestSema runs f under the cache-digest semaphore, if b has a cache.
func (b *Builder) digestSema(ctx context.Context, f func(context.Context) error) error {
	if b.cache == nil || b.cache.sema == nil {
		return f(ctx)
	}
	return b.cache.sema.Do(ctx, reapi.LookupPriority(ctx), f)
}
