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
	"go.chromium.org/build/siso/sync/semaphore"
)

// actionGroupStepDef is a StepDef whose expanded inputs are own paths and
// input groups (ExpandedInputGroups) or the flat list (ExpandedInputs).
type actionGroupStepDef struct {
	fakeStepDef
	own    []path.Path
	groups []execute.InputGroup
	flat   []path.Path
	// expands counts the ExpandedInputs calls.
	expands *int
	// onExpand, if not nil, is called by ExpandedInputs.
	onExpand func()
}

func (d actionGroupStepDef) String() string { return "actionGroupStepDef" }

func (d actionGroupStepDef) ExpandedInputs(context.Context) []path.Path {
	*d.expands++
	if d.onExpand != nil {
		d.onExpand()
	}
	return d.flat
}

func (d actionGroupStepDef) ExpandedInputGroups(_ context.Context, usable func(any) bool) ([]path.Path, []execute.InputGroup) {
	own := d.own
	var groups []execute.InputGroup
	for _, g := range d.groups {
		if usable != nil && !usable(g.Key) {
			own = append(slices.Clone(own), g.Paths...)
			continue
		}
		groups = append(groups, g)
	}
	return own, groups
}

// lookupStore is a cache store that records the looked up action digests
// and has the action results in results.
type lookupStore struct {
	digests []digest.Digest
	// onLookup is called on each lookup.
	onLookup func()
	results  map[digest.Digest]*rpb.ActionResult
}

func (s *lookupStore) GetActionResult(_ context.Context, d digest.Digest) (*rpb.ActionResult, error) {
	s.digests = append(s.digests, d)
	if s.onLookup != nil {
		s.onLookup()
	}
	if r, ok := s.results[d]; ok {
		return r, nil
	}
	return nil, status.Error(codes.NotFound, "not found")
}

func (s *lookupStore) SetActionResult(context.Context, digest.Digest, *rpb.ActionResult) error {
	return nil
}

func (s *lookupStore) GetContent(context.Context, digest.Digest, string) ([]byte, error) {
	return nil, status.Error(codes.NotFound, "not found")
}

func (s *lookupStore) SetContent(context.Context, digest.Digest, string, []byte) error { return nil }

func (s *lookupStore) HasContent(context.Context, digest.Digest) bool { return false }

func (s *lookupStore) Source(context.Context, digest.Digest, string) blob.Source { return nil }

// actionGroupsTest is the workspace and builder of the action input
// groups tests: a header-abi-dumper like step with a source, a tool, a
// header group and a toolchain group.
type actionGroupsTest struct {
	dir     string
	hashFS  *hashfs.HashFS
	headers execute.InputGroup
	tc      execute.InputGroup
	// own are the own expanded inputs.
	own []path.Path
}

func newActionGroupsTest(t *testing.T) *actionGroupsTest {
	t.Helper()
	ctx := t.Context()
	at := &actionGroupsTest{dir: t.TempDir()}
	write := func(f string) {
		t.Helper()
		fname := filepath.Join(at.dir, f)
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fname, []byte(f), 0644); err != nil {
			t.Fatal(err)
		}
	}
	var headers, tc []path.Path
	for i := range 30 {
		f := fmt.Sprintf("prebuilts/clang-tools/linux-x86/clang-headers/d%d/h%d.h", i%4, i)
		write(f)
		headers = append(headers, path.Path(f))
	}
	for i := range 50 {
		f := fmt.Sprintf("prebuilts/clang/host/linux-x86/clang-r1/include/d%d/h%d.h", i%5, i)
		write(f)
		tc = append(tc, path.Path(f))
	}
	// a toolchain path that doesn't exist, which the flat expansion
	// drops.
	tc = append(tc, "prebuilts/clang/host/linux-x86/clang-r1/include/missing.h")
	at.own = []path.Path{"external/x/a.cpp", "prebuilts/clang-tools/linux-x86/bin/header-abi-dumper", "prebuilts/clang-tools/linux-x86/lib64/libc++.so"}
	for _, f := range at.own {
		write(string(f))
	}
	write("prebuilts/clang-tools/linux-x86/lib64/libc++.so.1")
	at.headers = execute.InputGroup{Key: "headers", Name: "headers", Paths: headers}
	at.tc = execute.InputGroup{Key: "tc", Name: "tc", Paths: tc}
	var err error
	at.hashFS, err = hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { at.hashFS.Close(context.WithoutCancel(ctx)) })
	if err := at.hashFS.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	return at
}

// def returns a step def with own and the groups, whose flat expanded
// inputs are flatOwn and the group paths.
func (at *actionGroupsTest) def(own, flatOwn []path.Path, groups ...execute.InputGroup) actionGroupStepDef {
	flat := slices.Clone(flatOwn)
	for _, g := range groups {
		flat = append(flat, g.Paths...)
	}
	return actionGroupStepDef{
		pure:    true,
		own:     own,
		groups:  groups,
		flat:    flat,
		expands: new(int),
	}
}

func (at *actionGroupsTest) newStep(def StepDef) *Step {
	return &Step{
		def: def,
		cmd: &execute.Cmd{
			ID:            "abi",
			Args:          []string{"prebuilts/clang-tools/linux-x86/bin/header-abi-dumper", "external/x/a.cpp", "-o", "out/a.sdump"},
			WorkspaceRoot: at.dir,
			WorkDir:       ".",
			Pure:          true,
			HashFS:        at.hashFS,
			Platform:      map[string]string{"container-image": "docker://x"},
			Inputs:        []path.Path{"external/x/a.cpp"},
		},
		state: &stepState{},
	}
}

func (at *actionGroupsTest) newBuilder(t *testing.T, store *lookupStore) *Builder {
	t.Helper()
	cache, err := NewCache(t.Context(), CacheOptions{Store: store, EnableRead: true})
	if err != nil {
		t.Fatal(err)
	}
	return &Builder{
		path:              NewPath(at.dir, "out"),
		hashFS:            at.hashFS,
		inputGroups:       execute.NewInputGroupCache("out"),
		cache:             cache,
		cacheSema:         semaphore.New("test-cache", 1),
		preprocSema:       semaphore.NewPrioritized("test-preproc", 1),
		reCacheEnableRead: true,
		remoteExec:        &remoteexec.RemoteExec{},
		statusReporter:    noopStatusReporter{},
		start:             time.Now(),
	}
}

// flatDigest returns the action digest of a step with def computed from
// its flat expanded inputs.
func (at *actionGroupsTest) flatDigest(t *testing.T, b *Builder, def StepDef) digest.Digest {
	t.Helper()
	step := at.newStep(def)
	ensureExpanded(t.Context(), b, step)
	d, err := step.cmd.Digest(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// TestActionInputGroups checks the remote cache lookup of steps whose
// inputs are prepared with input groups: the lookup uses the same action
// digest as the flat inputs, and the inputs are expanded only to verify
// the digest or after a cache miss.
func TestActionInputGroups(t *testing.T) {
	ctx := t.Context()
	at := newActionGroupsTest(t)
	skipIfVerifyAll := func(t *testing.T) {
		t.Helper()
		if os.Getenv("SISO_VERIFY_INPUT_GROUPS") != "" {
			t.Skip("SISO_VERIFY_INPUT_GROUPS verifies every digest")
		}
	}

	t.Run("lookup", func(t *testing.T) {
		skipIfVerifyAll(t)
		store := &lookupStore{}
		b := at.newBuilder(t, store)
		def := at.def(at.own, at.own, at.headers, at.tc)
		want := at.flatDigest(t, b, def)
		*def.expands = 0
		store.digests = nil
		const n = 20
		var expandedAtLookup []bool
		for range n {
			step := at.newStep(def)
			store.onLookup = func() { expandedAtLookup = append(expandedAtLookup, step.depsExpanded) }
			if err := preprocCmd(ctx, b, step); err != nil {
				t.Fatal(err)
			}
			if step.groupedInputs == nil || step.depsExpanded {
				t.Fatalf("after preproc: groupedInputs=%v depsExpanded=%t; want groups, not expanded", step.groupedInputs, step.depsExpanded)
			}
			if !slices.Equal(step.cmd.Inputs, []path.Path{"external/x/a.cpp"}) {
				t.Errorf("after preproc: cmd.Inputs=%q; want not expanded", step.cmd.Inputs)
			}
			if got, want := step.numInputs(), len(at.own)+len(at.headers.Paths)+len(at.tc.Paths); got != want {
				t.Errorf("numInputs=%d; want %d", got, want)
			}
			if err := b.execRemoteCache(ctx, step); status.Code(err) != codes.NotFound {
				t.Fatalf("execRemoteCache: %v; want NotFound", err)
			}
			// a cache miss expands the inputs for the execution.
			if !step.depsExpanded || step.groupedInputs != nil {
				t.Errorf("after miss: depsExpanded=%t groupedInputs=%v; want expanded", step.depsExpanded, step.groupedInputs)
			}
			if len(step.cmd.Inputs) != len(at.own)+len(at.headers.Paths)+len(at.tc.Paths)-1 {
				t.Errorf("after miss: %d inputs; want the %d existing flat inputs", len(step.cmd.Inputs), len(def.flat)-1)
			}
			if d, err := step.cmd.Digest(ctx, nil); err != nil || d != want {
				t.Errorf("after miss: digest %s, %v; want flat %s", d, err, want)
			}
		}
		for i, d := range store.digests {
			if d != want {
				t.Errorf("lookup %d: digest %s; want flat %s", i, d, want)
			}
		}
		// the first 8 digests are verified with the flat inputs.
		for i, expanded := range expandedAtLookup {
			if want := i < 8; expanded != want {
				t.Errorf("lookup %d: expanded=%t; want %t", i, expanded, want)
			}
		}
		st := b.inputGroups.ActionStats()
		if st.Steps != n || st.Spliced != n || st.Partial != 0 || st.Fallbacks != 0 || st.Verified != 8 || st.Mismatches != 0 || st.Expanded != n {
			t.Errorf("stats %+v; want steps=spliced=expanded=%d verified=8", st, n)
		}
		if b.inputGroups.Broken() {
			t.Errorf("Broken()=true; want false")
		}
		if *def.expands != n {
			t.Errorf("ExpandedInputs called %d times; want %d (for the cache misses)", *def.expands, n)
		}
	})

	t.Run("fallback", func(t *testing.T) {
		// An own input that isn't clean can't be used with groups, so
		// the digest is computed from the flat inputs.
		store := &lookupStore{}
		b := at.newBuilder(t, store)
		own := append(slices.Clone(at.own), "prebuilts/clang-tools/linux-x86/bin/../lib64/libc++.so.1")
		def := at.def(own, own, at.headers, at.tc)
		want := at.flatDigest(t, b, def)
		store.digests = nil
		step := at.newStep(def)
		if err := preprocCmd(ctx, b, step); err != nil {
			t.Fatal(err)
		}
		if err := b.actionDigestWithInputGroups(ctx, step); err != nil {
			t.Fatal(err)
		}
		if !step.depsExpanded {
			t.Errorf("not expanded after fallback")
		}
		if got := step.cmd.ActionDigest(); !got.IsZero() {
			t.Errorf("action digest %s set; want none (computed from the flat inputs)", got)
		}
		if got, err := step.cmd.Digest(ctx, nil); err != nil || got != want {
			t.Errorf("digest %s, %v; want flat %s", got, err, want)
		}
		if st := b.inputGroups.ActionStats(); st.Fallbacks != 1 || st.Spliced != 0 || st.Expanded != 1 {
			t.Errorf("stats %+v; want fallbacks=1 expanded=1", st)
		}
	})

	t.Run("own_symlink", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("uses symlinks")
		}
		if err := os.Symlink("libc++.so.1", filepath.Join(at.dir, "prebuilts/clang-tools/linux-x86/lib64/libc++link.so")); err != nil {
			t.Fatal(err)
		}
		store := &lookupStore{}
		b := at.newBuilder(t, store)
		own := append(slices.Clone(at.own), "prebuilts/clang-tools/linux-x86/lib64/libc++link.so")
		def := at.def(own, own, at.headers, at.tc)
		want := at.flatDigest(t, b, def)
		for range 10 {
			step := at.newStep(def)
			if err := preprocCmd(ctx, b, step); err != nil {
				t.Fatal(err)
			}
			if err := b.actionDigestWithInputGroups(ctx, step); err != nil {
				t.Fatal(err)
			}
			if got, err := step.cmd.Digest(ctx, nil); err != nil || got != want {
				t.Errorf("digest %s, %v; want flat %s", got, err, want)
			}
		}
		if st := b.inputGroups.ActionStats(); st.Spliced != 10 || st.Fallbacks != 0 || st.Mismatches != 0 {
			t.Errorf("stats %+v; want spliced=10", st)
		}
	})

	t.Run("partial", func(t *testing.T) {
		skipIfVerifyAll(t)
		// An own input in the dir of the header group that isn't in
		// the group: only the toolchain group is spliced.
		store := &lookupStore{}
		b := at.newBuilder(t, store)
		headers := at.headers
		headers.Paths = headers.Paths[1:]
		def := at.def(at.own, at.own, headers, at.tc)
		def.own = append(slices.Clone(at.own), at.headers.Paths[0])
		def.flat = append(def.flat, at.headers.Paths[0])
		want := at.flatDigest(t, b, def)
		for range 10 {
			step := at.newStep(def)
			if err := preprocCmd(ctx, b, step); err != nil {
				t.Fatal(err)
			}
			if err := b.actionDigestWithInputGroups(ctx, step); err != nil {
				t.Fatal(err)
			}
			if got, err := step.cmd.Digest(ctx, nil); err != nil || got != want {
				t.Errorf("digest %s, %v; want flat %s", got, err, want)
			}
		}
		if st := b.inputGroups.ActionStats(); st.Spliced != 10 || st.Partial != 10 || st.Verified != 8 || st.Mismatches != 0 {
			t.Errorf("stats %+v; want spliced=partial=10 verified=8", st)
		}
	})

	t.Run("mismatch", func(t *testing.T) {
		// The grouped expansion misses the tool, so its digest
		// differs: the first verification finds it, the step uses
		// the flat digest, and groups are off.
		store := &lookupStore{}
		b := at.newBuilder(t, store)
		def := at.def(at.own[:1], at.own, at.headers, at.tc)
		want := at.flatDigest(t, b, def)
		step := at.newStep(def)
		if err := preprocCmd(ctx, b, step); err != nil {
			t.Fatal(err)
		}
		if err := b.actionDigestWithInputGroups(ctx, step); err != nil {
			t.Fatal(err)
		}
		if got, err := step.cmd.Digest(ctx, nil); err != nil || got != want {
			t.Errorf("digest %s, %v; want flat %s", got, err, want)
		}
		if st := b.inputGroups.ActionStats(); st.Mismatches != 1 || !b.inputGroups.Broken() {
			t.Errorf("stats %+v broken=%t; want mismatches=1, broken", st, b.inputGroups.Broken())
		}
		// later steps don't use groups.
		step = at.newStep(def)
		if err := preprocCmd(ctx, b, step); err != nil {
			t.Fatal(err)
		}
		if step.groupedInputs != nil || !step.depsExpanded {
			t.Errorf("after mismatch: groupedInputs=%v depsExpanded=%t; want expanded", step.groupedInputs, step.depsExpanded)
		}
	})

	t.Run("unusable_group", func(t *testing.T) {
		// The toolchain group is in the build output dir, so it is
		// unusable; later steps get its paths as own inputs and
		// splice the header group.
		store := &lookupStore{}
		b := at.newBuilder(t, store)
		b.inputGroups = execute.NewInputGroupCache("prebuilts/clang")
		def := at.def(at.own, at.own, at.headers, at.tc)
		want := at.flatDigest(t, b, def)
		for i := range 2 {
			step := at.newStep(def)
			if err := preprocCmd(ctx, b, step); err != nil {
				t.Fatal(err)
			}
			if err := b.actionDigestWithInputGroups(ctx, step); err != nil {
				t.Fatal(err)
			}
			if got, err := step.cmd.Digest(ctx, nil); err != nil || got != want {
				t.Errorf("step %d: digest %s, %v; want flat %s", i, got, err, want)
			}
		}
		if st := b.inputGroups.ActionStats(); st.Fallbacks != 1 || st.Spliced != 1 {
			t.Errorf("stats %+v; want fallbacks=1 spliced=1", st)
		}
	})

	t.Run("hit", func(t *testing.T) {
		skipIfVerifyAll(t)
		// After the first verified digests, a cache hit doesn't
		// expand the inputs. A hit whose outputs can't be used
		// expands them, also for a clone of the step that races it.
		store := &lookupStore{}
		b := at.newBuilder(t, store)
		def := at.def(at.own, at.own, at.headers, at.tc)
		// declares out/b.sdump, so a hit without it fails.
		def.outputs = []path.Path{"out/a.sdump", "out/b.sdump"}
		newHitStep := func(outputs ...path.Path) *Step {
			step := at.newStep(def)
			step.cmd.Outputs = outputs
			step.cmd.InitOutputs()
			step.startReported = new(sync.Once)
			return step
		}
		flatDigest := func(outputs ...path.Path) digest.Digest {
			t.Helper()
			step := newHitStep(outputs...)
			ensureExpanded(ctx, b, step)
			d, err := step.cmd.Digest(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			return d
		}
		outDigest := at.hashFS.DigestFunction().FromBytes([]byte("sdump"))
		result := &rpb.ActionResult{OutputFiles: []*rpb.OutputFile{{Path: "out/a.sdump", Digest: outDigest.Proto()}}}
		store.results = map[digest.Digest]*rpb.ActionResult{
			flatDigest("out/a.sdump"): result,
			// a hit that misses out/b.sdump.
			flatDigest("out/a.sdump", "out/b.sdump"): result,
		}
		*def.expands = 0
		const n = 10
		for i := range n {
			step := newHitStep("out/a.sdump")
			if err := preprocCmd(ctx, b, step); err != nil {
				t.Fatal(err)
			}
			if err := b.execRemoteCache(ctx, step); err != nil {
				t.Fatalf("step %d: execRemoteCache: %v", i, err)
			}
			if want := i < 8; step.depsExpanded != want {
				t.Errorf("step %d: depsExpanded=%t; want %t", i, step.depsExpanded, want)
			}
			if got, want := step.metrics.Inputs, step.numInputs(); got != want {
				t.Errorf("step %d: metrics inputs=%d; want %d", i, got, want)
			}
			if i == n-1 {
				if got, want := step.metrics.Inputs, len(at.own)+len(at.headers.Paths)+len(at.tc.Paths); got != want {
					t.Errorf("unexpanded hit: metrics inputs=%d; want the %d grouped inputs", got, want)
				}
			}
		}
		if *def.expands != 8 {
			t.Errorf("ExpandedInputs called %d times; want 8 (for the verifications)", *def.expands)
		}
		if st := b.inputGroups.ActionStats(); st.Steps != n || st.Spliced != n || st.Verified != 8 || st.Expanded != 8 {
			t.Errorf("stats %+v; want steps=spliced=%d verified=expanded=8", st, n)
		}
		// out/b.sdump isn't in the action result.
		step := newHitStep("out/a.sdump", "out/b.sdump")
		if err := preprocCmd(ctx, b, step); err != nil {
			t.Fatal(err)
		}
		if err := b.execRemoteCache(ctx, step); err == nil {
			t.Fatalf("execRemoteCache with a missing output: nil error; want error")
		}
		if !step.depsExpanded || step.groupedInputs != nil {
			t.Errorf("after hit error: depsExpanded=%t groupedInputs=%v; want expanded", step.depsExpanded, step.groupedInputs)
		}
		if clone := step.Clone(); clone.groupedInputs != nil || !clone.depsExpanded {
			t.Errorf("clone after hit error: depsExpanded=%t groupedInputs=%v; want expanded", clone.depsExpanded, clone.groupedInputs)
		}
		if st := b.inputGroups.ActionStats(); st.Expanded != 9 {
			t.Errorf("stats %+v; want expanded=9", st)
		}
	})

	t.Run("canceled", func(t *testing.T) {
		b := at.newBuilder(t, &lookupStore{})
		def := at.def(at.own, at.own, at.headers, at.tc)
		step := at.newStep(def)
		if err := preprocCmd(ctx, b, step); err != nil {
			t.Fatal(err)
		}
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if err := b.actionDigestWithInputGroups(cctx, step); !errors.Is(err, context.Canceled) {
			t.Errorf("actionDigestWithInputGroups: %v; want %v", err, context.Canceled)
		}
		if d := step.cmd.ActionDigest(); !d.IsZero() {
			t.Errorf("action digest %s after cancel; want none", d)
		}
	})

	t.Run("broken", func(t *testing.T) {
		// groups were turned off with a live ctx: inputs are expanded
		// directly without calling DigestWithInputGroups.
		b := at.newBuilder(t, &lookupStore{})
		def := at.def(at.own, at.own, at.headers, at.tc)
		want := at.flatDigest(t, b, def)
		step := at.newStep(def)
		if err := preprocCmd(ctx, b, step); err != nil {
			t.Fatal(err)
		}
		b.inputGroups.ReportMismatch(ctx, "other", nil, "a", "b")
		if err := b.actionDigestWithInputGroups(ctx, step); err != nil {
			t.Fatalf("actionDigestWithInputGroups: %v", err)
		}
		if !step.depsExpanded || step.groupedInputs != nil {
			t.Errorf("depsExpanded=%t groupedInputs=%v; want expanded", step.depsExpanded, step.groupedInputs)
		}
		if st := b.inputGroups.ActionStats(); st.Spliced != 0 || st.Fallbacks != 0 || st.Expanded != 1 {
			t.Errorf("stats %+v; want spliced=0 fallbacks=0 expanded=1", st)
		}
		if got, err := step.cmd.Digest(ctx, nil); err != nil || got != want {
			t.Errorf("digest %s, %v; want flat %s", got, err, want)
		}
	})

	t.Run("broken_canceled", func(t *testing.T) {
		// groups were turned off, and ctx is canceled: the step
		// can't run, so its inputs aren't expanded.
		b := at.newBuilder(t, &lookupStore{})
		def := at.def(at.own, at.own, at.headers, at.tc)
		step := at.newStep(def)
		if err := preprocCmd(ctx, b, step); err != nil {
			t.Fatal(err)
		}
		b.inputGroups.ReportMismatch(ctx, "other", nil, "a", "b")
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if err := b.actionDigestWithInputGroups(cctx, step); !errors.Is(err, context.Canceled) {
			t.Errorf("actionDigestWithInputGroups: %v; want %v", err, context.Canceled)
		}
		if step.depsExpanded || step.groupedInputs == nil {
			t.Errorf("depsExpanded=%t groupedInputs=%v; want unexpanded", step.depsExpanded, step.groupedInputs)
		}
	})

	t.Run("verification_canceled", func(t *testing.T) {
		// ctx is canceled while the inputs are expanded for the
		// verification.
		b := at.newBuilder(t, &lookupStore{})
		def := at.def(at.own, at.own, at.headers, at.tc)
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		def.onExpand = cancel
		step := at.newStep(def)
		if err := preprocCmd(ctx, b, step); err != nil {
			t.Fatal(err)
		}
		// Without the cache-digest semaphore, which would return
		// before the flat digest, the flat digest runs with the
		// canceled ctx.
		b.cache.sema = nil
		if err := b.actionDigestWithInputGroups(cctx, step); !errors.Is(err, context.Canceled) {
			t.Errorf("actionDigestWithInputGroups: %v; want %v", err, context.Canceled)
		}
		if d := step.cmd.ActionDigest(); !d.IsZero() {
			t.Errorf("action digest %s after cancel; want none", d)
		}
	})

	t.Run("digest_semaphore", func(t *testing.T) {
		// The digest waits for the cache-digest semaphore.
		b := at.newBuilder(t, &lookupStore{})
		def := at.def(at.own, at.own, at.headers, at.tc)
		step := at.newStep(def)
		if err := preprocCmd(ctx, b, step); err != nil {
			t.Fatal(err)
		}
		synctest.Test(t, func(t *testing.T) {
			b.cache.sema = semaphore.New("test-cache-digest", 1)
			_, release, err := b.cache.sema.WaitAcquire(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer release(nil)
			cctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- b.actionDigestWithInputGroups(cctx, step)
			}()
			synctest.Wait()
			select {
			case err := <-done:
				t.Fatalf("actionDigestWithInputGroups returned before semaphore was released: %v", err)
			default:
			}
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Errorf("actionDigestWithInputGroups with the semaphore held: %v; want %v", err, context.Canceled)
			}
		})
		if st := b.inputGroups.ActionStats(); st.Spliced+st.Fallbacks != 0 {
			t.Errorf("stats %+v; want no digest", st)
		}
	})

	t.Run("canceled_lookup", func(t *testing.T) {
		skipIfVerifyAll(t)
		// A step whose ctx is canceled during the lookup can't run,
		// so its inputs aren't expanded, and it isn't raced.
		store := &lookupStore{}
		b := at.newBuilder(t, store)
		b.reExecEnable = true
		def := at.def(at.own, at.own, at.headers, at.tc)
		// past the 8 verified first digests.
		for range 8 {
			step := at.newStep(def)
			if err := preprocCmd(ctx, b, step); err != nil {
				t.Fatal(err)
			}
			if err := b.execRemoteCache(ctx, step); status.Code(err) != codes.NotFound {
				t.Fatalf("execRemoteCache: %v; want NotFound", err)
			}
		}
		*def.expands = 0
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
				store.onLookup = cancel
				defer func() { store.onLookup = nil }()
				step := at.newStep(def)
				step.outputPaths = []string{"out/a.sdump"}
				if tc.name == "execRemoteCache" {
					if err := preprocCmd(ctx, b, step); err != nil {
						t.Fatal(err)
					}
				}
				if err := tc.run(cctx, step); err == nil {
					t.Fatalf("%s: nil error; want an error", tc.name)
				}
				if step.depsExpanded || step.groupedInputs == nil || *def.expands != 0 {
					t.Errorf("after canceled lookup: depsExpanded=%t groupedInputs=%v expands=%d; want not expanded", step.depsExpanded, step.groupedInputs != nil, *def.expands)
				}
				if step.metrics.Racing || step.metrics.FastLocal {
					t.Errorf("ran after canceled lookup: racing=%t fastLocal=%t", step.metrics.Racing, step.metrics.FastLocal)
				}
			})
		}
	})

	t.Run("remote_execute_expands", func(t *testing.T) {
		b := at.newBuilder(t, &lookupStore{})
		b.remoteSema = semaphore.NewPrioritized("test-remote", 1)
		def := at.def(at.own, at.own, at.headers, at.tc)
		step := at.newStep(def)
		if err := preprocCmd(ctx, b, step); err != nil {
			t.Fatal(err)
		}
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		_ = b.execRemoteExecute(cctx, step)
		if !step.depsExpanded || step.groupedInputs != nil {
			t.Errorf("after execRemoteExecute: depsExpanded=%t groupedInputs=%v; want expanded", step.depsExpanded, step.groupedInputs)
		}
	})

	t.Run("not_allowed", func(t *testing.T) {
		def := at.def(at.own, at.own, at.headers, at.tc)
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
			{"no_group_cache", func(b *Builder, step *Step) { b.inputGroups = nil }},
			{"not_action_group_stepdef", func(b *Builder, step *Step) { step.def = fakeStepDef{pure: true} }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				b := at.newBuilder(t, &lookupStore{})
				step := at.newStep(def)
				tc.setup(b, step)
				if b.prepareInputGroups(ctx, step) {
					t.Errorf("prepareInputGroups=true; want false")
				}
			})
		}
		t.Run("disabled", func(t *testing.T) {
			saved := disableActionInputGroups
			disableActionInputGroups = true
			t.Cleanup(func() { disableActionInputGroups = saved })
			b := at.newBuilder(t, &lookupStore{})
			if b.prepareInputGroups(ctx, at.newStep(def)) {
				t.Errorf("prepareInputGroups=true; want false")
			}
		})
	})

	t.Run("no_groups", func(t *testing.T) {
		// Without groups, the own inputs are the expanded inputs.
		b := at.newBuilder(t, &lookupStore{})
		def := at.def(at.own, at.own)
		step := at.newStep(def)
		if err := preprocCmd(ctx, b, step); err != nil {
			t.Fatal(err)
		}
		if !step.depsExpanded || step.groupedInputs != nil || *def.expands != 0 {
			t.Errorf("depsExpanded=%t groupedInputs=%v expands=%d; want expanded without ExpandedInputs", step.depsExpanded, step.groupedInputs, *def.expands)
		}
		if !slices.Equal(step.cmd.Inputs, at.own) {
			t.Errorf("inputs %q; want %q", step.cmd.Inputs, at.own)
		}
	})
}

// BenchmarkActionInputGroups compares the remote cache lookup preparation
// of a header-abi-dumper like step (a source, a tool, a 1,218-file header
// group and an 8,000-file toolchain group) with its expanded inputs
// (ensureExpanded and Digest) and with input groups (prepareInputGroups
// and actionDigestWithInputGroups, including the sampled verifications).
func BenchmarkActionInputGroups(b *testing.B) {
	ctx := b.Context()
	dir := b.TempDir()
	var headers, tc []path.Path
	for i := range 1218 {
		headers = append(headers, path.Path(fmt.Sprintf("prebuilts/clang-tools/linux-x86/clang-headers/d%d/h%d.h", i%30, i)))
	}
	for i := range 8000 {
		tc = append(tc, path.Path(fmt.Sprintf("prebuilts/clang/host/linux-x86/clang-r1/lib/clang/21/include/d%d/e%d/h%d.h", i%40, i%7, i)))
	}
	own := []path.Path{"external/x/a.cpp", "prebuilts/clang-tools/linux-x86/bin/header-abi-dumper", "prebuilts/clang-tools/linux-x86/lib64/libc++.so"}
	for _, f := range slices.Concat(headers, tc, own) {
		fname := filepath.Join(dir, string(f))
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(fname, []byte(f), 0644); err != nil {
			b.Fatal(err)
		}
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { hashFS.Close(context.WithoutCancel(ctx)) })
	if err := hashFS.WaitReady(ctx); err != nil {
		b.Fatal(err)
	}
	at := &actionGroupsTest{dir: dir, hashFS: hashFS, own: own}
	def := at.def(own, own, execute.InputGroup{Key: "headers", Paths: headers}, execute.InputGroup{Key: "tc", Paths: tc})
	cache, err := NewCache(ctx, CacheOptions{Store: &lookupStore{}, EnableRead: true})
	if err != nil {
		b.Fatal(err)
	}
	bld := &Builder{
		path:              NewPath(dir, "out"),
		hashFS:            hashFS,
		inputGroups:       execute.NewInputGroupCache("out"),
		cache:             cache,
		cacheSema:         semaphore.New("bench-cache", 1),
		preprocSema:       semaphore.NewPrioritized("bench-preproc", 1),
		reCacheEnableRead: true,
		remoteExec:        &remoteexec.RemoteExec{},
		start:             time.Now(),
	}
	// compute the file digests before the first mode.
	warm := at.newStep(def)
	ensureExpanded(ctx, bld, warm)
	want, err := warm.cmd.Digest(ctx, nil)
	if err != nil {
		b.Fatal(err)
	}
	for _, mode := range []string{"flat", "groups"} {
		b.Run(mode, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				step := at.newStep(def)
				switch mode {
				case "flat":
					ensureExpanded(ctx, bld, step)
				case "groups":
					if !bld.prepareInputGroups(ctx, step) {
						b.Fatal("no input groups")
					}
					if err := bld.actionDigestWithInputGroups(ctx, step); err != nil {
						b.Fatal(err)
					}
				}
				d, err := step.cmd.Digest(ctx, nil)
				if err != nil {
					b.Fatal(err)
				}
				if d != want {
					b.Fatalf("digest %s; want %s", d, want)
				}
			}
		})
	}
}
