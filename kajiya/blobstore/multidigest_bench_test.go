// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blobstore

import (
	"bytes"
	"encoding/hex"
	"hash"
	"io"
	"sync"
	"testing"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"
)

// benchFns returns the digest functions that the multi-digest benchmark
// hashes under: SHA-256, GITSHA1 and BLAKE3.
func benchFns(tb testing.TB) []digest.Function {
	tb.Helper()
	return []digest.Function{
		digest.SHA256,
		mustFn(tb, repb.DigestFunction_GITSHA1),
		mustFn(tb, repb.DigestFunction_BLAKE3),
	}
}

// benchSizes are the blob sizes of the multi-digest benchmark. Most blobs in
// a build's CAS are small (source files, object files), with a long tail of
// large outputs.
var benchSizes = []struct {
	name string
	size int
}{
	{"1kb", 1 << 10},
	{"16kb", 16 << 10},
	{"256kb", 256 << 10},
	{"4mb", 4 << 20},
}

// benchData returns n bytes of deterministic content without long runs of
// repeated bytes.
func benchData(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		// Compute in uint32: the constant overflows int on 32-bit platforms.
		b[i] = byte(uint32(i)*2654435761 + uint32(i)>>3)
	}
	return b
}

// serialFromBytes hashes data under each function in turn with the one-shot
// FromBytes, which is how the CAS hashes a blob in memory.
func serialFromBytes(fns []digest.Function, data []byte) map[digest.Function]digest.Digest {
	out := make(map[digest.Function]digest.Digest, len(fns))
	for _, f := range fns {
		out[f] = f.FromBytes(data)
	}
	return out
}

// serialMultiWriter hashes data in one pass through an io.MultiWriter over
// streaming hashers, which is how the CAS hashes a file.
func serialMultiWriter(fns []digest.Function, data []byte) map[digest.Function]digest.Digest {
	// Create one hasher per function.
	size := int64(len(data))
	hashers := make([]hash.Hash, len(fns))
	writers := make([]io.Writer, len(fns))
	for i, f := range fns {
		hashers[i] = f.NewContentHasher(size)
		writers[i] = hashers[i]
	}

	// Feed the data to all of them and collect the digests.
	_, _ = io.Copy(io.MultiWriter(writers...), bytes.NewReader(data))
	out := make(map[digest.Function]digest.Digest, len(fns))
	for i, f := range fns {
		out[f] = digest.Digest{Hash: hex.EncodeToString(hashers[i].Sum(nil)), SizeBytes: size}
	}
	return out
}

// parallelGoroutines hashes data under each function with FromBytes, one
// goroutine per function.
func parallelGoroutines(fns []digest.Function, data []byte) map[digest.Function]digest.Digest {
	// Hash concurrently.
	results := make([]digest.Digest, len(fns))
	var wg sync.WaitGroup
	for i, f := range fns {
		wg.Go(func() { results[i] = f.FromBytes(data) })
	}
	wg.Wait()

	// Collect the digests.
	out := make(map[digest.Function]digest.Digest, len(fns))
	for i, f := range fns {
		out[f] = results[i]
	}
	return out
}

// multiDigestStrategies are the ways of hashing a blob under several digest
// functions that BenchmarkMultiDigest compares.
var multiDigestStrategies = []struct {
	name string
	hash func([]digest.Function, []byte) map[digest.Function]digest.Digest
}{
	{"from_bytes", serialFromBytes},
	{"multi_writer", serialMultiWriter},
	{"goroutines", parallelGoroutines},
}

// TestMultiDigestStrategiesAgree checks that every strategy of
// BenchmarkMultiDigest computes the same digests, so that the benchmark
// compares the same work.
func TestMultiDigestStrategiesAgree(t *testing.T) {
	fns := benchFns(t)
	for _, size := range []int{0, 1, 4095, 4096, 4097, 300 << 10} {
		data := benchData(size)
		want := serialFromBytes(fns, data)
		for _, s := range multiDigestStrategies {
			got := s.hash(fns, data)
			for _, f := range fns {
				if got[f] != want[f] {
					t.Errorf("%s(%s, %d bytes) = %v, want %v", s.name, f, size, got[f], want[f])
				}
			}
		}
	}
}

// BenchmarkMultiDigest measures multi-digest hashing strategies for a blob
// under SHA-256, GITSHA1, and BLAKE3 across payload sizes.
func BenchmarkMultiDigest(b *testing.B) {
	fns := benchFns(b)
	for _, sz := range benchSizes {
		data := benchData(sz.size)
		b.Run("size="+sz.name, func(b *testing.B) {
			for _, s := range multiDigestStrategies {
				b.Run("strategy="+s.name, func(b *testing.B) {
					b.SetBytes(int64(sz.size))
					b.ReportAllocs()
					for b.Loop() {
						_ = s.hash(fns, data)
					}
				})
			}
		})
	}
}

// newBenchCAS returns a CAS in a fresh temporary directory with benchFns
// configured, and those functions.
func newBenchCAS(b *testing.B) (*ContentAddressableStorage, []digest.Function) {
	b.Helper()
	fns := benchFns(b)
	cas, err := NewWithOpts(b.Context(), b.TempDir(), Options{DigestFunctions: fns})
	if err != nil {
		b.Fatalf("NewWithOpts: %v", err)
	}
	return cas, fns
}

// BenchmarkTranslateDigest measures translating the digest of a stored
// 256 KB blob from SHA-256 to BLAKE3. With cache=hit, the translation cache
// has the blob; with cache=miss, every iteration starts with an empty cache,
// so TranslateDigest reads and hashes the blob.
func BenchmarkTranslateDigest(b *testing.B) {
	// Store the blob.
	cas, fns := newBenchCAS(b)
	d, _, err := cas.PutAll(fns[0], benchData(256<<10))
	if err != nil {
		b.Fatalf("PutAll: %v", err)
	}

	// Translate its digest.
	b.Run("cache=hit", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := cas.TranslateDigest(fns[0], d, fns[2]); err != nil {
				b.Fatalf("TranslateDigest: %v", err)
			}
		}
	})
	b.Run("cache=miss", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			b.StopTimer()
			cas.translations = newTranslationCache(cas.fns)
			b.StartTimer()
			if _, err := cas.TranslateDigest(fns[0], d, fns[2]); err != nil {
				b.Fatalf("TranslateDigest: %v", err)
			}
		}
	})
}

// BenchmarkAllDigests measures AllDigests on a stored 256 KB blob. With
// cache=hit, the translation cache has the blob; with cache=miss, every
// iteration starts with an empty cache, so AllDigests reads and hashes the
// blob.
func BenchmarkAllDigests(b *testing.B) {
	// Store the blob.
	cas, fns := newBenchCAS(b)
	d, _, err := cas.PutAll(fns[0], benchData(256<<10))
	if err != nil {
		b.Fatalf("PutAll: %v", err)
	}

	// Look up its digests.
	b.Run("cache=hit", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := cas.AllDigests(fns[0], d); err != nil {
				b.Fatalf("AllDigests: %v", err)
			}
		}
	})
	b.Run("cache=miss", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			b.StopTimer()
			cas.translations = newTranslationCache(cas.fns)
			b.StartTimer()
			if _, err := cas.AllDigests(fns[0], d); err != nil {
				b.Fatalf("AllDigests: %v", err)
			}
		}
	})
}
