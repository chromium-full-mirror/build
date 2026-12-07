// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
)

var _ grpcServable = (*grpc.Server)(nil)

// fakeGRPCServer models grpc.Server's lifecycle where GracefulStop unblocks
// Serve immediately while continuing to drain in-flight RPCs.
type fakeGRPCServer struct {
	mu          sync.Mutex
	events      []string
	serveErr    error
	serveActive chan struct{}
	unblockSrv  chan struct{}
	unblockOnce sync.Once
	inGraceful  chan struct{}
	releaseRPCs chan struct{}
}

// newFakeGRPCServer returns a fakeGRPCServer whose Serve returns serveErr.
func newFakeGRPCServer(serveErr error) *fakeGRPCServer {
	return &fakeGRPCServer{
		serveErr:    serveErr,
		serveActive: make(chan struct{}),
		unblockSrv:  make(chan struct{}),
		inGraceful:  make(chan struct{}),
		releaseRPCs: make(chan struct{}),
	}
}

// record appends an event name to the server's ordered event log.
func (f *fakeGRPCServer) record(ev string) {
	f.mu.Lock()
	f.events = append(f.events, ev)
	f.mu.Unlock()
}

// snapshotEvents returns a copy of the recorded events.
func (f *fakeGRPCServer) snapshotEvents() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.events)
}

// Serve blocks until unblockSrv is closed, then returns serveErr.
func (f *fakeGRPCServer) Serve(net.Listener) error {
	f.record("serve_start")
	close(f.serveActive)
	<-f.unblockSrv
	f.record("serve_return")
	return f.serveErr
}

// unblockServe closes unblockSrv at most once.
func (f *fakeGRPCServer) unblockServe() {
	f.unblockOnce.Do(func() { close(f.unblockSrv) })
}

// GracefulStop unblocks Serve immediately and waits on releaseRPCs to finish.
func (f *fakeGRPCServer) GracefulStop() {
	f.record("graceful_start")
	f.unblockServe()
	close(f.inGraceful)
	<-f.releaseRPCs
	f.record("graceful_done")
}

// Stop records a hard stop and unblocks Serve.
func (f *fakeGRPCServer) Stop() {
	f.record("stop")
	f.unblockServe()
}

// TestServeAndShutdown_InterruptWaitsForGracefulStop verifies that on interrupt
// serveAndShutdown waits for GracefulStop to drain RPCs before calling cleanup
// and never calls Stop.
func TestServeAndShutdown_InterruptWaitsForGracefulStop(t *testing.T) {
	srv := newFakeGRPCServer(nil)
	ctx, cancel := context.WithCancel(t.Context())

	var onInterrupt func()
	registerInterrupt := func(fn func()) func() {
		onInterrupt = fn
		return func() { srv.record("stop_interrupt") }
	}
	cleanup := func() { srv.record("cleanup") }

	// Start serving in a background goroutine.
	errCh := make(chan error, 1)
	go func() {
		errCh <- serveAndShutdown(srv, nil, cancel, cleanup, registerInterrupt)
	}()
	<-srv.serveActive

	// Trigger an interrupt, which unblocks Serve while GracefulStop still drains.
	go onInterrupt()
	<-srv.inGraceful

	// Verify ctx is canceled and shutdown has not finished or called cleanup/Stop.
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("context was not canceled on interrupt")
	}
	select {
	case err := <-errCh:
		t.Fatalf("serveAndShutdown returned early (%v) while GracefulStop was draining", err)
	case <-time.After(25 * time.Millisecond):
	}
	if evs := srv.snapshotEvents(); slices.Contains(evs, "stop") || slices.Contains(evs, "cleanup") {
		t.Fatalf("premature stop/cleanup during GracefulStop: events = %v", evs)
	}

	// Let GracefulStop finish and verify cleanup and stopper order.
	close(srv.releaseRPCs)
	if err := <-errCh; err != nil {
		t.Fatalf("serveAndShutdown = %v, want nil", err)
	}
	evs := srv.snapshotEvents()
	if slices.Contains(evs, "stop") {
		t.Errorf("Stop was called on graceful interrupt: events = %v", evs)
	}
	gracefulIdx := slices.Index(evs, "graceful_done")
	cleanupIdx := slices.Index(evs, "cleanup")
	stopperIdx := slices.Index(evs, "stop_interrupt")
	if gracefulIdx < 0 || cleanupIdx < 0 || stopperIdx < 0 {
		t.Fatalf("missing expected lifecycle events: %v", evs)
	}
	if gracefulIdx >= cleanupIdx || cleanupIdx >= stopperIdx {
		t.Errorf("unexpected shutdown order (want graceful_done < cleanup < stop_interrupt): %v", evs)
	}
}

// TestServeAndShutdown_ServeErrorCallsStop verifies that when Serve fails
// without an interrupt, serveAndShutdown calls Stop, cancels ctx, and runs cleanup.
func TestServeAndShutdown_ServeErrorCallsStop(t *testing.T) {
	wantErr := errors.New("listener failed")
	srv := newFakeGRPCServer(wantErr)
	srv.unblockServe()
	ctx, cancel := context.WithCancel(t.Context())

	registerInterrupt := func(func()) func() {
		return func() { srv.record("stop_interrupt") }
	}
	cleanup := func() { srv.record("cleanup") }

	// Run serveAndShutdown and expect the Serve error back.
	err := serveAndShutdown(srv, nil, cancel, cleanup, registerInterrupt)
	if !errors.Is(err, wantErr) {
		t.Fatalf("serveAndShutdown = %v, want %v", err, wantErr)
	}
	if ctx.Err() == nil {
		t.Error("context was not canceled after Serve error")
	}
	wantEvents := []string{"serve_start", "serve_return", "stop", "cleanup", "stop_interrupt"}
	if got := srv.snapshotEvents(); !slices.Equal(got, wantEvents) {
		t.Errorf("events = %v, want %v", got, wantEvents)
	}
}

// TestServeAndShutdown_InterruptBeforeServe verifies that if GracefulStop fires
// before Serve starts and Serve returns grpc.ErrServerStopped, shutdown is clean.
func TestServeAndShutdown_InterruptBeforeServe(t *testing.T) {
	srv := newFakeGRPCServer(grpc.ErrServerStopped)
	close(srv.releaseRPCs)
	_, cancel := context.WithCancel(t.Context())

	registerInterrupt := func(fn func()) func() {
		fn()
		return func() { srv.record("stop_interrupt") }
	}
	cleanup := func() { srv.record("cleanup") }

	if err := serveAndShutdown(srv, nil, cancel, cleanup, registerInterrupt); err != nil {
		t.Fatalf("serveAndShutdown = %v, want nil", err)
	}
	if evs := srv.snapshotEvents(); slices.Contains(evs, "stop") {
		t.Errorf("Stop was called on graceful interrupt: events = %v", evs)
	}
}
