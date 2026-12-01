// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package procwatch

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

func TestExitObserverArgs(t *testing.T) {
	logDir := t.TempDir()
	got := exitObserverArgs(1234, ExitObserverOptions{
		Delay:    45 * time.Second,
		LogDir:   logDir,
		ExitCode: 124,
	}, 99)
	want := []string{
		"check-stuck",
		"-pid", "1234",
		"-delay", "45s",
		"-kill",
		"-exit_code", "124",
		"-handle", "99",
		"-dump", filepath.Join(logDir, ExitHangDumpFilename),
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("exitObserverArgs diff (-want +got):\n%s", diff)
	}

	gotDefaults := exitObserverArgs(5678, ExitObserverOptions{}, 0)
	wantDefaults := []string{
		"check-stuck",
		"-pid", "5678",
		"-delay", "1m0s",
		"-kill",
		"-exit_code", "124",
	}
	if diff := cmp.Diff(wantDefaults, gotDefaults); diff != "" {
		t.Errorf("exitObserverArgs defaults diff (-want +got):\n%s", diff)
	}
}

func TestClearExitHangArtifacts(t *testing.T) {
	logDir := t.TempDir()
	dumpPath := filepath.Join(logDir, ExitHangDumpFilename)
	if err := os.WriteFile(dumpPath, []byte("stale"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	ClearExitHangArtifacts(logDir)
	if _, err := os.Stat(dumpPath); !os.IsNotExist(err) {
		t.Errorf("%s still exists after ClearExitHangArtifacts (err=%v)", dumpPath, err)
	}
}
