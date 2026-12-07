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

// virtualPresenceTTL is how long VirtualPresence keeps the view of an
// invocation after the last Has or MarkPresent call for it, and how long
// DedupeChecker keeps the record of an idle invocation. It only has to
// exceed the longest pause in an invocation's CAS traffic, such as the wait
// for a long action, not the length of a build.
const virtualPresenceTTL = time.Hour

// virtualPresenceSweepInterval is how often VirtualPresence and
// DedupeChecker look for idle views and records to drop.
const virtualPresenceSweepInterval = 5 * time.Minute

// VirtualPresence is a view of the CAS per client invocation, identified by
// the tool_invocation_id of the client's RequestMetadata, in which a blob is
// present only once MarkPresent added it, whether or not the CAS has it.
// Requests without RequestMetadata share the view of the invocation "".
//
// Services that answer from these views instead of from the CAS hide each
// nonempty blob from a build until the build uploads or splices it, or gets an
// action result that references it. This makes a client's upload path
// repeatable across builds without wiping the CAS.
//
// A view is dropped once its invocation hasn't been seen for an hour.
// VirtualPresence is safe for concurrent use.
type VirtualPresence struct {
	mu   sync.Mutex
	invs map[string]*invocationState
}

// invocationState is the view of a single invocation.
type invocationState struct {
	present  map[blobKey]struct{}
	lastSeen time.Time
}

// blobKey identifies a blob by its digest function and its whole digest, size
// included. Two functions can give the same hash for different content.
type blobKey struct {
	fn digest.Function
	d  digest.Digest
}

// NewVirtualPresence returns a VirtualPresence in which every view is empty.
// It drops idle views until ctx is done.
func NewVirtualPresence(ctx context.Context) *VirtualPresence {
	v := &VirtualPresence{invs: make(map[string]*invocationState)}
	go runSweeper(ctx, v.sweep)
	return v
}

// stateFor returns the view of invID, creating it if needed, and marks it as
// seen now. The caller must hold v.mu.
func (v *VirtualPresence) stateFor(invID string) *invocationState {
	inv, ok := v.invs[invID]
	if !ok {
		inv = &invocationState{present: make(map[blobKey]struct{})}
		v.invs[invID] = inv
	}
	inv.lastSeen = time.Now()
	return inv
}

// Has reports whether d, a digest of function fn, is present in the view of
// invID. The empty blob, fn.Empty(), is always present. Any other digest of
// size 0 names no content, so it is never present.
func (v *VirtualPresence) Has(invID string, fn digest.Function, d digest.Digest) bool {
	if d == fn.Empty() {
		return true
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	inv, ok := v.invs[invID]
	if !ok {
		return false
	}
	inv.lastSeen = time.Now()
	_, ok = inv.present[blobKey{fn, d}]
	return ok
}

// MarkPresent adds ds, digests of function fn, to the view of invID. It skips
// digests of size 0: the empty blob is always present, and no other size-0
// digest can be.
func (v *VirtualPresence) MarkPresent(invID string, fn digest.Function, ds ...digest.Digest) {
	if len(ds) == 0 {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	inv := v.stateFor(invID)
	for _, d := range ds {
		if d.SizeBytes > 0 {
			inv.present[blobKey{fn, d}] = struct{}{}
		}
	}
}

// runSweeper calls sweep every virtualPresenceSweepInterval until ctx is
// done.
func runSweeper(ctx context.Context, sweep func()) {
	t := time.NewTicker(virtualPresenceSweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			sweep()
		}
	}
}

// sweep drops the views that haven't been seen for virtualPresenceTTL.
func (v *VirtualPresence) sweep() {
	cutoff := time.Now().Add(-virtualPresenceTTL)
	v.mu.Lock()
	defer v.mu.Unlock()
	maps.DeleteFunc(v.invs, func(_ string, inv *invocationState) bool {
		return inv.lastSeen.Before(cutoff)
	})
}
