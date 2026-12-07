// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec_test

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution/localexec"
	"go.chromium.org/build/kajiya/execution/model"
)

// TestExecuteSharedInputDirectory checks that every sandbox strategy runs an
// action whose input tree has the same directory at two paths, when the
// input tree comes from a model.DirectoryCache, which gives both paths the
// same parsed directory. Each path must still get a place of its own for the
// action's writes, both when the sandbox runs the action and when it
// collects the outputs.
func TestExecuteSharedInputDirectory(t *testing.T) {
	localexec.SkipUnlessNsjailWorks(t)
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

			// Store an action whose input root has the directories a and b
			// with the same content, and which writes a file and a symlink
			// to it into each.
			cas := newTestCAS(t)
			fileDigest, err := cas.Put(digest.SHA256, []byte("in\n"))
			if err != nil {
				t.Fatalf("cas.Put: %v", err)
			}
			sub := putMessageForTest(t, cas, &repb.Directory{
				Files: []*repb.FileNode{{Name: "in.txt", Digest: fileDigest.Proto()}},
			})
			root := putMessageForTest(t, cas, &repb.Directory{
				Directories: []*repb.DirectoryNode{{Name: "a", Digest: sub}, {Name: "b", Digest: sub}},
			})
			cmd := putMessageForTest(t, cas, &repb.Command{
				Arguments:   []string{"/bin/sh", "-c", "for d in a b; do cp $d/in.txt $d/out.txt && ln -s out.txt $d/link || exit 1; done"},
				OutputFiles: []string{"a/link", "a/out.txt", "b/link", "b/out.txt"}, //nolint:staticcheck // OutputFiles declares the links as files.
			})
			actionDigest, err := digest.SHA256.FromProto(putMessageForTest(t, cas, &repb.Action{CommandDigest: cmd, InputRootDigest: root}))
			if err != nil {
				t.Fatalf("action digest: %v", err)
			}

			// Load the action with a DirectoryCache, and check that a and b
			// share their parsed directory.
			action, err := model.LoadActionMetadata(digest.SHA256, actionDigest, cas)
			if err != nil {
				t.Fatalf("model.LoadActionMetadata: %v", err)
			}
			if err := action.LoadInputTree(cas, model.NewDirectoryCache()); err != nil {
				t.Fatalf("LoadInputTree: %v", err)
			}
			a, _ := action.InputTrie.Get([]byte("a/"))
			b, _ := action.InputTrie.Get([]byte("b/"))
			if a == nil || a != b {
				t.Fatalf("input directories a/ (%p) and b/ (%p) are not shared", a, b)
			}

			// Run the action.
			executor, err := localexec.New(filepath.Join(t.TempDir(), "exec"), cas, tc.strategy, true, false, false, time.Minute, 0)
			if err != nil {
				t.Fatalf("localexec.New: %v", err)
			}
			t.Cleanup(func() { _ = executor.Close() })
			ar, err := executor.Execute(action)
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if got, want := ar.GetExitCode(), int32(0); got != want {
				t.Fatalf("exit code = %d, want %d", got, want)
			}

			// Check that the result has both files and both symlinks.
			var paths []string
			for _, f := range ar.GetOutputFiles() {
				paths = append(paths, f.GetPath())
			}
			if got, want := paths, []string{"a/out.txt", "b/out.txt"}; !slices.Equal(got, want) {
				t.Errorf("output files = %v, want %v", got, want)
			}
			var links []string
			for _, l := range ar.GetOutputFileSymlinks() { //nolint:staticcheck // Links declared as files are reported here.
				links = append(links, l.GetPath()+" -> "+l.GetTarget())
			}
			if got, want := links, []string{"a/link -> out.txt", "b/link -> out.txt"}; !slices.Equal(got, want) {
				t.Errorf("output file symlinks = %v, want %v", got, want)
			}
		})
	}
}

// putMessageForTest stores m in cas under SHA-256 and returns its digest.
func putMessageForTest(t *testing.T, cas *blobstore.ContentAddressableStorage, m proto.Message) *repb.Digest {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	d, err := cas.Put(digest.SHA256, b)
	if err != nil {
		t.Fatalf("cas.Put: %v", err)
	}
	return d.Proto()
}
