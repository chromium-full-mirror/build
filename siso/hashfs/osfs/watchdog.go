// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package osfs

import (
	"context"
	"time"

	"go.chromium.org/build/siso/reapi/firstbyte"
)

const (
	// stuckFactor is how many expected next messages peers must average
	// before a silent read is treated as stuck.
	stuckFactor = 6

	// minRecheck prevents spinning when share is close to stuckShare.
	minRecheck = 100 * time.Millisecond
)

// stuckShare returns the average peer wire bytes allowed before a silent
// read of size bytes is considered stuck.
func stuckShare(size, largestMessage int64) int64 {
	return stuckFactor * min(max(size, 0), largestMessage)
}

// waitStuck waits until a silent read is considered stuck, or returns false
// if progressed becomes true or ctx ends first. wake triggers an immediate
// recheck. Reads without an RPC or concurrent peers are stuck at once. If
// silence > 0, group-wide silence triggers at most one abort per silence.
func waitStuck(ctx context.Context, sig *firstbyte.Signal, size int64, interval, silence time.Duration, progressed func() bool, wake <-chan struct{}) bool {
	began := time.Now().Add(-interval)
	for {
		if progressed() {
			return false
		}
		share, alone, ok := sig.Share()
		limit := stuckShare(size, sig.LargestMessage())
		if !ok || alone || share > limit {
			return true
		}
		waited := time.Since(began)
		recheck := recheckAfter(share, limit, waited, interval)
		if silence > 0 && waited >= silence {
			gaveUp, retryIn := sig.GiveUpSilent(silence)
			if gaveUp {
				return true
			}
			recheck = min(recheck, max(retryIn, minRecheck))
		}
		select {
		case <-ctx.Done():
			return false
		case <-wake:
			wake = nil
		case <-time.After(recheck):
		}
	}
}

// recheckAfter estimates how long until share reaches limit at its
// current rate (share / waited), clamped to [minRecheck, max(interval, minRecheck)].
func recheckAfter(share, limit int64, waited, interval time.Duration) time.Duration {
	if interval < minRecheck {
		return minRecheck
	}
	if share <= 0 {
		return interval
	}
	// Compare before the conversion, which overflows for long waits.
	d := float64(waited) * float64(limit-share) / float64(share)
	if d >= float64(interval) {
		return interval
	}
	return max(time.Duration(d), minRecheck)
}
