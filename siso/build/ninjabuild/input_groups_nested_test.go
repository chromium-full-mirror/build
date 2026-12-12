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
rule ccin
  command = clang -i $in -o $out
rule ccin2
  command = clang -j $in -o $out
rule ccx
  command = clang -x $in -o $out
rule rr
  command = touch $out
build obj/r1.o: ccin ../../src/c.cc | cc_dedup_implicits_1
build obj/r2.o: ccin2 ../../src/c.cc | cc_dedup_implicits_1
build obj/r3.o: ccx ../../src/c.cc | cc_dedup_implicits_1
build obj/r.stamp: rr ../../src/r.c cc_dedup_implicits_1 tcsmall
build obj/k.o: cc ../../src/c.cc | wrap obj/r.stamp
`

// ccDedupRules are the rules of ccDedupManifest for ExpandedInputGroups.
var ccDedupRules = []*StepRule{
	{Name: "cc", ActionName: "^cc$"},
	// the rule input is the target of a phony edge in tc.
	{Name: "ccin", ActionName: "^ccin$", Inputs: []string{"out/Default/tcsmall"}},
	// the rule input is tc.
	{Name: "ccin2", ActionName: "^ccin2$", Inputs: []string{"out/Default/tc"}},
	// excludes a path of tc.
	{Name: "ccx", ActionName: "^ccx$", ExcludeInputPatterns: []string{"*.so"}},
	// replaces obj/r.stamp with its inputs, among them phony targets
	// in the expansion of wrap.
	{Name: "rr", ActionName: "^rr$", Replace: true},
}

// ccDedupInputDeps has input_deps for a path of tc.
var ccDedupInputDeps = map[string][]string{"tc/bin/clang": {"src/dep.so"}}

var ccDedupFiles = []string{
	"src/a.in", "src/b.in", "src/a.cc", "src/b.cc", "src/c.cc", "src/x.h",
	"src/r.c", "src/dep.so", "out/Default/obj/r.stamp",
	"tc/bin/clang", "tc/lib/x.so", "tc/include/d.h", "tc/include/sub/e.h",
	"tc2/a.h", "tc2/b.h",
	"out/Default/gen/a.h", "out/Default/gen/b.h",
	// the empty phony target exists as a file.
	"out/Default/empty",
	// files at phony targets, which ExpandedInputs doesn't add once
	// it saw them.
	"out/Default/cc_dedup_implicits_1", "out/Default/tcsmall",
}

// ccDedupTCPaths are the paths of the toolchain phony tc.
var ccDedupTCPaths = []path.Path{"tc/bin/clang", "tc/lib/x.so", "tc/include/d.h", "tc/include/sub/e.h"}

// nestedGroupsStep is the result of checkTriggerGroups and
// checkExpandedGroups for a step.
type nestedGroupsStep struct {
	own     []path.Path
	groups  []execute.InputGroup
	spliced bool
}

func rejectEdge(name string) func(any) bool {
	return func(key any) bool {
		return key.(*ninjautil.Edge).Outputs()[0].Path() != name
	}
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
	return nestedGroupsStep{own: own, groups: groups, spliced: len(c.GroupSplice().Groups) > 0}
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
// nodes, also as order-only inputs. Some files don't exist. It also
// returns rules for the steps: with a phony target or a group path as
// rule input, with an exclusion, and a replace rule for the generated
// files.
func randomNestedManifest(t *testing.T, rnd *rand.Rand, dir string, nsteps int) (string, []*StepRule) {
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
	b.WriteString(`rule r0
  command = x0
rule r1
  command = x1
rule r2
  command = x2
rule r3
  command = x3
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
		fmt.Fprintf(&b, "build t%d: r%d %s | %s%s\n", i, rnd.Intn(4), src(), strings.Join(ins, " "), oo)
	}
	rules := []*StepRule{
		{Name: "r0", ActionName: "^r0$"},
		{Name: "r1", ActionName: "^r1$", Inputs: []string{"out/Default/" + phony(rnd.Intn(nphony))}},
		{Name: "r2", ActionName: "^r2$", ExcludeInputPatterns: []string{"*f1.h"}},
		{Name: "r3", ActionName: "^r3$", Inputs: []string{srcs[rnd.Intn(len(srcs))]}},
		{Name: "gen", ActionName: "^gen$", Replace: true},
	}
	return b.String(), rules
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

func runNestedRandomTest(t *testing.T, expanded bool) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses posix paths")
	}
	setMinInputGroupPaths(t, 2)
	var nested, spliced, steps int
	for seed := int64(1); seed <= nestedGroupsSeeds(t); seed++ {
		ok := t.Run(fmt.Sprintf("seed%d", seed), func(t *testing.T) {
			rnd := rand.New(rand.NewSource(seed))
			// removed when the seed is done.
			dir := t.TempDir()
			const nsteps = 30
			manifest, rules := randomNestedManifest(t, rnd, dir, nsteps)
			var eg *expandedGroupsGraph
			var usable func(any) bool
			if expanded {
				eg = newExpandedGroupsGraphIn(t, dir, manifest, rules, map[string][]string{"tc/x/f0.h": {"hd/f5.h"}})
				for i := range 6 {
					// sets the edge rules of the generated files, as the
					// build would.
					eg.stepDef(t, fmt.Sprintf("gen/g%d.h", i))
				}
				usable = rejectEdge(fmt.Sprintf("ph%d", rnd.Intn(24)))
			} else {
				eg = newExpandedGroupsGraphIn(t, dir, manifest, nil, nil)
			}
			gc := execute.NewInputGroupCache("out/Default")
			for _, i := range rnd.Perm(nsteps) {
				out := fmt.Sprintf("t%d", i)
				ok := t.Run(out, func(t *testing.T) {
					var r nestedGroupsStep
					if expanded {
						r = checkExpandedGroups(t, eg, gc, out, usable)
					} else {
						r = checkTriggerGroups(t, eg, gc, out)
					}
					steps++
					if slices.ContainsFunc(r.groups, func(g execute.InputGroup) bool { return g.Nested }) {
						nested++
					}
					if r.spliced {
						spliced++
					}
				})
				if !ok {
					if expanded {
						t.Fatalf("manifest:\n%s\nrules %+v", manifest, rules)
					}
					t.Fatalf("manifest:\n%s", manifest)
				}
			}
		})
		if !ok {
			break
		}
	}
	t.Logf("%d steps, %d with nested groups, %d spliced", steps, nested, spliced)
	if !t.Failed() && nested < steps/10 {
		t.Errorf("%d of %d steps with nested groups; want >= 10%%", nested, steps)
	}
	if !t.Failed() && spliced == 0 {
		t.Errorf("0 of %d steps spliced; want > 0", steps)
	}
}

// TestExpandedTriggerInputGroups_nestedRandom checks on random graphs, with
// the steps expanded in random order on one graph, that the paths of the
// own inputs and groups of ExpandedTriggerInputGroups are those of
// ExpandedTriggerInputs, and the lookup keys are the same.
func TestExpandedTriggerInputGroups_nestedRandom(t *testing.T) {
	runNestedRandomTest(t, false)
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

// checkExpandedGroups checks that the paths of the own inputs and groups
// of ExpandedInputGroups of the step are the same set as ExpandedInputs,
// without those that don't exist, and that DigestWithInputGroups, if it
// splices, gives the flat action digest.
func checkExpandedGroups(t *testing.T, eg *expandedGroupsGraph, gc *execute.InputGroupCache, out string, usable func(key any) bool) nestedGroupsStep {
	t.Helper()
	ctx := t.Context()
	s := eg.stepDef(t, out)
	flat := s.ExpandedInputs(ctx)
	own, groups := s.ExpandedInputGroups(ctx, usable)
	// Both may have paths that don't exist, e.g. from replace rules,
	// and the group paths aren't marked seen for them.
	assertSamePathSet(t, out, flat, own, groups, eg.dir)
	if len(groups) == 0 {
		return nestedGroupsStep{own: own}
	}
	fc := eg.newCmd(ctx, s, out, false)
	fc.Inputs = flat
	wantDigest, err := fc.Digest(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := eg.newCmd(ctx, s, out, false)
	c.Inputs, c.InputGroups, c.InputGroupCache = own, groups, gc
	gotDigest, ok, err := c.DigestWithInputGroups(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ok && gotDigest != wantDigest {
		//goanalyzer:ignore rawstring failure message format
		t.Fatalf("%s: action digest with groups %s; want flat %s\nown %q\ngroups %v\nflat %q", out, gotDigest, wantDigest, own, groups, flat)
	}
	return nestedGroupsStep{own: own, groups: groups, spliced: ok}
}

// TestExpandedInputGroups_nested checks that the action digests of remote
// cache lookups use the groups in phony inputs that aren't groups
// themselves, with the per-group checks of ExpandedInputGroups, and give
// the flat digest.
func TestExpandedInputGroups_nested(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses posix paths")
	}
	setMinInputGroupPaths(t, 2)
	eg := newExpandedGroupsGraph(t, ccDedupManifest, ccDedupFiles, ccDedupRules, ccDedupInputDeps)
	// sets the edge rule of obj/r.stamp, as the build would.
	eg.stepDef(t, "obj/r.stamp")
	gc := execute.NewInputGroupCache("out/Default")
	for _, tc := range []struct {
		name   string
		out    string
		usable func(key any) bool
		groups []string
	}{
		{out: "obj/a.o", groups: []string{"out/Default/tc+nested"}},
		{out: "obj/b.o", groups: []string{"out/Default/tc+nested"}},
		{out: "obj/c.o", groups: []string{"out/Default/tc"}},
		{out: "obj/d.o", groups: []string{"out/Default/tc+nested"}},
		{out: "obj/e.o", groups: []string{"out/Default/tc+nested"}},
		{out: "obj/f.o", groups: []string{"out/Default/tc+nested"}},
		{out: "obj/g.o"},
		{out: "obj/h.o", groups: []string{"out/Default/tc+nested"}},
		{out: "obj/i.o", groups: []string{"out/Default/tc+nested"}},
		// tc is expanded as ExpandedInputs would.
		{out: "obj/r1.o"},
		// ExpandedInputs doesn't expand tc.
		{out: "obj/r2.o"},
		{out: "obj/r3.o"},
		{name: "a.o_unusable", out: "obj/a.o", usable: rejectEdge("tc")},
		// replacing obj/r.stamp doesn't add the phony targets in the
		// expansion of wrap.
		{out: "obj/k.o", groups: []string{"out/Default/tc+nested"}},
	} {
		name := tc.name
		if name == "" {
			name = tc.out
		}
		t.Run(name, func(t *testing.T) {
			r := checkExpandedGroups(t, eg, gc, tc.out, tc.usable)
			if diff := cmp.Diff(tc.groups, r.names()); diff != "" {
				t.Errorf("groups (-want +got):\n%s", diff)
			}
			if len(r.groups) > 0 {
				for _, p := range ccDedupTCPaths {
					// ExpandInputs adds the input_deps of
					// tc/bin/clang in own.
					if p != "tc/bin/clang" && slices.Contains(r.own, p) {
						t.Errorf("own %q has group path %s", r.own, p)
					}
				}
				if !slices.Contains(r.own, "src/dep.so") {
					t.Errorf("own %q doesn't have the input_deps of tc/bin/clang", r.own)
				}
			}
		})
	}
	if st := gc.ActionStats(); st.Fallbacks != 0 || st.Spliced != 9 {
		t.Errorf("stats %+v; want 9 spliced", st)
	}
}

// TestExpandedInputGroups_nestedOverlapWithDirect checks the sAbiDump shape
// where a step has a direct outer group and a wrapper phony holding a nested
// group whose dir lies inside the outer group's dir (both subset and
// non-subset overlap). Both splice with zero fallbacks and match the flat
// action digest.
func TestExpandedInputGroups_nestedOverlapWithDirect(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses posix paths")
	}
	setMinInputGroupPaths(t, 2)
	const manifest = `rule cc
  command = clang -c $in -o $out
rule gen
  command = gen $out
build gen/a.h: gen ../../src/a.in
build gen/b.h: gen ../../src/b.in
build tc: phony ../../tc/bin/clang ../../tc/lib/x.so ../../tc/include/c++/v1/vector ../../tc/include/c++/v1/string
build libcxx_sub: phony ../../tc/include/c++/v1/vector ../../tc/include/c++/v1/string
build libcxx_extra: phony ../../tc/include/c++/v1/vector ../../tc/include/c++/v1/extra.h
build wrap_sub: phony gen/a.h libcxx_sub
build wrap_extra: phony gen/b.h libcxx_extra
build obj/sub.sdump: cc ../../src/a.cc | tc wrap_sub
build obj/extra.sdump: cc ../../src/b.cc | tc wrap_extra
`
	files := []string{
		"src/a.in", "src/b.in", "src/a.cc", "src/b.cc",
		"out/Default/gen/a.h", "out/Default/gen/b.h",
		"tc/bin/clang", "tc/lib/x.so",
		"tc/include/c++/v1/vector", "tc/include/c++/v1/string", "tc/include/c++/v1/extra.h",
	}
	rules := []*StepRule{{Name: "cc", ActionName: "^cc$"}}
	eg := newExpandedGroupsGraph(t, manifest, files, rules, nil)
	gc := execute.NewInputGroupCache("out/Default")
	for _, tc := range []struct {
		out    string
		groups []string
	}{
		{out: "obj/sub.sdump", groups: []string{"out/Default/tc", "out/Default/libcxx_sub+nested"}},
		{out: "obj/extra.sdump", groups: []string{"out/Default/tc", "out/Default/libcxx_extra+nested"}},
	} {
		t.Run(tc.out, func(t *testing.T) {
			r := checkExpandedGroups(t, eg, gc, tc.out, nil)
			if diff := cmp.Diff(tc.groups, r.names()); diff != "" {
				t.Errorf("groups (-want +got):\n%s", diff)
			}
		})
	}
	if st := gc.ActionStats(); st.Fallbacks != 0 || st.Spliced != 2 {
		t.Errorf("stats %+v; want 2 spliced, 0 fallbacks", st)
	}
}

// TestExpandedInputGroups_nestedShadowed checks a wrapper with a nested
// group G1 and a phony S that is also in G1: if the step can't use G1,
// and ExpandedInputs doesn't reach S through G1 (here because P, between
// them, is an input of the step, or of its rule), S is expanded where the
// wrapper has it.
func TestExpandedInputGroups_nestedShadowed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses posix paths")
	}
	setMinInputGroupPaths(t, 4)
	const manifest = `rule cc
  command = clang -c $in -o $out
rule ccx
  command = clang -c $in -o $out
rule ccin
  command = clang -c $in -o $out
rule ccin2
  command = clang -c $in -o $out
rule gen
  command = gen $out
build gen/x.h: gen ../../src/x.in
build S: phony ../../tc/a1.h ../../tc/a2.h
build P: phony S ../../tc/p.h
build G1: phony P ../../tc/b.h
build G2: phony ../../hd/h1.h ../../hd/h2.h ../../hd/h3.h ../../hd/h4.h
build W: phony gen/x.h G1 S
build W2: phony gen/x.h G1 S G2
build s1 s2: phony ../../tc/m1.h ../../tc/m2.h
build G3: phony s1 ../../tc/m3.h ../../tc/m4.h
build W3: phony gen/x.h G3 s2
build obj/usable.o: cc ../../src/c.cc | W P
build obj/exclude.o: ccx ../../src/c.cc | W P
build obj/digest.o: ccx ../../src/c.cc | W2 P
build obj/digest_rule.o: ccin ../../src/c.cc | W2
build obj/rule.o: ccin ../../src/c.cc | W
build obj/multi.o: ccin2 ../../src/c.cc | W3
`
	files := []string{
		"src/x.in", "src/c.cc", "out/Default/gen/x.h",
		"tc/a1.h", "tc/a2.h", "tc/p.h", "tc/b.h", "tc/m1.h", "tc/m2.h", "tc/m3.h", "tc/m4.h",
		"hd/h1.h", "hd/h2.h", "hd/h3.h", "hd/h4.h",
	}
	rules := []*StepRule{
		{Name: "cc", ActionName: "^cc$"},
		{Name: "ccx", ActionName: "^ccx$", ExcludeInputPatterns: []string{"*p.h"}},
		{Name: "ccin", ActionName: "^ccin$", Inputs: []string{"out/Default/P"}},
		{Name: "ccin2", ActionName: "^ccin2$", Inputs: []string{"out/Default/s1"}},
	}
	eg := newExpandedGroupsGraph(t, manifest, files, rules, nil)
	gc := execute.NewInputGroupCache("out/Default")
	for _, tc := range []struct {
		out    string
		usable func(key any) bool
		groups []string
	}{
		{out: "obj/usable.o", usable: rejectEdge("G1")},
		{out: "obj/exclude.o"},
		{out: "obj/digest.o", groups: []string{"out/Default/G2+nested"}},
		{out: "obj/digest_rule.o", groups: []string{"out/Default/G2+nested"}},
		{out: "obj/rule.o"},
		{out: "obj/multi.o"},
	} {
		t.Run(tc.out, func(t *testing.T) {
			r := checkExpandedGroups(t, eg, gc, tc.out, tc.usable)
			if diff := cmp.Diff(tc.groups, r.names()); diff != "" {
				t.Errorf("groups (-want +got):\n%s", diff)
			}
		})
	}
	if st := gc.ActionStats(); st.Fallbacks != 0 || st.Spliced != 2 {
		t.Errorf("stats %+v; want 2 spliced, 0 fallbacks", st)
	}
}

// TestExpandedInputGroups_nestedMultiOutputEmpty checks a wrapper with an
// empty phony of two outputs, one of which the step also has: replacePhony
// stats the output through which it first reaches the phony, which
// depends on the step's other inputs, so the wrapper is expanded as
// before.
func TestExpandedInputGroups_nestedMultiOutputEmpty(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses posix paths")
	}
	setMinInputGroupPaths(t, 4)
	const manifest = `rule cc
  command = clang -c $in -o $out
build tc: phony ../../tc/a.h ../../tc/b.h ../../tc/c.h ../../tc/d.h
build e1 e2: phony
build f1 f2: phony
build g1 g2: phony
build P: phony g1
build W1: phony tc e1 e2
build W2: phony tc f2
build W3: phony tc P g2
build obj/1.o: cc ../../src/c.cc | W1 e1
build obj/2.o: cc ../../src/c.cc | W2 f2
build obj/3.o: cc ../../src/c.cc | W3 P
`
	files := []string{
		"src/c.cc", "tc/a.h", "tc/b.h", "tc/c.h", "tc/d.h",
		// only e2 and f1 exist, and both g1 and g2.
		"out/Default/e2", "out/Default/f1", "out/Default/g1", "out/Default/g2",
	}
	rules := []*StepRule{{Name: "cc", ActionName: "^cc$"}}
	eg := newExpandedGroupsGraph(t, manifest, files, rules, nil)
	gc := execute.NewInputGroupCache("out/Default")
	for _, out := range []string{"obj/1.o", "obj/2.o", "obj/3.o"} {
		t.Run(out, func(t *testing.T) {
			checkExpandedGroups(t, eg, gc, out, nil)
		})
	}
}

// TestPhonyGroup_internIdentical checks that phony edges expanding to the
// same sorted path set (such as Soong's cc_dedup_implicits_* wrappers that
// differ only in order-only inputs or input order) share one group key
// across direct and nested 2PC and action-digest paths, usable checks,
// and concurrent lookups, while charging groupPaths only once.
func TestPhonyGroup_internIdentical(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses posix paths")
	}
	setMinInputGroupPaths(t, 2)
	const manifest = `rule cc
  command = clang -c $in -o $out
rule gen
  command = gen $out
build gen/a.h: gen ../../src/a.in
build gen/b.h: gen ../../src/b.in
build tc: phony ../../prebuilts/clang/bin/clang ../../prebuilts/clang/lib/x.so
build glibc: phony ../../prebuilts/gcc/include/stdio.h ../../prebuilts/gcc/include/stdlib.h
build cc_dedup_1: phony tc glibc || gen/a.h
build cc_dedup_2: phony tc glibc || gen/b.h
build cc_dedup_rev: phony glibc tc
build wrap_1: phony gen/a.h cc_dedup_1
build wrap_2: phony gen/b.h cc_dedup_2
build obj/a.o: cc ../../src/a.cc | cc_dedup_1
build obj/b.o: cc ../../src/b.cc | cc_dedup_2
build obj/c.o: cc ../../src/c.cc | cc_dedup_rev
build obj/w1.o: cc ../../src/a.cc | wrap_1
build obj/w2.o: cc ../../src/b.cc | wrap_2
build obj/both.o: cc ../../src/a.cc | cc_dedup_1 cc_dedup_2
build obj/tc.o: cc ../../src/a.cc | tc
`
	files := []string{
		"src/a.in", "src/b.in", "src/a.cc", "src/b.cc", "src/c.cc",
		"out/Default/gen/a.h", "out/Default/gen/b.h",
		"prebuilts/clang/bin/clang", "prebuilts/clang/lib/x.so",
		"prebuilts/gcc/include/stdio.h", "prebuilts/gcc/include/stdlib.h",
	}
	rules := []*StepRule{{Name: "cc", ActionName: "^cc$"}}
	eg := newExpandedGroupsGraph(t, manifest, files, rules, nil)
	gc := execute.NewInputGroupCache("out/Default")
	var firstKey any
	for _, out := range []string{"obj/a.o", "obj/b.o", "obj/c.o", "obj/w1.o", "obj/w2.o"} {
		r := checkExpandedGroups(t, eg, gc, out, nil)
		if len(r.groups) != 1 {
			t.Fatalf("%s: expanded got %d groups %v; want 1", out, len(r.groups), r.names())
		}
		if firstKey == nil {
			firstKey = r.groups[0].Key
		} else if r.groups[0].Key != firstKey {
			t.Errorf("%s: expanded group key %v != first key %v; want interned key", out, r.groups[0].Key, firstKey)
		}
		tr := checkTriggerGroups(t, eg, gc, out)
		if len(tr.groups) != 1 {
			t.Fatalf("%s: trigger got %d groups %v; want 1", out, len(tr.groups), tr.names())
		}
		if tr.groups[0].Key != firstKey {
			t.Errorf("%s: trigger group key %v != first key %v; want interned key", out, tr.groups[0].Key, firstKey)
		}
	}
	if firstKey == phonyEdge(t, eg.state, "cc_dedup_2") {
		t.Fatalf("firstKey unexpectedly equals cc_dedup_2 edge")
	}
	// usable receives the interned key, so rejecting firstKey rejects
	// cc_dedup_2 directly and when nested.
	rejectFirst := func(key any) bool { return key != firstKey }
	for _, out := range []string{"obj/b.o", "obj/w2.o"} {
		r := checkExpandedGroups(t, eg, gc, out, rejectFirst)
		if len(r.groups) != 0 {
			t.Errorf("%s with rejectFirst: got groups %v; want none", out, r.names())
		}
		for _, p := range []path.Path{
			"prebuilts/clang/bin/clang", "prebuilts/clang/lib/x.so",
			"prebuilts/gcc/include/stdio.h", "prebuilts/gcc/include/stdlib.h",
		} {
			if !slices.Contains(r.own, p) {
				t.Errorf("%s with rejectFirst: own %q missing %s", out, r.own, p)
			}
		}
	}
	// A step with both interned wrappers drops one as a same-key subset.
	for _, check := range []struct {
		name string
		fn   func() nestedGroupsStep
	}{
		{"trigger", func() nestedGroupsStep { return checkTriggerGroups(t, eg, gc, "obj/both.o") }},
		{"expanded", func() nestedGroupsStep { return checkExpandedGroups(t, eg, gc, "obj/both.o", nil) }},
	} {
		r := check.fn()
		if len(r.groups) != 2 || r.groups[0].Key != firstKey || r.groups[1].Key != firstKey {
			t.Errorf("obj/both.o (%s): groups %v; want 2 groups with interned key", check.name, r.groups)
		}
		if !r.spliced {
			t.Errorf("obj/both.o (%s): spliced=false; want true", check.name)
		}
	}
	if got := eg.graph.globals.groupPaths.Load(); got != 4 {
		t.Errorf("groupPaths = %d; want 4 (counted once for identical wrappers)", got)
	}
	// A distinct path set gets its own key and charges groupPaths.
	tcExp := checkExpandedGroups(t, eg, gc, "obj/tc.o", nil)
	tcTrig := checkTriggerGroups(t, eg, gc, "obj/tc.o")
	if len(tcExp.groups) != 1 || tcExp.groups[0].Key == firstKey {
		t.Errorf("obj/tc.o expanded: groups %v; want distinct key from %v", tcExp.groups, firstKey)
	}
	if len(tcTrig.groups) != 1 || tcTrig.groups[0].Key != tcExp.groups[0].Key {
		t.Errorf("obj/tc.o trigger: groups %v; want same key as expanded %v", tcTrig.groups, tcExp.groups)
	}
	if got := eg.graph.globals.groupPaths.Load(); got != 6 {
		t.Errorf("groupPaths = %d; want 6 after distinct tc group", got)
	}
	if st := gc.ActionStats(); st.Fallbacks != 0 || st.Spliced != 7 {
		t.Errorf("stats %+v; want 7 spliced, 0 fallbacks", st)
	}

	t.Run("concurrent", func(t *testing.T) {
		ctx := t.Context()
		eg2 := newExpandedGroupsGraph(t, manifest, files, rules, nil)
		outs := []string{"obj/a.o", "obj/b.o", "obj/c.o", "obj/w1.o", "obj/w2.o"}
		defs := make([]*StepDef, len(outs))
		for i, out := range outs {
			defs[i] = eg2.stepDef(t, out)
		}
		const n = 20
		keys := make([]any, n)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() {
				<-start
				s := defs[i%len(defs)]
				var groups []execute.InputGroup
				if i%2 == 0 {
					_, groups = s.ExpandedTriggerInputGroups(ctx)
				} else {
					_, groups = s.ExpandedInputGroups(ctx, nil)
				}
				if len(groups) != 1 {
					t.Errorf("%s: got %d groups; want 1", outs[i%len(defs)], len(groups))
					return
				}
				keys[i] = groups[0].Key
			})
		}
		close(start)
		wg.Wait()
		for i := 1; i < n; i++ {
			if keys[i] != keys[0] {
				t.Errorf("goroutine %d key %v != goroutine 0 key %v", i, keys[i], keys[0])
			}
		}
		if got := eg2.graph.globals.groupPaths.Load(); got != 4 {
			t.Errorf("concurrent groupPaths = %d; want 4", got)
		}
	})
}

// TestExpandedInputGroups_nestedRandom is TestExpandedTriggerInputGroups_nestedRandom
// for ExpandedInputGroups, with the rules of randomNestedManifest and a
// usable that rejects one phony edge per graph.
func TestExpandedInputGroups_nestedRandom(t *testing.T) {
	runNestedRandomTest(t, true)
}
