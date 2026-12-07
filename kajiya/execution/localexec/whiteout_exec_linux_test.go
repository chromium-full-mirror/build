// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec_test

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/execution/localexec"
)

// TestExecuteSkipsOverlayWhiteouts checks that an OverlayFS action that deletes
// a lower-layer input file at a declared output path and inside a declared
// output directory succeeds without reporting whiteouts as special files.
func TestExecuteSkipsOverlayWhiteouts(t *testing.T) {
	localexec.SkipUnlessNsjailWorks(t)

	// Store an input tree containing drop.txt and dir/gone.txt in CAS.
	cas := newTestCAS(t)
	putProto := func(m proto.Message) *repb.Digest {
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
	inBytes, err := cas.Put(digest.SHA256, []byte("input"))
	if err != nil {
		t.Fatalf("cas.Put: %v", err)
	}
	subDirDigest := putProto(&repb.Directory{
		Files: []*repb.FileNode{{Name: "gone.txt", Digest: inBytes.Proto()}},
	})
	rootDigest := putProto(&repb.Directory{
		Files:       []*repb.FileNode{{Name: "drop.txt", Digest: inBytes.Proto()}},
		Directories: []*repb.DirectoryNode{{Name: "dir", Digest: subDirDigest}},
	})
	cmdDigest := putProto(&repb.Command{
		Arguments:             []string{"/bin/sh", "-c", "rm drop.txt dir/gone.txt && printf created > dir/created.txt"},
		OutputPaths:           []string{"dir", "drop.txt"},
		OutputDirectoryFormat: repb.Command_DIRECTORY_ONLY,
	})
	actionDigest, err := digest.SHA256.FromProto(putProto(&repb.Action{
		CommandDigest:   cmdDigest,
		InputRootDigest: rootDigest,
	}))
	if err != nil {
		t.Fatalf("action digest: %v", err)
	}

	// Execute the action under OverlayFS so deleting lower-layer inputs creates
	// 0/0 character-device whiteouts in upperdir.
	executor := newTestExecutor(t, cas, time.Minute)
	ar, err := executor.Execute(loadAction(t, cas, actionDigest))
	if err != nil {
		t.Fatalf("Execute failed on overlay whiteouts: %v", err)
	}

	// Verify drop.txt is omitted and dir contains only created.txt.
	if got := len(ar.GetOutputFiles()); got != 0 {
		t.Errorf("len(OutputFiles) = %d (%v), want 0", got, ar.GetOutputFiles())
	}
	if len(ar.GetOutputDirectories()) != 1 || ar.GetOutputDirectories()[0].GetPath() != "dir" {
		t.Fatalf("OutputDirectories = %v, want [dir]", ar.GetOutputDirectories())
	}
	outDirDigest, err := digest.SHA256.FromProto(ar.GetOutputDirectories()[0].GetRootDirectoryDigest())
	if err != nil {
		t.Fatalf("RootDirectoryDigest: %v", err)
	}
	outDir, err := cas.Directory(digest.SHA256, outDirDigest)
	if err != nil {
		t.Fatalf("cas.Directory: %v", err)
	}
	if len(outDir.GetFiles()) != 1 || outDir.GetFiles()[0].GetName() != "created.txt" {
		t.Errorf("dir files = %v, want only [created.txt]", outDir.GetFiles())
	}
}
