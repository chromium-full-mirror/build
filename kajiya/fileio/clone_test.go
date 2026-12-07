// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package fileio_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"go.chromium.org/build/kajiya/fileio"
)

// writeSource creates a file with content "original" and mode 0755 in a new
// temporary directory and returns its path.
func writeSource(t *testing.T) string {
	t.Helper()
	src := filepath.Join(t.TempDir(), "src")
	if err := os.WriteFile(src, []byte("original"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.Chmod(src, 0o755); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	return src
}

// TestClone checks that a clone has the source's content and mode, and that
// changing it leaves the source alone.
func TestClone(t *testing.T) {
	src := writeSource(t)
	dst := filepath.Join(t.TempDir(), "dst")
	if err := fileio.Clone(src, dst); err != nil {
		t.Fatalf("Clone: %v", err)
	}

	// Check the clone's content, mode and inode.
	if got, err := os.ReadFile(dst); err != nil || string(got) != "original" {
		t.Errorf("ReadFile(dst) = %q, %v, want %q", got, err, "original")
	}
	srcFI, err := os.Stat(src)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	dstFI, err := os.Stat(dst)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if runtime.GOOS != "windows" && dstFI.Mode() != 0o755 {
		t.Errorf("clone has mode %v, want %v", dstFI.Mode(), fs.FileMode(0o755))
	}
	if os.SameFile(srcFI, dstFI) {
		t.Errorf("clone shares its inode with the source")
	}

	// Change the clone and check that the source keeps its content.
	if err := os.WriteFile(dst, []byte("changed"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if got, err := os.ReadFile(src); err != nil || string(got) != "original" {
		t.Errorf("ReadFile(src) = %q, %v, want %q", got, err, "original")
	}
}

// TestClone_DestinationExists checks that Clone fails with fs.ErrExist and
// leaves an existing destination alone.
func TestClone_DestinationExists(t *testing.T) {
	src := writeSource(t)
	dst := filepath.Join(t.TempDir(), "dst")
	if err := os.WriteFile(dst, []byte("existing"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := fileio.Clone(src, dst); !errors.Is(err, fs.ErrExist) {
		t.Errorf("Clone = %v, want fs.ErrExist", err)
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "existing" {
		t.Errorf("ReadFile(dst) = %q, %v, want %q", got, err, "existing")
	}
}

// TestClone_MissingSource checks that Clone fails with fs.ErrNotExist and
// creates no destination when the source doesn't exist.
func TestClone_MissingSource(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "dst")
	if err := fileio.Clone(filepath.Join(dir, "missing"), dst); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Clone = %v, want fs.ErrNotExist", err)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Lstat(dst) = %v, want fs.ErrNotExist", err)
	}
}

// TestClone_LongPath checks that Clone handles destination paths longer than
// Windows' 260-character MAX_PATH limit.
func TestClone_LongPath(t *testing.T) {
	src := writeSource(t)
	seg := strings.Repeat("a", 60)
	dir := filepath.Join(t.TempDir(), seg, seg, seg, seg, seg)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	dst := filepath.Join(dir, "dst")
	if err := fileio.Clone(src, dst); err != nil {
		t.Fatalf("Clone(%q): %v", dst, err)
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "original" {
		t.Errorf("ReadFile(dst) = %q, %v, want %q", got, err, "original")
	}
}
