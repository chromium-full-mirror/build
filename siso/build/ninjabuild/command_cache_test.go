// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjabuild

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"github.com/google/go-cmp/cmp"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/toolsupport/ninjautil"
)

// newCommandCacheTestGraph returns a graph with a step "out_split.txt"
// whose command can be split, and a step "out_shell.txt" whose command
// needs a shell, both using bindings.
func newCommandCacheTestGraph(tb testing.TB) (*Graph, *ninjautil.State) {
	tb.Helper()
	ctx := tb.Context()
	dir := tb.TempDir()
	outDir := "out/Default"
	ninjaDir := filepath.Join(dir, outDir)
	if err := os.MkdirAll(ninjaDir, 0755); err != nil {
		tb.Fatal(err)
	}
	var flags strings.Builder
	for i := range 200 {
		fmt.Fprintf(&flags, " -DFLAG_%d=value_%d", i, i)
	}
	buildNinja := filepath.Join(ninjaDir, "build.ninja")
	err := os.WriteFile(buildNinja, []byte(`
flags =`+flags.String()+`
rule split
  command = clang++ $flags -c $in -o $out
rule shell
  command = clang++ $flags -c $in -o $out.tmp && mv $out.tmp $out
build out_split.txt: split in.txt
build out_shell.txt: shell in.txt
`), 0644)
	if err != nil {
		tb.Fatal(err)
	}
	bpath := build.NewPath(dir, outDir)
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { hashFS.Close(context.WithoutCancel(ctx)) })
	nstate := ninjautil.NewState()
	p := ninjautil.NewManifestParser(nstate)
	if err := p.Load(ctx, buildNinja); err != nil {
		tb.Fatal(err)
	}
	graph, err := NewGraph(ctx, "build.ninja", nstate, nil, bpath, hashFS, &StepConfig{}, &DepsLog{})
	if err != nil {
		tb.Fatal(err)
	}
	return graph, nstate
}

func newCommandCacheTestStepDef(tb testing.TB, graph *Graph, nstate *ninjautil.State, target string) *StepDef {
	tb.Helper()
	node, ok := nstate.LookupNodeByPath(target)
	if !ok {
		tb.Fatalf("no node %q", target)
	}
	edge, ok := node.InEdge()
	if !ok {
		tb.Fatalf("no edge for %q", target)
	}
	return graph.newStepDef(tb.Context(), edge, nil)
}

func sameString(a, b string) bool {
	return unsafe.StringData(a) == unsafe.StringData(b)
}

func TestStepDefCommandCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell commands are not split on windows")
	}
	ctx := t.Context()
	graph, nstate := newCommandCacheTestGraph(t)

	for _, tc := range []struct {
		target    string
		wantShell bool
	}{
		{target: "out_split.txt"},
		{target: "out_shell.txt", wantShell: true},
	} {
		t.Run(tc.target, func(t *testing.T) {
			// reference results without caching.
			ref := newCommandCacheTestStepDef(t, graph, nstate, tc.target)
			wantCmd := ref.Binding("command")
			wantArgs := ref.Args(ctx)
			if got := ref.usesShell(); got != tc.wantShell {
				t.Fatalf("usesShell=%t; want %t", got, tc.wantShell)
			}
			if ref.command.Load() != nil {
				t.Fatal("command cached without HoldCommand")
			}

			s := newCommandCacheTestStepDef(t, graph, nstate, tc.target)
			s.HoldCommand()
			c := s.command.Load()
			if c == nil {
				t.Fatal("HoldCommand didn't set the command cache")
			}
			// HoldCommand doesn't evaluate the command eagerly.
			if c.cmdline != "" {
				t.Errorf("cmdline=%q after HoldCommand; want lazy evaluation", c.cmdline)
			}
			c1 := s.Binding("command")
			c2 := s.Binding("command")
			if c1 != wantCmd {
				t.Errorf("Binding(command)=%q; want %q", c1, wantCmd)
			}
			if !sameString(c1, c2) || !sameString(c1, c.cmdline) {
				t.Error("Binding(command) re-evaluated the command while held")
			}
			if got := s.usesShell(); got != tc.wantShell {
				t.Errorf("usesShell=%t; want %t", got, tc.wantShell)
			}
			args := s.Args(ctx)
			if diff := cmp.Diff(wantArgs, args); diff != "" {
				t.Errorf("Args diff -want +got:\n%s", diff)
			}
			if !tc.wantShell {
				// Args reuses the split done by usesShell.
				if len(c.args) == 0 || !sameString(args[0], c.args[0]) {
					t.Error("Args split the command again while held")
				}
				// callers may modify the returned args.
				args[0] = "modified"
				if diff := cmp.Diff(wantArgs, s.Args(ctx)); diff != "" {
					t.Errorf("Args after modifying returned args diff -want +got:\n%s", diff)
				}
			} else if !sameString(args[len(args)-1], c1) {
				t.Error("shell Args didn't use the cached command")
			}

			s.ReleaseCommand()
			if s.command.Load() != nil {
				t.Error("ReleaseCommand didn't drop the command cache")
			}
			if got := s.Binding("command"); got != wantCmd {
				t.Errorf("Binding(command) after release=%q; want %q", got, wantCmd)
			}
			if diff := cmp.Diff(wantArgs, s.Args(ctx)); diff != "" {
				t.Errorf("Args after release diff -want +got:\n%s", diff)
			}
		})
	}
}

// TestStepDefCommandCacheConcurrent checks that Binding("command") is
// safe to call from other goroutines (e.g. progress) while the step holds
// and releases the command.
func TestStepDefCommandCacheConcurrent(t *testing.T) {
	graph, nstate := newCommandCacheTestGraph(t)
	s := newCommandCacheTestStepDef(t, graph, nstate, "out_split.txt")
	want := s.Binding("command")
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 200 {
				if got := s.Binding("command"); got != want {
					t.Errorf("Binding(command)=%q; want %q", got, want)
					return
				}
			}
		})
	}
	for range 200 {
		s.HoldCommand()
		s.Binding("command")
		s.ReleaseCommand()
	}
	wg.Wait()
}

// BenchmarkStepDefCommand measures the command binding lookups of a
// step's run: Binding("command") from Step.Command, runStep,
// stepSpanInit, stepStartLog and stepSpanName, plus usesShell and Args.
func BenchmarkStepDefCommand(b *testing.B) {
	ctx := b.Context()
	graph, nstate := newCommandCacheTestGraph(b)
	for _, hold := range []bool{false, true} {
		b.Run(fmt.Sprintf("hold=%t", hold), func(b *testing.B) {
			s := newCommandCacheTestStepDef(b, graph, nstate, "out_split.txt")
			b.ReportAllocs()
			for b.Loop() {
				s.shellOnce = sync.Once{}
				if hold {
					s.HoldCommand()
				}
				for range 5 {
					_ = s.Binding("command")
				}
				_ = s.usesShell()
				_ = s.Args(ctx)
				if hold {
					s.ReleaseCommand()
				}
			}
		})
	}
}
