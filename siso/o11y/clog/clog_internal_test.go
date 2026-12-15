// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package clog

import (
	"context"
	"encoding/json"
	"runtime"
	"testing"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"go.opentelemetry.io/otel/attribute"
	otelog "go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/embedded"
	mrpb "google.golang.org/genproto/googleapis/api/monitoredres"
)

type stubOtelLogger struct {
	embedded.Logger
	records []otelog.Record
}

func (s *stubOtelLogger) Emit(_ context.Context, record otelog.Record) {
	s.records = append(s.records, record.Clone())
}

func (s *stubOtelLogger) Enabled(context.Context, otelog.EnabledParameters) bool {
	return true
}

func TestLogText_OtelLoggerPreservesCallerAndTimestamp(t *testing.T) {
	stub := &stubOtelLogger{}
	l := &Logger{
		Formatter:  defaultFormatter,
		res:        &mrpb.MonitoredResource{},
		otelLogger: stub,
	}
	grpcLogger := NewSwitchableGRPCLogger()
	grpcLogger.SetLogger(l)

	_, _, line1, _ := runtime.Caller(0)
	l.Infof("info %d", 1)
	_, _, line2, _ := runtime.Caller(0)
	l.Warningf("warn %d", 2)
	_, _, line3, _ := runtime.Caller(0)
	grpcLogger.Infof("grpc %d", 3)

	want := []struct {
		body     string
		severity otelog.Severity
		line     int64
	}{
		{"info 1", otelog.SeverityInfo, int64(line1 + 1)},
		{"warn 2", otelog.SeverityWarn, int64(line2 + 1)},
		{"grpc 3", otelog.SeverityInfo, int64(line3 + 1)},
	}
	if len(stub.records) != len(want) {
		t.Fatalf("emitted %d records, want %d", len(stub.records), len(want))
	}
	for i, w := range want {
		rec := stub.records[i]
		if rec.Timestamp().IsZero() {
			t.Errorf("record[%d]: Timestamp is zero", i)
		}
		if got := rec.Severity(); got != w.severity {
			t.Errorf("record[%d]: Severity = %v, want %v", i, got, w.severity)
		}
		if got := rec.Body().AsString(); got != w.body {
			t.Errorf("record[%d]: Body = %q, want %q", i, got, w.body)
		}
		var srcLocBytes []byte
		rec.WalkAttributes(func(kv attribute.KeyValue) bool {
			if kv.Key == "gcp.source_location" {
				srcLocBytes = kv.Value.AsByteSlice()
				return false
			}
			return true
		})
		if len(srcLocBytes) == 0 {
			t.Errorf("record[%d]: missing gcp.source_location attribute", i)
			continue
		}
		var loc loggingpb.LogEntrySourceLocation
		if err := json.Unmarshal(srcLocBytes, &loc); err != nil {
			t.Errorf("record[%d]: unmarshal gcp.source_location: %v", i, err)
			continue
		}
		if loc.File != "clog_internal_test.go" {
			t.Errorf("record[%d]: SourceLocation.File = %q, want %q", i, loc.File, "clog_internal_test.go")
		}
		if loc.Line != w.line {
			t.Errorf("record[%d]: SourceLocation.Line = %d, want %d", i, loc.Line, w.line)
		}
	}
}
