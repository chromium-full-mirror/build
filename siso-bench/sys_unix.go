// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build unix

package main

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"syscall"
)

// peakRSS returns the peak resident set size of the process (and its reaped
// descendants) in bytes.
func peakRSS(ps *os.ProcessState) (int64, bool) {
	ru, ok := ps.SysUsage().(*syscall.Rusage)
	if !ok || ru == nil {
		return 0, false
	}
	switch runtime.GOOS {
	case "darwin", "ios":
		// ru_maxrss is in bytes.
		return ru.Maxrss, true
	default:
		// ru_maxrss is in kilobytes.
		return ru.Maxrss * 1024, true
	}
}

// shellCommand returns a command that runs the given shell command with /bin/sh.
func shellCommand(ctx context.Context, command string) *exec.Cmd {
	return exec.CommandContext(ctx, "/bin/sh", "-c", command)
}
