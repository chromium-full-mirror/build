// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"os"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/path"
)

// actionInputGroupsStepDef is a StepDef that can return large phony
// expansions of its expanded inputs as input groups (see
// execute.InputGroup).
type actionInputGroupsStepDef interface {
	// ExpandedInputGroups is like ExpandedInputs, but returns the
	// paths of some phony inputs as groups. The paths of own and groups
	// together, without the paths that don't exist, are the same set as
	// those of ExpandedInputs. usable tells whether a group with the key
	// may be used.
	ExpandedInputGroups(ctx context.Context, usable func(key any) bool) (own []path.Path, groups []execute.InputGroup)
}

// disableActionInputGroups (SISO_DISABLE_ACTION_INPUT_GROUPS) turns off
// input groups for the action digests of remote cache lookups, but not
// for the two-phase cache lookup keys. SISO_DISABLE_INPUT_GROUPS turns
// off both.
var disableActionInputGroups = os.Getenv("SISO_DISABLE_ACTION_INPUT_GROUPS") != ""

// groupedInputs are the inputs of a step prepared with input groups.
type groupedInputs struct {
	// own are the expanded inputs of the step, like the expanded
	// step.cmd.Inputs, but without the paths that are only in groups.
	own []path.Path
	// groups are the input groups of the step.
	groups []execute.InputGroup
}

// allowActionInputGroups reports whether the inputs of step may be
// prepared with input groups for its remote cache lookup: it is a remote
// step that looks up the cache with its action digest, and nothing
// before the lookup needs its expanded inputs.
func (b *Builder) allowActionInputGroups(step *Step) (actionInputGroupsStepDef, bool) {
	gc := b.inputGroups
	if gc == nil || disableActionInputGroups || gc.Broken() {
		return nil, false
	}
	if b.cache == nil || !b.reCacheEnableRead {
		return nil, false
	}
	cmd := step.cmd
	if !cmd.Pure || !b.allowRemote(step) || cmd.SkipCacheLookup {
		return nil, false
	}
	if _, ok := depsProcessors[cmd.Deps]; ok {
		// depsCmd replaces the expanded inputs.
		return nil, false
	}
	if cmd.Platform["OSFamily"] == "Windows" {
		// dedupInputs needs the expanded inputs.
		return nil, false
	}
	if len(cmd.TreeInputs) > 0 || cmd.RemoteChroot() || len(cmd.RemoteInputs) > 0 || cmd.UseSystemInput {
		// DigestWithInputGroups can't splice groups.
		return nil, false
	}
	gd, ok := step.def.(actionInputGroupsStepDef)
	return gd, ok
}

// prepareInputGroups prepares the inputs of step for its remote cache
// lookup with input groups instead of expanding them (ensureExpanded), if
// allowActionInputGroups allows it. It returns false if it didn't
// prepare them.
//
// If the step has groups, it sets step.groupedInputs and leaves
// step.cmd.Inputs as they are. actionDigestWithInputGroups computes the
// action digest from the groups, and ensureExpanded expands the inputs
// when they are needed: to verify the digest, after a cache miss, or to
// run the step. A cache hit doesn't need them.
func (b *Builder) prepareInputGroups(ctx context.Context, step *Step) bool {
	if step.depsExpanded {
		return false
	}
	if step.groupedInputs != nil {
		return true
	}
	gd, ok := b.allowActionInputGroups(step)
	if !ok {
		return false
	}
	gc := b.inputGroups
	own, groups := gd.ExpandedInputGroups(ctx, func(key any) bool {
		return !gc.Unusable(key)
	})
	inputs := mergeExpandedInputs(ctx, b, step.cmd.Inputs, own)
	if len(groups) == 0 {
		// own are the expanded inputs, as depsExpandInputs would
		// get them.
		clog.Infof(ctx, "deps expands %d -> %d", len(step.cmd.Inputs), len(inputs))
		step.depsExpanded = true
		step.cmd.Inputs = inputs
		return true
	}
	clog.Infof(ctx, "deps expands %d -> %d and %d input groups", len(step.cmd.Inputs), len(inputs), len(groups))
	step.groupedInputs = &groupedInputs{own: inputs, groups: groups}
	gc.CountActionStep()
	return true
}

// actionDigestWithInputGroups sets the action digest of step, if its
// inputs are prepared with groups (prepareInputGroups), computed by
// splicing the group subtrees. If it can't splice them, or a group is
// unusable, it expands the inputs, so the digest is computed from the
// flat inputs as for any other step.
//
// If InputGroupCache.ShouldVerifyAction says so, it also expands the
// inputs and computes the digest from them. On a mismatch it reports it,
// which turns input groups off, and the step uses the flat digest. If it
// returns an error, the step has no action digest.
//
// The digests are computed under the cache-digest semaphore, like those
// of Cache.GetActionResult.
func (b *Builder) actionDigestWithInputGroups(ctx context.Context, step *Step) (err error) {
	gi := step.groupedInputs
	if gi == nil || step.depsExpanded {
		return nil
	}
	gc := b.inputGroups
	if gc.Broken() {
		if err := ctx.Err(); err != nil {
			// the step can't run; don't expand its inputs.
			return err
		}
		ensureExpanded(ctx, b, step)
		return nil
	}
	cmd := step.cmd
	defer func() {
		if err != nil {
			// HashFS may leave out entries whose digests a canceled
			// ctx stopped.
			cmd.SetActionDigest(digest.Digest{})
		}
	}()
	var d digest.Digest
	var ok bool
	var derr error
	err = b.digestSema(ctx, func(ctx context.Context) error {
		inputs := cmd.Inputs
		cmd.Inputs, cmd.InputGroups, cmd.InputGroupCache = gi.own, gi.groups, gc
		d, ok, derr = cmd.DigestWithInputGroups(ctx)
		cmd.Inputs, cmd.InputGroups, cmd.InputGroupCache = inputs, nil, nil
		return ctx.Err()
	})
	if err != nil {
		return err
	}
	if derr != nil || !ok {
		if derr != nil {
			clog.Warningf(ctx, "action digest with input groups: %v", derr)
		}
		ensureExpanded(ctx, b, step)
		return nil
	}
	// Narrows the window after DigestWithInputGroups; a mismatch landing
	// between here and GetActionResult behaves like a lookup that finished
	// just before the mismatch (executions and cache writes use flat digests).
	if gc.Broken() {
		ensureExpanded(ctx, b, step)
		return nil
	}
	splice := cmd.GroupSplice()
	if !gc.ShouldVerifyAction(splice) {
		return nil
	}
	ensureExpanded(ctx, b, step)
	var fd digest.Digest
	err = b.digestSema(ctx, func(ctx context.Context) error {
		var err error
		fd, err = cmd.Digest(ctx, nil)
		if err != nil {
			return err
		}
		return ctx.Err()
	})
	if err != nil {
		return err
	}
	if d != fd {
		gc.ReportActionMismatch(ctx, step.String(), splice.Groups, d.String(), fd.String())
		return nil
	}
	gc.ActionVerified(splice)
	return nil
}

// digestSema runs f under the cache-digest semaphore, if b has a cache.
func (b *Builder) digestSema(ctx context.Context, f func(ctx context.Context) error) error {
	if b.cache == nil || b.cache.sema == nil {
		return f(ctx)
	}
	return b.cache.sema.Do(ctx, f)
}
