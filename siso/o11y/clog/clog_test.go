// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package clog_test tests the clog compatibility shim over log/slog and sisolog.
package clog_test

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/o11y/sisolog"
)

// syncBuffer is a concurrency-safe bytes.Buffer for capturing WithWriter output.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write appends p to b under mu.
func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns the buffered output under mu.
func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestShimForwardsToSlogAndPreservesCaller verifies clog functions forward to
// sisolog with accurate caller file:line, step IDs, and WithWriter mirroring.
func TestShimForwardsToSlogAndPreservesCaller(t *testing.T) {
	// Reset global stderr routing and level so -args -logtostderr or -v flags
	// do not prevent local file writes or filter Info records.
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	sisolog.RegisterFlags(fs)
	origLogToStderr := sisolog.LogToStderr()
	origLevel := fs.Lookup("log_level").Value.String()
	origV := fs.Lookup("v").Value.String()
	t.Cleanup(func() {
		sisolog.SetLogToStderr(origLogToStderr)
		if origV != "0" {
			_ = fs.Set("v", origV)
		} else {
			_ = fs.Set("log_level", origLevel)
		}
	})
	sisolog.SetLogToStderr(false)
	if err := fs.Set("log_level", "info"); err != nil {
		t.Fatalf("fs.Set(log_level, info): %v", err)
	}

	// Capture local log file output alongside a WithWriter buffer.
	logFile := filepath.Join(t.TempDir(), "siso.INFO")
	closeLog, err := sisolog.SetLocalLogFile(logFile)
	if err != nil {
		t.Fatalf("SetLocalLogFile: %v", err)
	}
	t.Cleanup(func() { _ = closeLog() })

	var writerBuf syncBuffer
	ctx := clog.NewContext(t.Context(), clog.FromContext(t.Context()).WithWriter(&writerBuf))

	// Record the exact line number of the clog.Infof call to verify caller PC capture.
	_, _, baseLine, _ := runtime.Caller(0)
	clog.Infof(ctx, "hello %s", "info")
	infoLine := baseLine + 1
	clog.Warningf(ctx, "hello %s", "warn")
	clog.Errorf(ctx, "hello %s", "error")

	// Verify concurrent step contexts carry their own step IDs.
	var wg sync.WaitGroup
	wg.Go(func() {
		cctx := sisolog.WithStep(ctx, "id1", "trace1", "span1")
		clog.Infof(cctx, "Child Info 1")
		clog.Warningf(cctx, "Child Warning 1")
		clog.Errorf(cctx, "Child Error 1")
	})
	wg.Go(func() {
		cctx := sisolog.WithStep(ctx, "id2", "trace2", "span2")
		clog.Infof(cctx, "Child Info 2")
		clog.Warningf(cctx, "Child Warning 2")
		clog.Errorf(cctx, "Child Error 2")
	})
	wg.Wait()

	// Verify (*Logger) compatibility methods also forward, capture caller file:line,
	// and preserve sisolog step metadata from baseCtx.
	var methodBuf syncBuffer
	l := clog.FromContext(sisolog.WithStep(t.Context(), "method-step", "", "")).WithWriter(&methodBuf)
	_, _, methodBase, _ := runtime.Caller(0)
	l.Infof("logger %s", "infof")
	methodLine := methodBase + 1
	l.Warningf("logger %s", "warnf")
	l.Errorf("logger %s", "errorf")

	if err := closeLog(); err != nil {
		t.Fatalf("closeLog: %v", err)
	}

	// Verify local siso.INFO contains real caller file:line (never clog.go) and step IDs.
	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	localText := string(data)
	if strings.Contains(localText, "clog.go:") {
		t.Errorf("local log reported clog.go instead of caller:\n%s", localText)
	}
	wantLocal := []string{
		fmt.Sprintf("clog_test.go:%d] hello info", infoLine),
		"hello warn",
		"hello error",
		"] id1 Child Info 1",
		"] id2 Child Info 2",
		fmt.Sprintf("clog_test.go:%d] method-step logger infof", methodLine),
		"method-step logger warnf",
		"method-step logger errorf",
	}
	for _, want := range wantLocal {
		if !strings.Contains(localText, want) {
			t.Errorf("siso.INFO missing %q:\n%s", want, localText)
		}
	}

	// Verify WithWriter received plain lines for context and method calls.
	writerText := writerBuf.String()
	for _, want := range []string{"hello info\n", "hello warn\n", "hello error\n", "Child Info 1\n", "Child Info 2\n"} {
		if !strings.Contains(writerText, want) {
			t.Errorf("WithWriter missing %q:\n%s", want, writerText)
		}
	}
	methodText := methodBuf.String()
	for _, want := range []string{"logger infof\n", "logger warnf\n", "logger errorf\n"} {
		if !strings.Contains(methodText, want) {
			t.Errorf("Logger.WithWriter missing %q:\n%s", want, methodText)
		}
	}
}

// TestShimLevelFilteringAndVerbosity verifies clog respects sisolog level and V settings.
func TestShimLevelFilteringAndVerbosity(t *testing.T) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	sisolog.RegisterFlags(fs)
	origLevel := fs.Lookup("log_level").Value.String()
	origV := fs.Lookup("v").Value.String()
	t.Cleanup(func() {
		if origV != "0" {
			_ = fs.Set("v", origV)
		} else {
			_ = fs.Set("log_level", origLevel)
		}
	})

	if err := fs.Set("log_level", "warn"); err != nil {
		t.Fatalf("fs.Set(log_level, warn): %v", err)
	}
	var buf syncBuffer
	ctx := clog.NewContext(t.Context(), clog.FromContext(t.Context()).WithWriter(&buf))

	clog.Infof(ctx, "suppressed info")
	clog.Warningf(ctx, "kept warn")

	got := buf.String()
	if strings.Contains(got, "suppressed info") {
		t.Errorf("Infof was not filtered at LevelWarn:\n%s", got)
	}
	if !strings.Contains(got, "kept warn\n") {
		t.Errorf("Warningf missing at LevelWarn:\n%s", got)
	}

	l := clog.FromContext(ctx)
	if l.V(1) {
		t.Error("l.V(1) = true at LevelWarn, want false")
	}
	if err := fs.Set("v", "2"); err != nil {
		t.Fatalf("fs.Set(v, 2): %v", err)
	}
	if !l.V(2) || l.V(3) {
		t.Errorf("unexpected V at verbosity 2: V(2)=%v V(3)=%v", l.V(2), l.V(3))
	}
}
