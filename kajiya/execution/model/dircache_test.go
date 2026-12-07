// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package model

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
)

// TestDirectoryCache checks that a DirectoryCache returns what was stored
// under the same digest function and digest, misses for any other key, and
// that a nil DirectoryCache misses and ignores stores.
func TestDirectoryCache(t *testing.T) {
	// Look up a directory in a nil cache, which must not panic.
	d := digest.SHA256.FromBytes([]byte("directory"))
	kd := &KajiyaDirectory{Digest: d}
	var nilCache *DirectoryCache
	nilCache.store(digest.SHA256, d, kd)
	if got, ok := nilCache.load(digest.SHA256, d); ok {
		t.Errorf("nil cache: load = %v, want a miss", got)
	}

	// Store the directory and look it up.
	dc := NewDirectoryCache()
	if got, ok := dc.load(digest.SHA256, d); ok {
		t.Errorf("empty cache: load = %v, want a miss", got)
	}
	dc.store(digest.SHA256, d, kd)
	if got, ok := dc.load(digest.SHA256, d); !ok || got != kd {
		t.Errorf("load = %p, %t, want %p, true", got, ok, kd)
	}

	// Look up other digests and the same digest under another function.
	if got, ok := dc.load(digest.SHA256, digest.SHA256.FromBytes([]byte("other"))); ok {
		t.Errorf("other digest: load = %v, want a miss", got)
	}
	blake3, err := digest.Lookup(repb.DigestFunction_BLAKE3)
	if err != nil {
		t.Fatalf("digest.Lookup: %v", err)
	}
	if got, ok := dc.load(blake3, d); ok {
		t.Errorf("other function: load = %v, want a miss", got)
	}
}

// TestDirectoryCache_EvictsByWeight checks that DirectoryCache bounds each
// shard by total directory entry weight (1 + files + dirs + symlinks) rather
// than raw directory count, and skips caching directories heavier than a shard.
func TestDirectoryCache_EvictsByWeight(t *testing.T) {
	// Pick four distinct digests that map to shard 0.
	var digests []digest.Digest
	for i := 0; len(digests) < 4; i++ {
		d := digest.SHA256.FromBytes(fmt.Appendf(nil, "weighted-dir-%d", i))
		if dirShardIndex(d.Hash) == 0 {
			digests = append(digests, d)
		}
	}
	makeDir := func(d digest.Digest, files int) *KajiyaDirectory {
		return &KajiyaDirectory{Digest: d, Files: make([]KajiyaFile, files)}
	}

	// Store two directories whose combined weight fills the 20-entry shard cap.
	dc := newDirectoryCacheWithShardLimit(20)
	dirA := makeDir(digests[0], 10) // weight 11
	dirB := makeDir(digests[1], 8)  // weight 9 (total 20)
	dc.store(digest.SHA256, digests[0], dirA)
	dc.store(digest.SHA256, digests[1], dirB)
	if got, ok := dc.load(digest.SHA256, digests[0]); !ok || got != dirA {
		t.Fatalf("load(dirA) = %p, %t, want %p, true", got, ok, dirA)
	}
	if got, ok := dc.load(digest.SHA256, digests[1]); !ok || got != dirB {
		t.Fatalf("load(dirB) = %p, %t, want %p, true", got, ok, dirB)
	}

	// Touch dirA so dirB is LRU, then store dirC (weight 8); dirB must be evicted.
	_, _ = dc.load(digest.SHA256, digests[0])
	dirC := makeDir(digests[2], 7) // weight 8 (11 + 8 = 19 <= 20)
	dc.store(digest.SHA256, digests[2], dirC)
	if _, ok := dc.load(digest.SHA256, digests[1]); ok {
		t.Error("load(dirB) hit after weight eviction, want miss")
	}
	if got, ok := dc.load(digest.SHA256, digests[0]); !ok || got != dirA {
		t.Errorf("load(dirA) = %p, %t, want %p, true", got, ok, dirA)
	}
	if got, ok := dc.load(digest.SHA256, digests[2]); !ok || got != dirC {
		t.Errorf("load(dirC) = %p, %t, want %p, true", got, ok, dirC)
	}

	// A single directory exceeding the shard cap is not cached and evicts nothing.
	huge := makeDir(digests[3], 25) // weight 26 > 20
	dc.store(digest.SHA256, digests[3], huge)
	if _, ok := dc.load(digest.SHA256, digests[3]); ok {
		t.Error("load(huge) hit, want miss for oversized directory")
	}
	if _, ok := dc.load(digest.SHA256, digests[0]); !ok {
		t.Error("load(dirA) missed after oversized store, want hit")
	}
	if _, ok := dc.load(digest.SHA256, digests[2]); !ok {
		t.Error("load(dirC) missed after oversized store, want hit")
	}
}

// TestDirShardIndex checks that dirShardIndex accepts hashes of any length
// and spreads digests evenly over the shards.
func TestDirShardIndex(t *testing.T) {
	// Check hashes shorter than the bytes that dirShardIndex reads.
	for _, hash := range []string{"", "a", "0123456"} {
		if got := dirShardIndex(hash); got >= dirCacheShards {
			t.Errorf("dirShardIndex(%q) = %d, want < %d", hash, got, dirCacheShards)
		}
	}

	// Count the digests of many blobs per shard.
	const n = 100 * dirCacheShards
	var counts [dirCacheShards]int
	for i := range n {
		hash := digest.SHA256.FromBytes(fmt.Appendf(nil, "blob %d", i)).Hash
		counts[dirShardIndex(hash)]++
	}

	// Check that every shard got roughly its share.
	for shard, count := range counts {
		if count < n/dirCacheShards/2 || count > n/dirCacheShards*2 {
			t.Errorf("shard %d got %d of %d digests, want about %d", shard, count, n, n/dirCacheShards)
		}
	}
}

// TestBuildKajiyaDirectory checks that buildKajiyaDirectory converts every
// part of a valid Directory, including the digest of each subdirectory.
func TestBuildKajiyaDirectory(t *testing.T) {
	// Build a Directory with a file, a symlink, and two subdirectories.
	fileDigest := digest.SHA256.FromBytes([]byte("file"))
	subA := digest.SHA256.FromBytes([]byte("a"))
	subB := digest.SHA256.FromBytes([]byte("b"))
	dir := &repb.Directory{
		Files: []*repb.FileNode{{
			Name:         "tool",
			Digest:       fileDigest.Proto(),
			IsExecutable: true,
		}},
		Symlinks: []*repb.SymlinkNode{{Name: "link", Target: "tool"}},
		Directories: []*repb.DirectoryNode{
			{Name: "a", Digest: subA.Proto()},
			{Name: "b", Digest: subB.Proto()},
		},
	}
	dirDigest, err := digest.SHA256.FromMessage(dir)
	if err != nil {
		t.Fatalf("FromMessage: %v", err)
	}

	// Convert it and check the result.
	got, err := buildKajiyaDirectory(digest.SHA256, dirDigest, dir)
	if err != nil {
		t.Fatalf("buildKajiyaDirectory: %v", err)
	}
	want := &KajiyaDirectory{
		Digest:        dirDigest,
		Files:         []KajiyaFile{{Name: "tool", Digest: fileDigest, Executable: true}},
		Symlinks:      []KajiyaSymlink{{Name: "link", Target: "tool"}},
		Dirs:          []string{"a", "b"},
		subDirDigests: []digest.Digest{subA, subB},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("buildKajiyaDirectory =\n%+v\nwant\n%+v", got, want)
	}
}

// TestBuildKajiyaDirectory_Errors checks that buildKajiyaDirectory rejects
// invalid Directories with an *InvalidActionError.
func TestBuildKajiyaDirectory_Errors(t *testing.T) {
	fileDigest := digest.SHA256.FromBytes([]byte("file")).Proto()
	for _, tc := range []struct {
		name       string
		dir        *repb.Directory
		wantSubstr string
	}{
		{
			name: "unsorted_files",
			dir: &repb.Directory{Files: []*repb.FileNode{
				{Name: "b", Digest: fileDigest},
				{Name: "a", Digest: fileDigest},
			}},
			wantSubstr: "file names must be sorted",
		},
		{
			name:       "file_name_with_slash",
			dir:        &repb.Directory{Files: []*repb.FileNode{{Name: "a/b", Digest: fileDigest}}},
			wantSubstr: `invalid file name "a/b"`,
		},
		{
			name:       "file_with_malformed_digest",
			dir:        &repb.Directory{Files: []*repb.FileNode{{Name: "a", Digest: &repb.Digest{Hash: "abc", SizeBytes: 3}}}},
			wantSubstr: `file "a": invalid digest`,
		},
		{
			name:       "directory_without_digest",
			dir:        &repb.Directory{Directories: []*repb.DirectoryNode{{Name: "a"}}},
			wantSubstr: `directory "a": invalid digest`,
		},
		{
			name:       "absolute_symlink",
			dir:        &repb.Directory{Symlinks: []*repb.SymlinkNode{{Name: "link", Target: "/etc/passwd"}}},
			wantSubstr: "points to absolute path",
		},
		{
			name: "duplicate_subdirectories",
			dir: &repb.Directory{Directories: []*repb.DirectoryNode{
				{Name: "a", Digest: fileDigest},
				{Name: "a", Digest: fileDigest},
			}},
			wantSubstr: "directory names must be sorted",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dirDigest, err := digest.SHA256.FromMessage(tc.dir)
			if err != nil {
				t.Fatalf("FromMessage: %v", err)
			}
			_, err = buildKajiyaDirectory(digest.SHA256, dirDigest, tc.dir)
			if _, ok := errors.AsType[*InvalidActionError](err); !ok {
				t.Fatalf("buildKajiyaDirectory: err = %v, want an *InvalidActionError", err)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Errorf("buildKajiyaDirectory: err = %q, want it to contain %q", err, tc.wantSubstr)
			}
		})
	}
}

// TestTreeToTrie_InvalidDirectoryNamesPath checks that treeToTrie reports
// an invalid directory with an *InvalidActionError that names the
// directory's path in the tree, or the input root, which
// buildKajiyaDirectory can't know.
func TestTreeToTrie_InvalidDirectoryNamesPath(t *testing.T) {
	// bad is a directory with a symlink that points to an absolute path,
	// which Kajiya rejects.
	bad := &repb.Directory{Symlinks: []*repb.SymlinkNode{{Name: "link", Target: "/etc/passwd"}}}
	for _, tc := range []struct {
		name string
		// root stores an input tree that contains bad and returns the
		// digest of its root.
		root func(b *inputRootBuilder) *repb.Digest
		want string
	}{
		{
			name: "nested_directory",
			root: func(b *inputRootBuilder) *repb.Digest {
				src := b.dir(nil, []*repb.DirectoryNode{{Name: "bad", Digest: putProto(b.t, b.cas, bad)}})
				return b.dir(nil, []*repb.DirectoryNode{{Name: "src", Digest: src}})
			},
			want: `directory "src/bad": symlink "link" points to absolute path`,
		},
		{
			name: "input_root",
			root: func(b *inputRootBuilder) *repb.Digest {
				return putProto(b.t, b.cas, bad)
			},
			want: `input root: symlink "link" points to absolute path`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Store the input tree.
			cas := newCAS(t)
			root, err := digest.SHA256.FromProto(tc.root(&inputRootBuilder{t: t, cas: cas}))
			if err != nil {
				t.Fatalf("FromProto: %v", err)
			}

			// Check that loading the tree fails with an error that names the
			// invalid directory.
			_, err = treeToTrie(cas, digest.SHA256, root, NewDirectoryCache())
			if _, ok := errors.AsType[*InvalidActionError](err); !ok {
				t.Fatalf("treeToTrie: err = %v, want an *InvalidActionError", err)
			}
			if got, want := err.Error(), tc.want; !strings.HasPrefix(got, want) {
				t.Errorf("treeToTrie: err = %q, want it to start with %q", got, want)
			}
		})
	}
}

// TestTreeToTrie_RechecksMissingFiles checks that treeToTrie reports an
// input file that the CAS lacks on every load from a DirectoryCache until
// the file arrives, and loads the tree once it has.
func TestTreeToTrie_RechecksMissingFiles(t *testing.T) {
	// Store a directory whose file the CAS lacks.
	cas := newCAS(t)
	contents := []byte("arrives later")
	file := digest.SHA256.FromBytes(contents)
	root, err := digest.SHA256.FromProto(putProto(t, cas, &repb.Directory{
		Files: []*repb.FileNode{{Name: "input.txt", Digest: file.Proto()}},
	}))
	if err != nil {
		t.Fatalf("FromProto: %v", err)
	}

	// Check that two loads from the same cache both report the file.
	dc := NewDirectoryCache()
	for load := 1; load <= 2; load++ {
		_, err := treeToTrie(cas, digest.SHA256, root, dc)
		mberr, ok := errors.AsType[*blobstore.MissingBlobsError](err)
		if !ok {
			t.Fatalf("load %d: treeToTrie: err = %v, want a *blobstore.MissingBlobsError", load, err)
		}
		if got, want := mberr.Blobs, []digest.Digest{file}; !slices.Equal(got, want) {
			t.Errorf("load %d: missing blobs = %v, want %v", load, got, want)
		}
	}

	// Store the file, and check that the next load succeeds.
	if _, err := cas.Put(digest.SHA256, contents); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if _, err := treeToTrie(cas, digest.SHA256, root, dc); err != nil {
		t.Errorf("treeToTrie after storing the file: %v", err)
	}

	// Once verified present, cached loads skip re-statting the file while
	// uncached loads still check the CAS.
	if err := cas.Delete(digest.SHA256, file); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := treeToTrie(cas, digest.SHA256, root, dc); err != nil {
		t.Errorf("cached treeToTrie after verified presence: %v", err)
	}
	if _, err := treeToTrie(cas, digest.SHA256, root, nil); err == nil {
		t.Error("uncached treeToTrie with deleted file = nil, want MissingBlobsError")
	}
}

// TestTreeToTrie_Cached checks that treeToTrie builds the same trie from a
// DirectoryCache as without one, and that it doesn't read cached directories
// from the CAS.
func TestTreeToTrie_Cached(t *testing.T) {
	// Store an input tree in which two paths share a subtree.
	cas := newCAS(t)
	b := &inputRootBuilder{t: t, cas: cas}
	shared := b.dir([]string{"stdio.h", "stdlib.h"}, []*repb.DirectoryNode{{Name: "sys", Digest: b.dir([]string{"types.h"}, nil)}})
	rootDigest := b.dir([]string{"main.cc"}, []*repb.DirectoryNode{
		{Name: "include", Digest: shared},
		{Name: "third_party", Digest: b.dir(nil, []*repb.DirectoryNode{{Name: "include", Digest: shared}})},
	})
	root, err := digest.SHA256.FromProto(rootDigest)
	if err != nil {
		t.Fatalf("FromProto: %v", err)
	}

	// Build the trie without a cache, and twice with one: the first call
	// fills the cache, and the second takes every directory from it.
	uncached, err := treeToTrie(cas, digest.SHA256, root, nil)
	if err != nil {
		t.Fatalf("treeToTrie without cache: %v", err)
	}
	dc := NewDirectoryCache()
	if _, err := treeToTrie(cas, digest.SHA256, root, dc); err != nil {
		t.Fatalf("treeToTrie filling the cache: %v", err)
	}
	cached, err := treeToTrie(cas, digest.SHA256, root, dc)
	if err != nil {
		t.Fatalf("treeToTrie from the cache: %v", err)
	}

	// Check that both tries have identical KajiyaDirectory values (also
	// verifying that KajiyaDirectory is pure copyable data without locks/atomics).
	if got, want := trieEntries(cached), trieEntries(uncached); !reflect.DeepEqual(got, want) {
		t.Errorf("trie from the cache =\n%v\nwant\n%v", got, want)
	}

	// Remove the shared subtree's Directory blob, which a cached load
	// doesn't read, and check that the cached load still succeeds.
	sharedDigest, err := digest.SHA256.FromProto(shared)
	if err != nil {
		t.Fatalf("FromProto: %v", err)
	}
	if err := cas.Delete(digest.SHA256, sharedDigest); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := treeToTrie(cas, digest.SHA256, root, dc); err != nil {
		t.Errorf("treeToTrie from the cache without the shared Directory blob: %v", err)
	}
}

// trieEntries returns the directories of trie by key as copied values, so that
// tries can be compared regardless of pointer identity.
func trieEntries(trie *DirectoryTrie) map[string]KajiyaDirectory {
	entries := make(map[string]KajiyaDirectory)
	trie.Root().Walk(func(k []byte, kd *KajiyaDirectory) bool {
		entries[string(k)] = *kd
		return false
	})
	return entries
}

// BenchmarkTreeToTrie measures loading input trees whose roots differ but
// share all directories below them, with and without a DirectoryCache.
func BenchmarkTreeToTrie(b *testing.B) {
	// Store a shared tree of 1,110 directories, three levels of 10
	// subdirectories each, with 10 files in each directory.
	cas, err := blobstore.New(b.Context(), b.TempDir())
	if err != nil {
		b.Fatalf("blobstore.New: %v", err)
	}
	put := func(m proto.Message) *repb.Digest {
		data, err := proto.Marshal(m)
		if err != nil {
			b.Fatalf("proto.Marshal: %v", err)
		}
		d, err := cas.Put(digest.SHA256, data)
		if err != nil {
			b.Fatalf("cas.Put: %v", err)
		}
		return d.Proto()
	}
	var dirNodes func(depth int, path string) []*repb.DirectoryNode
	dirNodes = func(depth int, path string) []*repb.DirectoryNode {
		if depth == 0 {
			return nil
		}
		var nodes []*repb.DirectoryNode
		for i := range 10 {
			name := fmt.Sprintf("d%d", i)
			dir := &repb.Directory{Directories: dirNodes(depth-1, path+"/"+name)}
			for j := range 10 {
				f, err := cas.Put(digest.SHA256, fmt.Appendf(nil, "%s/%s/f%d", path, name, j))
				if err != nil {
					b.Fatalf("cas.Put: %v", err)
				}
				dir.Files = append(dir.Files, &repb.FileNode{Name: fmt.Sprintf("f%d.h", j), Digest: f.Proto()})
			}
			nodes = append(nodes, &repb.DirectoryNode{Name: name, Digest: put(dir)})
		}
		return nodes
	}
	shared := dirNodes(3, "")

	// Store input roots that differ only in one file of their own.
	roots := make([]digest.Digest, 1024)
	for i := range roots {
		f, err := cas.Put(digest.SHA256, fmt.Appendf(nil, "source %d", i))
		if err != nil {
			b.Fatalf("cas.Put: %v", err)
		}
		roots[i], err = digest.SHA256.FromProto(put(&repb.Directory{
			Files:       []*repb.FileNode{{Name: "main.cc", Digest: f.Proto()}},
			Directories: shared,
		}))
		if err != nil {
			b.Fatalf("FromProto: %v", err)
		}
	}

	// Load the input trees.
	for _, bc := range []struct {
		name string
		dirs *DirectoryCache
	}{
		{name: "uncached", dirs: nil},
		{name: "cached", dirs: NewDirectoryCache()},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				if _, err := treeToTrie(cas, digest.SHA256, roots[i%len(roots)], bc.dirs); err != nil {
					b.Fatalf("treeToTrie: %v", err)
				}
				i++
			}
		})
	}
}
