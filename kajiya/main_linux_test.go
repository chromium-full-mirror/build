// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"fmt"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// TestKeepPprofAfterShutdownOnTerminal checks that keepPprofAfterShutdown
// keeps pprof alive after shutdown when stdin is a terminal.
func TestKeepPprofAfterShutdownOnTerminal(t *testing.T) {
	if got, want := keepPprofAfterShutdown(openPTY(t)), true; got != want {
		t.Errorf("keepPprofAfterShutdown = %t, want %t", got, want)
	}
}

// openPTY returns the terminal end of a new pseudo-terminal. It skips the test
// if the system can't create one.
func openPTY(t *testing.T) *os.File {
	t.Helper()

	// Create a pseudo-terminal.
	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("can't create a pseudo-terminal: %v", err)
	}
	t.Cleanup(func() { _ = ptmx.Close() })

	// Unlock its terminal end and look up its number.
	if err := unix.IoctlSetPointerInt(int(ptmx.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatalf("unlock pseudo-terminal: %v", err)
	}
	n, err := unix.IoctlGetUint32(int(ptmx.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatalf("get pseudo-terminal number: %v", err)
	}

	// Open the terminal end without making it the test's controlling
	// terminal.
	pts, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("open pseudo-terminal: %v", err)
	}
	t.Cleanup(func() { _ = pts.Close() })
	return pts
}
