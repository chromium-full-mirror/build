// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package execution

import (
	"container/list"
	"context"
	"sync"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/status"
)

// maxCompletedOps bounds how many completed operations trackerStore retains
// within completedOpTTL so large builds cannot grow memory without bound.
const maxCompletedOps = 10000

// completedEntry tracks a finished operation in trackerStore's eviction queue.
type completedEntry struct {
	name  string
	timer *time.Timer
}

// trackerStore maps operation names to active and recently completed
// *opTrackers, bounding completed entries by TTL and maxCompleted.
type trackerStore struct {
	mu           sync.RWMutex
	byName       map[string]*opTracker
	completed    list.List // front = oldest completed *completedEntry
	completedBy  map[string]*list.Element
	maxCompleted int // <= 0 uses maxCompletedOps
}

// add registers an active operation tracker.
func (s *trackerStore) add(tr *opTracker) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byName == nil {
		s.byName = make(map[string]*opTracker)
	}
	s.byName[tr.name] = tr
}

// get looks up an active or retained completed operation tracker by name.
func (s *trackerStore) get(name string) (*opTracker, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	tr, ok := s.byName[name]
	return tr, ok
}

// markCompleted schedules name for removal after ttl and evicts the oldest
// completed entries if more than maxCompleted are retained.
func (s *trackerStore) markCompleted(name string, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Ignore operations that are absent or already marked completed.
	if _, ok := s.byName[name]; !ok {
		return
	}
	if s.completedBy == nil {
		s.completedBy = make(map[string]*list.Element)
	}
	if _, already := s.completedBy[name]; already {
		return
	}

	// Enqueue at the tail and start its TTL expiry timer.
	entry := &completedEntry{name: name}
	elem := s.completed.PushBack(entry)
	s.completedBy[name] = elem
	entry.timer = time.AfterFunc(ttl, func() { s.expire(elem) })

	// Evict the oldest completed entries while over the cap.
	limit := s.maxCompleted
	if limit <= 0 {
		limit = maxCompletedOps
	}
	for s.completed.Len() > limit {
		oldest := s.completed.Front()
		oldEntry := oldest.Value.(*completedEntry)
		s.completed.Remove(oldest)
		delete(s.completedBy, oldEntry.name)
		delete(s.byName, oldEntry.name)
		if oldEntry.timer != nil {
			oldEntry.timer.Stop()
		}
	}
}

// expire removes elem if it is still the active completed entry for its name.
func (s *trackerStore) expire(elem *list.Element) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := elem.Value.(*completedEntry)
	if cur, ok := s.completedBy[entry.name]; ok && cur == elem {
		s.completed.Remove(elem)
		delete(s.completedBy, entry.name)
		delete(s.byName, entry.name)
	}
}

// opTracker holds the state of one Execute operation. The worker goroutine
// that runs the operation reports each new state with advance, and any number
// of subscribers follow the operation with streamTo: the Execute RPC that
// started it and WaitExecution RPCs that attach to it later. Its methods are
// safe for concurrent use.
type opTracker struct {
	// name is the operation name, "operations/<uuid>".
	name string

	// mu guards the fields below.
	mu sync.Mutex
	// op is the latest Operation message. It is never nil.
	op *longrunningpb.Operation
	// prepareFinal, if non-nil, produces the final Operation delivered to a
	// caller from op (e.g. lazily inlining outputs from CAS on read).
	prepareFinal func(*longrunningpb.Operation) (*longrunningpb.Operation, error)
	// err is the error the operation failed with, if any.
	err error
	// done reports whether the operation has finished, successfully or not.
	done bool
	// waiters is closed and replaced by every advance, to wake the
	// subscribers.
	waiters chan struct{}
}

// newOpTracker returns a tracker for the operation called name, whose current
// Operation message is initial. initial must not be nil.
func newOpTracker(name string, initial *longrunningpb.Operation) *opTracker {
	return &opTracker{
		name:    name,
		op:      initial,
		waiters: make(chan struct{}),
	}
}

// advance records the operation's next state and wakes all subscribers. A
// non-nil op replaces the current Operation message. done or a non-nil err
// finishes the operation, after which advance does nothing.
func (t *opTracker) advance(op *longrunningpb.Operation, done bool, err error) {
	// Record the new state and replace the wakeup channel.
	t.mu.Lock()
	if t.done {
		t.mu.Unlock()
		return
	}
	if op != nil {
		t.op = op
	}
	t.err = err
	t.done = done || err != nil
	prev := t.waiters
	t.waiters = make(chan struct{})
	t.mu.Unlock()

	// Wake the subscribers that wait on the replaced channel.
	close(prev)
}

// setPrepareFinal installs a callback invoked on read to build the final
// completed Operation from the stored digest-only Operation.
func (t *opTracker) setPrepareFinal(fn func(*longrunningpb.Operation) (*longrunningpb.Operation, error)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.prepareFinal = fn
}

// snapshot returns the operation's current state and a channel that the next
// advance closes.
func (t *opTracker) snapshot() (op *longrunningpb.Operation, done bool, next <-chan struct{}, err error) {
	op, done, next, _, err = t.snapshotState()
	return op, done, next, err
}

// snapshotState returns the operation's current state along with its optional
// final-operation transformer.
func (t *opTracker) snapshotState() (op *longrunningpb.Operation, done bool, next <-chan struct{}, prepare func(*longrunningpb.Operation) (*longrunningpb.Operation, error), err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.op, t.done, t.waiters, t.prepareFinal, t.err
}

// currentOperation returns the latest Operation for unary callers such as
// GetOperation, formatting failures via executionFailed and applying
// prepareFinal once completed.
func (t *opTracker) currentOperation() (*longrunningpb.Operation, error) {
	op, done, _, prepare, opErr := t.snapshotState()
	if done && opErr != nil {
		return executionFailed(op, opErr)
	}
	if done && prepare != nil {
		return prepare(op)
	}
	return op, nil
}

// streamTo streams state updates to send until the operation finishes or ctx
// ends, coalescing superseded updates while always delivering the final
// message (via executionFailed on error).
func (t *opTracker) streamTo(ctx context.Context, send func(*longrunningpb.Operation) error) error {
	var lastSent *longrunningpb.Operation
	for {
		// Take the operation's current state.
		op, done, next, prepare, opErr := t.snapshotState()

		// Report a failure in the final message, not as the call's status,
		// which a client would retry with WaitExecution and get again until
		// the operation expires.
		if done && opErr != nil {
			failed, err := executionFailed(op, opErr)
			if err != nil {
				return err
			}
			return send(failed)
		}

		// Send the current Operation message unless it was already sent, and
		// stop once the operation has finished.
		if op != lastSent {
			toSend := op
			if done && prepare != nil {
				var err error
				toSend, err = prepare(op)
				if err != nil {
					return err
				}
			}
			if err := send(toSend); err != nil {
				return err
			}
			lastSent = op
		}
		if done {
			return nil
		}

		// Wait for the next state.
		select {
		case <-next:
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		}
	}
}
