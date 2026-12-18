// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjautil

import (
	"bytes"
	"hash/maphash"
	"slices"
	"sync"

	"golang.org/x/sys/cpu"
)

const (
	valueTableShards = 64

	// valueArenaInitialBlock and valueArenaMaxBlock bound the slabs that
	// hold distinct interned values in each shard.
	valueArenaInitialBlock = 1024
	valueArenaMaxBlock     = 32 * 1024
)

// valueTable keeps one copy of each distinct variable name and value of the
// parsed files, which repeat the same cflags, defines and include_dirs in
// thousands of files. It is scoped to ManifestParser.Load and released when
// loading finishes so its hash maps are not retained for the rest of the build.
type valueTable struct {
	seed   maphash.Seed
	_      cpu.CacheLinePad
	shards [valueTableShards]valueShard
}

// valueShard holds one mutex-protected partition of a valueTable.
type valueShard struct {
	mu    sync.Mutex
	m     map[uint64][]byte
	arena bumpArena[byte]
	_     cpu.CacheLinePad
}

// newValueTable creates an empty valueTable with a fresh hash seed.
func newValueTable() *valueTable {
	return &valueTable{seed: maphash.MakeSeed()}
}

// copyBytes copies b into the shard's byte arena, or into its own clipped slice
// when b is at least valueArenaMaxBlock so large values do not displace a
// partially filled slab.
func (s *valueShard) copyBytes(b []byte) []byte {
	if len(b) >= valueArenaMaxBlock {
		return slices.Clip(bytes.Clone(b))
	}
	if s.arena.maxBlock == 0 {
		s.arena = bumpArena[byte]{
			initialBlock: valueArenaInitialBlock,
			maxBlock:     valueArenaMaxBlock,
		}
	}
	return freezeBytes(&s.arena, b)
}

// intern returns a copy of b that is shared with every earlier call for the
// same bytes. Callers must not modify the returned slice.
func (t *valueTable) intern(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	if t == nil {
		return slices.Clip(bytes.Clone(b))
	}

	// Look up the hashed bytes in the corresponding shard.
	h := maphash.Bytes(t.seed, b)
	s := &t.shards[h&(valueTableShards-1)]
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[h]
	if ok && bytes.Equal(v, b) {
		return v
	}

	// Copy distinct bytes into the shard arena and record them unless a hash
	// collision already occupies the slot.
	v = s.copyBytes(b)
	if ok {
		return v
	}
	if s.m == nil {
		s.m = make(map[uint64][]byte)
	}
	s.m[h] = v
	return v
}
