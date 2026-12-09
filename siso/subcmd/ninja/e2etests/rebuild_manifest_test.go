// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package e2etests

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/build/ninjabuild"
	"go.chromium.org/build/siso/hashfs"
)

// TestBuild_RebuildManifestSharedStep builds a target that needs a step
// that the manifest build has already scheduled.
func TestBuild_RebuildManifestSharedStep(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	dir := tempDir(t)
	setupFiles(t, dir, t.Name(), nil)

	opt, graph, cleanup := setupBuild(ctx, t, dir, hashfs.Option{StateFile: ".siso_fs_state"})
	defer cleanup()
	_, err := ninjabuild.Run(ctx, graph, opt, []string{"all"}, ninjabuild.RunNinjaOpts{})
	if err != nil {
		t.Fatalf("ninja err: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "out/siso/all")); err != nil {
		t.Errorf("all: %v", err)
	}
}

// TestBuild_RebuildManifestSharedPhony checks that a manifest-visited phony
// shared with the main build keeps null builds up to date and propagates
// input changes directly, through another phony, and when requested before
// its dependent.
func TestBuild_RebuildManifestSharedPhony(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	for _, tc := range []struct {
		name       string
		buildNinja string
		targets    []string
	}{
		{
			name: "direct",
			buildNinja: `
rule touch
  command = python3 ../../tools/touch.py ${out}

build gen.stamp: touch src.txt
build shared_phony: phony gen.stamp
build build.ninja: phony shared_phony
build all: touch shared_phony
`,
			targets: []string{"all"},
		},
		{
			name: "indirect_phony",
			buildNinja: `
rule touch
  command = python3 ../../tools/touch.py ${out}

build gen.stamp: touch src.txt
build shared_phony: phony gen.stamp
build build.ninja: phony shared_phony
build p: phony shared_phony
build all: touch p
`,
			targets: []string{"all"},
		},
		{
			name: "requested_before_dependent",
			buildNinja: `
rule touch
  command = python3 ../../tools/touch.py ${out}

build gen.stamp: touch src.txt
build shared_phony: phony gen.stamp
build build.ninja: phony shared_phony
build all: touch shared_phony
`,
			targets: []string{"shared_phony", "all"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			dir := tempDir(t)

			// Set up workspace files, build.ninja, and the source input.
			setupFiles(t, dir, "TestBuild_RebuildManifestSharedStep", nil)
			writeBuildNinja(t, dir, tc.buildNinja)
			if err := os.WriteFile(filepath.Join(dir, "out/siso/src.txt"), []byte("v1\n"), 0644); err != nil {
				t.Fatal(err)
			}

			runNinja := func(t *testing.T, targets []string) build.Stats {
				t.Helper()
				opt, graph, cleanup := setupBuild(ctx, t, dir, hashfs.Option{StateFile: ".siso_fs_state"})
				defer cleanup()
				stats, err := ninjabuild.Run(ctx, graph, opt, targets, ninjabuild.RunNinjaOpts{})
				if err != nil {
					t.Fatalf("ninja %q err: %v", targets, err)
				}
				return stats
			}

			// First build should build gen.stamp in the manifest build and all in the main build.
			stats := runNinja(t, tc.targets)
			if stats.Local != 1 {
				t.Fatalf("first build Local=%d; want 1; stats=%#v", stats.Local, stats)
			}
			if _, err := os.Stat(filepath.Join(dir, "out/siso/all")); err != nil {
				t.Fatalf("all: %v", err)
			}

			// Null build must skip all rather than rebuilding on ENOENT for shared_phony.
			stats = runNinja(t, tc.targets)
			if stats.Local != 0 || stats.Skipped != stats.Total {
				t.Fatalf("null build Local=%d Skipped=%d Total=%d; want Local=0 Skipped=Total; stats=%#v", stats.Local, stats.Skipped, stats.Total, stats)
			}

			// Updating src.txt rebuilds gen.stamp in the manifest build and must rebuild all.
			modifyFile(t, dir, "out/siso/src.txt", func([]byte) []byte { return []byte("v2\n") })
			stats = runNinja(t, tc.targets)
			if stats.Local != 1 {
				t.Fatalf("incremental build Local=%d; want 1; stats=%#v", stats.Local, stats)
			}

			// Requesting the manifest-visited phony alone should schedule no steps.
			stats = runNinja(t, []string{"shared_phony"})
			if stats.Total != 0 {
				t.Errorf("shared_phony-only build Total=%d; want 0; stats=%#v", stats.Total, stats)
			}
		})
	}
}
