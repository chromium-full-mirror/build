// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build !windows

package procwatch

import (
	"context"
	"errors"
	"os"
)

// Run is currently supported only on Windows.
func Run(_ context.Context, _ Options) (*Result, error) {
	return nil, errors.ErrUnsupported
}

// HardExit exits immediately on non-Windows platforms.
func HardExit(code int) {
	os.Exit(code)
}

// StartExitObserver is a no-op on non-Windows platforms.
func StartExitObserver(_ context.Context, _ ExitObserverOptions) error {
	return nil
}
