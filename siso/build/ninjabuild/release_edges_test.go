// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjabuild

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/build/buildconfig"
	"go.chromium.org/build/siso/hashfs"
)

func TestGraph_ReleaseEdges(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "build/config/siso"), 0755); err != nil {
		t.Fatal(err)
	}
	err := os.WriteFile(filepath.Join(dir, "build/config/siso/main.star"), []byte(`
load("@builtin//struct.star", "module")

def init(ctx):
  return module(
    "config",
    step_config = "{}",
    filegroups = {},
    handlers = {},
  )
`), 0644)
	if err != nil {
		t.Fatal(err)
	}
	config, err := buildconfig.New(ctx, "@config//main.star", map[string]string{}, map[string]fs.FS{
		"config":           os.DirFS(filepath.Join(dir, "build/config/siso")),
		"config_overrides": os.DirFS(filepath.Join(dir, ".siso_remote")),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "out/siso"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(dir, "out/siso"))
	bpath := build.NewPath(dir, "out/siso")
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(filepath.Join(dir, "out/siso/build.ninja"), []byte(`
rule cxx
  command = clang++ -c ${in} -o ${out}

build foo.o: cxx foo.cc
`), 0644)
	if err != nil {
		t.Fatal(err)
	}
	depsLog, err := NewDepsLog(ctx, ".siso_deps")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := depsLog.Close(); err != nil {
			t.Error(err)
		}
	}()
	stepConfig, err := NewStepConfig(ctx, digest.SHA256, config, bpath, "build.ninja", ".")
	if err != nil {
		t.Fatal(err)
	}
	nstate, err := Load(ctx, "build.ninja")
	if err != nil {
		t.Fatal(err)
	}
	g, err := NewGraph(ctx, "build.ninja", nstate, config, bpath, hashFS, stepConfig, depsLog)
	if err != nil {
		t.Fatal(err)
	}
	targets, err := g.Targets(ctx, "foo.o")
	if err != nil || len(targets) != 1 {
		t.Fatalf("g.Targets(ctx, %q)=%v, %v; want 1 target", "foo.o", targets, err)
	}
	target := targets[0]

	e, err := g.Edge(ctx, target, nil)
	if err != nil {
		t.Fatalf("g.Edge(ctx, %v, nil)=%v, %v; want nil err", target, e, err)
	}
	dup, err := g.Edge(ctx, target, nil)
	if !errors.Is(err, build.ErrDuplicateStep) || dup != e {
		t.Fatalf("second g.Edge(ctx, %v, nil)=%p, %v; want %p, %v", target, dup, err, e, build.ErrDuplicateStep)
	}
	wantOutputs := e.Outputs

	g.ReleaseEdges()
	if len(g.visited) == 0 {
		t.Fatal("g.visited is empty after ReleaseEdges; want the visited edges kept")
	}
	for edge, v := range g.visited {
		if v != nil {
			t.Errorf("g.visited[%p]=%p after ReleaseEdges; want nil", edge, v)
		}
	}

	// A released edge is still a duplicate, and the caller gets a usable
	// Edge for it.
	e, err = g.Edge(ctx, target, nil)
	if !errors.Is(err, build.ErrDuplicateStep) {
		t.Fatalf("g.Edge(ctx, %v, nil) after ReleaseEdges: err=%v; want %v", target, err, build.ErrDuplicateStep)
	}
	if e == nil || e.StepDef == nil {
		t.Fatalf("g.Edge(ctx, %v, nil) after ReleaseEdges=%v; want non-nil Edge", target, e)
	}
	if diff := cmp.Diff(wantOutputs, e.Outputs); diff != "" {
		t.Errorf("g.Edge(ctx, %v, nil) after ReleaseEdges: outputs diff -want +got:\n%s", target, diff)
	}
}

func TestGraph_ReleaseEdgeBindings(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "build/config/siso"), 0755); err != nil {
		t.Fatal(err)
	}
	err := os.WriteFile(filepath.Join(dir, "build/config/siso/main.star"), []byte(`
load("@builtin//struct.star", "module")

def init(ctx):
  return module(
    "config",
    step_config = "{}",
    filegroups = {},
    handlers = {},
  )
`), 0644)
	if err != nil {
		t.Fatal(err)
	}
	config, err := buildconfig.New(ctx, "@config//main.star", map[string]string{}, map[string]fs.FS{
		"config":           os.DirFS(filepath.Join(dir, "build/config/siso")),
		"config_overrides": os.DirFS(filepath.Join(dir, ".siso_remote")),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "out/siso"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(dir, "out/siso"))
	bpath := build.NewPath(dir, "out/siso")
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	err = os.WriteFile(filepath.Join(dir, "out/siso/build.ninja"), []byte(`
rule cc
  command = cc $cflags -c $in -o $out

build lib.so: cc lib.cc
  cflags = -DLIB
  solibs = extra.so

build app: cc lib.so
  cflags = -DAPP

build unused.o: cc unused.cc
  cflags = -DUNUSED
`), 0644)
	if err != nil {
		t.Fatal(err)
	}
	depsLog, err := NewDepsLog(ctx, ".siso_deps")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := depsLog.Close(); err != nil {
			t.Error(err)
		}
	}()
	stepConfig, err := NewStepConfig(ctx, digest.SHA256, config, bpath, "build.ninja", ".")
	if err != nil {
		t.Fatal(err)
	}
	nstate, err := Load(ctx, "build.ninja")
	if err != nil {
		t.Fatal(err)
	}
	g, err := NewGraph(ctx, "build.ninja", nstate, config, bpath, hashFS, stepConfig, depsLog)
	if err != nil {
		t.Fatal(err)
	}

	targets, err := g.Targets(ctx, "lib.so", "app")
	if err != nil || len(targets) != 2 {
		t.Fatalf("g.Targets=%v, %v; want 2", targets, err)
	}
	libEdge, err := g.Edge(ctx, targets[0], nil)
	if err != nil {
		t.Fatalf("g.Edge(lib.so): %v", err)
	}
	appEdge, err := g.Edge(ctx, targets[1], nil)
	if err != nil {
		t.Fatalf("g.Edge(app): %v", err)
	}

	unusedNode, ok := nstate.LookupNodeByPath("unused.o")
	if !ok {
		t.Fatal("unused.o node missing")
	}
	unusedNinjaEdge, ok := unusedNode.InEdge()
	if !ok {
		t.Fatal("unused.o in-edge missing")
	}

	// Call ReleaseEdges first, matching scheduler.finish ordering.
	g.ReleaseEdges()
	g.ReleaseUnscheduledEdgeBindings()
	if got := unusedNinjaEdge.Binding("cflags"); got != "" {
		t.Errorf("unscheduled unused.o cflags=%q; want empty after ReleaseUnscheduledEdgeBindings", got)
	}
	if got := libEdge.StepDef.Binding("cflags"); got != "-DLIB" {
		t.Errorf("scheduled lib.so cflags=%q; want -DLIB", got)
	}

	// EnsureRule caches solibs on edgeRule, so a downstream step still
	// picks up extra.so after lib.so releases its edge bindings.
	for _, f := range []string{"lib.so", "extra.so"} {
		if err := os.WriteFile(filepath.Join(dir, "out/siso", f), []byte(f), 0644); err != nil {
			t.Fatal(err)
		}
	}
	libEdge.StepDef.EnsureRule(ctx)
	libEdge.StepDef.(*StepDef).ReleaseBindings()
	if got := libEdge.StepDef.Binding("solibs"); got != "" {
		t.Errorf("lib.so solibs=%q after ReleaseBindings; want empty", got)
	}
	appEdge.StepDef.EnsureRule(ctx)
	gotInputs := appEdge.StepDef.ExpandedInputs(ctx)
	wantExtra := bpath.FromRelativePath(ctx, "extra.so")
	if !slices.Contains(gotInputs, wantExtra) {
		t.Errorf("app ExpandedInputs=%v missing cached solib %q after upstream ReleaseBindings", gotInputs, wantExtra)
	}

	// Reset must reload the manifest when bindings were released.
	if err := g.Reset(ctx); err != nil {
		t.Fatalf("g.Reset: %v", err)
	}
	unusedNode2, ok := g.globals.nstate.LookupNodeByPath("unused.o")
	if !ok {
		t.Fatal("unused.o node missing after Reset")
	}
	unusedNinjaEdge2, ok := unusedNode2.InEdge()
	if !ok {
		t.Fatal("unused.o in-edge missing after Reset")
	}
	if got := unusedNinjaEdge2.Binding("cflags"); got != "-DUNUSED" {
		t.Errorf("unused.o cflags after Reset=%q; want -DUNUSED", got)
	}

	// Releasing a single step's bindings (without ReleaseUnscheduledEdgeBindings)
	// must also mark the graph for reload on Reset.
	targets2, err := g.Targets(ctx, "lib.so")
	if err != nil || len(targets2) != 1 {
		t.Fatalf("g.Targets(lib.so) after Reset=%v, %v", targets2, err)
	}
	libEdge2, err := g.Edge(ctx, targets2[0], nil)
	if err != nil {
		t.Fatalf("g.Edge(lib.so) after Reset: %v", err)
	}
	libEdge2.StepDef.(*StepDef).ReleaseBindings()
	if got := libEdge2.StepDef.Binding("cflags"); got != "" {
		t.Errorf("lib.so cflags=%q after ReleaseBindings; want empty", got)
	}
	if err := g.Reset(ctx); err != nil {
		t.Fatalf("g.Reset after StepDef.ReleaseBindings: %v", err)
	}
	libNode3, ok := g.globals.nstate.LookupNodeByPath("lib.so")
	if !ok {
		t.Fatal("lib.so node missing after second Reset")
	}
	libNinjaEdge3, ok := libNode3.InEdge()
	if !ok {
		t.Fatal("lib.so in-edge missing after second Reset")
	}
	if got := libNinjaEdge3.Binding("cflags"); got != "-DLIB" {
		t.Errorf("lib.so cflags after second Reset=%q; want -DLIB", got)
	}
}

func TestReleaseBindings_ConcurrentExpandedInputs(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "build/config/siso"), 0755); err != nil {
		t.Fatal(err)
	}
	err := os.WriteFile(filepath.Join(dir, "build/config/siso/main.star"), []byte(`
load("@builtin//struct.star", "module")

def init(ctx):
  return module(
    "config",
    step_config = """{
      "rules": [
        {
          "name": "solib",
          "action": "solib",
          "accumulate": true,
          "remote": true
        },
        {
          "name": "link",
          "action": "link",
          "remote": true
        }
      ]
    }""",
    filegroups = {},
    handlers = {},
  )
`), 0644)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "out/siso"), 0755); err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(filepath.Join(dir, "out/siso/build.ninja"), []byte(`
rule solib
  command = echo solib $out
rule link
  command = echo link $in -o $out
build lib.so: solib lib.o
  solibs = extra.so
build app0: link lib.so
build app1: link lib.so
build app2: link lib.so
build app3: link lib.so
`), 0644)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"lib.o", "lib.so", "extra.so"} {
		if err := os.WriteFile(filepath.Join(dir, "out/siso", f), []byte(f), 0644); err != nil {
			t.Fatal(err)
		}
	}

	bpath := build.NewPath(dir, "out/siso")
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := hashFS.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	config, err := buildconfig.New(ctx, "@config//main.star", nil, map[string]fs.FS{
		"config": os.DirFS(filepath.Join(dir, "build/config/siso")),
		"exec":   os.DirFS(dir),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(dir, "out/siso"))
	depsLog, err := NewDepsLog(ctx, ".siso_deps")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := depsLog.Close(); err != nil {
			t.Error(err)
		}
	}()
	stepConfig, err := NewStepConfig(ctx, digest.SHA256, config, bpath, "build.ninja", ".")
	if err != nil {
		t.Fatal(err)
	}
	wantExtra := bpath.FromRelativePath(ctx, "extra.so")
	wantLibO := bpath.FromRelativePath(ctx, "lib.o")

	for iter := range 20 {
		nstate, err := Load(ctx, "build.ninja")
		if err != nil {
			t.Fatal(err)
		}
		g, err := NewGraph(ctx, "build.ninja", nstate, config, bpath, hashFS, stepConfig, depsLog)
		if err != nil {
			t.Fatal(err)
		}
		// Match single-threaded scheduling: resolve all scheduled edges and
		// cache their input/output target paths before concurrent execution.
		targets, err := g.Targets(ctx, "lib.so", "app0", "app1", "app2", "app3")
		if err != nil || len(targets) != 5 {
			t.Fatalf("iter %d: g.Targets=%v, %v; want 5", iter, targets, err)
		}
		for _, target := range targets {
			if _, err := g.TargetPath(ctx, target); err != nil {
				t.Fatalf("iter %d: g.TargetPath(%v): %v", iter, target, err)
			}
		}
		libEdge, err := g.Edge(ctx, targets[0], nil)
		if err != nil {
			t.Fatalf("iter %d: g.Edge(lib.so): %v", iter, err)
		}
		for _, in := range libEdge.Inputs {
			if _, err := g.TargetPath(ctx, in); err != nil {
				t.Fatalf("iter %d: g.TargetPath(%v): %v", iter, in, err)
			}
		}
		appEdges := make([]*build.Edge, 4)
		for j := range appEdges {
			ae, err := g.Edge(ctx, targets[j+1], nil)
			if err != nil {
				t.Fatalf("iter %d: g.Edge(app%d): %v", iter, j, err)
			}
			appEdges[j] = ae
		}
		// Match runStep ordering: lib.so calls EnsureRule during step.init,
		// then downstream apps expand inputs concurrently with lib.so's
		// deferred ReleaseBindings.
		libEdge.StepDef.EnsureRule(ctx)
		for _, ae := range appEdges {
			ae.StepDef.EnsureRule(ctx)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			<-start
			libEdge.StepDef.(*StepDef).ReleaseBindings()
		})
		for _, ae := range appEdges {
			wg.Go(func() {
				<-start
				got := ae.StepDef.ExpandedInputs(ctx)
				if !slices.Contains(got, wantExtra) {
					t.Errorf("iter %d: ExpandedInputs=%v missing solib %q", iter, got, wantExtra)
				}
				if !slices.Contains(got, wantLibO) {
					t.Errorf("iter %d: ExpandedInputs=%v missing accumulated input %q", iter, got, wantLibO)
				}
			})
		}
		close(start)
		wg.Wait()
	}
}
