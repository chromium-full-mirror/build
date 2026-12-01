// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build windows

package main

import (
	"context"
	"os"
	"os/exec"
)

// peakRSS is not supported on this platform yet.
func peakRSS(ps *os.ProcessState) (int64, bool) {
	return 0, false
}

// shellCommand returns a command that runs the given shell command with cmd.exe.
func shellCommand(ctx context.Context, command string) *exec.Cmd {
	return exec.CommandContext(ctx, "cmd.exe", "/c", command)
}
