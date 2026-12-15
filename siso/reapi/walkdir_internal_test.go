// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package reapi

import (
	"bytes"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"
)

func marshal(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatalf("proto.Marshal(%v)=%v", m, err)
	}
	return b
}

// TestRawTreeResponseParseNextPageToken checks that parse reads
// next_page_token.
func TestRawTreeResponseParseNextPageToken(t *testing.T) {
	var resp rawTreeResponse
	if err := resp.parse(marshal(t, &rpb.GetTreeResponse{NextPageToken: "token"})); err != nil {
		t.Fatalf("parse=%v; want nil", err)
	}
	if resp.nextPageToken != "token" {
		t.Errorf("nextPageToken=%q; want %q", resp.nextPageToken, "token")
	}
}

// TestRawTreeResponseParseUnknownFields checks that parse skips fields
// it does not know.
func TestRawTreeResponseParseUnknownFields(t *testing.T) {
	dir1 := &rpb.Directory{Files: []*rpb.FileNode{{Name: "a"}}}
	dir2 := &rpb.Directory{Files: []*rpb.FileNode{{Name: "b"}}}
	b := marshal(t, &rpb.GetTreeResponse{Directories: []*rpb.Directory{dir1}})
	b = protowire.AppendTag(b, 100, protowire.VarintType)
	b = protowire.AppendVarint(b, 1)
	b = protowire.AppendTag(b, 101, protowire.BytesType)
	b = protowire.AppendBytes(b, []byte("unknown"))
	b = append(b, marshal(t, &rpb.GetTreeResponse{Directories: []*rpb.Directory{dir2}})...)

	var resp rawTreeResponse
	if err := resp.parse(b); err != nil {
		t.Fatalf("parse=%v; want nil", err)
	}
	want := [][]byte{marshal(t, dir1), marshal(t, dir2)}
	if len(resp.dirs) != len(want) {
		t.Fatalf("parse returned %d directories; want %d", len(resp.dirs), len(want))
	}
	for i := range want {
		if !bytes.Equal(resp.dirs[i], want[i]) {
			t.Errorf("dirs[%d]=%q; want %q", i, resp.dirs[i], want[i])
		}
	}
}

func TestWalkTreeLoop(t *testing.T) {
	ctx := t.Context()
	c := &Client{}
	c.walkdirCache.Init(-1, walkdirEntryBytes)
	dA := digest.SHA256.FromBytes([]byte("A"))
	dB := digest.SHA256.FromBytes([]byte("B"))
	dirA := NewDir(&rpb.Directory{
		Directories: []*rpb.DirectoryNode{{Name: "b", Digest: dB.Proto()}},
	})
	dirB := NewDir(&rpb.Directory{
		Directories: []*rpb.DirectoryNode{{Name: "a", Digest: dA.Proto()}},
	})
	c.walkdirCache.LoadOrStore(dA, dirA)
	c.walkdirCache.LoadOrStore(dB, dirB)

	err := WalkTree(ctx, c, dA, "", func(_ string, _ digest.Digest, _ *Dir, _ []string) error {
		return nil
	})
	if err == nil {
		t.Fatal("WalkTree on cyclic directory = nil; want loop error")
	}
}

func TestRawTreeResponseReuse(t *testing.T) {
	dir1 := &rpb.Directory{Files: []*rpb.FileNode{{Name: "a"}}}
	dir2 := &rpb.Directory{Files: []*rpb.FileNode{{Name: "b"}}}
	page1 := marshal(t, &rpb.GetTreeResponse{
		Directories:   []*rpb.Directory{dir1, dir2},
		NextPageToken: "tok1",
	})
	page2 := marshal(t, &rpb.GetTreeResponse{
		Directories: []*rpb.Directory{dir1},
	})

	var resp rawTreeResponse
	if err := resp.parse(page1); err != nil {
		t.Fatalf("parse(page1)=%v", err)
	}
	if len(resp.dirs) != 2 || resp.nextPageToken != "tok1" {
		t.Fatalf("after page1: dirs=%d token=%q", len(resp.dirs), resp.nextPageToken)
	}
	prevCap := cap(resp.dirs)
	resp.free()
	if len(resp.dirs) != 0 || cap(resp.dirs) != prevCap || resp.nextPageToken != "" {
		t.Fatalf("after free: len=%d cap=%d (want %d) token=%q", len(resp.dirs), cap(resp.dirs), prevCap, resp.nextPageToken)
	}
	if err := resp.parse(page2); err != nil {
		t.Fatalf("parse(page2)=%v", err)
	}
	if len(resp.dirs) != 1 || resp.nextPageToken != "" {
		t.Fatalf("after page2: dirs=%d token=%q; want 1 and empty", len(resp.dirs), resp.nextPageToken)
	}
	// Oversized dirs backing array is dropped on free.
	resp.dirs = make([][]byte, 1, maxRetainedRawTreeDirs+1)
	resp.free()
	if resp.dirs != nil {
		t.Errorf("after free of oversized dirs: cap=%d; want nil", cap(resp.dirs))
	}
}

func TestWalkTreeStream_LoopAndDiamond(t *testing.T) {
	ctx := t.Context()
	c := &Client{}
	c.walkdirCache.Init(-1, walkdirEntryBytes)

	dA := digest.SHA256.FromBytes([]byte("A"))
	dB := digest.SHA256.FromBytes([]byte("B"))
	c.walkdirCache.LoadOrStore(dA, NewDir(&rpb.Directory{
		Directories: []*rpb.DirectoryNode{{Name: "b", Digest: dB.Proto()}},
	}))
	c.walkdirCache.LoadOrStore(dB, NewDir(&rpb.Directory{
		Directories: []*rpb.DirectoryNode{{Name: "a", Digest: dA.Proto()}},
	}))
	var stats walkDirStats
	seeds := []walkSeed[string]{{digest: dA, item: walkWaitItem[string]{state: "root"}}}
	if err := walkTreeStream(ctx, c, dA, seeds, &stats, nil, func(string, digest.Digest, *Dir, []string) error {
		return nil
	}); err == nil {
		t.Fatal("walkTreeStream on cyclic directory = nil; want loop error")
	}

	// Diamond DAG with a child under dShared so handleOne pushes dShared onto
	// ancStack under dLeft and must pop it before walking dRight.
	dLeaf := digest.SHA256.FromBytes([]byte("leaf"))
	dShared := digest.SHA256.FromBytes([]byte("shared"))
	dLeft := digest.SHA256.FromBytes([]byte("left"))
	dRight := digest.SHA256.FromBytes([]byte("right"))
	dRoot := digest.SHA256.FromBytes([]byte("root"))
	c.walkdirCache.LoadOrStore(dLeaf, NewDir(&rpb.Directory{}))
	c.walkdirCache.LoadOrStore(dShared, NewDir(&rpb.Directory{
		Directories: []*rpb.DirectoryNode{{Name: "leaf", Digest: dLeaf.Proto()}},
	}))
	c.walkdirCache.LoadOrStore(dLeft, NewDir(&rpb.Directory{
		Directories: []*rpb.DirectoryNode{{Name: "s", Digest: dShared.Proto()}},
	}))
	c.walkdirCache.LoadOrStore(dRight, NewDir(&rpb.Directory{
		Directories: []*rpb.DirectoryNode{{Name: "s", Digest: dShared.Proto()}},
	}))
	c.walkdirCache.LoadOrStore(dRoot, NewDir(&rpb.Directory{
		Directories: []*rpb.DirectoryNode{
			{Name: "l", Digest: dLeft.Proto()},
			{Name: "r", Digest: dRight.Proto()},
		},
	}))
	visits := 0
	seeds = []walkSeed[string]{{digest: dRoot, item: walkWaitItem[string]{state: ""}}}
	if err := walkTreeStream(ctx, c, dRoot, seeds, &stats, nil, func(string, digest.Digest, *Dir, []string) error {
		visits++
		return nil
	}); err != nil {
		t.Fatalf("walkTreeStream on diamond = %v; want nil", err)
	}
	if visits != 7 {
		t.Errorf("visits = %d; want 7", visits)
	}
}
