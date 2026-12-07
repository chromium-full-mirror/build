// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"slices"
	"testing"

	"go.chromium.org/build/kajiya/execution/model"
)

// TestBuildNsjailConfigDisablesTimeLimit checks that nsjail gets a zero
// time limit, so that only the executor's deadline ends a long action.
func TestBuildNsjailConfigDisablesTimeLimit(t *testing.T) {
	// Build the nsjail configuration for an action.
	e := &Executor{nsjailPath: "/usr/bin/nsjail"}
	cfg := e.buildNsjailConfig(&Sandbox{}, "", &model.Action{Args: []string{"/bin/true"}})

	// Check that it sets a zero time limit.
	if !slices.Contains(cfg, "time_limit: 0") {
		t.Errorf("nsjail config lacks time_limit: 0: %q", cfg)
	}
}
