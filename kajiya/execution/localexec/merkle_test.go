// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution/model"
)

// putFile stores payload in the CAS under SHA-256 and returns its digest.
func putFile(t *testing.T, cas *blobstore.ContentAddressableStorage, payload []byte) digest.Digest {
	t.Helper()
	d, err := cas.Put(digest.SHA256, payload)
	if err != nil {
		t.Fatalf("cas.Put: %v", err)
	}
	return d
}

// TestMaterializeFile_MissingBlob checks that materializing a digest that
// isn't in the CAS returns an error wrapping *blobstore.MissingBlobsError.
func TestMaterializeFile_MissingBlob(t *testing.T) {
	// Create a CAS that lacks the blob.
	cas := newCASForTest(t)
	missing := digest.SHA256.FromBytes([]byte("never uploaded"))

	// Materialize it and check the error.
	dst := filepath.Join(t.TempDir(), "out")
	err := MaterializeFile(cas, digest.SHA256, dst, model.KajiyaFile{Digest: missing})
	if err == nil {
		t.Fatal("MaterializeFile on missing blob succeeded, want error")
	}
	if _, ok := errors.AsType[*blobstore.MissingBlobsError](err); !ok {
		t.Fatalf("error = %v (%T), want a wrapped *MissingBlobsError", err, err)
	}
}

// TestMaterializeDirectory_FilesAndSubdirs checks that every declared file is
// linked from the CAS and every declared subdirectory is created empty:
// MaterializeDirectory does not recurse into subdirectories.
func TestMaterializeDirectory_FilesAndSubdirs(t *testing.T) {
	// Store the files' content in the CAS.
	cas := newCASForTest(t)
	helloD := putFile(t, cas, []byte("hello"))
	worldD := putFile(t, cas, []byte("world"))

	// Materialize a directory with two files and two subdirectories.
	root := t.TempDir()
	dir := &model.KajiyaDirectory{
		Files: []model.KajiyaFile{
			{Name: "hello.txt", Digest: helloD},
			{Name: "world.txt", Digest: worldD},
		},
		Dirs: []string{"empty", "also-empty"},
	}
	if err := MaterializeDirectory(cas, digest.SHA256, root, dir, false); err != nil {
		t.Fatalf("MaterializeDirectory: %v", err)
	}

	// Check the files' content.
	for name, want := range map[string]string{"hello.txt": "hello", "world.txt": "world"} {
		got, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Errorf("ReadFile(%s): %v", name, err)
			continue
		}
		if string(got) != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}

	// Check that the subdirectories are empty.
	for _, name := range dir.Dirs {
		entries, err := os.ReadDir(filepath.Join(root, name))
		if err != nil {
			t.Errorf("ReadDir(%s): %v", name, err)
			continue
		}
		if got, want := len(entries), 0; got != want {
			t.Errorf("len(ReadDir(%s)) = %d, want %d", name, got, want)
		}
	}
}

// TestMaterializeDirectory_Symlinks checks that symlinks are created with
// their targets, whether absolute or relative.
func TestMaterializeDirectory_Symlinks(t *testing.T) {
	// Materialize a directory with an absolute and a relative symlink.
	cas := newCASForTest(t)
	root := t.TempDir()
	dir := &model.KajiyaDirectory{
		Symlinks: []model.KajiyaSymlink{
			{Name: "link-to-bin", Target: "/usr/bin"},
			{Name: "rel-link", Target: "./payload.txt"},
		},
	}
	if err := MaterializeDirectory(cas, digest.SHA256, root, dir, false); err != nil {
		t.Fatalf("MaterializeDirectory: %v", err)
	}

	// Check the symlinks' targets.
	for _, sl := range dir.Symlinks {
		got, err := os.Readlink(filepath.Join(root, sl.Name))
		if err != nil {
			t.Errorf("Readlink(%s): %v", sl.Name, err)
			continue
		}
		// Windows stores the target with its own separators.
		if want := filepath.FromSlash(sl.Target); got != want {
			t.Errorf("Readlink(%s) = %q, want %q", sl.Name, got, want)
		}
	}
}

// TestMaterializeDirectory_WithOutputs checks that withOutputs creates the
// parent directories of declared outputs but not the outputs themselves.
func TestMaterializeDirectory_WithOutputs(t *testing.T) {
	// Materialize a directory with an output in a subdirectory.
	cas := newCASForTest(t)
	root := t.TempDir()
	dir := &model.KajiyaDirectory{
		Outputs: []model.KajiyaOutput{
			{Name: "out/result.txt", Type: model.File},
		},
	}
	if err := MaterializeDirectory(cas, digest.SHA256, root, dir, true); err != nil {
		t.Fatalf("MaterializeDirectory: %v", err)
	}

	// Check that the output's parent exists, but not the output.
	if fi, err := os.Stat(filepath.Join(root, "out")); err != nil || !fi.IsDir() {
		t.Errorf("out is not a directory: fi=%v err=%v", fi, err)
	}
	if _, err := os.Stat(filepath.Join(root, "out", "result.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Stat(out/result.txt) error = %v, want ErrNotExist", err)
	}
}

// TestCreateOutputDirectories_NestedOutputs checks that every ancestor of a
// nested output is created, that an output directly in the root needs no
// directory, and that no output file is created.
func TestCreateOutputDirectories_NestedOutputs(t *testing.T) {
	// Create the directories of nested outputs and one in the root.
	root := t.TempDir()
	dir := &model.KajiyaDirectory{
		Outputs: []model.KajiyaOutput{
			{Name: "a/b/c.out", Type: model.File},
			{Name: "a/d/e.out", Type: model.File},
			{Name: "top-level.out", Type: model.File},
		},
	}
	if err := CreateOutputDirectories(root, dir); err != nil {
		t.Fatalf("CreateOutputDirectories: %v", err)
	}

	// Check that every ancestor exists, but no output.
	for _, d := range []string{"a", "a/b", "a/d"} {
		fi, err := os.Stat(filepath.Join(root, d))
		if err != nil || !fi.IsDir() {
			t.Errorf("%s is not a directory: fi=%v err=%v", d, fi, err)
		}
	}
	for _, f := range []string{"a/b/c.out", "a/d/e.out", "top-level.out"} {
		if _, err := os.Stat(filepath.Join(root, f)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Stat(%s) error = %v, want ErrNotExist", f, err)
		}
	}
}

// TestCreateOutputDirectories_DedupesParents checks that outputs sharing a
// parent directory create it once: a second Mkdir would fail with EEXIST.
func TestCreateOutputDirectories_DedupesParents(t *testing.T) {
	// Create the directories of three outputs in one parent.
	root := t.TempDir()
	dir := &model.KajiyaDirectory{
		Outputs: []model.KajiyaOutput{
			{Name: "shared/a.out", Type: model.File},
			{Name: "shared/b.out", Type: model.File},
			{Name: "shared/c.out", Type: model.File},
		},
	}
	if err := CreateOutputDirectories(root, dir); err != nil {
		t.Fatalf("CreateOutputDirectories: %v", err)
	}

	// Check that the root has only the parent.
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if got, want := names, []string{"shared"}; !slices.Equal(got, want) {
		t.Errorf("root entries = %v, want %v", got, want)
	}
}
