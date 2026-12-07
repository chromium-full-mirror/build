// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package fileio

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestFixLongPath checks that fixLongPath prefixes long absolute and UNC paths
// while leaving empty, short, and already-prefixed paths unchanged.
func TestFixLongPath(t *testing.T) {
	longSeg := strings.Repeat("a", 250)
	longAbs := `C:\` + longSeg
	longUNC := `\\server\share\` + longSeg

	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: ""},
		{name: "short_abs", in: `C:\short\file.txt`, want: `C:\short\file.txt`},
		{name: "prefixed_extended", in: `\\?\` + longAbs, want: `\\?\` + longAbs},
		{name: "prefixed_device", in: `\\.\` + longSeg, want: `\\.\` + longSeg},
		{name: "prefixed_nt", in: `\??\` + longAbs, want: `\??\` + longAbs},
		{name: "long_abs", in: longAbs, want: `\\?\` + longAbs},
		{name: "long_unc", in: longUNC, want: `\\?\UNC\server\share\` + longSeg},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := fixLongPath(tc.in); got != tc.want {
				t.Errorf("fixLongPath(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestFixLongPath_Relative checks that a short relative path whose resolved
// path with CWD is at least 248 bytes gets the extended-length prefix and works
// with Clone.
func TestFixLongPath_Relative(t *testing.T) {
	// Ensure CWD is long enough that a <248-byte relative path exceeds MAX_PATH.
	cwd := t.TempDir()
	if len(cwd) < 100 {
		cwd = filepath.Join(cwd, strings.Repeat("d", 100-len(cwd)))
		if err := os.MkdirAll(cwd, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
	}
	t.Chdir(cwd)

	// Verify fixLongPath adds the extended prefix to the resolved relative path.
	seg := strings.Repeat("a", 60)
	rel := filepath.Join(seg, seg, seg, "dst")
	if len(rel) >= 248 {
		t.Fatalf("len(rel) = %d, want < 248", len(rel))
	}
	wantAbs, err := filepath.Abs(rel)
	if err != nil {
		t.Fatalf("filepath.Abs: %v", err)
	}
	want := `\\?\` + wantAbs
	if after, ok := strings.CutPrefix(wantAbs, `\\`); ok {
		want = `\\?\UNC\` + after
	}
	if got := fixLongPath(rel); got != want {
		t.Errorf("fixLongPath(%q) = %q, want %q", rel, got, want)
	}

	// Verify Clone works with that relative destination path.
	src := filepath.Join(cwd, "src")
	if err := os.WriteFile(src, []byte("original"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(rel), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := Clone(src, rel); err != nil {
		t.Fatalf("Clone(%q, %q): %v", src, rel, err)
	}
	if got, err := os.ReadFile(rel); err != nil || string(got) != "original" {
		t.Errorf("ReadFile(%q) = %q, %v, want %q", rel, got, err, "original")
	}
}
