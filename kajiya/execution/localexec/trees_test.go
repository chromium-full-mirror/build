// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	iradix "github.com/hashicorp/go-immutable-radix/v2"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution/model"
)

// TestTreeRepositoryDigestFunctionNamespacing verifies that materialized trees
// are namespaced by digest function: the same directory hash under two
// different functions (e.g. SHA-256 and SHA256TREE, which agree on all blobs
// up to 1024 bytes) must not share a tree-cache entry.
func TestTreeRepositoryDigestFunctionNamespacing(t *testing.T) {
	sha256treeFn, err := digest.ParseFunction("sha256tree")
	if err != nil {
		t.Fatal(err)
	}
	fns := []digest.Function{digest.SHA256, sha256treeFn}

	cas, err := blobstore.NewWithOpts(t.Context(), t.TempDir(), blobstore.Options{DigestFunctions: fns})
	if err != nil {
		t.Fatalf("blobstore.NewWithOpts: %v", err)
	}

	// One file digest, two different contents: plant them directly at each
	// function's CAS path so a mixed-up materialization is observable.
	contents := map[digest.Function]string{
		digest.SHA256: "content-sha256-val\n",
		sha256treeFn:  "content-sha256tree\n",
	}
	fileDigest := digest.Digest{Hash: strings.Repeat("ab", 32), SizeBytes: int64(len(contents[digest.SHA256]))}
	for fn, content := range contents {
		if err := os.WriteFile(cas.Path(fn, fileDigest), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	// A trie with a single root directory containing the file. The root's
	// directory digest is the same hash string under both functions.
	rootDigest := digest.Digest{Hash: strings.Repeat("cd", 32), SizeBytes: 42}
	txn := iradix.New[*model.KajiyaDirectory]().Txn()
	txn.Insert([]byte(""), &model.KajiyaDirectory{
		Digest: rootDigest,
		Files: []model.KajiyaFile{
			{Name: "f", Digest: fileDigest},
		},
	})
	trie := txn.Commit()

	treesDir := t.TempDir()
	trees, err := newTreeRepository(filepath.Join(treesDir, "trees"), cas)
	if err != nil {
		t.Fatalf("newTreeRepository: %v", err)
	}

	for _, fn := range fns {
		if err := trees.EnsureDirectory(fn, trie); err != nil {
			t.Fatalf("EnsureDirectory(%v): %v", fn, err)
		}
	}

	// Both functions' contents must be materialized in distinct tree-cache
	// entries; a shared entry would serve the first function's content for
	// both.
	found := map[string]int{}
	err = filepath.WalkDir(treesDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != "f" {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		found[string(data)]++
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir: %v", err)
	}
	for _, fn := range fns {
		if got, want := found[contents[fn]], 1; got != want {
			t.Errorf("materialized %d copies of the %v content, want %d (found: %v)", got, fn, want, found)
		}
	}
}

// TestTreeRepository_EnsureDirectoryReturnsFirstError checks that
// EnsureDirectory stops at the first directory that fails to materialize and
// returns that directory's error, a *blobstore.MissingBlobsError that names its
// missing file, rather than the error of a directory that fails later in the
// walk.
func TestTreeRepository_EnsureDirectoryReturnsFirstError(t *testing.T) {
	// Build a trie whose root and "later/" each list a different file that
	// is missing from the CAS, and whose "good/" materializes fine. The trie
	// walks its keys in lexicographic order: "", "good/", "later/".
	cas, err := blobstore.NewWithOpts(t.Context(), t.TempDir(), blobstore.Options{})
	if err != nil {
		t.Fatalf("blobstore.NewWithOpts: %v", err)
	}
	rootMissing := digest.SHA256.FromBytes([]byte("root file, never uploaded"))
	laterMissing := digest.SHA256.FromBytes([]byte("later file, never uploaded"))
	good := &model.KajiyaDirectory{
		Digest: digest.SHA256.FromBytes([]byte("good")),
	}
	txn := iradix.New[*model.KajiyaDirectory]().Txn()
	txn.Insert([]byte(""), &model.KajiyaDirectory{
		Digest: digest.SHA256.FromBytes([]byte("root")),
		Files:  []model.KajiyaFile{{Name: "missing.txt", Digest: rootMissing}},
		Dirs:   []string{"good", "later"},
	})
	txn.Insert([]byte("good/"), good)
	txn.Insert([]byte("later/"), &model.KajiyaDirectory{
		Digest: digest.SHA256.FromBytes([]byte("later")),
		Files:  []model.KajiyaFile{{Name: "missing.txt", Digest: laterMissing}},
	})
	trie := txn.Commit()

	// Ensure the trie's directories.
	trees, err := newTreeRepository(filepath.Join(t.TempDir(), "trees"), cas)
	if err != nil {
		t.Fatalf("newTreeRepository: %v", err)
	}
	err = trees.EnsureDirectory(digest.SHA256, trie)

	// Check that only the root's missing file is reported.
	mberr, ok := errors.AsType[*blobstore.MissingBlobsError](err)
	if !ok {
		t.Fatalf("EnsureDirectory = %v, want a *blobstore.MissingBlobsError", err)
	}
	if got, want := mberr.Blobs, []digest.Digest{rootMissing}; !slices.Equal(got, want) {
		t.Errorf("missing blobs = %v, want %v", got, want)
	}

	// Check that the walk stopped before materializing "good/".
	goodPath := trees.Path(digest.SHA256, good.Digest)
	if _, err := os.Stat(goodPath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("os.Stat(%q) = %v, want %v", goodPath, err, fs.ErrNotExist)
	}
}

// makeTrie returns a DirectoryTrie that holds kds under their keys as is.
func makeTrie(kds map[string]*model.KajiyaDirectory) *model.DirectoryTrie {
	tx := iradix.New[*model.KajiyaDirectory]().Txn()
	for path, kd := range kds {
		tx.Insert([]byte(path), kd)
	}
	return tx.Commit()
}

// newTreeRepoForTest returns an empty TreeRepository in a temporary
// directory that materializes files from cas.
func newTreeRepoForTest(t *testing.T, cas *blobstore.ContentAddressableStorage) *TreeRepository {
	t.Helper()
	repo, err := newTreeRepository(filepath.Join(t.TempDir(), "trees"), cas)
	if err != nil {
		t.Fatalf("newTreeRepository: %v", err)
	}
	return repo
}

// TestTreeRepository_MaterializesMissing checks that EnsureDirectory
// materializes a directory that the repository doesn't have yet, with the
// content of its files.
func TestTreeRepository_MaterializesMissing(t *testing.T) {
	// Materialize a directory with one file.
	cas := newCASForTest(t)
	kd := &model.KajiyaDirectory{
		Digest: digest.SHA256.FromBytes([]byte("dir-1")),
		Files: []model.KajiyaFile{
			{Name: "hello.txt", Digest: putFile(t, cas, []byte("hello"))},
		},
	}
	repo := newTreeRepoForTest(t, cas)
	if err := repo.EnsureDirectory(digest.SHA256, makeTrie(map[string]*model.KajiyaDirectory{"": kd})); err != nil {
		t.Fatalf("EnsureDirectory: %v", err)
	}

	// Check the file's content.
	got, err := os.ReadFile(filepath.Join(repo.Path(digest.SHA256, kd.Digest), "hello.txt"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if got, want := string(got), "hello"; got != want {
		t.Errorf("hello.txt = %q, want %q", got, want)
	}
}

// TestTreeRepository_SkipsExisting checks that EnsureDirectory reuses a
// directory that is already in the repository instead of materializing it
// again: a file that the directory doesn't list survives with its mtime.
func TestTreeRepository_SkipsExisting(t *testing.T) {
	// Create the directory in the repository, with a sentinel file that has
	// a distinct mtime.
	cas := newCASForTest(t)
	kd := &model.KajiyaDirectory{
		Digest: digest.SHA256.FromBytes([]byte("dir-skips")),
	}
	repo := newTreeRepoForTest(t, cas)
	target := repo.Path(digest.SHA256, kd.Digest)
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	sentinel := filepath.Join(target, "DO_NOT_TOUCH")
	if err := os.WriteFile(sentinel, []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	want := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(sentinel, want, want); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	// Ensure the directory.
	if err := repo.EnsureDirectory(digest.SHA256, makeTrie(map[string]*model.KajiyaDirectory{"": kd})); err != nil {
		t.Fatalf("EnsureDirectory: %v", err)
	}

	// Check that the sentinel file is unchanged.
	fi, err := os.Lstat(sentinel)
	if err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	if got := fi.ModTime().UTC(); !got.Equal(want) {
		t.Errorf("sentinel mtime = %v, want %v", got, want)
	}
}

// TestTreeRepository_ConcurrentSameDigest checks that concurrent
// EnsureDirectory calls for the same directory all succeed and leave one
// complete copy of it.
func TestTreeRepository_ConcurrentSameDigest(t *testing.T) {
	// Ensure the same directory from several goroutines at once.
	cas := newCASForTest(t)
	kd := &model.KajiyaDirectory{
		Digest: digest.SHA256.FromBytes([]byte("dir-concurrent")),
		Files: []model.KajiyaFile{
			{Name: "hello.txt", Digest: putFile(t, cas, []byte("hello"))},
		},
	}
	trie := makeTrie(map[string]*model.KajiyaDirectory{"": kd})
	repo := newTreeRepoForTest(t, cas)
	errs := make([]error, 8)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() {
			errs[i] = repo.EnsureDirectory(digest.SHA256, trie)
		})
	}
	wg.Wait()

	// Check that every call succeeded and the directory is complete.
	for i, err := range errs {
		if err != nil {
			t.Errorf("goroutine %d: EnsureDirectory: %v", i, err)
		}
	}
	got, err := os.ReadFile(filepath.Join(repo.Path(digest.SHA256, kd.Digest), "hello.txt"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if got, want := string(got), "hello"; got != want {
		t.Errorf("hello.txt = %q, want %q", got, want)
	}
}

// TestTreeRepository_ErrorRemovesTempDir checks that a failed materialization
// removes its temporary directory from baseDir.
func TestTreeRepository_ErrorRemovesTempDir(t *testing.T) {
	// Materialize a directory, so that baseDir has its digest-function
	// directory.
	cas := newCASForTest(t)
	repo := newTreeRepoForTest(t, cas)
	ok := &model.KajiyaDirectory{
		Digest: digest.SHA256.FromBytes([]byte("dir-ok")),
	}
	if err := repo.EnsureDirectory(digest.SHA256, makeTrie(map[string]*model.KajiyaDirectory{"": ok})); err != nil {
		t.Fatalf("EnsureDirectory(ok): %v", err)
	}

	// Fail to materialize a directory with a file that isn't in the CAS.
	broken := &model.KajiyaDirectory{
		Digest: digest.SHA256.FromBytes([]byte("dir-error")),
		Files: []model.KajiyaFile{
			{Name: "missing.txt", Digest: digest.SHA256.FromBytes([]byte("never uploaded"))},
		},
	}
	err := repo.EnsureDirectory(digest.SHA256, makeTrie(map[string]*model.KajiyaDirectory{"": broken}))
	if _, ok := errors.AsType[*blobstore.MissingBlobsError](err); !ok {
		t.Errorf("EnsureDirectory(broken) = %v, want a *MissingBlobsError", err)
	}

	// Check that baseDir holds only the digest-function directory.
	entries, err := os.ReadDir(repo.baseDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := []string{digest.SHA256.String()}; !slices.Equal(names, want) {
		t.Errorf("baseDir entries = %q, want %q", names, want)
	}
}
