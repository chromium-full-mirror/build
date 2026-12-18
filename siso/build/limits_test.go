// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"runtime"
	"testing"

	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/sync/semaphore"
)

func TestApplyLimitsOverrides_LocalMemBytes(t *testing.T) {
	const (
		miB = int64(1 << 20)
		giB = int64(1 << 30)
	)
	for _, tc := range []struct {
		name      string
		override  string
		wantLocal int
		wantMem   int64
	}{
		{
			name:      "local_and_local_mem_mib",
			override:  "local=16,local_mem=65536MiB",
			wantLocal: 16,
			wantMem:   65536 * miB,
		},
		{
			name:      "local_mem_gib",
			override:  "local_mem=64GiB",
			wantLocal: 8,
			wantMem:   64 * giB,
		},
		{
			name:      "local_mem_bare_bytes",
			override:  "local_mem=67108864",
			wantLocal: 8,
			wantMem:   64 * miB,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Limits{Local: 8}
			applyLimitsOverrides(t.Context(), &got, tc.override)
			if got.Local != tc.wantLocal {
				t.Errorf("Local = %d; want %d", got.Local, tc.wantLocal)
			}
			if got.LocalMemBytes != tc.wantMem {
				t.Errorf("LocalMemBytes = %d; want %d", got.LocalMemBytes, tc.wantMem)
			}
			if !got.LocalMemExplicit {
				t.Errorf("LocalMemExplicit = false; want true")
			}
		})
	}
}

func TestApplyLimitsOverrides_InvalidLocalMemIgnored(t *testing.T) {
	const initial = int64(4096) << 20
	for _, tc := range []struct {
		name     string
		override string
	}{
		{name: "zero", override: "local_mem=0"},
		{name: "negative", override: "local_mem=-10"},
		{name: "non_numeric", override: "local_mem=abc"},
		{name: "unknown_suffix", override: "local_mem=1G"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Limits{Local: 8, LocalMemBytes: initial}
			applyLimitsOverrides(t.Context(), &got, tc.override)
			if got.LocalMemBytes != initial {
				t.Errorf("LocalMemBytes = %d; want %d (invalid override ignored)", got.LocalMemBytes, initial)
			}
			if got.LocalMemExplicit {
				t.Errorf("LocalMemExplicit = true; want false")
			}
		})
	}
}

func TestLimitForLocalMem(t *testing.T) {
	switch runtime.GOOS {
	case "linux", "darwin", "windows":
	default:
		t.Skipf("host.MemoryTotal is not implemented on %s", runtime.GOOS)
	}
	got := limitForLocalMem(t.Context())
	if got <= 0 {
		t.Errorf("limitForLocalMem() = %d; want > 0", got)
	}
}

func TestDefaultLimitsFor(t *testing.T) {
	for _, tc := range []struct {
		name         string
		numCPU       int
		procs        int
		wantStep     int
		wantScanDeps int
		wantLocal    int
	}{
		{
			name:         "small_vm_8_cpus",
			numCPU:       8,
			procs:        8,
			wantStep:     2048,
			wantScanDeps: 16,
			wantLocal:    8,
		},
		{
			name:         "medium_16_cpus",
			numCPU:       16,
			procs:        16,
			wantStep:     4096,
			wantScanDeps: 32,
			wantLocal:    16,
		},
		{
			name:         "cap_boundary_32_cpus",
			numCPU:       32,
			procs:        32,
			wantStep:     8192,
			wantScanDeps: 64,
			wantLocal:    32,
		},
		{
			name:         "large_128_cpus_capped",
			numCPU:       128,
			procs:        128,
			wantStep:     8192,
			wantScanDeps: 256,
			wantLocal:    128,
		},
		{
			name:         "capped_gomaxprocs_on_384_cpus",
			numCPU:       384,
			procs:        128,
			wantStep:     8192,
			wantScanDeps: 256,
			wantLocal:    384,
		},
		{
			name:         "explicit_low_gomaxprocs_on_192_cpus",
			numCPU:       192,
			procs:        8,
			wantStep:     2048,
			wantScanDeps: 16,
			wantLocal:    192,
		},
		{
			name:         "explicit_high_gomaxprocs_clamped_to_numcpu",
			numCPU:       8,
			procs:        64,
			wantStep:     2048,
			wantScanDeps: 128,
			wantLocal:    8,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := defaultLimitsFor(t.Context(), tc.numCPU, tc.procs)
			if got.Step != tc.wantStep {
				t.Errorf("Step = %d; want %d", got.Step, tc.wantStep)
			}
			if got.Preproc != tc.wantStep {
				t.Errorf("Preproc = %d; want %d", got.Preproc, tc.wantStep)
			}
			if got.Cache != tc.wantStep {
				t.Errorf("Cache = %d; want %d", got.Cache, tc.wantStep)
			}
			if got.TwoPhaseCache != tc.wantStep {
				t.Errorf("TwoPhaseCache = %d; want %d", got.TwoPhaseCache, tc.wantStep)
			}
			if got.ScanDeps != tc.wantScanDeps {
				t.Errorf("ScanDeps = %d; want %d", got.ScanDeps, tc.wantScanDeps)
			}
			if got.Local != tc.wantLocal {
				t.Errorf("Local = %d; want %d", got.Local, tc.wantLocal)
			}
			if got.Remote != limitForRemote(tc.numCPU) {
				t.Errorf("Remote = %d; want %d", got.Remote, limitForRemote(tc.numCPU))
			}
			if got.Thread != 0 {
				t.Errorf("Thread = %d; want 0", got.Thread)
			}
		})
	}
}

func TestApplyLimitsOverrides_RemoteRaisesStep(t *testing.T) {
	for _, tc := range []struct {
		name             string
		override         string
		wantStep         int
		wantRemote       int
		wantStepExplicit bool
	}{
		{
			name:       "remote_above_step_raises_step",
			override:   "remote=12000",
			wantStep:   12000,
			wantRemote: 12000,
		},
		{
			name:       "remote_below_step_keeps_step",
			override:   "remote=512",
			wantStep:   2048,
			wantRemote: 512,
		},
		{
			name:             "explicit_step_before_remote_preserved",
			override:         "step=4000,remote=12000",
			wantStep:         4000,
			wantRemote:       12000,
			wantStepExplicit: true,
		},
		{
			name:             "explicit_step_after_remote_preserved",
			override:         "remote=12000,step=4000",
			wantStep:         4000,
			wantRemote:       12000,
			wantStepExplicit: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Limits{Step: 2048, Remote: 640}
			applyLimitsOverrides(t.Context(), &got, tc.override)
			if got.Step != tc.wantStep {
				t.Errorf("Step = %d; want %d", got.Step, tc.wantStep)
			}
			if got.Remote != tc.wantRemote {
				t.Errorf("Remote = %d; want %d", got.Remote, tc.wantRemote)
			}
			if got.StepExplicit != tc.wantStepExplicit {
				t.Errorf("StepExplicit = %t; want %t", got.StepExplicit, tc.wantStepExplicit)
			}
		})
	}
}

type resourceLimitsGraph struct {
	fakeGraph
	resourceLimits map[string]semaphore.Resources
}

func (g resourceLimitsGraph) ResourceLimits(context.Context) map[string]semaphore.Resources {
	return g.resourceLimits
}

func TestNew_LocalSemaCapacity(t *testing.T) {
	const (
		kiB = int64(1 << 10)
		giB = int64(1 << 30)
	)
	for _, tc := range []struct {
		name             string
		local            int
		localMemBytes    int64
		localMemExplicit bool
		resourceLimits   map[string]semaphore.Resources
		wantCap          semaphore.Resources
		wantName         string
	}{
		{
			name:          "no_pool_leaves_memory_unbounded",
			local:         8,
			localMemBytes: 247570160 * kiB,
			wantCap:       semaphore.Resources{CPU: 8},
			wantName:      "localexec/8",
		},
		{
			name:             "no_pool_explicit_local_mem_applied",
			local:            8,
			localMemBytes:    64 * giB,
			localMemExplicit: true,
			wantCap:          semaphore.Resources{MemoryBytes: 64 * giB, CPU: 8},
			wantName:         "localexec/8,64GiB",
		},
		{
			name:          "cpu_only_pool_leaves_memory_unbounded",
			local:         8,
			localMemBytes: 64 * giB,
			resourceLimits: map[string]semaphore.Resources{
				"cpu_pool": {CPU: 4},
			},
			wantCap:  semaphore.Resources{CPU: 4},
			wantName: "localexec/4",
		},
		{
			name:             "cpu_only_pool_explicit_local_mem_applied",
			local:            8,
			localMemBytes:    16 * giB,
			localMemExplicit: true,
			resourceLimits: map[string]semaphore.Resources{
				"cpu_pool": {CPU: 4},
			},
			wantCap:  semaphore.Resources{MemoryBytes: 16 * giB, CPU: 4},
			wantName: "localexec/4,16GiB",
		},
		{
			name:          "memory_pool_clamps_to_smaller_host_mem",
			local:         8,
			localMemBytes: 16 * giB,
			resourceLimits: map[string]semaphore.Resources{
				"memory_pool": {MemoryBytes: 32 * giB, CPU: 4},
			},
			wantCap:  semaphore.Resources{MemoryBytes: 16 * giB, CPU: 4},
			wantName: "localexec/4,16GiB",
		},
		{
			name:          "memory_pool_clamps_to_smaller_pool_mem",
			local:         8,
			localMemBytes: 64 * giB,
			resourceLimits: map[string]semaphore.Resources{
				"memory_pool": {MemoryBytes: 16 * giB, CPU: 16},
			},
			wantCap:  semaphore.Resources{MemoryBytes: 16 * giB, CPU: 8},
			wantName: "localexec/8,16GiB",
		},
		{
			name:          "memory_pool_uses_pool_mem_when_host_mem_zero",
			local:         8,
			localMemBytes: 0,
			resourceLimits: map[string]semaphore.Resources{
				"memory_pool": {MemoryBytes: 16 * giB, CPU: 4},
			},
			wantCap:  semaphore.Resources{MemoryBytes: 16 * giB, CPU: 4},
			wantName: "localexec/4,16GiB",
		},
		{
			name:             "memory_pool_explicit_overrides_upward_cpu_clamps",
			local:            8,
			localMemBytes:    32 * giB,
			localMemExplicit: true,
			resourceLimits: map[string]semaphore.Resources{
				"memory_pool": {MemoryBytes: 16 * giB, CPU: 4},
			},
			wantCap:  semaphore.Resources{MemoryBytes: 32 * giB, CPU: 4},
			wantName: "localexec/4,32GiB",
		},
		{
			name:             "memory_pool_explicit_overrides_downward",
			local:            8,
			localMemBytes:    8 * giB,
			localMemExplicit: true,
			resourceLimits: map[string]semaphore.Resources{
				"memory_pool": {MemoryBytes: 32 * giB, CPU: 4},
			},
			wantCap:  semaphore.Resources{MemoryBytes: 8 * giB, CPU: 4},
			wantName: "localexec/4,8GiB",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cleanupCtx := context.WithoutCancel(ctx)
			hfs, err := hashfs.New(ctx, hashfs.Option{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = hfs.Close(cleanupCtx) })

			limits := UnitTestLimits(ctx)
			limits.Local = tc.local
			limits.LocalMemBytes = tc.localMemBytes
			limits.LocalMemExplicit = tc.localMemExplicit

			b, err := New(ctx, resourceLimitsGraph{resourceLimits: tc.resourceLimits}, Options{
				Path:   NewPath(t.TempDir(), "out/siso"),
				HashFS: hfs,
				Limits: limits,
			})
			if err != nil {
				t.Fatalf("New failed: %v", err)
			}
			t.Cleanup(func() { _ = b.Close() })

			if got := b.localSema.ResourceCapacity(); got != tc.wantCap {
				t.Errorf("localSema.ResourceCapacity() = %+v; want %+v", got, tc.wantCap)
			}
			if got := b.localSema.Name(); got != tc.wantName {
				t.Errorf("localSema.Name() = %q; want %q", got, tc.wantName)
			}
		})
	}
}
