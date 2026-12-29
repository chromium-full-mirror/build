// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package e2etests

import (
	"context"
	"flag"
	"os"
	"testing"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/o11y/sisolog"
	"go.chromium.org/build/siso/subcmd/checkstuck"
	"go.chromium.org/build/siso/subcmd/spawnhelper"
)

// TestMain lets the test binary act as the spawn helper, landlock helper, or
// check-stuck observer when re-exec'd (tests that drive ninja.Command.Run start
// one; landlock executor runs `siso landlock <config>`; exit-observer runs
// `siso check-stuck ...`): under `go test`, os.Executable() is this test binary.
// Without the dispatch, the re-exec would run the whole test suite recursively (fork bomb).
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "check-stuck":
			c := checkstuck.Cmd()
			fs := flag.NewFlagSet("check-stuck", flag.ExitOnError)
			c.SetFlags(fs)
			_ = fs.Parse(os.Args[2:]) // ExitOnError: exits on parse failure
			os.Exit(int(c.Execute(context.Background(), fs)))
		case "spawn-helper":
			c := spawnhelper.Cmd()
			fs := flag.NewFlagSet("spawn-helper", flag.ExitOnError)
			c.SetFlags(fs)
			_ = fs.Parse(os.Args[2:]) // ExitOnError: exits on parse failure
			os.Exit(int(c.Execute(context.Background(), fs)))
		case "landlock":
			c := build.LandlockCmd()
			fs := flag.NewFlagSet("landlock", flag.ExitOnError)
			c.SetFlags(fs)
			_ = fs.Parse(os.Args[2:]) // ExitOnError: exits on parse failure
			os.Exit(int(c.Execute(context.Background(), fs)))
		}
	}
	flag.Parse()
	sisolog.SyncGlogFlags()
	m.Run()
}
