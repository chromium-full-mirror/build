// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package model

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"
)

// TestLoadAction_IgnoresNodeProperties checks that LoadAction ignores node
// properties on files, symlinks, and directories, keeping only Executable.
func TestLoadAction_IgnoresNodeProperties(t *testing.T) {
	cas := newCAS(t)
	props := &repb.NodeProperties{
		Mtime:    timestamppb.Now(),
		UnixMode: wrapperspb.UInt32(0600),
	}

	// Store an input root whose nodes all carry node properties, with a
	// subdirectory that holds nothing else.
	fileDigest, err := cas.Put(digest.SHA256, []byte("contents"))
	if err != nil {
		t.Fatalf("cas.Put: %v", err)
	}
	emptyDigest := putProto(t, cas, &repb.Directory{NodeProperties: props})
	rootDigest := putProto(t, cas, &repb.Directory{
		Files: []*repb.FileNode{
			{Name: "data", Digest: fileDigest.Proto(), NodeProperties: props},
			{Name: "tool", Digest: fileDigest.Proto(), IsExecutable: true, NodeProperties: props},
		},
		Directories: []*repb.DirectoryNode{
			{Name: "empty", Digest: emptyDigest},
		},
		Symlinks: []*repb.SymlinkNode{
			{Name: "link", Target: "data", NodeProperties: props},
		},
		NodeProperties: props,
	})
	actionDigest := uploadAction(t, cas, &repb.Command{Arguments: []string{"true"}}, rootDigest)

	// Load the action and check the input tree.
	ka, err := LoadAction(digest.SHA256, actionDigest, cas)
	if err != nil {
		t.Fatalf("LoadAction: %v", err)
	}
	root, ok := ka.InputTrie.Get([]byte(""))
	if !ok {
		t.Fatalf("input root not found in trie")
	}
	wantFiles := []KajiyaFile{
		{Name: "data", Digest: fileDigest},
		{Name: "tool", Digest: fileDigest, Executable: true},
	}
	if diff := cmp.Diff(wantFiles, root.Files); diff != "" {
		t.Errorf("root files (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]KajiyaSymlink{{Name: "link", Target: "data"}}, root.Symlinks); diff != "" {
		t.Errorf("root symlinks (-want +got):\n%s", diff)
	}
	empty, ok := ka.InputTrie.Get([]byte("empty/"))
	if !ok {
		t.Fatalf("directory empty/ not found in trie")
	}
	if len(empty.Files) != 0 || len(empty.Symlinks) != 0 || len(empty.Dirs) != 0 {
		t.Errorf("empty/ = %+v, want an empty directory", empty)
	}
}
