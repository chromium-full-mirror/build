// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package e2etests

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"cloud.google.com/go/logging"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/api/option"
	mrpb "google.golang.org/genproto/googleapis/api/monitoredres"
	ltypepb "google.golang.org/genproto/googleapis/logging/type"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/o11y/sisolog"
	"go.chromium.org/build/siso/subcmd/ninja"
	"go.chromium.org/build/siso/ui"
)

// fakeCloudLogging is an in-process Cloud Logging v2 server that records
// every LogEntry written by sisolog.RemoteLogger.
type fakeCloudLogging struct {
	loggingpb.UnimplementedLoggingServiceV2Server

	mu      sync.Mutex
	entries []*loggingpb.LogEntry
}

// WriteLogEntries clones and appends incoming entries to f.entries.
func (f *fakeCloudLogging) WriteLogEntries(_ context.Context, req *loggingpb.WriteLogEntriesRequest) (*loggingpb.WriteLogEntriesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range req.Entries {
		e = proto.CloneOf(e)
		if e.LogName == "" {
			e.LogName = req.LogName
		}
		f.entries = append(f.entries, e)
	}
	return &loggingpb.WriteLogEntriesResponse{}, nil
}

// snapshot returns a shallow copy of the collected entries.
func (f *fakeCloudLogging) snapshot() []*loggingpb.LogEntry {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.entries)
}

// newFakeRemoteLogger creates a sisolog.RemoteLogger wired to an in-memory
// Cloud Logging v2 server over bufconn.
func newFakeRemoteLogger(ctx context.Context, t *testing.T) (*sisolog.RemoteLogger, *fakeCloudLogging) {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	fake := &fakeCloudLogging{}
	loggingpb.RegisterLoggingServiceV2Server(srv, fake)
	go func() {
		_ = srv.Serve(lis)
	}()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	client, err := logging.NewClient(ctx, "projects/test", option.WithGRPCConn(conn))
	if err != nil {
		t.Fatal(err)
	}
	rl, err := sisolog.NewRemote(ctx, client, "siso.log", "siso.step", &mrpb.MonitoredResource{
		Type:   "generic_task",
		Labels: map[string]string{"project_id": "test", "task_id": "e2e-task"},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rl.Close() })
	return rl, fake
}

// traceNamePattern and spanIDPattern validate Cloud Trace correlation IDs.
var (
	traceNamePattern = regexp.MustCompile(`^projects/[^/]*/?traces/[0-9a-f]{32}$`)
	spanIDPattern    = regexp.MustCompile(`^[0-9a-f]{16}$`)
)

// stepIDNames maps each step_id recorded in siso_metrics.json to "id(<output>)".
func stepIDNames(t *testing.T, metricsJSON string) map[string]string {
	t.Helper()
	ids := make(map[string]string)
	for line := range strings.SplitSeq(metricsJSON, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var m build.StepMetric
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("unmarshal siso_metrics.json line %q: %v", line, err)
		}
		if m.StepID != "" {
			ids[m.StepID] = fmt.Sprintf("id(%s)", m.Output())
		}
	}
	return ids
}

// normalizeStepEntries extracts and sorts the start, done, and end Cloud
// Logging entries for steps in ids, while verifying per-step trace/span
// consistency across all entries belonging to each step.
func normalizeStepEntries(t *testing.T, entries []*loggingpb.LogEntry, ids map[string]string) []string {
	t.Helper()
	type span struct{ trace, id string }
	spans := make(map[string]span)
	traces := make(map[string]string)
	var got []string

	for _, e := range entries {
		name, ok := ids[e.Labels["id"]]
		if !ok {
			continue
		}
		payload := e.GetTextPayload()
		isDone := false
		if jp := e.GetJsonPayload(); jp != nil {
			fields := jp.GetFields()
			msg := fields["message"].GetStringValue()
			if msg == "done" {
				isDone = true
				errVal, hasErr := fields["err"]
				if !hasErr {
					t.Errorf("done JsonPayload for %s missing \"err\" field: %v", name, fields)
				}
				payload = fmt.Sprintf("done err=%v", errVal.AsInterface())
			} else if payload == "" {
				payload = msg
			}
		}

		// Verify every entry for a step shares one valid trace and span ID,
		// and distinct steps have distinct trace IDs.
		if !traceNamePattern.MatchString(e.Trace) || !spanIDPattern.MatchString(e.SpanId) {
			t.Errorf("entry %q of %s has trace %q and span %q; want valid trace name and span ID", payload, name, e.Trace, e.SpanId)
		}
		s := span{e.Trace, e.SpanId}
		if prev, ok := spans[name]; !ok {
			spans[name] = s
			if other, ok := traces[s.trace]; ok {
				t.Errorf("%s and %s share trace %q; want one trace per step", other, name, s.trace)
			}
			traces[s.trace] = name
		} else if prev != s {
			t.Errorf("entry %q of %s has span %v; want %v like the step's other entries", payload, name, s, prev)
		}

		// Keep only start entries, done lines, and siso.step end entries for exact diffing.
		_, isStart := e.Labels["description"]
		if !isStart && e.HttpRequest == nil && !isDone {
			continue
		}
		var labels []string
		for _, k := range slices.Sorted(maps.Keys(e.Labels)) {
			v := e.Labels[k]
			switch {
			case k == "id", k == "prev":
				if n, ok := ids[v]; ok {
					v = n
				}
			case k == "cmdhash":
				if v != "" {
					v = "<hash>"
				}
			case strings.HasSuffix(k, "_secs"), k == "max_rss":
				v = "<value>"
			}
			labels = append(labels, k+"="+v)
		}
		logName := e.LogName[strings.LastIndex(e.LogName, "/")+1:]
		line := fmt.Sprintf("%s %s %s %q [%s]", name, logName, e.Severity, payload, strings.Join(labels, " "))
		if r := e.HttpRequest; r != nil {
			line += fmt.Sprintf(" %s %s %d", r.RequestMethod, r.RequestUrl, r.Status)
		}
		got = append(got, line)
	}
	slices.Sort(got)
	return got
}

// TestBuild_CloudLoggingStepEntries verifies end-to-end that ninja.Command.Run
// emits expected siso.log and siso.step entries (with labels, HTTPRequest, and
// per-step trace/span correlation) to sisolog's Cloud Logging sink while also
// writing dual local output to a regular siso.INFO file.
func TestBuild_CloudLoggingStepEntries(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	requirePython3(t)
	ctx := t.Context()
	dir := tempDir(t)

	uiDefault := ui.Default
	ui.Default = &ui.TermUI{}
	defer func() {
		ui.Default = uiDefault
	}()

	// Create a minimal workspace with two chained local steps and one failing target.
	write := func(rel, content string) {
		t.Helper()
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("build/config/siso/main.star", `load("@builtin//encoding.star", "json")
load("@builtin//struct.star", "module")

def init(ctx):
    return module(
        "config",
        step_config = json.encode({}),
        filegroups = {},
        handlers = {},
    )
`)
	write("touch.py", `import sys
with open(sys.argv[1], "w") as f:
    f.write("ok\n")
`)
	write("fail.py", `import sys
sys.exit(1)
`)
	write("out/siso/build.ninja", `rule touch
  command = python3 ../../touch.py ${out}
  description = touch ${out}

rule fail
  command = python3 ../../fail.py ${out}
  description = fail ${out}

build first: touch | ../../touch.py
build second: touch first | ../../touch.py
build broken: fail | ../../fail.py
build build.ninja: phony
`)

	// Attach a fake Cloud Logging remote logger to ctx and ensure file logging
	// is enabled so siso.INFO dual-output assertions always run even under
	// -args -logtostderr.
	origLogToStderr := sisolog.LogToStderr()
	sisolog.SetLogToStderr(false)
	t.Cleanup(func() { sisolog.SetLogToStderr(origLogToStderr) })

	rl, fake := newFakeRemoteLogger(ctx, t)
	runCtx := sisolog.WithRemote(ctx, rl)

	runBuild := func(targets ...string) error {
		t.Helper()
		t.Chdir(dir)
		cmd := ninja.Command{}
		flagSet := flag.NewFlagSet("ninja", flag.ContinueOnError)
		cmd.SetFlags(flagSet)
		cmd.Flags = flagSet
		// --offline clears c.projectID, so trace names omit a project segment.
		args := append([]string{"-C", "out/siso", "--offline"}, targets...)
		if err := flagSet.Parse(args); err != nil {
			t.Fatal(err)
		}
		_, err := cmd.Run(runCtx)
		return err
	}

	if err := runBuild("second"); err != nil {
		t.Fatalf("runBuild(second): %v", err)
	}
	if err := rl.Close(); err != nil {
		t.Fatalf("rl.Close: %v", err)
	}

	// Verify Cloud Logging received expected siso.log and siso.step entries for both steps.
	ids := stepIDNames(t, readFile(t, filepath.Join(dir, "out/siso/siso_metrics.json")))
	got := normalizeStepEntries(t, fake.snapshot(), ids)

	// Verify exact start and done entries plus core siso.step fields.
	var gotStartDone []string
	stepEnds := make(map[string]*loggingpb.LogEntry)
	for _, line := range got {
		if !strings.Contains(line, " siso.step ") {
			gotStartDone = append(gotStartDone, line)
		}
	}
	wantStartDone := []string{
		`id(first) siso.log INFO "done err=<nil>" [id=id(first)]`,
		`id(first) siso.log INFO "touch first" [action=touch command=python3 ../../touch.py first description=touch first id=id(first) output0=out/siso/first span_name=touch]`,
		`id(second) siso.log INFO "done err=<nil>" [id=id(second)]`,
		`id(second) siso.log INFO "touch second" [action=touch command=python3 ../../touch.py second description=touch second id=id(second) output0=out/siso/second span_name=touch]`,
	}
	if diff := cmp.Diff(wantStartDone, gotStartDone); diff != "" {
		t.Errorf("Cloud Logging siso.log entries (-want +got):\n%s", diff)
	}

	for _, e := range fake.snapshot() {
		if e.HttpRequest == nil {
			continue
		}
		if name, ok := ids[e.Labels["id"]]; ok {
			stepEnds[name] = e
		}
	}
	for _, tc := range []struct {
		name    string
		output  string
		output0 string
		prev    string
	}{
		{"id(first)", "first", "out/siso/first", ""},
		{"id(second)", "second", "out/siso/second", "id(first)"},
	} {
		e := stepEnds[tc.name]
		if e == nil {
			t.Fatalf("missing siso.step entry for %s", tc.name)
		}
		if !strings.HasSuffix(e.LogName, "/siso.step") {
			t.Errorf("%s LogName = %q, want suffix /siso.step", tc.name, e.LogName)
		}
		if got := e.GetTextPayload(); got != "touch "+tc.output+" -> <nil>" {
			t.Errorf("%s payload = %q, want %q", tc.name, got, "touch "+tc.output+" -> <nil>")
		}
		if e.Severity != ltypepb.LogSeverity_INFO {
			t.Errorf("%s severity = %v, want INFO", tc.name, e.Severity)
		}
		if e.HttpRequest.RequestMethod != "POST" || e.HttpRequest.RequestUrl != "/step/touch/"+tc.output0 || e.HttpRequest.Status != 200 {
			t.Errorf("%s http_request = %+v, want POST /step/touch/%s 200", tc.name, e.HttpRequest, tc.output0)
		}
		if e.Labels["action"] != "touch" || e.Labels["output"] != tc.output || e.Labels["is_local"] != "true" || e.Labels["cmdhash"] == "" {
			t.Errorf("%s unexpected labels: %v", tc.name, e.Labels)
		}
		gotPrev := ids[e.Labels["prev"]]
		if gotPrev != tc.prev {
			t.Errorf("%s prev = %q (%q), want %q", tc.name, gotPrev, e.Labels["prev"], tc.prev)
		}
	}

	// Verify dual output wrote a regular siso.INFO file with step start, done, and end lines.
	infoName := "siso.INFO"
	if runtime.GOOS == "windows" {
		infoName = "siso.exe.INFO"
	}
	infoPath := filepath.Join(dir, "out/siso", infoName)
	fi, err := os.Lstat(infoPath)
	if err != nil {
		t.Fatalf("Lstat(%s): %v", infoPath, err)
	}
	if fi.Mode().Type() == fs.ModeSymlink {
		t.Errorf("%s is a symlink, want regular file", infoPath)
	}
	if _, err := os.Lstat(infoPath + ".redirected"); err == nil {
		t.Errorf("unexpected %s.redirected file", infoPath)
	}
	infoText := readFile(t, infoPath)
	for _, want := range []string{
		"siso log dir=",
		"touch first",
		"touch first -> <nil>",
		"touch second",
		"touch second -> <nil>",
		"done err=<nil>",
	} {
		if !strings.Contains(infoText, want) {
			t.Errorf("%s missing %q:\n%s", infoName, want, infoText)
		}
	}

	// Run a failing target against a fresh fake remote logger and verify status 400 + ERROR promotion.
	rlFail, fakeFail := newFakeRemoteLogger(ctx, t)
	runCtx = sisolog.WithRemote(ctx, rlFail)
	if err := runBuild("broken"); err == nil {
		t.Fatal("runBuild(broken) succeeded, want error")
	}
	if err := rlFail.Close(); err != nil {
		t.Fatalf("rlFail.Close: %v", err)
	}

	var failStep *loggingpb.LogEntry
	for _, e := range fakeFail.snapshot() {
		if e.HttpRequest != nil && e.Labels["output"] == "broken" {
			failStep = e
			break
		}
	}
	if failStep == nil {
		t.Fatal("missing siso.step entry for failing target 'broken'")
	}
	if failStep.HttpRequest.Status != 400 {
		t.Errorf("failing step HTTP status = %d, want 400", failStep.HttpRequest.Status)
	}
	if failStep.Severity != ltypepb.LogSeverity_ERROR {
		t.Errorf("failing step severity = %v, want ERROR", failStep.Severity)
	}
	if !strings.HasPrefix(failStep.GetTextPayload(), "fail broken -> ") {
		t.Errorf("failing step payload = %q, want prefix %q", failStep.GetTextPayload(), "fail broken -> ")
	}
}
