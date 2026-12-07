// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package upstreamexec

import (
	"fmt"
	"maps"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
)

// putDir marshals a Directory and stores it in the CAS under SHA-256.
func putDir(t testing.TB, cas *blobstore.ContentAddressableStorage, dir *repb.Directory) digest.Digest {
	t.Helper()
	b, err := proto.Marshal(dir)
	if err != nil {
		t.Fatalf("marshal dir: %v", err)
	}
	d, err := cas.Put(digest.SHA256, b)
	if err != nil {
		t.Fatalf("put dir: %v", err)
	}
	return d
}

// gitFn returns the GITSHA1 digest function.
func gitFn(t testing.TB) digest.Function {
	t.Helper()
	fn, err := digest.Lookup(repb.DigestFunction_GITSHA1)
	if err != nil {
		t.Fatal(err)
	}
	return fn
}

// newMultiFnCAS builds a two-function (SHA-256 + GITSHA1) CAS in a fresh temp
// dir for the finalization tests.
func newMultiFnCAS(t testing.TB) *blobstore.ContentAddressableStorage {
	t.Helper()
	gitFn, err := digest.Lookup(repb.DigestFunction_GITSHA1)
	if err != nil {
		t.Fatal(err)
	}
	cas, err := blobstore.NewWithOpts(t.Context(), filepath.Join(t.TempDir(), "cas"), blobstore.Options{
		DigestFunctions: []digest.Function{digest.SHA256, gitFn},
	})
	if err != nil {
		t.Fatalf("NewWithOpts: %v", err)
	}
	return cas
}

// putBlob stores data under SHA-256 and returns its digest.
func putBlob(t *testing.T, cas *blobstore.ContentAddressableStorage, data []byte) digest.Digest {
	t.Helper()
	d, err := cas.Put(digest.SHA256, data)
	if err != nil {
		t.Fatalf("put blob: %v", err)
	}
	return d
}

// buildDAGTree stores a root -> {parentA, parentB} -> child tree where both
// parents share the one child (a DAG), and returns the root digest.
func buildDAGTree(t *testing.T, cas *blobstore.ContentAddressableStorage) digest.Digest {
	t.Helper()
	child := &repb.Directory{
		Files: []*repb.FileNode{{Name: "c.txt", Digest: putBlob(t, cas, []byte("child-file")).Proto()}},
	}
	childDigest := putDir(t, cas, child)

	parentA := &repb.Directory{
		Files:       []*repb.FileNode{{Name: "a.txt", Digest: putBlob(t, cas, []byte("parent-a-file")).Proto()}},
		Directories: []*repb.DirectoryNode{{Name: "sub", Digest: childDigest.Proto()}},
	}
	parentB := &repb.Directory{
		Files:       []*repb.FileNode{{Name: "b.txt", Digest: putBlob(t, cas, []byte("parent-b-file")).Proto()}},
		Directories: []*repb.DirectoryNode{{Name: "sub", Digest: childDigest.Proto()}},
	}
	root := &repb.Directory{
		Files: []*repb.FileNode{{Name: "r.txt", Digest: putBlob(t, cas, []byte("root-file")).Proto()}},
		Directories: []*repb.DirectoryNode{
			{Name: "pa", Digest: putDir(t, cas, parentA).Proto()},
			{Name: "pb", Digest: putDir(t, cas, parentB).Proto()},
		},
	}
	return putDir(t, cas, root)
}

// TestFinalizeOutputDirectoryTopologicalOrder translates a DAG output tree to
// GITSHA1 and checks that Tree lists directories parent-before-child, root
// first, with IsTopologicallySorted set. It also requires at least one
// parent->child edge whose parent digest sorts after the child, so a naive
// ascending digest-hash sort would place the child before its parent.
func TestFinalizeOutputDirectoryTopologicalOrder(t *testing.T) {
	cas := newMultiFnCAS(t)
	e := &Executor{cas: cas}
	toFn := gitFn(t)

	// Build and finalize an output directory with shared descendants.
	rootDigest := buildDAGTree(t, cas)
	od := &repb.OutputDirectory{Path: "outdir", RootDirectoryDigest: rootDigest.Proto()}
	if err := e.finalizeOutputDirectory(digest.SHA256, toFn, od, make(digestMemo)); err != nil {
		t.Fatalf("finalizeOutputDirectory: %v", err)
	}
	if !od.IsTopologicallySorted {
		t.Errorf("IsTopologicallySorted = false, want true")
	}

	// Load the emitted Tree.
	td, err := toFn.FromProto(od.TreeDigest)
	if err != nil {
		t.Fatalf("tree digest: %v", err)
	}
	tree, err := cas.Tree(toFn, td)
	if err != nil {
		t.Fatalf("read Tree blob: %v", err)
	}

	// Index the emitted directories by digest, with Root before Children.
	seq := append([]*repb.Directory{tree.Root}, tree.Children...)
	hashes := make([]string, len(seq))
	index := make(map[string]int, len(seq))
	for i, d := range seq {
		dd, err := toFn.FromMessage(d)
		if err != nil {
			t.Fatalf("digest dir %d: %v", i, err)
		}
		if _, dup := index[dd.Hash]; dup {
			t.Errorf("directory %s appears twice in Tree (must be stored once)", dd.Hash)
		}
		hashes[i] = dd.Hash
		index[dd.Hash] = i
	}

	// Root must be at index 0.
	newRoot, err := toFn.FromProto(od.RootDirectoryDigest)
	if err != nil {
		t.Fatalf("new root digest: %v", err)
	}
	if got, ok := index[newRoot.Hash]; !ok || got != 0 {
		t.Errorf("root at index %d (present: %t), want 0", got, ok)
	}

	// Every parent must precede every child it references.
	descendingEdge := false
	for i, d := range seq {
		for _, sub := range d.Directories {
			childIdx, ok := index[sub.Digest.Hash]
			if !ok {
				t.Errorf("dir %s references child %s not present in Tree", hashes[i], sub.Digest.Hash)
				continue
			}
			if childIdx <= i {
				t.Errorf("parent %s (idx %d) not before child %s (idx %d)", hashes[i], i, sub.Digest.Hash, childIdx)
			}
			if hashes[i] > sub.Digest.Hash {
				descendingEdge = true
			}
		}
	}
	if !descendingEdge {
		t.Errorf("no parent->child edge has parent digest > child digest, so an ascending digest sort would pass too; change the file contents")
	}
}

// TestFinalizeOutputDirectoryDeterministic translates the same input tree to
// GITSHA1 twice in two independent CAS instances and requires the resulting
// TreeDigest to match, so the topological ordering is reproducible across
// runs.
func TestFinalizeOutputDirectoryDeterministic(t *testing.T) {
	toFn := gitFn(t)
	rewrite := func() digest.Digest {
		cas := newMultiFnCAS(t)
		e := &Executor{cas: cas}
		rootDigest := buildDAGTree(t, cas)
		od := &repb.OutputDirectory{Path: "outdir", RootDirectoryDigest: rootDigest.Proto()}
		if err := e.finalizeOutputDirectory(digest.SHA256, toFn, od, make(digestMemo)); err != nil {
			t.Fatalf("finalizeOutputDirectory: %v", err)
		}
		td, err := toFn.FromProto(od.TreeDigest)
		if err != nil {
			t.Fatalf("tree digest: %v", err)
		}
		return td
	}
	if got, want := rewrite(), rewrite(); got != want {
		t.Errorf("TreeDigest not deterministic across runs: %s != %s", got, want)
	}
}

// TestFinalizeOutputsWithoutTranslation checks that finalizeOutputs leaves
// the result as the upstream sent it if the client uses the upstream's digest
// function, even though the CAS has several digest functions.
func TestFinalizeOutputsWithoutTranslation(t *testing.T) {
	// Build a result with an output file and an output directory.
	cas := newMultiFnCAS(t)
	e := &Executor{cas: cas}
	fileDigest := putBlob(t, cas, []byte("abc"))
	rootDigest := buildDAGTree(t, cas)
	ar := &repb.ActionResult{
		OutputFiles: []*repb.OutputFile{{Path: "out.txt", Digest: fileDigest.Proto()}},
		OutputDirectories: []*repb.OutputDirectory{
			{Path: "outdir", RootDirectoryDigest: rootDigest.Proto()},
		},
	}

	// Finalize it without translation, and check that nothing changed.
	if err := e.finalizeOutputs(digest.SHA256, digest.SHA256, ar, make(digestMemo)); err != nil {
		t.Fatalf("finalizeOutputs: %v", err)
	}
	if got, want := ar.OutputFiles[0].Digest.GetHash(), fileDigest.Hash; got != want {
		t.Errorf("output file digest = %q, want %q", got, want)
	}
	od := ar.OutputDirectories[0]
	if got, want := od.RootDirectoryDigest.GetHash(), rootDigest.Hash; got != want {
		t.Errorf("RootDirectoryDigest = %q, want %q", got, want)
	}
	if od.TreeDigest != nil {
		t.Errorf("TreeDigest = %v, want nil", od.TreeDigest)
	}
}

// TestFinalizeOutputDirectory_Cycle checks that finalizeOutputDirectory
// rejects cyclic directory graphs instead of recursing infinitely.
func TestFinalizeOutputDirectory_Cycle(t *testing.T) {
	const (
		hashA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		hashB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	for _, tc := range []struct {
		name   string
		hashes []string
	}{
		{name: "self_cycle", hashes: []string{hashA}},
		{name: "mutual_cycle", hashes: []string{hashA, hashB}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cas := newMultiFnCAS(t)
			e := &Executor{cas: cas}
			root := plantCyclicDirs(t, cas, digest.SHA256, tc.hashes...)
			od := &repb.OutputDirectory{Path: "outdir", RootDirectoryDigest: root.Proto()}
			err := e.finalizeOutputDirectory(digest.SHA256, gitFn(t), od, make(digestMemo))
			assertCycleError(t, err)
		})
	}
}

// buildBenchTree stores a tree of Directory blobs under SHA-256 in cas: each
// directory fewer than depth levels below the root has fanout subdirectories,
// and every directory has filesPerDir files. All files have distinct
// contents, so no two subtrees are identical. It returns the root digest and
// a memo with the digests of every file under all of cas's functions, as
// downloadOutputs fills it.
func buildBenchTree(b *testing.B, cas *blobstore.ContentAddressableStorage, depth, fanout, filesPerDir int) (digest.Digest, digestMemo) {
	b.Helper()
	memo := make(digestMemo)
	files := 0
	var build func(level int) digest.Digest
	build = func(level int) digest.Digest {
		// Store the directory's files.
		dir := &repb.Directory{}
		for i := range filesPerDir {
			data := fmt.Appendf(nil, "bench file %d contents padding it to a somewhat realistic small size", files)
			files++
			d, digests, err := cas.PutAll(digest.SHA256, data)
			if err != nil {
				b.Fatalf("PutAll: %v", err)
			}
			memo[d] = digests
			dir.Files = append(dir.Files, &repb.FileNode{
				Name:   fmt.Sprintf("file-%d.o", i),
				Digest: d.Proto(),
			})
		}

		// Build its subdirectories.
		if level < depth {
			for i := range fanout {
				dir.Directories = append(dir.Directories, &repb.DirectoryNode{
					Name:   fmt.Sprintf("sub-%d", i),
					Digest: build(level + 1).Proto(),
				})
			}
		}

		// Store the directory itself.
		return putDir(b, cas, dir)
	}
	return build(0), memo
}

// BenchmarkFinalizeOutputDirectory measures finalizeOutputDirectory
// translating a tree of 85 directories (depth 3, fanout 4) with 8 distinct
// files each from SHA-256 to GITSHA1:
//
//   - memo=prepopulated: The memo has the digests of every file, as for files
//     that downloadOutputs downloaded.
//   - memo=empty: Every file is hashed again, as for files that were in the
//     local CAS before.
//
// The rewritten blobs are the same in every iteration, so from the second one
// on, storing them finds them present.
func BenchmarkFinalizeOutputDirectory(b *testing.B) {
	cas := newMultiFnCAS(b)
	e := &Executor{cas: cas}
	toFn := gitFn(b)
	root, memo := buildBenchTree(b, cas, 3, 4, 8)

	b.Run("memo=prepopulated", func(b *testing.B) {
		for b.Loop() {
			od := &repb.OutputDirectory{Path: "outdir", RootDirectoryDigest: root.Proto()}
			if err := e.finalizeOutputDirectory(digest.SHA256, toFn, od, maps.Clone(memo)); err != nil {
				b.Fatalf("finalizeOutputDirectory: %v", err)
			}
		}
	})

	b.Run("memo=empty", func(b *testing.B) {
		for b.Loop() {
			od := &repb.OutputDirectory{Path: "outdir", RootDirectoryDigest: root.Proto()}
			if err := e.finalizeOutputDirectory(digest.SHA256, toFn, od, make(digestMemo)); err != nil {
				b.Fatalf("finalizeOutputDirectory: %v", err)
			}
		}
	})
}

// BenchmarkFinalizeOutputs measures finalizeOutputs translating a result
// from SHA-256 to GITSHA1 whose 500 output files all refer to one blob:
//
//   - memo=prepopulated: The memo has the blob's digests, as downloadOutputs
//     records them for a downloaded blob, so nothing is hashed.
//   - memo=empty: The blob was in the local CAS before Execute, so the first
//     reference reads and hashes it, and the others hit the memo.
//
// Each iteration builds a fresh result and memo, because finalizeOutputs
// rewrites the result's digests.
func BenchmarkFinalizeOutputs(b *testing.B) {
	cas := newMultiFnCAS(b)
	e := &Executor{cas: cas}

	// Store one blob for every output file to refer to.
	const refs = 500
	fileDigest, digests, err := cas.PutAll(digest.SHA256, []byte("repeated-output-file-content"))
	if err != nil {
		b.Fatalf("PutAll: %v", err)
	}

	buildResult := func() *repb.ActionResult {
		ar := &repb.ActionResult{OutputFiles: make([]*repb.OutputFile, refs)}
		for i := range refs {
			ar.OutputFiles[i] = &repb.OutputFile{
				Path:   fmt.Sprintf("out/file-%d", i),
				Digest: fileDigest.Proto(),
			}
		}
		return ar
	}

	toFn := gitFn(b)
	b.Run("memo=prepopulated", func(b *testing.B) {
		for b.Loop() {
			ar := buildResult()
			memo := digestMemo{fileDigest: digests}
			if err := e.finalizeOutputs(digest.SHA256, toFn, ar, memo); err != nil {
				b.Fatalf("finalizeOutputs: %v", err)
			}
		}
	})

	b.Run("memo=empty", func(b *testing.B) {
		for b.Loop() {
			ar := buildResult()
			memo := make(digestMemo)
			if err := e.finalizeOutputs(digest.SHA256, toFn, ar, memo); err != nil {
				b.Fatalf("finalizeOutputs: %v", err)
			}
		}
	})
}
