// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	"math/bits"
	"slices"
	"sync/atomic"

	"go.chromium.org/build/siso/path"
)

// The children of a directory map the basename of each child to its
// *entry. They are read far more often than changed, by every lookup that
// passes through the directory, from all threads at once and mostly
// through the same top directories. So reads take no lock and write no
// shared memory; changes are serialized by d.mu. Most operations hold only
// a single directory's d.mu; evictDirIfUnprotected acquires d.mu strictly
// top-down (parent before child in BFS order) to detach an unprotected
// subtree atomically.
//
// A directory keeps its first inlineChildren children in d.inline, the
// next midChildren in *d.mid, and once these are full, all its children in
// an open-addressing hash table *d.large. Small directories, the common
// case in deep package trees, so need no heap object besides the directory
// itself, or one more, and no directory needs one per child.
//
// Each child is in a dirSlot. A slot is published by storing its entry
// pointer, after its name is written; the name never changes afterwards,
// and the pointer is never nil again. Readers load the pointer first and
// read the name only if the pointer is not nil, so the store that
// published the slot is synchronized before the read of its name: no read
// of a name races with its write. Replacing a child stores a new pointer
// into its slot; deleting it stores deletedChild. A deleted slot is only
// reused for the same name, so its name stays valid for readers that
// loaded its old pointer.
//
// Slots are filled in order within d.inline and *d.mid, and the table
// never empties a slot, so a reader that loads a nil pointer knows that no
// later slot holds the name it looks for (in the table: on its probe
// sequence) at the time of that load.
//
// Moving to a table publishes the table first, then clears d.mid. After
// that, writers only change the table: d.inline and the old *d.mid stay as
// they were. A reader loads d.mid before d.large. If it sees no table, it
// either got the *d.mid that existed before the table, or loaded nil after
// d.large was set, and would then have seen the table; it scans slots that
// are current or were current at some point during its call. Growing the
// table likewise publishes a new table and leaves the old one unchanged.
//
// All operations are linearizable: a read returns a child that its
// directory had at some point during the read.

const (
	// inlineChildren is the number of children kept in the directory.
	inlineChildren = 2
	// midChildren is the number of further children kept in *d.mid.
	midChildren = 6
	// maxSmallDir is the number of children up to which a directory
	// keeps them in d.inline and *d.mid rather than in a table.
	maxSmallDir = inlineChildren + midChildren
	// minTableSize is the smallest number of slots of a table.
	minTableSize = 16
)

// dirChild is a child of a directory: an entry and its name.
type dirChild struct {
	name string
	e    *entry
}

// dirSlot is a slot of a child: see the comment at the top of this file.
type dirSlot struct {
	name string
	e    atomic.Pointer[entry]
	// hash is path.HashName(name), written before e is published.
	hash uint32
}

// deletedChild marks the slot of a deleted child.
var deletedChild = &entry{}

// dirTable is an open-addressing hash table of children with linear
// probing. Readers only read slots; used and live are guarded by d.mu.
type dirTable struct {
	// slots has a power of two length, and always some unused slots.
	slots []dirSlot
	// used is the number of slots with a non-nil pointer.
	used int
	// live is the number of children: used minus the deleted ones.
	live int
}

// findHash returns the slot of name (with precomputed h = path.HashName(name))
// in t, and the pointer it holds, or nils if name has no slot.
func (t *dirTable) findHash(name string, h uint32) (*dirSlot, *entry) {
	mask := uint64(len(t.slots) - 1)
	for i := uint64(h) & mask; ; i = (i + 1) & mask {
		s := &t.slots[i]
		e := s.e.Load()
		if e == nil {
			return nil, nil
		}
		if s.hash == h && s.name == name {
			return s, e
		}
	}
}

// newDirTable returns an empty table with room for n children.
func newDirTable(n int) *dirTable {
	// Keep at most 5/8 of the slots used to keep probe chains short.
	size := max(minTableSize, 1<<bits.Len(uint(n*8/5)))
	return &dirTable{slots: make([]dirSlot, size)}
}

// hasRoom reports whether t can take one more child without growing.
func (t *dirTable) hasRoom() bool {
	return (t.used+1)*8 <= len(t.slots)*5
}

// add adds a child name with hash h, which must have no slot in t, while t is
// not shared or under d.mu. t must have room for it.
func (t *dirTable) add(name string, h uint32, e *entry) {
	mask := uint64(len(t.slots) - 1)
	for i := uint64(h) & mask; ; i = (i + 1) & mask {
		s := &t.slots[i]
		if s.e.Load() == nil {
			s.name = name
			s.hash = h
			s.e.Store(e)
			t.used++
			t.live++
			return
		}
	}
}

// findInHash returns the slot of name (with hash h) in slots, filled in order,
// and the pointer it holds. end reports whether the scan reached an unused slot.
func findInHash(slots []dirSlot, name string, h uint32) (s *dirSlot, e *entry, end bool) {
	for i := range slots {
		s := &slots[i]
		e := s.e.Load()
		if e == nil {
			return nil, nil, true
		}
		if s.hash == h && s.name == name {
			return s, e, false
		}
	}
	return nil, nil, false
}

// find returns the slot of name, and the pointer it holds, which is
// deletedChild for a deleted child, or nils if name has no slot.
func (d *directory) find(name string) (*dirSlot, *entry) {
	return d.findHash(name, path.HashName(name))
}

// findHash is find using a precomputed h = path.HashName(name).
func (d *directory) findHash(name string, h uint32) (*dirSlot, *entry) {
	// Load mid before large; see the comment at the top of this file.
	mid := d.mid.Load()
	if t := d.large.Load(); t != nil {
		return t.findHash(name, h)
	}
	s, e, end := findInHash(d.inline[:], name, h)
	if s != nil || end || mid == nil {
		return s, e
	}
	s, e, _ = findInHash(mid[:], name, h)
	return s, e
}

// addLocked adds a child name, which must have no slot.
func (d *directory) addLocked(name string, e *entry) {
	h := path.HashName(name)
	if t := d.large.Load(); t != nil {
		if !t.hasRoom() {
			t = d.copyToTable(t.live + 1)
			d.large.Store(t)
		}
		t.add(name, h, e)
		return
	}
	for i := range d.inline {
		s := &d.inline[i]
		if s.e.Load() == nil {
			s.name = name
			s.hash = h
			s.e.Store(e)
			return
		}
	}
	mid := d.mid.Load()
	if mid == nil {
		mid = new([midChildren]dirSlot)
		mid[0].name = name
		mid[0].hash = h
		mid[0].e.Store(e)
		d.mid.Store(mid)
		return
	}
	for i := range mid {
		s := &mid[i]
		if s.e.Load() == nil {
			s.name = name
			s.hash = h
			s.e.Store(e)
			return
		}
	}
	t := d.copyToTable(maxSmallDir + 1)
	t.add(name, h, e)
	d.large.Store(t)
	d.mid.Store(nil)
}

// copyToTable returns a new table with the children of d and room for at
// least n children.
func (d *directory) copyToTable(n int) *dirTable {
	var nt *dirTable
	copySlots := func(slots []dirSlot) {
		for i := range slots {
			s := &slots[i]
			if e := s.e.Load(); e != nil && e != deletedChild {
				nt.add(s.name, s.hash, e)
			}
		}
	}
	if t := d.large.Load(); t != nil {
		nt = newDirTable(max(n, t.live+1))
		copySlots(t.slots)
		return nt
	}
	nt = newDirTable(n)
	copySlots(d.inline[:])
	if mid := d.mid.Load(); mid != nil {
		copySlots(mid[:])
	}
	return nt
}

// setLocked stores e into the slot s of a child of d.
func (d *directory) setLocked(s *dirSlot, old, e *entry) {
	s.e.Store(e)
	t := d.large.Load()
	if t == nil {
		return
	}
	switch {
	case old == deletedChild && e != deletedChild:
		t.live++
	case old != deletedChild && e == deletedChild:
		t.live--
	}
}

// child returns the child entry name, if any.
func (d *directory) child(name string) (*entry, bool) {
	_, e := d.find(name)
	if e == nil || e == deletedChild {
		return nil, false
	}
	return e, true
}

// childHash returns the child entry name using precomputed h = path.HashName(name).
func (d *directory) childHash(name string, h uint32) (*entry, bool) {
	_, e := d.findHash(name, h)
	if e == nil || e == deletedChild {
		return nil, false
	}
	return e, true
}

// loadOrStoreChild returns the child entry name if present, with loaded
// true. Otherwise it stores and returns e, with loaded false.
func (d *directory) loadOrStoreChild(name string, e *entry) (actual *entry, loaded bool) {
	actual, loaded, _ = d.tryLoadOrStoreChild(name, e)
	return actual, loaded
}

func (d *directory) tryLoadOrStoreChild(name string, e *entry) (actual *entry, loaded, evicted bool) {
	if d.isDetached() {
		return nil, false, true
	}
	if actual, loaded = d.child(name); loaded {
		if d.isDetached() {
			return nil, false, true
		}
		return actual, true, false
	}
	d.mu.Lock()
	if d.isDetached() {
		d.mu.Unlock()
		return nil, false, true
	}
	s, cur := d.find(name)
	switch {
	case s == nil:
		d.addLocked(name, e)
	case cur == deletedChild:
		d.setLocked(s, cur, e)
	default:
		d.mu.Unlock()
		return cur, true, false
	}
	d.mu.Unlock()
	if entryMayBePrunable(e) {
		d.markAbsentDirty()
	}
	return e, false, false
}

// swapChild replaces the child entry name with newEntry if it is old, and
// reports whether it did.
func (d *directory) swapChild(name string, old, newEntry *entry) bool {
	swapped, _ := d.trySwapChild(name, old, newEntry)
	return swapped
}

func (d *directory) trySwapChild(name string, old, newEntry *entry) (swapped, evicted bool) {
	d.mu.Lock()
	if d.isDetached() {
		d.mu.Unlock()
		return false, true
	}
	s, cur := d.find(name)
	if s == nil || cur == deletedChild || cur != old {
		d.mu.Unlock()
		return false, false
	}
	d.setLocked(s, cur, newEntry)
	d.mu.Unlock()
	if entryMayBePrunable(newEntry) {
		d.markAbsentDirty()
	}
	if sub := cur.getDir(); sub != nil && sub != newEntry.getDir() {
		sub.evictSubtree()
	}
	return true, false
}

// deleteChildIf deletes the child entry name if it is old, and reports
// whether it did.
func (d *directory) deleteChildIf(name string, old *entry) bool {
	d.mu.Lock()
	if d.isDetached() {
		d.mu.Unlock()
		return false
	}
	s, cur := d.find(name)
	if s == nil || cur == deletedChild || cur != old {
		d.mu.Unlock()
		return false
	}
	d.setLocked(s, cur, deletedChild)
	d.mu.Unlock()
	if sub := cur.getDir(); sub != nil {
		sub.evictSubtree()
	}
	return true
}

func (d *directory) evictSubtree() {
	d.mu.Lock()
	d.detachAndClearAbsent()
	d.mu.Unlock()
	d.forEachChild(func(_ string, e *entry) bool {
		if sub := e.getDir(); sub != nil {
			sub.evictSubtree()
		}
		return true
	})
}

type evictDirResult int

const (
	evictDone evictDirResult = iota
	evictProtected
	evictMismatch
)

// evictDirIfUnprotected atomically detaches dent from d if no entry in its
// subtree is protected and sub's generation still matches gen.
func (d *directory) evictDirIfUnprotected(elem string, dent *entry, gen uint64) evictDirResult {
	if dent == nil || dent.isProtectedOutput() {
		return evictProtected
	}
	sub := dent.getDir()
	if sub == nil || gen&dirDetachedBit != 0 {
		return evictMismatch
	}
	d.mu.Lock()
	if d.isDetached() {
		d.mu.Unlock()
		return evictMismatch
	}
	s, cur := d.find(elem)
	if s == nil || cur == deletedChild || cur != dent {
		d.mu.Unlock()
		return evictMismatch
	}
	locked := make([]*directory, 0, 4)
	unlockAll := func() {
		for _, dir := range slices.Backward(locked) {
			dir.mu.Unlock()
		}
		d.mu.Unlock()
	}
	queue := []*directory{sub}
	for len(queue) > 0 {
		curDir := queue[0]
		queue = queue[1:]
		curDir.mu.Lock()
		locked = append(locked, curDir)
		if curDir.isDetached() {
			unlockAll()
			return evictMismatch
		}
		ok := curDir.forEachChild(func(_ string, ee *entry) bool {
			if ee.isProtectedOutput() {
				return false
			}
			if childDir := ee.getDir(); childDir != nil {
				queue = append(queue, childDir)
			}
			return true
		})
		if !ok {
			unlockAll()
			return evictProtected
		}
	}
	if !sub.detachIfGen(gen) {
		unlockAll()
		return evictMismatch
	}
	d.setLocked(s, cur, deletedChild)
	for _, dir := range locked {
		dir.detachAndClearAbsent()
	}
	unlockAll()
	return evictDone
}

// deleteChild deletes the child entry name.
func (d *directory) deleteChild(name string) {
	d.mu.Lock()
	if d.isDetached() {
		d.mu.Unlock()
		return
	}
	s, cur := d.find(name)
	if s == nil || cur == deletedChild {
		d.mu.Unlock()
		return
	}
	d.setLocked(s, cur, deletedChild)
	d.mu.Unlock()
	if sub := cur.getDir(); sub != nil {
		sub.evictSubtree()
	}
}

func forEachSlot(slots []dirSlot, inOrder bool, fn func(name string, e *entry) bool) bool {
	for i := range slots {
		s := &slots[i]
		e := s.e.Load()
		if e == nil {
			if inOrder {
				return true
			}
			continue
		}
		if e != deletedChild && !fn(s.name, e) {
			return false
		}
	}
	return true
}

// forEachChild calls fn for each child in d until fn returns false, reporting whether all children were visited.
func (d *directory) forEachChild(fn func(name string, e *entry) bool) bool {
	mid := d.mid.Load()
	if t := d.large.Load(); t != nil {
		return forEachSlot(t.slots, false, fn)
	}
	return forEachSlot(d.inline[:], true, fn) && (mid == nil || forEachSlot(mid[:], true, fn))
}

// children returns a snapshot of the children, in no particular order.
// Each was a child at some point during the call.
func (d *directory) children() []dirChild {
	var cs []dirChild
	appendSlots := func(slots []dirSlot, inOrder bool) bool {
		for i := range slots {
			s := &slots[i]
			e := s.e.Load()
			if e == nil {
				if inOrder {
					return false
				}
				continue
			}
			if e != deletedChild {
				cs = append(cs, dirChild{name: s.name, e: e})
			}
		}
		return true
	}
	mid := d.mid.Load()
	if t := d.large.Load(); t != nil {
		cs = make([]dirChild, 0, len(t.slots)/2)
		appendSlots(t.slots, false)
		return cs
	}
	if appendSlots(d.inline[:], true) && mid != nil {
		appendSlots(mid[:], true)
	}
	return cs
}
