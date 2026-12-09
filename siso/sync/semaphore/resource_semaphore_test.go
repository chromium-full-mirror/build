// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package semaphore

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestResourceSemaphore_MultiDimConcurrency(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		const miB = int64(1 << 20)
		// Capacity: 1000 MiB, 4 CPUs.
		s := NewResourceSemaphore("test", Resources{MemoryBytes: 1000 * miB, CPU: 4})

		if got := s.Capacity(); got != 4 {
			t.Fatalf("Capacity() = %d; want 4", got)
		}
		if got, want := s.ResourceCapacity(), (Resources{MemoryBytes: 1000 * miB, CPU: 4}); got != want {
			t.Fatalf("ResourceCapacity() = %+v; want %+v", got, want)
		}

		// Acquire {400 MiB, 1} and {500 MiB, 1}: total {900 MiB, 2}, both fit concurrently.
		_, done1, err := s.WaitAcquire(ctx, 1, Resources{MemoryBytes: 400 * miB, CPU: 1})
		if err != nil {
			t.Fatalf("WaitAcquire 1 failed: %v", err)
		}
		defer done1(nil)
		_, done2, err := s.WaitAcquire(ctx, 1, Resources{MemoryBytes: 500 * miB, CPU: 1})
		if err != nil {
			t.Fatalf("WaitAcquire 2 failed: %v", err)
		}
		defer done2(nil)

		if got := s.NumServs(); got != 2 {
			t.Fatalf("NumServs() = %d; want 2", got)
		}

		// Third action {200 MiB, 1} does not fit memory (900+200 > 1000) even though CPU is available.
		acquired3 := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			_, done3, err := s.WaitAcquire(ctx, 1, Resources{MemoryBytes: 200 * miB, CPU: 1})
			if err != nil {
				t.Errorf("third request failed: %v", err)
				return
			}
			close(acquired3)
			done3(nil)
		})

		synctest.Wait()
		select {
		case <-acquired3:
			t.Fatalf("third request acquired while memory exceeded capacity")
		default:
		}

		// Releasing first frees 400 MiB -> avail 500 MiB -> third request now fits.
		done1(nil)
		wg.Wait()
		select {
		case <-acquired3:
		default:
			t.Fatalf("third request did not acquire after first released")
		}
	})
}

func TestResourceSemaphore_StrictHeadOfLineReservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		const miB = int64(1 << 20)
		// Capacity: 1000 MiB, 4 CPUs.
		s := NewResourceSemaphore("hol", Resources{MemoryBytes: 1000 * miB, CPU: 4})

		// Step A takes {600 MiB, 1}, leaving {400 MiB, 3}.
		_, doneA, err := s.WaitAcquire(ctx, 1, Resources{MemoryBytes: 600 * miB, CPU: 1})
		if err != nil {
			t.Fatal(err)
		}

		var eventsMu sync.Mutex
		var events []string
		record := func(ev string) {
			eventsMu.Lock()
			events = append(events, ev)
			eventsMu.Unlock()
		}

		var wg sync.WaitGroup
		// Big high-priority waiter B (weight 100, {700 MiB, 1}) arrives -> becomes waiters[0].
		wg.Go(func() {
			_, doneB, err := s.WaitAcquire(ctx, 100, Resources{MemoryBytes: 700 * miB, CPU: 1})
			if err != nil {
				t.Errorf("WaitAcquire B failed: %v", err)
				return
			}
			record("B")
			doneB(nil)
		})
		synctest.Wait()
		if s.NumWaits() != 1 {
			t.Fatalf("NumWaits() = %d; want 1", s.NumWaits())
		}

		// Smaller memory-requiring waiters C (weight 10, {350 MiB, 1}) and D
		// (weight 50, {350 MiB, 1}) fit in remaining {400 MiB, 3}, but MUST block
		// until B (waiters[0]) runs.
		wg.Go(func() {
			_, doneC, err := s.WaitAcquire(ctx, 10, Resources{MemoryBytes: 350 * miB, CPU: 1})
			if err != nil {
				t.Errorf("WaitAcquire C failed: %v", err)
				return
			}
			record("C")
			doneC(nil)
		})
		wg.Go(func() {
			_, doneD, err := s.WaitAcquire(ctx, 50, Resources{MemoryBytes: 350 * miB, CPU: 1})
			if err != nil {
				t.Errorf("WaitAcquire D failed: %v", err)
				return
			}
			record("D")
			doneD(nil)
		})
		synctest.Wait()

		eventsMu.Lock()
		if len(events) != 0 {
			t.Fatalf("smaller memory waiters bypassed waiters[0]: events=%v", events)
		}
		eventsMu.Unlock()

		// Release A -> B runs strictly before D and C.
		doneA(nil)
		wg.Wait()

		eventsMu.Lock()
		defer eventsMu.Unlock()
		if len(events) != 3 || events[0] != "B" {
			t.Fatalf("execution order = %v; want B first among [B D C]", events)
		}
	})
}

func TestResourceSemaphore_ZeroDelayBackfill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		const miB = int64(1 << 20)
		// Capacity: 1000 MiB, 6 CPUs.
		s := NewResourceSemaphore("backfill", Resources{MemoryBytes: 1000 * miB, CPU: 6})

		// Step A holds {600 MiB, 1}, leaving {400 MiB, 5}.
		_, doneA, err := s.WaitAcquire(ctx, 1, Resources{MemoryBytes: 600 * miB, CPU: 1})
		if err != nil {
			t.Fatal(err)
		}

		// High-priority memory-heavy waiter B wants {700 MiB, 3}.
		// Blocked on memory (400 < 700), reserves 3 CPUs out of 5 idle CPUs,
		// leaving 2 spare CPUs for unpooled {0, 1} backfill.
		bAcquired := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			_, doneB, err := s.WaitAcquire(ctx, 100, Resources{MemoryBytes: 700 * miB, CPU: 3})
			if err != nil {
				t.Errorf("WaitAcquire B failed: %v", err)
				return
			}
			close(bAcquired)
			doneB(nil)
		})
		synctest.Wait()

		// Two unpooled CPU-only {0, 1} actions backfill immediately (avail CPU: 5->4->3 == B.req.CPU).
		_, doneU1, err := s.WaitAcquire(ctx, 1, Resources{CPU: 1})
		if err != nil {
			t.Fatalf("backfill U1 failed: %v", err)
		}
		defer doneU1(nil)
		_, doneU2, err := s.WaitAcquire(ctx, 1, Resources{CPU: 1})
		if err != nil {
			t.Fatalf("backfill U2 failed: %v", err)
		}
		defer doneU2(nil)

		// Third unpooled {0, 1} action MUST wait so B's 3 CPUs remain reserved.
		u3Acquired := make(chan struct{})
		u4Acquired := make(chan struct{})
		var bfMu sync.Mutex
		var bfOrder []string
		recordBF := func(name string) {
			bfMu.Lock()
			bfOrder = append(bfOrder, name)
			bfMu.Unlock()
		}
		wg.Go(func() {
			_, doneU3, err := s.WaitAcquire(ctx, 10, Resources{CPU: 1})
			if err != nil {
				t.Errorf("WaitAcquire U3 failed: %v", err)
				return
			}
			recordBF("U3")
			close(u3Acquired)
			doneU3(nil)
		})
		wg.Go(func() {
			_, doneU4, err := s.WaitAcquire(ctx, 50, Resources{CPU: 1})
			if err != nil {
				t.Errorf("WaitAcquire U4 failed: %v", err)
				return
			}
			recordBF("U4")
			close(u4Acquired)
			doneU4(nil)
		})
		synctest.Wait()

		select {
		case <-u3Acquired:
			t.Fatalf("U3 encroached on head waiter B's reserved CPUs")
		case <-u4Acquired:
			t.Fatalf("U4 encroached on head waiter B's reserved CPUs")
		default:
		}

		// Releasing U1 frees 1 spare CPU (avail CPU: 4 -> 3), waking higher-priority U4 first.
		doneU1(nil)
		synctest.Wait()
		select {
		case <-u4Acquired:
		default:
			t.Fatalf("higher-priority backfill waiter U4 did not wake when spare CPU freed")
		}

		// Releasing A frees {600 MiB, 1} while U2 still holds 1 CPU; B acquires
		// immediately with zero delay (avail {1000 MiB, 4} >= {700 MiB, 3}).
		doneA(nil)
		synctest.Wait()
		select {
		case <-bAcquired:
		default:
			t.Fatalf("head waiter B did not acquire immediately after A released")
		}
		doneU2(nil)
		wg.Wait()

		bfMu.Lock()
		defer bfMu.Unlock()
		if len(bfOrder) != 2 || bfOrder[0] != "U4" || bfOrder[1] != "U3" {
			t.Fatalf("backfill order = %v; want [U4 U3]", bfOrder)
		}
	})
}

func TestResourceSemaphore_MemoryOnlyBackfill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		const miB = int64(1 << 20)
		// Memory-only capacity: 1024 MiB, unbounded CPU (0).
		s := NewResourceSemaphore("mem-only-backfill", Resources{MemoryBytes: 1024 * miB, CPU: 0})

		// Step A holds 600 MiB, leaving 424 MiB.
		_, doneA, err := s.WaitAcquire(ctx, 1, Resources{MemoryBytes: 600 * miB, CPU: 1})
		if err != nil {
			t.Fatal(err)
		}
		defer doneA(nil)

		// High-priority memory-heavy waiter B blocks at waiters[0] (424 < 700).
		bAcquired := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			_, doneB, err := s.WaitAcquire(ctx, 100, Resources{MemoryBytes: 700 * miB, CPU: 1})
			if err != nil {
				t.Errorf("WaitAcquire B failed: %v", err)
				return
			}
			close(bAcquired)
			doneB(nil)
		})
		synctest.Wait()
		if s.NumWaits() != 1 {
			t.Fatalf("NumWaits() = %d; want 1", s.NumWaits())
		}

		// Lower-priority unpooled {0, 1} (clamped to {0, 0}) must backfill while B waits.
		uAcquired := make(chan struct{})
		wg.Go(func() {
			_, doneU, err := s.WaitAcquire(ctx, 1, Resources{CPU: 1})
			if err != nil {
				t.Errorf("WaitAcquire U failed: %v", err)
				return
			}
			close(uAcquired)
			doneU(nil)
		})
		synctest.Wait()
		select {
		case <-uAcquired:
		default:
			t.Fatalf("unpooled action did not backfill on memory-only semaphore")
		}
		select {
		case <-bAcquired:
			t.Fatalf("waiter B acquired while memory was still insufficient")
		default:
		}

		doneA(nil)
		wg.Wait()
		select {
		case <-bAcquired:
		default:
			t.Fatalf("waiter B did not acquire after A released")
		}
	})
}

func TestResourceSemaphore_PriorityOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		const miB = int64(1 << 20)
		// CPU capacity 1 serializes execution so wakeup priority order is deterministic.
		s := NewResourceSemaphore("prio", Resources{MemoryBytes: 1000 * miB, CPU: 1})

		_, doneHold, err := s.WaitAcquire(ctx, 1, Resources{MemoryBytes: 100 * miB, CPU: 1})
		if err != nil {
			t.Fatal(err)
		}

		var mu sync.Mutex
		var order []int
		var wg sync.WaitGroup
		weights := []int{10, 100, 50}
		for _, weight := range weights {
			wg.Go(func() {
				_, done, err := s.WaitAcquire(ctx, weight, Resources{MemoryBytes: 100 * miB, CPU: 1})
				if err != nil {
					t.Errorf("WaitAcquire(%d) failed: %v", weight, err)
					return
				}
				mu.Lock()
				order = append(order, weight)
				mu.Unlock()
				done(nil)
			})
		}

		synctest.Wait()
		if s.NumWaits() != len(weights) {
			t.Fatalf("NumWaits() = %d; want %d", s.NumWaits(), len(weights))
		}

		doneHold(nil)
		wg.Wait()

		mu.Lock()
		defer mu.Unlock()
		if len(order) != 3 || order[0] != 100 || order[1] != 50 || order[2] != 10 {
			t.Fatalf("priority order = %v; want [100 50 10]", order)
		}
	})
}

func TestResourceSemaphore_ClampingSoloExecution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		const miB = int64(1 << 20)
		// Capacity smaller than requested resources: 1024 MiB, 2 CPUs.
		s := NewResourceSemaphore("clamp", Resources{MemoryBytes: 1024 * miB, CPU: 2})

		// Request exceeds both dimensions: {4096 MiB, 8} -> clamped to {1024 MiB, 2}.
		_, doneBig, err := s.WaitAcquire(ctx, 10, Resources{MemoryBytes: 4096 * miB, CPU: 8})
		if err != nil {
			t.Fatalf("WaitAcquire oversized failed: %v", err)
		}

		// While clamped solo action runs, even an unpooled {0, 1} action must block.
		smallAcquired := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			_, doneSmall, err := s.WaitAcquire(ctx, 1, Resources{CPU: 1})
			if err != nil {
				t.Errorf("WaitAcquire small failed: %v", err)
				return
			}
			close(smallAcquired)
			doneSmall(nil)
		})

		synctest.Wait()
		select {
		case <-smallAcquired:
			t.Fatalf("small action ran concurrently with clamped solo action")
		default:
		}

		doneBig(nil)
		wg.Wait()
		select {
		case <-smallAcquired:
		default:
			t.Fatalf("small action did not acquire after big released")
		}
	})
}

func TestResourceSemaphore_ClampingOversizedMemorySoloExecution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		const giB = int64(1 << 30)
		s := NewResourceSemaphore("clamp-mem", Resources{MemoryBytes: 12 * giB, CPU: 8})

		// Only memory exceeds capacity: {16 GiB, 2} must clamp to {12 GiB, 8}
		// so unpooled {0, 1} actions cannot run alongside it.
		_, doneBig, err := s.WaitAcquire(ctx, 10, Resources{MemoryBytes: 16 * giB, CPU: 2})
		if err != nil {
			t.Fatalf("WaitAcquire oversized memory failed: %v", err)
		}
		defer doneBig(nil)

		smallAcquired := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			_, doneSmall, err := s.WaitAcquire(ctx, 1, Resources{CPU: 1})
			if err != nil {
				t.Errorf("WaitAcquire small failed: %v", err)
				return
			}
			close(smallAcquired)
			doneSmall(nil)
		})

		synctest.Wait()
		select {
		case <-smallAcquired:
			t.Fatalf("unpooled action ran concurrently with oversized-memory action")
		default:
		}

		doneBig(nil)
		wg.Wait()
		select {
		case <-smallAcquired:
		default:
			t.Fatalf("unpooled action did not acquire after oversized-memory action released")
		}
	})
}

func TestResourceSemaphore_ClampingOversizedMemoryBlocksBackfill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		const giB = int64(1 << 30)
		s := NewResourceSemaphore("clamp-mem-wait", Resources{MemoryBytes: 12 * giB, CPU: 8})

		// Step A holds {4 GiB, 1}, leaving {8 GiB, 7}.
		_, doneA, err := s.WaitAcquire(ctx, 1, Resources{MemoryBytes: 4 * giB, CPU: 1})
		if err != nil {
			t.Fatal(err)
		}
		defer doneA(nil)

		// Oversized-memory waiter B ({16 GiB, 2} -> {12 GiB, 8}) blocks at waiters[0]
		// and reserves all 8 CPUs so unpooled {0, 1} actions cannot backfill.
		bAcquired := make(chan struct{})
		releaseB := make(chan struct{})
		var releaseBOnce sync.Once
		doReleaseB := func() { releaseBOnce.Do(func() { close(releaseB) }) }
		defer doReleaseB()

		var wg sync.WaitGroup
		wg.Go(func() {
			_, doneB, err := s.WaitAcquire(ctx, 100, Resources{MemoryBytes: 16 * giB, CPU: 2})
			if err != nil {
				t.Errorf("WaitAcquire B failed: %v", err)
				return
			}
			close(bAcquired)
			<-releaseB
			doneB(nil)
		})
		synctest.Wait()
		if s.NumWaits() != 1 {
			t.Fatalf("NumWaits() = %d; want 1", s.NumWaits())
		}

		uAcquired := make(chan struct{})
		wg.Go(func() {
			_, doneU, err := s.WaitAcquire(ctx, 1, Resources{CPU: 1})
			if err != nil {
				t.Errorf("WaitAcquire U failed: %v", err)
				return
			}
			close(uAcquired)
			doneU(nil)
		})
		synctest.Wait()
		select {
		case <-uAcquired:
			t.Fatalf("unpooled action backfilled while oversized-memory waiter was at head")
		default:
		}

		// Releasing A lets B run solo; U must remain blocked until B releases.
		doneA(nil)
		synctest.Wait()
		select {
		case <-bAcquired:
		default:
			t.Fatalf("waiter B did not acquire after A released")
		}
		select {
		case <-uAcquired:
			t.Fatalf("unpooled action ran concurrently with oversized-memory waiter B")
		default:
		}

		doReleaseB()
		wg.Wait()
		select {
		case <-uAcquired:
		default:
			t.Fatalf("unpooled action did not acquire after B released")
		}
	})
}

func TestResourceSemaphore_CancelHeadUnblocksNext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		const miB = int64(1 << 20)
		s := NewResourceSemaphore("cancel", Resources{MemoryBytes: 1000 * miB, CPU: 2})

		_, done1, err := s.WaitAcquire(ctx, 1, Resources{MemoryBytes: 600 * miB, CPU: 1})
		if err != nil {
			t.Fatal(err)
		}
		defer done1(nil)

		// Cancelable big waiter blocks smaller memory waiter.
		waitCtx, cancel := context.WithCancel(ctx)
		bigErr := make(chan error, 1)
		var wg sync.WaitGroup
		wg.Go(func() {
			_, _, err := s.WaitAcquire(waitCtx, 100, Resources{MemoryBytes: 600 * miB, CPU: 1})
			bigErr <- err
		})
		synctest.Wait()

		smallDone := make(chan struct{})
		wg.Go(func() {
			_, done, err := s.WaitAcquire(ctx, 1, Resources{MemoryBytes: 200 * miB, CPU: 1})
			if err != nil {
				t.Errorf("small WaitAcquire failed: %v", err)
				return
			}
			close(smallDone)
			done(nil)
		})
		synctest.Wait()
		if s.NumWaits() != 2 {
			t.Fatalf("NumWaits() = %d; want 2", s.NumWaits())
		}

		// Cancel the head waiter -> smaller waiter (fits in remaining {400 MiB, 1}) wakes immediately.
		cancel()
		wg.Wait()
		if err := <-bigErr; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled waiter err = %v; want context.Canceled", err)
		}
		select {
		case <-smallDone:
		default:
			t.Fatalf("smaller waiter did not unblock after head cancellation")
		}
	})
}

func TestResourceSemaphore_UnpooledZeroMemoryDoesNotClampUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		const miB = int64(1 << 20)
		s := NewResourceSemaphore("unpooled", Resources{MemoryBytes: 1000 * miB, CPU: 4})

		// Take all 1000 MiB but only 1 CPU.
		_, doneMem, err := s.WaitAcquire(ctx, 1, Resources{MemoryBytes: 1000 * miB, CPU: 1})
		if err != nil {
			t.Fatal(err)
		}
		defer doneMem(nil)

		// Unpooled actions {0, 1} should still be able to use the remaining 3 CPUs concurrently.
		var active atomic.Int32
		var maxActive atomic.Int32
		var wg sync.WaitGroup
		release := make(chan struct{})
		for range 3 {
			wg.Go(func() {
				err := s.Do(ctx, 1, Resources{CPU: 1}, func(context.Context) error {
					cur := active.Add(1)
					for {
						prev := maxActive.Load()
						if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
							break
						}
					}
					<-release
					active.Add(-1)
					return nil
				})
				if err != nil {
					t.Errorf("Do failed: %v", err)
				}
			})
		}

		synctest.Wait()
		if got := active.Load(); got != 3 {
			t.Fatalf("active unpooled actions = %d; want 3", got)
		}
		close(release)
		wg.Wait()

		if got := maxActive.Load(); got != 3 {
			t.Fatalf("max concurrent unpooled actions = %d; want 3", got)
		}
	})
}

func TestResourceSemaphore_HigherPriorityFittingWaiterDispatchesImmediately(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		const miB = int64(1 << 20)
		// Capacity: 1000 MiB, 4 CPUs.
		s := NewResourceSemaphore("prio-dispatch", Resources{MemoryBytes: 1000 * miB, CPU: 4})

		// Step A holds {600 MiB, 1}, leaving {400 MiB, 3}.
		_, doneA, err := s.WaitAcquire(ctx, 1, Resources{MemoryBytes: 600 * miB, CPU: 1})
		if err != nil {
			t.Fatal(err)
		}

		// Low-priority big waiter B (priority 10, {700 MiB, 1}) blocks at waiters[0].
		bAcquired := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			_, doneB, err := s.WaitAcquire(ctx, 10, Resources{MemoryBytes: 700 * miB, CPU: 1})
			if err != nil {
				t.Errorf("WaitAcquire B failed: %v", err)
				return
			}
			close(bAcquired)
			doneB(nil)
		})
		synctest.Wait()
		if s.NumWaits() != 1 {
			t.Fatalf("NumWaits() = %d; want 1", s.NumWaits())
		}

		// Equal-priority fitting memory waiter E (priority 10, {200 MiB, 1}) respects FIFO behind B.
		eAcquired := make(chan struct{})
		wg.Go(func() {
			_, doneE, err := s.WaitAcquire(ctx, 10, Resources{MemoryBytes: 200 * miB, CPU: 1})
			if err != nil {
				t.Errorf("WaitAcquire E failed: %v", err)
				return
			}
			close(eAcquired)
			doneE(nil)
		})
		synctest.Wait()
		select {
		case <-eAcquired:
			t.Fatalf("equal-priority waiter E bypassed waiters[0] B")
		default:
		}

		// Higher-priority fitting arrival C (priority 100, {300 MiB, 1}) fits in remaining
		// {400 MiB, 3} and acquires immediately without waiting for A to release.
		cAcquired := make(chan struct{})
		wg.Go(func() {
			_, doneC, err := s.WaitAcquire(ctx, 100, Resources{MemoryBytes: 300 * miB, CPU: 1})
			if err != nil {
				t.Errorf("WaitAcquire C failed: %v", err)
				return
			}
			close(cAcquired)
			doneC(nil)
		})
		synctest.Wait()
		select {
		case <-cAcquired:
		default:
			t.Fatalf("higher-priority fitting waiter C stalled behind lower-priority waiters[0]")
		}

		// Release A -> B and E complete cleanly.
		doneA(nil)
		wg.Wait()
		select {
		case <-bAcquired:
		default:
			t.Fatalf("waiter B did not acquire after A released")
		}
		select {
		case <-eAcquired:
		default:
			t.Fatalf("waiter E did not acquire after A released")
		}
	})
}

func TestResourceSemaphore_DoCancelRaceNoLeakAndRespectsCancel(t *testing.T) {
	ctx := t.Context()
	const miB = int64(1 << 20)
	s := NewResourceSemaphore("cancel-race", Resources{MemoryBytes: 1000 * miB, CPU: 1})

	// Pre-canceled context must never invoke f.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	called := false
	err := s.Do(canceledCtx, 10, Resources{MemoryBytes: 100 * miB, CPU: 1}, func(context.Context) error {
		called = true
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Do(canceled) = %v; want context.Canceled", err)
	}
	if called {
		t.Fatalf("Do(canceled) invoked callback")
	}

	// Stress the cancel-vs-dispatch race without sleeping: releasing the holder
	// concurrently with canceling a waiter must never leak resources, tids, or servs.
	const iters = 300
	for i := range iters {
		_, doneHold, err := s.WaitAcquire(ctx, 1, Resources{MemoryBytes: 1000 * miB, CPU: 1})
		if err != nil {
			t.Fatalf("iter %d hold WaitAcquire failed: %v", i, err)
		}
		waitCtx, waitCancel := context.WithCancel(ctx)
		started := make(chan struct{})
		doneCh := make(chan error, 1)
		var waiterWG sync.WaitGroup
		waiterWG.Go(func() {
			close(started)
			doneCh <- s.Do(waitCtx, 10, Resources{MemoryBytes: 500 * miB, CPU: 1}, func(context.Context) error {
				return nil
			})
		})
		<-started
		gate := make(chan struct{})
		var raceWG sync.WaitGroup
		raceWG.Go(func() {
			<-gate
			doneHold(nil)
		})
		raceWG.Go(func() {
			<-gate
			waitCancel()
		})
		close(gate)
		raceWG.Wait()
		waiterWG.Wait()
		if err := <-doneCh; err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("iter %d Do returned unexpected error: %v", i, err)
		}
	}

	if got := s.NumServs(); got != 0 {
		t.Fatalf("NumServs() after cancel race = %d; want 0", got)
	}
	// Verify full capacity is still available (no leaked resources).
	_, doneFull, err := s.WaitAcquire(ctx, 1, Resources{MemoryBytes: 1000 * miB, CPU: 1})
	if err != nil {
		t.Fatalf("full capacity WaitAcquire after cancel race failed: %v", err)
	}
	doneFull(nil)
}

func TestResourceSemaphore_SpanNamesAndUniqueTIDs(t *testing.T) {
	const giB = int64(1 << 30)
	base := New("base", 2)
	prio := NewPrioritized("prio", 2)
	res := NewResourceSemaphore("localexec", Resources{MemoryBytes: 4 * giB, CPU: 8})

	if got, want := res.Name(), "localexec/8,4GiB"; got != want {
		t.Errorf("Name() = %q; want %q", got, want)
	}
	if got, want := res.waitSpanName, "wait:localexec/8,4GiB"; got != want {
		t.Errorf("waitSpanName = %q; want %q", got, want)
	}
	if got, want := res.servSpanName, "serv:localexec/8,4GiB"; got != want {
		t.Errorf("servSpanName = %q; want %q", got, want)
	}

	cpuOnly := NewResourceSemaphore("cpuonly", Resources{CPU: 4})
	if got, want := cpuOnly.Name(), "cpuonly/4"; got != want {
		t.Errorf("cpuOnly.Name() = %q; want %q", got, want)
	}

	// Verify ResourceSemaphore allocates TIDs from tidCounter without colliding
	// with Semaphore or Prioritized TID ranges.
	seen := make(map[int]string)
	for range 2 {
		tid := <-base.ch
		seen[tid] = "base"
		base.ch <- tid
	}
	for _, tid := range prio.freeTIDs {
		if prev, dup := seen[tid]; dup {
			t.Fatalf("tid %d collided between %s and prio", tid, prev)
		}
		seen[tid] = "prio"
	}
	res.mu.Lock()
	for range 3 {
		tid := res.allocTidLocked()
		if tid <= 0 {
			t.Fatalf("allocated invalid tid %d; want > 0", tid)
		}
		if prev, dup := seen[tid]; dup {
			t.Fatalf("tid %d collided between %s and resource semaphore", tid, prev)
		}
		seen[tid] = "res"
	}
	res.mu.Unlock()
}
