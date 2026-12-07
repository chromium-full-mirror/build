// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build !linux

package main

// raiseOpenFileLimit does nothing off Linux. On other Unix systems, Kajiya
// itself still gets the soft RLIMIT_NOFILE that Go raises at startup, and the
// processes that it starts keep the limit that Kajiya was started with.
func raiseOpenFileLimit() {}
