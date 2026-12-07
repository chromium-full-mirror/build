// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"slices"
	"strings"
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

// TestBuildNsjailConfigMountsRoot checks the root file system that nsjail
// mounts before the input root: the host's or the image directory as a
// read-only bind mount, or the image under a layer of mount points in an
// overlay, which leaves the image directory unchanged.
func TestBuildNsjailConfigMountsRoot(t *testing.T) {
	const inputRootMount = `mount { src: "/sandboxes/1" dst: "/mnt" is_bind: true rw: true }`
	for _, tc := range []struct {
		name     string
		imageDir string
		layerDir string
		want     string
	}{
		{name: "host", want: `mount { src: "/" dst: "/" is_bind: true is_dir: true }`},
		{name: "image", imageDir: "/images/i", want: `mount { src: "/images/i" dst: "/" is_bind: true is_dir: true }`},
		{
			name:     "image_with_mount_point_layer",
			imageDir: "/images/i",
			layerDir: "/sandboxes/1.mounts",
			want:     `mount { src: "overlay" dst: "/" fstype: "overlay" options: "lowerdir=/sandboxes/1.mounts:/images/i" rw: true }`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Build the nsjail configuration for an action whose input root
			// the sandbox bind-mounts.
			e := &Executor{nsjailPath: "/usr/bin/nsjail"}
			sb := &Sandbox{imageLayerDir: tc.layerDir, nsjailMounts: []string{inputRootMount}}
			cfg := e.buildNsjailConfig(sb, tc.imageDir, &model.Action{Args: []string{"/bin/true"}})

			// Check that the root is mounted once as expected, and before
			// the input root.
			i := slices.Index(cfg, tc.want)
			if i < 0 {
				t.Fatalf("nsjail config lacks %q: %q", tc.want, cfg)
			}
			if input := slices.Index(cfg, inputRootMount); i > input {
				t.Errorf("root mount at %d follows the input root mount at %d: %q", i, input, cfg)
			}
			roots := 0
			for _, line := range cfg {
				if strings.Contains(line, ` dst: "/" `) {
					roots++
				}
			}
			if roots != 1 {
				t.Errorf("nsjail config mounts the root %d times: %q", roots, cfg)
			}
		})
	}
}
