// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"os"
	"path/filepath"
	"testing"

	iradix "github.com/hashicorp/go-immutable-radix/v2"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution/model"
)

// TestNestedOutputFile checks that a sandbox creates the parent directories
// of a nested output file, and that the result reports the file with a
// slash-separated path on every OS.
func TestNestedOutputFile(t *testing.T) {
	// Prepare a Files-strategy sandbox for an action that declares a nested
	// output in its input root.
	cas, err := blobstore.New(t.Context(), filepath.Join(t.TempDir(), "cas"))
	if err != nil {
		t.Fatalf("blobstore.New: %v", err)
	}
	sb := &Sandbox{
		cas:        cas,
		digestFn:   digest.SHA256,
		sandboxDir: t.TempDir(),
		strategy:   Files,
	}
	tx := iradix.New[*model.KajiyaDirectory]().Txn()
	tx.Insert(nil, &model.KajiyaDirectory{})
	action := &model.Action{
		WorkingDir: ".",
		InputTrie:  tx.Commit(),
		Outputs:    map[string][]model.KajiyaOutput{"": {{Name: "out/sub/a.txt", Type: model.File}}},
	}
	if err := sb.Prepare(action); err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	// Write the output where the action would, and upload it.
	if err := os.WriteFile(filepath.Join(sb.sandboxDir, "out", "sub", "a.txt"), []byte("content"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	ar := &repb.ActionResult{}
	if err := sb.UploadOutputs(action, ar); err != nil {
		t.Fatalf("UploadOutputs: %v", err)
	}

	// Check the reported path.
	if got, want := len(ar.OutputFiles), 1; got != want {
		t.Fatalf("got %d output files, want %d (%v)", got, want, ar)
	}
	if got, want := ar.OutputFiles[0].GetPath(), "out/sub/a.txt"; got != want {
		t.Errorf("Path = %q, want %q", got, want)
	}
}
