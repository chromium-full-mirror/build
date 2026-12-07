// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
	"go.chromium.org/build/siso/reapi/reapitest"
)

func TestRunStep_RestatContent_CacheHit(t *testing.T) {
	ctx := t.Context()
	fakere := &reapitest.Fake{}
	env := newRacingTestEnv(t, fakere)

	content := []byte("output content")
	outRel := "out/siso/out.txt"
	fullOut := filepath.Join(env.dir, outRel)
	if err := os.MkdirAll(filepath.Dir(fullOut), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fullOut, content, 0644); err != nil {
		t.Fatal(err)
	}

	data := blob.FromBytes(digest.SHA256, outRel, content)
	d := data.Digest()
	oldTime := time.Now().Add(-1 * time.Hour).Truncate(time.Second)
	err := env.hashFS.Update(ctx, env.dir, []hashfs.UpdateEntry{{
		Name: path.Path(outRel),
		Entry: &merkletree.Entry{
			Name: path.Path(outRel),
			Data: data,
		},
		IsLocal:     true,
		Mode:        0644,
		ModTime:     oldTime,
		UpdatedTime: oldTime,
		CmdHash:     []byte("old-cmdhash"),
		EdgeHash:    []byte("old-edgehash"),
	}})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := fakere.Put(ctx, content); err != nil {
		t.Fatal(err)
	}

	cache, err := NewCache(ctx, CacheOptions{
		Store:      env.cachestore,
		EnableRead: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	b := env.newBuilder(t, func(opts *Options) {
		opts.Cache = cache
		opts.RECacheEnableRead = true
	})
	b.plan = &plan{closed: true}
	b.stats = newStats(1)

	stepDef := fakeStepDef{
		actionName: "gen",
		command:    "touch out.txt",
		outputs:    []path.Path{path.Path(outRel)},
		pure:       true,
		platform:   map[string]string{"container-image": "docker://ubuntu"},
		bindings: map[string]string{
			"restat":         "1",
			"restat_content": "true",
		},
	}

	// Pre-populate the action cache with the digest that step.init will compute.
	manifest := b.newStepManifest(ctx, stepDef)
	seedCmd := newCmd(ctx, b, stepDef, manifest)
	ds := blob.NewStore()
	actionDigest, err := seedCmd.Digest(ctx, ds)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.reclient.UploadAll(ctx, ds); err != nil {
		t.Fatal(err)
	}
	err = env.cachestore.SetActionResult(ctx, actionDigest, &rpb.ActionResult{
		OutputFiles: []*rpb.OutputFile{
			{
				Path:   "out.txt",
				Digest: d.Proto(),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	step := &Step{
		state: &stepState{},
		def:   stepDef,
	}
	if err := b.runStep(ctx, step); err != nil {
		t.Fatalf("runStep(ctx, step)=%v; want nil", err)
	}
	if !step.metrics.Cached {
		t.Fatalf("step.metrics.Cached=%t; want true", step.metrics.Cached)
	}

	fi, err := env.hashFS.Stat(ctx, env.dir, path.Path(outRel))
	if err != nil {
		t.Fatalf("Stat(ctx, %q, %q)=%v; want nil", env.dir, outRel, err)
	}
	if fi.IsChanged() {
		t.Errorf("fi.IsChanged()=%t; want false", fi.IsChanged())
	}
	if !fi.ModTime().Equal(oldTime) {
		t.Errorf("fi.ModTime()=%v; want %v", fi.ModTime(), oldTime)
	}
	if !fi.UpdatedTime().After(oldTime) {
		t.Errorf("fi.UpdatedTime()=%v; want > %v", fi.UpdatedTime(), oldTime)
	}
}

// holdingStepDef is a fakeStepDef that records HoldCommand and
// ReleaseCommand calls.
type holdingStepDef struct {
	fakeStepDef
	held     bool
	holds    int
	releases int
	// heldAtHandle is whether the command was held when Handle ran.
	heldAtHandle bool
}

func (s *holdingStepDef) HoldCommand() {
	s.held = true
	s.holds++
}

func (s *holdingStepDef) ReleaseCommand() {
	s.held = false
	s.releases++
}

// Handle completes the step, so that runStep returns without running the
// command.
func (s *holdingStepDef) Handle(ctx context.Context, cmd *execute.Cmd) error {
	s.heldAtHandle = s.held
	cmd.SetActionResult(&rpb.ActionResult{}, false)
	return nil
}

// TestRunStep_HoldsCommand checks that runStep holds the command of a
// StepDef while the step runs and releases it when the step finishes.
func TestRunStep_HoldsCommand(t *testing.T) {
	ctx := t.Context()
	env := newRacingTestEnv(t, &reapitest.Fake{})
	b := env.newBuilder(t, nil)
	b.plan = &plan{closed: true}
	b.stats = newStats(1)
	def := &holdingStepDef{
		actionName: "gen",
		command:    "touch out/siso/gen.txt",
		outputs:    []path.Path{"out/siso/gen.txt"},
	}
	step := &Step{state: &stepState{}, def: def}
	if err := b.runStep(ctx, step); err != nil {
		t.Fatalf("runStep=%v; want nil", err)
	}
	if !def.heldAtHandle {
		t.Error("command not held while the step ran")
	}
	if def.holds != 1 || def.releases != 1 || def.held {
		t.Errorf("holds=%d releases=%d held=%t; want 1, 1, false", def.holds, def.releases, def.held)
	}
}
