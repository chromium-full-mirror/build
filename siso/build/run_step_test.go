// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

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

func TestRunStep_HandlerFlushCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	fakere := &reapitest.Fake{}
	env := newRacingTestEnv(t, fakere)

	b := env.newBuilder(t, nil)
	b.plan = &plan{closed: true}
	b.stats = newStats(1)

	outRel := path.Path("out/siso/obj/base/libbase.a")
	stampRel := path.Path("out/siso/obj/base/libbase.stamp")
	stepDef := fakeStepDef{
		actionName: "alink",
		command:    "ar rcsT obj/base/libbase.a",
		outputs:    []path.Path{outRel, stampRel},
		handle: func(ctx context.Context, cmd *execute.Cmd) error {
			if err := cmd.HashFS.WriteFile(ctx, cmd.WorkspaceRoot, outRel, []byte("!<thin>\nfoo.o\n"), false, time.Now(), cmd.CmdHash, cmd.EdgeHash); err != nil {
				return err
			}
			if err := cmd.HashFS.WriteFile(ctx, cmd.WorkspaceRoot, stampRel, nil, false, time.Now(), cmd.CmdHash, cmd.EdgeHash); err != nil {
				return err
			}
			cmd.SetActionResult(&rpb.ActionResult{ExitCode: 0}, false)
			// Cancel context right after handler exits, before runStep flushes outputs.
			cancel()
			return nil
		},
	}

	step := &Step{
		state: &stepState{},
		def:   stepDef,
	}
	err := b.runStep(ctx, step)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("runStep(ctx, step)=%v; want %v", err, context.Canceled)
	}

	checkCtx := t.Context()
	for _, rel := range []path.Path{outRel, stampRel} {
		if fi, err := env.hashFS.Stat(checkCtx, env.dir, rel); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Stat(%q) = %v, %v; want ErrNotExist", rel, fi, err)
		}
		full := filepath.ToSlash(filepath.Join(env.dir, string(rel)))
		if ent, ok := hashfs.StateMap(digest.SHA256, env.hashFS.State(checkCtx))[full]; ok {
			t.Errorf("State() contains canceled handler output %q = %v; want omitted", full, ent)
		}
	}
}

func TestHashFSWriteFilePersistedByReapiUploadAll(t *testing.T) {
	ctx := t.Context()
	fakere := &reapitest.Fake{}
	env := newRacingTestEnv(t, fakere)

	uploadedRel := path.Path("out/siso/obj/base/uploaded.a")
	foundRel := path.Path("out/siso/obj/base/found.a")
	foundContent := []byte("!<thin>\nalready_in_cas.o\n")
	if _, err := fakere.Put(ctx, foundContent); err != nil {
		t.Fatalf("fakere.Put: %v", err)
	}

	cmdhash := []byte("ar-cmdhash")
	if err := env.hashFS.WriteFile(ctx, env.dir, uploadedRel, []byte("!<thin>\nnew_blob.o\n"), false, time.Now(), cmdhash, nil); err != nil {
		t.Fatalf("WriteFile(uploaded): %v", err)
	}
	if err := env.hashFS.WriteFile(ctx, env.dir, foundRel, foundContent, false, time.Now(), cmdhash, nil); err != nil {
		t.Fatalf("WriteFile(found): %v", err)
	}

	ents, err := env.hashFS.Entries(ctx, env.dir, []path.Path{uploadedRel, foundRel})
	if err != nil {
		t.Fatalf("Entries: %v", err)
	}
	ds := blob.NewStore()
	for _, ent := range ents {
		ds.Set(ent.Data)
	}
	n, err := env.reclient.UploadAll(ctx, ds)
	if err != nil || n != 1 {
		t.Fatalf("UploadAll()=%d,%v; want 1,nil", n, err)
	}

	m := hashfs.StateMap(digest.SHA256, env.hashFS.State(ctx))
	for _, rel := range []path.Path{uploadedRel, foundRel} {
		full := filepath.ToSlash(filepath.Join(env.dir, string(rel)))
		ent := m[full]
		if ent == nil || ent.Local {
			t.Errorf("State()[%q] = %v; want non-nil with Local=false", full, ent)
		}
	}
}

type bindingSpyStepDef struct {
	fakeStepDef
	phony            bool
	events           *[]string
	bindingsReleased bool
	handleFn         func(context.Context, *execute.Cmd) error
	ensureRuleFn     func(context.Context)
}

func (s *bindingSpyStepDef) IsPhony() bool { return s.phony }

func (s *bindingSpyStepDef) EnsureRule(ctx context.Context) {
	if s.ensureRuleFn != nil {
		s.ensureRuleFn(ctx)
	}
}

func (s *bindingSpyStepDef) Binding(name string) string {
	if s.bindingsReleased {
		return ""
	}
	return s.fakeStepDef.Binding(name)
}

func (s *bindingSpyStepDef) HoldCommand() {}

func (s *bindingSpyStepDef) ReleaseCommand() {
	*s.events = append(*s.events, "ReleaseCommand")
}

func (s *bindingSpyStepDef) ReleaseBindings() {
	s.bindingsReleased = true
	*s.events = append(*s.events, "ReleaseBindings")
}

func (s *bindingSpyStepDef) Handle(ctx context.Context, cmd *execute.Cmd) error {
	if s.handleFn != nil {
		return s.handleFn(ctx, cmd)
	}
	return nil
}

type recordingStatusReporter struct {
	noopStatusReporter
	events           *[]string
	finishedBinding  string
	finishedCommand  string
	finishedBindingK string
}

func (r *recordingStatusReporter) BuildActionFinished(step *Step) {
	*r.events = append(*r.events, "BuildActionFinished")
	r.finishedCommand = step.Command()
	if r.finishedBindingK != "" {
		r.finishedBinding = step.Binding(r.finishedBindingK)
	}
}

func TestRunStep_ReleaseBindings(t *testing.T) {
	t.Run("normal_completion_order", func(t *testing.T) {
		ctx := t.Context()
		fakere := &reapitest.Fake{}
		env := newRacingTestEnv(t, fakere)

		content := []byte("built")
		outRel := "out/siso/out.txt"
		data := blob.FromBytes(digest.SHA256, outRel, content)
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

		var events []string
		reporter := &recordingStatusReporter{
			events:           &events,
			finishedBindingK: "custom",
		}
		b := env.newBuilder(t, func(opts *Options) {
			opts.Cache = cache
			opts.RECacheEnableRead = true
		})
		b.statusReporter = reporter
		b.plan = &plan{closed: true}
		b.stats = newStats(1)

		def := &bindingSpyStepDef{
			actionName: "gen",
			command:    "touch out.txt",
			outputs:    []path.Path{path.Path(outRel)},
			pure:       true,
			platform:   map[string]string{"container-image": "docker://ubuntu"},
			bindings:   map[string]string{"custom": "val"},
			events:     &events,
		}
		manifest := b.newStepManifest(ctx, def)
		seedCmd := newCmd(ctx, b, def, manifest)
		ds := blob.NewStore()
		actionDigest, err := seedCmd.Digest(ctx, ds)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.reclient.UploadAll(ctx, ds); err != nil {
			t.Fatal(err)
		}
		if err := env.cachestore.SetActionResult(ctx, actionDigest, &rpb.ActionResult{
			OutputFiles: []*rpb.OutputFile{{Path: "out.txt", Digest: data.Digest().Proto()}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := env.cachestore.SetContent(ctx, data.Digest(), "out.txt", content); err != nil {
			t.Fatal(err)
		}

		step := &Step{state: &stepState{}, def: def}
		if err := b.runStep(ctx, step); err != nil {
			t.Fatalf("runStep=%v; want nil", err)
		}
		if !step.metrics.Cached || step.metrics.Fallback {
			t.Fatalf("Cached=%t Fallback=%t; want true, false", step.metrics.Cached, step.metrics.Fallback)
		}
		wantEvents := []string{"BuildActionFinished", "ReleaseCommand", "ReleaseBindings"}
		if diff := cmp.Diff(wantEvents, events); diff != "" {
			t.Errorf("event order mismatch (-want +got):\n%s", diff)
		}
		if reporter.finishedBinding != "val" {
			t.Errorf("Binding during BuildActionFinished = %q; want %q", reporter.finishedBinding, "val")
		}
		if reporter.finishedCommand != "touch out.txt" {
			t.Errorf("Command during BuildActionFinished = %q; want %q", reporter.finishedCommand, "touch out.txt")
		}
	})

	t.Run("handler_completion", func(t *testing.T) {
		ctx := t.Context()
		env := newRacingTestEnv(t, &reapitest.Fake{})
		b := env.newBuilder(t, nil)
		b.plan = &plan{closed: true}
		b.stats = newStats(1)

		var events []string
		def := &bindingSpyStepDef{
			actionName: "gen",
			command:    "touch out/siso/gen.txt",
			outputs:    []path.Path{"out/siso/gen.txt"},
			events:     &events,
			handleFn: func(_ context.Context, cmd *execute.Cmd) error {
				cmd.SetActionResult(&rpb.ActionResult{}, false)
				return nil
			},
		}
		step := &Step{state: &stepState{}, def: def}
		if err := b.runStep(ctx, step); err != nil {
			t.Fatalf("runStep=%v; want nil", err)
		}
		wantEvents := []string{"ReleaseCommand", "ReleaseBindings"}
		if diff := cmp.Diff(wantEvents, events); diff != "" {
			t.Errorf("event order mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("skipped", func(t *testing.T) {
		ctx := t.Context()
		env := newRacingTestEnv(t, &reapitest.Fake{})
		b := env.newBuilder(t, nil)
		b.plan = &plan{closed: true}
		b.stats = newStats(1)

		var events []string
		def := &bindingSpyStepDef{
			actionName: "phony",
			outputs:    []path.Path{"out/siso/phony"},
			phony:      true,
			events:     &events,
		}
		step := &Step{state: &stepState{}, def: def}
		if err := b.runStep(ctx, step); err != nil {
			t.Fatalf("runStep=%v; want nil", err)
		}
		if !step.metrics.skip {
			t.Fatalf("step.metrics.skip = false; want true")
		}
		if def.bindingsReleased {
			t.Errorf("ReleaseBindings called for skipped step")
		}
	})

	t.Run("error", func(t *testing.T) {
		ctx := t.Context()
		env := newRacingTestEnv(t, &reapitest.Fake{})
		b := env.newBuilder(t, nil)
		b.plan = &plan{closed: true}
		b.stats = newStats(1)

		var events []string
		def := &bindingSpyStepDef{
			actionName: "gen",
			command:    "touch out/siso/gen.txt",
			outputs:    []path.Path{"out/siso/gen.txt"},
			events:     &events,
			handleFn: func(context.Context, *execute.Cmd) error {
				return errors.New("boom")
			},
		}
		step := &Step{state: &stepState{}, def: def}
		if err := b.runStep(ctx, step); err == nil {
			t.Fatalf("runStep=nil; want error")
		}
		if def.bindingsReleased {
			t.Errorf("ReleaseBindings called for failed step")
		}
	})

	t.Run("rebuild_manifest", func(t *testing.T) {
		ctx := t.Context()
		env := newRacingTestEnv(t, &reapitest.Fake{})
		b := env.newBuilder(t, func(opts *Options) {
			opts.RebuildManifest = "build.ninja"
		})
		b.plan = &plan{closed: true}
		b.stats = newStats(1)

		var events []string
		def := &bindingSpyStepDef{
			actionName: "gen",
			command:    "touch out/siso/gen.txt",
			outputs:    []path.Path{"out/siso/gen.txt"},
			events:     &events,
			handleFn: func(_ context.Context, cmd *execute.Cmd) error {
				cmd.SetActionResult(&rpb.ActionResult{}, false)
				return nil
			},
		}
		step := &Step{state: &stepState{}, def: def}
		if err := b.runStep(ctx, step); err != nil {
			t.Fatalf("runStep=%v; want nil", err)
		}
		if def.bindingsReleased {
			t.Errorf("ReleaseBindings called during RebuildManifest")
		}
	})

	t.Run("panic_before_ensure_rule", func(t *testing.T) {
		ctx := t.Context()
		env := newRacingTestEnv(t, &reapitest.Fake{})
		b := env.newBuilder(t, nil)
		b.plan = &plan{closed: true}
		b.stats = newStats(1)

		var events []string
		def := &bindingSpyStepDef{
			actionName: "gen",
			command:    "touch out/siso/gen.txt",
			outputs:    []path.Path{"out/siso/gen.txt"},
			events:     &events,
			ensureRuleFn: func(context.Context) {
				panic("simulated panic before EnsureRule completes")
			},
		}
		step := &Step{state: &stepState{}, def: def}
		var panicked any
		func() {
			defer func() { panicked = recover() }()
			_ = b.runStep(ctx, step)
		}()
		if panicked == nil {
			t.Fatalf("runStep did not panic")
		}
		if def.bindingsReleased {
			t.Errorf("ReleaseBindings called during panic unwinding")
		}
	})
}
