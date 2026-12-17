// Copyright 2025 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package e2etests

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/prototext"

	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/build/ninjabuild"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/reapi/reapitest"
	"go.chromium.org/build/siso/toolsupport/makeutil"
	"go.chromium.org/build/siso/toolsupport/ninjautil"
	nsjailpb "go.chromium.org/build/siso/toolsupport/nsjailutil/proto"
)

func TestBuild_Deps_Incremental(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	ctx := t.Context()
	dir := tempDir(t)

	gccDeps := []string{"../../base/foo.cc", "../../base/foo.h"}
	msvcDeps := []string{"../../base/foo.h", "../../base/foo.cc"}
	depfileDeps := []string{"../../base/foo.cc", "../../base/foo.h"}

	checkDeps := func() (err error) {
		depsLog, err := ninjabuild.NewDepsLog(ctx, filepath.Join(dir, "out/siso/.siso_deps"))
		if err != nil {
			return fmt.Errorf("NewDepsLog: %w", err)
		}
		defer func() {
			cerr := depsLog.Close()
			if err == nil && cerr != nil {
				err = fmt.Errorf("depsLog.Close: %w", cerr)
			}
		}()
		var errs error
		got, _, err := depsLog.RetrievePaths(ctx, "foo.o")
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("deps for foo.o: %w", err))
		} else if !slices.Equal(got, gccDeps) {
			errs = errors.Join(errs, fmt.Errorf("deps for foo.o: got=%q want=%q", got, gccDeps))
		}

		got, _, err = depsLog.RetrievePaths(ctx, "foo.obj")
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("deps for foo.obj: %w", err))
		} else if !slices.Equal(got, msvcDeps) {
			errs = errors.Join(errs, fmt.Errorf("deps for foo.obj: got=%q want=%q", got, msvcDeps))
		}

		_, _, err = depsLog.RetrievePaths(ctx, "foo.out")
		if !errors.Is(err, ninjautil.ErrNoDepsLog) {
			errs = errors.Join(errs, fmt.Errorf("deps for foo.out: %w", err))
		}
		fsys := os.DirFS(dir)
		got, err = makeutil.ParseDepsFile(ctx, fsys, "out/siso/foo.out.d")
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("deps for foo.out.d: %w", err))
		} else if !slices.Equal(got, depfileDeps) {
			errs = errors.Join(errs, fmt.Errorf("deps for foo.out: got=%q want=%q", got, depfileDeps))
		}
		return errs
	}

	runNinjaTest := func(t *testing.T, fakere *reapitest.Fake) (build.Stats, error) {
		t.Helper()
		var ds build.DataSource
		defer func() {
			err := ds.Close(ctx)
			if err != nil {
				t.Error(err)
			}
		}()
		ds.Client = reapitest.New(ctx, t, fakere)
		ds.Cache = ds.Client.CacheStore()
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfs.Option{
			StateFile:   ".siso_fs_state",
			OutputLocal: func(context.Context, string, bool) bool { return true },
			DataSource:  ds,
		})
		defer cleanup()
		bcache, err := build.NewCache(ctx, build.CacheOptions{
			Store:      ds.Cache,
			EnableRead: true,
		})
		if err != nil {
			return build.Stats{}, err
		}
		opt.Cache = bcache
		opt.RECacheEnableRead = true
		opt.REAPIClient = ds.Client
		return ninjabuild.Run(ctx, graph, opt, nil, ninjabuild.RunNinjaOpts{})
	}
	setupFiles(t, dir, t.Name(), nil)

	fakere := &reapitest.Fake{
		ExecuteFunc: func(fakere *reapitest.Fake, action *rpb.Action) (*rpb.ActionResult, error) {
			cmd := &rpb.Command{}
			err := fakere.FetchProto(ctx, action.CommandDigest, cmd)
			if err != nil {
				return nil, err
			}
			tree := reapitest.InputTree{CAS: fakere.CAS, Root: action.InputRootDigest}
			fn, err := tree.LookupFileNode(ctx, "base/foo.cc")
			if err != nil {
				t.Logf("missing base/foo.cc: %v", err)
				return &rpb.ActionResult{
					ExitCode:  1,
					StderrRaw: fmt.Appendf(nil, "../../base/foo.cc: File not found: %v", err),
				}, nil
			}
			if len(cmd.Arguments) < 2 {
				return &rpb.ActionResult{
					ExitCode:  1,
					StderrRaw: fmt.Appendf(nil, "unknown command line: %q", cmd.Arguments),
				}, nil
			}
			switch {
			case slices.Equal(cmd.Arguments[:2], []string{"python3", "../../tools/deps-gcc.py"}):
				d, err := fakere.Put(ctx, []byte("foo.o: ../../base/foo.cc ../../base/foo.h\n"))
				if err != nil {
					t.Logf("faked to write foo.o.d: %v", err)
					return &rpb.ActionResult{
						ExitCode:  1,
						StderrRaw: fmt.Appendf(nil, "foo.o.d: failed to store %v", err),
					}, nil
				}
				return &rpb.ActionResult{
					ExitCode: 0,
					OutputFiles: []*rpb.OutputFile{
						{
							Path:   "foo.o",
							Digest: fn.Digest,
						},
						{
							Path:   "foo.o.d",
							Digest: d,
						},
					},
				}, nil

			case slices.Equal(cmd.Arguments[:2], []string{"python3", "../../tools/deps-msvc.py"}):
				return &rpb.ActionResult{
					ExitCode: 0,
					OutputFiles: []*rpb.OutputFile{
						{
							Path:   "foo.obj",
							Digest: fn.Digest,
						},
					},
					StdoutRaw: []byte("Note: including file: ../../base/foo.h\n"),
				}, nil
			case slices.Equal(cmd.Arguments[:2], []string{"python3", "../../tools/depfile.py"}):
				d, err := fakere.Put(ctx, []byte("foo.out: ../../base/foo.cc ../../base/foo.h\n"))
				if err != nil {
					t.Logf("faked to write foo.out.d: %v", err)
					return &rpb.ActionResult{
						ExitCode:  1,
						StderrRaw: fmt.Appendf(nil, "foo.o.d: failed to store %v", err),
					}, nil
				}
				return &rpb.ActionResult{
					ExitCode: 0,
					OutputFiles: []*rpb.OutputFile{
						{
							Path:   "foo.out",
							Digest: fn.Digest,
						},
						{
							Path:   "foo.out.d",
							Digest: d,
						},
					},
				}, nil
			default:
				return &rpb.ActionResult{
					ExitCode:  1,
					StderrRaw: fmt.Appendf(nil, "unknown command line: %q", cmd.Arguments),
				}, nil
			}
		},
	}

	t.Logf("-- first build")
	stats, err := runNinjaTest(t, fakere)
	if err != nil {
		t.Fatalf("ninja err: %v", err)
	}
	if stats.Done != stats.Total || stats.Total != 4 {
		t.Errorf("done=%d total=%d; want done=total=4", stats.Done, stats.Total)
	}
	err = checkDeps()
	if err != nil {
		t.Errorf("checkDeps %v", err)
	}

	t.Logf("-- confirm no-op")
	stats, err = runNinjaTest(t, fakere)
	if err != nil {
		t.Fatalf("ninja err: %v", err)
	}
	if stats.Done != stats.Total || stats.Total != 4 || stats.Skipped != 4 {
		t.Errorf("done=%d total=%d skipped=%d; want done=total=skipped=4, %#v", stats.Done, stats.Total, stats.Skipped, stats)
	}

	touchFile(t, dir, "base/foo.cc")
	t.Logf("-- second build")
	stats, err = runNinjaTest(t, fakere)
	if err != nil {
		t.Fatalf("ninja err: %v", err)
	}
	if stats.Done != stats.Total || stats.Total != 4 || stats.CacheHit+stats.Remote != 3 {
		t.Errorf("done=%d total=%d cache_hit=%d remote=%d; want done=total=4 cache_hit+remote=3: %#v", stats.Done, stats.Total, stats.CacheHit, stats.Remote, stats)
	}

	err = checkDeps()
	if err != nil {
		t.Errorf("checkDeps %v", err)
	}
}

// TestBuild_Deps_Stale checks ninja runs step if deps log is stale
// (foo.o is modified, so newer than mtime recorded in deps log).
func TestBuild_Deps_Stale(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	ctx := t.Context()
	dir := tempDir(t)

	gccDeps := []string{"../../base/foo.cc", "../../base/foo.h"}

	checkDeps := func() (err error) {
		depsLog, err := ninjabuild.NewDepsLog(ctx, filepath.Join(dir, "out/siso/.siso_deps"))
		if err != nil {
			return fmt.Errorf("NewDepsLog: %w", err)
		}
		defer func() {
			cerr := depsLog.Close()
			if err == nil && cerr != nil {
				err = fmt.Errorf("depsLog.Close: %w", cerr)
			}
		}()
		got, gotKey, err := depsLog.RetrievePaths(ctx, "foo.o")
		if err != nil {
			return fmt.Errorf("deps for foo.o: %w", err)
		}
		fi, err := os.Stat(filepath.Join(dir, "out/siso/foo.o"))
		if err != nil {
			return fmt.Errorf("deps for foo.o: missing: %w", build.ErrStaleDeps)
		}
		if !fi.ModTime().Equal(gotKey.Mtime) {
			return fmt.Errorf("deps for foo.o: stale %v != %v: %w", fi.ModTime(), gotKey.Mtime, build.ErrStaleDeps)
		}
		if !slices.Equal(got, gccDeps) {
			return fmt.Errorf("deps for foo.o: got=%q want=%q", got, gccDeps)
		}
		return nil
	}

	runNinjaTest := func(t *testing.T) (build.Stats, error) {
		t.Helper()
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfs.Option{
			StateFile:   ".siso_fs_state",
			OutputLocal: func(context.Context, string, bool) bool { return true },
			KeepTainted: true, // avoid recontime mtime of foo.o
		})
		defer cleanup()
		return ninjabuild.Run(ctx, graph, opt, nil, ninjabuild.RunNinjaOpts{})
	}
	setupFiles(t, dir, t.Name(), nil)

	t.Logf("-- first build")
	stats, err := runNinjaTest(t)
	if err != nil {
		t.Fatalf("ninja err: %v", err)
	}
	if stats.Done != stats.Total || stats.Total != 1 {
		t.Errorf("done=%d total=%d; want done=total=1", stats.Done, stats.Total)
	}
	err = checkDeps()
	if err != nil {
		t.Errorf("checkDeps %v", err)
	}
	t.Logf("-- confirm no-op")
	stats, err = runNinjaTest(t)
	if err != nil {
		t.Fatalf("ninja err: %v", err)
	}
	if stats.Done != stats.Total || stats.Total != 1 || stats.Skipped != 1 {
		t.Errorf("done=%d total=%d skipped=%d; want done=total=skipped=1, %#v", stats.Done, stats.Total, stats.Skipped, stats)
	}

	modifyFile(t, dir, "out/siso/foo.o", func(in []byte) []byte {
		return append(in, []byte("modified")...)
	})
	err = checkDeps()
	if !errors.Is(err, build.ErrStaleDeps) {
		t.Errorf("checkDeps %v; want %v", err, build.ErrStaleDeps)
	}

	t.Logf("-- second build")
	stats, err = runNinjaTest(t)
	if err != nil {
		t.Fatalf("ninja err: %v", err)
	}
	if stats.Done != stats.Total || stats.Total != 1 || stats.Skipped != 0 {
		t.Errorf("done=%d total=%d skipped=%d; want done=total=1 skipped=0, %#v", stats.Done, stats.Total, stats.Skipped, stats)
	}
	err = checkDeps()
	if err != nil {
		t.Errorf("checkDeps %v", err)
	}
}

func TestBuild_Deps_SandboxPhonyExpand(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("sandbox is only available on linux")
	}
	if !runInSubProcess(t) {
		return
	}
	ctx := t.Context()
	dir := tempDir(t)

	runNinja := func(t *testing.T) (build.Stats, error) {
		t.Helper()
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfs.Option{
			StateFile: ".siso_fs_state",
		})
		defer cleanup()
		return ninjabuild.Run(ctx, graph, opt, nil, ninjabuild.RunNinjaOpts{})
	}

	setupFiles(t, dir, t.Name(), nil)
	stats, err := runNinja(t)
	if err != nil {
		t.Fatalf("ninja err: %v", err)
	}
	if stats.Done != stats.Total || stats.Total != 3 {
		t.Errorf("done=%d total=%d; want done=total=3", stats.Done, stats.Total)
	}
	buf, err := os.ReadFile(filepath.Join(dir, "out/siso/nsjail.config"))
	if err != nil {
		t.Fatalf("read nsjail.config: %v", err)
	}
	config := &nsjailpb.NsJailConfig{}
	err = prototext.Unmarshal(buf, config)
	if err != nil {
		t.Fatalf("unmarshal nsjail.config: %v\n%s", err, buf)
	}
	if !slices.ContainsFunc(config.Mount, func(mount *nsjailpb.MountPt) bool {
		return mount.GetDst() == "/src/toybox"
	}) {
		t.Errorf("missing toybox\n%s", buf)
	}
	if !slices.ContainsFunc(config.Mount, func(mount *nsjailpb.MountPt) bool {
		return mount.GetDst() == "/src/in.1"
	}) {
		t.Errorf("missing in.1 (order_only phony)\n%s", buf)
	}
	if !slices.ContainsFunc(config.Mount, func(mount *nsjailpb.MountPt) bool {
		return mount.GetDst() == "/src/in.2"
	}) {
		t.Errorf("missing in.2 (order_only phony)\n%s", buf)
	}
}

// TestBuild_Deps_OutputOrder checks that deps log records dependencies keyed on
// the primary ninja edge output even when step.cmd.Outputs order differs from the
// ninja manifest edge outputs (b/558995453).
func TestBuild_Deps_OutputOrder(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	ctx := t.Context()
	dir := tempDir(t)

	gccDeps := []string{"../../base/foo.cc", "../../base/foo.h"}

	checkDeps := func() (err error) {
		depsLog, err := ninjabuild.NewDepsLog(ctx, filepath.Join(dir, "out/siso/.siso_deps"))
		if err != nil {
			return fmt.Errorf("NewDepsLog: %w", err)
		}
		defer func() {
			cerr := depsLog.Close()
			if err == nil && cerr != nil {
				err = fmt.Errorf("depsLog.Close: %w", cerr)
			}
		}()
		var errs error
		// types.h is primary output in ninja edge, but handler reorders outputs.
		// Deps should be recorded under types.h, not hwtypes.h.
		got, _, err := depsLog.RetrievePaths(ctx, "types.h")
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("deps for types.h: %w", err))
		} else if !slices.Equal(got, gccDeps) {
			errs = errors.Join(errs, fmt.Errorf("deps for types.h: got=%q want=%q", got, gccDeps))
		}
		_, _, err = depsLog.RetrievePaths(ctx, "hwtypes.h")
		if !errors.Is(err, ninjautil.ErrNoDepsLog) {
			errs = errors.Join(errs, fmt.Errorf("deps for hwtypes.h: got err=%v; want ErrNoDepsLog", err))
		}

		return errs
	}

	runNinjaTest := func(t *testing.T, fakere *reapitest.Fake) (build.Stats, error) {
		t.Helper()
		var ds build.DataSource
		defer func() {
			err := ds.Close(ctx)
			if err != nil {
				t.Error(err)
			}
		}()
		ds.Client = reapitest.New(ctx, t, fakere)
		ds.Cache = ds.Client.CacheStore()
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfs.Option{
			StateFile:   ".siso_fs_state",
			OutputLocal: func(context.Context, string, bool) bool { return true },
			DataSource:  ds,
		})
		defer cleanup()
		bcache, err := build.NewCache(ctx, build.CacheOptions{
			Store:      ds.Cache,
			EnableRead: true,
		})
		if err != nil {
			return build.Stats{}, err
		}
		opt.Cache = bcache
		opt.RECacheEnableRead = true
		opt.REAPIClient = ds.Client
		return ninjabuild.Run(ctx, graph, opt, nil, ninjabuild.RunNinjaOpts{})
	}
	setupFiles(t, dir, t.Name(), nil)

	fakere := &reapitest.Fake{
		ExecuteFunc: func(fakere *reapitest.Fake, action *rpb.Action) (*rpb.ActionResult, error) {
			cmd := &rpb.Command{}
			err := fakere.FetchProto(ctx, action.CommandDigest, cmd)
			if err != nil {
				return nil, err
			}
			tree := reapitest.InputTree{CAS: fakere.CAS, Root: action.InputRootDigest}
			_, err = tree.LookupFileNode(ctx, "base/foo.cc")
			if err != nil {
				t.Logf("missing base/foo.cc: %v", err)
				return &rpb.ActionResult{
					ExitCode:  1,
					StderrRaw: fmt.Appendf(nil, "../../base/foo.cc: File not found: %v", err),
				}, nil
			}
			if len(cmd.Arguments) < 2 {
				return &rpb.ActionResult{
					ExitCode:  1,
					StderrRaw: fmt.Appendf(nil, "unknown command line: %q", cmd.Arguments),
				}, nil
			}
			switch {
			case slices.Contains(cmd.Arguments, "types.h") || slices.Contains(cmd.Arguments, "types.h.d"):
				d, err := fakere.Put(ctx, []byte("types.h: ../../base/foo.cc ../../base/foo.h\n"))
				if err != nil {
					t.Logf("failed to write types.h.d: %v", err)
					return &rpb.ActionResult{
						ExitCode:  1,
						StderrRaw: fmt.Appendf(nil, "types.h.d: failed to store %v", err),
					}, nil
				}
				typesDigest, err := fakere.Put(ctx, []byte("// types.h\n"))
				if err != nil {
					return nil, err
				}
				hwtypesDigest, err := fakere.Put(ctx, []byte("// hwtypes.h\n"))
				if err != nil {
					return nil, err
				}
				return &rpb.ActionResult{
					ExitCode: 0,
					OutputFiles: []*rpb.OutputFile{
						{
							Path:   "types.h",
							Digest: typesDigest,
						},
						{
							Path:   "hwtypes.h",
							Digest: hwtypesDigest,
						},
						{
							Path:   "types.h.d",
							Digest: d,
						},
					},
				}, nil
			default:
				return &rpb.ActionResult{
					ExitCode:  1,
					StderrRaw: fmt.Appendf(nil, "unknown command line: %q", cmd.Arguments),
				}, nil
			}
		},
	}

	t.Logf("-- first build")
	stats, err := runNinjaTest(t, fakere)
	if err != nil {
		t.Fatalf("ninja err: %v", err)
	}
	if stats.Done != stats.Total || stats.Total != 2 {
		t.Errorf("done=%d total=%d; want done=total=2", stats.Done, stats.Total)
	}
	err = checkDeps()
	if err != nil {
		t.Errorf("checkDeps %v", err)
	}

	t.Logf("-- confirm no-op")
	stats, err = runNinjaTest(t, fakere)
	if err != nil {
		t.Fatalf("ninja err: %v", err)
	}
	if stats.Done != stats.Total || stats.Total != 2 || stats.Skipped != 2 {
		t.Errorf("done=%d total=%d skipped=%d; want done=total=skipped=2, %#v", stats.Done, stats.Total, stats.Skipped, stats)
	}

	touchFile(t, dir, "base/foo.cc")
	t.Logf("-- second build")
	stats, err = runNinjaTest(t, fakere)
	if err != nil {
		t.Fatalf("ninja err: %v", err)
	}
	if stats.Done != stats.Total || stats.Total != 2 || stats.CacheHit+stats.Remote != 1 {
		t.Errorf("done=%d total=%d cache_hit=%d remote=%d; want done=total=2 cache_hit+remote=1: %#v", stats.Done, stats.Total, stats.CacheHit, stats.Remote, stats)
	}

	err = checkDeps()
	if err != nil {
		t.Errorf("checkDeps %v", err)
	}
}

// TestBuild_Deps_UnreachableGenerated checks that under
// SISO_EXPERIMENTS=scandeps-drop-unreachable-generated, the remote inputs of a step
// leave out a generated header that scandeps finds but that no input of
// the step leads to, its dir, and a header that only it includes, even
// when an earlier build left them on disk. It also checks that the default
// behavior without the experiment is unchanged and that a remote compile
// failure notes the omitted generated headers.
func TestBuild_Deps_UnreachableGenerated(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	ctx := t.Context()

	runNinjaTest := func(t *testing.T, dir string, fakere *reapitest.Fake, target string, outLog io.Writer) (build.Stats, error) {
		t.Helper()
		var ds build.DataSource
		defer func() {
			err := ds.Close(ctx)
			if err != nil {
				t.Error(err)
			}
		}()
		ds.Client = reapitest.New(ctx, t, fakere)
		ds.Cache = ds.Client.CacheStore()
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfs.Option{
			StateFile:   ".siso_fs_state",
			OutputLocal: func(context.Context, string, bool) bool { return true },
			DataSource:  ds,
		})
		defer cleanup()
		opt.REAPIClient = ds.Client
		opt.OutputLogWriter = outLog
		return ninjabuild.Run(ctx, graph, opt, []string{target}, ninjabuild.RunNinjaOpts{})
	}

	t.Run("default_keeps_unreachable", func(t *testing.T) {
		build.SetExperimentForTest("")
		dir := tempDir(t)
		setupFiles(t, dir, "TestBuild_Deps_UnreachableGenerated", nil)

		var mu sync.Mutex
		var inputErrs []error
		fakere := &reapitest.Fake{
			ExecuteFunc: func(fakere *reapitest.Fake, action *rpb.Action) (*rpb.ActionResult, error) {
				cmd := &rpb.Command{}
				if err := fakere.FetchProto(ctx, action.CommandDigest, cmd); err != nil {
					return nil, err
				}
				out := cmd.Arguments[slices.Index(cmd.Arguments, "-o")+1]
				src := strings.TrimSuffix(out, ".o") + ".cc"
				tree := reapitest.InputTree{CAS: fakere.CAS, Root: action.InputRootDigest}
				mu.Lock()
				defer mu.Unlock()
				if _, err := tree.LookupFileNode(ctx, "out/x/gen/other/other.h"); err != nil {
					inputErrs = append(inputErrs, fmt.Errorf("%s: missing out/x/gen/other/other.h without experiment: %w", out, err))
				}
				fn, err := tree.LookupFileNode(ctx, "base/"+src)
				if err != nil {
					return nil, err
				}
				d, err := fakere.Put(ctx, fmt.Appendf(nil, "%s: ../../base/%s gen/dep.h\n", out, src))
				if err != nil {
					return nil, err
				}
				return &rpb.ActionResult{
					OutputFiles: []*rpb.OutputFile{
						{Path: out, Digest: fn.Digest},
						{Path: out + ".d", Digest: d},
					},
				}, nil
			},
		}

		if _, err := runNinjaTest(t, dir, fakere, "gen/other/other.h", nil); err != nil {
			t.Fatalf("ninja err: %v", err)
		}
		stats, err := runNinjaTest(t, dir, fakere, "all", nil)
		if err != nil {
			t.Fatalf("ninja err: %v", err)
		}
		if stats.Remote != 2 {
			t.Errorf("remote=%d; want 2: %#v", stats.Remote, stats)
		}
		for _, err := range inputErrs {
			t.Error(err)
		}
	})

	t.Run("experiment_drops_unreachable", func(t *testing.T) {
		build.SetExperimentForTest("scandeps-drop-unreachable-generated")
		t.Cleanup(func() { build.SetExperimentForTest("") })
		dir := tempDir(t)
		setupFiles(t, dir, "TestBuild_Deps_UnreachableGenerated", nil)

		var mu sync.Mutex
		var inputErrs []error
		fakere := &reapitest.Fake{
			ExecuteFunc: func(fakere *reapitest.Fake, action *rpb.Action) (*rpb.ActionResult, error) {
				cmd := &rpb.Command{}
				if err := fakere.FetchProto(ctx, action.CommandDigest, cmd); err != nil {
					return nil, err
				}
				out := cmd.Arguments[slices.Index(cmd.Arguments, "-o")+1]
				src := strings.TrimSuffix(out, ".o") + ".cc"
				tree := reapitest.InputTree{CAS: fakere.CAS, Root: action.InputRootDigest}
				mu.Lock()
				defer mu.Unlock()
				if _, err := tree.LookupFileNode(ctx, "out/x/gen/dep.h"); err != nil {
					inputErrs = append(inputErrs, fmt.Errorf("%s: missing out/x/gen/dep.h: %w", out, err))
				}
				if _, err := tree.LookupDirectoryNode(ctx, "out/x/gen/other"); err == nil {
					inputErrs = append(inputErrs, fmt.Errorf("%s: out/x/gen/other is an input, but no input leads to the header in it", out))
				}
				if _, err := tree.LookupFileNode(ctx, "out/x/gen/dep2.h"); err == nil {
					inputErrs = append(inputErrs, fmt.Errorf("%s: out/x/gen/dep2.h is an input, but only the unreachable gen/other/other.h includes it", out))
				}
				fn, err := tree.LookupFileNode(ctx, "base/"+src)
				if err != nil {
					return nil, err
				}
				d, err := fakere.Put(ctx, fmt.Appendf(nil, "%s: ../../base/%s gen/dep.h\n", out, src))
				if err != nil {
					return nil, err
				}
				return &rpb.ActionResult{
					OutputFiles: []*rpb.OutputFile{
						{Path: out, Digest: fn.Digest},
						{Path: out + ".d", Digest: d},
					},
				}, nil
			},
		}

		t.Logf("-- build gen/other/other.h")
		if _, err := runNinjaTest(t, dir, fakere, "gen/other/other.h", nil); err != nil {
			t.Fatalf("ninja err: %v", err)
		}
		t.Logf("-- build foo.o and bar.o")
		stats, err := runNinjaTest(t, dir, fakere, "all", nil)
		if err != nil {
			t.Fatalf("ninja err: %v", err)
		}
		if stats.Remote != 2 {
			t.Errorf("remote=%d; want 2: %#v", stats.Remote, stats)
		}
		for _, err := range inputErrs {
			t.Error(err)
		}
	})

	t.Run("remote_compile_failure_notes_omitted", func(t *testing.T) {
		build.SetExperimentForTest("scandeps-drop-unreachable-generated")
		t.Cleanup(func() { build.SetExperimentForTest("") })
		dir := tempDir(t)
		setupFiles(t, dir, "TestBuild_Deps_UnreachableGenerated", nil)

		fakere := &reapitest.Fake{
			ExecuteFunc: func(fakere *reapitest.Fake, action *rpb.Action) (*rpb.ActionResult, error) {
				return &rpb.ActionResult{
					ExitCode:  1,
					StderrRaw: []byte("fatal error: 'gen/other/other.h' file not found\n"),
				}, nil
			},
		}

		if _, err := runNinjaTest(t, dir, fakere, "gen/other/other.h", nil); err != nil {
			t.Fatalf("ninja err: %v", err)
		}
		var outLog bytes.Buffer
		_, err := runNinjaTest(t, dir, fakere, "foo.o", &outLog)
		if err == nil {
			t.Fatalf("ninja err: got nil, want remote compile failure")
		}
		got := outLog.String()
		for _, want := range []string{
			"fatal error: 'gen/other/other.h' file not found",
			"note: scandeps omitted generated files not reachable from this step's Ninja dependencies: [gen/other/other.h]",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("output log missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("no_fallback_silent_exit_notes_omitted", func(t *testing.T) {
		build.SetExperimentForTest("scandeps-drop-unreachable-generated,no-fallback")
		t.Cleanup(func() { build.SetExperimentForTest("") })
		dir := tempDir(t)
		setupFiles(t, dir, "TestBuild_Deps_UnreachableGenerated", nil)

		fakere := &reapitest.Fake{
			ExecuteFunc: func(fakere *reapitest.Fake, action *rpb.Action) (*rpb.ActionResult, error) {
				return &rpb.ActionResult{ExitCode: 1}, nil
			},
		}

		if _, err := runNinjaTest(t, dir, fakere, "gen/other/other.h", nil); err != nil {
			t.Fatalf("ninja err: %v", err)
		}
		var outLog bytes.Buffer
		_, err := runNinjaTest(t, dir, fakere, "foo.o", &outLog)
		if err == nil {
			t.Fatalf("ninja err: got nil, want remote compile failure")
		}
		want := "note: scandeps omitted generated files not reachable from this step's Ninja dependencies: [gen/other/other.h]"
		if got := outLog.String(); !strings.Contains(got, want) {
			t.Errorf("output log missing %q:\n%s", want, got)
		}
	})

	t.Run("msvc_drops_unreachable_and_notes_failure", func(t *testing.T) {
		build.SetExperimentForTest("scandeps-drop-unreachable-generated")
		t.Cleanup(func() { build.SetExperimentForTest("") })

		// First verify deps=msvc scandeps omits unreachable generated files,
		// their dir, and headers only they include.
		dir := tempDir(t)
		setupFiles(t, dir, "TestBuild_Deps_UnreachableGenerated", nil)
		var inputErrs []error
		fakereOK := &reapitest.Fake{
			ExecuteFunc: func(fakere *reapitest.Fake, action *rpb.Action) (*rpb.ActionResult, error) {
				tree := reapitest.InputTree{CAS: fakere.CAS, Root: action.InputRootDigest}
				if _, err := tree.LookupFileNode(ctx, "out/x/gen/dep.h"); err != nil {
					inputErrs = append(inputErrs, fmt.Errorf("foo.obj: missing out/x/gen/dep.h: %w", err))
				}
				if _, err := tree.LookupDirectoryNode(ctx, "out/x/gen/other"); err == nil {
					inputErrs = append(inputErrs, fmt.Errorf("foo.obj: out/x/gen/other is an input, but no input leads to the header in it"))
				}
				if _, err := tree.LookupFileNode(ctx, "out/x/gen/dep2.h"); err == nil {
					inputErrs = append(inputErrs, fmt.Errorf("foo.obj: out/x/gen/dep2.h is an input, but only the unreachable gen/other/other.h includes it"))
				}
				fn, err := tree.LookupFileNode(ctx, "base/foo.cc")
				if err != nil {
					return nil, err
				}
				return &rpb.ActionResult{
					OutputFiles: []*rpb.OutputFile{{Path: "foo.obj", Digest: fn.Digest}},
					StdoutRaw:   []byte("Note: including file: gen/dep.h\r\n"),
				}, nil
			},
		}
		if _, err := runNinjaTest(t, dir, fakereOK, "gen/other/other.h", nil); err != nil {
			t.Fatalf("ninja err: %v", err)
		}
		stats, err := runNinjaTest(t, dir, fakereOK, "foo.obj", nil)
		if err != nil {
			t.Fatalf("ninja err: %v", err)
		}
		if stats.Remote != 1 {
			t.Errorf("remote=%d; want 1: %#v", stats.Remote, stats)
		}
		for _, err := range inputErrs {
			t.Error(err)
		}

		// Second verify a remote MSVC compile failure keeps the compiler
		// error and includes the omitted-headers diagnostic note after
		// ParseShowIncludes filtering.
		failDir := tempDir(t)
		setupFiles(t, failDir, "TestBuild_Deps_UnreachableGenerated", nil)
		fakereFail := &reapitest.Fake{
			ExecuteFunc: func(fakere *reapitest.Fake, action *rpb.Action) (*rpb.ActionResult, error) {
				return &rpb.ActionResult{
					ExitCode:  1,
					StdoutRaw: []byte("Note: including file: gen/dep.h\r\n../../base/foo.cc(5,10): fatal error: 'gen/other/other.h' file not found\r\n"),
				}, nil
			},
		}
		if _, err := runNinjaTest(t, failDir, fakereFail, "gen/other/other.h", nil); err != nil {
			t.Fatalf("ninja err: %v", err)
		}
		var outLog bytes.Buffer
		_, err = runNinjaTest(t, failDir, fakereFail, "foo.obj", &outLog)
		if err == nil {
			t.Fatalf("ninja err: got nil, want remote compile failure")
		}
		got := outLog.String()
		for _, want := range []string{
			"fatal error: 'gen/other/other.h' file not found",
			"note: scandeps omitted generated files not reachable from this step's Ninja dependencies: [gen/other/other.h]",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("output log missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("local_fallback_failure_omits_note", func(t *testing.T) {
		build.SetExperimentForTest("scandeps-drop-unreachable-generated,fallback-on-exec-error")
		t.Cleanup(func() { build.SetExperimentForTest("") })
		dir := tempDir(t)
		setupFiles(t, dir, "TestBuild_Deps_UnreachableGenerated", nil)
		const failScript = `import sys
sys.stderr.write('local compile failed\n')
sys.exit(1)
`
		if err := os.WriteFile(filepath.Join(dir, "tools/deps-gcc.py"), []byte(failScript), 0644); err != nil {
			t.Fatal(err)
		}

		fakere := &reapitest.Fake{
			ExecuteFunc: func(fakere *reapitest.Fake, action *rpb.Action) (*rpb.ActionResult, error) {
				return &rpb.ActionResult{
					ExitCode:  1,
					StderrRaw: []byte("remote compile failed\n"),
				}, nil
			},
		}

		if _, err := runNinjaTest(t, dir, fakere, "gen/other/other.h", nil); err != nil {
			t.Fatalf("ninja err: %v", err)
		}
		var outLog bytes.Buffer
		_, err := runNinjaTest(t, dir, fakere, "foo.o", &outLog)
		if err == nil {
			t.Fatalf("ninja err: got nil, want local fallback failure")
		}
		got := outLog.String()
		if !strings.Contains(got, "local compile failed") {
			t.Errorf("output log missing local failure:\n%s", got)
		}
		if strings.Contains(got, "note: scandeps omitted generated files") {
			t.Errorf("output log unexpectedly contains omitted-files note after local fallback failure:\n%s", got)
		}
	})

	t.Run("non_exit_error_remote_failure_omits_note", func(t *testing.T) {
		build.SetExperimentForTest("scandeps-drop-unreachable-generated")
		t.Cleanup(func() { build.SetExperimentForTest("") })
		dir := tempDir(t)
		setupFiles(t, dir, "TestBuild_Deps_UnreachableGenerated", nil)

		fakere := &reapitest.Fake{
			ExecuteFunc: func(fakere *reapitest.Fake, action *rpb.Action) (*rpb.ActionResult, error) {
				return nil, status.Error(codes.PermissionDenied, "permission denied")
			},
		}

		if _, err := runNinjaTest(t, dir, fakere, "gen/other/other.h", nil); err != nil {
			t.Fatalf("ninja err: %v", err)
		}
		var outLog bytes.Buffer
		_, err := runNinjaTest(t, dir, fakere, "foo.o", &outLog)
		if err == nil {
			t.Fatalf("ninja err: got nil, want remote permission denied error")
		}
		if got := outLog.String(); strings.Contains(got, "note: scandeps omitted generated files") {
			t.Errorf("output log unexpectedly contains omitted-files note on non-ExitError failure:\n%s", got)
		}
	})
}
