// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package clog_test is a test for clog package.
package clog_test

import (
	"bytes"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"

	"cloud.google.com/go/logging"
	"github.com/golang/glog"

	"go.chromium.org/build/siso/o11y/clog"
)

func testFormater(e logging.Entry) string {
	id := e.Labels["id"]

	if id == "" {
		return fmt.Sprintf("%v", e.Payload)
	}
	return fmt.Sprintf("%s %v", id, e.Payload)
}

func Test(t *testing.T) {
	ctx := t.Context()

	l := clog.FromContext(ctx)
	defer l.Close()

	clog.Infof(ctx, "Info")
	clog.Warningf(ctx, "Warning")
	clog.Errorf(ctx, "Error")

	l.Formatter = testFormater

	var wg sync.WaitGroup
	wg.Go(func() {
		cctx := clog.NewSpan(ctx, "trace1", "span1", map[string]string{
			"id": "id1"})

		clog.Infof(cctx, "Child Info")
		clog.Warningf(cctx, "Child Warning")
		clog.Errorf(cctx, "Child Error")
	})

	wg.Go(func() {
		cctx := clog.NewSpan(ctx, "trace2", "span2", map[string]string{
			"id": "id2"})

		clog.Infof(cctx, "Child Info")
		clog.Warningf(cctx, "Child Warning")
		clog.Errorf(cctx, "Child Error")
	})
	wg.Wait()

	// TODO(b/267409605): Add assertions to check for the generated log contents.
}

func TestMessage_StringNoAlloc(t *testing.T) {
	e := logging.Entry{Payload: "hello world"}
	if got := clog.Message(e); got != "hello world" {
		t.Fatalf("Message() = %q, want %q", got, "hello world")
	}
	if n := testing.AllocsPerRun(100, func() { _ = clog.Message(e) }); n != 0 {
		t.Errorf("Message(string): %v allocs, want 0", n)
	}
	em := logging.Entry{Payload: map[string]any{"message": "from map"}}
	if got := clog.Message(em); got != "from map" {
		t.Errorf("Message(map) = %q, want %q", got, "from map")
	}
}

func TestInfof_GlogOnlyPreservesLabels(t *testing.T) {
	var buf bytes.Buffer
	l := clog.FromContext(t.Context()).WithWriter(&buf)
	l.Formatter = func(e logging.Entry) string {
		return e.Labels["id"] + " " + e.Trace + "/" + e.SpanID + " " + clog.Message(e)
	}
	ctx := clog.NewContext(t.Context(), l)
	ctx = clog.NewSpan(ctx, "tr1", "sp1", map[string]string{"id": "step1"})
	clog.Infof(ctx, "hi %d", 42)
	clog.Warningf(ctx, "warn %s", "ok")
	want := `step1 tr1/sp1 hi 42
step1 tr1/sp1 warn ok
`
	if buf.String() != want {
		t.Errorf("log output = %q, want %q", buf.String(), want)
	}
}

func TestInfof_GlogCallerDepth(t *testing.T) {
	ctx := t.Context()
	l := clog.FromContext(ctx)

	_, _, baseLine, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	infoLine := baseLine + 5
	clog.Infof(ctx, "caller-depth-info-%d", infoLine)
	warnLine := baseLine + 7
	l.Warningf("caller-depth-warn-%d", warnLine)

	glog.Flush()
	names, err := glog.Names("INFO")
	if err != nil {
		t.Skipf("glog INFO file not created: %v", err)
	}
	var all strings.Builder
	for _, name := range names {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", name, err)
		}
		all.Write(data)
	}
	got := all.String()
	wantInfo := fmt.Sprintf("clog_test.go:%d] caller-depth-info-%d", infoLine, infoLine)
	if !strings.Contains(got, wantInfo) {
		t.Errorf("glog INFO log missing %q", wantInfo)
	}
	wantWarn := fmt.Sprintf("clog_test.go:%d] caller-depth-warn-%d", warnLine, warnLine)
	if !strings.Contains(got, wantWarn) {
		t.Errorf("glog INFO log missing %q", wantWarn)
	}
}
