// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package execute

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
)

// TestDigestWithInputGroupsMissingDir checks that a group with a dir that
// HashFS has but that doesn't exist (such as a scanned source dir that
// was removed) isn't spliced: Stat drops it from the flat inputs, but
// Entries returns it for the group.
func TestDigestWithInputGroupsMissingDir(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	writeFiles(t, dir, "src/a.cc", "tc/a.h", "tc/vdir/x.h")
	hashFS := newTestHashFS(t)
	if _, err := hashFS.Entries(ctx, dir, []path.Path{"tc/vdir"}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(dir, "tc/vdir")); err != nil {
		t.Fatal(err)
	}
	g := InputGroup{Key: "tc", Name: "tc", Paths: []path.Path{"tc/a.h", "tc/vdir"}}
	newCmd := func(inputs []path.Path, groups []InputGroup, gc *InputGroupCache) *Cmd {
		return &Cmd{ID: "cc", Args: []string{"cc"}, WorkspaceRoot: dir, WorkDir: ".", Pure: true, HashFS: hashFS, Inputs: inputs, InputGroups: groups, InputGroupCache: gc}
	}
	// Run DigestWithInputGroups before Stat observes the deletion so
	// Entries returns the cached dir and the Stat check in subtree rejects it.
	gc := NewInputGroupCache("")
	got, ok, err := newCmd([]path.Path{"src/a.cc"}, []InputGroup{g}, gc).DigestWithInputGroups(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// the flat inputs of an action digest are those that Stat finds.
	var flat []path.Path
	for _, p := range newCmd([]path.Path{"src/a.cc"}, []InputGroup{g}, nil).flattenInputGroups() {
		if _, err := hashFS.Stat(ctx, dir, p); err == nil {
			flat = append(flat, p)
		}
	}
	want, err := newCmd(flat, nil, nil).Digest(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Errorf("DigestWithInputGroups=%s, true; want false (flat %s, inputs %q)", got, want, flat)
	}
	if !gc.Unusable(g.Key) {
		t.Errorf("Unusable=false; want true")
	}
}

// TestDigestWithInputGroups checks that DigestWithInputGroups gives the
// flat action digest, also with a canonicalized working dir, and that it
// doesn't fall back to the flat computation itself.
func TestDigestWithInputGroups(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	var tc, gen, cgen, outg, wdg []path.Path
	for i := range 10 {
		tc = append(tc, path.Path(fmt.Sprintf("tc/include/d%d/h%d.h", i%3, i)))
		gen = append(gen, path.Path(fmt.Sprintf("out/Default/inc/d%d/h%d.h", i%3, i)))
		cgen = append(cgen, path.Path(fmt.Sprintf("out/x/inc/d%d/h%d.h", i%3, i)))
		outg = append(outg, path.Path(fmt.Sprintf("out/y%d/h%d.h", i%3, i)))
		wdg = append(wdg, path.Path(fmt.Sprintf("out/x/gen/d%d/h%d.h", i%3, i)))
	}
	ownDefault := []path.Path{"src/a.cc", "out/Default/obj/b.o"}
	// an own input that canonicalizeDir moves into out/x/inc.
	ownInc := []path.Path{"src/a.cc", "out/Default/inc/extra.h"}
	ownBuild := []path.Path{"src/a.cc", "build/Default/obj/b.o"}
	writeFiles(t, dir, slices.Concat(tc, gen, cgen, outg, wdg, ownDefault, ownInc, ownBuild, []path.Path{"src/b.h"})...)
	hashFS := newTestHashFS(t)
	tcGroup := InputGroup{Key: "tc", Name: "tc", Paths: tc}
	genGroup := InputGroup{Key: "gen", Name: "gen", Paths: gen}
	cgenGroup := InputGroup{Key: "cgen", Name: "cgen", Paths: cgen}
	outGroup := InputGroup{Key: "out", Name: "out", Paths: outg}
	wdGroup := InputGroup{Key: "wd", Name: "wd", Paths: wdg}
	// a group whose dir holds the own src/a.cc.
	srcGroup := InputGroup{Key: "src", Name: "src", Paths: []path.Path{"src/b.h"}}
	newCmd := func(canonicalize bool, workDir path.Path) *Cmd {
		return &Cmd{
			ID:              "cc",
			Args:            []string{"clang", "-c", "../../src/a.cc"},
			WorkspaceRoot:   dir,
			WorkDir:         workDir,
			Pure:            true,
			HashFS:          hashFS,
			CanonicalizeDir: canonicalize,
		}
	}
	for _, tt := range []struct {
		name         string
		canonicalize bool
		workDir      path.Path
		own          []path.Path
		groups       []InputGroup
		spliced      bool
		partial      bool
	}{
		{name: "tc", groups: []InputGroup{tcGroup}, spliced: true},
		{name: "tc_canonicalize", canonicalize: true, groups: []InputGroup{tcGroup}, spliced: true},
		// a group under the working dir.
		{name: "gen", groups: []InputGroup{genGroup}, spliced: true},
		{name: "gen_canonicalize", canonicalize: true, groups: []InputGroup{genGroup}},
		// a group under the canonical dir, into which an own input is
		// moved.
		{name: "group_under_cdir", canonicalize: true, own: ownInc, groups: []InputGroup{cgenGroup}},
		{name: "group_under_cdir_no_canonicalize", own: ownInc, groups: []InputGroup{cgenGroup}, spliced: true},
		// a group above the canonical dir.
		{name: "group_above_cdir", canonicalize: true, workDir: "build/Default", own: ownBuild, groups: []InputGroup{outGroup}},
		// the working dir is the canonical dir, so nothing is moved.
		{name: "workdir_is_cdir", canonicalize: true, workDir: "out/x", groups: []InputGroup{wdGroup}, spliced: true},
		{name: "workdir_root", canonicalize: true, workDir: ".", groups: []InputGroup{tcGroup}, spliced: true},
		{name: "partial_canonicalize", canonicalize: true, groups: []InputGroup{tcGroup, srcGroup}, spliced: true, partial: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			workDir := cmp.Or(tt.workDir, "out/Default")
			own := tt.own
			if own == nil {
				own = ownDefault
			}
			gc := NewInputGroupCache("")
			c := newCmd(tt.canonicalize, workDir)
			c.Inputs, c.InputGroups, c.InputGroupCache = slices.Clone(own), tt.groups, gc
			got, ok, err := c.DigestWithInputGroups(ctx)
			if err != nil {
				t.Fatal(err)
			}
			fc := newCmd(tt.canonicalize, workDir)
			fc.Inputs = slices.Clone(own)
			for _, g := range tt.groups {
				fc.Inputs = append(fc.Inputs, g.Paths...)
			}
			want, err := fc.Digest(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if ok != tt.spliced {
				t.Fatalf("DigestWithInputGroups spliced=%t (%s, flat %s); want %t", ok, got, want, tt.spliced)
			}
			st := gc.ActionStats()
			if !ok {
				if !got.IsZero() || !c.ActionDigest().IsZero() {
					t.Errorf("digest %s (cmd %s) without splicing; want none", got, c.ActionDigest())
				}
				if st.Fallbacks != 1 || st.Spliced != 0 {
					t.Errorf("stats %+v; want fallbacks=1", st)
				}
				return
			}
			if got != want {
				t.Errorf("digest %s; want flat %s", got, want)
			}
			if c.ActionDigest() != got {
				t.Errorf("cmd action digest %s; want %s", c.ActionDigest(), got)
			}
			wantSt := InputGroupStats{Spliced: 1}
			if tt.partial {
				wantSt.Partial = 1
			}
			if st != wantSt {
				t.Errorf("stats %+v; want %+v", st, wantSt)
			}
			if kst := gc.Stats(); kst != (InputGroupStats{}) {
				t.Errorf("lookup key stats %+v; want none", kst)
			}
			if len(c.GroupSplice().Groups) == 0 || (len(c.GroupSplice().Groups) < len(tt.groups)) != tt.partial {
				t.Errorf("spliced groups %v of %d; want partial=%t", c.GroupSplice().Groups, len(tt.groups), tt.partial)
			}
			var wantMode spliceMode
			if tt.partial {
				wantMode |= splicePartial
			}
			if tt.canonicalize && workDir != "out/x" && workDir != "." {
				wantMode |= spliceCanonicalized
			}
			if s := c.GroupSplice(); s.mode != wantMode {
				t.Errorf("GroupSplice %+v; want mode %d", s, wantMode)
			}
		})
	}
}

// TestDigestWithInputGroupsNoDigest checks that DigestWithInputGroups
// leaves c without an action digest and spliced groups, and counts no
// spliced digest, when it fails, falls back or is canceled.
func TestDigestWithInputGroupsNoDigest(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	var tc []path.Path
	for i := range 4 {
		tc = append(tc, path.Path(fmt.Sprintf("tc/d%d/h%d.h", i%2, i)))
	}
	writeFiles(t, dir, append(tc, "src/a.cc")...)
	hashFS := newTestHashFS(t)
	stale := digest.Digest{Hash: "stale", SizeBytes: 5}
	newCmd := func(gc *InputGroupCache) *Cmd {
		c := &Cmd{
			ID:              "cc",
			Args:            []string{"clang", "-c", "src/a.cc"},
			WorkspaceRoot:   dir,
			WorkDir:         ".",
			Pure:            true,
			HashFS:          hashFS,
			Inputs:          []path.Path{"src/a.cc"},
			InputGroups:     []InputGroup{{Key: "tc", Name: "tc", Paths: tc}},
			InputGroupCache: gc,
		}
		c.SetActionDigest(stale)
		return c
	}
	check := func(t *testing.T, c *Cmd, gc *InputGroupCache, d digest.Digest, ok bool, wantSt InputGroupStats) {
		t.Helper()
		if ok || !d.IsZero() || !c.ActionDigest().IsZero() {
			t.Errorf("DigestWithInputGroups=%s, %t, cmd digest %s; want none", d, ok, c.ActionDigest())
		}
		if len(c.GroupSplice().Groups) > 0 {
			t.Errorf("spliced=true; want false")
		}
		if st := gc.ActionStats(); st != wantSt {
			t.Errorf("stats %+v; want %+v", st, wantSt)
		}
	}
	t.Run("command_error", func(t *testing.T) {
		gc := NewInputGroupCache("")
		c := newCmd(gc)
		c.Args = nil
		d, ok, err := c.DigestWithInputGroups(ctx)
		if err == nil {
			t.Errorf("DigestWithInputGroups err=nil; want error")
		}
		check(t, c, gc, d, ok, InputGroupStats{})
	})
	t.Run("fallback", func(t *testing.T) {
		gc := NewInputGroupCache("tc")
		c := newCmd(gc)
		d, ok, err := c.DigestWithInputGroups(ctx)
		if err != nil {
			t.Fatal(err)
		}
		check(t, c, gc, d, ok, InputGroupStats{Fallbacks: 1})
	})
	t.Run("broken", func(t *testing.T) {
		gc := NewInputGroupCache("")
		gc.ReportActionMismatch(ctx, "other", nil, "a", "b")
		c := newCmd(gc)
		d, ok, err := c.DigestWithInputGroups(ctx)
		if err != nil {
			t.Fatal(err)
		}
		check(t, c, gc, d, ok, InputGroupStats{Fallbacks: 1, Mismatches: 1})
	})
	t.Run("broken_while_computing", func(t *testing.T) {
		gc := NewInputGroupCache("")
		broken := false
		hfs, err := hashfs.New(ctx, hashfs.Option{
			Ignore: func(context.Context, string) bool {
				if !broken {
					broken = true
					gc.ReportMismatch(ctx, "other", nil, "a", "b")
				}
				return false
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { hfs.Close(context.WithoutCancel(ctx)) })
		if err := hfs.WaitReady(ctx); err != nil {
			t.Fatal(err)
		}
		c := newCmd(gc)
		c.HashFS = hfs
		// Directory own input causes updateDir to invoke Ignore
		// synchronously inside inputRootDigestWithGroups.
		c.Inputs = []path.Path{"src/"}
		d, ok, err := c.DigestWithInputGroups(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !broken {
			t.Fatal("Ignore callback was not invoked")
		}
		check(t, c, gc, d, ok, InputGroupStats{Fallbacks: 1})
	})
	t.Run("canceled", func(t *testing.T) {
		gc := NewInputGroupCache("")
		c := newCmd(gc)
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		d, ok, err := c.DigestWithInputGroups(cctx)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("DigestWithInputGroups err=%v; want %v", err, context.Canceled)
		}
		check(t, c, gc, d, ok, InputGroupStats{})
	})
	t.Run("canceled_warm", func(t *testing.T) {
		gc := NewInputGroupCache("")
		warm := newCmd(gc)
		if _, ok, err := warm.DigestWithInputGroups(ctx); err != nil || !ok {
			t.Fatalf("warm DigestWithInputGroups=%t, %v; want spliced", ok, err)
		}
		c := newCmd(gc)
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		d, ok, err := c.DigestWithInputGroups(cctx)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("DigestWithInputGroups err=%v; want %v", err, context.Canceled)
		}
		check(t, c, gc, d, ok, InputGroupStats{Spliced: 1})
	})
}

// TestDigestInputGroupsBroken checks that Digest doesn't splice groups
// once a mismatch turned them off.
func TestDigestInputGroupsBroken(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	tc := []path.Path{"tc/a/x.h", "tc/b/y.h"}
	writeFiles(t, dir, tc...)
	hashFS := newTestHashFS(t)
	gc := NewInputGroupCache("")
	newCmd := func() *Cmd {
		return &Cmd{ID: "cc", Args: []string{"cc"}, WorkspaceRoot: dir, WorkDir: ".", Pure: true, HashFS: hashFS, InputGroups: []InputGroup{{Key: "tc", Paths: tc}}, InputGroupCache: gc}
	}
	want, err := newCmd().Digest(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	gc.ReportMismatch(ctx, "step", nil, "a", "b")
	c := newCmd()
	got, err := c.Digest(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got != want || len(c.GroupSplice().Groups) > 0 {
		t.Errorf("Digest after mismatch=%s, spliced=%t; want %s, false", got, len(c.GroupSplice().Groups) > 0, want)
	}
	if st := gc.Stats(); st.Spliced != 1 {
		t.Errorf("stats %+v; want spliced=1", st)
	}
}

// TestInputGroupCacheActionVerification checks the verification
// sampling and counters of action digests, separate from those of the
// lookup keys.
func TestInputGroupCacheActionVerification(t *testing.T) {
	saved := verifyInputGroups
	verifyInputGroups = false
	t.Cleanup(func() { verifyInputGroups = saved })
	ctx := t.Context()
	gc := NewInputGroupCache("")
	a := InputGroup{Key: "a", Name: "a"}
	c := GroupSplice{Groups: []InputGroup{a}}
	for i := range verifyFirstGroupUses {
		if !gc.ShouldVerifyKey(c) {
			t.Errorf("key %d: ShouldVerifyKey=false; want true", i)
		}
	}
	gc.KeyVerified(c)
	if gc.ShouldVerifyKey(c) {
		t.Errorf("key %d: ShouldVerifyKey=true; want false", verifyFirstGroupUses)
	}
	// the action digests have their own budget, and are verified
	// until a verification passed.
	for i := range verifyFirstGroupUses + 2 {
		if !gc.ShouldVerifyAction(c) {
			t.Errorf("action %d: ShouldVerifyAction=false; want true", i)
		}
	}
	gc.ActionVerified(c)
	if gc.ShouldVerifyAction(c) {
		t.Errorf("verified action: ShouldVerifyAction=true; want false")
	}
	// a mode not seen before.
	cp := GroupSplice{Groups: []InputGroup{a}, mode: splicePartial}
	if !gc.ShouldVerifyAction(cp) {
		t.Errorf("first partial action: ShouldVerifyAction=false; want true")
	}
	if got, want := gc.ActionStats().Verified, int64(verifyFirstGroupUses+3); got != want {
		t.Errorf("action verified=%d; want %d", got, want)
	}
	if got, want := gc.Stats().Verified, int64(verifyFirstGroupUses); got != want {
		t.Errorf("key verified=%d; want %d", got, want)
	}

	gc.CountActionStep()
	gc.CountActionStep()
	gc.CountActionExpanded()
	if st := gc.ActionStats(); st.Steps != 2 || st.Expanded != 1 {
		t.Errorf("action stats %+v; want steps=2 expanded=1", st)
	}
	if gc.Broken() {
		t.Fatalf("Broken=true before a mismatch")
	}
	gc.ReportActionMismatch(ctx, "step", []InputGroup{a}, "got", "want")
	if !gc.Broken() {
		t.Errorf("Broken=false after ReportActionMismatch")
	}
	if ast, kst := gc.ActionStats(), gc.Stats(); ast.Mismatches != 1 || kst.Mismatches != 0 || kst.Steps != 0 {
		t.Errorf("mismatches: action %+v, key %+v; want 1 action mismatch only", ast, kst)
	}
}

// TestInputGroupCacheUnusable checks that Unusable reports the groups
// that can't be used as subtrees.
func TestInputGroupCacheUnusable(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	writeFiles(t, dir, "tc/a/x.h", "tc/b/y.h", "src/a.cc")
	hashFS := newTestHashFS(t)
	gc := NewInputGroupCache("")
	good := InputGroup{Key: "good", Name: "good", Paths: []path.Path{"tc/a/x.h", "tc/b/y.h"}}
	// no common dir.
	bad := InputGroup{Key: "bad", Name: "bad", Paths: []path.Path{"tc/a/x.h", "src/a.cc"}}
	for _, g := range []InputGroup{good, bad} {
		c := &Cmd{ID: "cc", Args: []string{"cc"}, WorkspaceRoot: dir, WorkDir: ".", Pure: true, HashFS: hashFS, InputGroups: []InputGroup{g}, InputGroupCache: gc}
		if _, _, err := c.DigestWithInputGroups(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if gc.Unusable(good.Key) || !gc.Unusable(bad.Key) || gc.Unusable("unknown") {
		t.Errorf("Unusable: good %t, bad %t, unknown %t; want false, true, false", gc.Unusable(good.Key), gc.Unusable(bad.Key), gc.Unusable("unknown"))
	}
	if st := gc.ActionStats(); st.Spliced != 1 || st.Fallbacks != 1 {
		t.Errorf("stats %+v; want spliced=1 fallbacks=1", st)
	}
}

// BenchmarkActionDigestInputGroups compares the action digest of a
// header-abi-dumper like step (a source, a tool, a 1,218-file header
// group and an 8,000-file toolchain group) from the flat inputs (Digest)
// with DigestWithInputGroups. In the split mode, the header group also
// has a path in lib64, so its dir holds the tool and its library, and it
// is split.
func BenchmarkActionDigestInputGroups(b *testing.B) {
	ctx := b.Context()
	dir := b.TempDir()
	var headers, tc, srcs []path.Path
	for i := range 1218 {
		headers = append(headers, path.Path(fmt.Sprintf("prebuilts/clang-tools/linux-x86/clang-headers/d%d/h%d.h", i%30, i)))
	}
	for i := range 8000 {
		tc = append(tc, path.Path(fmt.Sprintf("prebuilts/clang/host/linux-x86/clang-r1/lib/clang/21/include/d%d/e%d/h%d.h", i%40, i%7, i)))
	}
	for i := range 64 {
		srcs = append(srcs, path.Path(fmt.Sprintf("external/x/f%d.cpp", i)))
	}
	tools := []path.Path{"prebuilts/clang-tools/linux-x86/bin/header-abi-dumper", "prebuilts/clang-tools/linux-x86/lib64/libc++.so"}
	writeFiles(b, dir, slices.Concat(headers, tc, srcs, tools)...)
	hashFS := newTestHashFS(b)
	// compute the file digests before the first mode.
	warm := &Cmd{ID: "warm", Args: []string{"x"}, WorkspaceRoot: dir, WorkDir: ".", Pure: true, HashFS: hashFS, Inputs: slices.Concat(headers, tc, srcs, tools)}
	if _, err := warm.Digest(ctx, nil); err != nil {
		b.Fatal(err)
	}
	groups := []InputGroup{{Key: "headers", Paths: headers}, {Key: "tc", Paths: tc}}
	stddef := path.Path("prebuilts/clang-tools/linux-x86/lib64/clang/21/include/stddef.h")
	writeFiles(b, dir, stddef)
	splitGroups := []InputGroup{{Key: "headers-split", Paths: append(slices.Clone(headers), stddef)}, {Key: "tc", Paths: tc}}
	gc := NewInputGroupCache("out")
	for _, mode := range []string{"flat", "groups", "split"} {
		b.Run(mode, func(b *testing.B) {
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				src := srcs[i%len(srcs)]
				c := &Cmd{
					ID:            "abi",
					Args:          []string{string(tools[0]), string(src), "-o", "out/a.sdump"},
					WorkspaceRoot: dir,
					WorkDir:       ".",
					Pure:          true,
					HashFS:        hashFS,
				}
				switch mode {
				case "flat":
					c.Inputs = slices.Concat([]path.Path{src}, tools, headers, tc)
					if _, err := c.Digest(ctx, nil); err != nil {
						b.Fatal(err)
					}
				case "groups", "split":
					c.Inputs = append([]path.Path{src}, tools...)
					c.InputGroups, c.InputGroupCache = groups, gc
					if mode == "split" {
						c.InputGroups = splitGroups
					}
					if _, ok, err := c.DigestWithInputGroups(ctx); err != nil || !ok {
						b.Fatalf("DigestWithInputGroups: %t, %v", ok, err)
					}
				}
				i++
			}
		})
	}
}

// TestDigestWithInputGroupsSAbiDumpLike checks a header-abi-dumper like
// step: the tool and its libraries (one a symlink) are own inputs in the
// dir of the clang-tools header group, and the step has own headers
// through a dir symlink. The header group is split and the toolchain
// group spliced, and the digest is the flat one.
func TestDigestWithInputGroupsSAbiDumpLike(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses symlinks")
	}
	ctx := t.Context()
	dir := t.TempDir()
	const ct path.Path = "prebuilts/clang-tools/linux-x86"
	var headers, tc []path.Path
	for i := range 12 {
		headers = append(headers, path.Path(fmt.Sprintf("%s/clang-headers/d%d/h%d.h", ct, i%3, i)))
		tc = append(tc, path.Path(fmt.Sprintf("prebuilts/clang/host/linux-x86/clang-r1/include/d%d/h%d.h", i%3, i)))
	}
	// a header group path outside clang-headers, so the group dir is
	// clang-tools/linux-x86.
	headers = append(headers, ct+"/lib64/clang/21/include/stddef.h")
	guiTarget := []path.Path{"frameworks/native/libs/gui/include/gui/A.h", "frameworks/native/libs/gui/include/gui/B.h"}
	files := slices.Concat(headers, tc, guiTarget, []path.Path{"external/x/a.cpp", ct + "/bin/header-abi-dumper", ct + "/lib64/libc++.so.1"})
	writeFiles(t, dir, files...)
	writeSymlinks(t, dir,
		[2]string{"libc++.so.1", string(ct) + "/lib64/libc++.so"},
		[2]string{"../libs/gui/include/gui", "frameworks/native/include/gui"},
		[2]string{"A.h", "frameworks/native/libs/gui/include/gui/link"},
		// a symlink that leaves its dir in the header group.
		[2]string{"../../clang-headers/d0", string(ct) + "/lib64/clang/d0link"},
	)
	headersLink := append(slices.Clone(headers), ct+"/lib64/clang/d0link")
	// with a path through the symlink.
	headersThrough := append(slices.Clone(headersLink), ct+"/lib64/clang/d0link/h0.h")
	hashFS := newTestHashFS(t)
	own := []path.Path{"external/x/a.cpp", ct + "/bin/header-abi-dumper", ct + "/lib64/libc++.so", ct + "/lib64/libc++.so.1",
		"frameworks/native/include/gui", "frameworks/native/include/gui/A.h", guiTarget[0], guiTarget[1]}
	for _, tt := range []struct {
		name    string
		own     []path.Path
		headers []path.Path
		ok      bool
	}{
		{name: "split", own: own, headers: headers, ok: true},
		{name: "split_symlink_leaving_subdir", own: own, headers: headersLink, ok: true},
		// d0link is an own entry then, and the tree would merge
		// h0.h into the spliced clang-headers.
		{name: "split_symlink_leaving_subdir_with_path_through", own: own, headers: headersThrough},
		{
			// the dir symlink has a symlink under it.
			name:    "symlink_under_dir_symlink",
			own:     append(slices.Clone(own), "frameworks/native/include/gui/link"),
			headers: headers,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			groups := []InputGroup{{Key: tt.name + "headers", Name: "headers", Paths: tt.headers}, {Key: "tc", Name: "tc", Paths: tc}}
			newCmd := func() *Cmd {
				return &Cmd{ID: "abi", Args: []string{string(ct) + "/bin/header-abi-dumper"}, WorkspaceRoot: dir, WorkDir: ".", Pure: true, HashFS: hashFS}
			}
			fc := newCmd()
			fc.Inputs = slices.Concat(tt.own, tt.headers, tc)
			want, err := fc.Digest(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			gc := NewInputGroupCache("out")
			c := newCmd()
			c.Inputs, c.InputGroups, c.InputGroupCache = slices.Clone(tt.own), groups, gc
			got, ok, err := c.DigestWithInputGroups(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if ok != tt.ok {
				t.Fatalf("spliced=%t; want %t (reasons %q)", ok, tt.ok, gc.action.reasonCounts())
			}
			if !ok {
				if rc := gc.action.reasonCounts(); !slices.Equal(rc, []string{"symlink=1"}) {
					t.Errorf("reasons %q; want symlink=1", rc)
				}
				return
			}
			if got != want {
				t.Errorf("digest %s; want flat %s", got, want)
			}
			if st := gc.ActionStats(); st.Spliced != 1 || st.Partial != 1 {
				t.Errorf("stats %+v; want spliced=partial=1", st)
			}
			if rc := gc.action.reasonCounts(); !slices.Equal(rc, []string{"split=1"}) {
				t.Errorf("reasons %q; want split=1", rc)
			}
			if keys := len(c.GroupSplice().Groups); keys != 2 {
				t.Errorf("%d groups spliced; want 2", keys)
			}
			// the gui symlink has entries under it.
			if mode := c.GroupSplice().mode; mode != splicePartial|spliceSymlinkDir {
				t.Errorf("splice mode %b; want partial and symlink dir", mode)
			}
		})
	}
}

// TestSplitGroupRemovedMembers checks that a split group doesn't splice a
// subdir whose members were removed after the group subtree was built.
func TestSplitGroupRemovedMembers(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	group := InputGroup{Key: "tc", Name: "tc", Paths: []path.Path{"tc/a/x.h", "tc/b/y.h"}}
	writeFiles(t, dir, "src/a.cc", "tc/a/x.h", "tc/b/y.h", "tc/extra.txt")
	hashFS := newTestHashFS(t)
	gc := NewInputGroupCache("")
	newCmd := func(inputs ...path.Path) *Cmd {
		return &Cmd{ID: "cc", Args: []string{"cc"}, WorkspaceRoot: dir, WorkDir: ".", Pure: true, HashFS: hashFS, Inputs: inputs}
	}
	c := newCmd("src/a.cc")
	c.InputGroups, c.InputGroupCache = []InputGroup{group}, gc
	if _, ok, err := c.DigestWithInputGroups(ctx); err != nil || !ok {
		t.Fatalf("DigestWithInputGroups=%t, %v; want spliced", ok, err)
	}
	if err := hashFS.Remove(ctx, dir, "tc/b/y.h"); err != nil {
		t.Fatal(err)
	}
	// tc/extra.txt splits the group.
	c = newCmd("src/a.cc", "tc/extra.txt")
	c.InputGroups, c.InputGroupCache = []InputGroup{group}, gc
	got, ok, err := c.DigestWithInputGroups(ctx)
	if err != nil || !ok {
		t.Fatalf("DigestWithInputGroups=%t, %v; want spliced", ok, err)
	}
	want, err := newCmd("src/a.cc", "tc/extra.txt", "tc/a/x.h", "tc/b/y.h").Digest(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("digest %s; want flat %s", got, want)
	}
}
