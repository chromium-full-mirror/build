// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"bytes"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
)

// trackingListener wraps a net.Listener and signals when accepted connections
// are established and closed.
type trackingListener struct {
	net.Listener
	accepted chan struct{}
	closed   chan struct{}
}

// Accept returns the next connection wrapped so Close signals l.closed.
func (l *trackingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	select {
	case l.accepted <- struct{}{}:
	default:
	}
	return &trackingConn{Conn: c, closed: l.closed}, nil
}

// trackingConn signals closed once when Close is called.
type trackingConn struct {
	net.Conn
	once   sync.Once
	closed chan struct{}
}

// Close closes the underlying connection and signals closed once.
func (c *trackingConn) Close() error {
	c.once.Do(func() {
		select {
		case c.closed <- struct{}{}:
		default:
		}
	})
	return c.Conn.Close()
}

// lockedBuffer is a concurrency-safe bytes.Buffer for capturing slog output.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write appends p to b under b.mu.
func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns the buffered bytes as a string.
func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestCreateServer_CleansUpOnError checks that createServer closes already
// acquired resources once and returns a nil cleanup function on failure.
func TestCreateServer_CleansUpOnError(t *testing.T) {
	// Start an in-process gRPC server so upstreamexec.Dial and New succeed.
	rawLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	lis := &trackingListener{
		Listener: rawLis,
		accepted: make(chan struct{}, 4),
		closed:   make(chan struct{}, 4),
	}
	upstream := grpc.NewServer()
	go func() { _ = upstream.Serve(lis) }()
	t.Cleanup(upstream.Stop)

	// Capture slog output to detect double-close errors from cleanup.
	var logs lockedBuffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	// Configure proxy mode with local routing and restore globals afterward.
	origProxy, origREAPI, origInsecure := *upstreamProxy, *upstreamREAPI, *upstreamInsecure
	origCache, origExec := *enableCache, *enableExecution
	origRouting, origMnemonics, origProps := localRouting, localMnemonicsList, localProps
	t.Cleanup(func() {
		*upstreamProxy, *upstreamREAPI, *upstreamInsecure = origProxy, origREAPI, origInsecure
		*enableCache, *enableExecution = origCache, origExec
		localRouting, localMnemonicsList, localProps = origRouting, origMnemonics, origProps
	})
	*upstreamProxy = true
	*upstreamREAPI = rawLis.Addr().String()
	*upstreamInsecure = true
	*enableCache = false
	*enableExecution = true
	localRouting = true
	localMnemonicsList = []string{"CppLink"}
	localProps = nil

	// Block localexec.New by planting a regular file where its exec dir goes.
	dataDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dataDir, "exec"), []byte("not-a-dir"), 0o600); err != nil {
		t.Fatalf("WriteFile(exec): %v", err)
	}

	// Verify createServer fails cleanly, returns nil cleanup, and closes conn.
	srv, cleanup, err := createServer(t.Context(), dataDir)
	if err == nil {
		t.Fatal("createServer succeeded, want error")
	}
	if srv != nil {
		t.Errorf("createServer returned non-nil server on error")
	}
	if cleanup != nil {
		t.Errorf("createServer returned non-nil cleanup on error")
	}

	// Confirm the upstream connection was opened and then closed on error.
	select {
	case <-lis.accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for upstream connection to be accepted")
	}
	select {
	case <-lis.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for upstream connection to close on createServer error")
	}
	if got := logs.String(); strings.Contains(got, "failed to close upstream connection") {
		t.Errorf("unexpected double-close log output:\n%s", got)
	}
}
