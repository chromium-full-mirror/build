// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"fmt"
	"log/slog"

	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/toolsupport/makeutil"
)

type depsDepfile struct{}

func (depsDepfile) DepsAfterRun(ctx context.Context, b *Builder, step *Step) ([]string, error) {
	_, err := b.hashFS.Stat(ctx, b.path.WorkspaceRoot, step.cmd.Depfile)
	if err != nil {
		return nil, err
	}
	fsys := b.hashFS.FileSystem(ctx, b.path.WorkspaceRoot)
	depins, err := makeutil.ParseDepsFile(ctx, fsys, string(step.cmd.Depfile))
	if err != nil {
		return nil, DepsError{Err: fmt.Errorf("failed to parse depfile %q: %w", step.cmd.Depfile, err)}
	}
	err = checkDeps(ctx, b, step, depins)
	if err != nil {
		return nil, fmt.Errorf("error in depfile %q: %w", step.cmd.Depfile, err)
	}
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.LogAttrs(ctx, slog.LevelDebug, "depfile parsed",
			slog.String("depfile", string(step.cmd.Depfile)),
			slog.Int("deps", len(depins)))
	}
	return depins, nil
}

func (depsDepfile) DepsCmd(ctx context.Context, b *Builder, step *Step) ([]path.Path, error) {
	slog.InfoContext(ctx, "depfile forces local execution", "depfile", step.cmd.Depfile)
	step.cmd.Pure = false
	return step.cmd.Inputs, nil
}

func (depsDepfile) DepsClean(ctx context.Context, b *Builder, step *Step, err error) {}
