// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build !unix

package localexec

import (
	"os/exec"
	"time"
)

// configureProcessGroup bounds how long Wait waits for inherited stdout and
// stderr handles after cancellation on platforms without Unix process groups.
func configureProcessGroup(c *exec.Cmd) {
	c.WaitDelay = 5 * time.Second
}
