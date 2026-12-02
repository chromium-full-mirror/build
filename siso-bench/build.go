// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"go.chromium.org/build/siso-bench/internal/git"
)

const sisoModulePath = "go.chromium.org/build/siso"

// sisoBuilder builds Siso binaries at given commits.
type sisoBuilder struct {
	// repo is the Siso source checkout.
	repo *git.Repo
	// moduleDir is the directory of the Siso Go module, relative to the
	// repository root.
	moduleDir string
	// outDir is the absolute path to the directory to write built binaries to.
	outDir string
}

// newSisoBuilder returns a sisoBuilder for the Siso checkout at sisoSource
// that writes built binaries under outDir.
func newSisoBuilder(ctx context.Context, sisoSource, outDir string) (*sisoBuilder, error) {
	repo, err := git.Open(ctx, sisoSource)
	if err != nil {
		return nil, err
	}
	// The output dir must be absolute, since Siso is built in a temporary
	// worktree and run in the project source.
	outDir, err = filepath.Abs(outDir)
	if err != nil {
		return nil, err
	}
	moduleDir, err := sisoModuleDir(repo.Dir(), repo.Prefix())
	if err != nil {
		return nil, err
	}
	return &sisoBuilder{
		repo:      repo,
		moduleDir: moduleDir,
		outDir:    outDir,
	}, nil
}

// sisoModuleDir returns the directory of the Siso Go module relative to the
// repository root. dir is the checkout directory (at prefix relative to the
// repository root) and may either be the module directory itself, or a
// directory with a siso/ subdirectory containing it.
func sisoModuleDir(dir, prefix string) (string, error) {
	for _, sub := range []string{".", "siso"} {
		mod, err := goModulePath(filepath.Join(dir, sub, "go.mod"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if mod == sisoModulePath {
			return filepath.Join(prefix, sub), nil
		}
	}
	return "", fmt.Errorf("could not find the %s module in %s", sisoModulePath, dir)
}

func goModulePath(gomod string) (string, error) {
	f, err := os.Open(gomod)
	if err != nil {
		return "", err
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		if fields := strings.Fields(s.Text()); len(fields) >= 2 && fields[0] == "module" {
			return strings.Trim(fields[1], "\"`"), nil
		}
	}
	return "", s.Err()
}

// build builds Siso at the given commit and returns the absolute path to
// the binary.
func (b *sisoBuilder) build(ctx context.Context, commit git.Commit) (string, error) {
	exe := "siso"
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	bin := filepath.Join(b.outDir, commit.String(), exe)
	fmt.Fprintf(os.Stderr, "Building Siso %s ...\n", commit)

	wt, err := b.repo.AddWorktree(ctx, commit)
	if err != nil {
		return "", err
	}
	defer func() {
		// Detach from ctx, so the worktree gets cleaned up on Ctrl-C.
		if err := wt.Remove(context.WithoutCancel(ctx)); err != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to remove worktree: %v\n", err)
		}
	}()

	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "go", "build", "-o", bin, ".")
	cmd.Dir = filepath.Join(wt.Dir(), b.moduleDir)
	cmd.Env = append(os.Environ(), "GOWORK=off")
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("failed to build Siso at %s: %w", commit, err)
	}
	return bin, nil
}
