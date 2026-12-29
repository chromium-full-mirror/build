// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package sisolog

import (
	"bytes"
	"flag"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// syncBuffer is a concurrency-safe bytes.Buffer for capturing stderr in tests.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write appends p to b under a mutex.
func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns the buffered text under a mutex.
func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Reset clears the buffer under a mutex.
func (b *syncBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

// resetGlobals saves global sisolog flags and sink state, resets them to
// clean defaults so test flags like -args -logtostderr do not break file
// output tests, and restores the originals in t.Cleanup.
func resetGlobals(t *testing.T) {
	t.Helper()
	origLevel := minLevel.Load()
	origStderrThreshold := stderrThreshold.Load()
	origLogToStderr := LogToStderr()
	origAlsoLogToStderr := alsoLogToStderr.Load()
	origLogDir := LogDir()
	origExit := exitFunc
	minLevel.Store(int32(LevelInfo))
	stderrThreshold.Store(int32(LevelFatal))
	SetLogToStderr(false)
	alsoLogToStderr.Store(false)
	SetLogDir("")
	t.Cleanup(func() {
		Flush()
		_ = Close()
		local.setStderr(os.Stderr)
		minLevel.Store(origLevel)
		stderrThreshold.Store(origStderrThreshold)
		SetLogToStderr(origLogToStderr)
		alsoLogToStderr.Store(origAlsoLogToStderr)
		SetLogDir(origLogDir)
		exitFunc = origExit
	})
}

// appendRecordLine formats a complete glog-like log line for r into buf.
func appendRecordLine(buf []byte, r slog.Record, src cachedSource, stepID string, preAttrs []slog.Attr, groupPrefix string) []byte {
	buf = appendHeader(buf, r.Time, r.Level, src, stepID)
	return appendPlainLine(buf, r.Message, preAttrs, groupPrefix, r)
}

func TestCompactLineFormat(t *testing.T) {
	ts := time.Date(2026, 12, 8, 9, 5, 3, 456789000, time.UTC)
	src := cachedSource{short: "builder.go:42", file: "builder.go", line: 42, fn: "pkg.Build"}

	cases := []struct {
		name   string
		level  slog.Level
		stepID string
		wantP  byte
	}{
		{"v2_debug", levelV(2), "", 'D'},
		{"debug", LevelDebug, "step-1", 'D'},
		{"info", LevelInfo, "step-2", 'I'},
		{"warn", LevelWarn, "", 'W'},
		{"error", LevelError, "step-3", 'E'},
		{"fatal", LevelFatal, "", 'F'},
		{"exit", LevelExit, "", 'F'},
	}

	linePattern := regexp.MustCompile(`^[DIWEF]1208 09:05:03\.456789 \d+ builder\.go:42\] (?:step-\d+ )?hello world k=v spaced="a b" n=7\n$`)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := slog.NewRecord(ts, tc.level, "hello world", 0)
			r.Add("k", "v", "spaced", "a b", "n", 7)
			got := string(appendRecordLine(nil, r, src, tc.stepID, nil, ""))
			if got[0] != tc.wantP {
				t.Errorf("prefix = %q, want %q in %q", got[0], tc.wantP, got)
			}
			if !linePattern.MatchString(got) {
				t.Errorf("formatted line %q did not match expected glog-like pattern", got)
			}
			if tc.stepID != "" && !strings.Contains(got, "] "+tc.stepID+" hello world") {
				t.Errorf("line %q missing stepID %q", got, tc.stepID)
			}
		})
	}
}

func TestLocalSinkPendingDrainAndSwap(t *testing.T) {
	resetGlobals(t)
	dir := t.TempDir()
	var stderr syncBuffer
	sink := newLocalSink(&stderr)
	t.Cleanup(func() { _ = sink.stop() })

	// Enqueue early startup lines before any file is opened.
	h := &Handler{sink: sink}
	l := slog.New(h)
	l.InfoContext(t.Context(), "early startup line 1")
	l.InfoContext(t.Context(), "early startup line 2")

	// Open the first log file and verify early lines are drained into it.
	file1 := filepath.Join(dir, "first.INFO")
	close1, err := sink.setFile(file1)
	if err != nil {
		t.Fatalf("setFile(file1): %v", err)
	}
	defer func() { _ = close1() }()
	l.InfoContext(t.Context(), "written to first file")
	sink.flush()

	// Swap to a second log file; closing the first closer afterward must not
	// close the newly active second file.
	file2 := filepath.Join(dir, "second.INFO")
	close2, err := sink.setFile(file2)
	if err != nil {
		t.Fatalf("setFile(file2): %v", err)
	}
	defer func() { _ = close2() }()
	if err := close1(); err != nil {
		t.Fatalf("close1 after swap: %v", err)
	}
	l.InfoContext(t.Context(), "written to second file")
	if err := close2(); err != nil {
		t.Fatalf("close2: %v", err)
	}
	// Closing a second time must be idempotent.
	if err := close2(); err != nil {
		t.Fatalf("second close2: %v", err)
	}

	data1, err := os.ReadFile(file1)
	if err != nil {
		t.Fatalf("ReadFile(file1): %v", err)
	}
	for _, want := range []string{"early startup line 1", "early startup line 2", "written to first file"} {
		if !strings.Contains(string(data1), want) {
			t.Errorf("file1 missing %q:\n%s", want, data1)
		}
	}
	if strings.Contains(string(data1), "written to second file") {
		t.Errorf("file1 unexpectedly contained second file line:\n%s", data1)
	}

	data2, err := os.ReadFile(file2)
	if err != nil {
		t.Fatalf("ReadFile(file2): %v", err)
	}
	if !strings.Contains(string(data2), "written to second file") {
		t.Errorf("file2 missing expected line:\n%s", data2)
	}
	if strings.Contains(string(data2), "early startup line 1") {
		t.Errorf("file2 unexpectedly contained already-drained startup line:\n%s", data2)
	}
}

func TestLocalSinkNoPendingAfterClose(t *testing.T) {
	resetGlobals(t)
	dir := t.TempDir()
	var stderr syncBuffer
	sink := newLocalSink(&stderr)
	t.Cleanup(func() { _ = sink.stop() })

	l := slog.New(&Handler{sink: sink})
	ctx := t.Context()

	// Early logs before the first file open still drain into file1.
	l.InfoContext(ctx, "early before file1")
	file1 := filepath.Join(dir, "file1.INFO")
	close1, err := sink.setFile(file1)
	if err != nil {
		t.Fatalf("setFile(file1): %v", err)
	}
	defer func() { _ = close1() }()
	if err := close1(); err != nil {
		t.Fatalf("close1: %v", err)
	}

	// Logs emitted after close1 must not accumulate into pending or leak into file2.
	l.InfoContext(ctx, "leaked after close1")
	sink.flush()

	file2 := filepath.Join(dir, "file2.INFO")
	close2, err := sink.setFile(file2)
	if err != nil {
		t.Fatalf("setFile(file2): %v", err)
	}
	defer func() { _ = close2() }()
	l.InfoContext(ctx, "in file2")
	if err := sink.closeFile(); err != nil {
		t.Fatalf("sink.closeFile: %v", err)
	}

	// Logs emitted after sink.closeFile() must also not leak into file3.
	l.InfoContext(ctx, "leaked after closeFile")
	sink.flush()

	file3 := filepath.Join(dir, "file3.INFO")
	close3, err := sink.setFile(file3)
	if err != nil {
		t.Fatalf("setFile(file3): %v", err)
	}
	defer func() { _ = close3() }()
	l.InfoContext(ctx, "in file3")
	if err := close3(); err != nil {
		t.Fatalf("close3: %v", err)
	}

	data1, err := os.ReadFile(file1)
	if err != nil {
		t.Fatalf("ReadFile(file1): %v", err)
	}
	if !strings.Contains(string(data1), "early before file1") {
		t.Errorf("file1 missing startup line:\n%s", data1)
	}
	data2, err := os.ReadFile(file2)
	if err != nil {
		t.Fatalf("ReadFile(file2): %v", err)
	}
	if !strings.Contains(string(data2), "in file2") {
		t.Errorf("file2 missing expected line:\n%s", data2)
	}
	if strings.Contains(string(data2), "leaked after close1") {
		t.Errorf("file2 unexpectedly contained post-close log:\n%s", data2)
	}
	data3, err := os.ReadFile(file3)
	if err != nil {
		t.Fatalf("ReadFile(file3): %v", err)
	}
	if !strings.Contains(string(data3), "in file3") {
		t.Errorf("file3 missing expected line:\n%s", data3)
	}
	if strings.Contains(string(data3), "leaked after closeFile") {
		t.Errorf("file3 unexpectedly contained post-closeFile log:\n%s", data3)
	}
}

func TestTrailingNewlineTrimmedBeforeAttrs(t *testing.T) {
	ts := time.Date(2026, 12, 8, 9, 5, 3, 0, time.UTC)
	src := cachedSource{short: "local_test.go:1"}

	for _, msg := range []string{"hello\n", "hello\r\n", "hello\n\n"} {
		r := slog.NewRecord(ts, LevelInfo, msg, 0)
		r.Add("k", "v")

		recLine := string(appendRecordLine(nil, r, src, "step-1", []slog.Attr{slog.String("pre", "1")}, ""))
		if strings.Count(recLine, "\n") != 1 || !strings.HasSuffix(recLine, "] step-1 hello pre=1 k=v\n") {
			t.Errorf("appendRecordLine(%q) = %q, want single line ending in %q", msg, recLine, "] step-1 hello pre=1 k=v\n")
		}

		plainLine := string(appendPlainLine(nil, msg, []slog.Attr{slog.String("pre", "1")}, "", r))
		if plainLine != "hello pre=1 k=v\n" {
			t.Errorf("appendPlainLine(%q) = %q, want %q", msg, plainLine, "hello pre=1 k=v\n")
		}
	}
}

func TestSetLocalLogFileFlushClose(t *testing.T) {
	resetGlobals(t)
	logFile := filepath.Join(t.TempDir(), "siso.INFO")
	closeFile, err := SetLocalLogFile(logFile)
	if err != nil {
		t.Fatalf("SetLocalLogFile: %v", err)
	}
	defer func() { _ = closeFile() }()

	l := slog.New(NewHandler())
	l.InfoContext(t.Context(), "before flush")
	Flush()

	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("ReadFile after Flush: %v", err)
	}
	if !strings.Contains(string(data), "before flush") {
		t.Errorf("siso.INFO missing flushed line:\n%s", data)
	}

	l.InfoContext(t.Context(), "before close")
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	data, err = os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("ReadFile after Close: %v", err)
	}
	if !strings.Contains(string(data), "before close") {
		t.Errorf("siso.INFO missing pre-close line:\n%s", data)
	}
}

func TestLocalSinkConcurrent(t *testing.T) {
	resetGlobals(t)
	logFile := filepath.Join(t.TempDir(), "concurrent.INFO")
	closeFile, err := SetLocalLogFile(logFile)
	if err != nil {
		t.Fatalf("SetLocalLogFile: %v", err)
	}
	defer func() { _ = closeFile() }()

	ctx := t.Context()
	l := slog.New(NewHandler())
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Go(func() {
			for i := range 200 {
				l.InfoContext(ctx, "concurrent event", "g", g, "i", i)
			}
		})
	}
	wg.Wait()

	if err := closeFile(); err != nil {
		t.Fatalf("closeFile: %v", err)
	}
	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) < 3200 {
		t.Fatalf("got %d lines, want >= 3200", len(lines))
	}
}

func TestStderrRoutingFlags(t *testing.T) {
	resetGlobals(t)
	var stderr syncBuffer
	sink := newLocalSink(&stderr)
	t.Cleanup(func() { _ = sink.stop() })

	logFile := filepath.Join(t.TempDir(), "stderr.INFO")
	closeFile, err := sink.setFile(logFile)
	if err != nil {
		t.Fatalf("setFile: %v", err)
	}
	defer func() { _ = closeFile() }()

	l := slog.New(&Handler{sink: sink})
	ctx := t.Context()

	// Default stderrthreshold is FATAL: info goes only to file.
	l.InfoContext(ctx, "file only")
	sink.flush()
	if strings.Contains(stderr.String(), "file only") {
		t.Errorf("stderr unexpectedly received info line: %q", stderr.String())
	}

	// Lowering stderrthreshold to WARN echoes warnings to stderr as well as file.
	stderrThreshold.Store(int32(LevelWarn))
	l.WarnContext(ctx, "warn echoed")
	sink.flush()
	if !strings.Contains(stderr.String(), "warn echoed") {
		t.Errorf("stderr missing warn line: %q", stderr.String())
	}

	// Setting logtostderr sends info to stderr and skips the file.
	stderrThreshold.Store(int32(LevelFatal))
	SetLogToStderr(true)
	l.InfoContext(ctx, "stderr only")
	sink.flush()
	if !strings.Contains(stderr.String(), "stderr only") {
		t.Errorf("stderr missing logtostderr line: %q", stderr.String())
	}

	// Setting alsologtostderr writes to both file and stderr.
	SetLogToStderr(false)
	alsoLogToStderr.Store(true)
	l.InfoContext(ctx, "both destinations")
	sink.flush()
	if !strings.Contains(stderr.String(), "both destinations") {
		t.Errorf("stderr missing alsologtostderr line: %q", stderr.String())
	}

	if err := closeFile(); err != nil {
		t.Fatalf("closeFile: %v", err)
	}
	fileData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	fileText := string(fileData)
	for _, want := range []string{"file only", "warn echoed", "both destinations"} {
		if !strings.Contains(fileText, want) {
			t.Errorf("log file missing %q:\n%s", want, fileText)
		}
	}
	if strings.Contains(fileText, "stderr only") {
		t.Errorf("log file unexpectedly received logtostderr line:\n%s", fileText)
	}
}

func TestSourceCache(t *testing.T) {
	pc := callerPC(2)
	if pc == 0 {
		t.Fatal("callerPC(2) returned 0")
	}

	// First call populates the cache; second call hits it and returns identical metadata.
	first := lookupSource(pc)
	second := lookupSource(pc)
	if first.file != "local_test.go" {
		t.Errorf("first.file = %q, want %q", first.file, "local_test.go")
	}
	if first.line <= 0 {
		t.Errorf("first.line = %d, want > 0", first.line)
	}
	if !strings.HasPrefix(first.short, "local_test.go:") {
		t.Errorf("first.short = %q, want prefix local_test.go:", first.short)
	}
	if len(first.jsonLoc) == 0 || !strings.Contains(string(first.jsonLoc), `"file":"local_test.go"`) {
		t.Errorf("first.jsonLoc = %q, want JSON containing local_test.go", string(first.jsonLoc))
	}
	if first.short != second.short || first.file != second.file || first.line != second.line || first.fn != second.fn {
		t.Errorf("cached source mismatch: first=%+v second=%+v", first, second)
	}

	// Zero PC returns unknownSource safely.
	zero := lookupSource(0)
	if zero.short != "?:0" {
		t.Errorf("lookupSource(0).short = %q, want ?:0", zero.short)
	}
}

func TestLevelVAndFlags(t *testing.T) {
	resetGlobals(t)

	// Verify levelV mapping for non-positive and 1..9 values.
	if got := levelV(-1); got != LevelInfo {
		t.Errorf("levelV(-1) = %v, want %v", got, LevelInfo)
	}
	if got := levelV(0); got != LevelInfo {
		t.Errorf("levelV(0) = %v, want %v", got, LevelInfo)
	}
	for n := 1; n <= 9; n++ {
		want := LevelDebug - slog.Level(n-1)
		if got := levelV(n); got != want {
			t.Errorf("levelV(%d) = %v, want %v", n, got, want)
		}
	}

	// Verify parseLevel for valid and invalid inputs, including glog numeric indices.
	parseCases := []struct {
		in   string
		want slog.Level
	}{
		{"debug", LevelDebug},
		{"INFO", LevelInfo},
		{"0", LevelInfo},
		{"warn", LevelWarn},
		{"WARNING", LevelWarn},
		{"1", LevelWarn},
		{"error", LevelError},
		{"2", LevelError},
		{"fatal", LevelFatal},
		{"critical", LevelFatal},
		{"emergency", LevelFatal},
		{"3", LevelFatal},
	}
	for _, tc := range parseCases {
		got, err := parseLevel(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("parseLevel(%q) = (%v, %v), want (%v, nil)", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []string{"invalid", "-1", "4"} {
		if _, err := parseLevel(bad); err == nil {
			t.Errorf("parseLevel(%q) succeeded, want error", bad)
		}
	}

	// Verify RegisterFlags registers all 6 flags and is idempotent on repeat calls.
	var defaultsBuf bytes.Buffer
	fs := flag.NewFlagSet("sisolog-test", flag.ContinueOnError)
	fs.SetOutput(&defaultsBuf)
	RegisterFlags(fs)
	RegisterFlags(fs) // Must not panic on already-registered flags.

	// Verify PrintDefaults displays usage and non-zero defaults for level flags.
	fs.PrintDefaults()
	defaultsText := defaultsBuf.String()
	for _, want := range []string{
		"if non-empty, write log files in this directory",
		"minimum log severity level: debug, info, warn, error, fatal (default info)",
		"logs at or above this threshold go to stderr: debug, info, warn, error, fatal (default FATAL)",
	} {
		if !strings.Contains(defaultsText, want) {
			t.Errorf("PrintDefaults() missing %q:\n%s", want, defaultsText)
		}
	}
	fs.SetOutput(io.Discard)

	if err := fs.Parse([]string{"-log_dir=/tmp/siso-logs", "-v=3", "-logtostderr", "-alsologtostderr=true", "-stderrthreshold=2"}); err != nil {
		t.Fatalf("fs.Parse: %v", err)
	}
	if got := LogDir(); got != "/tmp/siso-logs" {
		t.Errorf("LogDir() after -log_dir=/tmp/siso-logs = %q, want %q", got, "/tmp/siso-logs")
	}
	if got := slog.Level(minLevel.Load()); got != levelV(3) {
		t.Errorf("minLevel after -v=3 = %v, want %v", got, levelV(3))
	}
	if got := verbosity(); got != 3 {
		t.Errorf("verbosity() after -v=3 = %d, want 3", got)
	}
	if !V(1) || !V(3) || V(4) {
		t.Errorf("unexpected V at -v=3: V(1)=%v V(3)=%v V(4)=%v", V(1), V(3), V(4))
	}
	if !LogToStderr() || !alsoLogToStderr.Load() {
		t.Errorf("expected logtostderr and alsologtostderr to be true")
	}
	if got := slog.Level(stderrThreshold.Load()); got != LevelError {
		t.Errorf("stderrThreshold = %v, want %v", got, LevelError)
	}

	// Check PrintDefaults after -v=3 so zero-value verbosityFlag does not
	// skew flag.isZeroValue into printing a spurious "(default 0)".
	var postParseBuf bytes.Buffer
	fs.SetOutput(&postParseBuf)
	fs.PrintDefaults()
	if strings.Contains(postParseBuf.String(), "(default 0)") {
		t.Errorf("PrintDefaults() after -v=3 printed spurious default for -v:\n%s", postParseBuf.String())
	}
	fs.SetOutput(io.Discard)

	// Verify -log_level=warn overrides -v=3 and setVerbosity(0) preserves warn.
	if err := fs.Set("log_level", "warn"); err != nil {
		t.Fatalf("fs.Set(log_level, warn): %v", err)
	}
	if got := slog.Level(minLevel.Load()); got != LevelWarn || verbosity() != 0 || V(1) {
		t.Errorf("after -log_level=warn: level=%v verbosity=%d V(1)=%v", got, verbosity(), V(1))
	}
	setVerbosity(0)
	if got := slog.Level(minLevel.Load()); got != LevelWarn {
		t.Errorf("setVerbosity(0) clobbered LevelWarn to %v", got)
	}
	setVerbosity(2)
	if got := slog.Level(minLevel.Load()); got != levelV(2) {
		t.Errorf("setVerbosity(2) = %v, want %v", got, levelV(2))
	}
	setVerbosity(0)
	if got := slog.Level(minLevel.Load()); got != LevelInfo {
		t.Errorf("setVerbosity(0) after verbose = %v, want %v", got, LevelInfo)
	}

	// Verify extreme verbosity values saturate at math.MinInt32 without overflowing int32.
	for _, huge := range []int{maxVerbosity, math.MaxInt32, math.MaxInt} {
		if got := levelV(huge); got != slog.Level(math.MinInt32) {
			t.Errorf("levelV(%d) = %v, want %v", huge, got, slog.Level(math.MinInt32))
		}
		setVerbosity(huge)
		if got := slog.Level(minLevel.Load()); got != slog.Level(math.MinInt32) {
			t.Errorf("minLevel after setVerbosity(%d) = %v, want %v", huge, got, slog.Level(math.MinInt32))
		}
		if !V(1) || !V(1000) || !V(huge) {
			t.Errorf("expected V(1), V(1000), and V(%d) to be true after setVerbosity(%d)", huge, huge)
		}
		if got := verbosity(); got != maxVerbosity {
			t.Errorf("verbosity() after setVerbosity(%d) = %d, want %d", huge, got, maxVerbosity)
		}
	}
	setVerbosity(math.MinInt)
	if got := slog.Level(minLevel.Load()); got != LevelInfo {
		t.Errorf("minLevel after setVerbosity(MinInt) = %v, want %v", got, LevelInfo)
	}
}

// mockGlogSeverityFlag emulates github.com/golang/glog v1.2.5's severityFlag,
// whose String() always returns a numeric severity index ("0"-"3") even when
// configured with a symbolic name like "WARNING" or "ERROR".
type mockGlogSeverityFlag int32

// String returns the numeric severity index matching glog's severityFlag.
func (f *mockGlogSeverityFlag) String() string {
	return strconv.FormatInt(int64(*f), 10)
}

// Set parses symbolic or numeric glog severities into f.
func (f *mockGlogSeverityFlag) Set(s string) error {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "INFO", "0":
		*f = 0
	case "WARNING", "1":
		*f = 1
	case "ERROR", "2":
		*f = 2
	case "FATAL", "3":
		*f = 3
	default:
		return os.ErrInvalid
	}
	return nil
}

// TestSyncGlogFlags verifies that explicitly set glog-owned flags are mirrored
// into sisolog without letting glog's defaults clobber sisolog's defaults.
func TestSyncGlogFlags(t *testing.T) {
	resetGlobals(t)

	// Simulate glog registering flags with its own defaults before sisolog.
	newMockGlogFlagSet := func() *flag.FlagSet {
		fs := flag.NewFlagSet("mock-glog", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		fs.String("log_dir", "", "glog log_dir")
		fs.Int("v", 0, "glog verbosity")
		fs.Bool("logtostderr", false, "glog logtostderr")
		fs.Bool("alsologtostderr", false, "glog alsologtostderr")
		sev := mockGlogSeverityFlag(2) // glog default: ERROR ("2")
		fs.Var(&sev, "stderrthreshold", "glog stderrthreshold")
		RegisterFlags(fs)
		return fs
	}

	// Unset glog flags must leave sisolog's defaults (including FATAL stderrthreshold) intact.
	fs := newMockGlogFlagSet()
	if err := fs.Parse(nil); err != nil {
		t.Fatalf("fs.Parse(nil): %v", err)
	}
	syncGlogFlagsFrom(fs)
	if got := slog.Level(minLevel.Load()); got != LevelInfo {
		t.Errorf("minLevel with no flags = %v, want %v", got, LevelInfo)
	}
	if got := slog.Level(stderrThreshold.Load()); got != LevelFatal {
		t.Errorf("stderrThreshold with no flags = %v, want %v", got, LevelFatal)
	}
	if LogToStderr() || alsoLogToStderr.Load() {
		t.Error("expected logtostderr and alsologtostderr to remain false")
	}
	if got := LogDir(); got != "" {
		t.Errorf("LogDir with no flags = %q, want empty", got)
	}
	if got := fs.Lookup("stderrthreshold").Value.String(); got != "3" {
		t.Errorf("glog stderrthreshold with no flags = %q, want \"3\" (FATAL)", got)
	}

	// Explicitly set glog flags must propagate into sisolog, including numeric
	// severityFlag.String() output for symbolic -stderrthreshold=WARNING.
	// glog's own -log_dir must be cleared so remaining glog callers do not
	// unlink sisolog's siso.INFO, and re-syncing must preserve sisolog.LogDir().
	fs = newMockGlogFlagSet()
	if err := fs.Parse([]string{"-log_dir=/tmp/glog-dir", "-v=2", "-logtostderr", "-alsologtostderr", "-stderrthreshold=WARNING"}); err != nil {
		t.Fatalf("fs.Parse: %v", err)
	}
	syncGlogFlagsFrom(fs)
	if got := LogDir(); got != "/tmp/glog-dir" {
		t.Errorf("LogDir after -log_dir = %q, want %q", got, "/tmp/glog-dir")
	}
	if got := fs.Lookup("log_dir").Value.String(); got != "" {
		t.Errorf("glog log_dir after sync = %q, want empty", got)
	}
	syncGlogFlagsFrom(fs)
	if got := LogDir(); got != "/tmp/glog-dir" {
		t.Errorf("LogDir after repeated sync = %q, want %q", got, "/tmp/glog-dir")
	}
	if got := fs.Lookup("stderrthreshold").Value.String(); got != "1" {
		t.Errorf("glog stderrthreshold after explicit WARNING = %q, want \"1\"", got)
	}
	if got := slog.Level(minLevel.Load()); got != levelV(2) {
		t.Errorf("minLevel after -v=2 = %v, want %v", got, levelV(2))
	}
	if !LogToStderr() || !alsoLogToStderr.Load() {
		t.Error("expected logtostderr and alsologtostderr to be true after sync")
	}
	if got := slog.Level(stderrThreshold.Load()); got != LevelWarn {
		t.Errorf("stderrThreshold = %v, want %v", got, LevelWarn)
	}

	// Numeric -stderrthreshold=2 must also sync cleanly to LevelError.
	fs = newMockGlogFlagSet()
	if err := fs.Parse([]string{"-stderrthreshold=2"}); err != nil {
		t.Fatalf("fs.Parse(-stderrthreshold=2): %v", err)
	}
	syncGlogFlagsFrom(fs)
	if got := slog.Level(stderrThreshold.Load()); got != LevelError {
		t.Errorf("stderrThreshold after -stderrthreshold=2 = %v, want %v", got, LevelError)
	}

	// Explicit -log_level must take precedence over glog's -v during sync.
	minLevel.Store(int32(LevelInfo))
	fs = newMockGlogFlagSet()
	if err := fs.Parse([]string{"-v=3", "-log_level=error"}); err != nil {
		t.Fatalf("fs.Parse: %v", err)
	}
	syncGlogFlagsFrom(fs)
	if got := slog.Level(minLevel.Load()); got != LevelError {
		t.Errorf("minLevel with -v=3 -log_level=error = %v, want %v", got, LevelError)
	}
}

func BenchmarkDisabled(b *testing.B) {
	orig := minLevel.Load()
	minLevel.Store(int32(LevelInfo))
	defer minLevel.Store(orig)

	ctx := b.Context()
	l := slog.New(NewHandler())
	b.ReportAllocs()
	for b.Loop() {
		l.DebugContext(ctx, "step trace", "output", "obj/foo.o", "ms", 42)
	}
}

func BenchmarkEnabledLocalAsync(b *testing.B) {
	orig := minLevel.Load()
	origToStderr := LogToStderr()
	origAlso := alsoLogToStderr.Load()
	origThresh := stderrThreshold.Load()
	minLevel.Store(int32(LevelInfo))
	SetLogToStderr(false)
	alsoLogToStderr.Store(false)
	stderrThreshold.Store(int32(LevelFatal))
	defer func() {
		minLevel.Store(orig)
		SetLogToStderr(origToStderr)
		alsoLogToStderr.Store(origAlso)
		stderrThreshold.Store(origThresh)
	}()

	sink := newLocalSink(io.Discard)
	closeFile, err := sink.setFile(os.DevNull)
	if err != nil {
		b.Fatalf("setFile(%s): %v", os.DevNull, err)
	}
	defer func() {
		_ = closeFile()
		_ = sink.stop()
	}()

	ctx := WithStep(b.Context(), "step-12345", "", "")
	l := slog.New(&Handler{sink: sink})
	b.ReportAllocs()
	for b.Loop() {
		l.InfoContext(ctx, "done err=<nil>")
	}
	b.StopTimer()
	sink.flush()
}

func BenchmarkEnabledLocalWithAttrs(b *testing.B) {
	orig := minLevel.Load()
	origToStderr := LogToStderr()
	origAlso := alsoLogToStderr.Load()
	origThresh := stderrThreshold.Load()
	minLevel.Store(int32(LevelInfo))
	SetLogToStderr(false)
	alsoLogToStderr.Store(false)
	stderrThreshold.Store(int32(LevelFatal))
	defer func() {
		minLevel.Store(orig)
		SetLogToStderr(origToStderr)
		alsoLogToStderr.Store(origAlso)
		stderrThreshold.Store(origThresh)
	}()

	sink := newLocalSink(io.Discard)
	closeFile, err := sink.setFile(os.DevNull)
	if err != nil {
		b.Fatalf("setFile(%s): %v", os.DevNull, err)
	}
	defer func() {
		_ = closeFile()
		_ = sink.stop()
	}()

	ctx := WithStep(b.Context(), "step-12345", "", "")
	l := slog.New(&Handler{sink: sink}).With("component", "builder").WithGroup("step")
	b.ReportAllocs()
	for b.Loop() {
		l.LogAttrs(ctx, LevelInfo, "compiled",
			slog.String("output", "obj/base/logging.o"),
			slog.Int("retries", 0),
			slog.Duration("elapsed", 150*time.Millisecond),
			slog.Any("err", nil),
		)
	}
	b.StopTimer()
	sink.flush()
}

func BenchmarkSourceCacheHit(b *testing.B) {
	pc := callerPC(2)
	_ = lookupSource(pc) // Warm cache.
	b.ReportAllocs()
	for b.Loop() {
		cs := lookupSource(pc)
		if cs.line == 0 {
			b.Fatal("unexpected empty source")
		}
	}
}

// Verify oversized buffers are dropped rather than returned to lineBufPool.
func TestLargeBufferNotPooled(t *testing.T) {
	bp := getLineBuf()
	*bp = make([]byte, 0, maxPooledBufCap+1024)
	*bp = append(*bp, strings.Repeat("x", maxPooledBufCap+10)...)
	putLineBuf(bp)

	// Next borrow from pool should not hand back an oversized buffer.
	next := getLineBuf()
	if cap(*next) > maxPooledBufCap {
		t.Errorf("pool returned oversized buffer cap=%d > %d", cap(*next), maxPooledBufCap)
	}
	putLineBuf(next)
}

// TestLocalSinkAckPoolAndSynctest verifies that synchronous waits on the
// package-level sink use pre-allocated non-bubbled channels safely inside
// testing/synctest without advancing fake time, and fall back to spinAck when
// the pool is exhausted.
func TestLocalSinkAckPoolAndSynctest(t *testing.T) {
	resetGlobals(t)
	logFile := filepath.Join(t.TempDir(), "synctest.INFO")
	closeFile, err := SetLocalLogFile(logFile)
	if err != nil {
		t.Fatalf("SetLocalLogFile: %v", err)
	}
	defer func() { _ = closeFile() }()

	// Calling synchronous ErrorContext and Flush on the package-level sink from
	// inside a synctest bubble must neither panic nor advance fake time.
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		l := slog.New(NewHandler())
		l.ErrorContext(t.Context(), "error inside synctest bubble", "code", 1)
		Flush()
		if now := time.Now(); !now.Equal(start) {
			t.Errorf("synctest fake clock advanced from %v to %v", start, now)
		}
	})

	// Exhaust a sink's ackPool while its writer goroutine is blocked so excess
	// callers deterministically exercise the spinAck fallback path alongside
	// pooled channel waits.
	sink := newLocalSink(io.Discard)
	t.Cleanup(func() { _ = sink.stop() })

	gate := make(chan struct{})
	closeGate := sync.OnceFunc(func() { close(gate) })
	entered := make(chan struct{})
	var wg sync.WaitGroup
	// Register gate-release cleanup after sink.stop() so LIFO cleanup unblocks
	// the writer goroutine before sink.stop() runs even if an assertion fails.
	t.Cleanup(func() {
		closeGate()
		wg.Wait()
	})
	wg.Go(func() {
		_ = sink.do(func(*localSink) error {
			close(entered)
			<-gate
			return nil
		})
	})
	<-entered

	// Drain the remaining pooled channels so the next synchronous call must use spinAck.
	held := make([]cmdAck, 0, ackPoolCap-1)
	for len(sink.ackPool) > 0 {
		ack := sink.acquireAck()
		if ack.ch == nil {
			t.Fatal("expected pooled channel while ackPool was non-empty")
		}
		held = append(held, ack)
	}
	if fallback := sink.acquireAck(); fallback.ch != nil || fallback.spin == nil {
		t.Fatalf("acquireAck on empty pool = %+v, want spinAck fallback", fallback)
	}

	const extraCallers = 8
	for range extraCallers {
		wg.Go(func() {
			sink.flush()
		})
	}
	// Wait until all extra callers have acquired spinAcks and enqueued on sink.ch
	// before unblocking the writer goroutine.
	for len(sink.ch) < extraCallers {
		runtime.Gosched()
	}
	closeGate()
	wg.Wait()
	for _, ack := range held {
		sink.ackPool <- ack.ch
	}

	if got := len(sink.ackPool); got != ackPoolCap {
		t.Errorf("ackPool len after concurrent waits = %d, want %d", got, ackPoolCap)
	}
}

func TestLocalSinkPendingCapAndStopIdempotent(t *testing.T) {
	resetGlobals(t)
	dir := t.TempDir()
	sink := newLocalSink(io.Discard)
	t.Cleanup(func() { _ = sink.stop() })

	l := slog.New(&Handler{sink: sink})
	ctx := t.Context()
	for i := range maxPendingRecords + 20 {
		l.InfoContext(ctx, "startup line", "idx", i)
	}

	logFile := filepath.Join(dir, "capped.INFO")
	closeFile, err := sink.setFile(logFile)
	if err != nil {
		t.Fatalf("setFile: %v", err)
	}
	defer func() { _ = closeFile() }()
	if err := closeFile(); err != nil {
		t.Fatalf("closeFile: %v", err)
	}

	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != maxPendingRecords {
		t.Errorf("drained pending line count = %d, want %d", len(lines), maxPendingRecords)
	}
	if !strings.Contains(lines[0], "idx=0") {
		t.Errorf("first drained line = %q, want idx=0", lines[0])
	}
	if !strings.Contains(lines[len(lines)-1], "idx="+strconv.Itoa(maxPendingRecords-1)) {
		t.Errorf("last drained line = %q, want idx=%d", lines[len(lines)-1], maxPendingRecords-1)
	}

	// stop() must be idempotent and subsequent callers must return without
	// deadlocking or creating/truncating files on disk.
	if err := sink.stop(); err != nil {
		t.Fatalf("first stop: %v", err)
	}
	if err := sink.stop(); err != nil {
		t.Fatalf("second stop: %v", err)
	}
	sink.flush()
	if err := sink.closeFile(); err != nil {
		t.Fatalf("closeFile after stop: %v", err)
	}
	afterStopPath := filepath.Join(dir, "after-stop.INFO")
	if _, err := sink.setFile(afterStopPath); err == nil {
		t.Error("setFile after stop succeeded, want error")
	}
	if _, err := os.Stat(afterStopPath); !os.IsNotExist(err) {
		t.Errorf("setFile after stop created %s on disk (stat err=%v)", afterStopPath, err)
	}
	l.ErrorContext(ctx, "error after stop")
}

func TestLocalSinkReopenSamePathCreateTempAndPostCloseErrorFallback(t *testing.T) {
	resetGlobals(t)
	dir := t.TempDir()
	var stderr syncBuffer
	sink := newLocalSink(&stderr)
	t.Cleanup(func() { _ = sink.stop() })

	l := slog.New(&Handler{sink: sink})
	ctx := t.Context()

	// Reopening the same path while it is still open must flush/close first
	// rather than flushing stale buffered bytes into the truncated file.
	samePath := filepath.Join(dir, "same.INFO")
	closeFirst, err := sink.setFile(samePath)
	if err != nil {
		t.Fatalf("first setFile: %v", err)
	}
	defer func() { _ = closeFirst() }()
	l.InfoContext(ctx, "stale before reopen")
	closeSecond, err := sink.setFile(samePath)
	if err != nil {
		t.Fatalf("second setFile: %v", err)
	}
	defer func() { _ = closeSecond() }()
	l.InfoContext(ctx, "fresh after reopen")
	if err := closeSecond(); err != nil {
		t.Fatalf("closeSecond: %v", err)
	}
	data, err := os.ReadFile(samePath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", samePath, err)
	}
	if bytes.Contains(data, []byte{0}) || strings.Contains(string(data), "stale before reopen") {
		t.Errorf("reopened file contained stale or NUL bytes: %q", data)
	}
	if !strings.Contains(string(data), "fresh after reopen") {
		t.Errorf("reopened file missing fresh line: %q", data)
	}

	// After the local file closes, LevelError falls back to stderr under
	// default stderrthreshold=FATAL rather than being silently dropped.
	l.InfoContext(ctx, "post-close info dropped")
	l.ErrorContext(ctx, "post-close error echoed")
	sink.flush()
	if strings.Contains(stderr.String(), "post-close info dropped") {
		t.Errorf("stderr unexpectedly echoed post-close info:\n%s", stderr.String())
	}
	if !strings.Contains(stderr.String(), "post-close error echoed") {
		t.Errorf("stderr missing post-close error fallback:\n%s", stderr.String())
	}

	// CreateLocalLogFile installs the open temp file handle directly.
	logPath, closeTmp, err := CreateLocalLogFile(dir, "siso_test.*.INFO")
	if err != nil {
		t.Fatalf("CreateLocalLogFile: %v", err)
	}
	defer func() { _ = closeTmp() }()
	slog.New(NewHandler()).InfoContext(ctx, "via create temp file")
	if err := closeTmp(); err != nil {
		t.Fatalf("closeTmp: %v", err)
	}
	tmpData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", logPath, err)
	}
	if !strings.Contains(string(tmpData), "via create temp file") {
		t.Errorf("temp log file missing expected line:\n%s", tmpData)
	}
}

func TestLocalSinkNoFileErrorFallbackAndQuoting(t *testing.T) {
	resetGlobals(t)
	ctx := t.Context()

	// Without opening a local log file, Close() flushes buffered LevelError
	// records to stderr (while dropping buffered LevelInfo), and overflowed
	// LevelError records past maxPendingRecords echo to stderr immediately.
	var stderr syncBuffer
	sink := newLocalSink(&stderr)
	t.Cleanup(func() { _ = sink.stop() })
	l := slog.New(&Handler{sink: sink})

	l.InfoContext(ctx, "buffered info dropped on close")
	l.ErrorContext(ctx, "buffered error flushed on close")
	for i := range maxPendingRecords {
		l.InfoContext(ctx, "fill pending", "i", i)
	}
	l.ErrorContext(ctx, "overflow error immediate")
	sink.flush()
	if !strings.Contains(stderr.String(), "overflow error immediate") {
		t.Errorf("stderr missing overflow error:\n%s", stderr.String())
	}
	if strings.Contains(stderr.String(), "buffered error flushed on close") {
		t.Errorf("stderr echoed buffered error before close:\n%s", stderr.String())
	}
	if err := sink.closeFile(); err != nil {
		t.Fatalf("closeFile: %v", err)
	}
	if !strings.Contains(stderr.String(), "buffered error flushed on close") {
		t.Errorf("stderr missing buffered error after close:\n%s", stderr.String())
	}
	if strings.Contains(stderr.String(), "buffered info dropped on close") {
		t.Errorf("stderr unexpectedly echoed buffered info on close:\n%s", stderr.String())
	}

	// Failed setOpenFile flush must preserve pending startup records for a
	// fallback file open.
	dir := t.TempDir()
	sink2 := newLocalSink(io.Discard)
	t.Cleanup(func() { _ = sink2.stop() })
	l2 := slog.New(&Handler{sink: sink2})
	l2.InfoContext(ctx, "preserved pending line")
	roPath := filepath.Join(dir, "readonly.INFO")
	if err := os.WriteFile(roPath, nil, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	roFile, err := os.Open(roPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := sink2.setOpenFile(roFile); err == nil {
		t.Fatal("setOpenFile on read-only file succeeded, want error")
	}
	fallbackPath := filepath.Join(dir, "fallback.INFO")
	closeFallback, err := sink2.setFile(fallbackPath)
	if err != nil {
		t.Fatalf("fallback setFile: %v", err)
	}
	defer func() { _ = closeFallback() }()
	if err := closeFallback(); err != nil {
		t.Fatalf("closeFallback: %v", err)
	}
	fbData, err := os.ReadFile(fallbackPath)
	if err != nil {
		t.Fatalf("ReadFile(fallback): %v", err)
	}
	if !strings.Contains(string(fbData), "preserved pending line") {
		t.Errorf("fallback file missing preserved pending line:\n%s", fbData)
	}

	// Empty messages omit leading spaces before attributes, keys with spaces
	// or empty names are quoted, non-ASCII whitespace/invalid UTF-8 values are
	// quoted, and KindAny nil formats without extra allocations.
	r := slog.NewRecord(time.Now(), LevelInfo, "\n", 0)
	r.Add(
		slog.String("bad key", "v"),
		slog.String("", "empty-key"),
		slog.String("nbsp", "a\u00a0b"),
		slog.String("badutf8", "a\xffb"),
		slog.Any("err", nil),
	)
	got := string(appendPlainLine(nil, r.Message, nil, "", r))
	want := "\"bad key\"=v \"\"=empty-key nbsp=\"a\\u00a0b\" badutf8=\"a\\xffb\" err=<nil>\n"
	if got != want {
		t.Errorf("appendPlainLine = %q, want %q", got, want)
	}
}
