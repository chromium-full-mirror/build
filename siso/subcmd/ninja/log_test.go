// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninja

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	log "github.com/golang/glog"

	"go.chromium.org/build/siso/auth/cred"
	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/build/ninjabuild"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/o11y/resultstore"
	sisopath "go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/subcmd/spawnhelper"
)

// TestMain lets the test binary act as the spawn helper when re-exec'd by
// Command.Run, instead of recursively running the test suite.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "spawn-helper" {
		c := spawnhelper.Cmd()
		fs := flag.NewFlagSet("spawn-helper", flag.ExitOnError)
		c.SetFlags(fs)
		_ = fs.Parse(os.Args[2:])
		os.Exit(int(c.Execute(context.Background(), fs)))
	}
	os.Exit(m.Run())
}

func TestInitLogWriters(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	buildPath := build.NewPath(dir, ".")

	c := &Command{
		logDir:             dir,
		failedCommandsFile: "siso_failed_commands.sh",
		outputLogFile:      "siso_output",
		explainFile:        "siso_explain",
		localexecLogFile:   "siso_localexec",
		metricsJSON:        "siso_metrics.json",
	}
	writers, done, err := c.initLogWriters(ctx, buildPath)
	if err != nil {
		t.Fatalf("initLogWriters: %v", err)
	}

	// Verify low-volume immediate-visibility logs use raw *os.File directly.
	if _, ok := writers.failedCommandsWriter.(*os.File); !ok {
		t.Errorf("failedCommandsWriter type = %T, want *os.File", writers.failedCommandsWriter)
	}
	if _, ok := writers.outputLogWriter.(*os.File); !ok {
		t.Errorf("outputLogWriter type = %T, want *os.File", writers.outputLogWriter)
	}

	// Verify high-volume per-step logs use *asyncWriter backed directly by *os.File.
	for name, w := range map[string]io.Writer{
		"explainWriter":      writers.explainWriter,
		"localexecLogWriter": writers.localexecLogWriter,
		"metricsJSONWriter":  writers.metricsJSONWriter,
	} {
		aw, ok := w.(*asyncWriter)
		if !ok {
			t.Fatalf("%s type = %T, want *asyncWriter", name, w)
		}
		if _, ok := aw.w.(*os.File); !ok {
			t.Errorf("%s backing writer type = %T, want *os.File", name, aw.w)
		}
	}

	// Verify direct writers make entries visible immediately before done runs.
	fmt.Fprintln(writers.outputLogWriter, "step output line")
	gotOut, err := os.ReadFile(filepath.Join(dir, "siso_output"))
	if err != nil {
		t.Fatalf("ReadFile(siso_output): %v", err)
	}
	if string(gotOut) != "step output line\n" {
		t.Errorf("siso_output before close = %q, want %q", gotOut, "step output line\n")
	}

	fmt.Fprintln(writers.failedCommandsWriter, "clang -c foo.cc")
	gotFailed, err := os.ReadFile(filepath.Join(dir, "siso_failed_commands.sh"))
	if err != nil {
		t.Fatalf("ReadFile(siso_failed_commands.sh): %v", err)
	}
	if !strings.Contains(string(gotFailed), "clang -c foo.cc\n") {
		t.Errorf("siso_failed_commands.sh before close = %q, want entry %q", gotFailed, "clang -c foo.cc\n")
	}

	// Verify async writers flush completely on done().
	fmt.Fprintln(writers.metricsJSONWriter, `{"action":"cxx"}`)
	fmt.Fprintln(writers.explainWriter, "output foo doesn't exist")
	fmt.Fprintln(writers.localexecLogWriter, "cmd: foo")

	var finalErr error
	done(&finalErr)
	if finalErr != nil {
		t.Fatalf("done returned error: %v", finalErr)
	}

	// Verify all writers reject writes after done() with os.ErrClosed.
	for name, w := range map[string]io.Writer{
		"failedCommandsWriter": writers.failedCommandsWriter,
		"outputLogWriter":      writers.outputLogWriter,
		"explainWriter":        writers.explainWriter,
		"localexecLogWriter":   writers.localexecLogWriter,
		"metricsJSONWriter":    writers.metricsJSONWriter,
	} {
		if _, err := io.WriteString(w, "late\n"); !errors.Is(err, os.ErrClosed) {
			t.Errorf("%s Write after done = %v, want %v", name, err, os.ErrClosed)
		}
	}

	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(dir, "siso_failed_commands.sh"))
		if err != nil {
			t.Fatalf("Stat(siso_failed_commands.sh): %v", err)
		}
		if fi.Mode().Perm() != 0755 {
			t.Errorf("siso_failed_commands.sh mode = %o, want 0755", fi.Mode().Perm())
		}
	}

	for name, want := range map[string]string{
		"siso_metrics.json": "{\"action\":\"cxx\"}\n",
		"siso_explain":      "output foo doesn't exist\n",
		"siso_localexec":    "cmd: foo\n",
	} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", name, err)
		}
		if string(got) != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestInitLogWriters_CloseMetricsIdempotent(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	buildPath := build.NewPath(dir, ".")

	c := &Command{
		logDir:           dir,
		localexecLogFile: "siso_localexec",
		metricsJSON:      "siso_metrics.json",
	}
	writers, done, err := c.initLogWriters(ctx, buildPath)
	if err != nil {
		t.Fatalf("initLogWriters: %v", err)
	}

	fmt.Fprintln(writers.metricsJSONWriter, `{"build_id":"early-close"}`)
	var finalErr error
	writers.closeMetrics(&finalErr)
	if finalErr != nil {
		t.Fatalf("closeMetrics returned error: %v", finalErr)
	}

	// Verify metricsJSONWriter is closed and flushed while other writers remain open.
	if _, err := io.WriteString(writers.metricsJSONWriter, "late\n"); !errors.Is(err, os.ErrClosed) {
		t.Errorf("metricsJSONWriter after closeMetrics = %v, want %v", err, os.ErrClosed)
	}
	gotMetrics, err := os.ReadFile(filepath.Join(dir, "siso_metrics.json"))
	if err != nil {
		t.Fatalf("ReadFile(siso_metrics.json): %v", err)
	}
	if want := "{\"build_id\":\"early-close\"}\n"; string(gotMetrics) != want {
		t.Errorf("siso_metrics.json = %q, want %q", gotMetrics, want)
	}
	if _, err := fmt.Fprintln(writers.localexecLogWriter, "cmd: still-open"); err != nil {
		t.Errorf("localexecLogWriter Write before done = %v, want nil", err)
	}

	// Calling done afterwards must not double-close siso_metrics.json.
	done(&finalErr)
	if finalErr != nil {
		t.Fatalf("done returned error after closeMetrics: %v", finalErr)
	}
	gotLocal, err := os.ReadFile(filepath.Join(dir, "siso_localexec"))
	if err != nil {
		t.Fatalf("ReadFile(siso_localexec): %v", err)
	}
	if want := "cmd: still-open\n"; string(gotLocal) != want {
		t.Errorf("siso_localexec = %q, want %q", gotLocal, want)
	}
}

func TestInitLogWriters_WriteErrorDoesNotFailBuild(t *testing.T) {
	var logBuf bytes.Buffer
	ctx := clog.NewContext(t.Context(), clog.FromContext(t.Context()).WithWriter(&logBuf))
	dir := t.TempDir()
	buildPath := build.NewPath(dir, ".")

	c := &Command{
		logDir:           dir,
		localexecLogFile: "siso_localexec",
		metricsJSON:      "siso_metrics.json",
	}
	writers, done, err := c.initLogWriters(ctx, buildPath)
	if err != nil {
		t.Fatalf("initLogWriters: %v", err)
	}

	// Replace the underlying writers before any write arrives so the async
	// goroutine fails the write while f.Close() still succeeds.
	errDiskFull := errors.New("disk full")
	writers.localexecLogWriter.(*asyncWriter).w = failingWriter{err: errDiskFull}
	writers.metricsJSONWriter.(*asyncWriter).w = failingWriter{err: errDiskFull}

	fmt.Fprintln(writers.localexecLogWriter, "cmd: foo")
	fmt.Fprintln(writers.metricsJSONWriter, `{"action":"cxx"}`)

	var finalErr error
	done(&finalErr)
	if finalErr != nil {
		t.Fatalf("done propagated async write error into build result: %v", finalErr)
	}
	gotLog := logBuf.String()
	for _, want := range []string{"failed to write", "siso_localexec", "siso_metrics.json", "disk full"} {
		if !strings.Contains(gotLog, want) {
			t.Errorf("clog output %q missing %q", gotLog, want)
		}
	}
}

func TestInitLogWriters_EmptyFailedCommands(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	buildPath := build.NewPath(dir, ".")

	c := &Command{
		logDir: dir,
	}
	writers, done, err := c.initLogWriters(ctx, buildPath)
	if err != nil {
		t.Fatalf("initLogWriters: %v", err)
	}
	if writers.failedCommandsWriter != nil {
		t.Errorf("expected nil failedCommandsWriter when flag is empty")
	}
	var finalErr error
	done(&finalErr)
	if finalErr != nil {
		t.Fatalf("done returned error: %v", finalErr)
	}
}

func TestSaveFailedTargetsAndCommand_EmptyFailedCommands(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{
			name: "success",
			err:  nil,
		},
		{
			name: "non_step_build_error",
			err:  ninjabuild.BuildError{Err: errors.New("context canceled")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logBuf bytes.Buffer
			ctx := clog.NewContext(t.Context(), clog.FromContext(t.Context()).WithWriter(&logBuf))
			dir := t.TempDir()
			c := &Command{
				logDir:             dir,
				stateDir:           dir,
				failedCommandsFile: "",
			}
			c.saveFailedTargetsAndCommand(ctx, tc.err, []string{"all"})
			if got := logBuf.String(); got != "" {
				t.Errorf("saveFailedTargetsAndCommand logged unexpected warning: %q", got)
			}
		})
	}
}

func TestRun_ResultStoreFlushesMetricsBeforeCleanup(t *testing.T) {
	// Ensure glog has initialized an INFO logfile so initLogDir/logSymlink succeeds.
	log.Infof("initializing glog INFO file for TestRun_ResultStoreFlushesMetricsBeforeCleanup")
	if names, err := log.Names("INFO"); err != nil {
		t.Fatalf("log.Names(INFO): %v", err)
	} else if len(names) == 0 {
		t.Fatal("log.Names(INFO) returned no log files")
	}

	setupTestBuildDir := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		cmd := "echo ok > $out"
		if runtime.GOOS == "windows" {
			cmd = "cmd.exe /c echo ok > $out"
		}
		buildNinja := fmt.Sprintf(`rule stamp
  command = %s
build out.txt: stamp
`, cmd)
		if err := os.WriteFile(filepath.Join(dir, "build.ninja"), []byte(buildNinja), 0644); err != nil {
			t.Fatalf("WriteFile(build.ninja): %v", err)
		}
		return dir
	}

	const testBuildID = "11111111-2222-3333-4444-555555555555"

	newTestCommand := func(t *testing.T, dir string, extraFlags ...string) *Command {
		t.Helper()
		t.Setenv("SISO_FSMONITOR", "")
		c := &Command{
			authOpts: func() cred.Options {
				return cred.Options{Type: "test"}
			},
			started: time.Now(),
		}
		fs := flag.NewFlagSet("ninja", flag.ContinueOnError)
		c.SetFlags(fs)
		args := append([]string{
			"-C", dir,
			"-log_dir", dir,
			"-state_dir", dir,
			"-offline=false",
			"-project=",
			"-reapi_address=",
			"-reapi_cas_address=",
			"-reapi_instance=",
			"-weights_file=",
			"-fast_nop=false",
			"-enable_resultstore=true",
			"-build_id", testBuildID,
			"-failure_summary", "siso_failed_summary",
		}, extraFlags...)
		if err := fs.Parse(args); err != nil {
			t.Fatalf("Parse(%v): %v", args, err)
		}
		c.Flags = fs
		return c
	}

	t.Run("metrics_closed_before_resultstore_cleanup", func(t *testing.T) {
		dir := setupTestBuildDir(t)
		t.Chdir(dir)

		var capturedWriters logWriters
		cleanupCalled := false
		var metricsErrAtCleanup error
		var explainErrAtCleanup error
		var metricsDataAtCleanup string

		c := newTestCommand(t, dir)
		c.initLogWritersHook = func(w logWriters) {
			capturedWriters = w
		}
		c.resultStoreSetup = func(ctx context.Context, _ string, buildPath *build.Path, _ resultstore.Properties, _ cred.Cred, hashFS *hashfs.HashFS, _ *reapi.Client) (*resultstore.Uploader, func(error), error) {
			return nil, func(error) {
				cleanupCalled = true
				_, metricsErrAtCleanup = io.WriteString(capturedWriters.metricsJSONWriter, "late\n")
				_, explainErrAtCleanup = io.WriteString(capturedWriters.explainWriter, "still open during resultstore cleanup\n")

				ents, err := hashFS.Entries(ctx, buildPath.AbsBase(), sisopath.Paths([]string{c.metricsJSON}))
				if err != nil {
					t.Errorf("hashFS.Entries(%q): %v", c.metricsJSON, err)
					return
				}
				if len(ents) != 1 || ents[0].Data.IsZero() {
					t.Errorf("hashFS.Entries(%q) = %+v, want 1 entry with data", c.metricsJSON, ents)
					return
				}
				rc, err := ents[0].Data.Open(ctx)
				if err != nil {
					t.Errorf("Data.Open(%q): %v", c.metricsJSON, err)
					return
				}
				defer rc.Close()
				data, err := io.ReadAll(rc)
				if err != nil {
					t.Errorf("ReadAll(%q): %v", c.metricsJSON, err)
					return
				}
				metricsDataAtCleanup = string(data)
			}, nil
		}

		if _, err := c.Run(t.Context()); err != nil {
			t.Fatalf("c.Run: %v", err)
		}
		if !cleanupCalled {
			t.Fatal("ResultStore cleanup was not called")
		}
		if !errors.Is(metricsErrAtCleanup, os.ErrClosed) {
			t.Errorf("metricsJSONWriter Write during ResultStore cleanup = %v, want %v", metricsErrAtCleanup, os.ErrClosed)
		}
		if explainErrAtCleanup != nil {
			t.Errorf("explainWriter Write during ResultStore cleanup = %v, want nil (done must not run early)", explainErrAtCleanup)
		}
		if !strings.Contains(metricsDataAtCleanup, `"build_id":"`+testBuildID+`"`) {
			t.Errorf("siso_metrics.json read by ResultStore = %q, want build summary with build_id %q", metricsDataAtCleanup, testBuildID)
		}
		if _, err := io.WriteString(capturedWriters.explainWriter, "after run\n"); !errors.Is(err, os.ErrClosed) {
			t.Errorf("explainWriter after Run = %v, want %v", err, os.ErrClosed)
		}
		if _, err := io.WriteString(capturedWriters.localexecLogWriter, "after run\n"); !errors.Is(err, os.ErrClosed) {
			t.Errorf("localexecLogWriter after Run = %v, want %v", err, os.ErrClosed)
		}
	})

	t.Run("failure_summary_still_runs_after_deps_log_wait", func(t *testing.T) {
		dir := setupTestBuildDir(t)
		t.Chdir(dir)
		// Create a regular file where initDepsLog expects a parent directory
		// so eg.Wait() fails with a mkdir error.
		blocker := filepath.Join(dir, "not-a-dir")
		if err := os.WriteFile(blocker, []byte("x"), 0644); err != nil {
			t.Fatalf("WriteFile(%s): %v", blocker, err)
		}

		var capturedWriters logWriters
		cleanupCalled := false
		var metricsErrAtCleanup error
		var summaryExistsAtCleanup bool

		c := newTestCommand(t, dir, "-deps_log", filepath.Join("not-a-dir", ".siso_deps"))
		c.initLogWritersHook = func(w logWriters) {
			capturedWriters = w
		}
		c.resultStoreSetup = func(context.Context, string, *build.Path, resultstore.Properties, cred.Cred, *hashfs.HashFS, *reapi.Client) (*resultstore.Uploader, func(error), error) {
			return nil, func(error) {
				cleanupCalled = true
				_, metricsErrAtCleanup = io.WriteString(capturedWriters.metricsJSONWriter, "late\n")
				_, err := os.Stat(filepath.Join(dir, "siso_failed_summary"))
				summaryExistsAtCleanup = err == nil
			}, nil
		}

		_, err := c.Run(t.Context())
		if err == nil {
			t.Fatal("c.Run succeeded with nonexistent deps_log directory, want error")
		}
		if !cleanupCalled {
			t.Fatal("ResultStore cleanup was not called")
		}
		if !errors.Is(metricsErrAtCleanup, os.ErrClosed) {
			t.Errorf("metricsJSONWriter Write during ResultStore cleanup = %v, want %v", metricsErrAtCleanup, os.ErrClosed)
		}
		if summaryExistsAtCleanup {
			t.Errorf("siso_failed_summary already existed during ResultStore cleanup; done must run after eg.Wait")
		}
		summary, err := os.ReadFile(filepath.Join(dir, "siso_failed_summary"))
		if err != nil {
			t.Fatalf("ReadFile(siso_failed_summary): %v", err)
		}
		if !strings.Contains(string(summary), "error:") {
			t.Errorf("siso_failed_summary = %q, want error entry from failed deps_log", summary)
		}
	})
}
