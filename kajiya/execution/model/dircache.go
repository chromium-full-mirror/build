// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package model

import (
	"sync"
	"sync/atomic"

	"github.com/hashicorp/golang-lru/v2/simplelru"

	"go.chromium.org/build/hashigo/digest"
)

// dirCacheShards is the number of DirectoryCache shards (a power of two) to
// reduce lock contention across concurrent LoadInputTree calls.
const dirCacheShards = 64

// dirCacheShardMaxEntries bounds total directory entries (1 + files + dirs +
// symlinks) per shard (~4M entries across all 64 shards).
const dirCacheShardMaxEntries = 65536

// dirCacheKey identifies a Directory blob. It includes the digest function,
// because the same hash can name different blobs under different functions.
type dirCacheKey struct {
	fn digest.Function
	d  digest.Digest
}

// cachedDirectory holds a parsed KajiyaDirectory, its cache entry weight, and
// whether all of its files have been verified present in the cache's CAS.
type cachedDirectory struct {
	dir          *KajiyaDirectory
	weight       int
	filesPresent atomic.Bool
}

// dirCacheShard is one mutex-protected, weight-bounded LRU shard.
type dirCacheShard struct {
	mu         sync.Mutex
	lru        *simplelru.LRU[dirCacheKey, *cachedDirectory]
	used       int
	maxEntries int
}

// directoryWeight returns the cache weight of kd: 1 for the directory itself
// plus all of its file, subdirectory, and symlink entries.
func directoryWeight(kd *KajiyaDirectory) int {
	return 1 + len(kd.Files) + len(kd.Dirs) + len(kd.Symlinks)
}

// DirectoryCache is a concurrent, weight-bounded LRU cache of parsed input
// directories for a single CAS (entries remember when all files were verified
// present in that CAS). A nil *DirectoryCache caches nothing.
type DirectoryCache struct {
	shards [dirCacheShards]dirCacheShard
}

// NewDirectoryCache returns an empty DirectoryCache with the default per-shard
// entry budget.
func NewDirectoryCache() *DirectoryCache {
	return newDirectoryCacheWithShardLimit(dirCacheShardMaxEntries)
}

// newDirectoryCacheWithShardLimit returns an empty DirectoryCache where each
// shard holds at most maxEntriesPerShard total directory entries.
func newDirectoryCacheWithShardLimit(maxEntriesPerShard int) *DirectoryCache {
	dc := &DirectoryCache{}
	for i := range dc.shards {
		shard := &dc.shards[i]
		shard.maxEntries = maxEntriesPerShard
		// simplelru.NewLRU fails only for a size <= 0.
		c, err := simplelru.NewLRU(maxEntriesPerShard, func(_ dirCacheKey, entry *cachedDirectory) {
			shard.used -= entry.weight
		})
		if err != nil {
			panic(err)
		}
		shard.lru = c
	}
	return dc
}

// dirShardIndex returns the index of the shard of a DirectoryCache for the
// digest with the given hex hash. Digest hashes are uniformly distributed,
// so FNV-1a over their first bytes spreads them evenly over the shards
// without allocating.
func dirShardIndex(hash string) uint32 {
	const (
		offset32 = 2166136261
		prime32  = 16777619
	)
	h := uint32(offset32)
	for i := range min(len(hash), 8) {
		h ^= uint32(hash[i])
		h *= prime32
	}
	return h & (dirCacheShards - 1)
}

// loadEntry returns the cached entry for digest d under fn, if any.
func (dc *DirectoryCache) loadEntry(fn digest.Function, d digest.Digest) (*cachedDirectory, bool) {
	if dc == nil {
		return nil, false
	}
	shard := &dc.shards[dirShardIndex(d.Hash)]
	shard.mu.Lock()
	entry, ok := shard.lru.Get(dirCacheKey{fn, d})
	shard.mu.Unlock()
	return entry, ok
}

// load returns the cached directory with digest d under fn, if any.
func (dc *DirectoryCache) load(fn digest.Function, d digest.Digest) (*KajiyaDirectory, bool) {
	entry, ok := dc.loadEntry(fn, d)
	if !ok {
		return nil, false
	}
	return entry.dir, true
}

// storeEntry caches kd under (fn, d) and returns its cache entry, or nil if dc
// is nil or kd exceeds the shard budget. If (fn, d) is already cached, it
// returns the existing entry so verified file presence is preserved.
func (dc *DirectoryCache) storeEntry(fn digest.Function, d digest.Digest, kd *KajiyaDirectory) *cachedDirectory {
	if dc == nil {
		return nil
	}
	weight := directoryWeight(kd)
	shard := &dc.shards[dirShardIndex(d.Hash)]
	if weight > shard.maxEntries {
		return nil
	}
	key := dirCacheKey{fn, d}
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if existing, ok := shard.lru.Get(key); ok {
		return existing
	}
	entry := &cachedDirectory{dir: kd, weight: weight}
	shard.lru.Add(key, entry)
	shard.used += weight
	for shard.used > shard.maxEntries {
		if _, _, ok := shard.lru.RemoveOldest(); !ok {
			break
		}
	}
	return entry
}

// store caches kd as the directory with digest d under fn.
func (dc *DirectoryCache) store(fn digest.Function, d digest.Digest, kd *KajiyaDirectory) {
	dc.storeEntry(fn, d, kd)
}
