// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build linux

package localexec

import (
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// newNsjailConfigFile returns a memfd that holds the configuration lines cfg.
func newNsjailConfigFile(cfg []string) (*os.File, error) {
	fd, err := unix.MemfdCreate("nsjail.cfg", unix.MFD_CLOEXEC)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), "nsjail.cfg")
	if _, err := f.WriteString(strings.Join(cfg, "\n") + "\n"); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
