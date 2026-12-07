// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"maps"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution/model"
)

// TestExecuteKeepsInputDirModesOfOutputParents checks that every sandbox
// strategy shows an input directory that holds outputs, or an ancestor of
// one, with the mode that it shows without them. The input root holds a/b/
// and r/, each with a file.
func TestExecuteKeepsInputDirModesOfOutputParents(t *testing.T) {
	skipUnlessNsjailWorks(t)
	forEachSandboxStrategy(t, func(t *testing.T, strategy SandboxStrategy) {
		// Create an executor.
		cas, err := blobstore.New(t.Context(), filepath.Join(t.TempDir(), "cas"))
		if err != nil {
			t.Fatalf("blobstore.New: %v", err)
		}
		executor, err := New(filepath.Join(t.TempDir(), "exec"), cas, strategy, true, false, false, time.Minute, 0)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() {
			if err := executor.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		})

		// Stat the directories once without outputs and once with outputs
		// in r/, the input root, and a new directory below a/b/.
		const stat = "stat -c '%n %a' . a a/b r"
		without := parseDirModes(t, runDirModesTestAction(t, executor, cas, nil, stat))
		with := parseDirModes(t, runDirModesTestAction(t, executor, cas, []string{"a/b/c/out", "out", "r/out"},
			stat+" && echo x >out && echo x >r/out && echo x >a/b/c/out"))

		// Compare the two.
		if !maps.Equal(with, without) {
			t.Errorf("directory modes with outputs = %v, want %v as without outputs", with, without)
		}
	})
}

// parseDirModes parses the lines "name mode" that stat printed into a map
// from name to mode.
func parseDirModes(t *testing.T, out string) map[string]string {
	t.Helper()
	modes := make(map[string]string)
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("parse stat line %q", line)
		}
		modes[fields[0]] = fields[1]
	}
	return modes
}

// runDirModesTestAction runs script with outputs as output_paths on the
// input root of TestExecuteKeepsInputDirModesOfOutputParents, and returns
// its stdout.
func runDirModesTestAction(t *testing.T, executor *Executor, cas *blobstore.ContentAddressableStorage, outputs []string, script string) string {
	t.Helper()

	// Store the input root and the action, and load it.
	putDir := func(name string, dir *repb.Directory) *repb.DirectoryNode {
		return &repb.DirectoryNode{Name: name, Digest: putTestMessage(t, cas, dir)}
	}
	file := &repb.FileNode{Name: "f.txt", Digest: putTestBlob(t, cas, []byte("f")).Proto()}
	root := &repb.Directory{Directories: []*repb.DirectoryNode{
		putDir("a", &repb.Directory{Directories: []*repb.DirectoryNode{
			putDir("b", &repb.Directory{Files: []*repb.FileNode{file}}),
		}}),
		putDir("r", &repb.Directory{Files: []*repb.FileNode{file}}),
	}}
	actionDigest, err := digest.SHA256.FromProto(putTestMessage(t, cas, &repb.Action{
		CommandDigest: putTestMessage(t, cas, &repb.Command{
			Arguments:   []string{"/bin/sh", "-c", script},
			OutputPaths: outputs,
		}),
		InputRootDigest: putTestMessage(t, cas, root),
	}))
	if err != nil {
		t.Fatalf("FromProto: %v", err)
	}
	action, err := model.LoadAction(digest.SHA256, actionDigest, cas)
	if err != nil {
		t.Fatalf("model.LoadAction: %v", err)
	}

	// Run the action.
	ar, err := executor.Execute(action)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if ar.ExitCode != 0 {
		t.Fatalf("action exited with code %d, stderr: %s", ar.ExitCode, readTestBlob(t, cas, ar.StderrDigest))
	}
	return readTestBlob(t, cas, ar.StdoutDigest)
}
