// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package e2etests

import (
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/build/ninjabuild"
	"go.chromium.org/build/siso/hashfs"
)

func readMaxSeen(t *testing.T, dir, outName string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "out/siso", outName))
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", outName, err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("Atoi(%s=%q): %v", outName, data, err)
	}
	return n
}

func TestBuild_ResourcePool_MemoryAndConcurrency(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	ctx := t.Context()
	dir := tempDir(t)
	setupFiles(t, dir, t.Name(), nil)

	opt, graph, cleanup := setupBuild(ctx, t, dir, hashfs.Option{
		StateFile: ".siso_fs_state",
	})
	defer cleanup()
	opt.Limits = build.Limits{
		Step:     10,
		Preproc:  4,
		ScanDeps: 4,
		Local:    4,
		Cache:    4,
		Thread:   4,
	}

	stats, err := ninjabuild.Run(ctx, graph, opt, nil, ninjabuild.RunNinjaOpts{})
	if err != nil {
		t.Fatalf("ninjabuild.Run failed: %v", err)
	}
	if stats.Local != 6 {
		t.Fatalf("stats.Local = %d; want 6", stats.Local)
	}
	for _, name := range []string{"h1.out", "h2.out", "d1.out", "d2.out"} {
		if got := readMaxSeen(t, dir, name); got != 1 {
			t.Errorf("%s observed max concurrent = %d; want 1", name, got)
		}
	}
	for _, name := range []string{"l1.out", "l2.out"} {
		if got := readMaxSeen(t, dir, name); got < 2 {
			t.Errorf("%s observed max concurrent = %d; want >= 2", name, got)
		}
	}
}

func TestBuild_ResourcePool_MemorySerialized(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	ctx := t.Context()
	dir := tempDir(t)
	setupFiles(t, dir, t.Name(), nil)

	opt, graph, cleanup := setupBuild(ctx, t, dir, hashfs.Option{
		StateFile: ".siso_fs_state",
	})
	defer cleanup()
	opt.Limits = build.Limits{
		Step:     10,
		Preproc:  4,
		ScanDeps: 4,
		Local:    4,
		Cache:    4,
		Thread:   4,
	}

	if _, err := ninjabuild.Run(ctx, graph, opt, nil, ninjabuild.RunNinjaOpts{}); err != nil {
		t.Fatalf("ninjabuild.Run failed: %v", err)
	}
	for _, name := range []string{"a.out", "b.out", "c.out"} {
		if got := readMaxSeen(t, dir, name); got != 1 {
			t.Errorf("%s observed max concurrent actions = %d; want 1", name, got)
		}
	}
}

// TestBuild_ResourcePool_LocalMemOverrideAndClamping covers downward clamping
// of a larger pool memory budget (LocalMemExplicit false) and oversized-step
// clamping.
func TestBuild_ResourcePool_LocalMemOverrideAndClamping(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	ctx := t.Context()
	dir := tempDir(t)
	setupFiles(t, dir, t.Name(), nil)

	opt, graph, cleanup := setupBuild(ctx, t, dir, hashfs.Option{
		StateFile: ".siso_fs_state",
	})
	defer cleanup()
	opt.Limits = build.Limits{
		Step:          10,
		Preproc:       4,
		ScanDeps:      4,
		Local:         4,
		LocalMemBytes: 100 << 20,
		Cache:         4,
		Thread:        4,
	}

	if _, err := ninjabuild.Run(ctx, graph, opt, nil, ninjabuild.RunNinjaOpts{}); err != nil {
		t.Fatalf("ninjabuild.Run failed: %v", err)
	}
	for _, name := range []string{"x.out", "y.out"} {
		if got := readMaxSeen(t, dir, name); got != 1 {
			t.Errorf("%s observed max concurrent actions = %d; want 1", name, got)
		}
	}
}

// TestBuild_ResourcePool_LocalMemUpwardOverride verifies that
// SISO_LIMITS=local_mem=... overrides a smaller pool memory budget upward so
// two steps that would otherwise serialize execute concurrently.
func TestBuild_ResourcePool_LocalMemUpwardOverride(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	// build.DefaultLimits reads SISO_LIMITS once per process via sync.Once.
	// runInSubProcess isolates this test with -test.run=^<name>$, but when
	// multiple tests share a process under -siso-test-serial, re-exec only
	// this test so DefaultLimits observes SISO_LIMITS without sharing state.
	exactRun := "^" + t.Name() + "$"
	if f := flag.Lookup("test.run"); f != nil && f.Value.String() != exactRun {
		exe, err := os.Executable()
		if err != nil {
			t.Fatalf("could not get executable: %v", err)
		}
		args := []string{"-test.run=" + exactRun, "-siso-test-serial"}
		if testing.Verbose() {
			args = append(args, "-test.v")
		}
		cmd := exec.CommandContext(t.Context(), exe, args...)
		out, err := cmd.CombinedOutput()
		if len(out) > 0 {
			t.Logf("\n%s", out)
		}
		if err != nil {
			t.Fatalf("subprocess test failed: %v", err)
		}
		return
	}
	t.Setenv("SISO_LIMITS", "local_mem=400MiB")
	ctx := t.Context()
	dir := tempDir(t)
	setupFiles(t, dir, t.Name(), nil)

	opt, graph, cleanup := setupBuild(ctx, t, dir, hashfs.Option{
		StateFile: ".siso_fs_state",
	})
	defer cleanup()
	limits := build.DefaultLimits(ctx)
	if limits.LocalMemBytes != 400<<20 || !limits.LocalMemExplicit {
		t.Fatalf("DefaultLimits() local_mem = (%d, explicit=%v); want (%d, explicit=true)",
			limits.LocalMemBytes, limits.LocalMemExplicit, 400<<20)
	}
	limits.Step = 10
	limits.Preproc = 4
	limits.ScanDeps = 4
	limits.Local = 4
	limits.Cache = 4
	limits.Thread = 4
	opt.Limits = limits

	stats, err := ninjabuild.Run(ctx, graph, opt, nil, ninjabuild.RunNinjaOpts{})
	if err != nil {
		t.Fatalf("ninjabuild.Run failed: %v", err)
	}
	if stats.Local != 2 {
		t.Fatalf("stats.Local = %d; want 2", stats.Local)
	}
	for _, name := range []string{"x.out", "y.out"} {
		if got := readMaxSeen(t, dir, name); got < 2 {
			t.Errorf("%s observed max concurrent actions = %d; want >= 2", name, got)
		}
	}
}
