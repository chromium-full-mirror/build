// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"os"
	"testing"
)

// TestKeepPprofAfterShutdownWithoutTerminal checks that
// keepPprofAfterShutdown doesn't keep pprof alive after shutdown when stdin
// is not a terminal, as under a service manager, which connects stdin to
// /dev/null or a pipe.
func TestKeepPprofAfterShutdownWithoutTerminal(t *testing.T) {
	for _, tc := range []struct {
		name string
		open func(t *testing.T) *os.File
	}{
		{
			name: "dev_null",
			open: func(t *testing.T) *os.File {
				f, err := os.Open(os.DevNull)
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				t.Cleanup(func() { _ = f.Close() })
				return f
			},
		},
		{
			name: "pipe",
			open: func(t *testing.T) *os.File {
				r, w, err := os.Pipe()
				if err != nil {
					t.Fatalf("Pipe: %v", err)
				}
				t.Cleanup(func() {
					_ = r.Close()
					_ = w.Close()
				})
				return r
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, want := keepPprofAfterShutdown(tc.open(t)), false; got != want {
				t.Errorf("keepPprofAfterShutdown = %t, want %t", got, want)
			}
		})
	}
}
