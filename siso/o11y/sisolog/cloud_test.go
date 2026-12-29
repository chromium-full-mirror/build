// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package sisolog

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/logging"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	"go.opentelemetry.io/otel/attribute"
	collectorlogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/api/option"
	mrpb "google.golang.org/genproto/googleapis/api/monitoredres"
	ltypepb "google.golang.org/genproto/googleapis/logging/type"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/grpclog"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"

	"go.chromium.org/build/siso/sync/syncbuf"
)

// fakeOTLPLogsServer records all OTLP log records exported over gRPC.
type fakeOTLPLogsServer struct {
	collectorlogspb.UnimplementedLogsServiceServer
	mu      sync.Mutex
	records []*logspb.LogRecord
}

// Export appends incoming OTLP log records to s.records.
func (s *fakeOTLPLogsServer) Export(_ context.Context, req *collectorlogspb.ExportLogsServiceRequest) (*collectorlogspb.ExportLogsServiceResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rl := range req.GetResourceLogs() {
		for _, sl := range rl.GetScopeLogs() {
			s.records = append(s.records, sl.GetLogRecords()...)
		}
	}
	return &collectorlogspb.ExportLogsServiceResponse{}, nil
}

// snapshot returns a shallow copy of the collected OTLP log records.
func (s *fakeOTLPLogsServer) snapshot() []*logspb.LogRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*logspb.LogRecord, len(s.records))
	copy(out, s.records)
	return out
}

// startFakeOTLPServer starts an in-process OTLP LogsService gRPC server.
func startFakeOTLPServer(t *testing.T) (string, *fakeOTLPLogsServer) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer()
	fake := &fakeOTLPLogsServer{}
	collectorlogspb.RegisterLogsServiceServer(srv, fake)
	go func() {
		_ = srv.Serve(lis)
	}()
	t.Cleanup(func() {
		srv.Stop()
		_ = lis.Close()
	})
	return lis.Addr().String(), fake
}

// fakeCloudLoggingServer records all LogEntry protos written via Cloud Logging v2.
type fakeCloudLoggingServer struct {
	loggingpb.UnimplementedLoggingServiceV2Server
	mu       sync.Mutex
	entries  []*loggingpb.LogEntry
	writeErr error
}

// WriteLogEntries appends incoming Cloud Logging entries to s.entries.
func (s *fakeCloudLoggingServer) WriteLogEntries(_ context.Context, req *loggingpb.WriteLogEntriesRequest) (*loggingpb.WriteLogEntriesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writeErr != nil {
		return nil, s.writeErr
	}
	for _, e := range req.GetEntries() {
		if e.GetLogName() == "" {
			e.LogName = req.GetLogName()
		}
		s.entries = append(s.entries, e)
	}
	return &loggingpb.WriteLogEntriesResponse{}, nil
}

// setWriteErr configures an error returned by subsequent WriteLogEntries calls.
func (s *fakeCloudLoggingServer) setWriteErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writeErr = err
}

// snapshot returns a shallow copy of the collected Cloud Logging entries.
func (s *fakeCloudLoggingServer) snapshot() []*loggingpb.LogEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*loggingpb.LogEntry, len(s.entries))
	copy(out, s.entries)
	return out
}

// startFakeCloudLoggingServer starts an in-process LoggingServiceV2 server and
// returns an authenticated-free Cloud Logging client connected to it.
func startFakeCloudLoggingServer(t *testing.T) (*logging.Client, *fakeCloudLoggingServer) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer()
	fake := &fakeCloudLoggingServer{}
	loggingpb.RegisterLoggingServiceV2Server(srv, fake)
	go func() {
		_ = srv.Serve(lis)
	}()
	t.Cleanup(func() {
		srv.Stop()
		_ = lis.Close()
	})

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	client, err := logging.NewClient(t.Context(), "test-project", option.WithGRPCConn(conn), option.WithoutAuthentication())
	if err != nil {
		t.Fatalf("logging.NewClient: %v", err)
	}
	return client, fake
}

// otlpAttrMap indexes an OTLP LogRecord's attributes by key.
func otlpAttrMap(rec *logspb.LogRecord) map[string]*commonpb.AnyValue {
	m := make(map[string]*commonpb.AnyValue, len(rec.GetAttributes()))
	for _, kv := range rec.GetAttributes() {
		m[kv.GetKey()] = kv.GetValue()
	}
	return m
}

// kvListMap indexes an OTLP KeyValueList body by key.
func kvListMap(kvlist *commonpb.KeyValueList) map[string]*commonpb.AnyValue {
	m := make(map[string]*commonpb.AnyValue, len(kvlist.GetValues()))
	for _, kv := range kvlist.GetValues() {
		m[kv.GetKey()] = kv.GetValue()
	}
	return m
}

func TestURL(t *testing.T) {
	started := time.Date(2026, 6, 15, 15, 0, 0, 0, time.UTC)
	r := &RemoteLogger{
		res: &mrpb.MonitoredResource{
			Type: "generic_task",
			Labels: map[string]string{
				"project_id": "test-project",
				"task_id":    "test-task-id",
			},
		},
		started: started,
	}

	want := "https://console.cloud.google.com/logs/viewer?project=test-project&resource=generic_task/task_id/test-task-id&startTime=2026-06-15T14:55:00Z&endTime=2026-06-16T15:00:00Z"
	if got := r.URL(); got != want {
		t.Errorf("URL() = %q, want %q", got, want)
	}
}

func TestURL_ZeroStarted(t *testing.T) {
	r := &RemoteLogger{
		res: &mrpb.MonitoredResource{
			Type: "generic_task",
			Labels: map[string]string{
				"project_id": "test-project",
				"task_id":    "test-task-id",
			},
		},
	}

	want := "https://console.cloud.google.com/logs/viewer?project=test-project&resource=generic_task/task_id/test-task-id"
	if got := r.URL(); got != want {
		t.Errorf("URL() = %q, want %q", got, want)
	}
}

func TestURL_NilCases(t *testing.T) {
	var nilRemote *RemoteLogger
	if got := nilRemote.URL(); got != "" {
		t.Errorf("nil.URL() = %q, want empty", got)
	}
	noRes := &RemoteLogger{started: time.Now()}
	if got := noRes.URL(); got != "" {
		t.Errorf("noRes.URL() = %q, want empty", got)
	}
}

func TestNewRemoteInvalidOTLPWithoutDirectClient(t *testing.T) {
	r, err := NewRemote(t.Context(), nil, "siso.log", "siso.step", nil, "%")
	if err == nil {
		t.Fatal("NewRemote succeeded with invalid collector address and nil client, want error")
	}
	if r != nil {
		t.Errorf("NewRemote returned non-nil RemoteLogger on error")
	}
}

func TestNewRemoteOTLPFallbackAndOverride(t *testing.T) {
	resetGlobals(t)
	ctx := t.Context()

	// Invalid OTLP address with a direct client falls back to direct Cloud Logging.
	client1, fakeCloud1 := startFakeCloudLoggingServer(t)
	r1, err := NewRemote(ctx, client1, "siso.log", "siso.step", nil, "%")
	if err != nil {
		t.Fatalf("NewRemote fallback: %v", err)
	}
	if r1.otelLogger != nil || r1.logger == nil {
		t.Fatalf("expected fallback to direct Cloud Logging; otel=%v logger=%v", r1.otelLogger, r1.logger)
	}
	slog.New(NewHandler()).InfoContext(WithRemote(ctx, r1), "fallback works")
	if err := r1.Close(); err != nil {
		t.Fatalf("r1.Close: %v", err)
	}
	var sawFallback bool
	for _, ent := range fakeCloud1.snapshot() {
		if ent.GetTextPayload() == "fallback works" {
			sawFallback = true
		}
	}
	if !sawFallback {
		t.Error("direct Cloud Logging fallback did not receive log entry")
	}

	// Valid OTLP address disables and closes the passed-in direct client.
	client2, fakeCloud2 := startFakeCloudLoggingServer(t)
	addr, fakeOTLP := startFakeOTLPServer(t)
	r2, err := NewRemote(ctx, client2, "siso.log", "siso.step", nil, addr)
	if err != nil {
		t.Fatalf("NewRemote OTLP override: %v", err)
	}
	if r2.otelLogger == nil || r2.client != nil || r2.logger != nil {
		t.Fatalf("expected OTLP to disable direct client; otel=%v client=%v logger=%v", r2.otelLogger, r2.client, r2.logger)
	}
	slog.New(NewHandler()).InfoContext(WithRemote(ctx, r2), "otlp wins")
	if err := r2.Close(); err != nil {
		t.Fatalf("r2.Close: %v", err)
	}
	if len(fakeCloud2.snapshot()) != 0 {
		t.Errorf("direct Cloud Logging unexpectedly received %d entries when OTLP succeeded", len(fakeCloud2.snapshot()))
	}
	var sawOTLP bool
	for _, rec := range fakeOTLP.snapshot() {
		if rec.GetBody().GetStringValue() == "otlp wins" {
			sawOTLP = true
		}
	}
	if !sawOTLP {
		t.Error("OTLP server did not receive log entry")
	}
}

// assertOTLPSourceLocation verifies that rec carries a non-zero timestamp and
// a JSON-encoded BytesValue gcp.source_location pointing at cloud_test.go:wantLine.
func assertOTLPSourceLocation(t *testing.T, rec *logspb.LogRecord, wantLine int) {
	t.Helper()
	if rec.GetTimeUnixNano() == 0 {
		t.Errorf("record %q has zero TimeUnixNano, want non-zero timestamp", rec.GetBody().GetStringValue())
	}
	attrs := otlpAttrMap(rec)
	raw, ok := attrs["gcp.source_location"]
	if !ok {
		t.Fatalf("record %q missing gcp.source_location", rec.GetBody().GetStringValue())
	}
	bv, ok := raw.GetValue().(*commonpb.AnyValue_BytesValue)
	if !ok {
		t.Fatalf("record %q gcp.source_location type = %T, want *commonpb.AnyValue_BytesValue", rec.GetBody().GetStringValue(), raw.GetValue())
	}
	var loc loggingpb.LogEntrySourceLocation
	if err := json.Unmarshal(bv.BytesValue, &loc); err != nil {
		t.Fatalf("record %q json.Unmarshal(gcp.source_location=%q): %v", rec.GetBody().GetStringValue(), bv.BytesValue, err)
	}
	if loc.GetFile() != "cloud_test.go" || loc.GetLine() != int64(wantLine) {
		t.Errorf("record %q source_location = %s:%d, want cloud_test.go:%d", rec.GetBody().GetStringValue(), loc.GetFile(), loc.GetLine(), wantLine)
	}
}

func TestSwitchableGRPCLoggerRemote(t *testing.T) {
	resetGlobals(t)
	ctx := t.Context()

	addr, fake := startFakeOTLPServer(t)
	remote, err := NewRemote(ctx, nil, "siso.log", "siso.step", nil, addr)
	if err != nil {
		t.Fatalf("NewRemote: %v", err)
	}

	// Route through DefaultGRPCLogger and the grpc/grpclog package wrapper so
	// grpcCallerPC's grpclog frame-skipping is exercised end to end.
	gl := DefaultGRPCLogger()
	origRemoteInfo := gl.remoteInfo
	gl.remoteInfo = false
	t.Cleanup(func() {
		gl.SetRemote(nil)
		gl.remoteInfo = origRemoteInfo
	})
	gl.SetRemote(remote)

	// At default -log_level=info, gRPC Info is dropped while Warning+ still
	// exports to remote logging (keeping metrics like grpc-dial-tcp-unreachable).
	grpclog.Infof("grpc remote info dropped")
	_, _, warnLine, _ := runtime.Caller(0)
	grpclog.Warningf("grpc remote warn") // Must stay right after runtime.Caller(0).

	// At -log_level=debug (-v=1), gRPC Info exports at DEBUG severity.
	setVerbosity(1)
	_, _, infoLine, _ := runtime.Caller(0)
	grpclog.Infof("grpc remote info %d", 42) // Must stay right after runtime.Caller(0).
	gl.SetRemote(nil)

	if err := remote.Close(); err != nil {
		t.Fatalf("remote.Close: %v", err)
	}

	var sawInfo, sawWarn bool
	for _, rec := range fake.snapshot() {
		switch rec.GetBody().GetStringValue() {
		case "grpc remote info dropped":
			t.Error("OTLP unexpectedly received gRPC Info record at default -log_level=info")
		case "grpc remote info 42":
			sawInfo = true
			if rec.GetSeverityNumber() != logspb.SeverityNumber_SEVERITY_NUMBER_DEBUG {
				t.Errorf("grpc info severity = %v, want DEBUG", rec.GetSeverityNumber())
			}
			assertOTLPSourceLocation(t, rec, infoLine+1)
		case "grpc remote warn":
			sawWarn = true
			if rec.GetSeverityNumber() != logspb.SeverityNumber_SEVERITY_NUMBER_WARN {
				t.Errorf("grpc warn severity = %v, want WARN", rec.GetSeverityNumber())
			}
			assertOTLPSourceLocation(t, rec, warnLine+1)
		}
	}
	if !sawInfo || !sawWarn {
		t.Errorf("OTLP missing gRPC remote logs: sawInfo=%v sawWarn=%v", sawInfo, sawWarn)
	}
}

func TestLogPanicContextRemote(t *testing.T) {
	resetGlobals(t)
	var stderr syncbuf.Buffer
	local.setStderr(&stderr)

	ctx := t.Context()
	addr, fake := startFakeOTLPServer(t)
	remote, err := NewRemote(ctx, nil, "siso.log", "siso.step", nil, addr)
	if err != nil {
		t.Fatalf("NewRemote: %v", err)
	}

	minLevel.Store(int32(levelFatal))
	SetLogToStderr(true)
	LogPanicContext(WithRemote(ctx, remote), "isolate panic", "panic", "boom")
	if err := remote.Close(); err != nil {
		t.Fatalf("remote.Close: %v", err)
	}
	if got := stderr.String(); got != "" {
		t.Errorf("stderr unexpectedly received remote panic log:\n%s", got)
	}
	var saw bool
	for _, rec := range fake.snapshot() {
		if kv := rec.GetBody().GetKvlistValue(); kv != nil {
			if kvListMap(kv)["message"].GetStringValue() == "isolate panic" {
				saw = true
			}
		}
	}
	if !saw {
		t.Error("OTLP did not receive LogPanicContext record under -log_level=fatal")
	}
}

func TestLogStepEndErrorLogLevel(t *testing.T) {
	resetGlobals(t)
	ctx := t.Context()

	logFile := filepath.Join(t.TempDir(), "step-err.INFO")
	closeFile, err := SetLocalLogFile(logFile)
	if err != nil {
		t.Fatalf("SetLocalLogFile: %v", err)
	}
	defer func() { _ = closeFile() }()

	client, fakeCloud := startFakeCloudLoggingServer(t)
	directRemote, err := NewRemote(ctx, client, "siso.log", "siso.step", nil, "")
	if err != nil {
		t.Fatalf("NewRemote direct: %v", err)
	}
	addr, fakeOTLP := startFakeOTLPServer(t)
	otelRemote, err := NewRemote(ctx, nil, "siso.log", "siso.step", nil, addr)
	if err != nil {
		t.Fatalf("NewRemote OTLP: %v", err)
	}

	minLevel.Store(int32(levelError))
	var writerBuf syncbuf.Buffer
	for _, r := range []*RemoteLogger{directRemote, otelRemote} {
		rctx := WithWriter(WithRemote(ctx, r), &writerBuf)
		LogStepEnd(rctx, StepEndEvent{StepID: "ok", Description: "CXX ok.o", Action: "cxx", Output0: "ok.o"})
		LogStepEnd(rctx, StepEndEvent{StepID: "cancel", Description: "CXX cancel.o", Action: "cxx", Output0: "cancel.o", Canceled: true, Err: context.Canceled})
		LogStepEnd(rctx, StepEndEvent{StepID: "fail", Description: "CXX fail.o", Action: "cxx", Output0: "fail.o", Err: errors.New("exit status 1")})
	}
	if err := directRemote.Close(); err != nil {
		t.Fatalf("directRemote.Close: %v", err)
	}
	if err := otelRemote.Close(); err != nil {
		t.Fatalf("otelRemote.Close: %v", err)
	}
	if err := closeFile(); err != nil {
		t.Fatalf("closeFile: %v", err)
	}

	// Local output and context writer must stay empty because local step logs stay at Warn/Info.
	if got := writerBuf.String(); got != "" {
		t.Errorf("writer unexpectedly received step logs under -log_level=error:\n%s", got)
	}
	localData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	for _, forbidden := range []string{"CXX ok.o", "CXX cancel.o", "CXX fail.o"} {
		if strings.Contains(string(localData), forbidden) {
			t.Errorf("local log unexpectedly contained %q under -log_level=error:\n%s", forbidden, localData)
		}
	}

	// Direct Cloud Logging must receive only the promoted failed (400) step at ERROR.
	var directFail bool
	for _, ent := range fakeCloud.snapshot() {
		if !strings.HasSuffix(ent.GetLogName(), "/logs/siso.step") {
			continue
		}
		id := ent.GetLabels()["id"]
		if id == "ok" || id == "cancel" {
			t.Errorf("direct Cloud Logging unexpectedly received step %q under -log_level=error", id)
		}
		if id == "fail" {
			directFail = true
			if ent.GetSeverity() != ltypepb.LogSeverity_ERROR {
				t.Errorf("direct failed step severity = %v, want ERROR", ent.GetSeverity())
			}
		}
	}
	if !directFail {
		t.Error("direct Cloud Logging missed promoted failed step under -log_level=error")
	}

	// OTLP must receive only the promoted failed (400) step at ERROR.
	var otlpFail bool
	for _, rec := range fakeOTLP.snapshot() {
		attrs := otlpAttrMap(rec)
		if attrs["gcp.log_name"].GetStringValue() != "siso.step" {
			continue
		}
		id := attrs["id"].GetStringValue()
		if id == "ok" || id == "cancel" {
			t.Errorf("OTLP unexpectedly received step %q under -log_level=error", id)
		}
		if id == "fail" {
			otlpFail = true
			if rec.GetSeverityNumber() != logspb.SeverityNumber_SEVERITY_NUMBER_ERROR {
				t.Errorf("OTLP failed step severity = %v, want ERROR", rec.GetSeverityNumber())
			}
		}
	}
	if !otlpFail {
		t.Error("OTLP missed promoted failed step under -log_level=error")
	}
}

func TestOTLPExportEndToEnd(t *testing.T) {
	resetGlobals(t)
	ctx := t.Context()

	logFile := filepath.Join(t.TempDir(), "siso.INFO")
	closeFile, err := SetLocalLogFile(logFile)
	if err != nil {
		t.Fatalf("SetLocalLogFile: %v", err)
	}
	defer func() { _ = closeFile() }()

	addr, fake := startFakeOTLPServer(t)
	res := &mrpb.MonitoredResource{
		Type: "generic_task",
		Labels: map[string]string{
			"project_id": "test-project",
			"job":        "test-job",
			"task_id":    "test-task",
			"location":   "global",
			"namespace":  "developer:test",
		},
	}
	remote, err := NewRemote(ctx, nil, "siso.log", "siso.step", res, addr)
	if err != nil {
		t.Fatalf("NewRemote: %v", err)
	}
	remote.SetMetricsLabels("type=developer,host_os=linux")

	const (
		traceHex = "0102030405060708090a0b0c0d0e0f10"
		spanHex  = "0102030405060708"
	)
	var writerBuf bytes.Buffer
	ctx = WithRemote(ctx, remote)
	ctx = WithWriter(ctx, &writerBuf)
	ctx = WithStep(ctx, "step-42", "projects/test-project/traces/"+traceHex, spanHex)

	logger := slog.New(NewHandler())

	// 1. Plain Info, Warn, and filtered Debug logs inside step context.
	_, _, infoLine, _ := runtime.Caller(0)
	logger.InfoContext(ctx, "hello from span") // Must stay right after runtime.Caller(0).
	_, _, warnLine, _ := runtime.Caller(0)
	logger.WarnContext(ctx, "warning from span") // Must stay right after runtime.Caller(0).
	logger.DebugContext(ctx, "filtered debug message")

	// 2. Structured slog record with With + WithGroup.
	logger.With("component", "builder").WithGroup("step").InfoContext(ctx, "structured event",
		slog.Int("retries", 2),
		slog.Duration("elapsed", 150*time.Millisecond),
	)

	// 3. Error log -- verify Cloud Error Reporting stack_trace + metricsLabels.
	logger.ErrorContext(ctx, "something failed", slog.Any("cause", errors.New("disk full")))

	// 4. Step start event -- verify siso.log entry with 6 labels.
	LogStepStart(ctx, StepStartEvent{
		StepID:      "step-42",
		Description: "CXX obj/foo.o",
		Command:     "clang++ -c foo.cc -o obj/foo.o",
		Action:      "cxx",
		SpanName:    "cxx",
		Output0:     "obj/foo.o",
	})

	// 5. Step end (failed, status 400 -> promoted to ERROR in OTLP, Warn locally).
	LogStepEnd(ctx, StepEndEvent{
		StepID:                 "step-42",
		Description:            "CXX obj/foo.o",
		Action:                 "cxx",
		Output0:                "obj/foo.o",
		Rule:                   "clang/cxx",
		Output:                 "obj/foo.o",
		GNTarget:               "//base:base",
		CmdHash:                "deadbeef",
		PrevStepID:             "step-1",
		Digest:                 "abc/123",
		WorkerPool:             "default",
		Duration:               3*time.Second + 387845432*time.Nanosecond,
		RunTime:                1200 * time.Millisecond,
		ExecTime:               900 * time.Millisecond,
		WorkerTime:             800 * time.Millisecond,
		QueueTime:              100 * time.Millisecond,
		ScandepsTime:           50 * time.Millisecond,
		CacheTime:              20 * time.Millisecond,
		MaterializeInputsTime:  30 * time.Millisecond,
		MaterializeOutputsTime: 40 * time.Millisecond,
		InputFetchTime:         10 * time.Millisecond,
		OutputUploadTime:       15 * time.Millisecond,
		IsRemote:               true,
		Cached:                 false,
		Fallback:               true,
		MaxRSS:                 65536,
		Err:                    errors.New("exit status 1"),
	})

	// 6. Step end (canceled, status 499 -> must remain WARN, NOT promoted to ERROR).
	LogStepEnd(ctx, StepEndEvent{
		StepID:      "step-43",
		Description: "CXX obj/canceled.o",
		Action:      "cxx",
		Output0:     "obj/canceled.o",
		Duration:    200 * time.Millisecond,
		Canceled:    true,
		Err:         context.Canceled,
	})

	// 7. Typed payload with slices, bytes, uint64 > MaxInt64, and nested map.
	logger.InfoContext(ctx, "typed payload",
		"ok", true,
		"count", int64(7),
		"ucount", uint64(9),
		"huge_u64", uint64(math.MaxInt64)+5,
		"ratio", 0.25,
		"tags", []string{"a", "b"},
		"nums", []int{1, 2},
		"raw", []byte("xyz"),
		"nested", map[string]any{"flag": true},
	)

	// 8. FatalContext and ExitContext with mocked exitFunc -- verify sync
	// flush before Close(), stack_trace with attributes, and FATAL/FATAL4 severities.
	var stderr syncbuf.Buffer
	local.setStderr(&stderr)
	var exitCodes []int
	exitFunc = func(code int) { exitCodes = append(exitCodes, code) }
	FatalContext(ctx, "fatal otlp crash", "reason", "oom")
	ExitContext(ctx, "exit otlp abort", "reason", "interrupted")
	if len(exitCodes) != 2 || exitCodes[0] != 2 || exitCodes[1] != 1 {
		t.Errorf("terminal exitCodes = %v, want [2 1]", exitCodes)
	}
	var sawFatalPreClose, sawExitPreClose bool
	for _, rec := range fake.snapshot() {
		if kv := rec.GetBody().GetKvlistValue(); kv != nil {
			switch kvListMap(kv)["message"].GetStringValue() {
			case "fatal otlp crash":
				sawFatalPreClose = true
			case "exit otlp abort":
				sawExitPreClose = true
			}
		}
	}
	if !sawFatalPreClose || !sawExitPreClose {
		t.Fatalf("expected both FatalContext and ExitContext records before Close: fatal=%v exit=%v", sawFatalPreClose, sawExitPreClose)
	}

	if err := remote.Close(); err != nil {
		t.Fatalf("remote.Close: %v", err)
	}
	if err := closeFile(); err != nil {
		t.Fatalf("closeFile: %v", err)
	}

	// Verify dual output in local siso.INFO.
	localBytes, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("ReadFile(siso.INFO): %v", err)
	}
	localText := string(localBytes)
	for _, want := range []string{
		"cloud_test.go:",
		"step-42 hello from span",
		"step-42 structured event component=builder step.retries=2 step.elapsed=150ms",
		"step-42 CXX obj/foo.o\n",
		"step-42 CXX obj/foo.o -> exit status 1 3.387845432s\n",
		"step-43 CXX obj/canceled.o -> context canceled 200ms\n",
		"step-42 fatal otlp crash reason=oom",
		"step-42 exit otlp abort reason=interrupted",
	} {
		if !strings.Contains(localText, want) {
			t.Errorf("siso.INFO missing %q:\n%s", want, localText)
		}
	}
	if strings.Contains(localText, "filtered debug message") {
		t.Errorf("siso.INFO unexpectedly contained filtered debug message:\n%s", localText)
	}

	// Verify WithWriter output.
	for _, want := range []string{"hello from span", "step-42 CXX obj/foo.o", "step-42 CXX obj/foo.o -> exit status 1 3.387845432s"} {
		if !strings.Contains(writerBuf.String(), want) {
			t.Errorf("WithWriter missing %q:\n%s", want, writerBuf.String())
		}
	}

	// Inspect exported OTLP records.
	var sawInfo, sawWarn, sawStructured, sawErr, sawFatal, sawExit, sawStart, sawStep400, sawStep499, sawTyped bool
	for _, rec := range fake.snapshot() {
		attrs := otlpAttrMap(rec)
		body := rec.GetBody()

		if body.GetStringValue() == "filtered debug message" {
			t.Error("OTLP unexpectedly received filtered debug message")
		}

		if body.GetStringValue() == "hello from span" {
			sawInfo = true
			if got := attrs["gcp.log_name"].GetStringValue(); got != "siso.log" {
				t.Errorf("info gcp.log_name = %q, want siso.log", got)
			}
			if got := attrs["id"].GetStringValue(); got != "step-42" {
				t.Errorf("info id label = %q, want step-42", got)
			}
			if got := hex.EncodeToString(rec.GetTraceId()); got != traceHex {
				t.Errorf("info trace_id = %q, want %q", got, traceHex)
			}
			if got := hex.EncodeToString(rec.GetSpanId()); got != spanHex {
				t.Errorf("info span_id = %q, want %q", got, spanHex)
			}
			if rec.GetSeverityNumber() != logspb.SeverityNumber_SEVERITY_NUMBER_INFO {
				t.Errorf("info severity = %v, want INFO", rec.GetSeverityNumber())
			}
			assertOTLPSourceLocation(t, rec, infoLine+1)
		}

		if body.GetStringValue() == "warning from span" {
			sawWarn = true
			if rec.GetSeverityNumber() != logspb.SeverityNumber_SEVERITY_NUMBER_WARN {
				t.Errorf("warn severity = %v, want WARN", rec.GetSeverityNumber())
			}
			assertOTLPSourceLocation(t, rec, warnLine+1)
		}

		if body.GetStringValue() == "CXX obj/foo.o" {
			sawStart = true
			if got := attrs["gcp.log_name"].GetStringValue(); got != "siso.log" {
				t.Errorf("step start gcp.log_name = %q, want siso.log", got)
			}
			wantLabels := map[string]string{
				"id":          "step-42",
				"command":     "clang++ -c foo.cc -o obj/foo.o",
				"description": "CXX obj/foo.o",
				"action":      "cxx",
				"span_name":   "cxx",
				"output0":     "obj/foo.o",
			}
			for k, want := range wantLabels {
				if got := attrs[k].GetStringValue(); got != want {
					t.Errorf("step start attr %q = %q, want %q", k, got, want)
				}
			}
		}

		if body.GetStringValue() == "CXX obj/foo.o -> exit status 1" {
			sawStep400 = true
			if got := attrs["gcp.log_name"].GetStringValue(); got != "siso.step" {
				t.Errorf("step 400 gcp.log_name = %q, want siso.step", got)
			}
			if rec.GetSeverityNumber() != logspb.SeverityNumber_SEVERITY_NUMBER_ERROR {
				t.Errorf("step 400 severity = %v, want ERROR", rec.GetSeverityNumber())
			}
			if got := attrs["siso_rule"].GetStringValue(); got != "clang/cxx" {
				t.Errorf("step 400 siso_rule = %q, want clang/cxx", got)
			}
			if got := attrs["worker_pool"].GetStringValue(); got != "default" {
				t.Errorf("step 400 worker_pool = %q, want default", got)
			}
			if got := attrs["run_secs"].GetStringValue(); got != "1.20" {
				t.Errorf("step 400 run_secs = %q, want 1.20", got)
			}
			if got := attrs["is_remote"].GetStringValue(); got != "true" {
				t.Errorf("step 400 is_remote = %q, want true", got)
			}
			if got := attrs["max_rss"].GetStringValue(); got != "65536" {
				t.Errorf("step 400 max_rss = %q, want 65536", got)
			}
			hrVal, ok := attrs["gcp.http_request"]
			if !ok {
				t.Fatal("step 400 missing gcp.http_request attribute")
			}
			var hr ltypepb.HttpRequest
			if err := protojson.Unmarshal(hrVal.GetBytesValue(), &hr); err != nil {
				t.Fatalf("protojson.Unmarshal gcp.http_request (%s): %v", hrVal.GetBytesValue(), err)
			}
			wantLatency := 3*time.Second + 387845432*time.Nanosecond
			if hr.GetRequestMethod() != http.MethodPost || hr.GetRequestUrl() != "/step/cxx/obj/foo.o" || hr.GetStatus() != 400 || hr.GetLatency().AsDuration() != wantLatency {
				t.Errorf("gcp.http_request = %+v, want POST /step/cxx/obj/foo.o 400 %v", &hr, wantLatency)
			}
		}

		if body.GetStringValue() == "CXX obj/canceled.o -> context canceled" {
			sawStep499 = true
			if got := attrs["gcp.log_name"].GetStringValue(); got != "siso.step" {
				t.Errorf("step 499 gcp.log_name = %q, want siso.step", got)
			}
			if rec.GetSeverityNumber() != logspb.SeverityNumber_SEVERITY_NUMBER_WARN {
				t.Errorf("step 499 severity = %v, want WARN (must not promote 499)", rec.GetSeverityNumber())
			}
			var hr struct {
				Status int `json:"status"`
			}
			if err := json.Unmarshal(attrs["gcp.http_request"].GetBytesValue(), &hr); err != nil {
				t.Fatalf("unmarshal 499 gcp.http_request: %v", err)
			}
			if hr.Status != 499 {
				t.Errorf("step 499 status = %d, want 499", hr.Status)
			}
		}

		if kvlist := body.GetKvlistValue(); kvlist != nil {
			fields := kvListMap(kvlist)
			switch fields["message"].GetStringValue() {
			case "structured event":
				sawStructured = true
				if got := fields["component"].GetStringValue(); got != "builder" {
					t.Errorf("structured component = %q, want builder", got)
				}
				stepFields := kvListMap(fields["step"].GetKvlistValue())
				if got := stepFields["retries"].GetIntValue(); got != 2 {
					t.Errorf("structured step.retries = %d, want 2", got)
				}
				if got := stepFields["elapsed"].GetStringValue(); got != "150ms" {
					t.Errorf("structured step.elapsed = %q, want 150ms", got)
				}
			case "something failed":
				sawErr = true
				if got := fields["@type"].GetStringValue(); got != errorReportType {
					t.Errorf("error @type = %q, want %q", got, errorReportType)
				}
				if got := fields["cause"].GetStringValue(); got != "disk full" {
					t.Errorf("error cause = %q, want %q", got, "disk full")
				}
				st := fields["stack_trace"].GetStringValue()
				if !strings.Contains(st, `something failed cause="disk full" type=developer,host_os=linux`) {
					t.Errorf("error stack_trace missing structured attrs or metricsLabels:\n%s", st)
				}
			case "fatal otlp crash":
				sawFatal = true
				if rec.GetSeverityNumber() != logspb.SeverityNumber_SEVERITY_NUMBER_FATAL {
					t.Errorf("fatal severity = %v, want FATAL", rec.GetSeverityNumber())
				}
				if !strings.Contains(fields["stack_trace"].GetStringValue(), "fatal otlp crash reason=oom type=developer,host_os=linux") {
					t.Errorf("fatal stack_trace missing attrs/metricsLabels:\n%s", fields["stack_trace"].GetStringValue())
				}
			case "exit otlp abort":
				sawExit = true
				if rec.GetSeverityNumber() != logspb.SeverityNumber_SEVERITY_NUMBER_FATAL4 {
					t.Errorf("exit severity = %v, want FATAL4", rec.GetSeverityNumber())
				}
				if !strings.Contains(fields["stack_trace"].GetStringValue(), "exit otlp abort reason=interrupted type=developer,host_os=linux") {
					t.Errorf("exit stack_trace missing attrs/metricsLabels:\n%s", fields["stack_trace"].GetStringValue())
				}
			case "typed payload":
				sawTyped = true
				if !fields["ok"].GetBoolValue() {
					t.Errorf("typed ok = %v, want true", fields["ok"])
				}
				if got := fields["count"].GetIntValue(); got != 7 {
					t.Errorf("typed count = %d, want 7", got)
				}
				if got := fields["ucount"].GetIntValue(); got != 9 {
					t.Errorf("typed ucount = %d, want 9", got)
				}
				if got := fields["huge_u64"].GetStringValue(); got != "9223372036854775812" {
					t.Errorf("typed huge_u64 = %q, want 9223372036854775812", got)
				}
				if got := fields["ratio"].GetDoubleValue(); got != 0.25 {
					t.Errorf("typed ratio = %v, want 0.25", got)
				}
				if got := string(fields["raw"].GetBytesValue()); got != "xyz" {
					t.Errorf("typed raw = %q, want xyz", got)
				}
				if arr := fields["tags"].GetArrayValue().GetValues(); len(arr) != 2 || arr[0].GetStringValue() != "a" || arr[1].GetStringValue() != "b" {
					t.Errorf("typed tags = %v, want [a b]", arr)
				}
			}
		}
	}

	checks := map[string]bool{
		"info":       sawInfo,
		"warn":       sawWarn,
		"structured": sawStructured,
		"error":      sawErr,
		"fatal":      sawFatal,
		"exit":       sawExit,
		"stepStart":  sawStart,
		"step400":    sawStep400,
		"step499":    sawStep499,
		"typedSync":  sawTyped,
	}
	for name, ok := range checks {
		if !ok {
			t.Errorf("did not observe %s record in OTLP export", name)
		}
	}
}

func TestDirectCloudLoggingExportEndToEnd(t *testing.T) {
	resetGlobals(t)
	ctx := t.Context()

	client, fake := startFakeCloudLoggingServer(t)

	logFile := filepath.Join(t.TempDir(), "siso.INFO")
	closeFile, err := SetLocalLogFile(logFile)
	if err != nil {
		t.Fatalf("SetLocalLogFile: %v", err)
	}
	defer func() { _ = closeFile() }()

	res := &mrpb.MonitoredResource{
		Type: "generic_task",
		Labels: map[string]string{
			"project_id": "test-project",
			"job":        "test-job",
			"task_id":    "test-task",
			"location":   "global",
			"namespace":  "builder:test",
		},
	}
	remote, err := NewRemote(ctx, client, "siso.log", "siso.step", res, "")
	if err != nil {
		t.Fatalf("NewRemote: %v", err)
	}
	remote.SetMetricsLabels("type=ci,host_os=linux")

	ctx = WithRemote(ctx, remote)
	ctx = WithStep(ctx, "step-99", "projects/test-project/traces/0102030405060708090a0b0c0d0e0f10", "0102030405060708")
	logger := slog.New(NewHandler())

	// Regular Info log, filtered Debug log, oversized (>256 KiB) log, Error report.
	logger.InfoContext(ctx, "direct cloud info")
	logger.DebugContext(ctx, "direct cloud debug filtered")
	logger.InfoContext(ctx, "huge "+strings.Repeat("x", 300*1024))
	logger.ErrorContext(ctx, "direct cloud error")

	// Step start + step end (status 400 promoted to ERROR, status 499 stays WARNING).
	LogStepStart(ctx, StepStartEvent{
		StepID:      "step-99",
		Description: "LINK ./chrome",
		Command:     "lld ./chrome",
		Action:      "link",
		SpanName:    "link",
		Output0:     "chrome",
	})
	LogStepEnd(ctx, StepEndEvent{
		StepID:      "step-99",
		Description: "LINK ./chrome",
		Action:      "link",
		Output0:     "chrome",
		Rule:        "clang/link",
		Duration:    2 * time.Second,
		Err:         errors.New("exit status 1"),
	})
	LogStepEnd(ctx, StepEndEvent{
		StepID:      "step-100",
		Description: "LINK ./canceled",
		Action:      "link",
		Output0:     "canceled",
		Duration:    500 * time.Millisecond,
		Canceled:    true,
		Err:         context.Canceled,
	})

	// Synchronous ExitContext before Close() -- verify Emergency + stack_trace arrive early.
	var exitStderr syncbuf.Buffer
	local.setStderr(&exitStderr)
	var exitCode int
	exitFunc = func(code int) { exitCode = code }
	ExitContext(ctx, "direct sync exit", "code", 1)
	if exitCode != 1 {
		t.Errorf("ExitContext exitCode = %d, want 1", exitCode)
	}
	if strings.Contains(exitStderr.String(), "goroutine ") {
		t.Errorf("ExitContext stderr unexpectedly contained stack trace:\n%s", exitStderr.String())
	}
	var sawSyncEarly bool
	for _, ent := range fake.snapshot() {
		if jp := ent.GetJsonPayload(); jp != nil && jp.GetFields()["message"].GetStringValue() == "direct sync exit" {
			sawSyncEarly = true
			if ent.GetSeverity() != ltypepb.LogSeverity_EMERGENCY {
				t.Errorf("direct ExitContext severity = %v, want EMERGENCY", ent.GetSeverity())
			}
			if !strings.Contains(jp.GetFields()["stack_trace"].GetStringValue(), "direct sync exit code=1 type=ci,host_os=linux") {
				t.Errorf("direct ExitContext stack_trace unexpected:\n%s", jp.GetFields()["stack_trace"].GetStringValue())
			}
		}
	}
	if !sawSyncEarly {
		t.Error("expected direct ExitContext entry to arrive before Close")
	}

	if err := remote.Close(); err != nil {
		t.Fatalf("remote.Close: %v", err)
	}
	if err := closeFile(); err != nil {
		t.Fatalf("closeFile: %v", err)
	}

	// Verify dual output to local siso.INFO.
	localBytes, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("ReadFile(siso.INFO): %v", err)
	}
	localText := string(localBytes)
	for _, want := range []string{"direct cloud info", "step-99 LINK ./chrome", "step-99 LINK ./chrome -> exit status 1 2s"} {
		if !strings.Contains(localText, want) {
			t.Errorf("siso.INFO missing %q", want)
		}
	}
	if strings.Contains(localText, "direct cloud debug filtered") {
		t.Error("siso.INFO unexpectedly contained filtered debug message")
	}

	// Verify fake Cloud Logging server entries.
	var sawInfo, sawErr, sawStart, sawStep400, sawStep499 bool
	for _, ent := range fake.snapshot() {
		if strings.HasPrefix(ent.GetTextPayload(), "huge ") {
			t.Error("oversized entry was not dropped from Cloud Logging")
		}
		if ent.GetTextPayload() == "direct cloud debug filtered" {
			t.Error("filtered debug entry reached Cloud Logging")
		}
		if ent.GetTextPayload() == "direct cloud info" {
			sawInfo = true
			if !strings.HasSuffix(ent.GetLogName(), "/logs/siso.log") {
				t.Errorf("info log name = %q, want suffix /logs/siso.log", ent.GetLogName())
			}
			if ent.GetLabels()["id"] != "step-99" {
				t.Errorf("info id label = %q, want step-99", ent.GetLabels()["id"])
			}
		}
		if jp := ent.GetJsonPayload(); jp != nil && jp.GetFields()["message"].GetStringValue() == "direct cloud error" {
			sawErr = true
			if !strings.Contains(jp.GetFields()["stack_trace"].GetStringValue(), "type=ci,host_os=linux") {
				t.Errorf("direct error stack_trace missing metricsLabels")
			}
		}
		if ent.GetTextPayload() == "LINK ./chrome" {
			sawStart = true
			if !strings.HasSuffix(ent.GetLogName(), "/logs/siso.log") {
				t.Errorf("step start log name = %q, want suffix /logs/siso.log", ent.GetLogName())
			}
			if ent.GetLabels()["command"] != "lld ./chrome" || ent.GetLabels()["output0"] != "chrome" {
				t.Errorf("unexpected step start labels: %v", ent.GetLabels())
			}
		}
		if ent.GetTextPayload() == "LINK ./chrome -> exit status 1" {
			sawStep400 = true
			if !strings.HasSuffix(ent.GetLogName(), "/logs/siso.step") {
				t.Errorf("step 400 log name = %q, want suffix /logs/siso.step", ent.GetLogName())
			}
			if ent.GetSeverity() != ltypepb.LogSeverity_ERROR {
				t.Errorf("step 400 severity = %v, want ERROR", ent.GetSeverity())
			}
			if ent.GetHttpRequest().GetStatus() != http.StatusBadRequest || ent.GetHttpRequest().GetRequestUrl() != "/step/link/chrome" {
				t.Errorf("unexpected step 400 HttpRequest: %+v", ent.GetHttpRequest())
			}
		}
		if ent.GetTextPayload() == "LINK ./canceled -> context canceled" {
			sawStep499 = true
			if !strings.HasSuffix(ent.GetLogName(), "/logs/siso.step") {
				t.Errorf("step 499 log name = %q, want suffix /logs/siso.step", ent.GetLogName())
			}
			if ent.GetSeverity() != ltypepb.LogSeverity_WARNING {
				t.Errorf("step 499 severity = %v, want WARNING", ent.GetSeverity())
			}
			if ent.GetHttpRequest().GetStatus() != 499 {
				t.Errorf("step 499 status = %d, want 499", ent.GetHttpRequest().GetStatus())
			}
		}
	}
	for name, ok := range map[string]bool{
		"info":      sawInfo,
		"error":     sawErr,
		"stepStart": sawStart,
		"step400":   sawStep400,
		"step499":   sawStep499,
	} {
		if !ok {
			t.Errorf("fake Cloud Logging server did not receive %s entry", name)
		}
	}
}

func TestCheckDirectEntrySize(t *testing.T) {
	small := logging.Entry{
		Timestamp: time.Now(),
		Severity:  logging.Info,
		Payload:   "small message",
	}
	if mayExceedLogEntrySizeLimit(small) {
		t.Error("mayExceedLogEntrySizeLimit(small) = true, want false")
	}
	if !checkDirectEntrySize(small) {
		t.Error("checkDirectEntrySize(small) = false, want true")
	}

	oversized := logging.Entry{
		Timestamp: time.Now(),
		Severity:  logging.Info,
		Payload:   strings.Repeat("x", logEntrySizeLimit+1024),
	}
	if !mayExceedLogEntrySizeLimit(oversized) {
		t.Error("mayExceedLogEntrySizeLimit(oversized) = false, want true")
	}
	if checkDirectEntrySize(oversized) {
		t.Error("checkDirectEntrySize(oversized) = true, want false")
	}

	unmarshalable := logging.Entry{
		Timestamp: time.Now(),
		Severity:  logging.Info,
		Payload:   make(chan int),
	}
	if checkDirectEntrySize(unmarshalable) {
		t.Error("checkDirectEntrySize(unmarshalable) = true, want false")
	}

	// Structured map[string]any with normalized values passes zero-alloc fast path.
	structured := logging.Entry{
		Timestamp: time.Now(),
		Severity:  logging.Info,
		Payload: map[string]any{
			"message": "step completed",
			"retries": int64(2),
			"ucount":  uint64(9),
			"ratio":   0.5,
			"cached":  true,
			"raw":     []byte("abc"),
			"tags":    []string{"cxx", "remote"},
			"nums":    []int{1, 2, 3},
			"floats":  []float64{0.25, 0.75},
			"nested":  map[string]any{"rule": "clang/cxx", "ok": true},
		},
	}
	if mayExceedLogEntrySizeLimit(structured) {
		t.Error("mayExceedLogEntrySizeLimit(structured) = true, want false")
	}
	if !checkDirectEntrySize(structured) {
		t.Error("checkDirectEntrySize(structured) = false, want true")
	}
	if allocs := testing.AllocsPerRun(100, func() {
		if mayExceedLogEntrySizeLimit(structured) {
			t.Fatal("unexpected size limit trigger")
		}
	}); allocs != 0 {
		t.Errorf("mayExceedLogEntrySizeLimit(structured) allocs = %v, want 0", allocs)
	}

	// *structpb.Struct payloads take the zero-alloc proto.Size fast path.
	structPayload := logging.Entry{
		Timestamp: time.Now(),
		Severity:  logging.Info,
		Payload: &structpb.Struct{
			Fields: map[string]*structpb.Value{
				"message": structpb.NewStringValue("step completed"),
				"retries": structpb.NewNumberValue(2),
				"cached":  structpb.NewBoolValue(true),
			},
		},
	}
	if mayExceedLogEntrySizeLimit(structPayload) {
		t.Error("mayExceedLogEntrySizeLimit(structPayload) = true, want false")
	}
	if !checkDirectEntrySize(structPayload) {
		t.Error("checkDirectEntrySize(structPayload) = false, want true")
	}
	if allocs := testing.AllocsPerRun(100, func() {
		if mayExceedLogEntrySizeLimit(structPayload) {
			t.Fatal("unexpected size limit trigger")
		}
	}); allocs != 0 {
		t.Errorf("mayExceedLogEntrySizeLimit(structPayload) allocs = %v, want 0", allocs)
	}
	hugeStruct := logging.Entry{
		Timestamp: time.Now(),
		Severity:  logging.Info,
		Payload: &structpb.Struct{
			Fields: map[string]*structpb.Value{
				"message": structpb.NewStringValue(strings.Repeat("x", logEntrySizeLimit+1024)),
			},
		},
	}
	if !mayExceedLogEntrySizeLimit(hugeStruct) {
		t.Error("mayExceedLogEntrySizeLimit(hugeStruct) = false, want true")
	}
	if checkDirectEntrySize(hugeStruct) {
		t.Error("checkDirectEntrySize(hugeStruct) = true, want false")
	}

	// Structured map approaching logEntrySizeLimit/2 falls back to exact proto check.
	midStructured := logging.Entry{
		Timestamp: time.Now(),
		Severity:  logging.Info,
		Payload:   map[string]any{"message": strings.Repeat("a", logEntrySizeLimit/2+1024)},
	}
	if !mayExceedLogEntrySizeLimit(midStructured) {
		t.Error("mayExceedLogEntrySizeLimit(midStructured) = false, want true")
	}
	if !checkDirectEntrySize(midStructured) {
		t.Error("checkDirectEntrySize(midStructured) = false, want true (under 256 KiB)")
	}

	// Oversized structured map is rejected.
	hugeStructured := logging.Entry{
		Timestamp: time.Now(),
		Severity:  logging.Info,
		Payload:   map[string]any{"message": strings.Repeat("x", logEntrySizeLimit+1024)},
	}
	if !mayExceedLogEntrySizeLimit(hugeStructured) {
		t.Error("mayExceedLogEntrySizeLimit(hugeStructured) = false, want true")
	}
	if checkDirectEntrySize(hugeStructured) {
		t.Error("checkDirectEntrySize(hugeStructured) = true, want false")
	}

	// Structured map with 100 KiB of invalid UTF-8 bytes expands 3x to ~300 KiB
	// through encoding/json -> structpb.Struct (\ufffd) and must not bypass the
	// 256 KiB Cloud Logging size guard.
	invalidUTF8 := logging.Entry{
		Timestamp: time.Now(),
		Severity:  logging.Info,
		Payload:   map[string]any{"message": "bad", "raw": strings.Repeat("\xff", 100*1024)},
	}
	if !mayExceedLogEntrySizeLimit(invalidUTF8) {
		t.Error("mayExceedLogEntrySizeLimit(invalidUTF8) = false, want true")
	}
	if checkDirectEntrySize(invalidUTF8) {
		t.Error("checkDirectEntrySize(invalidUTF8) = true, want false")
	}

	// Structured map containing non-JSON values triggers fallback and fails validation.
	for name, badVal := range map[string]any{
		"chan":      make(chan int),
		"nan":       math.NaN(),
		"inf":       math.Inf(1),
		"nan_slice": []float64{1.0, math.NaN()},
	} {
		badEntry := logging.Entry{
			Timestamp: time.Now(),
			Severity:  logging.Info,
			Payload:   map[string]any{"message": "bad", "val": badVal},
		}
		if !mayExceedLogEntrySizeLimit(badEntry) {
			t.Errorf("mayExceedLogEntrySizeLimit(%s) = false, want true", name)
		}
		if checkDirectEntrySize(badEntry) {
			t.Errorf("checkDirectEntrySize(%s) = true, want false", name)
		}
	}
}

// unexportedStringer is a fmt.Stringer struct with only unexported fields.
type unexportedStringer struct {
	label string
}

// String returns a human-readable label for unexportedStringer.
func (s unexportedStringer) String() string {
	return "store:" + s.label
}

// ptrStringer has a pointer-receiver String() that dereferences its receiver,
// verifying typed-nil pointers do not panic during attribute normalization.
type ptrStringer struct {
	label string
}

// String dereferences s to format its label.
func (s *ptrStringer) String() string {
	return "ptr:" + s.label
}

func TestDirectAndOTLPInvalidUTF8TextAndLabels(t *testing.T) {
	resetGlobals(t)
	ctx := t.Context()

	// Verify sanitizeLabels stays zero-alloc on valid UTF-8 and copies on dirty input.
	if got := sanitizeLabels(nil); got != nil {
		t.Errorf("sanitizeLabels(nil) = %v, want nil", got)
	}
	valid := map[string]string{"id": "step-1", "command": "clang foo.cc"}
	if allocs := testing.AllocsPerRun(100, func() {
		_ = sanitizeLabels(valid)
	}); allocs != 0 {
		t.Errorf("sanitizeLabels(valid) allocs = %v, want 0", allocs)
	}
	if got := sanitizeLabels(valid); len(got) != 2 || got["id"] != "step-1" || got["command"] != "clang foo.cc" {
		t.Errorf("sanitizeLabels(valid) = %v, want %v", got, valid)
	}
	dirty := map[string]string{"ok": "val", "bad\xffkey": "bad\xfeval"}
	cleaned := sanitizeLabels(dirty)
	if cleaned["ok"] != "val" || cleaned["bad\ufffdkey"] != "bad\ufffdval" || len(cleaned) != 2 {
		t.Errorf("sanitizeLabels(dirty) = %v, want sanitized copy", cleaned)
	}
	if dirty["bad\xffkey"] != "bad\xfeval" {
		t.Errorf("sanitizeLabels(dirty) mutated input map: %v", dirty)
	}

	// Set up both a direct Cloud Logging server and an OTLP collector.
	client, fakeCloud := startFakeCloudLoggingServer(t)
	directRemote, err := NewRemote(ctx, client, "siso.log", "siso.step", nil, "")
	if err != nil {
		t.Fatalf("NewRemote direct: %v", err)
	}
	addr, fakeOTLP := startFakeOTLPServer(t)
	otelRemote, err := NewRemote(ctx, nil, "siso.log", "siso.step", nil, addr)
	if err != nil {
		t.Fatalf("NewRemote OTLP: %v", err)
	}

	// Emit a 0-attr message with a dirty step ID, a valid sibling entry in the
	// same bundle, and step start/end events containing invalid UTF-8 bytes.
	logger := slog.New(NewHandler())
	for _, r := range []*RemoteLogger{directRemote, otelRemote} {
		rctx := WithRemote(ctx, r)
		stepCtx := WithStep(rctx, "step\xffid", "", "")
		logger.InfoContext(stepCtx, "plain \xff msg")
		logger.InfoContext(rctx, "plain sibling ok")
		LogStepStart(rctx, StepStartEvent{
			StepID:      "start\xffid",
			Description: "CXX bad\xff.o",
			Command:     "clang bad\xfe.cc",
			Action:      "cxx",
			SpanName:    "span",
			Output0:     "bad\xfd.o",
		})
		LogStepEnd(rctx, StepEndEvent{
			StepID:      "end\xffid",
			Description: "CXX bad\xff.o",
			Action:      "cxx",
			Output0:     "bad\xfd.o",
			Output:      "out\xfc.o",
			Err:         errors.New("boom\xfb"),
		})
	}
	if err := directRemote.Close(); err != nil {
		t.Fatalf("directRemote.Close: %v", err)
	}
	if err := otelRemote.Close(); err != nil {
		t.Fatalf("otelRemote.Close: %v", err)
	}

	// Verify direct Cloud Logging received all sanitized entries without dropping the bundle.
	var sawDirectPlain, sawDirectSibling, sawDirectStart, sawDirectEnd bool
	for _, ent := range fakeCloud.snapshot() {
		labels := ent.GetLabels()
		switch ent.GetTextPayload() {
		case "plain \ufffd msg":
			sawDirectPlain = true
			if got := labels["id"]; got != "step\ufffdid" {
				t.Errorf("direct plain label id = %q, want %q", got, "step\ufffdid")
			}
		case "plain sibling ok":
			sawDirectSibling = true
		case "CXX bad\ufffd.o":
			sawDirectStart = true
			wantLabels := map[string]string{
				"id":          "start\ufffdid",
				"command":     "clang bad\ufffd.cc",
				"description": "CXX bad\ufffd.o",
				"output0":     "bad\ufffd.o",
			}
			for k, want := range wantLabels {
				if got := labels[k]; got != want {
					t.Errorf("direct start label %s = %q, want %q", k, got, want)
				}
			}
		case "CXX bad\ufffd.o -> boom\ufffd":
			sawDirectEnd = true
			if !strings.HasSuffix(ent.GetLogName(), "/logs/siso.step") {
				t.Errorf("direct end logName = %q, want suffix /logs/siso.step", ent.GetLogName())
			}
			if got := labels["id"]; got != "end\ufffdid" {
				t.Errorf("direct end label id = %q, want %q", got, "end\ufffdid")
			}
			if got := labels["output"]; got != "out\ufffd.o" {
				t.Errorf("direct end label output = %q, want %q", got, "out\ufffd.o")
			}
		}
	}
	if !sawDirectPlain || !sawDirectSibling || !sawDirectStart || !sawDirectEnd {
		t.Errorf("direct missing entries: plain=%v sibling=%v start=%v end=%v", sawDirectPlain, sawDirectSibling, sawDirectStart, sawDirectEnd)
	}

	// Verify OTLP received the same sanitized StringValue bodies and attributes.
	wantOTLPString := func(name string, av *commonpb.AnyValue, want string) {
		t.Helper()
		sv, ok := av.GetValue().(*commonpb.AnyValue_StringValue)
		if !ok || sv.StringValue != want {
			t.Errorf("otlp %s = %v (%T), want StringValue(%q)", name, av, av.GetValue(), want)
		}
	}
	var sawOTLPPlain, sawOTLPSibling, sawOTLPStart, sawOTLPEnd bool
	for _, rec := range fakeOTLP.snapshot() {
		sv, ok := rec.GetBody().GetValue().(*commonpb.AnyValue_StringValue)
		if !ok {
			continue
		}
		attrs := otlpAttrMap(rec)
		switch sv.StringValue {
		case "plain \ufffd msg":
			sawOTLPPlain = true
			wantOTLPString("plain.id", attrs["id"], "step\ufffdid")
		case "plain sibling ok":
			sawOTLPSibling = true
		case "CXX bad\ufffd.o":
			sawOTLPStart = true
			wantOTLPString("start.id", attrs["id"], "start\ufffdid")
			wantOTLPString("start.command", attrs["command"], "clang bad\ufffd.cc")
			wantOTLPString("start.description", attrs["description"], "CXX bad\ufffd.o")
			wantOTLPString("start.output0", attrs["output0"], "bad\ufffd.o")
		case "CXX bad\ufffd.o -> boom\ufffd":
			sawOTLPEnd = true
			wantOTLPString("end.log_name", attrs["gcp.log_name"], "siso.step")
			wantOTLPString("end.id", attrs["id"], "end\ufffdid")
			wantOTLPString("end.output", attrs["output"], "out\ufffd.o")
		}
	}
	if !sawOTLPPlain || !sawOTLPSibling || !sawOTLPStart || !sawOTLPEnd {
		t.Errorf("otlp missing entries: plain=%v sibling=%v start=%v end=%v", sawOTLPPlain, sawOTLPSibling, sawOTLPStart, sawOTLPEnd)
	}
}

func TestAttrSerializationDirectAndOTLP(t *testing.T) {
	resetGlobals(t)
	ctx := t.Context()

	// Set up both a Direct Cloud Logging server and an OTLP collector.
	client, fakeCloud := startFakeCloudLoggingServer(t)
	directRemote, err := NewRemote(ctx, client, "siso.log", "siso.step", nil, "")
	if err != nil {
		t.Fatalf("NewRemote direct: %v", err)
	}
	addr, fakeOTLP := startFakeOTLPServer(t)
	otelRemote, err := NewRemote(ctx, nil, "siso.log", "siso.step", nil, addr)
	if err != nil {
		t.Fatalf("NewRemote OTLP: %v", err)
	}

	logger := slog.New(NewHandler())
	emitRecords := func(r *RemoteLogger) {
		rctx := WithRemote(ctx, r)
		var nilPtr *ptrStringer
		var nilErr error
		logger.InfoContext(rctx, "attr serialization test",
			"store", unexportedStringer{label: "reapi"},
			"ptr", &ptrStringer{label: "entry"},
			"nil_ptr", nilPtr,
			"nil_err", nilErr,
			"mode", fs.FileMode(0o644),
			"fn", func() {},
			"ch", make(chan int),
			"nan", math.NaN(),
			"inf", math.Inf(1),
			"ninf", math.Inf(-1),
			"intmap", map[int]string{1: "a"},
			"floats", []float64{1.5, math.NaN()},
			"nil_bytes", []byte(nil),
			"nil_strs", []string(nil),
			"nil_bools", []bool(nil),
			"nil_ints", []int(nil),
			"nil_int64s", []int64(nil),
			"nil_floats", []float64(nil),
			"empty_bytes", []byte{},
			"empty_strs", []string{},
			"empty_bools", []bool{},
			"empty_ints", []int{},
			"empty_int64s", []int64{},
			"empty_floats", []float64{},
			"bad_utf8", "a\xffb",
			"bad_utf8_slice", []string{"ok", "x\xfey"},
			"nested", map[string]any{
				"mode":  fs.FileMode(0o755),
				"nan32": float32(math.NaN()),
				"store": unexportedStringer{label: "inner"},
				"i8":    int8(-7),
				"u32":   uint32(42),
			},
			"message", "user-attr-must-not-overwrite",
		)
		logger.ErrorContext(rctx, "panic error report",
			"panic_fn", func() {},
			"panic_ch", make(chan int),
			"panic_nan", math.NaN(),
			"message", "shadowed-error-message",
		)
	}

	emitRecords(directRemote)
	emitRecords(otelRemote)

	if err := directRemote.Close(); err != nil {
		t.Fatalf("directRemote.Close: %v", err)
	}
	if err := otelRemote.Close(); err != nil {
		t.Fatalf("otelRemote.Close: %v", err)
	}

	// Verify Direct Cloud Logging received both entries with normalized values.
	var sawDirectInfo, sawDirectErr bool
	for _, ent := range fakeCloud.snapshot() {
		jp := ent.GetJsonPayload()
		if jp == nil {
			continue
		}
		fields := jp.GetFields()
		switch fields["message"].GetStringValue() {
		case "attr serialization test":
			sawDirectInfo = true
			if got := fields["store"].GetStringValue(); got != "store:reapi" {
				t.Errorf("direct store = %q, want %q", got, "store:reapi")
			}
			if got := fields["ptr"].GetStringValue(); got != "ptr:entry" {
				t.Errorf("direct ptr = %q, want %q", got, "ptr:entry")
			}
			if got := fields["nil_ptr"].GetStringValue(); got != "<nil>" {
				t.Errorf("direct nil_ptr = %q, want %q", got, "<nil>")
			}
			if _, ok := fields["nil_err"].GetKind().(*structpb.Value_NullValue); !ok {
				t.Errorf("direct nil_err kind = %T, want NullValue", fields["nil_err"].GetKind())
			}
			if got := fields["mode"].GetStringValue(); got != "-rw-r--r--" {
				t.Errorf("direct mode = %q, want %q", got, "-rw-r--r--")
			}
			if got := fields["fn"].GetStringValue(); got == "" {
				t.Error("direct fn was empty, want stringified func")
			}
			if got := fields["ch"].GetStringValue(); got == "" {
				t.Error("direct ch was empty, want stringified chan")
			}
			if got := fields["nan"].GetStringValue(); got != "NaN" {
				t.Errorf("direct nan = %q, want NaN", got)
			}
			if got := fields["inf"].GetStringValue(); got != "+Inf" {
				t.Errorf("direct inf = %q, want +Inf", got)
			}
			if got := fields["ninf"].GetStringValue(); got != "-Inf" {
				t.Errorf("direct ninf = %q, want -Inf", got)
			}
			if got := fields["intmap"].GetStringValue(); got != "map[1:a]" {
				t.Errorf("direct intmap = %q, want map[1:a]", got)
			}
			if vals := fields["floats"].GetListValue().GetValues(); len(vals) != 2 || vals[0].GetNumberValue() != 1.5 || vals[1].GetStringValue() != "NaN" {
				t.Errorf("direct floats = %v, want [1.5 NaN]", vals)
			}
			nested := fields["nested"].GetStructValue().GetFields()
			if got := nested["mode"].GetStringValue(); got != "-rwxr-xr-x" {
				t.Errorf("direct nested.mode = %q, want -rwxr-xr-x", got)
			}
			if got := nested["nan32"].GetStringValue(); got != "NaN" {
				t.Errorf("direct nested.nan32 = %q, want NaN", got)
			}
			if got := nested["store"].GetStringValue(); got != "store:inner" {
				t.Errorf("direct nested.store = %q, want store:inner", got)
			}
			if got := nested["i8"].GetNumberValue(); got != -7 {
				t.Errorf("direct nested.i8 = %v, want -7", got)
			}
			if got := nested["u32"].GetNumberValue(); got != 42 {
				t.Errorf("direct nested.u32 = %v, want 42", got)
			}
			for _, k := range []string{"nil_bytes", "nil_strs", "nil_bools", "nil_ints", "nil_int64s", "nil_floats"} {
				if _, ok := fields[k].GetKind().(*structpb.Value_NullValue); !ok {
					t.Errorf("direct %s kind = %T, want NullValue", k, fields[k].GetKind())
				}
			}
			if sv, ok := fields["empty_bytes"].GetKind().(*structpb.Value_StringValue); !ok || sv.StringValue != "" {
				t.Errorf("direct empty_bytes = %v, want empty StringValue", fields["empty_bytes"])
			}
			for _, k := range []string{"empty_strs", "empty_bools", "empty_ints", "empty_int64s", "empty_floats"} {
				if lv, ok := fields[k].GetKind().(*structpb.Value_ListValue); !ok || len(lv.ListValue.GetValues()) != 0 {
					t.Errorf("direct %s = %v, want empty ListValue", k, fields[k])
				}
			}
			if got := fields["bad_utf8"].GetStringValue(); got != "a\ufffdb" {
				t.Errorf("direct bad_utf8 = %q, want %q", got, "a\ufffdb")
			}
			if vals := fields["bad_utf8_slice"].GetListValue().GetValues(); len(vals) != 2 || vals[0].GetStringValue() != "ok" || vals[1].GetStringValue() != "x\ufffdy" {
				t.Errorf("direct bad_utf8_slice = %v, want [ok x\\ufffdy]", vals)
			}
		case "panic error report":
			sawDirectErr = true
			if got := fields["@type"].GetStringValue(); got != errorReportType {
				t.Errorf("direct error @type = %q, want %q", got, errorReportType)
			}
			if got := fields["panic_nan"].GetStringValue(); got != "NaN" {
				t.Errorf("direct error panic_nan = %q, want NaN", got)
			}
			if fields["stack_trace"].GetStringValue() == "" {
				t.Error("direct error stack_trace is empty")
			}
		}
	}
	if !sawDirectInfo {
		t.Error("direct Cloud Logging dropped or corrupted structured info entry")
	}
	if !sawDirectErr {
		t.Error("direct Cloud Logging dropped panic error report entry")
	}

	// Verify OTLP received both entries with identical normalized values.
	var sawOtelInfo, sawOtelErr bool
	for _, rec := range fakeOTLP.snapshot() {
		kvlist := rec.GetBody().GetKvlistValue()
		if kvlist == nil {
			continue
		}
		fields := kvListMap(kvlist)
		switch fields["message"].GetStringValue() {
		case "attr serialization test":
			sawOtelInfo = true
			if got := fields["store"].GetStringValue(); got != "store:reapi" {
				t.Errorf("otlp store = %q, want %q", got, "store:reapi")
			}
			if got := fields["nil_err"]; got == nil || got.GetValue() != nil {
				t.Errorf("otlp nil_err = %v, want empty/null AnyValue", got)
			}
			if got := fields["mode"].GetStringValue(); got != "-rw-r--r--" {
				t.Errorf("otlp mode = %q, want %q", got, "-rw-r--r--")
			}
			if got := fields["nan"].GetStringValue(); got != "NaN" {
				t.Errorf("otlp nan = %q, want NaN", got)
			}
			if vals := fields["floats"].GetArrayValue().GetValues(); len(vals) != 2 || vals[0].GetDoubleValue() != 1.5 || vals[1].GetStringValue() != "NaN" {
				t.Errorf("otlp floats = %v, want [1.5 NaN]", vals)
			}
			nested := kvListMap(fields["nested"].GetKvlistValue())
			if got := nested["i8"].GetIntValue(); got != -7 {
				t.Errorf("otlp nested.i8 = %v, want -7", got)
			}
			if got := nested["u32"].GetIntValue(); got != 42 {
				t.Errorf("otlp nested.u32 = %v, want 42", got)
			}
			for _, k := range []string{"nil_bytes", "nil_strs", "nil_bools", "nil_ints", "nil_int64s", "nil_floats"} {
				if got := fields[k]; got == nil || got.GetValue() != nil {
					t.Errorf("otlp %s = %v, want empty/null AnyValue", k, got)
				}
			}
			if bv, ok := fields["empty_bytes"].GetValue().(*commonpb.AnyValue_BytesValue); !ok || len(bv.BytesValue) != 0 {
				t.Errorf("otlp empty_bytes = %v, want empty BytesValue", fields["empty_bytes"])
			}
			for _, k := range []string{"empty_strs", "empty_bools", "empty_ints", "empty_int64s", "empty_floats"} {
				if av, ok := fields[k].GetValue().(*commonpb.AnyValue_ArrayValue); !ok || len(av.ArrayValue.GetValues()) != 0 {
					t.Errorf("otlp %s = %v, want empty ArrayValue", k, fields[k])
				}
			}
			if sv, ok := fields["bad_utf8"].GetValue().(*commonpb.AnyValue_StringValue); !ok || sv.StringValue != "a\ufffdb" {
				t.Errorf("otlp bad_utf8 = %v (%T), want StringValue(%q)", fields["bad_utf8"], fields["bad_utf8"].GetValue(), "a\ufffdb")
			}
			if vals := fields["bad_utf8_slice"].GetArrayValue().GetValues(); len(vals) != 2 || vals[0].GetStringValue() != "ok" || vals[1].GetStringValue() != "x\ufffdy" {
				t.Errorf("otlp bad_utf8_slice = %v, want [ok x\\ufffdy]", vals)
			}
		case "panic error report":
			sawOtelErr = true
			if got := fields["@type"].GetStringValue(); got != errorReportType {
				t.Errorf("otlp error @type = %q, want %q", got, errorReportType)
			}
		}
	}
	if !sawOtelInfo {
		t.Error("OTLP did not receive structured info entry")
	}
	if !sawOtelErr {
		t.Error("OTLP did not receive panic error report entry")
	}
}

func TestStructuredAttrsDirectAndOTLP(t *testing.T) {
	resetGlobals(t)
	ctx := t.Context()

	client, fakeCloud := startFakeCloudLoggingServer(t)
	directRemote, err := NewRemote(ctx, client, "siso.log", "siso.step", nil, "")
	if err != nil {
		t.Fatalf("NewRemote direct: %v", err)
	}
	addr, fakeOTLP := startFakeOTLPServer(t)
	otelRemote, err := NewRemote(ctx, nil, "siso.log", "siso.step", nil, addr)
	if err != nil {
		t.Fatalf("NewRemote OTLP: %v", err)
	}

	ts := time.Date(2026, time.December, 23, 12, 34, 56, 789, time.UTC)
	wantTS := ts.Format(time.RFC3339Nano)
	logger := slog.New(NewHandler())
	for _, r := range []*RemoteLogger{directRemote, otelRemote} {
		rctx := WithRemote(ctx, r)
		// With + WithGroup and zero record attributes.
		logger.With("pre", "v").WithGroup("unused").InfoContext(rctx, "pre attrs only")
		// Merged groups across preAttrs and record attrs.
		logger.With(slog.Group("merged", slog.String("a", "1"))).InfoContext(rctx, "group merge",
			slog.Group("merged", slog.String("b", "2")),
		)
		// Full mix of slog kinds, empty/all-empty/inline groups, LogValuer,
		// invalid UTF-8 keys/values, and typed/nil slices.
		logger.WithGroup("outer").InfoContext(rctx, "structured parity",
			slog.Attr{},
			slog.Group("empty"),
			slog.Group("all_empty", slog.Attr{}, slog.Group("inner_empty")),
			slog.Group("", slog.String("inlined", "yes")),
			slog.Group("g",
				slog.Uint64("u_small", 7),
				slog.Uint64("u_big", uint64(math.MaxInt64)+3),
				slog.Bool("b", true),
				slog.Duration("d", 250*time.Millisecond),
				slog.Time("t", ts),
				slog.Any("rv", resolvedValue("ok")),
				slog.Any("gv", groupValuer{key: "k", val: "v"}),
				slog.Any("", groupValuer{key: "ig", val: "iv"}),
			),
			slog.String("bad\xffkey", "bad\xffval"),
			slog.Any("bytes", []byte("hi")),
			slog.Any("strs", []string{"x"}),
			slog.Any("bools", []bool{true, false}),
			slog.Any("ints", []int{1, -2}),
			slog.Any("int64s", []int64{3}),
			slog.Any("anys", []any{"s", int16(4), int32(-5), uint(6), uint8(7), uint16(8), uintptr(9), float32(1.5), ts, time.Second}),
			slog.Any("nil_anys", []any(nil)),
			slog.Any("nil_map", map[string]any(nil)),
		)
	}
	if err := directRemote.Close(); err != nil {
		t.Fatalf("directRemote.Close: %v", err)
	}
	if err := otelRemote.Close(); err != nil {
		t.Fatalf("otelRemote.Close: %v", err)
	}

	// Verify direct Cloud Logging structured entries.
	directSeen := map[string]bool{}
	for _, ent := range fakeCloud.snapshot() {
		fields := ent.GetJsonPayload().GetFields()
		if fields == nil {
			continue
		}
		switch fields["message"].GetStringValue() {
		case "pre attrs only":
			directSeen["pre"] = true
			if got := fields["pre"].GetStringValue(); got != "v" {
				t.Errorf("direct pre = %q, want v", got)
			}
			if _, ok := fields["unused"]; ok {
				t.Error("direct unexpectedly emitted empty WithGroup 'unused'")
			}
		case "group merge":
			directSeen["merge"] = true
			m := fields["merged"].GetStructValue().GetFields()
			if m["a"].GetStringValue() != "1" || m["b"].GetStringValue() != "2" {
				t.Errorf("direct merged = %v, want {a:1 b:2}", m)
			}
		case "structured parity":
			directSeen["parity"] = true
			outer := fields["outer"].GetStructValue().GetFields()
			for _, omitted := range []string{"", "empty", "all_empty"} {
				if _, ok := outer[omitted]; ok {
					t.Errorf("direct outer unexpectedly contained %q", omitted)
				}
			}
			if outer["inlined"].GetStringValue() != "yes" {
				t.Errorf("direct outer.inlined = %q, want yes", outer["inlined"].GetStringValue())
			}
			if outer["bad\ufffdkey"].GetStringValue() != "bad\ufffdval" {
				t.Errorf("direct bad UTF-8 key/val = %q, want bad\\ufffdval", outer["bad\ufffdkey"].GetStringValue())
			}
			g := outer["g"].GetStructValue().GetFields()
			if g["u_small"].GetNumberValue() != 7 || !g["b"].GetBoolValue() || g["d"].GetStringValue() != "250ms" || g["t"].GetStringValue() != wantTS {
				t.Errorf("direct outer.g scalars mismatch: %v", g)
			}
			if g["rv"].GetStringValue() != "resolved:ok" || g["ig"].GetStringValue() != "iv" {
				t.Errorf("direct outer.g valuers mismatch: %v", g)
			}
			if g["gv"].GetStructValue().GetFields()["k"].GetStringValue() != "v" {
				t.Errorf("direct outer.g.gv mismatch: %v", g["gv"])
			}
			if _, ok := outer["nil_anys"].GetKind().(*structpb.Value_NullValue); !ok {
				t.Errorf("direct nil_anys kind = %T, want NullValue", outer["nil_anys"].GetKind())
			}
			if _, ok := outer["nil_map"].GetKind().(*structpb.Value_NullValue); !ok {
				t.Errorf("direct nil_map kind = %T, want NullValue", outer["nil_map"].GetKind())
			}
			if len(outer["anys"].GetListValue().GetValues()) != 10 {
				t.Errorf("direct anys len = %d, want 10", len(outer["anys"].GetListValue().GetValues()))
			}
		}
	}
	if len(directSeen) != 3 {
		t.Errorf("direct missing structured entries: %v", directSeen)
	}

	// Verify OTLP structured entries.
	otlpSeen := map[string]bool{}
	for _, rec := range fakeOTLP.snapshot() {
		kvlist := rec.GetBody().GetKvlistValue()
		if kvlist == nil {
			continue
		}
		fields := kvListMap(kvlist)
		switch fields["message"].GetStringValue() {
		case "pre attrs only":
			otlpSeen["pre"] = true
			if got := fields["pre"].GetStringValue(); got != "v" {
				t.Errorf("otlp pre = %q, want v", got)
			}
			if _, ok := fields["unused"]; ok {
				t.Error("otlp unexpectedly emitted empty WithGroup 'unused'")
			}
		case "group merge":
			otlpSeen["merge"] = true
			m := kvListMap(fields["merged"].GetKvlistValue())
			if m["a"].GetStringValue() != "1" || m["b"].GetStringValue() != "2" {
				t.Errorf("otlp merged = %v, want {a:1 b:2}", m)
			}
		case "structured parity":
			otlpSeen["parity"] = true
			outer := kvListMap(fields["outer"].GetKvlistValue())
			for _, omitted := range []string{"", "empty", "all_empty"} {
				if _, ok := outer[omitted]; ok {
					t.Errorf("otlp outer unexpectedly contained %q", omitted)
				}
			}
			if outer["inlined"].GetStringValue() != "yes" {
				t.Errorf("otlp outer.inlined = %q, want yes", outer["inlined"].GetStringValue())
			}
			if outer["bad\ufffdkey"].GetStringValue() != "bad\ufffdval" {
				t.Errorf("otlp bad UTF-8 key/val = %q, want bad\\ufffdval", outer["bad\ufffdkey"].GetStringValue())
			}
			g := kvListMap(outer["g"].GetKvlistValue())
			if g["u_small"].GetIntValue() != 7 || g["u_big"].GetStringValue() != "9223372036854775810" || !g["b"].GetBoolValue() || g["d"].GetStringValue() != "250ms" || g["t"].GetStringValue() != wantTS {
				t.Errorf("otlp outer.g scalars mismatch: %v", g)
			}
			if g["rv"].GetStringValue() != "resolved:ok" || g["ig"].GetStringValue() != "iv" {
				t.Errorf("otlp outer.g valuers mismatch: %v", g)
			}
		}
	}
	if len(otlpSeen) != 3 {
		t.Errorf("otlp missing structured entries: %v", otlpSeen)
	}
}

func TestRemoteLoggerConcurrentCloseAndLog(t *testing.T) {
	resetGlobals(t)
	ctx := t.Context()

	client, _ := startFakeCloudLoggingServer(t)
	directRemote, err := NewRemote(ctx, client, "siso.log", "siso.step", nil, "")
	if err != nil {
		t.Fatalf("NewRemote direct: %v", err)
	}
	addr, _ := startFakeOTLPServer(t)
	otelRemote, err := NewRemote(ctx, nil, "siso.log", "siso.step", nil, addr)
	if err != nil {
		t.Fatalf("NewRemote OTLP: %v", err)
	}

	logger := slog.New(NewHandler())
	for _, r := range []*RemoteLogger{directRemote, otelRemote} {
		rctx := WithRemote(ctx, r)
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				for i := range 25 {
					logger.InfoContext(rctx, "concurrent remote info", "i", i)
					logger.ErrorContext(rctx, "concurrent remote err", "i", i)
				}
			})
		}
		for range 2 {
			wg.Go(func() {
				_ = r.Close()
			})
		}
		wg.Wait()
		// Drain any post-Close entries left in the Cloud Logging bundler before
		// t.Cleanup closes the gRPC connection and stops the fake server.
		if r.logger != nil {
			if err := r.logger.Flush(); err != nil {
				t.Errorf("r.logger.Flush: %v", err)
			}
		}
		if r.accessLogger != nil {
			if err := r.accessLogger.Flush(); err != nil {
				t.Errorf("r.accessLogger.Flush: %v", err)
			}
		}
	}
}

func TestRemoteLoggerCloseIdempotent(t *testing.T) {
	resetGlobals(t)
	ctx := t.Context()

	// Nil receiver Close is safe to call repeatedly.
	var nilRemote *RemoteLogger
	if err := nilRemote.Close(); err != nil {
		t.Fatalf("nilRemote.Close first: %v", err)
	}
	if err := nilRemote.Close(); err != nil {
		t.Fatalf("nilRemote.Close second: %v", err)
	}

	// OTLP RemoteLogger Close is idempotent and does not double-close gRPC conn.
	addr, fakeOTLP := startFakeOTLPServer(t)
	otelRemote, err := NewRemote(ctx, nil, "siso.log", "siso.step", nil, addr)
	if err != nil {
		t.Fatalf("NewRemote OTLP: %v", err)
	}
	if err := otelRemote.Close(); err != nil {
		t.Fatalf("otelRemote.Close first: %v", err)
	}
	if err := otelRemote.Close(); err != nil {
		t.Fatalf("otelRemote.Close second: %v", err)
	}
	var otelCloses int
	for _, rec := range fakeOTLP.snapshot() {
		if rec.GetBody().GetStringValue() == "close log" {
			otelCloses++
		}
	}
	if otelCloses != 1 {
		t.Errorf("OTLP close log count = %d, want 1", otelCloses)
	}

	// Direct Cloud Logging RemoteLogger Close is idempotent.
	client, fakeCloud := startFakeCloudLoggingServer(t)
	directRemote, err := NewRemote(ctx, client, "siso.log", "siso.step", nil, "")
	if err != nil {
		t.Fatalf("NewRemote direct: %v", err)
	}
	if err := directRemote.Close(); err != nil {
		t.Fatalf("directRemote.Close first: %v", err)
	}
	if err := directRemote.Close(); err != nil {
		t.Fatalf("directRemote.Close second: %v", err)
	}
	var directCloses int
	for _, ent := range fakeCloud.snapshot() {
		if ent.GetTextPayload() == "close log" {
			directCloses++
		}
	}
	if directCloses != 1 {
		t.Errorf("direct Cloud Logging close log count = %d, want 1", directCloses)
	}
}

func TestRemoteErrorPathsAndStepContextFallback(t *testing.T) {
	resetGlobals(t)
	ctx := t.Context()

	// NewRemote returns an error and closes the client when Ping fails.
	pingClient, pingFake := startFakeCloudLoggingServer(t)
	pingFake.setWriteErr(status.Error(codes.PermissionDenied, "denied"))
	if r, err := NewRemote(ctx, pingClient, "siso.log", "siso.step", nil, ""); err == nil || r != nil {
		t.Fatalf("NewRemote with failing Ping = (%v, %v), want (nil, error)", r, err)
	}

	// Synchronous remote export failure on ExitContext logs "logSync: " locally.
	syncClient, syncFake := startFakeCloudLoggingServer(t)
	r, err := NewRemote(ctx, syncClient, "siso.log", "siso.step", nil, "")
	if err != nil {
		t.Fatalf("NewRemote: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	logFile := filepath.Join(t.TempDir(), "logsync-err.INFO")
	closeFile, err := SetLocalLogFile(logFile)
	if err != nil {
		t.Fatalf("SetLocalLogFile: %v", err)
	}
	defer func() { _ = closeFile() }()

	syncFake.setWriteErr(status.Error(codes.InvalidArgument, "backend rejected"))
	var stderr syncbuf.Buffer
	local.setStderr(&stderr)
	var exitCode int
	exitFunc = func(code int) { exitCode = code }
	ExitContext(WithRemote(ctx, r), "sync failure event", "k", "v")
	if exitCode != 1 {
		t.Errorf("ExitContext exitCode = %d, want 1", exitCode)
	}
	if err := closeFile(); err != nil {
		t.Fatalf("closeFile: %v", err)
	}
	localData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !strings.Contains(string(localData), "logSync: ") || !strings.Contains(string(localData), "backend rejected") {
		t.Errorf("siso.INFO missing logSync fallback error:\n%s", localData)
	}

	// Without an open local log file, "logSync: " is echoed to stderr on exit.
	var noFileStderr syncbuf.Buffer
	noFileSink := newLocalSink(&noFileStderr)
	defer func() { _ = noFileSink.stop() }()
	exitCode = 0
	noFileRec := slog.NewRecord(time.Now(), levelExit, "sync failure no file", 0)
	if err := (&Handler{sink: noFileSink}).Handle(WithRemote(ctx, r), noFileRec); err != nil {
		t.Fatalf("Handle no-file exit: %v", err)
	}
	if exitCode != 1 {
		t.Errorf("no-file exitCode = %d, want 1", exitCode)
	}
	if got := noFileStderr.String(); !strings.Contains(got, "logSync: ") || !strings.Contains(got, "backend rejected") {
		t.Errorf("no-file stderr missing logSync fallback error:\n%s", got)
	}
	syncFake.setWriteErr(nil)

	// emitOtel tolerates malformed trace/span hex IDs without panicking.
	addr, fakeOTLP := startFakeOTLPServer(t)
	otelRemote, err := NewRemote(ctx, nil, "siso.log", "siso.step", nil, addr)
	if err != nil {
		t.Fatalf("NewRemote OTLP: %v", err)
	}
	badStepCtx := WithStep(WithRemote(ctx, otelRemote), "step-bad-hex", "projects/p/traces/not-hex", "bad-span")
	slog.New(NewHandler()).InfoContext(badStepCtx, "bad trace ids")
	if err := otelRemote.Close(); err != nil {
		t.Fatalf("otelRemote.Close: %v", err)
	}
	var sawBadHex bool
	for _, rec := range fakeOTLP.snapshot() {
		if rec.GetBody().GetStringValue() == "bad trace ids" {
			sawBadHex = true
			if len(rec.GetTraceId()) != 0 || len(rec.GetSpanId()) != 0 {
				t.Errorf("expected empty trace/span IDs on invalid hex, got trace=%x span=%x", rec.GetTraceId(), rec.GetSpanId())
			}
		}
	}
	if !sawBadHex {
		t.Error("OTLP did not receive record with malformed trace/span hex")
	}

	// Deeply nested payloads exceeding maxPayloadDepth (32) convert safely
	// across both direct (*structpb.Struct) and OTLP paths without recursing
	// infinitely, and trigger the exact size check fallback.
	deep := any("leaf")
	for range maxPayloadDepth + 5 {
		deep = map[string]any{"child": deep}
	}
	if sv := anyToStructValue(deep, 0); sv.GetStructValue() == nil {
		t.Fatalf("anyToStructValue(deep) = %v, want StructValue", sv)
	}
	if ov := anyToOtelValue(deep, 0); ov.Type() != attribute.MAP {
		t.Fatalf("anyToOtelValue(deep) type = %v, want MAP", ov.Type())
	}
	if _, ok := estimatePayloadSize(deep, 0); ok {
		t.Error("estimatePayloadSize(deep) ok = true, want false above maxPayloadDepth")
	}

	// formatProtoDuration covers zero, negative, sub-second, and nanosecond values.
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{
		{0, "0s"},
		{1500 * time.Millisecond, "1.5s"},
		{3*time.Second + 387845432*time.Nanosecond, "3.387845432s"},
		{time.Nanosecond, "0.000000001s"},
		{-250 * time.Millisecond, "-0.25s"},
	} {
		if got := formatProtoDuration(tc.d); got != tc.want {
			t.Errorf("formatProtoDuration(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}

	// LogStepStart/LogStepEnd fall back to context StepID when ev.StepID is empty
	// and handle nil context safely.
	var w syncbuf.Buffer
	stepCtx := WithWriter(WithStep(ctx, "ctx-step-9", "", ""), &w)
	LogStepStart(stepCtx, StepStartEvent{Description: "CXX ctx.o"})
	LogStepEnd(stepCtx, StepEndEvent{Description: "CXX ctx.o"})
	LogStepStart(ctx, StepStartEvent{StepID: "direct-step", Description: "CXX direct.o"})
	// Verify nil context does not panic.
	var nilCtx context.Context
	LogStepStart(nilCtx, StepStartEvent{StepID: "nil-ctx-step", Description: "CXX nil.o"})
	LogStepEnd(nilCtx, StepEndEvent{StepID: "nil-ctx-step", Description: "CXX nil.o"})
	Flush()
	got := w.String()
	if !strings.Contains(got, "ctx-step-9 CXX ctx.o") || !strings.Contains(got, "ctx-step-9 CXX ctx.o -> <nil>") {
		t.Errorf("step context fallback output unexpected:\n%s", got)
	}
}

func BenchmarkMayExceedLogEntrySizeLimitStructured(b *testing.B) {
	e := logging.Entry{
		Timestamp: time.Now(),
		Severity:  logging.Info,
		Payload: map[string]any{
			"message": "compiled",
			"step": map[string]any{
				"output":  "obj/base/base/logging.o",
				"retries": int64(0),
				"elapsed": "150ms",
			},
			"component": "builder",
			"tags":      []string{"cxx", "remote"},
		},
		Labels: map[string]string{
			"id": "step-12345",
		},
	}
	b.ReportAllocs()
	for b.Loop() {
		if mayExceedLogEntrySizeLimit(e) {
			b.Fatal("unexpected size limit trigger")
		}
	}
}

func BenchmarkMayExceedLogEntrySizeLimit(b *testing.B) {
	e := logging.Entry{
		Timestamp: time.Now(),
		Severity:  logging.Info,
		Payload:   "CXX obj/base/base/logging.o -> <nil>",
		Labels: map[string]string{
			"id":        "step-12345",
			"siso_rule": "clang/cxx",
			"action":    "cxx",
			"output":    "obj/base/base/logging.o",
		},
		HTTPRequest: &logging.HTTPRequest{
			Request: &http.Request{
				Method: http.MethodPost,
				URL:    &url.URL{Path: "/step/cxx/obj/base/base/logging.o"},
			},
			Status:  http.StatusOK,
			Latency: 250 * time.Millisecond,
		},
	}
	b.ReportAllocs()
	for b.Loop() {
		if mayExceedLogEntrySizeLimit(e) {
			b.Fatal("unexpected size limit trigger")
		}
	}
}
