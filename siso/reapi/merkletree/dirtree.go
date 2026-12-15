// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package merkletree

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	stdpath "path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/path"
)

var (
	// ErrSymlinkDir indicates a directory contains both a symlink and a
	// subdirectory with the same name, requiring ResolveSymlinkDirs before
	// computing a digest.
	ErrSymlinkDir = errors.New("merkletree: symlink collides with directory")

	// ErrDirTreeFallback indicates an operation cannot be completed safely on
	// a DirNode tree and the caller should fall back to flat MerkleTree.Build.
	ErrDirTreeFallback = errors.New("merkletree: fallback to flat tree")
)

type dirFlags uint8

const (
	dirFlagHasSymlink     dirFlags = 1 << iota // subtree contains at least one symlink
	dirFlagHasSymlinkDir                       // subtree has a name in both symlinks and dirs
	dirFlagExplicitDir                         // explicitly added as a directory entry
	dirFlagHasExplicitDir                      // this node or any descendant has dirFlagExplicitDir
	dirFlagEphemeral                           // step-local node; skip digest caching
)

const dirChildPropagateFlags = dirFlagHasSymlink | dirFlagHasSymlinkDir | dirFlagHasExplicitDir

type dirFile struct {
	name         string
	digest       digest.Digest
	isExecutable bool
}

type dirSymlink struct {
	name   string
	target string
}

type dirChild struct {
	name string
	node *DirNode
}

type dirDigestChild struct {
	name string
	d    digest.Digest
}

type namedEntry interface{ entryName() string }

func (f dirFile) entryName() string    { return f.name }
func (s dirSymlink) entryName() string { return s.name }
func (c dirChild) entryName() string   { return c.name }

// DirNode is an immutable, persistent directory node for REAPI input trees.
//
// Files, symlinks, and child directories are sorted strictly ascending by name
// without duplicates; file names are disjoint from symlink and directory names.
// A name may appear in both symlinks and dirs prior to ResolveSymlinkDirs. The
// REAPI Directory digest is computed lazily on first Digest call via direct
// proto3 wire encoding and cached for concurrent reads.
type DirNode struct {
	files    []dirFile
	symlinks []dirSymlink
	dirs     []dirChild

	digest     digest.Digest
	digestFn   digest.Function
	digestOnce sync.Once
	leafCount  int32
	digestDone atomic.Bool // release-acquire flag for non-computing reads in Digest and sameCachedDigest
	flags      dirFlags
}

var (
	emptyDirNode         = &DirNode{}
	emptyExplicitDirNode = &DirNode{flags: dirFlagExplicitDir | dirFlagHasExplicitDir}
)

// IsEmpty reports whether n has no files, symlinks, or subdirectories.
func (n *DirNode) IsEmpty() bool {
	return n == nil || (len(n.files) == 0 && len(n.symlinks) == 0 && len(n.dirs) == 0)
}

// LeafCount returns the number of distinct files and symlinks in n and its
// descendants.
func (n *DirNode) LeafCount() int {
	if n == nil {
		return 0
	}
	return int(n.leafCount)
}

// DirectLeafCount returns the number of direct files and symlinks in n.
func (n *DirNode) DirectLeafCount() int {
	if n == nil {
		return 0
	}
	return len(n.files) + len(n.symlinks)
}

// NumDirs returns the number of direct child directories in n.
func (n *DirNode) NumDirs() int {
	if n == nil {
		return 0
	}
	return len(n.dirs)
}

// Dir returns n's i-th direct child directory in ascending name order.
func (n *DirNode) Dir(i int) (string, *DirNode) {
	return n.dirs[i].name, n.dirs[i].node
}

// HasSymlink reports whether n or any descendant contains a symlink.
func (n *DirNode) HasSymlink() bool { return n != nil && n.flags&dirFlagHasSymlink != 0 }

func (n *DirNode) hasSymlinkDir() bool { return n != nil && n.flags&dirFlagHasSymlinkDir != 0 }

func (n *DirNode) isExplicitDir() bool { return n != nil && n.flags&dirFlagExplicitDir != 0 }

// HasSymlinkAtOrAbove reports whether any component along clean local path p
// (including p itself) is a symlink in n.
func (n *DirNode) HasSymlinkAtOrAbove(p path.Path) bool {
	if !n.HasSymlink() || p == "" || p == "." {
		return false
	}
	for cur, rest := n, string(p); ; {
		name, next, more := strings.Cut(rest, "/")
		if findByName(cur.symlinks, name) >= 0 {
			return true
		}
		if !more {
			return false
		}
		idx := findByName(cur.dirs, name)
		if idx < 0 || !cur.dirs[idx].node.HasSymlink() {
			return false
		}
		cur, rest = cur.dirs[idx].node, next
	}
}

// HasPath reports whether clean local path p exists in n as a file, symlink,
// or directory.
func (n *DirNode) HasPath(p path.Path) bool {
	if n == nil || p == "" || p == "." {
		return !n.IsEmpty()
	}
	for cur, rest := n, string(p); ; {
		name, next, more := strings.Cut(rest, "/")
		if !more {
			return findByName(cur.dirs, name) >= 0 || findByName(cur.files, name) >= 0 || findByName(cur.symlinks, name) >= 0
		}
		idx := findByName(cur.dirs, name)
		if idx < 0 {
			return false
		}
		cur, rest = cur.dirs[idx].node, next
	}
}

var dirWireBufPool = sync.Pool{
	New: func() any { b := make([]byte, 0, 4096); return &b },
}

// Digest returns the REAPI Directory digest of n for fn, or ErrSymlinkDir if n
// has an unresolved symlink-directory collision.
func (n *DirNode) Digest(fn digest.Function) (digest.Digest, error) {
	if n.hasSymlinkDir() {
		return digest.Digest{}, ErrSymlinkDir
	}
	if n.IsEmpty() {
		return fn.Empty(), nil
	}
	if n.flags&dirFlagEphemeral == 0 && n.digestDone.Load() && n.digestFn == fn {
		return n.digest, nil
	}
	bp := dirWireBufPool.Get().(*[]byte)
	defer func() {
		if cap(*bp) <= maxPooledBuf {
			*bp = (*bp)[:0]
			dirWireBufPool.Put(bp)
		}
	}()
	return n.digestWithBuf(fn, bp), nil
}

func (n *DirNode) digestWithBuf(fn digest.Function, bp *[]byte) digest.Digest {
	if n.IsEmpty() {
		return fn.Empty()
	}
	if n.flags&dirFlagEphemeral != 0 {
		return n.computeDigest(fn, bp)
	}
	n.digestOnce.Do(func() {
		n.digestFn = fn
		n.digest = n.computeDigest(fn, bp)
		n.digestDone.Store(true)
	})
	if n.digestFn == fn {
		return n.digest
	}
	return n.computeDigest(fn, bp)
}

func sameCachedDigest(a, b *DirNode) bool {
	return (a.flags|b.flags)&(dirFlagHasSymlinkDir|dirFlagHasExplicitDir) == 0 &&
		a.digestDone.Load() && b.digestDone.Load() &&
		a.digestFn == b.digestFn && a.digest == b.digest
}

func (n *DirNode) computeDigest(fn digest.Function, bp *[]byte) digest.Digest {
	var stackBuf [16]dirDigestChild
	var children []dirDigestChild
	if len(n.dirs) > 0 {
		if len(n.dirs) <= len(stackBuf) {
			children = stackBuf[:0]
		} else {
			children = make([]dirDigestChild, 0, len(n.dirs))
		}
		for _, c := range n.dirs {
			children = append(children, dirDigestChild{name: c.name, d: c.node.digestWithBuf(fn, bp)})
		}
	}
	*bp = appendDirectoryProto((*bp)[:0], n.files, children, n.symlinks)
	return fn.FromBytes(*bp)
}

func appendMsgHdr(b []byte, num protowire.Number, sz int) []byte {
	return protowire.AppendVarint(protowire.AppendTag(b, num, protowire.BytesType), uint64(sz))
}

// appendDirectoryProto encodes an rpb.Directory in canonical proto3 wire
// format: field 1 FileNode, field 2 DirectoryNode, field 3 SymlinkNode.
func appendDirectoryProto(b []byte, files []dirFile, dirs []dirDigestChild, symlinks []dirSymlink) []byte {
	for i := range files {
		f := &files[i]
		sz := sizeStr(f.name) + sizeDigestField(f.digest)
		if f.isExecutable {
			sz += 2
		}
		b = appendDigestField(appendStr(appendMsgHdr(b, 1, sz), 1, f.name), 2, f.digest)
		if f.isExecutable {
			b = protowire.AppendVarint(protowire.AppendTag(b, 4, protowire.VarintType), 1)
		}
	}
	for i := range dirs {
		c := &dirs[i]
		b = appendDigestField(appendStr(appendMsgHdr(b, 2, sizeStr(c.name)+sizeDigestField(c.d)), 1, c.name), 2, c.d)
	}
	for i := range symlinks {
		s := &symlinks[i]
		b = appendStr(appendStr(appendMsgHdr(b, 3, sizeStr(s.name)+sizeStr(s.target)), 1, s.name), 2, s.target)
	}
	return b
}

func sizeStr(s string) int {
	if s == "" {
		return 0
	}
	return 1 + protowire.SizeBytes(len(s))
}

func appendStr(b []byte, num protowire.Number, s string) []byte {
	if s == "" {
		return b
	}
	return protowire.AppendString(protowire.AppendTag(b, num, protowire.BytesType), s)
}

func sizeDigest(d digest.Digest) int {
	n := sizeStr(d.Hash)
	if d.SizeBytes != 0 {
		n += 1 + protowire.SizeVarint(uint64(d.SizeBytes))
	}
	return n
}

func sizeDigestField(d digest.Digest) int {
	if d.IsZero() {
		return 0
	}
	return 1 + protowire.SizeBytes(sizeDigest(d))
}

func appendDigestField(b []byte, num protowire.Number, d digest.Digest) []byte {
	if d.IsZero() {
		return b
	}
	b = appendStr(appendMsgHdr(b, num, sizeDigest(d)), 1, d.Hash)
	if d.SizeBytes != 0 {
		b = protowire.AppendVarint(protowire.AppendTag(b, 2, protowire.VarintType), uint64(d.SizeBytes))
	}
	return b
}

// BuildDirNode builds an immutable persistent DirNode from entries.
func BuildDirNode(entries []Entry) (*DirNode, error) { return buildDirNode(entries, false) }

// BuildEphemeralDirNode builds a step-local DirNode that skips digest caching.
func BuildEphemeralDirNode(entries []Entry) (*DirNode, error) { return buildDirNode(entries, true) }

type dirBuilderChild struct {
	name string
	b    *dirBuilder
}

type dirBuilder struct {
	files    []dirFile
	symlinks []dirSymlink
	dirs     []dirBuilderChild
	dirMap   map[string]*dirBuilder
	explicit bool
}

func (b *dirBuilder) getOrAddDir(name string) *dirBuilder {
	if b.dirMap != nil {
		if c, ok := b.dirMap[name]; ok {
			return c
		}
	} else {
		for i := range b.dirs {
			if b.dirs[i].name == name {
				return b.dirs[i].b
			}
		}
	}
	c := &dirBuilder{}
	b.dirs = append(b.dirs, dirBuilderChild{name: name, b: c})
	if b.dirMap != nil {
		b.dirMap[name] = c
	} else if len(b.dirs) > 8 {
		b.dirMap = make(map[string]*dirBuilder, len(b.dirs)*2)
		for _, ch := range b.dirs {
			b.dirMap[ch.name] = ch.b
		}
	}
	return c
}

func buildDirNode(entries []Entry, ephemeral bool) (*DirNode, error) {
	if len(entries) == 0 {
		return emptyDirNode, nil
	}
	root := &dirBuilder{}
	var lastDirPath string
	var lastDir *dirBuilder
	var stack []*dirBuilder
	for i := range entries {
		entry := &entries[i]
		fname := string(entry.Name)
		if entry.Target != "" && !entry.Data.IsZero() {
			return nil, fmt.Errorf("set %s: %w", fname, ErrAmbigFileSymlink)
		}
		if !utf8.ValidString(fname) || (entry.Target != "" && !utf8.ValidString(entry.Target)) {
			return nil, fmt.Errorf("set %q: invalid UTF-8: %w", fname, ErrBadPath)
		}
		if filepath.IsAbs(fname) || strings.HasPrefix(fname, "/") || strings.HasPrefix(fname, `\`) {
			return nil, fmt.Errorf("set %s: %w", fname, ErrAbsPath)
		}
		if fname == "" && entry.Data.IsZero() {
			continue
		}
		cur, curPath, rest := root, "", fname
		dotdot := strings.Contains(fname, "..")
		if ln := len(lastDirPath); lastDir != nil && !dotdot && ln > 0 && len(fname) > ln && fname[ln] == '/' && fname[:ln] == lastDirPath {
			cur, curPath, rest = lastDir, lastDirPath, fname[ln+1:]
		}
		stack = stack[:0]
		for {
			name, next, found := strings.Cut(rest, "/")
			rest = next
			if found {
				if name == "" || name == "." {
					continue
				}
				if name == ".." {
					if len(stack) == 0 {
						return nil, fmt.Errorf("set %s: outside of workspace: %w", fname, ErrBadPath)
					}
					cur.explicit = true
					cur, stack, curPath = stack[len(stack)-1], stack[:len(stack)-1], ""
					continue
				}
				if dotdot {
					stack = append(stack, cur)
				} else {
					curPath = pathJoin(curPath, name)
				}
				cur = cur.getOrAddDir(name)
				continue
			}
			if entry.Data.IsZero() {
				switch name {
				case "":
					return nil, fmt.Errorf("set %s: empty path element: %w", fname, ErrBadPath)
				case ".":
					if cur != root {
						cur.explicit = true
					}
					goto nextEntry
				case "..":
					if len(stack) == 0 {
						return nil, fmt.Errorf("set %s: outside of workspace: %w", fname, ErrBadPath)
					}
					cur.explicit = true
					goto nextEntry
				}
			} else if name == "." || name == ".." {
				return nil, fmt.Errorf("set %s: unexpected %s: %w", fname, name, ErrBadPath)
			}
			if !dotdot && curPath != "" {
				lastDirPath, lastDir = curPath, cur
			}
			switch {
			case !entry.Data.IsZero():
				cur.files = append(cur.files, dirFile{name: name, digest: entry.Data.Digest(), isExecutable: entry.IsExecutable})
			case entry.IsSymlink():
				cur.symlinks = append(cur.symlinks, dirSymlink{name: name, target: entry.Target})
			default:
				cur.getOrAddDir(name).explicit = true
			}
			break
		}
	nextEntry:
	}
	return root.finalize("", ephemeral)
}

func sortAndDedup[T interface {
	comparable
	namedEntry
}](dirname, kind string, s []T) ([]T, error) {
	if len(s) <= 1 {
		return slices.Clip(s), nil
	}
	slices.SortFunc(s, func(a, b T) int { return cmp.Compare(a.entryName(), b.entryName()) })
	out := s[:1]
	for _, v := range s[1:] {
		if prev := out[len(out)-1]; v.entryName() == prev.entryName() {
			if v != prev {
				return nil, fmt.Errorf("duplicate %s %s in %s: %v != %v", kind, v.entryName(), dirname, v, prev)
			}
			continue
		}
		out = append(out, v)
	}
	return slices.Clip(out), nil
}

func (b *dirBuilder) finalize(dirname string, ephemeral bool) (*DirNode, error) {
	files, err := sortAndDedup(dirname, "file", b.files)
	if err != nil {
		return nil, err
	}
	symlinks, err := sortAndDedup(dirname, "symlink", b.symlinks)
	if err != nil {
		return nil, err
	}
	var dirs []dirChild
	if len(b.dirs) > 0 {
		if len(b.dirs) > 1 {
			slices.SortFunc(b.dirs, func(a, b dirBuilderChild) int { return cmp.Compare(a.name, b.name) })
		}
		dirs = make([]dirChild, len(b.dirs))
		for i, ch := range b.dirs {
			childNode, err := ch.b.finalize(pathJoin(dirname, ch.name), ephemeral)
			if err != nil {
				return nil, err
			}
			dirs[i] = dirChild{name: ch.name, node: childNode}
		}
	}
	var flags dirFlags
	if b.explicit {
		flags |= dirFlagExplicitDir
	}
	if ephemeral {
		flags |= dirFlagEphemeral
	}
	return newDirNode(dirname, files, symlinks, dirs, flags)
}

func newDirNode(dirname string, files []dirFile, symlinks []dirSymlink, dirs []dirChild, baseFlags dirFlags) (*DirNode, error) {
	if name, ok := sortedOverlap(files, symlinks); ok {
		return nil, fmt.Errorf("conflicting file and symlink %s in %s", name, dirname)
	}
	if name, ok := sortedOverlap(files, dirs); ok {
		return nil, fmt.Errorf("conflicting file and dir %s in %s", name, dirname)
	}
	flags := baseFlags
	if flags&dirFlagExplicitDir != 0 {
		flags |= dirFlagHasExplicitDir
	}
	if len(symlinks) > 0 {
		flags |= dirFlagHasSymlink
	}
	leaves := len(files) + len(symlinks)
	for i := range dirs {
		flags |= dirs[i].node.flags & dirChildPropagateFlags
		leaves += int(dirs[i].node.leafCount)
	}
	if _, ok := sortedOverlap(symlinks, dirs); ok {
		flags |= dirFlagHasSymlinkDir
	}
	if len(files) == 0 && len(symlinks) == 0 && len(dirs) == 0 {
		if flags&dirFlagExplicitDir != 0 {
			return emptyExplicitDirNode, nil
		}
		return emptyDirNode, nil
	}
	return &DirNode{files: files, symlinks: symlinks, dirs: dirs, leafCount: int32(min(leaves, math.MaxInt32)), flags: flags}, nil
}

func sortedOverlap[A, B namedEntry](a []A, b []B) (string, bool) {
	for i, j := 0, 0; i < len(a) && j < len(b); {
		na, nb := a[i].entryName(), b[j].entryName()
		switch cmp.Compare(na, nb) {
		case -1:
			i++
		case 1:
			j++
		default:
			return na, true
		}
	}
	return "", false
}

func nextMerged[T namedEntry](lists [][]T, pos []int, buf []T) (string, []T, bool) {
	var minName string
	found := false
	for i, l := range lists {
		if pos[i] < len(l) {
			if name := l[pos[i]].entryName(); !found || name < minName {
				minName, found = name, true
			}
		}
	}
	if !found {
		return "", nil, false
	}
	items := buf[:0]
	for i, l := range lists {
		if pos[i] < len(l) && l[pos[i]].entryName() == minName {
			items = append(items, l[pos[i]])
			pos[i]++
		}
	}
	return minName, items, true
}

func mergePos(n int, buf *[32]int) []int {
	if n <= len(buf) {
		return buf[:n]
	}
	return make([]int, n)
}

func mergeNodeField[T interface {
	comparable
	namedEntry
}](dirname, kind string, nodes []*DirNode, field func(*DirNode) []T) ([]T, error) {
	var stack [8][]T
	lists, total := stack[:0], 0
	for _, n := range nodes {
		if s := field(n); len(s) > 0 {
			lists = append(lists, s)
			total += len(s)
		}
	}
	if len(lists) == 0 {
		return nil, nil
	}
	if len(lists) == 1 {
		return lists[0], nil
	}
	out := make([]T, 0, total)
	if len(lists) == 2 {
		a, b := lists[0], lists[1]
		i, j := 0, 0
		for i < len(a) && j < len(b) {
			switch na, nb := a[i].entryName(), b[j].entryName(); cmp.Compare(na, nb) {
			case -1:
				out, i = append(out, a[i]), i+1
			case 1:
				out, j = append(out, b[j]), j+1
			default:
				if a[i] != b[j] {
					return nil, fmt.Errorf("duplicate %s %s in %s: %v != %v", kind, na, dirname, a[i], b[j])
				}
				out, i, j = append(out, a[i]), i+1, j+1
			}
		}
		return slices.Clip(append(append(out, a[i:]...), b[j:]...)), nil
	}
	var posBuf [32]int
	pos := mergePos(len(lists), &posBuf)
	var itemBuf [16]T
	for {
		name, items, ok := nextMerged(lists, pos, itemBuf[:])
		if !ok {
			return slices.Clip(out), nil
		}
		for _, v := range items[1:] {
			if v != items[0] {
				return nil, fmt.Errorf("duplicate %s %s in %s: %v != %v", kind, name, dirname, v, items[0])
			}
		}
		out = append(out, items[0])
	}
}

func nodeFiles(n *DirNode) []dirFile       { return n.files }
func nodeSymlinks(n *DirNode) []dirSymlink { return n.symlinks }

// MergeDirNodes structurally merges persistent nodes into a persistent
// immutable DirNode. Unmodified subtrees and single-source children are shared
// by pointer in O(1); inputs should be persistent (from BuildDirNode or
// MergeDirNodes) so shared subtrees cache digests.
func MergeDirNodes(nodes ...*DirNode) (*DirNode, error) { return mergeDirNodes("", nodes, false) }

// MergeEphemeralDirNodes is like MergeDirNodes, marking newly allocated merged
// ancestor nodes ephemeral so Digest skips digest caching on throwaway steps.
func MergeEphemeralDirNodes(nodes ...*DirNode) (*DirNode, error) {
	return mergeDirNodes("", nodes, true)
}

func mergeDirNodes(dirname string, nodes []*DirNode, ephemeral bool) (*DirNode, error) {
	var stackBuf [8]*DirNode
	uniq, explicit := stackBuf[:0], false
	for _, n := range nodes {
		if n == nil {
			continue
		}
		if n.isExplicitDir() {
			explicit = true
		}
		if !n.IsEmpty() && !slices.Contains(uniq, n) {
			uniq = append(uniq, n)
		}
	}
	switch len(uniq) {
	case 0:
		if explicit {
			return emptyExplicitDirNode, nil
		}
		return emptyDirNode, nil
	case 1:
		return withExplicit(uniq[0], explicit, ephemeral), nil
	default:
		if uniq[0].flags&(dirFlagHasSymlinkDir|dirFlagHasExplicitDir) == 0 && uniq[0].digestDone.Load() &&
			!slices.ContainsFunc(uniq[1:], func(u *DirNode) bool { return !sameCachedDigest(uniq[0], u) }) {
			return withExplicit(uniq[0], explicit, ephemeral), nil
		}
	}
	files, err := mergeNodeField(dirname, "file", uniq, nodeFiles)
	if err != nil {
		return nil, err
	}
	symlinks, err := mergeNodeField(dirname, "symlink", uniq, nodeSymlinks)
	if err != nil {
		return nil, err
	}
	dirs, err := mergeNodeDirs(dirname, uniq, ephemeral)
	if err != nil {
		return nil, err
	}
	var baseFlags dirFlags
	if explicit {
		baseFlags |= dirFlagExplicitDir
	}
	if ephemeral {
		baseFlags |= dirFlagEphemeral
	}
	return newDirNode(dirname, files, symlinks, dirs, baseFlags)
}

func withExplicit(u *DirNode, explicit, ephemeral bool) *DirNode {
	if !explicit || u.isExplicitDir() {
		return u
	}
	flags := (u.flags &^ dirFlagEphemeral) | dirFlagExplicitDir | dirFlagHasExplicitDir
	if ephemeral {
		flags |= dirFlagEphemeral
	}
	return &DirNode{files: u.files, symlinks: u.symlinks, dirs: u.dirs, leafCount: u.leafCount, flags: flags}
}

func mergeNodeDirs(dirname string, nodes []*DirNode, ephemeral bool) ([]dirChild, error) {
	var listBuf [8][]dirChild
	lists, total := listBuf[:0], 0
	for _, n := range nodes {
		if len(n.dirs) > 0 {
			lists = append(lists, n.dirs)
			total += len(n.dirs)
		}
	}
	if len(lists) == 0 {
		return nil, nil
	}
	if len(lists) == 1 {
		return lists[0], nil
	}
	out := make([]dirChild, 0, total)
	var posBuf [32]int
	pos := mergePos(len(lists), &posBuf)
	var itemBuf [16]dirChild
	var childBuf [16]*DirNode
	for {
		name, items, ok := nextMerged(lists, pos, itemBuf[:])
		if !ok {
			return slices.Clip(out), nil
		}
		merged := items[0].node
		if len(items) > 1 {
			children := childBuf[:0]
			for _, it := range items {
				children = append(children, it.node)
			}
			var err error
			if merged, err = mergeDirNodes(pathJoin(dirname, name), children, ephemeral); err != nil {
				return nil, err
			}
		}
		out = append(out, dirChild{name: name, node: merged})
	}
}

type symlinkDirCollision struct {
	parts     []string
	targetDir string
	child     *DirNode
}

// ResolveSymlinkDirs relocates directory subtrees that sit under a symlink
// with the same name into the symlink's target directory, matching
// MerkleTree.Build's resolveSymlinkDir for single-pass acyclic cases.
// Returns root unchanged in O(1) when no collision exists, or
// ErrDirTreeFallback on escaping targets, cycles, explicit-dir collisions,
// relocated subtrees containing symlinks, or chained collisions.
func ResolveSymlinkDirs(root *DirNode) (*DirNode, error) {
	if !root.hasSymlinkDir() {
		return root, nil
	}
	var collisions []symlinkDirCollision
	if err := collectSymlinkDirCollisions(root, nil, &collisions); err != nil {
		return nil, err
	}
	ephemeral := root.flags & dirFlagEphemeral
	cur := root
	for _, col := range collisions {
		cur = detachDir(cur, col.parts, ephemeral)
	}
	for _, col := range collisions {
		var err error
		if cur, err = mountDir(cur, strings.Split(col.targetDir, "/"), col.child, ephemeral); err != nil {
			return nil, err
		}
	}
	if cur.hasSymlinkDir() {
		return nil, ErrDirTreeFallback
	}
	return cur, nil
}

func collectSymlinkDirCollisions(n *DirNode, dirParts []string, out *[]symlinkDirCollision) error {
	if !n.hasSymlinkDir() {
		return nil
	}
	dirStr := strings.Join(dirParts, "/")
	for _, s := range n.symlinks {
		j := findByName(n.dirs, s.name)
		if j < 0 {
			continue
		}
		child := n.dirs[j].node
		linkPath := pathJoin(dirStr, s.name)
		if child.isExplicitDir() || child.HasSymlink() || s.target == "" ||
			strings.HasPrefix(s.target, "/") || strings.Contains(s.target, `\`) ||
			strings.IndexByte(s.target, 0) >= 0 || strings.IndexByte(linkPath, 0) >= 0 ||
			filepath.VolumeName(s.target) != "" || hasWindowsDrivePrefix(s.target) || filepath.IsAbs(s.target) ||
			hasNonLeadingDotDot(s.target) ||
			strings.Contains(linkPath, `\`) || filepath.VolumeName(linkPath) != "" || hasWindowsDrivePrefix(linkPath) {
			return ErrDirTreeFallback
		}
		targetDir := stdpath.Clean(pathJoin(dirStr, s.target))
		if targetDir == "." || targetDir == "" || strings.HasPrefix(targetDir, "..") || strings.HasPrefix(targetDir, "/") ||
			filepath.VolumeName(targetDir) != "" || hasWindowsDrivePrefix(targetDir) ||
			path.Path(targetDir).HasPrefix(path.Path(linkPath)) || path.Path(linkPath).HasPrefix(path.Path(targetDir)) {
			return ErrDirTreeFallback
		}
		*out = append(*out, symlinkDirCollision{
			parts:     append(slices.Clone(dirParts), s.name),
			targetDir: targetDir,
			child:     child,
		})
	}
	for _, c := range n.dirs {
		if c.node.hasSymlinkDir() && findByName(n.symlinks, c.name) < 0 {
			if err := collectSymlinkDirCollisions(c.node, append(dirParts, c.name), out); err != nil {
				return err
			}
		}
	}
	return nil
}

func hasWindowsDrivePrefix(p string) bool {
	return len(p) >= 2 && p[1] == ':' && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z'))
}

func hasNonLeadingDotDot(target string) bool {
	seenNonDotDot := false
	for seg := range strings.SplitSeq(target, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if seenNonDotDot {
				return true
			}
			continue
		}
		seenNonDotDot = true
	}
	return false
}

func detachDir(n *DirNode, parts []string, ephemeral dirFlags) *DirNode {
	idx := findByName(n.dirs, parts[0])
	if idx < 0 {
		return n
	}
	var newDirs []dirChild
	if len(parts) == 1 {
		newDirs = deleteAt(n.dirs, idx)
	} else {
		newDirs = slices.Clone(n.dirs)
		newDirs[idx].node = detachDir(n.dirs[idx].node, parts[1:], ephemeral)
	}
	res, _ := newDirNode("", n.files, n.symlinks, newDirs, (n.flags&dirFlagExplicitDir)|ephemeral)
	return res
}

func mountDir(n *DirNode, parts []string, sub *DirNode, ephemeral dirFlags) (*DirNode, error) {
	if len(parts) == 0 {
		return mergeDirNodes("", []*DirNode{n, sub}, ephemeral != 0)
	}
	name := parts[0]
	i, ok := slices.BinarySearchFunc(n.dirs, name, func(c dirChild, target string) int { return cmp.Compare(c.name, target) })
	child := sub
	if ok {
		var err error
		if child, err = mountDir(n.dirs[i].node, parts[1:], sub, ephemeral); err != nil {
			return nil, err
		}
	} else {
		for _, part := range slices.Backward(parts[1:]) {
			child = &DirNode{
				dirs:      []dirChild{{name: part, node: child}},
				leafCount: child.leafCount,
				flags:     (child.flags & dirChildPropagateFlags) | ephemeral,
			}
		}
	}
	dirs := slices.Clone(n.dirs)
	if ok {
		dirs[i].node = child
	} else {
		dirs = slices.Insert(dirs, i, dirChild{name: name, node: child})
	}
	return newDirNode("", n.files, n.symlinks, dirs, (n.flags&dirFlagExplicitDir)|ephemeral)
}

func findByName[T namedEntry](s []T, name string) int {
	i, ok := slices.BinarySearchFunc(s, name, func(v T, target string) int {
		return cmp.Compare(v.entryName(), target)
	})
	if !ok {
		return -1
	}
	return i
}

func deleteAt[T any](s []T, idx int) []T {
	if len(s) == 1 {
		return nil
	}
	return slices.Concat(s[:idx], s[idx+1:])
}
