// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build linux

package actioncgroup

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"go.chromium.org/build/kajiya/execution/actionmetrics"
)

// TestSessionReusesSlot checks that consecutive actions run in the same
// slot, and that each gets complete telemetry, with pids.peak marked
// cumulative once the slot is reused.
func TestSessionReusesSlot(t *testing.T) {
	// Run two actions, and check the telemetry of each.
	session := newTestSession(t)
	skipUnlessResettable(t, session)
	var cgroupIDs []uint64
	for _, wantCumulative := range []bool{false, true} {
		telemetry := runAction(t, session, "/bin/true")
		if telemetry.CgroupID == 0 || telemetry.WallTimeNanos <= 0 || telemetry.CPUUsageNanos <= 0 || telemetry.MemoryPeakBytes <= 0 || telemetry.PIDsPeak <= 0 {
			t.Errorf("incomplete telemetry: %+v", telemetry)
		}
		if telemetry.ProcessesRemainingAfterWait {
			t.Error("ProcessesRemainingAfterWait = true, want false after /bin/true exited")
		}
		if got, want := telemetry.PIDsPeakCumulative, wantCumulative; got != want {
			t.Errorf("PIDsPeakCumulative = %t, want %t", got, want)
		}
		cgroupIDs = append(cgroupIDs, telemetry.CgroupID)
	}

	// Check that they ran in the same slot.
	if cgroupIDs[0] != cgroupIDs[1] {
		t.Errorf("cgroup IDs = %v, want the second action to reuse the first one's slot", cgroupIDs)
	}
}

// TestSessionResetsMemoryPeak checks that the memory peak of an action in a
// reused slot doesn't include the peak of the action before it.
func TestSessionResetsMemoryPeak(t *testing.T) {
	// Run an action that fills a 64 MiB buffer, and then one that uses
	// little memory in the same slot.
	session := newTestSession(t)
	skipUnlessResettable(t, session)
	dd, err := exec.LookPath("dd")
	if err != nil {
		t.Skip("dd not in PATH")
	}
	const bufferBytes = 64 << 20
	large := runAction(t, session, dd, "if=/dev/zero", "of=/dev/null", "bs=64M", "count=1")
	small := runAction(t, session, "/bin/true")
	if small.CgroupID != large.CgroupID {
		t.Fatalf("cgroup IDs = %d and %d, want the second action to reuse the first one's slot", large.CgroupID, small.CgroupID)
	}

	// Check the peaks.
	if got, want := large.MemoryPeakBytes, int64(bufferBytes); got < want {
		t.Errorf("first MemoryPeakBytes = %d, want at least %d", got, want)
	}
	if got, limit := small.MemoryPeakBytes, int64(bufferBytes/2); got >= limit {
		t.Errorf("second MemoryPeakBytes = %d, want less than %d", got, limit)
	}
}

// TestSlotWithRemainingProcessIsNotReused checks that Close kills a process
// that outlived the action's process, and that the next action gets another
// slot.
func TestSlotWithRemainingProcessIsNotReused(t *testing.T) {
	// Run an action that leaves a process behind.
	session := newTestSession(t)
	first, err := session.NewAction()
	if err != nil {
		t.Fatalf("NewAction: %v", err)
	}
	cmd := exec.Command("/bin/sh", "-c", "/bin/sleep 60 &")
	first.Attach(cmd)
	if err := cmd.Run(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	firstTelemetry, err := first.Metrics(time.Second)
	if err != nil {
		t.Fatalf("Metrics: %v", err)
	}
	if !firstTelemetry.ProcessesRemainingAfterWait {
		t.Fatal("ProcessesRemainingAfterWait = false, want true for a background process")
	}

	// Close it, and check that the next action runs elsewhere.
	firstDir := first.slot.dir
	if err := first.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(firstDir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat(first slot) error = %v, want the slot removed", err)
	}
	second := runAction(t, session, "/bin/true")
	if second.CgroupID == firstTelemetry.CgroupID {
		t.Errorf("second action's cgroup ID = %d, want another slot than the first action's", second.CgroupID)
	}
}

// TestSessionCloseWithActiveAction checks that closing a session while an
// action leases a slot fails, and that closing the action then removes the
// session's subtree.
func TestSessionCloseWithActiveAction(t *testing.T) {
	// Lease a slot of a new session.
	session, err := NewSession()
	if errors.Is(err, ErrUnavailable) {
		t.Skipf("action cgroups need a delegated cgroup v2 subtree: %v", err)
	}
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	action, err := session.NewAction()
	if err != nil {
		t.Fatalf("NewAction: %v", err)
	}

	// Close the session, and then the action.
	if err := session.Close(); err == nil {
		t.Error("Session.Close succeeded with an active action, want an error")
	}
	if err := action.Close(); err != nil {
		t.Errorf("Action.Close: %v", err)
	}

	// Check that the subtree is gone.
	if _, err := os.Stat(session.dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat(session) error = %v, want the subtree removed", err)
	}
}

// TestSessionRetriesSlotRemovalAtNextAction checks that a slot that the
// session couldn't remove, because a process in it outlived the kill, stays
// with the session, which removes it at the next NewAction once the process
// exited.
func TestSessionRetriesSlotRemovalAtNextAction(t *testing.T) {
	// Fail to remove a slot, and end its process.
	session := newTestSession(t)
	first := newTestAction(t, session)
	cmd := failSlotRemoval(t, first)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	_ = cmd.Wait()
	waitSlotEmpty(t, first)

	// Lease another slot, and check that the first one is gone.
	if err := newTestAction(t, session).Close(); err != nil {
		t.Errorf("Action.Close: %v", err)
	}
	if _, err := os.Stat(first.slot.dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat(first slot) error = %v, want the slot removed", err)
	}
}

// TestSessionCloseWaitsForSlotRemoval checks that Close waits for the
// process in a slot that the session couldn't remove to exit, and then
// removes the slot and the session's subtree.
func TestSessionCloseWaitsForSlotRemoval(t *testing.T) {
	// Fail to remove a slot.
	session := newTestSession(t)
	action := newTestAction(t, session)
	cmd := failSlotRemoval(t, action)

	// Close the session, and kill the slot's process once Close is likely
	// to wait for it. The delay only lets the test cover the wait: Close
	// succeeds whenever the process exits within closeWaitTimeout.
	var wg sync.WaitGroup
	wg.Go(func() {
		time.Sleep(100 * time.Millisecond)
		_ = cmd.Process.Kill()
	})
	err := session.Close()
	wg.Wait()
	if err != nil {
		t.Errorf("Session.Close: %v", err)
	}

	// Check that the slot and the subtree are gone.
	for _, path := range []string{action.slot.dir, session.dir} {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Stat(%s) error = %v, want it removed", path, err)
		}
	}
}

// TestClosedSessionRetriesSlotRemovalAtActionClose checks that once
// Session.Close has failed because actions lease slots, closing an action
// tries again to remove the slots that the session couldn't remove, and
// that closing the last one then removes the session's subtree.
func TestClosedSessionRetriesSlotRemovalAtActionClose(t *testing.T) {
	// Lease two slots, and close the session.
	session := newTestSession(t)
	first := newTestAction(t, session)
	second := newTestAction(t, session)
	if err := session.Close(); err == nil {
		t.Fatal("Session.Close succeeded with active actions, want an error")
	}

	// Fail to remove the first slot, and end its process.
	cmd := failSlotRemoval(t, first)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	_ = cmd.Wait()
	waitSlotEmpty(t, first)

	// Close the second action, and check that both slots and the subtree
	// are gone.
	if err := second.Close(); err != nil {
		t.Errorf("Action.Close: %v", err)
	}
	for _, path := range []string{first.slot.dir, second.slot.dir, session.dir} {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Stat(%s) error = %v, want it removed", path, err)
		}
	}
}

// failSlotRemoval starts "sleep 60" in the slot of action, and releases the
// slot for removal while the process runs, as Action.Close does when
// processes outlive the kill. It returns the command, which it kills when
// the test ends.
func failSlotRemoval(t *testing.T, action *Action) *exec.Cmd {
	t.Helper()

	// Start the process in the slot.
	cmd := exec.Command("/bin/sleep", "60")
	action.Attach(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	// Release the slot for removal, which its process prevents.
	if err := action.session.release(action.slot, false); err == nil {
		t.Fatal("release succeeded with a process in the slot, want an error")
	}
	return cmd
}

// waitSlotEmpty waits for the slot of action to have no tasks left. A task
// can stay in its cgroup briefly after its parent waited for it.
func waitSlotEmpty(t *testing.T, action *Action) {
	t.Helper()
	populated, err := waitUnpopulated(action.slot.dir, 5*time.Second)
	if err != nil {
		t.Fatalf("waitUnpopulated: %v", err)
	}
	if populated {
		t.Fatal("slot still has tasks after its process exited")
	}
}

// newTestAction leases a slot of session, or fails the test.
func newTestAction(t *testing.T, session *Session) *Action {
	t.Helper()
	action, err := session.NewAction()
	if err != nil {
		t.Fatalf("NewAction: %v", err)
	}
	return action
}

// TestNewSessionRemovesStaleSessions checks that NewSession removes stale
// empty subtrees from exited processes while keeping populated subtrees, live
// sessions, PID 1 sessions, and sessions from other PID namespaces.
func TestNewSessionRemovesStaleSessions(t *testing.T) {
	// Find the cgroup that holds the sessions, and the PID of an exited
	// process.
	parent := filepath.Dir(newTestSession(t).dir)
	pidNamespace, err := readPIDNamespace()
	if err != nil {
		t.Fatal(err)
	}
	exited := exec.Command("/bin/true")
	if err := exited.Run(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	exitedPID := exited.Process.Pid

	// Create subtrees with slots in the names of sessions of the exited
	// process, of this one, of PID 1, and of the exited PID in another
	// namespace.
	stale := filepath.Join(parent, sessionName(pidNamespace, exitedPID, 1))
	populated := filepath.Join(parent, sessionName(pidNamespace, exitedPID, 2))
	running := filepath.Join(parent, sessionName(pidNamespace, os.Getpid(), 1<<62))
	initProcess := filepath.Join(parent, sessionName(pidNamespace, 1, 1<<61))
	otherNamespace := filepath.Join(parent, sessionName(pidNamespace+1, exitedPID, 1))
	t.Cleanup(func() {
		for _, dir := range []string{stale, populated, running, initProcess, otherNamespace} {
			if err := removeCgroupTree(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("remove %s: %v", dir, err)
			}
		}
	})
	for _, dir := range []string{stale, populated, running, initProcess, otherNamespace} {
		for _, slot := range []string{"action-1", "action-2"} {
			if err := os.MkdirAll(filepath.Join(dir, slot), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Start a process in a slot of the populated subtree.
	slotFD, err := unix.Open(filepath.Join(populated, "action-1"), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(slotFD)
	sleep := exec.Command("/bin/sleep", "60")
	sleep.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: slotFD}
	if err := sleep.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		_ = sleep.Process.Kill()
		_ = sleep.Wait()
		_, _ = waitUnpopulated(filepath.Join(populated, "action-1"), 5*time.Second)
	})

	// Create another session, and check which subtrees remain.
	newTestSession(t)
	if _, err := os.Stat(stale); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat(stale session) error = %v, want the subtree removed", err)
	}
	for _, dir := range []string{filepath.Join(populated, "action-1"), running, initProcess, otherNamespace} {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("Stat(%s) error = %v, want it kept", dir, err)
		}
	}
	if err := sleep.Process.Signal(syscall.Signal(0)); err != nil {
		t.Errorf("process in the populated subtree: %v, want it running", err)
	}
}

// TestNewSessionReplacesStaleSubtreeOfSameName checks that NewSession
// removes a subtree that already has its subtree's name, as an exited
// process with the same PID in an earlier PID namespace with the same inode
// number leaves it, and creates its subtree in its place.
func TestNewSessionReplacesStaleSubtreeOfSameName(t *testing.T) {
	// Find the cgroup that holds the sessions, and create a subtree with a
	// slot in the name of the next session.
	parent := filepath.Dir(newTestSession(t).dir)
	pidNamespace, err := readPIDNamespace()
	if err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(parent, sessionName(pidNamespace, os.Getpid(), nextSession.Load()+1))
	staleSlot := filepath.Join(stale, "action-1")
	if err := os.MkdirAll(staleSlot, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := removeCgroupTree(stale); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("remove %s: %v", stale, err)
		}
	})

	// Create the session, which mustn't skip the test as newTestSession
	// does if it fails, and check that its subtree replaced the stale one.
	session, err := NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() {
		if err := session.Close(); err != nil {
			t.Errorf("Session.Close: %v", err)
		}
	})
	if got, want := session.dir, stale; got != want {
		t.Errorf("session subtree = %s, want %s", got, want)
	}
	if _, err := os.Stat(staleSlot); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat(stale slot) error = %v, want the stale subtree removed", err)
	}
}

// newTestSession returns a new Session that is closed when the test ends, or
// skips the test if the process can't create action subgroups.
func newTestSession(t *testing.T) *Session {
	t.Helper()
	session, err := NewSession()
	if errors.Is(err, ErrUnavailable) {
		t.Skipf("action cgroups need a delegated cgroup v2 subtree: %v", err)
	}
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() {
		if err := session.Close(); err != nil {
			t.Errorf("Session.Close: %v", err)
		}
	})
	return session
}

// skipUnlessResettable skips the test if the slots of session aren't
// resettable, in which case Close removes each slot instead of reusing it.
// Kernels before 6.12 don't let a process write memory.peak.
func skipUnlessResettable(t *testing.T, session *Session) {
	t.Helper()
	action, err := session.NewAction()
	if err != nil {
		t.Fatalf("NewAction: %v", err)
	}
	resettable := action.slot.resettable
	if err := action.Close(); err != nil {
		t.Fatalf("Action.Close: %v", err)
	}
	if !resettable {
		t.Skip("memory.peak isn't writable, so the session doesn't reuse slots")
	}
}

// runAction runs the command args in a slot of session, and returns its
// telemetry.
func runAction(t *testing.T, session *Session, args ...string) actionmetrics.Telemetry {
	t.Helper()
	action, err := session.NewAction()
	if err != nil {
		t.Fatalf("NewAction: %v", err)
	}
	cmd := exec.Command(args[0], args[1:]...)
	action.Attach(cmd)
	start := time.Now()
	if err := cmd.Run(); err != nil {
		t.Fatalf("Run(%q): %v", args, err)
	}
	telemetry, err := action.Metrics(time.Since(start))
	if err != nil {
		t.Fatalf("Metrics: %v", err)
	}
	if err := action.Close(); err != nil {
		t.Errorf("Action.Close: %v", err)
	}
	return telemetry
}
