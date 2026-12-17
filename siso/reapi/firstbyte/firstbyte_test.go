// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package firstbyte

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"

	"google.golang.org/grpc/stats"
)

// No-Signal ctx: TagRPC passthrough, HandleRPC no-op on every event.
func TestHandler_NoSignalInCtxIsNoOp(t *testing.T) {
	h := Handler
	ctx := h.TagRPC(t.Context(), &stats.RPCTagInfo{FullMethodName: "/x/y"})
	h.HandleRPC(ctx, &stats.Begin{})
	h.HandleRPC(ctx, &stats.OutHeader{})
	h.HandleRPC(ctx, &stats.InHeader{})
	h.HandleRPC(ctx, &stats.InPayload{})
	h.HandleRPC(ctx, &stats.End{})
}

func TestHandler_InPayloadClosesSignal(t *testing.T) {
	parent, sig := WithSignal(t.Context())
	h := Handler
	rpcCtx := h.TagRPC(parent, &stats.RPCTagInfo{FullMethodName: "/google.bytestream.ByteStream/Read"})
	select {
	case <-sig.Fired():
		t.Fatal("Signal fired before InPayload")
	default:
	}
	h.HandleRPC(rpcCtx, &stats.InPayload{})
	select {
	case <-sig.Fired():
	default:
		t.Fatal("Signal did not fire on InPayload")
	}
}

// Multiple InPayloads on a shared ctx must not double-close.
func TestHandler_InPayloadIdempotent(t *testing.T) {
	parent, _ := WithSignal(t.Context())
	h := Handler
	rpcCtx := h.TagRPC(parent, &stats.RPCTagInfo{FullMethodName: "/x/y"})
	h.HandleRPC(rpcCtx, &stats.InPayload{})
	h.HandleRPC(rpcCtx, &stats.InPayload{}) // must not panic
}

// Concurrent InPayloads on a shared Signal: exactly one close.
func TestHandler_ConcurrentInPayloadFiresOnce(t *testing.T) {
	parent, sig := WithSignal(t.Context())
	h := Handler
	const goroutines = 100
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for range goroutines {
		go func() {
			defer wg.Done()
			rpcCtx := h.TagRPC(parent, &stats.RPCTagInfo{FullMethodName: "/x/y"})
			h.HandleRPC(rpcCtx, &stats.InPayload{})
		}()
	}
	wg.Wait()
	select {
	case <-sig.Fired():
	default:
		t.Fatal("Signal did not fire under concurrent InPayloads")
	}
}

// Non-InPayload events do not fire the signal; only InPayload does.
func TestHandler_OnlyInPayloadFires(t *testing.T) {
	parent, sig := WithSignal(t.Context())
	h := Handler
	rpcCtx := h.TagRPC(parent, &stats.RPCTagInfo{FullMethodName: "/x/y"})
	h.HandleRPC(rpcCtx, &stats.Begin{})
	h.HandleRPC(rpcCtx, &stats.OutHeader{})
	h.HandleRPC(rpcCtx, &stats.InHeader{})
	select {
	case <-sig.Fired():
		t.Fatal("Signal fired on non-InPayload events")
	default:
	}
	h.HandleRPC(rpcCtx, &stats.End{})
	select {
	case <-sig.Fired():
		t.Fatal("Signal fired on End event")
	default:
	}
}

func TestPauseWatchdog_NoSignalIsNoOp(t *testing.T) {
	resume := PauseWatchdog(t.Context())
	resume()
	resume() // idempotent
}

func TestPauseWatchdog_BlocksUntilResumed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, sig := WithSignal(t.Context())

		gen0, canceled := sig.WaitWhilePaused(ctx)
		if canceled || gen0 != 0 {
			t.Fatalf("WaitWhilePaused before pause = (%d, %v); want (0, false)", gen0, canceled)
		}

		resume1 := PauseWatchdog(ctx)
		resume2 := PauseWatchdog(ctx)
		if gen, paused, _ := sig.PauseState(); !paused || gen != 2 {
			t.Fatalf("PauseState while nested paused = (%d, %v); want (2, true)", gen, paused)
		}

		done := make(chan uint64, 1)
		go func() {
			g, c := sig.WaitWhilePaused(ctx)
			if c {
				t.Errorf("WaitWhilePaused reported canceled while waiting for resume")
			}
			done <- g
		}()
		synctest.Wait()

		// Resuming only one nested pause (even twice) must keep WaitWhilePaused blocked.
		resume1()
		resume1()
		synctest.Wait()
		select {
		case g := <-done:
			t.Fatalf("WaitWhilePaused unblocked after first of two resumes (gen=%d)", g)
		default:
		}

		resume2()
		gotGen := <-done
		if gotGen != 4 {
			t.Errorf("WaitWhilePaused gen after both resumes = %d; want 4", gotGen)
		}
		if gen, paused, resumedAt := sig.PauseState(); paused || gen != 4 || resumedAt.IsZero() {
			t.Errorf("PauseState after resume = (%d, %v, %v); want (4, false, non-zero)", gen, paused, resumedAt)
		}
	})
}

func TestPauseWatchdog_WaitHonorsCtxCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		ctx, sig := WithSignal(ctx)
		resume := PauseWatchdog(ctx)
		defer resume()

		done := make(chan bool, 1)
		go func() {
			_, canceled := sig.WaitWhilePaused(ctx)
			done <- canceled
		}()
		synctest.Wait()
		cancel()
		if canceled := <-done; !canceled {
			t.Error("WaitWhilePaused canceled = false; want true after ctx cancel")
		}
	})
}
