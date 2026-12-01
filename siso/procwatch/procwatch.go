// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package procwatch watches a target Windows process for hangs, captures a
// minidump, and optionally terminates it. On non-Windows platforms it is a
// no-op / returns errors.ErrUnsupported.
package procwatch

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

const (
	// DefaultExitCode is passed to Windows TerminateProcess when killing a hung
	// process (matching GNU timeout).
	DefaultExitCode = 124

	// DefaultDumpTimeout bounds Windows MiniDumpWriteDump so a wedged dbghelp
	// call cannot hang the observer indefinitely.
	DefaultDumpTimeout = 30 * time.Second

	// ExitHangDumpFilename is the Windows minidump written when Siso hangs on exit.
	ExitHangDumpFilename = "siso_exit_hang.dmp"
)

// Options configures a stuck-process watch invocation.
type Options struct {
	// PID is the target process ID to watch (required, > 0).
	PID int

	// Handle is an optional inherited Windows process handle for PID.
	// When set, it pins the kernel process object so PID reuse cannot occur.
	Handle uint64

	// Delay is how long to wait for the target to exit before capturing a dump.
	// If the target terminates before Delay elapses, Run exits immediately
	// without writing dumps or stderr output.
	Delay time.Duration

	// Kill terminates the target after writing the minidump and stderr summary.
	Kill bool

	// ExitCode is passed to TerminateProcess when Kill is true.
	// Defaults to DefaultExitCode (124) if <= 0.
	ExitCode int

	// DumpPath is an optional file path for the Windows minidump.
	DumpPath string

	// DumpTimeout bounds MiniDumpWriteDump. Defaults to DefaultDumpTimeout if <= 0.
	DumpTimeout time.Duration

	// Stderr receives the concise diagnostic summary. Defaults to os.Stderr.
	Stderr io.Writer
}

// Result summarizes the outcome of Run.
type Result struct {
	// ExitedBeforeDelay is true if the target exited before Delay elapsed (or
	// was already gone).
	ExitedBeforeDelay bool

	// DumpError is non-empty if minidump capture failed.
	DumpError string

	// DumpTimedOut is true if MiniDumpWriteDump exceeded DumpTimeout.
	// Callers on Windows should call HardExit so Go's ExitProcess cannot
	// deadlock against the stuck dbghelp worker thread.
	DumpTimedOut bool

	// Killed is true if Kill was requested and TerminateProcess was invoked on
	// a still-live target.
	Killed bool

	// KillError is non-empty if TerminateProcess failed on a still-live target.
	KillError string
}

// ExitObserverOptions configures StartExitObserver.
type ExitObserverOptions struct {
	// Executable overrides os.Executable() (mainly for tests).
	Executable string

	// Delay is how long the observer waits after launch before declaring a hang.
	// Defaults to 60s if <= 0.
	Delay time.Duration

	// LogDir is the directory where ExitHangDumpFilename is written on hang.
	LogDir string

	// ExitCode is passed to TerminateProcess on Windows. Defaults to 124.
	ExitCode int

	// Stderr is inherited by the observer so hang summaries appear in build logs.
	// Defaults to os.Stderr.
	Stderr io.Writer
}

// ClearExitHangArtifacts removes any stale exit-hang minidump from logDir so a
// subsequent clean build does not re-upload an artifact from an earlier hang.
func ClearExitHangArtifacts(logDir string) {
	if logDir == "" {
		return
	}
	_ = os.Remove(filepath.Join(logDir, ExitHangDumpFilename))
}

func exitObserverArgs(pid int, opts ExitObserverOptions, handle uint64) []string {
	delay := opts.Delay
	if delay <= 0 {
		delay = 60 * time.Second
	}
	exitCode := opts.ExitCode
	if exitCode <= 0 {
		exitCode = DefaultExitCode
	}
	args := []string{
		"check-stuck",
		"-pid", strconv.Itoa(pid),
		"-delay", delay.String(),
		"-kill",
		"-exit_code", strconv.Itoa(exitCode),
	}
	if handle != 0 {
		args = append(args, "-handle", strconv.FormatUint(handle, 10))
	}
	if opts.LogDir != "" {
		absLogDir, err := filepath.Abs(opts.LogDir)
		if err != nil {
			absLogDir = opts.LogDir
		}
		args = append(args, "-dump", filepath.Join(absLogDir, ExitHangDumpFilename))
	}
	return args
}
