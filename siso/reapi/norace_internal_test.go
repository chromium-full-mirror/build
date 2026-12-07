// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build !race

package reapi

// raceEnabled reports whether the race detector is on, which changes
// allocations and heap sizes.
const raceEnabled = false
