// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// rlimitHelperEnv makes TestRaiseOpenFileLimitReachesChildren act as the
// helper process that it starts.
const rlimitHelperEnv = "KAJIYA_TEST_RLIMIT_HELPER"

// TestRaiseOpenFileLimitReachesChildren checks that a child process inherits
// the soft RLIMIT_NOFILE that raiseOpenFileLimit sets. Go restores the soft
// limit that a process started with in its children, so the test runs
// raiseOpenFileLimit in a copy of the test binary that starts with a low soft
// limit, and checks the limit of a shell that the copy starts.
func TestRaiseOpenFileLimitReachesChildren(t *testing.T) {
	// As the helper, raise the limit and report the soft limit of a child.
	if os.Getenv(rlimitHelperEnv) != "" {
		raiseOpenFileLimit()
		out, err := exec.Command("sh", "-c", "ulimit -Sn").Output()
		if err != nil {
			t.Fatalf("sh: %v", err)
		}
		fmt.Printf("nofile=%s\n", strings.TrimSpace(string(out)))
		return
	}

	// Read the hard limit, and pick a soft limit low enough that Go raises
	// it at startup.
	var lim syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
		t.Fatalf("Getrlimit: %v", err)
	}
	const low = 256
	if lim.Max <= low+1 {
		t.Skipf("hard RLIMIT_NOFILE %d leaves no room to lower the soft limit", lim.Max)
	}

	// Run the helper with the low soft limit.
	cmd := exec.Command("sh", "-c", fmt.Sprintf(`ulimit -Sn %d && exec "$0" -test.run='^TestRaiseOpenFileLimitReachesChildren$'`, low), os.Args[0])
	cmd.Env = append(os.Environ(), rlimitHelperEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("helper: %v\n%s", err, out)
	}

	// Check that the helper's child got the capped target limit.
	var got string
	for line := range strings.Lines(string(out)) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "nofile="); ok {
			got = v
		}
	}
	if want := strconv.FormatUint(min(lim.Max, maxOpenFileSoftLimit), 10); got != want {
		t.Errorf("soft RLIMIT_NOFILE of the helper's child = %q, want %q\nhelper output:\n%s", got, want, out)
	}
}

// TestTargetOpenFileSoftLimit checks that targetOpenFileSoftLimit caps huge
// hard limits at maxOpenFileSoftLimit and never lowers an already-equal soft
// limit.
func TestTargetOpenFileSoftLimit(t *testing.T) {
	for _, tc := range []struct {
		name       string
		lim        syscall.Rlimit
		wantTarget uint64
		wantSet    bool
	}{
		{
			name:       "below_cap",
			lim:        syscall.Rlimit{Cur: 65535, Max: 65536},
			wantTarget: 65536,
			wantSet:    true,
		},
		{
			name:       "huge_hard_limit_capped",
			lim:        syscall.Rlimit{Cur: 1073741815, Max: 1073741816},
			wantTarget: maxOpenFileSoftLimit,
			wantSet:    true,
		},
		{
			name:       "hard_one_above_cap",
			lim:        syscall.Rlimit{Cur: maxOpenFileSoftLimit, Max: maxOpenFileSoftLimit + 1},
			wantTarget: maxOpenFileSoftLimit,
			wantSet:    true,
		},
		{
			name:    "equal_above_cap_preserved",
			lim:     syscall.Rlimit{Cur: maxOpenFileSoftLimit * 2, Max: maxOpenFileSoftLimit * 2},
			wantSet: false,
		},
		{
			name:    "equal_below_cap_preserved",
			lim:     syscall.Rlimit{Cur: 4096, Max: 4096},
			wantSet: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotTarget, gotSet := targetOpenFileSoftLimit(tc.lim)
			if gotSet != tc.wantSet || gotTarget != tc.wantTarget {
				t.Errorf("targetOpenFileSoftLimit(%+v) = (%d, %t), want (%d, %t)",
					tc.lim, gotTarget, gotSet, tc.wantTarget, tc.wantSet)
			}
		})
	}
}
