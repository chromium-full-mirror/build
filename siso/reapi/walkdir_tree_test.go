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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"weak"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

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

			for _, pass := range []string{"cold", "warm", "warm_linked"} {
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
			want := map[string]string{
				"":               `files=[] dirs=["shared" "src"] symlinks=[]`,
				"shared":         `files=[] dirs=["inc"] symlinks=[]`,
				"shared/inc":     `files=["x.h"] dirs=["sub"] symlinks=[]`,
				"shared/inc/sub": `files=["y.h"] dirs=[] symlinks=[]`,
				"src":            `files=["b.cc"] dirs=[] symlinks=[]`,
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("cold-root WalkTree diff -want +got:\n%s", diff)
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
		q := func(fs ...string) string {
			return fmt.Sprintf("%q", fs)
		}
		big := q(names...)
		want := map[string]string{
			"":     "files=" + big + ` dirs=["a0" "b0" "b1" "e0" "e1"] symlinks=[]`,
			"a0":   "files=" + q(append(slices.Clone(names), "only")...) + ` dirs=["x"] symlinks=[]`,
			"a0/x": "files=" + big + " dirs=[] symlinks=[]",
			"b0":   "files=" + big + ` dirs=["x"] symlinks=[]`,
			"b0/x": "files=" + big + " dirs=[] symlinks=[]",
			"b1":   "files=" + big + ` dirs=["x"] symlinks=[]`,
			"b1/x": "files=" + big + " dirs=[] symlinks=[]",
			"e0":   "files=[] dirs=[] symlinks=[]",
			"e1":   "files=[] dirs=[] symlinks=[]",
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
		badDir := &rpb.Directory{}
		badDir.ProtoReflect().SetUnknown(protowire.AppendTag(nil, 1, protowire.VarintType))
		for _, tc := range []struct {
			name  string
			first *rpb.GetTreeResponse
		}{
			{name: "response", first: badResp},
			{name: "directory", first: &rpb.GetTreeResponse{Directories: []*rpb.Directory{badDir}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sub := &rpb.Directory{Files: fileNodes("file1")}
				root := &rpb.Directory{Files: fileNodes("file1"), Directories: []*rpb.DirectoryNode{dirNode(t, "subdir1", sub)}}
				cas := &treeCAS{
					first: tc.first,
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

func TestWalkTreeRepeatedDirectoryLater(t *testing.T) {
	ctx := t.Context()
	b := &rpb.Directory{Files: fileNodes("file1")}
	c := &rpb.Directory{Directories: []*rpb.DirectoryNode{dirNode(t, "d", b)}}
	root := &rpb.Directory{Directories: []*rpb.DirectoryNode{dirNode(t, "b0", b), dirNode(t, "b1", b), dirNode(t, "c", c)}}
	cas := &treeCAS{trees: map[digest.Digest][]*rpb.GetTreeResponse{
		dirDigest(t, root): {
			{Directories: []*rpb.Directory{root, b, c}},
		},
	}}
	cl := newTreeClient(t, cas)
	want := map[string]string{
		"":    `files=[] dirs=["b0" "b1" "c"] symlinks=[]`,
		"b0":  `files=["file1"] dirs=[] symlinks=[]`,
		"b1":  `files=["file1"] dirs=[] symlinks=[]`,
		"c":   `files=[] dirs=["d"] symlinks=[]`,
		"c/d": `files=["file1"] dirs=[] symlinks=[]`,
	}
	got, err := walkTreeSummary(ctx, cl, dirDigest(t, root))
	if err != nil {
		t.Fatalf("WalkTree=%v; want nil", err)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("WalkTree diff -want +got:\n%s", diff)
	}
}

func TestWalkTreeLocalCache(t *testing.T) {
	ctx := t.Context()
	lc, err := reapi.NewLocalCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sub := &rpb.Directory{Files: fileNodes("file1"), Symlinks: []*rpb.SymlinkNode{{Name: "link", Target: "file1"}}}
	root := &rpb.Directory{Files: fileNodes("file1"), Directories: []*rpb.DirectoryNode{dirNode(t, "sub", sub)}}
	want := map[string]string{
		"":    `files=["file1"] dirs=["sub"] symlinks=[]`,
		"sub": `files=["file1"] dirs=[] symlinks=["link"]`,
	}
	cas := &treeCAS{trees: map[digest.Digest][]*rpb.GetTreeResponse{
		dirDigest(t, root): {
			{Directories: []*rpb.Directory{root, sub}},
		},
	}}
	got, err := walkTreeSummary(ctx, newTreeClientWithOption(t, cas, reapi.Option{WalkDirStream: true, LocalCache: lc}), dirDigest(t, root))
	if err != nil {
		t.Fatalf("WalkTree=%v; want nil", err)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("WalkTree diff -want +got:\n%s", diff)
	}

	empty := &treeCAS{}
	got, err = walkTreeSummary(ctx, newTreeClientWithOption(t, empty, reapi.Option{WalkDirStream: true, LocalCache: lc}), dirDigest(t, root))
	if err != nil {
		t.Fatalf("WalkTree from LocalCache=%v; want nil", err)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("WalkTree from LocalCache diff -want +got:\n%s", diff)
	}
	if n := empty.calls.Load(); n != 0 {
		t.Errorf("WalkTree from LocalCache called GetTree %d times; want 0", n)
	}
}

func TestWalkTreeAfterAbortedWalk(t *testing.T) {
	ctx := t.Context()
	cl := reapitest.NewWithOption(ctx, t, &reapitest.Fake{}, reapi.Option{WalkDirStream: true})
	errAbort := errors.New("abort")
	for i := range 10 {
		y := fmt.Sprintf("y%d", i)
		d1 := uploadTree(ctx, t, cl, fmt.Sprintf("a/x%d", i), "b/"+y)
		d2 := uploadTree(ctx, t, cl, "c/"+y)
		err := reapi.WalkTree(ctx, cl, d1, "", func(dname string, _ digest.Digest, dir *reapi.Dir, cs []string) error {
			if dname == "a" {
				return errAbort
			}
			for j := range dir.NumDirectories() {
				cn, _ := dir.Directory(j)
				if dname != "" {
					cn = dname + "/" + cn
				}
				cs[j] = cn
			}
			return nil
		})
		if !errors.Is(err, errAbort) {
			t.Fatalf("WalkTree=%v; want %v", err, errAbort)
		}
		got, err := walkTreeSummary(ctx, cl, d2)
		if err != nil {
			t.Fatalf("WalkTree=%v; want nil", err)
		}
		want := map[string]string{
			"":  `files=[] dirs=["c"] symlinks=[]`,
			"c": fmt.Sprintf(`files=[%q] dirs=[] symlinks=[]`, y),
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("WalkTree diff -want +got:\n%s", diff)
		}
	}
}

func TestWalkTreeRetriesAfterPartialProgress(t *testing.T) {
	t.Run("get_tree_mid_stream", func(t *testing.T) {
		ctx := t.Context()
		shared := &rpb.Directory{Files: fileNodes("shared.h")}
		subA := &rpb.Directory{Files: fileNodes("a.cc"), Directories: []*rpb.DirectoryNode{dirNode(t, "s", shared)}}
		subB := &rpb.Directory{Files: fileNodes("b.cc"), Directories: []*rpb.DirectoryNode{dirNode(t, "s", shared)}}
		root := &rpb.Directory{
			Files: fileNodes("root.txt"),
			Directories: []*rpb.DirectoryNode{
				dirNode(t, "a", subA),
				dirNode(t, "b", subB),
			},
		}
		cas := &treeCAS{
			failAfterPages: 1,
			trees: map[digest.Digest][]*rpb.GetTreeResponse{
				dirDigest(t, root): {
					// Page 1 resolves root and a (leaving a/s and b waiting), then fails.
					{Directories: []*rpb.Directory{root, subA}, NextPageToken: "page2"},
					// Page 2 delivers shared (resolves a/s) and b (resolves b and b/s via known/cache).
					{Directories: []*rpb.Directory{shared, subB}},
				},
			},
		}
		cl := newTreeClient(t, cas)
		got, err := walkTreeSummary(ctx, cl, dirDigest(t, root))
		if err != nil {
			t.Fatalf("WalkTree=%v; want nil", err)
		}
		want := map[string]string{
			"":    `files=["root.txt"] dirs=["a" "b"] symlinks=[]`,
			"a":   `files=["a.cc"] dirs=["s"] symlinks=[]`,
			"a/s": `files=["shared.h"] dirs=[] symlinks=[]`,
			"b":   `files=["b.cc"] dirs=["s"] symlinks=[]`,
			"b/s": `files=["shared.h"] dirs=[] symlinks=[]`,
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("WalkTree diff -want +got:\n%s", diff)
		}
		if gotCalls := cas.calls.Load(); gotCalls != 2 {
			t.Errorf("GetTree calls=%d; want 2", gotCalls)
		}
		if diff := cmp.Diff([]string{"", "page2"}, cas.pageTokens); diff != "" {
			t.Errorf("GetTree pageTokens diff -want +got:\n%s", diff)
		}
	})

	t.Run("batch_read_second_level_failure", func(t *testing.T) {
		ctx := t.Context()
		var batchCalls atomic.Int32
		failSecondBatch := grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			if strings.HasSuffix(method, "/BatchReadBlobs") && batchCalls.Add(1) == 2 {
				return status.Error(codes.Unavailable, "injected second batch failure")
			}
			return invoker(ctx, method, req, reply, cc, opts...)
		})
		cl := reapitest.NewWithOption(ctx, t, &reapitest.Fake{}, reapi.Option{WalkDirStream: false}, failSecondBatch)
		d := uploadTree(ctx, t, cl,
			"root.txt",
			"a/a.cc",
			"a/sub/x.h",
			"b/b.cc")
		got, err := walkTreeSummary(ctx, cl, d)
		if err != nil {
			t.Fatalf("WalkTree=%v; want nil", err)
		}
		want := map[string]string{
			"":      `files=["root.txt"] dirs=["a" "b"] symlinks=[]`,
			"a":     `files=["a.cc"] dirs=["sub"] symlinks=[]`,
			"a/sub": `files=["x.h"] dirs=[] symlinks=[]`,
			"b":     `files=["b.cc"] dirs=[] symlinks=[]`,
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("WalkTree diff -want +got:\n%s", diff)
		}
		if gotCalls := batchCalls.Load(); gotCalls < 3 {
			t.Errorf("BatchReadBlobs calls=%d; want >= 3 (root, failed children batch, retried children batch)", gotCalls)
		}
	})
}

func TestWalkTreeSkipsGetTreeWhenSeedWarmedBeforeStream(t *testing.T) {
	ctx := t.Context()
	subA := &rpb.Directory{Files: fileNodes("a.cc")}
	subB := &rpb.Directory{Files: fileNodes("b.cc")}
	root := &rpb.Directory{
		Directories: []*rpb.DirectoryNode{
			dirNode(t, "a", subA),
			dirNode(t, "b", subB),
		},
	}
	cas := &treeCAS{trees: map[digest.Digest][]*rpb.GetTreeResponse{
		dirDigest(t, root): {{Directories: []*rpb.Directory{root, subB}}},
		dirDigest(t, subA): {{Directories: []*rpb.Directory{subA}}},
		dirDigest(t, subB): {{Directories: []*rpb.Directory{subB}}},
	}}
	cl := newTreeClient(t, cas)
	// Warm root and b while leaving a uncached by aborting before a is fetched.
	errStop := errors.New("stop")
	if err := reapi.WalkTree(ctx, cl, dirDigest(t, root), "", func(name string, _ digest.Digest, dir *reapi.Dir, cs []string) error {
		if name == "b" {
			return errStop
		}
		for i := range dir.NumDirectories() {
			cn, _ := dir.Directory(i)
			cs[i] = cn
		}
		return nil
	}); !errors.Is(err, errStop) {
		t.Fatalf("priming WalkTree=%v; want %v", err, errStop)
	}
	// On the next walk, walkCached queues missing seed "a" (index 0) and then
	// walks cached sibling "b" (index 1). While visiting "b", warm "a" via a
	// concurrent walk; walkTreeStream must drain "a" from walkdirCache without
	// opening an extra GetTree call.
	var callsAfterWarm int32
	got, err := walkTreeSummaryHook(ctx, cl, dirDigest(t, root), func(dname string, _ *reapi.Dir) error {
		if dname == "b" {
			if _, err := walkTreeSummary(ctx, cl, dirDigest(t, subA)); err != nil {
				return err
			}
			callsAfterWarm = cas.calls.Load()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkTree=%v; want nil", err)
	}
	want := map[string]string{
		"":  `files=[] dirs=["a" "b"] symlinks=[]`,
		"a": `files=["a.cc"] dirs=[] symlinks=[]`,
		"b": `files=["b.cc"] dirs=[] symlinks=[]`,
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("WalkTree diff -want +got:\n%s", diff)
	}
	if gotCalls := cas.calls.Load(); gotCalls != callsAfterWarm {
		t.Errorf("GetTree calls after concurrent warm = %d; want %d (0 extra calls)", gotCalls, callsAfterWarm)
	}
}

func TestWalkTreeSkip(t *testing.T) {
	ctx := t.Context()
	// subSkipped and subLeaf are omitted from CAS so skipped children are proved
	// neither fetched nor visited.
	subSkipped := &rpb.Directory{Files: fileNodes("skipped.h")}
	subLeaf := &rpb.Directory{Files: fileNodes("leaf.h")}
	subKeep := &rpb.Directory{Files: fileNodes("keep.cc"), Directories: []*rpb.DirectoryNode{dirNode(t, "leaf", subLeaf)}}
	root := &rpb.Directory{Directories: []*rpb.DirectoryNode{dirNode(t, "keep", subKeep), dirNode(t, "skip", subSkipped)}}
	rootD := dirDigest(t, root)

	type st struct {
		path string
		skip bool
	}
	newClient := func(t *testing.T, stream bool, trees map[digest.Digest][]*rpb.GetTreeResponse, dirs ...*rpb.Directory) (*reapi.Client, func() int32) {
		t.Helper()
		if stream {
			cas := &treeCAS{trees: trees}
			return newTreeClient(t, cas), cas.calls.Load
		}
		var spy casSpy
		fake := &reapitest.Fake{}
		cl := reapitest.NewWithOption(ctx, t, fake, reapi.Option{WalkDirStream: false}, spy.dialOptions()...)
		for _, d := range dirs {
			b, err := proto.Marshal(d)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fake.CAS.Put(digest.SHA256, b); err != nil {
				t.Fatal(err)
			}
		}
		return cl, spy.reads.Load
	}
	walk := func(t *testing.T, cl *reapi.Client, d digest.Digest, skipName func(string) bool, want []string) {
		t.Helper()
		var visited []string
		err := reapi.WalkTreeSkip(ctx, cl, d, st{}, func(s st) bool { return s.skip }, func(s st, _ digest.Digest, dir *reapi.Dir, cs []st) error {
			visited = append(visited, s.path)
			for i := range dir.NumDirectories() {
				cn, _ := dir.Directory(i)
				if skipName(cn) {
					cs[i] = st{skip: true}
				} else if s.path == "" {
					cs[i] = st{path: cn}
				} else {
					cs[i] = st{path: s.path + "/" + cn}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("WalkTreeSkip = %v; want nil", err)
		}
		if diff := cmp.Diff(want, visited); diff != "" {
			t.Errorf("visited diff -want +got:\n%s", diff)
		}
	}
	skipLeaf := func(n string) bool { return n == "skip" || n == "leaf" }

	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("cold_warm_and_skip_all_stream_%t", stream), func(t *testing.T) {
			cl, _ := newClient(t, stream, map[digest.Digest][]*rpb.GetTreeResponse{
				rootD: {{Directories: []*rpb.Directory{root, subKeep}}},
			}, root, subKeep)
			walk(t, cl, rootD, skipLeaf, []string{"", "keep"}) // cold (walkTreeStream)
			walk(t, cl, rootD, skipLeaf, []string{"", "keep"}) // warm (walkCached)
			walk(t, cl, rootD, func(string) bool { return true }, []string{""})
		})

		// Prime only root so walkCached hands off uncached subKeep to walkTreeStream,
		// confirming shouldSkip still skips subKeep/leaf (omitted from CAS).
		t.Run(fmt.Sprintf("cached_root_uncached_child_stream_%t", stream), func(t *testing.T) {
			cl, reads := newClient(t, stream, map[digest.Digest][]*rpb.GetTreeResponse{
				rootD:                 {{Directories: []*rpb.Directory{root}}, {Directories: []*rpb.Directory{subKeep}}},
				dirDigest(t, subKeep): {{Directories: []*rpb.Directory{subKeep}}},
			}, root, subKeep)
			errStop := errors.New("stop")
			if err := reapi.WalkTree(ctx, cl, rootD, "", func(string, digest.Digest, *reapi.Dir, []string) error { return errStop }); !errors.Is(err, errStop) {
				t.Fatalf("prime WalkTree = %v; want %v", err, errStop)
			}
			before := reads()
			walk(t, cl, rootD, skipLeaf, []string{"", "keep"})
			if got := reads() - before; got != 1 {
				t.Errorf("reads after cached root = %d; want 1", got)
			}
		})

		// Deliver shared and subSkipped before keepParent so shared arrives while
		// only the skipped path is known; the non-skipped sibling must still be visited.
		t.Run(fmt.Sprintf("shared_digest_stream_%t", stream), func(t *testing.T) {
			shared := &rpb.Directory{Files: fileNodes("shared.h")}
			keepParent := &rpb.Directory{Directories: []*rpb.DirectoryNode{dirNode(t, "dup", shared)}}
			sroot := &rpb.Directory{Directories: []*rpb.DirectoryNode{
				dirNode(t, "keep", keepParent), dirNode(t, "skip", shared), dirNode(t, "skip_extra", subSkipped),
			}}
			sd := dirDigest(t, sroot)
			cl, _ := newClient(t, stream, map[digest.Digest][]*rpb.GetTreeResponse{
				sd: {{Directories: []*rpb.Directory{sroot, subSkipped, shared, keepParent}}},
			}, sroot, keepParent, shared)
			walk(t, cl, sd, func(n string) bool { return n == "skip" || n == "skip_extra" }, []string{"", "keep", "keep/dup"})
		})
	}
}
