// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package merkletree

import (
	"cmp"
	"encoding/binary"
	"hash/maphash"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"golang.org/x/sys/cpu"

	"go.chromium.org/build/hashigo/digest"
)

const (
	dirDigestShards = 64

	// dirDigestOverhead is the approximate per-entry map overhead beyond the
	// encoded directory contents.
	dirDigestOverhead = 160
)

// DirDigests computes the digests of trees whose entries are sorted by
// name, and remembers the digests of directories by their contents, so
// that trees that share a directory, such as the headers of a library
// in the inputs of many compiles, marshal and hash it only once.
type DirDigests struct {
	seed maphash.Seed
	// maxShardBytes bounds the contents that each map of a shard keeps.
	maxShardBytes int
	_             cpu.CacheLinePad
	shards        [dirDigestShards]dirDigestShard
}

// dirDigestShard holds the digests of directories whose contents hash
// to it. When cur gets full, it becomes old, and lookups move the
// digests that they find in old back to cur.
type dirDigestShard struct {
	mu       sync.Mutex
	cur, old map[string]dirDigest
	curBytes int
	_        cpu.CacheLinePad
}

// dirDigest pairs a cached directory digest with its heap-allocated contents
// key so promoting an entry from old to cur does not reallocate the key.
type dirDigest struct {
	contents string
	d        digest.Digest
}

// NewDirDigests returns a DirDigests that keeps directory contents and
// digests of up to about maxBytes.
func NewDirDigests(maxBytes int) *DirDigests {
	return &DirDigests{
		seed:          maphash.MakeSeed(),
		maxShardBytes: maxBytes / dirDigestShards / 2,
	}
}

func (c *DirDigests) shard(contents []byte) *dirDigestShard {
	return &c.shards[maphash.Bytes(c.seed, contents)&(dirDigestShards-1)]
}

func (c *DirDigests) lookup(contents []byte) (digest.Digest, bool) {
	s := c.shard(contents)
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.cur[string(contents)]; ok {
		return v.d, true
	}
	v, ok := s.old[string(contents)]
	if ok {
		s.add(v, c.maxShardBytes)
	}
	return v.d, ok
}

func (c *DirDigests) store(contents []byte, d digest.Digest) {
	if len(contents)+dirDigestOverhead > c.maxShardBytes/4 {
		// It would push out many others.
		return
	}
	s := c.shard(contents)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.add(dirDigest{contents: string(contents), d: d}, c.maxShardBytes)
}

func (s *dirDigestShard) add(v dirDigest, maxBytes int) {
	if _, exists := s.cur[v.contents]; exists {
		return
	}
	n := len(v.contents) + dirDigestOverhead
	if s.curBytes+n > maxBytes {
		s.old, s.cur, s.curBytes = s.cur, nil, 0
	}
	if s.cur == nil {
		s.cur = make(map[string]dirDigest)
	}
	s.cur[v.contents] = v
	s.curBytes += n
}

// TreeDigest returns the digest that Build of a MerkleTree without a
// store returns after SetTree of each subtree and Set of each entry. It
// returns false if c is nil or if it can't compute the digest without a
// MerkleTree: if the entries are not sorted by name, if a name is not
// clean or used twice, if an entry is below a file, a symlink or a
// subtree, or a subtree below another, or if Build would fail.
func (c *DirDigests) TreeDigest(fn digest.Function, subtrees []TreeEntry, entries []Entry) (digest.Digest, bool) {
	if c == nil {
		return digest.Digest{}, false
	}
	b := treeBuilderPool.Get().(*treeBuilder)
	defer b.release()
	b.c, b.fn = c, fn
	if !b.setSubtrees(subtrees) {
		return digest.Digest{}, false
	}

	// Initialize the root level.
	if cap(b.levels) == 0 {
		b.levels = make([]dirLevel, 0, 16)
	}
	b.levels = b.levels[:1]
	b.levels[0].reset()
	b.levels[0].end = -1

	// Merge sorted entries and subtrees in a single pass.
	i, j := 0, 0
	for i < len(entries) || j < len(b.subtrees) {
		var ok bool
		if j < len(b.subtrees) && (i == len(entries) || b.subtrees[j].Name < entries[i].Name) {
			ok = b.addSubtree(b.subtrees[j])
			j++
		} else {
			ok = b.addEntry(entries[i])
			i++
		}
		if !ok {
			return digest.Digest{}, false
		}
	}

	// Close remaining open directories back to the root and digest the root.
	for len(b.levels) > 1 {
		if !b.closeLevel() {
			return digest.Digest{}, false
		}
	}
	return b.digest(&b.levels[0], false)
}

// treeBuilder computes a tree digest in TreeDigest.
type treeBuilder struct {
	c  *DirDigests
	fn digest.Function
	// subtrees are the subtrees sorted by name.
	subtrees []TreeEntry
	// levels are the directories on the way to the last entry, from the
	// root. Their contents so far are the entries before it.
	levels []dirLevel
	// prev is the name of the last entry.
	prev string
	// contents and buf are scratch space to encode cache keys and marshal a
	// directory.
	contents []byte
	buf      []byte
}

var treeBuilderPool = sync.Pool{
	New: func() any { return &treeBuilder{} },
}

// release clears b and returns it to the pool, unless its scratch buffers or
// directory level slices grew beyond the pooled limits.
func (b *treeBuilder) release() {
	if cap(b.contents) > maxPooledBuf || cap(b.buf) > maxPooledBuf {
		return
	}
	levels := b.levels[:cap(b.levels)]
	for i := range levels {
		l := &levels[i]
		if cap(l.files) > maxPooledNames || cap(l.dirs) > maxPooledNames || cap(l.links) > maxPooledNames || cap(l.emptyDirs) > maxPooledNames {
			return
		}
		l.reset()
	}
	clear(b.subtrees)
	*b = treeBuilder{
		subtrees: b.subtrees[:0],
		levels:   b.levels[:0],
		contents: b.contents[:0],
		buf:      b.buf[:0],
	}
	treeBuilderPool.Put(b)
}

// dirLevel is a directory in a treeBuilder.
type dirLevel struct {
	// name is the directory's name in its parent.
	name string
	// end is the length of the directory's path in the names of the
	// entries below it, or -1 for the root.
	end   int
	files []dirFile
	dirs  []dirDigestChild
	links []dirSymlink
	// emptyDirs are the directory entries that no entry is below yet.
	// Their names are followed by those of the entries below them only
	// after the names that start with theirs and a byte before '/'.
	emptyDirs []string
}

// reset clears l for reuse, keeping its capacity.
func (l *dirLevel) reset() {
	clear(l.files)
	clear(l.dirs)
	clear(l.links)
	clear(l.emptyDirs)
	*l = dirLevel{files: l.files[:0], dirs: l.dirs[:0], links: l.links[:0], emptyDirs: l.emptyDirs[:0]}
}

// setSubtrees sets b.subtrees to subtrees sorted by name, or returns
// false if one has a bad name or digest or is at or below another.
func (b *treeBuilder) setSubtrees(subtrees []TreeEntry) bool {
	for _, st := range subtrees {
		if st.Digest.IsZero() || isAbs(string(st.Name)) || !isCleanName(string(st.Name)) {
			return false
		}
		// Insertion sort: steps have a few subtrees at most.
		i := len(b.subtrees)
		b.subtrees = append(b.subtrees, st)
		for ; i > 0 && b.subtrees[i-1].Name > st.Name; i-- {
			b.subtrees[i] = b.subtrees[i-1]
		}
		b.subtrees[i] = st
	}
	for i, a := range b.subtrees {
		for _, o := range b.subtrees[i+1:] {
			if a.Name == o.Name || a.Name.HasPrefix(o.Name) || o.Name.HasPrefix(a.Name) {
				return false
			}
		}
	}
	return true
}

// isAbs reports whether Set and SetTree reject name as absolute.
func isAbs(name string) bool {
	return filepath.IsAbs(name) || strings.HasPrefix(name, "/") || strings.HasPrefix(name, `\`)
}

// isCleanName reports whether name is a relative path of names that
// are not empty, "." or "..".
func isCleanName(name string) bool {
	for {
		elem, rest, found := strings.Cut(name, "/")
		if elem == "" || elem == "." || elem == ".." {
			return false
		}
		if !found {
			return true
		}
		name = rest
	}
}

func (b *treeBuilder) addEntry(e Entry) bool {
	name := string(e.Name)
	switch {
	case e.Target != "" && !e.Data.IsZero():
		return false
	case e.IsDir() && (name == "" || name == "."):
		// Set does nothing for them.
		return true
	case isAbs(name):
		return false
	}
	parent, base, ok := b.enter(name)
	if !ok {
		return false
	}
	switch {
	case e.IsDir():
		parent.emptyDirs = append(parent.emptyDirs, base)
	case e.IsSymlink():
		parent.links = append(parent.links, dirSymlink{name: base, target: e.Target})
	default:
		parent.files = append(parent.files, dirFile{name: base, digest: e.Data.Digest(), isExecutable: e.IsExecutable})
	}
	return true
}

func (b *treeBuilder) addSubtree(st TreeEntry) bool {
	parent, base, ok := b.enter(string(st.Name))
	if !ok {
		return false
	}
	parent.dirs = append(parent.dirs, dirDigestChild{name: base, d: st.Digest})
	return true
}

// enter closes the directories that name is not in, opens those on
// the way to it, and returns its directory and its name in it. It
// returns false if name isn't after the previous entry or clean, or if
// a directory on its way is a file, a symlink or a subtree.
func (b *treeBuilder) enter(name string) (*dirLevel, string, bool) {
	if b.prev != "" && name <= b.prev {
		return nil, "", false
	}

	// Find how many currently open directory levels are prefixes of name.
	common := 0
	for common < len(name) && common < len(b.prev) && name[common] == b.prev[common] {
		common++
	}
	n := 1
	for n < len(b.levels) {
		end := b.levels[n].end
		if end > common || end >= len(name) || name[end] != '/' {
			break
		}
		n++
	}
	for len(b.levels) > n {
		if !b.closeLevel() {
			return nil, "", false
		}
	}

	// Open the remaining directory components leading to name's base.
	b.prev = name
	start := b.levels[len(b.levels)-1].end + 1
	for {
		i := strings.IndexByte(name[start:], '/')
		if i < 0 {
			break
		}
		if !b.openLevel(name[start:start+i], start+i) {
			return nil, "", false
		}
		start += i + 1
	}
	base := name[start:]
	if base == "" || base == "." || base == ".." {
		return nil, "", false
	}
	return &b.levels[len(b.levels)-1], base, true
}

// openLevel opens the directory name in the current one, whose path in
// the current entry's name ends at end. It returns false if name is
// not clean, or if it is a file, a symlink or a subtree.
func (b *treeBuilder) openLevel(name string, end int) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	parent := &b.levels[len(b.levels)-1]

	// A file, a symlink or a directory entry named name comes before the
	// entries below it, and after it only names that start with name and
	// a byte before '/'.
	for i := len(parent.files) - 1; i >= 0 && parent.files[i].name >= name; i-- {
		if parent.files[i].name == name {
			return false
		}
	}
	for i := len(parent.links) - 1; i >= 0 && parent.links[i].name >= name; i-- {
		if parent.links[i].name == name {
			return false
		}
	}
	for _, st := range b.subtrees {
		if string(st.Name) == b.prev[:end] {
			return false
		}
	}
	for i := len(parent.emptyDirs) - 1; i >= 0 && parent.emptyDirs[i] >= name; i-- {
		if parent.emptyDirs[i] == name {
			parent.emptyDirs = slices.Delete(parent.emptyDirs, i, i+1)
			break
		}
	}

	if len(b.levels) < cap(b.levels) {
		b.levels = b.levels[:len(b.levels)+1]
	} else {
		b.levels = append(b.levels, dirLevel{})
	}
	l := &b.levels[len(b.levels)-1]
	l.reset()
	l.name, l.end = name, end
	return true
}

// closeLevel closes the current directory, and adds it to its parent.
func (b *treeBuilder) closeLevel() bool {
	l := &b.levels[len(b.levels)-1]
	d, ok := b.digest(l, true)
	if !ok {
		return false
	}
	parent := &b.levels[len(b.levels)-2]
	parent.dirs = append(parent.dirs, dirDigestChild{name: l.name, d: d})
	l.reset()
	b.levels = b.levels[:len(b.levels)-1]
	return true
}

func compareDirDigestChild(a, b dirDigestChild) int {
	return cmp.Compare(a.name, b.name)
}

// digest returns the digest of the directory l, from the cache if
// cached is true. It returns false if l can't be marshaled.
func (b *treeBuilder) digest(l *dirLevel, cached bool) (digest.Digest, bool) {
	if len(l.emptyDirs) > 0 {
		d := b.fn.Empty()
		for _, name := range l.emptyDirs {
			l.dirs = append(l.dirs, dirDigestChild{name: name, d: d})
		}
		clear(l.emptyDirs)
		l.emptyDirs = l.emptyDirs[:0]
	}
	if len(l.files) == 0 && len(l.dirs) == 0 && len(l.links) == 0 {
		return b.fn.Empty(), true
	}

	// Subdirectories are closed in entry-path order, where "a-b/x" comes
	// before "a/x", and emptyDirs are appended after them.
	if !slices.IsSortedFunc(l.dirs, compareDirDigestChild) {
		slices.SortFunc(l.dirs, compareDirDigestChild)
	}
	if !cached {
		return b.marshalDigest(l)
	}

	b.contents = b.encode(b.contents[:0], l)
	if d, ok := b.c.lookup(b.contents); ok {
		return d, true
	}
	d, ok := b.marshalDigest(l)
	if ok {
		b.c.store(b.contents, d)
	}
	return d, ok
}

// encode appends the contents of l to buf, in a form that differs for
// different contents or digest functions.
func (b *treeBuilder) encode(buf []byte, l *dirLevel) []byte {
	buf = binary.AppendUvarint(buf, uint64(b.fn.Value()))
	for _, f := range l.files {
		kind := byte('f')
		if f.isExecutable {
			kind = 'x'
		}
		buf = append(buf, kind)
		buf = appendString(buf, f.name)
		buf = appendDigest(buf, f.digest)
	}
	for _, d := range l.dirs {
		buf = append(buf, 'd')
		buf = appendString(buf, d.name)
		buf = appendDigest(buf, d.d)
	}
	for _, s := range l.links {
		buf = append(buf, 's')
		buf = appendString(buf, s.name)
		buf = appendString(buf, s.target)
	}
	return buf
}

func appendString(buf []byte, s string) []byte {
	buf = binary.AppendUvarint(buf, uint64(len(s)))
	return append(buf, s...)
}

func appendDigest(buf []byte, d digest.Digest) []byte {
	buf = appendString(buf, d.Hash)
	return binary.AppendUvarint(buf, uint64(d.SizeBytes))
}

// validDirectoryUTF8 reports whether every string field that proto.Marshal
// validates in an rpb.Directory is valid UTF-8.
func validDirectoryUTF8(files []dirFile, dirs []dirDigestChild, symlinks []dirSymlink) bool {
	for i := range files {
		if !utf8.ValidString(files[i].name) || !utf8.ValidString(files[i].digest.Hash) {
			return false
		}
	}
	for i := range dirs {
		if !utf8.ValidString(dirs[i].name) || !utf8.ValidString(dirs[i].d.Hash) {
			return false
		}
	}
	for i := range symlinks {
		if !utf8.ValidString(symlinks[i].name) || !utf8.ValidString(symlinks[i].target) {
			return false
		}
	}
	return true
}

// marshalDigest returns the digest of the Directory of l, as buildTree
// builds it. It encodes the Directory directly using appendDirectoryProto
// and returns false where proto.Marshal fails on invalid UTF-8.
func (b *treeBuilder) marshalDigest(l *dirLevel) (digest.Digest, bool) {
	if !validDirectoryUTF8(l.files, l.dirs, l.links) {
		return digest.Digest{}, false
	}
	b.buf = appendDirectoryProto(b.buf[:0], l.files, l.dirs, l.links)
	return b.fn.FromBytes(b.buf), true
}
