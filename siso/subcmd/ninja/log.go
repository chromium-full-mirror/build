// Copyright 2025 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninja

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/build/metadata"
	"go.chromium.org/build/siso/o11y/sisolog"
	"go.chromium.org/build/siso/toolsupport/reclientutil"
)

// logWriters holds writers for various logs that are written to over the
// course of the ninja build.
//
// Note that there are also other one-off logs that are not held here.
type logWriters struct {
	failureSummaryWriter io.Writer
	failedCommandsWriter io.Writer
	outputLogWriter      io.Writer
	explainWriter        io.Writer
	localexecLogWriter   io.Writer
	metricsJSONWriter    io.Writer
	closeMetricsJSON     cleanupFunc
}

// closeMetrics drains and closes metricsJSONWriter once, so callers like
// ResultStore cleanup can read siso_metrics.json before final log cleanup runs.
func (w *logWriters) closeMetrics(errp *error) {
	if w.closeMetricsJSON != nil {
		w.closeMetricsJSON(errp)
	}
}

// File name of siso result file.
const sisoResultFilename = "siso_result.json"

// SisoResult contains siso result information.
type SisoResult struct {
	Code         int    `json:"code,omitzero"`
	InfraFailure bool   `json:"infra_failure,omitzero"`
	Message      string `json:"message,omitempty"`
}

func (c *Command) rotateSisoResult(ctx context.Context) {
	rotateFiles(ctx, filepath.Join(c.logDir, sisoResultFilename))
}

func (c *Command) writeSisoResult(result SisoResult) error {
	buf, err := json.MarshalIndent(result, "", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(c.logDir, sisoResultFilename), buf, 0644)
}

type failureSummaryWriter struct {
	mu       sync.Mutex
	filename string
}

func (w *failureSummaryWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	f, err := os.OpenFile(w.filename, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, err
	}
	n, err := f.Write(data)
	cerr := f.Close()
	if err == nil {
		err = cerr
	}
	return n, err
}

type cleanupFunc func(*error)

func (c *Command) initLogWriters(ctx context.Context, buildPath *build.Path) (writers logWriters, _ cleanupFunc, err error) {
	var dones []cleanupFunc
	var done cleanupFunc
	defer func() {
		if err != nil {
			var cerr error
			for _, done := range slices.Backward(dones) {
				done(&cerr)
			}
		}
	}()

	if fname := c.logFilename(c.failureSummaryFile, ""); fname != "" {
		writers.failureSummaryWriter = &failureSummaryWriter{
			filename: fname,
		}
	}

	writers.failedCommandsWriter, done, err = c.logWriter(ctx, c.failedCommandsFile)
	if err != nil {
		return writers, nil, err
	}
	dones = append(dones, done)
	if writers.failedCommandsWriter != nil {
		newline := "\n"
		if runtime.GOOS != "windows" {
			if f, ok := writers.failedCommandsWriter.(*os.File); ok {
				err = f.Chmod(0755)
				if err != nil {
					return writers, nil, err
				}
			}
			fmt.Fprintf(writers.failedCommandsWriter, "#!/bin/sh\n")
			fmt.Fprintf(writers.failedCommandsWriter, "set -ve\n")
		} else {
			newline = "\r\n"
		}
		fmt.Fprintf(writers.failedCommandsWriter, "cd %s%s", buildPath.AbsBase(), newline)
	}
	writers.outputLogWriter, done, err = c.logWriter(ctx, c.outputLogFile)
	if err != nil {
		return writers, nil, err
	}
	dones = append(dones, done)

	writers.explainWriter, done, err = c.asyncLogWriter(ctx, c.explainFile)
	if err != nil {
		return writers, nil, err
	}
	dones = append(dones, done)
	if c.debugMode.Explain {
		if writers.explainWriter == nil {
			writers.explainWriter = newExplainWriter(os.Stderr, "")
		} else {
			writers.explainWriter = io.MultiWriter(newExplainWriter(os.Stderr, c.logFilename(c.explainFile, c.startDir)), writers.explainWriter)
		}
	}

	writers.localexecLogWriter, done, err = c.asyncLogWriter(ctx, c.localexecLogFile)
	if err != nil {
		return writers, nil, err
	}
	dones = append(dones, done)

	writers.metricsJSONWriter, done, err = c.asyncLogWriter(ctx, c.metricsJSON)
	if err != nil {
		return writers, nil, err
	}
	var closeMetricsOnce sync.Once
	metricsDone := done
	closeMetrics := func(errp *error) {
		closeMetricsOnce.Do(func() {
			metricsDone(errp)
		})
	}
	writers.closeMetricsJSON = closeMetrics
	dones = append(dones, closeMetrics)

	return writers, func(errp *error) {
		for _, done := range slices.Backward(dones) {
			done(errp)
		}
		if writers.failureSummaryWriter != nil && *errp != nil {
			fmt.Fprintf(writers.failureSummaryWriter, "error: %v\n", *errp)
		}
	}, nil
}

func (c *Command) initLogDir(ctx context.Context) (func() error, error) {
	if !filepath.IsAbs(c.logDir) {
		logDir, err := filepath.Abs(c.logDir)
		if err != nil {
			return nil, fmt.Errorf("abspath for log dir: %w", err)
		}
		c.logDir = logDir
	}
	err := os.MkdirAll(c.logDir, 0755)
	if err != nil {
		return nil, err
	}
	return c.initInfoLog(ctx)
}

// infoLogFilename returns the filename of Siso's diagnostic info log (siso.INFO).
func (c *Command) infoLogFilename() string {
	logFilename := "siso.INFO"
	if runtime.GOOS == "windows" {
		logFilename = "siso.exe.INFO"
	}
	dir := c.logDir
	if c.infoLogDir != "" {
		dir = c.infoLogDir
	}
	return filepath.Join(dir, logFilename)
}

func rotateFiles(ctx context.Context, fname string) {
	ext := filepath.Ext(fname)
	fnameBase := strings.TrimSuffix(fname, ext)

	oldestFilename := fmt.Sprintf("%s.9%s", fnameBase, ext)
	fi, err := os.Lstat(oldestFilename)
	if err == nil && fi.Mode().Type() == fs.ModeSymlink {
		target, err := os.Readlink(oldestFilename)
		if err == nil {
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(oldestFilename), target)
			}
			err = os.Remove(target)
			slog.InfoContext(ctx, "remove oldest log", "target", target, "err", err)
		}
	}
	// oldestFilename itself will be replaced with <base>.8<ext>.
	for i := 8; i >= 0; i-- {
		err := os.Rename(
			fmt.Sprintf("%s.%d%s", fnameBase, i, ext),
			fmt.Sprintf("%s.%d%s", fnameBase, i+1, ext))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.WarnContext(ctx, "rotate log failed", "file", fname, "from", i, "to", i+1, "err", err)
		}
	}
	err = os.Rename(fname, fmt.Sprintf("%s.0%s", fnameBase, ext))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.WarnContext(ctx, "rotate log to .0 failed", "file", fname, "err", err)
	}
}

func (c *Command) initInfoLog(ctx context.Context) (func() error, error) {
	if sisolog.LogToStderr() {
		return func() error { return nil }, nil
	}
	// When top-level -log_dir is used outside the .siso_lock-protected outdir,
	// open a unique per-invocation file so concurrent builds targeting different
	// outdirs do not collide or truncate each other's log on Windows.
	if c.infoLogDir != "" {
		if err := os.MkdirAll(c.infoLogDir, 0755); err != nil {
			return nil, err
		}
		logFilename, closeLog, err := sisolog.CreateLocalLogFile(c.infoLogDir, "siso_ninja.*.INFO")
		if err != nil {
			return nil, fmt.Errorf("failed to create log file in %s: %w", c.infoLogDir, err)
		}
		slog.InfoContext(ctx, "logfile initialized", "file", logFilename)
		c.sisoInfoLog = logFilename
		return closeLog, nil
	}
	logFilename := c.infoLogFilename()
	if err := os.MkdirAll(filepath.Dir(logFilename), 0755); err != nil {
		return nil, err
	}
	// Remove any stale pre-upgrade Windows .redirected pointer so siso report
	// does not shadow the live regular siso.exe.INFO file.
	if err := os.Remove(logFilename + ".redirected"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.WarnContext(ctx, "remove stale redirected log failed", "file", logFilename+".redirected", "err", err)
	}
	rotateFiles(ctx, logFilename)
	closeLog, err := sisolog.SetLocalLogFile(logFilename)
	if err != nil {
		return nil, fmt.Errorf("failed to create %s: %w", logFilename, err)
	}
	slog.InfoContext(ctx, "logfile initialized", "file", logFilename)
	c.sisoInfoLog = filepath.Base(logFilename)
	return closeLog, nil
}

// logFilename returns siso's log filename relative to startDir, or absolute path.
func (c *Command) logFilename(fname, startDir string) string {
	if fname == "" {
		return ""
	}
	if !filepath.IsAbs(fname) {
		fname = filepath.Join(c.logDir, fname)
	}
	if startDir == "" {
		return fname
	}
	rel, err := filepath.Rel(startDir, fname)
	if err != nil || !filepath.IsLocal(rel) {
		return fname
	}
	return "." + string(os.PathSeparator) + rel
}

func (c *Command) logWriter(ctx context.Context, fname string) (io.Writer, func(errp *error), error) {
	fname = c.logFilename(fname, "")
	if fname == "" {
		return nil, func(*error) {}, nil
	}
	rotateFiles(ctx, fname)
	f, err := os.Create(fname)
	if err != nil {
		return nil, func(*error) {}, err
	}
	return f, func(errp *error) {
		slog.InfoContext(ctx, "close log writer", "file", fname)
		cerr := f.Close()
		if *errp == nil {
			*errp = cerr
		}
	}, nil
}

// asyncLogWriter is like logWriter, but its writer doesn't wait for the
// file, so that steps don't wait for each other's lines.
func (c *Command) asyncLogWriter(ctx context.Context, fname string) (io.Writer, func(errp *error), error) {
	w, done, err := c.logWriter(ctx, fname)
	if err != nil || w == nil {
		return w, done, err
	}
	logPath := c.logFilename(fname, "")
	aw := newAsyncWriter(w, maxPendingLog)
	return aw, func(errp *error) {
		if err := aw.Close(); err != nil {
			slog.WarnContext(ctx, "failed to write log", "file", logPath, "err", err)
		}
		done(errp)
	}, nil
}

func (c *Command) setupCrashOutput(ctx context.Context) (func(), error) {
	fname := c.logFilename("siso_crash", "")
	rotateFiles(ctx, fname)
	crashFile, err := os.Create(fname)
	if err != nil {
		return nil, err
	}
	err = debug.SetCrashOutput(crashFile, debug.CrashOptions{})
	if err != nil {
		return nil, err
	}
	return func() { debug.SetCrashOutput(nil, debug.CrashOptions{}) }, crashFile.Close()
}

func (c *Command) writeInvocationInfo(ctx context.Context, metricsLabels map[string]string, targets []string) error {
	fname := c.logFilename(c.invocationJSON, "")
	if fname == "" {
		return nil
	}
	rotateFiles(ctx, fname)

	var cmdArgs []string
	if len(os.Args) > 1 {
		cmdArgs = os.Args[1:]
	}

	info := metadata.InvocationInfo{
		SisoVersion:        c.version,
		StartTime:          c.started,
		BuildID:            c.buildID,
		Targets:            targets,
		CommandLineArgs:    cmdArgs,
		MetricsLabels:      metricsLabels,
		EnabledExperiments: build.EnabledExperiments(),
		Machine:            metadata.GatherMachineInfo(ctx),
	}
	if err := c.reopt.CheckValid(); err == nil {
		info.REAPIInstance = c.reopt.Instance
	}

	j, err := json.Marshal(info)
	if err != nil {
		return err
	}
	return os.WriteFile(fname, j, 0644)
}

func (c *Command) cleanupReclientMetrics(ctx context.Context) {
	for _, f := range []string{"rbe_metrics.pb", "rbe_metrics.txt"} {
		file := path.Join(c.logDir, f)
		err := os.Remove(file)
		if err == nil {
			slog.InfoContext(ctx, "removed reclient metrics", "file", file)
		} else {
			if errors.Is(err, os.ErrNotExist) {
				slog.InfoContext(ctx, "reclient metrics file does not exist", "file", file)
			} else {
				slog.WarnContext(ctx, "failed to remove reclient metrics", "file", file, "err", err)
			}
		}
	}
}

func (c *Command) writeReclientMetrics(dur time.Duration, stats build.Stats) error {
	m := reclientutil.RBEBuildMetrics(c.buildID, c.version, dur, stats)
	mb, err := proto.Marshal(m)
	if err != nil {
		return fmt.Errorf("failed to marshal RBE build metrics. %w", err)
	}
	if err := os.WriteFile(path.Join(c.logDir, "rbe_metrics.pb"), mb, 0644); err != nil {
		return fmt.Errorf("failed to write iRBE build metrics. %w", err)
	}
	opts := prototext.MarshalOptions{
		Multiline: true,
		Indent:    "  ",
	}
	mt, err := opts.Marshal(m)
	if err != nil {
		return fmt.Errorf("failed to marshal RBE build metrics. %w", err)
	}
	if err := os.WriteFile(path.Join(c.logDir, "rbe_metrics.txt"), mt, 0644); err != nil {
		return fmt.Errorf("failed to write iRBE build metrics. %w", err)
	}
	return nil
}
