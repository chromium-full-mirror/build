// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjautil

import (
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

func TestSplitIntoChunksCapacity(t *testing.T) {
	old := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(old)

	chunks := splitIntoChunks(t.Context(), []byte("rule cc\n"))
	if got, want := cap(chunks), 1; got != want {
		t.Errorf("cap(splitIntoChunks(small manifest)) = %d, want %d", got, want)
	}
}

// TestParseChunk_TrailingComment checks that a comment on the last line
// without a newline ends the chunk instead of looping forever.
func TestParseChunk_TrailingComment(t *testing.T) {
	ch := splitIntoChunks(t.Context(), []byte(`rule cc
  command = cc
# trailing`))[0]
	done := make(chan error, 1)
	go func() { done <- ch.parseChunk(t.Context()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("parseChunk didn't return")
	}
	if got, want := ch.ncomment, 1; got != want {
		t.Errorf("ncomment = %d, want %d", got, want)
	}
	if got, want := len(ch.statements), 2; got != want {
		t.Errorf("len(statements) = %d, want %d", got, want)
	}
}

func TestParseChunk_AllocCounts(t *testing.T) {
	manifest := []byte(`v1 = a
v2 = b
pool p
  depth = 1
rule cc
  command = cc $in -o $out
  description = CC $out
build out: cc in
  b1 = 1
  b2 = 2
  b3 = 3
  b4 = 4
  b5 = 5
  b6 = 6
  b7 = 7
  b8 = 8
`)
	fp := &fileParser{
		state: NewState(),
		scope: newFileScope(),
		sema:  make(chan struct{}, 1),
		buf:   manifest,
	}
	fp.chunks = splitIntoChunks(t.Context(), fp.buf)
	if err := fp.parseChunks(t.Context()); err != nil {
		t.Fatalf("parseChunks: %v", err)
	}
	fp.alloc(t.Context())

	if got, want := fp.full.nvar, 2; got != want {
		t.Errorf("fp.full.nvar = %d, want %d", got, want)
	}
	if got, want := fp.full.nrulevar, 2; got != want {
		t.Errorf("fp.full.nrulevar = %d, want %d", got, want)
	}
	if got, want := fp.full.nbuildvar, 8; got != want {
		t.Errorf("fp.full.nbuildvar = %d, want %d", got, want)
	}
	if got, want := fp.full.npoolvar, 1; got != want {
		t.Errorf("fp.full.npoolvar = %d, want %d", got, want)
	}
	if got, want := len(fp.bindingArena.allocs), 2; got != want {
		t.Errorf("len(fp.bindingArena.allocs) = %d, want %d", got, want)
	}
	if got, want := len(fp.chunks[0].bindingArena.allocs), 2; got != want {
		t.Errorf("len(fp.chunks[0].bindingArena.allocs) = %d, want %d", got, want)
	}
	if got, want := len(fp.scope.bindings.shards), 1; got != want {
		t.Errorf("len(fp.scope.bindings.shards) = %d, want %d", got, want)
	}
}

// TestParseChunk_TrailingKeyword checks that a keyword at the end of the
// buffer is an error instead of a panic.
func TestParseChunk_TrailingKeyword(t *testing.T) {
	for _, kw := range []string{"build", "default", "include", "pool", "rule", "subninja"} {
		t.Run(kw, func(t *testing.T) {
			ch := splitIntoChunks(t.Context(), []byte("rule cc\n  command = cc\n"+kw))[0]
			if err := ch.parseChunk(t.Context()); err == nil {
				t.Errorf("parseChunk: got statements %v; want error", ch.statements)
			}
		})
	}
}

// TestParseChunk_IndentedBindingCounts checks that comments and
// whitespace-only lines between bindings do not contribute to the pool,
// rule, or build binding counts.
func TestParseChunk_IndentedBindingCounts(t *testing.T) {
	const manifest = `pool p
  depth = 1
rule cc
  command = cc $in -o $out
  description = CC $out
build out: cc in
  b1 = 1
  b2 = 2
  b3 = 3
`
	for _, tc := range []struct {
		name    string
		skipped string
	}{
		{name: "bindings_only"},
		{name: "comments", skipped: "  # ignored\n"},
		{name: "whitespace", skipped: "  \n"},
		{name: "comments_and_whitespace", skipped: "  # ignored\n  \n"},
		{name: "top_level_comments", skipped: "# ignored\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, newline := range []string{"\n", "\r\n"} {
				name := "LF"
				if newline == "\r\n" {
					name = "CRLF"
				}
				t.Run(name, func(t *testing.T) {
					// Add skipped lines before and after each binding.
					var buf strings.Builder
					for line := range strings.SplitSeq(manifest, "\n") {
						if strings.HasPrefix(line, "  ") {
							buf.WriteString(tc.skipped)
							buf.WriteString(line + "\n")
							buf.WriteString(tc.skipped)
						} else {
							buf.WriteString(line + "\n")
						}
					}
					ch := splitIntoChunks(t.Context(), []byte(strings.ReplaceAll(buf.String(), "\n", newline)))[0]
					if err := ch.parseChunk(t.Context()); err != nil {
						t.Fatal(err)
					}
					if got, want := ch.npoolvar, 1; got != want {
						t.Errorf("npoolvar = %d, want %d", got, want)
					}
					if got, want := ch.nrulevar, 2; got != want {
						t.Errorf("nrulevar = %d, want %d", got, want)
					}
					if got, want := ch.nbuildvar, 3; got != want {
						t.Errorf("nbuildvar = %d, want %d", got, want)
					}
					if got, want := len(ch.statements), 9; got != want {
						t.Errorf("len(statements) = %d, want %d", got, want)
					}
				})
			}
		})
	}
}

// TestCompactBuildStatements_Empty verifies the (nil, nil, nil) early return.
func TestCompactBuildStatements_Empty(t *testing.T) {
	ch := &chunk{}
	gotBuf, gotStmts, err := ch.compactBuildStatements([]byte("anything"), nil)
	if err != nil {
		t.Fatalf("compactBuildStatements: %v", err)
	}
	if gotBuf != nil {
		t.Errorf("buf = %q; want nil", gotBuf)
	}
	if gotStmts != nil {
		t.Errorf("stmts = %v; want nil", gotStmts)
	}
}

// TestCompactBuildStatements_Single covers the single-statement case:
// the byte range from s..e is copied and offsets are rebased to 0.
func TestCompactBuildStatements_Single(t *testing.T) {
	// Manifest layout (positions chosen to make the rebase obvious):
	//   <100 bytes of unrelated prefix><cflags = -O2 -DFOO\n>
	prefix := make([]byte, 100)
	line := []byte("  cflags = -O2 -DFOO\n")
	buf := append(prefix, line...)

	in := []statement{{
		pos: 42,
		t:   statementBuildVar,
		s:   100, // start of "  cflags..."
		v:   109, // position of '='
		e:   100 + len(line),
	}}
	ch := &chunk{}
	gotBuf, gotStmts, err := ch.compactBuildStatements(buf, in)
	if err != nil {
		t.Fatalf("compactBuildStatements: %v", err)
	}

	if string(gotBuf) != string(line) {
		t.Errorf("buf = %q; want %q", gotBuf, line)
	}
	want := []buildStmt{{
		s: 0,
		v: 9,
		e: uint32(len(line)),
	}}
	if diff := cmp.Diff(want, gotStmts, cmp.AllowUnexported(buildStmt{})); diff != "" {
		t.Errorf("stmts mismatch (-want +got):\n%s", diff)
	}
}

// TestCompactBuildStatements_Multiple covers multiple statements: the
// returned byte range spans first.s to last.e, and every statement's offsets
// are rebased relative to first.s.
func TestCompactBuildStatements_Multiple(t *testing.T) {
	prefix := make([]byte, 1000)
	region := []byte(`  cflags = -O2
  cppflags = -I/usr/include
  ldflags = -lm
`)
	buf := append(prefix, region...)

	// statements[i].s/v/e are absolute offsets into buf.
	mk := func(pos int, sOff, vOff, eOff int) statement {
		return statement{
			pos: pos,
			t:   statementBuildVar,
			s:   1000 + sOff,
			v:   1000 + vOff,
			e:   1000 + eOff,
		}
	}
	in := []statement{
		mk(10, 0, 9, 15),            // "  cflags = -O2\n"
		mk(11, 15, 26, 43),          // "  cppflags = -I/usr/include\n"
		mk(12, 43, 53, len(region)), // "  ldflags = -lm\n"
	}
	ch := &chunk{}
	gotBuf, gotStmts, err := ch.compactBuildStatements(buf, in)
	if err != nil {
		t.Fatalf("compactBuildStatements: %v", err)
	}

	if string(gotBuf) != string(region) {
		t.Errorf("buf = %q; want %q", gotBuf, region)
	}
	want := []buildStmt{
		{s: 0, v: 9, e: 15},
		{s: 15, v: 26, e: 43},
		{s: 43, v: 53, e: uint32(len(region))},
	}
	if diff := cmp.Diff(want, gotStmts, cmp.AllowUnexported(buildStmt{})); diff != "" {
		t.Errorf("stmts mismatch (-want +got):\n%s", diff)
	}

	// Spot-check that each statement's offsets index into gotBuf in a way
	// that recovers the original payload (the same payload they pointed to
	// in buf).
	for i, st := range gotStmts {
		gotSlice := gotBuf[st.s:st.e]
		wantSlice := buf[in[i].s:in[i].e]
		if string(gotSlice) != string(wantSlice) {
			t.Errorf("stmt %d slice = %q; want %q", i, gotSlice, wantSlice)
		}
	}
}

// TestCompactBuildStatements_BufferIndependent ensures the returned buf
// no longer aliases the input. This is the property State.Close depends
// on: after compact, the source mmap may be released.
func TestCompactBuildStatements_BufferIndependent(t *testing.T) {
	src := []byte("  key = value\n")
	in := []statement{{
		pos: 1,
		t:   statementBuildVar,
		s:   0,
		v:   6,
		e:   len(src),
	}}
	ch := &chunk{}
	gotBuf, _, err := ch.compactBuildStatements(src, in)
	if err != nil {
		t.Fatalf("compactBuildStatements: %v", err)
	}

	// Mutate the source; the returned buf must be unchanged.
	for i := range src {
		src[i] = 0
	}
	if want := "  key = value\n"; string(gotBuf) != want {
		t.Errorf("after src mutation, gotBuf = %q; want %q", gotBuf, want)
	}
}

// TestCompactBuildStatements_ArenaReuse verifies that consecutive calls
// share the same arena block when there is room: the second call's bytes
// land contiguously after the first call's bytes.
func TestCompactBuildStatements_ArenaReuse(t *testing.T) {
	ch := &chunk{
		buildBytesArena:  bumpArena[byte]{initialBlock: byteArenaInitialBlock, maxBlock: buildByteArenaMaxBlock},
		freezeStmtsArena: bumpArena[buildStmt]{initialBlock: statementArenaInitialBlock, maxBlock: statementArenaMaxBlock},
	}
	stmt := []statement{{t: statementBuildVar, s: 0, v: 0, e: 4}}
	out1, _, err := ch.compactBuildStatements([]byte("aaaa"), stmt)
	if err != nil {
		t.Fatalf("compactBuildStatements(1): %v", err)
	}
	out2, _, err := ch.compactBuildStatements([]byte("bbbb"), stmt)
	if err != nil {
		t.Fatalf("compactBuildStatements(2): %v", err)
	}

	if got := len(ch.buildBytesArena.blocks); got != 1 {
		t.Errorf("buildBytesArena blocks = %d; want 1 (arena should reuse)", got)
	}
	if string(out1) != "aaaa" || string(out2) != "bbbb" {
		t.Errorf("outputs corrupted: out1=%q out2=%q", out1, out2)
	}
}

func TestCompactBuildStatements_RangeOverflow(t *testing.T) {
	ch := &chunk{}
	// Negative span (end < start) wraps to > math.MaxUint32 in uint64(end-start).
	if _, _, err := ch.compactBuildStatements(nil, []statement{{t: statementBuildVar, s: 100, v: 100, e: 50}}); err == nil {
		t.Errorf("compactBuildStatements(end < start) = nil, want error")
	}
	if strconv.IntSize > 32 {
		tooLarge := int(uint64(math.MaxUint32) + 1)
		stmts := []statement{
			{t: statementBuildVar, s: 10, v: 12, e: 20},
			{t: statementBuildVar, s: 10 + tooLarge - 10, v: 10 + tooLarge - 5, e: 10 + tooLarge},
		}
		if _, _, err := ch.compactBuildStatements(nil, stmts); err == nil {
			t.Errorf("compactBuildStatements(span > MaxUint32) = nil, want error")
		}
	}
}

func TestRebaseBuildStatements_HighStartOffset(t *testing.T) {
	if strconv.IntSize <= 32 {
		t.Skip("requires 64-bit int")
	}
	start := 5 << 30 // > math.MaxUint32
	in := []statement{
		{t: statementBuildVar, s: start, v: start + 10, e: start + 25},
		{t: statementBuildVar, s: start + 25, v: start + 40, e: start + 100},
	}
	got := make([]buildStmt, len(in))
	rebaseBuildStatements(got, in, start)
	want := []buildStmt{
		{s: 0, v: 10, e: 25},
		{s: 25, v: 40, e: 100},
	}
	if diff := cmp.Diff(want, got, cmp.AllowUnexported(buildStmt{})); diff != "" {
		t.Errorf("rebaseBuildStatements mismatch (-want +got):\n%s", diff)
	}
}

func TestParsePool_RebasedBindingsAndOverflow(t *testing.T) {
	ctx := t.Context()

	t.Run("non_zero_offset_comments_and_multiple_bindings", func(t *testing.T) {
		dir := t.TempDir()
		manifest := strings.Repeat("# padding comment line\n", 16) + `
mem_limit = 4GiB
pool p
  # comment before depth
  depth = 3
  # comment between bindings
  unused = ignored
  resources = memory:$mem_limit,cpu:8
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
		pool, ok := state.lookupPool([]byte("p"))
		if !ok {
			t.Fatalf("pool p not found")
		}
		if pool.Depth() != 3 || !pool.HasResources() {
			t.Errorf("pool p Depth=%d HasResources=%t; want 3, true", pool.Depth(), pool.HasResources())
		}
		wantRes := Resources{MemoryBytes: 4 << 30, CPU: 8}
		if diff := cmp.Diff(wantRes, pool.Resources()); diff != "" {
			t.Errorf("pool p Resources mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("overflow", func(t *testing.T) {
		if strconv.IntSize <= 32 {
			t.Skip("requires 64-bit int")
		}
		tooLarge := int(uint64(math.MaxUint32) + 1)
		buf := []byte("pool p\n")
		ch := &chunk{
			state: NewState(),
			scope: newFileScope(),
			buf:   buf,
			statements: []statement{
				{t: statementPool, s: 0, v: 5, e: 6},
				{t: statementPoolVar, s: 7, v: 9, e: 12},
				{t: statementPoolVar, s: 7 + tooLarge - 5, v: 7 + tooLarge - 2, e: 7 + tooLarge},
			},
		}
		if _, err := ch.parsePool(ctx, 0, &Pool{}); err == nil {
			t.Errorf("parsePool(span > MaxUint32) = nil, want error")
		}
	})
}
