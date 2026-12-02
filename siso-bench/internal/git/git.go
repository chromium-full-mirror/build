// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package git provides narrow, typed Git operations for siso-bench.
//
// All git CLI invocations are encapsulated in this package so callers cannot
// run arbitrary git commands or pass unvalidated revision strings as flags.
package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Commit is a resolved Git commit SHA. A non-zero Commit can only be obtained
// from Repo.ResolveCommit and is guaranteed to be a valid full hexadecimal
// commit hash.
type Commit struct {
	sha string
}

// String returns the full commit SHA.
func (c Commit) String() string { return c.sha }

// IsZero reports whether c is the zero Commit.
func (c Commit) IsZero() bool { return c.sha == "" }

// Repo represents a Git repository checkout.
type Repo struct {
	dir    string
	prefix string
}

// Open opens the Git checkout at dir. It resolves dir to an absolute path and
// verifies that dir is inside a Git repository.
func Open(ctx context.Context, dir string) (*Repo, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	r := &Repo{dir: abs}
	out, err := r.run(ctx, "rev-parse", "--show-prefix")
	if err != nil {
		return nil, err
	}
	r.prefix = filepath.Clean(filepath.FromSlash(trimTrailingNewline(out)))
	return r, nil
}

// Dir returns the absolute path to the checkout directory passed to Open.
func (r *Repo) Dir() string { return r.dir }

// Prefix returns the path of r relative to the repository root, using
// OS-native path separators (or "." if r is the repository root).
func (r *Repo) Prefix() string { return r.prefix }

// ResolveCommit resolves rev to a full commit SHA.
func (r *Repo) ResolveCommit(ctx context.Context, rev string) (Commit, error) {
	if rev == "" {
		return Commit{}, errors.New("empty git revision")
	}
	out, err := r.run(ctx, "rev-parse", "--verify", "--end-of-options", rev+"^{commit}")
	if err != nil {
		return Commit{}, err
	}
	sha := trimTrailingNewline(out)
	if !isCommitHash(sha) {
		return Commit{}, fmt.Errorf("unexpected commit hash %q for revision %q", sha, rev)
	}
	return Commit{sha: sha}, nil
}

// IsAncestor reports whether commit a is an ancestor of (or equal to)
// commit b.
func (r *Repo) IsAncestor(ctx context.Context, a, b Commit) (bool, error) {
	if a.IsZero() || b.IsZero() {
		return false, errors.New("empty commit")
	}
	_, err := r.run(ctx, "merge-base", "--is-ancestor", "--", a.sha, b.sha)
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &exitErr) && exitErr.ExitCode() == 1:
		return false, nil
	default:
		return false, err
	}
}

// Worktree is a temporary detached Git worktree.
type Worktree struct {
	repo    *Repo
	dir     string
	removed bool
}

// AddWorktree checks out commit in a new temporary detached worktree.
// Callers must call Remove on the returned Worktree when done.
func (r *Repo) AddWorktree(ctx context.Context, commit Commit) (*Worktree, error) {
	if commit.IsZero() {
		return nil, errors.New("empty commit")
	}
	dir, err := os.MkdirTemp("", "siso-bench-src-")
	if err != nil {
		return nil, err
	}
	// Resolve to an absolute path in case TMPDIR is relative, since git -C r.dir
	// resolves relative worktree paths against r.dir rather than cwd.
	absDir, err := filepath.Abs(dir)
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	dir = absDir
	if _, err := r.run(ctx, "worktree", "add", "--detach", "--", dir, commit.sha); err != nil {
		// git may have registered the worktree before failing (e.g. when
		// interrupted), so try to unregister it. It's fine if this fails.
		cleanupCtx := context.WithoutCancel(ctx)
		_, _ = r.run(cleanupCtx, "worktree", "remove", "--force", "--", dir)
		os.RemoveAll(dir)
		return nil, err
	}
	return &Worktree{repo: r, dir: dir}, nil
}

// Dir returns the absolute path to the worktree directory.
func (w *Worktree) Dir() string { return w.dir }

// Remove unregisters and removes the worktree. Calling Remove more than once
// after a successful removal is a no-op.
func (w *Worktree) Remove(ctx context.Context) error {
	if w.removed {
		return nil
	}
	if _, err := w.repo.run(ctx, "worktree", "remove", "--force", "--", w.dir); err != nil {
		return err
	}
	w.removed = true
	return nil
}

// run executes git in r.dir and returns its raw stdout.
func (r *Repo) run(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", r.dir}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		cmdline := fmt.Sprintf("git -C %s %s", r.dir, strings.Join(args, " "))
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", fmt.Errorf("%s: %s: %w", cmdline, msg, err)
		}
		return "", fmt.Errorf("%s: %w", cmdline, err)
	}
	return string(out), nil
}

func trimTrailingNewline(s string) string {
	s = strings.TrimSuffix(s, "\n")
	return strings.TrimSuffix(s, "\r")
}

func isCommitHash(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
