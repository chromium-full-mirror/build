// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build unix && !linux

package mmapfile

// adviseHugePages is a no-op on non-Linux Unix systems without MADV_HUGEPAGE.
func adviseHugePages(data []byte) {}
