// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blobstore

import (
	"sync"

	"go.chromium.org/build/hashigo/digest"
)

// defaultTranslationRows caps one generation of the translation cache at this
// many blobs (~512K across both generations; cache misses fall back to hashing).
const defaultTranslationRows = 256 * 1024

// translationShards is the number of independently locked cache shards.
const translationShards = 64

// fnDigest keys the translation cache: the same content has a distinct
// digest under every configured function, and each of them maps to the
// shared row.
type fnDigest struct {
	fn digest.Function
	d  digest.Digest
}

// translationRow holds one blob's digest under every configured function,
// indexed by the function's position in translationCache.fns. All fnDigest
// keys of the same blob share one row.
type translationRow []digest.Digest

// translationShard is one lock domain of the cache. It holds up to two
// generations of keys. Inserts go to cur, and when cur reaches the shard's
// key quota, it becomes prev and a fresh cur starts. A prev hit is inserted
// into cur again, under the same quota, so hot blobs survive rotation.
type translationShard struct {
	mu   sync.RWMutex
	cur  map[fnDigest]translationRow
	prev map[fnDigest]translationRow
}

// translationCache is an in-memory map from any configured function's digest
// of a blob to the blob's digests under all configured functions. installAll
// fills it with the digests it already has, and AllDigests and
// TranslateDigest answer from it without reading the blob. It is safe for
// concurrent use.
type translationCache struct {
	fns []digest.Function
	// index maps each function in fns to its position.
	index map[digest.Function]int
	// shardRows is the per-shard, per-generation row quota derived from
	// defaultTranslationRows. Each row occupies len(fns) keys, so a
	// generation of a shard holds up to shardRows*len(fns) keys.
	shardRows int
	shards    [translationShards]translationShard
}

// newTranslationCache returns a cache for the given configured functions, or
// nil when only one function is configured: with a single function there is
// nothing to translate, and the nil receiver's methods are no-ops.
func newTranslationCache(fns []digest.Function) *translationCache {
	// Skip the cache if there is nothing to translate.
	if len(fns) <= 1 {
		return nil
	}

	// Index the functions and allocate the shards.
	index := make(map[digest.Function]int, len(fns))
	for i, fn := range fns {
		index[fn] = i
	}
	c := &translationCache{
		fns:       fns,
		index:     index,
		shardRows: max(defaultTranslationRows/translationShards, 1),
	}
	for i := range c.shards {
		c.shards[i].cur = make(map[fnDigest]translationRow)
	}
	return c
}

// shardFor picks the shard for a key from the first two hex characters of
// the digest hash, which are uniformly distributed.
func (c *translationCache) shardFor(key fnDigest) *translationShard {
	h := key.d.Hash
	if len(h) < 2 {
		return &c.shards[0]
	}
	return &c.shards[(hexVal(h[0])<<4|hexVal(h[1]))%translationShards]
}

// hexVal decodes one lowercase hex character; non-hex input maps to 0.
func hexVal(b byte) int {
	switch {
	case b >= '0' && b <= '9':
		return int(b - '0')
	case b >= 'a' && b <= 'f':
		return int(b-'a') + 10
	}
	return 0
}

// record remembers a blob's digests, given under every configured function.
// It ignores a map that lacks a configured function.
func (c *translationCache) record(digests map[digest.Function]digest.Digest) {
	if c == nil {
		return
	}

	// Build the row in configuration order.
	row := make(translationRow, len(c.fns))
	for i, fn := range c.fns {
		d, ok := digests[fn]
		if !ok {
			return
		}
		row[i] = d
	}

	// Make the row reachable from each of the blob's digests.
	for i, fn := range c.fns {
		c.insert(fnDigest{fn, row[i]}, row)
	}
}

// insert stores one key -> row mapping in the key's shard.
func (c *translationCache) insert(key fnDigest, row translationRow) {
	s := c.shardFor(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	c.insertLocked(s, key, row)
}

// insertLocked stores one key -> row mapping in the current generation of
// shard s, whose lock the caller holds, and rotates the shard's generations
// when cur is full.
func (c *translationCache) insertLocked(s *translationShard, key fnDigest, row translationRow) {
	s.cur[key] = row
	// Each row lands in cur once per configured function (spread across
	// shards), so a shard's key count approximates rows * len(fns) / shards.
	if len(s.cur) >= c.shardRows*len(c.fns) {
		s.prev = s.cur
		s.cur = make(map[fnDigest]translationRow)
	}
}

// lookupRow returns the row for (fn, d), promoting prev-generation hits into
// the current generation.
func (c *translationCache) lookupRow(fn digest.Function, d digest.Digest) (translationRow, bool) {
	if c == nil {
		return nil, false
	}

	// Look in the current generation under the read lock.
	key := fnDigest{fn, d}
	s := c.shardFor(key)
	s.mu.RLock()
	row, ok := s.cur[key]
	s.mu.RUnlock()
	if ok {
		return row, true
	}

	// Look in the previous generation, and promote a hit. Look in the current
	// one again first, because another caller may have promoted the key
	// between the two locks.
	s.mu.Lock()
	defer s.mu.Unlock()
	if row, ok := s.cur[key]; ok {
		return row, true
	}
	row, ok = s.prev[key]
	if !ok {
		return nil, false
	}
	c.insertLocked(s, key, row)
	return row, true
}

// lookup translates (fromFn, d) to the blob's digest under toFn, if cached.
func (c *translationCache) lookup(fromFn digest.Function, d digest.Digest, toFn digest.Function) (digest.Digest, bool) {
	if c == nil {
		return digest.Digest{}, false
	}
	i, ok := c.index[toFn]
	if !ok {
		return digest.Digest{}, false
	}
	row, ok := c.lookupRow(fromFn, d)
	if !ok {
		return digest.Digest{}, false
	}
	return row[i], true
}

// lookupAll returns the blob's digest under every configured function, if
// cached. The returned map is freshly allocated and owned by the caller.
func (c *translationCache) lookupAll(fn digest.Function, d digest.Digest) (map[digest.Function]digest.Digest, bool) {
	if c == nil {
		return nil, false
	}
	row, ok := c.lookupRow(fn, d)
	if !ok {
		return nil, false
	}
	m := make(map[digest.Function]digest.Digest, len(c.fns))
	for i, f := range c.fns {
		m[f] = row[i]
	}
	return m, true
}

// evict removes (fn, d) and every sibling key of its cached row from both
// generations of the cache.
func (c *translationCache) evict(fn digest.Function, d digest.Digest) {
	if c == nil {
		return
	}
	fnIdx, ok := c.index[fn]
	if !ok {
		return
	}

	// Remove (fn, d) from its shard and capture its row if present.
	key := fnDigest{fn, d}
	s := c.shardFor(key)
	s.mu.Lock()
	row := s.cur[key]
	if row == nil {
		row = s.prev[key]
	}
	delete(s.cur, key)
	delete(s.prev, key)
	s.mu.Unlock()

	// Remove sibling keys that still reference a row containing (fn, d).
	if row == nil {
		return
	}
	for i, f := range c.fns {
		sibKey := fnDigest{f, row[i]}
		if sibKey == key {
			continue
		}
		sib := c.shardFor(sibKey)
		sib.mu.Lock()
		if r, ok := sib.cur[sibKey]; ok && r[fnIdx] == d {
			delete(sib.cur, sibKey)
		}
		if r, ok := sib.prev[sibKey]; ok && r[fnIdx] == d {
			delete(sib.prev, sibKey)
		}
		sib.mu.Unlock()
	}
}
