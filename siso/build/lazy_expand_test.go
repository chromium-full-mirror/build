// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
	"go.chromium.org/build/siso/reapi/reapitest"
	"go.chromium.org/build/siso/scandeps"
)

// fakeTwoPhaseCaching is a twoPhaseCaching whose lookups all hit or all miss.
type fakeTwoPhaseCaching struct {
	hit bool
}

func (fakeTwoPhaseCaching) ComputeLookupKey(context.Context, *Step) (string, error) {
	return "lookup-key", nil
}

func (f fakeTwoPhaseCaching) Check(context.Context, string, *Step) error {
	if f.hit {
		return nil
	}
	return errors.New("cache miss")
}

func (fakeTwoPhaseCaching) Add(context.Context, string, *Step) error { return nil }

// TestLazyExpand runs a step and checks that the command sees the
// expanded inputs and that a two phase cache hit does not expand them.
//
// runStep does not expand inputs. Execution starts in execLocal (after
// its two phase cache lookup) or in preprocCmd; both call
// ensureExpanded for this step, which has no deps=gcc/msvc. The other
// strategies (fast local, racing, fallback) reach one of them before
// running the command.
//
// The command copies expanded.txt to out.txt. expanded.txt is only in
// hashfs, not on disk, and only ExpandedInputs returns it, so the
// command finds it only if it is in cmd.Inputs: prepareLocalInputs
// writes cmd.Inputs to disk, and the fake remote looks it up in the
// action's input root.
func TestLazyExpand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test runs /bin/sh")
	}
	SetExperimentForTest("two-phase-caching")
	t.Cleanup(func() { SetExperimentForTest("") })
	const content = "expanded content"

	for _, tc := range []struct {
		name       string
		remote     bool // pure with a platform, so runStrategy picks runRemote
		startLocal bool // runRemote runs execLocal without preprocCmd
		noTPC      bool // no two phase caching
		tpcHit     bool
		wantLocal  bool
	}{
		{name: "local_no_two_phase_caching", noTPC: true, wantLocal: true},
		{name: "local_two_phase_cache_miss", wantLocal: true},
		{name: "local_two_phase_cache_hit", tpcHit: true},
		{name: "remote", remote: true},
		{name: "remote_start_local", remote: true, startLocal: true, wantLocal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			// The fake remote does what the command does: it returns
			// expanded.txt from the input root as out.txt.
			fakere := &reapitest.Fake{
				ExecuteFunc: func(fakere *reapitest.Fake, action *rpb.Action) (*rpb.ActionResult, error) {
					tree := reapitest.InputTree{CAS: fakere.CAS, Root: action.InputRootDigest}
					f, err := tree.LookupFileNode(ctx, "expanded.txt")
					if err != nil {
						return &rpb.ActionResult{ExitCode: 1}, nil
					}
					return &rpb.ActionResult{
						OutputFiles: []*rpb.OutputFile{{Path: "out.txt", Digest: f.Digest}},
					}, nil
				},
			}
			env := newRacingTestEnv(t, fakere)
			now := time.Now()
			err := env.hashFS.Update(ctx, env.dir, []hashfs.UpdateEntry{{
				Name: "expanded.txt",
				Entry: &merkletree.Entry{
					Name: "expanded.txt",
					Data: blob.FromBytes(digest.SHA256, "expanded.txt", []byte(content)),
				},
				Mode:        0644,
				ModTime:     now,
				UpdatedTime: now,
			}})
			if err != nil {
				t.Fatal(err)
			}
			cache, err := NewCache(ctx, CacheOptions{Store: env.cachestore, EnableRead: true})
			if err != nil {
				t.Fatal(err)
			}
			b := env.newBuilder(t, func(opts *Options) {
				opts.Cache = cache
				opts.RECacheEnableRead = true
				opts.Limits.TwoPhaseCache = 1
				if tc.startLocal {
					opts.Limits.StartLocal = 1
				}
			})
			b.twoPhaseCaching = fakeTwoPhaseCaching{hit: tc.tpcHit}
			if tc.noTPC {
				b.twoPhaseCaching = nil
			}

			cmd := &execute.Cmd{
				Args:          []string{"/bin/sh", "-c", "cat expanded.txt > out.txt"},
				Outputs:       []path.Path{"out.txt"},
				WorkspaceRoot: env.dir,
				HashFS:        env.hashFS,
				CmdHash:       []byte("cmdhash"),
			}
			if tc.remote {
				cmd.Pure = true
				cmd.Platform = map[string]string{"container-image": "docker://ubuntu"}
			}
			cmd.InitOutputs()
			step := newRacingTestStep(cmd, []string{"out.txt"})
			var expansions atomic.Int32
			step.def = fakeStepDef{
				actionName: "gen",
				outputs:    path.Paths([]string{"out.txt"}),
				expandedInputs: func(context.Context) []path.Path {
					expansions.Add(1)
					return []path.Path{"expanded.txt"}
				},
			}

			err = b.runStrategy(step)(ctx, step)
			if err != nil {
				t.Fatalf("run=%v; want nil", err)
			}
			if step.metrics.IsLocal != tc.wantLocal {
				t.Errorf("IsLocal=%t; want %t", step.metrics.IsLocal, tc.wantLocal)
			}
			if tc.tpcHit {
				if got := expansions.Load(); got != 0 {
					t.Errorf("expanded %d times on a two phase cache hit; want 0", got)
				}
				return
			}
			if got := expansions.Load(); got != 1 {
				t.Errorf("expanded %d times; want 1", got)
			}
			got, err := os.ReadFile(filepath.Join(env.dir, "out.txt"))
			if err != nil || string(got) != content {
				t.Errorf("out.txt=%q, %v; want %q", got, err, content)
			}
		})
	}
}

// TestEnsureExpanded checks that ensureExpanded expands at most once,
// also on a clone, as on paths that reach both preprocCmd and execLocal
// (fallback, racing).
func TestEnsureExpanded(t *testing.T) {
	ctx := t.Context()
	env := newRacingTestEnv(t, &reapitest.Fake{})
	b := env.newBuilder(t, nil)
	expansions := 0
	step := newRacingTestStep(&execute.Cmd{WorkspaceRoot: env.dir, HashFS: env.hashFS}, nil)
	step.def = fakeStepDef{
		expandedInputs: func(context.Context) []path.Path {
			expansions++
			return nil
		},
	}

	ensureExpanded(ctx, b, step)
	ensureExpanded(ctx, b, step)
	ensureExpanded(ctx, b, step.Clone())
	if expansions != 1 {
		t.Errorf("expanded %d times; want 1", expansions)
	}
}

// orderOnlyStepDef is a step whose order-only inputs expand to
// orderOnly. expansions counts the calls that expand them.
type orderOnlyStepDef struct {
	fakeStepDef
	orderOnly  []path.Path
	expansions *atomic.Int32
	// beforeScandeps, if set, is called when depsCmd gets the base
	// inputs, right before scandeps.
	beforeScandeps func()
}

func (d orderOnlyStepDef) DepsBaseInputs(_ context.Context, toolInputs []path.Path, includeOrderOnly bool) []path.Path {
	if !includeOrderOnly {
		if d.beforeScandeps != nil {
			d.beforeScandeps()
		}
		return toolInputs
	}
	d.expansions.Add(1)
	return append(slices.Clone(toolInputs), d.orderOnly...)
}

func (d orderOnlyStepDef) ExpandedInputs(context.Context) []path.Path {
	d.expansions.Add(1)
	return append(slices.Clone(d.triggerInputs), d.orderOnly...)
}

// newDepsTestStep returns a sandboxed step with deps (gcc or msvc)
// running args in out/siso, whose tool is args[0] and whose order-only
// inputs expand to gen/a.h and gen/b.h, and the count of their
// expansions.
func newDepsTestStep(t *testing.T, deps string, args []string) (*Builder, *Step, *atomic.Int32) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("test uses a unix workspace")
	}
	env := newRacingTestEnv(t, &reapitest.Fake{})
	tool := path.Path(strings.TrimPrefix(args[0], "../../"))
	for name, content := range map[string]string{
		string(tool):         "",
		"base/foo.cc":        `#include "base/foo.h"`,
		"base/foo.h":         "",
		"gen/a.h":            "",
		"gen/b.h":            "",
		"out/siso/obj/.keep": "",
	} {
		fullpath := filepath.Join(env.dir, name)
		err := os.MkdirAll(filepath.Dir(fullpath), 0755)
		if err != nil {
			t.Fatal(err)
		}
		err = os.WriteFile(fullpath, []byte(content), 0644)
		if err != nil {
			t.Fatal(err)
		}
	}
	b := env.newBuilder(t, func(opts *Options) {
		opts.Limits.ScanDeps = 1
	})
	cmd := &execute.Cmd{
		Args:          args,
		Deps:          deps,
		Inputs:        []path.Path{"base/foo.cc"},
		ToolInputs:    []path.Path{tool},
		Outputs:       []path.Path{"out/siso/obj/foo.o"},
		WorkspaceRoot: env.dir,
		WorkDir:       "out/siso",
		HashFS:        env.hashFS,
		CmdHash:       []byte("cmdhash"),
	}
	step := newRacingTestStep(cmd, []string{"out/siso/obj/foo.o"})
	expansions := new(atomic.Int32)
	step.def = orderOnlyStepDef{
		actionName:    "cxx",
		outputs:       cmd.Outputs,
		sandbox:       map[string]string{"backend": "landlock"},
		triggerInputs: []path.Path{tool, "base/foo.cc"},
		orderOnly:     []path.Path{"gen/a.h", "gen/b.h"},
		expansions:    expansions,
	}
	return b, step, expansions
}

// sortPaths sorts path slices before comparing them.
var sortPaths = cmpopts.SortSlices(func(a, b path.Path) bool { return a < b })

// TestPreprocCmd_SkipsExpansion checks that preprocCmd doesn't expand
// the inputs, including order-only inputs, of a deps=gcc/msvc step
// whose inputs come from scandeps.
func TestPreprocCmd_SkipsExpansion(t *testing.T) {
	for _, tc := range []struct {
		deps string
		args []string
	}{
		{deps: "gcc", args: []string{"../../tools/clang/bin/clang", "-I../..", "-c", "../../base/foo.cc", "-o", "obj/foo.o"}},
		{deps: "msvc", args: []string{"../../tools/clang/bin/clang-cl", "/I../..", "/c", "../../base/foo.cc", "/Foobj/foo.obj"}},
	} {
		t.Run(tc.deps, func(t *testing.T) {
			ctx := t.Context()
			b, step, expansions := newDepsTestStep(t, tc.deps, tc.args)

			err := preprocCmd(ctx, b, step)
			if err != nil {
				t.Fatalf("preprocCmd()=%v; want nil", err)
			}
			if got := expansions.Load(); got != 0 {
				t.Errorf("expanded %d times; want 0", got)
			}
			// The tool inputs, the scandeps result, and the include dir
			// and toolchain dir from fixCmdInputs.
			want := []path.Path{".", "base", "base/foo.cc", "base/foo.h", "tools/clang", step.cmd.ToolInputs[0]}
			if diff := cmp.Diff(want, step.cmd.Inputs, sortPaths); diff != "" {
				t.Errorf("inputs: diff -want +got:\n%s", diff)
			}

			// A later ensureExpanded, as in execLocal, keeps these inputs.
			ensureExpanded(ctx, b, step)
			if got := expansions.Load(); got != 0 {
				t.Errorf("expanded %d times after ensureExpanded; want 0", got)
			}
			if diff := cmp.Diff(want, step.cmd.Inputs, sortPaths); diff != "" {
				t.Errorf("inputs after ensureExpanded: diff -want +got:\n%s", diff)
			}
		})
	}
}

// TestPreprocCmd_ScandepsError checks that a deps=gcc/msvc step keeps
// its inputs unexpanded when scandeps fails, and that a later
// ensureExpanded, as in execLocal, expands them, including order-only
// inputs.
func TestPreprocCmd_ScandepsError(t *testing.T) {
	// The source is outside the workspace, so scandeps fails.
	for _, tc := range []struct {
		deps string
		args []string
	}{
		{deps: "gcc", args: []string{"../../tools/clang/bin/clang", "-c", "../../../outside.cc", "-o", "obj/foo.o"}},
		{deps: "msvc", args: []string{"../../tools/clang/bin/clang-cl", "/c", "../../../outside.cc", "/Foobj/foo.obj"}},
	} {
		t.Run(tc.deps, func(t *testing.T) {
			ctx := t.Context()
			b, step, expansions := newDepsTestStep(t, tc.deps, tc.args)

			err := preprocCmd(ctx, b, step)
			if !errors.Is(err, errNotInsideWorkspace) {
				t.Fatalf("preprocCmd()=%v; want %v", err, errNotInsideWorkspace)
			}
			if got := expansions.Load(); got != 0 {
				t.Errorf("expanded %d times; want 0", got)
			}
			if diff := cmp.Diff([]path.Path{"base/foo.cc"}, step.cmd.Inputs); diff != "" {
				t.Errorf("inputs after preprocCmd: diff -want +got:\n%s", diff)
			}

			ensureExpanded(ctx, b, step)
			if got := expansions.Load(); got != 1 {
				t.Errorf("expanded %d times after ensureExpanded; want 1", got)
			}
			want := []path.Path{"base/foo.cc", step.cmd.ToolInputs[0], "gen/a.h", "gen/b.h"}
			if diff := cmp.Diff(want, step.cmd.Inputs); diff != "" {
				t.Errorf("inputs after ensureExpanded: diff -want +got:\n%s", diff)
			}
		})
	}
}

// TestPreprocCmd_NoSource checks that a deps=gcc/msvc step without a
// source in its args, which uses its inputs instead of scandeps, gets
// its expanded inputs.
func TestPreprocCmd_NoSource(t *testing.T) {
	for _, tc := range []struct {
		deps string
		args []string
	}{
		{deps: "gcc", args: []string{"../../tools/clang/bin/clang", "-c", "-o", "obj/foo.o"}},
		{deps: "msvc", args: []string{"../../tools/clang/bin/clang-cl", "/c", "/Foobj/foo.obj"}},
	} {
		t.Run(tc.deps, func(t *testing.T) {
			ctx := t.Context()
			b, step, expansions := newDepsTestStep(t, tc.deps, tc.args)

			err := preprocCmd(ctx, b, step)
			if err != nil {
				t.Fatalf("preprocCmd()=%v; want nil", err)
			}
			if got := expansions.Load(); got != 1 {
				t.Errorf("expanded %d times; want 1", got)
			}
			// The tool inputs, the expanded inputs read by
			// fixCmdInputs, and the toolchain dir.
			want := []path.Path{"base/foo.cc", "gen/a.h", "gen/b.h", "tools/clang", step.cmd.ToolInputs[0]}
			if diff := cmp.Diff(want, step.cmd.Inputs, sortPaths); diff != "" {
				t.Errorf("inputs: diff -want +got:\n%s", diff)
			}
		})
	}
}

// TestPreprocCmd_ClangScandeps checks that the clang scandeps fallback
// of a deps=gcc/msvc step expands the inputs, including order-only
// inputs, once and flushes them before running the compiler. The fake
// compiler finds gen/a.h on disk only if it was flushed, since gen/a.h
// is only in hashfs.
func TestPreprocCmd_ClangScandeps(t *testing.T) {
	for _, tc := range []struct {
		deps   string
		args   []string
		script string
	}{
		{
			deps: "gcc",
			args: []string{"../../tools/clang/bin/clang", "-I../..", "-c", "../../base/foo.cc", "-o", "obj/foo.o"},
			script: `#!/bin/sh
test -f ../../gen/a.h || exit 1
echo "obj/foo.o: ../../base/foo.cc ../../base/foo.h"
`,
		},
		{
			deps: "msvc",
			args: []string{"../../tools/clang/bin/clang-cl", "/I../..", "/c", "../../base/foo.cc", "/Foobj/foo.obj"},
			script: `#!/bin/sh
test -f ../../gen/a.h || exit 1
echo "Note: including file: ../../base/foo.h" >&2
`,
		},
	} {
		t.Run(tc.deps, func(t *testing.T) {
			ctx := t.Context()
			b, step, expansions := newDepsTestStep(t, tc.deps, tc.args)
			scandeps.SetErrForTest(scandeps.ErrRequireClangScandeps)
			t.Cleanup(func() { scandeps.SetErrForTest(nil) })
			dir := step.cmd.WorkspaceRoot
			tool := filepath.Join(dir, string(step.cmd.ToolInputs[0]))
			err := os.WriteFile(tool, []byte(tc.script), 0755)
			if err != nil {
				t.Fatal(err)
			}
			err = os.Chmod(tool, 0755)
			if err != nil {
				t.Fatal(err)
			}
			err = os.Remove(filepath.Join(dir, "gen/a.h"))
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			err = step.cmd.HashFS.Update(ctx, dir, []hashfs.UpdateEntry{{
				Name: "gen/a.h",
				Entry: &merkletree.Entry{
					Name: "gen/a.h",
					Data: blob.FromBytes(digest.SHA256, "gen/a.h", nil),
				},
				Mode:        0644,
				ModTime:     now,
				UpdatedTime: now,
			}})
			if err != nil {
				t.Fatal(err)
			}

			err = preprocCmd(ctx, b, step)
			if err != nil {
				t.Fatalf("preprocCmd()=%v; want nil", err)
			}
			if got := expansions.Load(); got != 1 {
				t.Errorf("expanded %d times; want 1", got)
			}
			if !step.metrics.ClangScandeps {
				t.Errorf("ClangScandeps=false; want true")
			}
			// The tool inputs, the clang scandeps result, and the
			// include dir and toolchain dir from fixCmdInputs.
			want := []path.Path{".", "base/foo.cc", "base/foo.h", "tools/clang", step.cmd.ToolInputs[0]}
			if diff := cmp.Diff(want, step.cmd.Inputs, sortPaths); diff != "" {
				t.Errorf("inputs: diff -want +got:\n%s", diff)
			}
		})
	}
}

// TestRunRacing_CanceledScandepsGCC checks that runRacing doesn't
// expand the inputs of a deps=gcc step, which preprocCmd leaves
// unexpanded, when ctx is canceled during scandeps.
func TestRunRacing_CanceledScandepsGCC(t *testing.T) {
	b, step, expansions := newDepsTestStep(t, "gcc", []string{
		"../../tools/clang/bin/clang", "-I../..", "-c", "../../base/foo.cc", "-o", "obj/foo.o",
	})
	step.cmd.Pure = true
	step.cmd.Platform = map[string]string{"container-image": "docker://ubuntu"}
	cp := newCancelPoint(t, step, expansions)
	def := step.def.(orderOnlyStepDef)
	def.beforeScandeps = cp.cancelNow
	step.def = def
	// Hold the only scandeps slot, so that scandeps fails once ctx is
	// canceled.
	_, done, err := b.scanDepsSema.WaitAcquire(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer done(nil)

	err = b.runRacing(cp.ctx, step)
	cp.check(t, err)
	if got := expansions.Load(); got != 0 {
		t.Errorf("expanded %d times; want 0", got)
	}
}
