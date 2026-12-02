// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package git

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := (&Repo{dir: dir}).run(t.Context(), args...)
	if err != nil {
		t.Fatal(err)
	}
	return trimTrailingNewline(out)
}

func initTestRepo(t *testing.T) *Repo {
	t.Helper()
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q")
	repo, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("Open(%q): %v", dir, err)
	}
	return repo
}

func commitEmpty(t *testing.T, repo *Repo, msg string) Commit {
	t.Helper()
	mustGit(t, repo.Dir(), "-c", "user.name=test", "-c", "user.email=test@example.com",
		"commit", "-q", "--allow-empty", "-m", msg)
	c, err := repo.ResolveCommit(t.Context(), "HEAD")
	if err != nil {
		t.Fatalf("ResolveCommit(HEAD): %v", err)
	}
	return c
}

func commitFile(t *testing.T, repo *Repo, relPath, content, msg string) Commit {
	t.Helper()
	path := filepath.Join(repo.Dir(), filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo.Dir(), "add", "-A")
	return commitEmpty(t, repo, msg)
}

func TestOpen(t *testing.T) {
	repo := initTestRepo(t)
	nested := filepath.Join(repo.Dir(), "a", "b")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	leadingSpace := filepath.Join(repo.Dir(), " dir")
	if err := os.MkdirAll(leadingSpace, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name       string
		dir        string
		wantPrefix string
	}{
		{name: "root", dir: repo.Dir(), wantPrefix: "."},
		{name: "nested", dir: nested, wantPrefix: filepath.Join("a", "b")},
		{name: "leading_space", dir: leadingSpace, wantPrefix: " dir"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := Open(t.Context(), tc.dir)
			if err != nil {
				t.Fatalf("Open(%q): %v", tc.dir, err)
			}
			if !filepath.IsAbs(r.Dir()) {
				t.Errorf("Open(%q).Dir()=%q; want absolute path", tc.dir, r.Dir())
			}
			if got := r.Prefix(); got != tc.wantPrefix {
				t.Errorf("Open(%q).Prefix()=%q; want %q", tc.dir, got, tc.wantPrefix)
			}
		})
	}

	nonGit := t.TempDir()
	if _, err := Open(t.Context(), nonGit); err == nil {
		t.Errorf("Open(%q): got nil error; want error for non-git directory", nonGit)
	}
}

func TestResolveCommit(t *testing.T) {
	repo := initTestRepo(t)
	first := commitFile(t, repo, "f.txt", "v1\n", "first")
	second := commitFile(t, repo, "f.txt", "v2\n", "second")

	for _, tc := range []struct {
		name string
		rev  string
		want Commit
	}{
		{name: "head", rev: "HEAD", want: second},
		{name: "parent", rev: "HEAD~1", want: first},
		{name: "short_sha", rev: first.String()[:7], want: first},
		{name: "full_sha", rev: second.String(), want: second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := repo.ResolveCommit(t.Context(), tc.rev)
			if err != nil {
				t.Fatalf("ResolveCommit(%q): %v", tc.rev, err)
			}
			if got != tc.want {
				t.Errorf("ResolveCommit(%q)=%q; want %q", tc.rev, got, tc.want)
			}
			if got.IsZero() {
				t.Errorf("ResolveCommit(%q).IsZero()=true; want false", tc.rev)
			}
		})
	}

	for _, tc := range []struct {
		name string
		rev  string
	}{
		{name: "empty", rev: ""},
		{name: "flag_all", rev: "--all"},
		{name: "flag_version", rev: "--version"},
		{name: "tree_object", rev: "HEAD^{tree}"},
		{name: "unknown_sha", rev: "0123456789012345678901234567890123456789"},
	} {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			if got, err := repo.ResolveCommit(t.Context(), tc.rev); err == nil {
				t.Errorf("ResolveCommit(%q)=%q, nil; want error", tc.rev, got)
			}
		})
	}
}

func TestIsAncestor(t *testing.T) {
	repo := initTestRepo(t)
	base := commitEmpty(t, repo, "base")
	a := commitEmpty(t, repo, "a")
	mustGit(t, repo.Dir(), "checkout", "-q", "--detach", base.String())
	b := commitEmpty(t, repo, "b")

	for _, tc := range []struct {
		name string
		x, y Commit
		want bool
	}{
		{name: "parent", x: base, y: a, want: true},
		{name: "child", x: a, y: base, want: false},
		{name: "self", x: a, y: a, want: true},
		{name: "sibling", x: a, y: b, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := repo.IsAncestor(t.Context(), tc.x, tc.y)
			if err != nil {
				t.Fatalf("IsAncestor(%.7s, %.7s): %v", tc.x, tc.y, err)
			}
			if got != tc.want {
				t.Errorf("IsAncestor(%.7s, %.7s)=%t; want %t", tc.x, tc.y, got, tc.want)
			}
		})
	}

	otherRepo := initTestRepo(t)
	foreign := commitEmpty(t, otherRepo, "foreign")
	if _, err := repo.IsAncestor(t.Context(), a, foreign); err == nil {
		t.Error("IsAncestor with unknown commit: got nil error; want error")
	}
	if _, err := repo.IsAncestor(t.Context(), Commit{}, a); err == nil {
		t.Error("IsAncestor with zero first commit: got nil error; want error")
	}
	if _, err := repo.IsAncestor(t.Context(), a, Commit{}); err == nil {
		t.Error("IsAncestor with zero second commit: got nil error; want error")
	}
}

func TestAddWorktree(t *testing.T) {
	repo := initTestRepo(t)
	first := commitFile(t, repo, "version.txt", "v1\n", "first")
	_ = commitFile(t, repo, "version.txt", "v2\n", "second")

	wt, err := repo.AddWorktree(t.Context(), first)
	if err != nil {
		t.Fatalf("AddWorktree(%.7s): %v", first, err)
	}
	t.Cleanup(func() { _ = wt.Remove(context.WithoutCancel(t.Context())) })
	dir := wt.Dir()
	if !filepath.IsAbs(dir) {
		t.Errorf("AddWorktree(%.7s).Dir()=%q; want absolute path", first, dir)
	}
	got, err := os.ReadFile(filepath.Join(dir, "version.txt"))
	if err != nil {
		t.Fatalf("ReadFile in worktree: %v", err)
	}
	if string(got) != "v1\n" {
		t.Errorf("worktree version.txt=%q; want %q", got, "v1\n")
	}

	if err := wt.Remove(t.Context()); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	// Second Remove is a no-op.
	if err := wt.Remove(t.Context()); err != nil {
		t.Fatalf("second Remove: %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat(%q) after Remove: err=%v; want ErrNotExist", dir, err)
	}
	worktrees := mustGit(t, repo.Dir(), "worktree", "list", "--porcelain")
	if n := strings.Count(worktrees, "worktree "); n != 1 {
		t.Errorf("git worktree list: got %d worktrees; want 1:\n%s", n, worktrees)
	}

	t.Run("relative_tmpdir", func(t *testing.T) {
		t.Chdir(t.TempDir())
		if err := os.Mkdir("tmp", 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMPDIR", "tmp")
		t.Setenv("TMP", "tmp")
		t.Setenv("TEMP", "tmp")

		wt, err := repo.AddWorktree(t.Context(), first)
		if err != nil {
			t.Fatalf("AddWorktree(%.7s) with relative TMPDIR: %v", first, err)
		}
		t.Cleanup(func() { _ = wt.Remove(context.WithoutCancel(t.Context())) })
		if !filepath.IsAbs(wt.Dir()) {
			t.Errorf("AddWorktree(%.7s).Dir()=%q; want absolute path", first, wt.Dir())
		}
		got, err := os.ReadFile(filepath.Join(wt.Dir(), "version.txt"))
		if err != nil {
			t.Fatalf("ReadFile in worktree: %v", err)
		}
		if string(got) != "v1\n" {
			t.Errorf("worktree version.txt=%q; want %q", got, "v1\n")
		}
		if err := wt.Remove(t.Context()); err != nil {
			t.Fatalf("Remove: %v", err)
		}
	})

	if _, err := repo.AddWorktree(t.Context(), Commit{}); err == nil {
		t.Error("AddWorktree(Commit{}): got nil error; want error")
	}

	otherRepo := initTestRepo(t)
	foreign := commitEmpty(t, otherRepo, "foreign")
	if _, err := repo.AddWorktree(t.Context(), foreign); err == nil {
		t.Error("AddWorktree(foreign): got nil error; want error")
	}
	worktrees = mustGit(t, repo.Dir(), "worktree", "list", "--porcelain")
	if n := strings.Count(worktrees, "worktree "); n != 1 {
		t.Errorf("git worktree list after failed add: got %d worktrees; want 1:\n%s", n, worktrees)
	}
}
