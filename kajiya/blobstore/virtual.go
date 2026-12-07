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

// virtualPresenceTTL is how long VirtualPresence keeps a view after the last
// Has or MarkPresent call for it, and how long DedupeChecker keeps the record
// of an idle invocation. It only has to exceed the longest pause in a view's
// CAS traffic, such as the wait for a long action, not the length of a build.
const virtualPresenceTTL = time.Hour

// virtualPresenceSweepInterval is how often VirtualPresence and
// DedupeChecker look for idle views and records to drop.
const virtualPresenceSweepInterval = 5 * time.Minute

// VirtualPresence tracks per-invocation CAS views (optionally isolated by REAPI
// instance name), hiding nonempty blobs until marked present. Idle views expire
// after virtualPresenceTTL; safe for concurrent use.
type VirtualPresence struct {
	isolateInstances bool

	mu   sync.Mutex
	invs map[invocationKey]*invocationState
}

// invocationKey identifies a view. Its instance is always "" without
// instance isolation, so that all instance names of an invocation map to the
// same key.
type invocationKey struct {
	invID    string
	instance string
}

// invocationState is a single view.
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

// NewVirtualPresence returns a VirtualPresence in which every view is empty,
// with instance isolation if isolateInstances is true. It drops idle views
// until ctx is done.
func NewVirtualPresence(ctx context.Context, isolateInstances bool) *VirtualPresence {
	v := &VirtualPresence{
		isolateInstances: isolateInstances,
		invs:             make(map[invocationKey]*invocationState),
	}
	go runSweeper(ctx, v.sweep)
	return v
}

// stateFor returns the view of invID and instance, creating it if needed, and
// marks it as used now. The caller must hold v.mu.
func (v *VirtualPresence) stateFor(invID, instance string) *invocationState {
	key := invocationKey{invID: invID}
	if v.isolateInstances {
		key.instance = instance
	}
	inv, ok := v.invs[key]
	if !ok {
		inv = &invocationState{present: make(map[blobKey]struct{})}
		v.invs[key] = inv
	}
	inv.lastSeen = time.Now()
	return inv
}

// lookupStateLocked returns the view of invID and instance if it exists and
// refreshes its lastSeen timestamp. The caller must hold v.mu.
func (v *VirtualPresence) lookupStateLocked(invID, instance string) *invocationState {
	key := invocationKey{invID: invID}
	if v.isolateInstances {
		key.instance = instance
	}
	inv, ok := v.invs[key]
	if !ok {
		return nil
	}
	inv.lastSeen = time.Now()
	return inv
}

// Has reports whether d, a digest of function fn, is present in the view of
// invID and the REAPI instance name instance. The empty blob, fn.Empty(), is
// always present. Any other digest of size 0 names no content, so it is never
// present.
func (v *VirtualPresence) Has(invID, instance string, fn digest.Function, d digest.Digest) bool {
	if d.SizeBytes == 0 && d == fn.Empty() {
		return true
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	inv := v.lookupStateLocked(invID, instance)
	if inv == nil {
		return false
	}
	_, ok := inv.present[blobKey{fn, d}]
	return ok
}

// FilterMissing returns the digests in ds not present in the view of invID and
// instance under fn, acquiring the lock once. The empty blob is always present.
func (v *VirtualPresence) FilterMissing(invID, instance string, fn digest.Function, ds []digest.Digest) []digest.Digest {
	if len(ds) == 0 {
		return nil
	}
	empty := fn.Empty()
	v.mu.Lock()
	inv := v.lookupStateLocked(invID, instance)
	if inv == nil {
		v.mu.Unlock()
		var missing []digest.Digest
		for _, d := range ds {
			if d.SizeBytes == 0 && d == empty {
				continue
			}
			missing = append(missing, d)
		}
		return missing
	}
	var missing []digest.Digest
	for _, d := range ds {
		if d.SizeBytes == 0 && d == empty {
			continue
		}
		if _, ok := inv.present[blobKey{fn, d}]; !ok {
			missing = append(missing, d)
		}
	}
	v.mu.Unlock()
	return missing
}

// hasKeys reports presence for each mixed-function key in keys in the view of
// invID and instance under a single lock acquisition.
func (v *VirtualPresence) hasKeys(invID, instance string, keys []blobKey) []bool {
	present := make([]bool, len(keys))
	if len(keys) == 0 {
		return present
	}
	v.mu.Lock()
	inv := v.lookupStateLocked(invID, instance)
	if inv == nil {
		v.mu.Unlock()
		for i, k := range keys {
			if k.d.SizeBytes == 0 && k.d == k.fn.Empty() {
				present[i] = true
			}
		}
		return present
	}
	for i, k := range keys {
		if k.d.SizeBytes == 0 && k.d == k.fn.Empty() {
			present[i] = true
			continue
		}
		_, present[i] = inv.present[k]
	}
	v.mu.Unlock()
	return present
}

// MarkPresent adds ds, digests of function fn, to the view of invID and the
// REAPI instance name instance. It skips digests of size 0: the empty blob is
// always present, and no other size-0 digest can be.
func (v *VirtualPresence) MarkPresent(invID, instance string, fn digest.Function, ds ...digest.Digest) {
	if len(ds) == 0 {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	inv := v.stateFor(invID, instance)
	for _, d := range ds {
		if d.SizeBytes > 0 {
			inv.present[blobKey{fn, d}] = struct{}{}
		}
	}
}

// markPresentKeys adds mixed-function keys with positive size to the view of
// invID and instance under a single lock acquisition.
func (v *VirtualPresence) markPresentKeys(invID, instance string, keys []blobKey) {
	if len(keys) == 0 {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	inv := v.stateFor(invID, instance)
	for _, k := range keys {
		if k.d.SizeBytes > 0 {
			inv.present[k] = struct{}{}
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

// sweep drops the views that haven't been used for virtualPresenceTTL.
func (v *VirtualPresence) sweep() {
	cutoff := time.Now().Add(-virtualPresenceTTL)
	v.mu.Lock()
	defer v.mu.Unlock()
	maps.DeleteFunc(v.invs, func(_ invocationKey, inv *invocationState) bool {
		return inv.lastSeen.Before(cutoff)
	})
}
