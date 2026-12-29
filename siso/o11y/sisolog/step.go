// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package sisolog

import (
	"cmp"
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"time"

	"cloud.google.com/go/logging"
)

// StepStartEvent holds metadata logged when a build step begins execution.
type StepStartEvent struct {
	StepID      string
	Description string
	Command     string
	Action      string
	SpanName    string
	Output0     string
}

// StepEndEvent holds outcome, timing, and execution metadata logged when a
// build step completes.
type StepEndEvent struct {
	StepID      string
	Description string
	Action      string
	Output0     string
	Rule        string
	Output      string
	GNTarget    string
	CmdHash     string
	PrevStepID  string
	Digest      string
	WorkerPool  string

	Duration               time.Duration
	RunTime                time.Duration
	ExecTime               time.Duration
	WorkerTime             time.Duration
	QueueTime              time.Duration
	ScandepsTime           time.Duration
	CacheTime              time.Duration
	MaterializeInputsTime  time.Duration
	MaterializeOutputsTime time.Duration
	InputFetchTime         time.Duration
	OutputUploadTime       time.Duration

	NoExec        bool
	IsRemote      bool
	IsLocal       bool
	FastLocal     bool
	StartLocal    bool
	CacheDisabled bool
	Cached        bool
	Fallback      bool

	MaxRSS   int64
	Canceled bool
	Err      error
}

// LogStepStart logs a step start event to the local sink (and context writer if
// set) and emits a siso.log entry with step labels to any context RemoteLogger.
func LogStepStart(ctx context.Context, ev StepStartEvent) {
	if !enabled(levelInfo) {
		return
	}

	src := lookupSource(callerPC(3))
	step := stepFromContext(ctx)
	stepID := cmp.Or(ev.StepID, step.StepID)
	now := time.Now()

	// Write "<stepID> <description>" to any context writer and the local sink.
	emitStepLocal(ctx, now, levelInfo, src, stepID, ev.Description)

	// Emit structured siso.log entry to remote backend if configured.
	remote := remoteFromContext(ctx)
	if !remote.hasSink() {
		return
	}
	_ = remote.emitEntry(ctx, logging.Entry{
		Timestamp: now,
		Severity:  logging.Info,
		Payload:   ev.Description,
		Labels: map[string]string{
			"id":          stepID,
			"command":     ev.Command,
			"description": ev.Description,
			"action":      ev.Action,
			"span_name":   ev.SpanName,
			"output0":     ev.Output0,
		},
		Trace:  step.TraceID,
		SpanID: step.SpanID,
	}, src, false)
}

// LogStepEnd logs a step completion event to the local sink (and context writer
// if set) and emits a siso.step access log entry with HTTPRequest metadata and
// metrics labels to any context RemoteLogger.
func LogStepEnd(ctx context.Context, ev StepEndEvent) {
	localLevel, remoteLevel, severity, httpStatus := levelInfo, levelInfo, logging.Info, http.StatusOK
	if ev.Canceled {
		// https://cloud.google.com/apis/design/errors#handling_errors
		localLevel, remoteLevel, severity, httpStatus = levelWarn, levelWarn, logging.Warning, 499 // Client closed request
	} else if ev.Err != nil {
		// Keep local output at Warn (matching legacy warning logs and avoiding
		// stderr duplication), while emitEntry promotes HTTP 400 to Error.
		localLevel, remoteLevel, severity, httpStatus = levelWarn, levelError, logging.Warning, http.StatusBadRequest
	}
	emitLocal := enabled(localLevel)
	var remote *RemoteLogger
	if enabled(remoteLevel) {
		remote = remoteFromContext(ctx)
	}
	if !emitLocal && !remote.hasSink() {
		return
	}

	src := lookupSource(callerPC(3))
	step := stepFromContext(ctx)
	stepID := cmp.Or(ev.StepID, step.StepID)
	now := time.Now()
	errText := "<nil>"
	if ev.Err != nil {
		errText = ev.Err.Error()
	}

	// Write "<stepID> <description> -> <err> <duration>" locally and to any writer.
	if emitLocal {
		emitStepLocal(ctx, now, localLevel, src, stepID, ev.Description, " -> ", errText, " ", ev.Duration.String())
	}

	// Emit structured siso.step access log entry to remote backend if configured.
	if !remote.hasSink() {
		return
	}
	labels := map[string]string{
		"id":        stepID,
		"siso_rule": ev.Rule,
		"action":    ev.Action,
		"output":    ev.Output,
		"gn_target": ev.GNTarget,
		"cmdhash":   ev.CmdHash,
		"prev":      ev.PrevStepID,
		"digest":    ev.Digest,
	}
	if ev.WorkerPool != "" {
		labels["worker_pool"] = ev.WorkerPool
	}
	if ev.MaxRSS > 0 {
		labels["max_rss"] = strconv.FormatInt(ev.MaxRSS, 10)
	}
	setSecs := func(k string, d time.Duration) {
		if d > 0 {
			labels[k] = strconv.FormatFloat(d.Seconds(), 'f', 2, 64)
		}
	}
	setBool := func(k string, v bool) {
		if v {
			labels[k] = "true"
		}
	}
	setSecs("run_secs", ev.RunTime)
	setSecs("exec_secs", ev.ExecTime)
	setSecs("worker_secs", ev.WorkerTime)
	setSecs("queue_secs", ev.QueueTime)
	setSecs("scandeps_secs", ev.ScandepsTime)
	setSecs("cache_secs", ev.CacheTime)
	setSecs("materialize_inputs_secs", ev.MaterializeInputsTime)
	setSecs("materialize_outputs_secs", ev.MaterializeOutputsTime)
	setSecs("input_fetch_secs", ev.InputFetchTime)
	setSecs("output_upload_secs", ev.OutputUploadTime)
	setBool("no_exec", ev.NoExec)
	setBool("is_remote", ev.IsRemote)
	setBool("is_local", ev.IsLocal)
	setBool("fast_local", ev.FastLocal)
	setBool("start_local", ev.StartLocal)
	setBool("cache_disabled", ev.CacheDisabled)
	setBool("cached", ev.Cached)
	setBool("fallback", ev.Fallback)

	_ = remote.emitEntry(ctx, logging.Entry{
		Timestamp: now,
		Severity:  severity,
		Payload:   ev.Description + " -> " + errText,
		HTTPRequest: &logging.HTTPRequest{
			Request: &http.Request{
				Method: http.MethodPost,
				URL:    &url.URL{Path: path.Join("/step", ev.Action, ev.Output0)},
			},
			Status:  httpStatus,
			Latency: ev.Duration,
		},
		Labels: labels,
		Trace:  step.TraceID,
		SpanID: step.SpanID,
	}, src, false)
}

// emitStepLocal formats a step line once into a pooled buffer, mirrors the
// body (without glog header) to any context writer, and enqueues the full line.
func emitStepLocal(ctx context.Context, now time.Time, level slog.Level, src cachedSource, stepID string, parts ...string) {
	bp := getLineBuf()
	*bp = appendHeader(*bp, now, level, src, "")
	bodyStart := len(*bp)
	if stepID != "" {
		*bp = append(*bp, stepID...)
		*bp = append(*bp, ' ')
	}
	for _, p := range parts {
		*bp = append(*bp, p...)
	}
	*bp = append(*bp, '\n')
	if w := writerFromContext(ctx); w != nil {
		_, _ = w.Write((*bp)[bodyStart:])
	}
	local.enqueue(bp, level, false)
}
