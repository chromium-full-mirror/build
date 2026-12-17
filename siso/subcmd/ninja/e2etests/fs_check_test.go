// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package e2etests

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	stdpath "path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/subcommands"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/auth/cred"
	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/build/ninjabuild"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/reapi/reapitest"
	"go.chromium.org/build/siso/subcmd/fscmd"
)

func TestBuild_FSCheck_CASSwitch(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	ctx := t.Context()
	dir := tempDir(t)
	setupFiles(t, dir, t.Name(), nil)

	outDir := filepath.Join(dir, "out/siso")
	statePath := filepath.Join(outDir, ".siso_fs_state")
	targets := []string{"app"}
	const (
		instanceA = "projects/siso-test/instances/instance-a"
		instanceB = "projects/siso-test/instances/instance-b"
	)

	newFake := func(tag string) (*reapitest.Fake, func() []string) {
		var mu sync.Mutex
		var executed []string
		fake := &reapitest.Fake{
			ExecuteFunc: func(re *reapitest.Fake, action *rpb.Action) (*rpb.ActionResult, error) {
				cmd := &rpb.Command{}
				if err := re.FetchProto(ctx, action.CommandDigest, cmd); err != nil {
					return nil, fmt.Errorf("fetch command: %w", err)
				}
				// Expected: python3 ../../tools/action.py -o <out> <in>...
				if len(cmd.Arguments) < 5 || cmd.Arguments[2] != "-o" {
					return nil, fmt.Errorf("unexpected command args: %q", cmd.Arguments)
				}
				out := cmd.Arguments[3]
				inputs := cmd.Arguments[4:]
				tree := reapitest.InputTree{CAS: re.CAS, Root: action.InputRootDigest}
				parts := make([][]byte, 0, len(inputs))
				for _, in := range inputs {
					inPath := stdpath.Clean(stdpath.Join(cmd.WorkingDirectory, in))
					fn, err := tree.LookupFileNode(ctx, inPath)
					if err != nil {
						return nil, fmt.Errorf("lookup input %q for %q: %w", inPath, out, err)
					}
					b, err := re.Fetch(ctx, fn.Digest)
					if err != nil {
						return nil, fmt.Errorf("fetch input %q for %q: %w", inPath, out, err)
					}
					parts = append(parts, b)
				}
				var data []byte
				if strings.HasPrefix(out, "obj/") {
					data = []byte(tag + ":" + strings.TrimSuffix(stdpath.Base(out), ".o"))
				} else {
					data = bytes.Join(parts, []byte("+"))
				}
				d, err := re.Put(ctx, data)
				if err != nil {
					return nil, fmt.Errorf("put output %q: %w", out, err)
				}
				mu.Lock()
				executed = append(executed, out)
				mu.Unlock()
				return &rpb.ActionResult{
					OutputFiles: []*rpb.OutputFile{{Path: out, Digest: d}},
				}, nil
			},
		}
		takeExecuted := func() []string {
			mu.Lock()
			defer mu.Unlock()
			got := slices.Clone(executed)
			slices.Sort(got)
			executed = nil
			return got
		}
		return fake, takeExecuted
	}

	// Keep .o files remote-only (build without bytes) and materialize the final app.
	outputLocal := func(_ context.Context, fname string, _ bool) bool {
		return filepath.Ext(fname) != ".o"
	}

	runNinja := func(t *testing.T, client *reapi.Client, wantClean bool) build.Stats {
		t.Helper()
		ds := build.DataSource{
			Client: client,
			Cache:  client.CacheStore(),
		}
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfs.Option{
			StateFile:   ".siso_fs_state",
			OutputLocal: outputLocal,
			DataSource:  ds,
		})
		defer cleanup()
		if got := opt.HashFS.IsClean(targets); got != wantClean {
			t.Errorf("IsClean(%q)=%t; want %t", targets, got, wantClean)
		}
		opt.REAPIClient = client
		stats, err := ninjabuild.Run(ctx, graph, opt, targets, ninjabuild.RunNinjaOpts{})
		if err != nil {
			t.Fatalf("ninja err=%v; want nil", err)
		}
		opt.HashFS.SetBuildTargets(ctx, targets, true)
		return stats
	}

	// 1. Run a build with RBE instance A.
	t.Logf("-- build on RBE instance A")
	fakeA, takeA := newFake("A")
	clientA := reapitest.NewWithOption(ctx, t, fakeA, reapi.Option{Instance: instanceA})
	statsA := runNinja(t, clientA, false)
	if err := clientA.Close(); err != nil {
		t.Fatalf("clientA.Close=%v; want nil", err)
	}
	if statsA.Done != statsA.Total || statsA.Remote != 3 || statsA.Skipped != 0 {
		t.Errorf("build A stats: done=%d total=%d remote=%d skipped=%d; want done=total remote=3 skipped=0",
			statsA.Done, statsA.Total, statsA.Remote, statsA.Skipped)
	}
	if diff := cmp.Diff([]string{"app", "obj/evict.o", "obj/keep.o"}, takeA()); diff != "" {
		t.Errorf("build A executed mismatch (-want +got):\n%s", diff)
	}
	for _, rel := range []string{"obj/keep.o", "obj/evict.o"} {
		if _, err := os.Stat(filepath.Join(outDir, rel)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("stat(%q)=%v; want fs.ErrNotExist", rel, err)
		}
	}
	if got, want := readFile(t, filepath.Join(outDir, "app")), "A:keep+A:evict"; got != want {
		t.Errorf("app after build A = %q; want %q", got, want)
	}

	// 2. Prepare RBE instance B with obj/keep.o present and obj/evict.o (and app) absent.
	t.Logf("-- prepare RBE instance B with partial CAS")
	fakeB, takeB := newFake("B")
	clientB := reapitest.NewWithOption(ctx, t, fakeB, reapi.Option{Instance: instanceB})
	defer func() {
		if err := clientB.Close(); err != nil {
			t.Errorf("clientB.Close=%v; want nil", err)
		}
	}()
	if _, err := fakeB.Put(ctx, []byte("A:keep")); err != nil {
		t.Fatalf("fakeB.Put(keep.o)=%v; want nil", err)
	}

	// 3. Run `siso fs check` against RBE instance B.
	t.Logf("-- run siso fs check against RBE instance B")
	cmd := fscmd.Cmd(func() cred.Options { return cred.Options{} })
	flagSet := flag.NewFlagSet("fs", flag.ContinueOnError)
	cmd.SetFlags(flagSet)
	args := []string{
		"check",
		"-C", outDir,
		"--fs_state", ".siso_fs_state",
		"-reapi_address", fakeB.Addr,
		"-reapi_insecure",
		"-reapi_instance", instanceB,
	}
	if err := flagSet.Parse(args); err != nil {
		t.Fatalf("flagSet.Parse(%q)=%v; want nil", args, err)
	}
	if status := cmd.Execute(ctx, flagSet); status != subcommands.ExitSuccess {
		t.Fatalf("fscmd check status=%v; want ExitSuccess", status)
	}

	st, err := hashfs.Load(ctx, hashfs.Option{StateFile: statePath})
	if err != nil {
		t.Fatalf("hashfs.Load=%v; want nil", err)
	}
	if st.BuildTargets != nil {
		t.Errorf("st.BuildTargets=%v; want nil after discarding missing blob", st.BuildTargets)
	}
	stateMap := hashfs.StateMap(digest.SHA256, st)
	for _, rel := range []string{"obj/keep.o", "app"} {
		key := filepath.ToSlash(filepath.Join(outDir, rel))
		if _, ok := stateMap[key]; !ok {
			t.Errorf("fs state missing %q after fs check; want kept", rel)
		}
	}
	if _, ok := stateMap[filepath.ToSlash(filepath.Join(outDir, "obj/evict.o"))]; ok {
		t.Errorf("fs state still has obj/evict.o after fs check; want discarded")
	}

	// 4. Run a build with RBE instance B: obj/keep.o is reused from CAS B,
	// obj/evict.o is rebuilt on B, and app is relinked from both.
	t.Logf("-- build on RBE instance B")
	statsB := runNinja(t, clientB, false)
	if statsB.Done != statsB.Total || statsB.Remote != 2 || statsB.Skipped != 1 {
		t.Errorf("build B stats: done=%d total=%d remote=%d skipped=%d; want done=total remote=2 skipped=1",
			statsB.Done, statsB.Total, statsB.Remote, statsB.Skipped)
	}
	if diff := cmp.Diff([]string{"app", "obj/evict.o"}, takeB()); diff != "" {
		t.Errorf("build B executed mismatch (-want +got):\n%s", diff)
	}
	for _, rel := range []string{"obj/keep.o", "obj/evict.o"} {
		if _, err := os.Stat(filepath.Join(outDir, rel)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("stat(%q)=%v; want fs.ErrNotExist", rel, err)
		}
	}
	if got, want := readFile(t, filepath.Join(outDir, "app")), "A:keep+B:evict"; got != want {
		t.Errorf("app after build B = %q; want %q", got, want)
	}

	// 5. Confirm subsequent build on RBE instance B is clean and a no-op.
	t.Logf("-- confirm no-op on RBE instance B")
	statsNoop := runNinja(t, clientB, true)
	if statsNoop.Done != statsNoop.Total || statsNoop.Remote != 0 || statsNoop.Skipped != statsNoop.Total {
		t.Errorf("no-op build B stats: done=%d total=%d remote=%d skipped=%d; want all skipped",
			statsNoop.Done, statsNoop.Total, statsNoop.Remote, statsNoop.Skipped)
	}
	if got := takeB(); len(got) != 0 {
		t.Errorf("no-op build B executed %q; want none", got)
	}
}
