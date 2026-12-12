// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package reapi

import (
	"fmt"
	"sync"
	"sync/atomic"
	"unicode/utf8"
	"unsafe"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/sync/clockcache"
)

// Dir is a read-only REAPI Directory without node properties. The
// strings that its methods return point into a byte slice of the Dir,
// so keeping any of them keeps all of the Dir's bytes alive.
type Dir struct {
	buf []byte
	// nodes are the files, then the directories, then the symlinks,
	// each in Directory order.
	nodes []dirNode
	// childDirs lazily caches the clockcache.Handles of child
	// directories, indexed by subdirectory index, so that hits skip the
	// walkdirCache lookup.
	childDirs atomic.Pointer[childDirLinks]
	nfiles    int32
	ndirs     int32
}

// strRef refers to buf[off:off+n] of a Dir.
type strRef struct {
	off, n uint32
}

type dirNode struct {
	name strRef
	// hash is the digest hash of a file or directory, or the target of
	// a symlink.
	hash strRef
	size int64
	// nameHash is path.HashName(name), precomputed once when Dir is built.
	nameHash uint32
	// isExecutable is for a file.
	isExecutable bool
}

func (d *Dir) str(r strRef) string {
	if r.n == 0 {
		return ""
	}
	return unsafe.String(&d.buf[r.off], int(r.n))
}

// NumFiles returns the number of files.
func (d *Dir) NumFiles() int { return int(d.nfiles) }

// NumDirectories returns the number of directories.
func (d *Dir) NumDirectories() int { return int(d.ndirs) }

// NumSymlinks returns the number of symlinks.
func (d *Dir) NumSymlinks() int { return len(d.nodes) - int(d.nfiles) - int(d.ndirs) }

// IsEmpty reports whether d has no nodes.
func (d *Dir) IsEmpty() bool { return len(d.nodes) == 0 }

// File returns the i-th file.
func (d *Dir) File(i int) (name string, dg digest.Digest, isExecutable bool) {
	if i < 0 || i >= int(d.nfiles) {
		panic(fmt.Sprintf("reapi: file %d of %d", i, d.nfiles))
	}
	n := &d.nodes[i]
	return d.str(n.name), digest.Digest{Hash: d.str(n.hash), SizeBytes: n.size}, n.isExecutable
}

// FileWithHash returns the i-th file along with its precomputed path.HashName(name).
func (d *Dir) FileWithHash(i int) (name string, nameHash uint32, dg digest.Digest, isExecutable bool) {
	if i < 0 || i >= int(d.nfiles) {
		panic(fmt.Sprintf("reapi: file %d of %d", i, d.nfiles))
	}
	n := &d.nodes[i]
	return d.str(n.name), n.nameHash, digest.Digest{Hash: d.str(n.hash), SizeBytes: n.size}, n.isExecutable
}

// Directory returns the i-th directory.
func (d *Dir) Directory(i int) (name string, dg digest.Digest) {
	if i < 0 || i >= int(d.ndirs) {
		panic(fmt.Sprintf("reapi: directory %d of %d", i, d.ndirs))
	}
	n := &d.nodes[int(d.nfiles)+i]
	return d.str(n.name), digest.Digest{Hash: d.str(n.hash), SizeBytes: n.size}
}

// DirectoryWithHash returns the i-th directory along with its precomputed path.HashName(name).
func (d *Dir) DirectoryWithHash(i int) (name string, nameHash uint32, dg digest.Digest) {
	if i < 0 || i >= int(d.ndirs) {
		panic(fmt.Sprintf("reapi: directory %d of %d", i, d.ndirs))
	}
	n := &d.nodes[int(d.nfiles)+i]
	return d.str(n.name), n.nameHash, digest.Digest{Hash: d.str(n.hash), SizeBytes: n.size}
}

type childDirLinks struct {
	ptrs []atomic.Pointer[clockcache.Handle[Dir]]
}

func (d *Dir) loadChildDir(i int) *Dir {
	if i < 0 || i >= int(d.ndirs) {
		return nil
	}
	links := d.childDirs.Load()
	if links == nil {
		return nil
	}
	h := links.ptrs[i].Load()
	if h == nil {
		return nil
	}
	child, ok := h.Load()
	if !ok {
		links.ptrs[i].CompareAndSwap(h, nil)
		return nil
	}
	return child
}

func (d *Dir) storeChildDir(i int, h *clockcache.Handle[Dir]) {
	if i < 0 || i >= int(d.ndirs) || h == nil || h.Evicted() {
		return
	}
	links := d.childDirs.Load()
	if links == nil {
		nl := &childDirLinks{
			ptrs: make([]atomic.Pointer[clockcache.Handle[Dir]], d.ndirs),
		}
		if d.childDirs.CompareAndSwap(nil, nl) {
			links = nl
		} else {
			links = d.childDirs.Load()
		}
	}
	if links.ptrs[i].Load() != h {
		links.ptrs[i].Store(h)
	}
}

// Symlink returns the i-th symlink.
func (d *Dir) Symlink(i int) (name, target string) {
	if i < 0 || i >= d.NumSymlinks() {
		panic(fmt.Sprintf("reapi: symlink %d of %d", i, d.NumSymlinks()))
	}
	n := &d.nodes[int(d.nfiles+d.ndirs)+i]
	return d.str(n.name), d.str(n.hash)
}

// SymlinkWithHash returns the i-th symlink along with its precomputed path.HashName(name).
func (d *Dir) SymlinkWithHash(i int) (name string, nameHash uint32, target string) {
	if i < 0 || i >= d.NumSymlinks() {
		panic(fmt.Sprintf("reapi: symlink %d of %d", i, d.NumSymlinks()))
	}
	n := &d.nodes[int(d.nfiles+d.ndirs)+i]
	return d.str(n.name), n.nameHash, d.str(n.hash)
}

// Proto returns d as an *rpb.Directory.
func (d *Dir) Proto() *rpb.Directory {
	dir := &rpb.Directory{}
	for i := range d.NumFiles() {
		name, dg, isExecutable := d.File(i)
		dir.Files = append(dir.Files, &rpb.FileNode{Name: name, Digest: dg.Proto(), IsExecutable: isExecutable})
	}
	for i := range d.NumDirectories() {
		name, dg := d.Directory(i)
		dir.Directories = append(dir.Directories, &rpb.DirectoryNode{Name: name, Digest: dg.Proto()})
	}
	for i := range d.NumSymlinks() {
		name, target := d.Symlink(i)
		dir.Symlinks = append(dir.Symlinks, &rpb.SymlinkNode{Name: name, Target: target})
	}
	return dir
}

// String returns the text form of d's Directory, for logging.
func (d *Dir) String() string {
	return fmt.Sprint(d.Proto())
}

// Bytes returns an estimate of the heap that d takes, including the lazy
// childDirs link table when d has subdirectories.
func (d *Dir) Bytes() int64 {
	n := 64 + int64(cap(d.buf)) + int64(cap(d.nodes))*int64(unsafe.Sizeof(dirNode{}))
	if d.ndirs > 0 {
		// childDirLinks header (24) + ptrs slice (8 bytes per child).
		n += 24 + int64(d.ndirs)*8
	}
	return n
}

// dirBuilder builds a Dir.
type dirBuilder struct {
	buf      []byte
	files    []dirNode
	dirs     []dirNode
	symlinks []dirNode
}

func (b *dirBuilder) add(s string) strRef {
	r := strRef{off: uint32(len(b.buf)), n: uint32(len(s))}
	b.buf = append(b.buf, s...)
	return r
}

func (b *dirBuilder) addBytes(s []byte) strRef {
	r := strRef{off: uint32(len(b.buf)), n: uint32(len(s))}
	b.buf = append(b.buf, s...)
	return r
}

// dir returns the Dir in two exactly sized pointer-free allocations.
func (b *dirBuilder) dir() *Dir {
	d := &Dir{
		nfiles: int32(len(b.files)),
		ndirs:  int32(len(b.dirs)),
	}
	if len(b.buf) > 0 {
		d.buf = make([]byte, len(b.buf))
		copy(d.buf, b.buf)
	}
	if n := len(b.files) + len(b.dirs) + len(b.symlinks); n > 0 {
		d.nodes = make([]dirNode, 0, n)
		d.nodes = append(d.nodes, b.files...)
		d.nodes = append(d.nodes, b.dirs...)
		d.nodes = append(d.nodes, b.symlinks...)
	}
	return d
}

// NewDir returns dir as a Dir.
func NewDir(dir *rpb.Directory) *Dir {
	var b dirBuilder
	for _, f := range dir.GetFiles() {
		name := f.GetName()
		b.files = append(b.files, dirNode{
			name:         b.add(name),
			hash:         b.add(f.GetDigest().GetHash()),
			size:         f.GetDigest().GetSizeBytes(),
			nameHash:     path.HashName(name),
			isExecutable: f.GetIsExecutable(),
		})
	}
	for _, sd := range dir.GetDirectories() {
		name := sd.GetName()
		b.dirs = append(b.dirs, dirNode{
			name:     b.add(name),
			hash:     b.add(sd.GetDigest().GetHash()),
			size:     sd.GetDigest().GetSizeBytes(),
			nameHash: path.HashName(name),
		})
	}
	for _, s := range dir.GetSymlinks() {
		name := s.GetName()
		b.symlinks = append(b.symlinks, dirNode{
			name:     b.add(name),
			hash:     b.add(s.GetTarget()),
			nameHash: path.HashName(name),
		})
	}
	return b.dir()
}

// Field numbers of Directory, its nodes and Digest.
const (
	dirFilesField         = 1
	dirDirectoriesField   = 2
	dirSymlinksField      = 3
	nodeNameField         = 1
	nodeDigestField       = 2 // FileNode and DirectoryNode.
	symlinkTargetField    = 2
	fileIsExecutableField = 4
	digestHashField       = 1
	digestSizeBytesField  = 2

	// Fields of NodeProperties messages, which a Dir doesn't keep.
	dirNodePropertiesField     = 5
	fileNodePropertiesField    = 6
	symlinkNodePropertiesField = 4
)

// maxDirBytes is the size of the largest Directory that a Dir can hold,
// as it refers to its bytes with uint32 offsets.
const maxDirBytes = 1<<32 - 1

// maxPooledDirBuilder is the size of the largest buffer of a pooled
// dirBuilder.
const maxPooledDirBuilder = 1 << 16

var dirBuilderPool = sync.Pool{
	New: func() any { return new(dirBuilder) },
}

func (b *dirBuilder) release() {
	if cap(b.buf) > maxPooledDirBuilder || cap(b.files)+cap(b.dirs)+cap(b.symlinks) > maxPooledDirBuilder/32 {
		return
	}
	b.buf = b.buf[:0]
	b.files = b.files[:0]
	b.dirs = b.dirs[:0]
	b.symlinks = b.symlinks[:0]
	dirBuilderPool.Put(b)
}

// ParseDir parses the wire bytes of a Directory into a Dir, without
// allocating an *rpb.Directory. Its result is the same as NewDir of what
// proto.Unmarshal returns, and it fails if proto.Unmarshal does. The Dir
// doesn't refer to b, so b may be reused afterwards.
func ParseDir(b []byte) (*Dir, error) {
	if d, ok := parseDirFast(b); ok {
		return d, nil
	}
	// Leave what the fast path doesn't handle to proto.Unmarshal.
	dir := &rpb.Directory{}
	if err := proto.Unmarshal(b, dir); err != nil {
		return nil, err
	}
	return NewDir(dir), nil
}

// parseDirFast parses the wire bytes of a Directory, and reports whether
// it could. It fails on anything unusual, so that ParseDir falls back to
// proto.Unmarshal for it: node properties, wire types other than those of
// the fields, or invalid input.
func parseDirFast(b []byte) (*Dir, bool) {
	if len(b) > maxDirBytes {
		return nil, false
	}
	bld := dirBuilderPool.Get().(*dirBuilder)
	defer bld.release()
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, false
		}
		b = b[n:]
		switch num {
		case dirFilesField, dirDirectoriesField, dirSymlinksField:
			if typ != protowire.BytesType {
				return nil, false
			}
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return nil, false
			}
			b = b[n:]
			node, ok := parseNode(bld, num, v)
			if !ok {
				return nil, false
			}
			switch num {
			case dirFilesField:
				bld.files = append(bld.files, node)
			case dirDirectoriesField:
				bld.dirs = append(bld.dirs, node)
			default:
				bld.symlinks = append(bld.symlinks, node)
			}
		case dirNodePropertiesField:
			// proto.Unmarshal checks the NodeProperties.
			return nil, false
		default:
			// An unknown field.
			if !num.IsValid() {
				return nil, false
			}
			n := protowire.ConsumeFieldValue(num, typ, b)
			if n < 0 {
				return nil, false
			}
			b = b[n:]
		}
	}
	return bld.dir(), true
}

// parseNode parses a FileNode, DirectoryNode or SymlinkNode by kind, and
// adds its strings to bld.buf.
func parseNode(bld *dirBuilder, kind protowire.Number, b []byte) (dirNode, bool) {
	var node dirNode
	var name, hash []byte
	var size int64
	var hasName, hasHash bool
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return dirNode{}, false
		}
		b = b[n:]
		switch {
		case num == nodeNameField:
			if typ != protowire.BytesType {
				return dirNode{}, false
			}
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return dirNode{}, false
			}
			b = b[n:]
			// proto3 strings must be valid UTF-8.
			if !utf8.Valid(v) {
				return dirNode{}, false
			}
			name, hasName = v, true
		case num == symlinkTargetField && kind == dirSymlinksField:
			if typ != protowire.BytesType {
				return dirNode{}, false
			}
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return dirNode{}, false
			}
			b = b[n:]
			if !utf8.Valid(v) {
				return dirNode{}, false
			}
			hash, hasHash = v, true
		case num == nodeDigestField && kind != dirSymlinksField:
			if typ != protowire.BytesType {
				return dirNode{}, false
			}
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return dirNode{}, false
			}
			b = b[n:]
			// A message field that occurs more than once is
			// merged: later fields win.
			h, sz, hasH, hasSize, ok := parseDigest(v)
			if !ok {
				return dirNode{}, false
			}
			if hasH {
				hash, hasHash = h, true
			}
			if hasSize {
				size = sz
			}
		case num == fileIsExecutableField && kind == dirFilesField:
			if typ != protowire.VarintType {
				return dirNode{}, false
			}
			v, n := protowire.ConsumeVarint(b)
			if n < 0 {
				return dirNode{}, false
			}
			b = b[n:]
			node.isExecutable = v != 0
		case num == fileNodePropertiesField && kind == dirFilesField,
			num == symlinkNodePropertiesField && kind == dirSymlinksField:
			// proto.Unmarshal checks the NodeProperties.
			return dirNode{}, false
		default:
			if !num.IsValid() {
				return dirNode{}, false
			}
			n := protowire.ConsumeFieldValue(num, typ, b)
			if n < 0 {
				return dirNode{}, false
			}
			b = b[n:]
		}
	}
	if hasName {
		node.name = bld.addBytes(name)
		node.nameHash = path.HashNameBytes(name)
	} else {
		node.nameHash = path.HashName("")
	}
	if hasHash {
		node.hash = bld.addBytes(hash)
	}
	node.size = size
	return node, true
}

// parseDigest parses a Digest.
func parseDigest(b []byte) (hash []byte, size int64, hasHash, hasSize, ok bool) {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, 0, false, false, false
		}
		b = b[n:]
		switch num {
		case digestHashField:
			if typ != protowire.BytesType {
				return nil, 0, false, false, false
			}
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return nil, 0, false, false, false
			}
			b = b[n:]
			if !utf8.Valid(v) {
				return nil, 0, false, false, false
			}
			hash, hasHash = v, true
		case digestSizeBytesField:
			if typ != protowire.VarintType {
				return nil, 0, false, false, false
			}
			v, n := protowire.ConsumeVarint(b)
			if n < 0 {
				return nil, 0, false, false, false
			}
			b = b[n:]
			size, hasSize = int64(v), true
		default:
			if !num.IsValid() {
				return nil, 0, false, false, false
			}
			n := protowire.ConsumeFieldValue(num, typ, b)
			if n < 0 {
				return nil, 0, false, false, false
			}
			b = b[n:]
		}
	}
	return hash, size, hasHash, hasSize, true
}
