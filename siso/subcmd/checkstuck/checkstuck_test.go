// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package checkstuck

import (
	"flag"
	"os"
	"runtime"
	"strconv"
	"testing"

	"github.com/google/subcommands"
)

func TestExecute_InvalidPID(t *testing.T) {
	c := Cmd()
	fs := flag.NewFlagSet("check-stuck", flag.ContinueOnError)
	c.SetFlags(fs)
	if err := fs.Parse([]string{"-delay=1s"}); err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := c.Execute(t.Context(), fs); got != subcommands.ExitUsageError {
		t.Errorf("Execute() = %v, want ExitUsageError", got)
	}
}

func TestExecute_SelfNoDump(t *testing.T) {
	c := Cmd()
	fs := flag.NewFlagSet("check-stuck", flag.ContinueOnError)
	c.SetFlags(fs)
	if err := fs.Parse([]string{"-pid=" + strconv.Itoa(os.Getpid()), "-delay=0s"}); err != nil {
		t.Fatalf("Parse: %v", err)
	}
	want := subcommands.ExitFailure
	if runtime.GOOS == "windows" {
		want = subcommands.ExitSuccess
	}
	if got := c.Execute(t.Context(), fs); got != want {
		t.Errorf("Execute() = %v, want %v", got, want)
	}
}
