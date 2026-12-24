// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"go.chromium.org/build/siso/resource"
	"go.chromium.org/build/siso/sync/semaphore"
)

// TestAcquireFlushStaticFallback covers the nil-gate path: acquireFlush
// must fall back to the static FlushSemaphore and expose the same
// release(error) shape as the adaptive gate. Releasing must return the
// slot so a subsequent acquire succeeds.
func TestAcquireFlushStaticFallback(t *testing.T) {
	ctx := t.Context()

	gotCtx, done, err := acquireFlush(ctx, nil)
	if err != nil {
		t.Fatalf("acquireFlush(nil gate): %v", err)
	}
	if gotCtx == nil {
		t.Fatal("acquireFlush returned nil ctx")
	}
	if done == nil {
		t.Fatal("acquireFlush returned nil release")
	}
	done(nil) // release the static semaphore slot; must not panic

	// The slot was returned, so another acquire/release round works.
	_, done2, err := acquireFlush(ctx, nil)
	if err != nil {
		t.Fatalf("second acquireFlush(nil gate): %v", err)
	}
	done2(nil)
}

// TestAcquireFlushCanceledContext verifies that neither gate admits a flush
// once its context is canceled.
func TestAcquireFlushCanceledContext(t *testing.T) {
	for _, tc := range []struct {
		name string
		gate *resource.Network
	}{
		{"static", nil},
		{"network", resource.NewNetwork("test-flush", 1, 1, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			// The static semaphore picks at random between a free slot and
			// the canceled context, so try several times.
			for range 20 {
				_, done, err := acquireFlush(ctx, tc.gate)
				done(err)
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("acquireFlush(canceled ctx) error = %v, want %v", err, context.Canceled)
				}
			}
		})
	}
}

func TestAcquireFlushPriorityOrdering(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		sema := semaphore.NewPrioritized("test-flush-prio", 1)

		_, release, err := acquireFlushWith(ctx, nil, sema)
		if err != nil {
			t.Fatalf("initial acquireFlushWith: %v", err)
		}

		order := make(chan string, 2)
		var wg sync.WaitGroup
		wg.Go(func() {
			_, done, err := acquireFlushWith(WithFlushPriority(ctx, 1), nil, sema)
			if err != nil {
				t.Errorf("low acquireFlushWith: %v", err)
				return
			}
			order <- "low"
			done(nil)
		})
		synctest.Wait()

		wg.Go(func() {
			_, done, err := acquireFlushWith(WithFlushPriority(ctx, 100), nil, sema)
			if err != nil {
				t.Errorf("high acquireFlushWith: %v", err)
				return
			}
			order <- "high"
			done(nil)
		})
		synctest.Wait()

		release(nil)
		wg.Wait()
		close(order)

		var got []string
		for item := range order {
			got = append(got, item)
		}
		if want := []string{"high", "low"}; !slices.Equal(got, want) {
			t.Fatalf("flush order = %v; want %v", got, want)
		}
	})
}
