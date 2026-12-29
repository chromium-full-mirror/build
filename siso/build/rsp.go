// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"

	"go.chromium.org/build/siso/o11y/trace"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/ui"
)

func (b *Builder) setupRSP(ctx context.Context, step *Step) error {
	rsp := string(step.cmd.RSPFile)
	if rsp == "" {
		return nil
	}
	ctx, span := trace.NewSpan(ctx, "setup-rsp")
	defer span.Close(nil)
	content := step.cmd.RSPFileContent
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.LogAttrs(ctx, slog.LevelDebug, "create rsp", slog.String("rsp", rsp), slog.String("content", string(content)))
	}
	if experiments.Enabled("allow-unexpected-rsp-remove", "") {
		// remove before write to make sure write content to the disk
		// to avoid chtimes error with "no such file or directory"
		// when rsp was removed by some other action. b/479933778
		_, herr := b.hashFS.Stat(ctx, step.cmd.WorkspaceRoot, path.New(rsp))
		_, lerr := b.hashFS.OS.Lstat(ctx, filepath.Join(step.cmd.WorkspaceRoot, rsp))
		if herr == nil && errors.Is(lerr, fs.ErrNotExist) {
			slog.WarnContext(ctx, "unexpected rsp remove detected", "rsp", rsp)
			b.hashFS.Forget(ctx, step.cmd.WorkspaceRoot, []path.Path{path.Path(rsp)})
			_, herr := b.hashFS.Stat(ctx, step.cmd.WorkspaceRoot, path.New(rsp))
			if !errors.Is(herr, fs.ErrNotExist) {
				slog.WarnContext(ctx, "forgot rsp but hashfs still detects it", "rsp", rsp, "err", herr)
			}
		}
	}
	// The rsp file is written before the cmd runs and rewritten by
	// every run, so it doesn't need an atomic write when created.
	err := b.hashFS.WriteFileInPlace(ctx, step.cmd.WorkspaceRoot, path.New(rsp), content, false, time.Now(), nil, nil)
	if err != nil {
		return fmt.Errorf("failed to create rsp %s: %w", rsp, err)
	}
	return nil
}

func (b *Builder) teardownRSP(ctx context.Context, step *Step) {
	if b.keepRSP {
		rsp := string(step.cmd.RSPFile)
		if rsp != "" {
			// setupRSP creates rsp file in hashFS memory, but it might not be flushed to disk
			// if the command was not executed locally (e.g. cache hit).
			// So we need to explicitly flush it to disk here to keep it.
			err := b.hashFS.Flush(ctx, step.cmd.WorkspaceRoot, []path.Path{path.Path(rsp)})
			if err != nil {
				slog.WarnContext(ctx, "failed to flush rsp", "rsp", rsp, "err", err)
				if !errors.Is(err, context.Canceled) {
					ui.Default.Warningf("failed to flush %s: %v\n", rsp, err)
				}
				return
			}
			// The rsp is on disk now. Forget its hashfs entry, which
			// holds the contents, so they are not kept in memory
			// for the rest of the build, unless the step also declares
			// the rsp as an output.
			if !slices.Contains(step.cmd.Outputs, step.cmd.RSPFile) {
				b.hashFS.Forget(ctx, step.cmd.WorkspaceRoot, []path.Path{path.Path(rsp)})
			}
		}
		return
	}
	rsp := string(step.cmd.RSPFile)
	if rsp == "" {
		return
	}
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.LogAttrs(ctx, slog.LevelDebug, "remove rsp", slog.String("rsp", rsp))
	}
	err := b.hashFS.Remove(ctx, step.cmd.WorkspaceRoot, path.New(rsp))
	if err != nil {
		slog.WarnContext(ctx, "failed to remove rsp", "rsp", rsp, "err", err)
	}
	// remove local file if it is used on local?
	err = os.Remove(filepath.Join(step.cmd.WorkspaceRoot, rsp))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.WarnContext(ctx, "failed to remove local rsp", "rsp", rsp, "err", err)
	}
}
