// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build !linux

package localexec

import (
	"os"

	"go.chromium.org/build/kajiya/execution/actionmetrics"
)

// processResourceUsage returns false: resource usage is only collected on
// Linux.
func processResourceUsage(*os.ProcessState) (actionmetrics.ResourceUsage, bool) {
	return actionmetrics.ResourceUsage{}, false
}
