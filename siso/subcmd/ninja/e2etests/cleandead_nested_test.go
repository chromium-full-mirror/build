// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package e2etests

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"go.chromium.org/build/siso/build/ninjabuild"
	"go.chromium.org/build/siso/hashfs"
)

// TestBuild_CleandeadNestedUnderDir verifies that cleandead removes a dead
// output produced by another step even when it is nested under a still-live
// directory output (for example an old-style bundle output without a trailing
// slash), while leaving the live directory output's own members intact.
func TestBuild_CleandeadNestedUnderDir(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	requirePython3(t)
	ctx := t.Context()
	dir := tempDir(t)

	useNinja := func(src string) {
		t.Helper()
		buf, err := os.ReadFile(filepath.Join(dir, "out/siso", src))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "out/siso/build.ninja"), buf, 0644); err != nil {
			t.Fatal(err)
		}
	}
	runNinjaTest := func(subtool string) error {
		t.Helper()
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfs.Option{StateFile: ".siso_fs_state"})
		defer cleanup()
		_, err := ninjabuild.Run(ctx, graph, opt, nil, ninjabuild.RunNinjaOpts{Cleandead: true, Subtool: subtool})
		return err
	}

	setupFiles(t, dir, t.Name(), nil)
	useNinja("build.ninja.0")

	if err := runNinjaTest(""); err != nil {
		t.Fatalf("first build: %v", err)
	}
	for _, f := range []string{"out/siso/pkg/base.txt", "out/siso/pkg/extra.txt"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("after first build, stat %s: %v; want it present", f, err)
		}
	}

	useNinja("build.ninja.1")
	if err := runNinjaTest("cleandead"); err != nil {
		t.Fatalf("cleandead: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dir, "out/siso/pkg/extra.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("pkg/extra.txt still present after cleandead (err=%v); dead nested output was not cleaned", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "out/siso/pkg/base.txt")); err != nil {
		t.Errorf("pkg/base.txt missing after cleandead (err=%v); live directory output member should remain", err)
	}
}
