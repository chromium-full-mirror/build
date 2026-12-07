// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blobstore

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"sync"
	"testing"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"
)

// testFns returns the three-function set used by the translation-cache tests.
func testFns(t testing.TB) []digest.Function {
	t.Helper()
	return []digest.Function{
		digest.SHA256,
		mustFn(t, repb.DigestFunction_GITSHA1),
		mustFn(t, repb.DigestFunction_BLAKE3),
	}
}

// digestsUnder computes data's digest under every function in fns.
func digestsUnder(fns []digest.Function, data []byte) map[digest.Function]digest.Digest {
	m := make(map[digest.Function]digest.Digest, len(fns))
	for _, fn := range fns {
		m[fn] = fn.FromBytes(data)
	}
	return m
}

// TestTranslationCache_RecordAndLookup checks that a recorded blob's digests
// can be looked up by its digest under every configured function, and that an
// unrecorded digest misses.
func TestTranslationCache_RecordAndLookup(t *testing.T) {
	// Record a blob.
	fns := testFns(t)
	c := newTranslationCache(fns)
	digests := digestsUnder(fns, []byte("abc"))
	c.record(digests)

	// Look it up by every function.
	for _, from := range fns {
		m, ok := c.lookupAll(from, digests[from])
		if !ok {
			t.Fatalf("lookupAll(%s): miss", from)
		}
		if got, want := m, digests; !maps.Equal(got, want) {
			t.Errorf("lookupAll(%s) = %v, want %v", from, got, want)
		}
	}

	// Look up an unrecorded digest.
	other := digest.SHA256.FromBytes([]byte("not recorded"))
	if _, ok := c.lookupAll(digest.SHA256, other); ok {
		t.Errorf("lookupAll of unrecorded digest: hit, want miss")
	}
}

// TestTranslationCache_Lookup checks that lookup translates a recorded
// blob's digest between every pair of configured functions, and misses for an
// unrecorded digest and an unconfigured target function.
func TestTranslationCache_Lookup(t *testing.T) {
	// Record a blob.
	fns := testFns(t)
	c := newTranslationCache(fns)
	digests := digestsUnder(fns, []byte("abc"))
	c.record(digests)

	// Look it up from and to every function, including identity pairs.
	for _, from := range fns {
		for _, to := range fns {
			got, ok := c.lookup(from, digests[from], to)
			if !ok {
				t.Fatalf("lookup(%s, %s, %s): miss", from, digests[from], to)
			}
			if want := digests[to]; got != want {
				t.Errorf("lookup(%s -> %s) = %v, want %v", from, to, got, want)
			}
		}
	}

	// Look up an unrecorded digest and an unconfigured target function.
	other := digest.SHA256.FromBytes([]byte("not recorded"))
	if _, ok := c.lookup(digest.SHA256, other, fns[1]); ok {
		t.Errorf("lookup of unrecorded digest: hit, want miss")
	}
	md5 := mustFn(t, repb.DigestFunction_MD5)
	if _, ok := c.lookup(digest.SHA256, digests[digest.SHA256], md5); ok {
		t.Errorf("lookup with unconfigured target function: hit, want miss")
	}
}

// TestTranslationCache_IncompleteRecordIgnored verifies that a digests map
// missing a configured function is not recorded.
func TestTranslationCache_IncompleteRecordIgnored(t *testing.T) {
	fns := testFns(t)
	c := newTranslationCache(fns)
	digests := digestsUnder(fns, []byte("abc"))
	delete(digests, fns[2])
	c.record(digests)
	if _, ok := c.lookupAll(fns[0], digests[fns[0]]); ok {
		t.Errorf("lookupAll after incomplete record: hit, want miss")
	}
}

// TestTranslationCache_RotationAndPromotion fills one shard past its quota
// and checks that a rotated-out entry still hits (served from the previous
// generation and promoted), while an entry that isn't looked up is gone
// after two rotations.
func TestTranslationCache_RotationAndPromotion(t *testing.T) {
	// Shrink the quota so the test fills generations quickly.
	fns := testFns(t)
	c := newTranslationCache(fns)
	c.shardRows = 4

	// Record an entry and fill its shard until it rotates once.
	digests := digestsUnder(fns, []byte("first"))
	c.record(digests)
	key := fnDigest{fns[0], digests[fns[0]]}
	shard := c.shardFor(key)
	for i := 0; shard.prev == nil; i++ {
		if i > 100000 {
			t.Fatal("shard never rotated")
		}
		c.record(digestsUnder(fns, fmt.Appendf(nil, "filler-%d", i)))
	}
	if _, inCur := shard.cur[key]; inCur {
		t.Fatalf("first entry still in cur after rotation; test premise broken")
	}

	// Check that the entry is served from prev and promoted into cur.
	got, ok := c.lookupAll(fns[0], digests[fns[0]])
	if !ok {
		t.Fatalf("lookupAll after one rotation: miss, want prev-generation hit")
	}
	if want := digests; !maps.Equal(got, want) {
		t.Errorf("lookupAll after one rotation = %v, want %v", got, want)
	}
	if _, inCur := shard.cur[key]; !inCur {
		t.Errorf("prev-generation hit was not promoted into cur")
	}

	// Record another entry, then fillers without lookups (so without
	// promotion) until the entry is in neither generation.
	stale := digestsUnder(fns, []byte("stale"))
	c.record(stale)
	staleKey := fnDigest{fns[0], stale[fns[0]]}
	staleShard := c.shardFor(staleKey)
	present := func() bool {
		if _, ok := staleShard.cur[staleKey]; ok {
			return true
		}
		_, ok := staleShard.prev[staleKey]
		return ok
	}
	for i := 0; present(); i++ {
		if i > 100000 {
			t.Fatal("stale entry never rotated out")
		}
		c.record(digestsUnder(fns, fmt.Appendf(nil, "evict-%d", i)))
	}

	// Check that it misses.
	if _, ok := c.lookupAll(fns[0], stale[fns[0]]); ok {
		t.Errorf("entry survived rotation without promotion; want miss")
	}
}

// cachedKeys returns the number of keys in both generations of every shard of
// c.
func cachedKeys(c *translationCache) int {
	n := 0
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.RLock()
		n += len(s.cur) + len(s.prev)
		s.mu.RUnlock()
	}
	return n
}

// TestTranslationCache_StaysBounded records blobs and, after each record,
// looks up every blob recorded so far, so that lookups keep promoting entries
// of the previous generation. It checks that the cache never holds more keys
// than two full generations of every shard.
func TestTranslationCache_StaysBounded(t *testing.T) {
	// Shrink the quota to one row per shard and generation.
	fns := testFns(t)
	c := newTranslationCache(fns)
	c.shardRows = 1
	limit := 2 * translationShards * c.shardRows * len(fns)

	// Record more blobs than the cache can hold, looking up all of them
	// after each record.
	var recorded []digest.Digest
	for i := range 400 {
		digests := digestsUnder(fns, fmt.Appendf(nil, "blob-%d", i))
		c.record(digests)
		recorded = append(recorded, digests[fns[0]])
		for _, d := range recorded {
			c.lookupAll(fns[0], d)
		}

		// Check the size of the cache.
		if got := cachedKeys(c); got > limit {
			t.Fatalf("after %d blobs, the cache holds %d keys, want <= %d", i+1, got, limit)
		}
	}
}

// TestTranslationCache_NilNoOps checks that newTranslationCache returns nil
// for a single function, and that every method of a nil cache is a no-op.
func TestTranslationCache_NilNoOps(t *testing.T) {
	if c := newTranslationCache([]digest.Function{digest.SHA256}); c != nil {
		t.Fatalf("newTranslationCache(single fn) = %v, want nil", c)
	}
	var c *translationCache
	d := digest.SHA256.FromBytes([]byte("abc"))
	c.record(map[digest.Function]digest.Digest{digest.SHA256: d})
	c.evict(digest.SHA256, d)
	if _, ok := c.lookup(digest.SHA256, d, digest.SHA256); ok {
		t.Errorf("nil cache lookup: hit, want miss")
	}
	if _, ok := c.lookupAll(digest.SHA256, d); ok {
		t.Errorf("nil cache lookupAll: hit, want miss")
	}
}

// TestTranslationCache_Concurrent records and looks up blobs from several
// goroutines, for the race detector, and checks that every recorded blob
// hits afterwards. The 1600 blobs are far below the default quota, so no
// shard rotates.
func TestTranslationCache_Concurrent(t *testing.T) {
	// Record and look up blobs concurrently.
	fns := testFns(t)
	c := newTranslationCache(fns)
	const workers = 8
	const perWorker = 200
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for i := range perWorker {
				digests := digestsUnder(fns, fmt.Appendf(nil, "blob-%d-%d", w, i))
				c.record(digests)
				got, ok := c.lookupAll(fns[0], digests[fns[0]])
				if want := digests; !ok || !maps.Equal(got, want) {
					t.Errorf("worker %d: lookupAll after record = %v, %v; want %v, true", w, got, ok, want)
					return
				}
			}
		})
	}
	wg.Wait()

	// Check that every blob is still there.
	for w := range workers {
		for i := range perWorker {
			digests := digestsUnder(fns, fmt.Appendf(nil, "blob-%d-%d", w, i))
			if _, ok := c.lookupAll(fns[1], digests[fns[1]]); !ok {
				t.Fatalf("blob-%d-%d not found after all workers finished", w, i)
			}
		}
	}
}

// removeAllLinks deletes the blob's on-disk file under every configured
// function, so any answer that still comes back must come from memory.
func removeAllLinks(t *testing.T, cas *ContentAddressableStorage, digests map[digest.Function]digest.Digest) {
	t.Helper()
	for fn, d := range digests {
		if err := os.Remove(cas.Path(fn, d)); err != nil {
			t.Fatalf("remove %s blob: %v", fn, err)
		}
	}
}

// TestTranslateDigest_AnswersWithoutIO stores a blob, deletes every file of
// it, and checks that TranslateDigest still answers from the cache.
func TestTranslateDigest_AnswersWithoutIO(t *testing.T) {
	// Store a blob and delete its files.
	fns := testFns(t)
	cas := newMultiFnCAS(t, fns...)
	data := []byte("translate me")
	if _, err := cas.Put(digest.SHA256, data); err != nil {
		t.Fatalf("Put: %v", err)
	}
	digests := digestsUnder(fns, data)
	removeAllLinks(t, cas, digests)

	// Translate its digest from and to every function.
	for _, from := range fns {
		for _, to := range fns {
			got, err := cas.TranslateDigest(from, digests[from], to)
			if err != nil {
				t.Fatalf("TranslateDigest(%s -> %s): %v", from, to, err)
			}
			if want := digests[to]; got != want {
				t.Errorf("TranslateDigest(%s -> %s) = %v, want %v", from, to, got, want)
			}
		}
	}
}

// TestAllDigests_AnswersWithoutIO stores a blob, deletes every file of it,
// and checks that AllDigests still answers from the cache.
func TestAllDigests_AnswersWithoutIO(t *testing.T) {
	// Store a blob and delete its files.
	fns := testFns(t)
	cas := newMultiFnCAS(t, fns...)
	data := []byte("all digests")
	if _, err := cas.Put(fns[1], data); err != nil {
		t.Fatalf("Put: %v", err)
	}
	digests := digestsUnder(fns, data)
	removeAllLinks(t, cas, digests)

	// Ask for its digests by each of them.
	for _, from := range fns {
		got, err := cas.AllDigests(from, digests[from])
		if err != nil {
			t.Fatalf("AllDigests(%s): %v", from, err)
		}
		if want := digests; !maps.Equal(got, want) {
			t.Errorf("AllDigests(%s) = %v, want %v", from, got, want)
		}
	}
}

// TestAllDigests_FallbackRecords checks that an AllDigests call that misses
// the cache records the blob's digests: after it read the blob, the blob's
// files can disappear and AllDigests still answers.
func TestAllDigests_FallbackRecords(t *testing.T) {
	// Store a blob.
	fns := testFns(t)
	cas := newMultiFnCAS(t, fns...)
	data := []byte("fallback")
	if _, err := cas.Put(digest.SHA256, data); err != nil {
		t.Fatalf("Put: %v", err)
	}
	digests := digestsUnder(fns, data)

	// Drop the in-memory cache (fresh instance) but keep the files, so that
	// the first AllDigests reads the blob.
	cas.translations = newTranslationCache(cas.fns)
	got, err := cas.AllDigests(fns[0], digests[fns[0]])
	if err != nil {
		t.Fatalf("AllDigests via fallback: %v", err)
	}
	if want := digests; !maps.Equal(got, want) {
		t.Errorf("AllDigests via fallback = %v, want %v", got, want)
	}

	// Delete the blob's files and ask again.
	removeAllLinks(t, cas, digests)
	got, err = cas.AllDigests(fns[1], digests[fns[1]])
	if err != nil {
		t.Fatalf("AllDigests after fallback recording: %v", err)
	}
	if want := digests; !maps.Equal(got, want) {
		t.Errorf("AllDigests after fallback recording = %v, want %v", got, want)
	}
}

// TestTranslateDigest_FallbackRecords checks that a TranslateDigest that
// misses the cache records the blob's digests: after it read the blob, the
// blob's files can disappear and translation still answers.
func TestTranslateDigest_FallbackRecords(t *testing.T) {
	// Store a blob.
	fns := testFns(t)
	cas := newMultiFnCAS(t, fns...)
	data := []byte("fallback")
	if _, err := cas.Put(digest.SHA256, data); err != nil {
		t.Fatalf("Put: %v", err)
	}
	digests := digestsUnder(fns, data)

	// Drop the in-memory cache (fresh instance) but keep the files, so the
	// first TranslateDigest must take the AllDigests fallback.
	cas.translations = newTranslationCache(cas.fns)
	got, err := cas.TranslateDigest(fns[0], digests[fns[0]], fns[2])
	if err != nil {
		t.Fatalf("TranslateDigest via fallback: %v", err)
	}
	if want := digests[fns[2]]; got != want {
		t.Errorf("TranslateDigest via fallback = %v, want %v", got, want)
	}

	// Delete the blob's files and translate again.
	removeAllLinks(t, cas, digests)
	got, err = cas.TranslateDigest(fns[1], digests[fns[1]], fns[0])
	if err != nil {
		t.Fatalf("TranslateDigest after fallback recording: %v", err)
	}
	if want := digests[fns[0]]; got != want {
		t.Errorf("TranslateDigest after fallback recording = %v, want %v", got, want)
	}
}

// TestTranslationCache_Evict checks that evict removes the target key and all
// sibling keys of its row from both generations of the cache.
func TestTranslationCache_Evict(t *testing.T) {
	// Record a blob and evict it from cur.
	fns := testFns(t)
	c := newTranslationCache(fns)
	c.shardRows = 2
	digests := digestsUnder(fns, []byte("evict-cur"))
	c.record(digests)
	c.evict(fns[1], digests[fns[1]])
	for _, fn := range fns {
		if _, ok := c.lookupAll(fn, digests[fn]); ok {
			t.Errorf("lookupAll(%s) after cur evict: hit, want miss", fn)
		}
	}

	// Record a second blob, rotate its target shard into prev, and evict it.
	prevDigests := digestsUnder(fns, []byte("evict-prev"))
	c.record(prevDigests)
	key := fnDigest{fns[0], prevDigests[fns[0]]}
	shard := c.shardFor(key)
	for i := 0; shard.prev == nil; i++ {
		if i > 100000 {
			t.Fatal("shard never rotated")
		}
		c.record(digestsUnder(fns, fmt.Appendf(nil, "evict-fill-%d", i)))
	}
	c.evict(fns[0], prevDigests[fns[0]])
	for _, fn := range fns {
		if _, ok := c.lookupAll(fn, prevDigests[fn]); ok {
			t.Errorf("lookupAll(%s) after prev evict: hit, want miss", fn)
		}
	}
}

// TestDelete_EvictsTranslationCache checks that Delete evicts the blob's row
// from the translation cache so TranslateDigest restores a deleted target link
// instead of returning a digest whose file is missing on disk.
func TestDelete_EvictsTranslationCache(t *testing.T) {
	// Store a blob under all configured functions, then delete its GITSHA1 link.
	fns := testFns(t)
	fromFn, toFn := fns[0], fns[1]
	cas := newMultiFnCAS(t, fns...)
	data := []byte("delete-evicts-cache")
	if _, err := cas.Put(fromFn, data); err != nil {
		t.Fatalf("Put: %v", err)
	}
	fd := fromFn.FromBytes(data)
	td := toFn.FromBytes(data)
	if err := cas.Delete(toFn, td); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	// Translating from the deleted digest must fail with MissingBlobsError.
	if _, err := cas.TranslateDigest(toFn, td, fromFn); err == nil {
		t.Fatalf("TranslateDigest from deleted digest succeeded, want MissingBlobsError")
	} else if _, ok := errors.AsType[*MissingBlobsError](err); !ok {
		t.Errorf("TranslateDigest from deleted digest error = %T (%v), want *MissingBlobsError", err, err)
	}

	// Translating from a surviving digest must restore the deleted link on disk.
	got, err := cas.TranslateDigest(fromFn, fd, toFn)
	if err != nil {
		t.Fatalf("TranslateDigest(%s -> %s) after Delete: %v", fromFn, toFn, err)
	}
	if got != td {
		t.Errorf("TranslateDigest(%s -> %s) = %v, want %v", fromFn, toFn, got, td)
	}
	gotBytes, err := cas.Get(toFn, got)
	if err != nil {
		t.Fatalf("Get(%s) after TranslateDigest: %v", toFn, err)
	}
	if !bytes.Equal(gotBytes, data) {
		t.Errorf("Get(%s) = %q, want %q", toFn, gotBytes, data)
	}
}
