// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package shardmap provides a concurrent map made of RWMutex-protected
// shards of plain typed Go maps.
//
// Unlike sync.Map, it does not box keys and values into interfaces and
// does not allocate a node per entry, so a map of many entries is a few
// large allocations rather than millions of small ones that the garbage
// collector has to mark one by one.
package shardmap

import (
	"hash/maphash"
	"sync"

	"golang.org/x/sys/cpu"
)

// numShards is the number of shards. It must be a power of 2.
//
// A writer blocks all readers of its shard, so with many more goroutines
// than shards, inserts of new keys stall lookups of present ones. 1024
// shards keep that rare on 128+ CPUs, at ~96 KiB per Map.
const numShards = 1024

// seed is the hash seed of all Maps.
var seed = maphash.MakeSeed()

// Map is a concurrent map from K to V. The zero value is an empty map
// ready to use. A Map must not be copied after first use.
type Map[K comparable, V any] struct {
	shards [numShards]shard[K, V]
}

type shard[K comparable, V any] struct {
	mu sync.RWMutex
	m  map[K]V
	_  cpu.CacheLinePad
}

func (m *Map[K, V]) shard(k K) *shard[K, V] {
	h := maphash.Comparable(seed, k)
	return &m.shards[h&(numShards-1)]
}

// Load returns the value stored for k, if any.
func (m *Map[K, V]) Load(k K) (V, bool) {
	s := m.shard(k)
	s.mu.RLock()
	v, ok := s.m[k]
	s.mu.RUnlock()
	return v, ok
}

// LoadOrStore returns the value stored for k if present, with loaded
// true. Otherwise it stores and returns v, with loaded false.
func (m *Map[K, V]) LoadOrStore(k K, v V) (actual V, loaded bool) {
	s := m.shard(k)
	s.mu.RLock()
	actual, loaded = s.m[k]
	s.mu.RUnlock()
	if loaded {
		return actual, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if actual, loaded = s.m[k]; loaded {
		return actual, true
	}
	if s.m == nil {
		s.m = make(map[K]V)
	}
	s.m[k] = v
	return v, false
}

// Store sets the value for k.
func (m *Map[K, V]) Store(k K, v V) {
	s := m.shard(k)
	s.mu.Lock()
	if s.m == nil {
		s.m = make(map[K]V)
	}
	s.m[k] = v
	s.mu.Unlock()
}

// Len returns the number of entries. It is not a snapshot if the map is
// modified concurrently.
func (m *Map[K, V]) Len() int {
	n := 0
	for i := range m.shards {
		s := &m.shards[i]
		s.mu.RLock()
		n += len(s.m)
		s.mu.RUnlock()
	}
	return n
}
