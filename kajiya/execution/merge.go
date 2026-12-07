// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package execution

import (
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"
)

// executionGroup merges concurrent executions of the same action into one, like
// singleflight.Group, and tells every merged request when the action starts to
// run. The zero value is ready to use, and its methods are safe for concurrent
// use.
type executionGroup struct {
	// mu guards executions and the started and onStarted fields of every
	// sharedExecution in it.
	mu sync.Mutex
	// executions maps keys to the executions in flight.
	executions map[string]*sharedExecution
}

// sharedExecution is an execution that one or more requests wait for.
type sharedExecution struct {
	// started reports whether the action has started to run.
	started bool
	// onStarted holds the callbacks of the requests that joined before the
	// action started to run.
	onStarted []func()

	// done is closed once result and err are set.
	done   chan struct{}
	result *repb.ActionResult
	err    error
}

// do calls fn and returns its outcome, unless a call with the same key is in
// flight, whose outcome it then returns instead. fn calls started when the
// action starts to run. That runs onStarted of every call that shares the
// execution so far, and a call that joins later runs its onStarted right
// away. A panic in fn becomes an Internal error.
func (g *executionGroup) do(key string, onStarted func(), fn func(started func()) (*repb.ActionResult, error)) (*repb.ActionResult, error) {
	// Join the execution in flight for key, if there is one.
	g.mu.Lock()
	if ex, ok := g.executions[key]; ok {
		started := ex.started
		if !started {
			ex.onStarted = append(ex.onStarted, onStarted)
		}
		g.mu.Unlock()
		if started {
			onStarted()
		}
		<-ex.done
		return ex.result, ex.err
	}

	// Start an execution for key.
	ex := &sharedExecution{
		onStarted: []func(){onStarted},
		done:      make(chan struct{}),
	}
	if g.executions == nil {
		g.executions = make(map[string]*sharedExecution)
	}
	g.executions[key] = ex
	g.mu.Unlock()

	// Run the execution. Recover a panic in fn, or the joined calls would
	// wait forever.
	ex.result, ex.err = func() (ar *repb.ActionResult, err error) {
		defer func() {
			if r := recover(); r != nil {
				ar, err = nil, status.Errorf(codes.Internal, "execution panicked: %v", r)
			}
		}()
		return fn(func() { g.markStarted(ex) })
	}()

	// Hand the outcome to every call that joined. A call for key that comes
	// after the delete starts an execution of its own.
	g.mu.Lock()
	delete(g.executions, key)
	g.mu.Unlock()
	close(ex.done)
	return ex.result, ex.err
}

// markStarted records that the action of ex has started to run, and runs the
// callbacks of the requests that joined ex so far.
func (g *executionGroup) markStarted(ex *sharedExecution) {
	// Record the start, and take the callbacks.
	g.mu.Lock()
	ex.started = true
	callbacks := ex.onStarted
	ex.onStarted = nil
	g.mu.Unlock()

	// Run them outside the lock.
	for _, f := range callbacks {
		f()
	}
}
