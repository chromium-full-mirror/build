// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build !windows

package procwatch

import (
	"errors"
	"os"
	"testing"
)

func TestRunUnsupported(t *testing.T) {
	_, err := Run(t.Context(), Options{PID: os.Getpid()})
	if !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("Run() err = %v, want errors.ErrUnsupported", err)
	}
}

func TestStartExitObserverNoOp(t *testing.T) {
	if err := StartExitObserver(t.Context(), ExitObserverOptions{LogDir: t.TempDir()}); err != nil {
		t.Errorf("StartExitObserver() = %v, want nil", err)
	}
}
