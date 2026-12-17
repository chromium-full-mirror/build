// Copyright 2024 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package e2etests

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/build/ninjabuild"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/reapi/reapitest"
)

func TestBuild_MissingDepsFatalNoFallback(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	ctx := t.Context()
	dir := tempDir(t)

	runNinjaTest := func(t *testing.T, target string, w io.Writer) (build.Stats, error) {
		t.Helper()
		build.SetExperimentForTest("no-fallback")
		defer func() {
			build.SetExperimentForTest("")
		}()
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfs.Option{
			StateFile: ".siso_fs_state",
		})
		defer cleanup()
		opt.OutputLogWriter = w
		opt.MissingDeps = build.MissingDepsFatal
		return ninjabuild.Run(ctx, graph, opt, []string{target}, ninjabuild.RunNinjaOpts{})
	}

	setupFiles(t, dir, "TestBuild_CheckDeps", nil)
	var sisoOutput bytes.Buffer
	t.Logf("-- first build bar.h")
	stats, err := runNinjaTest(t, "bar.h", &sisoOutput)
	if err != nil {
		t.Fatalf("ninja err: %v", err)
	}
	if stats.Done != stats.Total || stats.Total != 1 {
		t.Errorf("done=%d total=%d; want done=total=1", stats.Done, stats.Total)
	}

	t.Logf("-- second build all with -missing_deps=fatal and no-fallback")
	sisoOutput.Reset()
	_, err = runNinjaTest(t, "all", &sisoOutput)
	if err == nil {
		t.Fatalf("ninja err: got nil, want error")
	}

	if _, ok := errors.AsType[build.DepsError](err); !ok {
		t.Errorf("got error %T: %v, want build.DepsError", err, err)
	}
	if _, ok := errors.AsType[build.TooManyFallbackError](err); ok {
		t.Errorf("unexpected TooManyFallbackError: %v", err)
	}
}

func TestBuild_MissingDepsMode(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}

	runTest := func(ctx context.Context, t *testing.T, mode build.MissingDepsMode) (string, error) {
		t.Helper()
		dir := tempDir(t)
		setupFiles(t, dir, "TestBuild_CheckDeps", nil)

		runNinja := func(target string, w io.Writer) error {
			opt, graph, cleanup := setupBuild(ctx, t, dir, hashfs.Option{
				StateFile: ".siso_fs_state",
			})
			defer cleanup()
			opt.OutputLogWriter = w
			opt.MissingDeps = mode
			_, err := ninjabuild.Run(ctx, graph, opt, []string{target}, ninjabuild.RunNinjaOpts{})
			return err
		}

		var sisoOutput bytes.Buffer
		err := runNinja("bar.h", &sisoOutput)
		if err != nil {
			t.Fatalf("first build bar.h failed: %v", err)
		}
		sisoOutput.Reset()
		err = runNinja("all", &sisoOutput)
		return sisoOutput.String(), err
	}

	badDepWarnMsg := `missing deps warn: deps inputs have no dependencies from "./obj/foo.o" to ["bar.h"]`
	badDepErrorMsg := `missing deps error: deps inputs have no dependencies from "./obj/foo.o" to ["bar.h"]`

	for _, tc := range []struct {
		name       string
		mode       build.MissingDepsMode
		checkErr   func(t *testing.T, err error)
		wantOutput string
		wantNoWarn bool
	}{
		{
			name: "ignore",
			mode: build.MissingDepsIgnore,
			checkErr: func(t *testing.T, err error) {
				t.Helper()
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			},
			wantNoWarn: true,
		},
		{
			name: "warn",
			mode: build.MissingDepsWarn,
			checkErr: func(t *testing.T, err error) {
				t.Helper()
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			},
			wantOutput: badDepWarnMsg,
		},
		{
			name: "error",
			mode: build.MissingDepsError,
			checkErr: func(t *testing.T, err error) {
				t.Helper()
				if !errors.Is(err, build.ErrMissingDepsViolation) {
					t.Errorf("got error %v, want errors.Is %v", err, build.ErrMissingDepsViolation)
				}
			},
			wantOutput: badDepErrorMsg,
		},
		{
			name: "fatal",
			mode: build.MissingDepsFatal,
			checkErr: func(t *testing.T, err error) {
				t.Helper()
				if _, ok := errors.AsType[build.DepsError](err); !ok {
					t.Errorf("got error %T: %v, want build.DepsError", err, err)
				}
				if !errors.Is(err, build.ErrMissingDepsViolation) {
					t.Errorf("got error %v, want errors.Is %v", err, build.ErrMissingDepsViolation)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runTest(t.Context(), t, tc.mode)
			tc.checkErr(t, err)
			if tc.wantNoWarn && strings.Contains(out, badDepWarnMsg) {
				t.Errorf("output contains bad dep warning, want none:\n%s", out)
			}
			if tc.wantOutput != "" && !strings.Contains(out, tc.wantOutput) {
				t.Errorf("output does not contain %q in mode %s:\n%s", tc.wantOutput, tc.name, out)
			}
		})
	}
}

func TestBuild_CheckDeps_CachedMissingDepRejected(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	ctx := t.Context()
	dir := tempDir(t)
	setupFiles(t, dir, "TestBuild_TwoPhaseCaching_RestatContent", nil)
	// Remove restat / restat_content so this represents a normal compile step.
	modifyFile(t, filepath.Join(dir, "out/siso"), "build.ninja", func(b []byte) []byte {
		return bytes.ReplaceAll(b, []byte("   restat = 1\n"), nil)
	})
	modifyFile(t, filepath.Join(dir, "build/config/siso"), "main.star", func(b []byte) []byte {
		return bytes.ReplaceAll(b, []byte(`"restat_content": True,`), nil)
	})

	content := []byte("output of foo.o\n")
	depContent := []byte("foo.o: ../../base/foo.cc ../../base/foo.h ../../base/bogus_missing.h\n")
	execCalls := 0
	fakere := &reapitest.Fake{
		ExecuteFunc: func(fakere *reapitest.Fake, action *rpb.Action) (*rpb.ActionResult, error) {
			execCalls++
			dg, err := fakere.Put(ctx, content)
			if err != nil {
				return nil, err
			}
			depDg, err := fakere.Put(ctx, depContent)
			if err != nil {
				return nil, err
			}
			return &rpb.ActionResult{
				ExitCode: 0,
				OutputFiles: []*rpb.OutputFile{
					{Path: "foo.o", Digest: dg},
					{Path: "foo.o.d", Digest: depDg},
				},
			}, nil
		},
	}
	var ds build.DataSource
	defer func() { _ = ds.Close(ctx) }()
	ds.Client = reapitest.New(ctx, t, fakere)
	ds.Cache = ds.Client.CacheStore()

	runNinja := func() (build.Stats, error) {
		hashfsOpts := hashfs.Option{
			StateFile:   ".siso_fs_state",
			OutputLocal: func(context.Context, string, bool) bool { return true },
			DataSource:  ds,
		}
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfsOpts)
		defer cleanup()
		bcache, err := build.NewCache(ctx, build.CacheOptions{
			Store:      ds.Cache,
			EnableRead: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		opt.Cache = bcache
		opt.RECacheEnableRead = true
		opt.REAPIClient = ds.Client
		opt.REExecEnable = true
		opt.Limits.StartLocal = 0
		opt.Limits.FastLocal = 0
		return ninjabuild.Run(ctx, graph, opt, []string{"all"}, ninjabuild.RunNinjaOpts{})
	}

	// Build 1: remote execution exits 0 and caches the result before Siso
	// runs checkDeps, which must fail with DepsError.
	if _, err := runNinja(); err == nil {
		t.Fatal("build 1: got nil, want DepsError")
	} else if _, ok := errors.AsType[build.DepsError](err); !ok {
		t.Fatalf("build 1: got %T: %v, want build.DepsError", err, err)
	}
	if execCalls != 1 {
		t.Fatalf("build 1: execCalls=%d; want 1", execCalls)
	}

	// Build 2: hits the cached ActionResult in execRemoteCache. It must
	// still reject the missing dep rather than recording it into .siso_deps
	// and triggering a persistent rebuild loop.
	st2, err2 := runNinja()
	if _, ok := errors.AsType[build.DepsError](err2); !ok {
		t.Fatalf("build 2: got %T: %v (stats=%+v), want build.DepsError", err2, err2, st2)
	}
	if !strings.Contains(err2.Error(), "bogus_missing.h") {
		t.Errorf("build 2: err=%v; want mention of bogus_missing.h", err2)
	}
	if execCalls != 1 {
		t.Errorf("build 2: execCalls=%d; want 1 (served from action cache)", execCalls)
	}
	if _, err := os.Stat(filepath.Join(dir, "out/siso/bar.out")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("build 2: stat(bar.out) = %v; want %v", err, fs.ErrNotExist)
	}
}
