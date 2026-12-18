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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"go.chromium.org/build/siso/path"
)

// writeTestFiles creates empty files in dir.
func writeTestFiles(tb testing.TB, dir string, files ...string) {
	tb.Helper()
	for _, f := range files {
		fname := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(fname, nil, 0644); err != nil {
			tb.Fatal(err)
		}
	}
}

// newInputDepsGraph returns a Graph in dir (out/Default as build dir)
// with inputDeps and steps outputting a file, a dir output, and an unclean
// target path outside the build dir.
func newInputDepsGraph(tb testing.TB, dir string, inputDeps map[string][]string) *Graph {
	tb.Helper()
	g, _ := newTestGraph(tb, dir, `rule r
  command = x
build ../../src/gen.h: r
build ../../src/gendir/: r
build ../../src/./unclean.h: r
`)
	g.globals.stepConfig.InputDeps = inputDeps
	return g
}

func TestExpandInputs(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	writeTestFiles(t, dir,
		"out/Default/gen/out",
		"out/Default/gen/libfoo.so",
		"foo/bar",
		"foo/baz",
		"base/base.h",
		"component/a/1",
		"component/a/2",
		"component/b")
	g := newInputDepsGraph(t, dir, map[string][]string{
		"./gen/out": {
			"./gen/libfoo.so",
		},
		"foo/bar": {
			"foo/baz",
			"base/base.h",
			"base/extra",
		},
		"component:component": {
			"component/a:a",
			"component/b",
		},
		"component/a:a": {
			"component/a/1",
			"component/a/2",
		},
	})

	for range 2 {
		got := g.globals.expandInputs(ctx, []path.Path{
			"foo/bar",
			"out/Default/gen/out",
			"component:component",
			"extra/file",
		})
		want := []path.Path{
			"base/base.h",
			"component/a/1",
			"component/a/2",
			"component/b",
			"foo/bar",
			"foo/baz",
			"out/Default/gen/libfoo.so",
			"out/Default/gen/out",
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("expandInputs(...); diff -want +got:\n%s", diff)
		}
	}

	// Fast path with no input_deps expansions: sorts and deduplicates files.
	got := g.globals.expandInputs(ctx, []path.Path{
		"foo/baz",
		"base/base.h",
		"foo/baz",
		"extra/file",
	})
	want := []path.Path{"base/base.h", "foo/baz"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("expandInputs(plain files); diff -want +got:\n%s", diff)
	}
}

// expandInputsRef is the expansion that StepConfig.ExpandInputs did
// before the memo, for each path one at a time.
func expandInputsRef(ctx context.Context, g *globals, paths []path.Path) []path.Path {
	p := g.path
	seen := make(map[path.Path]bool)
	var expanded []path.Path
	for i := 0; i < len(paths); i++ {
		pp := paths[i]
		if seen[pp] {
			continue
		}
		seen[pp] = true
		if !strings.Contains(string(pp), ":") {
			if _, err := g.hashFS.Stat(ctx, p.WorkspaceRoot, pp); err == nil {
				expanded = append(expanded, pp)
			}
		}
		for _, dep := range g.stepConfig.InputDeps[toConfigPath(p, pp)] {
			depPath := fromConfigPath(ctx, p, dep)
			if strings.Contains(string(depPath), ":") {
				paths = append(paths, depPath)
				continue
			}
			if _, err := g.hashFS.Stat(ctx, p.WorkspaceRoot, depPath); err != nil {
				continue
			}
			paths = append(paths, depPath)
		}
	}
	slices.Sort(expanded)
	return expanded
}

func TestExpandInputs_matchesReference(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	// labels, source files and files in the build dir, some missing, so
	// that random input_deps have cycles, missing deps and keys that
	// are files.
	var names []string
	for i := range 6 {
		names = append(names, fmt.Sprintf("pkg%d:label", i))
	}
	for i := range 12 {
		f := fmt.Sprintf("src/f%d", i)
		names = append(names, f)
		if i%3 != 0 {
			writeTestFiles(t, dir, f)
		}
	}
	for i := range 6 {
		f := fmt.Sprintf("./gen/g%d", i)
		names = append(names, f)
		if i%2 == 0 {
			writeTestFiles(t, dir, "out/Default/gen/"+strings.TrimPrefix(f, "./gen/"))
		}
	}
	rnd := rand.New(rand.NewPCG(1, 2))
	for round := range 20 {
		inputDeps := make(map[string][]string)
		for _, key := range names {
			if rnd.IntN(2) == 0 {
				continue
			}
			for range rnd.IntN(5) {
				inputDeps[key] = append(inputDeps[key], names[rnd.IntN(len(names))])
			}
		}
		g := newInputDepsGraph(t, dir, inputDeps)
		for range 50 {
			var paths []path.Path
			for range rnd.IntN(6) {
				paths = append(paths, fromConfigPath(ctx, g.globals.path, names[rnd.IntN(len(names))]))
			}
			want := expandInputsRef(ctx, g.globals, slices.Clone(paths))
			got := g.globals.expandInputs(ctx, paths)
			if diff := cmp.Diff(want, got); diff != "" {
				t.Fatalf("round %d: expandInputs(%q) with %q; diff -want +got:\n%s", round, paths, inputDeps, diff)
			}
		}
	}
}

func TestIsSourcePath(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	g := newInputDepsGraph(t, dir, nil)
	for _, tc := range []struct {
		p    path.Path
		want bool
	}{
		{p: "lib/a.h", want: true},
		{p: "out/other/a.h", want: true},
		{p: "out/Default_extra/a.h", want: true},
		{p: "", want: false},
		{p: ".", want: false},
		{p: "out/Default", want: false},
		{p: "out/Default/gen/x.h", want: false},
		{p: "src/gen.h", want: false},
		{p: "src/gendir", want: false},
		{p: "src/gendir/a.h", want: false},
		{p: "src", want: false},
		{p: "src/unclean.h", want: false},
		{p: "lib/./a.h", want: false},
		{p: "lib/a.h/", want: false},
		{p: "../outside.h", want: false},
		{p: "/abs/path.h", want: false},
	} {
		if got := g.globals.isSourcePath(ctx, tc.p); got != tc.want {
			t.Errorf("isSourcePath(%q)=%t; want %t", tc.p, got, tc.want)
		}
	}
}

func TestExpandInputs_memo(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	writeTestFiles(t, dir, "lib/a.h", "lib/b.h")
	g := newInputDepsGraph(t, dir, map[string][]string{
		"lib:headers":  {"lib/a.h", "lib/b.h", "lib/missing.h"},
		"gen:headers":  {"./gen/x.h"},
		"build:dir":    {"./"},
		"src:gen":      {"src/gen.h"},
		"src:gendir":   {"src/gendir/a.h"},
		"src:unclean":  {"src/unclean.h"},
		"all:headers":  {"lib:headers", "gen:headers"},
		"lib:headers2": {"lib:headers"},
	})
	globals := g.globals
	expand := func(label string) []path.Path {
		return globals.expandInputs(ctx, []path.Path{path.Path(label)})
	}
	stable := func(label string) bool {
		v, ok := globals.inputDepsMemo.Load(label)
		return ok && v.(*inputDepsEntry).stable
	}

	want := []path.Path{"lib/a.h", "lib/b.h"}
	for _, label := range []string{"lib:headers", "lib:headers2"} {
		if diff := cmp.Diff(want, expand(label)); diff != "" {
			t.Errorf("expand(%q); diff -want +got:\n%s", label, diff)
		}
		if !stable(label) {
			t.Errorf("%q not memoized; want memoized", label)
		}
	}

	// Exact build dir is not memoized as a source path.
	_ = expand("build:dir")
	if stable("build:dir") {
		t.Errorf("%q memoized; want checked again", "build:dir")
	}

	// Steps create gen.h in the build dir, src/gen.h, src/gendir/a.h, and
	// src/unclean.h, so their expansions are checked again on every call.
	for _, label := range []string{"gen:headers", "src:gen", "src:gendir", "src:unclean", "all:headers"} {
		if got := expand(label); slices.Contains(got, "out/Default/gen/x.h") ||
			slices.Contains(got, "src/gen.h") ||
			slices.Contains(got, "src/gendir/a.h") ||
			slices.Contains(got, "src/unclean.h") {
			t.Errorf("expand(%q)=%q before the step ran", label, got)
		}
	}
	for _, f := range []path.Path{"out/Default/gen/x.h", "src/gen.h", "src/gendir/a.h", "src/unclean.h"} {
		if err := globals.hashFS.WriteFile(ctx, dir, f, nil, false, time.Now(), []byte("cmdhash"), nil); err != nil {
			t.Fatal(err)
		}
	}
	for label, want := range map[string][]path.Path{
		"gen:headers": {"out/Default/gen/x.h"},
		"src:gen":     {"src/gen.h"},
		"src:gendir":  {"src/gendir/a.h"},
		"src:unclean": {"src/unclean.h"},
		"all:headers": {"lib/a.h", "lib/b.h", "out/Default/gen/x.h"},
	} {
		if diff := cmp.Diff(want, expand(label)); diff != "" {
			t.Errorf("expand(%q) after the step ran; diff -want +got:\n%s", label, diff)
		}
		if stable(label) {
			t.Errorf("%q memoized; want checked again", label)
		}
	}
}

// TestExpandInputs_missingThroughSymlinkAncestor checks that a missing
// input_deps path whose ancestor is a symlink (which may point into the build
// dir) is not memoized before the target is generated.
func TestExpandInputs_missingThroughSymlinkAncestor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink test on windows")
	}
	ctx := t.Context()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "out/Default/gen"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../out/Default/gen", filepath.Join(dir, "src/link")); err != nil {
		t.Fatal(err)
	}
	g := newInputDepsGraph(t, dir, map[string][]string{
		"sym:headers": {"src/link/sub/x.h"},
	})
	if got := g.globals.expandInputs(ctx, []path.Path{"sym:headers"}); len(got) != 0 {
		t.Fatalf("expandInputs before generation = %q; want empty", got)
	}
	v, ok := g.globals.inputDepsMemo.Load("sym:headers")
	if !ok || v.(*inputDepsEntry).stable {
		t.Fatalf("sym:headers stable=%v (ok=%v); want unstable", ok && v.(*inputDepsEntry).stable, ok)
	}
	if err := g.globals.hashFS.WriteFile(ctx, dir, "out/Default/gen/sub/x.h", nil, false, time.Now(), []byte("cmdhash"), nil); err != nil {
		t.Fatal(err)
	}
	want := []path.Path{"src/link/sub/x.h"}
	if diff := cmp.Diff(want, g.globals.expandInputs(ctx, []path.Path{"sym:headers"})); diff != "" {
		t.Errorf("expandInputs after generation; diff -want +got:\n%s", diff)
	}
}

func TestExpandInputs_resultNotShared(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	writeTestFiles(t, dir, "lib/a.h", "lib/b.h", "tool")
	g := newInputDepsGraph(t, dir, map[string][]string{
		"lib:headers": {"lib/a.h", "lib/b.h"},
	})
	for _, paths := range [][]path.Path{
		{"lib:headers"},
		{"lib:headers", "tool"},
	} {
		want := slices.Clone(g.globals.expandInputs(ctx, paths))
		got := g.globals.expandInputs(ctx, paths)
		got[0] = "changed"
		_ = append(got[:1], "appended")
		if diff := cmp.Diff(want, g.globals.expandInputs(ctx, paths)); diff != "" {
			t.Errorf("expandInputs(%q) after changing a result; diff -want +got:\n%s", paths, diff)
		}
	}
}

func TestExpandInputs_concurrent(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	var files []string
	for i := range 100 {
		files = append(files, fmt.Sprintf("lib/f%02d.h", i))
	}
	writeTestFiles(t, dir, files...)
	writeTestFiles(t, dir, "tool")
	g := newInputDepsGraph(t, dir, map[string][]string{
		"lib:headers": files,
		"tool":        {"lib:headers"},
	})
	want := path.Paths(append(slices.Clone(files), "tool"))
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 20 {
				got := g.globals.expandInputs(ctx, []path.Path{"tool", "lib:headers"})
				if diff := cmp.Diff(want, got); diff != "" {
					t.Errorf("expandInputs; diff -want +got:\n%s", diff)
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestGraphReset_forgetsInputDeps(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	writeTestFiles(t, dir, "lib/a.h")
	g := newInputDepsGraph(t, dir, map[string][]string{
		"lib:headers": {"lib/a.h", "lib/b.h"},
	})
	g.globals.depsLog = &DepsLog{}
	if diff := cmp.Diff([]path.Path{"lib/a.h"}, g.globals.expandInputs(ctx, []path.Path{"lib:headers"})); diff != "" {
		t.Fatalf("expandInputs; diff -want +got:\n%s", diff)
	}
	writeTestFiles(t, dir, "lib/b.h")
	if err := g.Reset(ctx); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]path.Path{"lib/a.h", "lib/b.h"}, g.globals.expandInputs(ctx, []path.Path{"lib:headers"})); diff != "" {
		t.Errorf("expandInputs after Reset; diff -want +got:\n%s", diff)
	}
}

// TestMergeSorted verifies mergeSorted on empty inputs, single-list cloning,
// boundary deduplication on tail append, and multi-way merges.
func TestMergeSorted(t *testing.T) {
	if got := mergeSorted(nil); got != nil {
		t.Errorf("mergeSorted(nil) = %q; want nil", got)
	}
	if got := mergeSorted([][]path.Path{nil, {}}); got != nil {
		t.Errorf("mergeSorted(empty) = %q; want nil", got)
	}

	// A single non-empty list must be cloned so callers cannot alias it.
	only := []path.Path{"a", "b"}
	gotOnly := mergeSorted([][]path.Path{nil, only, {}})
	if diff := cmp.Diff([]path.Path{"a", "b"}, gotOnly); diff != "" {
		t.Errorf("mergeSorted(single); diff -want +got:\n%s", diff)
	}
	gotOnly[0] = "mutated"
	if only[0] != "a" {
		t.Errorf("mergeSorted(single) aliased input slice: only[0]=%q", only[0])
	}

	// Boundary duplicate when appending the last remaining slice.
	gotTail := mergeSorted([][]path.Path{{"a", "b"}, {"b", "c", "d"}})
	if diff := cmp.Diff([]path.Path{"a", "b", "c", "d"}, gotTail); diff != "" {
		t.Errorf("mergeSorted(boundary dup); diff -want +got:\n%s", diff)
	}
	gotSame := mergeSorted([][]path.Path{{"a"}, {"a"}})
	if diff := cmp.Diff([]path.Path{"a"}, gotSame); diff != "" {
		t.Errorf("mergeSorted(same singletons); diff -want +got:\n%s", diff)
	}

	// Multi-way merge over 32 overlapping slices matches Sort+Compact.
	rnd := rand.New(rand.NewPCG(3, 4))
	lists := make([][]path.Path, 32)
	var all []path.Path
	for i := range lists {
		if i%5 == 0 {
			continue
		}
		var l []path.Path
		for range rnd.IntN(20) {
			p := path.Path(fmt.Sprintf("dir/f%03d.h", rnd.IntN(60)))
			l = append(l, p)
		}
		slices.Sort(l)
		l = slices.Compact(l)
		lists[i] = l
		all = append(all, l...)
	}
	slices.Sort(all)
	want := slices.Compact(all)
	got := mergeSorted(lists)
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("mergeSorted(32-way); diff -want +got:\n%s", diff)
	}
}

// pythonActionInputDeps returns input_deps like Chromium's for a Python
// action: a cpython3 label of 649 files, and the 2 files that clang++
// expands to.
func pythonActionInputDeps(tb testing.TB, dir string) map[string][]string {
	tb.Helper()
	var cpython []string
	for i := range 59 {
		for j := range 11 {
			cpython = append(cpython, fmt.Sprintf("third_party/cpython3/linux-amd64/lib/python3.11/pkg%02d/module%02d.py", i, j))
		}
	}
	writeTestFiles(tb, dir, cpython...)
	clangDeps := []string{"buildtools/third_party/libc++/__assertion_handler", "buildtools/third_party/libc++/__config_site"}
	writeTestFiles(tb, dir, clangDeps...)
	writeTestFiles(tb, dir, "third_party/llvm-build/Release+Asserts/bin/clang++")
	return map[string][]string{
		"third_party/cpython3/linux-amd64:cpython3":          cpython,
		"third_party/llvm-build/Release+Asserts/bin/clang++": clangDeps,
	}
}

// BenchmarkExpandInputs expands the tool inputs of a Python action and
// of a clang compile, and the inputs of a Python action with 20 inputs
// from the build graph.
func BenchmarkExpandInputs(b *testing.B) {
	ctx := b.Context()
	dir := b.TempDir()
	inputDeps := pythonActionInputDeps(b, dir)
	var actionInputs []path.Path
	for i := range 20 {
		f := fmt.Sprintf("mojo/public/tools/bindings/generators/f%02d.py", i)
		writeTestFiles(b, dir, f)
		actionInputs = append(actionInputs, path.Path(f))
	}
	actionInputs = append(actionInputs, "third_party/cpython3/linux-amd64:cpython3")
	for _, bc := range []struct {
		name   string
		inputs []path.Path
		want   int
	}{
		{"python-tool", []path.Path{"third_party/cpython3/linux-amd64:cpython3"}, 649},
		{"python-action", actionInputs, 669},
		{"clang-tool", []path.Path{"third_party/llvm-build/Release+Asserts/bin/clang++"}, 3},
	} {
		b.Run(bc.name, func(b *testing.B) {
			g := newInputDepsGraph(b, dir, inputDeps)
			if n := len(g.globals.expandInputs(ctx, bc.inputs)); n != bc.want {
				b.Fatalf("expandInputs returned %d files; want %d", n, bc.want)
			}
			b.ReportAllocs()
			for b.Loop() {
				g.globals.expandInputs(ctx, bc.inputs)
			}
		})
	}
}
