// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package trace

import (
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"go.chromium.org/build/siso/sync/syncbuf"
)

func TestExporter_CloseNil(t *testing.T) {
	var e *Exporter
	e.Close(t.Context())
}

func TestSpan_ID_Nil(t *testing.T) {
	var s *Span
	traceID, spanID := s.ID("test-project")
	if traceID != "" || spanID != "" {
		t.Errorf("s.ID() = (%q, %q); want (\"\", \"\")", traceID, spanID)
	}
}

// TestSpan_ProtoSameSpanIDAsParentPanics verifies that (*Span).proto logs an
// error record and panics when a span shares its parent's span ID.
func TestSpan_ProtoSameSpanIDAsParentPanics(t *testing.T) {
	ctx := t.Context()

	// Capture slog output to verify the error record logged before panicking.
	var logBuf syncbuf.Buffer
	orig := slog.Default()
	origLogWriter := log.Writer()
	origLogFlags := log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() {
		slog.SetDefault(orig)
		log.SetOutput(origLogWriter)
		log.SetFlags(origLogFlags)
	})

	// Construct a parent and child span sharing the same span ID.
	dupID := [8]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08}
	parent := &Span{
		displayName: "parent-span",
		spanID:      dupID,
	}
	child := &Span{
		displayName: "child-span",
		spanID:      dupID,
		parent:      parent,
	}

	// Verify (*Span).proto panics when spanID equals parent's spanID.
	var recovered any
	func() {
		defer func() {
			recovered = recover()
		}()
		child.proto(ctx, "test-project")
	}()
	if recovered == nil {
		t.Fatal("child.proto did not panic when spanID == parent")
	}
	panicMsg := fmt.Sprint(recovered)
	const wantSpanID = "0102030405060708"
	for _, want := range []string{"spanID == parent:", wantSpanID, "child-span", "parent-span"} {
		if !strings.Contains(panicMsg, want) {
			t.Errorf("panic message %q missing %q", panicMsg, want)
		}
	}

	// Verify the error log emitted before the panic includes the expected fields.
	logs := logBuf.String()
	for _, want := range []string{
		"level=ERROR",
		`msg="spanID equals parent"`,
		"span_id=" + wantSpanID,
		"span_name=child-span",
		"parent_name=parent-span",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("error log %q missing %q", logs, want)
		}
	}
}

func TestTracer_Enabled(t *testing.T) {
	ctx := t.Context()

	// 1. Nil tracer should be disabled safely
	var nilTracer *Tracer
	if nilTracer.Enabled() {
		t.Error("nilTracer.Enabled() = true; want false")
	}

	// 2. Tracer with empty filename should be disabled
	emptyTracer, err := NewTracer(ctx, "")
	if err != nil {
		t.Fatalf("NewTracer(\"\") failed: %v", err)
	}
	if emptyTracer.Enabled() {
		t.Error("emptyTracer.Enabled() = true; want false")
	}

	// 3. Tracer with valid filename should be enabled
	tempDir := t.TempDir()
	tempFile := tempDir + "/trace.json"
	fileTracer, err := NewTracer(ctx, tempFile)
	if err != nil {
		t.Fatalf("NewTracer(%q) failed: %v", tempFile, err)
	}
	defer fileTracer.Close(ctx)
	if !fileTracer.Enabled() {
		t.Error("fileTracer.Enabled() = false; want true")
	}
}

func TestTracer_CloseConcurrentWrite(t *testing.T) {
	ctx := t.Context()
	traceFile := filepath.Join(t.TempDir(), "siso_trace.json")
	te, err := NewTracer(ctx, traceFile)
	if err != nil {
		t.Fatalf("NewTracer(%q): %v", traceFile, err)
	}
	ctx = TracerContext(ctx, te)

	var wg, running sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		running.Add(1)
		wg.Go(func() {
			tctx := NewThread(ctx, "bg-worker")
			first := true
			for {
				Begin(tctx, "bg-span").End()
				if first {
					running.Done()
					first = false
				}
				select {
				case <-stop:
					return
				default:
				}
			}
		})
	}
	running.Wait() // every worker is mid-loop, so Close always overlaps writes
	te.Close(ctx)
	te.Close(ctx) // second Close must be a safe no-op
	close(stop)
	wg.Wait()

	raw, err := os.ReadFile(traceFile)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", traceFile, err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		tail := raw[max(0, len(raw)-512):]
		t.Fatalf("trace JSON invalid after concurrent Close: %v\nlast %d bytes:\n%s", err, len(tail), tail)
	}
}
