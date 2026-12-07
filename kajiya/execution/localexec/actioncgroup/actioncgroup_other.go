// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build !linux

package actioncgroup

import (
	"os/exec"
	"time"

	"go.chromium.org/build/kajiya/execution/actionmetrics"
)

// Session is unavailable on this platform.
type Session struct{}

// Action is unavailable on this platform.
type Action struct{}

// NewSession returns ErrUnavailable.
func NewSession() (*Session, error) { return nil, ErrUnavailable }

// NewAction returns ErrUnavailable.
func (*Session) NewAction() (*Action, error) { return nil, ErrUnavailable }

// Close does nothing.
func (*Session) Close() error { return nil }

// Attach does nothing.
func (*Action) Attach(*exec.Cmd) {}

// Metrics returns ErrUnavailable.
func (*Action) Metrics(time.Duration) (actionmetrics.Telemetry, error) {
	return actionmetrics.Telemetry{}, ErrUnavailable
}

// Close does nothing.
func (*Action) Close() error { return nil }
