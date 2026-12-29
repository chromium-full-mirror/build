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
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"

	"go.chromium.org/build/siso/auth/cred"
	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/build/ninjabuild"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/o11y/resultstore"
	"go.chromium.org/build/siso/o11y/sisolog"
	sisopath "go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/procwatch"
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
	ctx := sisolog.WithWriter(t.Context(), &logBuf)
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
			t.Errorf("log output %q missing %q", gotLog, want)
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
			ctx := sisolog.WithWriter(t.Context(), &logBuf)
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

// TestInitLogDir verifies initLogDir creates siso.INFO directly as a regular
// file (not a symlink), rotates previous logs, and captures slog output.
func TestInitLogDir(t *testing.T) {
	origLogToStderr := sisolog.LogToStderr()
	sisolog.SetLogToStderr(false)
	t.Cleanup(func() { sisolog.SetLogToStderr(origLogToStderr) })

	ctx := t.Context()
	dir := t.TempDir()

	// Seed an existing info log and a stale Windows .redirected pointer to
	// verify rotation to .0 and stale pointer cleanup.
	c := &Command{}
	c.logDir = dir
	infoPath := c.infoLogFilename()
	if err := os.WriteFile(infoPath, []byte("previous build\n"), 0644); err != nil {
		t.Fatalf("WriteFile(%s): %v", infoPath, err)
	}
	if err := os.WriteFile(infoPath+".redirected", []byte("/stale/glog.INFO"), 0644); err != nil {
		t.Fatalf("WriteFile(%s.redirected): %v", infoPath, err)
	}

	closeInfoLog, err := c.initLogDir(ctx)
	if err != nil {
		t.Fatalf("initLogDir: %v", err)
	}
	t.Cleanup(func() { _ = closeInfoLog() })

	slog.InfoContext(ctx, "hello from slog", "step", "compile")
	slog.WarnContext(ctx, "warn from slog", "code", 42)

	if err := closeInfoLog(); err != nil {
		t.Fatalf("closeInfoLog: %v", err)
	}

	// Verify siso.INFO is a regular file (not a symlink) and no .redirected file was written.
	fi, err := os.Lstat(infoPath)
	if err != nil {
		t.Fatalf("Lstat(%s): %v", infoPath, err)
	}
	if fi.Mode().Type() == fs.ModeSymlink {
		t.Errorf("%s is a symlink, want regular file", infoPath)
	}
	if _, err := os.Lstat(infoPath + ".redirected"); err == nil {
		t.Errorf("unexpected %s.redirected file created", infoPath)
	}
	if c.sisoInfoLog != filepath.Base(infoPath) {
		t.Errorf("c.sisoInfoLog = %q, want %q", c.sisoInfoLog, filepath.Base(infoPath))
	}

	// Verify rotated .0 log retained the prior build's content.
	ext := filepath.Ext(infoPath)
	rotatedPath := strings.TrimSuffix(infoPath, ext) + ".0" + ext
	rotated, err := os.ReadFile(rotatedPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", rotatedPath, err)
	}
	if string(rotated) != "previous build\n" {
		t.Errorf("rotated log = %q, want %q", rotated, "previous build\n")
	}

	// Verify current siso.INFO captured slog lines.
	got, err := os.ReadFile(infoPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", infoPath, err)
	}
	for _, want := range []string{"hello from slog step=compile", "warn from slog code=42"} {
		if !strings.Contains(string(got), want) {
			t.Errorf("%s missing %q:\n%s", infoPath, want, got)
		}
	}

	// Dry-run invocations rotate and write siso.INFO just like the other
	// siso_* logs so confirm no-op does not re-upload a stale siso.INFO.
	dryCmd := &Command{logDir: dir, dryRun: true}
	closeDry, err := dryCmd.initLogDir(ctx)
	if err != nil {
		t.Fatalf("initLogDir(dryRun): %v", err)
	}
	t.Cleanup(func() { _ = closeDry() })
	slog.InfoContext(ctx, "dry-run diagnostic")
	if err := closeDry(); err != nil {
		t.Fatalf("closeDry: %v", err)
	}
	if dryCmd.sisoInfoLog != filepath.Base(infoPath) {
		t.Errorf("dryCmd.sisoInfoLog = %q, want %q", dryCmd.sisoInfoLog, filepath.Base(infoPath))
	}
	afterDry, err := os.ReadFile(infoPath)
	if err != nil {
		t.Fatalf("ReadFile(%s) after dryRun: %v", infoPath, err)
	}
	if !strings.Contains(string(afterDry), "dry-run diagnostic") {
		t.Errorf("%s after dryRun missing expected line:\n%s", infoPath, afterDry)
	}
	rotatedAfterDry, err := os.ReadFile(rotatedPath)
	if err != nil {
		t.Fatalf("ReadFile(%s) after dryRun: %v", rotatedPath, err)
	}
	if string(rotatedAfterDry) != string(got) {
		t.Errorf("rotated %s after dryRun did not preserve prior log:\ngot:  %q\nwant: %q", rotatedPath, rotatedAfterDry, got)
	}
}

// TestInitLogDirLogToStderr verifies initLogDir does not create siso.INFO or
// rotate existing siso.INFO files when -logtostderr is enabled.
func TestInitLogDirLogToStderr(t *testing.T) {
	origLogToStderr := sisolog.LogToStderr()
	sisolog.SetLogToStderr(true)
	t.Cleanup(func() { sisolog.SetLogToStderr(origLogToStderr) })

	ctx := t.Context()

	// Empty log directory: initLogDir must not create a 0-byte siso.INFO.
	emptyDir := t.TempDir()
	c1 := &Command{logDir: emptyDir}
	close1, err := c1.initLogDir(ctx)
	if err != nil {
		t.Fatalf("initLogDir(emptyDir): %v", err)
	}
	if err := close1(); err != nil {
		t.Fatalf("close1: %v", err)
	}
	if c1.sisoInfoLog != "" {
		t.Errorf("c1.sisoInfoLog = %q, want empty", c1.sisoInfoLog)
	}
	if _, err := os.Lstat(c1.infoLogFilename()); !os.IsNotExist(err) {
		t.Errorf("Lstat(%s) err = %v, want os.ErrNotExist", c1.infoLogFilename(), err)
	}

	// Directory with existing siso.INFO: initLogDir must leave it unrotated and intact.
	existingDir := t.TempDir()
	c2 := &Command{logDir: existingDir}
	infoPath := c2.infoLogFilename()
	const prior = "prior build log\n"
	if err := os.WriteFile(infoPath, []byte(prior), 0644); err != nil {
		t.Fatalf("WriteFile(%s): %v", infoPath, err)
	}
	close2, err := c2.initLogDir(ctx)
	if err != nil {
		t.Fatalf("initLogDir(existingDir): %v", err)
	}
	if err := close2(); err != nil {
		t.Fatalf("close2: %v", err)
	}
	got, err := os.ReadFile(infoPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", infoPath, err)
	}
	if string(got) != prior {
		t.Errorf("existing %s = %q, want %q", infoPath, got, prior)
	}
	ext := filepath.Ext(infoPath)
	rotatedPath := strings.TrimSuffix(infoPath, ext) + ".0" + ext
	if _, err := os.Lstat(rotatedPath); !os.IsNotExist(err) {
		t.Errorf("Lstat(%s) err = %v, want os.ErrNotExist (must not rotate)", rotatedPath, err)
	}
}

// TestInitLogDirTopLevelFallback verifies that top-level -log_dir is used for
// siso.INFO when ninja's own -log_dir flag is unset, while ninja's -log_dir
// takes precedence when both are set.
func TestInitLogDirTopLevelFallback(t *testing.T) {
	origLogToStderr := sisolog.LogToStderr()
	origLogDir := sisolog.LogDir()
	sisolog.SetLogToStderr(false)
	t.Cleanup(func() {
		sisolog.SetLogToStderr(origLogToStderr)
		sisolog.SetLogDir(origLogDir)
	})

	ctx := t.Context()
	topDir := filepath.Join(t.TempDir(), "top-logs")
	buildDir := t.TempDir()
	sisolog.SetLogDir(topDir)

	// Without ninja -log_dir, infoLogDir falls back to top-level -log_dir and
	// opens a unique per-invocation file so concurrent outdirs do not collide.
	c := &Command{logDir: buildDir, infoLogDir: topDir}
	close1, err := c.initLogDir(ctx)
	if err != nil {
		t.Fatalf("initLogDir(topDir fallback): %v", err)
	}
	slog.InfoContext(ctx, "written to top-level log dir")
	if err := close1(); err != nil {
		t.Fatalf("close1: %v", err)
	}

	if filepath.Dir(c.sisoInfoLog) != topDir {
		t.Errorf("c.sisoInfoLog dir = %q, want %q (path=%q)", filepath.Dir(c.sisoInfoLog), topDir, c.sisoInfoLog)
	}
	if !strings.HasPrefix(filepath.Base(c.sisoInfoLog), "siso_ninja.") || !strings.HasSuffix(c.sisoInfoLog, ".INFO") {
		t.Errorf("c.sisoInfoLog = %q, want siso_ninja.*.INFO", c.sisoInfoLog)
	}
	got, err := os.ReadFile(c.sisoInfoLog)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", c.sisoInfoLog, err)
	}
	if !strings.Contains(string(got), "written to top-level log dir") {
		t.Errorf("%s missing expected line:\n%s", c.sisoInfoLog, got)
	}
	cOther := &Command{logDir: buildDir, infoLogDir: topDir}
	closeOther, err := cOther.initLogDir(ctx)
	if err != nil {
		t.Fatalf("second initLogDir(topDir fallback): %v", err)
	}
	if err := closeOther(); err != nil {
		t.Fatalf("closeOther: %v", err)
	}
	if cOther.sisoInfoLog == c.sisoInfoLog {
		t.Errorf("second invocation reused %q, want unique file", cOther.sisoInfoLog)
	}
	if _, err := os.Lstat(filepath.Join(buildDir, filepath.Base(c.infoLogFilename()))); !os.IsNotExist(err) {
		t.Errorf("unexpected info log created in buildDir (err=%v)", err)
	}

	// With ninja -log_dir set, Execute leaves infoLogDir empty so ninja's -log_dir wins.
	// Run each Execute case in a subtest that calls t.Chdir before Execute so
	// t.Chdir captures the original working directory outside t.TempDir().
	t.Run("ninja_log_dir_wins", func(t *testing.T) {
		topDir2 := t.TempDir()
		ninjaDir := t.TempDir()
		buildDir2 := t.TempDir()
		if err := os.WriteFile(filepath.Join(buildDir2, "build.ninja"), []byte(""), 0644); err != nil {
			t.Fatalf("WriteFile(build.ninja): %v", err)
		}
		t.Chdir(buildDir2)
		sisolog.SetLogDir(topDir2)
		t.Setenv("SISO_FSMONITOR", "")
		c2 := &Command{
			authOpts: func() cred.Options { return cred.Options{Type: "test"} },
		}
		fs := flag.NewFlagSet("ninja", flag.ContinueOnError)
		c2.SetFlags(fs)
		if err := fs.Parse([]string{"-C", buildDir2, "-log_dir", ninjaDir, "-offline=true", "-fast_nop=false", "-weights_file="}); err != nil {
			t.Fatalf("fs.Parse: %v", err)
		}
		if status := c2.Execute(ctx, fs); status != 0 {
			t.Fatalf("c2.Execute = %v, want 0", status)
		}
		if c2.logDir != ninjaDir || c2.infoLogDir != "" {
			t.Errorf("with ninja -log_dir: logDir=%q infoLogDir=%q, want %q and empty", c2.logDir, c2.infoLogDir, ninjaDir)
		}
		wantNinjaInfo := filepath.Join(ninjaDir, filepath.Base(c2.infoLogFilename()))
		if got := c2.infoLogFilename(); got != wantNinjaInfo {
			t.Errorf("c2.infoLogFilename() = %q, want %q", got, wantNinjaInfo)
		}
		if c2.sisoInfoLog != filepath.Base(wantNinjaInfo) {
			t.Errorf("c2.sisoInfoLog = %q, want %q", c2.sisoInfoLog, filepath.Base(wantNinjaInfo))
		}
		if _, err := os.Stat(wantNinjaInfo); err != nil {
			t.Errorf("Stat(%s): %v", wantNinjaInfo, err)
		}
		entries, err := os.ReadDir(topDir2)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", topDir2, err)
		}
		if len(entries) != 0 {
			t.Errorf("unexpected files in topDir2: %v", entries)
		}
	})

	// Execute with a relative top-level -log_dir and -C <buildDir> (without
	// ninja's own -log_dir) resolves top-level -log_dir before chdir into -C.
	t.Run("relative_top_log_dir", func(t *testing.T) {
		rootDir := t.TempDir()
		outDir := filepath.Join(rootDir, "out")
		if err := os.MkdirAll(outDir, 0755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", outDir, err)
		}
		if err := os.WriteFile(filepath.Join(outDir, "build.ninja"), []byte(""), 0644); err != nil {
			t.Fatalf("WriteFile(build.ninja): %v", err)
		}
		t.Chdir(rootDir)
		sisolog.SetLogDir("rel-top-logs")
		t.Setenv("SISO_FSMONITOR", "")
		c3 := &Command{
			authOpts: func() cred.Options { return cred.Options{Type: "test"} },
		}
		fs3 := flag.NewFlagSet("ninja", flag.ContinueOnError)
		c3.SetFlags(fs3)
		if err := fs3.Parse([]string{"-C", "out", "-offline=true", "-fast_nop=false", "-weights_file="}); err != nil {
			t.Fatalf("fs3.Parse: %v", err)
		}
		if status := c3.Execute(ctx, fs3); status != 0 {
			t.Fatalf("c3.Execute = %v, want 0", status)
		}
		wantTopDir := filepath.Join(rootDir, "rel-top-logs")
		if filepath.Dir(c3.sisoInfoLog) != wantTopDir {
			t.Errorf("c3.sisoInfoLog dir = %q, want %q (path=%q)", filepath.Dir(c3.sisoInfoLog), wantTopDir, c3.sisoInfoLog)
		}
		if _, err := os.Stat(c3.sisoInfoLog); err != nil {
			t.Errorf("Stat(%s): %v", c3.sisoInfoLog, err)
		}
		if _, err := os.Stat(filepath.Join(outDir, filepath.Base(c3.infoLogFilename()))); !os.IsNotExist(err) {
			t.Errorf("unexpected info log in outDir (err=%v)", err)
		}
	})

	// Execute keeps siso.INFO open across postRun and startExitObserver so
	// post-Run warnings and errors reach siso.INFO before closing.
	t.Run("post_run_logs_in_info", func(t *testing.T) {
		build.SetExperimentForTest("exit-observer")
		t.Cleanup(func() { build.SetExperimentForTest("") })

		buildDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(buildDir, "build.ninja"), []byte(""), 0644); err != nil {
			t.Fatalf("WriteFile(build.ninja): %v", err)
		}
		t.Chdir(buildDir)
		sisolog.SetLogDir("")
		t.Setenv("SISO_FSMONITOR", "")
		c4 := &Command{
			authOpts: func() cred.Options { return cred.Options{Type: "test"} },
			exitObserverStart: func(context.Context, procwatch.ExitObserverOptions) error {
				return errors.New("observer boom")
			},
		}
		fs4 := flag.NewFlagSet("ninja", flag.ContinueOnError)
		c4.SetFlags(fs4)
		if err := fs4.Parse([]string{"-C", buildDir, "-offline=true", "-fast_nop=false", "-weights_file="}); err != nil {
			t.Fatalf("fs4.Parse: %v", err)
		}
		if status := c4.Execute(ctx, fs4); status != 0 {
			t.Fatalf("c4.Execute = %v, want 0", status)
		}
		infoPath := c4.infoLogFilename()
		infoBytes, err := os.ReadFile(infoPath)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", infoPath, err)
		}
		if !strings.Contains(string(infoBytes), "observer boom") {
			t.Errorf("%s missing startExitObserver warning:\n%s", infoPath, infoBytes)
		}
	})
}

// TestInitCloudLoggingOTLPAndFallback verifies that initCloudLogging uses OTLP
// without dialing direct Cloud Logging when collectorAddress is valid, and
// logs a fallback warning before attempting direct Cloud Logging when OTLP fails.
func TestInitCloudLoggingOTLPAndFallback(t *testing.T) {
	ctx := t.Context()

	// Start a local gRPC server so OTLP shutdown returns immediately without
	// waiting on retry backoff.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srv := grpc.NewServer()
	go func() {
		_ = srv.Serve(lis)
	}()
	t.Cleanup(func() {
		srv.Stop()
		_ = lis.Close()
	})

	var startupBuf bytes.Buffer
	c := &Command{
		buildID:          "build-123",
		jobID:            "job-456",
		collectorAddress: lis.Addr().String(),
	}
	_, loggerURL, done, err := c.initCloudLogging(sisolog.WithWriter(ctx, &startupBuf), "test-project", "test-ns", cred.Cred{})
	if err != nil {
		t.Fatalf("initCloudLogging(OTLP): %v", err)
	}
	done()
	if !strings.Contains(loggerURL, "project=test-project") || !strings.Contains(loggerURL, "task_id/build-123") {
		t.Errorf("loggerURL = %q, want test-project and task_id/build-123", loggerURL)
	}
	if !strings.Contains(startupBuf.String(), "enable cloud logging") {
		t.Errorf("startup writer missing enable cloud logging:\n%s", startupBuf.String())
	}

	// Invalid collectorAddress logs a fallback warning via ctx before attempting direct Cloud Logging.
	var fallbackBuf bytes.Buffer
	cancelCtx, cancel := context.WithCancel(sisolog.WithWriter(ctx, &fallbackBuf))
	cancel()
	cFallback := &Command{
		buildID:          "build-fallback",
		jobID:            "job-fallback",
		collectorAddress: "%",
	}
	_, _, _, err = cFallback.initCloudLogging(cancelCtx, "test-project", "test-ns", cred.Cred{})
	if err == nil {
		t.Fatal("initCloudLogging(fallback with canceled ctx) succeeded, want error")
	}
	if !strings.Contains(fallbackBuf.String(), "OTEL collector init failed, falling back to direct cloud logging") {
		t.Errorf("fallback writer missing OTLP fallback warning:\n%s", fallbackBuf.String())
	}
}
