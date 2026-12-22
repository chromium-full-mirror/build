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
// A Group tracks in-flight RPCs across its Signals so callers can
// compare an RPC's progress against its peers.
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
	"sync/atomic"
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

	group *Group
	// open counts the Signal's RPCs in flight, and hadRPC is set when the
	// first of them begins.
	open   atomic.Int64
	hadRPC atomic.Bool
	// seen is group.share when this Signal's RPC began or last received data.
	seen atomic.Uint64
}

// Group tracks in-flight RPCs across its Signals so watchdogs can compare a
// silent RPC against its peers. Empty messages (length == 0) are ignored.
type Group struct {
	open    atomic.Int64
	share   atomic.Uint64 // cumulative wire bytes per in-flight RPC, scaled by shareScale
	largest atomic.Int64  // wire size of the largest non-empty message seen

	startOnce sync.Once
	start     time.Time    // when the Group's first RPC began
	received  atomic.Int64 // ns since start of the last non-empty message
	gaveUp    atomic.Int64 // ns since start of the last GiveUpSilent grant
}

// sinceStart returns the monotonic nanoseconds since the Group's first RPC.
func (g *Group) sinceStart() int64 {
	g.startOnce.Do(func() { g.start = time.Now() })
	return int64(time.Since(g.start))
}

// shareScale preserves sub-byte increments when many RPCs are in flight.
const shareScale = 1 << 16

// WithSignal is like the package-level WithSignal, but associates the
// returned Signal with g.
func (g *Group) WithSignal(ctx context.Context) (context.Context, *Signal) {
	sig := &Signal{fired: make(chan struct{}), group: g}
	return context.WithValue(ctx, signalCtxKey{}, sig), sig
}

// Share returns the average wire bytes received per in-flight RPC in s's
// Group since s began or last received data, whether no other Signal has an
// RPC in flight, and whether s has started an RPC in a Group.
func (s *Signal) Share() (bytes int64, alone, ok bool) {
	g := s.group
	if g == nil || !s.hadRPC.Load() {
		return 0, false, false
	}
	// Hold s.mu so s's own began/ended cannot shift g.open relative to
	// s.open between the two loads and falsely report alone.
	s.mu.Lock()
	alone = g.open.Load() <= s.open.Load()
	s.mu.Unlock()
	// Load seen before g.share; the reverse order could observe a newer
	// seen than share and underflow.
	seen := s.seen.Load()
	return int64((g.share.Load() - seen) / shareScale), alone, true
}

// LargestMessage returns the wire size of the largest message received by
// any RPC in s's Group.
func (s *Signal) LargestMessage() int64 {
	if s.group == nil {
		return 0
	}
	return s.group.largest.Load()
}

// GiveUpSilent grants cancellation of s's RPC when the Group has received no
// data for d, rate-limited to one grant per d across the Group. When ok is
// false, retryIn is the earliest it may return true.
func (s *Signal) GiveUpSilent(d time.Duration) (ok bool, retryIn time.Duration) {
	g := s.group
	if g == nil || s.open.Load() <= 0 {
		return false, d
	}
	now := g.sinceStart()
	gaveUp := g.gaveUp.Load()
	if quiet := time.Duration(now - max(g.received.Load(), gaveUp)); quiet < d {
		return false, d - quiet
	}
	return g.gaveUp.CompareAndSwap(gaveUp, now), d
}

func (s *Signal) began() {
	g := s.group
	if g == nil {
		return
	}
	g.startOnce.Do(func() { g.start = time.Now() })
	s.seen.Store(g.share.Load())
	// Update g.open before s.open under s.mu so peer contributions to g.open
	// are always >= 0 and Share observes a consistent s.open.
	s.mu.Lock()
	g.open.Add(1)
	s.open.Add(1)
	s.hadRPC.Store(true)
	s.mu.Unlock()
}

func (s *Signal) received(length, wireLength int) {
	if g := s.group; g != nil && length > 0 && wireLength > 0 {
		g.received.Store(g.sinceStart())
		for {
			largest := g.largest.Load()
			if int64(wireLength) <= largest || g.largest.CompareAndSwap(largest, int64(wireLength)) {
				break
			}
		}
		s.seen.Store(g.share.Add(uint64(wireLength) * shareScale / uint64(max(g.open.Load(), 1))))
	}
	s.signal()
}

func (s *Signal) ended() {
	g := s.group
	if g == nil {
		return
	}
	s.mu.Lock()
	s.open.Add(-1)
	g.open.Add(-1)
	s.mu.Unlock()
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
				if s.group != nil {
					s.seen.Store(s.group.share.Load())
				}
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
	sig   *Signal
	ended atomic.Bool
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
	sig.began()
	return context.WithValue(ctx, rpcStateKey{}, &rpcState{sig: sig})
}

func (handler) HandleRPC(ctx context.Context, rs stats.RPCStats) {
	switch rs := rs.(type) {
	case *stats.InPayload:
		if s, ok := ctx.Value(rpcStateKey{}).(*rpcState); ok {
			s.sig.received(rs.Length, rs.WireLength)
		}
	case *stats.End:
		if s, ok := ctx.Value(rpcStateKey{}).(*rpcState); ok && s.ended.CompareAndSwap(false, true) {
			s.sig.ended()
		}
	}
}

func (handler) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}
func (handler) HandleConn(context.Context, stats.ConnStats) {}

// Handler is the singleton stats.Handler backing the Signal
// mechanism. Method-agnostic: any RPC reaching InPayload counts as
// "data flowing".
var Handler stats.Handler = handler{}
