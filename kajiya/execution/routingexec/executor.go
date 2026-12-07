// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package routingexec implements an execution.ExecutorInterface that hands
// each action to one of two executors: one that runs it in a local sandbox, or
// one that forwards it to an upstream REAPI service. It lets Kajiya run
// selected actions, such as large links, itself while it forwards the rest.
package routingexec

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/execution"
	"go.chromium.org/build/kajiya/execution/model"
)

// PlatformProperty is a name=value pair that an action's platform must have
// for the action to run locally.
type PlatformProperty struct {
	Name  string
	Value string
}

// Executor runs an action locally when its mnemonic or one of its platform
// properties matches the configured selectors, and forwards it upstream
// otherwise. It is safe for concurrent use.
type Executor struct {
	local    execution.ExecutorInterface
	upstream execution.ExecutorInterface

	localMnemonics map[string]struct{}
	localProps     []PlatformProperty

	// localSem bounds concurrent local executions. Forwarded actions have no
	// bound, so that the many light ones keep flowing while a few heavy
	// actions run locally.
	localSem *semaphore.Weighted

	// ctx bounds the wait for localSem, because Execute gets no per-request
	// context.
	ctx context.Context
}

// New returns an Executor that runs the actions that mnemonics or props select
// on local and forwards the rest to upstream. An action is selected if its
// ActionMnemonic is in mnemonics or its platform has any of props; if both are
// empty, every action goes upstream. At most local.MaxParallelism() selected
// actions run at once. New returns an error if local or upstream is nil, or if
// local.MaxParallelism() is not positive.
//
// Cancel ctx when the server shuts down. Execute calls that wait for a local
// slot then, or that start waiting later, fail with UNAVAILABLE, as the
// execution service fails the operations that wait for one of its own slots.
// Local actions that already hold a slot run to completion.
func New(ctx context.Context, local, upstream execution.ExecutorInterface, mnemonics []string, props []PlatformProperty) (*Executor, error) {
	// Check the arguments and take the local limit from the local executor.
	if ctx == nil {
		return nil, errors.New("routingexec.New: context must not be nil")
	}
	if local == nil || upstream == nil {
		return nil, errors.New("routingexec.New: both local and upstream executors are required")
	}
	localLimit := local.MaxParallelism()
	if localLimit <= 0 {
		return nil, fmt.Errorf("routingexec.New: local executor parallelism must be positive, got %d", localLimit)
	}

	// Index the mnemonics. An empty one would select the actions whose
	// client sent none, so skip it.
	ms := make(map[string]struct{}, len(mnemonics))
	for _, m := range mnemonics {
		if m != "" {
			ms[m] = struct{}{}
		}
	}

	return &Executor{
		local:          local,
		upstream:       upstream,
		localMnemonics: ms,
		localProps:     slices.Clone(props),
		localSem:       semaphore.NewWeighted(int64(localLimit)),
		ctx:            ctx,
	}, nil
}

// MaxParallelism returns 0, which means no limit: forwarded actions need
// none, and Execute bounds local actions itself.
func (e *Executor) MaxParallelism() int { return 0 }

// runLocal reports whether the selectors pick the action for local execution.
func (e *Executor) runLocal(action *model.Action) bool {
	if _, ok := e.localMnemonics[action.ActionMnemonic]; ok {
		return true
	}
	return slices.ContainsFunc(e.localProps, func(p PlatformProperty) bool {
		return slices.Contains(action.Platform[p.Name], p.Value)
	})
}

// Execute runs the action on the local executor if the selectors pick it,
// after waiting for a local slot, and on the upstream executor otherwise. It
// fails with UNAVAILABLE, without running the action, if the ctx given to New
// is done while it waits.
func (e *Executor) Execute(action *model.Action) (*repb.ActionResult, error) {
	// Forward the actions that the selectors don't pick.
	if !e.runLocal(action) {
		return e.upstream.Execute(action)
	}

	// Wait for a local execution slot.
	if err := e.localSem.Acquire(e.ctx, 1); err != nil {
		return nil, status.Errorf(codes.Unavailable, "aborted while waiting for a local execution slot: %v", err)
	}
	defer e.localSem.Release(1)

	// Run the action locally.
	slog.Info("routingexec: running action locally",
		"action", action.ActionDigest.Hash, "mnemonic", action.ActionMnemonic)
	return e.local.Execute(action)
}
