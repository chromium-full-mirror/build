// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package execution

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"
)

// TestOpTrackerSubscribeBeforeAdvance checks that a subscriber that attaches
// before the first advance receives the initial message and then every new
// one.
func TestOpTrackerSubscribeBeforeAdvance(t *testing.T) {
	// Subscribe to a new tracker.
	tr := newOpTracker("operations/x", opNamed("cache"))
	recv, ack, done := subscribeSerialized(t, tr)

	// Advance through every stage, letting the subscriber receive each one.
	expect := func(want string) {
		t.Helper()
		if got := (<-recv).GetName(); got != want {
			t.Fatalf("received %q, want %q", got, want)
		}
		ack <- struct{}{}
	}
	expect("cache")
	tr.advance(opNamed("queued"), false, nil)
	expect("queued")
	tr.advance(opNamed("executing"), false, nil)
	expect("executing")
	tr.advance(opNamed("completed"), true, nil)
	expect("completed")

	// Check that the subscriber ends without an error.
	if err := <-done; err != nil {
		t.Errorf("streamTo: %v", err)
	}
}

// TestOpTrackerSubscribeAfterAdvance checks that a subscriber that attaches
// late receives the current message first, not the earlier ones, and then
// every new one.
func TestOpTrackerSubscribeAfterAdvance(t *testing.T) {
	// Advance before subscribing.
	tr := newOpTracker("operations/x", opNamed("cache"))
	tr.advance(opNamed("queued"), false, nil)
	tr.advance(opNamed("executing"), false, nil)
	recv, ack, done := subscribeSerialized(t, tr)

	// Check the first message, then finish and check the next one.
	if got, want := (<-recv).GetName(), "executing"; got != want {
		t.Fatalf("first message = %q, want %q", got, want)
	}
	ack <- struct{}{}
	tr.advance(opNamed("completed"), true, nil)
	if got, want := (<-recv).GetName(), "completed"; got != want {
		t.Fatalf("second message = %q, want %q", got, want)
	}
	ack <- struct{}{}

	// Check that the subscriber ends without an error.
	if err := <-done; err != nil {
		t.Errorf("streamTo: %v", err)
	}
}

// TestOpTrackerSubscribeAfterDone checks that a subscriber of a finished
// operation receives only the final message and returns right away.
func TestOpTrackerSubscribeAfterDone(t *testing.T) {
	// Finish the operation before subscribing.
	tr := newOpTracker("operations/x", opNamed("cache"))
	tr.advance(opNamed("completed"), true, nil)

	// Check what a subscriber receives.
	ops, err := collectAll(t, tr)
	if err != nil {
		t.Fatalf("streamTo: %v", err)
	}
	if got, want := opTags(ops), []string{"completed"}; !slices.Equal(got, want) {
		t.Errorf("received %q, want %q", got, want)
	}
}

// TestOpTrackerTerminalError checks that every subscriber of a failed
// operation, attached before or after the failure, receives the final message
// from executionFailed and returns no error.
func TestOpTrackerTerminalError(t *testing.T) {
	// Fail an operation once a subscriber has attached.
	initial, err := executionStage(&repb.Digest{Hash: "abc", SizeBytes: 1}, uuid.New(), repb.ExecutionStage_CACHE_CHECK)
	if err != nil {
		t.Fatalf("executionStage: %v", err)
	}
	tr := newOpTracker(initial.GetName(), initial)
	wantErr := status.Error(codes.Internal, "boom")
	var early []*longrunningpb.Operation
	attached := make(chan struct{})
	earlyErr := make(chan error, 1)
	go func() {
		earlyErr <- tr.streamTo(t.Context(), func(op *longrunningpb.Operation) error {
			if early == nil {
				close(attached)
			}
			early = append(early, op)
			return nil
		})
	}()
	<-attached
	tr.advance(nil, true, wantErr)
	if err := <-earlyErr; err != nil {
		t.Fatalf("early subscriber: streamTo: %v", err)
	}

	// Subscribe late, and check what both subscribers received.
	late, err := collectAll(t, tr)
	if err != nil {
		t.Fatalf("late subscriber: streamTo: %v", err)
	}
	wantFinal, err := executionFailed(initial, wantErr)
	if err != nil {
		t.Fatalf("executionFailed: %v", err)
	}
	for _, tc := range []struct {
		name string
		got  []*longrunningpb.Operation
		want []*longrunningpb.Operation
	}{
		{name: "early", got: early, want: []*longrunningpb.Operation{initial, wantFinal}},
		{name: "late", got: late, want: []*longrunningpb.Operation{wantFinal}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !slices.EqualFunc(tc.got, tc.want, func(a, b *longrunningpb.Operation) bool { return proto.Equal(a, b) }) {
				t.Errorf("received %v, want %v", tc.got, tc.want)
			}
		})
	}
}

// TestOpTrackerCtxCancel checks that a subscriber whose context is canceled
// gets a Canceled status, and that this affects neither other subscribers nor
// the operation.
func TestOpTrackerCtxCancel(t *testing.T) {
	// Attach a subscriber with a cancelable context and one without.
	tr := newOpTracker("operations/x", opNamed("cache"))
	ctx, cancel := context.WithCancel(t.Context())
	canceledAttached, canceled := subscribe(ctx, tr)
	survivorAttached, survivor := subscribe(t.Context(), tr)
	<-canceledAttached
	<-survivorAttached

	// Cancel the first subscriber.
	cancel()
	err := <-canceled
	if got, want := status.Code(err), codes.Canceled; got != want {
		t.Errorf("canceled subscriber: code = %v, want %v (err = %v)", got, want, err)
	}

	// Finish the operation, and check that the other subscriber sees it.
	tr.advance(opNamed("completed"), true, nil)
	if err := <-survivor; err != nil {
		t.Errorf("other subscriber: %v", err)
	}
}

// TestOpTrackerConcurrentSubscribers checks that concurrent subscribers each
// receive messages in order, without duplicates, ending with the final one.
// A subscriber may miss intermediate messages that were replaced before it
// took its next snapshot.
func TestOpTrackerConcurrentSubscribers(t *testing.T) {
	// Start the subscribers, wait until each has received the first message,
	// then advance through every stage.
	tr := newOpTracker("operations/x", opNamed("cache"))
	const n = 8
	var wg, attached sync.WaitGroup
	attached.Add(n)
	results := make([][]*longrunningpb.Operation, n)
	for i := range n {
		wg.Go(func() {
			var once sync.Once
			_ = tr.streamTo(t.Context(), func(op *longrunningpb.Operation) error {
				results[i] = append(results[i], op)
				once.Do(attached.Done)
				return nil
			})
		})
	}
	attached.Wait()
	tr.advance(opNamed("queued"), false, nil)
	tr.advance(opNamed("executing"), false, nil)
	tr.advance(opNamed("completed"), true, nil)
	wg.Wait()

	// Check what each subscriber received.
	for i, ops := range results {
		if len(ops) == 0 || ops[len(ops)-1].GetName() != "completed" {
			t.Errorf("subscriber %d received %q, want it to end with %q", i, opTags(ops), "completed")
		}
		if !isInOrder(ops) {
			t.Errorf("subscriber %d received %q, want stages in order without duplicates", i, opTags(ops))
		}
	}
}

// TestOpTrackerAdvanceAfterDoneIsNoop checks that advancing a finished
// operation changes nothing.
func TestOpTrackerAdvanceAfterDoneIsNoop(t *testing.T) {
	// Finish the operation, then advance it again.
	tr := newOpTracker("operations/x", opNamed("cache"))
	tr.advance(opNamed("completed"), true, nil)
	tr.advance(opNamed("ghost"), true, errors.New("late"))

	// Check that a subscriber sees only the first final state.
	ops, err := collectAll(t, tr)
	if err != nil {
		t.Errorf("streamTo: %v", err)
	}
	if got, want := opTags(ops), []string{"completed"}; !slices.Equal(got, want) {
		t.Errorf("received %q, want %q", got, want)
	}
}

// opNamed returns an Operation whose Name is tag, so tests can tell which
// message a subscriber received.
func opNamed(tag string) *longrunningpb.Operation {
	return &longrunningpb.Operation{Name: tag}
}

// collectAll subscribes to tr until streamTo returns, and returns the
// messages it received, in order, and streamTo's error.
func collectAll(t *testing.T, tr *opTracker) ([]*longrunningpb.Operation, error) {
	t.Helper()
	var got []*longrunningpb.Operation
	err := tr.streamTo(t.Context(), func(op *longrunningpb.Operation) error {
		got = append(got, op)
		return nil
	})
	return got, err
}

// subscribe subscribes to tr under ctx in a new goroutine. attached is closed
// once the subscriber has received its first message, so any later advance
// reaches it, and result receives streamTo's error.
func subscribe(ctx context.Context, tr *opTracker) (attached <-chan struct{}, result <-chan error) {
	attachedc := make(chan struct{})
	resultc := make(chan error, 1)
	go func() {
		var once sync.Once
		resultc <- tr.streamTo(ctx, func(*longrunningpb.Operation) error {
			once.Do(func() { close(attachedc) })
			return nil
		})
	}()
	return attachedc, resultc
}

// subscribeSerialized subscribes to tr in a new goroutine that delivers each
// message to recv and then waits for ack before it takes its next snapshot.
// The test can thus advance after each receive and observe every stage. done
// receives streamTo's error after recv is closed.
func subscribeSerialized(t *testing.T, tr *opTracker) (recv <-chan *longrunningpb.Operation, ack chan<- struct{}, done <-chan error) {
	t.Helper()
	recvc := make(chan *longrunningpb.Operation)
	ackc := make(chan struct{})
	donec := make(chan error, 1)
	go func() {
		err := tr.streamTo(t.Context(), func(op *longrunningpb.Operation) error {
			recvc <- op
			<-ackc
			return nil
		})
		close(recvc)
		donec <- err
	}()
	return recvc, ackc, donec
}

// opTags returns the names of ops.
func opTags(ops []*longrunningpb.Operation) []string {
	tags := make([]string, len(ops))
	for i, op := range ops {
		tags[i] = op.GetName()
	}
	return tags
}

// isInOrder reports whether ops carry tags of the stages "cache", "queued",
// "executing" and "completed" in that order, each at most once.
func isInOrder(ops []*longrunningpb.Operation) bool {
	rank := map[string]int{"cache": 0, "queued": 1, "executing": 2, "completed": 3}
	last := -1
	for _, op := range ops {
		r, ok := rank[op.GetName()]
		if !ok || r <= last {
			return false
		}
		last = r
	}
	return true
}

// TestTrackerStore_EvictsOldestCompleted checks that trackerStore bounds
// retained completed trackers by evicting the oldest ones while keeping active
// trackers untouched and cancelling evicted timers.
func TestTrackerStore_EvictsOldestCompleted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &trackerStore{maxCompleted: 3}

		// Register two active operations that remain running.
		for _, name := range []string{"operations/running-1", "operations/running-2"} {
			store.add(newOpTracker(name, opNamed("executing")))
		}

		// Register and complete five operations, exceeding the cap of 3.
		for i := 1; i <= 5; i++ {
			name := fmt.Sprintf("operations/done-%d", i)
			store.add(newOpTracker(name, opNamed("completed")))
			store.markCompleted(name, completedOpTTL)
		}

		// Verify the two oldest completed operations were evicted, the three
		// newest remain, and running operations were untouched.
		for _, name := range []string{"operations/done-1", "operations/done-2"} {
			if _, ok := store.get(name); ok {
				t.Errorf("get(%q) = true, want false (evicted)", name)
			}
		}
		for _, name := range []string{"operations/done-3", "operations/done-4", "operations/done-5"} {
			if _, ok := store.get(name); !ok {
				t.Errorf("get(%q) = false, want true (retained)", name)
			}
		}
		for _, name := range []string{"operations/running-1", "operations/running-2"} {
			if _, ok := store.get(name); !ok {
				t.Errorf("get(%q) = false, want true (still running)", name)
			}
		}

		// Advance past completedOpTTL and verify remaining completed entries
		// expire while running operations still stay tracked.
		time.Sleep(completedOpTTL)
		synctest.Wait()
		for _, name := range []string{"operations/done-3", "operations/done-4", "operations/done-5"} {
			if _, ok := store.get(name); ok {
				t.Errorf("get(%q) after TTL = true, want false", name)
			}
		}
		for _, name := range []string{"operations/running-1", "operations/running-2"} {
			if _, ok := store.get(name); !ok {
				t.Errorf("get(%q) after TTL = false, want true", name)
			}
		}
	})
}
