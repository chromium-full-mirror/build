// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjabuild

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/toolsupport/ninjautil"
)

func setDirTreeThresholds(tb testing.TB, uses int32, leaves int) {
	tb.Helper()
	savedUses, savedLeaves := minDirTreeUses, minDirTreeLeaves
	minDirTreeUses, minDirTreeLeaves = uses, leaves
	tb.Cleanup(func() {
		minDirTreeUses, minDirTreeLeaves = savedUses, savedLeaves
	})
}

const dtTestBuildDir = "out/Default"

func setupDirTreeTestGraphErr(ctx context.Context, dir, manifest string, sc *StepConfig) (*Graph, *ninjautil.State, *hashfs.HashFS, func(), error) {
	ninjaPath := filepath.Join(dir, dtTestBuildDir, "build.ninja")
	if err := os.MkdirAll(filepath.Dir(ninjaPath), 0755); err != nil {
		return nil, nil, nil, nil, err
	}
	if err := os.WriteFile(ninjaPath, []byte(manifest), 0644); err != nil {
		return nil, nil, nil, nil, err
	}
	state := ninjautil.NewState()
	if err := ninjautil.NewManifestParser(state).Load(ctx, ninjaPath); err != nil {
		return nil, nil, nil, nil, err
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		return nil, nil, nil, nil, err
	}
	closeFS := sync.OnceFunc(func() {
		_ = hashFS.Close(context.WithoutCancel(ctx))
	})
	if err := hashFS.WaitReady(ctx); err != nil {
		closeFS()
		return nil, nil, nil, nil, err
	}
	if sc == nil {
		sc = &StepConfig{}
	}
	if err := sc.Init(ctx); err != nil {
		closeFS()
		return nil, nil, nil, nil, err
	}
	g := &globals{
		nstate:         state,
		path:           build.NewPath(dir, dtTestBuildDir),
		hashFS:         hashFS,
		buildDirPrefix: dirPrefix(dtTestBuildDir),
		stepConfig:     sc,
		targetPaths:    make([]path.Path, state.NumNodes()),
		edgeRules:      make([]edgeRuleHolder, state.NumNodes()),
		phony:          make(map[string]bool),
	}
	for id := range state.NumNodes() {
		if n, ok := state.LookupNode(id); ok {
			p := g.targetPath(n)
			if e, ok := n.InEdge(); ok && e.IsPhony() {
				g.phony[string(p)] = true
			}
		}
	}
	return &Graph{visited: make(map[*ninjautil.Edge]*build.Edge), globals: g}, state, hashFS, closeFS, nil
}

func setupDirTreeTestGraph(tb testing.TB, dir, manifest string, sc *StepConfig) (*Graph, *ninjautil.State, *hashfs.HashFS, func()) {
	tb.Helper()
	g, state, hfs, closeFS, err := setupDirTreeTestGraphErr(tb.Context(), dir, manifest, sc)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(closeFS)
	return g, state, hfs, closeFS
}

func dtWriteFile(dir, rel, content string) error {
	full := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
		return err
	}
	return os.WriteFile(full, []byte(content), 0644)
}

func dtWriteTestFile(tb testing.TB, dir, rel, content string) {
	tb.Helper()
	if err := dtWriteFile(dir, rel, content); err != nil {
		tb.Fatal(err)
	}
}

func lookupStepDef(ctx context.Context, g *Graph, state *ninjautil.State, target string) (*StepDef, error) {
	n, ok := state.LookupNodeByPath(target)
	if !ok {
		return nil, fmt.Errorf("node %q not found", target)
	}
	edge, ok := n.InEdge()
	if !ok {
		return nil, fmt.Errorf("node %q has no in-edge", target)
	}
	s := g.newStepDef(ctx, edge, nil)
	s.EnsureRule(ctx)
	return s, nil
}

func checkStepDirTreeDigest(ctx context.Context, g *Graph, s *StepDef, dtc *execute.DirTreeState, dir string, canon bool, mode execute.DirTreeMode) (bool, error) {
	newCmd := func() *execute.Cmd {
		return &execute.Cmd{
			ID:              string(s.PrimaryOutput(ctx)),
			Args:            s.Args(ctx),
			WorkspaceRoot:   dir,
			WorkDir:         dtTestBuildDir,
			CanonicalizeDir: canon,
			Pure:            true,
			HashFS:          g.globals.hashFS,
		}
	}
	var own, flat []path.Path
	var trees []execute.DirTreeInput
	if mode == execute.DirTreeAction {
		own, trees = s.ExpandedDirTrees(ctx, dtc)
		flat = s.ExpandedInputs(ctx)
	} else {
		own, trees = s.ExpandedTriggerDirTrees(ctx, dtc)
		flat = s.ExpandedTriggerInputs(ctx)
	}

	fc := newCmd()
	fc.Inputs = flat
	want, err := fc.Digest(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("flat digest for %s failed: %w", fc.ID, err)
	}
	if len(trees) == 0 {
		oc := newCmd()
		oc.Inputs = own
		got, err := oc.Digest(ctx, nil)
		if err != nil {
			return false, fmt.Errorf("own-only digest for %s failed: %w", oc.ID, err)
		}
		if got != want {
			return false, fmt.Errorf("%s (mode=%v, no trees): own digest %s != flat %s (own=%q flat=%q)", fc.ID, mode, got, want, own, flat)
		}
		return false, nil
	}

	dc := newCmd()
	got, _, ok, err := dc.DigestWithDirTrees(ctx, own, trees, dtc, mode)
	if err != nil {
		return false, fmt.Errorf("dirtree digest for %s failed: %w", dc.ID, err)
	}
	if !ok {
		return false, nil
	}
	if got != want {
		return false, fmt.Errorf("%s (mode=%v): dirtree digest %s != flat %s (own=%q trees=%d flat=%q)", fc.ID, mode, got, want, own, len(trees), flat)
	}
	return true, nil
}

func verifyStepDirTreeDigest(t *testing.T, g *Graph, s *StepDef, dtc *execute.DirTreeState, dir string, mode execute.DirTreeMode) bool {
	t.Helper()
	hit, err := checkStepDirTreeDigest(t.Context(), g, s, dtc, dir, false, mode)
	if err != nil {
		t.Fatal(err)
	}
	return hit
}

func TestExpandedDirTrees_WrapperAndMixedSourceGenerated(t *testing.T) {
	setDirTreeThresholds(t, 2, 3)

	dir := t.TempDir()
	for _, f := range []string{
		"tc/bin/clang", "tc/lib/a.h", "tc/lib/b.h", "tc/lib/c.h",
		"small1/x.h", "small1/y.h",
		"small2/z.h", "small2/w.h",
		"src/a.cc", "src/b.cc", "src/extra.h", "src/g.in",
		"out/Default/gen/g.h",
	} {
		dtWriteTestFile(t, dir, f, "content:"+f)
	}

	manifest := `rule cc
  command = clang -c $in -o $out
rule gen
  command = gen $out
build gen/g.h: gen ../../src/g.in
build tc: phony ../../tc/bin/clang ../../tc/lib/a.h ../../tc/lib/b.h ../../tc/lib/c.h
build small1: phony ../../small1/x.h ../../small1/y.h
build small2: phony ../../small2/z.h ../../small2/w.h
build umbrella_small: phony small1 small2
build wrap_shared: phony tc gen/g.h ../../src/extra.h
build wrap_once: phony tc gen/g.h
build obj/s1.o: cc ../../src/a.cc | wrap_shared
build obj/s2.o: cc ../../src/b.cc | wrap_shared
build obj/s3.o: cc ../../src/a.cc | wrap_once
build obj/u1.o: cc ../../src/a.cc | umbrella_small
build obj/u2.o: cc ../../src/b.cc | umbrella_small
`
	g, state, hfs, _ := setupDirTreeTestGraph(t, dir, manifest, nil)
	dtc := execute.NewDirTreeState("out/Default", false)

	s1 := newTestStepDef(t, g, state, "obj/s1.o")
	if verifyStepDirTreeDigest(t, g, s1, dtc, dir, execute.DirTreeKey) {
		t.Fatalf("expected first use of wrap_shared/tc not to cache yet")
	}

	s2 := newTestStepDef(t, g, state, "obj/s2.o")
	if !verifyStepDirTreeDigest(t, g, s2, dtc, dir, execute.DirTreeKey) {
		t.Fatalf("expected second use of wrap_shared to hit DirTree")
	}
	if !verifyStepDirTreeDigest(t, g, s2, dtc, dir, execute.DirTreeAction) {
		t.Fatalf("expected action mode on wrap_shared to hit DirTree")
	}

	wsNode, _ := state.LookupNodeByPath("wrap_shared")
	wsEdge, _ := wsNode.InEdge()
	wsDT := g.globals.phonyMemoEntry(wsEdge).dirTree.Load()
	if wsDT == nil || wsDT.node == nil || !slices.Contains(wsDT.dynamicLeaves, "out/Default/gen/g.h") {
		t.Fatalf("wrap_shared dt=%+v; want cached node with dynamic gen/g.h", wsDT)
	}

	// 1-use wrap_once stays uncached across BOTH key and action calls of one
	// step while still hitting cached child tc.
	s3 := newTestStepDef(t, g, state, "obj/s3.o")
	own3k, trees3k := s3.ExpandedTriggerDirTrees(t.Context(), dtc)
	if len(trees3k) != 1 || trees3k[0].Name != "out/Default/tc" || !slices.Contains(own3k, "out/Default/gen/g.h") {
		t.Fatalf("s3.o key own=%q trees=%v; want tc tree + gen/g.h in own", own3k, trees3k)
	}
	own3a, trees3a := s3.ExpandedDirTrees(t.Context(), dtc)
	if len(trees3a) != 1 || trees3a[0].Name != "out/Default/tc" || !slices.Contains(own3a, "out/Default/gen/g.h") {
		t.Fatalf("s3.o action own=%q trees=%v; want tc tree + gen/g.h in own", own3a, trees3a)
	}
	woNode, _ := state.LookupNodeByPath("wrap_once")
	woEdge, _ := woNode.InEdge()
	if woDT := g.globals.phonyMemoEntry(woEdge).dirTree.Load(); woDT != nil {
		t.Fatalf("expected 1-use wrap_once not to be cached after key+action calls, got %v", woDT)
	}

	// umbrella_small absorbs small1 (2) + small2 (2) = 4 >= 3 on 2nd use.
	verifyStepDirTreeDigest(t, g, newTestStepDef(t, g, state, "obj/u1.o"), dtc, dir, execute.DirTreeKey)
	if !verifyStepDirTreeDigest(t, g, newTestStepDef(t, g, state, "obj/u2.o"), dtc, dir, execute.DirTreeKey) {
		t.Fatalf("expected umbrella_small to absorb small sub-phonies and hit DirTree")
	}

	// Mutating generated gen/g.h updates the digest without invalidating cached DirNodes.
	beforeCmd := &execute.Cmd{ID: "before", Args: s2.Args(t.Context()), WorkspaceRoot: dir, WorkDir: dtTestBuildDir, Pure: true, HashFS: hfs}
	ownB, treesB := s2.ExpandedDirTrees(t.Context(), dtc)
	dBefore, _, ok, err := beforeCmd.DigestWithDirTrees(t.Context(), ownB, treesB, dtc, execute.DirTreeAction)
	if err != nil || !ok {
		t.Fatalf("before digest: ok=%t err=%v", ok, err)
	}
	dtWriteTestFile(t, dir, "out/Default/gen/g.h", "mutated-generated-content")
	hfs.Forget(t.Context(), dir, []path.Path{"out/Default/gen/g.h"})

	if !verifyStepDirTreeDigest(t, g, s2, dtc, dir, execute.DirTreeAction) {
		t.Fatalf("expected DirTree hit after generated file mutation")
	}
	afterCmd := &execute.Cmd{ID: "after", Args: s2.Args(t.Context()), WorkspaceRoot: dir, WorkDir: dtTestBuildDir, Pure: true, HashFS: hfs}
	ownA, treesA := s2.ExpandedDirTrees(t.Context(), dtc)
	dAfter, _, ok, err := afterCmd.DigestWithDirTrees(t.Context(), ownA, treesA, dtc, execute.DirTreeAction)
	if err != nil || !ok || dAfter == dBefore {
		t.Fatalf("after digest: ok=%t err=%v dAfter=%s dBefore=%s", ok, err, dAfter, dBefore)
	}
}

// TestExpandedDirTrees_SourceOnly checks that generated files (even outside
// excludeDir), non-InEdge files inside excludeDir, and Ninja directory output
// members never enter a cached DirNode and always stay dynamic.
func TestExpandedDirTrees_SourceOnly(t *testing.T) {
	setDirTreeThresholds(t, 1, 2)
	dir := t.TempDir()
	for _, f := range []string{
		"src/a.cc", "src/gen.h", "src/b.h", "src/c.h",
		"tc/bin/clang", "tc/lib/a.h", "tc/lib/b.h",
		"out/Default/untracked.h",
		"gen_dir/m0.h", "gen_dir/m1.h",
	} {
		dtWriteTestFile(t, dir, f, "v1:"+f)
	}
	manifest := `rule r
  command = x
build ../../src/gen.h: r ../../src/a.cc
build ../../gen_dir/: r ../../src/a.cc
build tc: phony ../../tc/bin/clang ../../tc/lib/a.h ../../tc/lib/b.h
build hdrs: phony ../../src/gen.h ../../src/b.h ../../src/c.h
build with_out: phony tc untracked.h
build with_dirout: phony tc ../../gen_dir/m0.h ../../gen_dir/m1.h
build t.o: r ../../src/a.cc | tc hdrs
build u.o: r ../../src/a.cc | tc with_out
build v.o: r ../../src/a.cc | with_dirout
`
	g, state, hfs, _ := setupDirTreeTestGraph(t, dir, manifest, nil)
	dtc := execute.NewDirTreeState("out/Default", false)

	// 1. Generated file outside excludeDir stays in own.
	st := newTestStepDef(t, g, state, "t.o")
	own, trees := st.ExpandedTriggerDirTrees(t.Context(), dtc)
	if len(trees) == 0 || !slices.Contains(own, "src/gen.h") {
		t.Fatalf("t.o: own=%q trees=%d; want src/gen.h in own and >=1 tree", own, len(trees))
	}
	verifyStepDirTreeDigest(t, g, st, dtc, dir, execute.DirTreeKey)

	// 2. Non-InEdge file under excludeDir ("out/Default/untracked.h") stays in own.
	su := newTestStepDef(t, g, state, "u.o")
	ownU, treesU := su.ExpandedTriggerDirTrees(t.Context(), dtc)
	if len(treesU) == 0 || !slices.Contains(ownU, "out/Default/untracked.h") {
		t.Fatalf("u.o: own=%q trees=%d; want out/Default/untracked.h in own", ownU, len(treesU))
	}
	verifyStepDirTreeDigest(t, g, su, dtc, dir, execute.DirTreeKey)

	// 3. Members of Ninja directory output outside excludeDir stay in own (and
	// also when excludeDir is "").
	for _, exDir := range []path.Path{"out/Default", ""} {
		d := execute.NewDirTreeState(exDir, false)
		// Fresh graph per excludeDir so cached nodes match exDir.
		g2, state2, hfs2, _ := setupDirTreeTestGraph(t, dir, manifest, nil)
		sv := newTestStepDef(t, g2, state2, "v.o")
		ownV, treesV := sv.ExpandedTriggerDirTrees(t.Context(), d)
		if len(treesV) == 0 || !slices.Contains(ownV, "gen_dir/m0.h") || !slices.Contains(ownV, "gen_dir/m1.h") {
			t.Fatalf("v.o (excludeDir=%q): own=%q trees=%d; want dir-output members in own", exDir, ownV, len(treesV))
		}
		verifyStepDirTreeDigest(t, g2, sv, d, dir, execute.DirTreeKey)
		dtWriteTestFile(t, dir, "gen_dir/m0.h", "v2:mutated:"+string(exDir))
		hfs2.Forget(t.Context(), dir, []path.Path{"gen_dir/m0.h"})
		verifyStepDirTreeDigest(t, g2, sv, d, dir, execute.DirTreeKey)
	}

	// Mutate generated src/gen.h and non-InEdge out/Default/untracked.h.
	dtWriteTestFile(t, dir, "src/gen.h", "v2:mutated")
	dtWriteTestFile(t, dir, "out/Default/untracked.h", "v2:mutated")
	hfs.Forget(t.Context(), dir, []path.Path{"src/gen.h", "out/Default/untracked.h"})
	verifyStepDirTreeDigest(t, g, st, dtc, dir, execute.DirTreeKey)
	verifyStepDirTreeDigest(t, g, su, dtc, dir, execute.DirTreeKey)
}

func TestOverlapsDirOutput(t *testing.T) {
	dir := t.TempDir()
	dtWriteTestFile(t, dir, "src/in.txt", "in")
	manifest := `rule r
  command = x
build ../../gen_dir/: r ../../src/in.txt
build ../../vendor/gen/sub/: r ../../src/in.txt
build soong/img/: r ../../src/in.txt
build ../../../outside_dir/: r ../../src/in.txt
`
	g, _, _, _ := setupDirTreeTestGraph(t, dir, manifest, nil)
	for _, tc := range []struct {
		p    path.Path
		want bool
	}{
		{"gen_dir", true},
		{"gen_dir/m0.h", true},
		{"gen_dir/a/b.h", true},
		{"gen_dir2", false},
		{"gen_dir2/m0.h", false},
		{"vendor", true},
		{"vendor/gen", true},
		{"vendor/gen/sub", true},
		{"vendor/gen/sub/x.h", true},
		{"vendor/gen/sub2/x.h", false},
		{"vendor/gen/other.h", false},
		{"vendor/other/x.h", false},
		{"out", true},
		{"out/Default", true},
		{"out/Default/soong/img", true},
		{"out/Default/soong/img/a", true},
		{"out/Default/soong/other", false},
		{"prebuilts/clang/a.h", false},
		{"outside_dir/a.h", false},
	} {
		if got := g.globals.overlapsDirOutput(tc.p); got != tc.want {
			t.Errorf("overlapsDirOutput(%q) = %t; want %t", tc.p, got, tc.want)
		}
	}
	if _, ok := g.globals.dirOutputIndex["../outside_dir"]; ok {
		t.Errorf("non-local dir output should be omitted from dirOutputIndex")
	}

	t.Run("workspace_root_fails_closed", func(t *testing.T) {
		rootDir := t.TempDir()
		rootManifest := `rule r
  command = x
build ../../: r ../../src/in.txt
`
		rg, _, _, _ := setupDirTreeTestGraph(t, rootDir, rootManifest, nil)
		for _, p := range []path.Path{"prebuilts/clang/a.h", "out/Default/x", "a"} {
			if !rg.globals.overlapsDirOutput(p) {
				t.Errorf("overlapsDirOutput(%q) = false; want true when a dir output targets workspace root", p)
			}
		}
	})
}

// TestExpandedDirTrees_EmptyPhonyAfterCachedWrapper checks that action mode
// preserves an existing empty phony (and its InputDeps) listed after a cached
// wrapper containing that empty phony.
func TestExpandedDirTrees_EmptyPhonyAfterCachedWrapper(t *testing.T) {
	setDirTreeThresholds(t, 1, 2)
	dir := t.TempDir()
	for _, f := range []string{
		"tc/a.h", "tc/b.h", "tc/c.h",
		"src/a.cc", "extra/dep.h",
		"out/Default/empty_exists",
	} {
		dtWriteTestFile(t, dir, f, "v:"+f)
	}
	manifest := `rule cc
  command = clang -c $in -o $out
build empty_exists: phony
build tc: phony ../../tc/a.h ../../tc/b.h ../../tc/c.h
build wrap: phony tc empty_exists
build obj/a.o: cc ../../src/a.cc | wrap empty_exists
build obj/b.o: cc ../../src/a.cc | wrap || empty_exists
build obj/c.o: cc ../../src/a.cc | empty_exists wrap
`
	sc := &StepConfig{
		InputDeps: map[string][]string{"./empty_exists": {"extra/dep.h"}},
		Rules:     []*StepRule{{Name: "cc", ActionName: "^cc$"}},
	}
	g, state, _, _ := setupDirTreeTestGraph(t, dir, manifest, sc)
	dtc := execute.NewDirTreeState("out/Default", false)
	for _, out := range []string{"obj/a.o", "obj/b.o", "obj/c.o"} {
		t.Run(out, func(t *testing.T) {
			s := newTestStepDef(t, g, state, out)
			own, trees := s.ExpandedDirTrees(t.Context(), dtc)
			if len(trees) == 0 {
				t.Fatalf("%s: expected DirTree hit", out)
			}
			for _, want := range []path.Path{"out/Default/empty_exists", "extra/dep.h"} {
				if !slices.Contains(own, want) {
					t.Errorf("%s: own=%q; missing %s", out, own, want)
				}
			}
			verifyStepDirTreeDigest(t, g, s, dtc, dir, execute.DirTreeAction)
			verifyStepDirTreeDigest(t, g, s, dtc, dir, execute.DirTreeKey)
		})
	}
}

// TestExpandedDirTrees_MissingCachedDir checks that a phony referencing a dir
// cached in HashFS that was removed on disk is not cached as a DirNode, so
// Action mode (where Stat drops it) and 2PC mode both match flat digests.
func TestExpandedDirTrees_MissingCachedDir(t *testing.T) {
	setDirTreeThresholds(t, 1, 2)
	ctx := t.Context()
	dir := t.TempDir()
	for _, f := range []string{"src/a.cc", "tc/a.h", "tc/b.h", "tc/vdir/x.h"} {
		dtWriteTestFile(t, dir, f, f)
	}
	manifest := `rule cc
  command = clang -c $in -o $out
build tc: phony ../../tc/a.h ../../tc/b.h ../../tc/vdir
build obj/a.o: cc ../../src/a.cc | tc
`
	g, state, hfs, _ := setupDirTreeTestGraph(t, dir, manifest, nil)
	if _, err := hfs.Entries(ctx, dir, []path.Path{"tc/vdir"}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(dir, "tc/vdir")); err != nil {
		t.Fatal(err)
	}
	dtc := execute.NewDirTreeState("out/Default", false)
	s := newTestStepDef(t, g, state, "obj/a.o")
	if _, trees := s.ExpandedDirTrees(ctx, dtc); len(trees) != 0 {
		t.Fatalf("expected missing cached dir phony to be unusable, got %d trees", len(trees))
	}
	verifyStepDirTreeDigest(t, g, s, dtc, dir, execute.DirTreeAction)
}

// TestExpandedDirTrees_SamePath checks phony edges sharing a target path with
// another node (via unclean manifest paths): they stay uncached and match flat.
func TestExpandedDirTrees_SamePath(t *testing.T) {
	setDirTreeThresholds(t, 1, 2)
	for _, tc := range []struct {
		name     string
		manifest string
	}{
		{
			name: "phony_in_group",
			manifest: `build ../../tc/s.h ph_b: phony ../../tc/x0.h ../../tc/x1.h
build grp: phony ../../tc/f0.h ../../tc/f1.h ../../tc/./s.h ../../tc/s.h
build out: r | grp ph_b
`,
		},
		{
			name: "phony_in_group_own_input",
			manifest: `build ../../tc/./s.h: phony ../../tc/x0.h ../../tc/x1.h
build grp: phony ../../tc/f0.h ../../tc/f1.h ../../tc/./s.h
build out: r ../../tc/s.h | grp
`,
		},
		{
			name: "phony_in_group_via_build_dir",
			manifest: `build ../Default/ph: phony ../../tc/x0.h ../../tc/x1.h
build grp: phony ../../tc/f0.h ../../tc/f1.h ../Default/ph
build out: r ph | grp
`,
		},
		{
			name: "phony_dir_in_group_own_input",
			manifest: `build ../../tc/./dir/: phony ../../tc/x0.h ../../tc/x1.h
build grp: phony ../../tc/f0.h ../../tc/f1.h ../../tc/./dir/
build out: r ../../tc/dir/ | grp
`,
		},
		{
			name: "leaf_later_phony",
			manifest: `build grp: phony ../../tc/f0.h ../../tc/f1.h
build ../../tc/./f0.h: phony ../../tc/y0.h ../../tc/y1.h
build out: r | grp ../../tc/./f0.h
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range []string{"tc/f0.h", "tc/f1.h", "tc/s.h", "tc/x0.h", "tc/x1.h", "tc/y0.h", "tc/y1.h", "tc/dir/z.h"} {
				dtWriteTestFile(t, dir, f, f)
			}
			g, state, _, _ := setupDirTreeTestGraph(t, dir, `rule r
  command = x
`+tc.manifest, nil)
			dtc := execute.NewDirTreeState("out/Default", false)
			s := newTestStepDef(t, g, state, "out")
			_, trees := s.ExpandedTriggerDirTrees(t.Context(), dtc)
			for _, tr := range trees {
				if tr.Name == "out/Default/grp" {
					t.Errorf("grp should not be cached when sharing target path")
				}
			}
			verifyStepDirTreeDigest(t, g, s, dtc, dir, execute.DirTreeKey)
		})
	}
}

// TestExpandedDirTrees_BudgetCap checks that direct entries and wrapper-only
// metadata are bounded by maxDirTreeOwnEntries, unusable phonies do not leak
// budget, and concurrent builds of the same phony near the cap neither
// double-charge nor clobber a valid cached tree.
func TestExpandedDirTrees_BudgetCap(t *testing.T) {
	setDirTreeThresholds(t, 1, 2)
	ctx := t.Context()
	dir := t.TempDir()
	for _, f := range []string{"tc/f0.h", "tc/f1.h", "tc/d/a.h", "tc/e/b.h", "src/a.cc"} {
		dtWriteTestFile(t, dir, f, f)
	}
	manifest := `rule r
  command = x
build grp: phony ../../tc/f0.h ../../tc/f1.h
build wrap: phony grp
build dirs: phony ../../tc/d/ ../../tc/e/
build out: r ../../src/a.cc | grp
build out_wrap: r ../../src/a.cc | wrap
build out_dirs: r ../../src/a.cc | dirs
`
	t.Run("bounded", func(t *testing.T) {
		g, state, _, _ := setupDirTreeTestGraph(t, dir, manifest, nil)
		g.globals.dirTreeEntries.Store(maxDirTreeOwnEntries - 1)
		dtc := execute.NewDirTreeState("out/Default", false)
		s := newTestStepDef(t, g, state, "out")
		if _, trees := s.ExpandedTriggerDirTrees(ctx, dtc); len(trees) != 0 {
			t.Errorf("trees=%v; want none when budget is full", trees)
		}
		if got := g.globals.dirTreeEntries.Load(); got != maxDirTreeOwnEntries-1 {
			t.Errorf("dirTreeEntries=%d; want %d", got, maxDirTreeOwnEntries-1)
		}
		verifyStepDirTreeDigest(t, g, s, dtc, dir, execute.DirTreeKey)
	})
	t.Run("wrapper_only_bounded", func(t *testing.T) {
		g, state, _, _ := setupDirTreeTestGraph(t, dir, manifest, nil)
		dtc := execute.NewDirTreeState("out/Default", false)
		// Warm grp first so wrap has ownCount == 0.
		sGrp := newTestStepDef(t, g, state, "out")
		if _, trees := sGrp.ExpandedTriggerDirTrees(ctx, dtc); len(trees) != 1 {
			t.Fatalf("grp trees=%v; want 1", trees)
		}
		// Fill budget completely: ownCount==0 wrapper must not be cached.
		g.globals.dirTreeEntries.Store(maxDirTreeOwnEntries)
		sWrap := newTestStepDef(t, g, state, "out_wrap")
		_, trees := sWrap.ExpandedTriggerDirTrees(ctx, dtc)
		if len(trees) != 1 || trees[0].Name != "out/Default/grp" {
			t.Errorf("trees=%v; want descent to cached grp when budget full", trees)
		}
		wNode, _ := state.LookupNodeByPath("wrap")
		wEdge, _ := wNode.InEdge()
		if dt := g.globals.phonyMemoEntry(wEdge).dirTree.Load(); dt != dirTreeUnusable {
			t.Errorf("wrap dirTree = %v; want dirTreeUnusable when budget full", dt)
		}
	})
	t.Run("rejected_no_budget", func(t *testing.T) {
		g, state, _, _ := setupDirTreeTestGraph(t, dir, manifest, nil)
		dtc := execute.NewDirTreeState("out/Default", false)
		s := newTestStepDef(t, g, state, "out_dirs")
		if _, trees := s.ExpandedTriggerDirTrees(ctx, dtc); len(trees) != 0 {
			t.Errorf("trees=%v; want none for trailing-slash dir leaves", trees)
		}
		if got := g.globals.dirTreeEntries.Load(); got != 0 {
			t.Errorf("dirTreeEntries=%d; want 0", got)
		}
	})
	t.Run("concurrent_budget_cap", func(t *testing.T) {
		var mb strings.Builder
		mb.WriteString(`rule r
  command = x
`)
		for i := range 16 {
			f0 := fmt.Sprintf("g%02d/a.h", i)
			f1 := fmt.Sprintf("g%02d/b.h", i)
			dtWriteTestFile(t, dir, f0, f0)
			dtWriteTestFile(t, dir, f1, f1)
			fmt.Fprintf(&mb, `build p%d: phony ../../%s ../../%s
build o%d: r ../../src/a.cc | p%d
`, i, f0, f1, i, i)
		}
		g, state, _, _ := setupDirTreeTestGraph(t, dir, mb.String(), nil)
		g.globals.dirTreeEntries.Store(maxDirTreeOwnEntries - 2)
		dtc := execute.NewDirTreeState("out/Default", false)
		defs := make([]*StepDef, 16)
		for i := range defs {
			defs[i] = newTestStepDef(t, g, state, fmt.Sprintf("o%d", i))
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range defs {
			wg.Go(func() {
				<-start
				defs[i].ExpandedTriggerDirTrees(ctx, dtc)
			})
		}
		close(start)
		wg.Wait()
		if got := g.globals.dirTreeEntries.Load(); got != maxDirTreeOwnEntries {
			t.Errorf("concurrent dirTreeEntries=%d; want %d", got, maxDirTreeOwnEntries)
		}
	})
	t.Run("same_phony_double_build_race_near_cap", func(t *testing.T) {
		g, state, _, _ := setupDirTreeTestGraph(t, dir, manifest, nil)
		grpNode, _ := state.LookupNodeByPath("grp")
		grpEdge, _ := grpNode.InEdge()
		for range 100 {
			e := g.globals.phonyMemoEntry(grpEdge)
			e.dirTree.Store(nil)
			g.globals.dirTreeEntries.Store(maxDirTreeOwnEntries - 2)
			dtc := execute.NewDirTreeState("out/Default", false)
			var wg sync.WaitGroup
			start := make(chan struct{})
			for range 16 {
				wg.Go(func() {
					<-start
					g.globals.getOrBuildPhonyDirTree(ctx, dtc, e, nil)
				})
			}
			close(start)
			wg.Wait()
			dt := e.dirTree.Load()
			if !dt.usableFor("out/Default") {
				t.Fatalf("valid phony clobbered with %v near budget cap", dt)
			}
			if st := dtc.Stats(); st.CachedTrees != 1 {
				t.Fatalf("CachedTrees=%d; want 1 (no double build)", st.CachedTrees)
			}
		}
	})
}

func TestExpandedDirTrees_DiamondLeafCount(t *testing.T) {
	setDirTreeThresholds(t, 1, 2)
	dir := t.TempDir()
	for _, f := range []string{"tc/a.h", "tc/b.h", "tc/c.h", "src/a.cc"} {
		dtWriteTestFile(t, dir, f, f)
	}
	var mb strings.Builder
	mb.WriteString(`rule cc
  command = clang -c $in -o $out
build p0: phony ../../tc/a.h ../../tc/b.h ../../tc/c.h
`)
	const depth = 30
	for i := 1; i <= depth; i++ {
		fmt.Fprintf(&mb, "build p%d: phony p%d p%d\n", i, i-1, i-1)
	}
	fmt.Fprintf(&mb, "build obj/a.o: cc ../../src/a.cc | p%d\n", depth)
	g, state, _, _ := setupDirTreeTestGraph(t, dir, mb.String(), nil)
	dtc := execute.NewDirTreeState("out/Default", false)
	s := newTestStepDef(t, g, state, "obj/a.o")
	_, trees := s.ExpandedDirTrees(t.Context(), dtc)
	if len(trees) != 1 {
		t.Fatalf("trees=%d; want 1", len(trees))
	}
	if got := trees[0].Node.LeafCount(); got != 3 {
		t.Errorf("diamond LeafCount()=%d; want 3", got)
	}
}

func TestGetOrBuildPhonyDirTree_CycleDoesNotDeadlock(t *testing.T) {
	setDirTreeThresholds(t, 1, 2)
	dir := t.TempDir()
	for _, f := range []string{"tc/a.h", "tc/b.h"} {
		dtWriteTestFile(t, dir, f, f)
	}
	manifest := `build p1: phony p2 ../../tc/a.h ../../tc/b.h
build p2: phony p1
`
	g, state, _, _ := setupDirTreeTestGraph(t, dir, manifest, nil)
	dtc := execute.NewDirTreeState("out/Default", false)
	p1Node, _ := state.LookupNodeByPath("p1")
	p1Edge, _ := p1Node.InEdge()
	dt := g.globals.getOrBuildPhonyDirTree(t.Context(), dtc, g.globals.phonyMemoEntry(p1Edge), nil)
	if dt != dirTreeUnusable {
		t.Fatalf("cyclic phony returned %v; want dirTreeUnusable", dt)
	}
}

func TestExpandedDirTrees_ExcludeInputPatterns(t *testing.T) {
	setDirTreeThresholds(t, 1, 2)

	dir := t.TempDir()
	for _, f := range []string{
		"tc/a.h", "tc/b.h", "tc/c.h",
		"src/keep.h", "src/drop.stamp", "src/skip/x.h", "src/a.cc",
	} {
		dtWriteTestFile(t, dir, f, "data:"+f)
	}
	manifest := `rule cc
  command = clang -c $in -o $out
rule ccdbg
  command = clang -d $in -o $out
rule ccy
  command = clang -y $in -o $out
build tc: phony ../../tc/a.h ../../tc/b.h ../../tc/c.h
build mixed: phony tc ../../src/keep.h ../../src/drop.stamp ../../src/skip/x.h
build obj/a.o: cc ../../src/a.cc | mixed
build obj/a2.o: cc ../../src/a.cc | mixed
build obj/dbg.o: ccdbg ../../src/a.cc | mixed
build obj/nomatch.o: ccy ../../src/a.cc | mixed
`
	if runtime.GOOS != "windows" {
		manifest += `build colh: phony ../../col/a.h ../../col/b$:c.h
build obj/col.o: cc ../../src/a.cc | colh tc
`
		dtWriteTestFile(t, dir, "col/a.h", "col/a.h")
		dtWriteTestFile(t, dir, "col/b:c.h", "col/b:c.h")
	}
	sc := &StepConfig{
		Rules: []*StepRule{
			{Name: "cc", ActionName: "^cc$", ExcludeInputPatterns: []string{"*.stamp", "src/skip/*"}},
			{Name: "ccdbg", ActionName: "^ccdbg$", Debug: true},
			{Name: "ccy", ActionName: "^ccy$", ExcludeInputPatterns: []string{"*.txt", "tc/none/*"}},
		},
	}
	g, state, _, _ := setupDirTreeTestGraph(t, dir, manifest, sc)
	dtc := execute.NewDirTreeState("out/Default", false)

	for _, out := range []string{"obj/a.o", "obj/a2.o"} {
		s := newTestStepDef(t, g, state, out)
		own, trees := s.ExpandedDirTrees(t.Context(), dtc)
		if len(trees) != 1 || trees[0].Name != "out/Default/tc" {
			t.Fatalf("%s: trees=%v; want single non-excluded tc tree", out, trees)
		}
		if slices.Contains(own, "src/drop.stamp") || slices.Contains(own, "src/skip/x.h") {
			t.Fatalf("%s: excluded files leaked into own: %q", out, own)
		}
		verifyStepDirTreeDigest(t, g, s, dtc, dir, execute.DirTreeAction)
		verifyStepDirTreeDigest(t, g, s, dtc, dir, execute.DirTreeKey)
	}
	// Debug rule bypasses DirTrees.
	if _, trees := newTestStepDef(t, g, state, "obj/dbg.o").ExpandedDirTrees(t.Context(), dtc); len(trees) != 0 {
		t.Errorf("debug rule returned %d trees; want 0", len(trees))
	}
	// Non-matching exclude pattern still uses mixed directly.
	sNoMatch := newTestStepDef(t, g, state, "obj/nomatch.o")
	if _, trees := sNoMatch.ExpandedDirTrees(t.Context(), dtc); len(trees) != 1 || trees[0].Name != "out/Default/mixed" {
		t.Errorf("nomatch trees=%v; want single mixed tree", trees)
	}
	if !verifyStepDirTreeDigest(t, g, sNoMatch, dtc, dir, execute.DirTreeAction) {
		t.Errorf("nomatch rule did not use DirTree")
	}
	if runtime.GOOS != "windows" {
		verifyStepDirTreeDigest(t, g, newTestStepDef(t, g, state, "obj/col.o"), dtc, dir, execute.DirTreeAction)
	}
}

func TestExpandedDirTrees_InputDepsEdgeRulesAndRuleInputs(t *testing.T) {
	setDirTreeThresholds(t, 1, 2)

	dir := t.TempDir()
	for _, f := range []string{
		"tc/clang", "tc/a.h", "tc/b.h",
		"extra/dep1.h", "extra/dep2.h",
		"sub/x.h", "sub/y.h",
		"src/a.cc", "src/b.cc", "src/stamp_src.h",
		"out/Default/subp",
		"out/Default/empty_exists",
		"out/Default/gen/foo.stamp",
	} {
		dtWriteTestFile(t, dir, f, "v:"+f)
	}
	manifest := `rule cc
  command = clang -c $in -o $out
rule stamp
  command = touch $out
build empty_exists: phony
build empty_missing: phony
build tc: phony ../../tc/clang ../../tc/a.h ../../tc/b.h
build subp: phony ../../sub/x.h ../../sub/y.h
build gen/foo.stamp: stamp ../../src/stamp_src.h subp
build wrap: phony tc subp empty_exists empty_missing gen/foo.stamp
build obj/a.o: cc ../../src/a.cc | wrap
build obj/b.o: cc ../../src/b.cc | wrap
`
	sc := &StepConfig{
		InputDeps: map[string][]string{"tc/clang": {"extra/dep1.h", "extra/dep2.h"}},
		Rules: []*StepRule{
			{Name: "stamp", ActionName: "stamp", Replace: true},
			{Name: "cc-shadow", ActionOuts: []string{"./obj/b.o"}, Inputs: []string{"./subp"}},
			{Name: "cc", ActionName: "cc"},
		},
	}
	g, state, _, _ := setupDirTreeTestGraph(t, dir, manifest, sc)
	newTestStepDef(t, g, state, "gen/foo.stamp")
	dtc := execute.NewDirTreeState("out/Default", false)

	sa := newTestStepDef(t, g, state, "obj/a.o")
	if !verifyStepDirTreeDigest(t, g, sa, dtc, dir, execute.DirTreeAction) || !verifyStepDirTreeDigest(t, g, sa, dtc, dir, execute.DirTreeKey) {
		t.Fatalf("expected DirTree hits on obj/a.o")
	}
	ownA, _ := sa.ExpandedDirTrees(t.Context(), dtc)
	for _, want := range []path.Path{"extra/dep1.h", "extra/dep2.h", "src/stamp_src.h", "out/Default/empty_exists"} {
		if !slices.Contains(ownA, want) {
			t.Errorf("obj/a.o own = %q; missing %s", ownA, want)
		}
	}
	// Replace rule on gen/foo.stamp depends on subp (whose path exists on disk),
	// which tryUse marked seen via dt.subTargets so Replace must not add it.
	for _, unwanted := range []path.Path{"out/Default/gen/foo.stamp", "out/Default/subp"} {
		if slices.Contains(ownA, unwanted) {
			t.Errorf("obj/a.o own unexpectedly contains %s: %q", unwanted, ownA)
		}
	}

	sb := newTestStepDef(t, g, state, "obj/b.o")
	if !verifyStepDirTreeDigest(t, g, sb, dtc, dir, execute.DirTreeAction) || !verifyStepDirTreeDigest(t, g, sb, dtc, dir, execute.DirTreeKey) {
		t.Fatalf("expected DirTree hits on obj/b.o")
	}
}

// TestExpandedDirTrees_NestedWrappersAndShadowed checks cc_dedup_implicits
// wrappers, nested overlap with direct phonies, shadowed sub-phonies with
// rule.Inputs and multi-output phonies, multi-output empty phonies, and
// identical wrappers sharing child DirNodes without double-counting source leaves.
func TestExpandedDirTrees_NestedWrappersAndShadowed(t *testing.T) {
	setDirTreeThresholds(t, 1, 2)
	dir := t.TempDir()
	for _, f := range []string{
		"src/a.in", "src/b.in", "src/a.cc", "src/b.cc", "src/c.cc", "src/x.h",
		"tc/bin/clang", "tc/lib/x.so", "tc/include/c++/v1/vector", "tc/include/c++/v1/extra.h",
		"hd/h1.h", "hd/h2.h", "hd/h3.h", "hd/h4.h",
		"tc/a1.h", "tc/a2.h", "tc/p.h", "tc/b.h", "tc/m1.h", "tc/m2.h", "tc/m3.h", "tc/m4.h",
		"out/Default/gen/a.h", "out/Default/gen/b.h",
		"out/Default/e2", "out/Default/e3", "out/Default/f1", "out/Default/g1", "out/Default/g2",
	} {
		dtWriteTestFile(t, dir, f, f)
	}
	manifest := `rule cc
  command = clang -c $in -o $out
rule ccx
  command = clang -x $in -o $out
rule ccin
  command = clang -i $in -o $out
rule ccin2
  command = clang -j $in -o $out
rule gen
  command = gen $out
build gen/a.h: gen ../../src/a.in
build gen/b.h: gen ../../src/b.in
build tc: phony ../../tc/bin/clang ../../tc/lib/x.so ../../tc/include/c++/v1/vector
build libcxx_extra: phony ../../tc/include/c++/v1/vector ../../tc/include/c++/v1/extra.h
build cc_dedup_1: phony tc libcxx_extra || gen/a.h
build cc_dedup_2: phony tc libcxx_extra || gen/b.h
build wrap_1: phony gen/a.h cc_dedup_1
build wrap_2: phony gen/b.h cc_dedup_2
build S: phony ../../tc/a1.h ../../tc/a2.h
build P: phony S ../../tc/p.h
build G1: phony P ../../tc/b.h
build G2: phony ../../hd/h1.h ../../hd/h2.h ../../hd/h3.h ../../hd/h4.h
build W: phony gen/a.h G1 S G2
build s1 s2: phony ../../tc/m1.h ../../tc/m2.h
build G3: phony s1 ../../tc/m3.h ../../tc/m4.h
build W3: phony gen/a.h G3 s2
build e1 e2: phony
build e3: phony
build f1 f2: phony
build g1 g2: phony
build P2: phony g1
build WE1: phony tc e1 e2
build WE2: phony tc e3
build WE3: phony tc f2
build WE4: phony tc P2 g2
build obj/w1.o: cc ../../src/a.cc | wrap_1
build obj/w2.o: cc ../../src/b.cc | wrap_2
build obj/both.o: cc ../../src/a.cc | cc_dedup_1 cc_dedup_2
build obj/direct_nested.o: cc ../../src/a.cc | tc wrap_1
build obj/shadow_ex.o: ccx ../../src/c.cc | W P
build obj/shadow_rule.o: ccin ../../src/c.cc | W
build obj/shadow_multi.o: ccin2 ../../src/c.cc | W3
build obj/me1.o: cc ../../src/c.cc | WE1 e1
build obj/me2.o: cc ../../src/c.cc | WE2
build obj/me2_direct.o: cc ../../src/c.cc | WE2 e3
build obj/me3.o: cc ../../src/c.cc | WE3 f2
build obj/me4.o: cc ../../src/c.cc | WE4 P2
`
	sc := &StepConfig{
		Rules: []*StepRule{
			{Name: "cc", ActionName: "^cc$"},
			{Name: "ccx", ActionName: "^ccx$", ExcludeInputPatterns: []string{"*p.h"}},
			{Name: "ccin", ActionName: "^ccin$", Inputs: []string{"out/Default/P"}},
			{Name: "ccin2", ActionName: "^ccin2$", Inputs: []string{"out/Default/s1"}},
		},
	}
	g, state, _, _ := setupDirTreeTestGraph(t, dir, manifest, sc)
	dtc := execute.NewDirTreeState("out/Default", false)

	// Identical wrappers (cc_dedup_1, cc_dedup_2, wrap_1, wrap_2) share child
	// DirNodes with 0 additional direct source entries counted.
	verifyStepDirTreeDigest(t, g, newTestStepDef(t, g, state, "obj/w1.o"), dtc, dir, execute.DirTreeKey)
	cachedAfterW1 := dtc.Stats().CachedEntries
	verifyStepDirTreeDigest(t, g, newTestStepDef(t, g, state, "obj/w2.o"), dtc, dir, execute.DirTreeKey)
	if got := dtc.Stats().CachedEntries; got != cachedAfterW1 {
		t.Errorf("CachedEntries grew from %d to %d on identical wrapper wrap_2", cachedAfterW1, got)
	}

	for _, out := range []string{
		"obj/w1.o", "obj/w2.o", "obj/both.o", "obj/direct_nested.o",
		"obj/shadow_ex.o", "obj/shadow_rule.o", "obj/shadow_multi.o",
		"obj/me1.o", "obj/me2.o", "obj/me2_direct.o", "obj/me3.o", "obj/me4.o",
	} {
		t.Run(out, func(t *testing.T) {
			s := newTestStepDef(t, g, state, out)
			verifyStepDirTreeDigest(t, g, s, dtc, dir, execute.DirTreeKey)
			verifyStepDirTreeDigest(t, g, s, dtc, dir, execute.DirTreeAction)
		})
	}
}

type hookCancelCtx struct {
	context.Context
	onErr  func()
	onDone func()
}

func (c *hookCancelCtx) Err() error {
	if c.onErr != nil {
		c.onErr()
	}
	return c.Context.Err()
}

func (c *hookCancelCtx) Done() <-chan struct{} {
	if c.onDone != nil {
		c.onDone()
	}
	return c.Context.Done()
}

func TestExpandedDirTrees_CanceledContextDoesNotPoisonCache(t *testing.T) {
	setDirTreeThresholds(t, 1, 2)
	dir := t.TempDir()
	for _, f := range []string{"tc/a.h", "tc/b.h", "tc/c.h", "src/a.cc"} {
		dtWriteTestFile(t, dir, f, f)
	}
	manifest := `rule cc
  command = clang -c $in -o $out
build tc: phony ../../tc/a.h ../../tc/b.h ../../tc/c.h
build obj/a.o: cc ../../src/a.cc | tc
`
	for _, tc := range []struct {
		name      string
		afterCall int32 // fire on Nth ctx.Err() after dirTreeFlight is installed
	}{
		{name: "in_build_loop_and_waiter_cancel", afterCall: 1},
		{name: "in_hashfs_entries_and_waiter_cancel", afterCall: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			g, state, _, _ := setupDirTreeTestGraph(t, dir, manifest, nil)
			dtc := execute.NewDirTreeState("out/Default", false)
			s := newTestStepDef(t, g, state, "obj/a.o")

			tcNode, ok := state.LookupNodeByPath("tc")
			if !ok {
				t.Fatal("tc node not found")
			}
			tcEdge, ok := tcNode.InEdge()
			if !ok {
				t.Fatal("tc in-edge not found")
			}
			tcEntry := g.globals.phonyMemoEntry(tcEdge)

			cctx, cancel := context.WithCancel(ctx)
			entered := make(chan struct{})
			release := make(chan struct{})
			var calls atomic.Int32
			hctx := &hookCancelCtx{
				Context: cctx,
				onErr: func() {
					if tcEntry.dirTreeFlight.Load() == nil {
						return
					}
					if calls.Add(1) == tc.afterCall {
						close(entered)
						<-release
						cancel()
					}
				},
			}

			builderDone := make(chan int, 1)
			go func() {
				_, trees := s.ExpandedTriggerDirTrees(hctx, dtc)
				builderDone <- len(trees)
			}()
			<-entered

			// Second goroutine blocks on dirTreeFlight, then cancels independently.
			wctx, wcancel := context.WithCancel(ctx)
			waiterEntered := make(chan struct{})
			var waiterOnce sync.Once
			whctx := &hookCancelCtx{
				Context: wctx,
				onDone: func() {
					waiterOnce.Do(func() { close(waiterEntered) })
				},
			}
			waiterDone := make(chan int, 1)
			go func() {
				_, trees := s.ExpandedTriggerDirTrees(whctx, dtc)
				waiterDone <- len(trees)
			}()
			<-waiterEntered
			wcancel()
			if n := <-waiterDone; n != 0 {
				t.Errorf("canceled waiter returned %d trees; want 0", n)
			}
			close(release)
			if n := <-builderDone; n != 0 {
				t.Errorf("canceled builder returned %d trees; want 0", n)
			}
			if dt := tcEntry.dirTree.Load(); dt != nil {
				t.Fatalf("mid-build cancel poisoned phonyDirTree cache: %v", dt)
			}
			if !verifyStepDirTreeDigest(t, g, s, dtc, dir, execute.DirTreeKey) {
				t.Fatalf("expected live context after cancel to build and hit DirTree")
			}
		})
	}
}

func TestExpandedDirTrees_ConcurrentRace(t *testing.T) {
	setDirTreeThresholds(t, 2, 2)

	dir := t.TempDir()
	for _, f := range []string{
		"tc/a.h", "tc/b.h", "tc/c.h",
		"sys/x.h", "sys/y.h", "sys/z.h",
		"src/a.cc", "src/g.in", "out/Default/gen/g.h",
	} {
		dtWriteTestFile(t, dir, f, f)
	}
	manifest := `rule cc
  command = clang -c $in -o $out
rule gen
  command = gen $out
build gen/g.h: gen ../../src/g.in
build tc: phony ../../tc/a.h ../../tc/b.h ../../tc/c.h
build sys: phony ../../sys/x.h ../../sys/y.h ../../sys/z.h
build diamond: phony tc sys gen/g.h
build obj/a.o: cc ../../src/a.cc | diamond tc
`
	g, state, _, _ := setupDirTreeTestGraph(t, dir, manifest, nil)
	dtc := execute.NewDirTreeState("out/Default", false)
	s := newTestStepDef(t, g, state, "obj/a.o")

	ctx := t.Context()
	modes := []execute.DirTreeMode{execute.DirTreeKey, execute.DirTreeAction}
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for i := range 32 {
		wg.Go(func() {
			if _, err := checkStepDirTreeDigest(ctx, g, s, dtc, dir, i%3 == 0, modes[i%2]); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if st := dtc.Stats(); st.CachedTrees == 0 {
		t.Fatalf("expected cached trees > 0, got %+v", st)
	}
}

func TestDirTreePhonyDAGProperty(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses symlinks")
	}
	setDirTreeThresholds(t, 2, 3)

	seeds := 40
	if env := os.Getenv("DIRTREE_DAG_SEEDS"); env != "" {
		n, err := strconv.Atoi(env)
		if err != nil || n <= 0 {
			t.Fatalf("invalid DIRTREE_DAG_SEEDS=%q", env)
		}
		seeds = n
	}

	ctx := t.Context()
	var nextSeed atomic.Int64
	var totalSteps, keyHits, actionHits atomic.Int64
	var mu sync.Mutex
	var firstErr error
	var stop atomic.Bool

	workers := min(runtime.GOMAXPROCS(0), 8, seeds)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for !stop.Load() {
				seed := nextSeed.Add(1)
				if int(seed) > seeds {
					return
				}
				steps, kh, ah, err := runDirTreeDAGPropertySeed(ctx, uint64(seed))
				totalSteps.Add(int64(steps))
				keyHits.Add(int64(kh))
				actionHits.Add(int64(ah))
				if err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					stop.Store(true)
					return
				}
			}
		})
	}
	wg.Wait()
	if firstErr != nil {
		t.Fatal(firstErr)
	}

	ts, kh, ah := totalSteps.Load(), keyHits.Load(), actionHits.Load()
	t.Logf("dirtree DAG property: %d seeds, %d steps, keyHits=%d, actionHits=%d", seeds, ts, kh, ah)
	if kh < ts/4 || ah < ts/4 {
		t.Fatalf("low DirTree hit rate (steps=%d keyHits=%d actionHits=%d)", ts, kh, ah)
	}
}

func runDirTreeDAGPropertySeed(ctx context.Context, seed uint64) (steps, keyHits, actionHits int, retErr error) {
	rng := rand.New(rand.NewPCG(seed, seed^0x517cc1b727220a95))
	dir, err := os.MkdirTemp("", fmt.Sprintf("dirtree-dag-%d-*", seed))
	if err != nil {
		return 0, 0, 0, fmt.Errorf("seed %d mkdirtemp: %w", seed, err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	srcDirs := []string{"tc/bin", "tc/lib", "tc/lib/sub", "hdrs", "hdrs/sub", "src"}
	var srcPaths []string
	for i := range 18 {
		d := srcDirs[rng.IntN(len(srcDirs))]
		rel := fmt.Sprintf("%s/f%d.h", d, i)
		if i%6 == 0 {
			rel = fmt.Sprintf("%s/f%d.stamp", d, i)
		}
		if rng.IntN(8) != 0 {
			if err := dtWriteFile(dir, rel, fmt.Sprintf("seed=%d:%s", seed, rel)); err != nil {
				return 0, 0, 0, err
			}
		}
		srcPaths = append(srcPaths, "../../"+rel)
	}
	if rng.IntN(2) == 0 {
		if err := dtWriteFile(dir, "tc/lib/real.h", fmt.Sprintf("real-%d", seed)); err != nil {
			return 0, 0, 0, err
		}
		_ = os.Symlink("real.h", filepath.Join(dir, "tc/lib/link.h"))
		srcPaths = append(srcPaths, "../../tc/lib/link.h", "../../tc/lib/real.h")
	}
	if rng.IntN(3) == 0 {
		if err := dtWriteFile(dir, "tc/real_inc/a.h", fmt.Sprintf("inc-%d", seed)); err != nil {
			return 0, 0, 0, err
		}
		if err := os.MkdirAll(filepath.Join(dir, "tc"), 0755); err == nil {
			_ = os.Symlink("real_inc", filepath.Join(dir, "tc/inc_link"))
		}
		srcPaths = append(srcPaths, "../../tc/inc_link", "../../tc/inc_link/a.h")
	}

	for _, f := range []struct{ rel, body string }{
		{"src/gen_in.txt", "gen-in"},
		{"out/Default/gen/g0.h", fmt.Sprintf("gen0-%d", seed)},
		{"out/Default/gen/rep.stamp", fmt.Sprintf("rep-%d", seed)},
		{"out/Default/gen/acc.out", fmt.Sprintf("acc-%d", seed)},
		{"out/Default/gen/acc2.out", fmt.Sprintf("acc2-%d", seed)},
		{"out/Default/untracked.h", fmt.Sprintf("untracked-%d", seed)},
		{"src/gen_src.h", fmt.Sprintf("gensrc-%d", seed)},
		{"out/Default/empty_ok", "empty-ok"},
		{"extra/dep.h", fmt.Sprintf("dep-%d", seed)},
	} {
		if err := dtWriteFile(dir, f.rel, f.body); err != nil {
			return 0, 0, 0, err
		}
	}

	var mb strings.Builder
	mb.WriteString(`rule cc0
  command = clang -0 -c $in -o $out
rule cc1
  command = clang -1 -c $in -o $out
rule cc2
  command = clang -2 -c $in -o $out
rule cc3
  command = clang -3 -c $in -o $out
rule gen
  command = gen $out
rule rep
  command = rep $out
rule acc
  command = acc $out
build gen/g0.h: gen ../../src/gen_in.txt
build gen/rep.stamp: rep ../../src/gen_in.txt
build gen/acc.out gen/acc2.out: acc ../../src/gen_in.txt
build ../../src/gen_src.h: gen ../../src/gen_in.txt
build empty_ok: phony
build empty_miss: phony
`)
	genPaths := []string{"gen/g0.h", "../../src/gen_src.h", "gen/rep.stamp", "gen/acc.out", "untracked.h"}
	emptyPaths := []string{"empty_ok", "empty_miss"}

	const numPhonies = 6
	var phonyTargets []string
	for i := range numPhonies {
		var deps []string
		for range 2 + rng.IntN(6) {
			deps = append(deps, srcPaths[rng.IntN(len(srcPaths))])
		}
		if i > 0 {
			for range rng.IntN(min(3, i+1)) {
				deps = append(deps, phonyTargets[rng.IntN(len(phonyTargets))])
			}
		}
		if rng.IntN(3) == 0 {
			deps = append(deps, genPaths[rng.IntN(len(genPaths))])
		}
		if rng.IntN(3) == 0 {
			deps = append(deps, emptyPaths[rng.IntN(len(emptyPaths))])
		}
		// Include occasional unclean manifest alias to exercise sharesTargetPath.
		if i == numPhonies-1 && rng.IntN(4) == 0 {
			deps = append(deps, "../../tc/./bin/f0.h")
		}
		outs := fmt.Sprintf("p%d", i)
		phonyTargets = append(phonyTargets, outs)
		if rng.IntN(4) == 0 {
			alias := fmt.Sprintf("p%d_alt", i)
			outs += " " + alias
			phonyTargets = append(phonyTargets, alias)
		}
		fmt.Fprintf(&mb, "build %s: phony %s\n", outs, strings.Join(deps, " "))
	}

	const numSteps = 10
	rules := []string{"cc0", "cc1", "cc2", "cc3"}
	for i := range numSteps {
		src := fmt.Sprintf("src/step%d.cc", i)
		if err := dtWriteFile(dir, src, fmt.Sprintf("cc-%d-%d", seed, i)); err != nil {
			return 0, 0, 0, err
		}
		trig := []string{"../../" + src}
		var oo []string
		for range 1 + rng.IntN(3) {
			p := phonyTargets[rng.IntN(len(phonyTargets))]
			if rng.IntN(3) == 0 {
				oo = append(oo, p)
			} else {
				trig = append(trig, p)
			}
		}
		if rng.IntN(2) == 0 {
			trig = append(trig, srcPaths[rng.IntN(len(srcPaths))])
		}
		if rng.IntN(3) == 0 {
			trig = append(trig, genPaths[rng.IntN(len(genPaths))])
		}
		// Direct empty phony on steps (implicit or order-only, before or after wrappers).
		if rng.IntN(3) == 0 {
			ep := emptyPaths[rng.IntN(len(emptyPaths))]
			if rng.IntN(2) == 0 {
				trig = append(trig, ep)
			} else {
				oo = append(oo, ep)
			}
		}
		rule := rules[i%len(rules)]
		fmt.Fprintf(&mb, "build obj/s%d.o: %s %s", i, rule, strings.Join(trig, " "))
		if len(oo) > 0 {
			fmt.Fprintf(&mb, " || %s", strings.Join(oo, " "))
		}
		mb.WriteByte('\n')
	}

	sc := &StepConfig{
		InputDeps: map[string][]string{
			strings.TrimPrefix(srcPaths[0], "../../"): {"extra/dep.h"},
			"./empty_ok": {"extra/dep.h"},
		},
		Rules: []*StepRule{
			{Name: "rep", ActionName: "^rep$", Replace: true},
			{Name: "acc", ActionName: "^acc$", Accumulate: true},
			{Name: "cc0", ActionName: "^cc0$"},
			{Name: "cc1", ActionName: "^cc1$", ExcludeInputPatterns: []string{"*.stamp"}},
			{Name: "cc2", ActionName: "^cc2$", Inputs: []string{"./p0"}},
			{Name: "cc3", ActionName: "^cc3$", ExcludeInputPatterns: []string{"hdrs/*"}, Inputs: []string{"./p1"}},
		},
	}

	g, state, hfs, closeFS, err := setupDirTreeTestGraphErr(ctx, dir, mb.String(), sc)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("seed %d setup: %w", seed, err)
	}
	defer closeFS()
	for _, target := range []string{"gen/rep.stamp", "gen/acc.out"} {
		if _, err := lookupStepDef(ctx, g, state, target); err != nil {
			return 0, 0, 0, fmt.Errorf("seed %d %s: %w", seed, target, err)
		}
	}
	dtc := execute.NewDirTreeState(dtTestBuildDir, false)

	stepDefs := make([]*StepDef, numSteps)
	for i := range numSteps {
		s, err := lookupStepDef(ctx, g, state, fmt.Sprintf("obj/s%d.o", i))
		if err != nil {
			return steps, keyHits, actionHits, fmt.Errorf("seed %d: %w", seed, err)
		}
		stepDefs[i] = s
		canon := rng.IntN(2) == 0
		if hit, err := checkStepDirTreeDigest(ctx, g, s, dtc, dir, canon, execute.DirTreeKey); err != nil {
			return steps, keyHits, actionHits, fmt.Errorf("seed %d: %w", seed, err)
		} else if hit {
			keyHits++
		}
		if hit, err := checkStepDirTreeDigest(ctx, g, s, dtc, dir, canon, execute.DirTreeAction); err != nil {
			return steps, keyHits, actionHits, fmt.Errorf("seed %d: %w", seed, err)
		} else if hit {
			actionHits++
		}
		steps++
	}

	// Mutate generated and build-dir files and re-verify every step.
	for _, f := range []struct{ rel, body string }{
		{"out/Default/gen/g0.h", fmt.Sprintf("gen0-mut-%d", seed)},
		{"out/Default/untracked.h", fmt.Sprintf("untracked-mut-%d", seed)},
		{"src/gen_src.h", fmt.Sprintf("gensrc-mut-%d", seed)},
	} {
		if err := dtWriteFile(dir, f.rel, f.body); err != nil {
			return steps, keyHits, actionHits, err
		}
	}
	hfs.Forget(ctx, dir, []path.Path{"out/Default/gen/g0.h", "out/Default/untracked.h", "src/gen_src.h"})
	for _, s := range stepDefs {
		if _, err := checkStepDirTreeDigest(ctx, g, s, dtc, dir, false, execute.DirTreeAction); err != nil {
			return steps, keyHits, actionHits, fmt.Errorf("seed %d post-mutation: %w", seed, err)
		}
	}
	return steps, keyHits, actionHits, nil
}

func BenchmarkExpandedDirTrees(b *testing.B) {
	dir := b.TempDir()
	var m strings.Builder
	m.WriteString(`rule abi
  command = header-abi-dumper $in -o $out
rule gen
  command = gen $out
build hdrs: phony`)
	for i := range 1218 {
		f := fmt.Sprintf("prebuilts/clang-tools/linux-x86/clang-headers/d%d/h%d.h", i%30, i)
		dtWriteTestFile(b, dir, f, f)
		m.WriteString(" ../../" + f)
	}
	m.WriteString(`
build tc: phony`)
	for i := range 8000 {
		f := fmt.Sprintf("prebuilts/clang/host/linux-x86/clang-r1/lib/clang/21/include/d%d/e%d/h%d.h", i%40, i%7, i)
		dtWriteTestFile(b, dir, f, f)
		m.WriteString(" ../../" + f)
	}
	m.WriteString(`
build cc_dedup_1: phony tc`)
	for i := range 20 {
		fmt.Fprintf(&m, " gen/g%d.h", i)
	}
	m.WriteByte('\n')
	for i := range 20 {
		fmt.Fprintf(&m, `build gen/g%d.h: gen ../../src/g.in
`, i)
		dtWriteTestFile(b, dir, fmt.Sprintf("out/Default/gen/g%d.h", i), "gen")
	}
	for _, f := range []string{"src/a.cpp", "src/g.in", "prebuilts/clang-tools/linux-x86/bin/header-abi-dumper"} {
		dtWriteTestFile(b, dir, f, f)
	}
	m.WriteString(`build obj/a.sdump: abi ../../src/a.cpp | hdrs tc ../../prebuilts/clang-tools/linux-x86/bin/header-abi-dumper
build obj/w.o: abi ../../src/a.cpp | cc_dedup_1
`)

	g, state, _, _ := setupDirTreeTestGraph(b, dir, m.String(), &StepConfig{Rules: []*StepRule{{Name: "abi", ActionName: "^abi$"}}})
	ctx := b.Context()
	dtc := execute.NewDirTreeState(dtTestBuildDir, false)
	sAbi := newTestStepDef(b, g, state, "obj/a.sdump")
	sWrap := newTestStepDef(b, g, state, "obj/w.o")
	// Warm phonyDirTree caches (uses >= 2).
	for range 2 {
		sAbi.ExpandedDirTrees(ctx, dtc)
		sWrap.ExpandedTriggerDirTrees(ctx, dtc)
	}

	b.Run("action_flat", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = sAbi.ExpandedInputs(ctx)
		}
	})
	b.Run("action_dirtree", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, trees := sAbi.ExpandedDirTrees(ctx, dtc)
			if len(trees) != 2 {
				b.Fatalf("trees %v", trees)
			}
		}
	})
	b.Run("trigger_wrapper_flat", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = sWrap.ExpandedTriggerInputs(ctx)
		}
	})
	b.Run("trigger_wrapper_dirtree", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, trees := sWrap.ExpandedTriggerDirTrees(ctx, dtc)
			if len(trees) != 1 {
				b.Fatalf("trees %v", trees)
			}
		}
	})
}

func BenchmarkDirOutputsCacheableLeaf(b *testing.B) {
	const numLeaves = 1000
	for _, numDirOuts := range []int{0, 100, 1000, 5000} {
		b.Run(fmt.Sprintf("dirs_%d", numDirOuts), func(b *testing.B) {
			dir := b.TempDir()
			var m strings.Builder
			m.WriteString(`rule gen
  command = gen $out
`)
			dtWriteTestFile(b, dir, "src/in.txt", "in")
			for i := range numDirOuts {
				fmt.Fprintf(&m, "build soong/.intermediates/pkg%d/mod%d/android_common/out_dir/: gen ../../src/in.txt\n", i%50, i)
			}
			// Include one directory output outside excludeDir so shared-prefix
			// source paths exercise the index as well.
			if numDirOuts > 0 {
				m.WriteString("build ../../vendor/gen/dir_out/: gen ../../src/in.txt\n")
			}
			m.WriteString("build tc: phony")
			leafRel := make([]string, numLeaves)
			for i := range numLeaves {
				f := fmt.Sprintf("prebuilts/clang/host/linux-x86/clang-r1/lib/clang/21/include/d%d/h%d.h", i%20, i)
				dtWriteTestFile(b, dir, f, "h")
				leafRel[i] = "../../" + f
				m.WriteString(" " + leafRel[i])
			}
			m.WriteByte('\n')
			// Also include a sibling under vendor/gen and a member under vendor/gen/dir_out.
			dtWriteTestFile(b, dir, "vendor/gen/sibling/a.h", "h")
			dtWriteTestFile(b, dir, "vendor/gen/dir_out/m.h", "h")
			m.WriteString("build extra: phony ../../vendor/gen/sibling/a.h ../../vendor/gen/dir_out/m.h\n")

			g, state, _, _ := setupDirTreeTestGraph(b, dir, m.String(), nil)
			// Warm sharesTargetPath and dir-output index.
			_ = g.globals.sharesTargetPath("prebuilts/x")
			nodes := make([]*ninjautil.Node, numLeaves)
			paths := make([]path.Path, numLeaves)
			for i, rel := range leafRel {
				n, ok := state.LookupNodeByPath(rel)
				if !ok {
					b.Fatalf("missing node %s", rel)
				}
				nodes[i] = n
				paths[i] = g.globals.targetPath(n)
			}
			_ = g.globals.isCacheableSourceLeaf(nodes[0], paths[0], dtTestBuildDir)
			sibNode, _ := state.LookupNodeByPath("../../vendor/gen/sibling/a.h")
			sibPath := g.globals.targetPath(sibNode)

			b.Run("leaf_disjoint_root", func(b *testing.B) {
				b.ReportAllocs()
				i := 0
				for b.Loop() {
					idx := i % numLeaves
					if !g.globals.isCacheableSourceLeaf(nodes[idx], paths[idx], dtTestBuildDir) {
						b.Fatalf("expected %s cacheable", paths[idx])
					}
					i++
				}
			})
			b.Run("leaf_shared_prefix", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if !g.globals.isCacheableSourceLeaf(sibNode, sibPath, dtTestBuildDir) {
						b.Fatalf("expected %s cacheable", sibPath)
					}
				}
			})
			b.Run("build_phony_tree", func(b *testing.B) {
				ctx := b.Context()
				dtc := execute.NewDirTreeState(dtTestBuildDir, false)
				tcNode, _ := state.LookupNodeByPath("tc")
				tcEdge, _ := tcNode.InEdge()
				e := g.globals.phonyMemoEntry(tcEdge)
				// Warm HashFS entries once so the benchmark measures tree-build CPU.
				if dt := g.globals.buildPhonyDirTree(ctx, dtc, e, nil); !dt.usableFor(dtTestBuildDir) {
					b.Fatalf("warm buildPhonyDirTree unusable: %v", dt)
				}
				b.ReportAllocs()
				for b.Loop() {
					g.globals.dirTreeEntries.Store(0)
					if dt := g.globals.buildPhonyDirTree(ctx, dtc, e, nil); !dt.usableFor(dtTestBuildDir) {
						b.Fatalf("buildPhonyDirTree unusable: %v", dt)
					}
				}
			})
		})
	}
}
