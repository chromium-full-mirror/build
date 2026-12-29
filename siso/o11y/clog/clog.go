// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package clog provides a thin compatibility shim forwarding context-aware
// formatted logging calls to log/slog and o11y/sisolog while packages migrate
// directly to log/slog.
package clog

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"time"

	"go.chromium.org/build/siso/o11y/sisolog"
)

type writerKey struct{}

// Logger is a compatibility wrapper holding the base context and optional
// io.Writer mirrored via sisolog.WithWriter when attached with NewContext.
type Logger struct {
	baseCtx context.Context
	writer  io.Writer
}

// FromContext returns a Logger carrying ctx and its io.Writer, if any.
func FromContext(ctx context.Context) *Logger {
	var w io.Writer
	if ctx != nil {
		w, _ = ctx.Value(writerKey{}).(io.Writer)
	}
	return &Logger{baseCtx: ctx, writer: w}
}

// NewContext attaches logger's io.Writer (if any) to ctx via sisolog.WithWriter.
func NewContext(ctx context.Context, logger *Logger) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	var w io.Writer
	if logger != nil {
		w = logger.writer
	}
	ctx = context.WithValue(ctx, writerKey{}, w)
	if w != nil {
		return sisolog.WithWriter(ctx, w)
	}
	return ctx
}

// WithWriter returns a derived Logger that mirrors plain log lines to w.
func (l *Logger) WithWriter(w io.Writer) *Logger {
	var baseCtx context.Context
	if l != nil {
		baseCtx = l.baseCtx
	}
	return &Logger{baseCtx: baseCtx, writer: w}
}

// Infof logs a formatted message at info level.
func (l *Logger) Infof(format string, args ...any) {
	logf(l.context(), sisolog.LevelInfo, format, args...)
}

// Warningf logs a formatted message at warning level.
func (l *Logger) Warningf(format string, args ...any) {
	logf(l.context(), sisolog.LevelWarn, format, args...)
}

// Errorf logs a formatted message at error level.
func (l *Logger) Errorf(format string, args ...any) {
	logf(l.context(), sisolog.LevelError, format, args...)
}

// V reports whether verbose logging at level is enabled.
func (*Logger) V(level int) bool {
	return sisolog.V(level)
}

// context returns a context carrying l's base context metadata and writer when non-nil.
func (l *Logger) context() context.Context {
	ctx := context.Background()
	if l != nil {
		if l.baseCtx != nil {
			ctx = l.baseCtx
		}
		if l.writer != nil {
			ctx = sisolog.WithWriter(ctx, l.writer)
		}
	}
	return ctx
}

// Infof logs a formatted message at info level through slog.Default.
func Infof(ctx context.Context, format string, args ...any) {
	logf(ctx, sisolog.LevelInfo, format, args...)
}

// Warningf logs a formatted message at warning level through slog.Default.
func Warningf(ctx context.Context, format string, args ...any) {
	logf(ctx, sisolog.LevelWarn, format, args...)
}

// Errorf logs a formatted message at error level through slog.Default.
func Errorf(ctx context.Context, format string, args ...any) {
	logf(ctx, sisolog.LevelError, format, args...)
}

// Fatalf logs a formatted message at fatal level with a stack trace, flushes
// sinks, and terminates the process.
func Fatalf(ctx context.Context, format string, args ...any) {
	var pcs [1]uintptr
	runtime.Callers(2, pcs[:])
	logTerminal(ctx, sisolog.LevelFatal, pcs[0], fmt.Sprintf(format, args...))
}

// Exitf logs a formatted message at exit level, flushes sinks, and terminates
// the process without printing a stack trace.
func Exitf(ctx context.Context, format string, args ...any) {
	var pcs [1]uintptr
	runtime.Callers(2, pcs[:])
	logTerminal(ctx, sisolog.LevelExit, pcs[0], fmt.Sprintf(format, args...))
}

// logf dispatches a formatted record to slog.Default().Handler() using the
// caller's program counter so source file:line points outside clog.go.
func logf(ctx context.Context, level slog.Level, format string, args ...any) {
	if ctx == nil {
		ctx = context.Background()
	}
	h := slog.Default().Handler()
	if !h.Enabled(ctx, level) {
		return
	}
	var pcs [1]uintptr
	runtime.Callers(3, pcs[:])
	r := slog.NewRecord(time.Now(), level, fmt.Sprintf(format, args...), pcs[0])
	_ = h.Handle(ctx, r)
}

// logTerminal dispatches a LevelFatal or LevelExit record through sisolog's
// handler while preserving the caller's program counter.
func logTerminal(ctx context.Context, level slog.Level, pc uintptr, msg string) {
	if ctx == nil {
		ctx = context.Background()
	}
	r := slog.NewRecord(time.Now(), level, msg, pc)
	if h, ok := slog.Default().Handler().(*sisolog.Handler); ok {
		_ = h.Handle(ctx, r)
		return
	}
	_ = sisolog.NewHandler().Handle(ctx, r)
}
