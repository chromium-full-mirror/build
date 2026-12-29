// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/subcommands"

	"go.chromium.org/build/siso/o11y/sisolog"
	"go.chromium.org/build/siso/subcmd/fscmd"
	"go.chromium.org/build/siso/subcmd/metricscmd"
	"go.chromium.org/build/siso/subcmd/query"
)

func TestSubcommandsUsageEndsWithNewline(t *testing.T) {
	var allCmds []subcommands.Command

	for _, entry := range subcommandsList(nil) {
		allCmds = append(allCmds, entry.cmd)
	}
	allCmds = append(allCmds, fscmd.Subcommands(nil)...)
	allCmds = append(allCmds, metricscmd.Subcommands()...)
	allCmds = append(allCmds, query.Subcommands()...)

	for _, cmd := range allCmds {
		name := cmd.Name()
		t.Run(name, func(t *testing.T) {
			if name == "" {
				t.Errorf("command name should not be empty")
			}
			usage := cmd.Usage()
			if !strings.HasSuffix(usage, "\n") {
				t.Errorf("%q Usage() does not end with newline: %q", name, usage)
			}
		})
	}
}

func TestInitTopLevelLogDir(t *testing.T) {
	origLogDir := sisolog.LogDir()
	origLogToStderr := sisolog.LogToStderr()
	t.Cleanup(func() {
		sisolog.SetLogDir(origLogDir)
		sisolog.SetLogToStderr(origLogToStderr)
	})
	sisolog.SetLogToStderr(false)

	// Relative -log_dir is normalized to an absolute path even for subcommands
	// like ninja and version that do not open a top-level file here.
	base := t.TempDir()
	// Register Close after t.TempDir so Windows releases siso.INFO before TempDir cleanup.
	t.Cleanup(func() { _ = sisolog.Close() })
	t.Chdir(base)
	sisolog.SetLogDir("rel-logs")
	initTopLevelLogDir("version")
	wantDir := filepath.Join(base, "rel-logs")
	if got := sisolog.LogDir(); got != wantDir {
		t.Fatalf("LogDir() = %q, want %q", got, wantDir)
	}
	if _, err := os.Stat(wantDir); !os.IsNotExist(err) {
		t.Errorf("version subcommand unexpectedly created %s (err=%v)", wantDir, err)
	}

	// Unknown or invalid subcommand names must not create stray log files.
	for _, bad := range []string{"unknown-typo", "bad:name*", "../escape"} {
		initTopLevelLogDir(bad)
	}
	if _, err := os.Stat(wantDir); !os.IsNotExist(err) {
		t.Errorf("invalid subcommand unexpectedly created %s (err=%v)", wantDir, err)
	}

	// Non-ninja subcommands open a local log file inside -log_dir and capture slog output.
	initTopLevelLogDir("query")
	slog.InfoContext(t.Context(), "query log entry")
	if err := sisolog.Close(); err != nil {
		t.Fatalf("sisolog.Close: %v", err)
	}
	matches, err := filepath.Glob(filepath.Join(wantDir, "siso_query.*.INFO"))
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("got %d log files %v, want 1", len(matches), matches)
	}
	data, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", matches[0], err)
	}
	if !strings.Contains(string(data), "query log entry") {
		t.Errorf("log file %s missing expected line:\n%s", matches[0], data)
	}

	// With -logtostderr=true, initTopLevelLogDir normalizes relative -log_dir
	// without creating the directory or opening a log file.
	sisolog.SetLogToStderr(true)
	sisolog.SetLogDir("rel-stderr-only")
	initTopLevelLogDir("query")
	wantStderrDir := filepath.Join(base, "rel-stderr-only")
	if got := sisolog.LogDir(); got != wantStderrDir {
		t.Errorf("LogDir() with -logtostderr = %q, want %q", got, wantStderrDir)
	}
	if _, err := os.Stat(wantStderrDir); !os.IsNotExist(err) {
		t.Errorf("initTopLevelLogDir with -logtostderr unexpectedly created %s (err=%v)", wantStderrDir, err)
	}
}
