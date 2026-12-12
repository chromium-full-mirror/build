// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjabuild

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/toolsupport/ninjautil"
)

// setMinInputGroupPaths sets minInputGroupPaths for the duration of tb.
func setMinInputGroupPaths(tb testing.TB, n int) {
	tb.Helper()
	saved := minInputGroupPaths
	minInputGroupPaths = n
	tb.Cleanup(func() { minInputGroupPaths = saved })
}

// writeTestFile writes content to dir/rel, creating parent directories.
func writeTestFile(tb testing.TB, dir, rel, content string) {
	tb.Helper()
	fname := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(fname, []byte(content), 0644); err != nil {
		tb.Fatal(err)
	}
}

// expandedGroupsGraph is a small ninja graph for input-group tests.
type expandedGroupsGraph struct {
	dir    string
	graph  *Graph
	state  *ninjautil.State
	hashFS *hashfs.HashFS
}

// newExpandedGroupsGraph writes the files and the manifest to a temp dir
// and loads the graph with rules.
func newExpandedGroupsGraph(tb testing.TB, manifest string, files []string, rules []*StepRule, inputDeps map[string][]string) *expandedGroupsGraph {
	tb.Helper()
	dir := tb.TempDir()
	for _, f := range files {
		writeTestFile(tb, dir, f, f)
	}
	return newExpandedGroupsGraphIn(tb, dir, manifest, rules, inputDeps)
}

// newExpandedGroupsGraphIn writes the manifest to dir, which has the
// files, and loads the graph with rules.
func newExpandedGroupsGraphIn(tb testing.TB, dir, manifest string, rules []*StepRule, inputDeps map[string][]string) *expandedGroupsGraph {
	tb.Helper()
	ctx := tb.Context()
	writeTestFile(tb, dir, "out/Default/build.ninja", manifest)
	fname := filepath.Join(dir, "out/Default/build.ninja")
	state := ninjautil.NewState()
	if err := ninjautil.NewManifestParser(state).Load(ctx, fname); err != nil {
		tb.Fatal(err)
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { hashFS.Close(context.WithoutCancel(ctx)) })
	if err := hashFS.WaitReady(ctx); err != nil {
		tb.Fatal(err)
	}
	g := &globals{
		nstate:      state,
		path:        build.NewPath(dir, "out/Default"),
		hashFS:      hashFS,
		stepConfig:  &StepConfig{Rules: rules, InputDeps: inputDeps},
		targetPaths: make([]path.Path, state.NumNodes()),
		edgeRules:   make([]edgeRuleHolder, state.NumNodes()),
		phony:       make(map[string]bool),
	}
	if err := g.stepConfig.Init(ctx); err != nil {
		tb.Fatal(err)
	}
	for id := range state.NumNodes() {
		n, ok := state.LookupNode(id)
		if !ok {
			continue
		}
		// targetPath memoizes without a lock; fill the memo before
		// tests use the graph concurrently.
		g.targetPath(n)
		if e, ok := n.InEdge(); ok && e.IsPhony() {
			g.phony[string(g.targetPath(n))] = true
		}
	}
	return &expandedGroupsGraph{
		dir:    dir,
		graph:  &Graph{visited: make(map[*ninjautil.Edge]*build.Edge), globals: g},
		state:  state,
		hashFS: hashFS,
	}
}

func (eg *expandedGroupsGraph) stepDef(tb testing.TB, out string) *StepDef {
	tb.Helper()
	node, ok := eg.state.LookupNodeByPath(out)
	if !ok {
		tb.Fatalf("%s not found", out)
	}
	edge, _ := node.InEdge()
	s := eg.graph.newStepDef(tb.Context(), edge, nil)
	s.EnsureRule(tb.Context())
	return s
}

func (eg *expandedGroupsGraph) newCmd(ctx context.Context, s *StepDef, out string, canonicalize bool) *execute.Cmd {
	return &execute.Cmd{
		ID:              out,
		Args:            s.Args(ctx),
		WorkspaceRoot:   eg.dir,
		WorkDir:         "out/Default",
		Pure:            true,
		HashFS:          eg.hashFS,
		CanonicalizeDir: canonicalize,
	}
}

// assertSamePathSet checks that own and groups cover the same set of
// paths as flat. If existsDir is non-empty, paths that do not exist
// under existsDir are filtered from both sides.
func assertSamePathSet(t *testing.T, out string, flat, own []path.Path, groups []execute.InputGroup, existsDir string) {
	t.Helper()
	exists := func(p path.Path) bool {
		if existsDir == "" {
			return true
		}
		_, err := os.Lstat(filepath.Join(existsDir, string(p)))
		return err == nil
	}
	got := slices.DeleteFunc(slices.Clone(own), func(p path.Path) bool { return !exists(p) })
	for _, g := range groups {
		for _, p := range g.Paths {
			if exists(p) {
				got = append(got, p)
			}
		}
	}
	slices.Sort(got)
	got = slices.Compact(got)
	want := slices.DeleteFunc(slices.Clone(flat), func(p path.Path) bool { return !exists(p) })
	slices.Sort(want)
	want = slices.Compact(want)
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("%s: paths of own and groups (-flat +got):\n%s", out, diff)
	}
}

// TestExpandedInputGroups_digest checks on a ninja graph that the action
// digest computed from ExpandedInputGroups (own inputs and input groups)
// is the same as the one computed from ExpandedInputs, and that the
// groups are only used when ExpandedInputs would keep their paths as
// they are.
func TestExpandedInputGroups_digest(t *testing.T) {
	ctx := t.Context()
	setMinInputGroupPaths(t, 2)

	manifest := `rule abi
  command = header-abi-dumper $in -o $out
rule abix
  command = header-abi-dumper -x $in -o $out
rule abixp
  command = header-abi-dumper -p $in -o $out
rule abiin
  command = header-abi-dumper -i $in -o $out
rule abidbg
  command = header-abi-dumper -d $in -o $out
rule abiy
  command = header-abi-dumper -y $in -o $out
rule cc
  command = clang -c $in -o $out
rule rr
  command = touch $out
build obj/a.o: cc ../../src/a.cpp
build hdrs: phony ../../ch/a.h ../../ch/sub/b.h ../../ch/sub/c.h
build tcbase: phony ../../tc/bin/clang ../../tc/lib/x.so
build tc: phony tcbase ../../tc/include/d.h ../../tc/include/e.h ../../tc/include/missing.h
build dedup: phony ../../src/a.cpp
build obj/a.sdump: abi ../../src/a.cpp | hdrs tc obj/a.o ../../tools/bin/header-abi-dumper ../../tools/lib64/libc++.so || dedup
build obj/b.sdump: abix ../../src/a.cpp | hdrs tc
build obj/b3.sdump: abixp ../../src/a.cpp | hdrs tc
build obj/c.sdump: abiin ../../src/a.cpp | hdrs tc
build obj/d.sdump: abi ../../src/a.cpp ../../ch/extra.h | hdrs tc
build obj/e.sdump: abi ../../src/a.cpp | tcbase tc
build obj/f.sdump: abi ../../src/a.cpp | tc tcbase
build obj/r.stamp: rr ../../src/r.c tcbase
build obj/g.sdump: abi ../../src/a.cpp | tc obj/r.stamp
build obj/i.sdump: abidbg ../../src/a.cpp | hdrs tc
build obj/j.sdump: abiy ../../src/a.cpp | hdrs tc
build obj/b2.sdump: abix ../../src/a.cpp | hdrs tc
`
	files := []string{
		"src/a.cpp", "out/Default/obj/a.o",
		"ch/a.h", "ch/sub/b.h", "ch/sub/c.h", "ch/extra.h",
		"tc/bin/clang", "tc/lib/x.so", "tc/include/d.h", "tc/include/e.h",
		"tools/bin/header-abi-dumper", "tools/lib64/libc++.so", "tools/lib64/libdep.so",
		// a file at the phony target tcbase, which ExpandedInputs
		// doesn't add once it saw tcbase.
		"src/r.c", "out/Default/obj/r.stamp", "out/Default/tcbase",
	}
	if runtime.GOOS != "windows" {
		manifest += `build colh: phony ../../col/a.h ../../col/b$:c.h
build obj/h.sdump: abi ../../src/a.cpp | colh tc
`
		files = append(files, "col/a.h", "col/b:c.h")
	}
	rules := []*StepRule{
		{Name: "abi", ActionName: "^abi$"},
		// excludes a path of tc by basename.
		{Name: "abix", ActionName: "^abix$", ExcludeInputPatterns: []string{"*.so"}},
		// excludes a path of tc by path pattern containing "/".
		{Name: "abixp", ActionName: "^abixp$", ExcludeInputPatterns: []string{"tc/lib/*.so"}},
		// the rule input is the target of a phony edge in tc, so
		// ExpandedInputs doesn't expand that edge.
		{Name: "abiin", ActionName: "^abiin$", Inputs: []string{"out/Default/tcbase"}},
		// ExpandedInputs is used as it is with debug.
		{Name: "abidbg", ActionName: "^abidbg$", Debug: true},
		// excludes no group path (both basename and path patterns).
		{Name: "abiy", ActionName: "^abiy$", ExcludeInputPatterns: []string{"*.txt", "tc/bin/*.so"}},
		// replaces obj/r.stamp with its inputs, among them tcbase.
		{Name: "rr", ActionName: "^rr$", Replace: true},
	}
	// a path of tc with input_deps.
	inputDeps := map[string][]string{"tc/bin/clang": {"tools/lib64/libdep.so"}}
	eg := newExpandedGroupsGraph(t, manifest, files, rules, inputDeps)
	// sets the edge rule of obj/r.stamp, as the build would.
	eg.stepDef(t, "obj/r.stamp")

	for _, tc := range []struct {
		out    string
		groups []string
		// partial is true if the digest splices only some groups.
		partial bool
		// fallback is true if the digest can't splice the groups.
		fallback bool
	}{
		{out: "obj/a.sdump", groups: []string{"out/Default/hdrs", "out/Default/tc"}},
		{out: "obj/b.sdump", groups: []string{"out/Default/hdrs"}},
		{out: "obj/b3.sdump", groups: []string{"out/Default/hdrs"}},
		{out: "obj/c.sdump", groups: []string{"out/Default/hdrs"}},
		{out: "obj/d.sdump", groups: []string{"out/Default/hdrs", "out/Default/tc"}, partial: true},
		// tcbase and tc are groups in the same dir.
		{out: "obj/e.sdump", groups: []string{"out/Default/tcbase", "out/Default/tc"}, fallback: true},
		// tc marks tcbase visited, so it isn't a group too.
		{out: "obj/f.sdump", groups: []string{"out/Default/tc"}},
		// tc marks tcbase seen, so replacing obj/r.stamp doesn't add
		// it.
		{out: "obj/g.sdump", groups: []string{"out/Default/tc"}},
		// colh has a path with ':', which ExpandInputs drops.
		{out: "obj/h.sdump", groups: []string{"out/Default/tc"}},
		{out: "obj/i.sdump"},
		{out: "obj/j.sdump", groups: []string{"out/Default/hdrs", "out/Default/tc"}},
		// uses the exclusion memo of obj/b.sdump.
		{out: "obj/b2.sdump", groups: []string{"out/Default/hdrs"}},
	} {
		t.Run(tc.out, func(t *testing.T) {
			if tc.out == "obj/h.sdump" && runtime.GOOS == "windows" {
				t.Skip("uses colon in filename")
			}
			s := eg.stepDef(t, tc.out)
			flat := s.ExpandedInputs(ctx)
			own, groups := s.ExpandedInputGroups(ctx, nil)
			var names []string
			for _, g := range groups {
				names = append(names, g.Name)
			}
			if !slices.Equal(names, tc.groups) {
				t.Fatalf("groups %q; want %q", names, tc.groups)
			}
			assertSamePathSet(t, tc.out, flat, own, groups, eg.dir)
			for _, canonicalize := range []bool{false, true} {
				fc := eg.newCmd(ctx, s, tc.out, canonicalize)
				fc.Inputs = flat
				wantDigest, err := fc.Digest(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				if len(groups) == 0 {
					continue
				}
				gc := execute.NewInputGroupCache("out/Default")
				c := eg.newCmd(ctx, s, tc.out, canonicalize)
				c.Inputs, c.InputGroups, c.InputGroupCache = own, groups, gc
				gotDigest, ok, err := c.DigestWithInputGroups(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if ok == tc.fallback {
					t.Fatalf("canonicalize=%t: spliced=%t; want %t", canonicalize, ok, !tc.fallback)
				}
				if !ok {
					continue
				}
				if gotDigest != wantDigest {
					t.Errorf("canonicalize=%t: digest with groups %s; want flat %s", canonicalize, gotDigest, wantDigest)
				}
				st := gc.ActionStats()
				if partial := st.Partial == 1; partial != tc.partial {
					t.Errorf("canonicalize=%t: partial=%t; want %t", canonicalize, partial, tc.partial)
				}
			}
		})
	}
}

// TestExpandedInputGroups_unusable checks that ExpandedInputGroups
// expands the groups that usable rejects.
func TestExpandedInputGroups_unusable(t *testing.T) {
	ctx := t.Context()
	setMinInputGroupPaths(t, 2)
	manifest := `rule abi
  command = header-abi-dumper $in -o $out
build hdrs: phony ../../ch/a.h ../../ch/sub/b.h
build tc: phony ../../tc/bin/clang ../../tc/lib/x.so
build obj/a.sdump: abi ../../src/a.cpp | hdrs tc
`
	files := []string{"src/a.cpp", "ch/a.h", "ch/sub/b.h", "tc/bin/clang", "tc/lib/x.so"}
	eg := newExpandedGroupsGraph(t, manifest, files, []*StepRule{{Name: "abi", ActionName: "^abi$"}}, nil)
	s := eg.stepDef(t, "obj/a.sdump")
	own, groups := s.ExpandedInputGroups(ctx, func(key any) bool {
		e := key.(*ninjautil.Edge)
		return e.Outputs()[0].Path() != "tc"
	})
	if len(groups) != 1 || groups[0].Name != "out/Default/hdrs" {
		t.Fatalf("groups %v; want hdrs only", groups)
	}
	for _, p := range []path.Path{"tc/bin/clang", "tc/lib/x.so", "src/a.cpp"} {
		if !slices.Contains(own, p) {
			t.Errorf("own %q doesn't have %s", own, p)
		}
	}
	if slices.Contains(own, "ch/a.h") {
		t.Errorf("own %q has a path of hdrs", own)
	}
}

// TestExpandedInputGroups_concurrent checks that steps sharing groups can
// call ExpandedInputGroups concurrently (run with -race), with the same
// results.
func TestExpandedInputGroups_concurrent(t *testing.T) {
	ctx := t.Context()
	setMinInputGroupPaths(t, 2)
	manifest := `rule abi
  command = header-abi-dumper $in -o $out
rule abix
  command = header-abi-dumper -x $in -o $out
build hdrs: phony ../../ch/a.h ../../ch/sub/b.h
build tcbase: phony ../../tc/bin/clang ../../tc/lib/x.so
build tc: phony tcbase ../../tc/include/d.h
build obj/a.sdump: abi ../../src/a.cpp | hdrs tc
build obj/b.sdump: abix ../../src/a.cpp | hdrs tc
`
	files := []string{"src/a.cpp", "ch/a.h", "ch/sub/b.h", "tc/bin/clang", "tc/lib/x.so", "tc/include/d.h"}
	rules := []*StepRule{{Name: "abi", ActionName: "^abi$"}, {Name: "abix", ActionName: "^abix$", ExcludeInputPatterns: []string{"*.so"}}}
	eg := newExpandedGroupsGraph(t, manifest, files, rules, nil)
	defs := []*StepDef{eg.stepDef(t, "obj/a.sdump"), eg.stepDef(t, "obj/b.sdump")}
	want := []int{2, 1}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			s := defs[i%2]
			if _, groups := s.ExpandedInputGroups(ctx, nil); len(groups) != want[i%2] {
				t.Errorf("%s: %d groups; want %d", s, len(groups), want[i%2])
			}
		})
	}
	wg.Wait()
}

// BenchmarkExpandedInputGroups compares ExpandedInputs with
// ExpandedInputGroups for a header-abi-dumper like step: a source, a
// 1,218-file header group and an 8,000-file toolchain group.
func BenchmarkExpandedInputGroups(b *testing.B) {
	var files []string
	var m strings.Builder
	m.WriteString(`rule abi
  command = header-abi-dumper $in -o $out
build hdrs: phony`)
	for i := range 1218 {
		f := fmt.Sprintf("prebuilts/clang-tools/linux-x86/clang-headers/d%d/h%d.h", i%30, i)
		files = append(files, f)
		m.WriteString(" ../../" + f)
	}
	m.WriteString(`
build tc: phony`)
	for i := range 8000 {
		f := fmt.Sprintf("prebuilts/clang/host/linux-x86/clang-r1/lib/clang/21/include/d%d/e%d/h%d.h", i%40, i%7, i)
		files = append(files, f)
		m.WriteString(" ../../" + f)
	}
	files = append(files, "external/x/a.cpp", "prebuilts/clang-tools/linux-x86/bin/header-abi-dumper")
	m.WriteString(`
build obj/a.sdump: abi ../../external/x/a.cpp | hdrs tc ../../prebuilts/clang-tools/linux-x86/bin/header-abi-dumper
`)
	eg := newExpandedGroupsGraph(b, m.String(), files, []*StepRule{{Name: "abi", ActionName: "^abi$"}}, nil)
	ctx := b.Context()
	s := eg.stepDef(b, "obj/a.sdump")
	b.Run("flat", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = s.ExpandedInputs(ctx)
		}
	})
	b.Run("groups", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, groups := s.ExpandedInputGroups(ctx, nil)
			if len(groups) != 2 {
				b.Fatalf("groups %v", groups)
			}
		}
	})
}
