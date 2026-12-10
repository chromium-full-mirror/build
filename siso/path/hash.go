// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package path

import "hash/maphash"

var nameHashSeed = maphash.MakeSeed()

// HashName returns a non-zero 32-bit process-seeded hash of a single path
// component (basename), shared by reapi.Dir and hashfs.dirTable so basenames
// hashed once at Directory parse time need not be re-hashed during matching.
func HashName(name string) uint32 {
	h := uint32(maphash.String(nameHashSeed, name))
	if h == 0 {
		return 1
	}
	return h
}

// HashNameBytes is HashName for a byte slice without allocating a string.
func HashNameBytes(name []byte) uint32 {
	h := uint32(maphash.Bytes(nameHashSeed, name))
	if h == 0 {
		return 1
	}
	return h
}
