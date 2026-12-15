// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package execute

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

func testFile(p, content string) merkletree.Entry {
	return merkletree.Entry{Name: path.Path(p), Data: blob.FromBytes(digest.SHA256, p, []byte(content))}
}

func mustDirNode(t *testing.T, ents ...merkletree.Entry) *merkletree.DirNode {
	t.Helper()
	n, err := merkletree.BuildDirNode(ents)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func mustSubdir(t *testing.T, n *merkletree.DirNode, name string) *merkletree.DirNode {
	t.Helper()
	for i := range n.NumDirs() {
		if cn, ch := n.Dir(i); cn == name {
			return ch
		}
	}
	t.Fatalf("child %q not found", name)
	return nil
}

func mustDigest(t *testing.T, n *merkletree.DirNode) digest.Digest {
	t.Helper()
	d, err := n.Digest(digest.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func newTestIndex(t *testing.T, excludeDir path.Path, verifyAll bool) (*DirTreeState, *DirTreeIndex) {
	t.Helper()
	s := NewDirTreeState(excludeDir)
	if err := s.EnableDirIndex(digest.SHA256, verifyAll); err != nil {
		t.Fatal(err)
	}
	return s, s.DirIndex()
}

type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestDirTreeIndex(t *testing.T) {
	t.Run("enable_validation", func(t *testing.T) {
		s := NewDirTreeState("out")
		if err := s.EnableDirIndex(digest.Function{}, false); err == nil || s.DirIndex() != nil {
			t.Fatalf("zero fn: err=%v idx=%v; want error and nil", err, s.DirIndex())
		}
		for _, inTree := range []path.Path{".", "./"} {
			s := NewDirTreeState(inTree)
			if err := s.EnableDirIndex(digest.SHA256, false); err == nil || s.DirIndex() != nil {
				t.Fatalf("in-tree excludeDir=%q: err=%v idx=%v; want error and nil", inTree, err, s.DirIndex())
			}
		}
		_, idx := newTestIndex(t, "out/", false)
		idx.register(mustDirNode(t, testFile("out/gen/a.h", "g")))
		if idx.Root().Child("out") != nil {
			t.Errorf("unclean excludeDir failed to exclude out/gen/a.h")
		}
	})

	t.Run("counts_no_root_and_empty", func(t *testing.T) {
		_, idx := newTestIndex(t, "out", false)
		idx.register(nil)
		idx.register(&merkletree.DirNode{})
		idx.register(mustDirNode(t, testFile("top.h", "top")))
		if st := idx.Stats(); st.RegisteredTrees != 0 || st.IndexedEntries != 0 || st.TrieNodes != 1 {
			t.Fatalf("after empty/root-only: %+v", st)
		}
		tree := mustDirNode(t,
			testFile("tc/bin/clang", "bin"),
			merkletree.Entry{Name: "tc/bin/clang++", Target: "clang"},
			testFile("tc/inc/a.h", "a"),
			merkletree.Entry{Name: "tc/inc/empty"},
		)
		idx.register(tree)
		if c, ok := idx.Root().Match(mustDigest(t, tree)); ok || c != 0 {
			t.Errorf("root Match = (%d, %t); want (0, false)", c, ok)
		}
		tc := mustSubdir(t, tree, "tc")
		dTC := mustDigest(t, tc)
		if c, ok := idx.Root().Child("tc").Match(dTC); !ok || c != 4 {
			t.Errorf("tc Match = (%d, %t); want (4, true)", c, ok)
		}
		if c, ok := idx.Root().Child("tc").Match(digest.Digest{Hash: dTC.Hash, SizeBytes: dTC.SizeBytes + 1}); ok || c != 0 {
			t.Errorf("wrong SizeBytes Match = (%d, %t); want (0, false)", c, ok)
		}
		if c, ok := idx.Root().Child("tc").Child("inc").Match(mustDigest(t, mustSubdir(t, tc, "inc"))); !ok || c != 2 {
			t.Errorf("tc/inc Match = (%d, %t); want (2, true)", c, ok)
		}
		if idx.Root().Child("tc").Child("inc").Child("empty") != nil {
			t.Errorf("empty child dir allocated a trie node")
		}
		if st := idx.Stats(); st.RegisteredTrees != 1 || st.TrieNodes != 4 || st.IndexedEntries != 3 {
			t.Errorf("Stats = %+v; want trees=1 nodes=4 entries=3", st)
		}
	})

	t.Run("dedup_and_map_promotion", func(t *testing.T) {
		_, idx := newTestIndex(t, "out", false)
		t1 := mustDirNode(t, testFile("tc/bin/c", "c"), testFile("tc/inc/a.h", "a"))
		t2 := mustDirNode(t, testFile("tc/bin/c", "c"), testFile("tc/inc/b.h", "b"))
		idx.register(t1)
		idx.register(t1)
		idx.register(t2)
		if st := idx.Stats(); st.RegisteredTrees != 2 || st.TrieNodes != 4 || st.IndexedEntries != 5 {
			t.Fatalf("dedup Stats = %+v; want trees=2 nodes=4 entries=5", st)
		}

		// Cross dirIndexMapThreshold for both children and entries on "shared".
		_, pidx := newTestIndex(t, "out", false)
		var shD, subD [10]digest.Digest
		for i := range 10 {
			tr := mustDirNode(t,
				testFile(fmt.Sprintf("shared/f%d.h", i), fmt.Sprintf("f%d", i)),
				testFile(fmt.Sprintf("shared/s%d/x.h", i), fmt.Sprintf("x%d", i)),
			)
			pidx.register(tr)
			sh := mustSubdir(t, tr, "shared")
			shD[i] = mustDigest(t, sh)
			subD[i] = mustDigest(t, mustSubdir(t, sh, fmt.Sprintf("s%d", i)))
		}
		for i := range 10 {
			if c, ok := pidx.Root().Child("shared").Match(shD[i]); !ok || c != 2 {
				t.Errorf("shared[%d] = (%d, %t); want (2, true)", i, c, ok)
			}
			if c, ok := pidx.Root().Child("shared").Child(fmt.Sprintf("s%d", i)).Match(subD[i]); !ok || c != 1 {
				t.Errorf("shared/s%d = (%d, %t); want (1, true)", i, c, ok)
			}
		}
		if st := pidx.Stats(); st.TrieNodes != 12 || st.IndexedEntries != 20 {
			t.Errorf("promoted Stats = %+v; want nodes=12 entries=20", st)
		}
		// Direct nil -> map promotion on a single wide tree.
		var wideEnts []merkletree.Entry
		for i := range 10 {
			wideEnts = append(wideEnts, testFile(fmt.Sprintf("wide/c%d/a.h", i), "a"))
		}
		wide := mustDirNode(t, wideEnts...)
		pidx.register(wide)
		if c, ok := pidx.Root().Child("wide").Child("c9").Match(mustDigest(t, mustSubdir(t, mustSubdir(t, wide, "wide"), "c9"))); !ok || c != 1 {
			t.Errorf("wide/c9 = (%d, %t); want (1, true)", c, ok)
		}
	})

	t.Run("exclude_dir_and_symlink_dir", func(t *testing.T) {
		outTree := mustDirNode(t, testFile("out/gen/a.h", "g"))
		_, idx := newTestIndex(t, "out", false)
		idx.register(outTree)
		if idx.Root().Child("out") != nil {
			t.Errorf("tree under excludeDir indexed")
		}
		_, nested := newTestIndex(t, "out/Default", false)
		nested.register(mustDirNode(t, merkletree.Entry{Name: "out", Target: "x"}, testFile("keep/a.h", "a")))
		nested.register(mustDirNode(t, testFile("out/other/a.h", "a")))
		if nested.Root().Child("keep") != nil || nested.Root().Child("out").Child("other") == nil {
			t.Errorf("nested excludeDir: keep=%v other=%v", nested.Root().Child("keep"), nested.Root().Child("out").Child("other"))
		}
		_, noEx := newTestIndex(t, "", false)
		noEx.register(outTree)
		if noEx.Root().Child("out").Child("gen") == nil {
			t.Errorf("empty excludeDir rejected tree")
		}
		// Symlink-directory collisions (including cyclic) are rejected.
		idx.register(mustDirNode(t, merkletree.Entry{Name: "s/l", Target: "../o"}, testFile("s/l/b.h", "b")))
		idx.register(mustDirNode(t, merkletree.Entry{Name: "a/self", Target: ".."}, testFile("a/self/x", "x")))
		if st := idx.Stats(); st.RegisteredTrees != 0 || st.IndexedEntries != 0 || st.SymlinkDirSkipped != 2 {
			t.Errorf("symdir Stats = %+v; want trees=0 entries=0 symdir_skip=2", st)
		}
	})

	t.Run("max_entries_cap", func(t *testing.T) {
		_, idx := newTestIndex(t, "out", false)
		idx.maxEntries = 3
		deep := mustDirNode(t, testFile("a/b/c/d/f.h", "f"))
		idx.register(deep)
		a := mustSubdir(t, deep, "a")
		if _, ok := idx.Root().Child("a").Match(mustDigest(t, a)); ok {
			t.Errorf("a indexed past cap")
		}
		if c, ok := idx.Root().Child("a").Child("b").Match(mustDigest(t, mustSubdir(t, a, "b"))); !ok || c != 1 {
			t.Errorf("a/b = (%d, %t); want (1, true)", c, ok)
		}
		idx.register(mustDirNode(t, testFile("other/x.h", "x")))
		if st := idx.Stats(); st.IndexedEntries != 3 || st.RegisteredTrees != 1 || idx.Root().Child("other") != nil {
			t.Errorf("after cap Stats = %+v", st)
		}
	})

	t.Run("should_verify_and_record", func(t *testing.T) {
		_, on := newTestIndex(t, "out", false)
		_, all := newTestIndex(t, "out", true)
		for _, tc := range []struct {
			hash string
			want bool
		}{
			{"", false}, {"000", false}, {"zzzz", false},
			{"0000", true}, {"0400", true}, {"0401", false},
			{"0000000000000400deadbeef", true},
			{"00000000000003ffdeadbeef", false},
			{"fffffffffffffc00deadbeef", true},
		} {
			d := digest.Digest{Hash: tc.hash, SizeBytes: 1}
			if got := on.ShouldVerify(d); got != tc.want || on.ShouldVerify(d) != tc.want {
				t.Errorf("ShouldVerify(%q) = %t; want %t", tc.hash, got, tc.want)
			}
			if !all.ShouldVerify(d) {
				t.Errorf("verifyAll ShouldVerify(%q) = false", tc.hash)
			}
		}
		sampled := 0
		for i := range 16 * verifyDirTreeEvery {
			if on.ShouldVerify(digest.SHA256.FromBytes(fmt.Appendf(nil, "s-%d", i))) {
				sampled++
			}
		}
		if sampled < 4 || sampled > 40 {
			t.Errorf("sampled %d / %d; want near 16", sampled, 16*verifyDirTreeEvery)
		}

		var logBuf syncBuf
		ctx := clog.NewContext(t.Context(), clog.FromContext(t.Context()).WithWriter(&logBuf))
		s, idx := newTestIndex(t, "out", true)
		s.LogStats(ctx) // empty no-op
		idx.register(mustDirNode(t, testFile("tc/a.h", "a")))
		idx.RecordWalk(2, 10)
		idx.RecordWalk(0, 0)
		root := digest.Digest{Hash: "deadbeef", SizeBytes: 1}
		errA, errB := errors.New("a"), errors.New("b")
		idx.RecordVerify(ctx, root, 2, nil, 2, nil)
		idx.RecordVerify(ctx, root, 0, errA, 0, errB)
		if s.Broken() || idx.Stats().Mismatches != 0 {
			t.Fatalf("matching RecordVerify broke state: %+v", idx.Stats())
		}
		s.LogStats(ctx) // info path

		// Concurrent mismatches (count, false-hit, false-miss) break state and log once.
		var wg sync.WaitGroup
		for i := range 6 {
			wg.Go(func() {
				switch i % 3 {
				case 0:
					idx.RecordVerify(ctx, root, 2, nil, 3, nil)
				case 1:
					idx.RecordVerify(ctx, root, 2, nil, 0, errA)
				default:
					idx.RecordVerify(ctx, root, 0, errA, 2, nil)
				}
			})
		}
		wg.Wait()
		if !s.Broken() {
			t.Errorf("Broken() = false; want true")
		}
		if st := idx.Stats(); st.Walks != 2 || st.SkipHits != 2 || st.SkippedInputs != 10 || st.Verified != 8 || st.Mismatches != 6 {
			t.Errorf("Stats = %+v", st)
		}
		if got := strings.Count(logBuf.String(), "dirtree-phase2: mismatch"); got != 1 {
			t.Errorf("mismatch log count = %d; want 1\n%s", got, logBuf.String())
		}
		idx.register(mustDirNode(t, testFile("other/x.h", "x")))
		if idx.Root().Child("other") != nil {
			t.Errorf("register succeeded after mismatch")
		}
		s.LogStats(ctx) // error path
	})

	t.Run("concurrent_register_and_lookup", func(t *testing.T) {
		_, idx := newTestIndex(t, "out", false)
		const n = 128
		trees := make([]*merkletree.DirNode, n)
		dDir := make([]digest.Digest, n)
		dSh := make([]digest.Digest, n)
		for i := range n {
			trees[i] = mustDirNode(t,
				testFile(fmt.Sprintf("d%03d/f", i), fmt.Sprintf("v%d", i)),
				testFile(fmt.Sprintf("shared/f%03d", i), fmt.Sprintf("s%d", i)),
			)
			dDir[i] = mustDigest(t, mustSubdir(t, trees[i], fmt.Sprintf("d%03d", i)))
			dSh[i] = mustDigest(t, mustSubdir(t, trees[i], "shared"))
		}
		var wg sync.WaitGroup
		for i := range n {
			for range 2 {
				wg.Go(func() { idx.register(trees[i]) })
			}
			wg.Go(func() {
				name := fmt.Sprintf("d%03d", i)
				for range 50 {
					idx.Root().Child(name).Match(dDir[i])
					idx.Root().Child("shared").Match(dSh[i])
				}
			})
		}
		wg.Wait()
		if st := idx.Stats(); st.RegisteredTrees != n || st.TrieNodes != n+2 || st.IndexedEntries != 2*n {
			t.Errorf("Stats = %+v; want trees=%d nodes=%d entries=%d", st, n, n+2, 2*n)
		}
		for i := range n {
			if c, ok := idx.Root().Child(fmt.Sprintf("d%03d", i)).Match(dDir[i]); !ok || c != 1 {
				t.Errorf("d%03d Match = (%d, %t); want (1, true)", i, c, ok)
			}
			if c, ok := idx.Root().Child("shared").Match(dSh[i]); !ok || c != 1 {
				t.Errorf("shared[%d] Match = (%d, %t); want (1, true)", i, c, ok)
			}
		}
	})
}

func TestDirTreeStateBeginVerifyIndexesOnlyOnMatch(t *testing.T) {
	saved := verifyDirTree
	verifyDirTree = false
	t.Cleanup(func() { verifyDirTree = saved })

	node := mustDirNode(t, testFile("tc/a.h", "a"))
	dTC := mustDigest(t, mustSubdir(t, node, "tc"))
	tree := DirTreeInput{Key: "k1", Name: "tc", Node: node}

	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		s, idx := newTestIndex(t, "out", false)
		for _, tc := range [][2]bool{{false, false}, {false, true}, {true, false}} {
			fin, ver, err := s.BeginVerify(ctx, DirTreeKey, []DirTreeInput{tree})
			if err != nil || !ver {
				t.Fatalf("BeginVerify(%v) = (%t, %v)", tc, ver, err)
			}
			fin(tc[0], tc[1])
			if _, ok := idx.Root().Child("tc").Match(dTC); ok {
				t.Fatalf("fin(%v) indexed tree", tc)
			}
		}

		fin, ver, err := s.BeginVerify(ctx, DirTreeKey, []DirTreeInput{tree})
		if err != nil || !ver {
			t.Fatalf("BeginVerify = (%t, %v)", ver, err)
		}
		var done, saw atomic.Bool
		go func() {
			wfin, wver, werr := s.BeginVerify(ctx, DirTreeKey, []DirTreeInput{tree})
			if wfin != nil {
				wfin(false, false)
			}
			if werr == nil && !wver {
				_, ok := idx.Root().Child("tc").Match(dTC)
				saw.Store(ok)
			}
			done.Store(true)
		}()
		synctest.Wait()
		if done.Load() {
			t.Fatalf("waiter returned before fin")
		}
		fin(true, true)
		synctest.Wait()
		if !done.Load() || !saw.Load() {
			t.Errorf("waiter done=%t saw=%t; want true, true", done.Load(), saw.Load())
		}

		tree2 := DirTreeInput{Key: "k2", Name: "tc2", Node: mustDirNode(t, testFile("tc2/b.h", "b"))}
		fin2, ver2, err := s.BeginVerify(ctx, DirTreeKey, []DirTreeInput{tree2})
		if err != nil || !ver2 {
			t.Fatalf("tree2 BeginVerify = (%t, %v)", ver2, err)
		}
		s.ReportMismatch(ctx, DirTreeKey, "s2", nil, digest.Digest{Hash: "a"}, digest.Digest{Hash: "b"})
		fin2(true, true)
		if idx.Root().Child("tc2") != nil {
			t.Errorf("indexed tree while broken")
		}
	})
}

func TestDigestWithDirTreesFallsBackOnPhase2DigestMismatch(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dtWriteFiles(t, dir, "tc/a.h")
	blake3, err := digest.ParseFunction("blake3")
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := hashfs.New(ctx, hashfs.Option{DigestFunction: blake3})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(context.WithoutCancel(ctx))
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	tree := buildTestDirTree(t, hfs, dir, "k1", "tc", []path.Path{"tc/a.h"})
	s, _ := newTestIndex(t, "out", false)
	cmd := &Cmd{ID: "s1", Args: []string{"cc"}, WorkspaceRoot: dir, WorkDir: ".", Pure: true, HashFS: hfs}
	if _, _, ok, err := cmd.DigestWithDirTrees(ctx, nil, []DirTreeInput{tree}, s, DirTreeKey); err != nil || ok {
		t.Fatalf("DigestWithDirTrees = (ok=%t, err=%v); want (false, nil)", ok, err)
	}
}
