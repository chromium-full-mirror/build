// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package e2etests

import (
	"context"
	"flag"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/o11y/sisolog"
	"go.chromium.org/build/siso/subcmd/checkstuck"
	"go.chromium.org/build/siso/subcmd/ninja"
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
	m.Run()
}

// TestBuild_HotPathDebugLogDemotion verifies that high-volume hot-path traces
// are suppressed in siso.INFO at default Info level and restored when
// -log_level=debug is enabled.
func TestBuild_HotPathDebugLogDemotion(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	requirePython3(t)
	logFlags := flag.NewFlagSet("sisolog-test", flag.ContinueOnError)
	sisolog.RegisterFlags(logFlags)
	origLogToStderr := sisolog.LogToStderr()
	origLevel := logFlags.Lookup("log_level").Value.String()
	origV := logFlags.Lookup("v").Value.String()
	t.Cleanup(func() {
		sisolog.SetLogToStderr(origLogToStderr)
		if origV != "0" {
			_ = logFlags.Set("v", origV)
		} else {
			_ = logFlags.Set("log_level", origLevel)
		}
	})
	sisolog.SetLogToStderr(false)

	runAndReadInfoLog := func(t *testing.T, level string) string {
		t.Helper()
		if err := logFlags.Set("log_level", level); err != nil {
			t.Fatalf("set log_level=%s: %v", level, err)
		}
		dir := t.TempDir()
		writeFile := func(rel, content string) {
			t.Helper()
			p := filepath.Join(dir, rel)
			if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
				t.Fatalf("MkdirAll(%s): %v", p, err)
			}
			if err := os.WriteFile(p, []byte(content), 0644); err != nil {
				t.Fatalf("WriteFile(%s): %v", p, err)
			}
		}
		writeFile("touch.py", "import pathlib, sys\npathlib.Path(sys.argv[1]).write_text('ok\\n')\n")
		writeFile("build/config/siso/main.star", `load("@builtin//struct.star", "module")
def init(ctx):
    return module("config", step_config="{}", filegroups={}, handlers={})
`)
		writeFile("out/siso/build.ninja", `rule touch
  command = python3 ../../touch.py ${out}
  description = touch ${out}

build first: touch
`)

		t.Chdir(dir)
		cmd := ninja.Command{}
		fs := flag.NewFlagSet("ninja", flag.ContinueOnError)
		cmd.SetFlags(fs)
		cmd.Flags = fs
		if err := fs.Parse([]string{"-C", "out/siso", "--offline", "first"}); err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if _, err := cmd.Run(t.Context()); err != nil {
			t.Fatalf("cmd.Run(%s): %v", level, err)
		}
		infoName := "siso.INFO"
		if runtime.GOOS == "windows" {
			infoName = "siso.exe.INFO"
		}
		return readFile(t, filepath.Join(dir, "out/siso", infoName))
	}

	demoted := []string{
		"stat new entry",
		"need rebuild: output doesn't exist",
	}

	// Default Info level keeps build/step lifecycle logs while omitting demoted traces.
	infoLog := runAndReadInfoLog(t, "info")
	for _, want := range []string{"touch first", "done err=<nil>"} {
		if !strings.Contains(infoLog, want) {
			t.Errorf("info siso.INFO missing %q:\n%s", want, infoLog)
		}
	}
	for _, quiet := range demoted {
		if strings.Contains(infoLog, quiet) {
			t.Errorf("info siso.INFO unexpectedly contained demoted hot-path log %q", quiet)
		}
	}

	// Enabling -log_level=debug restores demoted hot-path traces cleanly.
	debugLog := runAndReadInfoLog(t, "debug")
	for _, want := range demoted {
		if !strings.Contains(debugLog, want) {
			t.Errorf("debug siso.INFO missing %q:\n%s", want, debugLog)
		}
	}
}
