// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package sisolog

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"cloud.google.com/go/logging"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploggrpc"
	otelog "go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkresource "go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.37.0"
	"go.opentelemetry.io/otel/trace"
	mrpb "google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

// Remote export quotas, batching limits, and Cloud Error Reporting metadata.
const (
	// Cloud Logging per-entry size quota (256 KiB): https://cloud.google.com/logging/quotas
	logEntrySizeLimit = 256 * 1024
	// OTLP batch sizing tuned for high-throughput Chromium builds.
	otlpMaxQueueSize       = 65536
	otlpExportMaxBatchSize = 256
	// Recursion depth cap for value normalization and payload size estimation.
	maxPayloadDepth = 32
	// Google Cloud Error Reporting structured event type:
	// https://docs.cloud.google.com/error-reporting/docs/formatting-error-messages
	errorReportType = "type.googleapis.com/google.devtools.clouderrorreporting.v1beta1.ReportedErrorEvent"
)

// RemoteLogger exports log records and step access logs to either an OTLP gRPC
// collector or Google Cloud Logging directly.
type RemoteLogger struct {
	client       *logging.Client
	logger       *logging.Logger
	accessLogger *logging.Logger

	logID       string
	accessLogID string
	res         *mrpb.MonitoredResource
	resAttrs    []attribute.KeyValue

	metricsLabels atomic.Pointer[string]

	otelLogger   otelog.Logger
	otelProvider *sdklog.LoggerProvider
	otelGRPCConn *grpc.ClientConn

	started time.Time

	closeOnce sync.Once
	closeErr  error
}

// NewRemote initializes a RemoteLogger backed by an OTLP gRPC collector (when
// collectorAddr is non-empty) or direct Google Cloud Logging via client.
// When OTLP initialization succeeds, a non-nil client is closed and disabled.
func NewRemote(ctx context.Context, client *logging.Client, logID, accessLogID string, res *mrpb.MonitoredResource, collectorAddr string, opts ...logging.LoggerOption) (*RemoteLogger, error) {
	r := &RemoteLogger{
		logID:       cmp.Or(logID, "siso.log"),
		accessLogID: cmp.Or(accessLogID, "siso.step"),
		res:         res,
		started:     time.Now(),
	}
	if res != nil && len(res.Labels) > 0 {
		r.resAttrs = make([]attribute.KeyValue, 0, len(res.Labels))
		for k, v := range res.Labels {
			r.resAttrs = append(r.resAttrs, attribute.String(k, validUTF8(v)))
		}
	}

	// Prefer the OTLP collector when configured; fall back to direct Cloud
	// Logging only if a direct client was supplied.
	if collectorAddr != "" {
		if err := r.initOTLP(ctx, collectorAddr); err != nil {
			if client == nil {
				return nil, fmt.Errorf("init OTEL collector %q: %w", collectorAddr, err)
			}
			logLocal(levelWarn, fmt.Sprintf("OTEL collector init failed, falling back to cloud logging: %v", err))
		} else {
			logLocal(levelInfo, "OTEL logging is ready. Disabling direct cloud logging uploads.")
			if client != nil {
				_ = client.Close()
				client = nil
			}
		}
	}

	// Configure direct Cloud Logging with concurrent writers so high-throughput
	// step logging does not accumulate unsent entries in memory. Prepend
	// defaults before caller opts so explicit caller options take precedence,
	// and omit CommonResource when res is nil to preserve default detection.
	if client != nil {
		directOpts := make([]logging.LoggerOption, 0, len(opts)+2)
		if res != nil {
			directOpts = append(directOpts, logging.CommonResource(res))
		}
		directOpts = append(directOpts, logging.ConcurrentWriteLimit(runtime.GOMAXPROCS(0)))
		directOpts = append(directOpts, opts...)
		client.OnError = func(err error) {
			logLocal(levelWarn, fmt.Sprintf("logger: %v", err))
		}
		pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := client.Ping(pingCtx); err != nil {
			_ = client.Close()
			return nil, fmt.Errorf("failed to ping logging service: %w", err)
		}
		r.client = client
		r.logger = client.Logger(r.logID, directOpts...)
		r.accessLogger = client.Logger(r.accessLogID, directOpts...)
	}

	// Log readiness locally and record the Go runtime build banner.
	if r.otelLogger != nil {
		logLocal(levelInfo, fmt.Sprintf("OTEL logging is ready: %s", r.URL()))
	} else if r.client != nil {
		logLocal(levelInfo, fmt.Sprintf("cloud logging is ready: %s", r.URL()))
	}
	r.emitInternalInfo(fmt.Sprintf("Binary: Built with %s %s for %s/%s", runtime.Compiler, runtime.Version(), runtime.GOOS, runtime.GOARCH))
	return r, nil
}

// initOTLP connects to collectorAddr and initializes r's OTLP logger provider.
func (r *RemoteLogger) initOTLP(ctx context.Context, collectorAddr string) error {
	conn, err := grpc.NewClient(collectorAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return fmt.Errorf("failed to create gRPC connection to OTLP collector: %w", err)
	}
	// Map MonitoredResource labels to OpenTelemetry resource attributes before
	// constructing the OTLP exporter so resource errors do not leak an exporter.
	var resourceAttrs []attribute.KeyValue
	if r.res != nil {
		resourceAttrs = make([]attribute.KeyValue, 0, 5)
		if pid := r.res.Labels["project_id"]; pid != "" {
			// Manually set project: https://github.com/GoogleCloudPlatform/opentelemetry-operations-go/blob/94a7f44c3457d9e6583824b74eefc4610381238a/exporter/collector/config.go#L46C2-L46C72
			resourceAttrs = append(resourceAttrs, attribute.String("gcp.project.id", validUTF8(pid)))
		}
		resourceAttrs = append(resourceAttrs,
			semconv.ServiceName(validUTF8(r.res.Labels["job"])),
			semconv.ServiceInstanceID(validUTF8(r.res.Labels["task_id"])),
			semconv.ServiceNamespace(validUTF8(r.res.Labels["namespace"])),
			// https://github.com/GoogleCloudPlatform/opentelemetry-operations-go/blob/b50231bb7ac2630d764dea1fe6dc269121eab82f/internal/resourcemapping/resourcemapping.go#L147C21-L147C35
			semconv.CloudRegion(validUTF8(r.res.Labels["location"])),
		)
	}
	otelResource, err := sdkresource.New(ctx, sdkresource.WithAttributes(resourceAttrs...))
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("failed to create OTLP resource: %w", err)
	}
	logExporter, err := otlploggrpc.New(ctx, otlploggrpc.WithGRPCConn(conn))
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("failed to create OTLP log exporter: %w", err)
	}

	// Default BatchProcessor queue (2048) drops records during high-concurrency
	// build bursts, while 512-record batches can exceed gRPC's 4 MiB default
	// MaxRecvMsgSize when steps carry large command labels.
	r.otelGRPCConn = conn
	r.otelProvider = sdklog.NewLoggerProvider(
		sdklog.WithProcessor(sdklog.NewBatchProcessor(
			logExporter,
			sdklog.WithMaxQueueSize(otlpMaxQueueSize),
			sdklog.WithExportMaxBatchSize(otlpExportMaxBatchSize),
		)),
		sdklog.WithResource(otelResource),
	)
	r.otelLogger = r.otelProvider.Logger("siso")
	return nil
}

// emitInternalInfo logs a lifecycle message to both local and remote sinks.
func (r *RemoteLogger) emitInternalInfo(msg string) {
	if !enabled(levelInfo) {
		return
	}
	rec := slog.NewRecord(time.Now(), levelInfo, msg, callerPC(3))
	_ = NewHandler().Handle(WithRemote(context.Background(), r), rec)
}

// SetMetricsLabels configures the metrics label string appended to Cloud Error
// Reporting stack traces. It is safe for concurrent use.
func (r *RemoteLogger) SetMetricsLabels(s string) {
	if r == nil {
		return
	}
	r.metricsLabels.Store(&s)
}

// hasSink reports whether r has an active OTLP or direct Cloud Logging sink.
func (r *RemoteLogger) hasSink() bool {
	return r != nil && (r.otelLogger != nil || r.logger != nil || r.accessLogger != nil)
}

// URL returns the Google Cloud Logging viewer URL for this logger's monitored
// resource, or an empty string if no resource is configured.
func (r *RemoteLogger) URL() string {
	if r == nil || r.res == nil {
		return ""
	}
	// generic_task identifies the invocation by task_id:
	// https://cloud.google.com/logging/docs/api/v2/resource-list
	u := fmt.Sprintf("https://console.cloud.google.com/logs/viewer?project=%s&resource=%s/task_id/%s",
		r.res.Labels["project_id"], r.res.Type, r.res.Labels["task_id"])
	if r.started.IsZero() {
		return u
	}
	return fmt.Sprintf("%s&startTime=%s&endTime=%s", u,
		r.started.Add(-5*time.Minute).UTC().Format(time.RFC3339),
		r.started.Add(24*time.Hour).UTC().Format(time.RFC3339))
}

// Close flushes local and remote log buffers and shuts down the OTLP provider
// and gRPC connection. It is safe to call multiple times; subsequent calls
// return the original result. It intentionally leaves the Cloud Logging client
// open to avoid google-cloud-go#7944 (b/282860686).
func (r *RemoteLogger) Close() error {
	if r == nil {
		Flush()
		return nil
	}
	r.closeOnce.Do(func() {
		// Emit a final close marker and flush local logs before tearing down remote sinks.
		r.emitInternalInfo("close log")
		Flush()

		var errs []error
		if r.logger != nil {
			if err := r.logger.Flush(); err != nil {
				errs = append(errs, fmt.Errorf("flush logger: %w", err))
			}
		}
		if r.accessLogger != nil {
			if err := r.accessLogger.Flush(); err != nil {
				errs = append(errs, fmt.Errorf("flush access logger: %w", err))
			}
		}
		if r.otelProvider != nil {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := r.otelProvider.Shutdown(shutdownCtx); err != nil {
				logLocal(levelWarn, fmt.Sprintf("failed to shutdown OTLP log provider: %v", err))
				errs = append(errs, fmt.Errorf("shutdown OTLP log provider: %w", err))
			}
		}
		if r.otelGRPCConn != nil {
			if err := r.otelGRPCConn.Close(); err != nil {
				logLocal(levelWarn, fmt.Sprintf("failed to close OTLP gRPC connection: %v", err))
				errs = append(errs, fmt.Errorf("close OTLP gRPC connection: %w", err))
			}
		}
		// Flush any local teardown warnings logged above.
		if len(errs) > 0 {
			Flush()
		}
		// Do not close r.client to avoid 'panic: send on closed channel'
		// (b/282860686, https://github.com/googleapis/google-cloud-go/issues/7944).
		r.closeErr = errors.Join(errs...)
	})
	return r.closeErr
}

// buildErrorStackTrace formats the Cloud Error Reporting stack_trace value,
// including resolved structured attributes in the header line alongside
// metricsLabels and the captured stack trace.
func (r *RemoteLogger) buildErrorStackTrace(rec slog.Record, preAttrs []slog.Attr, groups []string, stack []byte, hasAttrs bool) string {
	var ml string
	if p := r.metricsLabels.Load(); p != nil {
		ml = *p
	}
	header := rec.Message
	if hasAttrs {
		bp := getLineBuf()
		*bp = appendPlainLine(*bp, rec.Message, preAttrs, strings.Join(groups, "."), rec)
		header = trimTrailingNewlines(string(*bp))
		putLineBuf(bp)
	}
	return header + " " + ml + "\n" + string(stack)
}

// emitRecord converts rec into the active sink's native payload format and
// emits it asynchronously or synchronously to OTLP or direct Cloud Logging.
func (r *RemoteLogger) emitRecord(ctx context.Context, rec slog.Record, src cachedSource, step stepInfo, preAttrs []slog.Attr, groups []string, stack []byte, sync bool) error {
	if r == nil {
		return nil
	}
	hasAttrs := len(preAttrs) > 0 || rec.NumAttrs() > 0
	ts := rec.Time
	if ts.IsZero() {
		ts = time.Now()
	}
	severity := slogLevelToSeverity(rec.Level)

	// Fast path for OTLP: build attribute.KeyValue slices directly without
	// allocating intermediate map[string]any or map[string]string maps.
	if r.otelLogger != nil {
		var body attribute.Value
		if !hasAttrs && rec.Level < levelError {
			body = otelStringValue(rec.Message)
		} else {
			kvs := make([]attribute.KeyValue, 0, len(preAttrs)+rec.NumAttrs()+3)
			if hasAttrs {
				addRecordAttrsToOTelKVs(&kvs, preAttrs, groups, rec)
			}
			// Write reserved keys last so user attrs cannot overwrite them.
			setOTelKV(&kvs, "message", otelStringValue(rec.Message))
			if rec.Level >= levelError {
				// https://github.com/googleapis/google-cloud-go/blob/errorreporting/v0.4.0/errorreporting/errors.go#L180
				setOTelKV(&kvs, "@type", attribute.StringValue(errorReportType))
				setOTelKV(&kvs, "stack_trace", otelStringValue(r.buildErrorStackTrace(rec, preAttrs, groups, stack, hasAttrs)))
			}
			body = attribute.MapValue(kvs...)
		}
		r.emitOtelCommon(ts, severity, body, step.TraceID, step.SpanID, step.StepID, nil, nil, src)
		if sync && r.otelProvider != nil {
			return r.otelProvider.ForceFlush(ctx)
		}
		return nil
	}

	// Fast path for direct Cloud Logging: build *structpb.Struct directly so
	// logging.Logger.Log takes its *structpb.Struct fast path instead of
	// running json.Marshal -> json.Unmarshal -> jsonMapToProtoStruct.
	var payload any = rec.Message
	if hasAttrs || rec.Level >= levelError {
		fields := make(map[string]*structpb.Value, len(preAttrs)+rec.NumAttrs()+3)
		if hasAttrs {
			addRecordAttrsToStruct(fields, preAttrs, groups, rec)
		}
		// Write reserved keys last so user attrs cannot overwrite them.
		fields["message"] = structpbStringValue(rec.Message)
		if rec.Level >= levelError {
			// https://github.com/googleapis/google-cloud-go/blob/errorreporting/v0.4.0/errorreporting/errors.go#L180
			fields["@type"] = structpb.NewStringValue(errorReportType)
			fields["stack_trace"] = structpbStringValue(r.buildErrorStackTrace(rec, preAttrs, groups, stack, hasAttrs))
		}
		payload = &structpb.Struct{Fields: fields}
	}

	var labels map[string]string
	if step.StepID != "" {
		labels = map[string]string{"id": step.StepID}
	}
	return r.emitEntry(ctx, logging.Entry{
		Timestamp: ts,
		Severity:  severity,
		Payload:   payload,
		Labels:    labels,
		Trace:     step.TraceID,
		SpanID:    step.SpanID,
	}, src, sync)
}

// emitEntry sends e to either OTLP or direct Cloud Logging, flushing
// synchronously when sync is true.
func (r *RemoteLogger) emitEntry(ctx context.Context, e logging.Entry, src cachedSource, sync bool) error {
	if r == nil {
		return nil
	}
	// Promote failed HTTP step entries (400..498) to Error while keeping 499
	// (client canceled) at Warning across both OTLP and direct Cloud Logging.
	if e.HTTPRequest != nil && e.Severity >= logging.Warning && e.HTTPRequest.Status >= 400 && e.HTTPRequest.Status < 499 {
		e.Severity = logging.Error
	}

	// Route to OTLP when configured.
	if r.otelLogger != nil {
		r.emitOtelCommon(e.Timestamp, e.Severity, anyToOtelValue(e.Payload, 0), e.Trace, e.SpanID, "", e.Labels, e.HTTPRequest, src)
		if sync && r.otelProvider != nil {
			return r.otelProvider.ForceFlush(ctx)
		}
		return nil
	}

	// Route to direct Cloud Logging (access logger for HTTP step entries).
	target := r.logger
	if e.HTTPRequest != nil {
		target = r.accessLogger
	}
	if target == nil {
		return nil
	}
	if src.pbLoc != nil {
		e.SourceLocation = src.pbLoc
	}
	if s, ok := e.Payload.(string); ok && !utf8.ValidString(s) {
		e.Payload = validUTF8(s)
	}
	e.Labels = sanitizeLabels(e.Labels)
	if !sync && !checkDirectEntrySize(e) {
		return nil
	}
	if sync {
		return target.LogSync(ctx, e)
	}
	target.Log(e)
	return nil
}

// emitOtelCommon populates an OpenTelemetry log record and emits it via r.otelLogger.
func (r *RemoteLogger) emitOtelCommon(ts time.Time, sev logging.Severity, body attribute.Value, traceID, spanID, stepID string, labels map[string]string, httpReq *logging.HTTPRequest, src cachedSource) {
	// Populate OTel timestamp, severity, and typed body.
	var rec otelog.Record
	rec.SetTimestamp(ts)
	switch sev {
	case logging.Debug:
		rec.SetSeverity(otelog.SeverityDebug)
	case logging.Warning:
		rec.SetSeverity(otelog.SeverityWarn)
	case logging.Error:
		rec.SetSeverity(otelog.SeverityError)
	case logging.Critical:
		rec.SetSeverity(otelog.SeverityFatal)
	case logging.Alert:
		rec.SetSeverity(otelog.SeverityFatal3)
	case logging.Emergency:
		rec.SetSeverity(otelog.SeverityFatal4)
	default:
		rec.SetSeverity(otelog.SeverityInfo)
	}
	rec.SetSeverityText(sev.String())
	rec.SetBody(body)

	// Parse Cloud Trace / Span IDs into an OpenTelemetry SpanContext.
	emitCtx := context.Background()
	var otelTraceID trace.TraceID
	var otelSpanID trace.SpanID
	var err error
	if traceID != "" {
		hexID := traceID[strings.LastIndex(traceID, "/")+1:]
		if otelTraceID, err = trace.TraceIDFromHex(hexID); err != nil {
			logLocal(levelWarn, fmt.Sprintf("failed to parse trace ID %q: %v", hexID, err))
		}
	}
	if spanID != "" {
		if otelSpanID, err = trace.SpanIDFromHex(spanID); err != nil {
			logLocal(levelWarn, fmt.Sprintf("failed to parse span ID %q: %v", spanID, err))
		}
	}
	if otelTraceID.IsValid() && otelSpanID.IsValid() {
		emitCtx = trace.ContextWithSpanContext(emitCtx, trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: otelTraceID,
			SpanID:  otelSpanID,
		}))
	}

	// Populate labels, monitored resource labels, source location, and HTTP request.
	extra := len(labels)
	if stepID != "" {
		extra++
	}
	attrs := make([]attribute.KeyValue, 0, extra+len(r.resAttrs)+3)
	if stepID != "" {
		attrs = append(attrs, attribute.String("id", validUTF8(stepID)))
	}
	for k, v := range labels {
		attrs = append(attrs, attribute.String(k, validUTF8(v)))
	}
	attrs = append(attrs, r.resAttrs...)
	if len(src.jsonLoc) > 0 {
		// Must use JSON instead of proto marshalling:
		// https://github.com/GoogleCloudPlatform/opentelemetry-operations-go/blob/b50231bb7ac2630d764dea1fe6dc269121eab82f/exporter/collector/logs.go#L718
		attrs = append(attrs, attribute.ByteSlice("gcp.source_location", src.jsonLoc))
	}

	// Select gcp.log_name and attach gcp.http_request JSON for step access logs:
	// https://github.com/GoogleCloudPlatform/opentelemetry-operations-go/blob/b50231bb7ac2630d764dea1fe6dc269121eab82f/exporter/collector/logs.go#L60
	logName := cmp.Or(r.logID, "siso.log")
	if httpReq != nil {
		logName = cmp.Or(r.accessLogID, "siso.step")
		if hrBytes, err := marshalOtelHTTPRequest(httpReq); err != nil {
			logLocal(levelWarn, fmt.Sprintf("failed to marshal http request: %v", err))
		} else {
			attrs = append(attrs, attribute.ByteSlice("gcp.http_request", hrBytes))
		}
	}
	attrs = append(attrs, attribute.String("gcp.log_name", validUTF8(logName)))
	rec.AddAttributes(attrs...)
	r.otelLogger.Emit(emitCtx, rec)
}

// anyToOtelValue converts an arbitrary Go value to a typed OTel attribute.Value
// with recursion capped at maxPayloadDepth.
func anyToOtelValue(v any, depth int) attribute.Value {
	if v == nil {
		return attribute.Value{}
	}
	if depth >= maxPayloadDepth {
		return otelStringValue(fmt.Sprint(v))
	}
	switch val := v.(type) {
	case string:
		return otelStringValue(val)
	case bool:
		return attribute.BoolValue(val)
	case int:
		return attribute.IntValue(val)
	case int8:
		return attribute.Int64Value(int64(val))
	case int16:
		return attribute.Int64Value(int64(val))
	case int32:
		return attribute.Int64Value(int64(val))
	case int64:
		return attribute.Int64Value(val)
	case uint:
		return uint64ToOtelValue(uint64(val))
	case uint8:
		return attribute.Int64Value(int64(val))
	case uint16:
		return attribute.Int64Value(int64(val))
	case uint32:
		return attribute.Int64Value(int64(val))
	case uint64:
		return uint64ToOtelValue(val)
	case uintptr:
		return uint64ToOtelValue(uint64(val))
	case float64:
		return float64ToOtelValue(val)
	case float32:
		return float64ToOtelValue(float64(val))
	case time.Time:
		return attribute.StringValue(val.Format(time.RFC3339Nano))
	case time.Duration:
		return attribute.StringValue(val.String())
	case []byte:
		if val == nil {
			return attribute.Value{}
		}
		return attribute.ByteSliceValue(val)
	case []string:
		if val == nil {
			return attribute.Value{}
		}
		if slices.ContainsFunc(val, func(s string) bool { return !utf8.ValidString(s) }) {
			sanitized := make([]string, len(val))
			for i, s := range val {
				sanitized[i] = validUTF8(s)
			}
			return attribute.StringSliceValue(sanitized)
		}
		return attribute.StringSliceValue(val)
	case []bool:
		if val == nil {
			return attribute.Value{}
		}
		return attribute.BoolSliceValue(val)
	case []int:
		if val == nil {
			return attribute.Value{}
		}
		return attribute.IntSliceValue(val)
	case []int64:
		if val == nil {
			return attribute.Value{}
		}
		return attribute.Int64SliceValue(val)
	case []float64:
		if val == nil {
			return attribute.Value{}
		}
		if slices.ContainsFunc(val, isNonFinite) {
			elems := make([]attribute.Value, len(val))
			for i, elem := range val {
				elems[i] = float64ToOtelValue(elem)
			}
			return attribute.SliceValue(elems...)
		}
		return attribute.Float64SliceValue(val)
	case []any:
		if val == nil {
			return attribute.Value{}
		}
		elems := make([]attribute.Value, len(val))
		for i, elem := range val {
			elems[i] = anyToOtelValue(elem, depth+1)
		}
		return attribute.SliceValue(elems...)
	case map[string]any:
		if val == nil {
			return attribute.Value{}
		}
		kvs := make([]attribute.KeyValue, 0, len(val))
		for k, elem := range val {
			kvs = append(kvs, attribute.KeyValue{Key: attribute.Key(k), Value: anyToOtelValue(elem, depth+1)})
		}
		return attribute.MapValue(kvs...)
	default:
		return otelStringValue(fmt.Sprint(val))
	}
}

// uint64ToOtelValue encodes u as Int64Value when it fits in int64, or a
// decimal StringValue otherwise.
func uint64ToOtelValue(u uint64) attribute.Value {
	if u <= math.MaxInt64 {
		return attribute.Int64Value(int64(u))
	}
	return attribute.StringValue(strconv.FormatUint(u, 10))
}

// float64ToOtelValue preserves finite floats and stringifies NaN/Inf.
func float64ToOtelValue(f float64) attribute.Value {
	if isNonFinite(f) {
		return attribute.StringValue(strconv.FormatFloat(f, 'g', -1, 64))
	}
	return attribute.Float64Value(f)
}

// otelHTTPRequest matches the JSON schema parsed by
// opentelemetry-operations-go/exporter/collector for gcp.http_request.
type otelHTTPRequest struct {
	RemoteIP                       string `json:"remoteIp,omitempty"`
	RequestURL                     string `json:"requestUrl,omitempty"`
	Latency                        string `json:"latency,omitempty"`
	Referer                        string `json:"referer,omitempty"`
	ServerIP                       string `json:"serverIp,omitempty"`
	UserAgent                      string `json:"userAgent,omitempty"`
	RequestMethod                  string `json:"requestMethod,omitempty"`
	Protocol                       string `json:"protocol,omitempty"`
	ResponseSize                   int64  `json:"responseSize,omitempty"`
	RequestSize                    int64  `json:"requestSize,omitempty"`
	CacheFillBytes                 int64  `json:"cacheFillBytes,omitempty"`
	Status                         int    `json:"status,omitempty"`
	CacheLookup                    bool   `json:"cacheLookup,omitempty"`
	CacheHit                       bool   `json:"cacheHit,omitempty"`
	CacheValidatedWithOriginServer bool   `json:"cacheValidatedWithOriginServer,omitempty"`
}

// marshalOtelHTTPRequest serializes a Cloud Logging HTTPRequest as JSON for
// the gcp.http_request OTLP log attribute.
func marshalOtelHTTPRequest(req *logging.HTTPRequest) ([]byte, error) {
	hr := otelHTTPRequest{
		RemoteIP:                       req.RemoteIP,
		ServerIP:                       req.LocalIP,
		RequestSize:                    req.RequestSize,
		ResponseSize:                   req.ResponseSize,
		Status:                         req.Status,
		CacheLookup:                    req.CacheLookup,
		CacheHit:                       req.CacheHit,
		CacheValidatedWithOriginServer: req.CacheValidatedWithOriginServer,
		CacheFillBytes:                 req.CacheFillBytes,
	}
	if req.Request != nil {
		hr.RequestMethod = req.Request.Method
		if req.Request.URL != nil {
			hr.RequestURL = req.Request.URL.String()
		}
		hr.Protocol = req.Request.Proto
		hr.UserAgent = req.Request.UserAgent()
		hr.Referer = req.Request.Referer()
	}
	if req.Latency != 0 {
		hr.Latency = formatProtoDuration(req.Latency)
	}
	return json.Marshal(hr)
}

// formatProtoDuration formats d as a protobuf 3 JSON Duration string with at
// most 9 fractional digits (trimming trailing zeros), avoiding float64 rounding
// artifacts rejected by protojson.
func formatProtoDuration(d time.Duration) string {
	var buf [32]byte
	b := buf[:0]
	var u uint64
	if d < 0 {
		b = append(b, '-')
		u = uint64(-d)
	} else {
		u = uint64(d)
	}
	secs := u / uint64(time.Second)
	nanos := u % uint64(time.Second)
	b = strconv.AppendUint(b, secs, 10)
	if nanos != 0 {
		var frac [9]byte
		for i := 8; i >= 0; i-- {
			frac[i] = byte('0' + nanos%10)
			nanos /= 10
		}
		end := 9
		for end > 0 && frac[end-1] == '0' {
			end--
		}
		b = append(b, '.')
		b = append(b, frac[:end]...)
	}
	b = append(b, 's')
	return string(b)
}

// estLinearSize returns 16 + n*scale if it remains strictly below
// logEntrySizeLimit/2 without overflowing int.
func estLinearSize(n, scale int) (int, bool) {
	const limit = logEntrySizeLimit / 2
	if n >= (limit-16)/scale {
		return 0, false
	}
	return 16 + n*scale, true
}

// estimatePayloadSize computes a conservative zero-allocation byte-size upper
// bound for v when serialized as a Cloud Logging LogEntry payload. It returns
// ok=false if v contains an unrecognized or non-JSON-marshalable value, exceeds
// maxPayloadDepth, or approaches logEntrySizeLimit/2.
func estimatePayloadSize(v any, depth int) (int, bool) {
	const limit = logEntrySizeLimit / 2
	if depth >= maxPayloadDepth {
		return 0, false
	}
	switch val := v.(type) {
	case nil, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, uintptr:
		return 16, true
	case float64:
		return 16, !isNonFinite(val)
	case float32:
		return 16, !isNonFinite(float64(val))
	case string:
		// Top-level TextPayload (depth == 0) is stored verbatim, whereas
		// strings inside structured JsonPayload go through encoding/json ->
		// structpb.Struct, where invalid UTF-8 bytes expand 1 -> 3 bytes (\ufffd).
		scale := 1
		if depth > 0 {
			scale = 3
		}
		return estLinearSize(len(val), scale)
	case []byte:
		// JSON base64 encoding expands bytes by 4/3; use 2x as a safe upper bound.
		return estLinearSize(len(val), 2)
	case []bool:
		return estLinearSize(len(val), 16)
	case []int:
		return estLinearSize(len(val), 16)
	case []int64:
		return estLinearSize(len(val), 16)
	case []float64:
		if slices.ContainsFunc(val, isNonFinite) {
			return 0, false
		}
		return estLinearSize(len(val), 16)
	case []string:
		total := 16
		for _, s := range val {
			n, ok := estLinearSize(len(s), 3)
			if !ok || total+n >= limit {
				return 0, false
			}
			total += n
		}
		return total, true
	case []any:
		total := 16
		for _, elem := range val {
			n, ok := estimatePayloadSize(elem, depth+1)
			if !ok || total+n+8 >= limit {
				return 0, false
			}
			total += n + 8
		}
		return total, true
	case map[string]any:
		total := 16
		for k, elem := range val {
			kn, kok := estLinearSize(len(k), 3)
			vn, vok := estimatePayloadSize(elem, depth+1)
			if !kok || !vok || total+kn+vn >= limit {
				return 0, false
			}
			total += kn + vn
		}
		return total, true
	default:
		return 0, false
	}
}

// estimateStructSize computes a conservative zero-allocation byte-size upper
// bound for a *structpb.Struct payload without invoking protobuf map reflection.
func estimateStructSize(s *structpb.Struct, depth int) (int, bool) {
	const limit = logEntrySizeLimit / 2
	if depth >= maxPayloadDepth || s == nil {
		return 0, false
	}
	total := 16
	for k, v := range s.Fields {
		kn, kok := estLinearSize(len(k), 3)
		vn, vok := estimateStructValueSize(v, depth+1)
		if !kok || !vok || total+kn+vn >= limit {
			return 0, false
		}
		total += kn + vn
	}
	return total, true
}

// estimateStructValueSize computes a conservative zero-allocation byte-size
// upper bound for a *structpb.Value.
func estimateStructValueSize(v *structpb.Value, depth int) (int, bool) {
	const limit = logEntrySizeLimit / 2
	if depth >= maxPayloadDepth {
		return 0, false
	}
	if v == nil {
		return 16, true
	}
	switch val := v.Kind.(type) {
	case *structpb.Value_NullValue, *structpb.Value_BoolValue:
		return 16, true
	case *structpb.Value_NumberValue:
		return 16, !isNonFinite(val.NumberValue)
	case *structpb.Value_StringValue:
		return estLinearSize(len(val.StringValue), 3)
	case *structpb.Value_ListValue:
		total := 16
		if val.ListValue != nil {
			for _, elem := range val.ListValue.Values {
				n, ok := estimateStructValueSize(elem, depth+1)
				if !ok || total+n+8 >= limit {
					return 0, false
				}
				total += n + 8
			}
		}
		return total, true
	case *structpb.Value_StructValue:
		return estimateStructSize(val.StructValue, depth+1)
	default:
		return 0, false
	}
}

// mayExceedLogEntrySizeLimit reports whether e could plausibly approach
// logEntrySizeLimit when serialized as a Cloud Logging LogEntry proto, or has
// a payload that requires logging.ToLogEntry validation.
func mayExceedLogEntrySizeLimit(e logging.Entry) bool {
	// Only *structpb.Struct, string, and map[string]any payloads take the
	// zero-alloc fast path; other payload types fall back to logging.ToLogEntry.
	var payloadEst int
	var ok bool
	switch p := e.Payload.(type) {
	case *structpb.Struct:
		payloadEst, ok = estimateStructSize(p, 0)
	case string, map[string]any:
		payloadEst, ok = estimatePayloadSize(p, 0)
	default:
		return true
	}
	if !ok {
		return true
	}

	// Reserve headroom for timestamp, monitored resource, severity, and framing.
	est := 4096 + payloadEst + len(e.Trace) + len(e.SpanID)
	if e.SourceLocation != nil {
		est += len(e.SourceLocation.File) + len(e.SourceLocation.Function) + 32
	}
	for k, v := range e.Labels {
		est += len(k) + len(v) + 16
	}
	if e.HTTPRequest != nil {
		est += 256 + len(e.HTTPRequest.RemoteIP) + len(e.HTTPRequest.LocalIP)
		if req := e.HTTPRequest.Request; req != nil {
			est += len(req.Method) + len(req.Proto) + len(req.UserAgent()) + len(req.Referer())
			if u := req.URL; u != nil {
				est += len(u.Scheme) + len(u.Host) + len(u.Path) + len(u.RawQuery) + len(u.Fragment) + 16
			}
		}
	}
	return est >= logEntrySizeLimit/2
}

// checkDirectEntrySize reports whether e serializes cleanly and fits within
// Cloud Logging's 256 KiB per-entry size limit.
func checkDirectEntrySize(e logging.Entry) bool {
	if !mayExceedLogEntrySizeLimit(e) {
		return true
	}
	m, err := logging.ToLogEntry(e, "log-entry-project-name")
	if err != nil {
		logLocal(levelWarn, fmt.Sprintf("toLogEntry: %v\n%v", err, m))
		return false
	}
	if s := proto.Size(m); s > logEntrySizeLimit {
		logLocal(levelWarn, fmt.Sprintf("exceed size: %d\n%v", s, m))
		return false
	}
	return true
}

// setOTelKV updates an existing entry with key in *kvs or appends a new one.
func setOTelKV(kvs *[]attribute.KeyValue, key string, val attribute.Value) {
	k := attribute.Key(key)
	for i := range *kvs {
		if (*kvs)[i].Key == k {
			(*kvs)[i].Value = val
			return
		}
	}
	*kvs = append(*kvs, attribute.KeyValue{Key: k, Value: val})
}

// addRecordAttrsToOTelKVs populates dst with pre-attached handler attributes
// and grouped record attributes directly as OpenTelemetry key-value pairs.
func addRecordAttrsToOTelKVs(dst *[]attribute.KeyValue, preAttrs []slog.Attr, groups []string, rec slog.Record) {
	for _, a := range preAttrs {
		insertOTelAttr(dst, a)
	}
	if rec.NumAttrs() == 0 {
		return
	}
	if len(groups) == 0 {
		rec.Attrs(func(a slog.Attr) bool {
			insertOTelAttr(dst, a)
			return true
		})
		return
	}
	recAttrs := make([]slog.Attr, 0, rec.NumAttrs())
	rec.Attrs(func(a slog.Attr) bool {
		recAttrs = append(recAttrs, a)
		return true
	})
	for _, a := range wrapGroups(groups, recAttrs) {
		insertOTelAttr(dst, a)
	}
}

// insertOTelAttr resolves a and inserts it directly into *dst by slog.Kind.
func insertOTelAttr(dst *[]attribute.KeyValue, a slog.Attr) {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}
	switch a.Value.Kind() {
	case slog.KindString:
		setOTelKV(dst, a.Key, otelStringValue(a.Value.String()))
	case slog.KindInt64:
		setOTelKV(dst, a.Key, attribute.Int64Value(a.Value.Int64()))
	case slog.KindUint64:
		setOTelKV(dst, a.Key, uint64ToOtelValue(a.Value.Uint64()))
	case slog.KindFloat64:
		setOTelKV(dst, a.Key, float64ToOtelValue(a.Value.Float64()))
	case slog.KindBool:
		setOTelKV(dst, a.Key, attribute.BoolValue(a.Value.Bool()))
	case slog.KindDuration:
		setOTelKV(dst, a.Key, attribute.StringValue(a.Value.Duration().String()))
	case slog.KindTime:
		setOTelKV(dst, a.Key, attribute.StringValue(a.Value.Time().Format(time.RFC3339Nano)))
	case slog.KindGroup:
		sub := a.Value.Group()
		if len(sub) == 0 {
			return
		}
		if a.Key == "" {
			for _, ga := range sub {
				insertOTelAttr(dst, ga)
			}
			return
		}
		// Merge into an existing nested map if a prior attr used the same key.
		k := attribute.Key(a.Key)
		var child []attribute.KeyValue
		idx := -1
		for i := range *dst {
			if (*dst)[i].Key == k {
				idx = i
				if (*dst)[i].Value.Type() == attribute.MAP {
					child = slices.Clone((*dst)[i].Value.AsMap())
				}
				break
			}
		}
		if child == nil {
			child = make([]attribute.KeyValue, 0, len(sub))
		}
		for _, ga := range sub {
			insertOTelAttr(&child, ga)
		}
		if len(child) == 0 {
			return
		}
		mv := attribute.MapValue(child...)
		if idx >= 0 {
			(*dst)[idx].Value = mv
		} else {
			*dst = append(*dst, attribute.KeyValue{Key: k, Value: mv})
		}
	default:
		setOTelKV(dst, a.Key, anyToOtelValue(a.Value.Any(), 0))
	}
}

// validUTF8 returns s unchanged when already valid UTF-8, or replaces invalid
// byte sequences with U+FFFD so protobuf string marshaling never fails.
func validUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "\ufffd")
}

// sanitizeLabels returns labels unchanged when all keys and values are valid
// UTF-8, or a copy with invalid byte sequences replaced by U+FFFD.
func sanitizeLabels(labels map[string]string) map[string]string {
	for k, v := range labels {
		if !utf8.ValidString(k) || !utf8.ValidString(v) {
			sanitized := make(map[string]string, len(labels))
			for lk, lv := range labels {
				sanitized[validUTF8(lk)] = validUTF8(lv)
			}
			return sanitized
		}
	}
	return labels
}

// structpbStringValue builds a protobuf StringValue with valid UTF-8.
func structpbStringValue(s string) *structpb.Value {
	return structpb.NewStringValue(validUTF8(s))
}

// otelStringValue builds an OTel StringValue with valid UTF-8 so otlploggrpc
// does not convert invalid byte sequences into bytes_value (base64).
func otelStringValue(s string) attribute.Value {
	return attribute.StringValue(validUTF8(s))
}

// float64ToStructValue preserves finite floats and stringifies NaN/Inf.
func float64ToStructValue(f float64) *structpb.Value {
	if isNonFinite(f) {
		return structpb.NewStringValue(strconv.FormatFloat(f, 'g', -1, 64))
	}
	return structpb.NewNumberValue(f)
}

// addRecordAttrsToStruct populates dst with pre-attached handler attributes
// and grouped record attributes directly as *structpb.Value entries.
func addRecordAttrsToStruct(dst map[string]*structpb.Value, preAttrs []slog.Attr, groups []string, rec slog.Record) {
	for _, a := range preAttrs {
		insertStructAttr(dst, a)
	}
	if rec.NumAttrs() == 0 {
		return
	}
	if len(groups) == 0 {
		rec.Attrs(func(a slog.Attr) bool {
			insertStructAttr(dst, a)
			return true
		})
		return
	}
	recAttrs := make([]slog.Attr, 0, rec.NumAttrs())
	rec.Attrs(func(a slog.Attr) bool {
		recAttrs = append(recAttrs, a)
		return true
	})
	for _, a := range wrapGroups(groups, recAttrs) {
		insertStructAttr(dst, a)
	}
}

// insertStructAttr resolves a and inserts it directly into dst by slog.Kind.
func insertStructAttr(dst map[string]*structpb.Value, a slog.Attr) {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}
	if a.Value.Kind() == slog.KindGroup {
		sub := a.Value.Group()
		if len(sub) == 0 {
			return
		}
		if a.Key == "" {
			for _, ga := range sub {
				insertStructAttr(dst, ga)
			}
			return
		}
		k := validUTF8(a.Key)
		var child map[string]*structpb.Value
		if existing, ok := dst[k]; ok {
			if st := existing.GetStructValue(); st != nil {
				child = st.Fields
			}
		}
		if child == nil {
			child = make(map[string]*structpb.Value, len(sub))
		}
		for _, ga := range sub {
			insertStructAttr(child, ga)
		}
		if len(child) > 0 {
			dst[k] = structpb.NewStructValue(&structpb.Struct{Fields: child})
		}
		return
	}

	k := validUTF8(a.Key)
	switch a.Value.Kind() {
	case slog.KindString:
		dst[k] = structpbStringValue(a.Value.String())
	case slog.KindInt64:
		dst[k] = structpb.NewNumberValue(float64(a.Value.Int64()))
	case slog.KindUint64:
		dst[k] = structpb.NewNumberValue(float64(a.Value.Uint64()))
	case slog.KindFloat64:
		dst[k] = float64ToStructValue(a.Value.Float64())
	case slog.KindBool:
		dst[k] = structpb.NewBoolValue(a.Value.Bool())
	case slog.KindDuration:
		dst[k] = structpb.NewStringValue(a.Value.Duration().String())
	case slog.KindTime:
		dst[k] = structpb.NewStringValue(a.Value.Time().Format(time.RFC3339Nano))
	default:
		dst[k] = anyToStructValue(a.Value.Any(), 0)
	}
}

// anyToStructValue converts an arbitrary Go value into a protobuf *structpb.Value
// with recursion capped at maxPayloadDepth.
func anyToStructValue(v any, depth int) *structpb.Value {
	if v == nil {
		return structpb.NewNullValue()
	}
	if depth >= maxPayloadDepth {
		return structpbStringValue(fmt.Sprint(v))
	}
	switch val := v.(type) {
	case string:
		return structpbStringValue(val)
	case bool:
		return structpb.NewBoolValue(val)
	case int:
		return structpb.NewNumberValue(float64(val))
	case int8:
		return structpb.NewNumberValue(float64(val))
	case int16:
		return structpb.NewNumberValue(float64(val))
	case int32:
		return structpb.NewNumberValue(float64(val))
	case int64:
		return structpb.NewNumberValue(float64(val))
	case uint:
		return structpb.NewNumberValue(float64(val))
	case uint8:
		return structpb.NewNumberValue(float64(val))
	case uint16:
		return structpb.NewNumberValue(float64(val))
	case uint32:
		return structpb.NewNumberValue(float64(val))
	case uint64:
		return structpb.NewNumberValue(float64(val))
	case uintptr:
		return structpb.NewNumberValue(float64(val))
	case float64:
		return float64ToStructValue(val)
	case float32:
		return float64ToStructValue(float64(val))
	case time.Time:
		return structpb.NewStringValue(val.Format(time.RFC3339Nano))
	case time.Duration:
		return structpb.NewStringValue(val.String())
	case []byte:
		if val == nil {
			return structpb.NewNullValue()
		}
		return structpb.NewStringValue(base64.StdEncoding.EncodeToString(val))
	case []string:
		if val == nil {
			return structpb.NewNullValue()
		}
		vals := make([]*structpb.Value, len(val))
		for i, elem := range val {
			vals[i] = structpbStringValue(elem)
		}
		return structpb.NewListValue(&structpb.ListValue{Values: vals})
	case []bool:
		if val == nil {
			return structpb.NewNullValue()
		}
		vals := make([]*structpb.Value, len(val))
		for i, elem := range val {
			vals[i] = structpb.NewBoolValue(elem)
		}
		return structpb.NewListValue(&structpb.ListValue{Values: vals})
	case []int:
		if val == nil {
			return structpb.NewNullValue()
		}
		vals := make([]*structpb.Value, len(val))
		for i, elem := range val {
			vals[i] = structpb.NewNumberValue(float64(elem))
		}
		return structpb.NewListValue(&structpb.ListValue{Values: vals})
	case []int64:
		if val == nil {
			return structpb.NewNullValue()
		}
		vals := make([]*structpb.Value, len(val))
		for i, elem := range val {
			vals[i] = structpb.NewNumberValue(float64(elem))
		}
		return structpb.NewListValue(&structpb.ListValue{Values: vals})
	case []float64:
		if val == nil {
			return structpb.NewNullValue()
		}
		vals := make([]*structpb.Value, len(val))
		for i, elem := range val {
			vals[i] = float64ToStructValue(elem)
		}
		return structpb.NewListValue(&structpb.ListValue{Values: vals})
	case []any:
		if val == nil {
			return structpb.NewNullValue()
		}
		vals := make([]*structpb.Value, len(val))
		for i, elem := range val {
			vals[i] = anyToStructValue(elem, depth+1)
		}
		return structpb.NewListValue(&structpb.ListValue{Values: vals})
	case map[string]any:
		if val == nil {
			return structpb.NewNullValue()
		}
		fields := make(map[string]*structpb.Value, len(val))
		for k, elem := range val {
			fields[validUTF8(k)] = anyToStructValue(elem, depth+1)
		}
		return structpb.NewStructValue(&structpb.Struct{Fields: fields})
	default:
		// Named types (including error, fmt.Stringer, fs.FileMode) and
		// non-JSON types (func, chan, non-string maps) stringify safely.
		return structpbStringValue(fmt.Sprint(val))
	}
}

// isNonFinite reports whether f is NaN or +/-Inf.
func isNonFinite(f float64) bool {
	return math.IsNaN(f) || math.IsInf(f, 0)
}
