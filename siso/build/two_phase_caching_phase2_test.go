// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/reapi/merkletree"
	"go.chromium.org/build/siso/reapi/reapitest"
)

func p2Must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func p2TempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	p2Must(t, err)
	return dir
}

func openP2HFS(ctx context.Context, t *testing.T) *hashfs.HashFS {
	t.Helper()
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	p2Must(t, err)
	if err := hfs.WaitReady(ctx); err != nil {
		hfs.Close(context.WithoutCancel(ctx))
		t.Fatal(err)
	}
	return hfs
}

func newP2HFS(ctx context.Context, t *testing.T) *hashfs.HashFS {
	t.Helper()
	hfs := openP2HFS(ctx, t)
	t.Cleanup(func() { hfs.Close(context.WithoutCancel(ctx)) })
	return hfs
}

func newP2State(t *testing.T, excludeDir path.Path, enable, verifyAll bool, nodes ...*merkletree.DirNode) *execute.DirTreeState {
	t.Helper()
	s := execute.NewDirTreeState(excludeDir)
	if !enable {
		return s
	}
	p2Must(t, s.EnableDirIndex(digest.SHA256, verifyAll))
	for i, n := range nodes {
		k := fmt.Sprintf("k%d", i)
		fin, ver, err := s.BeginVerify(t.Context(), execute.DirTreeKey, []execute.DirTreeInput{{Key: k, Name: k, Node: n}})
		p2Must(t, err)
		if ver {
			fin(true, true)
		}
	}
	return s
}

func newP2RT(dir string, hfs *hashfs.HashFS, rc *reapi.Client, dtc *execute.DirTreeState) reapiTwoPhaseCaching {
	return reapiTwoPhaseCaching{b: &Builder{path: NewPath(dir, "out/siso"), hashFS: hfs, reapiclient: rc, dirTrees: dtc}}
}

func writeP2(t *testing.T, dir, rel, body string, perm os.FileMode) {
	t.Helper()
	full := filepath.Join(dir, rel)
	p2Must(t, os.MkdirAll(filepath.Dir(full), 0755))
	p2Must(t, os.WriteFile(full, []byte(body), perm))
}

func hfsWriteP2(ctx context.Context, t *testing.T, hfs *hashfs.HashFS, dir, rel, body string) {
	t.Helper()
	p2Must(t, hfs.WriteFile(ctx, dir, path.Path(rel), []byte(body), false, time.Now(), nil, nil))
}

func symlinkP2(t *testing.T, dir, rel, target string) {
	t.Helper()
	full := filepath.Join(dir, rel)
	p2Must(t, os.MkdirAll(filepath.Dir(full), 0755))
	p2Must(t, os.Symlink(target, full))
}

func buildP2Node(ctx context.Context, t *testing.T, hfs *hashfs.HashFS, dir string, paths []path.Path) *merkletree.DirNode {
	t.Helper()
	ents, err := hfs.Entries(ctx, dir, paths)
	p2Must(t, err)
	n, err := merkletree.BuildDirNode(ents)
	p2Must(t, err)
	return n
}

func uploadP2Tree(ctx context.Context, t *testing.T, rc *reapi.Client, ents []merkletree.Entry) digest.Digest {
	t.Helper()
	ds := blob.NewStore()
	mt := merkletree.New(digest.SHA256, ds)
	for _, e := range ents {
		p2Must(t, mt.Set(e))
	}
	d, err := mt.Build(ctx)
	p2Must(t, err)
	_, err = rc.UploadAll(ctx, ds)
	p2Must(t, err)
	return d
}

func uploadP2Paths(ctx context.Context, t *testing.T, hfs *hashfs.HashFS, dir string, rc *reapi.Client, paths []path.Path) digest.Digest {
	t.Helper()
	ents, err := hfs.Entries(ctx, dir, paths)
	p2Must(t, err)
	return uploadP2Tree(ctx, t, rc, ents)
}

func putP2Dir(t *testing.T, fake *reapitest.Fake, d *rpb.Directory) digest.Digest {
	t.Helper()
	b, err := proto.Marshal(d)
	p2Must(t, err)
	dg, err := fake.CAS.Put(digest.SHA256, b)
	p2Must(t, err)
	return dg
}

func fileNode(name, body string) *rpb.FileNode {
	return &rpb.FileNode{Name: name, Digest: digest.SHA256.FromBytes([]byte(body)).Proto()}
}

func dirNode(name string, d digest.Digest) *rpb.DirectoryNode {
	return &rpb.DirectoryNode{Name: name, Digest: d.Proto()}
}

func setupP2TC(ctx context.Context, t *testing.T) (string, *hashfs.HashFS, *merkletree.DirNode, digest.Digest) {
	t.Helper()
	dir := p2TempDir(t)
	writeP2(t, dir, "tc/a.h", "v1", 0644)
	hfs := newP2HFS(ctx, t)
	tree := buildP2Node(ctx, t, hfs, dir, []path.Path{"tc/a.h"})
	_, ch := tree.Dir(0)
	tcD, err := ch.Digest(digest.SHA256)
	p2Must(t, err)
	return dir, hfs, tree, tcD
}

func onBatchRead(target *digest.Digest, after bool, fn func()) grpc.DialOption {
	return grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		hit := false
		if br, ok := req.(*rpb.BatchReadBlobsRequest); ok {
			for _, dp := range br.GetDigests() {
				if digest.FromProto(dp) == *target {
					hit = true
				}
			}
		}
		if hit && !after {
			fn()
		}
		err := invoker(ctx, method, req, reply, cc, opts...)
		if hit && after {
			fn()
		}
		return err
	})
}

func findSampledRoot(t *testing.T, idx *execute.DirTreeIndex, tcD digest.Digest, want bool) (string, []byte, digest.Digest) {
	t.Helper()
	for i := range 100000 {
		body := fmt.Sprintf("main-%d", i)
		rb, err := proto.Marshal(&rpb.Directory{
			Files:       []*rpb.FileNode{fileNode("main.cc", body)},
			Directories: []*rpb.DirectoryNode{dirNode("tc", tcD)},
		})
		p2Must(t, err)
		if rd := digest.SHA256.FromBytes(rb); idx.ShouldVerify(rd) == want {
			return body, rb, rd
		}
	}
	t.Fatalf("no root digest with ShouldVerify=%t", want)
	return "", nil, digest.Digest{}
}

type builddirGraph struct {
	fakeGraph
	builddir string
}

func (g builddirGraph) Binding(key string) string {
	if key == "builddir" {
		return g.builddir
	}
	return ""
}

func TestMatchInputRootPhase2_BuilderWiring(t *testing.T) {
	ctx := t.Context()
	dir, extOut := p2TempDir(t), p2TempDir(t)
	wsName := filepath.Base(dir)
	hfs := newP2HFS(ctx, t)
	rc := reapitest.New(ctx, t, &reapitest.Fake{})
	cache, err := NewCache(ctx, CacheOptions{Store: &dirTreeLookupStore{}, EnableRead: true})
	p2Must(t, err)
	saved := disableDirTree
	disableDirTree = false
	t.Cleanup(func() { disableDirTree = saved })
	for _, env := range []string{"SISO_DISABLE_DIRTREE", "SISO_DISABLE_INPUT_GROUPS", "SISO_DISABLE_ACTION_INPUT_GROUPS"} {
		t.Setenv(env, "")
	}
	for _, tc := range []struct {
		name, disDT, extraExp, baseDir, builddir        string
		tpc                                             bool
		cache                                           *Cache
		enableRead, wantNilState, wantOn, wantVerifyAll bool
		wantExclude                                     path.Path
	}{
		{"default_on", "", "", "out/Default", "", true, cache, true, false, true, false, "out/Default"},
		{"disable_phase2", "", "disable-dirtree-phase2", "out/Default", "", true, cache, true, false, false, false, "out/Default"},
		{"verify_phase2", "", "verify-dirtree-phase2", "out/Default", "", true, cache, true, false, true, true, "out/Default"},
		{"disable_beats_verify", "", "disable-dirtree-phase2,verify-dirtree-phase2", "out/Default", "", true, cache, true, false, false, false, "out/Default"},
		{"disable_dirtree", "1", "", "out/Default", "", true, cache, true, true, false, false, ""},
		{"tpc_disabled", "", "", "out/Default", "", false, cache, true, false, false, false, "out/Default"},
		{"cache_nil", "", "", "out/Default", "", true, nil, true, false, false, false, "out/Default"},
		{"cache_read_disabled", "", "", "out/Default", "", true, cache, false, false, false, false, "out/Default"},
		{"soong_local_out", "", "", ".", "out", true, cache, true, false, true, false, "out"},
		{"in_tree_empty_builddir", "", "", ".", "", true, cache, true, false, false, false, ""},
		{"in_tree_dot_builddir", "", "", ".", ".", true, cache, true, false, false, false, ""},
		{"in_tree_empty_basedir", "", "", "", "", true, cache, true, false, false, false, ""},
		{"in_tree_abs_ws", "", "", ".", dir, true, cache, true, false, false, false, ""},
		{"in_tree_dotdot_to_root", "", "", "out/Default", "../..", true, cache, true, false, false, false, ""},
		{"in_tree_ancestor_rel", "", "", ".", "..", true, cache, true, false, false, false, ""},
		{"in_tree_ancestor_abs", "", "", ".", filepath.Dir(dir), true, cache, true, false, false, false, ""},
		{"in_tree_verify_disabled", "", "verify-dirtree-phase2", ".", "", true, cache, true, false, false, false, ""},
		{"external_abs_out", "", "", ".", extOut, true, cache, true, false, true, false, ""},
		{"external_rel_out", "", "", ".", "../ext_out", true, cache, true, false, true, false, ""},
		{"step_out_and_back_in_rel", "", "", ".", "../" + wsName + "/out", true, cache, true, false, true, false, "out"},
		{"step_out_and_back_in_root", "", "", ".", "../" + wsName, true, cache, true, false, false, false, ""},
		{"step_out_and_back_in_abs", "", "", ".", filepath.FromSlash(dir + "/../" + wsName + "/out"), true, cache, true, false, true, false, "out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SISO_DISABLE_DIRTREE", tc.disDT)
			var exps []string
			if tc.tpc {
				exps = append(exps, "two-phase-caching")
			}
			if tc.extraExp != "" {
				exps = append(exps, tc.extraExp)
			}
			SetExperimentForTest(strings.Join(exps, ","))
			t.Cleanup(func() { SetExperimentForTest("") })
			b, err := New(ctx, builddirGraph{builddir: tc.builddir}, Options{
				Path: NewPath(dir, tc.baseDir), HashFS: hfs, REAPIClient: rc, Cache: tc.cache, RECacheEnableRead: tc.enableRead,
			})
			p2Must(t, err)
			if tc.wantNilState {
				if b.dirTrees != nil {
					t.Errorf("dirTrees != nil; want nil")
				}
				return
			}
			if got := b.dirTrees.ExcludeDir(); got != tc.wantExclude {
				t.Errorf("ExcludeDir=%q; want %q", got, tc.wantExclude)
			}
			idx := b.dirTrees.DirIndex()
			if (idx != nil) != tc.wantOn || (idx != nil && idx.Stats().VerifyAll != tc.wantVerifyAll) {
				t.Errorf("idx=%v; wantOn=%t wantVerifyAll=%t", idx, tc.wantOn, tc.wantVerifyAll)
			}
		})
	}
}

func TestMatchInputRootPhase2_SkipAndVerify(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux only")
	}
	ctx := t.Context()
	dir := p2TempDir(t)
	p2Must(t, os.MkdirAll(filepath.Join(dir, "tc/inc/empty"), 0755))
	writeP2(t, dir, "tc/bin/clang", "clang-bin", 0755)
	symlinkP2(t, dir, "tc/bin/clang++", "clang")
	for _, f := range [][2]string{{"tc/inc/sub/a.h", "a"}, {"hdr/h1.h", "1"}, {"hdr/h2.h", "2"}, {"src/main.cc", "m"}, {"out/gen.h", "g"}} {
		writeP2(t, dir, f[0], f[1], 0644)
	}
	refHFS := newP2HFS(ctx, t)
	phonyNode := buildP2Node(ctx, t, refHFS, dir, []path.Path{"tc/bin/clang", "tc/bin/clang++", "tc/inc/sub/a.h", "tc/inc/empty", "hdr/h1.h", "hdr/h2.h"})
	actionPaths := []path.Path{"tc/bin/clang", "tc/bin/clang++", "tc/inc/sub/a.h", "tc/inc/empty", "hdr/h1.h", "src/main.cc", "out/gen.h"}
	rc := reapitest.New(ctx, t, &reapitest.Fake{})
	rootD := uploadP2Paths(ctx, t, refHFS, dir, rc, actionPaths)
	wantInputs := slices.Sorted(slices.Values(actionPaths))
	wantCount := len(actionPaths)

	for _, tc := range []struct {
		name                 string
		enable, verify, warm bool
	}{
		{"off_cold", false, false, false}, {"off_warm", false, false, true},
		{"on_cold", true, false, false}, {"on_warm", true, false, true},
		{"verify_cold", true, true, false}, {"verify_warm", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hfs := newP2HFS(ctx, t)
			if tc.warm {
				_, err := hfs.Entries(ctx, dir, actionPaths)
				p2Must(t, err)
			}
			dtc := newP2State(t, "out", tc.enable, tc.verify, phonyNode)
			rt := newP2RT(dir, hfs, rc, dtc)
			// Count-only first so cold cases hit wholeDir; matchInputRoot tests collectInputs bypass.
			if got, err := rt.matchInputRootCount(ctx, rootD); err != nil || got != wantCount {
				t.Fatalf("count=(%d, %v); want (%d, nil)", got, err, wantCount)
			}
			gotInputs, err := rt.matchInputRoot(ctx, rootD)
			p2Must(t, err)
			slices.Sort(gotInputs)
			if diff := cmp.Diff(wantInputs, gotInputs); diff != "" {
				t.Errorf("inputs diff -want +got:\n%s", diff)
			}
			if !tc.enable {
				return
			}
			idx := dtc.DirIndex()
			if !tc.verify && idx.ShouldVerify(rootD) {
				t.Fatalf("fixture root %s hit 1/1024 sample", rootD)
			}
			wantVer := int64(0)
			if tc.verify {
				wantVer = 1
			}
			if st := idx.Stats(); st.Walks != 1 || st.SkipHits != 1 || st.SkippedInputs != 4 || st.Verified != wantVer || st.Mismatches != 0 || dtc.Broken() {
				t.Errorf("broken=%t stats=%+v", dtc.Broken(), st)
			}
		})
	}

	t.Run("disable_dirtree_bypasses", func(t *testing.T) {
		prev := disableDirTree
		disableDirTree = true
		t.Cleanup(func() { disableDirTree = prev })
		dtc := newP2State(t, "out", true, false, phonyNode)
		if got, err := newP2RT(dir, refHFS, rc, dtc).matchInputRootCount(ctx, rootD); err != nil || got != wantCount || dtc.DirIndex().Stats().Walks != 0 {
			t.Fatalf("count=(%d, %v) stats=%+v", got, err, dtc.DirIndex().Stats())
		}
	})

	t.Run("canceled_ctx_on_warm_cache", func(t *testing.T) {
		rt := newP2RT(dir, refHFS, rc, newP2State(t, "out", true, false, phonyNode))
		_, err := rt.matchInputRootCount(ctx, rootD)
		p2Must(t, err)
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := rt.matchInputRootCount(cctx, rootD); !errors.Is(err, context.Canceled) {
			t.Errorf("err=%v; want context.Canceled", err)
		}
	})
}

func TestMatchInputRootPhase2_SkipsCASFetch(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux only")
	}
	ctx := t.Context()
	dir, hfs, tcTree, tcD := setupP2TC(ctx, t)
	writeP2(t, dir, "src/main.cc", "main", 0644)
	fake := &reapitest.Fake{}
	rc := reapitest.NewWithOption(ctx, t, fake, reapi.Option{WalkDirStream: false})
	srcD := putP2Dir(t, fake, &rpb.Directory{Files: []*rpb.FileNode{fileNode("main.cc", "main")}})
	rootD := putP2Dir(t, fake, &rpb.Directory{Directories: []*rpb.DirectoryNode{dirNode("src", srcD), dirNode("tc", tcD)}})

	if _, err := newP2RT(dir, hfs, rc, newP2State(t, "out", false, false)).matchInputRootCount(ctx, rootD); err == nil {
		t.Fatal("off mode succeeded with missing CAS subtree")
	}
	dtcOn := newP2State(t, "out", true, false, tcTree)
	if dtcOn.DirIndex().ShouldVerify(rootD) {
		t.Fatalf("fixture root %s hit 1/1024 sample", rootD)
	}
	if n, err := newP2RT(dir, hfs, rc, dtcOn).matchInputRootCount(ctx, rootD); err != nil || n != 2 {
		t.Fatalf("on mode=(%d, %v); want (2, nil)", n, err)
	}
	// Verify re-walk hits CAS NotFound (non-local error): returns error without recording mismatch.
	dtcVer := newP2State(t, "out", true, true, tcTree)
	if _, err := newP2RT(dir, hfs, rc, dtcVer).matchInputRootCount(ctx, rootD); err == nil {
		t.Fatal("verify mode succeeded with missing CAS subtree")
	}
	if st := dtcVer.DirIndex().Stats(); st.Verified != 0 || st.Mismatches != 0 || dtcVer.Broken() {
		t.Errorf("CAS error recorded as verify/mismatch: broken=%t stats=%+v", dtcVer.Broken(), st)
	}
}

func TestMatchInputRootPhase2_SymlinkDirCollisionsNotIndexed(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux only")
	}
	SetExperimentForTest("expand-phony-trigger-inputs")
	t.Cleanup(func() { SetExperimentForTest("") })
	ctx := t.Context()
	fileEnt := func(name, body string) merkletree.Entry {
		return merkletree.Entry{Name: path.Path(name), Data: blob.FromBytes(digest.SHA256, name, []byte(body))}
	}
	for _, tc := range []struct {
		name         string
		files, links [][2]string
		phony        []path.Path
		cand         merkletree.Entry
		mutate       string
	}{
		{
			name:  "unlisted_ancestor_symlink_dotdot_differs",
			files: [][2]string{{"x/b/f.h", "real"}, {"b/f.h", "DIFFERENT"}},
			links: [][2]string{{"x/y/link", "../b"}, {"a", "x/y"}},
			phony: []path.Path{"a/link", "a/link/f.h"},
			cand:  fileEnt("b/f.h", "real"),
		},
		{
			name:  "unlisted_ancestor_symlink_dotdot_absent",
			files: [][2]string{{"x/b/f.h", "real"}},
			links: [][2]string{{"x/y/link", "../b"}, {"a", "x/y"}},
			phony: []path.Path{"a/link", "a/link/f.h"},
			cand:  fileEnt("b/f.h", "real"),
		},
		{
			name:  "depth_changing_symlink_nested_relative",
			files: [][2]string{{"foo.h", "hello"}},
			links: [][2]string{{"a/link", "../x/y/z"}, {"x/y/z/esc", "../../../foo.h"}},
			phony: []path.Path{"a/link", "a/link/esc"},
			cand:  fileEnt("x/y/z/esc", "hello"),
		},
		{
			name:  "depth_changing_symlink_dangling",
			links: [][2]string{{"a/link", "../x/y/z"}, {"x/y/z/esc", "../../../nonexistent"}},
			phony: []path.Path{"a/link", "a/link/esc"},
			cand:  merkletree.Entry{Name: "x/y/z/esc"},
		},
		{
			name:   "listed_symlink_into_generated_dir_outside_exclude",
			files:  [][2]string{{"gen_ext/g.h", "v1"}},
			links:  [][2]string{{"a/link", "../gen_ext"}},
			phony:  []path.Path{"a/link", "a/link/g.h"},
			cand:   fileEnt("gen_ext/g.h", "v1"),
			mutate: "gen_ext/g.h",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := p2TempDir(t)
			p2Must(t, os.MkdirAll(filepath.Join(dir, "out"), 0755))
			writeP2(t, dir, "own.cc", "int main(){}", 0644)
			for _, f := range tc.files {
				writeP2(t, dir, f[0], f[1], 0644)
			}
			for _, l := range tc.links {
				symlinkP2(t, dir, l[0], l[1])
			}
			hfs := newP2HFS(ctx, t)
			node := buildP2Node(ctx, t, hfs, dir, tc.phony)
			own := []path.Path{"own.cc"}
			def := dirTreeTestStepDef{own: own, trees: []execute.DirTreeInput{{Key: "k", Name: "phony", Node: node}}, flat: append(slices.Clone(own), tc.phony...)}
			rc := reapitest.New(ctx, t, &reapitest.Fake{})
			candD := uploadP2Tree(ctx, t, rc, []merkletree.Entry{fileEnt("own.cc", "int main(){}"), tc.cand})
			states := [3]*execute.DirTreeState{newP2State(t, "out", false, false), newP2State(t, "out", true, false), newP2State(t, "out", true, true)}
			for _, s := range states {
				step := &Step{def: def, cmd: &execute.Cmd{ID: "s", Args: []string{"cc"}, WorkspaceRoot: dir, WorkDir: "out", HashFS: hfs}}
				_, err := newP2RT(dir, hfs, rc, s).ComputeLookupKey(ctx, step)
				p2Must(t, err)
			}
			if st := states[1].Stats(); states[1].Broken() || st.Key.Verified != 1 || st.Key.Mismatches != 0 {
				t.Fatalf("BeginVerify did not match: broken=%t stats=%+v", states[1].Broken(), st)
			}
			if tc.mutate != "" {
				hfsWriteP2(ctx, t, hfs, dir, tc.mutate, "v2")
			}
			for i, name := range []string{"off", "on", "verify"} {
				if n, err := newP2RT(dir, hfs, rc, states[i]).matchInputRootCount(ctx, candD); err == nil {
					t.Errorf("%s falsely accepted candidate (n=%d)", name, n)
				}
			}
			if st := states[1].DirIndex().Stats(); st.RegisteredTrees != 0 || st.SkipHits != 0 || st.SymlinkDirSkipped != 1 {
				t.Errorf("on stats=%+v; want trees=0 skips=0 symdir_skip=1", st)
			}
			if st := states[2].DirIndex().Stats(); st.Mismatches != 0 || states[2].Broken() {
				t.Errorf("verify mismatch on unindexed tree: broken=%t stats=%+v", states[2].Broken(), st)
			}
		})
	}
}

func TestMatchInputRootPhase2_MalformedAndUnsortedDirs(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux only")
	}
	ctx := t.Context()
	dir, hfs, tcTree, tcD := setupP2TC(ctx, t)
	writeP2(t, dir, "a/x.h", "x", 0644)
	writeP2(t, dir, "f", "f", 0644)
	symlinkP2(t, dir, "s1", "f")
	symlinkP2(t, dir, "s2", "f")
	symlinkP2(t, dir, "linkdir", "tc")
	_, err := hfs.Entries(ctx, dir, []path.Path{"tc/a.h", "a/x.h", "f", "s1", "s2", "linkdir", "linkdir/a.h"})
	p2Must(t, err)

	fake := &reapitest.Fake{}
	rc := reapitest.New(ctx, t, fake)
	putP2Dir(t, fake, &rpb.Directory{Files: []*rpb.FileNode{fileNode("a.h", "v1")}})
	aD := putP2Dir(t, fake, &rpb.Directory{Files: []*rpb.FileNode{fileNode("x.h", "x")}})
	tcDN, fN := dirNode("tc", tcD), fileNode("f", "f")

	for _, tc := range []struct {
		name      string
		root      *rpb.Directory
		wantCount int // 0 expects error
	}{
		{"duplicate_skippable_dir", &rpb.Directory{Directories: []*rpb.DirectoryNode{tcDN, tcDN}}, 0},
		{"file_colliding", &rpb.Directory{Files: []*rpb.FileNode{fileNode("tc", "f")}, Directories: []*rpb.DirectoryNode{tcDN}}, 0},
		{"symlink_colliding", &rpb.Directory{Directories: []*rpb.DirectoryNode{tcDN}, Symlinks: []*rpb.SymlinkNode{{Name: "tc", Target: "f"}}}, 0},
		{"duplicate_files", &rpb.Directory{Files: []*rpb.FileNode{fN, fN}, Directories: []*rpb.DirectoryNode{tcDN}}, 0},
		{"duplicate_symlinks", &rpb.Directory{Directories: []*rpb.DirectoryNode{tcDN}, Symlinks: []*rpb.SymlinkNode{{Name: "s1", Target: "f"}, {Name: "s1", Target: "f"}}}, 0},
		{"unsorted_dirs", &rpb.Directory{Directories: []*rpb.DirectoryNode{tcDN, dirNode("a", aD)}}, 2},
		{"unsorted_symlinks", &rpb.Directory{Directories: []*rpb.DirectoryNode{tcDN}, Symlinks: []*rpb.SymlinkNode{{Name: "s2", Target: "f"}, {Name: "s1", Target: "f"}}}, 3},
	} {
		rootD := putP2Dir(t, fake, tc.root)
		for _, verify := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s_verify_%t", tc.name, verify), func(t *testing.T) {
				dtc := newP2State(t, "out", true, verify, tcTree)
				got, err := newP2RT(dir, hfs, rc, dtc).matchInputRootCount(ctx, rootD)
				st := dtc.DirIndex().Stats()
				if tc.wantCount == 0 && err == nil {
					t.Errorf("accepted malformed dir; want error")
				} else if tc.wantCount > 0 && (err != nil || got != tc.wantCount || st.SkipHits != 1 || st.SkippedInputs != 1 || (verify && st.Verified != 1)) {
					t.Errorf("got=(%d, %v) stats=%+v; want count=%d skips=1", got, err, st, tc.wantCount)
				}
				if st.Mismatches != 0 || dtc.Broken() {
					t.Errorf("spurious mismatch: broken=%t stats=%+v", dtc.Broken(), st)
				}
			})
		}
	}

	// Collisions against an indexed symlink-to-dir exercise nsymlinks > 0 and nslowFiles > 0.
	linkTree := buildP2Node(ctx, t, hfs, dir, []path.Path{"linkdir/a.h"})
	linkDN := dirNode("linkdir", tcD)
	symRoot := &rpb.Directory{Directories: []*rpb.DirectoryNode{linkDN}, Symlinks: []*rpb.SymlinkNode{{Name: "linkdir", Target: "tc"}}}
	for _, tc := range []struct {
		name string
		warm []path.Path
		root *rpb.Directory
	}{
		{"symlink_to_dir_cold", nil, symRoot},
		{"symlink_to_dir_warm_root_cold_link", []path.Path{"f"}, symRoot},
		{"zero_digest_file_colliding", []path.Path{"f", "linkdir", "linkdir/a.h"}, &rpb.Directory{Files: []*rpb.FileNode{{Name: "linkdir"}}, Directories: []*rpb.DirectoryNode{linkDN}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rootD := putP2Dir(t, fake, tc.root)
			for _, m := range [][2]bool{{false, false}, {true, false}, {true, true}} {
				lhfs := newP2HFS(ctx, t)
				if len(tc.warm) > 0 {
					_, err := lhfs.Entries(ctx, dir, tc.warm)
					p2Must(t, err)
				}
				dtc := newP2State(t, "out", m[0], m[1], linkTree)
				if _, err := newP2RT(dir, lhfs, rc, dtc).matchInputRootCount(ctx, rootD); err == nil || !strings.Contains(err.Error(), "duplicate entry") {
					t.Errorf("mode=%v err=%v; want duplicate entry", m, err)
				}
				if m[1] && (dtc.DirIndex().Stats().Mismatches != 0 || dtc.Broken()) {
					t.Errorf("verify spurious mismatch: broken=%t stats=%+v", dtc.Broken(), dtc.DirIndex().Stats())
				}
			}
		})
	}
}

func TestMatchInputRootPhase2_VerifyAndBroken(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux only")
	}
	ctx := t.Context()
	tcDir := &rpb.Directory{Files: []*rpb.FileNode{fileNode("a.h", "v1")}}

	for _, kind := range []string{"file_warm", "file_whole_dir", "dir_replaced_with_file"} {
		t.Run("verify_detects_stale_"+kind, func(t *testing.T) {
			dir, hfs, tree, _ := setupP2TC(ctx, t)
			ep := path.Path("tc/a.h")
			if kind == "file_whole_dir" {
				// Symlink-to-dir has no DirCursor, forcing wholeDir on the re-walk.
				symlinkP2(t, dir, "linkdir", "tc")
				ep = "linkdir/a.h"
				tree = buildP2Node(ctx, t, hfs, dir, []path.Path{ep})
			}
			rc := reapitest.New(ctx, t, &reapitest.Fake{})
			rootD := uploadP2Paths(ctx, t, hfs, dir, rc, []path.Path{ep})
			dtc := newP2State(t, "out", true, true, tree)
			if kind == "dir_replaced_with_file" {
				p2Must(t, hfs.RemoveAll(ctx, dir, "tc"))
				hfsWriteP2(ctx, t, hfs, dir, "tc", "not-a-dir")
			} else {
				hfsWriteP2(ctx, t, hfs, dir, "tc/a.h", "v2")
			}
			rt := newP2RT(dir, hfs, rc, dtc)
			if _, err := rt.matchInputRootCount(ctx, rootD); err == nil {
				t.Fatal("verify succeeded on stale subtree")
			}
			if st := dtc.DirIndex().Stats(); !dtc.Broken() || st.Verified != 1 || st.Mismatches != 1 {
				t.Fatalf("broken=%t stats=%+v", dtc.Broken(), st)
			}
			_, _ = rt.matchInputRootCount(ctx, rootD)
			if st := dtc.DirIndex().Stats(); st.Walks != 1 || st.Mismatches != 1 {
				t.Errorf("second walk entered broken index: %+v", st)
			}
		})
	}

	t.Run("verify_sibling_failure_no_mismatch", func(t *testing.T) {
		dir, hfs, tcTree, tcD := setupP2TC(ctx, t)
		p2Must(t, os.MkdirAll(filepath.Join(dir, "src"), 0755))
		fake := &reapitest.Fake{}
		rc := reapitest.New(ctx, t, fake)
		putP2Dir(t, fake, tcDir)
		srcD := putP2Dir(t, fake, &rpb.Directory{Files: []*rpb.FileNode{fileNode("missing.cc", "x")}})
		rootD := putP2Dir(t, fake, &rpb.Directory{Directories: []*rpb.DirectoryNode{dirNode("src", srcD), dirNode("tc", tcD)}})
		dtc := newP2State(t, "out", true, true, tcTree)
		if _, err := newP2RT(dir, hfs, rc, dtc).matchInputRootCount(ctx, rootD); err == nil {
			t.Fatal("expected missing.cc error")
		}
		if st := dtc.DirIndex().Stats(); st.SkipHits != 1 || st.Verified != 1 || st.Mismatches != 0 || dtc.Broken() {
			t.Errorf("broken=%t stats=%+v; want skips=1 ver=1 mis=0", dtc.Broken(), st)
		}
	})

	t.Run("verify_concurrent_output_outside_skipped_no_mismatch", func(t *testing.T) {
		dir, hfs, tcTree, tcD := setupP2TC(ctx, t)
		writeP2(t, dir, "out/gen.h", "v1", 0644)
		writeP2(t, dir, "zother/sub/x.h", "x", 0644)
		var subD digest.Digest
		var once sync.Once
		var mutated bool
		var mutErr error
		fake := &reapitest.Fake{}
		rc := reapitest.NewWithOption(ctx, t, fake, reapi.Option{WalkDirStream: false},
			onBatchRead(&subD, false, func() {
				once.Do(func() {
					mutated = true
					mutErr = hfs.WriteFile(ctx, dir, "out/gen.h", []byte("v2"), false, time.Now(), nil, nil)
				})
			}))
		putP2Dir(t, fake, tcDir)
		outD := putP2Dir(t, fake, &rpb.Directory{Files: []*rpb.FileNode{fileNode("gen.h", "v1")}})
		subD = putP2Dir(t, fake, &rpb.Directory{Files: []*rpb.FileNode{fileNode("x.h", "x")}})
		zotherD := putP2Dir(t, fake, &rpb.Directory{Directories: []*rpb.DirectoryNode{dirNode("sub", subD)}})
		rootD := putP2Dir(t, fake, &rpb.Directory{Directories: []*rpb.DirectoryNode{dirNode("out", outD), dirNode("tc", tcD), dirNode("zother", zotherD)}})
		dtc := newP2State(t, "out", true, true, tcTree)
		n, err := newP2RT(dir, hfs, rc, dtc).matchInputRootCount(ctx, rootD)
		p2Must(t, mutErr)
		if !mutated {
			t.Fatal("mutation hook did not fire")
		}
		if err != nil || n != 3 {
			t.Fatalf("got=(%d, %v); want (3, nil)", n, err)
		}
		if st := dtc.DirIndex().Stats(); st.SkipHits != 1 || st.Verified != 1 || st.Mismatches != 0 || dtc.Broken() {
			t.Errorf("broken=%t stats=%+v; want skips=1 ver=1 mis=0", dtc.Broken(), st)
		}
	})

	t.Run("verify_cancel_during_rewalk_no_mismatch", func(t *testing.T) {
		dir, hfs, tcTree, tcD := setupP2TC(ctx, t)
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		var canceled bool
		fake := &reapitest.Fake{}
		rc := reapitest.NewWithOption(ctx, t, fake, reapi.Option{WalkDirStream: false},
			onBatchRead(&tcD, true, func() { canceled = true; cancel() }))
		putP2Dir(t, fake, tcDir)
		rootD := putP2Dir(t, fake, &rpb.Directory{Directories: []*rpb.DirectoryNode{dirNode("tc", tcD)}})
		dtc := newP2State(t, "out", true, true, tcTree)
		hfsWriteP2(ctx, t, hfs, dir, "tc/a.h", "v2")
		if _, err := newP2RT(dir, hfs, rc, dtc).matchInputRootCount(cctx, rootD); err == nil || !canceled {
			t.Fatalf("err=%v canceled=%t; want error and canceled=true", err, canceled)
		}
		if st := dtc.DirIndex().Stats(); st.Verified != 0 || st.Mismatches != 0 || dtc.Broken() {
			t.Errorf("canceled re-walk recorded mismatch: broken=%t stats=%+v", dtc.Broken(), st)
		}
	})

	t.Run("sampled_verify_in_on_mode", func(t *testing.T) {
		dir, hfs, tcTree, tcD := setupP2TC(ctx, t)
		dtc := newP2State(t, "out", true, false, tcTree)
		idx := dtc.DirIndex()
		uBody, uRoot, uD := findSampledRoot(t, idx, tcD, false)
		sBody, sRoot, sD := findSampledRoot(t, idx, tcD, true)
		fake := &reapitest.Fake{}
		rc := reapitest.NewWithOption(ctx, t, fake, reapi.Option{WalkDirStream: false})
		putP2Dir(t, fake, tcDir)
		for _, b := range [][]byte{uRoot, sRoot} {
			_, err := fake.CAS.Put(digest.SHA256, b)
			p2Must(t, err)
		}
		rt := newP2RT(dir, hfs, rc, dtc)
		walk := func(c context.Context, body string, d digest.Digest) (int, error) {
			hfsWriteP2(ctx, t, hfs, dir, "main.cc", body)
			return rt.matchInputRootCount(c, d)
		}
		if n, err := walk(ctx, uBody, uD); err != nil || n != 2 {
			t.Fatalf("clean unsampled=(%d, %v)", n, err)
		}
		if n, err := walk(ctx, sBody, sD); err != nil || n != 2 {
			t.Fatalf("clean sampled=(%d, %v)", n, err)
		}
		if st := idx.Stats(); st.Walks != 2 || st.SkipHits != 2 || st.Verified != 1 || st.Mismatches != 0 || dtc.Broken() {
			t.Fatalf("after clean: broken=%t stats=%+v", dtc.Broken(), st)
		}
		hfsWriteP2(ctx, t, hfs, dir, "tc/a.h", "v2")
		if n, err := walk(ctx, uBody, uD); err != nil || n != 2 || dtc.Broken() {
			t.Fatalf("stale unsampled=(%d, %v) broken=%t", n, err, dtc.Broken())
		}
		var logBuf bytes.Buffer
		lctx := clog.NewContext(ctx, clog.FromContext(ctx).WithWriter(&logBuf))
		if _, err := walk(lctx, sBody, sD); err == nil {
			t.Fatal("stale sampled succeeded; want error")
		}
		if st := idx.Stats(); !dtc.Broken() || st.Walks != 4 || st.Verified != 2 || st.Mismatches != 1 {
			t.Errorf("after stale sampled: broken=%t stats=%+v", dtc.Broken(), st)
		}
		if got := strings.Count(logBuf.String(), "dirtree-phase2: mismatch"); got != 1 {
			t.Errorf("mismatch log count=%d; want 1\n%s", got, logBuf.String())
		}
		if _, err := walk(lctx, uBody, uD); err == nil || idx.Stats().Walks != 4 {
			t.Errorf("post-break unsampled: err=%v walks=%d", err, idx.Stats().Walks)
		}
	})

	t.Run("broken_before_walk", func(t *testing.T) {
		dir, hfs, tcTree, _ := setupP2TC(ctx, t)
		writeP2(t, dir, "own.cc", "main", 0644)
		rc := reapitest.New(ctx, t, &reapitest.Fake{})
		rootD := uploadP2Paths(ctx, t, hfs, dir, rc, []path.Path{"tc/a.h", "own.cc"})
		dtc := newP2State(t, "out", true, false, tcTree)
		dtc.ReportMismatch(ctx, execute.DirTreeKey, "step", nil, digest.Digest{Hash: "a"}, digest.Digest{Hash: "b"})
		hfsWriteP2(ctx, t, hfs, dir, "tc/a.h", "v2")
		if _, err := newP2RT(dir, hfs, rc, dtc).matchInputRootCount(ctx, rootD); err == nil || dtc.DirIndex().Stats().Walks != 0 {
			t.Errorf("err=%v stats=%+v", err, dtc.DirIndex().Stats())
		}
	})

	for _, tc := range []struct {
		name           string
		stream, mutate bool
	}{
		{"broken_mid_walk_batch_mutated", false, true},
		{"broken_mid_walk_batch_unmutated", false, false},
		{"broken_mid_walk_stream_mutated", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, hfs, tcTree, tcD := setupP2TC(ctx, t)
			writeP2(t, dir, "src/main.cc", "main", 0644)
			dtc := newP2State(t, "out", true, false, tcTree)
			var srcD digest.Digest
			var once sync.Once
			var mutErr error
			trigger := func() {
				once.Do(func() {
					if tc.mutate {
						mutErr = hfs.WriteFile(ctx, dir, "tc/a.h", []byte("v2"), false, time.Now(), nil, nil)
					}
					dtc.ReportMismatch(ctx, execute.DirTreeKey, "other", nil, digest.Digest{Hash: "a"}, digest.Digest{Hash: "b"})
				})
			}
			opt := onBatchRead(&srcD, false, trigger)
			if tc.stream {
				opt = grpc.WithChainStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
					if strings.HasSuffix(method, "/GetTree") {
						trigger()
					}
					return streamer(ctx, desc, cc, method, opts...)
				})
			}
			fake := &reapitest.Fake{}
			rc := reapitest.NewWithOption(ctx, t, fake, reapi.Option{WalkDirStream: tc.stream}, opt)
			putP2Dir(t, fake, tcDir)
			srcD = putP2Dir(t, fake, &rpb.Directory{Files: []*rpb.FileNode{fileNode("main.cc", "main")}})
			rootD := putP2Dir(t, fake, &rpb.Directory{Directories: []*rpb.DirectoryNode{dirNode("src", srcD), dirNode("tc", tcD)}})
			if dtc.DirIndex().ShouldVerify(rootD) {
				t.Fatalf("fixture root %s hit 1/1024 sample", rootD)
			}
			n, err := newP2RT(dir, hfs, rc, dtc).matchInputRootCount(ctx, rootD)
			p2Must(t, mutErr)
			if (tc.mutate && err == nil) || (!tc.mutate && (err != nil || n != 2)) {
				t.Fatalf("mutate=%t got=(%d, %v)", tc.mutate, n, err)
			}
			if st := dtc.DirIndex().Stats(); st.Walks != 1 || st.SkipHits != 0 || st.Verified != 0 || st.Mismatches != 0 {
				t.Errorf("stats=%+v; want Walks=1 SkipHits=0 Verified=0 Mismatches=0", st)
			}
		})
	}
}

func TestMatchInputRootPhase2_LookupKeyIndexesVerifiedTree(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux only")
	}
	SetExperimentForTest("expand-phony-trigger-inputs")
	t.Cleanup(func() { SetExperimentForTest("") })
	ctx := t.Context()
	dir, hfs, own, tcTree, flat := buildTestDirTreeFixture(t)
	rc := reapitest.New(ctx, t, &reapitest.Fake{})
	rootD := uploadP2Paths(ctx, t, hfs, dir, rc, flat)
	newStep := func(def StepDef) *Step {
		return &Step{def: def, cmd: &execute.Cmd{ID: "step", Args: []string{"clang", "-c", "src/a.cc"}, WorkspaceRoot: dir, WorkDir: "out", HashFS: hfs}}
	}
	dtcBad := newP2State(t, "out", true, false)
	_, err := newP2RT(dir, hfs, rc, dtcBad).ComputeLookupKey(ctx, newStep(dirTreeTestStepDef{own: own, trees: []execute.DirTreeInput{tcTree}, flat: own}))
	p2Must(t, err)
	if !dtcBad.Broken() || dtcBad.DirIndex().Stats().RegisteredTrees != 0 {
		t.Errorf("bad verify: broken=%t stats=%+v", dtcBad.Broken(), dtcBad.DirIndex().Stats())
	}
	dtc := newP2State(t, "out", true, false)
	rt := newP2RT(dir, hfs, rc, dtc)
	_, err = rt.ComputeLookupKey(ctx, newStep(dirTreeTestStepDef{own: own, trees: []execute.DirTreeInput{tcTree}, flat: flat}))
	p2Must(t, err)
	if dtc.DirIndex().ShouldVerify(rootD) {
		t.Fatalf("fixture root %s hit 1/1024 sample", rootD)
	}
	_, err = rt.matchInputRootCount(ctx, rootD)
	p2Must(t, err)
	if st := dtc.DirIndex().Stats(); st.RegisteredTrees != 1 || st.SkipHits == 0 {
		t.Errorf("stats=%+v; want RegisteredTrees=1 SkipHits>=1", st)
	}
}

func TestMatchInputRootPhase2_Property(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux only")
	}
	seeds := 60
	if testing.Short() {
		seeds = 10
	}
	if s := os.Getenv("DIRTREE_PHASE2_SEEDS"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n <= 0 {
			t.Fatalf("invalid DIRTREE_PHASE2_SEEDS=%q", s)
		}
		seeds = n
	}
	ctx := t.Context()
	baseDir := p2TempDir(t)
	clients := [2]*reapi.Client{
		reapitest.NewWithOption(ctx, t, &reapitest.Fake{}, reapi.Option{WalkDirStream: false}),
		reapitest.NewWithOption(ctx, t, &reapitest.Fake{}, reapi.Option{WalkDirStream: true}),
	}
	var totalSkips, coldSkips, noSkip, totalVerified, totalOK, totalErr int64

	runSeed := func(seed int) {
		rng := rand.New(rand.NewPCG(uint64(seed+1), uint64(seed*31+7)))
		rc := clients[seed%2]
		dir := filepath.Join(baseDir, fmt.Sprintf("seed-%d", seed))
		p2Must(t, os.Mkdir(dir, 0755))
		defer os.RemoveAll(dir)

		srcDirs := []string{"tc", "tc/bin", "tc/inc", "tc/inc/sub", "hdr", "hdr/sub", "src"}
		var allSrc []path.Path
		wide := seed%4 == 0
		if wide {
			for i := range 10 {
				sd := fmt.Sprintf("tc/s%d", i)
				srcDirs = append(srcDirs, sd)
				rel := sd + "/w.h"
				writeP2(t, dir, rel, fmt.Sprintf("w-%d-%d", seed, i), 0644)
				allSrc = append(allSrc, path.Path(rel))
			}
		}
		for i := range 6 + rng.IntN(10) {
			rel := fmt.Sprintf("%s/f%d", srcDirs[rng.IntN(len(srcDirs))], i)
			perm := os.FileMode(0644)
			if rng.IntN(3) == 0 {
				perm = 0755
			}
			body := fmt.Sprintf("s%d-f%d-%d", seed, i, rng.IntN(100))
			if i == 0 && rng.IntN(3) == 0 {
				body = ""
			}
			writeP2(t, dir, rel, body, perm)
			allSrc = append(allSrc, path.Path(rel))
		}
		if rng.IntN(2) == 0 {
			p2Must(t, os.MkdirAll(filepath.Join(dir, "tc/inc/empty"), 0755))
			allSrc = append(allSrc, "tc/inc/empty")
		}
		if rng.IntN(2) == 0 {
			writeP2(t, dir, "tc/bin/real", "real-bin", 0755)
			symlinkP2(t, dir, "tc/bin/link", "real")
			allSrc = append(allSrc, "tc/bin/real", "tc/bin/link")
		}
		if rng.IntN(3) == 0 {
			writeP2(t, dir, "hdr/sub/via.h", "via", 0644)
			symlinkP2(t, dir, "hdr/linkdir", "sub")
			allSrc = append(allSrc, "hdr/linkdir", "hdr/linkdir/via.h")
		}
		if rng.IntN(3) == 0 {
			writeP2(t, dir, "dup_a/x.h", "same", 0644)
			writeP2(t, dir, "dup_b/x.h", "same", 0644)
			allSrc = append(allSrc, "dup_a/x.h", "dup_b/x.h")
		}
		writeP2(t, dir, "out/gen/g.h", fmt.Sprintf("gen-%d", seed), 0644)

		hfs := openP2HFS(ctx, t)
		defer hfs.Close(context.WithoutCancel(ctx))
		var tcOnly []path.Path
		for _, p := range allSrc {
			if strings.HasPrefix(string(p), "tc/") {
				tcOnly = append(tcOnly, p)
			}
		}
		var phonies []*merkletree.DirNode
		addPhony := func(ps []path.Path) {
			if len(ps) == 0 {
				return
			}
			if ents, err := hfs.Entries(ctx, dir, ps); err == nil && len(ents) > 0 {
				if dn, err := merkletree.BuildDirNode(ents); err == nil {
					phonies = append(phonies, dn)
				}
			}
		}
		addPhony(tcOnly)
		extra := 1 + rng.IntN(2)
		if wide {
			extra = 10
		}
		for range extra {
			var sub []path.Path
			for _, p := range allSrc {
				if rng.IntN(2) == 0 {
					sub = append(sub, p)
				}
			}
			addPhony(sub)
		}
		if len(phonies) >= 2 && rng.IntN(2) == 0 {
			if m, err := merkletree.MergeDirNodes(phonies[0], phonies[1]); err == nil {
				phonies = append(phonies, m)
			}
		}
		excludeDir := path.Path("out")
		if seed%5 == 0 {
			excludeDir = "" // external OUT_DIR
		}
		states := [3]*execute.DirTreeState{
			newP2State(t, excludeDir, false, false),
			newP2State(t, excludeDir, true, false, phonies...),
			newP2State(t, excludeDir, true, true, phonies...),
		}
		if seed%4 == 1 {
			body := fmt.Sprintf("gen-mut-%d", seed)
			writeP2(t, dir, "out/gen/g.h", body, 0644)
			hfsWriteP2(ctx, t, hfs, dir, "out/gen/g.h", body)
		}

		cold := seed%3 == 0
		for cand := range 3 {
			var ps []path.Path
			if rng.IntN(3) != 0 {
				ps = append(ps, tcOnly...)
			}
			for _, p := range allSrc {
				if rng.IntN(2) == 0 {
					ps = append(ps, p)
				}
			}
			if rng.IntN(2) == 0 {
				ps = append(ps, "out/gen/g.h")
			}
			if len(ps) == 0 {
				ps = append(ps, allSrc[0])
			}
			slices.Sort(ps)
			ents, err := hfs.Entries(ctx, dir, slices.Compact(ps))
			p2Must(t, err)
			if cand == 2 && len(ents) > 0 {
				e := &ents[rng.IntN(len(ents))]
				missing := merkletree.Entry{Name: "src/missing.h", Data: blob.FromBytes(digest.SHA256, "x", []byte("x"))}
				switch rng.IntN(4) {
				case 0:
					if !e.Data.IsZero() {
						e.Data = blob.FromBytes(digest.SHA256, string(e.Name), []byte("corrupted"))
					} else {
						*e = missing
					}
				case 1:
					if !e.Data.IsZero() {
						e.IsExecutable = !e.IsExecutable
					} else {
						*e = missing
					}
				case 2:
					ents = append(ents, missing)
				case 3:
					if e.Target != "" {
						e.Target = "wrong_target"
					} else if !e.Data.IsZero() {
						e.Data = blob.FromBytes(digest.SHA256, string(e.Name), []byte("bad"))
					} else {
						*e = merkletree.Entry{Name: "src/missing_empty_dir"}
					}
				}
			}
			rootD := uploadP2Tree(ctx, t, rc, ents)
			skipsBefore := states[1].DirIndex().Stats().SkipHits
			var ns [3]int
			var errs [3]error
			for k := range 3 {
				m := (seed + cand + k) % 3
				whfs := hfs
				if cold {
					whfs = openP2HFS(ctx, t)
				}
				ns[m], errs[m] = newP2RT(dir, whfs, rc, states[m]).matchInputRootCount(ctx, rootD)
				if cold {
					whfs.Close(context.WithoutCancel(ctx))
				}
			}
			if ds := states[1].DirIndex().Stats().SkipHits - skipsBefore; ds == 0 {
				noSkip++
			} else if cold {
				coldSkips += ds
			}
			if (errs[0] == nil) != (errs[1] == nil) || (errs[0] == nil) != (errs[2] == nil) {
				t.Fatalf("seed %d cand %d: errs=%v", seed, cand, errs)
			}
			if errs[0] == nil {
				totalOK++
				if ns[1] != ns[0] || ns[2] != ns[0] {
					t.Fatalf("seed %d cand %d: nInputs=%v", seed, cand, ns)
				}
			} else {
				totalErr++
			}
			for _, m := range []int{1, 2} {
				if st := states[m].DirIndex().Stats(); st.Mismatches > 0 || states[m].Broken() {
					t.Fatalf("seed %d cand %d mode %d: broken=%t stats=%+v", seed, cand, m, states[m].Broken(), st)
				}
			}
		}
		ost := states[1].DirIndex().Stats()
		totalSkips += ost.SkipHits
		totalVerified += ost.Verified
	}
	for seed := range seeds {
		runSeed(seed)
	}
	if totalSkips == 0 || totalOK == 0 || totalErr == 0 || (seeds >= 20 && (coldSkips == 0 || noSkip == 0)) {
		t.Fatalf("coverage gap: ok=%d err=%d skips=%d cold=%d noSkip=%d", totalOK, totalErr, totalSkips, coldSkips, noSkip)
	}
	t.Logf("property passed: %d seeds, %d ok, %d err, %d skips (%d cold), %d verified, %d no-skip",
		seeds, totalOK, totalErr, totalSkips, coldSkips, totalVerified, noSkip)
}
