// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjautil

import (
	"bytes"
	"hash/maphash"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestValueTableIntern(t *testing.T) {
	vt := newValueTable()
	src := []byte("-DFOO=1 -DBAR=2")
	a := vt.intern(src)
	src[0] = 'X'
	if got, want := string(a), "-DFOO=1 -DBAR=2"; got != want {
		t.Errorf("intern after mutating its argument = %q; want %q", got, want)
	}
	b := vt.intern([]byte("-DFOO=1 -DBAR=2"))
	if &a[0] != &b[0] {
		t.Errorf("intern of equal bytes returned different copies")
	}
	if cap(a) != len(a) {
		t.Errorf("cap(intern(...)) = %d; want %d", cap(a), len(a))
	}
	c := vt.intern([]byte("-DFOO=1"))
	if string(c) != "-DFOO=1" || &c[0] == &a[0] {
		t.Errorf("intern(%q) = %q, shared=%t; want own copy", "-DFOO=1", c, &c[0] == &a[0])
	}
	if got := vt.intern(nil); got != nil {
		t.Errorf("intern(nil) = %q; want nil", got)
	}
	if got := vt.intern([]byte{}); got != nil {
		t.Errorf("intern(empty) = %q; want nil", got)
	}

	// Values at least valueArenaMaxBlock are deduplicated without displacing
	// the shard's slab.
	large := bytes.Repeat([]byte("a"), valueArenaMaxBlock)
	l1 := vt.intern(large)
	l2 := vt.intern(large)
	if &l1[0] != &l2[0] {
		t.Errorf("intern of equal large values returned different copies")
	}
	if cap(l1) != len(l1) {
		t.Errorf("cap(intern(large)) = %d; want %d", cap(l1), len(l1))
	}

	// A hash collision keeps the first value and returns an independent copy
	// of the colliding input.
	colIn := []byte("-DCOLLIDE=2")
	h := maphash.Bytes(vt.seed, colIn)
	sh := &vt.shards[h&(valueTableShards-1)]
	first := []byte("-DFIRST=1")
	if sh.m == nil {
		sh.m = make(map[uint64][]byte)
	}
	sh.m[h] = first
	colOut := vt.intern(colIn)
	if string(colOut) != string(colIn) {
		t.Errorf("intern on collision = %q; want %q", colOut, colIn)
	}
	if cap(colOut) != len(colOut) {
		t.Errorf("cap(intern on collision) = %d; want %d", cap(colOut), len(colOut))
	}
	if &sh.m[h][0] != &first[0] {
		t.Errorf("collision overwrote existing table entry")
	}

	// A nil valueTable falls back to an independent clipped copy.
	var nilVT *valueTable
	dup := nilVT.intern([]byte("fallback"))
	if string(dup) != "fallback" || cap(dup) != len(dup) {
		t.Errorf("(*valueTable)(nil).intern = %q (cap %d); want %q (cap %d)", dup, cap(dup), "fallback", len("fallback"))
	}
}

func TestValueTableInternConcurrent(t *testing.T) {
	vt := newValueTable()
	const n = 16
	got := make([][]byte, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			got[i] = vt.intern([]byte("-Igen -I../.."))
		})
	}
	wg.Wait()
	for i := range n {
		if &got[i][0] != &got[0][0] {
			t.Fatalf("intern from goroutine %d returned another copy", i)
		}
	}
}

// TestParser_SharedValues checks that files that set a variable to the same
// value share one copy of it, evaluate to their own values, and release the
// intern table once Load or LoadSingle finishes.
func TestParser_SharedValues(t *testing.T) {
	dir := t.TempDir()
	write := func(fname, content string) {
		t.Helper()
		err := os.WriteFile(filepath.Join(dir, fname), []byte(content), 0644)
		if err != nil {
			t.Fatal(err)
		}
	}
	write("build.ninja", `
rule cc
  command = cc ${defines} -c ${in} -o ${out}
subninja a.ninja
subninja b.ninja
subninja c.ninja
`)
	write("a.ninja", "defines = -DA=1 -DCOMMON=1\nbuild a.o: cc a.cc\n")
	write("b.ninja", "defines = -DA=1 -DCOMMON=1\nbuild b.o: cc b.cc\n")
	write("c.ninja", "defines = -DC=1\nbuild c.o: cc c.cc\n")

	state := NewState()
	p := NewManifestParser(state)
	p.SetWd(dir)
	if err := p.Load(t.Context(), "build.ninja"); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if p.values != nil {
		t.Errorf("ManifestParser.values not released after Load")
	}
	defines := func(out string) []byte {
		t.Helper()
		node, ok := state.LookupNodeByPath(out)
		if !ok {
			t.Fatalf("missing %s", out)
		}
		edge, ok := node.InEdge()
		if !ok {
			t.Fatalf("no in-edge for %s", out)
		}
		v, ok := edge.scope.lookupVar(-1, []byte("defines"))
		if !ok {
			t.Fatalf("no defines for %s", out)
		}
		return v.v
	}
	a, b, c := defines("a.o"), defines("b.o"), defines("c.o")
	if &a[0] != &b[0] {
		t.Errorf("defines of a.o and b.o are separate copies; want one shared copy")
	}
	for out, want := range map[string]string{
		"a.o": "cc -DA=1 -DCOMMON=1 -c a.cc -o a.o",
		"b.o": "cc -DA=1 -DCOMMON=1 -c b.cc -o b.o",
		"c.o": "cc -DC=1 -c c.cc -o c.o",
	} {
		node, _ := state.LookupNodeByPath(out)
		edge, _ := node.InEdge()
		if got := edge.Binding("command"); got != want {
			t.Errorf("%s: command = %q; want %q", out, got, want)
		}
	}
	if string(c) != "-DC=1" {
		t.Errorf("defines of c.o = %q; want %q", c, "-DC=1")
	}

	// Verify LoadSingle also releases the table on return.
	singleState := NewState()
	sp := NewManifestParser(singleState)
	if err := sp.LoadSingle(t.Context(), filepath.Join(dir, "build.ninja")); err != nil {
		t.Fatalf("LoadSingle: %v", err)
	}
	if sp.values != nil {
		t.Errorf("ManifestParser.values not released after LoadSingle")
	}

	// Verify a failing Load also releases the table.
	write("bad.ninja", "not a valid ninja line\n")
	errParser := NewManifestParser(NewState())
	errParser.SetWd(dir)
	if err := errParser.Load(t.Context(), "bad.ninja"); err == nil {
		t.Fatalf("Load(bad.ninja) = nil; want error")
	}
	if errParser.values != nil {
		t.Errorf("ManifestParser.values not released after failed Load")
	}
}
