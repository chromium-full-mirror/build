// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// fakeFileInfo is a minimal fs.FileInfo for testing mode and Stat_t checks.
type fakeFileInfo struct {
	mode fs.FileMode
	sys  any
}

// Name returns a fixed dummy name.
func (f fakeFileInfo) Name() string { return "entry" }

// Size returns 0.
func (f fakeFileInfo) Size() int64 { return 0 }

// Mode returns f.mode.
func (f fakeFileInfo) Mode() fs.FileMode { return f.mode }

// ModTime returns the zero time.
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }

// IsDir reports whether f.mode is a directory.
func (f fakeFileInfo) IsDir() bool { return f.mode.IsDir() }

// Sys returns f.sys.
func (f fakeFileInfo) Sys() any { return f.sys }

// TestIsOverlayWhiteout checks that isOverlayWhiteout matches only character
// devices with rdev == 0 and rejects regular files, FIFOs, block devices, and
// real character devices like /dev/null.
func TestIsOverlayWhiteout(t *testing.T) {
	// Prepare a real regular file and FIFO to verify os.Lstat results too.
	dir := t.TempDir()
	regPath := filepath.Join(dir, "reg")
	if err := os.WriteFile(regPath, []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	regInfo, err := os.Lstat(regPath)
	if err != nil {
		t.Fatalf("Lstat(reg): %v", err)
	}
	fifoPath := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifoPath, 0o644); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	fifoInfo, err := os.Lstat(fifoPath)
	if err != nil {
		t.Fatalf("Lstat(fifo): %v", err)
	}
	devNullInfo, err := os.Lstat("/dev/null")
	if err != nil {
		t.Fatalf("Lstat(/dev/null): %v", err)
	}

	for _, tc := range []struct {
		name string
		fi   fs.FileInfo
		want bool
	}{
		{
			name: "whiteout_char_0_0",
			fi:   fakeFileInfo{mode: fs.ModeDevice | fs.ModeCharDevice, sys: &syscall.Stat_t{Rdev: 0}},
			want: true,
		},
		{
			name: "char_nonzero_rdev",
			fi:   fakeFileInfo{mode: fs.ModeDevice | fs.ModeCharDevice, sys: &syscall.Stat_t{Rdev: 0x0103}},
			want: false,
		},
		{
			name: "block_device_rdev_0",
			fi:   fakeFileInfo{mode: fs.ModeDevice, sys: &syscall.Stat_t{Rdev: 0}},
			want: false,
		},
		{
			name: "char_missing_stat_t",
			fi:   fakeFileInfo{mode: fs.ModeDevice | fs.ModeCharDevice, sys: nil},
			want: false,
		},
		{name: "regular_file", fi: regInfo, want: false},
		{name: "fifo", fi: fifoInfo, want: false},
		{name: "dev_null", fi: devNullInfo, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isOverlayWhiteout(tc.fi); got != tc.want {
				t.Errorf("isOverlayWhiteout(%s) = %t, want %t", tc.name, got, tc.want)
			}
		})
	}
}
