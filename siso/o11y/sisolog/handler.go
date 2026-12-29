// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package sisolog

import (
	"context"
	"io"
	"log"
	"log/slog"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"time"
)

// exitFunc terminates the process on LevelFatal and LevelExit records.
// Tests may override it to observe exit codes without terminating the binary.
var exitFunc = os.Exit

// Handler is Siso's unified slog.Handler. It fans records out to the local
// async log sink (siso.INFO / stderr), an optional context io.Writer, and an
// optional context RemoteLogger (Cloud Logging or OTLP).
type Handler struct {
	sink        *localSink
	attrs       []slog.Attr
	groups      []string
	groupPrefix string
}

// Compile-time check that Handler satisfies slog.Handler.
var _ slog.Handler = (*Handler)(nil)

// NewHandler returns a Handler backed by the process-wide local log sink.
func NewHandler() *Handler {
	return &Handler{sink: local}
}

// InstallDefault installs a sisolog Handler as slog.Default while preserving
// the standard library log package's output writer and flags.
func InstallDefault() {
	w := log.Writer()
	flags := log.Flags()
	slog.SetDefault(slog.New(NewHandler()))
	log.SetOutput(w)
	log.SetFlags(flags)
}

// localSink returns h's configured localSink, falling back to the global sink.
func (h *Handler) localSink() *localSink {
	if h != nil && h.sink != nil {
		return h.sink
	}
	return local
}

// Enabled reports whether records at level meet the global minimum log level.
func (*Handler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.Level(minLevel.Load())
}

// WithAttrs returns a derived Handler with attrs appended under any open groups.
func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	cp := *h
	if len(h.groups) > 0 {
		attrs = wrapGroups(h.groups, slices.Clone(attrs))
	}
	cp.attrs = slices.Concat(h.attrs, attrs)
	return &cp
}

// WithGroup returns a derived Handler that qualifies subsequent attributes
// under name.
func (h *Handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	cp := *h
	cp.groups = append(slices.Clone(h.groups), name)
	cp.groupPrefix = strings.Join(cp.groups, ".")
	return &cp
}

// Handle formats and dispatches r to the context writer (if any), the local
// diagnostic sink, and the context RemoteLogger (if any). Records at
// LevelFatal or LevelExit flush all sinks and terminate the process.
func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	src := lookupSource(r.PC)
	step := stepFromContext(ctx)
	sink := h.localSink()

	isFatal := r.Level >= LevelFatal && r.Level < LevelExit
	isExit := r.Level >= LevelExit
	if isFatal || isExit {
		// Drain buffered startup Error+ records before emitting the terminal
		// line so they stay in chronological order when no log file is open.
		sink.flushForExit()
	}

	// Write to any context io.Writer and enqueue the compact local log line.
	writeLocalRecord(sink, writerFromContext(ctx), r, src, step.StepID, h.attrs, h.groupPrefix, r.Level >= LevelError)

	// Capture a stack trace only when needed for Cloud Error Reporting or LevelFatal stderr.
	remote := remoteFromContext(ctx)
	hasRemote := remote.hasSink()
	var stack []byte
	if isFatal || (r.Level >= LevelError && hasRemote) {
		stack = debug.Stack()
	}

	// Emit to the remote Cloud Logging or OTLP backend if active in ctx.
	if hasRemote {
		if r.Level >= LevelFatal {
			baseCtx := ctx
			if baseCtx == nil {
				baseCtx = context.Background()
			}
			syncCtx, cancel := context.WithTimeout(context.WithoutCancel(baseCtx), time.Minute)
			defer cancel()
			if err := remote.emitRecord(syncCtx, r, src, step, h.attrs, h.groups, stack, true); err != nil {
				logLocalWithSink(sink, LevelError, callerPC(2), "logSync: "+err.Error())
			}
		} else {
			_ = remote.emitRecord(ctx, r, src, step, h.attrs, h.groups, stack, false)
		}
	}

	// Flush and exit for fatal/exit records (flushForExit before the stack trace
	// also drains any buffered "logSync: " error when no local log file is open).
	if isFatal {
		sink.flushForExit()
		sink.writeFatalStackSync(stack)
		exitFunc(2)
	} else if isExit {
		sink.flushForExit()
		exitFunc(1)
	}
	return nil
}

// FatalContext logs msg and optional slog attributes at LevelFatal, prints a
// stack trace to the local log file and stderr, flushes local and remote sinks,
// and exits with code 2.
func FatalContext(ctx context.Context, msg string, args ...any) {
	logTerminalWithPC(ctx, LevelFatal, callerPC(3), msg, args...)
}

// ExitContext logs msg and optional slog attributes at LevelExit, flushes
// local and remote sinks, and exits with code 1 without printing a stack trace.
func ExitContext(ctx context.Context, msg string, args ...any) {
	logTerminalWithPC(ctx, LevelExit, callerPC(3), msg, args...)
}

// wrapGroups nests attrs inside each group name in groups from outermost to innermost.
func wrapGroups(groups []string, attrs []slog.Attr) []slog.Attr {
	for _, g := range slices.Backward(groups) {
		attrs = []slog.Attr{slog.GroupAttrs(g, attrs...)}
	}
	return attrs
}

// writeLocalRecord formats r once into a pooled buffer, mirrors the plain
// body (without header or stepID) to w if non-nil, and enqueues the full line.
func writeLocalRecord(sink *localSink, w io.Writer, r slog.Record, src cachedSource, stepID string, preAttrs []slog.Attr, groupPrefix string, syncFlush bool) {
	bp := getLineBuf()
	*bp = appendHeader(*bp, r.Time, r.Level, src, stepID)
	bodyStart := len(*bp)
	*bp = appendPlainLine(*bp, r.Message, preAttrs, groupPrefix, r)
	if w != nil {
		_, _ = w.Write((*bp)[bodyStart:])
	}
	sink.enqueue(bp, r.Level, syncFlush)
}

// logTerminalWithPC dispatches a LevelFatal or LevelExit record through
// sisolog's Handler (using slog.Default if it is already a *Handler).
func logTerminalWithPC(ctx context.Context, level slog.Level, pc uintptr, msg string, args ...any) {
	if ctx == nil {
		ctx = context.Background()
	}
	r := slog.NewRecord(time.Now(), level, msg, pc)
	r.Add(args...)
	h, ok := slog.Default().Handler().(*Handler)
	if !ok {
		h = NewHandler()
	}
	_ = h.Handle(ctx, r)
}

// logLocal emits an internal diagnostic message solely to the local sink
// without re-entering remote Cloud Logging or OTLP sinks.
func logLocal(level slog.Level, msg string) {
	if !Enabled(level) {
		return
	}
	logLocalWithSink(local, level, callerPC(3), msg)
}

// logLocalWithSink emits an internal diagnostic message directly to sink.
func logLocalWithSink(sink *localSink, level slog.Level, pc uintptr, msg string) {
	r := slog.NewRecord(time.Now(), level, msg, pc)
	writeLocalRecord(sink, nil, r, lookupSource(pc), "", nil, "", level >= LevelError)
}
