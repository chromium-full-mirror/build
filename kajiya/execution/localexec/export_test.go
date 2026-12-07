// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

// SkipUnlessFuseWorks lets the external tests of this package skip a test
// unless this process can mount FUSE filesystems; see skipUnlessFuseWorks.
var SkipUnlessFuseWorks = skipUnlessFuseWorks

// SkipUnlessNsjailWorks lets the external tests of this package skip a test
// unless nsjail can run sandboxed commands; see skipUnlessNsjailWorks.
var SkipUnlessNsjailWorks = skipUnlessNsjailWorks
