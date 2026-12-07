// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build unix

package localexec

import (
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"
)

// TestConfigureProcessGroup_CancelReturnsErrProcessDone checks that Cancel maps
// ESRCH (process group already exited) to os.ErrProcessDone so os/exec does not
// misreport a clean exit racing with deadline cancellation as a timeout.
func TestConfigureProcessGroup_CancelReturnsErrProcessDone(t *testing.T) {
	// Run a trivial command in its own process group until it exits.
	c := exec.CommandContext(t.Context(), "true")
	configureProcessGroup(c)
	if !c.SysProcAttr.Setpgid {
		t.Fatal("SysProcAttr.Setpgid = false, want true")
	}
	if c.WaitDelay != 5*time.Second {
		t.Errorf("WaitDelay = %v, want 5s", c.WaitDelay)
	}
	if err := c.Run(); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Cancel after the process group is gone should report os.ErrProcessDone.
	if err := c.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Errorf("Cancel() after exit = %v, want os.ErrProcessDone", err)
	}
}
