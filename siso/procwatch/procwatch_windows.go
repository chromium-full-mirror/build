// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build windows

package procwatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

const (
	// MINIDUMP_TYPE flags (DbgHelp.h):
	//
	// Baseline stacks, thread list (including SuspendCount), and loaded modules.
	miniDumpNormal uint32 = 0x00000000
	// Recently unloaded DLLs, useful for diagnosing DLL_PROCESS_DETACH / loader-lock exit hangs.
	miniDumpWithUnloadedModules uint32 = 0x00000020
	// Small memory slices referenced by stack/register pointers so lock/local state is inspectable without a full heap dump.
	miniDumpWithIndirectlyReferencedMemory uint32 = 0x00000040
	// PEB and per-thread TEB blocks (loader lock, TLS, last-error state).
	miniDumpWithProcessThreadData uint32 = 0x00000100
	// Virtual memory region layout (MEMORY_BASIC_INFORMATION) for stack/guard-page diagnosis.
	miniDumpWithFullMemoryInfo uint32 = 0x00000800
	// ThreadInfoListStream: per-thread user/kernel CPU time, start address, and exit status to distinguish spinning vs blocked/suspended threads.
	miniDumpWithThreadInfo uint32 = 0x00001000

	preferredMiniDumpType = miniDumpNormal |
		miniDumpWithUnloadedModules |
		miniDumpWithIndirectlyReferencedMemory |
		miniDumpWithProcessThreadData |
		miniDumpWithFullMemoryInfo |
		miniDumpWithThreadInfo
)

// Older dbghelp.dll versions or processes mid-ExitProcess can reject richer
// MINIDUMP_TYPE combinations (e.g. failing to read PEB/TEB or memory info).
// Fall back progressively so we still capture a usable dump.
var fallbackMiniDumpTypes = []uint32{
	preferredMiniDumpType,
	miniDumpNormal | miniDumpWithThreadInfo,
	miniDumpNormal,
}

var (
	dbghelpDLL            = windows.NewLazySystemDLL("dbghelp.dll")
	procMiniDumpWriteDump = dbghelpDLL.NewProc("MiniDumpWriteDump")
)

// Run watches the target process configured by opts.
func Run(ctx context.Context, opts Options) (res *Result, retErr error) {
	if opts.PID <= 0 {
		return nil, fmt.Errorf("procwatch: invalid pid %d", opts.PID)
	}
	if opts.ExitCode <= 0 {
		opts.ExitCode = DefaultExitCode
	}
	if opts.DumpTimeout <= 0 {
		opts.DumpTimeout = DefaultDumpTimeout
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}

	h, err := openTarget(opts)
	if err != nil {
		if errors.Is(err, errTargetGone) {
			return &Result{ExitedBeforeDelay: true}, nil
		}
		return nil, err
	}
	defer func() {
		if err := windows.CloseHandle(h); err != nil && retErr == nil {
			retErr = fmt.Errorf("procwatch: CloseHandle(pid=%d): %w", opts.PID, err)
		}
	}()

	start := time.Now()
	exited, err := waitExit(ctx, h, opts.PID, opts.Delay)
	waited := time.Since(start)
	if err != nil {
		return nil, err
	}
	if exited {
		return &Result{ExitedBeforeDelay: true}, nil
	}

	res = &Result{}
	var dumpRes minidumpCaptureResult
	if opts.DumpPath != "" {
		dumpRes = captureMinidump(h, opts.PID, opts.DumpPath, opts.DumpTimeout)
		res.DumpError = dumpRes.errMsg
		res.DumpTimedOut = dumpRes.timedOut
	}
	exitedDuringDump := hasExited(h)

	var sb strings.Builder
	fmt.Fprintf(&sb, "ERROR: process pid=%d still alive after %s\n", opts.PID, waited.Round(time.Millisecond))
	if opts.DumpPath != "" {
		if res.DumpError == "" {
			fmt.Fprintf(&sb, "NOTE: minidump: %s (%d bytes, dump_type=0x%x)\n", opts.DumpPath, dumpRes.sizeBytes, dumpRes.dumpType)
		} else {
			fmt.Fprintf(&sb, "NOTE: minidump failed: %s\n", res.DumpError)
		}
	}
	switch {
	case exitedDuringDump:
		fmt.Fprintf(&sb, "NOTE: target process pid=%d exited during check\n", opts.PID)
	case opts.Kill:
		fmt.Fprintf(&sb, "NOTE: terminating stuck process pid=%d (exit_code=%d)\n", opts.PID, opts.ExitCode)
	default:
		fmt.Fprintf(&sb, "NOTE: leaving process pid=%d running (-kill not set)\n", opts.PID)
	}
	// Write the summary in one unbuffered write before TerminateProcess so the
	// caller's stderr pipe receives it while the target is still alive.
	if _, err := io.WriteString(opts.Stderr, sb.String()); err != nil {
		retErr = fmt.Errorf("procwatch: write stderr summary: %w", err)
	}

	if opts.Kill && !exitedDuringDump {
		res.Killed = true
		if err := windows.TerminateProcess(h, uint32(opts.ExitCode)); err != nil && !hasExited(h) {
			res.KillError = err.Error()
			fmt.Fprintf(opts.Stderr, "NOTE: failed to kill pid=%d: %v\n", opts.PID, err)
		}
	}
	return res, retErr
}

// HardExit terminates the current process immediately without running
// ExitProcess / DLL_PROCESS_DETACH, used when a MiniDumpWriteDump worker
// goroutine timed out.
func HardExit(code int) {
	_ = windows.TerminateProcess(windows.CurrentProcess(), uint32(code))
	os.Exit(code)
}

// StartExitObserver launches `siso check-stuck` to monitor the current process
// across os.Exit, pinning it via an inherited Win32 handle so PID reuse cannot
// occur on normal exit.
func StartExitObserver(_ context.Context, opts ExitObserverOptions) (retErr error) {
	exe := opts.Executable
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return fmt.Errorf("procwatch: os.Executable: %w", err)
		}
	}

	var dup windows.Handle
	// PROCESS_QUERY_INFORMATION|PROCESS_VM_READ: required by MiniDumpWriteDump (and GetProcessId).
	// SYNCHRONIZE: required by WaitForSingleObject to detect target exit.
	// PROCESS_TERMINATE: required by TerminateProcess if the target hangs past Delay.
	access := uint32(windows.PROCESS_QUERY_INFORMATION | windows.PROCESS_VM_READ | windows.SYNCHRONIZE | windows.PROCESS_TERMINATE)
	if err := windows.DuplicateHandle(
		windows.CurrentProcess(),
		windows.CurrentProcess(),
		windows.CurrentProcess(),
		&dup,
		access,
		true, // bInheritHandle: allow child to inherit only this handle via AdditionalInheritedHandles
		0,
	); err != nil {
		return fmt.Errorf("procwatch: DuplicateHandle(self): %w", err)
	}
	defer func() {
		if err := windows.CloseHandle(dup); err != nil && retErr == nil {
			retErr = fmt.Errorf("procwatch: CloseHandle(dup): %w", err)
		}
	}()

	args := exitObserverArgs(os.Getpid(), opts, uint64(dup))
	cmd := exec.Command(exe, args...)
	cmd.Dir = os.TempDir()
	cmd.Stdin = nil
	cmd.Stdout = nil
	if opts.Stderr != nil {
		cmd.Stderr = opts.Stderr
	} else {
		cmd.Stderr = os.Stderr
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		// CREATE_NEW_PROCESS_GROUP isolates the observer from CTRL_BREAK_EVENT /
		// CTRL_C_EVENT sent to the parent's console group (e.g. step timeouts).
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP,
		// AdditionalInheritedHandles uses PROC_THREAD_ATTRIBUTE_HANDLE_LIST so
		// only the duplicated parent handle (not unrelated handles) is inherited,
		// pinning the kernel process object against PID reuse on normal exit.
		AdditionalInheritedHandles: []syscall.Handle{syscall.Handle(dup)},
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("procwatch: start exit observer: %w", err)
	}
	return nil
}

var errTargetGone = errors.New("target process already exited")

func openTarget(opts Options) (windows.Handle, error) {
	if opts.Handle != 0 {
		h := windows.Handle(opts.Handle)
		if gotPID, err := windows.GetProcessId(h); err != nil {
			closeErr := windows.CloseHandle(h)
			return 0, errors.Join(fmt.Errorf("procwatch: GetProcessId(handle=%d): %w", opts.Handle, err), closeErr)
		} else if int(gotPID) != opts.PID {
			closeErr := windows.CloseHandle(h)
			return 0, errors.Join(fmt.Errorf("procwatch: handle pid=%d does not match -pid=%d", gotPID, opts.PID), closeErr)
		}
		return h, nil
	}
	// PROCESS_QUERY_INFORMATION|PROCESS_VM_READ for MiniDumpWriteDump,
	// SYNCHRONIZE for WaitForSingleObject, and PROCESS_TERMINATE when killing.
	access := uint32(windows.PROCESS_QUERY_INFORMATION | windows.PROCESS_VM_READ | windows.SYNCHRONIZE)
	if opts.Kill {
		access |= windows.PROCESS_TERMINATE
	}
	h, err := windows.OpenProcess(access, false, uint32(opts.PID))
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return 0, errTargetGone
		}
		return 0, fmt.Errorf("procwatch: OpenProcess(pid=%d): %w", opts.PID, err)
	}
	return h, nil
}

func hasExited(h windows.Handle) bool {
	ev, err := windows.WaitForSingleObject(h, 0)
	return err == nil && ev == windows.WAIT_OBJECT_0
}

func waitExit(ctx context.Context, h windows.Handle, pid int, delay time.Duration) (bool, error) {
	if hasExited(h) {
		return true, nil
	}
	if delay <= 0 {
		return false, nil
	}
	deadline := time.Now().Add(delay)
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return hasExited(h), nil
		}
		waitDur := min(remaining, 250*time.Millisecond)
		ms := uint32(waitDur.Milliseconds())
		if ms == 0 {
			ms = 1
		}
		ev, err := windows.WaitForSingleObject(h, ms)
		if ev == windows.WAIT_OBJECT_0 {
			return true, nil
		}
		if ev == uint32(windows.WAIT_TIMEOUT) {
			continue
		}
		return false, fmt.Errorf("WaitForSingleObject(pid=%d): event=0x%x err=%w", pid, ev, err)
	}
}

type minidumpCaptureResult struct {
	sizeBytes int64
	dumpType  uint32
	errMsg    string
	timedOut  bool
}

func captureMinidump(hProc windows.Handle, pid int, dumpPath string, timeout time.Duration) minidumpCaptureResult {
	ch := make(chan minidumpCaptureResult, 1)
	go func() {
		ch <- writeMinidumpSync(hProc, pid, dumpPath)
	}()
	select {
	case res := <-ch:
		return res
	case <-time.After(timeout):
		return minidumpCaptureResult{
			errMsg:   fmt.Sprintf("MiniDumpWriteDump timed out after %s", timeout),
			timedOut: true,
		}
	}
}

func writeMinidumpSync(hProc windows.Handle, pid int, dumpPath string) minidumpCaptureResult {
	if err := procMiniDumpWriteDump.Find(); err != nil {
		return minidumpCaptureResult{errMsg: fmt.Sprintf("dbghelp.dll MiniDumpWriteDump unavailable: %v", err)}
	}
	if dir := filepath.Dir(dumpPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return minidumpCaptureResult{errMsg: fmt.Sprintf("MkdirAll(%s): %v", dir, err)}
		}
	}
	pathPtr, err := windows.UTF16PtrFromString(dumpPath)
	if err != nil {
		return minidumpCaptureResult{errMsg: fmt.Sprintf("invalid dump path %q: %v", dumpPath, err)}
	}

	var errs []string
	for _, dumpType := range fallbackMiniDumpTypes {
		// FILE_SHARE_READ allows concurrent readers (e.g. AV scanners or
		// diagnostic tools) without failing dump creation with sharing violations.
		hFile, err := windows.CreateFile(
			pathPtr,
			windows.GENERIC_WRITE,
			windows.FILE_SHARE_READ,
			nil,
			windows.CREATE_ALWAYS,
			windows.FILE_ATTRIBUTE_NORMAL,
			0,
		)
		if err != nil {
			return minidumpCaptureResult{errMsg: fmt.Sprintf("CreateFile(%s): %v", dumpPath, err)}
		}
		r1, _, callErr := procMiniDumpWriteDump.Call(
			uintptr(hProc),
			uintptr(uint32(pid)),
			uintptr(hFile),
			uintptr(dumpType),
			0,
			0,
			0,
		)
		closeErr := windows.CloseHandle(hFile)
		if r1 != 0 && closeErr == nil {
			var size int64
			if fi, err := os.Stat(dumpPath); err == nil {
				size = fi.Size()
			}
			return minidumpCaptureResult{
				sizeBytes: size,
				dumpType:  dumpType,
			}
		}
		if r1 != 0 {
			errs = append(errs, fmt.Sprintf("type=0x%x: CloseHandle: %v", dumpType, closeErr))
		} else {
			errDesc := fmt.Sprintf("type=0x%x: %v", dumpType, callErr)
			if closeErr != nil {
				errDesc += fmt.Sprintf(" (CloseHandle: %v)", closeErr)
			}
			errs = append(errs, errDesc)
		}
		if rmErr := os.Remove(dumpPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			errs = append(errs, fmt.Sprintf("remove %s: %v", dumpPath, rmErr))
		}
	}
	return minidumpCaptureResult{
		errMsg: "MiniDumpWriteDump failed: " + strings.Join(errs, "; "),
	}
}
