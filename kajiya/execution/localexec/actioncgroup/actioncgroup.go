// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package actioncgroup runs the process tree of each action in a cgroup v2
// subgroup of its own and reads the subgroup's counters. It needs a cgroup
// in which the service manager delegated the cpu, io, memory, and pids
// controllers to the process; it is unavailable on platforms other than
// Linux.
package actioncgroup

import "errors"

// ErrUnavailable means that the process can't create action subgroups with
// the controllers that the counters come from.
var ErrUnavailable = errors.New("action cgroup telemetry unavailable")
