// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ui

import (
	"fmt"
	"log/slog"
	"os"

	"golang.org/x/sys/windows"
)

var consoleMode uint32

// Init initializes the stdout settings.
// It enables virtual terminal processing for ANSI escape sequence.
func Init() {
	var mode uint32
	err := windows.GetConsoleMode(windows.Handle(os.Stdout.Fd()), &mode)
	if err != nil {
		slog.Warn("GetConsoleMode failed", "err", err)
		return
	}
	slog.Info("console mode", "mode", fmt.Sprintf("0x%x", mode))
	consoleMode = mode
	if mode&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING != 0 {
		return
	}
	mode |= windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING
	err = windows.SetConsoleMode(windows.Handle(os.Stdout.Fd()), mode)
	if err != nil {
		slog.Error("SetConsoleMode failed", "mode", fmt.Sprintf("0x%x", mode), "err", err)
	} else {
		slog.Info("set console mode", "mode", fmt.Sprintf("0x%x", mode))
	}
}

// Restore restores the stdout settings.
func Restore() {
	if consoleMode == 0 {
		return
	}
	err := windows.SetConsoleMode(windows.Handle(os.Stdout.Fd()), consoleMode)
	if err != nil {
		slog.Error("SetConsoleMode failed", "mode", fmt.Sprintf("0x%x", consoleMode), "err", err)
	}
}
