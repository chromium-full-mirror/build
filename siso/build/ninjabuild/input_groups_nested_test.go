// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjabuild

import (
	"fmt"
	"math/rand"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/toolsupport/ninjautil"
)

// ccDedupManifest has compile steps that depend on per-module phony
// wrappers of their generated deps and the toolchain phony, like Soong's
// cc_dedup_implicits_<hash>.
const ccDedupManifest = `rule cc
  command = clang -c $in -o $out
rule gen
  command = gen $out
build gen/a.h: gen ../../src/a.in
build gen/b.h: gen ../../src/b.in
build tcbase: phony ../../tc/bin/clang ../../tc/lib/x.so
build tcsmall: phony ../../tc/include/d.h
build tc: phony tcbase tcsmall ../../tc/include/sub/e.h
build cc_dedup_implicits_1: phony gen/a.h tc ../../src/x.h
build cc_dedup_implicits_2: phony gen/b.h tc
build empty: phony
build wrap: phony cc_dedup_implicits_1 gen/b.h empty
build tc2: phony ../../tc2/a.h ../../tc2/b.h
build samepath: phony tc2 gen/a.h
build obj/a.o: cc ../../src/a.cc | cc_dedup_implicits_1
build obj/b.o: cc ../../src/b.cc | cc_dedup_implicits_2
build obj/c.o: cc ../../src/c.cc | tc cc_dedup_implicits_1
build obj/d.o: cc ../../src/c.cc | cc_dedup_implicits_1 tc
build obj/e.o: cc ../../src/c.cc | wrap
build obj/f.o: cc ../../src/c.cc | cc_dedup_implicits_2 tcbase
build obj/g.o: cc ../../src/c.cc ../Default/tc2 | samepath
build obj/h.o: cc ../../src/c.cc | cc_dedup_implicits_1 cc_dedup_implicits_2
build cc_dedup_implicits_3: phony tc tcsmall gen/a.h
build obj/i.o: cc ../../src/c.cc | cc_dedup_implicits_3
`

var ccDedupFiles = []string{
	"src/a.in", "src/b.in", "src/a.cc", "src/b.cc", "src/c.cc", "src/x.h",
	"tc/bin/clang", "tc/lib/x.so", "tc/include/d.h", "tc/include/sub/e.h",
	"tc2/a.h", "tc2/b.h",
	"out/Default/gen/a.h", "out/Default/gen/b.h",
	// the empty phony target exists as a file.
	"out/Default/empty",
}

// ccDedupTCPaths are the paths of the toolchain phony tc.
var ccDedupTCPaths = []path.Path{"tc/bin/clang", "tc/lib/x.so", "tc/include/d.h", "tc/include/sub/e.h"}

// nestedGroupsStep is the result of checkTriggerGroups for a step.
type nestedGroupsStep struct {
	own    []path.Path
	groups []execute.InputGroup
}

// names returns the names of the groups, with "+nested" for nested ones.
func (r nestedGroupsStep) names() []string {
	var names []string
	for _, g := range r.groups {
		n := g.Name
		if g.Nested {
			n += "+nested"
		}
		names = append(names, n)
	}
	return names
}

// checkTriggerGroups checks that the paths of the own inputs and groups
// of ExpandedTriggerInputGroups of the step are the same set as
// ExpandedTriggerInputs, and that the lookup key digests are the same.
func checkTriggerGroups(t *testing.T, eg *expandedGroupsGraph, gc *execute.InputGroupCache, out string) nestedGroupsStep {
	t.Helper()
	ctx := t.Context()
	s := eg.stepDef(t, out)
	flat := s.ExpandedTriggerInputs(ctx)
	own, groups := s.ExpandedTriggerInputGroups(ctx)
	assertSamePathSet(t, out, flat, own, groups, "")
	fc := eg.newCmd(ctx, s, out, false)
	fc.Inputs = flat
	wantDigest, err := fc.Digest(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := eg.newCmd(ctx, s, out, false)
	c.Inputs, c.InputGroups, c.InputGroupCache = own, groups, gc
	gotDigest, err := c.Digest(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if gotDigest != wantDigest {
		//goanalyzer:ignore rawstring failure message format
		t.Fatalf("%s: lookup key digest with groups %s; want flat %s\nown %q\ngroups %v\nflat %q", out, gotDigest, wantDigest, own, groups, flat)
	}
	return nestedGroupsStep{own: own, groups: groups}
}

// TestExpandedTriggerInputGroups_nested checks that the two-phase cache
// lookup key uses the groups in phony inputs that aren't groups
// themselves, e.g. Soong's cc_dedup_implicits wrappers of generated deps
// and the toolchain phony, with the same key as without groups.
func TestExpandedTriggerInputGroups_nested(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses posix paths")
	}
	setMinInputGroupPaths(t, 2)
	eg := newExpandedGroupsGraph(t, ccDedupManifest, ccDedupFiles, nil, nil)
	gc := execute.NewInputGroupCache("out/Default")
	for _, tc := range []struct {
		out    string
		groups []string
	}{
		{out: "obj/a.o", groups: []string{"out/Default/tc+nested"}},
		{out: "obj/b.o", groups: []string{"out/Default/tc+nested"}},
		// the direct group tc marks the nested one visited.
		{out: "obj/c.o", groups: []string{"out/Default/tc"}},
		// the nested group marks the direct one visited.
		{out: "obj/d.o", groups: []string{"out/Default/tc+nested"}},
		// two levels down, with an empty phony that exists.
		{out: "obj/e.o", groups: []string{"out/Default/tc+nested"}},
		// tcbase is in the nested group tc.
		{out: "obj/f.o", groups: []string{"out/Default/tc+nested"}},
		// ../Default/tc2 has the target path of tc2, which the flat
		// expansion skips.
		{out: "obj/g.o"},
		// tc is a group once.
		{out: "obj/h.o", groups: []string{"out/Default/tc+nested"}},
		// tcsmall, too small to be a group, is in the group tc
		// before it.
		{out: "obj/i.o", groups: []string{"out/Default/tc+nested"}},
	} {
		t.Run(tc.out, func(t *testing.T) {
			r := checkTriggerGroups(t, eg, gc, tc.out)
			if diff := cmp.Diff(tc.groups, r.names()); diff != "" {
				t.Errorf("groups (-want +got):\n%s", diff)
			}
			if len(r.groups) > 0 {
				for _, p := range ccDedupTCPaths {
					if slices.Contains(r.own, p) {
						t.Errorf("own %q has group path %s", r.own, p)
					}
				}
			}
			if tc.out == "obj/e.o" && !slices.Contains(r.own, "out/Default/empty") {
				t.Errorf("own %q doesn't have the empty phony target", r.own)
			}
		})
	}
	// the wrappers' expansions are memoized.
	for _, out := range []string{"cc_dedup_implicits_1", "cc_dedup_implicits_2", "wrap"} {
		e := eg.graph.globals.phonyMemoEntry(phonyEdge(t, eg.state, out))
		if e.nested == nil || len(e.nested.groups) != 1 {
			t.Errorf("%s: nested %+v; want one group", out, e.nested)
		}
	}
	if st := gc.Stats(); st.Fallbacks != 0 || st.Spliced != 8 {
		t.Errorf("stats %+v; want 8 spliced", st)
	}
}

func phonyEdge(t *testing.T, state *ninjautil.State, out string) *ninjautil.Edge {
	t.Helper()
	node, ok := state.LookupNodeByPath(out)
	if !ok {
		t.Fatalf("%s not found", out)
	}
	edge, ok := node.InEdge()
	if !ok || !edge.IsPhony() {
		t.Fatalf("%s is not a phony target", out)
	}
	return edge
}

// TestExpandedTriggerInputGroups_nestedMultiOutputEmpty checks that a
// wrapper with an empty phony edge of two outputs isn't split, since
// replacePhony stats the output through which it first reaches the edge,
// and that the keys stay the flat ones.
func TestExpandedTriggerInputGroups_nestedMultiOutputEmpty(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses posix paths")
	}
	setMinInputGroupPaths(t, 4)
	const manifest = `rule cc
  command = clang -c $in -o $out
build tc: phony ../../tc/a.h ../../tc/b.h ../../tc/c.h ../../tc/d.h
build e1 e2: phony
build e3: phony
build W1: phony tc e1 e2
build W2: phony tc e3
build obj/1.o: cc ../../src/c.cc | W1 e1
build obj/2.o: cc ../../src/c.cc | W2
`
	files := []string{"src/c.cc", "tc/a.h", "tc/b.h", "tc/c.h", "tc/d.h", "out/Default/e2", "out/Default/e3"}
	eg := newExpandedGroupsGraph(t, manifest, files, nil, nil)
	gc := execute.NewInputGroupCache("out/Default")
	for _, tc := range []struct {
		out    string
		groups []string
	}{
		{out: "obj/1.o"},
		// an empty phony edge of one output is fine.
		{out: "obj/2.o", groups: []string{"out/Default/tc+nested"}},
	} {
		t.Run(tc.out, func(t *testing.T) {
			r := checkTriggerGroups(t, eg, gc, tc.out)
			if diff := cmp.Diff(tc.groups, r.names()); diff != "" {
				t.Errorf("groups (-want +got):\n%s", diff)
			}
		})
	}
}

// TestExpandedTriggerInputGroups_nestedBudgetCap checks that nestedGroupsOf
// returns nil and refunds nestedPaths when the maxGroupPaths budget is full,
// while keeping trigger input expansion identical to flat expansion.
func TestExpandedTriggerInputGroups_nestedBudgetCap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses posix paths")
	}
	setMinInputGroupPaths(t, 2)
	eg := newExpandedGroupsGraph(t, ccDedupManifest, ccDedupFiles, nil, nil)
	eg.graph.globals.nestedPaths.Store(maxGroupPaths)
	gc := execute.NewInputGroupCache("out/Default")
	r := checkTriggerGroups(t, eg, gc, "obj/a.o")
	if len(r.groups) != 0 {
		t.Errorf("groups %v; want none when nestedPaths budget is full", r.names())
	}
	e := eg.graph.globals.phonyMemoEntry(phonyEdge(t, eg.state, "cc_dedup_implicits_1"))
	if e.nested != nil {
		t.Errorf("e.nested = %+v; want nil", e.nested)
	}
	if got := eg.graph.globals.nestedPaths.Load(); got != maxGroupPaths {
		t.Errorf("nestedPaths = %d; want %d (refunded)", got, maxGroupPaths)
	}
}

// TestExpandedTriggerInputGroups_nestedConcurrent checks that steps with
// the same wrappers can compute their groups concurrently (run with
// -race), with the same results.
func TestExpandedTriggerInputGroups_nestedConcurrent(t *testing.T) {
	ctx := t.Context()
	setMinInputGroupPaths(t, 2)
	eg := newExpandedGroupsGraph(t, ccDedupManifest, ccDedupFiles, nil, nil)
	outs := []string{"obj/a.o", "obj/d.o", "obj/e.o", "obj/h.o"}
	defs := make([]*StepDef, len(outs))
	for i, out := range outs {
		defs[i] = eg.stepDef(t, out)
	}
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			s := defs[i%len(defs)]
			if _, groups := s.ExpandedTriggerInputGroups(ctx); len(groups) != 1 || !groups[0].Nested {
				t.Errorf("%s: groups %v; want tc nested", s, groups)
			}
		})
	}
	wg.Wait()
}

// randomNestedManifest writes source and generated files in dir and
// returns a manifest with steps "t<i>" that use phony edges of sources in
// a few dirs (groups), wrappers of generated files, sources and other
// phony edges, empty phony edges and nodes with the target path of other
// nodes, also as order-only inputs. Some files don't exist.
func randomNestedManifest(t *testing.T, rnd *rand.Rand, dir string, nsteps int) string {
	t.Helper()
	write := func(f string) {
		writeTestFile(t, dir, f, f)
	}
	dirs := []string{"tc/x", "tc/y", "tc/x/sub", "hd", "hd/inc", "src"}
	var srcs []string
	for _, d := range dirs {
		for i := range 6 {
			f := fmt.Sprintf("%s/f%d.h", d, i)
			srcs = append(srcs, f)
			if rnd.Intn(8) != 0 {
				write(f)
			}
		}
	}
	var b strings.Builder
	b.WriteString(`rule r
  command = x
rule gen
  command = gen $out
`)
	const ngen = 6
	for i := range ngen {
		fmt.Fprintf(&b, "build gen/g%d.h: gen ../../src/f%d.h\n", i, i)
		if rnd.Intn(3) != 0 {
			write(fmt.Sprintf("out/Default/gen/g%d.h", i))
		}
	}
	src := func() string { return "../../" + srcs[rnd.Intn(len(srcs))] }
	// srcIn returns a source in the dirs of one of the trees.
	srcIn := func(tree int) string {
		for {
			f := srcs[rnd.Intn(len(srcs))]
			if strings.HasPrefix(f, []string{"tc/", "hd/", "src/"}[tree]) {
				return "../../" + f
			}
		}
	}
	const nphony = 24
	kinds := make([]int, nphony)
	trees := make([]int, nphony)
	// outs are the outputs of the phony edges; some have two.
	outs := make([][]string, nphony)
	// phony returns an output of phony edge j.
	phony := func(j int) string { return outs[j][rnd.Intn(len(outs[j]))] }
	for i := range nphony {
		kinds[i] = rnd.Intn(10)
		trees[i] = rnd.Intn(3)
		outs[i] = []string{fmt.Sprintf("ph%d", i)}
		if rnd.Intn(4) == 0 {
			outs[i] = append(outs[i], fmt.Sprintf("ph%d_b", i))
		}
		var ins []string
		switch k := kinds[i]; {
		case k == 0:
			// empty phony; some exist as files.
			for _, o := range outs[i] {
				if rnd.Intn(2) == 0 {
					write("out/Default/" + o)
				}
			}
		case k < 5:
			// sources of one tree, and phony edges of sources of
			// the same tree.
			for n := rnd.Intn(4) + 1; n > 0; n-- {
				ins = append(ins, srcIn(trees[i]))
			}
			for j := range i {
				if kinds[j] > 0 && kinds[j] < 5 && trees[j] == trees[i] && rnd.Intn(4) == 0 {
					ins = append(ins, phony(j))
				}
			}
		default:
			// a wrapper of generated files, sources and phony
			// edges.
			for n := rnd.Intn(5) + 1; n > 0; n-- {
				switch r := rnd.Intn(30); {
				case r < 8:
					ins = append(ins, fmt.Sprintf("gen/g%d.h", rnd.Intn(ngen)))
				case r < 13:
					ins = append(ins, src())
				case r == 13:
					// a node with the target path of a
					// generated file or a phony target.
					if i > 0 && rnd.Intn(2) == 0 {
						ins = append(ins, "../Default/"+phony(rnd.Intn(i)))
					} else {
						ins = append(ins, fmt.Sprintf("../Default/gen/g%d.h", rnd.Intn(ngen)))
					}
				default:
					if i > 0 {
						ins = append(ins, phony(rnd.Intn(i)))
					}
				}
			}
		}
		fmt.Fprintf(&b, "build %s: phony %s\n", strings.Join(outs[i], " "), strings.Join(ins, " "))
	}
	ref := func() string {
		switch r := rnd.Intn(10); {
		case r < 2:
			return src()
		case r == 2:
			return fmt.Sprintf("gen/g%d.h", rnd.Intn(ngen))
		default:
			return phony(rnd.Intn(nphony))
		}
	}
	for i := range nsteps {
		var ins []string
		for n := rnd.Intn(4) + 1; n > 0; n-- {
			ins = append(ins, ref())
		}
		oo := ""
		if rnd.Intn(2) == 0 {
			oo = " || " + ref()
		}
		fmt.Fprintf(&b, "build t%d: r %s | %s%s\n", i, src(), strings.Join(ins, " "), oo)
	}
	return b.String()
}

// nestedGroupsSeeds returns the number of seeds of the random nested
// groups tests: 60, or INPUT_GROUPS_PROPERTY_SEEDS/10 for longer runs.
func nestedGroupsSeeds(t *testing.T) int64 {
	t.Helper()
	seeds := int64(60)
	if v := os.Getenv("INPUT_GROUPS_PROPERTY_SEEDS"); v != "" {
		if _, err := fmt.Sscan(v, &seeds); err != nil {
			t.Fatal(err)
		}
		seeds = max(seeds/10, 1)
	}
	return seeds
}

// TestExpandedTriggerInputGroups_nestedRandom checks on random graphs, with
// the steps expanded in random order on one graph, that the paths of the
// own inputs and groups of ExpandedTriggerInputGroups are those of
// ExpandedTriggerInputs, and the lookup keys are the same.
func TestExpandedTriggerInputGroups_nestedRandom(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses posix paths")
	}
	setMinInputGroupPaths(t, 2)
	var nested, steps int
	for seed := int64(1); seed <= nestedGroupsSeeds(t); seed++ {
		ok := t.Run(fmt.Sprintf("seed%d", seed), func(t *testing.T) {
			rnd := rand.New(rand.NewSource(seed))
			// removed when the seed is done.
			dir := t.TempDir()
			const nsteps = 30
			manifest := randomNestedManifest(t, rnd, dir, nsteps)
			eg := newExpandedGroupsGraphIn(t, dir, manifest, nil, nil)
			gc := execute.NewInputGroupCache("out/Default")
			for _, i := range rnd.Perm(nsteps) {
				out := fmt.Sprintf("t%d", i)
				ok := t.Run(out, func(t *testing.T) {
					r := checkTriggerGroups(t, eg, gc, out)
					steps++
					if slices.ContainsFunc(r.groups, func(g execute.InputGroup) bool { return g.Nested }) {
						nested++
					}
				})
				if !ok {
					t.Fatalf("manifest:\n%s", manifest)
				}
			}
		})
		if !ok {
			break
		}
	}
	t.Logf("%d steps, %d with nested groups", steps, nested)
	if !t.Failed() && nested < steps/10 {
		t.Errorf("%d of %d steps with nested groups; want >= 10%%", nested, steps)
	}
}

// BenchmarkExpandedTriggerInputGroups_nested compares ExpandedTriggerInputs
// with ExpandedTriggerInputGroups for a compile step whose only phony
// input wraps 20 generated headers and an 8,000-file toolchain phony.
func BenchmarkExpandedTriggerInputGroups_nested(b *testing.B) {
	var files []string
	var m strings.Builder
	m.WriteString(`rule cc
  command = clang -c $in -o $out
rule gen
  command = gen $out
`)
	m.WriteString("build tc: phony")
	for i := range 8000 {
		f := fmt.Sprintf("prebuilts/clang/host/linux-x86/clang-r1/lib/clang/21/include/d%d/e%d/h%d.h", i%40, i%7, i)
		files = append(files, f)
		m.WriteString(" ../../" + f)
	}
	m.WriteString("\nbuild cc_dedup_implicits_1: phony tc")
	for i := range 20 {
		fmt.Fprintf(&m, " gen/g%d.h", i)
	}
	m.WriteString("\n")
	for i := range 20 {
		fmt.Fprintf(&m, "build gen/g%d.h: gen ../../src/g.in\n", i)
	}
	m.WriteString("build obj/a.o: cc ../../src/a.cc | cc_dedup_implicits_1\n")
	files = append(files, "src/a.cc", "src/g.in")
	eg := newExpandedGroupsGraph(b, m.String(), files, nil, nil)
	ctx := b.Context()
	s := eg.stepDef(b, "obj/a.o")
	b.Run("flat", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = s.ExpandedTriggerInputs(ctx)
		}
	})
	b.Run("groups", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, groups := s.ExpandedTriggerInputGroups(ctx)
			if len(groups) != 1 {
				b.Fatalf("groups %v", groups)
			}
		}
	})
}
