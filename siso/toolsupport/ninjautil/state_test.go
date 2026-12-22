// Copyright 2024 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjautil

import (
	"bytes"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestState_Targets(t *testing.T) {
	dir := t.TempDir()
	dir = filepath.Join(dir, "out/siso")
	err := os.MkdirAll(dir, 0755)
	if err != nil {
		t.Fatal(err)
	}

	t.Chdir(dir)

	err = os.MkdirAll(filepath.Join(dir, "../../foo"), 0755)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(filepath.Join(dir, "../../foo/foo.cc"), []byte(`
#include "foo/foo.h"
#include "foo/foo_util.h"
`), 0644)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(filepath.Join(dir, "../../foo/foo.h"), nil, 0644)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(filepath.Join(dir, "../../foo/foo_util.h"), nil, 0644)
	if err != nil {
		t.Fatal(err)
	}

	inputNoDefault := `
rule cxx
  command = clang++ -c ${in} ${out}

build obj/foo.o: cxx ../../foo/foo.cc

build foo: phony obj/foo.o
build all: phony foo
build full: phony foo obj/foo.o
`

	input := inputNoDefault + `
default all
`
	for _, tc := range []struct {
		name    string
		input   string
		args    []string
		want    []string
		wantErr bool
	}{
		{
			name:  "no_default",
			input: inputNoDefault,
			args:  nil,
			want:  []string{"all", "full"},
		},
		{
			name:  "default",
			input: input,
			args:  nil,
			want:  []string{"all"},
		},
		{
			name:  "all_given",
			input: input,
			args:  []string{"all"},
			want:  []string{"all"},
		},
		{
			name:  "foo_given",
			input: input,
			args:  []string{"foo"},
			want:  []string{"foo"},
		},
		{
			name:  "dotslash",
			input: input,
			args:  []string{"./foo"},
			want:  []string{"foo"},
		},
		{
			name:  "dotslash_extra",
			input: input,
			args:  []string{".////obj////foo.o"},
			want:  []string{"obj/foo.o"},
		},
		{
			name:    "wrong_target",
			input:   input,
			args:    []string{"bar"},
			wantErr: true,
		},
		{
			name:  "special^",
			input: input,
			args:  []string{"../../foo/foo.cc^"},
			want:  []string{"obj/foo.o"},
		},
		{
			name:    "missing^",
			input:   input,
			args:    []string{"../../foo/bar.cc^"},
			wantErr: true,
		},
		{
			name:  "header^",
			input: input,
			args:  []string{"../../foo/foo.h^"},
			want:  []string{"obj/foo.o"},
		},
		{
			name:  "dotslash^",
			input: input,
			args:  []string{"./../../foo/foo.h^"},
			want:  []string{"obj/foo.o"},
		},
		{
			name:  "dotslash_extra^",
			input: input,
			args:  []string{"./////..///////../foo/foo.h^"},
			want:  []string{"obj/foo.o"},
		},
		{
			name:    "missing-header^",
			input:   input,
			args:    []string{"../../foo/bar.h^"},
			wantErr: true,
		},
		{
			name:  "header^-include",
			input: input,
			args:  []string{"../../foo/foo_util.h^"},
			want:  []string{"obj/foo.o"},
		},
		{
			name: "phony_resolver",
			input: `
rule cxx
  command = clang++ -c ${in} ${out}

build inputdeps: phony ../../foo/foo.cc
build web_navigation.cc: cxx inputdeps
`,
			args: []string{"../../foo/foo.cc^"},
			want: []string{"web_navigation.cc"},
		},
		{
			name: "phony_resolver_no_real",
			input: `
build phony1: phony ../../foo/foo.cc
build phony2: phony phony1
`,
			args: []string{"../../foo/foo.cc^"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			err := os.WriteFile("input", []byte(tc.input), 0644)
			if err != nil {
				t.Fatal(err)
			}
			state := NewState()
			p := NewManifestParser(state)
			err = p.Load(ctx, "input")
			if err != nil {
				t.Fatalf("parse %v", err)
			}
			nodes, err := state.Targets(tc.args)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("state.Targets(%q)=%q, %v; want %q; err=%t", tc.args, nodes, err, tc.want, tc.wantErr)
			}
			var got []string
			for _, n := range nodes {
				got = append(got, n.Path())
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("state.Targets(%q) diff -want +got:\n%s", tc.args, diff)
			}
		})
	}
}

// TestState_PostCloseAccess verifies that every reader on Edge / fileScope
// returns the same data after the manifest mappings are released, and that
// a redundant explicit Close is idempotent.
func TestState_PostCloseAccess(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()

	// Cover the paths that hold byte slices into the manifest:
	//   * top-level fileScope vars (cflags)
	//   * rule bindings (command, description, rspfile, rspfile_content)
	//   * per-edge build vars including a recursive $cflags reference
	//   * subninja with its own scope chain and edge bindings
	//   * a custom pool referenced from an edge
	main := `
cflags = -O2 -Wall

pool slow
  depth = 1

rule cc
  command = clang $cflags -c $in -o $out
  description = CC $out
  rspfile = $out.rsp
  rspfile_content = $cflags $in

build out/foo.o: cc src/foo.cc
  cflags = $cflags -DFEATURE
build out/bar.o: cc src/bar.cc
  pool = slow

subninja sub.ninja
`
	sub := `
rule link
  command = clang++ $ldflags $in -o $out
  description = LINK $out

ldflags = -lc

build out/prog: link out/foo.o out/bar.o
  ldflags = $ldflags -lm
`
	if err := os.WriteFile(filepath.Join(dir, "build.ninja"), []byte(main), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub.ninja"), []byte(sub), 0644); err != nil {
		t.Fatal(err)
	}

	state := NewState()
	p := NewManifestParser(state)
	p.SetWd(dir)
	if err := p.Load(ctx, "build.ninja"); err != nil {
		t.Fatalf("Load: %v", err)
	}

	type Snap struct {
		Path         string
		Rule         string
		Pool         string
		Cmd          string
		Desc         string
		RawCmd       string
		RawDesc      string
		RawRsp       string
		RawRspfile   string
		UnescapedCmd string
		CmdHash      []byte
		PrintOut     string
	}
	type edgeRef struct {
		path string
		edge *Edge
	}
	var edges []edgeRef
	for _, n := range state.AllNodes() {
		e, ok := n.InEdge()
		if !ok || e.IsPhony() {
			continue
		}
		edges = append(edges, edgeRef{path: n.Path(), edge: e})
	}
	if len(edges) != 3 {
		t.Fatalf("expected 3 edges, got %d", len(edges))
	}

	snapshot := func() []Snap {
		out := make([]Snap, 0, len(edges))
		for _, er := range edges {
			pool := ""
			if p := er.edge.Pool(); p != nil {
				pool = p.Name()
			}
			var pb bytes.Buffer
			er.edge.Print(&pb)
			out = append(out, Snap{
				Path:         er.path,
				Rule:         er.edge.RuleName(),
				Pool:         pool,
				Cmd:          er.edge.Binding("command"),
				Desc:         er.edge.Binding("description"),
				RawCmd:       er.edge.RawBinding("command"),
				RawDesc:      er.edge.RawBinding("description"),
				RawRsp:       er.edge.RawBinding("rspfile_content"),
				RawRspfile:   er.edge.RawBinding("rspfile"),
				UnescapedCmd: er.edge.UnescapedBinding("command"),
				CmdHash:      append([]byte(nil), er.edge.CmdHash(nil)...),
				PrintOut:     pb.String(),
			})
		}
		return out
	}

	before := snapshot()
	if err := state.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	after := snapshot()

	if diff := cmp.Diff(before, after); diff != "" {
		t.Errorf("edge readouts changed after Close (-before +after):\n%s", diff)
	}

	// Sanity-check the values themselves so a regression that returns
	// stable-but-wrong data also fails.
	wantCmd := map[string]string{
		"out/foo.o": "clang -O2 -Wall -DFEATURE -c src/foo.cc -o out/foo.o",
		"out/bar.o": "clang -O2 -Wall -c src/bar.cc -o out/bar.o",
		"out/prog":  "clang++ -lc -lm out/foo.o out/bar.o -o out/prog",
	}
	for _, s := range after {
		if got, want := s.Cmd, wantCmd[s.Path]; got != want {
			t.Errorf("%s command after Close = %q; want %q", s.Path, got, want)
		}
	}

	// Top-level binding lookup also reads from the (now frozen) shardBindings.
	if got := state.Binding("cflags"); got != "-O2 -Wall" {
		t.Errorf("state.Binding(cflags) after Close = %q; want %q", got, "-O2 -Wall")
	}

	// Close is idempotent; calling it again must not error or crash.
	if err := state.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

func TestState_OutEdges(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	manifest := `
rule cc
  command = clang -c $in -o $out
rule link
  command = clang++ $in -o $out

build a.o: cc a.cc | common.h
build b.o: cc b.cc | common.h
build prog: link a.o b.o
`
	if err := os.WriteFile(filepath.Join(dir, "build.ninja"), []byte(manifest), 0644); err != nil {
		t.Fatal(err)
	}
	state := NewState()
	p := NewManifestParser(state)
	p.SetWd(dir)
	if err := p.Load(ctx, "build.ninja"); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if state.outEdges != nil || state.outEdgeIdx != nil {
		t.Fatalf("outEdges built eagerly during Load")
	}

	prog, ok := state.LookupNodeByPath("prog")
	if !ok {
		t.Fatal("missing prog")
	}
	if prog.HasOut() {
		t.Errorf("prog.HasOut() = true; want false")
	}
	if outs := state.OutEdges(prog); len(outs) != 0 {
		t.Errorf("state.OutEdges(prog) = %v; want empty", outs)
	}
	if state.outEdges != nil {
		t.Errorf("OutEdges on node with HasOut()==false triggered buildOutEdges")
	}

	for _, tc := range []struct {
		path string
		want []string
	}{
		{path: "common.h", want: []string{"a.o", "b.o"}},
		{path: "a.cc", want: []string{"a.o"}},
		{path: "b.cc", want: []string{"b.o"}},
		{path: "a.o", want: []string{"prog"}},
		{path: "b.o", want: []string{"prog"}},
	} {
		n, ok := state.LookupNodeByPath(tc.path)
		if !ok {
			t.Fatalf("missing %s", tc.path)
		}
		if !n.HasOut() {
			t.Errorf("%s.HasOut() = false; want true", tc.path)
		}
		var got []string
		for _, edge := range state.OutEdges(n) {
			for _, out := range edge.Outputs() {
				got = append(got, out.Path())
			}
		}
		if diff := cmp.Diff(tc.want, got); diff != "" {
			t.Errorf("state.OutEdges(%s) diff (-want +got):\n%s", tc.path, diff)
		}
	}
}

func TestState_ZstdBuf(t *testing.T) {
	defer func(maxSize int) { zstdBufPoolMax = maxSize }(zstdBufPoolMax)
	zstdBufPoolMax = 128 << 10

	ctx := t.Context()
	s := NewState()
	a := s.getZstdBuf(ctx, 40<<10)
	b := s.getZstdBuf(ctx, 40<<10)
	med := s.getZstdBuf(ctx, 100<<10)
	big := s.getZstdBuf(ctx, 200<<10)
	empty := s.getZstdBuf(ctx, 0)

	if len(empty.data) != 0 || empty.backing != nil {
		t.Errorf("empty: len=%d backing=%v; want empty", len(empty.data), empty.backing)
	}
	s.putZstdBuf(ctx, empty)

	for _, tc := range []struct {
		name        string
		zb          zstdBuf
		wantLen     int
		wantBacking int
		wantPooled  bool
	}{
		{name: "a", zb: a, wantLen: 40 << 10, wantBacking: 64 << 10, wantPooled: true},
		{name: "b", zb: b, wantLen: 40 << 10, wantBacking: 64 << 10, wantPooled: true},
		{name: "med", zb: med, wantLen: 100 << 10, wantBacking: 128 << 10, wantPooled: true},
		{name: "big", zb: big, wantLen: 200 << 10, wantBacking: 200 << 10, wantPooled: false},
	} {
		if len(tc.zb.data) != tc.wantLen || cap(tc.zb.data) != tc.wantLen {
			t.Errorf("%s: len=%d cap=%d; want %d", tc.name, len(tc.zb.data), cap(tc.zb.data), tc.wantLen)
		}
		if len(tc.zb.backing) != tc.wantBacking {
			t.Errorf("%s: backing len=%d; want %d", tc.name, len(tc.zb.backing), tc.wantBacking)
		}
		if tc.zb.pooled != tc.wantPooled {
			t.Errorf("%s: pooled=%v; want %v", tc.name, tc.zb.pooled, tc.wantPooled)
		}
	}

	// Concurrent buffers must not overlap.
	for i, buf := range [][]byte{a.data, b.data, med.data, big.data} {
		for j := range buf {
			buf[j] = byte('a' + i)
		}
	}
	for i, buf := range [][]byte{a.data, b.data, med.data, big.data} {
		if bytes.Count(buf, []byte{byte('a' + i)}) != len(buf) {
			t.Errorf("buffer %c was overwritten", 'a'+i)
		}
	}

	// Only pooled buffers are tracked in s.allocs; big is freed on putZstdBuf.
	if got := len(s.allocs); got != 3 {
		t.Errorf("allocs=%d; want 3 (a, b, med; not dedicated big)", got)
	}

	// Returning a and requesting another 64 KiB-class buffer reuses a's backing
	// without allocating a new mapping.
	aPtr := &a.backing[0]
	s.putZstdBuf(ctx, a)
	reused := s.getZstdBuf(ctx, 10<<10)
	if len(reused.data) != 10<<10 || cap(reused.data) != 10<<10 {
		t.Errorf("reused: len=%d cap=%d; want %d", len(reused.data), cap(reused.data), 10<<10)
	}
	if &reused.backing[0] != aPtr {
		t.Errorf("reused backing pointer changed; want reuse of returned buffer")
	}
	if got := len(s.allocs); got != 3 {
		t.Errorf("after reuse, allocs=%d; want 3", got)
	}

	// Dedicated large buffer is freed immediately by putZstdBuf.
	s.putZstdBuf(ctx, big)
	s.putZstdBuf(ctx, b)
	s.putZstdBuf(ctx, med)
	s.putZstdBuf(ctx, reused)

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if got := len(s.allocs); got != 0 {
		t.Errorf("after Close, allocs=%d; want 0", got)
	}
	if got := len(s.zstdBufs); got != 0 {
		t.Errorf("after Close, pooled buckets=%d; want 0", got)
	}
	d := s.getZstdBuf(ctx, 1<<10)
	d.data[0] = 'd'
	if got := len(s.allocs); got != 1 {
		t.Errorf("after Close and getZstdBuf, allocs=%d; want 1", got)
	}
	s.putZstdBuf(ctx, d)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

// buildEdgesManifest builds n distinct cc build statements for zstd buffer tests.
func buildEdgesManifest(n int) []byte {
	var buf bytes.Buffer
	for i := range n {
		buf.WriteString("build obj_")
		buf.WriteString(string(rune('a' + i%26)))
		buf.WriteString("_")
		buf.WriteString(string(rune('0' + (i/26)%10)))
		buf.WriteString(string(rune('0' + i%10)))
		buf.WriteString(".o: cc src/file_")
		buf.WriteString(string(rune('a' + (i*7)%26)))
		buf.WriteString(".cc\n")
	}
	return buf.Bytes()
}

func TestState_ZstdBufLoadLifecycle(t *testing.T) {
	// Lower the pool cap so sub_small.ninja uses the pool while sub_large.ninja
	// exercises the dedicated immediate-free path during Load.
	defer func(maxSize int) { zstdBufPoolMax = maxSize }(zstdBufPoolMax)
	zstdBufPoolMax = 512

	dir := t.TempDir()
	smallSub := zstdFrames(t, []byte("build small.o: cc small.cc\n"), 64)
	if len(smallSub) > zstdBufPoolMax {
		t.Fatalf("smallSub compressed size %d > cap %d", len(smallSub), zstdBufPoolMax)
	}

	largeSub := zstdFrames(t, buildEdgesManifest(200), 512)
	if len(largeSub) <= zstdBufPoolMax {
		t.Fatalf("largeSub compressed size %d <= cap %d", len(largeSub), zstdBufPoolMax)
	}

	mainNinja := zstdFrames(t, []byte(`rule cc
  command = clang -c $in -o $out
subninja sub_small.ninja
subninja sub_large.ninja
`), 128)
	if err := os.WriteFile(filepath.Join(dir, "build.ninja"), mainNinja, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub_small.ninja"), smallSub, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub_large.ninja"), largeSub, 0644); err != nil {
		t.Fatal(err)
	}

	state := NewState()
	p := NewManifestParser(state)
	p.SetWd(dir)
	if err := p.Load(t.Context(), "build.ninja"); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, ok := state.LookupNodeByPath("small.o"); !ok {
		t.Errorf("missing small.o after Load")
	}
	if got := len(state.edges); got != 201 {
		t.Errorf("edges=%d; want 201", got)
	}
	if got := len(state.allocs); got != 0 {
		t.Errorf("after Load, allocs=%d; want 0", got)
	}
	if got := len(state.zstdBufs); got != 0 {
		t.Errorf("after Load, pooled buckets=%d; want 0", got)
	}
}

func TestState_ZstdBufNonStreaming(t *testing.T) {
	defer func(maxSize int) { zstdBufPoolMax = maxSize }(zstdBufPoolMax)
	zstdBufPoolMax = 512

	dir := t.TempDir()
	smallPlain := []byte(`rule cc
  command = clang -c $in -o $out
build small.o: cc small.cc
`)
	smallZstd := zstdFrames(t, smallPlain, 64)
	if len(smallZstd) > zstdBufPoolMax {
		t.Fatalf("smallZstd compressed size %d > cap %d", len(smallZstd), zstdBufPoolMax)
	}
	largePlain := append([]byte(`rule cc
  command = clang -c $in -o $out
`), buildEdgesManifest(200)...)
	largeZstd := zstdFrames(t, largePlain, 512)
	if len(largeZstd) <= zstdBufPoolMax {
		t.Fatalf("largeZstd compressed size %d <= cap %d", len(largeZstd), zstdBufPoolMax)
	}
	smallPath := filepath.Join(dir, "small.ninja")
	largePath := filepath.Join(dir, "large.ninja")
	if err := os.WriteFile(smallPath, smallZstd, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(largePath, largeZstd, 0644); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	state := NewState()
	defer state.Close()

	// Set scope.base near math.MaxInt so canStream returns false and readFile
	// takes the non-streaming decompressZstdFrames path.
	nonStreamScope := func() *fileScope {
		sc := newFileScope()
		sc.base = math.MaxInt - 1<<20
		return sc
	}

	// Pooled compressed file: readFile returns decompressed data and releases
	// the compressed buffer back to the pool right away.
	fpSmall := &fileParser{
		state: state,
		scope: nonStreamScope(),
		sema:  make(chan struct{}, 2),
		wd:    dir,
	}
	got, err := fpSmall.readFile(ctx, smallPath)
	if err != nil {
		t.Fatalf("readFile(small): %v", err)
	}
	if !bytes.Equal(got, smallPlain) {
		t.Errorf("readFile(small) = %q; want %q", got, smallPlain)
	}
	if fpSmall.frames != nil || fpSmall.zstdBuf.backing != nil {
		t.Errorf("readFile(small) kept frames=%d backing=%d; want released", len(fpSmall.frames), len(fpSmall.zstdBuf.backing))
	}
	if got := len(state.allocs); got != 1 {
		t.Errorf("after non-streaming small readFile, allocs=%d; want 1", got)
	}
	if got := len(state.zstdBufs); got != 1 {
		t.Errorf("after non-streaming small readFile, pooled buckets=%d; want 1", got)
	}

	// Dedicated large compressed file: parseFile decompresses via the
	// non-streaming path and frees the dedicated buffer immediately without
	// adding to state.allocs.
	fpLarge := &fileParser{
		state: state,
		scope: nonStreamScope(),
		sema:  make(chan struct{}, 2),
		wd:    dir,
	}
	if err := fpLarge.parseFile(ctx, "large.ninja"); err != nil {
		t.Fatalf("parseFile(large): %v", err)
	}
	if fpLarge.frames != nil || fpLarge.zstdBuf.backing != nil {
		t.Errorf("parseFile(large) kept frames=%d backing=%d; want released", len(fpLarge.frames), len(fpLarge.zstdBuf.backing))
	}
	if got := len(state.edges); got != 200 {
		t.Errorf("edges=%d; want 200", got)
	}
	if got := len(state.allocs); got != 1 {
		t.Errorf("after non-streaming large parseFile, allocs=%d; want 1 (dedicated buffer freed immediately)", got)
	}

	if err := state.Close(); err != nil {
		t.Fatal(err)
	}
	if got := len(state.allocs); got != 0 {
		t.Errorf("after Close, allocs=%d; want 0", got)
	}
	if got := len(state.zstdBufs); got != 0 {
		t.Errorf("after Close, pooled buckets=%d; want 0", got)
	}
}
