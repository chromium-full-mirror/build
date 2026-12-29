// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package sisolog

import (
	"context"
	"io"
)

// stepInfo holds the build step identifier and Cloud Trace correlation IDs
// attached to a step's context.
type stepInfo struct {
	StepID  string
	TraceID string
	SpanID  string
}

// Distinct unexported context key types avoid collisions across packages.
type (
	stepContextKey   struct{}
	writerContextKey struct{}
	remoteContextKey struct{}
)

// WithStep returns a derived context carrying immutable step metadata without
// allocating a label map.
func WithStep(ctx context.Context, stepID, traceID, spanID string) context.Context {
	return context.WithValue(ctx, stepContextKey{}, stepInfo{
		StepID:  stepID,
		TraceID: traceID,
		SpanID:  spanID,
	})
}

// stepFromContext returns the stepInfo stored in ctx, or the zero value if none.
func stepFromContext(ctx context.Context) stepInfo {
	if ctx == nil {
		return stepInfo{}
	}
	info, _ := ctx.Value(stepContextKey{}).(stepInfo)
	return info
}

// WithWriter returns a derived context that mirrors plain formatted log lines
// to w in addition to normal local and remote sinks. When the derived context
// is shared across goroutines, w must be safe for concurrent Write calls.
func WithWriter(ctx context.Context, w io.Writer) context.Context {
	return context.WithValue(ctx, writerContextKey{}, w)
}

// writerFromContext returns the io.Writer attached to ctx, or nil if none.
func writerFromContext(ctx context.Context) io.Writer {
	if ctx == nil {
		return nil
	}
	w, _ := ctx.Value(writerContextKey{}).(io.Writer)
	return w
}

// WithRemote returns a derived context carrying a RemoteLogger for Cloud
// Logging or OTLP export.
func WithRemote(ctx context.Context, r *RemoteLogger) context.Context {
	return context.WithValue(ctx, remoteContextKey{}, r)
}

// remoteFromContext returns the RemoteLogger attached to ctx, or nil if none.
func remoteFromContext(ctx context.Context) *RemoteLogger {
	if ctx == nil {
		return nil
	}
	r, _ := ctx.Value(remoteContextKey{}).(*RemoteLogger)
	return r
}
