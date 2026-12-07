// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"os"
	"path/filepath"
	"testing"

	iradix "github.com/hashicorp/go-immutable-radix/v2"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution/model"
)

// TestUploadOutputDirectoryFormat checks that uploadOutputDirectory stores the
// file and the Directory blob of an output directory in every format, and
// sets the digests that the format asks for, each referring to that
// Directory.
func TestUploadOutputDirectoryFormat(t *testing.T) {
	for _, tc := range []struct {
		name        string
		format      repb.Command_OutputDirectoryFormat
		wantTree    bool
		wantRootDir bool
	}{
		{name: "tree_only", format: repb.Command_TREE_ONLY, wantTree: true},
		{name: "directory_only", format: repb.Command_DIRECTORY_ONLY, wantRootDir: true},
		{name: "tree_and_directory", format: repb.Command_TREE_AND_DIRECTORY, wantTree: true, wantRootDir: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Upload an output directory that holds one file.
			cas := newCASForTest(t)
			dir := filepath.Join(t.TempDir(), "out")
			if err := os.Mkdir(dir, 0755); err != nil {
				t.Fatalf("Mkdir: %v", err)
			}
			if err := os.WriteFile(filepath.Join(dir, "x.txt"), []byte("hello"), 0644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			sb := &Sandbox{cas: cas, digestFn: digest.SHA256}
			od, err := sb.uploadOutputDirectory(dir, "out", tc.format)
			if err != nil {
				t.Fatalf("uploadOutputDirectory: %v", err)
			}

			// Check that the file and the Directory are in the CAS.
			fileDigest := digest.SHA256.FromBytes([]byte("hello"))
			wantRoot := &repb.Directory{Files: []*repb.FileNode{{Name: "x.txt", Digest: fileDigest.Proto()}}}
			rootDigest, err := digest.SHA256.FromMessage(wantRoot)
			if err != nil {
				t.Fatalf("FromMessage: %v", err)
			}
			for _, d := range []digest.Digest{fileDigest, rootDigest} {
				if !cas.Has(digest.SHA256, d) {
					t.Errorf("blob %s is missing from the CAS", d)
				}
			}

			// Check the digests that the format asks for.
			if got, want := od.GetTreeDigest() != nil, tc.wantTree; got != want {
				t.Errorf("TreeDigest set = %t, want %t", got, want)
			}
			if got, want := od.GetIsTopologicallySorted(), tc.wantTree; got != want {
				t.Errorf("IsTopologicallySorted = %t, want %t", got, want)
			}
			if got, want := od.GetRootDirectoryDigest() != nil, tc.wantRootDir; got != want {
				t.Errorf("RootDirectoryDigest set = %t, want %t", got, want)
			}
			if tc.wantRootDir {
				if got, want := od.GetRootDirectoryDigest(), rootDigest.Proto(); !proto.Equal(got, want) {
					t.Errorf("RootDirectoryDigest = %v, want %v", got, want)
				}
			}
			if tc.wantTree {
				if got, want := readTree(t, cas, od.GetTreeDigest()).GetRoot(), wantRoot; !proto.Equal(got, want) {
					t.Errorf("Tree root = %v, want %v", got, want)
				}
			}
		})
	}
}

// TestUploadOutputDirectoryTopologicallySorted checks the Tree blob's order,
// which OutputDirectory.is_topologically_sorted promises: the root is
// tree.Root and not repeated in Children, every parent precedes its children,
// and each distinct Directory appears exactly once.
func TestUploadOutputDirectoryTopologicallySorted(t *testing.T) {
	// Create an output directory with a 3-deep chain, and a "shared"
	// subdirectory with identical content under p1 and p2, so that both
	// parents refer to the same Directory. p1 holds an extra file to keep p1
	// and p2 distinct.
	//   out/
	//     chain1/chain2/chain3/leaf.txt
	//     p1/extra.txt
	//     p1/shared/f.txt
	//     p2/shared/f.txt
	dirRoot := filepath.Join(t.TempDir(), "out")
	for _, p := range []string{
		filepath.Join(dirRoot, "chain1", "chain2", "chain3"),
		filepath.Join(dirRoot, "p1", "shared"),
		filepath.Join(dirRoot, "p2", "shared"),
	} {
		if err := os.MkdirAll(p, 0755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
	}
	for _, f := range []string{
		filepath.Join(dirRoot, "chain1", "chain2", "chain3", "leaf.txt"),
		filepath.Join(dirRoot, "p1", "extra.txt"),
		filepath.Join(dirRoot, "p1", "shared", "f.txt"),
		filepath.Join(dirRoot, "p2", "shared", "f.txt"),
	} {
		if err := os.WriteFile(f, []byte("x"), 0644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}

	// Upload it as a Tree.
	cas := newCASForTest(t)
	sb := &Sandbox{cas: cas, digestFn: digest.SHA256}
	od, err := sb.uploadOutputDirectory(dirRoot, "out", repb.Command_TREE_ONLY)
	if err != nil {
		t.Fatalf("uploadOutputDirectory: %v", err)
	}
	if !od.GetIsTopologicallySorted() {
		t.Fatal("IsTopologicallySorted = false, want true")
	}
	tree := readTree(t, cas, od.GetTreeDigest())

	// Record the position of every Directory: the root at 0, then the
	// children. A repeated root or a duplicate is an error.
	rootDigest, err := digest.SHA256.FromMessage(tree.GetRoot())
	if err != nil {
		t.Fatalf("FromMessage(root): %v", err)
	}
	pos := map[string]int{rootDigest.Hash: 0}
	for i, child := range tree.GetChildren() {
		cd, err := digest.SHA256.FromMessage(child)
		if err != nil {
			t.Fatalf("FromMessage(children[%d]): %v", i, err)
		}
		if cd.Hash == rootDigest.Hash {
			t.Errorf("children[%d] repeats the root directory", i)
			continue
		}
		if prev, dup := pos[cd.Hash]; dup {
			t.Errorf("children[%d] duplicates the directory at position %d", i, prev)
			continue
		}
		pos[cd.Hash] = i + 1
	}

	// Check that every parent precedes its children.
	all := append([]*repb.Directory{tree.GetRoot()}, tree.GetChildren()...)
	for i, dir := range all {
		for _, sub := range dir.GetDirectories() {
			childPos, ok := pos[sub.GetDigest().GetHash()]
			if !ok {
				t.Errorf("directory at position %d refers to digest %s, which is not in the Tree", i, sub.GetDigest().GetHash())
				continue
			}
			if childPos <= i {
				t.Errorf("directory at position %d refers to its child %q at position %d, want the parent first", i, sub.GetName(), childPos)
			}
		}
	}

	// Check that "shared" appears once: of the 7 distinct directories (root,
	// chain1, chain2, chain3, p1, p2, shared), all but the root are children.
	if got, want := len(tree.GetChildren()), 6; got != want {
		t.Errorf("len(tree.Children) = %d, want %d", got, want)
	}
}

// readTree returns the Tree blob with digest d from cas.
func readTree(t *testing.T, cas *blobstore.ContentAddressableStorage, d *repb.Digest) *repb.Tree {
	t.Helper()
	td, err := digest.SHA256.FromProto(d)
	if err != nil {
		t.Fatalf("tree digest %v: %v", d, err)
	}
	b, err := cas.Get(digest.SHA256, td)
	if err != nil {
		t.Fatalf("cas.Get(tree): %v", err)
	}
	tree := &repb.Tree{}
	if err := proto.Unmarshal(b, tree); err != nil {
		t.Fatalf("unmarshal Tree: %v", err)
	}
	return tree
}

// TestUploadOutputsSetsRootDirectoryDigest checks that UploadOutputs reports
// an output directory of an action that asks for TREE_AND_DIRECTORY with both
// a TreeDigest and a RootDirectoryDigest, that both describe the same root
// Directory, and that every Directory and file reachable from
// RootDirectoryDigest is in the CAS.
func TestUploadOutputsSetsRootDirectoryDigest(t *testing.T) {
	// Create a Files-strategy sandbox, and an action that declares one
	// output directory in its input root and asks for both forms.
	cas := newCASForTest(t)
	fn := digest.SHA256
	sb := &Sandbox{
		cas:        cas,
		digestFn:   fn,
		sandboxDir: t.TempDir(),
		strategy:   Files,
	}
	tx := iradix.New[*model.KajiyaDirectory]().Txn()
	tx.Insert(nil, &model.KajiyaDirectory{})
	action := &model.Action{
		WorkingDir:            ".",
		InputTrie:             tx.Commit(),
		Outputs:               map[string][]model.KajiyaOutput{"": {{Name: "out", Type: model.Directory}}},
		OutputDirectoryFormat: repb.Command_TREE_AND_DIRECTORY,
	}

	// Populate the output directory with a file and a nested directory.
	writeTestFile(t, filepath.Join(sb.sandboxDir, "out", "a.txt"))
	writeTestFile(t, filepath.Join(sb.sandboxDir, "out", "sub", "b.txt"))

	// Upload the outputs and check that both digests are set.
	ar := &repb.ActionResult{}
	if err := sb.UploadOutputs(action, ar); err != nil {
		t.Fatalf("UploadOutputs: %v", err)
	}
	if got, want := len(ar.GetOutputDirectories()), 1; got != want {
		t.Fatalf("got %d output directories, want %d (%v)", got, want, ar)
	}
	od := ar.GetOutputDirectories()[0]
	if od.GetTreeDigest() == nil || od.GetRootDirectoryDigest() == nil {
		t.Fatalf("got TreeDigest %v and RootDirectoryDigest %v, want both set", od.GetTreeDigest(), od.GetRootDirectoryDigest())
	}

	// Walk RootDirectoryDigest the way the action cache validates it.
	rootDigest, err := fn.FromProto(od.GetRootDirectoryDigest())
	if err != nil {
		t.Fatalf("RootDirectoryDigest: %v", err)
	}
	_, dirs, err := cas.FlattenDirectory(fn, rootDigest)
	if err != nil {
		t.Fatalf("FlattenDirectory: %v", err)
	}
	if got, want := len(dirs), 2; got != want {
		t.Fatalf("got %d directories under RootDirectoryDigest, want %d", got, want)
	}
	for _, dir := range dirs {
		for _, file := range dir.GetFiles() {
			d, err := fn.FromProto(file.GetDigest())
			if err != nil {
				t.Fatalf("file %q: %v", file.GetName(), err)
			}
			if !cas.Has(fn, d) {
				t.Errorf("file %q: blob %s missing from CAS", file.GetName(), d)
			}
		}
	}

	// Check that the Tree's root is the Directory that RootDirectoryDigest
	// names.
	tree := readTree(t, cas, od.GetTreeDigest())
	if !proto.Equal(tree.GetRoot(), dirs[0]) {
		t.Errorf("Tree root = %v, want the RootDirectoryDigest Directory %v", tree.GetRoot(), dirs[0])
	}
}
