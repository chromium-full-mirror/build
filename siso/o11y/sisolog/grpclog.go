// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package sisolog

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/grpclog"
)

var (
	defaultGRPCOnce   sync.Once
	defaultGRPCLogger *SwitchableGRPCLogger
)

// SwitchableGRPCLogger implements grpclog.LoggerV2 on top of sisolog.
// When no RemoteLogger is attached, it delegates to a fallback LoggerV2
// matching gRPC's default environment-configured stderr logger so non-cloud
// runs do not flood siso.INFO or drop gRPC errors. When a RemoteLogger is
// attached via SetRemote, logs route through sisolog with that RemoteLogger
// (mapping gRPC Info logs to slog.LevelDebug by default unless
// GRPC_GO_LOG_SEVERITY_LEVEL=info is set, while keeping Warning+ at Warn+
// so Cloud Logging metrics stay intact).
type SwitchableGRPCLogger struct {
	remote     atomic.Pointer[RemoteLogger]
	fallback   grpclog.LoggerV2
	remoteInfo bool
}

// Compile-time check that SwitchableGRPCLogger satisfies grpclog.LoggerV2.
var _ grpclog.LoggerV2 = (*SwitchableGRPCLogger)(nil)

// DefaultGRPCLogger returns the process-wide SwitchableGRPCLogger and installs
// it once via grpclog.SetLoggerV2. Callers share this instance so
// grpclog.SetLoggerV2 is never invoked concurrently at runtime.
func DefaultGRPCLogger() *SwitchableGRPCLogger {
	defaultGRPCOnce.Do(func() {
		defaultGRPCLogger = NewSwitchableGRPCLogger()
		grpclog.SetLoggerV2(defaultGRPCLogger)
	})
	return defaultGRPCLogger
}

// NewSwitchableGRPCLogger creates a SwitchableGRPCLogger that delegates to
// gRPC's default stderr/env logger when no RemoteLogger is attached.
func NewSwitchableGRPCLogger() *SwitchableGRPCLogger {
	return newSwitchableGRPCLogger(newDefaultGRPCLogger())
}

// newSwitchableGRPCLogger creates a SwitchableGRPCLogger with an explicit
// fallback logger for when no RemoteLogger is attached.
func newSwitchableGRPCLogger(fallback grpclog.LoggerV2) *SwitchableGRPCLogger {
	return &SwitchableGRPCLogger{
		fallback:   fallback,
		remoteInfo: grpcInfoSeverityEnabled(),
	}
}

// grpcInfoSeverityEnabled reports whether GRPC_GO_LOG_SEVERITY_LEVEL
// explicitly requests INFO-level gRPC logs.
func grpcInfoSeverityEnabled() bool {
	switch os.Getenv("GRPC_GO_LOG_SEVERITY_LEVEL") {
	case "INFO", "info":
		return true
	default:
		return false
	}
}

// remoteInfoLevel returns the slog.Level for gRPC Info logs when a
// RemoteLogger is attached. By default it returns levelDebug so grpc-go's
// verbose channelz/resolver dumps stay off at -log_level=info unless
// GRPC_GO_LOG_SEVERITY_LEVEL=info is set.
func (s *SwitchableGRPCLogger) remoteInfoLevel() slog.Level {
	if s.remoteInfo {
		return levelInfo
	}
	return levelDebug
}

// newDefaultGRPCLogger constructs a grpclog.LoggerV2 matching grpc-go's
// default newLoggerV2() behavior (GRPC_GO_LOG_SEVERITY_LEVEL and
// GRPC_GO_LOG_VERBOSITY_LEVEL).
func newDefaultGRPCLogger() grpclog.LoggerV2 {
	return newDefaultGRPCLoggerWithWriter(os.Stderr)
}

// newDefaultGRPCLoggerWithWriter constructs a grpclog.LoggerV2 targeting w.
// Only the single matching severity writer is set because grpclog cascades
// higher severities into lower-severity writers, and error output is enabled
// only when GRPC_GO_LOG_SEVERITY_LEVEL is unset or "error"/"ERROR".
func newDefaultGRPCLoggerWithWriter(w io.Writer) grpclog.LoggerV2 {
	infoW, warningW, errorW := io.Discard, io.Discard, io.Discard
	switch os.Getenv("GRPC_GO_LOG_SEVERITY_LEVEL") {
	case "", "ERROR", "error":
		errorW = w
	case "WARNING", "warning":
		warningW = w
	case "INFO", "info":
		infoW = w
	}
	v, _ := strconv.Atoi(os.Getenv("GRPC_GO_LOG_VERBOSITY_LEVEL"))
	return grpclog.NewLoggerV2WithVerbosity(infoW, warningW, errorW, v)
}

// fallbackLogger returns s's non-remote fallback logger, defaulting lazily if s
// was zero-initialized.
func (s *SwitchableGRPCLogger) fallbackLogger() grpclog.LoggerV2 {
	if s.fallback != nil {
		return s.fallback
	}
	return newDefaultGRPCLogger()
}

// SetRemote switches s to emit gRPC logs through sisolog with r attached to
// the context. Passing nil reverts to s's default gRPC fallback logger.
func (s *SwitchableGRPCLogger) SetRemote(r *RemoteLogger) {
	s.remote.Store(r)
}

// Info, Infoln, and Infof log at slog.LevelDebug (or slog.LevelInfo when
// GRPC_GO_LOG_SEVERITY_LEVEL=info) when a RemoteLogger is attached, or
// delegate to the fallback gRPC logger otherwise.
func (s *SwitchableGRPCLogger) Info(args ...any) {
	r := s.remote.Load()
	if r == nil {
		s.fallbackLogger().Info(args...)
		return
	}
	lvl := s.remoteInfoLevel()
	if s.enabledWithRemote(lvl) {
		s.emit(r, lvl, fmt.Sprint(args...))
	}
}
func (s *SwitchableGRPCLogger) Infoln(args ...any) {
	r := s.remote.Load()
	if r == nil {
		s.fallbackLogger().Infoln(args...)
		return
	}
	lvl := s.remoteInfoLevel()
	if s.enabledWithRemote(lvl) {
		s.emit(r, lvl, sprintln(args...))
	}
}
func (s *SwitchableGRPCLogger) Infof(format string, args ...any) {
	r := s.remote.Load()
	if r == nil {
		s.fallbackLogger().Infof(format, args...)
		return
	}
	lvl := s.remoteInfoLevel()
	if s.enabledWithRemote(lvl) {
		s.emit(r, lvl, fmt.Sprintf(format, args...))
	}
}

// Warning, Warningln, and Warningf log at slog.LevelWarn when a RemoteLogger is
// attached, or delegate to the fallback gRPC logger otherwise.
func (s *SwitchableGRPCLogger) Warning(args ...any) {
	r := s.remote.Load()
	if r == nil {
		s.fallbackLogger().Warning(args...)
		return
	}
	if s.enabledWithRemote(levelWarn) {
		s.emit(r, levelWarn, fmt.Sprint(args...))
	}
}
func (s *SwitchableGRPCLogger) Warningln(args ...any) {
	r := s.remote.Load()
	if r == nil {
		s.fallbackLogger().Warningln(args...)
		return
	}
	if s.enabledWithRemote(levelWarn) {
		s.emit(r, levelWarn, sprintln(args...))
	}
}
func (s *SwitchableGRPCLogger) Warningf(format string, args ...any) {
	r := s.remote.Load()
	if r == nil {
		s.fallbackLogger().Warningf(format, args...)
		return
	}
	if s.enabledWithRemote(levelWarn) {
		s.emit(r, levelWarn, fmt.Sprintf(format, args...))
	}
}

// Error, Errorln, and Errorf log at slog.LevelError when a RemoteLogger is
// attached, or delegate to the fallback gRPC logger otherwise.
func (s *SwitchableGRPCLogger) Error(args ...any) {
	r := s.remote.Load()
	if r == nil {
		s.fallbackLogger().Error(args...)
		return
	}
	if s.enabledWithRemote(levelError) {
		s.emit(r, levelError, fmt.Sprint(args...))
	}
}
func (s *SwitchableGRPCLogger) Errorln(args ...any) {
	r := s.remote.Load()
	if r == nil {
		s.fallbackLogger().Errorln(args...)
		return
	}
	if s.enabledWithRemote(levelError) {
		s.emit(r, levelError, sprintln(args...))
	}
}
func (s *SwitchableGRPCLogger) Errorf(format string, args ...any) {
	r := s.remote.Load()
	if r == nil {
		s.fallbackLogger().Errorf(format, args...)
		return
	}
	if s.enabledWithRemote(levelError) {
		s.emit(r, levelError, fmt.Sprintf(format, args...))
	}
}

// Fatal, Fatalln, and Fatalf log at fatal severity and terminate the process.
func (s *SwitchableGRPCLogger) Fatal(args ...any) {
	r := s.remote.Load()
	if r == nil {
		s.fallbackLogger().Fatal(args...)
		return
	}
	s.emit(r, levelFatal, fmt.Sprint(args...))
}
func (s *SwitchableGRPCLogger) Fatalln(args ...any) {
	r := s.remote.Load()
	if r == nil {
		s.fallbackLogger().Fatalln(args...)
		return
	}
	s.emit(r, levelFatal, sprintln(args...))
}
func (s *SwitchableGRPCLogger) Fatalf(format string, args ...any) {
	r := s.remote.Load()
	if r == nil {
		s.fallbackLogger().Fatalf(format, args...)
		return
	}
	s.emit(r, levelFatal, fmt.Sprintf(format, args...))
}

// V reports whether verbosity level l is enabled.
func (s *SwitchableGRPCLogger) V(l int) bool {
	if s.remote.Load() == nil {
		return s.fallbackLogger().V(l)
	}
	return s.enabledWithRemote(levelV(l))
}

// sprintln formats args like fmt.Sprintln without the trailing newline.
func sprintln(args ...any) string {
	return strings.TrimSuffix(fmt.Sprintln(args...), "\n")
}

// enabledWithRemote reports whether gRPC logs at level are enabled on the
// sisolog handler when a RemoteLogger is attached.
func (s *SwitchableGRPCLogger) enabledWithRemote(level slog.Level) bool {
	if level >= levelFatal {
		return true
	}
	h, ok := slog.Default().Handler().(*Handler)
	if !ok {
		h = NewHandler()
	}
	return h.Enabled(context.Background(), level)
}

// emit dispatches a gRPC log message through sisolog with r attached to the
// context and handles levelFatal via the terminal exit path.
func (s *SwitchableGRPCLogger) emit(r *RemoteLogger, level slog.Level, msg string) {
	ctx := WithRemote(context.Background(), r)
	if level >= levelFatal {
		logTerminalWithPC(ctx, levelFatal, grpcCallerPC(), msg)
		return
	}

	h, ok := slog.Default().Handler().(*Handler)
	if !ok {
		h = NewHandler()
	}
	if !h.Enabled(ctx, level) {
		return
	}
	_ = h.Handle(ctx, slog.NewRecord(time.Now(), level, msg, grpcCallerPC()))
}

// grpcCallerPC finds the first call-site PC outside sisolog/grpclog.go and
// google.golang.org/grpc/grpclog, unwinding inlined frames in a single pass.
func grpcCallerPC() uintptr {
	var pcs [16]uintptr
	n := runtime.Callers(2, pcs[:])
	if n == 0 {
		return 0
	}
	frames := runtime.CallersFrames(pcs[:n])
	for {
		frame, more := frames.Next()
		if frame.PC != 0 && !strings.HasSuffix(frame.File, "sisolog/grpclog.go") && path.Base(path.Dir(frame.File)) != "grpclog" {
			// runtime.CallersFrames decrements return PCs by 1; add 1 back so
			// lookupSource's CallersFrames call resolves the exact same frame.
			return frame.PC + 1
		}
		if !more {
			break
		}
	}
	return pcs[0]
}
