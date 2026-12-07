// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec_test

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/execution/localexec"
)

// TestExecuteCreatesOutputParentDirs checks that every sandbox strategy
// creates the parent directories of a declared output before the action
// runs, also where the input tree has no such directories. A link, for
// example, declares an output such as "base/test/libfoo.so" in a directory
// without inputs, and the linker doesn't create the directory itself.
func TestExecuteCreatesOutputParentDirs(t *testing.T) {
	localexec.SkipUnlessNsjailWorks(t)
	const outputPath = "out/deep/result.txt"

	for _, tc := range []struct {
		name     string
		strategy localexec.SandboxStrategy
	}{
		{name: "files", strategy: localexec.Files},
		{name: "overlayfs", strategy: localexec.OverlayFS},
		{name: "nested_overlayfs", strategy: localexec.NestedOverlayFS},
		{name: "fusefs", strategy: localexec.FuseFS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.strategy == localexec.FuseFS {
				localexec.SkipUnlessFuseWorks(t)
			}

			// Run an action with an empty input root that writes its output
			// without creating the output's directory.
			cas := newTestCAS(t)
			executor, err := localexec.New(filepath.Join(t.TempDir(), "exec"), cas, tc.strategy, true, false, false, time.Minute, 0)
			if err != nil {
				t.Fatalf("localexec.New: %v", err)
			}
			t.Cleanup(func() { _ = executor.Close() })
			action := loadAction(t, cas, putAction(t, cas, &repb.Command{
				Arguments:   []string{"/bin/sh", "-c", "echo hi > " + outputPath},
				OutputPaths: []string{outputPath},
			}, nil))
			ar, err := executor.Execute(action)
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if got, want := ar.GetExitCode(), int32(0); got != want {
				t.Fatalf("exit code = %d, want %d", got, want)
			}

			// Check that the result has the output.
			if !slices.ContainsFunc(ar.GetOutputFiles(), func(f *repb.OutputFile) bool { return f.GetPath() == outputPath }) {
				t.Errorf("output files = %v, want one at %q", ar.GetOutputFiles(), outputPath)
			}
		})
	}
}
