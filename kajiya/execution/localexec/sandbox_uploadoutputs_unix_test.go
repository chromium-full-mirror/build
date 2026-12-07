// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build unix

package localexec

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"go.chromium.org/build/kajiya/execution/model"
)

// TestUploadOutputsSpecialFileViolations checks that UploadOutputs reports a
// violation for a special file output and for one in an output directory,
// which it must not try to read. It needs mkfifo, so it is unix-only.
func TestUploadOutputsSpecialFileViolations(t *testing.T) {
	runShapeViolationCases(t, []shapeViolationCase{
		{
			name:       "fifo",
			decl:       model.File,
			outputName: "out",
			setup: func(t *testing.T, fullPath string) {
				if err := syscall.Mkfifo(fullPath, 0o644); err != nil {
					t.Fatalf("Mkfifo: %v", err)
				}
			},
			wantSubstr:  "is a special file",
			wantSubject: "out",
		},
		{
			name:       "fifo_in_output_directory",
			decl:       model.Directory,
			outputName: "out",
			setup: func(t *testing.T, fullPath string) {
				if err := os.MkdirAll(filepath.Join(fullPath, "sub"), 0o755); err != nil {
					t.Fatalf("MkdirAll: %v", err)
				}
				if err := syscall.Mkfifo(filepath.Join(fullPath, "sub", "fifo"), 0o644); err != nil {
					t.Fatalf("Mkfifo: %v", err)
				}
			},
			wantSubstr:  "is a special file",
			wantSubject: "out/sub/fifo",
		},
	})
}
