// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninja

import (
	"flag"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"

	"go.chromium.org/build/siso/build"
)

// enableOfflineMode replaces the reapi options, but must keep the digest
// function: offline builds still hash and interpret .siso_fs_state under
// -reapi_digest_function, or a non-sha256 build's state would be discarded
// and re-hashed as sha256.
func TestEnableOfflineModeKeepsDigestFunction(t *testing.T) {
	c := &Command{}
	flagSet := flag.NewFlagSet("ninja", flag.ContinueOnError)
	c.SetFlags(flagSet)
	if err := flagSet.Parse([]string{"-reapi_digest_function", "blake3", "-offline"}); err != nil {
		t.Fatalf("flag parse %v; want nil err", err)
	}
	c.enableOfflineMode(t.Context())
	if got, want := c.reopt.DigestFunction, "blake3"; got != want {
		t.Errorf("after enableOfflineMode, reopt.DigestFunction = %q, want %q", got, want)
	}
}

func TestParseFlagsFully(t *testing.T) {
	for _, tc := range []struct {
		name      string
		args      []string
		want      []string
		wantDebug debugMode
	}{
		{
			name: "simple",
			args: []string{"-C", "out/siso"},
			want: nil,
		},
		{
			name: "target",
			args: []string{"-C", "out/siso", "-project", "rbe-chrome-untrusted", "chrome"},
			want: []string{"chrome"},
		},
		{
			name: "after-flag",
			args: []string{"-C", "out/siso", "-project", "rbe-chrome-untrusted", "chrome", "-d", "explain"},
			want: []string{"chrome"},
			wantDebug: debugMode{
				Explain: true,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Command{}
			flagSet := flag.NewFlagSet("ninja", flag.ContinueOnError)
			c.SetFlags(flagSet)
			err := flagSet.Parse(tc.args)
			if err != nil {
				t.Fatalf("flag parse %v; want nil err", err)
			}
			err = parseFlagsFully(flagSet)
			if err != nil {
				t.Fatalf("flag parse fully %v; want nil err", err)
			}
			if diff := cmp.Diff(tc.want, flagSet.Args()); diff != "" {
				t.Errorf("args diff -want +got:\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantDebug, c.debugMode); diff != "" {
				t.Errorf("debugMode diff -want +got:\n%s", diff)
			}
		})
	}
}
func TestMissingDepsFlag(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		wantMode string
		wantErr  bool
	}{
		{
			name:     "default",
			args:     []string{"-C", "out/siso"},
			wantMode: "ignore",
		},
		{
			name:     "single_dash_warn",
			args:     []string{"-C", "out/siso", "-missing_deps=warn"},
			wantMode: "warn",
		},
		{
			name:     "double_dash_error",
			args:     []string{"-C", "out/siso", "--missing_deps=error"},
			wantMode: "error",
		},
		{
			name:     "ignore",
			args:     []string{"-C", "out/siso", "-missing_deps=ignore"},
			wantMode: "ignore",
		},
		{
			name:     "fatal",
			args:     []string{"-C", "out/siso", "-missing_deps=fatal"},
			wantMode: "fatal",
		},
		{
			name:    "empty",
			args:    []string{"-C", "out/siso", "-missing_deps="},
			wantErr: true,
		},
		{
			name:    "invalid",
			args:    []string{"-C", "out/siso", "-missing_deps=invalid"},
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Command{}
			flagSet := flag.NewFlagSet("ninja", flag.ContinueOnError)
			c.SetFlags(flagSet)
			err := flagSet.Parse(tc.args)
			if err != nil {
				t.Fatalf("flag parse: %v", err)
			}
			err = c.resolveFlags()
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Fatalf("c.resolveFlags() = %v; gotErr %t, wantErr %t", err, gotErr, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if c.missingDeps != tc.wantMode {
				t.Errorf("c.missingDeps = %q, want %q", c.missingDeps, tc.wantMode)
			}
		})
	}
}
func TestCleandeadFlag(t *testing.T) {
	for _, tc := range []struct {
		name          string
		args          []string
		wantCleandead bool
		wantSubtool   string
	}{
		{
			name:          "default",
			args:          []string{"-C", "out/siso"},
			wantCleandead: false,
			wantSubtool:   "",
		},
		{
			name:          "cleandead_flag",
			args:          []string{"-C", "out/siso", "-cleandead"},
			wantCleandead: true,
			wantSubtool:   "",
		},
		{
			name:          "subtool_cleandead",
			args:          []string{"-C", "out/siso", "-t", "cleandead"},
			wantCleandead: true,
			wantSubtool:   "cleandead",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Command{}
			flagSet := flag.NewFlagSet("ninja", flag.ContinueOnError)
			c.SetFlags(flagSet)
			if err := flagSet.Parse(tc.args); err != nil {
				t.Fatalf("flag parse: %v", err)
			}
			if err := c.resolveFlags(); err != nil {
				t.Fatalf("resolveFlags: %v", err)
			}
			if c.cleandead != tc.wantCleandead {
				t.Errorf("c.cleandead = %t, want %t", c.cleandead, tc.wantCleandead)
			}
			if c.subtool != tc.wantSubtool {
				t.Errorf("c.subtool = %q, want %q", c.subtool, tc.wantSubtool)
			}
		})
	}
}
func TestSetupOutputLocal_CleandeadPreservesNonLocal(t *testing.T) {
	ctx := t.Context()
	c := &Command{}
	flagSet := flag.NewFlagSet("ninja", flag.ContinueOnError)
	c.SetFlags(flagSet)
	if err := flagSet.Parse([]string{"-C", "out/siso", "-t", "cleandead"}); err != nil {
		t.Fatalf("flag parse: %v", err)
	}
	if err := c.resolveFlags(); err != nil {
		t.Fatalf("resolveFlags: %v", err)
	}
	if err := c.setupOutputLocal(ctx); err != nil {
		t.Fatalf("setupOutputLocal: %v", err)
	}
	if c.outputLocal(ctx, "clang_x64/obj/third_party/libwebp/cwebp/cwebp.o", false) || c.outputLocal(ctx, "clang_x64/obj/third_party/libwebp/gendir", true) {
		t.Errorf("c.outputLocal for cleandead returned true; want false so remote-only entries in .siso_fs_state are preserved")
	}
}

func TestResolveWeightsFlag(t *testing.T) {
	wsRoot := t.TempDir()
	absWeights := filepath.Join(wsRoot, "custom", "weights.json.gz")
	buildPath := build.NewPath(wsRoot, "out/Default")

	for _, tc := range []struct {
		name        string
		weightsFile string
		startDir    string
		buildPath   *build.Path
		want        string
	}{
		{
			name:        "empty",
			weightsFile: "",
			startDir:    filepath.Join(wsRoot, "out", "Default"),
			buildPath:   buildPath,
			want:        "",
		},
		{
			name:        "workspace_relative_from_outdir",
			weightsFile: "build/config/siso/weights_linux.json.gz",
			startDir:    filepath.Join(wsRoot, "out", "Default"),
			buildPath:   buildPath,
			want:        filepath.Join(wsRoot, "build", "config", "siso", "weights_linux.json.gz"),
		},
		{
			name:        "parent_relative_from_workspace",
			weightsFile: "../../../siso_weights/weights_linux.json.gz",
			startDir:    filepath.Join(wsRoot, "out", "Default"),
			buildPath:   buildPath,
			want:        filepath.Join(wsRoot, "..", "..", "..", "siso_weights", "weights_linux.json.gz"),
		},
		{
			name:        "absolute_path",
			weightsFile: absWeights,
			startDir:    filepath.Join(wsRoot, "out", "Default"),
			buildPath:   buildPath,
			want:        absWeights,
		},
		{
			name:        "nil_build_path",
			weightsFile: "weights.json.gz",
			startDir:    wsRoot,
			buildPath:   nil,
			want:        "weights.json.gz",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Command{
				weightsFile: tc.weightsFile,
				startDir:    tc.startDir,
			}
			if got := c.resolveWeightsFlag(tc.buildPath); got != tc.want {
				t.Errorf("resolveWeightsFlag() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDirSpecCacheBytesFlagDeprecatedNoOp(t *testing.T) {
	for _, args := range [][]string{
		{"-C", "out/siso"},
		{"-C", "out/siso", "-dirspec_cache_bytes=67108864"},
		{"-C", "out/siso", "-dirspec_cache_bytes=-1"},
	} {
		c := &Command{}
		flagSet := flag.NewFlagSet("ninja", flag.ContinueOnError)
		c.SetFlags(flagSet)
		if err := flagSet.Parse(args); err != nil {
			t.Fatalf("flag parse %q: %v", args, err)
		}
	}
}

// TestComputeLimits_RemoteJobs verifies that explicit --remote_jobs raises Step
// to at least Remote unless SISO_LIMITS=step was explicitly configured.
func TestComputeLimits_RemoteJobs(t *testing.T) {
	ctx := t.Context()
	orig := build.DefaultLimits(ctx)
	t.Cleanup(func() { build.SetDefaultForTest(orig) })

	for _, tc := range []struct {
		name       string
		base       build.Limits
		remoteJobs int
		wantStep   int
		wantRemote int
	}{
		{
			name:       "raises_step_above_default_cap",
			base:       build.Limits{Step: 2048, Remote: 640},
			remoteJobs: 12000,
			wantStep:   12000,
			wantRemote: 12000,
		},
		{
			name:       "keeps_step_when_remote_jobs_lower",
			base:       build.Limits{Step: 8192, Remote: 10240},
			remoteJobs: 512,
			wantStep:   8192,
			wantRemote: 512,
		},
		{
			name:       "respects_explicit_step",
			base:       build.Limits{Step: 4000, StepExplicit: true, Remote: 640},
			remoteJobs: 12000,
			wantStep:   4000,
			wantRemote: 12000,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			build.SetDefaultForTest(tc.base)
			c := &Command{remoteJobs: tc.remoteJobs, fastLocal: true}
			got := c.computeLimits(ctx)
			if got.Step != tc.wantStep {
				t.Errorf("Step = %d; want %d", got.Step, tc.wantStep)
			}
			if got.Remote != tc.wantRemote || got.REWrap != tc.wantRemote {
				t.Errorf("Remote=%d, REWrap=%d; want %d", got.Remote, got.REWrap, tc.wantRemote)
			}
		})
	}
}
