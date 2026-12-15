// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjabuild

import (
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/path"
)

func TestTargetPathOf_BaseDirRoot(t *testing.T) {
	for _, baseDir := range []string{".", ""} {
		g := &globals{path: build.NewPath(t.TempDir(), baseDir)}
		for _, tc := range []struct {
			raw  string
			want path.Path
		}{
			{"", path.Path(baseDir)},
			{"out/a/b.o", "out/a/b.o"},
			{"out/./a/b.o", "out/a/b.o"},
			{"out/gen/", "out/gen/"},
			{"out/./gen/", "out/gen/"},
			{"../foo", "../foo"},
		} {
			if got := g.targetPathOf(tc.raw); got != tc.want {
				t.Errorf("baseDir=%q targetPathOf(%q) = %q, want %q", baseDir, tc.raw, got, tc.want)
			}
		}
		if runtime.GOOS != "windows" {
			raw := strings.Clone("out/soong/.intermediates/a/b.o")
			got := g.targetPathOf(raw)
			if unsafe.StringData(string(got)) != unsafe.StringData(raw) {
				t.Errorf("baseDir=%q targetPathOf(%q) copied a clean path", baseDir, raw)
			}
		}
	}
}
