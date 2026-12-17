// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package firstbyte exposes a gRPC stats handler that closes a
// caller-supplied Signal on the first stats.InPayload for any RPC
// tagged against a ctx from WithSignal, and lets downstream stages
// pause the flush no-progress watchdog during local client-side waits
// (PauseWatchdog). stats.InPayload fires after gRPC RecvMsg has decoded
// a full response message, so the Signal detects "first decoded
// message", not strictly first wire byte; on a slow link delivering a
// multi-MiB ReadResponse, bytes may flow before the Signal fires. For
// ByteStream.Read this is still strictly better than user-space read
// progress, which lags decoding further.
//
// Typical use:
//
//	ctx, sig := firstbyte.WithSignal(ctx)
//	go func() {
//	    select {
//	    case <-sig.Fired():
//	    case <-time.After(timeout):
//	        cancel("no wire data within ...")
//	    }
//	}()
//	r, err := source.Open(ctx)
//
// Register with grpc.WithStatsHandler(firstbyte.Handler).
package firstbyte

import (
	"context"
	"sync"
	"time"

	"google.golang.org/grpc/stats"
)

// Signal is the one-shot first-byte notification and local-wait pause
// coordinator for a single download attempt.
type Signal struct {
	fired chan struct{}
	once  sync.Once

	mu        sync.Mutex
	paused    int
	resumed   chan struct{} // closed when paused drops to 0; nil while unpaused
	gen       uint64        // bumped on every pause/resume transition
	resumedAt time.Time     // last time paused dropped to 0
}

// Fired returns a channel that closes on the first observed InPayload.
func (s *Signal) Fired() <-chan struct{} { return s.fired }

// signal closes the channel; idempotent.
func (s *Signal) signal() {
	s.once.Do(func() { close(s.fired) })
}

// PauseWatchdog suspends the no-progress watchdog attached to ctx's Signal
// during a local wait (such as waiting for a stream decoder slot). The
// returned resume function is idempotent and must be called when the wait
// ends. When ctx carries no Signal, PauseWatchdog returns a no-op func.
func PauseWatchdog(ctx context.Context) func() {
	s := signalFromCtx(ctx)
	if s == nil {
		return func() {}
	}
	s.mu.Lock()
	if s.paused == 0 {
		s.resumed = make(chan struct{})
	}
	s.paused++
	s.gen++
	s.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			s.paused--
			s.gen++
			if s.paused == 0 {
				s.resumedAt = time.Now()
				close(s.resumed)
				s.resumed = nil
			}
			s.mu.Unlock()
		})
	}
}

// WaitWhilePaused blocks until no PauseWatchdog calls remain active on s
// or ctx is done. It returns the pause generation once unpaused, and
// whether ctx ended first.
func (s *Signal) WaitWhilePaused(ctx context.Context) (gen uint64, canceled bool) {
	for {
		s.mu.Lock()
		if s.paused == 0 {
			gen = s.gen
			s.mu.Unlock()
			return gen, false
		}
		ch := s.resumed
		s.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return 0, true
		}
	}
}

// PauseState reports s's current pause generation, whether a pause is
// active, and when the last pause ended. A change in gen across a
// watchdog interval means at least one local pause ran during it.
func (s *Signal) PauseState() (gen uint64, paused bool, resumedAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen, s.paused > 0, s.resumedAt
}

type signalCtxKey struct{}

// WithSignal returns a ctx carrying a Signal that the handler closes
// on the first InPayload of any RPC tagged against it.
func WithSignal(ctx context.Context) (context.Context, *Signal) {
	sig := &Signal{fired: make(chan struct{})}
	return context.WithValue(ctx, signalCtxKey{}, sig), sig
}

// signalFromCtx returns the Signal on ctx or nil.
func signalFromCtx(ctx context.Context) *Signal {
	if s, ok := ctx.Value(signalCtxKey{}).(*Signal); ok {
		return s
	}
	return nil
}

type rpcState struct {
	sig *Signal
}

type rpcStateKey struct{}

type handler struct{}

// TagRPC stashes the Signal (if any) so HandleRPC can fire it without
// re-walking ctx. No-Signal ctxs pass through unchanged.
func (handler) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	sig := signalFromCtx(ctx)
	if sig == nil {
		return ctx
	}
	return context.WithValue(ctx, rpcStateKey{}, &rpcState{sig: sig})
}

func (handler) HandleRPC(ctx context.Context, rs stats.RPCStats) {
	if _, ok := rs.(*stats.InPayload); !ok {
		return
	}
	s, ok := ctx.Value(rpcStateKey{}).(*rpcState)
	if !ok {
		return
	}
	s.sig.signal()
}

func (handler) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}
func (handler) HandleConn(context.Context, stats.ConnStats) {}

// Handler is the singleton stats.Handler backing the Signal
// mechanism. Method-agnostic: any RPC reaching InPayload counts as
// "data flowing".
var Handler stats.Handler = handler{}
