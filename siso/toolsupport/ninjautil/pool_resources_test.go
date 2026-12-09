// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjautil

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestParseResources(t *testing.T) {
	const (
		kiB = int64(1 << 10)
		miB = int64(1 << 20)
		giB = int64(1 << 30)
		tiB = int64(1 << 40)
	)
	for _, tc := range []struct {
		name       string
		input      string
		want       Resources
		wantString string
	}{
		{
			name:       "memory_mib_and_cpu",
			input:      "memory:1024MiB,cpu:4",
			want:       Resources{MemoryBytes: 1024 * miB, CPU: 4},
			wantString: "memory:1GiB,cpu:4",
		},
		{
			name:       "memory_gib_only",
			input:      "memory:4GiB",
			want:       Resources{MemoryBytes: 4 * giB},
			wantString: "memory:4GiB",
		},
		{
			name:       "memory_kib",
			input:      "memory:512KiB",
			want:       Resources{MemoryBytes: 512 * kiB},
			wantString: "memory:512KiB",
		},
		{
			name:       "memory_tib",
			input:      "memory:2TiB",
			want:       Resources{MemoryBytes: 2 * tiB},
			wantString: "memory:2TiB",
		},
		{
			name:       "memory_bytes_suffix",
			input:      "memory:1500B",
			want:       Resources{MemoryBytes: 1500},
			wantString: "memory:1500B",
		},
		{
			name:       "memory_bare_bytes",
			input:      "memory:4096",
			want:       Resources{MemoryBytes: 4096},
			wantString: "memory:4KiB",
		},
		{
			name:       "memory_decimal_mb",
			input:      "memory:10MB",
			want:       Resources{MemoryBytes: 10_000_000},
			wantString: "memory:10000000B",
		},
		{
			name:       "cpu_only",
			input:      "cpu:8",
			want:       Resources{CPU: 8},
			wantString: "cpu:8",
		},
		{
			name:       "unknown_dim_ignored",
			input:      "memory:2048MiB,gpu:2,cpu:1,disk_io:0",
			want:       Resources{MemoryBytes: 2048 * miB, CPU: 1},
			wantString: "memory:2GiB,cpu:1",
		},
		{
			name:       "unknown_dim_with_suffix_ignored",
			input:      "memory:2048MiB,disk:10GiB,duration:30s,latency:500ms,disk_io:0,cpu:2",
			want:       Resources{MemoryBytes: 2048 * miB, CPU: 2},
			wantString: "memory:2GiB,cpu:2",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			got, err := ParseResources(ctx, tc.input)
			if err != nil {
				t.Fatalf("ParseResources(%q) failed: %v", tc.input, err)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("ParseResources(%q) mismatch (-want +got):\n%s", tc.input, diff)
			}
			if gotStr := got.String(); gotStr != tc.wantString {
				t.Errorf("Resources.String() = %q; want %q", gotStr, tc.wantString)
			}
			roundTrip, err := ParseResources(ctx, got.String())
			if err != nil {
				t.Fatalf("ParseResources(%q) round-trip failed: %v", got.String(), err)
			}
			if diff := cmp.Diff(got, roundTrip); diff != "" {
				t.Errorf("round-trip mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestParseResources_Error(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
	}{
		{name: "empty", input: ""},
		{name: "whitespace", input: "memory:1024MiB, cpu:4"},
		{name: "missing_colon", input: "memory"},
		{name: "empty_key", input: ":1024MiB"},
		{name: "empty_val", input: "memory:"},
		{name: "trailing_comma", input: "memory:1024MiB,"},
		{name: "unknown_suffix", input: "memory:1G"},
		{name: "zero_memory", input: "memory:0"},
		{name: "zero_memory_mib", input: "memory:0MiB"},
		{name: "negative_memory", input: "memory:-512MiB"},
		{name: "plus_memory", input: "memory:+4GiB"},
		{name: "memory_overflow", input: "memory:99999999TiB"},
		{name: "zero_cpu", input: "cpu:0"},
		{name: "negative_cpu", input: "cpu:-2"},
		{name: "plus_cpu", input: "cpu:+2"},
		{name: "negative_unknown", input: "gpu:-1"},
		{name: "plus_unknown", input: "gpu:+1"},
		{name: "non_numeric_unknown", input: "gpu:abc"},
		{name: "invalid_suffix_unknown", input: "gpu:10!"},
		{name: "overflow_unknown", input: "gpu:9223372036854775808"},
		{name: "duplicate_memory", input: "memory:100MiB,memory:200MiB"},
		{name: "duplicate_cpu", input: "cpu:1,cpu:2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseResources(t.Context(), tc.input)
			if !errors.Is(err, ErrInvalidResources) {
				t.Fatalf("ParseResources(%q) = %+v, %v; want ErrInvalidResources", tc.input, got, err)
			}
		})
	}
}

func TestParsePoolResources(t *testing.T) {
	const (
		miB = int64(1 << 20)
		giB = int64(1 << 30)
	)
	ctx := t.Context()
	dir := t.TempDir()
	fname := filepath.Join(dir, "build.ninja")
	err := os.WriteFile(fname, []byte(`
mem_limit = 64GiB

pool weighted_pool
  depth = 4
  resources = memory:$mem_limit,cpu:16

pool mem_only_pool
  resources = memory:8192MiB,custom:3

pool depth_only_pool
  depth = 2

rule cc
  command = true
  pool = weighted_pool
  resources = memory:512MiB

build a.o: cc a.c
build b.o: cc b.c
  resources = memory:2048MiB,cpu:2
`), 0644)
	if err != nil {
		t.Fatal(err)
	}

	state := NewState()
	p := NewManifestParser(state)
	p.SetWd(dir)
	if err := p.Load(ctx, "build.ninja"); err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	wp, ok := state.lookupPool([]byte("weighted_pool"))
	if !ok {
		t.Fatalf("weighted_pool not found")
	}
	if !wp.HasResources() || wp.Depth() != 4 {
		t.Errorf("weighted_pool HasResources=%v Depth=%d; want true, 4", wp.HasResources(), wp.Depth())
	}
	if diff := cmp.Diff(Resources{MemoryBytes: 64 * giB, CPU: 16}, wp.Resources()); diff != "" {
		t.Errorf("weighted_pool Resources mismatch (-want +got):\n%s", diff)
	}

	mp, ok := state.lookupPool([]byte("mem_only_pool"))
	if !ok {
		t.Fatalf("mem_only_pool not found")
	}
	if !mp.HasResources() || mp.Depth() != 0 {
		t.Errorf("mem_only_pool HasResources=%v Depth=%d; want true, 0", mp.HasResources(), mp.Depth())
	}
	if diff := cmp.Diff(Resources{MemoryBytes: 8192 * miB}, mp.Resources()); diff != "" {
		t.Errorf("mem_only_pool Resources mismatch (-want +got):\n%s", diff)
	}

	dp, ok := state.lookupPool([]byte("depth_only_pool"))
	if !ok {
		t.Fatalf("depth_only_pool not found")
	}
	if dp.HasResources() || dp.Depth() != 2 {
		t.Errorf("depth_only_pool HasResources=%v Depth=%d; want false, 2", dp.HasResources(), dp.Depth())
	}

	edges := state.Edges()
	if len(edges) != 2 {
		t.Fatalf("got %d edges; want 2", len(edges))
	}
	if got := edges[0].Binding("resources"); got != "memory:512MiB" {
		t.Errorf("edges[0].Binding(resources) = %q; want %q", got, "memory:512MiB")
	}
	if got := edges[1].Binding("resources"); got != "memory:2048MiB,cpu:2" {
		t.Errorf("edges[1].Binding(resources) = %q; want %q", got, "memory:2048MiB,cpu:2")
	}
}

func TestParsePoolResources_MultiChunk(t *testing.T) {
	const giB = int64(1 << 30)
	ctx := t.Context()
	dir := t.TempDir()

	// Exceed the 1 MiB chunk split threshold so the top-level variable and the
	// pool referencing it land in different chunks.
	var sb strings.Builder
	sb.WriteString("pool_depth = 8\n")
	sb.WriteString("mem_limit = 64GiB\n")
	padding := "# " + strings.Repeat("x", 100) + "\n"
	for sb.Len() < 2*1024*1024 {
		sb.WriteString(padding)
	}
	sb.WriteString(`
pool weighted_pool
  depth = $pool_depth
  resources = memory:$mem_limit,cpu:16

rule cc
  command = true
  pool = weighted_pool
  resources = memory:512MiB

build a.o: cc a.c
`)
	buf := []byte(sb.String())
	if chunks := splitIntoChunks(ctx, buf); len(chunks) < 2 {
		t.Fatalf("splitIntoChunks returned %d chunk(s); want >= 2", len(chunks))
	}
	if err := os.WriteFile(filepath.Join(dir, "build.ninja"), buf, 0644); err != nil {
		t.Fatal(err)
	}

	state := NewState()
	p := NewManifestParser(state)
	p.SetWd(dir)
	if err := p.Load(ctx, "build.ninja"); err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	wp, ok := state.lookupPool([]byte("weighted_pool"))
	if !ok {
		t.Fatalf("weighted_pool not found")
	}
	if wp.Depth() != 8 {
		t.Errorf("weighted_pool Depth = %d; want 8", wp.Depth())
	}
	if diff := cmp.Diff(Resources{MemoryBytes: 64 * giB, CPU: 16}, wp.Resources()); diff != "" {
		t.Errorf("weighted_pool Resources mismatch (-want +got):\n%s", diff)
	}
	var printed bytes.Buffer
	state.Edges()[0].Print(&printed)
	if !strings.Contains(printed.String(), "resources = memory:64GiB,cpu:16") {
		t.Errorf("Edge.Print missing formatted resources, got:\n%s", printed.String())
	}
}

func TestParsePoolResources_SubninjaScoping(t *testing.T) {
	const giB = int64(1 << 30)
	ctx := t.Context()
	dir := t.TempDir()

	parentNinja := `
direct_depth = 4
direct_mem = 16GiB
base_depth = 6
trans_depth = $base_depth
base_depth = 60
base_mem = 32GiB
trans_mem = $base_mem
base_mem = 256GiB
cpu_limit = 8

subninja sub.ninja

direct_depth = 40
direct_mem = 128GiB
trans_depth = 66
trans_mem = 512GiB
base_depth = 99
base_mem = 1024GiB
cpu_limit = 64
`
	subNinja := `
pool direct_pool
  depth = $direct_depth
  resources = memory:$direct_mem,cpu:$cpu_limit

pool transitive_pool
  depth = $trans_depth
  resources = memory:$trans_mem,cpu:$cpu_limit
`
	if err := os.WriteFile(filepath.Join(dir, "build.ninja"), []byte(parentNinja), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub.ninja"), []byte(subNinja), 0644); err != nil {
		t.Fatal(err)
	}

	state := NewState()
	p := NewManifestParser(state)
	p.SetWd(dir)
	if err := p.Load(ctx, "build.ninja"); err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	dp, ok := state.lookupPool([]byte("direct_pool"))
	if !ok {
		t.Fatalf("direct_pool not found")
	}
	if dp.Depth() != 4 {
		t.Errorf("direct_pool Depth = %d; want 4", dp.Depth())
	}
	if diff := cmp.Diff(Resources{MemoryBytes: 16 * giB, CPU: 8}, dp.Resources()); diff != "" {
		t.Errorf("direct_pool Resources mismatch (-want +got):\n%s", diff)
	}

	tp, ok := state.lookupPool([]byte("transitive_pool"))
	if !ok {
		t.Fatalf("transitive_pool not found")
	}
	if tp.Depth() != 6 {
		t.Errorf("transitive_pool Depth = %d; want 6", tp.Depth())
	}
	if diff := cmp.Diff(Resources{MemoryBytes: 32 * giB, CPU: 8}, tp.Resources()); diff != "" {
		t.Errorf("transitive_pool Resources mismatch (-want +got):\n%s", diff)
	}
}

func TestParsePoolResources_Errors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ninja string
	}{
		{
			name: "missing_depth_and_resources",
			ninja: `
pool bad
`,
		},
		{
			name: "invalid_resources",
			ninja: `
pool bad
  depth = 1
  resources = memory:abc
`,
		},
		{
			name: "empty_resources",
			ninja: `
pool bad
  depth = 1
  resources =
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "build.ninja"), []byte(tc.ninja), 0644); err != nil {
				t.Fatal(err)
			}
			state := NewState()
			p := NewManifestParser(state)
			p.SetWd(dir)
			if err := p.Load(t.Context(), "build.ninja"); err == nil {
				t.Fatalf("Load succeeded; want error for %s", tc.name)
			}
		})
	}
}
