// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"bytes"
	"testing"
)

func TestNewStepManifest_SandboxCmdHash(t *testing.T) {
	ctx := t.Context()
	b := &Builder{}

	cmdHashFor := func(sandbox map[string]string) []byte {
		t.Helper()
		return b.newStepManifest(ctx, fakeStepDef{
			sandbox: sandbox,
		}).cmdHash
	}

	base := cmdHashFor(nil)
	nsjail := cmdHashFor(map[string]string{
		"backend": "nsjail",
	})
	landlock := cmdHashFor(map[string]string{
		"backend": "landlock",
	})
	nsjailWithDirs := cmdHashFor(map[string]string{
		"backend":               "nsjail",
		"default_readable_dirs": "/bin:/usr/bin",
	})
	nsjailWithOtherDirs := cmdHashFor(map[string]string{
		"backend":               "nsjail",
		"default_readable_dirs": "/bin:/usr/bin:/lib",
	})
	nsjailWithFiles := cmdHashFor(map[string]string{
		"backend":                "nsjail",
		"default_readable_files": "/etc/passwd",
	})
	nsjailWithOtherFiles := cmdHashFor(map[string]string{
		"backend":                "nsjail",
		"default_readable_files": "/etc/passwd:/etc/group",
	})
	nsjailSplitAB := cmdHashFor(map[string]string{
		"backend":                "nsjail",
		"default_readable_dirs":  "/a",
		"default_readable_files": "/b",
	})
	nsjailJoinedAB := cmdHashFor(map[string]string{
		"backend":                "nsjail",
		"default_readable_dirs":  "/a/b",
		"default_readable_files": "",
	})
	nsjailWithUnrelated := cmdHashFor(map[string]string{
		"backend":        "nsjail",
		"nsjail_workdir": "/tmp/other",
	})

	if bytes.Equal(base, nsjail) {
		t.Errorf("cmdHash did not change when enabling nsjail sandbox")
	}
	if bytes.Equal(nsjail, landlock) {
		t.Errorf("cmdHash did not change when switching backend from nsjail to landlock")
	}
	if bytes.Equal(nsjail, nsjailWithDirs) {
		t.Errorf("cmdHash did not change when setting default_readable_dirs")
	}
	if bytes.Equal(nsjailWithDirs, nsjailWithOtherDirs) {
		t.Errorf("cmdHash did not change when changing default_readable_dirs")
	}
	if bytes.Equal(nsjail, nsjailWithFiles) {
		t.Errorf("cmdHash did not change when setting default_readable_files")
	}
	if bytes.Equal(nsjailWithFiles, nsjailWithOtherFiles) {
		t.Errorf("cmdHash did not change when changing default_readable_files")
	}
	if bytes.Equal(nsjailSplitAB, nsjailJoinedAB) {
		t.Errorf("cmdHash collided between (dirs=%q, files=%q) and (dirs=%q, files=%q)", "/a", "/b", "/a/b", "")
	}
	if !bytes.Equal(nsjail, nsjailWithUnrelated) {
		t.Errorf("cmdHash changed when unrelated sandbox option changed")
	}
}
