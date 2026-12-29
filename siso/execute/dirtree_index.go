// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package execute

import (
	"context"
	"errors"
	"hash/maphash"
	"log/slog"
	"math/bits"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/cpu"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

const (
	dirIndexMapThreshold = 8
	minIndexTableSize    = 16
	// maxDirTreeIndexEntries caps indexed (path, digest) entries per build
	// (~6x a full Android m droid build) to bound heap usage.
	maxDirTreeIndexEntries int64 = 1 << 17
)

var dirIndexHashSeed = maphash.MakeSeed()

func hashDirName(name string) uint64 {
	return maphash.String(dirIndexHashSeed, name)
}

func hashDigest(d digest.Digest) uint64 {
	return maphash.String(dirIndexHashSeed, d.Hash) ^ bits.RotateLeft64(uint64(d.SizeBytes)*0x9e3779b97f4a7c15, 17)
}

type indexEntry[K comparable, V any] struct {
	hash uint64
	k    K
	v    V
}

type indexSlot[K comparable, V any] struct {
	hash  uint64
	k     K
	v     V
	ready atomic.Bool
}

type indexTable[K comparable, V any] struct {
	// slots has a power-of-two length with unused slots so probes terminate.
	slots []indexSlot[K, V]
	used  int // guarded by idx.mu
}

func newIndexTable[K comparable, V any](n int) *indexTable[K, V] {
	// Keep at most 5/8 of slots used to keep probe chains short.
	size := max(minIndexTableSize, 1<<bits.Len(uint(n*8/5)))
	return &indexTable[K, V]{slots: make([]indexSlot[K, V], size)}
}

func (t *indexTable[K, V]) hasRoom(add int) bool {
	return (t.used+add)*8 <= len(t.slots)*5
}

func (t *indexTable[K, V]) get(k K, h uint64) (V, bool) {
	mask := uint64(len(t.slots) - 1)
	for i := h & mask; ; i = (i + 1) & mask {
		s := &t.slots[i]
		if !s.ready.Load() {
			var zero V
			return zero, false
		}
		if s.hash == h && s.k == k {
			return s.v, true
		}
	}
}

func (t *indexTable[K, V]) addLocked(e indexEntry[K, V]) {
	mask := uint64(len(t.slots) - 1)
	for i := e.hash & mask; ; i = (i + 1) & mask {
		s := &t.slots[i]
		if !s.ready.Load() {
			s.hash = e.hash
			s.k = e.k
			s.v = e.v
			s.ready.Store(true)
			t.used++
			return
		}
		if s.hash == e.hash && s.k == e.k {
			return
		}
	}
}

// appendMap is an append-only map with lock-free, allocation-free reads and
// amortized O(1) writes serialized under idx.mu. Up to dirIndexMapThreshold
// entries live in an immutable small slice; beyond that it promotes to an
// open-addressing hash table that grows geometrically.
type appendMap[K comparable, V any] struct {
	small atomic.Pointer[[]indexEntry[K, V]]
	table atomic.Pointer[indexTable[K, V]]
}

func (m *appendMap[K, V]) get(k K, h uint64) (V, bool) {
	// Load small before table so a concurrent promotion (table.Store then
	// small.Store(nil)) cannot hide pre-promotion entries.
	small := m.small.Load()
	if t := m.table.Load(); t != nil {
		return t.get(k, h)
	}
	if small != nil {
		for _, e := range *small {
			if e.hash == h && e.k == k {
				return e.v, true
			}
		}
	}
	var zero V
	return zero, false
}

// addLocked appends distinct keys absent from m. Caller must hold idx.mu.
func (m *appendMap[K, V]) addLocked(add ...indexEntry[K, V]) {
	if len(add) == 0 {
		return
	}
	if t := m.table.Load(); t != nil {
		if !t.hasRoom(len(add)) {
			nt := newIndexTable[K, V](t.used + len(add))
			for i := range t.slots {
				s := &t.slots[i]
				if s.ready.Load() {
					nt.addLocked(indexEntry[K, V]{hash: s.hash, k: s.k, v: s.v})
				}
			}
			for _, e := range add {
				nt.addLocked(e)
			}
			m.table.Store(nt)
			return
		}
		for _, e := range add {
			t.addLocked(e)
		}
		return
	}
	var cur []indexEntry[K, V]
	if p := m.small.Load(); p != nil {
		cur = *p
	}
	n := len(cur) + len(add)
	if n <= dirIndexMapThreshold {
		next := slices.Concat(cur, add)
		m.small.Store(&next)
		return
	}
	nt := newIndexTable[K, V](n)
	for _, e := range cur {
		nt.addLocked(e)
	}
	for _, e := range add {
		nt.addLocked(e)
	}
	m.table.Store(nt)
	m.small.Store(nil)
}

// DirIndexNode is one directory path in a DirTreeIndex trie.
// Lookups are lock-free, allocation-free, and safe on a nil receiver.
type DirIndexNode struct {
	children appendMap[string, *DirIndexNode]
	entries  appendMap[digest.Digest, int]
}

// Child returns the child trie node for name, or nil if absent.
func (n *DirIndexNode) Child(name string) *DirIndexNode {
	if n == nil {
		return nil
	}
	ch, _ := n.children.get(name, hashDirName(name))
	return ch
}

// Match returns the input count (files, symlinks, and empty subdirectories) of
// the indexed DirNode at this path with digest d.
func (n *DirIndexNode) Match(d digest.Digest) (int, bool) {
	if n == nil {
		return 0, false
	}
	return n.entries.get(d, hashDigest(d))
}

func (n *DirIndexNode) ensureChildrenLocked(dn *merkletree.DirNode) int {
	var missing []indexEntry[string, *DirIndexNode]
	for i := range dn.NumDirs() {
		name, ch := dn.Dir(i)
		if ch.IsEmpty() {
			continue
		}
		h := hashDirName(name)
		if _, ok := n.children.get(name, h); !ok {
			missing = append(missing, indexEntry[string, *DirIndexNode]{hash: h, k: name, v: &DirIndexNode{}})
		}
	}
	if len(missing) > 0 {
		n.children.addLocked(missing...)
	}
	return len(missing)
}

// DirTreePhase2Stats holds counters for DirTree phase 2 subtree skipping.
type DirTreePhase2Stats struct {
	VerifyAll                                                     bool
	RegisteredTrees, SymlinkDirSkipped, TrieNodes, IndexedEntries int64
	Walks, SkipHits, SkippedInputs, Verified, Mismatches          int64
}

// DirTreeIndex is a build-scoped, append-only index from (workspace-relative
// non-root directory path, REAPI Directory digest) to the input count of
// verified, immutable, source-only DirNodes. It never mutates or invalidates
// entries and shares DirTreeState's broken flag as its single kill switch.
type DirTreeIndex struct {
	excludeDir path.Path
	verifyAll  bool
	digestFn   digest.Function
	broken     *atomic.Bool
	maxEntries int64
	root       DirIndexNode
	_          cpu.CacheLinePad

	walks, skipHits, skippedInputs, verified, mismatches, symlinkDirSkipped atomic.Int64
	_                                                                       cpu.CacheLinePad

	mu                                         sync.Mutex
	seenRoots                                  map[digest.Digest]struct{}
	registeredTrees, trieNodes, indexedEntries int64
}

// Root returns the workspace-root trie node; only non-root directories hold entries.
func (idx *DirTreeIndex) Root() *DirIndexNode { return &idx.root }

// ShouldVerify reports whether a walk that skipped subtrees should be checked
// against a full unskipped walk (always when verifyAll is true, otherwise 1 in
// verifyDirTreeEvery deterministically from inputRoot.Hash).
func (idx *DirTreeIndex) ShouldVerify(inputRoot digest.Digest) bool {
	if idx.verifyAll {
		return true
	}
	if len(inputRoot.Hash) < 4 {
		return false
	}
	v, err := strconv.ParseUint(inputRoot.Hash[:min(len(inputRoot.Hash), 16)], 16, 64)
	return err == nil && v%verifyDirTreeEvery == 0
}

// register indexes all non-empty proper subdirectories of root up to
// idx.maxEntries, deduplicating root digests in seenRoots. Trees touching
// excludeDir (or a symlink at/above it) and trees with symlink-directory
// collisions (ErrSymlinkDir) are skipped so every indexed entry was queried
// directly at its workspace path. Callers still rely on DirTree's assumption
// that indexed source leaves do not resolve into build-writable paths.
func (idx *DirTreeIndex) register(root *merkletree.DirNode) {
	if root.IsEmpty() || root.NumDirs() == 0 || idx.broken.Load() {
		return
	}
	if idx.excludeDir != "" &&
		(root.HasPath(idx.excludeDir) || root.HasSymlinkAtOrAbove(idx.excludeDir)) {
		return
	}
	d, err := root.Digest(idx.digestFn)
	if err != nil {
		if errors.Is(err, merkletree.ErrSymlinkDir) {
			idx.symlinkDirSkipped.Add(1)
		}
		return
	}

	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.broken.Load() || idx.indexedEntries >= idx.maxEntries {
		return
	}
	if _, exists := idx.seenRoots[d]; exists {
		return
	}
	idx.seenRoots[d] = struct{}{}
	idx.registeredTrees++
	idx.registerLocked(&idx.root, root)
}

func (idx *DirTreeIndex) registerLocked(tn *DirIndexNode, dn *merkletree.DirNode) int {
	var d digest.Digest
	if tn != &idx.root {
		d, _ = dn.Digest(idx.digestFn) // root.Digest already succeeded
		if count, exists := tn.Match(d); exists {
			return count
		}
	}
	if idx.indexedEntries >= idx.maxEntries {
		return -1
	}
	inputs := dn.DirectLeafCount()
	if dn.NumDirs() > 0 {
		idx.trieNodes += int64(tn.ensureChildrenLocked(dn))
		for i := range dn.NumDirs() {
			name, ch := dn.Dir(i)
			if ch.IsEmpty() {
				inputs++
				continue
			}
			sub := idx.registerLocked(tn.Child(name), ch)
			if sub < 0 {
				return -1
			}
			inputs += sub
		}
	}
	if tn == &idx.root || idx.indexedEntries >= idx.maxEntries {
		return -1
	}
	tn.entries.addLocked(indexEntry[digest.Digest, int]{hash: hashDigest(d), k: d, v: inputs})
	idx.indexedEntries++
	return inputs
}

// RecordWalk records counters for one phase 2 input-root walk.
func (idx *DirTreeIndex) RecordWalk(skips, skippedInputs int64) {
	idx.walks.Add(1)
	if skips > 0 {
		idx.skipHits.Add(skips)
		idx.skippedInputs.Add(skippedInputs)
	}
}

// RecordVerify records one whole-walk comparison between a skipped walk and a
// full live walk. On mismatch it marks DirTreeState broken and logs once.
func (idx *DirTreeIndex) RecordVerify(ctx context.Context, root digest.Digest, gotN int, gotErr error, wantN int, wantErr error) {
	idx.verified.Add(1)
	if (gotErr == nil) == (wantErr == nil) && (gotErr != nil || gotN == wantN) {
		return
	}
	first := idx.mismatches.Add(1) == 1
	idx.broken.Store(true)
	if first {
		slog.ErrorContext(ctx, "dirtree-phase2: mismatch; dirtree is off for the rest of the build",
			"root", root,
			"skipped_n", gotN,
			"skipped_err", gotErr,
			"full_n", wantN,
			"full_err", wantErr)
	}
}

// Stats returns a snapshot of idx's counters.
func (idx *DirTreeIndex) Stats() DirTreePhase2Stats {
	idx.mu.Lock()
	trees, nodes, entries := idx.registeredTrees, idx.trieNodes, idx.indexedEntries
	idx.mu.Unlock()
	return DirTreePhase2Stats{
		VerifyAll:         idx.verifyAll,
		RegisteredTrees:   trees,
		SymlinkDirSkipped: idx.symlinkDirSkipped.Load(),
		TrieNodes:         nodes,
		IndexedEntries:    entries,
		Walks:             idx.walks.Load(),
		SkipHits:          idx.skipHits.Load(),
		SkippedInputs:     idx.skippedInputs.Load(),
		Verified:          idx.verified.Load(),
		Mismatches:        idx.mismatches.Load(),
	}
}

func (idx *DirTreeIndex) logStats(ctx context.Context) {
	st := idx.Stats()
	if st.Walks == 0 && st.RegisteredTrees == 0 && st.SymlinkDirSkipped == 0 {
		return
	}
	mode := "on"
	if st.VerifyAll {
		mode = "verify"
	}
	level := slog.LevelInfo
	if st.Mismatches > 0 {
		level = slog.LevelError
	}
	if slog.Default().Enabled(ctx, level) {
		slog.LogAttrs(ctx, level, "dirtree-phase2 stats",
			slog.String("mode", mode),
			slog.Int64("walks", st.Walks),
			slog.Int64("skips", st.SkipHits),
			slog.Int64("skipped_inputs", st.SkippedInputs),
			slog.Int64("ver", st.Verified),
			slog.Int64("mis", st.Mismatches),
			slog.Int64("indexed", st.IndexedEntries),
			slog.Int64("trees", st.RegisteredTrees),
			slog.Int64("nodes", st.TrieNodes),
			slog.Int64("symdir_skip", st.SymlinkDirSkipped),
			slog.Bool("off", idx.broken.Load()))
	}
}
