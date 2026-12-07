// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build !linux

package localexec

// ensureArgvLimit is a no-op off Linux, where the size limit for the
// arguments of an exec doesn't derive from RLIMIT_STACK, so raising it gains
// nothing.
func ensureArgvLimit() {}
