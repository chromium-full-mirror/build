// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjabuild

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/build/buildconfig"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/sync/semaphore"
	"go.chromium.org/build/siso/toolsupport/ninjautil"
)

func TestLoad_PoolResourcesValid(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ninja string
	}{
		{
			name: "memory_and_cpu",
			ninja: `
pool weighted
  depth = 4
  resources = memory:65536MiB,cpu:16

rule link
  command = true
  pool = weighted

build out.bin: link in.o
  resources = memory:4096MiB,cpu:2
`,
		},
		{
			name: "memory_only_cpu_defaults_to_1",
			ninja: `
pool weighted
  resources = memory:8GiB

rule link
  command = true
  pool = weighted
  resources = memory:2048MiB

build out.bin: link in.o
`,
		},
		{
			name: "unknown_dim_ignored",
			ninja: `
pool weighted
  resources = memory:8192MiB,gpu:4

rule link
  command = true
  pool = weighted

build out.bin: link in.o
  resources = memory:1024MiB,gpu:1
`,
		},
		{
			name: "phony_in_unweighted_rule",
			ninja: `
pool weighted
  resources = memory:8192MiB

rule link
  command = true
  pool = weighted
  resources = memory:1024MiB

build out.bin: link in.o
build all: phony out.bin
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			outDir := filepath.Join(dir, "out/siso")
			if err := os.MkdirAll(outDir, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(outDir, "build.ninja"), []byte(tc.ninja), 0644); err != nil {
				t.Fatal(err)
			}
			t.Chdir(outDir)
			if _, err := Load(t.Context(), "build.ninja"); err != nil {
				t.Fatalf("Load failed: %v", err)
			}
		})
	}
}

func TestLoad_PoolResourcesError(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ninja   string
		wantErr error
	}{
		{
			name: "missing_resources",
			ninja: `
pool weighted
  resources = memory:8192MiB

rule link
  command = true
  pool = weighted

build out.bin: link in.o
`,
			wantErr: ErrMissingResourceMemory,
		},
		{
			name: "cpu_only_missing_memory",
			ninja: `
pool weighted
  resources = memory:8192MiB

rule link
  command = true
  pool = weighted

build out.bin: link in.o
  resources = cpu:2
`,
			wantErr: ErrMissingResourceMemory,
		},
		{
			name: "zero_memory",
			ninja: `
pool weighted
  resources = memory:8192MiB

rule link
  command = true
  pool = weighted

build out.bin: link in.o
  resources = memory:0MiB,cpu:1
`,
			wantErr: ninjautil.ErrInvalidResources,
		},
		{
			name: "zero_cpu",
			ninja: `
pool weighted
  resources = memory:8192MiB

rule link
  command = true
  pool = weighted

build out.bin: link in.o
  resources = memory:1024MiB,cpu:0
`,
			wantErr: ninjautil.ErrInvalidResources,
		},
		{
			name: "invalid_syntax",
			ninja: `
pool weighted
  resources = memory:8192MiB

rule link
  command = true
  pool = weighted

build out.bin: link in.o
  resources = memory:bad
`,
			wantErr: ninjautil.ErrInvalidResources,
		},
		{
			name: "multiple_resource_pools",
			ninja: `
pool weighted_a
  resources = memory:8GiB,cpu:8

pool weighted_b
  resources = memory:16GiB,cpu:4

rule link
  command = true
  pool = weighted_a
  resources = memory:1GiB

build out.bin: link in.o
`,
			wantErr: ErrMultipleResourcePools,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			outDir := filepath.Join(dir, "out/siso")
			if err := os.MkdirAll(outDir, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(outDir, "build.ninja"), []byte(tc.ninja), 0644); err != nil {
				t.Fatal(err)
			}
			t.Chdir(outDir)
			_, err := Load(t.Context(), "build.ninja")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Load err = %v; want %v", err, tc.wantErr)
			}
		})
	}
}

func TestGraph_StepLimitsAndResourceLimits(t *testing.T) {
	const miB = int64(1 << 20)
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "out/siso"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "build/config/siso"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "build/config/siso/main.star"), []byte(`
load("@builtin//struct.star", "module")

def init(ctx):
  return module(
    "config",
    step_config = "{}",
    filegroups = {},
    handlers = {},
  )
`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "out/siso/build.ninja"), []byte(`
pool weighted_pool
  depth = 4
  resources = memory:65536MiB,cpu:16

pool legacy_pool
  depth = 2

rule weighted_rule
  command = true
  pool = weighted_pool
  resources = memory:2048MiB

build a.out: weighted_rule
`), 0644); err != nil {
		t.Fatal(err)
	}

	t.Chdir(filepath.Join(dir, "out/siso"))
	bpath := build.NewPath(dir, "out/siso")
	nstate, err := Load(ctx, "build.ninja")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	config, err := buildconfig.New(ctx, "@config//main.star", map[string]string{}, map[string]fs.FS{
		"config":           os.DirFS(filepath.Join(dir, "build/config/siso")),
		"config_overrides": os.DirFS(filepath.Join(dir, "out/siso")),
	})
	if err != nil {
		t.Fatalf("buildconfig.New failed: %v", err)
	}
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = hfs.Close(ctx)
	})
	graph, err := NewGraph(ctx, "build.ninja", nstate, config, bpath, hfs, &StepConfig{}, &DepsLog{})
	if err != nil {
		t.Fatalf("NewGraph failed: %v", err)
	}

	wantStepLimits := map[string]int{
		"console":     1,
		"legacy_pool": 2,
	}
	if diff := cmp.Diff(wantStepLimits, graph.StepLimits(ctx)); diff != "" {
		t.Errorf("StepLimits mismatch (-want +got):\n%s", diff)
	}

	wantResourceLimits := map[string]semaphore.Resources{
		"weighted_pool": {MemoryBytes: 65536 * miB, CPU: 16},
	}
	if diff := cmp.Diff(wantResourceLimits, graph.ResourceLimits(ctx)); diff != "" {
		t.Errorf("ResourceLimits mismatch (-want +got):\n%s", diff)
	}
}

func TestGraph_UnknownOnlyResourcePool(t *testing.T) {
	const miB = int64(1 << 20)
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "out/siso"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "build/config/siso"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "build/config/siso/main.star"), []byte(`
load("@builtin//struct.star", "module")

def init(ctx):
  return module(
    "config",
    step_config = "{}",
    filegroups = {},
    handlers = {},
  )
`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "out/siso/build.ninja"), []byte(`
pool memory_pool
  depth = 4
  resources = memory:65536MiB,cpu:16

pool gpu_pool
  depth = 2
  resources = gpu:2

rule weighted_rule
  command = true
  pool = memory_pool
  resources = memory:2048MiB

rule gpu_rule
  command = true
  pool = gpu_pool
  resources = gpu:1

build a.out: weighted_rule
build b.out: gpu_rule
`), 0644); err != nil {
		t.Fatal(err)
	}

	t.Chdir(filepath.Join(dir, "out/siso"))
	bpath := build.NewPath(dir, "out/siso")
	nstate, err := Load(ctx, "build.ninja")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	config, err := buildconfig.New(ctx, "@config//main.star", map[string]string{}, map[string]fs.FS{
		"config":           os.DirFS(filepath.Join(dir, "build/config/siso")),
		"config_overrides": os.DirFS(filepath.Join(dir, "out/siso")),
	})
	if err != nil {
		t.Fatalf("buildconfig.New failed: %v", err)
	}
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = hfs.Close(ctx)
	})
	graph, err := NewGraph(ctx, "build.ninja", nstate, config, bpath, hfs, &StepConfig{}, &DepsLog{})
	if err != nil {
		t.Fatalf("NewGraph failed: %v", err)
	}

	wantStepLimits := map[string]int{
		"console":  1,
		"gpu_pool": 2,
	}
	if diff := cmp.Diff(wantStepLimits, graph.StepLimits(ctx)); diff != "" {
		t.Errorf("StepLimits mismatch (-want +got):\n%s", diff)
	}

	wantResourceLimits := map[string]semaphore.Resources{
		"memory_pool": {MemoryBytes: 65536 * miB, CPU: 16},
	}
	if diff := cmp.Diff(wantResourceLimits, graph.ResourceLimits(ctx)); diff != "" {
		t.Errorf("ResourceLimits mismatch (-want +got):\n%s", diff)
	}
}

func BenchmarkValidatePoolResources(b *testing.B) {
	ctx := b.Context()
	dir := b.TempDir()
	var sb strings.Builder
	sb.WriteString(`
pool memory_pool
  depth = 64
  resources = memory:128GiB,cpu:64

rule cc
  command = true

rule link
  command = true
  pool = memory_pool
`)
	const totalEdges = 100_000
	for i := range totalEdges {
		if i%20 == 0 {
			fmt.Fprintf(&sb, "build out_%d.bin: link\n  resources = memory:4096MiB,cpu:4\n", i)
		} else {
			fmt.Fprintf(&sb, "build out_%d.o: cc\n", i)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "build.ninja"), []byte(sb.String()), 0644); err != nil {
		b.Fatal(err)
	}
	state := ninjautil.NewState()
	p := ninjautil.NewManifestParser(state)
	p.SetWd(dir)
	if err := p.Load(ctx, "build.ninja"); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for b.Loop() {
		if err := validatePoolResources(ctx, state); err != nil {
			b.Fatal(err)
		}
	}
}
