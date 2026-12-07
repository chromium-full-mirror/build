// Copyright 2025 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package fileio_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"go.chromium.org/build/kajiya/fileio"
)

func TestAtomicWriteFile(t *testing.T) {
	var want = bytes.Repeat([]byte{byte(32)}, 50)

	filePath := filepath.Join(t.TempDir(), "test")
	if err := fileio.WriteFile(filePath, want, 0o600); err != nil {
		t.Fatalf("Test subroutines not completed due to %v", err)
	}

	contents, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatalf("Fail to open the file %q: %v", filePath, err)
	}

	if !bytes.Equal(want, contents) {
		t.Errorf("WriteFile() got %v, want %v", contents, want)
	}
}

// dirNames returns the names of the entries of dir in sorted order.
func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// TestWriteFile_ReadersSeeWholeFile checks that a reader of a file that
// WriteFile replaces sees either the old or the new content in full, never a
// partial write.
func TestWriteFile_ReadersSeeWholeFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows refuses to rename over a file that is open")
	}

	// Write the first of two contents.
	target := filepath.Join(t.TempDir(), "data")
	v1 := bytes.Repeat([]byte{'A'}, 4096)
	v2 := bytes.Repeat([]byte{'B'}, 4096)
	if err := fileio.WriteFile(target, v1, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Alternate between the two contents until the reads are done or a
	// write fails. The deferred stop also ends the writer when a read fails
	// the test.
	var stop atomic.Bool
	var writes atomic.Int64
	var wg sync.WaitGroup
	defer func() {
		stop.Store(true)
		wg.Wait()
	}()
	wg.Go(func() {
		for i := 0; !stop.Load(); i++ {
			payload := v1
			if i%2 == 1 {
				payload = v2
			}
			if err := fileio.WriteFile(target, payload, 0o600); err != nil {
				t.Errorf("WriteFile: %v", err)
				stop.Store(true)
				return
			}
			writes.Add(1)
		}
	})

	// Check that every read sees one of the contents in full. Keep reading
	// until the writer has replaced the file often enough, so that the reads
	// overlap the replacements.
	for reads := 0; reads < 200 || (writes.Load() < 200 && !stop.Load()); reads++ {
		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if !bytes.Equal(got, v1) && !bytes.Equal(got, v2) {
			t.Fatalf("ReadFile returned %d bytes starting with %q, want either content in full", len(got), got[:min(len(got), 1)])
		}
	}
}

// TestWriteFile_RemovesTempFileOnFailure checks that WriteFile removes its
// temporary file when it can't rename it to the target.
func TestWriteFile_RemovesTempFileOnFailure(t *testing.T) {
	// Put a non-empty directory at the target, which a rename can't
	// replace.
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(target, "file"), []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Fail to write the target.
	if err := fileio.WriteFile(target, []byte("payload"), 0o600); err == nil {
		t.Fatal("fileio.WriteFile succeeded, want an error")
	}

	// Check that the directory holds only the target.
	if got, want := dirNames(t, dir), []string{"target"}; !slices.Equal(got, want) {
		t.Errorf("entries = %q, want %q", got, want)
	}
}

// TestWriteFile_LeavesOnlyTarget checks that WriteFile leaves no temporary
// file next to the target that it wrote.
func TestWriteFile_LeavesOnlyTarget(t *testing.T) {
	dir := t.TempDir()
	if err := fileio.WriteFile(filepath.Join(dir, "result"), []byte("payload"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if got, want := dirNames(t, dir), []string{"result"}; !slices.Equal(got, want) {
		t.Errorf("entries = %q, want %q", got, want)
	}
}

// TestWriteFile_ParentMissing checks that WriteFile reports an error that
// wraps os.ErrNotExist when the target's directory doesn't exist.
func TestWriteFile_ParentMissing(t *testing.T) {
	err := fileio.WriteFile(filepath.Join(t.TempDir(), "missing-parent", "result"), []byte("payload"), 0o600)
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("WriteFile = %v, want an error wrapping os.ErrNotExist", err)
	}
}
