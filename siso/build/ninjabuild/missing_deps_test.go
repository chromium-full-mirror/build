// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjabuild

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/kelindar/bitmap"

	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/toolsupport/ninjautil"
)

func TestUnreachableGenerated(t *testing.T) {
	const manifest = `
rule gen
  command = gen ${out}
rule cc
  command = cc ${in} -o ${out}
build gen/a.h: gen
build gen/b.h: gen
build gen/c.h: gen ../../tools/gen.py | gen/a.h
build gen/leaf1.h gen/leaf2.h: gen ../../tools/gen.py
build phony/x.harddeps: phony gen/c.h
build gen/phony_reach: phony gen/a.h
build gen/phony_unreach: phony gen/b.h
build foo.o: cc ../../foo.cc || phony/x.harddeps gen/leaf1.h
build bar.o: cc ../../bar.cc || gen/leaf1.h
`
	t.Run("unknown", func(t *testing.T) {
		g, state := newTestGraph(t, t.TempDir(), manifest)
		s := newTestStepDef(t, g, state, "foo.o")
		isUnreachable := s.UnreachableGeneratedFunc(t.Context())
		want := map[path.Path]bool{
			"out/Default/gen/a.h":           false,
			"out/Default/gen/b.h":           true,
			"out/Default/gen/c.h":           false,
			"out/Default/gen/leaf1.h":       false,
			"out/Default/gen/leaf2.h":       false,
			"out/Default/gen":               false,
			"out/Default/args.gn":           false,
			"out/Default/gen/phony_reach":   false,
			"out/Default/gen/phony_unreach": false,
		}
		for p, w := range want {
			if got := isUnreachable(p); got != w {
				t.Errorf("isUnreachable(%q) = %t; want %t", p, got, w)
			}
		}
		// Only phony/x.harddeps has generated inputs; gen/leaf1.h's leaf
		// producer must not occupy a slot in closureCache.
		if got := len(g.globals.closures.m); got != 1 {
			t.Errorf("closureCache len = %d; want 1", got)
		}
	})

	t.Run("leaf_only_skips_closure_cache", func(t *testing.T) {
		g, state := newTestGraph(t, t.TempDir(), manifest)
		s := newTestStepDef(t, g, state, "bar.o")
		isUnreachable := s.UnreachableGeneratedFunc(t.Context())
		if got := isUnreachable("out/Default/gen/leaf1.h"); got {
			t.Errorf("isUnreachable(leaf1.h) = %t; want false", got)
		}
		if got := isUnreachable("out/Default/gen/leaf2.h"); got {
			t.Errorf("isUnreachable(leaf2.h) = %t; want false", got)
		}
		if got := isUnreachable("out/Default/gen/b.h"); !got {
			t.Errorf("isUnreachable(b.h) = %t; want true", got)
		}
		if got := len(g.globals.closures.m); got != 0 {
			t.Errorf("closureCache len = %d; want 0 for leaf-only producers", got)
		}
	})

	t.Run("known_missing_deps", func(t *testing.T) {
		g, state := newTestGraph(t, t.TempDir(), manifest)
		g.globals.stepConfig.MissingDeps = map[string]string{"./foo.o": "b/123"}
		s := newTestStepDef(t, g, state, "foo.o")
		isUnreachable := s.UnreachableGeneratedFunc(t.Context())
		for _, p := range []path.Path{
			"out/Default/gen/a.h",
			"out/Default/gen/b.h",
			"out/Default/gen/c.h",
			"out/Default/gen",
			"out/Default/args.gn",
		} {
			if got := isUnreachable(p); got {
				t.Errorf("isUnreachable(%q) = %t; want false", p, got)
			}
		}
		if got := len(g.globals.closures.m); got != 0 {
			t.Errorf("closureCache len = %d; want 0 for known missing deps", got)
		}
	})

	t.Run("many_direct_and_transitive_producers", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("rule gen\n  command = gen ${out}\n")
		sb.WriteString("rule cc\n  command = cc ${in} -o ${out}\n")
		const nLeaf, nChain = 12, 12
		var deps []string
		for i := range nLeaf {
			fmt.Fprintf(&sb, "build gen/leaf_%d.h: gen ../../tools/gen.py\n", i)
			deps = append(deps, fmt.Sprintf("gen/leaf_%d.h", i))
		}
		for i := range nChain {
			fmt.Fprintf(&sb, "build gen/base_%d.h: gen ../../tools/gen.py\n", i)
			fmt.Fprintf(&sb, "build gen/chain_%d.h: gen ../../tools/gen.py | gen/base_%d.h\n", i, i)
			deps = append(deps, fmt.Sprintf("gen/chain_%d.h", i))
		}
		sb.WriteString("build gen/other.h: gen ../../tools/gen.py\n")
		fmt.Fprintf(&sb, "build many.o: cc ../../many.cc || %s\n", strings.Join(deps, " "))

		g, state := newTestGraph(t, t.TempDir(), sb.String())
		s := newTestStepDef(t, g, state, "many.o")
		isUnreachable := s.UnreachableGeneratedFunc(t.Context())
		for i := range nLeaf {
			p := path.Path(fmt.Sprintf("out/Default/gen/leaf_%d.h", i))
			if got := isUnreachable(p); got {
				t.Errorf("isUnreachable(%q) = %t; want false", p, got)
			}
		}
		for i := range nChain {
			for _, name := range []string{"base", "chain"} {
				p := path.Path(fmt.Sprintf("out/Default/gen/%s_%d.h", name, i))
				if got := isUnreachable(p); got {
					t.Errorf("isUnreachable(%q) = %t; want false", p, got)
				}
			}
		}
		if got := isUnreachable("out/Default/gen/other.h"); !got {
			t.Errorf("isUnreachable(other.h) = %t; want true", got)
		}
		if got := len(g.globals.closures.m); got != nChain {
			t.Errorf("closureCache len = %d; want %d (only non-leaf producers)", got, nChain)
		}
	})

	t.Run("graph_reset_clears_closures", func(t *testing.T) {
		g, state := newTestGraph(t, t.TempDir(), manifest)
		g.globals.depsLog = &DepsLog{}
		s := newTestStepDef(t, g, state, "foo.o")
		isUnreachable := s.UnreachableGeneratedFunc(t.Context())
		if got := isUnreachable("out/Default/gen/a.h"); got {
			t.Fatalf("isUnreachable(a.h) = %t; want false", got)
		}
		if len(g.globals.closures.m) == 0 {
			t.Fatalf("expected non-empty closureCache before reset")
		}
		if err := g.reset(t.Context()); err != nil {
			t.Fatalf("g.reset() err = %v", err)
		}
		if got := len(g.globals.closures.m); got != 0 {
			t.Errorf("closureCache len after reset = %d; want 0", got)
		}
	})
}

// closureManifest has levels of phony edges, each of which depends on a
// few edges of the levels below and on a generated header of its own,
// so that the closures of edges share most of their nodes.
func closureManifest(levels, width int) string {
	var sb strings.Builder
	sb.WriteString("rule gen\n  command = gen ${out}\n")
	for l := range levels {
		for i := range width {
			fmt.Fprintf(&sb, "build gen/%d_%d.h: gen ../../tools/gen%d.py\n", l, i, i%7)
			fmt.Fprintf(&sb, "build phony/%d_%d: phony gen/%d_%d.h", l, i, l, i)
			if l > 0 {
				for k := range 3 {
					fmt.Fprintf(&sb, " phony/%d_%d", (l*7+k*5+i)%l, (i*3+k*11)%width)
				}
			}
			sb.WriteString("\n")
		}
	}
	return sb.String()
}

// walkClosure returns the closure of edge without any known closures.
func walkClosure(edge *ninjautil.Edge) bitmap.Bitmap {
	w := getInputWalker()
	defer putInputWalker(w)
	w.walkFrom(edge)
	return slices.Clone(w.reached)
}

func sameBits(a, b bitmap.Bitmap) bool {
	n := max(len(a), len(b))
	for i := range n {
		var x, y uint64
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x != y {
			return false
		}
	}
	return true
}

// TestClosureCache checks that the cache returns the same closures as
// a walk that knows no closures, while it reuses, evicts and computes
// closures for several goroutines at once.
func TestClosureCache(t *testing.T) {
	const levels, width = 12, 40
	_, state := newTestGraph(t, t.TempDir(), closureManifest(levels, width))
	var edges []*ninjautil.Edge
	want := make(map[*ninjautil.Edge]bitmap.Bitmap)
	for l := range levels {
		for i := range width {
			node, ok := state.LookupNodeByPath(fmt.Sprintf("phony/%d_%d", l, i))
			if !ok {
				t.Fatalf("no node phony/%d_%d", l, i)
			}
			edge, ok := node.InEdge()
			if !ok {
				t.Fatalf("no edge for phony/%d_%d", l, i)
			}
			edges = append(edges, edge)
			want[edge] = walkClosure(edge)
		}
	}
	if len(edges) <= maxClosures {
		t.Fatalf("%d edges; want more than maxClosures=%d to evict", len(edges), maxClosures)
	}
	var c closureCache
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for round := range 3 {
				for k := range edges {
					// Bottom up in the first round, so that walks
					// reuse the closures of lower levels.
					e := edges[(k*(2*g+1)+round*97)%len(edges)]
					if round == 0 && g == 0 {
						e = edges[k]
					}
					if got := c.of(e); !sameBits(got, want[e]) {
						t.Errorf("closure of %s differs from a walk", e.Outputs()[0].Path())
						return
					}
				}
			}
		})
	}
	wg.Wait()
	if len(c.m) > maxClosures {
		t.Errorf("cache keeps %d closures; want at most %d", len(c.m), maxClosures)
	}
}

func TestClosureCacheEvictsLeastRecentlyUsed(t *testing.T) {
	_, state := newTestGraph(t, t.TempDir(), closureManifest(1, maxClosures+1))
	edge := func(i int) *ninjautil.Edge {
		node, ok := state.LookupNodeByPath(fmt.Sprintf("phony/0_%d", i))
		if !ok {
			t.Fatalf("no node phony/0_%d", i)
		}
		e, _ := node.InEdge()
		return e
	}
	var c closureCache
	for i := range maxClosures {
		c.of(edge(i))
	}
	// Use the first edge again, so that the second one is the least
	// recently used when the cache makes room.
	c.of(edge(0))
	c.of(edge(maxClosures))
	if _, ok := c.m[edge(0)]; !ok {
		t.Errorf("cache dropped the recently used phony/0_0")
	}
	if _, ok := c.m[edge(1)]; ok {
		t.Errorf("cache keeps the least recently used phony/0_1")
	}
}

func TestLookupNodeByTargetPath(t *testing.T) {
	const manifest = `
rule cc
  command = cc ${in} -o ${out}
build gen/a.h: cc ../../a.in
build foo.o: cc ../../foo.cc | gen/a.h
`
	g, _ := newTestGraph(t, t.TempDir(), manifest)
	ctx := t.Context()
	for _, p := range []path.Path{
		"out/Default/gen/a.h",
		"out/Default/foo.o",
		"out/Default/gen/none.h",
		"out/Default",
		"out/Defaults/foo.o",
		"foo.cc",
		"a.in",
	} {
		got, gotOK := g.globals.lookupNodeByTargetPath(ctx, p)
		want, wantOK := g.globals.nstate.LookupNodeByPath(g.globals.path.MaybeToRelative(ctx, string(p)))
		if got != want || gotOK != wantOK {
			t.Errorf("lookupNodeByTargetPath(%q)=%v, %t; want %v, %t", p, got, gotOK, want, wantOK)
		}
	}
	if _, ok := g.globals.lookupNodeByTargetPath(ctx, "out/Default/gen/a.h"); !ok {
		t.Errorf("lookupNodeByTargetPath(%q) found no node", "out/Default/gen/a.h")
	}
}

func TestDirPrefix(t *testing.T) {
	for dir, want := range map[string]string{
		"":             "",
		".":            "",
		"out/Default":  "out/Default/",
		"out/Default/": "",
		"out//Default": "",
		"../out":       "../out/",
	} {
		if got := dirPrefix(dir); got != want {
			t.Errorf("dirPrefix(%q)=%q; want %q", dir, got, want)
		}
	}
}
