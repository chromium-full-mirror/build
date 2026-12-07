// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blobstore

import (
	"context"
	"maps"
	"sync"
	"time"

	"go.chromium.org/build/hashigo/digest"
)

// DedupeChecker records, per client invocation, which blobs the client looked
// up with FindMissingBlobs and which it uploaded. A client that deduplicates
// its requests looks up and uploads each blob at most once per invocation, so
// a repeat points at a gap in the client's deduplication, or at a retry of a
// request whose response was lost.
//
// Invocations are identified as in VirtualPresence, and the record of an
// invocation is dropped once the invocation hasn't been seen for
// virtualPresenceTTL. DedupeChecker is safe for concurrent use.
type DedupeChecker struct {
	mu   sync.Mutex
	invs map[string]*dedupeState
}

// dedupeState is the record of a single invocation.
type dedupeState struct {
	queried  map[blobKey]struct{}
	uploaded map[blobKey]struct{}
	lastSeen time.Time
}

// NewDedupeChecker returns a DedupeChecker without records. It drops idle
// records until ctx is done.
func NewDedupeChecker(ctx context.Context) *DedupeChecker {
	d := &DedupeChecker{invs: make(map[string]*dedupeState)}
	go runSweeper(ctx, d.sweep)
	return d
}

// NoteQuery records that invID looked up dg under fn and reports whether it is
// the first lookup. It skips fn.Empty() and always returns true for it.
func (d *DedupeChecker) NoteQuery(invID string, fn digest.Function, dg digest.Digest) bool {
	if dg.SizeBytes == 0 && dg == fn.Empty() {
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return addNew(d.stateFor(invID).queried, blobKey{fn, dg})
}

// NoteUpload records that invID uploaded dg under fn and reports whether it is
// the first upload. It skips fn.Empty() and always returns true for it.
func (d *DedupeChecker) NoteUpload(invID string, fn digest.Function, dg digest.Digest) bool {
	if dg.SizeBytes == 0 && dg == fn.Empty() {
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return addNew(d.stateFor(invID).uploaded, blobKey{fn, dg})
}

// NoteQueries records that invID looked up ds under fn and returns any digests
// already looked up, skipping fn.Empty().
func (d *DedupeChecker) NoteQueries(invID string, fn digest.Function, ds []digest.Digest) []digest.Digest {
	return d.noteBatch(invID, fn, ds, false)
}

// NoteUploads records that invID uploaded ds under fn and returns any digests
// already uploaded, skipping fn.Empty().
func (d *DedupeChecker) NoteUploads(invID string, fn digest.Function, ds []digest.Digest) []digest.Digest {
	return d.noteBatch(invID, fn, ds, true)
}

// noteBatch records ds under fn in invID's queried or uploaded set under one
// lock acquisition and returns any repeats, skipping fn.Empty().
func (d *DedupeChecker) noteBatch(invID string, fn digest.Function, ds []digest.Digest, upload bool) []digest.Digest {
	if len(ds) == 0 {
		return nil
	}
	empty := fn.Empty()
	d.mu.Lock()
	defer d.mu.Unlock()
	var set map[blobKey]struct{}
	var dupes []digest.Digest
	for _, dg := range ds {
		if dg.SizeBytes == 0 && dg == empty {
			continue
		}
		if set == nil {
			st := d.stateFor(invID)
			if upload {
				set = st.uploaded
			} else {
				set = st.queried
			}
		}
		if !addNew(set, blobKey{fn, dg}) {
			dupes = append(dupes, dg)
		}
	}
	return dupes
}

// noteKeys records mixed-function keys in invID's queried or uploaded set under
// one lock acquisition and returns any repeats, skipping each function's empty blob.
func (d *DedupeChecker) noteKeys(invID string, keys []blobKey, upload bool) []digest.Digest {
	if len(keys) == 0 {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var set map[blobKey]struct{}
	var dupes []digest.Digest
	for _, k := range keys {
		if k.d.SizeBytes == 0 && k.d == k.fn.Empty() {
			continue
		}
		if set == nil {
			st := d.stateFor(invID)
			if upload {
				set = st.uploaded
			} else {
				set = st.queried
			}
		}
		if !addNew(set, k) {
			dupes = append(dupes, k.d)
		}
	}
	return dupes
}

// stateFor returns the record of invID, creating it if needed, and marks it
// as seen now. The caller must hold d.mu.
func (d *DedupeChecker) stateFor(invID string) *dedupeState {
	st, ok := d.invs[invID]
	if !ok {
		st = &dedupeState{
			queried:  make(map[blobKey]struct{}),
			uploaded: make(map[blobKey]struct{}),
		}
		d.invs[invID] = st
	}
	st.lastSeen = time.Now()
	return st
}

// addNew adds key to set and reports whether set didn't have it before.
func addNew(set map[blobKey]struct{}, key blobKey) bool {
	if _, ok := set[key]; ok {
		return false
	}
	set[key] = struct{}{}
	return true
}

// sweep drops the records that haven't been seen for virtualPresenceTTL.
func (d *DedupeChecker) sweep() {
	cutoff := time.Now().Add(-virtualPresenceTTL)
	d.mu.Lock()
	defer d.mu.Unlock()
	maps.DeleteFunc(d.invs, func(_ string, st *dedupeState) bool {
		return st.lastSeen.Before(cutoff)
	})
}
