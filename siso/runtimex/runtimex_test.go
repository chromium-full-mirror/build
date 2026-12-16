// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package runtimex

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

func TestGOMAXPROCSCapped(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") == "1" {
		fmt.Printf("%d %d", runtime.GOMAXPROCS(0), NumCPU())
		os.Exit(0)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := func(t *testing.T, gomaxprocs string) (procs, cpus int) {
		t.Helper()
		cmd := exec.Command(exe, "-test.run=^TestGOMAXPROCSCapped$")
		cmd.Env = append(os.Environ(), "GOMAXPROCS="+gomaxprocs, "GO_WANT_HELPER_PROCESS=1")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("child failed: %v: %s", err, out)
		}
		got := strings.TrimSpace(string(out))
		if _, err := fmt.Sscanf(got, "%d %d", &procs, &cpus); err != nil {
			t.Fatalf("child printed %q: %v", got, err)
		}
		return procs, cpus
	}

	defaultProcs, defaultCPUs := child(t, "")

	t.Run("Default", func(t *testing.T) {
		if want := min(defaultCPUs, maxProcs); defaultProcs != want {
			t.Errorf("GOMAXPROCS = %d with NumCPU() = %d, want %d", defaultProcs, defaultCPUs, want)
		}
	})

	for _, tc := range []struct {
		name string
		env  string
		want int
	}{
		{name: "EnvBelowCap", env: "1", want: 1},
		{name: "EnvAtCap", env: fmt.Sprint(maxProcs), want: maxProcs},
		{name: "EnvAboveCap", env: fmt.Sprint(maxProcs + 1), want: maxProcs + 1},
		{name: "EnvZero", env: "0", want: min(defaultCPUs, maxProcs)},
		{name: "EnvInvalid", env: "invalid", want: min(defaultCPUs, maxProcs)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// GOMAXPROCS overrides the P cap when positive, while NumCPU still
			// reports the process's available CPUs.
			procs, cpus := child(t, tc.env)
			if procs != tc.want || cpus != defaultCPUs {
				t.Errorf("with GOMAXPROCS=%q: got (GOMAXPROCS=%d, NumCPU=%d), want (%d, %d)", tc.env, procs, cpus, tc.want, defaultCPUs)
			}
		})
	}
}
