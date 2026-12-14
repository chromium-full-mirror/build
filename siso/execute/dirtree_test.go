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
	stdpath "path"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

func dtWriteFiles(tb testing.TB, dir string, files ...path.Path) {
	tb.Helper()
	for _, f := range files {
		fname := filepath.Join(dir, string(f))
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(fname, []byte(f), 0644); err != nil {
			tb.Fatal(err)
		}
	}
}

func dtWriteSymlinks(tb testing.TB, dir string, links ...[2]string) {
	tb.Helper()
	for _, l := range links {
		fname := filepath.Join(dir, l[1])
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			tb.Fatal(err)
		}
		if err := os.Symlink(l[0], fname); err != nil {
			tb.Fatal(err)
		}
	}
}

func dtNewHashFS(tb testing.TB) *hashfs.HashFS {
	tb.Helper()
	ctx := tb.Context()
	hfs, err := hashfs.New(ctx, hashfs.Option{StateFile: filepath.Join(tb.TempDir(), ".siso_fs_state")})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		if err := hfs.Close(context.WithoutCancel(ctx)); err != nil {
			tb.Errorf("hashFS.Close: %v", err)
		}
	})
	if err := hfs.WaitReady(ctx); err != nil {
		tb.Fatal(err)
	}
	return hfs
}

func buildTestDirTree(tb testing.TB, hfs *hashfs.HashFS, dir, key, name string, paths []path.Path) DirTreeInput {
	tb.Helper()
	ents, err := hfs.Entries(tb.Context(), dir, paths)
	if err != nil {
		tb.Fatalf("Entries(%s): %v", name, err)
	}
	node, err := merkletree.BuildDirNode(ents)
	if err != nil {
		tb.Fatalf("BuildDirNode(%s): %v", name, err)
	}
	return DirTreeInput{Key: key, Name: name, Node: node}
}

// TestCmdDigestWithDirTrees checks DirTree action and key digests against flat
// Cmd.Digest across source/own-input placement, dir targets, symlinks, overlaps,
// subsets, and unclean paths.
func TestCmdDigestWithDirTrees(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses symlinks")
	}
	ctx := t.Context()
	dir := t.TempDir()
	tc := "prebuilts/clang/host/clang-r1"
	var toolchain []path.Path
	for i := range 40 {
		f := path.Path(fmt.Sprintf("%s/lib/clang/include/sub%d/h%d.h", tc, i%5, i))
		toolchain = append(toolchain, f)
	}
	toolchain = append(toolchain, path.Path(tc+"/bin/clang"), path.Path(tc+"/lib/libc++.so.1"))
	dtWriteFiles(t, dir, slices.Concat(toolchain, []path.Path{
		"other/x/a.h",
		"tc2/lib/clang/21/include/stddef.h",
		"tc2/lib/clang/21/include/x.h",
		"tc2/bin/clang",
		"tc3/lib/a.h",
		"tc3/bin/x",
		"tc4/bin/x",
		"tc4/y",
		"src/a.cc", "src/b.h", "src/c.cc",
		path.Path(tc + "/extra.txt"),
		path.Path(tc + "/lib/notmember.h"),
		"out/gen/g.h",
		"lib/inc/x.h", "lib/inc/y.h", "lib/inc/z.h",
	})...)
	dtWriteSymlinks(t, dir,
		[2]string{"clang", tc + "/bin/clang++"},
		[2]string{"libc++.so.1", tc + "/lib/libc++.so"},
		[2]string{"../../prebuilts/clang/host/clang-r1/bin/clang", "other/x/cc"},
		[2]string{"21", "tc2/lib/clang/current"},
		[2]string{"../../tc3/lib", "tc3/bin/cur"},
		[2]string{"..", "tc4/bin/self"},
		[2]string{"a.cc", "src/link.cc"},
		[2]string{"../" + tc + "/lib", "src/tclib"},
		[2]string{"tc2", "tc2link"},
	)
	toolchain = append(toolchain, path.Path(tc+"/bin/clang++"), path.Path(tc+"/lib/libc++.so"))
	escaping := []path.Path{"other/x/a.h", "other/x/cc"}
	dirOrder := []path.Path{"tc2/lib/clang/current/include/stddef.h", "tc2/lib/clang/current", "tc2/bin/clang"}
	outAndBack := []path.Path{"tc3/bin/cur", "tc3/bin/cur/a.h", "tc3/lib/a.h", "tc3/bin/x"}
	selfLink := []path.Path{"tc4/bin/self", "tc4/bin/self/y", "tc4/y", "tc4/bin/x"}
	underLink := []path.Path{"tc2link/lib/clang/21/include/stddef.h", "tc2link/lib/clang/21/include/x.h"}
	libIncPaths := []path.Path{"lib/inc/x.h", "lib/inc/y.h"}

	hfs := dtNewHashFS(t)
	tcTree := buildTestDirTree(t, hfs, dir, "toolchain", "toolchain", toolchain)
	libInc := buildTestDirTree(t, hfs, dir, "lib-inc", "lib-inc", libIncPaths)

	type namedPaths struct {
		key   string
		paths []path.Path
	}
	for _, tt := range []struct {
		name     string
		workDir  path.Path
		inputs   []path.Path
		trees    []DirTreeInput
		extra    []namedPaths
		wantUsed bool
	}{
		{name: "source_and_tree", inputs: []path.Path{"src/a.cc", "src/b.h"}, trees: []DirTreeInput{tcTree}, wantUsed: true},
		{name: "own_input_in_tree", inputs: []path.Path{"src/a.cc", path.Path(tc + "/bin/clang++")}, trees: []DirTreeInput{tcTree}, wantUsed: true},
		{name: "own_input_under_tree_dir", inputs: []path.Path{"src/a.cc", path.Path(tc + "/extra.txt")}, trees: []DirTreeInput{tcTree}, wantUsed: true},
		{name: "own_input_under_second_tree_dir", inputs: []path.Path{"src/c.cc"}, trees: []DirTreeInput{tcTree}, extra: []namedPaths{{"src-b", []path.Path{"src/b.h", "src/a.cc"}}}, wantUsed: true},
		{name: "own_dir_input_above_second_tree_dir", inputs: []path.Path{"src/a.cc", "lib/"}, trees: []DirTreeInput{libInc, tcTree}, wantUsed: true},
		{name: "own_dir_input_above_only_tree_dir", inputs: []path.Path{"src/a.cc", "lib/"}, trees: []DirTreeInput{libInc}, wantUsed: true},
		{name: "own_dir_input_above_tree", inputs: []path.Path{"src/a.cc", "prebuilts/clang"}, trees: []DirTreeInput{tcTree}, wantUsed: true},
		{name: "own_dir_target_above_tree", inputs: []path.Path{"src/a.cc", "prebuilts/clang/"}, trees: []DirTreeInput{tcTree}, wantUsed: true},
		{name: "own_symlink", inputs: []path.Path{"src/link.cc"}, trees: []DirTreeInput{tcTree}, wantUsed: true},
		{name: "own_dir_symlink", inputs: []path.Path{"src/a.cc", "src/tclib"}, trees: []DirTreeInput{tcTree}, wantUsed: true},
		{name: "own_dir_symlink_with_path_through", inputs: []path.Path{"src/a.cc", "src/tclib", "src/tclib/notmember.h"}, trees: []DirTreeInput{tcTree}, wantUsed: true},
		{name: "own_symlink_over_tree_dir", inputs: []path.Path{"src/a.cc", "tc2link"}, extra: []namedPaths{{"under-link", underLink}}, wantUsed: true},
		{name: "tree_under_dir_symlink", inputs: []path.Path{"src/a.cc"}, extra: []namedPaths{{"under-link", underLink}}, wantUsed: true},
		{name: "escaping_symlink_tree", inputs: []path.Path{"src/a.cc"}, extra: []namedPaths{{"escaping", escaping}}, wantUsed: true},
		{name: "workdir_in_tree", workDir: path.Path(tc + "/bin"), inputs: []path.Path{"src/a.cc"}, trees: []DirTreeInput{tcTree}, wantUsed: true},
		{name: "two_trees", inputs: []path.Path{"src/a.cc", "out/gen/g.h"}, trees: []DirTreeInput{tcTree}, extra: []namedPaths{{"src", []path.Path{"src/b.h", "src/a.cc"}}}, wantUsed: true},
		{name: "symlink_dir_after_files", inputs: []path.Path{"src/a.cc"}, extra: []namedPaths{{"dirOrder", dirOrder}}, wantUsed: true},
		{name: "symlink_out_and_back", inputs: []path.Path{"src/a.cc"}, extra: []namedPaths{{"outAndBack", outAndBack}}, wantUsed: true},
		// Symlink targeting parent of link triggers cycle fallback cleanly.
		{name: "symlink_to_tree_root", inputs: []path.Path{"src/a.cc"}, extra: []namedPaths{{"selfLink", selfLink}}, wantUsed: false},
		// Unclean own input alongside a symlink falls back cleanly.
		{name: "unclean_own_input_into_tree", inputs: []path.Path{"src/a.cc", path.Path("src/../" + tc + "/extra.txt")}, trees: []DirTreeInput{tcTree}, wantUsed: false},
		{name: "subset_tree", inputs: []path.Path{"src/a.cc"}, trees: []DirTreeInput{tcTree}, extra: []namedPaths{{"tc-bin", []path.Path{path.Path(tc + "/bin/clang")}}}, wantUsed: true},
		{name: "overlapping_trees_merged", inputs: []path.Path{"src/a.cc"}, trees: []DirTreeInput{tcTree}, extra: []namedPaths{{"tc-lib", []path.Path{path.Path(tc + "/lib/libc++.so.1"), path.Path(tc + "/lib/notmember.h")}}}, wantUsed: true},
		{name: "empty_workdir", workDir: "", inputs: []path.Path{"src/a.cc"}, trees: []DirTreeInput{tcTree}, wantUsed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			workDir := tt.workDir
			if workDir == "" && tt.name != "empty_workdir" {
				workDir = "out"
			}
			trees := slices.Clone(tt.trees)
			flat := slices.Clone(tt.inputs)
			for _, tr := range tt.trees {
				switch tr.Key {
				case "toolchain":
					flat = append(flat, toolchain...)
				case "lib-inc":
					flat = append(flat, libIncPaths...)
				}
			}
			for _, ex := range tt.extra {
				trees = append(trees, buildTestDirTree(t, hfs, dir, ex.key, ex.key, ex.paths))
				flat = append(flat, ex.paths...)
			}
			fc := &Cmd{ID: tt.name, Args: []string{"cc"}, WorkspaceRoot: dir, WorkDir: workDir, Pure: true, HashFS: hfs, Inputs: flat}
			want, err := fc.Digest(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			dtc := NewDirTreeState("")
			for _, mode := range []DirTreeMode{DirTreeKey, DirTreeAction} {
				c := &Cmd{ID: tt.name, Args: []string{"cc"}, WorkspaceRoot: dir, WorkDir: workDir, Pure: true, HashFS: hfs}
				got, _, ok, err := c.DigestWithDirTrees(ctx, tt.inputs, trees, dtc, mode)
				if err != nil {
					t.Fatal(err)
				}
				if ok != tt.wantUsed {
					t.Fatalf("mode=%v: ok=%t; want %t", mode, ok, tt.wantUsed)
				}
				if ok && got != want {
					t.Errorf("mode=%v: got %s; want flat %s", mode, got, want)
				}
				if !ok && !c.ActionDigest().IsZero() {
					t.Errorf("mode=%v: fallback left actionDigest=%s", mode, c.ActionDigest())
				}
			}
		})
	}
	t.Run("external_escaping_and_abs_symlinks", func(t *testing.T) {
		extDir := t.TempDir()
		wsDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(extDir, "ext.h"), []byte("ext-hdr"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(extDir, "tool.sh"), []byte("#!/bin/sh\n"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(extDir, "sub"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(extDir, "sub", "nested.h"), []byte("nested"), 0644); err != nil {
			t.Fatal(err)
		}
		dtWriteFiles(t, wsDir, "src/a.cc", "tc/inws.h", "tc/plain.h")
		dtWriteSymlinks(t, wsDir,
			[2]string{filepath.Join(extDir, "ext.h"), "tc/esc_file.h"},
			[2]string{filepath.Join(extDir, "tool.sh"), "tc/esc_exec"},
			[2]string{filepath.Join(extDir, "sub"), "tc/esc_dir"},
			[2]string{filepath.Join(extDir, "missing"), "tc/esc_dangle"},
			[2]string{filepath.Join(wsDir, "tc/inws.h"), "tc/abs_inws.h"},
		)
		extHFS := dtNewHashFS(t)
		treePaths := []path.Path{
			"tc/plain.h", "tc/inws.h", "tc/esc_file.h", "tc/esc_exec",
			"tc/esc_dir", "tc/esc_dir/nested.h", "tc/esc_dangle", "tc/abs_inws.h",
		}
		tree := buildTestDirTree(t, extHFS, wsDir, "ext", "ext", treePaths)
		own := []path.Path{"src/a.cc"}
		fc := &Cmd{ID: "ext", Args: []string{"cc"}, WorkspaceRoot: wsDir, WorkDir: ".", Pure: true, HashFS: extHFS, Inputs: append(slices.Clone(own), treePaths...)}
		want, err := fc.Digest(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		dtc := NewDirTreeState("")
		c := &Cmd{ID: "ext", Args: []string{"cc"}, WorkspaceRoot: wsDir, WorkDir: ".", Pure: true, HashFS: extHFS}
		got, _, ok, err := c.DigestWithDirTrees(ctx, own, []DirTreeInput{tree}, dtc, DirTreeAction)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			t.Fatalf("expected DirTree hit for external escaping + abs-in-ws symlinks")
		}
		if got != want {
			t.Errorf("got %s; want flat %s", got, want)
		}
	})
}

// TestDirTreesSymlinkUnderSymlink checks that a symlink under another symlink
// falls back cleanly and matches the flat digest.
func TestDirTreesSymlinkUnderSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses symlinks")
	}
	for _, tc := range []struct {
		name   string
		target string
		extra  path.Path
	}{
		{name: "leaves_dir", target: "../../other", extra: "tc/b/inner/s/x.h"},
		{name: "resolves_to_parent", target: "..", extra: "tc/b/inner/b/y.h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			dtWriteFiles(t, dir, "other/s/x.h", "tc/b/y.h", "src/a.cc")
			dtWriteSymlinks(t, dir, [2]string{"../b", "tc/a/link"}, [2]string{tc.target, "tc/b/inner"})
			hfs := dtNewHashFS(t)
			paths := []path.Path{"tc/a/link", "tc/a/link/inner", tc.extra}
			tree := buildTestDirTree(t, hfs, dir, "tc", "tc", paths)
			dtc := NewDirTreeState("")
			c := &Cmd{ID: "cc", Args: []string{"cc"}, WorkspaceRoot: dir, WorkDir: ".", Pure: true, HashFS: hfs}
			got, _, ok, err := c.DigestWithDirTrees(ctx, []path.Path{"src/a.cc"}, []DirTreeInput{tree}, dtc, DirTreeAction)
			if err != nil {
				t.Fatal(err)
			}
			if ok {
				fc := &Cmd{ID: "cc", Args: []string{"cc"}, WorkspaceRoot: dir, WorkDir: ".", Pure: true, HashFS: hfs, Inputs: append([]path.Path{"src/a.cc"}, paths...)}
				want, err := fc.Digest(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				if got != want {
					t.Errorf("got %s; want flat %s", got, want)
				}
			} else if st := dtc.Stats(); st.Action.Fallbacks != 1 {
				t.Errorf("stats = %+v; want 1 fallback", st)
			}
		})
	}
}

// TestCmdDigestWithDirTreesCanonicalize checks CanonicalizeDir across trees
// under workDir, under cdir, above cdir, workDir == cdir, workDir == ".",
// RSPFile, and symlinks above cdir.
func TestCmdDigestWithDirTreesCanonicalize(t *testing.T) {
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
	ownInc := []path.Path{"src/a.cc", "out/Default/inc/extra.h"}
	ownBuild := []path.Path{"src/a.cc", "build/Default/obj/b.o"}
	rsp := path.Path("out/Default/cmd.rsp")
	dtWriteFiles(t, dir, slices.Concat(tc, gen, cgen, outg, wdg, ownDefault, ownInc, ownBuild, []path.Path{"src/b.h", rsp})...)
	hfs := dtNewHashFS(t)

	type treeSpec struct {
		key   string
		paths []path.Path
	}
	for _, tt := range []struct {
		name         string
		canonicalize bool
		workDir      path.Path
		own          []path.Path
		rsp          path.Path
		specs        []treeSpec
		wantFallback bool
	}{
		{name: "tc", specs: []treeSpec{{"tc", tc}}},
		{name: "tc_canonicalize", canonicalize: true, specs: []treeSpec{{"tc", tc}}},
		{name: "tc_canonicalize_rspfile", canonicalize: true, rsp: rsp, specs: []treeSpec{{"tc", tc}}},
		{name: "gen", specs: []treeSpec{{"gen", gen}}},
		{name: "gen_canonicalize_fallback", canonicalize: true, specs: []treeSpec{{"gen", gen}}, wantFallback: true},
		{name: "tree_under_cdir", canonicalize: true, own: ownInc, specs: []treeSpec{{"cgen", cgen}}},
		{name: "tree_under_cdir_no_canonicalize", own: ownInc, specs: []treeSpec{{"cgen", cgen}}},
		{name: "tree_above_cdir", canonicalize: true, workDir: "build/Default", own: ownBuild, specs: []treeSpec{{"out", outg}}},
		{name: "workdir_is_cdir", canonicalize: true, workDir: "out/x", specs: []treeSpec{{"wd", wdg}}},
		{name: "workdir_root", canonicalize: true, workDir: ".", specs: []treeSpec{{"tc", tc}}},
		{name: "two_trees_canonicalize", canonicalize: true, specs: []treeSpec{{"tc", tc}, {"src", []path.Path{"src/b.h"}}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			workDir := cmp.Or(tt.workDir, "out/Default")
			own := tt.own
			if own == nil {
				own = ownDefault
			}
			var trees []DirTreeInput
			flat := slices.Clone(own)
			for _, sp := range tt.specs {
				trees = append(trees, buildTestDirTree(t, hfs, dir, sp.key, sp.key, sp.paths))
				flat = append(flat, sp.paths...)
			}
			newCmd := func() *Cmd {
				return &Cmd{
					ID:              "cc",
					Args:            []string{"clang", "-c", "../../src/a.cc"},
					WorkspaceRoot:   dir,
					WorkDir:         workDir,
					RSPFile:         tt.rsp,
					Pure:            true,
					HashFS:          hfs,
					CanonicalizeDir: tt.canonicalize,
				}
			}
			fc := newCmd()
			fc.Inputs = flat
			want, err := fc.Digest(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			dtc := NewDirTreeState("")
			c := newCmd()
			got, _, ok, err := c.DigestWithDirTrees(ctx, own, trees, dtc, DirTreeAction)
			if err != nil || ok == tt.wantFallback {
				t.Fatalf("DigestWithDirTrees = (%s, %t, %v); wantFallback=%t", got, ok, err, tt.wantFallback)
			}
			if tt.wantFallback {
				if st := dtc.Stats(); st.Action.Fallbacks != 1 || st.Action.Used != 0 {
					t.Errorf("stats %+v; want Action.Fallbacks=1 Action.Used=0", st)
				}
				return
			}
			if got != want {
				t.Errorf("digest %s; want flat %s", got, want)
			}
			if c.ActionDigest() != got {
				t.Errorf("cmd action digest %s; want %s", c.ActionDigest(), got)
			}
			if st := dtc.Stats(); st.Action.Used != 1 || st.Key.Used != 0 {
				t.Errorf("stats %+v; want Action.Used=1 Key.Used=0", st)
			}
		})
	}
}

// TestDigestWithDirTreesNoDigest checks that DigestWithDirTrees clears
// any prior action digest and leaves no digest or used count on command error,
// fallback, broken cache (before or during computation), or cancellation.
func TestDigestWithDirTreesNoDigest(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	tc := []path.Path{"tc/d0/h0.h", "tc/d1/h1.h", "tc/d0/h2.h", "tc/d1/h3.h"}
	dtWriteFiles(t, dir, append(slices.Clone(tc), "src/a.cc")...)
	hfs := dtNewHashFS(t)
	tcTree := buildTestDirTree(t, hfs, dir, "tc", "tc", tc)
	stale := digest.Digest{Hash: "stale", SizeBytes: 5}
	newCmd := func() *Cmd {
		c := &Cmd{
			ID:            "cc",
			Args:          []string{"clang", "-c", "src/a.cc"},
			WorkspaceRoot: dir,
			WorkDir:       ".",
			Pure:          true,
			HashFS:        hfs,
		}
		c.SetActionDigest(stale)
		return c
	}
	check := func(t *testing.T, c *Cmd, dtc *DirTreeState, d digest.Digest, ok bool, wantUsed, wantFB, wantMis int64) {
		t.Helper()
		if ok || !d.IsZero() || !c.ActionDigest().IsZero() {
			t.Errorf("got (%s, %t) cmd digest %s; want none", d, ok, c.ActionDigest())
		}
		st := dtc.Stats()
		if st.Action.Used != wantUsed || st.Action.Fallbacks != wantFB || st.Action.Mismatches != wantMis {
			t.Errorf("stats %+v; want used=%d fb=%d mis=%d", st, wantUsed, wantFB, wantMis)
		}
	}

	t.Run("command_error", func(t *testing.T) {
		dtc := NewDirTreeState("")
		c := newCmd()
		c.Args = nil
		d, _, ok, err := c.DigestWithDirTrees(ctx, []path.Path{"src/a.cc"}, []DirTreeInput{tcTree}, dtc, DirTreeAction)
		if err == nil {
			t.Errorf("err=nil; want error")
		}
		check(t, c, dtc, d, ok, 0, 0, 0)
	})
	t.Run("impure", func(t *testing.T) {
		dtc := NewDirTreeState("")
		c := newCmd()
		c.Pure = false
		d, _, ok, err := c.DigestWithDirTrees(ctx, []path.Path{"src/a.cc"}, []DirTreeInput{tcTree}, dtc, DirTreeAction)
		if err == nil {
			t.Errorf("err=nil; want error for impure command")
		}
		check(t, c, dtc, d, ok, 0, 0, 0)
	})
	t.Run("nil_hashfs", func(t *testing.T) {
		dtc := NewDirTreeState("")
		c := newCmd()
		c.HashFS = nil
		d, _, ok, err := c.DigestWithDirTrees(ctx, []path.Path{"src/a.cc"}, []DirTreeInput{tcTree}, dtc, DirTreeAction)
		if err == nil {
			t.Errorf("err=nil; want error for nil HashFS")
		}
		check(t, c, dtc, d, ok, 0, 0, 0)
	})
	t.Run("bad_docker_chroot_path", func(t *testing.T) {
		dtc := NewDirTreeState("")
		c := newCmd()
		c.Platform = map[string]string{"dockerChrootPath": ".."}
		d, _, ok, err := c.DigestWithDirTrees(ctx, []path.Path{"src/a.cc"}, []DirTreeInput{tcTree}, dtc, DirTreeAction)
		if err == nil {
			t.Errorf("err=nil; want error for invalid dockerChrootPath")
		}
		check(t, c, dtc, d, ok, 0, 0, 0)
	})
	for _, fb := range []struct {
		name  string
		setup func(*Cmd)
	}{
		{name: "use_system_input", setup: func(c *Cmd) { c.UseSystemInput = true }},
		{name: "tree_inputs", setup: func(c *Cmd) { c.TreeInputs = []merkletree.TreeEntry{{Name: "sub"}} }},
		{name: "remote_chroot", setup: func(c *Cmd) { c.Platform = map[string]string{"dockerChrootPath": "."} }},
		{name: "remote_inputs", setup: func(c *Cmd) { c.RemoteInputs = map[path.Path]path.Path{"a": "b"} }},
	} {
		t.Run("fallback_"+fb.name, func(t *testing.T) {
			dtc := NewDirTreeState("")
			c := newCmd()
			fb.setup(c)
			d, _, ok, err := c.DigestWithDirTrees(ctx, []path.Path{"src/a.cc"}, []DirTreeInput{tcTree}, dtc, DirTreeAction)
			if err != nil {
				t.Fatal(err)
			}
			check(t, c, dtc, d, ok, 0, 1, 0)
		})
	}
	t.Run("broken", func(t *testing.T) {
		dtc := NewDirTreeState("")
		dtc.ReportMismatch(ctx, DirTreeAction, "other", nil, digest.Digest{Hash: "a"}, digest.Digest{Hash: "b"})
		c := newCmd()
		d, _, ok, err := c.DigestWithDirTrees(ctx, []path.Path{"src/a.cc"}, []DirTreeInput{tcTree}, dtc, DirTreeAction)
		if err != nil {
			t.Fatal(err)
		}
		check(t, c, dtc, d, ok, 0, 1, 1)
	})
	t.Run("broken_while_computing", func(t *testing.T) {
		dtc := NewDirTreeState("")
		broken := false
		hfsIgnore, err := hashfs.New(ctx, hashfs.Option{
			Ignore: func(context.Context, string) bool {
				if !broken {
					broken = true
					dtc.ReportMismatch(ctx, DirTreeKey, "other", nil, digest.Digest{Hash: "a"}, digest.Digest{Hash: "b"})
				}
				return false
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = hfsIgnore.Close(context.WithoutCancel(ctx)) })
		if err := hfsIgnore.WaitReady(ctx); err != nil {
			t.Fatal(err)
		}
		c := newCmd()
		c.HashFS = hfsIgnore
		// Directory own input triggers Ignore synchronously during AppendEntries.
		d, _, ok, err := c.DigestWithDirTrees(ctx, []path.Path{"src/"}, []DirTreeInput{tcTree}, dtc, DirTreeAction)
		if err != nil {
			t.Fatal(err)
		}
		if !broken {
			t.Fatal("Ignore callback was not invoked")
		}
		check(t, c, dtc, d, ok, 0, 1, 0)
	})
	t.Run("canceled", func(t *testing.T) {
		dtc := NewDirTreeState("")
		c := newCmd()
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		d, _, ok, err := c.DigestWithDirTrees(cctx, []path.Path{"src/a.cc"}, []DirTreeInput{tcTree}, dtc, DirTreeAction)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err=%v; want %v", err, context.Canceled)
		}
		check(t, c, dtc, d, ok, 0, 0, 0)
	})
	t.Run("canceled_with_fallback_guard_does_not_count_fallback", func(t *testing.T) {
		dtc := NewDirTreeState("")
		c := newCmd()
		c.UseSystemInput = true
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		d, _, ok, err := c.DigestWithDirTrees(cctx, []path.Path{"src/a.cc"}, []DirTreeInput{tcTree}, dtc, DirTreeAction)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err=%v; want %v", err, context.Canceled)
		}
		check(t, c, dtc, d, ok, 0, 0, 0)
	})
	t.Run("canceled_warm", func(t *testing.T) {
		dtc := NewDirTreeState("")
		warm := newCmd()
		if _, _, ok, err := warm.DigestWithDirTrees(ctx, []path.Path{"src/a.cc"}, []DirTreeInput{tcTree}, dtc, DirTreeAction); err != nil || !ok {
			t.Fatalf("warm = (%t, %v); want ok", ok, err)
		}
		c := newCmd()
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		d, _, ok, err := c.DigestWithDirTrees(cctx, []path.Path{"src/a.cc"}, []DirTreeInput{tcTree}, dtc, DirTreeAction)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err=%v; want %v", err, context.Canceled)
		}
		check(t, c, dtc, d, ok, 1, 0, 0)
	})
}

func TestCmdDigestWithDirTreesSAbiDumpLike(t *testing.T) {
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
	headers = append(headers, ct+"/lib64/clang/21/include/stddef.h")
	guiTarget := []path.Path{"frameworks/native/libs/gui/include/gui/A.h", "frameworks/native/libs/gui/include/gui/B.h"}
	dtWriteFiles(t, dir, slices.Concat(headers, tc, guiTarget, []path.Path{
		"external/x/a.cpp",
		ct + "/bin/header-abi-dumper",
		ct + "/lib64/libc++.so.1",
	})...)
	dtWriteSymlinks(t, dir,
		[2]string{"libc++.so.1", string(ct) + "/lib64/libc++.so"},
		[2]string{"../libs/gui/include/gui", "frameworks/native/include/gui"},
		[2]string{"A.h", "frameworks/native/libs/gui/include/gui/link"},
		[2]string{"../../clang-headers/d0", string(ct) + "/lib64/clang/d0link"},
	)

	hfs := dtNewHashFS(t)
	tcTree := buildTestDirTree(t, hfs, dir, "tc", "tc", tc)
	hdrTree := buildTestDirTree(t, hfs, dir, "hdr", "hdr", headers)
	hdrLinkPaths := append(slices.Clone(headers), ct+"/lib64/clang/d0link")
	hdrThroughPaths := append(slices.Clone(hdrLinkPaths), ct+"/lib64/clang/d0link/h0.h")
	hdrLink := buildTestDirTree(t, hfs, dir, "hdrLink", "hdrLink", hdrLinkPaths)
	hdrThrough := buildTestDirTree(t, hfs, dir, "hdrThrough", "hdrThrough", hdrThroughPaths)

	own := []path.Path{
		"external/x/a.cpp",
		ct + "/bin/header-abi-dumper",
		ct + "/lib64/libc++.so",
		ct + "/lib64/libc++.so.1",
		"frameworks/native/include/gui",
		"frameworks/native/include/gui/A.h",
		guiTarget[0], guiTarget[1],
	}

	for _, tt := range []struct {
		name     string
		own      []path.Path
		trees    []DirTreeInput
		flatMore []path.Path
		wantOK   bool
	}{
		{name: "own_in_tree_dir_and_dir_symlink", own: own, trees: []DirTreeInput{hdrTree, tcTree}, flatMore: slices.Concat(headers, tc), wantOK: true},
		{name: "symlink_leaving_subdir", own: own, trees: []DirTreeInput{hdrLink, tcTree}, flatMore: slices.Concat(hdrLinkPaths, tc), wantOK: true},
		{name: "symlink_relocating_inside_tree", own: own, trees: []DirTreeInput{hdrThrough, tcTree}, flatMore: slices.Concat(hdrThroughPaths, tc), wantOK: true},
		// Relocated subtree containing a symlink falls back safely.
		{name: "symlink_under_dir_symlink", own: append(slices.Clone(own), "frameworks/native/include/gui/link"), trees: []DirTreeInput{hdrTree, tcTree}, flatMore: slices.Concat(headers, tc), wantOK: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dtc := NewDirTreeState("out")
			c := &Cmd{
				ID:            "sabi",
				Args:          []string{string(ct + "/bin/header-abi-dumper"), "external/x/a.cpp"},
				WorkspaceRoot: dir,
				WorkDir:       ".",
				Pure:          true,
				HashFS:        hfs,
			}
			got, _, ok, err := c.DigestWithDirTrees(ctx, tt.own, tt.trees, dtc, DirTreeAction)
			if err != nil {
				t.Fatal(err)
			}
			if ok != tt.wantOK {
				t.Fatalf("ok=%t; want %t", ok, tt.wantOK)
			}
			if c.Inputs != nil {
				t.Errorf("DigestWithDirTrees mutated c.Inputs")
			}
			if !ok {
				return
			}
			flat := &Cmd{
				ID:            "sabi",
				Args:          c.Args,
				WorkspaceRoot: dir,
				WorkDir:       ".",
				Pure:          true,
				HashFS:        hfs,
				Inputs:        slices.Concat(tt.own, tt.flatMore),
			}
			want, err := flat.Digest(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("got %s; want %s", got, want)
			}
		})
	}
}

// TestCmdDigestWithDirTreesOverlapAndSubset checks subset, same-dir, nested,
// and 3-way overlapping trees (rust_srcs, bindgen, libcxx, aidl, bionic, and
// 3-level nesting chains).
func TestCmdDigestWithDirTreesOverlapAndSubset(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses symlinks")
	}
	ctx := t.Context()
	dir := t.TempDir()
	const ct = "prebuilts/clang/host/clang-r1"
	dtWriteFiles(t, dir,
		"src/a.rs", "out/Default/x.rlib",
		"prebuilts/rust/bin/rustc", "prebuilts/rust/bin/rustdoc", "prebuilts/rust/lib/std.rlib", "prebuilts/rust/lib/core.rlib",
		"prebuilts/rust/src/lib.rs", "prebuilts/rust/src/sub/mod.rs", "prebuilts/rust/src/extra.rs", "prebuilts/rust/src/own.rs",
		"prebuilts/clang/bin/clang", "prebuilts/clang/lib/libclang.so", "prebuilts/clang/lib/x.a",
		ct+"/bin/clang", ct+"/lib/x.so", ct+"/include/c++/v1/vector", ct+"/include/c++/v1/__config", ct+"/include/c++/v1/sub/a.h",
		"frameworks/base/media/M.aidl", "frameworks/base/core/java/A.aidl", "frameworks/base/core/java/B.aidl",
		"frameworks/base/core/java/sub/C.aidl", "frameworks/base/core/java/sub/D.aidl", "frameworks/base/core/java/pkg/E.aidl",
		"bionic/libc/include/stdio.h", "bionic/libc/kernel/uapi/linux/a.h", "bionic/libc/kernel/uapi/asm/b.h",
		"a/top.h", "a/b/shared.h", "a/b/mid.h", "a/b/own.h", "a/b/c/leaf1.h", "a/b/c/leaf2.h", "a/b/c/leaf3.h", "a/b/c/deep.h", "a/b/c/own_deep.h",
	)
	dtWriteSymlinks(t, dir,
		[2]string{"lib.rs", "prebuilts/rust/src/link.rs"},
		[2]string{"../lib", "prebuilts/rust/src/up"},
		[2]string{"src", "prebuilts/rust/srclink"},
	)

	toolchain := []path.Path{
		"prebuilts/rust/bin/rustc", "prebuilts/rust/lib/std.rlib", "prebuilts/rust/src/lib.rs",
		"prebuilts/clang/bin/clang", "prebuilts/clang/lib/libclang.so",
	}
	srcs := []path.Path{"prebuilts/rust/src/lib.rs", "prebuilts/rust/src/sub/mod.rs", "prebuilts/rust/src/extra.rs", "prebuilts/rust/src/link.rs"}
	bindgenLib := []path.Path{"prebuilts/clang/lib/libclang.so", "prebuilts/clang/lib/x.a"}
	own := []path.Path{"src/a.rs", "out/Default/x.rlib", "prebuilts/rust/bin/rustc"}
	clangTC := []path.Path{ct + "/bin/clang", ct + "/lib/x.so", ct + "/include/c++/v1/vector"}
	libcxx := []path.Path{ct + "/include/c++/v1/vector", ct + "/include/c++/v1/__config", ct + "/include/c++/v1/sub/a.h"}

	for _, tc := range []struct {
		name  string
		own   []path.Path
		sets  [][]path.Path
		force bool // must succeed without fallback
	}{
		{name: "rust_srcs", own: own, sets: [][]path.Path{toolchain, srcs}, force: true},
		{name: "rust_srcs_first", own: own, sets: [][]path.Path{srcs, toolchain}, force: true},
		{name: "rust_srcs_split_outer", own: append(slices.Clone(own), "prebuilts/rust/bin/rustdoc"), sets: [][]path.Path{toolchain, srcs}, force: true},
		{name: "rust_srcs_split_merged", own: append(slices.Clone(own), "prebuilts/rust/src/own.rs"), sets: [][]path.Path{toolchain, srcs}, force: true},
		{name: "bindgen", own: own, sets: [][]path.Path{toolchain, bindgenLib}, force: true},
		{name: "rust_srcs_and_bindgen", own: own, sets: [][]path.Path{bindgenLib, toolchain, srcs}, force: true},
		{name: "libcxx", own: []path.Path{"src/a.rs"}, sets: [][]path.Path{clangTC, libcxx}, force: true},
		{name: "aidl", own: []path.Path{"frameworks/base/core/java/sub/D.aidl"}, sets: [][]path.Path{{"frameworks/base/media/M.aidl", "frameworks/base/core/java/A.aidl"}, {"frameworks/base/core/java/A.aidl", "frameworks/base/core/java/B.aidl", "frameworks/base/core/java/sub/C.aidl", "frameworks/base/core/java/pkg/E.aidl"}}, force: true},
		{name: "bionic", own: []path.Path{"src/a.rs"}, sets: [][]path.Path{{"bionic/libc/include/stdio.h", "bionic/libc/kernel/uapi/linux/a.h"}, {"bionic/libc/kernel/uapi/linux/a.h", "bionic/libc/kernel/uapi/asm/b.h"}}, force: true},
		{name: "same_dir", own: own, sets: [][]path.Path{srcs[:2], srcs[1:]}, force: true},
		{name: "same_dir_split", own: append(slices.Clone(own), "prebuilts/rust/src/own.rs"), sets: [][]path.Path{srcs[:2], srcs[1:]}, force: true},
		{name: "subset_same_paths", own: own, sets: [][]path.Path{srcs, {srcs[2], srcs[0], srcs[1], srcs[3]}}, force: true},
		{name: "subset_missing_path", own: own, sets: [][]path.Path{toolchain, append(slices.Clone(srcs), "prebuilts/rust/src/missing.rs")}, force: true},
		{name: "symlink_leaves_merged", own: own, sets: [][]path.Path{append(slices.Clone(toolchain), "prebuilts/rust/src/up"), srcs}, force: true},
		{name: "symlink_into_merged", own: own, sets: [][]path.Path{append(slices.Clone(toolchain), "prebuilts/rust/srclink", "prebuilts/rust/srclink/sub/mod.rs"), srcs}, force: true},
		{name: "outer_symlink_at_inner_dir", own: own, sets: [][]path.Path{append(slices.Clone(toolchain), "prebuilts/rust/srclink"), {"prebuilts/rust/srclink/lib.rs", "prebuilts/rust/srclink/sub/mod.rs"}}, force: true},
		{name: "three_level_chain", own: own, sets: [][]path.Path{{"prebuilts/rust/bin/rustc", ct + "/bin/clang"}, clangTC, libcxx}, force: true},
		{name: "three_way_overlap_and_nesting", own: []path.Path{"src/a.rs", "a/b/own.h", "a/b/c/own_deep.h"}, sets: [][]path.Path{{"a/top.h", "a/b/shared.h", "a/b/c/leaf1.h"}, {"a/b/mid.h", "a/b/shared.h", "a/b/c/leaf2.h"}, {"a/b/c/deep.h", "a/b/c/leaf1.h", "a/b/c/leaf3.h"}}, force: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hfs := dtNewHashFS(t)
			var trees []DirTreeInput
			flat := slices.Clone(tc.own)
			for i, ps := range tc.sets {
				trees = append(trees, buildTestDirTree(t, hfs, dir, fmt.Sprintf("g%d", i), fmt.Sprintf("g%d", i), ps))
				flat = append(flat, ps...)
			}
			newCmd := func() *Cmd {
				return &Cmd{ID: tc.name, Args: []string{"cc"}, WorkspaceRoot: dir, WorkDir: "out/Default", Pure: true, HashFS: hfs}
			}
			fc := newCmd()
			fc.Inputs = flat
			want, err := fc.Digest(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			dtc := NewDirTreeState("out/Default")
			for _, mode := range []DirTreeMode{DirTreeKey, DirTreeAction} {
				c := newCmd()
				got, _, ok, err := c.DigestWithDirTrees(ctx, tc.own, trees, dtc, mode)
				if err != nil {
					t.Fatal(err)
				}
				if tc.force && !ok {
					t.Fatalf("mode=%v: unexpected fallback", mode)
				}
				if ok && got != want {
					t.Errorf("mode=%v: got %s; want flat %s", mode, got, want)
				}
			}
		})
	}
}

type dtSymlinkCase struct {
	name         string
	files        []path.Path
	links        [][2]string
	workDir      path.Path
	canonicalize bool
	inputs       []path.Path
	sets         [][]path.Path
	wantOK       bool
}

func runDirTreeSymlinkCases(t *testing.T, cases []dtSymlinkCase) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses symlinks")
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			dtWriteFiles(t, dir, tc.files...)
			dtWriteSymlinks(t, dir, tc.links...)
			hfs := dtNewHashFS(t)
			workDir := cmp.Or(tc.workDir, "out")
			var trees []DirTreeInput
			flat := slices.Clone(tc.inputs)
			for i, ps := range tc.sets {
				trees = append(trees, buildTestDirTree(t, hfs, dir, fmt.Sprintf("g%d", i), fmt.Sprintf("g%d", i), ps))
				flat = append(flat, ps...)
			}
			newCmd := func() *Cmd {
				return &Cmd{
					ID:              tc.name,
					Args:            []string{"cc"},
					WorkspaceRoot:   dir,
					WorkDir:         workDir,
					Pure:            true,
					HashFS:          hfs,
					CanonicalizeDir: tc.canonicalize,
				}
			}
			fc := newCmd()
			fc.Inputs = flat
			want, err := fc.Digest(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			dtc := NewDirTreeState("")
			for _, mode := range []DirTreeMode{DirTreeKey, DirTreeAction} {
				c := newCmd()
				got, _, ok, err := c.DigestWithDirTrees(ctx, tc.inputs, trees, dtc, mode)
				if err != nil {
					t.Fatal(err)
				}
				if tc.wantOK && !ok {
					t.Errorf("mode=%v: unexpected fallback", mode)
				}
				if ok && got != want {
					t.Errorf("mode=%v: got %s; want flat %s", mode, got, want)
				}
			}
		})
	}
}

// TestCmdDigestWithDirTreesOwnSymlinks checks own symlink inputs resolved by
// MerkleTree.Build, including WorkDir as a symlink, canonicalized symlinks
// (including symlinks above cdir sorting after WorkDir), and chained symlinks.
func TestCmdDigestWithDirTreesOwnSymlinks(t *testing.T) {
	baseFiles := []path.Path{"tc/lib/a.h", "tc/lib/b.h", "tc/inc/c.h", "tc/inc/d.h", "src/a.cc", "other/x.h"}
	tcSet := [][]path.Path{baseFiles[:4]}
	var many []path.Path
	for i := range 100 {
		many = append(many, path.Path(fmt.Sprintf("src/f%03d.h", i)))
	}
	allFiles := append(slices.Clone(baseFiles), many...)
	var cases []dtSymlinkCase
	for _, n := range []int{0, 13, 20, 50, 100} {
		for _, target := range []string{"../tc/lib", "../tc/newdir", "../other"} {
			cases = append(cases, dtSymlinkCase{
				name:    fmt.Sprintf("workdir_is_symlink_to_%s_%d_inputs", stdpath.Base(target), n),
				files:   allFiles,
				links:   [][2]string{{target, "src/wd"}},
				workDir: "src/wd",
				inputs:  append([]path.Path{"src/a.cc", "src/wd"}, many[:n]...),
				sets:    tcSet,
			})
		}
	}
	cases = append(cases, []dtSymlinkCase{
		{
			name:         "canonicalized_symlink_in_workdir_entry_in_cdir",
			files:        append(slices.Clone(baseFiles), "out/x/sub/extra.h"),
			links:        [][2]string{{"../../tc/lib", "out/Release/sub"}},
			workDir:      "out/Release",
			canonicalize: true,
			inputs:       []path.Path{"src/a.cc", "out/Release/sub", "out/x/sub/extra.h"},
			sets:         tcSet,
		},
		{
			name:         "canonicalized_symlink_to_tree_dir",
			files:        append(slices.Clone(baseFiles), "out/x/link/extra.h"),
			links:        [][2]string{{"../../tc", "out/Default/link"}},
			workDir:      "out/Default",
			canonicalize: true,
			inputs:       []path.Path{"src/a.cc", "out/Default/link", "out/x/link/extra.h"},
			sets:         tcSet,
		},
		{
			name:         "canonicalized_symlink_in_cdir_entry_in_workdir",
			files:        append(slices.Clone(baseFiles), "out/z/rev/extra.h"),
			links:        [][2]string{{"../../tc/lib", "out/x/rev"}},
			workDir:      "out/z",
			canonicalize: true,
			inputs:       []path.Path{"src/a.cc", "out/x/rev", "out/z/rev/extra.h"},
			sets:         tcSet,
		},
		{
			name:         "canonicalized_entry_under_symlink_above_cdir",
			files:        append(slices.Clone(baseFiles), "zbuild/Default/extra.h"),
			links:        [][2]string{{"tc/lib", "out"}},
			workDir:      "zbuild/Default",
			canonicalize: true,
			inputs:       []path.Path{"src/a.cc", "out", "zbuild/Default/extra.h"},
			sets:         tcSet,
		},
		{
			// WorkDir sorts before symlink "out", so flat canonicalizeEntries
			// creates m.m["out"] before Set("out") and drops the symlink.
			name:         "canonicalized_entry_under_symlink_above_cdir_sorted_before",
			files:        append(slices.Clone(baseFiles), "abuild/Default/extra.h"),
			links:        [][2]string{{"tc/lib", "out"}},
			workDir:      "abuild/Default",
			canonicalize: true,
			inputs:       []path.Path{"src/a.cc", "out", "abuild/Default/extra.h"},
			sets:         tcSet,
		},
		{
			name:         "canonicalized_workdir_is_symlink",
			files:        baseFiles,
			links:        [][2]string{{"../tc/newdir", "out/x"}},
			workDir:      "z/Default",
			canonicalize: true,
			inputs:       []path.Path{"src/a.cc", "out/x"},
			sets:         tcSet,
		},
		{
			name:   "second_symlink_with_input_under_it",
			files:  append(slices.Clone(baseFiles), "tc/lib/extra.h"),
			links:  [][2]string{{"a.cc", "src/link.cc"}, {"../tc/lib", "src/tclib"}},
			inputs: []path.Path{"src/a.cc", "src/link.cc", "src/tclib", "src/tclib/extra.h"},
			sets:   tcSet,
			wantOK: true,
		},
		{
			name:   "sibling_sorts_between_symlink_and_input_under_it",
			files:  append(slices.Clone(baseFiles), "tc/lib/extra.h", "src/tclib.bak"),
			links:  [][2]string{{"../tc/lib", "src/tclib"}},
			inputs: []path.Path{"src/a.cc", "src/tclib", "src/tclib.bak", "src/tclib/extra.h"},
			sets:   tcSet,
			wantOK: true,
		},
		{
			name:   "symlink_name_prefix_of_tree_dir",
			files:  baseFiles,
			links:  [][2]string{{"other", "t"}},
			inputs: []path.Path{"src/a.cc", "t"},
			sets:   tcSet,
			wantOK: true,
		},
		{
			name:   "symlinks_without_entries_under_them",
			files:  baseFiles,
			links:  [][2]string{{"a.cc", "src/link.cc"}, {"../tc/lib", "src/tclib"}},
			inputs: []path.Path{"src/a.cc", "src/link.cc", "src/tclib"},
			sets:   tcSet,
			wantOK: true,
		},
		{
			name:   "symlink_target_above_tree",
			files:  []path.Path{"src/a.cc", "pre/tc/a.h", "pre/tc/b.h", "pre/tc/extra.h"},
			links:  [][2]string{{"../pre", "a/link"}},
			inputs: []path.Path{"src/a.cc", "a/link", "a/link/tc/extra.h"},
			sets:   [][]path.Path{{"pre/tc/a.h", "pre/tc/b.h"}},
			wantOK: true,
		},
		{
			name:   "symlink_under_target",
			files:  append(slices.Clone(baseFiles), "g/a.h", "g/sub2/c.h", "g/extra.h"),
			links:  [][2]string{{"../b", "a/link"}, {"../g", "b/sub"}},
			inputs: []path.Path{"src/a.cc", "a/link", "a/link/sub/extra.h", "b/sub"},
			sets:   [][]path.Path{{"g/a.h", "g/sub2/c.h"}},
		},
		{
			name:   "symlink_under_target_visited_first",
			files:  append(slices.Clone(baseFiles), "b/grp/m1.h", "b/grp/m2.h", "b/target/t.h", "other/s.h"),
			links:  [][2]string{{"../b/target", "a/link"}, {"../../other", "b/target/s"}},
			inputs: []path.Path{"src/a.cc", "a/link", "a/link/s/s.h", "b/target/s"},
			sets:   [][]path.Path{{"b/grp/m1.h", "b/grp/m2.h"}},
		},
		{
			name:   "target_under_symlink",
			files:  append(slices.Clone(baseFiles), "other/sub/y.h"),
			links:  [][2]string{{"../b/sub", "a/link"}, {"../other", "b"}},
			inputs: []path.Path{"src/a.cc", "a/link", "a/link/y.h", "b"},
			sets:   tcSet,
		},
		{
			name:   "target_under_symlink_visited_first",
			files:  append(slices.Clone(baseFiles), "z/grp/m1.h", "z/grp/m2.h", "other/sub/f.h"),
			links:  [][2]string{{"../z/b/sub", "a/link"}, {"../other", "z/b"}},
			inputs: []path.Path{"src/a.cc", "a/link", "a/link/f.h", "z/b"},
			sets:   [][]path.Path{{"z/grp/m1.h", "z/grp/m2.h"}},
		},
		{
			name:   "target_is_parent",
			files:  baseFiles,
			links:  [][2]string{{".", "src/self"}},
			inputs: []path.Path{"src/a.cc", "src/self", "src/self/a.cc"},
			sets:   tcSet,
		},
		{
			name:   "chained_symlinks_in_tree",
			files:  append(slices.Clone(baseFiles), "tc2/c/x.h", "tc2/c/y.h", "tc2/c/z.h", "tc2/d/e.h", "tc2/extra.txt"),
			links:  [][2]string{{"../b", "tc2/a/link1"}, {"../c", "tc2/b/sub"}},
			inputs: []path.Path{"src/a.cc", "tc2/extra.txt"},
			sets:   [][]path.Path{{"tc2/a/link1", "tc2/a/link1/sub/z.h", "tc2/b/sub", "tc2/c/x.h", "tc2/c/y.h", "tc2/d/e.h"}},
		},
		{
			name:         "canonicalized_symlink_target_outside_trees",
			files:        append(slices.Clone(baseFiles), "out/x/sub/extra.h", "other/extra.h"),
			links:        [][2]string{{"../../other", "out/Release/sub"}},
			workDir:      "out/Release",
			canonicalize: true,
			inputs:       []path.Path{"src/a.cc", "out/Release/sub", "out/x/sub/extra.h"},
			sets:         tcSet,
		},
		{
			name:   "symlink_target_outside_trees",
			files:  append(slices.Clone(baseFiles), "other/y.h"),
			links:  [][2]string{{"../other", "src/olink"}},
			inputs: []path.Path{"src/a.cc", "src/olink", "src/olink/y.h", "other/x.h"},
			sets:   tcSet,
			wantOK: true,
		},
	}...)
	runDirTreeSymlinkCases(t, cases)
}

func TestDirTreeStateVerify(t *testing.T) {
	saved := verifyDirTree
	verifyDirTree = false
	t.Cleanup(func() { verifyDirTree = saved })

	ctx := t.Context()
	trees := []DirTreeInput{{Key: "k1", Name: "tc"}}

	t.Run("single_flight_and_independent_states", func(t *testing.T) {
		dtc1 := NewDirTreeState("out")
		dtc2 := NewDirTreeState("other")
		var actionVer, keyVer atomic.Int64
		var wg sync.WaitGroup
		for range 32 {
			wg.Go(func() {
				if fin, ver, err := dtc1.BeginVerify(ctx, DirTreeAction, trees); err != nil {
					t.Errorf("BeginVerify action: %v", err)
				} else if ver {
					actionVer.Add(1)
					fin(true, true)
				}
				if fin, ver, err := dtc1.BeginVerify(ctx, DirTreeKey, trees); err != nil {
					t.Errorf("BeginVerify key: %v", err)
				} else if ver {
					keyVer.Add(1)
					fin(true, true)
				}
			})
		}
		wg.Wait()
		if actionVer.Load() != 1 || keyVer.Load() != 1 {
			t.Errorf("concurrent verifications: action=%d key=%d; want 1, 1", actionVer.Load(), keyVer.Load())
		}
		if st := dtc1.Stats(); st.Action.Verified != 1 || st.Key.Verified != 1 {
			t.Errorf("stats = %+v; want Verified=1 in both modes", st)
		}
		dtc1.ReportMismatch(ctx, DirTreeAction, "step1", trees, digest.Digest{Hash: "got"}, digest.Digest{Hash: "want"})
		if !dtc1.Broken() || dtc2.Broken() {
			t.Errorf("Broken: dtc1=%t dtc2=%t; want true, false", dtc1.Broken(), dtc2.Broken())
		}
		if st := dtc1.Stats(); st.Action.Mismatches != 1 || st.Key.Mismatches != 0 {
			t.Errorf("dtc1 stats = %+v; want Action.Mismatches=1 Key.Mismatches=0", st)
		}
		if dtc1.ExcludeDir() != "out" || dtc2.ExcludeDir() != "other" {
			t.Errorf("ExcludeDir: %q %q", dtc1.ExcludeDir(), dtc2.ExcludeDir())
		}
	})

	t.Run("waiters_block_until_confirmed_or_broken", func(t *testing.T) {
		dtc := NewDirTreeState("out")
		fin, ver, err := dtc.BeginVerify(ctx, DirTreeAction, trees)
		if err != nil || !ver {
			t.Fatalf("first BeginVerify = (%t, %v); want true, nil", ver, err)
		}
		waiterDone := make(chan bool, 4)
		for range 4 {
			go func() {
				_, wver, werr := dtc.BeginVerify(ctx, DirTreeAction, trees)
				if werr != nil || wver {
					waiterDone <- false
					return
				}
				waiterDone <- dtc.Broken()
			}()
		}
		// While verifier is in flight, waiters must not escape with an unverified digest.
		select {
		case v := <-waiterDone:
			t.Fatalf("waiter escaped before verifier finished (broken=%t)", v)
		default:
		}
		dtc.ReportMismatch(ctx, DirTreeAction, "step0", trees, digest.Digest{Hash: "bad"}, digest.Digest{Hash: "flat"})
		fin(true, false)
		for range 4 {
			if sawBroken := <-waiterDone; !sawBroken {
				t.Errorf("waiter woke up without observing Broken()==true")
			}
		}
	})

	t.Run("canceled_verifier_releases_claim_and_does_not_count", func(t *testing.T) {
		dtc := NewDirTreeState("out")
		fin, ver, err := dtc.BeginVerify(ctx, DirTreeKey, trees)
		if err != nil || !ver {
			t.Fatalf("first BeginVerify = (%t, %v); want true, nil", ver, err)
		}
		// Simulate cancel/error before comparison completed.
		fin(false, false)
		if st := dtc.Stats(); st.Key.Verified != 0 {
			t.Errorf("after canceled verify: Verified=%d; want 0", st.Key.Verified)
		}
		// Next live caller must claim and verify.
		fin2, ver2, err2 := dtc.BeginVerify(ctx, DirTreeKey, trees)
		if err2 != nil || !ver2 {
			t.Fatalf("second BeginVerify = (%t, %v); want true, nil", ver2, err2)
		}
		fin2(true, true)
		if st := dtc.Stats(); st.Key.Verified != 1 {
			t.Errorf("after completed verify: Verified=%d; want 1", st.Key.Verified)
		}
	})

	t.Run("waiter_respects_ctx_cancel", func(t *testing.T) {
		dtc := NewDirTreeState("out")
		fin, ver, err := dtc.BeginVerify(ctx, DirTreeAction, trees)
		if err != nil || !ver {
			t.Fatalf("first BeginVerify = (%t, %v); want true, nil", ver, err)
		}
		defer fin(true, true)
		wctx, cancel := context.WithCancel(ctx)
		cancel()
		if _, _, err := dtc.BeginVerify(wctx, DirTreeAction, trees); !errors.Is(err, context.Canceled) {
			t.Errorf("canceled waiter err = %v; want context.Canceled", err)
		}
	})

	t.Run("multi_tree_no_ab_ba_deadlock", func(t *testing.T) {
		dtc := NewDirTreeState("out")
		t1 := DirTreeInput{Key: "k1", Name: "t1"}
		t2 := DirTreeInput{Key: "k2", Name: "t2"}
		var wg sync.WaitGroup
		for range 16 {
			wg.Go(func() {
				if fin, ver, err := dtc.BeginVerify(ctx, DirTreeAction, []DirTreeInput{t1, t2}); err != nil {
					t.Errorf("BeginVerify [t1,t2]: %v", err)
				} else if ver {
					fin(true, true)
				}
			})
			wg.Go(func() {
				if fin, ver, err := dtc.BeginVerify(ctx, DirTreeAction, []DirTreeInput{t2, t1}); err != nil {
					t.Errorf("BeginVerify [t2,t1]: %v", err)
				} else if ver {
					fin(true, true)
				}
			})
		}
		wg.Wait()
	})

	t.Run("periodic_sampling_and_full_verify_env", func(t *testing.T) {
		dtc := NewDirTreeState("out")
		var triggered []int
		for i := 1; i <= verifyDirTreeEvery+2; i++ {
			fin, ver, err := dtc.BeginVerify(ctx, DirTreeAction, trees)
			if err != nil {
				t.Fatal(err)
			}
			if ver {
				triggered = append(triggered, i)
				fin(true, true)
			}
		}
		want := []int{1, verifyDirTreeEvery}
		if !slices.Equal(triggered, want) {
			t.Errorf("triggered on calls %v; want %v", triggered, want)
		}
		// Full verify verifies every call.
		verifyDirTree = true
		for i := range 3 {
			fin, ver, err := dtc.BeginVerify(ctx, DirTreeAction, trees)
			if err != nil || !ver {
				t.Fatalf("full verify call %d = (%t, %v); want true, nil", i, ver, err)
			}
			fin(true, true)
		}
		verifyDirTree = false

		// Deprecated SISO_VERIFY_INPUT_GROUPS alias.
		t.Setenv("SISO_VERIFY_DIRTREE", "")
		t.Setenv("SISO_VERIFY_INPUT_GROUPS", "")
		if verifyDirTreeFromEnv() {
			t.Errorf("verifyDirTreeFromEnv=true when both env vars unset")
		}
		t.Setenv("SISO_VERIFY_INPUT_GROUPS", "1")
		if !verifyDirTreeFromEnv() {
			t.Errorf("verifyDirTreeFromEnv=false when SISO_VERIFY_INPUT_GROUPS=1")
		}
	})
}

// BenchmarkActionDigestDirTree measures a header-abi-dumper-like step (source,
// tools, 1.2k headers, 8k toolchain), plus wrapper-phony and 3-way overlap shapes.
func BenchmarkActionDigestDirTree(b *testing.B) {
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
	tools := []path.Path{
		"prebuilts/clang-tools/linux-x86/bin/header-abi-dumper",
		"prebuilts/clang-tools/linux-x86/lib64/libc++.so",
	}
	stddef := path.Path("prebuilts/clang-tools/linux-x86/lib64/clang/21/include/stddef.h")
	var overlapMid, overlapLeaf []path.Path
	for i := range 200 {
		overlapMid = append(overlapMid, path.Path(fmt.Sprintf("prebuilts/clang/host/linux-x86/clang-r1/lib/clang/21/extra/m%d.h", i)))
		overlapLeaf = append(overlapLeaf, path.Path(fmt.Sprintf("prebuilts/clang/host/linux-x86/clang-r1/lib/clang/21/include/d0/e0/ov%d.h", i)))
	}
	allFiles := slices.Concat(headers, tc, srcs, tools, []path.Path{stddef}, overlapMid, overlapLeaf)
	dtWriteFiles(b, dir, allFiles...)
	hfs := dtNewHashFS(b)
	warm := &Cmd{ID: "warm", Args: []string{"x"}, WorkspaceRoot: dir, WorkDir: ".", Pure: true, HashFS: hfs, Inputs: allFiles}
	if _, err := warm.Digest(ctx, nil); err != nil {
		b.Fatal(err)
	}

	hdrTree := buildTestDirTree(b, hfs, dir, "headers", "headers", headers)
	hdrSplitTree := buildTestDirTree(b, hfs, dir, "headers-split", "headers-split", append(slices.Clone(headers), stddef))
	tcTree := buildTestDirTree(b, hfs, dir, "tc", "tc", tc)
	ovMidTree := buildTestDirTree(b, hfs, dir, "ov-mid", "ov-mid", overlapMid)
	ovLeafTree := buildTestDirTree(b, hfs, dir, "ov-leaf", "ov-leaf", overlapLeaf)

	wrapperNode, err := merkletree.MergeDirNodes(hdrSplitTree.Node, tcTree.Node)
	if err != nil {
		b.Fatal(err)
	}
	wrapperTree := DirTreeInput{Key: "wrapper", Name: "wrapper", Node: wrapperNode}

	for _, n := range []*merkletree.DirNode{hdrTree.Node, hdrSplitTree.Node, tcTree.Node, ovMidTree.Node, ovLeafTree.Node, wrapperTree.Node} {
		if _, err := n.Digest(hfs.DigestFunction()); err != nil {
			b.Fatal(err)
		}
	}

	dtc := NewDirTreeState("out")
	for _, mode := range []string{"flat", "dirtree", "dirtree_split_dir", "dirtree_wrapper", "dirtree_3way_overlap"} {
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
					HashFS:        hfs,
				}
				switch mode {
				case "flat":
					c.Inputs = slices.Concat([]path.Path{src}, tools, headers, tc)
					if _, err := c.Digest(ctx, nil); err != nil {
						b.Fatal(err)
					}
				case "dirtree":
					own := append([]path.Path{src}, tools...)
					if _, _, ok, err := c.DigestWithDirTrees(ctx, own, []DirTreeInput{hdrTree, tcTree}, dtc, DirTreeAction); err != nil || !ok {
						b.Fatalf("DigestWithDirTrees: %t, %v", ok, err)
					}
				case "dirtree_split_dir":
					own := append([]path.Path{src}, tools...)
					if _, _, ok, err := c.DigestWithDirTrees(ctx, own, []DirTreeInput{hdrSplitTree, tcTree}, dtc, DirTreeAction); err != nil || !ok {
						b.Fatalf("DigestWithDirTrees: %t, %v", ok, err)
					}
				case "dirtree_wrapper":
					own := append([]path.Path{src}, tools...)
					if _, _, ok, err := c.DigestWithDirTrees(ctx, own, []DirTreeInput{wrapperTree}, dtc, DirTreeAction); err != nil || !ok {
						b.Fatalf("DigestWithDirTrees: %t, %v", ok, err)
					}
				case "dirtree_3way_overlap":
					own := append([]path.Path{src}, tools...)
					if _, _, ok, err := c.DigestWithDirTrees(ctx, own, []DirTreeInput{tcTree, ovMidTree, ovLeafTree}, dtc, DirTreeAction); err != nil || !ok {
						b.Fatalf("DigestWithDirTrees: %t, %v", ok, err)
					}
				}
				i++
			}
		})
	}
}

func BenchmarkDirTreeStateBeginVerify(b *testing.B) {
	ctx := b.Context()
	s := NewDirTreeState("out")
	trees := []DirTreeInput{{Key: "tc", Name: "tc"}, {Key: "hdrs", Name: "hdrs"}}
	finish, verify, err := s.BeginVerify(ctx, DirTreeKey, trees)
	if err != nil || !verify {
		b.Fatalf("warm BeginVerify = (%t, %v); want (true, nil)", verify, err)
	}
	finish(true, true)

	b.Run("parallel_warm", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if s.Broken() {
					b.Error("unexpected broken")
					return
				}
				s.modes[DirTreeKey].used.Add(1)
				fin, v, err := s.BeginVerify(ctx, DirTreeKey, trees)
				if err != nil {
					b.Error(err)
					return
				}
				if v {
					fin(true, true)
				}
			}
		})
	})
}
