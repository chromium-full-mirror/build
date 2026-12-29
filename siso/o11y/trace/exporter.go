// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package trace

import (
	"context"
	"log/slog"
	"path"
	"sync"
	"time"

	trace "cloud.google.com/go/trace/apiv2"
	"cloud.google.com/go/trace/apiv2/tracepb"
	"google.golang.org/api/option"
)

// Options is options for trace exporter.
type Options struct {
	ProjectID string

	ServiceName string

	// threshold of step duration to export.
	// it will not export step trace if step duration is less than this.
	StepThreshold time.Duration

	// threshold of span duration to export.
	// it will not export span trace if span duration is less than this.
	SpanThreshold time.Duration
	ClientOptions []option.ClientOption
}

// Exporter is trace exporter.
type Exporter struct {
	ProjectID     string
	ServiceName   string
	stepThreshold time.Duration
	spanThreshold time.Duration
	client        *trace.Client

	mu      sync.Mutex
	closed  bool
	batches []*tracepb.Span
	wg      sync.WaitGroup
	q       chan []*tracepb.Span
}

// NewExporter creates new trace exporter.
func NewExporter(ctx context.Context, opts Options) (*Exporter, error) {
	e := &Exporter{
		ProjectID:     opts.ProjectID,
		ServiceName:   opts.ServiceName,
		stepThreshold: opts.StepThreshold,
		spanThreshold: opts.SpanThreshold,
		q:             make(chan []*tracepb.Span, 1000),
	}
	var err error
	e.client, err = trace.NewClient(ctx, opts.ClientOptions...)
	if err != nil {
		return nil, err
	}
	e.wg.Go(func() {
		for {
			select {
			case batch, ok := <-e.q:
				if !ok {
					slog.InfoContext(ctx, "trace exporter terminated")
					return
				}
				if len(batch) == 0 {
					continue
				}
				err := e.client.BatchWriteSpans(ctx, &tracepb.BatchWriteSpansRequest{
					Name:  path.Join("projects", e.ProjectID),
					Spans: batch,
				})
				if err != nil {
					slog.WarnContext(ctx, "failed to export spans", "err", err, "batch", batch)
				}
			case <-ctx.Done():
				slog.InfoContext(ctx, "trace exporter finishes", "cause", context.Cause(ctx))
				return
			}
		}
	})
	return e, nil
}

// Close flushes all pending traces and closes the exporter.
func (e *Exporter) Close(ctx context.Context) {
	if e == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		slog.InfoContext(ctx, "exporter close", "last_batch", len(e.batches), "queue", len(e.q))
		e.mu.Lock()
		e.closed = true
		e.mu.Unlock()
		e.q <- e.batches
		close(e.q)
		t := time.Now()
		e.wg.Wait()
		slog.InfoContext(ctx, "exporter finish", "elapsed", time.Since(t))
		e.client.Close()
		close(done)
	}()
	select {
	case <-time.After(1 * time.Second):
		slog.WarnContext(ctx, "close not finished", "timeout", time.Second)
	case <-done:
		slog.InfoContext(ctx, "exporter closed")
	}
}

// Export exports a trace.
func (e *Exporter) Export(ctx context.Context, tc *Context) {
	if e == nil || tc == nil {
		return
	}
	if len(tc.spans) == 0 {
		return
	}
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	var spans []*tracepb.Span
	var ndropped int
	for _, s := range tc.spans {
		span := s.proto(ctx, e.ProjectID)
		if span == nil {
			continue
		}
		end := span.EndTime.AsTime()
		start := span.StartTime.AsTime()
		if end.Sub(start) < e.spanThreshold {
			if debug {
				slog.LogAttrs(ctx, slog.LevelDebug, "drop short span",
					slog.String("span", span.DisplayName.GetValue()),
					slog.Duration("dur", end.Sub(start)))
			}
			ndropped++
			continue
		}
		if e.ServiceName != "" {
			if span.Attributes == nil {
				span.Attributes = &tracepb.Span_Attributes{}
			}
			attrs := span.Attributes
			if attrs.AttributeMap == nil {
				attrs.AttributeMap = make(map[string]*tracepb.AttributeValue)
			}
			if _, ok := attrs.AttributeMap["service.name"]; !ok {
				attrs.AttributeMap["service.name"] = attrValue(e.ServiceName)
			}
		}
		spans = append(spans, span)
	}
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "export traces",
			slog.Int("total", len(tc.spans)),
			slog.Int("exported", len(spans)),
			slog.String("project", e.ProjectID))
	}
	if len(spans) == 0 {
		return
	}
	// spans[0] is step span.
	end := spans[0].EndTime.AsTime()
	start := spans[0].StartTime.AsTime()
	if end.Sub(start) < e.stepThreshold {
		slog.InfoContext(ctx, "ignore traces", "count", len(spans), "dropped", ndropped, "name", spans[0].Name, "dur", end.Sub(start))
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.batches = append(e.batches, spans...)
	var batches []*tracepb.Span
	if len(e.batches) > 1500 {
		batches = e.batches
		e.batches = nil
	}
	if len(batches) == 0 {
		return
	}
	if e.closed {
		return
	}
	select {
	case e.q <- batches:
	case <-ctx.Done():
	}
}
