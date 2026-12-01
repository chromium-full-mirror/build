// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build windows

package procwatch

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testHelperEnv = "PROCWATCH_TEST_HELPER"

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "check-stuck" {
		runCheckStuckHelper(os.Args[2:])
		return
	}
	if mode := os.Getenv(testHelperEnv); mode != "" {
		runProcessHelper(mode)
		return
	}
	os.Exit(m.Run())
}

func runCheckStuckHelper(args []string) {
	fs := flag.NewFlagSet("check-stuck", flag.ExitOnError)
	var opts Options
	fs.IntVar(&opts.PID, "pid", 0, "")
	fs.Uint64Var(&opts.Handle, "handle", 0, "")
	fs.DurationVar(&opts.Delay, "delay", 0, "")
	fs.BoolVar(&opts.Kill, "kill", false, "")
	fs.IntVar(&opts.ExitCode, "exit_code", DefaultExitCode, "")
	fs.StringVar(&opts.DumpPath, "dump", "", "")
	_ = fs.Parse(args)
	opts.Stderr = os.Stderr
	res, err := Run(context.Background(), opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "helper check-stuck error: %v\n", err)
		os.Exit(1)
	}
	if res.DumpTimedOut {
		HardExit(0)
	}
	os.Exit(0)
}

func runProcessHelper(mode string) {
	switch mode {
	case "sleep":
		dur, _ := time.ParseDuration(os.Getenv("PROCWATCH_TEST_SLEEP"))
		if dur <= 0 {
			dur = 30 * time.Second
		}
		fmt.Printf("READY %d\n", os.Getpid())
		time.Sleep(dur)
		os.Exit(0)
	case "exit_observer_ok":
		if err := StartExitObserver(context.Background(), ExitObserverOptions{
			Delay:  5 * time.Second,
			LogDir: os.Getenv("PROCWATCH_TEST_LOGDIR"),
		}); err != nil {
			fmt.Fprintf(os.Stderr, "StartExitObserver: %v\n", err)
			os.Exit(2)
		}
		os.Exit(0)
	case "exit_observer_hang":
		if err := StartExitObserver(context.Background(), ExitObserverOptions{
			Delay:  150 * time.Millisecond,
			LogDir: os.Getenv("PROCWATCH_TEST_LOGDIR"),
		}); err != nil {
			fmt.Fprintf(os.Stderr, "StartExitObserver: %v\n", err)
			os.Exit(2)
		}
		time.Sleep(30 * time.Second)
		os.Exit(0)
	default:
		os.Exit(2)
	}
}

func startHelperProcess(t *testing.T, mode string, extraEnv ...string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), append([]string{testHelperEnv + "=" + mode}, extraEnv...)...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start helper %s: %v", mode, err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState != nil {
			return
		}
		if cmd.Process != nil {
			if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Errorf("Kill helper: %v", err)
			}
		}
		if err := cmd.Wait(); err != nil {
			if _, ok := errors.AsType[*exec.ExitError](err); !ok {
				t.Errorf("Wait helper: %v", err)
			}
		}
	})
	if _, err := bufio.NewReader(stdout).ReadString('\n'); err != nil {
		t.Fatalf("read READY from helper %s: %v", mode, err)
	}
	return cmd
}

func assertValidMinidump(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	if !bytes.HasPrefix(data, []byte("MDMP")) {
		t.Errorf("minidump %s missing MDMP header (len=%d)", path, len(data))
	}
}

func TestRun_ExitsBeforeDelay(t *testing.T) {
	cmd := startHelperProcess(t, "sleep", "PROCWATCH_TEST_SLEEP=80ms")
	dumpPath := filepath.Join(t.TempDir(), "hang.dmp")
	var stderr bytes.Buffer

	start := time.Now()
	res, err := Run(t.Context(), Options{
		PID:      cmd.Process.Pid,
		Delay:    10 * time.Second,
		Kill:     true,
		DumpPath: dumpPath,
		Stderr:   &stderr,
	})
	elapsed := time.Since(start)
	if waitErr := cmd.Wait(); waitErr != nil {
		t.Errorf("helper cmd.Wait() = %v, want nil", waitErr)
	}

	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.ExitedBeforeDelay {
		t.Errorf("ExitedBeforeDelay = false, want true")
	}
	if elapsed > 3*time.Second {
		t.Errorf("Run took %s; expected prompt return once target exited", elapsed)
	}
	if stderr.Len() != 0 {
		t.Errorf("unexpected stderr output: %q", stderr.String())
	}
	if _, err := os.Stat(dumpPath); !os.IsNotExist(err) {
		t.Errorf("dump file %s should not exist when target exited before delay", dumpPath)
	}
}

func TestRun_DumpWithoutKill(t *testing.T) {
	cmd := startHelperProcess(t, "sleep", "PROCWATCH_TEST_SLEEP=30s")
	dumpPath := filepath.Join(t.TempDir(), "stuck.dmp")
	var stderr bytes.Buffer

	res, err := Run(t.Context(), Options{
		PID:      cmd.Process.Pid,
		Delay:    50 * time.Millisecond,
		Kill:     false,
		DumpPath: dumpPath,
		Stderr:   &stderr,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ExitedBeforeDelay || res.Killed {
		t.Errorf("got ExitedBeforeDelay=%t Killed=%t, want false, false", res.ExitedBeforeDelay, res.Killed)
	}
	if res.DumpError != "" {
		t.Fatalf("DumpError = %q", res.DumpError)
	}
	assertValidMinidump(t, dumpPath)
	if !strings.Contains(stderr.String(), fmt.Sprintf("pid=%d", cmd.Process.Pid)) {
		t.Errorf("stderr missing pid=%d:\n%s", cmd.Process.Pid, stderr.String())
	}

	// Verify process is still alive because Kill=false.
	check, err := Run(t.Context(), Options{
		PID:    cmd.Process.Pid,
		Delay:  0,
		Stderr: &bytes.Buffer{},
	})
	if err != nil || check.ExitedBeforeDelay {
		t.Errorf("target should still be alive when Kill=false (err=%v, exited=%v)", err, check != nil && check.ExitedBeforeDelay)
	}
}

func TestRun_DumpAndKill(t *testing.T) {
	cmd := startHelperProcess(t, "sleep", "PROCWATCH_TEST_SLEEP=30s")
	dumpPath := filepath.Join(t.TempDir(), "killed.dmp")
	var stderr bytes.Buffer

	res, err := Run(t.Context(), Options{
		PID:      cmd.Process.Pid,
		Delay:    50 * time.Millisecond,
		Kill:     true,
		ExitCode: DefaultExitCode,
		DumpPath: dumpPath,
		Stderr:   &stderr,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Killed || res.KillError != "" {
		t.Errorf("got Killed=%t KillError=%q, want true, empty", res.Killed, res.KillError)
	}
	assertValidMinidump(t, dumpPath)

	err = cmd.Wait()
	if exitErr, ok := errors.AsType[*exec.ExitError](err); !ok || exitErr.ExitCode() != DefaultExitCode {
		t.Errorf("cmd.Wait() err = %v; want exit code %d", err, DefaultExitCode)
	}
}

func TestStartExitObserver_NormalExit(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	logDir := t.TempDir()
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(),
		testHelperEnv+"=exit_observer_ok",
		"PROCWATCH_TEST_LOGDIR="+logDir,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	start := time.Now()
	if err := cmd.Run(); err != nil {
		t.Fatalf("helper failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("normal exit with observer took %s; expected fast exit", elapsed)
	}
	if stderr.Len() != 0 {
		t.Errorf("unexpected stderr on normal exit: %q", stderr.String())
	}
	if _, err := os.Stat(filepath.Join(logDir, ExitHangDumpFilename)); !os.IsNotExist(err) {
		t.Errorf("unexpected hang dump created on normal exit")
	}
}

func TestStartExitObserver_HungExitKilledAndDumped(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	logDir := t.TempDir()
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(),
		testHelperEnv+"=exit_observer_hang",
		"PROCWATCH_TEST_LOGDIR="+logDir,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	start := time.Now()
	err = cmd.Run()
	elapsed := time.Since(start)
	if exitErr, ok := errors.AsType[*exec.ExitError](err); !ok || exitErr.ExitCode() != DefaultExitCode {
		t.Fatalf("hung helper err = %v; want exit code %d\nstderr:\n%s", err, DefaultExitCode, stderr.String())
	}
	if elapsed > 10*time.Second {
		t.Fatalf("hung helper took %s to be killed; expected ~150ms", elapsed)
	}
	assertValidMinidump(t, filepath.Join(logDir, ExitHangDumpFilename))
	if !strings.Contains(stderr.String(), "terminating stuck process") {
		t.Errorf("stderr missing termination note:\n%s", stderr.String())
	}
}
