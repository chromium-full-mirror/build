// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package reapi_test

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"testing"
	"weak"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/reapi/reapitest"
)

func walkTreeSummary(ctx context.Context, cl *reapi.Client, d digest.Digest) (map[string]string, error) {
	return walkTreeSummaryHook(ctx, cl, d, nil)
}

func walkTreeSummaryHook(ctx context.Context, cl *reapi.Client, d digest.Digest, hook func(dname string, dir *reapi.Dir) error) (map[string]string, error) {
	got := make(map[string]string)
	refs := map[string]digest.Digest{"": d}
	err := reapi.WalkTree(ctx, cl, d, "", func(dname string, dd digest.Digest, rdir *reapi.Dir, childStates []string) error {
		if want, ok := refs[dname]; !ok || dd != want {
			return fmt.Errorf("dir %q: dd=%s; want %s", dname, dd, want)
		}
		if _, ok := got[dname]; ok {
			return fmt.Errorf("dir %q visited twice", dname)
		}
		if hook != nil {
			if err := hook(dname, rdir); err != nil {
				return err
			}
		}
		dir := rdir.Proto()
		var files, dirs, symlinks []string
		for _, file := range dir.Files {
			files = append(files, file.GetName())
		}
		for i, subdir := range dir.Directories {
			dirs = append(dirs, subdir.GetName())
			subname := subdir.GetName()
			if dname != "" {
				subname = dname + "/" + subname
			}
			refs[subname] = digest.FromProto(subdir.GetDigest())
			childStates[i] = subname
		}
		for _, symlink := range dir.Symlinks {
			symlinks = append(symlinks, symlink.GetName())
		}
		got[dname] = fmt.Sprintf("files=%q dirs=%q symlinks=%q", files, dirs, symlinks)
		return nil
	})
	return got, err
}

func TestWalkTree(t *testing.T) {
	ctx := t.Context()
	want := map[string]string{
		"":                  `files=["file1"] dirs=["subdir1" "subdir2"] symlinks=[]`,
		"subdir1":           `files=["file1"] dirs=[] symlinks=[]`,
		"subdir2":           `files=["file1"] dirs=["subdir2.1" "subdir2.2"] symlinks=[]`,
		"subdir2/subdir2.1": `files=["file1"] dirs=[] symlinks=[]`,
		"subdir2/subdir2.2": `files=["file1"] dirs=[] symlinks=[]`,
	}
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream_%t", stream), func(t *testing.T) {
			var spy casSpy
			cl := reapitest.NewWithOption(ctx, t, &reapitest.Fake{}, reapi.Option{WalkDirStream: stream}, spy.dialOptions()...)
			d := uploadTree(ctx, t, cl,
				"file1",
				"subdir1/file1",
				"subdir2/file1",
				"subdir2/subdir2.1/file1",
				"subdir2/subdir2.2/file1")

			for _, pass := range []string{"cold", "warm", "warm_weak"} {
				before := spy.reads.Load()
				got, err := walkTreeSummary(ctx, cl, d)
				if err != nil {
					t.Fatalf("%s: WalkTree=%v; want nil", pass, err)
				}
				if diff := cmp.Diff(want, got); diff != "" {
					t.Errorf("%s: WalkTree diff -want +got:\n%s", pass, diff)
				}
				reads := spy.reads.Load() - before
				if (pass != "cold") != (reads == 0) {
					t.Errorf("%s: %d CAS reads", pass, reads)
				}
			}
		})
	}
}

func TestWalkTreeColdRootWithCachedSharedSubtree(t *testing.T) {
	ctx := t.Context()
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream_%t", stream), func(t *testing.T) {
			var spy casSpy
			cl := reapitest.NewWithOption(ctx, t, &reapitest.Fake{}, reapi.Option{WalkDirStream: stream}, spy.dialOptions()...)
			// Pre-warm shared/ subtree via tree 1.
			d1 := uploadTree(ctx, t, cl,
				"src/a.cc",
				"shared/inc/x.h",
				"shared/inc/sub/y.h")
			if _, err := walkTreeSummary(ctx, cl, d1); err != nil {
				t.Fatalf("warm walk(d1): %v", err)
			}
			// Tree 2 has a cold root and cold src/, but identical cached shared/.
			d2 := uploadTree(ctx, t, cl,
				"src/b.cc",
				"shared/inc/x.h",
				"shared/inc/sub/y.h")
			got, err := walkTreeSummary(ctx, cl, d2)
			if err != nil {
				t.Fatalf("cold-root walk(d2): %v", err)
			}
			want, err := walk(ctx, cl, d2)
			if err != nil {
				t.Fatalf("WalkDir(d2): %v", err)
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("cold-root WalkTree diff -WalkDir +WalkTree:\n%s", diff)
			}
		})
	}
}

func TestWalkTreeBoundedCachePartialEviction(t *testing.T) {
	ctx := t.Context()
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream_%t", stream), func(t *testing.T) {
			cl := reapitest.NewWithOption(ctx, t, &reapitest.Fake{}, reapi.Option{
				WalkDirStream:     stream,
				WalkDirCacheBytes: 1500,
			})
			d1 := uploadTree(ctx, t, cl, "t1/f1", "t1/a/f2", "t1/b/f3", "t1/b/c/f4")
			d2 := uploadTree(ctx, t, cl, "t2/f1", "t2/a/f2", "t2/b/f3", "t2/c/f4")
			want1, err := walkTreeSummary(ctx, cl, d1)
			if err != nil {
				t.Fatalf("first walk(d1): %v", err)
			}
			if _, err := walkTreeSummary(ctx, cl, d2); err != nil {
				t.Fatalf("walk(d2): %v", err)
			}
			got1, err := walkTreeSummary(ctx, cl, d1)
			if err != nil {
				t.Fatalf("refetch walk(d1): %v", err)
			}
			if diff := cmp.Diff(want1, got1); diff != "" {
				t.Errorf("refetch walk(d1) diff -want +got:\n%s", diff)
			}
		})
	}
}

func TestWalkTreeRepeatedAndOutOfOrderAndRetry(t *testing.T) {
	ctx := t.Context()
	t.Run("repeated_and_concurrent_cache", func(t *testing.T) {
		var names []string
		for i := range 10 {
			names = append(names, fmt.Sprintf("file-with-a-long-name-for-a-large-directory-%02d", i))
		}
		x := &rpb.Directory{Files: fileNodes(names...)}
		a := &rpb.Directory{Files: fileNodes(append(slices.Clone(names), "only")...), Directories: []*rpb.DirectoryNode{dirNode(t, "x", x)}}
		b := &rpb.Directory{Files: fileNodes(names...), Directories: []*rpb.DirectoryNode{dirNode(t, "x", x)}}
		e := &rpb.Directory{}
		root := &rpb.Directory{
			Files: fileNodes(names...),
			Directories: []*rpb.DirectoryNode{
				dirNode(t, "a0", a), dirNode(t, "b0", b), dirNode(t, "b1", b), dirNode(t, "e0", e), dirNode(t, "e1", e),
			},
		}
		cas := &treeCAS{trees: map[digest.Digest][]*rpb.GetTreeResponse{
			dirDigest(t, root): {
				{Directories: []*rpb.Directory{root, a, b}},
				{Directories: []*rpb.Directory{b, e, e}},
				{Directories: []*rpb.Directory{x, x, x}},
			},
			dirDigest(t, b): {
				{Directories: []*rpb.Directory{b, x}},
			},
		}}
		cl := newTreeClient(t, cas)
		var cachedB, gotB0 *reapi.Dir
		got, err := walkTreeSummaryHook(ctx, cl, dirDigest(t, root), func(dname string, dir *reapi.Dir) error {
			switch dname {
			case "a0":
				return reapi.WalkTree(ctx, cl, dirDigest(t, b), "", func(name string, _ digest.Digest, d *reapi.Dir, cs []string) error {
					if name == "" {
						cachedB = d
					}
					for i := range d.NumDirectories() {
						cn, _ := d.Directory(i)
						cs[i] = cn
					}
					return nil
				})
			case "b0":
				gotB0 = dir
			}
			return nil
		})
		if err != nil {
			t.Fatalf("WalkTree=%v; want nil", err)
		}
		want, err := walk(ctx, cl, dirDigest(t, root))
		if err != nil {
			t.Fatalf("WalkDir=%v; want nil", err)
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("WalkTree diff -want +got:\n%s", diff)
		}
		if cachedB == nil || gotB0 != cachedB {
			t.Errorf("WalkTree passed b0 %p; want cached copy %p", gotB0, cachedB)
		}
	})

	t.Run("child_before_parent", func(t *testing.T) {
		sub21 := &rpb.Directory{Files: fileNodes("file1")}
		sub2 := &rpb.Directory{Files: fileNodes("file1"), Directories: []*rpb.DirectoryNode{dirNode(t, "subdir2.1", sub21)}}
		sub1 := &rpb.Directory{Files: fileNodes("file1", "file2")}
		root := &rpb.Directory{Files: fileNodes("file1"), Directories: []*rpb.DirectoryNode{dirNode(t, "subdir1", sub1), dirNode(t, "subdir2", sub2)}}
		cas := &treeCAS{trees: map[digest.Digest][]*rpb.GetTreeResponse{
			dirDigest(t, root): {{Directories: []*rpb.Directory{sub21, sub2, sub1, root}}},
		}}
		cl := newTreeClient(t, cas)
		got, err := walkTreeSummary(ctx, cl, dirDigest(t, root))
		if err != nil {
			t.Fatalf("WalkTree=%v; want nil", err)
		}
		want := map[string]string{
			"":                  `files=["file1"] dirs=["subdir1" "subdir2"] symlinks=[]`,
			"subdir1":           `files=["file1" "file2"] dirs=[] symlinks=[]`,
			"subdir2":           `files=["file1"] dirs=["subdir2.1"] symlinks=[]`,
			"subdir2/subdir2.1": `files=["file1"] dirs=[] symlinks=[]`,
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("WalkTree diff -want +got:\n%s", diff)
		}
	})

	t.Run("retry_bad_response", func(t *testing.T) {
		badResp := &rpb.GetTreeResponse{}
		badResp.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.BytesType), 5))
		sub := &rpb.Directory{Files: fileNodes("file1")}
		root := &rpb.Directory{Files: fileNodes("file1"), Directories: []*rpb.DirectoryNode{dirNode(t, "subdir1", sub)}}
		cas := &treeCAS{
			first: badResp,
			trees: map[digest.Digest][]*rpb.GetTreeResponse{
				dirDigest(t, root): {{Directories: []*rpb.Directory{root, sub}}},
			},
		}
		cl := newTreeClient(t, cas)
		if _, err := walkTreeSummary(ctx, cl, dirDigest(t, root)); err != nil {
			t.Fatalf("WalkTree=%v; want nil", err)
		}
		if got := cas.calls.Load(); got != 2 {
			t.Errorf("GetTree calls=%d; want 2", got)
		}
	})

	t.Run("missing_subtree", func(t *testing.T) {
		sub2 := &rpb.Directory{Files: fileNodes("lost")}
		sub1 := &rpb.Directory{Files: fileNodes("file1")}
		root := &rpb.Directory{Files: fileNodes("file1"), Directories: []*rpb.DirectoryNode{dirNode(t, "subdir1", sub1), dirNode(t, "subdir2", sub2)}}
		cas := &treeCAS{trees: map[digest.Digest][]*rpb.GetTreeResponse{
			dirDigest(t, root): {{Directories: []*rpb.Directory{root, sub1}}},
		}}
		cl := newTreeClient(t, cas)
		if _, err := walkTreeSummary(ctx, cl, dirDigest(t, root)); err == nil {
			t.Error("WalkTree=nil for missing subtree; want error")
		}
	})

	t.Run("cold_root_with_prewarmed_wire_skip", func(t *testing.T) {
		// Server sends cached shared subtree BEFORE the cold sibling in GetTree.
		// WalkTree must recognize the cached shared subtree without failing or
		// decoding it twice, then resolve the cold sibling cleanly.
		sharedLeaf := &rpb.Directory{Files: fileNodes("shared.h")}
		shared := &rpb.Directory{Directories: []*rpb.DirectoryNode{dirNode(t, "inc", sharedLeaf)}}
		coldSrc := &rpb.Directory{Files: fileNodes("unit.cc")}
		root := &rpb.Directory{
			Directories: []*rpb.DirectoryNode{
				dirNode(t, "shared", shared),
				dirNode(t, "src", coldSrc),
			},
		}
		cas := &treeCAS{trees: map[digest.Digest][]*rpb.GetTreeResponse{
			dirDigest(t, shared): {{Directories: []*rpb.Directory{shared, sharedLeaf}}},
			dirDigest(t, root):   {{Directories: []*rpb.Directory{root, shared, sharedLeaf, coldSrc}}},
		}}
		cl := newTreeClient(t, cas)
		// Warm shared/ first.
		if _, err := walkTreeSummary(ctx, cl, dirDigest(t, shared)); err != nil {
			t.Fatalf("warm shared: %v", err)
		}
		got, err := walkTreeSummary(ctx, cl, dirDigest(t, root))
		if err != nil {
			t.Fatalf("cold root: %v", err)
		}
		want := map[string]string{
			"":           `files=[] dirs=["shared" "src"] symlinks=[]`,
			"shared":     `files=[] dirs=["inc"] symlinks=[]`,
			"shared/inc": `files=["shared.h"] dirs=[] symlinks=[]`,
			"src":        `files=["unit.cc"] dirs=[] symlinks=[]`,
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("cold_root_with_prewarmed_wire_skip diff -want +got:\n%s", diff)
		}
	})

	t.Run("early_abort", func(t *testing.T) {
		cl := reapitest.NewWithOption(ctx, t, &reapitest.Fake{}, reapi.Option{WalkDirStream: true})
		d := uploadTree(ctx, t, cl, "a/f1", "b/f2", "c/f3")
		errAbort := errors.New("abort")
		err := reapi.WalkTree(ctx, cl, d, "", func(name string, _ digest.Digest, dir *reapi.Dir, cs []string) error {
			if name == "a" {
				return errAbort
			}
			for i := range dir.NumDirectories() {
				cn, _ := dir.Directory(i)
				cs[i] = cn
			}
			return nil
		})
		if !errors.Is(err, errAbort) {
			t.Errorf("WalkTree=%v; want %v", err, errAbort)
		}
	})
}

func TestWalkTreeParallel(t *testing.T) {
	ctx := t.Context()
	cl := reapitest.NewWithOption(ctx, t, &reapitest.Fake{}, reapi.Option{WalkDirStream: true})
	const trees = 8
	var roots []digest.Digest
	var wants []map[string]string
	for i := range trees {
		top := fmt.Sprintf("t%d", i)
		roots = append(roots, uploadTree(ctx, t, cl, top+"/file", top+"/sub/file", "shared/file"))
		wants = append(wants, map[string]string{
			"":           fmt.Sprintf(`files=[] dirs=["shared" %q] symlinks=[]`, top),
			"shared":     `files=["file"] dirs=[] symlinks=[]`,
			top:          `files=["file"] dirs=["sub"] symlinks=[]`,
			top + "/sub": `files=["file"] dirs=[] symlinks=[]`,
		})
	}
	for round := range 3 {
		var wg sync.WaitGroup
		for i, d := range roots {
			wg.Go(func() {
				got, err := walkTreeSummary(ctx, cl, d)
				if err != nil {
					t.Errorf("round %d tree %d: WalkTree=%v", round, i, err)
					return
				}
				if diff := cmp.Diff(wants[i], got); diff != "" {
					t.Errorf("round %d tree %d: diff -want +got:\n%s", round, i, diff)
				}
			})
		}
		wg.Wait()
	}
}

func TestWalkTreeChildHitRefreshesClock(t *testing.T) {
	ctx := t.Context()
	fake := &reapitest.Fake{}
	probe := reapitest.NewWithOption(ctx, t, fake, reapi.Option{WalkDirCacheBytes: 1 << 20})
	dRoot := uploadTree(ctx, t, probe, "child/file_a")
	if _, err := walkTreeSummary(ctx, probe, dRoot); err != nil {
		t.Fatal(err)
	}
	twoEntryBytes := probe.WalkDirCacheStats().Bytes
	dCold := uploadTree(ctx, t, probe, "file_cold_1")
	if _, err := walkTreeSummary(ctx, probe, dCold); err != nil {
		t.Fatal(err)
	}
	threeEntryBytes := probe.WalkDirCacheStats().Bytes
	dEvict := uploadTree(ctx, t, probe, "file_evict")
	var childDigest digest.Digest
	if _, err := walkTreeSummaryHook(ctx, probe, dRoot, func(dname string, dir *reapi.Dir) error {
		if dname == "" {
			_, childDigest = dir.Directory(0)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	var spy casSpy
	cl := reapitest.NewWithOption(ctx, t, &reapitest.Fake{}, reapi.Option{
		WalkDirCacheBytes: threeEntryBytes,
	}, spy.dialOptions()...)
	uploadTree(ctx, t, cl, "child/file_a")
	uploadTree(ctx, t, cl, "file_cold_1")
	uploadTree(ctx, t, cl, "file_evict")
	if _, err := walkTreeSummary(ctx, cl, dRoot); err != nil {
		t.Fatal(err)
	}
	// Populate root's child link and mark child (and root) used=false first via
	// inserting cold, then walk dRoot twice so the second walk hits child via
	// childDirs and refreshes its CLOCK used bit without calling loadWalkdir.
	if _, err := walkTreeSummary(ctx, cl, dCold); err != nil {
		t.Fatal(err)
	}
	if _, err := walkTreeSummary(ctx, cl, dRoot); err != nil {
		t.Fatal(err)
	}
	// Trigger a single eviction: ring order at hand is root (used=true -> skip),
	// child (used=true if child link touches CLOCK -> skip), cold (used=false -> evict).
	if _, err := walkTreeSummary(ctx, cl, dEvict); err != nil {
		t.Fatal(err)
	}
	if twoEntryBytes >= threeEntryBytes {
		t.Fatalf("unexpected cache sizing: two=%d three=%d", twoEntryBytes, threeEntryBytes)
	}
	before := spy.reads.Load()
	if _, err := walkTreeSummary(ctx, cl, childDigest); err != nil {
		t.Fatal(err)
	}
	if got := spy.reads.Load() - before; got != 0 {
		t.Errorf("child walk issued %d CAS reads after hot child-link hit; want 0 (evicted ahead of cold entry)", got)
	}
}

func TestWalkTreeEvictedChildReclaimed(t *testing.T) {
	ctx := t.Context()
	fake := &reapitest.Fake{}
	probe := reapitest.NewWithOption(ctx, t, fake, reapi.Option{WalkDirCacheBytes: 1 << 20})
	dRoot := uploadTree(ctx, t, probe, "child/file_child_padded_1", "child/file_child_padded_2")
	if _, err := walkTreeSummary(ctx, probe, dRoot); err != nil {
		t.Fatal(err)
	}
	twoEntryBytes := probe.WalkDirCacheStats().Bytes
	dEvict := uploadTree(ctx, t, probe, "e")

	cl := reapitest.NewWithOption(ctx, t, &reapitest.Fake{}, reapi.Option{WalkDirCacheBytes: twoEntryBytes})
	uploadTree(ctx, t, cl, "child/file_child_padded_1", "child/file_child_padded_2")
	uploadTree(ctx, t, cl, "e")
	var weakRoot, weakChild weak.Pointer[reapi.Dir]
	if _, err := walkTreeSummaryHook(ctx, cl, dRoot, func(dname string, dir *reapi.Dir) error {
		switch dname {
		case "":
			weakRoot = weak.Make(dir)
		case "child":
			weakChild = weak.Make(dir)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Mark root used so evicting one entry drops child while root stays cached.
	if err := reapi.WalkTree(ctx, cl, dRoot, "", func(string, digest.Digest, *reapi.Dir, []string) error {
		return errors.New("stop at root")
	}); err == nil {
		t.Fatal("expected early stop at root")
	}
	if _, err := walkTreeSummary(ctx, cl, dEvict); err != nil {
		t.Fatal(err)
	}
	if weakRoot.Value() == nil {
		t.Fatal("root *Dir was evicted; expected only child to be evicted")
	}
	for range 20 {
		runtime.GC()
		if weakChild.Value() == nil {
			if weakRoot.Value() == nil {
				t.Fatal("root *Dir was evicted; expected only child to be evicted")
			}
			runtime.KeepAlive(cl)
			return
		}
	}
	runtime.KeepAlive(cl)
	t.Errorf("evicted child *Dir was still retained while parent remained cached (rootAlive=%t stats=%+v)", weakRoot.Value() != nil, cl.WalkDirCacheStats())
}

func TestWalkTreeOversizedChildNotLinked(t *testing.T) {
	ctx := t.Context()
	fake := &reapitest.Fake{}
	var bigFiles []string
	for i := range 30 {
		bigFiles = append(bigFiles, fmt.Sprintf("big/file-with-a-long-name-%02d", i))
	}
	probe := reapitest.NewWithOption(ctx, t, fake, reapi.Option{WalkDirCacheBytes: 1 << 20})
	dRoot := uploadTree(ctx, t, probe, bigFiles...)
	// Measure just root's cached size by stopping before descending.
	_ = reapi.WalkTree(ctx, probe, dRoot, "", func(string, digest.Digest, *reapi.Dir, []string) error {
		return errors.New("stop")
	})
	rootBytes := probe.WalkDirCacheStats().Bytes

	var spy casSpy
	cl := reapitest.NewWithOption(ctx, t, &reapitest.Fake{}, reapi.Option{
		WalkDirCacheBytes: rootBytes + 64,
	}, spy.dialOptions()...)
	uploadTree(ctx, t, cl, bigFiles...)
	if _, err := walkTreeSummary(ctx, cl, dRoot); err != nil {
		t.Fatal(err)
	}
	if st := cl.WalkDirCacheStats(); st.Oversized == 0 {
		t.Fatalf("Oversized=%d; want > 0", st.Oversized)
	}
	before := spy.reads.Load()
	if _, err := walkTreeSummary(ctx, cl, dRoot); err != nil {
		t.Fatal(err)
	}
	if got := spy.reads.Load() - before; got == 0 {
		t.Error("second walk issued 0 CAS reads; oversized child was retained via childDirs")
	}
}

func TestWalkTreeBatchesUncachedSiblings(t *testing.T) {
	ctx := t.Context()
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream_%t", stream), func(t *testing.T) {
			a := &rpb.Directory{Files: fileNodes("a.txt")}
			b := &rpb.Directory{Files: fileNodes("b.txt")}
			c := &rpb.Directory{Files: fileNodes("c.txt")}
			root := &rpb.Directory{
				Directories: []*rpb.DirectoryNode{
					dirNode(t, "a", a),
					dirNode(t, "b", b),
					dirNode(t, "c", c),
				},
			}
			var cl *reapi.Client
			var reads func() int32
			var rootDigest digest.Digest
			if stream {
				rootDigest = dirDigest(t, root)
				cas := &treeCAS{trees: map[digest.Digest][]*rpb.GetTreeResponse{
					rootDigest: {
						{Directories: []*rpb.Directory{root}},
						{Directories: []*rpb.Directory{a, b, c}},
					},
					dirDigest(t, a): {{Directories: []*rpb.Directory{a}}},
					dirDigest(t, b): {{Directories: []*rpb.Directory{b}}},
					dirDigest(t, c): {{Directories: []*rpb.Directory{c}}},
				}}
				cl = newTreeClient(t, cas)
				reads = cas.calls.Load
			} else {
				var spy casSpy
				cl = reapitest.NewWithOption(ctx, t, &reapitest.Fake{}, reapi.Option{WalkDirStream: false}, spy.dialOptions()...)
				rootDigest = uploadTree(ctx, t, cl, "a/a.txt", "b/b.txt", "c/c.txt")
				reads = spy.reads.Load
			}
			// Abort on root so root is cached while all three siblings stay uncached.
			errStop := errors.New("stop")
			if err := reapi.WalkTree(ctx, cl, rootDigest, "", func(string, digest.Digest, *reapi.Dir, []string) error {
				return errStop
			}); !errors.Is(err, errStop) {
				t.Fatalf("priming WalkTree=%v; want %v", err, errStop)
			}
			before := reads()
			got, err := walkTreeSummary(ctx, cl, rootDigest)
			if err != nil {
				t.Fatalf("WalkTree=%v; want nil", err)
			}
			if len(got) != 4 {
				t.Errorf("visited %d dirs; want 4", len(got))
			}
			if n := reads() - before; n != 1 {
				t.Errorf("refetching 3 uncached siblings issued %d RPCs; want 1", n)
			}
		})
	}
}

func TestWalkTreeVisitRetriableErrorNotRetried(t *testing.T) {
	ctx := t.Context()
	root := &rpb.Directory{Files: fileNodes("f.txt")}
	rootDigest := dirDigest(t, root)
	cas := &treeCAS{trees: map[digest.Digest][]*rpb.GetTreeResponse{
		rootDigest: {{Directories: []*rpb.Directory{root}}},
	}}
	cl := newTreeClient(t, cas)
	wantErr := status.Error(codes.Unavailable, "callback unavailable")
	err := reapi.WalkTree(ctx, cl, rootDigest, "", func(string, digest.Digest, *reapi.Dir, []string) error {
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("WalkTree=%v; want %v", err, wantErr)
	}
	if got := cas.calls.Load(); got != 1 {
		t.Errorf("GetTree calls=%d; want 1", got)
	}
}

func TestWalkTreeChildStatesCapped(t *testing.T) {
	ctx := t.Context()
	cl := reapitest.NewWithOption(ctx, t, &reapitest.Fake{}, reapi.Option{WalkDirStream: true})
	d := uploadTree(ctx, t, cl, "a/f1", "b/f2")
	for _, pass := range []string{"cold", "warm"} {
		err := reapi.WalkTree(ctx, cl, d, "", func(_ string, _ digest.Digest, _ *reapi.Dir, cs []string) error {
			if cap(cs) != len(cs) {
				return fmt.Errorf("%s: cap(childStates)=%d; want %d", pass, cap(cs), len(cs))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
