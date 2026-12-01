// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package checkstuck implements the internal `check-stuck` helper subcommand
// that waits for a target process to exit, captures a Windows minidump if it
// remains alive, and optionally terminates it.
package checkstuck

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/google/subcommands"

	"go.chromium.org/build/siso/procwatch"
)

const usage = `internal helper that watches a potentially stuck process, writes a Windows
minidump if it stays alive past -delay, and optionally terminates it.

 $ siso check-stuck -pid PID [-delay D] [-kill] [-dump PATH] [-exit_code N]
`

// Cmd returns the Command for the `check-stuck` subcommand.
func Cmd() *Command {
	return &Command{}
}

// Command implements the `check-stuck` subcommand.
type Command struct {
	pid      int
	handle   uint64
	delay    time.Duration
	kill     bool
	exitCode int
	dumpPath string
}

func (*Command) Name() string {
	return "check-stuck"
}

func (*Command) Synopsis() string {
	return "internal: capture a minidump and optionally kill a stuck process"
}

func (*Command) Usage() string {
	return usage
}

func (c *Command) SetFlags(flagSet *flag.FlagSet) {
	flagSet.IntVar(&c.pid, "pid", 0, "target PID to watch (required)")
	flagSet.Uint64Var(&c.handle, "handle", 0, "internal: inherited Windows process handle for -pid")
	flagSet.DurationVar(&c.delay, "delay", 0, "wait duration before checking target; exits early if target terminates first")
	flagSet.BoolVar(&c.kill, "kill", false, "kill target process after check")
	flagSet.IntVar(&c.exitCode, "exit_code", procwatch.DefaultExitCode, "exit code passed to TerminateProcess on Windows when -kill is set")
	flagSet.StringVar(&c.dumpPath, "dump", "", "optional file path to write a Windows minidump")
}

func (c *Command) Execute(ctx context.Context, _ *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	if c.pid <= 0 {
		fmt.Fprintf(os.Stderr, "Error: -pid must be a positive integer\n%s", usage)
		return subcommands.ExitUsageError
	}
	res, err := procwatch.Run(ctx, procwatch.Options{
		PID:      c.pid,
		Handle:   c.handle,
		Delay:    c.delay,
		Kill:     c.kill,
		ExitCode: c.exitCode,
		DumpPath: c.dumpPath,
		Stderr:   os.Stderr,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return subcommands.ExitFailure
	}
	if res.DumpTimedOut {
		// Hard-exit on Windows so Go's ExitProcess cannot deadlock against a
		// stuck MiniDumpWriteDump worker goroutine.
		procwatch.HardExit(int(subcommands.ExitSuccess))
	}
	return subcommands.ExitSuccess
}

var _ subcommands.Command = (*Command)(nil)
