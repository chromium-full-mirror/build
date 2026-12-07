// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package reapi

import (
	"go.chromium.org/build/hashigo/digest"
)

// walkdirCacheMemLimitDivisor makes the default walkdirCache cap 1/20 of
// GOMEMLIMIT (see clockcache.ResolveBytes).
const walkdirCacheMemLimitDivisor = 20

// walkdirEntryBytes estimates the heap retained by caching dir.
func walkdirEntryBytes(d digest.Digest, dir *Dir) int64 {
	// Cache entry, sync.Map node, boxed digest key and its hash.
	n := int64(240) + int64(len(d.Hash))
	if dir != nil {
		n += dir.Bytes()
	}
	return n
}
