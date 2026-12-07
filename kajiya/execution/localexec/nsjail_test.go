// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"fmt"
	"path/filepath"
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
	cfg := e.buildNsjailConfig(&Sandbox{}, "", &model.Action{Args: []string{"/bin/true"}}, "")

	// Check that it sets a zero time limit.
	if !slices.Contains(cfg, "time_limit: 0") {
		t.Errorf("nsjail config lacks time_limit: 0: %q", cfg)
	}
}

// TestBuildNsjailConfigMountsRoot checks the root file system that nsjail
// mounts before the input root: a read-only bind mount of the host's root or
// of the image directory, or the image under a layer of mount points in an
// overlay, which leaves the image directory unchanged.
func TestBuildNsjailConfigMountsRoot(t *testing.T) {
	const inputRootMount = `mount { src: "/sandboxes/1" dst: "/mnt" is_bind: true rw: true }`
	for _, tc := range []struct {
		name     string
		imageDir string
		layerDir string
		want     string
	}{
		{name: "host", want: `mount { src: "/" dst: "/" is_bind: true }`},
		{name: "image", imageDir: "/images/i", want: `mount { src: "/images/i" dst: "/" is_bind: true }`},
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
			cfg := e.buildNsjailConfig(sb, tc.imageDir, &model.Action{Args: []string{"/bin/true"}}, "")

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

// TestBuildNsjailConfigBindsImageWithWellKnownMountPoints checks that an
// action at the default input root needs no layer of mount points on an
// image that has the well-known mount points, so that nsjail bind-mounts
// the image itself at / rather than an overlay.
func TestBuildNsjailConfigBindsImageWithWellKnownMountPoints(t *testing.T) {
	// Create an image with the well-known mount points.
	image := t.TempDir()
	if err := addMountPointsToImage(image, wellKnownMountPoints); err != nil {
		t.Fatalf("addMountPointsToImage: %v", err)
	}

	// Create the layer of mount points for an action at the default input
	// root, as executeCommand does, and build its nsjail configuration.
	action := &model.Action{Args: []string{"/bin/true"}}
	sb := &Sandbox{}
	layer := filepath.Join(t.TempDir(), "layer")
	created, err := createMountPoints(layer, image, append([]string{action.EffectiveInputRootAbsolutePath()}, systemMountPoints...))
	if err != nil {
		t.Fatalf("createMountPoints: %v", err)
	}
	if created {
		sb.imageLayerDir = layer
	}
	e := &Executor{nsjailPath: "/usr/bin/nsjail"}
	cfg := e.buildNsjailConfig(sb, image, action, "")

	// Check that the image is bind-mounted read-only at /, and that no
	// overlay is.
	if want := fmt.Sprintf(`mount { src: %q dst: "/" is_bind: true }`, image); !slices.Contains(cfg, want) {
		t.Errorf("nsjail config lacks %q: %q", want, cfg)
	}
	if slices.ContainsFunc(cfg, func(line string) bool { return strings.Contains(line, `fstype: "overlay"`) }) {
		t.Errorf("nsjail config mounts an overlay: %q", cfg)
	}
}
