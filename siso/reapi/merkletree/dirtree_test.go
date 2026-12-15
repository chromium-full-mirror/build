// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package merkletree

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/path"
)

func testBlobData(s string) blob.Data {
	return blob.FromBytes(digest.SHA256, s, []byte(s))
}

func flatDigest(t *testing.T, entries []Entry) (digest.Digest, error) {
	t.Helper()
	// Sort entries by Name like execute.Cmd.inputTree does before Set.
	sorted := slices.Clone(entries)
	slices.SortFunc(sorted, func(a, b Entry) int {
		if a.Name < b.Name {
			return -1
		}
		if a.Name > b.Name {
			return 1
		}
		return 0
	})
	mt := NewPooled(digest.SHA256, nil)
	defer mt.Release()
	for _, e := range sorted {
		if err := mt.Set(e); err != nil {
			return digest.Digest{}, err
		}
	}
	return mt.Build(t.Context())
}

func TestAppendDirectoryProtoMatchesMarshal(t *testing.T) {
	dEmpty := digest.SHA256.FromBytes(nil)
	dSmall := digest.SHA256.FromBytes([]byte("hello"))
	dLarge := digest.Digest{Hash: dSmall.Hash, SizeBytes: 1 << 40}
	dSizeOnly := digest.Digest{SizeBytes: 42}
	dDir := digest.SHA256.FromBytes([]byte("dir-bytes"))

	files := []dirFile{
		{name: "a.txt", digest: dEmpty, isExecutable: false},
		{name: "b.sh", digest: dSmall, isExecutable: true},
		{name: "c.bin", digest: dLarge, isExecutable: false},
		{name: "d.sizeonly", digest: dSizeOnly, isExecutable: false},
		{name: "z.zero", digest: digest.Digest{}, isExecutable: false},
	}
	dirs := []dirDigestChild{
		{name: "d1", d: dEmpty},
		{name: "d2", d: dDir},
	}
	symlinks := []dirSymlink{
		{name: "l1", target: "a.txt"},
		{name: "l2", target: "../other/dir"},
	}

	got := appendDirectoryProto(nil, files, dirs, symlinks)

	dirProto := &rpb.Directory{
		Files: []*rpb.FileNode{
			{Name: "a.txt", Digest: dEmpty.Proto(), IsExecutable: false},
			{Name: "b.sh", Digest: dSmall.Proto(), IsExecutable: true},
			{Name: "c.bin", Digest: dLarge.Proto(), IsExecutable: false},
			{Name: "d.sizeonly", Digest: dSizeOnly.Proto(), IsExecutable: false},
			{Name: "z.zero", Digest: nil, IsExecutable: false},
		},
		Directories: []*rpb.DirectoryNode{
			{Name: "d1", Digest: dEmpty.Proto()},
			{Name: "d2", Digest: dDir.Proto()},
		},
		Symlinks: []*rpb.SymlinkNode{
			{Name: "l1", Target: "a.txt"},
			{Name: "l2", Target: "../other/dir"},
		},
	}
	want, err := proto.Marshal(dirProto)
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("wire bytes differ:\ngot:  %x\nwant: %x", got, want)
	}
}

func TestEphemeralEmptyNodesReuseSingletons(t *testing.T) {
	empty, err := BuildEphemeralDirNode(nil)
	if err != nil {
		t.Fatal(err)
	}
	if empty != emptyDirNode {
		t.Errorf("BuildEphemeralDirNode(nil) = %p; want emptyDirNode (%p)", empty, emptyDirNode)
	}
	wd, err := BuildEphemeralDirNode([]Entry{{Name: "out/work"}})
	if err != nil {
		t.Fatal(err)
	}
	leaf := wd.dirs[0].node.dirs[0].node
	if leaf != emptyExplicitDirNode {
		t.Errorf("empty ephemeral leaf = %p; want emptyExplicitDirNode (%p)", leaf, emptyExplicitDirNode)
	}
}

func TestDirNodeMergeAndPointerSharing(t *testing.T) {
	aEnts := []Entry{
		{Name: "prebuilts/clang/bin/clang", Data: testBlobData("clang"), IsExecutable: true},
		{Name: "prebuilts/clang/include/stddef.h", Data: testBlobData("stddef")},
		{Name: "prebuilts/clang/lib/libc.a", Data: testBlobData("libc")},
	}
	bEnts := []Entry{
		{Name: "prebuilts/gcc/sysroot/usr/include/stdio.h", Data: testBlobData("stdio")},
		{Name: "prebuilts/clang/include/stddef.h", Data: testBlobData("stddef")},
		{Name: "prebuilts/clang/include/stdint.h", Data: testBlobData("stdint")},
	}
	cEnts := []Entry{
		{Name: "external/app/main.cc", Data: testBlobData("main")},
		{Name: "prebuilts/clang/bin/extra", Data: testBlobData("extra")},
	}

	a, err := BuildDirNode(aEnts)
	if err != nil {
		t.Fatal(err)
	}
	b, err := BuildDirNode(bEnts)
	if err != nil {
		t.Fatal(err)
	}
	c, err := BuildEphemeralDirNode(cEnts)
	if err != nil {
		t.Fatal(err)
	}

	// Persistent merge of A and B must share unmodified subtrees by pointer.
	ab, err := MergeDirNodes(a, b)
	if err != nil {
		t.Fatal(err)
	}
	aPre := a.dirs[0].node
	bPre := b.dirs[0].node
	abPre := ab.dirs[0].node
	if abPre.dirs[1].node != bPre.dirs[1].node {
		t.Errorf("expected prebuilts/gcc pointer to be shared")
	}
	if abPre.dirs[0].node.dirs[0].node != aPre.dirs[0].node.dirs[0].node {
		t.Errorf("expected prebuilts/clang/bin pointer to be shared")
	}
	if abPre.dirs[0].node.dirs[2].node != aPre.dirs[0].node.dirs[2].node {
		t.Errorf("expected prebuilts/clang/lib pointer to be shared")
	}
	if got := ab.LeafCount(); got != 5 {
		t.Errorf("ab.LeafCount() = %d; want 5 distinct files", got)
	}

	want, err := flatDigest(t, slices.Concat(aEnts, bEnts, cEnts))
	if err != nil {
		t.Fatal(err)
	}
	eph3, err := MergeEphemeralDirNodes(a, b, c)
	if err != nil {
		t.Fatalf("MergeEphemeralDirNodes(a, b, c): %v", err)
	}
	got3, err := eph3.Digest(digest.SHA256)
	if err != nil {
		t.Fatalf("eph3.Digest: %v", err)
	}
	if got3 != want {
		t.Errorf("MergeEphemeralDirNodes(a, b, c).Digest = %s; want %s", got3, want)
	}
	eph2, err := MergeEphemeralDirNodes(ab, c)
	if err != nil {
		t.Fatalf("MergeEphemeralDirNodes(ab, c): %v", err)
	}
	got2, err := eph2.Digest(digest.SHA256)
	if err != nil {
		t.Fatalf("eph2.Digest: %v", err)
	}
	if got2 != want {
		t.Errorf("MergeEphemeralDirNodes(ab, c).Digest = %s; want %s", got2, want)
	}
	mergedAll, err := MergeDirNodes(a, b, c)
	if err != nil {
		t.Fatalf("MergeDirNodes(a, b, c): %v", err)
	}
	gotMerged, err := mergedAll.Digest(digest.SHA256)
	if err != nil {
		t.Fatalf("mergedAll.Digest: %v", err)
	}
	if gotMerged != want {
		t.Errorf("mergedAll.Digest = %s; want %s", gotMerged, want)
	}
}

func TestDirNodeEqualDigestShortCircuit(t *testing.T) {
	ents := []Entry{
		{Name: "a/b/c.h", Data: testBlobData("c")},
		{Name: "a/b/d.h", Data: testBlobData("d")},
	}
	n1, err := BuildDirNode(ents)
	if err != nil {
		t.Fatal(err)
	}
	n2, err := BuildDirNode(ents)
	if err != nil {
		t.Fatal(err)
	}
	d1, err := n1.Digest(digest.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	d2, err := n2.Digest(digest.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	if d1 != d2 {
		t.Fatalf("digests differ: %s != %s", d1, d2)
	}
	m, err := MergeDirNodes(n1, n2)
	if err != nil {
		t.Fatal(err)
	}
	if m != n1 {
		t.Errorf("expected identical-digest MergeDirNodes to reuse pointer n1")
	}
	me, err := MergeEphemeralDirNodes(n1, n2)
	if err != nil {
		t.Fatal(err)
	}
	if me != n1 {
		t.Errorf("expected identical-digest MergeEphemeralDirNodes to reuse pointer n1")
	}
	md, err := me.Digest(digest.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	if md != d1 {
		t.Errorf("me.Digest = %s; want %s", md, d1)
	}
}

func TestDirNodeEqualDigestShortCircuit_DescendantExplicitDir(t *testing.T) {
	implicit, err := BuildDirNode([]Entry{
		{Name: "a/link/f.h", Data: testBlobData("f")},
	})
	if err != nil {
		t.Fatal(err)
	}
	explicit, err := BuildDirNode([]Entry{
		{Name: "a/link"},
		{Name: "a/link/f.h", Data: testBlobData("f")},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Warm both digest caches; dirFlagExplicitDir is not encoded in the proto.
	if _, err := implicit.Digest(digest.SHA256); err != nil {
		t.Fatal(err)
	}
	if _, err := explicit.Digest(digest.SHA256); err != nil {
		t.Fatal(err)
	}
	merged, err := MergeDirNodes(implicit, explicit)
	if err != nil {
		t.Fatal(err)
	}
	sym, err := BuildEphemeralDirNode([]Entry{
		{Name: "a/link", Target: "../b"},
	})
	if err != nil {
		t.Fatal(err)
	}
	withSym, err := MergeEphemeralDirNodes(merged, sym)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveSymlinkDirs(withSym); !errors.Is(err, ErrDirTreeFallback) {
		t.Fatalf("ResolveSymlinkDirs err = %v; want ErrDirTreeFallback (descendant explicit dir must survive merge)", err)
	}
}

func TestDirNodeBuildEdgeCases(t *testing.T) {
	t.Run("empty_name_dir", func(t *testing.T) {
		ents := []Entry{
			{Name: ""},
			{Name: "a/f.h", Data: testBlobData("f")},
		}
		n, err := BuildDirNode(ents)
		if err != nil {
			t.Fatalf("BuildDirNode with empty dir name: %v", err)
		}
		got, err := n.Digest(digest.SHA256)
		if err != nil {
			t.Fatal(err)
		}
		want, err := flatDigest(t, ents)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("got %s; want %s", got, want)
		}
	})
	t.Run("invalid_utf8_name", func(t *testing.T) {
		if _, err := BuildDirNode([]Entry{{Name: "a/\xffbad", Data: testBlobData("x")}}); err == nil {
			t.Errorf("BuildDirNode accepted invalid UTF-8 file name; want error")
		}
	})
	t.Run("invalid_utf8_symlink_target", func(t *testing.T) {
		if _, err := BuildDirNode([]Entry{{Name: "a/sym", Target: "bad/\xfftarget"}}); err == nil {
			t.Errorf("BuildDirNode accepted invalid UTF-8 symlink target; want error")
		}
	})
	t.Run("leaf_dot_explicit", func(t *testing.T) {
		n, err := BuildDirNode([]Entry{
			{Name: "./a/link/."},
			{Name: "a/link", Target: "../b"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ResolveSymlinkDirs(n); !errors.Is(err, ErrDirTreeFallback) {
			t.Errorf("ResolveSymlinkDirs err = %v; want ErrDirTreeFallback", err)
		}
	})
}

func TestDirNodeResolveSymlinkDirs(t *testing.T) {
	groupEnts := []Entry{
		{Name: "prebuilts/clang/include/a.h", Data: testBlobData("a")},
		{Name: "prebuilts/clang/lib/libc++.so", Target: "libc++.so.1"},
		{Name: "prebuilts/clang/lib/libc++.so.1", Data: testBlobData("lib")},
	}
	ownEnts := []Entry{
		{Name: "frameworks/native/include/gui", Target: "../libs/gui/include/gui"},
		{Name: "frameworks/native/include/gui/A.h", Data: testBlobData("A")},
		{Name: "frameworks/native/include/gui/sub/B.h", Data: testBlobData("B")},
		{Name: "frameworks/native/libs/gui/include/gui/A.h", Data: testBlobData("A")},
		{Name: "frameworks/native/libs/gui/include/gui/C.h", Data: testBlobData("C")},
	}

	gNode, err := BuildDirNode(groupEnts)
	if err != nil {
		t.Fatal(err)
	}
	oNode, err := BuildEphemeralDirNode(ownEnts)
	if err != nil {
		t.Fatal(err)
	}

	merged, err := MergeEphemeralDirNodes(gNode, oNode)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := merged.Digest(digest.SHA256); !errors.Is(err, ErrSymlinkDir) {
		t.Fatalf("merged.Digest err = %v; want ErrSymlinkDir", err)
	}
	resolved, err := ResolveSymlinkDirs(merged)
	if err != nil {
		t.Fatalf("ResolveSymlinkDirs: %v", err)
	}
	got, err := resolved.Digest(digest.SHA256)
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}
	want, err := flatDigest(t, slices.Concat(groupEnts, ownEnts))
	if err != nil {
		t.Fatalf("flatDigest: %v", err)
	}
	if got != want {
		t.Errorf("got %s; want %s", got, want)
	}
	if resolved.flags&dirFlagEphemeral == 0 {
		t.Errorf("ResolveSymlinkDirs dropped dirFlagEphemeral on ephemeral merged root")
	}
	if resolved.digestDone.Load() {
		t.Errorf("ephemeral resolved root cached digest unexpectedly")
	}
	// Distinct leaves: 3 in groupEnts + 1 symlink + 3 unique files in ownEnts (A.h deduped after relocation) = 7.
	if got := resolved.LeafCount(); got != 7 {
		t.Errorf("resolved.LeafCount() = %d; want 7", got)
	}
}

func TestDirNodeResolveSymlinkDirsFallbacks(t *testing.T) {
	tests := []struct {
		name         string
		entries      []Entry
		wantFallback bool
	}{
		{
			name: "self_cycle",
			entries: []Entry{
				{Name: "a/link", Target: "."},
				{Name: "a/link/f.h", Data: testBlobData("f")},
			},
			wantFallback: true,
		},
		{
			name: "chained_symlink_dir",
			entries: []Entry{
				{Name: "a/d1/inner", Target: "../other"},
				{Name: "a/d2/link", Target: "../d1"},
				{Name: "a/d2/link/inner/f.h", Data: testBlobData("f")},
			},
			wantFallback: true,
		},
		{
			name: "target_is_root",
			entries: []Entry{
				{Name: "a/link", Target: ".."},
				{Name: "a/link/f.h", Data: testBlobData("f")},
			},
			wantFallback: true,
		},
		{
			name: "target_escapes_workspace",
			entries: []Entry{
				{Name: "a/link", Target: "../../outside"},
				{Name: "a/link/f.h", Data: testBlobData("f")},
			},
			wantFallback: true,
		},
		{
			name: "target_is_abs",
			entries: []Entry{
				{Name: "a/link", Target: "/abs/dir"},
				{Name: "a/link/f.h", Data: testBlobData("f")},
			},
			wantFallback: true,
		},
		{
			name: "target_has_backslash",
			entries: []Entry{
				{Name: "a/link", Target: `..\dir`},
				{Name: "a/link/f.h", Data: testBlobData("f")},
			},
			wantFallback: true,
		},
		{
			name: "link_path_has_backslash",
			entries: []Entry{
				{Name: `a\b/link`, Target: "../c"},
				{Name: `a\b/link/f.h`, Data: testBlobData("f")},
			},
			wantFallback: true,
		},
		{
			name: "target_drive_relative",
			entries: []Entry{
				{Name: "a/link", Target: "C:x"},
				{Name: "a/link/f.h", Data: testBlobData("f")},
			},
			wantFallback: true,
		},
		{
			name: "link_path_drive_relative",
			entries: []Entry{
				{Name: "C:a/link", Target: "../c"},
				{Name: "C:a/link/f.h", Data: testBlobData("f")},
			},
			wantFallback: true,
		},
		{
			name: "cleaned_target_drive_relative",
			entries: []Entry{
				{Name: "a/link", Target: "../C:other"},
				{Name: "a/link/f.h", Data: testBlobData("f")},
			},
			wantFallback: true,
		},
		{
			name: "target_has_nul_byte",
			entries: []Entry{
				{Name: "a/link", Target: "b\x00c"},
				{Name: "a/link/f.h", Data: testBlobData("f")},
			},
			wantFallback: true,
		},
		{
			name: "target_non_leading_dotdot",
			entries: []Entry{
				{Name: "a/link", Target: "sub/../other"},
				{Name: "a/link/f.h", Data: testBlobData("f")},
			},
			wantFallback: true,
		},
		{
			name: "explicit_dir_collision",
			entries: []Entry{
				{Name: "a/link", Target: "../b"},
				{Name: "a/link"},
				{Name: "a/link/f.h", Data: testBlobData("f")},
			},
			wantFallback: true,
		},
		{
			name: "relocated_subtree_has_symlink",
			entries: []Entry{
				{Name: "a/link", Target: "../b"},
				{Name: "a/link/sub", Target: "x"},
				{Name: "a/link/f.h", Data: testBlobData("f")},
			},
			wantFallback: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			n, err := BuildDirNode(tc.entries)
			if err != nil {
				t.Fatal(err)
			}
			resolved, err := ResolveSymlinkDirs(n)
			if tc.wantFallback {
				if !errors.Is(err, ErrDirTreeFallback) {
					t.Errorf("ResolveSymlinkDirs err = %v; want ErrDirTreeFallback", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveSymlinkDirs: %v", err)
			}
			got, err := resolved.Digest(digest.SHA256)
			if err != nil {
				t.Fatalf("Digest: %v", err)
			}
			want, err := flatDigest(t, tc.entries)
			if err != nil {
				t.Fatalf("flatDigest: %v", err)
			}
			if got != want {
				t.Errorf("got %s; want %s", got, want)
			}
		})
	}
}

func TestDirNodeConcurrentDigest(t *testing.T) {
	var ents []Entry
	for i := range 200 {
		ents = append(ents, Entry{
			Name: path.Path(fmt.Sprintf("dir%d/sub%d/f%d.h", i%7, i%5, i)),
			Data: testBlobData(fmt.Sprintf("content-%d", i)),
		})
	}
	root, err := BuildDirNode(ents)
	if err != nil {
		t.Fatal(err)
	}
	want, err := flatDigest(t, ents)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 20 {
				got, err := root.Digest(digest.SHA256)
				if err != nil {
					t.Errorf("Digest: %v", err)
					return
				}
				if got != want {
					t.Errorf("Digest = %s; want %s", got, want)
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestDirNodePropertyVsMerkleTree(t *testing.T) {
	dirs := []string{
		"a", "b", "c", "a/x", "a/y", "b/x", "b/z", "c/w",
		"out/Default", "out/Default/gen", "out/x",
	}
	numSeeds := 1000
	if env := os.Getenv("DIRTREE_PROPERTY_SEEDS"); env != "" {
		n, err := strconv.Atoi(env)
		if err != nil || n <= 0 {
			t.Fatalf("invalid DIRTREE_PROPERTY_SEEDS=%q", env)
		}
		numSeeds = n
	}
	var errCases, preHashed, explicitDirs int
	for seed := range uint64(numSeeds) {
		rng := rand.New(rand.NewPCG(seed+1, seed*31+7))
		pool := make(map[string]Entry)
		nFiles := 5 + rng.IntN(25)
		for i := range nFiles {
			d := dirs[rng.IntN(len(dirs))]
			name := fmt.Sprintf("%s/f%d.h", d, i%12)
			if _, ok := pool[name]; ok {
				continue
			}
			pool[name] = Entry{
				Name:         path.Path(name),
				Data:         testBlobData(fmt.Sprintf("s%d-%s", seed, name)),
				IsExecutable: rng.IntN(4) == 0,
			}
		}
		if rng.IntN(3) == 0 {
			// Explicit empty directory (with or without files inside).
			d := dirs[rng.IntN(len(dirs))]
			pool[d] = Entry{Name: path.Path(d)}
			explicitDirs++
		}
		hasSymlink := false
		if rng.IntN(2) == 0 {
			d := dirs[rng.IntN(len(dirs))]
			name := fmt.Sprintf("%s/sym%d", d, rng.IntN(3))
			if _, ok := pool[name]; !ok {
				pool[name] = Entry{Name: path.Path(name), Target: "f0.h"}
				hasSymlink = true
			}
		}
		if rng.IntN(3) == 0 {
			pool["a/slink"] = Entry{Name: "a/slink", Target: "../b/z"}
			pool["a/slink/rel.h"] = Entry{Name: "a/slink/rel.h", Data: testBlobData(fmt.Sprintf("rel-%d", seed))}
			hasSymlink = true
		}

		all := make([]Entry, 0, len(pool)+2)
		for _, e := range pool {
			all = append(all, e)
		}
		if !hasSymlink && rng.IntN(5) == 0 {
			// Exercise unclean ".." paths when no symlinks are present.
			all = append(all, Entry{
				Name: "a/x/../y/up.h",
				Data: testBlobData(fmt.Sprintf("up-%d", seed)),
			})
		}
		// Inject conflicting file/dir/symlink entries on 10% of seeds to cover error parity.
		if rng.IntN(10) == 0 && len(all) > 0 {
			e := all[0]
			if !e.Data.IsZero() {
				all = append(all, Entry{Name: e.Name, Data: testBlobData("conflict-other")})
			}
		}

		k := 2 + rng.IntN(4)
		parts := make([][]Entry, k)
		for _, e := range all {
			p1 := rng.IntN(k)
			parts[p1] = append(parts[p1], e)
			if rng.IntN(3) == 0 {
				p2 := rng.IntN(k)
				parts[p2] = append(parts[p2], e)
			}
		}

		workDir := path.Path("out/Default")
		flatEnts := append(slices.Clone(all), Entry{Name: workDir})
		want, flatErr := flatDigest(t, flatEnts)

		var dtErr error
		nodes := make([]*DirNode, 0, k)
		warm := rng.IntN(2) == 0
		for _, part := range parts {
			n, err := BuildDirNode(part)
			if err != nil {
				dtErr = err
				break
			}
			if warm && !n.hasSymlinkDir() {
				if _, derr := n.Digest(digest.SHA256); derr != nil {
					t.Fatalf("seed %d warm Digest: %v", seed, derr)
				}
				preHashed++
			}
			nodes = append(nodes, n)
		}

		var got digest.Digest
		if dtErr == nil {
			wdNode, err := BuildEphemeralDirNode([]Entry{{Name: workDir}})
			if err != nil {
				t.Fatalf("seed %d wdNode: %v", seed, err)
			}
			mergeNodes := append(slices.Clone(nodes), wdNode)
			var merged *DirNode
			merged, dtErr = MergeEphemeralDirNodes(mergeNodes...)
			if dtErr == nil {
				var rerr error
				merged, rerr = ResolveSymlinkDirs(merged)
				if errors.Is(rerr, ErrDirTreeFallback) {
					continue
				}
				dtErr = rerr
			}
			if dtErr == nil {
				got, dtErr = merged.Digest(digest.SHA256)
			}
		}
		if flatErr != nil {
			errCases++
			if dtErr == nil {
				t.Fatalf("seed %d: flat errored (%v), but DirNode succeeded (%s)", seed, flatErr, got)
			}
			continue
		}
		if dtErr != nil {
			t.Fatalf("seed %d: DirNode errored (%v), but flat succeeded (%s)", seed, dtErr, want)
		}
		if got != want {
			t.Fatalf("seed %d: got %s != flat %s", seed, got, want)
		}
	}
	if errCases == 0 || preHashed == 0 || explicitDirs == 0 {
		t.Errorf("property coverage gaps: errCases=%d preHashed=%d explicitDirs=%d", errCases, preHashed, explicitDirs)
	}
}

func TestDirNodeAccessorsAndDigestFastPath(t *testing.T) {
	for _, n := range []*DirNode{nil, {}} {
		if n.DirectLeafCount() != 0 || n.NumDirs() != 0 {
			t.Errorf("%v counts = (%d, %d); want (0, 0)", n, n.DirectLeafCount(), n.NumDirs())
		}
		if got, err := n.Digest(digest.SHA256); err != nil || got != digest.SHA256.Empty() {
			t.Errorf("%v.Digest = (%s, %v); want (%s, nil)", n, got, err, digest.SHA256.Empty())
		}
	}
	root, err := BuildDirNode([]Entry{
		{Name: "top.txt", Data: testBlobData("top")},
		{Name: "top.lnk", Target: "top.txt"},
		{Name: "z/f.h", Data: testBlobData("z")},
		{Name: "a/f.h", Data: testBlobData("a")},
		{Name: "a/empty"},
	})
	if err != nil {
		t.Fatal(err)
	}
	n0, d0 := root.Dir(0)
	n1, d1 := root.Dir(1)
	if root.DirectLeafCount() != 2 || root.NumDirs() != 2 || n0 != "a" || n1 != "z" ||
		d0.DirectLeafCount() != 1 || d0.NumDirs() != 1 || d1.DirectLeafCount() != 1 || d1.NumDirs() != 0 {
		t.Fatalf("unexpected accessors: root=(%d,%d) dirs=[%s(%d,%d), %s(%d,%d)]",
			root.DirectLeafCount(), root.NumDirs(), n0, d0.DirectLeafCount(), d0.NumDirs(), n1, d1.DirectLeafCount(), d1.NumDirs())
	}
	sha1, err := root.Digest(digest.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	if sha2, err := root.Digest(digest.SHA256); err != nil || sha2 != sha1 {
		t.Errorf("cached Digest(SHA256) = (%s, %v); want (%s, nil)", sha2, err, sha1)
	}
	blake3, err := digest.ParseFunction("blake3")
	if err != nil {
		t.Fatal(err)
	}
	if b3, err := root.Digest(blake3); err != nil || b3 == sha1 {
		t.Errorf("Digest(blake3) = (%s, %v); want distinct from SHA256 %s", b3, err, sha1)
	}
	colliding, err := BuildDirNode([]Entry{{Name: "link", Target: "real"}, {Name: "link/a.h", Data: testBlobData("a")}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := colliding.Digest(digest.SHA256); !errors.Is(err, ErrSymlinkDir) {
		t.Errorf("colliding.Digest = %v; want ErrSymlinkDir", err)
	}
}
