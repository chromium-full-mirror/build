// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package merkletree

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/path"
)

// treeDigest builds a pooled MerkleTree without a store from subtrees
// and entries.
func treeDigest(t testing.TB, fn digest.Function, subtrees []TreeEntry, entries []Entry) (digest.Digest, error) {
	t.Helper()
	mt := NewPooled(fn, nil)
	defer mt.Release()
	var errs []error
	for _, st := range subtrees {
		if err := mt.SetTree(st); err != nil {
			errs = append(errs, err)
		}
	}
	for _, e := range entries {
		if err := mt.Set(e); err != nil {
			errs = append(errs, err)
		}
	}
	d, err := mt.Build(t.Context())
	return d, errors.Join(append(errs, err)...)
}

// sortedTreeInputs returns random entries in name order with unique
// names, and subtrees, in trees that share directories and names
// across seeds. Some of them can't be built, or can be built only by a
// MerkleTree.
func sortedTreeInputs(rnd *rand.Rand, fn digest.Function) ([]Entry, []TreeEntry) {
	dirs := []string{"a", "a/b", "a/b/c", "a/b-c", "a/b.d", "a/bc", "d", "d/e", "f/g/h/i", "out/x", "out/x/gen"}
	data := func(s string) blob.Data { return blob.FromBytes(fn, s, []byte(s)) }
	byName := map[path.Path]Entry{}
	add := func(e Entry) { byName[e.Name] = e }
	for range 1 + rnd.Intn(60) {
		dir := dirs[rnd.Intn(len(dirs))]
		switch r := rnd.Intn(100); {
		case r < 5:
			add(Entry{Name: path.Path(dir)})
		case r < 8:
			add(Entry{Name: path.Path(fmt.Sprintf("%s/l%d", dir, rnd.Intn(3))), Target: "../t"})
		case r < 9:
			add(Entry{Name: path.Path(fmt.Sprintf("%s/e%d", dir, rnd.Intn(3)))})
		case r < 10:
			// May be a file and a directory, or a symlink and a directory.
			add(Entry{Name: "a/b", Data: data("ab")})
		case r < 11:
			add(Entry{Name: "a/b", Target: "b-c"})
		case r < 12:
			add(Entry{Name: ".", Data: blob.Data{}})
		case r < 13:
			add(Entry{Name: ""})
		case r < 14:
			bad := []path.Path{"/abs", "a//b", "a/./b", "a/../b", "../x", "a/", `\x`, ".", "a/\xff"}
			add(Entry{Name: bad[rnd.Intn(len(bad))], Data: data("bad")})
		case r < 15:
			add(Entry{Name: "pre/computed/x", Data: data("x")})
		case r < 16:
			add(Entry{Name: "a/f", Data: data("f"), Target: "t"})
		default:
			name := path.Path(fmt.Sprintf("%s/f%d", dir, rnd.Intn(8)))
			add(Entry{Name: name, Data: data(fmt.Sprintf("c%d", rnd.Intn(4))), IsExecutable: rnd.Intn(8) == 0})
		}
	}
	ents := slices.Collect(func(yield func(Entry) bool) {
		for _, e := range byName {
			if !yield(e) {
				return
			}
		}
	})
	slices.SortFunc(ents, func(a, b Entry) int { return cmp.Compare(a.Name, b.Name) })
	var subtrees []TreeEntry
	for _, name := range []path.Path{"pre/computed", "a/b/c/pre", "d", "pre"} {
		if rnd.Intn(6) == 0 {
			subtrees = append(subtrees, TreeEntry{Name: name, Digest: fn.FromBytes([]byte(name))})
		}
	}
	if rnd.Intn(30) == 0 {
		subtrees = append(subtrees, TreeEntry{Name: "zero"})
	}
	return ents, subtrees
}

// TestDirDigestsMatchMerkleTree checks that TreeDigest returns the
// digest of a MerkleTree for the same subtrees and entries whenever it
// returns one, with a shared cache, a cache too small for the trees,
// and a cold cache, and that it returns one for most trees.
func TestDirDigestsMatchMerkleTree(t *testing.T) {
	fn := digest.SHA256
	shared := NewDirDigests(1 << 20)
	small := NewDirDigests(256 << 10)
	var total, computed int
	check := func(seed int64, ents []Entry, subtrees []TreeEntry) {
		t.Helper()
		total++
		want, err := treeDigest(t, fn, subtrees, ents)
		var oks []bool
		for _, c := range []*DirDigests{shared, small, NewDirDigests(512 << 10), shared} {
			got, ok := c.TreeDigest(fn, subtrees, ents)
			oks = append(oks, ok)
			if !ok {
				continue
			}
			if err != nil {
				t.Fatalf("seed %d: TreeDigest=%s; MerkleTree failed: %v; entries=%v; subtrees=%v", seed, got, err, ents, subtrees)
			}
			if got != want {
				t.Fatalf("seed %d: TreeDigest=%s; MerkleTree=%s; entries=%v; subtrees=%v", seed, got, want, ents, subtrees)
			}
		}
		if slices.Contains(oks, !oks[0]) {
			t.Fatalf("seed %d: TreeDigest ok=%v with different caches", seed, oks)
		}
		if oks[0] {
			computed++
		}
	}
	for seed := int64(1); seed <= 900; seed++ {
		ents, subtrees := sortedTreeInputs(rand.New(rand.NewSource(seed)), fn)
		check(seed, ents, subtrees)
	}
	for seed := int64(1); seed <= 100; seed++ {
		ents, subtrees := randomTreeInputs(rand.New(rand.NewSource(seed)), fn)
		check(seed, ents, subtrees)
	}
	t.Logf("TreeDigest computed %d of %d trees", computed, total)
	if computed < total/4 {
		t.Errorf("TreeDigest computed %d of %d trees; want more", computed, total)
	}
}

// TestDirDigestsTreeDigest checks targeted edge cases and verifies that every
// accepted tree matches MerkleTree's digest.
func TestDirDigestsTreeDigest(t *testing.T) {
	fn := digest.SHA256
	data := func(s string) blob.Data { return blob.FromBytes(fn, s, []byte(s)) }
	sub := func(name path.Path) TreeEntry { return TreeEntry{Name: name, Digest: fn.FromBytes([]byte(name))} }
	badHashData := blob.NewData(nil, digest.Digest{Hash: "bad\xff", SizeBytes: 1})
	for _, tc := range []struct {
		name     string
		entries  []Entry
		subtrees []TreeEntry
		want     bool
	}{
		{name: "empty", want: true},
		{
			name: "empty_dirs",
			entries: []Entry{
				{Name: "a/empty1"},
				{Name: "a/sub"},
				{Name: "a/sub-b"},
				{Name: "a/sub/f", Data: data("f")},
				{Name: "b/nested/empty"},
			},
			want: true,
		},
		{
			name: "dir_order_dash_vs_slash",
			entries: []Entry{
				{Name: "a-b/x", Data: data("1")},
				{Name: "a/b-c/x", Data: data("2")},
				{Name: "a/b/y", Data: data("3")},
				{Name: "a/y", Data: data("4")},
			},
			want: true,
		},
		{
			name: "files_dirs_symlinks",
			entries: []Entry{
				{Name: "."},
				{Name: "a-b/x", Data: data("1")},
				{Name: "a.h", Data: data("2"), IsExecutable: true},
				{Name: "a/b/c", Data: data("3")},
				{Name: "a/link", Target: "../a.h"},
				{Name: "a/sub"},
				{Name: "out/x"},
				{Name: "out/x/gen/g.h", Data: data("4")},
			},
			subtrees: []TreeEntry{sub("build/sysroot"), sub("a/pre")},
			want:     true,
		},
		{name: "unsorted", entries: []Entry{{Name: "b", Data: data("1")}, {Name: "a", Data: data("2")}}},
		{name: "duplicate", entries: []Entry{{Name: "a", Data: data("1")}, {Name: "a", Data: data("1")}}},
		{name: "file_and_dir", entries: []Entry{{Name: "a", Data: data("1")}, {Name: "a-b", Data: data("1")}, {Name: "a/b", Data: data("2")}}},
		{name: "symlink_and_dir", entries: []Entry{{Name: "a", Target: "b"}, {Name: "a/b", Data: data("2")}}},
		{name: "ambiguous_file_symlink", entries: []Entry{{Name: "a/f", Data: data("1"), Target: "t"}}},
		{name: "in_subtree", entries: []Entry{{Name: "pre/x", Data: data("1")}}, subtrees: []TreeEntry{sub("pre")}},
		{name: "at_subtree", entries: []Entry{{Name: "pre"}}, subtrees: []TreeEntry{sub("pre")}},
		{name: "nested_subtrees", subtrees: []TreeEntry{sub("pre"), sub("pre/x")}},
		{name: "zero_subtree", subtrees: []TreeEntry{{Name: "pre"}}},
		{name: "unclean", entries: []Entry{{Name: "a/../b", Data: data("1")}}},
		{name: "absolute_slash", entries: []Entry{{Name: "/a", Data: data("1")}}},
		{name: "absolute_backslash", entries: []Entry{{Name: `\a`, Data: data("1")}}},
		{name: "invalid_utf8_file_name", entries: []Entry{{Name: "a/\xff", Data: data("1")}}},
		{name: "invalid_utf8_dir_name", entries: []Entry{{Name: "a/\xff"}}},
		{name: "invalid_utf8_nested_dir_name", entries: []Entry{{Name: "a/\xff/x", Data: data("1")}}},
		{name: "invalid_utf8_symlink_target", entries: []Entry{{Name: "a/l", Target: "\xff"}}},
		{name: "invalid_utf8_file_hash", entries: []Entry{{Name: "a/f", Data: badHashData}}},
		{name: "invalid_utf8_subtree_hash", subtrees: []TreeEntry{{Name: "pre", Digest: digest.Digest{Hash: "bad\xff", SizeBytes: 1}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewDirDigests(1 << 20)
			for range 2 {
				got, ok := c.TreeDigest(fn, tc.subtrees, tc.entries)
				if ok != tc.want {
					t.Errorf("TreeDigest ok=%t; want %t", ok, tc.want)
				}
				if ok {
					want, err := treeDigest(t, fn, tc.subtrees, tc.entries)
					if err != nil {
						t.Fatalf("MerkleTree failed: %v", err)
					}
					if got != want {
						t.Errorf("TreeDigest = %s; want %s", got, want)
					}
				}
			}
		})
	}

	t.Run("nil_cache", func(t *testing.T) {
		var c *DirDigests
		if _, ok := c.TreeDigest(fn, nil, nil); ok {
			t.Errorf("(*DirDigests)(nil).TreeDigest returned ok=true; want false")
		}
	})
}

// TestDirDigestsConcurrent computes tree digests with a shared cache
// from many goroutines, for the race detector.
func TestDirDigestsConcurrent(t *testing.T) {
	fn := digest.SHA256
	c := NewDirDigests(256 << 10)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for seed := int64(1); seed <= 200; seed++ {
				ents, subtrees := sortedTreeInputs(rand.New(rand.NewSource(seed+int64(g%2))), fn)
				want, err := treeDigest(t, fn, subtrees, ents)
				if got, ok := c.TreeDigest(fn, subtrees, ents); ok && (err != nil || got != want) {
					t.Errorf("seed %d: TreeDigest=%s; MerkleTree=%s, %v", seed, got, want, err)
				}
			}
		})
	}
	wg.Wait()

	nonEmpty, rotated := 0, 0
	for i := range c.shards {
		if len(c.shards[i].cur) > 0 {
			nonEmpty++
		}
		if len(c.shards[i].old) > 0 {
			rotated++
		}
	}
	if nonEmpty == 0 || rotated == 0 {
		t.Errorf("DirDigests shards after concurrent inserts: nonEmpty=%d, rotated=%d; want both > 0", nonEmpty, rotated)
	}
}

// TestMarshalDigestMatchesProto checks that marshalDigest encodes directories
// with long names, large and negative sizes, and invalid UTF-8 (including in
// Digest.Hash) identically to proto.Marshal.
func TestMarshalDigestMatchesProto(t *testing.T) {
	fn := digest.SHA256
	rnd := rand.New(rand.NewSource(1))
	randString := func() string {
		switch rnd.Intn(10) {
		case 0:
			return ""
		case 1:
			return strings.Repeat("x", 100+rnd.Intn(300))
		case 2:
			return "bad\xff"
		}
		return fmt.Sprintf("n%d", rnd.Intn(1000))
	}
	randDigest := func() digest.Digest {
		switch rnd.Intn(9) {
		case 0:
			return digest.Digest{}
		case 1:
			return digest.Digest{Hash: "h", SizeBytes: -1 - rnd.Int63()}
		case 2:
			return digest.Digest{Hash: fn.FromBytes([]byte("x")).Hash}
		case 3:
			return digest.Digest{Hash: "bad\xff", SizeBytes: 42}
		}
		return digest.Digest{Hash: fn.FromBytes([]byte(randString())).Hash, SizeBytes: rnd.Int63n(1 << uint(rnd.Intn(63)))}
	}
	b := &treeBuilder{fn: fn}
	checkLevel := func(label string, l *dirLevel) {
		t.Helper()
		dir := &rpb.Directory{}
		for _, f := range l.files {
			dir.Files = append(dir.Files, &rpb.FileNode{Name: f.name, Digest: f.digest.Proto(), IsExecutable: f.isExecutable})
		}
		for _, d := range l.dirs {
			dir.Directories = append(dir.Directories, &rpb.DirectoryNode{Name: d.name, Digest: d.d.Proto()})
		}
		for _, s := range l.links {
			dir.Symlinks = append(dir.Symlinks, &rpb.SymlinkNode{Name: s.name, Target: s.target})
		}
		want, err := proto.Marshal(dir)
		got, ok := b.marshalDigest(l)
		if ok != (err == nil) {
			t.Fatalf("%s: marshalDigest(%v) ok=%t; proto.Marshal error=%v", label, dir, ok, err)
		}
		if !ok {
			return
		}
		if !bytes.Equal(b.buf, want) {
			t.Fatalf("%s: marshalDigest(%v) encoded\n%x\nproto.Marshal encoded\n%x", label, dir, b.buf, want)
		}
		if wd := fn.FromBytes(want); got != wd {
			t.Fatalf("%s: marshalDigest(%v)=%v; want %v", label, dir, got, wd)
		}
	}

	// Explicit UTF-8 edge cases for every string field in rpb.Directory.
	validD := fn.FromBytes([]byte("ok"))
	badD := digest.Digest{Hash: "bad\xff", SizeBytes: 1}
	for name, l := range map[string]dirLevel{
		"bad_file_name":      {files: []dirFile{{name: "a\xff", digest: validD}}},
		"bad_file_hash":      {files: []dirFile{{name: "a", digest: badD}}},
		"bad_dir_name":       {dirs: []dirDigestChild{{name: "d\xff", d: validD}}},
		"bad_dir_hash":       {dirs: []dirDigestChild{{name: "d", d: badD}}},
		"bad_symlink_name":   {links: []dirSymlink{{name: "l\xff", target: "t"}}},
		"bad_symlink_target": {links: []dirSymlink{{name: "l", target: "t\xff"}}},
	} {
		checkLevel(name, &l)
	}

	for i := range 1000 {
		var l dirLevel
		for range rnd.Intn(5) {
			l.files = append(l.files, dirFile{name: randString(), digest: randDigest(), isExecutable: rnd.Intn(2) == 0})
		}
		for range rnd.Intn(5) {
			l.dirs = append(l.dirs, dirDigestChild{name: randString(), d: randDigest()})
		}
		for range rnd.Intn(5) {
			l.links = append(l.links, dirSymlink{name: randString(), target: randString()})
		}
		checkLevel(fmt.Sprintf("rand_%d", i), &l)
	}
}

// TestDirDigestsKeepDirsApart checks that a shared DirDigests doesn't
// return the digest of one directory for another whose contents differ
// only in a symlink target, in where a name ends, in the executable
// bit, or in the digest function.
func TestDirDigestsKeepDirsApart(t *testing.T) {
	fn := digest.SHA256
	data := blob.FromBytes(fn, "x", []byte("x"))
	for _, tc := range []struct {
		name string
		ents [2][]Entry
	}{
		{
			name: "symlink_target",
			ents: [2][]Entry{{{Name: "a/l", Target: "x"}}, {{Name: "a/l", Target: "y"}}},
		},
		{
			name: "name_and_target",
			ents: [2][]Entry{{{Name: "a/ab", Target: "c"}}, {{Name: "a/a", Target: "bc"}}},
		},
		{
			name: "executable",
			ents: [2][]Entry{{{Name: "a/f", Data: data, IsExecutable: true}}, {{Name: "a/f", Data: data}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewDirDigests(1 << 20)
			for _, ents := range tc.ents {
				want, err := treeDigest(t, fn, nil, ents)
				if err != nil {
					t.Fatal(err)
				}
				if got, ok := c.TreeDigest(fn, nil, ents); !ok || got != want {
					t.Errorf("TreeDigest(%v) = %s, %t; want %s, true", ents, got, ok, want)
				}
			}
		})
	}

	t.Run("digest_function", func(t *testing.T) {
		c := NewDirDigests(1 << 20)
		ents := []Entry{{Name: "a/f", Data: data}}
		for _, dfn := range digest.Functions() {
			want, err := treeDigest(t, dfn, nil, ents)
			if err != nil {
				t.Fatal(err)
			}
			if got, ok := c.TreeDigest(dfn, nil, ents); !ok || got != want {
				t.Errorf("TreeDigest(%s) = %s, %t; want %s, true", dfn, got, ok, want)
			}
		}
	})
}
