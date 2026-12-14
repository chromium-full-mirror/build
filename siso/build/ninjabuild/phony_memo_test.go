// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjabuild

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/toolsupport/ninjautil"
)

// TestExpandedTriggerInputs_phonyMemo checks that the memoized phony
// expansion gives exactly the same inputs, in the same order, as
// replacePhony on random graphs of nested, shared, empty and multi-output
// phony edges and generated inputs, with steps expanded in random order
// sharing one memo. The reference steps are debug steps, which expandPhony
// sends to replacePhony.
func TestExpandedTriggerInputs_phonyMemo(t *testing.T) {
	ctx := t.Context()
	var nmemo int
	for seed := int64(1); seed <= 40; seed++ {
		rnd := rand.New(rand.NewSource(seed))
		dir := t.TempDir()
		var b strings.Builder
		b.WriteString("rule r\n  command = x\n")
		nsrc := 30
		for i := range nsrc {
			if rnd.Intn(3) == 0 {
				if err := os.MkdirAll(filepath.Join(dir, "src"), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "src", fmt.Sprintf("f%d", i)), nil, 0644); err != nil {
					t.Fatal(err)
				}
			}
		}
		// gen%d are outputs of non-phony edges.
		const ngen = 5
		for i := range ngen {
			fmt.Fprintf(&b, "build gen%d: r ../../src/f%d\n", i, i)
		}
		nphony := 25
		ref := func(max int) string {
			switch r := rnd.Intn(10); {
			case r < 5 || max == 0:
				return fmt.Sprintf("../../src/f%d", rnd.Intn(nsrc))
			case r == 5:
				return fmt.Sprintf("gen%d", rnd.Intn(ngen))
			default:
				return fmt.Sprintf("ph%d", rnd.Intn(max))
			}
		}
		for i := range nphony {
			outs := fmt.Sprintf("ph%d", i)
			if rnd.Intn(6) == 0 {
				// multi-output phony
				outs += fmt.Sprintf(" ph%d_b", i)
			}
			if rnd.Intn(5) == 0 {
				// empty phony; some exist as files.
				if rnd.Intn(2) == 0 {
					if err := os.MkdirAll(filepath.Join(dir, "out/Default"), 0755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dir, "out/Default", fmt.Sprintf("ph%d", i)), nil, 0644); err != nil {
						t.Fatal(err)
					}
				}
				fmt.Fprintf(&b, "build %s: phony\n", outs)
				continue
			}
			var ins []string
			for k := rnd.Intn(6) + 1; k > 0; k-- {
				ins = append(ins, ref(i))
				if i > 0 && rnd.Intn(8) == 0 {
					ins = append(ins, fmt.Sprintf("ph%d_b", rnd.Intn(i)))
				}
			}
			fmt.Fprintf(&b, "build %s: phony %s\n", outs, strings.Join(ins, " "))
		}
		nsteps := 30
		for i := range nsteps {
			var ins []string
			for k := rnd.Intn(8) + 1; k > 0; k-- {
				ins = append(ins, ref(nphony))
			}
			oo := ""
			if rnd.Intn(2) == 0 {
				oo = " || " + ref(nphony)
			}
			fmt.Fprintf(&b, "build t%d: r %s%s\n", i, strings.Join(ins, " "), oo)
		}
		// "ph%d_b" references to single-output phonies are invalid; declare them.
		manifest := b.String()
		for i := range nphony {
			if strings.Contains(manifest, fmt.Sprintf("ph%d_b", i)) && !strings.Contains(manifest, fmt.Sprintf("build ph%d ph%d_b:", i, i)) {
				manifest += fmt.Sprintf("build ph%d_b: phony ../../src/f%d\n", i, i%nsrc)
			}
		}
		fname := filepath.Join(dir, "build.ninja")
		if err := os.WriteFile(fname, []byte(manifest), 0644); err != nil {
			t.Fatal(err)
		}
		state := ninjautil.NewState()
		if err := ninjautil.NewManifestParser(state).Load(ctx, fname); err != nil {
			t.Fatalf("seed %d: %v\n%s", seed, err, manifest)
		}
		hashFS, err := hashfs.New(ctx, hashfs.Option{})
		if err != nil {
			t.Fatal(err)
		}
		newGraph := func() *Graph {
			graph := &Graph{
				visited: make(map[*ninjautil.Edge]*build.Edge),
				globals: &globals{
					nstate:      state,
					path:        build.NewPath(dir, "out/Default"),
					hashFS:      hashFS,
					stepConfig:  &StepConfig{},
					targetPaths: make([]path.Path, state.NumNodes()),
					edgeRules:   make([]edgeRuleHolder, state.NumNodes()),
				},
			}
			if err := graph.globals.stepConfig.Init(ctx); err != nil {
				t.Fatal(err)
			}
			return graph
		}
		graph := newGraph()
		refGraph := newGraph()
		for _, i := range rnd.Perm(nsteps) {
			node, ok := state.LookupNodeByPath(fmt.Sprintf("t%d", i))
			if !ok {
				t.Fatalf("t%d not found", i)
			}
			edge, _ := node.InEdge()
			s := graph.newStepDef(ctx, edge, nil)
			s.EnsureRule(ctx)
			refStep := refGraph.newStepDef(ctx, edge, nil)
			refStep.EnsureRule(ctx)
			refStep.rule.Debug = true
			for _, oo := range []bool{false, true} {
				want := path.Strings(refStep.DepsBaseInputs(ctx, nil, oo))
				got := path.Strings(s.DepsBaseInputs(ctx, nil, oo))
				if diff := cmp.Diff(want, got); diff != "" {
					t.Fatalf("seed %d t%d: DepsBaseInputs(%t) diff -ref +memo:\n%s\nmanifest:\n%s", seed, i, oo, diff, manifest)
				}
			}
			want := path.Strings(refStep.ExpandedTriggerInputs(ctx))
			got := path.Strings(s.ExpandedTriggerInputs(ctx))
			if diff := cmp.Diff(want, got); diff != "" {
				t.Fatalf("seed %d t%d: ExpandedTriggerInputs diff -ref +memo:\n%s\nmanifest:\n%s", seed, i, diff, manifest)
			}
		}
		refGraph.globals.phonyMemo.Range(func(k, v any) bool {
			t.Fatalf("seed %d: memo of the reference graph has an entry", seed)
			return false
		})
		graph.globals.phonyMemo.Range(func(k, v any) bool {
			nmemo++
			return true
		})
		hashFS.Close(ctx)
	}
	if nmemo == 0 {
		t.Errorf("memo was not used")
	}
}

// TestPhonyExpansion_concurrent checks that concurrent callers share one
// expansion per edge.
func TestPhonyExpansion_concurrent(t *testing.T) {
	var b strings.Builder
	b.WriteString("rule r\n  command = x\n")
	const nphony = 20
	for i := range nphony {
		var ins []string
		for j := range 10 {
			ins = append(ins, fmt.Sprintf("../../src/p%d/f%d.h", i, j))
		}
		if i > 0 {
			ins = append(ins, fmt.Sprintf("ph%d", i-1))
		}
		fmt.Fprintf(&b, "build ph%d: phony %s\n", i, strings.Join(ins, " "))
	}
	graph, state := newTestGraph(t, t.TempDir(), b.String())
	var edges []*ninjautil.Edge
	for i := range nphony {
		node, ok := state.LookupNodeByPath(fmt.Sprintf("ph%d", i))
		if !ok {
			t.Fatalf("ph%d not found", i)
		}
		edge, _ := node.InEdge()
		edges = append(edges, edge)
	}
	// In a build, the target paths of a step's inputs are set before the
	// step runs, so concurrent expansions only read them.
	for _, n := range state.AllNodes() {
		graph.globals.targetPath(n)
	}
	got := make([][]*phonyExpansion, 16)
	var wg sync.WaitGroup
	for g := range got {
		got[g] = make([]*phonyExpansion, nphony)
		wg.Go(func() {
			for _, i := range rand.Perm(nphony) {
				got[g][i] = graph.globals.phonyExpansionOf(graph.globals.phonyMemoEntry(edges[i]))
			}
		})
	}
	wg.Wait()
	for i := range nphony {
		exp := got[0][i]
		if exp == nil {
			t.Errorf("ph%d: no expansion", i)
		}
		for g := range got {
			if got[g][i] != exp {
				t.Errorf("ph%d: goroutines got different expansions", i)
			}
		}
	}
}

func TestMultiOutputPhony_TargetPathsRace(t *testing.T) {
	ctx := t.Context()
	graph, state := newTestGraph(t, t.TempDir(), `rule r
  command = x
build ph1 ph2: phony ../../src/f0.h ../../src/f1.h
build a.o: r | ph2
build b.o: r | ph2
`)
	graph.globals.phony = make(map[string]bool)
	// Schedule via non-first phony output ph2; Graph.Edge must record
	// targetPaths and phony for all outputs (including ph1) before concurrent
	// steps read Outputs()[0].
	ph2Node, ok := state.LookupNodeByPath("ph2")
	if !ok {
		t.Fatal("ph2 not found")
	}
	if _, err := graph.Edge(ctx, build.Target(ph2Node.ID()), nil); err != nil {
		t.Fatal(err)
	}
	if !graph.globals.phony["out/Default/ph1"] || !graph.globals.phony["out/Default/ph2"] {
		t.Errorf("phony map = %v; want both ph1 and ph2 recorded", graph.globals.phony)
	}
	ph1Node, ok := state.LookupNodeByPath("ph1")
	if !ok {
		t.Fatal("ph1 not found")
	}
	if got := graph.globals.targetPaths[ph1Node.ID()]; got != "out/Default/ph1" {
		t.Errorf("targetPaths[ph1] = %q; want %q", got, "out/Default/ph1")
	}
	sa := newTestStepDef(t, graph, state, "a.o")
	sb := newTestStepDef(t, graph, state, "b.o")
	// Pre-populate step inputs as the scheduler does for non-phony edges.
	for _, name := range []string{"a.o", "b.o", "../../src/f0.h", "../../src/f1.h"} {
		if n, ok := state.LookupNodeByPath(name); ok {
			graph.globals.targetPath(n)
		}
	}
	var wg sync.WaitGroup
	for i := range 16 {
		s := sa
		if i%2 == 1 {
			s = sb
		}
		wg.Go(func() {
			for range 20 {
				_ = graph.globals.targetPath(ph1Node)
				_ = s.ExpandedTriggerInputs(ctx)
			}
		})
	}
	wg.Wait()
}

func TestCanonicalNodePath(t *testing.T) {
	base := []string{"out", "Default"}
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"x.o", true},
		{"gen/x.h", true},
		{"dir/", true},
		{"..", true},
		{"../tc/s.h", true},
		{"../../tc/s.h", true},
		{"../../../ws/x.h", true},
		{"../Other/a.cc", true},
		{".hidden/a.h", true},
		{"base:base", true},
		{"./x.o", false},
		{"a//b", false},
		{"a/b/..", false},
		{`a\b\c`, false},
		{"../../tc/./s.h", false},
		{"../../tc/./dir/", false},
		{"../Default/ph", false},
		{"../Default/", false},
		{"../../out/tc/s.h", false},
		{"../../out/Default/a.cc", false},
	} {
		if got := canonicalNodePath(base, tc.raw); got != tc.want {
			t.Errorf("canonicalNodePath(%q, %q)=%t; want %t", base, tc.raw, got, tc.want)
		}
	}
	// "/x.h" is absolute except on Windows, where targetPath joins it to
	// the build dir.
	if got, want := canonicalNodePath(base, "/x.h"), runtime.GOOS != "windows"; got != want {
		t.Errorf("canonicalNodePath(%q, %q)=%t; want %t", base, "/x.h", got, want)
	}
	for _, p := range []string{
		"out/soong/.intermediates/foo/bar.o",
		"frameworks/base/core/java/Foo.java",
		"../../src/a.cc",
		"../Other/a.cc",
		"base:base",
	} {
		allocs := testing.AllocsPerRun(100, func() {
			if !canonicalNodePath(base, p) {
				t.Fatalf("canonicalNodePath(%q, %q) = false", base, p)
			}
		})
		if allocs != 0 {
			t.Errorf("canonicalNodePath(%q, %q) allocs = %.1f; want 0", base, p, allocs)
		}
	}
}
