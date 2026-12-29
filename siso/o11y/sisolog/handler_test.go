// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package sisolog

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/grpclog"

	"go.chromium.org/build/siso/sync/syncbuf"
)

// resolvedValue is a slog.LogValuer used to verify value resolution in tests.
type resolvedValue string

// LogValue returns the resolved slog.Value for v.
func (v resolvedValue) LogValue() slog.Value {
	return slog.StringValue("resolved:" + string(v))
}

// groupValuer is a slog.LogValuer that resolves to a slog.GroupValue.
type groupValuer struct {
	key string
	val string
}

// LogValue returns a slog.GroupValue carrying v's key/value pair.
func (v groupValuer) LogValue() slog.Value {
	return slog.GroupValue(slog.String(v.key, v.val))
}

func TestHandlerAttrsGroupsAndWriter(t *testing.T) {
	resetGlobals(t)
	logFile := filepath.Join(t.TempDir(), "siso.INFO")
	closeFile, err := SetLocalLogFile(logFile)
	if err != nil {
		t.Fatalf("SetLocalLogFile: %v", err)
	}
	defer func() { _ = closeFile() }()

	var writerBuf bytes.Buffer
	ctx := WithStep(t.Context(), "step-7", "0102030405060708090a0b0c0d0e0f10", "0102030405060708")
	ctx = WithWriter(ctx, &writerBuf)

	base := slog.New(NewHandler())
	l := base.With("component", "builder", slog.Attr{}).
		WithGroup("step").
		With("rule", "clang/cxx").
		WithGroup("timing")

	l.InfoContext(ctx, "compiled",
		slog.Int("retries", 2),
		slog.Duration("elapsed", 250*time.Millisecond),
		slog.Any("err", errors.New("minor warning")),
		slog.Any("val", resolvedValue("ok")),
		slog.Group("empty"),
		slog.Group("", slog.Bool("inlined", true)),
	)

	// Empty record under WithGroup must not emit dangling group keys.
	l.InfoContext(ctx, "no record attrs")

	if err := closeFile(); err != nil {
		t.Fatalf("closeFile: %v", err)
	}

	// Verify local siso.INFO contains compact header, stepID, and flattened attrs.
	fileBytes, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	fileText := string(fileBytes)
	wantSubstrings := []string{
		"handler_test.go:",
		"] step-7 compiled component=builder step.rule=clang/cxx step.timing.retries=2 step.timing.elapsed=250ms step.timing.err=\"minor warning\" step.timing.val=resolved:ok step.timing.inlined=true",
		"] step-7 no record attrs component=builder step.rule=clang/cxx\n",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(fileText, want) {
			t.Errorf("siso.INFO missing %q:\n%s", want, fileText)
		}
	}
	if strings.Contains(fileText, "empty=") {
		t.Errorf("siso.INFO unexpectedly emitted empty group:\n%s", fileText)
	}

	// Verify WithWriter received plain output without glog timestamp/file prefix.
	writerLines := strings.Split(strings.TrimSuffix(writerBuf.String(), "\n"), "\n")
	if len(writerLines) != 2 {
		t.Fatalf("WithWriter got %d lines, want 2:\n%s", len(writerLines), writerBuf.String())
	}
	wantPlain0 := `compiled component=builder step.rule=clang/cxx step.timing.retries=2 step.timing.elapsed=250ms step.timing.err="minor warning" step.timing.val=resolved:ok step.timing.inlined=true`
	if writerLines[0] != wantPlain0 {
		t.Errorf("WithWriter line 0 =\n  %q\nwant:\n  %q", writerLines[0], wantPlain0)
	}
	wantPlain1 := `no record attrs component=builder step.rule=clang/cxx`
	if writerLines[1] != wantPlain1 {
		t.Errorf("WithWriter line 1 =\n  %q\nwant:\n  %q", writerLines[1], wantPlain1)
	}
}

func TestWithAttrsClonesCallerSliceUnderGroup(t *testing.T) {
	resetGlobals(t)
	var writerBuf bytes.Buffer
	ctx := WithWriter(t.Context(), &writerBuf)

	callerAttrs := []slog.Attr{slog.String("k", "original")}
	h := NewHandler().WithGroup("grp").WithAttrs(callerAttrs)
	callerAttrs[0] = slog.String("k", "mutated")

	slog.New(h).InfoContext(ctx, "hello")
	if got, want := writerBuf.String(), "hello grp.k=original\n"; got != want {
		t.Errorf("WithWriter = %q, want %q", got, want)
	}
}

func TestInstallDefaultPreservesStdlibLog(t *testing.T) {
	resetGlobals(t)
	origSlog := slog.Default()
	origWriter := log.Writer()
	origFlags := log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(origSlog)
		log.SetOutput(origWriter)
		log.SetFlags(origFlags)
	})

	var stdBuf bytes.Buffer
	wantFlags := log.Ldate | log.Lmicroseconds
	log.SetOutput(&stdBuf)
	log.SetFlags(wantFlags)

	InstallDefault()

	if _, ok := slog.Default().Handler().(*Handler); !ok {
		t.Fatalf("slog.Default().Handler() is %T, want *sisolog.Handler", slog.Default().Handler())
	}
	if log.Writer() != &stdBuf {
		t.Errorf("InstallDefault modified log.Writer()")
	}
	if log.Flags() != wantFlags {
		t.Errorf("InstallDefault modified log.Flags() = %d, want %d", log.Flags(), wantFlags)
	}

	// Verify stdlib log still writes directly to stdBuf, not into sisolog.
	log.Print("stdlib message")
	if !strings.Contains(stdBuf.String(), "stdlib message") {
		t.Errorf("stdlib log output missing expected message: %q", stdBuf.String())
	}
}

func TestFatalAndExitContext(t *testing.T) {
	resetGlobals(t)
	var stderr syncbuf.Buffer
	local.setStderr(&stderr)

	logFile := filepath.Join(t.TempDir(), "fatal.INFO")
	closeFile, err := SetLocalLogFile(logFile)
	if err != nil {
		t.Fatalf("SetLocalLogFile: %v", err)
	}
	defer func() { _ = closeFile() }()

	var exitCodes []int
	exitFunc = func(code int) {
		exitCodes = append(exitCodes, code)
	}

	ctx := WithStep(t.Context(), "step-crash", "", "")

	// FatalContext must log, flush, write stack trace once to both siso.INFO
	// and stderr (even when alsoLogToStderr is set), and exit(2).
	alsoLogToStderr.Store(true)
	FatalContext(ctx, "fatal failure", "reason", "boom")
	alsoLogToStderr.Store(false)
	if len(exitCodes) != 1 || exitCodes[0] != 2 {
		t.Fatalf("FatalContext exitCodes = %v, want [2]", exitCodes)
	}
	fatalStderr := stderr.String()
	if !strings.Contains(fatalStderr, "fatal failure reason=boom") {
		t.Errorf("FatalContext stderr missing message:\n%s", fatalStderr)
	}
	if !strings.Contains(fatalStderr, "handler_test.go:") {
		t.Errorf("FatalContext stderr missing caller file:line:\n%s", fatalStderr)
	}
	if got := strings.Count(fatalStderr, "runtime/debug.Stack()"); got != 1 {
		t.Errorf("FatalContext stderr stack trace count = %d, want 1:\n%s", got, fatalStderr)
	}

	// ExitContext must log, flush, NOT write a stack trace to stderr, and exit(1).
	stderr.Reset()
	ExitContext(ctx, "clean exit failure", "code", 1)
	if len(exitCodes) != 2 || exitCodes[1] != 1 {
		t.Fatalf("ExitContext exitCodes = %v, want [2 1]", exitCodes)
	}
	exitStderr := stderr.String()
	if !strings.Contains(exitStderr, "clean exit failure code=1") {
		t.Errorf("ExitContext stderr missing message:\n%s", exitStderr)
	}
	if strings.Contains(exitStderr, "goroutine ") {
		t.Errorf("ExitContext stderr unexpectedly contained stack trace:\n%s", exitStderr)
	}

	// Both records must already be flushed to disk without calling closeFile first.
	fileBytes, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	fileText := string(fileBytes)
	for _, want := range []string{
		"step-crash fatal failure reason=boom",
		"goroutine ",
		"step-crash clean exit failure code=1",
	} {
		if !strings.Contains(fileText, want) {
			t.Errorf("siso.INFO missing flushed terminal log %q:\n%s", want, fileText)
		}
	}
	if got := strings.Count(fileText, "runtime/debug.Stack()"); got != 1 {
		t.Errorf("siso.INFO stack trace count = %d, want 1:\n%s", got, fileText)
	}
}

func TestHandlerGroupValuerEmptyAttrsAndConcurrentBranching(t *testing.T) {
	resetGlobals(t)
	var writerBuf syncbuf.Buffer
	ctx := WithWriter(t.Context(), &writerBuf)

	parent := slog.New(NewHandler()).With("root", "yes").WithGroup("outer")
	// Empty attrs under WithGroup and keyed vs inline GroupValue LogValuers.
	parent.With(slog.Attr{}).InfoContext(ctx, "valuers",
		slog.Any("keyed", groupValuer{key: "a", val: "1"}),
		slog.Any("", groupValuer{key: "inlined", val: "2"}),
	)
	got := writerBuf.String()
	for _, want := range []string{"root=yes", "outer.keyed.a=1", "outer.inlined=2"} {
		if !strings.Contains(got, want) {
			t.Errorf("writer output missing %q:\n%s", want, got)
		}
	}

	// Concurrent branching via WithAttrs/WithGroup from a shared parent must not race.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			branch := parent.With("worker", i).WithGroup(fmt.Sprintf("g%d", i))
			for j := range 10 {
				branch.InfoContext(ctx, "branch", "iter", j)
			}
		})
	}
	wg.Wait()
}

func TestSwitchableGRPCLogger(t *testing.T) {
	resetGlobals(t)
	origSlog := slog.Default()
	origLogWriter := log.Writer()
	origLogFlags := log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(origSlog)
		log.SetOutput(origLogWriter)
		log.SetFlags(origLogFlags)
	})

	logFile := filepath.Join(t.TempDir(), "grpc.INFO")
	closeFile, err := SetLocalLogFile(logFile)
	if err != nil {
		t.Fatalf("SetLocalLogFile: %v", err)
	}
	defer func() { _ = closeFile() }()

	InstallDefault()
	var stderr syncbuf.Buffer
	local.setStderr(&stderr)
	var exitCount int
	exitFunc = func(int) { exitCount++ }

	// Without an attached RemoteLogger, logs delegate to the fallback gRPC
	// logger rather than flooding siso.INFO.
	t.Setenv("GRPC_GO_LOG_SEVERITY_LEVEL", "")
	var fbInfo, fbWarn, fbErr syncbuf.Buffer
	fb := grpclog.NewLoggerV2WithVerbosity(&fbInfo, &fbWarn, &fbErr, 1)
	gl := newSwitchableGRPCLogger(fb)
	var _ grpclog.LoggerV2 = gl

	if !gl.V(1) || gl.V(2) {
		t.Errorf("fallback V: V(1)=%v V(2)=%v, want true/false", gl.V(1), gl.V(2))
	}
	gl.Info("fallback info")
	gl.Warning("fallback warn")
	gl.Error("fallback err")
	if !strings.Contains(fbInfo.String(), "fallback info") || !strings.Contains(fbErr.String(), "fallback err") {
		t.Errorf("fallback buffers missed messages: info=%q err=%q", fbInfo.String(), fbErr.String())
	}

	// Attaching a RemoteLogger routes gRPC logs and V() through sisolog.
	// By default at -log_level=info, gRPC Info logs are suppressed while
	// Warning+ continue to flow through sisolog.
	noopRemote := &RemoteLogger{}
	gl.SetRemote(noopRemote)

	setVerbosity(0)
	if gl.V(1) {
		t.Error("gl.V(1) = true at verbosity 0, want false")
	}
	gl.Info("grpc info suppressed")
	gl.Infoln("grpc infoln suppressed")
	gl.Infof("grpc infof suppressed %d", 0)
	gl.Warning("grpc warn at info")
	gl.Error("grpc err at info")

	// Explicit GRPC_GO_LOG_SEVERITY_LEVEL=info re-enables gRPC Info at default
	// -log_level=info.
	t.Setenv("GRPC_GO_LOG_SEVERITY_LEVEL", "info")
	glEnvInfo := newSwitchableGRPCLogger(fb)
	glEnvInfo.SetRemote(noopRemote)
	glEnvInfo.Infof("grpc info via env")

	// Enabling debug verbosity emits gRPC Info logs at DEBUG level.
	setVerbosity(2)
	if !gl.V(2) || gl.V(3) {
		t.Errorf("unexpected V at verbosity 2: V(2)=%v V(3)=%v", gl.V(2), gl.V(3))
	}

	gl.Info("grpc info")
	gl.Infoln("grpc infoln")
	_, _, wantLine, _ := runtime.Caller(0)
	gl.Infof("grpc infof %d", 1) // Must be immediately after runtime.Caller(0).
	gl.Warning("grpc warn")
	gl.Warningln("grpc warnln")
	gl.Warningf("grpc warnf %d", 2)
	gl.Error("grpc err")
	gl.Errorln("grpc errln")
	gl.Errorf("grpc errf %d", 3)
	gl.Fatalf("grpc fatal %d", 4)
	if exitCount != 1 {
		t.Errorf("Fatalf exitCount = %d, want 1", exitCount)
	}

	// Switching remote atomically concurrently with logging is race-free.
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 50 {
			gl.Infof("concurrent %d", 1)
			gl.Warningf("concurrent %d", 2)
		}
	})
	wg.Go(func() {
		for range 50 {
			gl.SetRemote(noopRemote)
			gl.SetRemote(nil)
		}
	})
	wg.Wait()

	if err := closeFile(); err != nil {
		t.Fatalf("closeFile: %v", err)
	}
	fileBytes, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	fileText := string(fileBytes)
	for _, unwanted := range []string{
		"fallback info",
		"fallback err",
		"grpc info suppressed",
		"grpc infoln suppressed",
		"grpc infof suppressed",
	} {
		if strings.Contains(fileText, unwanted) {
			t.Errorf("siso.INFO unexpectedly received %q:\n%s", unwanted, fileText)
		}
	}
	wantCallerSite := fmt.Sprintf("handler_test.go:%d] grpc infof 1", wantLine+1)
	for _, want := range []string{
		"handler_test.go:",
		wantCallerSite,
		"grpc warn at info",
		"grpc err at info",
		"grpc info via env",
		"grpc info",
		"grpc infoln",
		"grpc infof 1",
		"grpc warn",
		"grpc warnln",
		"grpc warnf 2",
		"grpc err",
		"grpc errln",
		"grpc errf 3",
		"grpc fatal 4",
	} {
		if !strings.Contains(fileText, want) {
			t.Errorf("siso.INFO missing %q:\n%s", want, fileText)
		}
	}
	for line := range strings.SplitSeq(fileText, "\n") {
		if strings.Contains(line, "grpc infof 1") && !strings.HasPrefix(line, "D") {
			t.Errorf("debug-gated grpc info line = %q, want D prefix", line)
		}
		if strings.Contains(line, "grpc info via env") && !strings.HasPrefix(line, "I") {
			t.Errorf("env-enabled grpc info line = %q, want I prefix", line)
		}
	}
}

func TestFatalAndExitNoFileErrorFallback(t *testing.T) {
	resetGlobals(t)
	var stderr syncbuf.Buffer
	sink := newLocalSink(&stderr)
	t.Cleanup(func() { _ = sink.stop() })

	var exitCodes []int
	exitFunc = func(code int) {
		exitCodes = append(exitCodes, code)
	}

	h := &Handler{sink: sink}
	l := slog.New(h)
	ctx := t.Context()

	// Buffer Info and Error records with no local log file opened, then emit
	// a fatal record; Error must appear once before the fatal line, Info must
	// be dropped, and closeFile must not duplicate it.
	l.InfoContext(ctx, "buffered info before fatal")
	l.ErrorContext(ctx, "buffered error before fatal")
	l.Log(ctx, levelFatal, "fatal without file")
	if len(exitCodes) != 1 || exitCodes[0] != 2 {
		t.Fatalf("fatal exitCodes = %v, want [2]", exitCodes)
	}
	gotFatal := stderr.String()
	if strings.Contains(gotFatal, "buffered info before fatal") {
		t.Errorf("stderr unexpectedly echoed buffered info:\n%s", gotFatal)
	}
	if got := strings.Count(gotFatal, "buffered error before fatal"); got != 1 {
		t.Errorf("buffered error count = %d, want 1:\n%s", got, gotFatal)
	}
	if got := strings.Count(gotFatal, "fatal without file"); got != 1 {
		t.Errorf("fatal line count = %d, want 1:\n%s", got, gotFatal)
	}
	if errIdx, fatalIdx := strings.Index(gotFatal, "buffered error before fatal"), strings.Index(gotFatal, "fatal without file"); errIdx >= fatalIdx {
		t.Errorf("expected buffered error before fatal line (errIdx=%d fatalIdx=%d):\n%s", errIdx, fatalIdx, gotFatal)
	}

	// Repeat for ExitContext-level record and verify closeFile does not replay it.
	stderr.Reset()
	l.InfoContext(ctx, "buffered info before exit")
	l.ErrorContext(ctx, "buffered error before exit")
	l.Log(ctx, levelExit, "exit without file")
	if err := sink.closeFile(); err != nil {
		t.Fatalf("closeFile: %v", err)
	}
	if len(exitCodes) != 2 || exitCodes[1] != 1 {
		t.Fatalf("exit exitCodes = %v, want [2 1]", exitCodes)
	}
	gotExit := stderr.String()
	if strings.Contains(gotExit, "buffered info before exit") || strings.Contains(gotExit, "buffered error before fatal") {
		t.Errorf("stderr unexpectedly contained dropped/replayed line:\n%s", gotExit)
	}
	if got := strings.Count(gotExit, "buffered error before exit"); got != 1 {
		t.Errorf("buffered exit error count = %d, want 1:\n%s", got, gotExit)
	}
	if got := strings.Count(gotExit, "exit without file"); got != 1 {
		t.Errorf("exit line count = %d, want 1:\n%s", got, gotExit)
	}
}

func TestNewDefaultGRPCLoggerSeverity(t *testing.T) {
	cases := []struct {
		level    string
		wantInfo int
		wantWarn int
		wantErr  int
	}{
		{"", 0, 0, 1},
		{"error", 0, 0, 1},
		{"ERROR", 0, 0, 1},
		{"warning", 0, 1, 1},
		{"WARNING", 0, 1, 1},
		{"info", 1, 1, 1},
		{"INFO", 1, 1, 1},
		{"none", 0, 0, 0},
		{"fatal", 0, 0, 0},
	}
	for _, tc := range cases {
		t.Run("level="+tc.level, func(t *testing.T) {
			t.Setenv("GRPC_GO_LOG_SEVERITY_LEVEL", tc.level)
			t.Setenv("GRPC_GO_LOG_VERBOSITY_LEVEL", "0")
			var buf bytes.Buffer
			gl := newDefaultGRPCLoggerWithWriter(&buf)
			gl.Info("grpc-msg-info")
			gl.Warning("grpc-msg-warn")
			gl.Error("grpc-msg-err")
			got := buf.String()
			if c := strings.Count(got, "grpc-msg-info"); c != tc.wantInfo {
				t.Errorf("info count = %d, want %d:\n%s", c, tc.wantInfo, got)
			}
			if c := strings.Count(got, "grpc-msg-warn"); c != tc.wantWarn {
				t.Errorf("warn count = %d, want %d:\n%s", c, tc.wantWarn, got)
			}
			if c := strings.Count(got, "grpc-msg-err"); c != tc.wantErr {
				t.Errorf("err count = %d, want %d:\n%s", c, tc.wantErr, got)
			}
		})
	}
}

func TestLogPanicContext(t *testing.T) {
	resetGlobals(t)
	origSlog := slog.Default()
	origLogWriter := log.Writer()
	origLogFlags := log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(origSlog)
		log.SetOutput(origLogWriter)
		log.SetFlags(origLogFlags)
	})

	var exitCount int
	exitFunc = func(int) { exitCount++ }

	// Without an open local log file, LogPanicContext writes nothing to stderr
	// and does not buffer into s.pending even under -logtostderr,
	// -alsologtostderr, -stderrthreshold=error, and -log_level=fatal.
	var noFileStderr syncbuf.Buffer
	noFileSink := newLocalSink(&noFileStderr)
	t.Cleanup(func() { _ = noFileSink.stop() })
	slog.SetDefault(slog.New(&Handler{sink: noFileSink}))

	minLevel.Store(int32(levelFatal))
	stderrThreshold.Store(int32(levelError))
	alsoLogToStderr.Store(true)
	SetLogToStderr(true)
	LogPanicContext(t.Context(), "panic without file", "panic", "boom")
	noFileSink.flushForExit()
	laterPath := filepath.Join(t.TempDir(), "later.INFO")
	closeLater, err := noFileSink.setFile(laterPath)
	if err != nil {
		t.Fatalf("setFile: %v", err)
	}
	if err := closeLater(); err != nil {
		t.Fatalf("closeLater: %v", err)
	}
	if got := noFileStderr.String(); got != "" {
		t.Errorf("no-file stderr unexpectedly received output:\n%s", got)
	}
	laterData, err := os.ReadFile(laterPath)
	if err != nil {
		t.Fatalf("ReadFile(later): %v", err)
	}
	if strings.Contains(string(laterData), "panic without file") {
		t.Errorf("later log file unexpectedly received unbuffered panic:\n%s", laterData)
	}

	// With an open local log file, LogPanicContext bypasses -log_level=fatal,
	// flushes synchronously to the file, captures the caller line, does not
	// write to stderr, and does not terminate the process.
	var stderr syncbuf.Buffer
	sink := newLocalSink(&stderr)
	t.Cleanup(func() { _ = sink.stop() })
	slog.SetDefault(slog.New(&Handler{sink: sink}))
	logPath := filepath.Join(t.TempDir(), "panic.INFO")
	closeFile, err := sink.setFile(logPath)
	if err != nil {
		t.Fatalf("setFile: %v", err)
	}
	defer func() { _ = closeFile() }()

	SetLogToStderr(false)
	_, _, callLine, _ := runtime.Caller(0)
	LogPanicContext(t.Context(), "panic with file", "panic", "kaboom") // Must stay right after runtime.Caller(0).
	if exitCount != 0 {
		t.Errorf("LogPanicContext called exitFunc %d times, want 0", exitCount)
	}
	if got := stderr.String(); got != "" {
		t.Errorf("stderr unexpectedly received panic output:\n%s", got)
	}
	fileData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile(panic): %v", err)
	}
	wantSite := fmt.Sprintf("handler_test.go:%d] panic with file panic=kaboom", callLine+1)
	if !strings.Contains(string(fileData), wantSite) {
		t.Errorf("panic.INFO missing %q:\n%s", wantSite, fileData)
	}
}
