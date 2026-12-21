// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package e2etests

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

// subProcessTimeoutHelperEnv enables TestRunInSubProcess_TimeoutHelper when
// launched as a child process by TestRunInSubProcess_TimeoutCapturesChildOutput.
const subProcessTimeoutHelperEnv = "SISO_TEST_SUBPROCESS_TIMEOUT_HELPER"

// TestSubProcessTimeouts verifies that child timeout, hard-kill timeout, and
// pipe WaitDelay always fit strictly inside the parent test's remaining budget.
func TestSubProcessTimeouts(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		rem  time.Duration
	}{
		{name: "ten_minutes", rem: 10 * time.Minute},
		{name: "nine_minutes_forty_two_seconds", rem: 9*time.Minute + 42*time.Second},
		{name: "ninety_seconds", rem: 90 * time.Second},
		{name: "thirty_seconds", rem: 30 * time.Second},
		{name: "six_seconds", rem: 6 * time.Second},
		{name: "three_seconds", rem: 3 * time.Second},
		{name: "two_milliseconds", rem: 2 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			childTimeout, killTimeout, waitDelay := subProcessTimeouts(tc.rem)
			if childTimeout <= 0 {
				t.Errorf("childTimeout = %s; want > 0", childTimeout)
			}
			if childTimeout > killTimeout {
				t.Errorf("childTimeout (%s) > killTimeout (%s)", childTimeout, killTimeout)
			}
			if waitDelay <= 0 {
				t.Errorf("waitDelay = %s; want > 0", waitDelay)
			}
			if tc.rem >= 30*time.Millisecond && killTimeout+waitDelay >= tc.rem {
				t.Errorf("killTimeout (%s) + waitDelay (%s) >= rem (%s)", killTimeout, waitDelay, tc.rem)
			}
			if tc.rem >= 90*time.Second {
				wantChild := tc.rem - 30*time.Second
				if childTimeout != wantChild {
					t.Errorf("childTimeout = %s; want %s", childTimeout, wantChild)
				}
			}
		})
	}
}

// TestBuildSubProcessArgs checks that parent -test.timeout flags are replaced
// with the computed child timeout while other safe flags are preserved.
func TestBuildSubProcessArgs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		parentArgs   []string
		childTimeout time.Duration
		want         []string
		wantDirs     []string
	}{
		{
			name:         "replaces_equals_timeout",
			parentArgs:   []string{"-test.v=test2json", "-test.timeout=10m0s", "-test.count=5", "-test.short"},
			childTimeout: 9*time.Minute + 12*time.Second,
			want: []string{
				"-test.run=^TestExample$",
				"-siso-test-serial",
				"-test.timeout=9m12s",
				"-test.v=test2json",
				"-test.short",
			},
		},
		{
			name:         "replaces_space_separated_timeout",
			parentArgs:   []string{"-test.timeout", "10m0s", "-test.failfast=true", "-v=1"},
			childTimeout: 30 * time.Second,
			want: []string{
				"-test.run=^TestExample$",
				"-siso-test-serial",
				"-test.timeout=30s",
				"-test.failfast=true",
				"-v=1",
			},
		},
		{
			name:         "replaces_double_dash_timeout",
			parentArgs:   []string{"--test.timeout=10m0s", "--test.timeout", "5m0s", "--test.v", "--test.count=3"},
			childTimeout: 45 * time.Second,
			want: []string{
				"-test.run=^TestExample$",
				"-siso-test-serial",
				"-test.timeout=45s",
				"-test.v",
			},
		},
		{
			name:         "omits_timeout_when_unlimited",
			parentArgs:   []string{"-test.timeout=0", "-test.v"},
			childTimeout: 0,
			want: []string{
				"-test.run=^TestExample$",
				"-siso-test-serial",
				"-test.v",
			},
		},
		{
			name:         "rewrites_profile_and_outputdir_flags",
			parentArgs:   []string{"-test.cpuprofile=cpu.out", "-test.outputdir", "/tmp/out"},
			childTimeout: time.Minute,
			want: []string{
				"-test.run=^TestExample$",
				"-siso-test-serial",
				"-test.timeout=1m0s",
				"-test.cpuprofile=cpu.out.TestExample",
				"-test.outputdir=/tmp/out.TestExample",
			},
			wantDirs: []string{"/tmp/out.TestExample"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var madeDirs []string
			mkdir := func(p string, _ fs.FileMode) error {
				madeDirs = append(madeDirs, p)
				return nil
			}
			got, err := buildSubProcessArgs("TestExample", tc.parentArgs, tc.childTimeout, mkdir)
			if err != nil {
				t.Fatalf("buildSubProcessArgs() error = %v", err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("buildSubProcessArgs() = %q; want %q", got, tc.want)
			}
			if !slices.Equal(madeDirs, tc.wantDirs) {
				t.Errorf("mkdirAll calls = %q; want %q", madeDirs, tc.wantDirs)
			}
		})
	}
}

// TestRunInSubProcess_TimeoutHelper is a child-timeout fixture invoked only by
// TestRunInSubProcess_TimeoutCapturesChildOutput.
func TestRunInSubProcess_TimeoutHelper(t *testing.T) {
	if os.Getenv(subProcessTimeoutHelperEnv) != "1" {
		t.Skip("helper test invoked only by TestRunInSubProcess_TimeoutCapturesChildOutput")
	}
	if !runInSubProcess(t) {
		return
	}
	fmt.Println("child marker before hang")
	select {}
}

// TestRunInSubProcess_TimeoutCapturesChildOutput verifies that when a child
// subprocess hangs, its shorter -test.timeout fires before the parent deadline
// so the parent logs the child's output and goroutine dump and exits cleanly.
func TestRunInSubProcess_TimeoutCapturesChildOutput(t *testing.T) {
	t.Parallel()

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	// Launch an outer test process with a 12s timeout so runInSubProcess gives
	// the inner child an ~8s timeout (leaving ~2.67s before the hard kill for
	// child startup, goroutine dump, and exit under heavy CI load).
	cmd := exec.CommandContext(
		t.Context(),
		exe,
		"-test.v",
		"-test.run=^TestRunInSubProcess_TimeoutHelper$",
		"-test.timeout=12s",
	)
	cmd.Env = append(os.Environ(), subProcessTimeoutHelperEnv+"=1")
	outBytes, err := cmd.CombinedOutput()
	out := string(outBytes)
	if err == nil {
		t.Fatalf("expected helper test to fail on child timeout, got nil error\noutput:\n%s", out)
	}

	// Verify the parent caught the child timeout rather than panicking itself,
	// and preserved both the child's partial output and its goroutine dump.
	for _, want := range []string{
		"child marker before hang",
		"panic: test timed out after",
		"goroutine ",
		".TestRunInSubProcess_TimeoutHelper(",
		"subprocess test failed:",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q\nfull output:\n%s", want, out)
		}
	}
}
