// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package semaphore

import (
	"container/heap"
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/status"

	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/o11y/trace"
)

// Resources holds multi-dimensional resource quantities (memory in bytes,
// CPU threads) tracked by ResourceSemaphore.
type Resources struct {
	MemoryBytes int64
	CPU         int64
}

// FormatMemoryBytes formats a positive byte count using the largest exact
// binary unit (TiB, GiB, MiB, KiB) or B.
func FormatMemoryBytes(b int64) string {
	const (
		kiB = 1 << 10
		miB = 1 << 20
		giB = 1 << 30
		tiB = 1 << 40
	)
	switch {
	case b > 0 && b%tiB == 0:
		return fmt.Sprintf("%dTiB", b/tiB)
	case b > 0 && b%giB == 0:
		return fmt.Sprintf("%dGiB", b/giB)
	case b > 0 && b%miB == 0:
		return fmt.Sprintf("%dMiB", b/miB)
	case b > 0 && b%kiB == 0:
		return fmt.Sprintf("%dKiB", b/kiB)
	default:
		return fmt.Sprintf("%dB", b)
	}
}

func (r Resources) capLabel() string {
	if r.MemoryBytes > 0 {
		return fmt.Sprintf("%d,%s", r.CPU, FormatMemoryBytes(r.MemoryBytes))
	}
	return fmt.Sprintf("%d", r.CPU)
}

type resourceWaiter struct {
	weight  int
	seq     uint64
	req     Resources
	index   int // index in main waiters heap (-1 when absent)
	bfIndex int // index in backfill heap (-1 when absent)
	tid     int
	state   atomic.Int32
	ch      chan struct{}
}

type resourceWaiterQueue []*resourceWaiter

func (q resourceWaiterQueue) Len() int { return len(q) }

func (q resourceWaiterQueue) Less(i, j int) bool {
	if q[i].weight != q[j].weight {
		return q[i].weight > q[j].weight
	}
	return q[i].seq < q[j].seq
}

func (q resourceWaiterQueue) Swap(i, j int) {
	q[i], q[j] = q[j], q[i]
	q[i].index = i
	q[j].index = j
}

func (q *resourceWaiterQueue) Push(x any) {
	w := x.(*resourceWaiter)
	w.index = len(*q)
	*q = append(*q, w)
}

func (q *resourceWaiterQueue) Pop() any {
	old := *q
	n := len(old)
	w := old[n-1]
	old[n-1] = nil
	w.index = -1
	*q = old[:n-1]
	return w
}

type backfillWaiterQueue []*resourceWaiter

func (q backfillWaiterQueue) Len() int { return len(q) }

func (q backfillWaiterQueue) Less(i, j int) bool {
	if q[i].weight != q[j].weight {
		return q[i].weight > q[j].weight
	}
	return q[i].seq < q[j].seq
}

func (q backfillWaiterQueue) Swap(i, j int) {
	q[i], q[j] = q[j], q[i]
	q[i].bfIndex = i
	q[j].bfIndex = j
}

func (q *backfillWaiterQueue) Push(x any) {
	w := x.(*resourceWaiter)
	w.bfIndex = len(*q)
	*q = append(*q, w)
}

func (q *backfillWaiterQueue) Pop() any {
	old := *q
	n := len(old)
	w := old[n-1]
	old[n-1] = nil
	w.bfIndex = -1
	*q = old[:n-1]
	return w
}

// ResourceSemaphore is a semaphore tracking multiple resource dimensions
// atomically with priority ordering, head-of-line reservation for memory-bound
// waiters, and zero-delay backfill for unpooled CPU-only ({MemoryBytes:0, CPU:1})
// actions when spare CPUs exceed the head waiter's CPU reservation.
type ResourceSemaphore struct {
	name         string
	waitSpanName string
	servSpanName string

	waits atomic.Int64
	reqs  atomic.Int64
	servs atomic.Int64

	waitStat stat
	servStat stat

	mu       sync.Mutex
	cap      Resources
	avail    Resources
	waiters  resourceWaiterQueue
	backfill backfillWaiterQueue
	nextSeq  uint64
	freeTids []int
}

// NewResourceSemaphore creates a new ResourceSemaphore with the given capacities.
// A dimension with capacity <= 0 is treated as unbounded/disabled.
func NewResourceSemaphore(name string, cap Resources) *ResourceSemaphore {
	label := fmt.Sprintf("%s/%s", name, cap.capLabel())
	return &ResourceSemaphore{
		name:         label,
		waitSpanName: "wait:" + label,
		servSpanName: "serv:" + label,
		cap:          cap,
		avail:        cap,
	}
}

// Name returns the name of the semaphore.
func (s *ResourceSemaphore) Name() string {
	if s == nil {
		return ""
	}
	return s.name
}

// Capacity returns the CPU capacity of the semaphore.
func (s *ResourceSemaphore) Capacity() int {
	if s == nil {
		return 0
	}
	return int(s.cap.CPU)
}

// ResourceCapacity returns all configured resource capacities.
func (s *ResourceSemaphore) ResourceCapacity() Resources {
	if s == nil {
		return Resources{}
	}
	return s.cap
}

// NumServs returns the number of currently active acquisitions.
func (s *ResourceSemaphore) NumServs() int {
	if s == nil {
		return 0
	}
	return int(s.servs.Load())
}

// NumWaits returns the number of currently waiting requests.
func (s *ResourceSemaphore) NumWaits() int {
	if s == nil {
		return 0
	}
	return int(s.waits.Load())
}

// NumRequests returns the total number of served requests.
func (s *ResourceSemaphore) NumRequests() int {
	if s == nil {
		return 0
	}
	return int(s.reqs.Load())
}

// Stat returns semaphore statistics.
func (s *ResourceSemaphore) Stat() Stat {
	if s == nil {
		return Stat{}
	}
	return newStat(s.name, &s.waitStat, &s.servStat)
}

// clampLocked clamps positive requested dimensions against active capacities
// and returns clamped resources along with a warning message if any dimension
// was clamped. When memory exceeds an active memory capacity, CPU is also
// raised to the full active CPU capacity so the oversized action runs solo.
func (s *ResourceSemaphore) clampLocked(req Resources) (Resources, string) {
	var clamped Resources
	var msg string
	clampDim := func(dim string, r, c int64) int64 {
		if c <= 0 || r <= 0 {
			return 0
		}
		if r > c {
			if msg == "" {
				msg = fmt.Sprintf("clamping %s request: %s=%d exceeds capacity %d (using %d)", s.name, dim, r, c, c)
			} else {
				msg += fmt.Sprintf(", %s=%d>%d->%d", dim, r, c, c)
			}
			return c
		}
		return r
	}
	clamped.MemoryBytes = clampDim("memory", req.MemoryBytes, s.cap.MemoryBytes)
	clamped.CPU = clampDim("cpu", req.CPU, s.cap.CPU)
	if s.cap.MemoryBytes > 0 && req.MemoryBytes > s.cap.MemoryBytes && s.cap.CPU > 0 && clamped.CPU < s.cap.CPU {
		msg += fmt.Sprintf(", cpu=%d->%d (solo for oversized memory)", clamped.CPU, s.cap.CPU)
		clamped.CPU = s.cap.CPU
	}
	return clamped, msg
}

func (s *ResourceSemaphore) fitsLocked(req Resources) bool {
	if s.cap.MemoryBytes > 0 && s.avail.MemoryBytes < req.MemoryBytes {
		return false
	}
	if s.cap.CPU > 0 && s.avail.CPU < req.CPU {
		return false
	}
	return true
}

func (s *ResourceSemaphore) isBackfillable(req Resources) bool {
	return req.MemoryBytes == 0 && (req.CPU == 1 || (s.cap.CPU <= 0 && req.CPU == 0))
}

// canBackfillLocked reports whether an unpooled CPU-only request can run while
// head is waiting without encroaching on head's CPU reservation.
func (s *ResourceSemaphore) canBackfillLocked(req Resources, head *resourceWaiter) bool {
	if !s.isBackfillable(req) || !s.fitsLocked(req) {
		return false
	}
	return s.cap.CPU <= 0 || s.avail.CPU-req.CPU >= head.req.CPU
}

func (s *ResourceSemaphore) reserveLocked(req Resources) {
	if s.cap.MemoryBytes > 0 {
		s.avail.MemoryBytes -= req.MemoryBytes
	}
	if s.cap.CPU > 0 {
		s.avail.CPU -= req.CPU
	}
	s.servs.Add(1)
}

func (s *ResourceSemaphore) releaseLocked(req Resources, tid int) {
	if s.cap.MemoryBytes > 0 {
		s.avail.MemoryBytes = min(s.cap.MemoryBytes, s.avail.MemoryBytes+req.MemoryBytes)
	}
	if s.cap.CPU > 0 {
		s.avail.CPU = min(s.cap.CPU, s.avail.CPU+req.CPU)
	}
	s.servs.Add(-1)
	s.freeTids = append(s.freeTids, tid)
	s.dispatchLocked()
}

func (s *ResourceSemaphore) allocTidLocked() int {
	if n := len(s.freeTids); n > 0 {
		tid := s.freeTids[n-1]
		s.freeTids = s.freeTids[:n-1]
		return tid
	}
	return int(tidCounter.Add(1)) - 1
}

func (s *ResourceSemaphore) enqueueWaiterLocked(w *resourceWaiter) {
	heap.Push(&s.waiters, w)
	if s.isBackfillable(w.req) {
		heap.Push(&s.backfill, w)
	}
}

func (s *ResourceSemaphore) removeWaiterLocked(w *resourceWaiter) {
	if w.index >= 0 {
		heap.Remove(&s.waiters, w.index)
	}
	if w.bfIndex >= 0 {
		heap.Remove(&s.backfill, w.bfIndex)
	}
}

func (s *ResourceSemaphore) pruneCanceledHeadsLocked() {
	for len(s.waiters) > 0 && s.waiters[0].state.Load() == stateCanceled {
		s.removeWaiterLocked(s.waiters[0])
	}
	for len(s.backfill) > 0 && s.backfill[0].state.Load() == stateCanceled {
		s.removeWaiterLocked(s.backfill[0])
	}
}

func (s *ResourceSemaphore) dispatchLocked() {
	for len(s.waiters) > 0 {
		w := s.waiters[0]
		if w.state.Load() == stateCanceled {
			s.removeWaiterLocked(w)
			continue
		}
		if !s.fitsLocked(w.req) {
			break
		}
		s.removeWaiterLocked(w)
		if !w.state.CompareAndSwap(stateWaiting, stateAcquired) {
			continue
		}
		s.reserveLocked(w.req)
		w.tid = s.allocTidLocked()
		close(w.ch)
	}
	if len(s.waiters) == 0 {
		return
	}
	// Zero-delay backfill: while waiters[0] is blocked (e.g. waiting for
	// memory), dispatch unpooled {MemoryBytes:0, CPU:1} waiters only while
	// keeping waiters[0].req.CPU idle so waiters[0] starts with zero delay
	// once its bottleneck resource frees.
	head := s.waiters[0]
	for len(s.backfill) > 0 {
		b := s.backfill[0]
		if b.state.Load() == stateCanceled {
			s.removeWaiterLocked(b)
			continue
		}
		if !s.canBackfillLocked(b.req, head) {
			break
		}
		s.removeWaiterLocked(b)
		if !b.state.CompareAndSwap(stateWaiting, stateAcquired) {
			continue
		}
		s.reserveLocked(b.req)
		b.tid = s.allocTidLocked()
		close(b.ch)
	}
}

func (s *ResourceSemaphore) beginServe(ctx context.Context, priority int, req Resources, tid int, waitDur time.Duration) (context.Context, func(error)) {
	s.waitStat.update(waitDur, false)
	s.reqs.Add(1)
	ctx, servSpan := trace.NewSpan(ctx, s.servSpanName)
	servSpan.SetTid(tid)
	servSpan.SetAttr("weight", priority)
	start := time.Now()
	var once sync.Once
	done := func(err error) {
		once.Do(func() {
			if servSpan != nil {
				st, ok := status.FromError(err)
				if !ok {
					st = status.FromContextError(err)
				}
				servSpan.Close(st.Proto())
			}
			s.servStat.update(time.Since(start), err != nil)
			s.mu.Lock()
			s.releaseLocked(req, tid)
			s.mu.Unlock()
		})
	}
	return ctx, done
}

// WaitAcquire acquires the requested resources with the given priority (higher
// runs first). It returns a derived context, a release callback, or an error
// if ctx is canceled before acquisition.
func (s *ResourceSemaphore) WaitAcquire(ctx context.Context, priority int, req Resources) (context.Context, func(error), error) {
	if err := ctx.Err(); err != nil {
		return ctx, func(error) {}, context.Cause(ctx)
	}
	now := time.Now()
	_, waitSpan := trace.NewSpan(ctx, s.waitSpanName)
	waitSpan.SetAttr("weight", priority)
	s.waits.Add(1)
	defer waitSpan.Close(nil)
	defer s.waits.Add(-1)

	s.mu.Lock()
	clamped, warnMsg := s.clampLocked(req)
	s.pruneCanceledHeadsLocked()
	canAcquire := false
	if s.fitsLocked(clamped) {
		if len(s.waiters) == 0 || priority > s.waiters[0].weight {
			canAcquire = true
		} else if (len(s.backfill) == 0 || priority > s.backfill[0].weight) && s.canBackfillLocked(clamped, s.waiters[0]) {
			canAcquire = true
		}
	}
	if canAcquire {
		s.reserveLocked(clamped)
		tid := s.allocTidLocked()
		s.mu.Unlock()
		if warnMsg != "" {
			clog.Warningf(ctx, "%s", warnMsg)
		}
		serveCtx, done := s.beginServe(ctx, priority, clamped, tid, time.Since(now))
		return serveCtx, done, nil
	}
	w := &resourceWaiter{
		weight:  priority,
		seq:     s.nextSeq,
		req:     clamped,
		index:   -1,
		bfIndex: -1,
		ch:      make(chan struct{}),
	}
	s.nextSeq++
	s.enqueueWaiterLocked(w)
	s.dispatchLocked()
	s.mu.Unlock()
	if warnMsg != "" {
		clog.Warningf(ctx, "%s", warnMsg)
	}

	select {
	case <-w.ch:
		if ctx.Err() != nil {
			s.mu.Lock()
			s.releaseLocked(clamped, w.tid)
			s.mu.Unlock()
			s.waitStat.update(time.Since(now), true)
			return ctx, func(error) {}, context.Cause(ctx)
		}
		serveCtx, done := s.beginServe(ctx, priority, clamped, w.tid, time.Since(now))
		return serveCtx, done, nil
	case <-ctx.Done():
		if !w.state.CompareAndSwap(stateWaiting, stateCanceled) {
			<-w.ch
			s.mu.Lock()
			s.releaseLocked(clamped, w.tid)
			s.mu.Unlock()
			s.waitStat.update(time.Since(now), true)
			return ctx, func(error) {}, context.Cause(ctx)
		}
		s.mu.Lock()
		s.removeWaiterLocked(w)
		s.dispatchLocked()
		s.mu.Unlock()
		s.waitStat.update(time.Since(now), true)
		return ctx, func(error) {}, context.Cause(ctx)
	}
}

// Do acquires the requested resources with the given priority, invokes f, and
// releases the resources when f returns.
func (s *ResourceSemaphore) Do(ctx context.Context, priority int, req Resources, f func(context.Context) error) (err error) {
	var done func(error)
	ctx, done, err = s.WaitAcquire(ctx, priority, req)
	if err != nil {
		return err
	}
	defer func() {
		done(err)
	}()
	// After acquiring, check if the context has been canceled.
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	err = f(ctx)
	return err
}
