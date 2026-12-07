// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"bytes"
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
	"go.chromium.org/build/siso/reapi/reapitest"
)

// TestTeardownRSP_KeepRSP checks that with keeprsp, the rsp stays on disk
// but hashfs no longer holds its contents after the step.
func TestTeardownRSP_KeepRSP(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := hfs.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	if err := os.MkdirAll(filepath.Join(root, "out"), 0755); err != nil {
		t.Fatal(err)
	}
	b := &Builder{hashFS: hfs, keepRSP: true}
	const rsp = "out/foo.rsp"
	want := bytes.Repeat([]byte("obj/foo.o\n"), 1000)
	step := NewStepForTest(1, fakeStepDef{})
	step.cmd = &execute.Cmd{
		WorkspaceRoot:  root,
		RSPFile:        path.Path(rsp),
		RSPFileContent: bytes.Clone(want),
	}
	if err := b.setupRSP(ctx, step); err != nil {
		t.Fatalf("setupRSP()=%v; want nil", err)
	}
	b.teardownRSP(ctx, step)

	got, err := os.ReadFile(filepath.Join(root, rsp))
	if err != nil {
		t.Fatalf("rsp is not on disk: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("rsp on disk=%d bytes; want %d bytes", len(got), len(want))
	}
	// teardownRSP has dropped the hashfs entry with the contents, so
	// hashfs reads the rsp from disk again.
	changed := []byte("obj/bar.o\n")
	if err := os.WriteFile(filepath.Join(root, rsp), changed, 0644); err != nil {
		t.Fatal(err)
	}
	got, err = hfs.ReadFile(ctx, root, path.Path(rsp))
	if err != nil {
		t.Fatalf("hfs.ReadFile(%q)=%v; want nil", rsp, err)
	}
	if !bytes.Equal(got, changed) {
		t.Errorf("hfs.ReadFile(%q)=%d bytes; want %d bytes from disk", rsp, len(got), len(changed))
	}
}

func TestTeardownRSP_KeepRSPOutput(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := hfs.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	if err := os.MkdirAll(filepath.Join(root, "out"), 0755); err != nil {
		t.Fatal(err)
	}
	b := &Builder{hashFS: hfs, keepRSP: true}
	const rsp = "out/foo.rsp"
	wantCmdHash := []byte("cmdhash")
	step := NewStepForTest(1, fakeStepDef{})
	step.cmd = &execute.Cmd{
		WorkspaceRoot:  root,
		RSPFile:        path.Path(rsp),
		RSPFileContent: []byte("obj/foo.o\n"),
		Outputs:        []path.Path{path.Path(rsp)},
	}
	if err := b.setupRSP(ctx, step); err != nil {
		t.Fatalf("setupRSP()=%v; want nil", err)
	}
	if err := hfs.WriteFile(ctx, root, path.Path(rsp), []byte("obj/foo.o\n"), false, time.Now(), wantCmdHash, nil); err != nil {
		t.Fatal(err)
	}
	b.teardownRSP(ctx, step)

	fi, err := hfs.Stat(ctx, root, path.Path(rsp))
	if err != nil {
		t.Fatalf("hfs.Stat(%q)=%v; want nil", rsp, err)
	}
	if !bytes.Equal(fi.CmdHash(), wantCmdHash) {
		t.Errorf("CmdHash()=%q; want %q", fi.CmdHash(), wantCmdHash)
	}
}

type rspCompleteStepDef struct {
	fakeStepDef
	rsp       path.Path
	onIsPhony func()
}

func (s *rspCompleteStepDef) Rspfile(context.Context) path.Path {
	return s.rsp
}

func (s *rspCompleteStepDef) IsPhony() bool {
	if s.onIsPhony != nil {
		s.onIsPhony()
	}
	return false
}

func TestRunStep_TeardownRSPBeforeComplete(t *testing.T) {
	ctx := t.Context()
	fakere := &reapitest.Fake{}
	env := newRacingTestEnv(t, fakere)
	outRel := path.Path("out/siso/out.txt")
	rspRel := path.Path("out/siso/shared.rsp")
	if err := os.MkdirAll(filepath.Join(env.dir, "out/siso"), 0755); err != nil {
		t.Fatal(err)
	}
	content := []byte("out")
	d := blob.FromBytes(digest.SHA256, string(outRel), content).Digest()
	if _, err := fakere.Put(ctx, content); err != nil {
		t.Fatal(err)
	}
	fakere.ExecuteFunc = func(_ *reapitest.Fake, _ *rpb.Action) (*rpb.ActionResult, error) {
		return &rpb.ActionResult{
			OutputFiles: []*rpb.OutputFile{{Path: "out.txt", Digest: d.Proto()}},
		}, nil
	}
	b := env.newBuilder(t, func(opts *Options) {
		opts.KeepRSP = true
	})
	b.stats = newStats(1)

	var step *Step
	hookCalled := false
	var diskAtComplete []byte
	var diskErr error
	var writeBErr error
	def := &rspCompleteStepDef{
		actionName: "gen",
		command:    "gen out.txt",
		outputs:    []path.Path{outRel},
		pure:       true,
		platform:   map[string]string{"container-image": "docker://ubuntu"},
		bindings:   map[string]string{"rspfile_content": "step-a"},
		rsp:        rspRel,
		onIsPhony: func() {
			if step == nil || step.releaseTime.IsZero() || hookCalled {
				return
			}
			hookCalled = true
			diskAtComplete, diskErr = os.ReadFile(filepath.Join(env.dir, string(rspRel)))
			writeBErr = env.hashFS.WriteFileInPlace(ctx, env.dir, rspRel, []byte("step-b"), false, time.Now(), nil, nil)
		},
	}

	waiter := NewStepForTest(2, fakeStepDef{})
	waiter.nwaits = 2
	b.plan = &plan{
		q:         make(chan *Step),
		npendings: 2,
		waits:     [][]*Step{nil, {waiter}},
	}
	step = &Step{
		state:   &stepState{},
		def:     def,
		outputs: []Target{1},
	}
	if err := b.runStep(ctx, step); err != nil {
		t.Fatalf("runStep()=%v; want nil", err)
	}
	if !hookCalled {
		t.Fatal("completeStep hook was not called")
	}
	if diskErr != nil || string(diskAtComplete) != "step-a" {
		t.Errorf("rsp on disk at completeStep=%q, %v; want %q, nil", diskAtComplete, diskErr, "step-a")
	}
	if writeBErr != nil {
		t.Fatalf("WriteFileInPlace(step-b)=%v; want nil", writeBErr)
	}
	if diskAfter, err := os.ReadFile(filepath.Join(env.dir, string(rspRel))); err != nil || string(diskAfter) != "step-a" {
		t.Errorf("rsp on disk after runStep=%q, %v; want %q, nil", diskAfter, err, "step-a")
	}
	got, err := env.hashFS.ReadFile(ctx, env.dir, rspRel)
	if err != nil || string(got) != "step-b" {
		t.Errorf("hashFS.ReadFile(%q)=%q, %v; want %q, nil", rspRel, got, err, "step-b")
	}
}
