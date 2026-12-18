// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package readmap provides concurrent generic maps optimized for read-mostly
// caches.
//
// Reads are lock-free, perform no atomic writes, and allocate nothing: they
// load an immutable open-addressing table pointer and linearly probe pointers
// to immutable slab-allocated items. Writes serialize under a mutex (or a
// per-shard mutex in ShardedMap), allocate immutable items from slabs to keep
// GC object counts low, and publish new tables atomically on rehash.
package readmap

import (
	"hash/maphash"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/cpu"
)

const (
	// numShards is the shard count for ShardedMap. It must be a power of 2.
	numShards  = 64
	shardShift = 6 // log2(numShards)

	// minTableCap is the initial slot count of an open-addressing table.
	// It must be a power of 2.
	minTableCap = 16

	// mapSlabSize and shardedSlabSize are the number of items allocated per
	// slab chunk for Map and each shard of ShardedMap, respectively.
	mapSlabSize     = 16
	shardedSlabSize = 64
)

// seed is the shared hash seed for all maps in this package.
var seed = maphash.MakeSeed()

// item is an immutable key-value entry stored in a slab chunk.
// Deleted keys are represented by an item with present == false (a tombstone)
// so concurrent lock-free readers can probe past them safely until the next
// rehash drops tombstones.
type item[K comparable, V any] struct {
	key     K
	val     V
	present bool
}

// table is an open-addressing hash table whose slots slice is fixed in length
// once published. Slots transition only from nil to a pointer or from one
// immutable item pointer to another for the same key.
type table[K comparable, V any] struct {
	slots []atomic.Pointer[item[K, V]]
}

// load probes t for key using hash h without taking any lock or writing shared
// memory.
func (t *table[K, V]) load(h uint64, key K) (V, bool) {
	slots := t.slots
	mask := uint64(len(slots) - 1)
	for i := h & mask; ; i = (i + 1) & mask {
		it := slots[i].Load()
		if it == nil {
			var zero V
			return zero, false
		}
		if it.key == key {
			if !it.present {
				var zero V
				return zero, false
			}
			return it.val, true
		}
	}
}

// Map is an unsharded concurrent map with lock-free reads and a compact empty
// footprint (~48 bytes), suited for append-mostly per-object caches. The zero
// value is ready to use. A Map must not be copied after first use.
//
// Items are allocated from immutable 16-item slabs and reused by pointer across
// rehashes, so overwritten or deleted K/V values stay pinned in memory as long
// as any neighbor in the same slab remains live, until all entries in that slab
// drop or Clear is called. Callers with heavy delete/overwrite churn over large
// referenced values should avoid Map or call Clear periodically.
type Map[K comparable, V any] struct {
	table atomic.Pointer[table[K, V]]
	mu    sync.Mutex
	n     int // number of non-nil slots in table, including tombstones
	slab  []item[K, V]
}

// Load returns the value stored for key, if present.
func (m *Map[K, V]) Load(key K) (V, bool) {
	t := m.table.Load()
	if t == nil {
		var zero V
		return zero, false
	}
	return t.load(maphash.Comparable(seed, key), key)
}

// Store sets the value for key. Overwriting an existing key allocates a new
// immutable slab item; the replaced value remains reachable until every live
// entry in its original slab is dropped or Clear is called.
func (m *Map[K, V]) Store(key K, val V) {
	m.store(maphash.Comparable(seed, key), key, val, mapSlabSize)
}

// LoadOrStore returns the existing value for key if present, with loaded true.
// Otherwise it stores and returns val, with loaded false.
func (m *Map[K, V]) LoadOrStore(key K, val V) (V, bool) {
	return m.loadOrStore(maphash.Comparable(seed, key), key, val, mapSlabSize)
}

// Delete removes key from the map if present. Because items are immutable and
// slab-allocated, the deleted key and value stay reachable while any neighbor
// in the same slab remains live, until all entries in that slab drop or Clear
// is called.
func (m *Map[K, V]) Delete(key K) {
	m.deleteKey(maphash.Comparable(seed, key), key, mapSlabSize)
}

// Update atomically inspects and optionally replaces the entry for key while
// holding the write lock. fn receives the current value and whether key is
// present (treating tombstones as not present), and returns the value to return
// and whether to store it. fn must not call mutating methods on the same map.
func (m *Map[K, V]) Update(key K, fn func(cur V, ok bool) (V, bool)) V {
	return m.update(maphash.Comparable(seed, key), key, fn, mapSlabSize)
}

// Clear removes all entries from the map. It is safe to call concurrently with
// Load; in-flight readers finish probing the previous immutable table.
func (m *Map[K, V]) Clear() {
	m.mu.Lock()
	m.table.Store(nil)
	m.n = 0
	m.slab = nil
	m.mu.Unlock()
}

// allocItemLocked returns a pointer to a newly initialized item from the
// current slab, allocating a fresh slab chunk of slabSize items when needed.
func (m *Map[K, V]) allocItemLocked(it item[K, V], slabSize int) *item[K, V] {
	if len(m.slab) == 0 {
		m.slab = make([]item[K, V], slabSize)
	}
	p := &m.slab[0]
	m.slab = m.slab[1:]
	*p = it
	return p
}

// rehashAndInsertLocked builds a new table containing all live entries from
// cur plus newItem (dropping tombstones) and publishes it atomically.
func (m *Map[K, V]) rehashAndInsertLocked(cur *table[K, V], newHash uint64, newItem *item[K, V]) {
	// Count live entries so tombstones are reclaimed instead of growing the
	// table indefinitely under delete churn.
	live := 0
	if cur != nil {
		for i := range cur.slots {
			if it := cur.slots[i].Load(); it != nil && it.present {
				live++
			}
		}
	}

	// Size the new table for <=25% post-rehash load (2x growth on pure inserts).
	newCap := minTableCap
	for newCap < live*4 {
		newCap <<= 1
	}
	next := &table[K, V]{
		slots: make([]atomic.Pointer[item[K, V]], newCap),
	}
	mask := uint64(newCap - 1)

	// Re-insert all live item pointers without allocating new slab entries.
	if cur != nil {
		for i := range cur.slots {
			it := cur.slots[i].Load()
			if it == nil || !it.present {
				continue
			}
			for j := maphash.Comparable(seed, it.key) & mask; ; j = (j + 1) & mask {
				if next.slots[j].Load() == nil {
					next.slots[j].Store(it)
					break
				}
			}
		}
	}

	// Insert the new item before publishing next so readers see a complete table.
	for j := newHash & mask; ; j = (j + 1) & mask {
		if next.slots[j].Load() == nil {
			next.slots[j].Store(newItem)
			break
		}
	}
	m.n = live + 1
	m.table.Store(next)
}

func (m *Map[K, V]) store(h uint64, key K, val V, slabSize int) {
	m.mu.Lock()
	defer m.mu.Unlock()

	t := m.table.Load()
	if t != nil {
		slots := t.slots
		mask := uint64(len(slots) - 1)
		for i := h & mask; ; i = (i + 1) & mask {
			it := slots[i].Load()
			if it == nil {
				if (m.n+1)*2 > len(slots) {
					break
				}
				slots[i].Store(m.allocItemLocked(item[K, V]{key: key, val: val, present: true}, slabSize))
				m.n++
				return
			}
			if it.key == key {
				slots[i].Store(m.allocItemLocked(item[K, V]{key: key, val: val, present: true}, slabSize))
				return
			}
		}
	}

	newItem := m.allocItemLocked(item[K, V]{key: key, val: val, present: true}, slabSize)
	m.rehashAndInsertLocked(t, h, newItem)
}

func (m *Map[K, V]) loadOrStore(h uint64, key K, val V, slabSize int) (V, bool) {
	// Lock-free fast path for cache hits.
	if t := m.table.Load(); t != nil {
		if cur, ok := t.load(h, key); ok {
			return cur, true
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	t := m.table.Load()
	if t != nil {
		slots := t.slots
		mask := uint64(len(slots) - 1)
		for i := h & mask; ; i = (i + 1) & mask {
			it := slots[i].Load()
			if it == nil {
				if (m.n+1)*2 > len(slots) {
					break
				}
				slots[i].Store(m.allocItemLocked(item[K, V]{key: key, val: val, present: true}, slabSize))
				m.n++
				return val, false
			}
			if it.key == key {
				if it.present {
					return it.val, true
				}
				slots[i].Store(m.allocItemLocked(item[K, V]{key: key, val: val, present: true}, slabSize))
				return val, false
			}
		}
	}

	newItem := m.allocItemLocked(item[K, V]{key: key, val: val, present: true}, slabSize)
	m.rehashAndInsertLocked(t, h, newItem)
	return val, false
}

func (m *Map[K, V]) deleteKey(h uint64, key K, slabSize int) {
	m.mu.Lock()
	defer m.mu.Unlock()

	t := m.table.Load()
	if t == nil {
		return
	}
	slots := t.slots
	mask := uint64(len(slots) - 1)
	for i := h & mask; ; i = (i + 1) & mask {
		it := slots[i].Load()
		if it == nil {
			return
		}
		if it.key == key {
			if !it.present {
				return
			}
			slots[i].Store(m.allocItemLocked(item[K, V]{key: key, present: false}, slabSize))
			return
		}
	}
}

func (m *Map[K, V]) update(h uint64, key K, fn func(cur V, ok bool) (V, bool), slabSize int) V {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Locate the current entry or first empty slot in the probe chain.
	t := m.table.Load()
	var cur V
	var ok bool
	slotIdx := -1
	if t != nil {
		slots := t.slots
		mask := uint64(len(slots) - 1)
		for i := h & mask; ; i = (i + 1) & mask {
			it := slots[i].Load()
			if it == nil {
				slotIdx = int(i)
				break
			}
			if it.key == key {
				if it.present {
					cur, ok = it.val, true
				}
				slotIdx = int(i)
				break
			}
		}
	}

	// Let caller decide the new value before modifying table state.
	val, store := fn(cur, ok)
	if !store {
		return val
	}

	// Update existing slot or insert in place if load factor stays <=50%.
	if t != nil {
		slots := t.slots
		if slots[slotIdx].Load() != nil {
			slots[slotIdx].Store(m.allocItemLocked(item[K, V]{key: key, val: val, present: true}, slabSize))
			return val
		}
		if (m.n+1)*2 <= len(slots) {
			slots[slotIdx].Store(m.allocItemLocked(item[K, V]{key: key, val: val, present: true}, slabSize))
			m.n++
			return val
		}
	}

	newItem := m.allocItemLocked(item[K, V]{key: key, val: val, present: true}, slabSize)
	m.rehashAndInsertLocked(t, h, newItem)
	return val
}

// shard wraps a Map with cache-line padding to avoid false sharing between
// independent shards during concurrent writes.
type shard[K comparable, V any] struct {
	m Map[K, V]
	_ cpu.CacheLinePad
}

// ShardedMap is a 64-shard concurrent map with lock-free reads, suited for
// append-mostly global read-mostly caches. Each shard has its own write lock,
// table, and 64-item slab, reducing write contention and rehash pauses on
// high-core-count builds. The zero value is ready to use. A ShardedMap must not
// be copied after first use.
//
// Like Map, items are allocated from immutable 64-item slabs and reused by
// pointer across rehashes, so overwritten or deleted K/V values remain pinned
// as long as any neighbor in the same slab stays live, until all entries in
// that slab drop or Clear is called.
type ShardedMap[K comparable, V any] struct {
	shards [numShards]shard[K, V]
}

// Load returns the value stored for key, if present.
func (m *ShardedMap[K, V]) Load(key K) (V, bool) {
	h := maphash.Comparable(seed, key)
	t := m.shards[h>>(64-shardShift)].m.table.Load()
	if t == nil {
		var zero V
		return zero, false
	}
	return t.load(h, key)
}

// Store sets the value for key. Overwriting an existing key allocates a new
// immutable slab item; the replaced value remains reachable until every live
// entry in its original slab is dropped or Clear is called.
func (m *ShardedMap[K, V]) Store(key K, val V) {
	h := maphash.Comparable(seed, key)
	m.shards[h>>(64-shardShift)].m.store(h, key, val, shardedSlabSize)
}

// LoadOrStore returns the existing value for key if present, with loaded true.
// Otherwise it stores and returns val, with loaded false.
func (m *ShardedMap[K, V]) LoadOrStore(key K, val V) (V, bool) {
	h := maphash.Comparable(seed, key)
	return m.shards[h>>(64-shardShift)].m.loadOrStore(h, key, val, shardedSlabSize)
}

// Delete removes key from the map if present. Because items are immutable and
// slab-allocated, the deleted key and value stay reachable while any neighbor
// in the same slab remains live, until all entries in that slab drop or Clear
// is called.
func (m *ShardedMap[K, V]) Delete(key K) {
	h := maphash.Comparable(seed, key)
	m.shards[h>>(64-shardShift)].m.deleteKey(h, key, shardedSlabSize)
}

// Update atomically inspects and optionally replaces the entry for key while
// holding its shard write lock. fn receives the current value and whether key
// is present (treating tombstones as not present), and returns the value to
// return and whether to store it. fn must not call mutating methods on the same
// map.
func (m *ShardedMap[K, V]) Update(key K, fn func(cur V, ok bool) (V, bool)) V {
	h := maphash.Comparable(seed, key)
	return m.shards[h>>(64-shardShift)].m.update(h, key, fn, shardedSlabSize)
}

// Clear removes all entries from the map. It is safe to call concurrently with
// Load; in-flight readers finish probing each shard's previous immutable table.
func (m *ShardedMap[K, V]) Clear() {
	for i := range m.shards {
		m.shards[i].m.Clear()
	}
}
