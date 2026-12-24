// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/execute/remoteexec"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
	"go.chromium.org/build/siso/reapi/reapitest"
	"go.chromium.org/build/siso/sync/semaphore"
)

type dirTreeTestStepDef struct {
	fakeStepDef
	own           []path.Path
	trees         []execute.DirTreeInput
	flat          []path.Path
	expands       *atomic.Int64
	onExpand      func()
	onDirTrees    func()
	onTriggerFlat func()
}

func (d dirTreeTestStepDef) String() string { return "dirTreeTestStepDef" }

func (d dirTreeTestStepDef) ExpandedTriggerInputs(context.Context) []path.Path {
	if d.onTriggerFlat != nil {
		d.onTriggerFlat()
	}
	return d.flat
}

func (d dirTreeTestStepDef) ExpandedTriggerDirTrees(context.Context, *execute.DirTreeState) ([]path.Path, []execute.DirTreeInput) {
	return d.own, d.trees
}

func (d dirTreeTestStepDef) ExpandedInputs(context.Context) []path.Path {
	if d.expands != nil {
		d.expands.Add(1)
	}
	if d.onExpand != nil {
		d.onExpand()
	}
	return d.flat
}

func (d dirTreeTestStepDef) ExpandedDirTrees(context.Context, *execute.DirTreeState) ([]path.Path, []execute.DirTreeInput) {
	if d.onDirTrees != nil {
		d.onDirTrees()
	}
	return d.own, d.trees
}

type dirTreeLookupStore struct {
	mu      sync.Mutex
	digests []digest.Digest
	results map[digest.Digest]*rpb.ActionResult
	onGet   func()
}

func (s *dirTreeLookupStore) GetActionResult(_ context.Context, d digest.Digest) (*rpb.ActionResult, error) {
	s.mu.Lock()
	s.digests = append(s.digests, d)
	r := s.results[d]
	fn := s.onGet
	s.mu.Unlock()
	if fn != nil {
		fn()
	}
	if r != nil {
		return r, nil
	}
	return nil, status.Error(codes.NotFound, "not found")
}

func (s *dirTreeLookupStore) SetActionResult(context.Context, digest.Digest, *rpb.ActionResult) error {
	return nil
}

func (s *dirTreeLookupStore) GetContent(context.Context, digest.Digest, string) ([]byte, error) {
	return nil, status.Error(codes.NotFound, "not found")
}

func (s *dirTreeLookupStore) SetContent(context.Context, digest.Digest, string, []byte) error {
	return nil
}

func (s *dirTreeLookupStore) HasContent(context.Context, digest.Digest) bool { return false }

func (s *dirTreeLookupStore) Source(context.Context, digest.Digest, string) blob.Source { return nil }

func buildTestDirTreeFixture(tb testing.TB) (dir string, hfs *hashfs.HashFS, own []path.Path, tcTree execute.DirTreeInput, flat []path.Path) {
	tb.Helper()
	ctx := tb.Context()
	dir, err := filepath.EvalSymlinks(tb.TempDir())
	if err != nil {
		tb.Fatal(err)
	}
	write := func(f string) {
		tb.Helper()
		full := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("data:"+f), 0644); err != nil {
			tb.Fatal(err)
		}
	}
	var tcPaths []path.Path
	for i := range 25 {
		f := fmt.Sprintf("prebuilts/clang/lib/d%d/h%d.h", i%4, i)
		write(f)
		tcPaths = append(tcPaths, path.Path(f))
	}
	own = []path.Path{"src/a.cc", "src/b.h"}
	for _, f := range own {
		write(string(f))
	}
	write("src/c.h")
	hfs, err = hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		_ = hfs.Close(context.WithoutCancel(tb.Context()))
	})
	if err := hfs.WaitReady(ctx); err != nil {
		tb.Fatal(err)
	}
	ents, err := hfs.Entries(ctx, dir, tcPaths)
	if err != nil {
		tb.Fatal(err)
	}
	node, err := merkletree.BuildDirNode(ents)
	if err != nil {
		tb.Fatal(err)
	}
	tcTree = execute.DirTreeInput{Key: "tc", Name: "tc", Node: node}
	flat = append(slices.Clone(own), tcPaths...)
	return dir, hfs, own, tcTree, flat
}

func TestBuilderDirTreeDefaultAndKillSwitch(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hfs.Close(context.WithoutCancel(ctx)) })
	reclient := reapitest.New(ctx, t, &reapitest.Fake{})
	t.Cleanup(func() { _ = reclient.Close() })
	opts := Options{
		Path:        NewPath(dir, "out/Default"),
		HashFS:      hfs,
		REAPIClient: reclient,
	}

	SetExperimentForTest("")
	t.Cleanup(func() { SetExperimentForTest("") })
	for _, env := range []string{
		"SISO_DISABLE_DIRTREE", "SISO_DISABLE_INPUT_GROUPS", "SISO_DISABLE_ACTION_INPUT_GROUPS",
		"SISO_VERIFY_DIRTREE", "SISO_VERIFY_INPUT_GROUPS",
	} {
		t.Setenv(env, "")
	}

	verifySecondCall := func(t *testing.T, s *execute.DirTreeState) bool {
		t.Helper()
		trees := []execute.DirTreeInput{{Key: "k", Name: "tc"}}
		fin, ver, err := s.BeginVerify(ctx, execute.DirTreeKey, trees)
		if err != nil || !ver {
			t.Fatalf("first BeginVerify = (%t, %v); want (true, nil)", ver, err)
		}
		fin(true, true)
		fin2, ver2, err := s.BeginVerify(ctx, execute.DirTreeKey, trees)
		if err != nil {
			t.Fatalf("second BeginVerify: %v", err)
		}
		if ver2 {
			fin2(true, true)
		}
		return ver2
	}

	b, err := New(ctx, fakeGraph{}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if b.dirTrees == nil {
		t.Fatalf("default Builder.New: dirTrees=nil; want non-nil")
	}
	if verifySecondCall(t, b.dirTrees) {
		t.Errorf("default Builder.New: second BeginVerify=true; want sampled (false)")
	}

	for _, env := range []string{"SISO_DISABLE_DIRTREE", "SISO_DISABLE_INPUT_GROUPS", "SISO_DISABLE_ACTION_INPUT_GROUPS"} {
		t.Run(env, func(t *testing.T) {
			t.Setenv(env, "1")
			bOff, err := New(ctx, fakeGraph{}, opts)
			if err != nil {
				t.Fatal(err)
			}
			if bOff.dirTrees != nil {
				t.Errorf("%s=1: dirTrees!=nil; want nil", env)
			}
		})
	}
	t.Run("experiment_disable_dirtree", func(t *testing.T) {
		SetExperimentForTest("disable-dirtree")
		t.Cleanup(func() { SetExperimentForTest("") })
		bOff, err := New(ctx, fakeGraph{}, opts)
		if err != nil {
			t.Fatal(err)
		}
		if bOff.dirTrees != nil {
			t.Errorf("disable-dirtree experiment: dirTrees!=nil; want nil")
		}
	})

	for _, env := range []string{"SISO_VERIFY_DIRTREE", "SISO_VERIFY_INPUT_GROUPS"} {
		t.Run(env, func(t *testing.T) {
			t.Setenv(env, "1")
			bVer, err := New(ctx, fakeGraph{}, opts)
			if err != nil {
				t.Fatal(err)
			}
			if bVer.dirTrees == nil || !verifySecondCall(t, bVer.dirTrees) {
				t.Errorf("%s=1: verifyAll not active", env)
			}
		})
	}
	t.Run("experiment_verify_dirtree", func(t *testing.T) {
		SetExperimentForTest("verify-dirtree")
		t.Cleanup(func() { SetExperimentForTest("") })
		bVer, err := New(ctx, fakeGraph{}, opts)
		if err != nil {
			t.Fatal(err)
		}
		if bVer.dirTrees == nil || !verifySecondCall(t, bVer.dirTrees) {
			t.Errorf("verify-dirtree experiment: verifyAll not active")
		}
	})
}

func TestComputeLookupKeyWithDirTrees(t *testing.T) {
	SetExperimentForTest("expand-phony-trigger-inputs")
	t.Cleanup(func() { SetExperimentForTest("") })

	ctx := t.Context()
	dir, hfs, own, tcTree, flat := buildTestDirTreeFixture(t)

	newStep := func(def StepDef) *Step {
		return &Step{
			def: def,
			cmd: &execute.Cmd{
				ID:            "step",
				Args:          []string{"clang", "-c", "src/a.cc"},
				WorkspaceRoot: dir,
				WorkDir:       "out",
				HashFS:        hfs,
			},
		}
	}
	flatKey := func(inputs []path.Path) string {
		t.Helper()
		c := newStep(nil).cmd
		c.Inputs = inputs
		c.Pure = true
		d, err := c.Digest(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		return d.String()
	}

	t.Run("equal_and_verified_once", func(t *testing.T) {
		dtc := execute.NewDirTreeState("out", false)
		rt := reapiTwoPhaseCaching{b: &Builder{dirTrees: dtc}}
		def := dirTreeTestStepDef{own: own, trees: []execute.DirTreeInput{tcTree}, flat: flat}
		want := flatKey(flat)
		for i := range 20 {
			got, err := rt.ComputeLookupKey(ctx, newStep(def))
			if err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Fatalf("key %d = %s; want %s", i, got, want)
			}
		}
		st := dtc.Stats()
		if st.Key.Used != 20 || st.Key.Verified != 1 || st.Key.Mismatches != 0 || dtc.Broken() {
			t.Errorf("stats = %+v broken=%t; want used=20 verified=1 mismatches=0 broken=false", st, dtc.Broken())
		}
	})

	t.Run("fallbacks_dont_use_first_verifications", func(t *testing.T) {
		dtc := execute.NewDirTreeState("out", false)
		rt := reapiTwoPhaseCaching{b: &Builder{dirTrees: dtc}}
		def := dirTreeTestStepDef{own: own, trees: []execute.DirTreeInput{tcTree}, flat: flat}
		want := flatKey(flat)
		for i := range 10 {
			step := newStep(def)
			step.cmd.UseSystemInput = true
			got, err := rt.ComputeLookupKey(ctx, step)
			if err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Fatalf("fallback key %d = %s; want %s", i, got, want)
			}
		}
		if st := dtc.Stats(); st.Key.Verified != 0 || st.Key.Used != 0 || st.Key.Fallbacks != 10 {
			t.Errorf("after fallbacks: %+v; want verified=0 used=0 fallbacks=10", st)
		}
		for range 5 {
			if _, err := rt.ComputeLookupKey(ctx, newStep(def)); err != nil {
				t.Fatal(err)
			}
		}
		if st := dtc.Stats(); st.Key.Verified != 1 || st.Key.Used != 5 {
			t.Errorf("after normal uses: %+v; want verified=1 used=5", st)
		}
	})

	t.Run("expansion_mismatch", func(t *testing.T) {
		dtc := execute.NewDirTreeState("out", false)
		rt := reapiTwoPhaseCaching{b: &Builder{dirTrees: dtc}}
		def := dirTreeTestStepDef{own: []path.Path{"src/a.cc"}, trees: []execute.DirTreeInput{tcTree}, flat: flat}
		want := flatKey(flat)
		for i := range 3 {
			got, err := rt.ComputeLookupKey(ctx, newStep(def))
			if err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Fatalf("key %d = %s; want flat %s", i, got, want)
			}
		}
		if st := dtc.Stats(); st.Key.Mismatches != 1 || !dtc.Broken() {
			t.Errorf("stats = %+v broken=%t; want mismatches=1 broken=true", st, dtc.Broken())
		}
		// Another Builder's DirTreeState stays healthy.
		odtc := execute.NewDirTreeState("out", false)
		ort := reapiTwoPhaseCaching{b: &Builder{dirTrees: odtc}}
		gdef := dirTreeTestStepDef{own: own, trees: []execute.DirTreeInput{tcTree}, flat: flat}
		if _, err := ort.ComputeLookupKey(ctx, newStep(gdef)); err != nil {
			t.Fatal(err)
		}
		if st := odtc.Stats(); st.Key.Used != 1 || odtc.Broken() {
			t.Errorf("other builder: stats=%+v broken=%t; want used=1 broken=false", st, odtc.Broken())
		}
	})

	t.Run("canceled_first_verifier_retries_on_next_step", func(t *testing.T) {
		dtc := execute.NewDirTreeState("out", false)
		rt := reapiTwoPhaseCaching{b: &Builder{dirTrees: dtc}}
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		badDef := dirTreeTestStepDef{
			own:           []path.Path{"src/a.cc"},
			trees:         []execute.DirTreeInput{tcTree},
			flat:          flat,
			onTriggerFlat: cancel,
		}
		if _, err := rt.ComputeLookupKey(cctx, newStep(badDef)); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled first key err = %v; want context.Canceled", err)
		}
		if st := dtc.Stats(); st.Key.Verified != 0 || dtc.Broken() {
			t.Fatalf("after canceled verify: stats=%+v broken=%t; want verified=0 broken=false", st, dtc.Broken())
		}
		// Next live step must claim verification and detect the mismatch.
		badDef.onTriggerFlat = nil
		got, err := rt.ComputeLookupKey(ctx, newStep(badDef))
		if err != nil {
			t.Fatal(err)
		}
		if want := flatKey(flat); got != want {
			t.Errorf("key %s; want flat %s", got, want)
		}
		if st := dtc.Stats(); st.Key.Verified != 1 || st.Key.Mismatches != 1 || !dtc.Broken() {
			t.Errorf("after live retry: stats=%+v broken=%t; want verified=1 mismatches=1 broken=true", st, dtc.Broken())
		}
	})

	t.Run("broken_after_entry_check", func(t *testing.T) {
		dtc := execute.NewDirTreeState("out", false)
		def := dirTreeTestStepDef{own: []path.Path{"src/a.cc"}, trees: []execute.DirTreeInput{tcTree}, flat: flat}
		step := newStep(def)
		pcmd := cloneForLookupKey(step.cmd)
		dtc.ReportMismatch(ctx, execute.DirTreeKey, "other", nil, digest.Digest{Hash: "a"}, digest.Digest{Hash: "b"})
		got, err := lookupKeyWithDirTrees(ctx, dtc, step, pcmd, def.own, def.trees)
		if err != nil {
			t.Fatal(err)
		}
		if want := flatKey(flat); got != want {
			t.Errorf("key %s; want flat %s", got, want)
		}
		if st := dtc.Stats(); st.Key.Mismatches != 1 {
			t.Errorf("mismatches = %d; want 1 (no duplicate report)", st.Key.Mismatches)
		}
	})

	t.Run("ignores_tree_inputs", func(t *testing.T) {
		dtc := execute.NewDirTreeState("out", false)
		rt := reapiTwoPhaseCaching{b: &Builder{dirTrees: dtc}}
		def := dirTreeTestStepDef{own: own, trees: []execute.DirTreeInput{tcTree}, flat: flat}
		step := newStep(def)
		want, err := rt.ComputeLookupKey(ctx, step)
		if err != nil {
			t.Fatal(err)
		}
		ds := blob.NewStore()
		subTree := merkletree.New(digest.SHA256, ds)
		if err := subTree.Set(merkletree.Entry{
			Name: "limits.h",
			Data: blob.FromBytes(digest.SHA256, "limits.h", []byte(`#define PATH_MAX 4096
`)),
		}); err != nil {
			t.Fatal(err)
		}
		subDigest, err := subTree.Build(ctx)
		if err != nil {
			t.Fatal(err)
		}
		step.cmd.TreeInputs = []merkletree.TreeEntry{{Name: "prebuilts/glibc/include", Digest: subDigest, Store: ds}}
		got, err := rt.ComputeLookupKey(ctx, step)
		if err != nil {
			t.Fatal(err)
		}
		if got != want || len(step.cmd.TreeInputs) != 1 {
			t.Errorf("got=%q want=%q len(TreeInputs)=%d", got, want, len(step.cmd.TreeInputs))
		}
		if st := dtc.Stats(); st.Key.Used != 2 || st.Key.Fallbacks != 0 || st.Key.Mismatches != 0 || dtc.Broken() {
			t.Errorf("stats = %+v broken=%t", st, dtc.Broken())
		}
	})

	t.Run("nil_state_falls_back_to_flat", func(t *testing.T) {
		rt := reapiTwoPhaseCaching{b: &Builder{dirTrees: nil}}
		def := dirTreeTestStepDef{own: own, trees: []execute.DirTreeInput{tcTree}, flat: flat}
		want := flatKey(flat)
		got, err := rt.ComputeLookupKey(ctx, newStep(def))
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("key %s; want flat %s", got, want)
		}
	})
}

func TestActionDirTrees(t *testing.T) {
	ctx := t.Context()
	dir, hfs, own, tcTree, flat := buildTestDirTreeFixture(t)

	newBuilder := func(t *testing.T, store *dirTreeLookupStore) *Builder {
		t.Helper()
		cache, err := NewCache(ctx, CacheOptions{Store: store, EnableRead: true})
		if err != nil {
			t.Fatal(err)
		}
		return &Builder{
			path:              NewPath(dir, "out"),
			hashFS:            hfs,
			dirTrees:          execute.NewDirTreeState("out", false),
			cache:             cache,
			cacheSema:         semaphore.NewPrioritized("test-cache", 4),
			preprocSema:       semaphore.NewPrioritized("test-preproc", 4),
			reCacheEnableRead: true,
			remoteExec:        &remoteexec.RemoteExec{},
			statusReporter:    noopStatusReporter{},
			start:             time.Now(),
		}
	}
	hitResult := &rpb.ActionResult{
		ExitCode: 0,
		OutputFiles: []*rpb.OutputFile{
			{
				Path:   "out/a.o",
				Digest: blob.FromBytes(digest.SHA256, "a.o", []byte("obj")).Digest().Proto(),
			},
		},
	}
	newStep := func(def StepDef, outputs ...path.Path) *Step {
		if len(outputs) == 0 {
			outputs = []path.Path{"out/a.o"}
		}
		cmd := &execute.Cmd{
			ID:            "cc",
			Args:          []string{"clang", "-c", "src/a.cc", "-o", "out/a.o"},
			WorkspaceRoot: dir,
			WorkDir:       ".",
			Pure:          true,
			HashFS:        hfs,
			Platform:      map[string]string{"container-image": "docker://x"},
			Inputs:        []path.Path{"src/a.cc"},
			Outputs:       outputs,
		}
		cmd.InitOutputs()
		return &Step{
			def:            def,
			cmd:            cmd,
			outputPaths:    path.Strings(outputs),
			startReported:  new(sync.Once),
			finishReported: new(sync.Once),
			state:          &stepState{},
		}
	}
	flatDigest := func(t *testing.T, b *Builder, def StepDef, outputs ...path.Path) digest.Digest {
		t.Helper()
		step := newStep(def, outputs...)
		ensureExpanded(ctx, b, step)
		d, err := step.cmd.Digest(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}

	t.Run("lookup_miss_expands_for_exec", func(t *testing.T) {
		store := &dirTreeLookupStore{results: map[digest.Digest]*rpb.ActionResult{}}
		b := newBuilder(t, store)
		expands := new(atomic.Int64)
		def := dirTreeTestStepDef{own: own, trees: []execute.DirTreeInput{tcTree}, flat: flat, expands: expands}
		want := flatDigest(t, b, def)
		expands.Store(0)
		store.digests = nil

		const n = 10
		var expandedAtLookup []bool
		for range n {
			step := newStep(def)
			store.onGet = func() { expandedAtLookup = append(expandedAtLookup, step.depsExpanded) }
			if err := preprocCmd(ctx, b, step); err != nil {
				t.Fatal(err)
			}
			if step.dirTreeInputs == nil || step.depsExpanded || !slices.Equal(step.cmd.Inputs, []path.Path{"src/a.cc"}) {
				t.Fatalf("after preproc: dirTreeInputs=%v depsExpanded=%t inputs=%q", step.dirTreeInputs, step.depsExpanded, step.cmd.Inputs)
			}
			if got, wantN := step.numInputs(), len(own)+tcTree.Node.LeafCount(); got != wantN {
				t.Errorf("numInputs=%d; want %d", got, wantN)
			}
			if err := b.execRemoteCache(ctx, step); status.Code(err) != codes.NotFound {
				t.Fatalf("execRemoteCache = %v; want NotFound", err)
			}
			if !step.depsExpanded || step.dirTreeInputs != nil || len(step.cmd.Inputs) != len(flat) {
				t.Errorf("after miss: depsExpanded=%t dirTreeInputs=%v len(inputs)=%d", step.depsExpanded, step.dirTreeInputs, len(step.cmd.Inputs))
			}
		}
		for i, d := range store.digests {
			if d != want {
				t.Errorf("lookup %d: digest %s; want flat %s", i, d, want)
			}
		}
		for i, expanded := range expandedAtLookup {
			if wantExp := i == 0; expanded != wantExp {
				t.Errorf("lookup %d: expanded=%t; want %t", i, expanded, wantExp)
			}
		}
		if st := b.dirTrees.Stats(); st.ActionSteps != n || st.Action.Used != n || st.Action.Verified != 1 || st.ActionExpanded != n || expands.Load() != n {
			t.Errorf("stats = %+v expands=%d", st, expands.Load())
		}
	})

	t.Run("fallback", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("uses symlinks")
		}
		if err := os.Symlink("a.cc", filepath.Join(dir, "src/fb_link.cc")); err != nil {
			t.Fatal(err)
		}
		store := &dirTreeLookupStore{}
		b := newBuilder(t, store)
		fbOwn := append(slices.Clone(own), "src/fb_link.cc", "src/../src/c.h")
		fbFlat := append(slices.Clone(fbOwn), flat[len(own):]...)
		def := dirTreeTestStepDef{own: fbOwn, trees: []execute.DirTreeInput{tcTree}, flat: fbFlat}
		want := flatDigest(t, b, def)
		step := newStep(def)
		if err := preprocCmd(ctx, b, step); err != nil {
			t.Fatal(err)
		}
		if err := b.actionDigestWithDirTrees(ctx, step); err != nil {
			t.Fatal(err)
		}
		if !step.depsExpanded || !step.cmd.ActionDigest().IsZero() {
			t.Errorf("after fallback: depsExpanded=%t actionDigest=%s", step.depsExpanded, step.cmd.ActionDigest())
		}
		if got, err := step.cmd.Digest(ctx, nil); err != nil || got != want {
			t.Errorf("flat digest = %s, %v; want %s", got, err, want)
		}
		if st := b.dirTrees.Stats(); st.Action.Fallbacks != 1 || st.Action.Used != 0 || st.ActionExpanded != 1 {
			t.Errorf("stats = %+v; want fb=1 used=0 expanded=1", st)
		}
	})

	t.Run("own_symlink", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("uses symlinks")
		}
		if err := os.Symlink("c.h", filepath.Join(dir, "src/sym_c.h")); err != nil {
			t.Fatal(err)
		}
		store := &dirTreeLookupStore{}
		b := newBuilder(t, store)
		symOwn := append(slices.Clone(own), "src/sym_c.h")
		symFlat := append(slices.Clone(symOwn), flat[len(own):]...)
		def := dirTreeTestStepDef{own: symOwn, trees: []execute.DirTreeInput{tcTree}, flat: symFlat}
		want := flatDigest(t, b, def)
		for range 10 {
			step := newStep(def)
			if err := preprocCmd(ctx, b, step); err != nil {
				t.Fatal(err)
			}
			if err := b.actionDigestWithDirTrees(ctx, step); err != nil {
				t.Fatal(err)
			}
			if got, err := step.cmd.Digest(ctx, nil); err != nil || got != want {
				t.Errorf("digest = %s, %v; want %s", got, err, want)
			}
		}
		if st := b.dirTrees.Stats(); st.Action.Used != 10 || st.Action.Fallbacks != 0 || st.Action.Mismatches != 0 {
			t.Errorf("stats = %+v; want used=10", st)
		}
	})

	t.Run("hit_and_missing_output", func(t *testing.T) {
		store := &dirTreeLookupStore{results: map[digest.Digest]*rpb.ActionResult{}}
		b := newBuilder(t, store)
		expands := new(atomic.Int64)
		def := dirTreeTestStepDef{
			pure:    true,
			outputs: []path.Path{"out/a.o", "out/b.o"},
			own:     own,
			trees:   []execute.DirTreeInput{tcTree},
			flat:    flat,
			expands: expands,
		}
		store.results[flatDigest(t, b, def, "out/a.o")] = hitResult
		store.results[flatDigest(t, b, def, "out/a.o", "out/b.o")] = hitResult
		expands.Store(0)

		const n = 10
		for i := range n {
			step := newStep(def, "out/a.o")
			if err := preprocCmd(ctx, b, step); err != nil {
				t.Fatal(err)
			}
			if err := b.execRemoteCache(ctx, step); err != nil {
				t.Fatalf("iter %d: execRemoteCache: %v", i, err)
			}
			if wantExp := i == 0; step.depsExpanded != wantExp {
				t.Errorf("iter %d: depsExpanded=%t; want %t", i, step.depsExpanded, wantExp)
			}
			if got, wantN := step.metrics.Inputs, step.numInputs(); got != wantN {
				t.Errorf("iter %d: metrics.Inputs=%d; want %d", i, got, wantN)
			}
		}
		if expands.Load() != 1 {
			t.Errorf("ExpandedInputs calls = %d; want 1", expands.Load())
		}
		// Hit missing declared out/b.o fails and expands inputs (and clones).
		step := newStep(def, "out/a.o", "out/b.o")
		if err := preprocCmd(ctx, b, step); err != nil {
			t.Fatal(err)
		}
		if err := b.execRemoteCache(ctx, step); err == nil {
			t.Fatalf("execRemoteCache with missing output: nil error; want error")
		}
		if !step.depsExpanded || step.dirTreeInputs != nil {
			t.Errorf("after hit error: depsExpanded=%t dirTreeInputs=%v", step.depsExpanded, step.dirTreeInputs)
		}
		if clone := step.Clone(); clone.dirTreeInputs != nil || !clone.depsExpanded {
			t.Errorf("clone after hit error: depsExpanded=%t dirTreeInputs=%v", clone.depsExpanded, clone.dirTreeInputs)
		}
		if st := b.dirTrees.Stats(); st.ActionExpanded != 2 {
			t.Errorf("stats = %+v; want ActionExpanded=2", st)
		}
	})

	t.Run("distinct_num_inputs_on_overlap", func(t *testing.T) {
		store := &dirTreeLookupStore{results: map[digest.Digest]*rpb.ActionResult{}}
		b := newBuilder(t, store)
		// Repeat a file from tcTree inside own so naive len(own)+LeafCount would overcount.
		overlapOwn := append(slices.Clone(own), flat[len(own)])
		def := dirTreeTestStepDef{own: overlapOwn, trees: []execute.DirTreeInput{tcTree}, flat: flat}
		store.results[flatDigest(t, b, def)] = hitResult
		for i := range 2 {
			step := newStep(def)
			if err := preprocCmd(ctx, b, step); err != nil {
				t.Fatal(err)
			}
			if err := b.execRemoteCache(ctx, step); err != nil {
				t.Fatalf("iter %d: execRemoteCache: %v", i, err)
			}
			if step.metrics.Inputs != len(flat) {
				t.Errorf("iter %d: metrics.Inputs=%d; want distinct %d", i, step.metrics.Inputs, len(flat))
			}
		}
	})

	t.Run("preproc_canceled_during_prepare_does_not_expand", func(t *testing.T) {
		b := newBuilder(t, &dirTreeLookupStore{})
		expands := new(atomic.Int64)
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		def := dirTreeTestStepDef{own: own, trees: []execute.DirTreeInput{tcTree}, flat: flat, expands: expands, onDirTrees: cancel}
		step := newStep(def)
		if err := preprocCmd(cctx, b, step); !errors.Is(err, context.Canceled) {
			t.Fatalf("preprocCmd err = %v; want context.Canceled", err)
		}
		if expands.Load() != 0 || step.depsExpanded || step.dirTreeInputs != nil {
			t.Errorf("after cancel in prepareDirTrees: expands=%d depsExpanded=%t dirTreeInputs=%v; want 0, false, nil", expands.Load(), step.depsExpanded, step.dirTreeInputs)
		}
	})

	t.Run("concurrent_first_use_blocks_unverified_window", func(t *testing.T) {
		store := &dirTreeLookupStore{results: map[digest.Digest]*rpb.ActionResult{}}
		b := newBuilder(t, store)
		// Poison the cache with the WRONG DirTree digest (missing src/b.h).
		badDef := dirTreeTestStepDef{own: []path.Path{"src/a.cc"}, trees: []execute.DirTreeInput{tcTree}, flat: flat}
		wrongStep := newStep(badDef)
		wrongDigest, _, ok, err := wrongStep.cmd.DigestWithDirTrees(ctx, badDef.own, badDef.trees, nil, execute.DirTreeAction)
		if err != nil || !ok {
			t.Fatalf("wrongDigest: ok=%t err=%v", ok, err)
		}
		store.results[wrongDigest] = hitResult

		inExpand := make(chan struct{})
		releaseExpand := make(chan struct{})
		var paused atomic.Bool
		badDef.onExpand = func() {
			if paused.CompareAndSwap(false, true) {
				close(inExpand)
				<-releaseExpand
			}
		}

		var wg sync.WaitGroup
		step0 := newStep(badDef)
		if err := preprocCmd(ctx, b, step0); err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			_ = b.execRemoteCache(ctx, step0)
		})
		<-inExpand

		var wrongHits atomic.Int64
		for range 4 {
			st := newStep(badDef)
			if err := preprocCmd(ctx, b, st); err != nil {
				t.Fatal(err)
			}
			wg.Go(func() {
				if err := b.execRemoteCache(ctx, st); err == nil {
					wrongHits.Add(1)
				}
			})
		}
		close(releaseExpand)
		wg.Wait()
		if wrongHits.Load() != 0 {
			t.Errorf("concurrent steps accepted %d unverified poisoned cache hits; want 0", wrongHits.Load())
		}
		if !b.dirTrees.Broken() || b.dirTrees.Stats().Action.Mismatches != 1 {
			t.Errorf("broken=%t stats=%+v; want broken=true mismatches=1", b.dirTrees.Broken(), b.dirTrees.Stats())
		}
	})

	t.Run("mismatch_disables_dirtree", func(t *testing.T) {
		store := &dirTreeLookupStore{results: map[digest.Digest]*rpb.ActionResult{}}
		b := newBuilder(t, store)
		def := dirTreeTestStepDef{own: []path.Path{"src/a.cc"}, trees: []execute.DirTreeInput{tcTree}, flat: flat}
		want := flatDigest(t, b, def)
		store.results[want] = hitResult
		step := newStep(def)
		if err := preprocCmd(ctx, b, step); err != nil {
			t.Fatal(err)
		}
		if err := b.execRemoteCache(ctx, step); err != nil {
			t.Fatalf("execRemoteCache after mismatch = %v; want hit with flat digest", err)
		}
		if !b.dirTrees.Broken() || b.dirTrees.Stats().Action.Mismatches != 1 {
			t.Fatalf("broken=%t stats=%+v", b.dirTrees.Broken(), b.dirTrees.Stats())
		}
		// Subsequent steps expand directly without DirTree.
		step2 := newStep(def)
		if err := preprocCmd(ctx, b, step2); err != nil {
			t.Fatal(err)
		}
		if step2.dirTreeInputs != nil || !step2.depsExpanded {
			t.Errorf("after mismatch: dirTreeInputs=%v depsExpanded=%t", step2.dirTreeInputs, step2.depsExpanded)
		}
	})

	t.Run("canceled", func(t *testing.T) {
		b := newBuilder(t, &dirTreeLookupStore{})
		def := dirTreeTestStepDef{own: own, trees: []execute.DirTreeInput{tcTree}, flat: flat}
		step := newStep(def)
		if err := preprocCmd(ctx, b, step); err != nil {
			t.Fatal(err)
		}
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if err := b.actionDigestWithDirTrees(cctx, step); !errors.Is(err, context.Canceled) {
			t.Errorf("err=%v; want %v", err, context.Canceled)
		}
		if d := step.cmd.ActionDigest(); !d.IsZero() {
			t.Errorf("action digest %s after cancel; want zero", d)
		}
	})

	t.Run("broken", func(t *testing.T) {
		b := newBuilder(t, &dirTreeLookupStore{})
		def := dirTreeTestStepDef{own: own, trees: []execute.DirTreeInput{tcTree}, flat: flat}
		want := flatDigest(t, b, def)
		step := newStep(def)
		if err := preprocCmd(ctx, b, step); err != nil {
			t.Fatal(err)
		}
		b.dirTrees.ReportMismatch(ctx, execute.DirTreeKey, "other", nil, digest.Digest{Hash: "a"}, digest.Digest{Hash: "b"})
		if err := b.actionDigestWithDirTrees(ctx, step); err != nil {
			t.Fatal(err)
		}
		if !step.depsExpanded || step.dirTreeInputs != nil {
			t.Errorf("depsExpanded=%t dirTreeInputs=%v", step.depsExpanded, step.dirTreeInputs)
		}
		if st := b.dirTrees.Stats(); st.Action.Used != 0 || st.Action.Fallbacks != 0 || st.ActionExpanded != 1 {
			t.Errorf("stats = %+v; want used=0 fb=0 expanded=1", st)
		}
		if got, err := step.cmd.Digest(ctx, nil); err != nil || got != want {
			t.Errorf("digest = %s, %v; want %s", got, err, want)
		}
	})

	t.Run("broken_canceled", func(t *testing.T) {
		b := newBuilder(t, &dirTreeLookupStore{})
		def := dirTreeTestStepDef{own: own, trees: []execute.DirTreeInput{tcTree}, flat: flat}
		step := newStep(def)
		if err := preprocCmd(ctx, b, step); err != nil {
			t.Fatal(err)
		}
		b.dirTrees.ReportMismatch(ctx, execute.DirTreeKey, "other", nil, digest.Digest{Hash: "a"}, digest.Digest{Hash: "b"})
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if err := b.actionDigestWithDirTrees(cctx, step); !errors.Is(err, context.Canceled) {
			t.Errorf("err=%v; want %v", err, context.Canceled)
		}
		if step.depsExpanded || step.dirTreeInputs == nil {
			t.Errorf("depsExpanded=%t dirTreeInputs=%v; want unexpanded", step.depsExpanded, step.dirTreeInputs)
		}
	})

	t.Run("verification_canceled", func(t *testing.T) {
		b := newBuilder(t, &dirTreeLookupStore{})
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		def := dirTreeTestStepDef{own: []path.Path{"src/a.cc"}, trees: []execute.DirTreeInput{tcTree}, flat: flat, onExpand: cancel}
		step := newStep(def)
		if err := preprocCmd(ctx, b, step); err != nil {
			t.Fatal(err)
		}
		b.cache.sema = nil
		if err := b.actionDigestWithDirTrees(cctx, step); !errors.Is(err, context.Canceled) {
			t.Errorf("err=%v; want %v", err, context.Canceled)
		}
		if d := step.cmd.ActionDigest(); !d.IsZero() {
			t.Errorf("action digest %s after cancel; want zero", d)
		}
		if st := b.dirTrees.Stats(); st.Action.Verified != 0 || b.dirTrees.Broken() {
			t.Fatalf("after canceled verify: stats=%+v broken=%t; want verified=0 broken=false", st, b.dirTrees.Broken())
		}
		// Next live step must claim verification and catch the mismatch.
		def.onExpand = nil
		step2 := newStep(def)
		if err := preprocCmd(ctx, b, step2); err != nil {
			t.Fatal(err)
		}
		if err := b.actionDigestWithDirTrees(ctx, step2); err != nil {
			t.Fatal(err)
		}
		if st := b.dirTrees.Stats(); st.Action.Verified != 1 || st.Action.Mismatches != 1 || !b.dirTrees.Broken() {
			t.Errorf("after live retry: stats=%+v broken=%t; want verified=1 mismatches=1 broken=true", st, b.dirTrees.Broken())
		}
	})

	t.Run("digest_semaphore", func(t *testing.T) {
		b := newBuilder(t, &dirTreeLookupStore{})
		def := dirTreeTestStepDef{own: own, trees: []execute.DirTreeInput{tcTree}, flat: flat}
		step := newStep(def)
		if err := preprocCmd(ctx, b, step); err != nil {
			t.Fatal(err)
		}
		synctest.Test(t, func(t *testing.T) {
			b.cache.sema = semaphore.NewPrioritized("test-cache-digest", 1)
			_, release, err := b.cache.sema.WaitAcquire(t.Context(), 0)
			if err != nil {
				t.Fatal(err)
			}
			defer release(nil)
			cctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- b.actionDigestWithDirTrees(cctx, step)
			}()
			synctest.Wait()
			select {
			case err := <-done:
				t.Fatalf("returned before semaphore release: %v", err)
			default:
			}
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Errorf("err=%v; want %v", err, context.Canceled)
			}
		})
		if st := b.dirTrees.Stats(); st.Action.Used+st.Action.Fallbacks != 0 {
			t.Errorf("stats = %+v; want no digest", st)
		}
	})

	t.Run("canceled_lookup", func(t *testing.T) {
		store := &dirTreeLookupStore{}
		b := newBuilder(t, store)
		b.reExecEnable = true
		expands := new(atomic.Int64)
		def := dirTreeTestStepDef{own: own, trees: []execute.DirTreeInput{tcTree}, flat: flat, expands: expands}
		// Warm past single-flight first-use verification.
		warm := newStep(def)
		if err := preprocCmd(ctx, b, warm); err != nil {
			t.Fatal(err)
		}
		_ = b.execRemoteCache(ctx, warm)
		expands.Store(0)

		for _, tc := range []struct {
			name      string
			fastLocal bool
			run       func(context.Context, *Step) error
		}{
			{"execRemoteCache", false, b.execRemoteCache},
			{"runRacing", false, b.runRacing},
			{"runRemote", false, b.runRemote},
			{"runRemoteFastLocal", true, b.runRemote},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.fastLocal {
					b.fastLocalSema = semaphore.New("test-fast-local", 1)
					defer func() { b.fastLocalSema = nil }()
				}
				cctx, cancel := context.WithCancel(ctx)
				defer cancel()
				store.onGet = cancel
				defer func() { store.onGet = nil }()
				step := newStep(def)
				if tc.name == "execRemoteCache" {
					if err := preprocCmd(ctx, b, step); err != nil {
						t.Fatal(err)
					}
				}
				if err := tc.run(cctx, step); err == nil {
					t.Fatalf("%s: nil error; want error", tc.name)
				}
				if step.depsExpanded || step.dirTreeInputs == nil || expands.Load() != 0 {
					t.Errorf("after canceled lookup: depsExpanded=%t dirTreeInputs=%v expands=%d", step.depsExpanded, step.dirTreeInputs != nil, expands.Load())
				}
				if step.metrics.Racing || step.metrics.FastLocal {
					t.Errorf("ran after canceled lookup: racing=%t fastLocal=%t", step.metrics.Racing, step.metrics.FastLocal)
				}
			})
		}
	})

	t.Run("remote_execute_expands", func(t *testing.T) {
		b := newBuilder(t, &dirTreeLookupStore{})
		b.remoteSema = semaphore.NewPrioritized("test-remote", 1)
		def := dirTreeTestStepDef{own: own, trees: []execute.DirTreeInput{tcTree}, flat: flat}
		step := newStep(def)
		if err := preprocCmd(ctx, b, step); err != nil {
			t.Fatal(err)
		}
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		_ = b.execRemoteExecute(cctx, step)
		if !step.depsExpanded || step.dirTreeInputs != nil {
			t.Errorf("after execRemoteExecute: depsExpanded=%t dirTreeInputs=%v", step.depsExpanded, step.dirTreeInputs)
		}
	})

	t.Run("not_allowed", func(t *testing.T) {
		def := dirTreeTestStepDef{own: own, trees: []execute.DirTreeInput{tcTree}, flat: flat}
		for _, tc := range []struct {
			name  string
			setup func(b *Builder, step *Step)
		}{
			{"deps_gcc", func(b *Builder, step *Step) { step.cmd.Deps = "gcc" }},
			{"deps_depfile", func(b *Builder, step *Step) { step.cmd.Deps = "depfile" }},
			{"windows", func(b *Builder, step *Step) { step.cmd.Platform["OSFamily"] = "Windows" }},
			{"no_platform", func(b *Builder, step *Step) { step.cmd.Platform = nil }},
			{"impure", func(b *Builder, step *Step) { step.cmd.Pure = false }},
			{"skip_cache_lookup", func(b *Builder, step *Step) { step.cmd.SkipCacheLookup = true }},
			{"remote_inputs", func(b *Builder, step *Step) { step.cmd.RemoteInputs = map[path.Path]path.Path{"a": "b"} }},
			{"tree_inputs", func(b *Builder, step *Step) {
				step.cmd.TreeInputs = []merkletree.TreeEntry{{Name: "x", Digest: digest.Digest{Hash: "x", SizeBytes: 1}}}
			}},
			{"remote_chroot", func(b *Builder, step *Step) { step.cmd.Platform["dockerChrootPath"] = "." }},
			{"system_input", func(b *Builder, step *Step) { step.cmd.UseSystemInput = true }},
			{"no_cache", func(b *Builder, step *Step) { b.cache = nil }},
			{"no_cache_read", func(b *Builder, step *Step) { b.reCacheEnableRead = false }},
			{"no_dirtree_cache", func(b *Builder, step *Step) { b.dirTrees = nil }},
			{"not_action_dirtree_stepdef", func(b *Builder, step *Step) { step.def = fakeStepDef{pure: true} }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				b := newBuilder(t, &dirTreeLookupStore{})
				step := newStep(def)
				tc.setup(b, step)
				if b.prepareDirTrees(ctx, step) {
					t.Errorf("prepareDirTrees=true; want false")
				}
			})
		}
	})

	t.Run("no_trees", func(t *testing.T) {
		b := newBuilder(t, &dirTreeLookupStore{})
		expands := new(atomic.Int64)
		def := dirTreeTestStepDef{own: own, flat: own, expands: expands}
		step := newStep(def)
		if err := preprocCmd(ctx, b, step); err != nil {
			t.Fatal(err)
		}
		if !step.depsExpanded || step.dirTreeInputs != nil || expands.Load() != 0 {
			t.Errorf("depsExpanded=%t dirTreeInputs=%v expands=%d", step.depsExpanded, step.dirTreeInputs, expands.Load())
		}
		if !slices.Equal(step.cmd.Inputs, own) {
			t.Errorf("inputs %q; want %q", step.cmd.Inputs, own)
		}
	})

	t.Run("concurrent_race", func(t *testing.T) {
		store := &dirTreeLookupStore{results: map[digest.Digest]*rpb.ActionResult{}}
		b := newBuilder(t, store)
		expands := new(atomic.Int64)
		def := dirTreeTestStepDef{own: own, trees: []execute.DirTreeInput{tcTree}, flat: flat, expands: expands}
		const n = 16
		steps := make([]*Step, n)
		outDigest := blob.FromBytes(digest.SHA256, "obj", []byte("obj")).Digest().Proto()
		for i := range n {
			out := path.Path(fmt.Sprintf("out/race_%d.o", i))
			want := flatDigest(t, b, def, out)
			store.results[want] = &rpb.ActionResult{
				OutputFiles: []*rpb.OutputFile{{Path: string(out), Digest: outDigest}},
			}
			steps[i] = newStep(def, out)
		}
		expands.Store(0)

		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() {
				step := steps[i]
				if err := preprocCmd(ctx, b, step); err != nil {
					t.Errorf("preprocCmd: %v", err)
					return
				}
				if err := b.execRemoteCache(ctx, step); err != nil {
					t.Errorf("execRemoteCache: %v", err)
				}
			})
		}
		wg.Wait()
		if got := expands.Load(); got != 1 {
			t.Errorf("concurrent ExpandedInputs calls = %d; want 1", got)
		}
	})
}

func BenchmarkActionDirTrees(b *testing.B) {
	ctx := b.Context()
	dir, hfs, own, tcTree, flat := buildTestDirTreeFixture(b)
	def := dirTreeTestStepDef{own: own, trees: []execute.DirTreeInput{tcTree}, flat: flat}
	cache, err := NewCache(ctx, CacheOptions{Store: &dirTreeLookupStore{}, EnableRead: true})
	if err != nil {
		b.Fatal(err)
	}
	bld := &Builder{
		path:              NewPath(dir, "out"),
		hashFS:            hfs,
		dirTrees:          execute.NewDirTreeState("out", false),
		cache:             cache,
		cacheSema:         semaphore.NewPrioritized("bench-cache", 1),
		preprocSema:       semaphore.NewPrioritized("bench-preproc", 1),
		reCacheEnableRead: true,
		remoteExec:        &remoteexec.RemoteExec{},
		start:             time.Now(),
	}
	newStep := func() *Step {
		return &Step{
			def: def,
			cmd: &execute.Cmd{
				ID:            "cc",
				Args:          []string{"clang", "-c", "src/a.cc", "-o", "out/a.o"},
				WorkspaceRoot: dir,
				WorkDir:       ".",
				Pure:          true,
				HashFS:        hfs,
				Platform:      map[string]string{"container-image": "docker://x"},
				Inputs:        []path.Path{"src/a.cc"},
			},
			state: &stepState{},
		}
	}
	warm := newStep()
	ensureExpanded(ctx, bld, warm)
	want, err := warm.cmd.Digest(ctx, nil)
	if err != nil {
		b.Fatal(err)
	}
	for _, mode := range []string{"flat", "dirtree"} {
		b.Run(mode, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				step := newStep()
				switch mode {
				case "flat":
					ensureExpanded(ctx, bld, step)
				case "dirtree":
					if !bld.prepareDirTrees(ctx, step) {
						b.Fatal("prepareDirTrees=false")
					}
					if err := bld.actionDigestWithDirTrees(ctx, step); err != nil {
						b.Fatal(err)
					}
				}
				d, err := step.cmd.Digest(ctx, nil)
				if err != nil || d != want {
					b.Fatalf("digest=%s err=%v want=%s", d, err, want)
				}
			}
		})
	}
}
