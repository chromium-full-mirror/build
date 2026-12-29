// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package isolate

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.chromium.org/build/siso/o11y/sisolog"
)

// TestInitLocalLog verifies that isolate opens a local log file in the given
// directory, writes slog records to it, and skips file creation when
// -logtostderr is enabled.
func TestInitLocalLog(t *testing.T) {
	origLogToStderr := sisolog.LogToStderr()
	t.Cleanup(func() {
		sisolog.SetLogToStderr(origLogToStderr)
	})

	// When -logtostderr is false, initLocalLog creates a log file and captures logs.
	sisolog.SetLogToStderr(false)
	dir := filepath.Join(t.TempDir(), "isolate-logs")
	// Register Close after t.TempDir so Windows releases the file handle before TempDir cleanup.
	t.Cleanup(func() { _ = sisolog.Close() })
	logPath, closeLog, err := initLocalLog(dir)
	if err != nil {
		t.Fatalf("initLocalLog(%q): %v", dir, err)
	}
	if filepath.Dir(logPath) != dir {
		t.Errorf("logPath dir = %q, want %q", filepath.Dir(logPath), dir)
	}
	slog.InfoContext(t.Context(), "isolate fallback record", "target", "base_unittests")
	if err := closeLog(); err != nil {
		t.Fatalf("closeLog: %v", err)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", logPath, err)
	}
	if !strings.Contains(string(data), "isolate fallback record target=base_unittests") {
		t.Errorf("local log %s missing expected record:\n%s", logPath, data)
	}

	// When -logtostderr is true, initLocalLog does not create a file.
	sisolog.SetLogToStderr(true)
	emptyDir := filepath.Join(t.TempDir(), "unused")
	logPath, closeLog, err = initLocalLog(emptyDir)
	if err != nil {
		t.Fatalf("initLocalLog with logtostderr: %v", err)
	}
	if logPath != "" {
		t.Errorf("logPath with logtostderr = %q, want empty", logPath)
	}
	if err := closeLog(); err != nil {
		t.Fatalf("closeLog with logtostderr: %v", err)
	}
	if _, err := os.Stat(emptyDir); !os.IsNotExist(err) {
		t.Errorf("initLocalLog with logtostderr unexpectedly created %s (err=%v)", emptyDir, err)
	}

	// When logDir is empty and -logtostderr is false, initLocalLog falls back to os.TempDir().
	sisolog.SetLogToStderr(false)
	tmpFallback := t.TempDir()
	t.Setenv("TMPDIR", tmpFallback)
	t.Setenv("TEMP", tmpFallback)
	t.Setenv("TMP", tmpFallback)
	logPath, closeLog, err = initLocalLog("")
	if err != nil {
		t.Fatalf("initLocalLog(empty): %v", err)
	}
	if filepath.Dir(logPath) != tmpFallback {
		t.Errorf("initLocalLog(empty) dir = %q, want %q", filepath.Dir(logPath), tmpFallback)
	}
	if err := closeLog(); err != nil {
		t.Fatalf("closeLog(empty): %v", err)
	}
}

func TestInitFallbackLocalLog(t *testing.T) {
	origLogToStderr := sisolog.LogToStderr()
	t.Cleanup(func() {
		sisolog.SetLogToStderr(origLogToStderr)
	})
	sisolog.SetLogToStderr(false)

	tmpFallback := t.TempDir()
	t.Setenv("TMPDIR", tmpFallback)
	t.Setenv("TEMP", tmpFallback)
	t.Setenv("TMP", tmpFallback)
	// Register Close after t.TempDir so Windows releases the file handle first.
	t.Cleanup(func() { _ = sisolog.Close() })

	// When top-level -log_dir fails (e.g. blocked by a file), fall back to os.TempDir().
	blocked := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocked, []byte("x"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, _, err := initLocalLog(blocked); err == nil {
		t.Fatalf("initLocalLog(%q) succeeded, want error", blocked)
	}
	logPath, closeLog, err := initFallbackLocalLog(blocked)
	if err != nil {
		t.Fatalf("initFallbackLocalLog(%q): %v", blocked, err)
	}
	if filepath.Dir(logPath) != tmpFallback {
		t.Errorf("fallback logPath dir = %q, want %q", filepath.Dir(logPath), tmpFallback)
	}
	if err := closeLog(); err != nil {
		t.Fatalf("closeLog: %v", err)
	}

	// When top-level -log_dir already equals os.TempDir(), do not retry it.
	if gotPath, gotClose, err := initFallbackLocalLog(tmpFallback); gotPath != "" || gotClose != nil || err != nil {
		t.Errorf("initFallbackLocalLog(tmpDir) = (%q, %v, %v), want empty/nil/nil", gotPath, gotClose != nil, err)
	}
}
