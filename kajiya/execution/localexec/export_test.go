// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

// ForEachSandboxStrategy lets the external tests of this package run a
// subtest in every sandbox strategy; see forEachSandboxStrategy.
var ForEachSandboxStrategy = forEachSandboxStrategy

// SkipUnlessNsjailWorks lets the external tests of this package skip a test
// unless nsjail can run sandboxed commands; see skipUnlessNsjailWorks.
var SkipUnlessNsjailWorks = skipUnlessNsjailWorks
