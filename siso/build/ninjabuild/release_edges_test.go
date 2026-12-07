// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjabuild

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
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
