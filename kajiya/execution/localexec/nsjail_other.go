// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build !linux

package localexec

import (
	"errors"
	"os"
)

// newNsjailConfigFile returns an error, because nsjail runs only on Linux.
func newNsjailConfigFile([]string) (*os.File, error) {
	return nil, errors.ErrUnsupported
}
