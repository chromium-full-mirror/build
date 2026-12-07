// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build linux

package actioncgroup

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"go.chromium.org/build/kajiya/execution/actionmetrics"
)

// cgroupFSRoot is where the cgroup v2 hierarchy is mounted.
const cgroupFSRoot = "/sys/fs/cgroup"

// requiredControllers are the controllers whose interface files readMetrics
// reads.
var requiredControllers = []string{"cpu", "io", "memory", "pids"}

// enableControllers is the cgroup.subtree_control write that enables
// requiredControllers for a cgroup's children.
var enableControllers = "+" + strings.Join(requiredControllers, " +")

// requiredFiles are the interface files of a slot that readMetrics reads and
// that a kernel with the required controllers can still lack: memory.peak
// arrived in Linux 5.19 and pids.peak in 6.1, and the pressure files are
// missing if pressure stall information is disabled.
var requiredFiles = []string{"memory.peak", "pids.peak", "cpu.pressure", "io.pressure", "memory.pressure"}

// killWaitTimeout bounds how long Action.Close waits for killed processes
// to exit. SIGKILL takes effect asynchronously, and a process in an
// uninterruptible sleep, such as one waiting for a FUSE request, exits only
// once the sleep ends. Killed processes normally exit within milliseconds;
// the bound keeps a stuck one from delaying the action's result for long.
const killWaitTimeout = 100 * time.Millisecond

// exitWaitTimeout bounds how long Metrics waits for exiting tasks to leave a
// slot after wait4, so slow address-space teardown cannot stall action results.
const exitWaitTimeout = 100 * time.Millisecond

// closeWaitTimeout bounds how long Session.Close waits for the processes in
// slots that the session couldn't remove to exit. Unlike an action's
// result, shutdown can afford to wait for a process that leaves an
// uninterruptible sleep late.
const closeWaitTimeout = 5 * time.Second

// nextSession numbers the sessions of the process, whose subtrees need
// distinct names.
var nextSession atomic.Uint64

// sessionNamePrefix starts the name of every session subtree.
const sessionNamePrefix = "kajiya-actions."

// Session owns a cgroup subtree that holds reusable action subgroups, the
// slots. Reusing them saves creating and removing a cgroup per action.
// Kajiya's own processes stay in their cgroup. A Session is safe for
// concurrent use.
type Session struct {
	// dir is the path of the session's subtree.
	dir string

	// mu guards the fields below.
	mu sync.Mutex

	// slots holds the slots that Actions lease or that are idle, and idle
	// the ones among them that no Action leases. unremoved holds the slots
	// whose removal failed, such as because killed processes hadn't exited
	// yet, for another try. created counts the slots that the session
	// created, which names them.
	slots      []*slot
	idle       []*slot
	unremoved  []*slot
	created    int
	closed     bool
	dirRemoved bool
}

// slot is one action subgroup.
type slot struct {
	dir string

	// dirFD is an open file descriptor of dir, which clone3 places new
	// processes into.
	dirFD int

	// memoryPeak is dir's memory.peak. The kernel resets it only for reads
	// through the open file that the reset was written to, so both go
	// through this one. resettable reports whether it is open for writing,
	// which kernels before 6.12 don't allow.
	memoryPeak *os.File
	resettable bool

	// baseline holds the cumulative counters at the end of the previous
	// lease, which Metrics subtracts.
	baseline actionmetrics.Telemetry
}

// Action is a lease of a slot for one action. Its methods must not be
// called concurrently.
type Action struct {
	session *Session
	slot    *slot

	// reused reports whether earlier actions ran in the slot.
	reused bool

	// metricsCollected reports whether Metrics read the counters, and
	// remainingAfterWait whether it found processes in the slot then.
	metricsCollected   bool
	remainingAfterWait bool

	closed bool
}

// NewSession creates a cgroup v2 session subtree under a delegated parent
// (never above the nearest *.service or *.scope unit cgroup) and removes empty
// stale sessions from exited processes in the same PID namespace. It wraps
// ErrUnavailable if controllers or readable interface files are unavailable.
func NewSession() (*Session, error) {
	// Find the cgroup of the process.
	selfPath, err := readSelfCgroup()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return newSession(cgroupFSRoot, selfPath, newSessionUnder)
}

// newSession is NewSession for a process in the cgroup selfPath of the
// hierarchy mounted at root. It creates the session subtree with create,
// which gets the parent cgroup.
func newSession(root, selfPath string, create func(parent string) (*Session, error)) (*Session, error) {
	self := filepath.Join(root, selfPath)

	// Reject a cgroup outside the hierarchy. /proc/self/cgroup shows one
	// as "/../..." for a process that was moved out of its cgroup
	// namespace's root, and the walks below would never reach root.
	if self != root && !strings.HasPrefix(self, root+string(filepath.Separator)) {
		return nil, fmt.Errorf("%w: cgroup %s is outside the cgroup namespace", ErrUnavailable, selfPath)
	}

	// Use the delegated parent of a supervisor subgroup. If the process
	// may not change it, the name was a coincidence.
	if filepath.Base(self) == "supervisor" {
		parent := filepath.Dir(self)
		err := enableDelegatedControllers(parent)
		if err == nil {
			session, err := create(parent)
			if err != nil {
				return nil, fmt.Errorf("%w: create session under %s: %w", ErrUnavailable, parent, err)
			}
			return session, nil
		}
		if !isPermissionError(err) {
			return nil, fmt.Errorf("%w: prepare delegated parent %s: %w", ErrUnavailable, parent, err)
		}
	}

	// Find the highest cgroup that the session may go into: the nearest
	// service or scope unit's cgroup that contains the process's, or the root.
	top := root
	for dir := self; dir != root; dir = filepath.Dir(dir) {
		base := filepath.Base(dir)
		if strings.HasSuffix(base, ".service") || strings.HasSuffix(base, ".scope") {
			top = dir
			break
		}
	}
	if top != root && top == self {
		return nil, fmt.Errorf("%w: unit cgroup %s delegates no subgroup to the process", ErrUnavailable, self)
	}

	// Otherwise, use the nearest ancestor up to top that enables the
	// controllers for its children and lets the process create the subtree.
	for parent := self; parent != top; {
		parent = filepath.Dir(parent)
		delegated, err := hasControllers(filepath.Join(parent, "cgroup.subtree_control"), requiredControllers)
		if err != nil {
			return nil, fmt.Errorf("%w: inspect %s: %w", ErrUnavailable, parent, err)
		}
		if delegated {
			session, err := create(parent)
			if err == nil {
				return session, nil
			}
			if !isPermissionError(err) {
				return nil, fmt.Errorf("%w: create session under %s: %w", ErrUnavailable, parent, err)
			}
		}
	}
	return nil, fmt.Errorf("%w: no writable ancestor cgroup up to %s enables %s for its children", ErrUnavailable, top, strings.Join(requiredControllers, ", "))
}

// isPermissionError reports whether err means that the process may not
// change a cgroup.
func isPermissionError(err error) bool {
	return errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EROFS)
}

// enableDelegatedControllers enables requiredControllers for the children of
// the cgroup parent. It returns an error if parent lacks one of them or has
// processes of its own.
func enableDelegatedControllers(parent string) error {
	// Check that parent has the controllers.
	available, err := hasControllers(filepath.Join(parent, "cgroup.controllers"), requiredControllers)
	if err != nil {
		return err
	}
	if !available {
		return errors.New("required controllers are not available")
	}

	// Check that parent has no processes, which would keep it from enabling
	// controllers for its children.
	processes, err := os.ReadFile(filepath.Join(parent, "cgroup.procs"))
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(processes)) != "" {
		return errors.New("delegated parent has processes of its own")
	}

	// Enable the controllers for its children.
	return os.WriteFile(filepath.Join(parent, "cgroup.subtree_control"), []byte(enableControllers), 0)
}

// newSessionUnder creates a session subtree under parent, enables required
// controllers, verifies requiredFiles in a probe slot, and removes stale
// subtrees from exited processes.
func newSessionUnder(parent string) (*Session, error) {
	// Create the subtree and enable controllers for slots, clearing any stale
	// directory with the same name from an earlier reused PID namespace.
	pidNamespace, err := readPIDNamespace()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(parent, sessionName(pidNamespace, os.Getpid(), nextSession.Add(1)))
	err = os.Mkdir(dir, 0o755)
	if errors.Is(err, fs.ErrExist) {
		if err := removeCgroupTree(dir); err != nil {
			return nil, fmt.Errorf("remove stale action cgroup session: %w", err)
		}
		err = os.Mkdir(dir, 0o755)
	}
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "cgroup.subtree_control"), []byte(enableControllers), 0); err != nil {
		_ = os.Remove(dir)
		return nil, err
	}

	// Check, in a probe slot, that the slots have the interface files that
	// readMetrics reads.
	probe := filepath.Join(dir, "probe")
	if err := os.Mkdir(probe, 0o755); err != nil {
		_ = os.Remove(dir)
		return nil, err
	}
	if err := checkRequiredFiles(probe); err != nil {
		return nil, errors.Join(err, os.Remove(probe), os.Remove(dir))
	}
	if err := os.Remove(probe); err != nil {
		_ = os.Remove(dir)
		return nil, fmt.Errorf("remove probe action cgroup: %w", err)
	}

	// Remove the subtrees that exited processes left behind. One that can't
	// be removed only stays behind, so it doesn't fail the session.
	_ = removeStaleSessions(parent, pidNamespace)
	return &Session{dir: dir}, nil
}

// sessionName returns the name of the subtree of the n-th session of the
// process pid in the PID namespace whose inode number is pidNamespace. The
// namespace keeps the names of processes in different PID namespaces that
// share a cgroup apart, and tells removeStaleSessions which ones it can
// check.
func sessionName(pidNamespace uint64, pid int, n uint64) string {
	return fmt.Sprintf("%s%d.%d.%d", sessionNamePrefix, pidNamespace, pid, n)
}

// parseSessionName returns the PID namespace and the PID in name, a name
// that sessionName returned. ok is false if name isn't such a name.
func parseSessionName(name string) (pidNamespace uint64, pid int, ok bool) {
	rest, ok := strings.CutPrefix(name, sessionNamePrefix)
	if !ok {
		return 0, 0, false
	}
	fields := strings.Split(rest, ".")
	if len(fields) != 3 {
		return 0, 0, false
	}
	pidNamespace, nsErr := strconv.ParseUint(fields[0], 10, 64)
	rawPID, pidErr := strconv.ParseUint(fields[1], 10, 31)
	_, nErr := strconv.ParseUint(fields[2], 10, 64)
	if nsErr != nil || pidErr != nil || nErr != nil || rawPID == 0 {
		return 0, 0, false
	}
	return pidNamespace, int(rawPID), true
}

// readPIDNamespace returns the inode number of the calling process's PID
// namespace, which no other PID namespace has while this one exists.
func readPIDNamespace() (uint64, error) {
	var stat unix.Stat_t
	if err := unix.Stat("/proc/self/ns/pid", &stat); err != nil {
		return 0, fmt.Errorf("stat PID namespace: %w", err)
	}
	return stat.Ino, nil
}

// removeStaleSessions removes empty session subtrees in parent belonging to
// exited processes in pidNamespace using rmdir (leaving populated subtrees
// untouched). It returns any removal errors.
func removeStaleSessions(parent string, pidNamespace uint64) error {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		namespace, pid, ok := parseSessionName(entry.Name())
		if !ok || !entry.IsDir() || namespace != pidNamespace || processExists(pid) {
			continue
		}
		errs = append(errs, removeCgroupTree(filepath.Join(parent, entry.Name())))
	}
	return errors.Join(errs...)
}

// processExists reports whether a process with the given PID may exist in
// the calling process's PID namespace, counting zombies and the processes
// of other users, for which kill fails with EPERM. Only ESRCH counts as no
// process: removing a live session's idle slots would break its next
// actions, while keeping a stale subtree only leaves it behind.
func processExists(pid int) bool {
	return !errors.Is(unix.Kill(pid, 0), unix.ESRCH)
}

// removeCgroupTree removes the cgroup dir and its descendants with rmdir,
// deepest first. A cgroup with processes stays, and so do its ancestors.
func removeCgroupTree(dir string) error {
	// Remove the descendants.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		if entry.IsDir() {
			errs = append(errs, removeCgroupTree(filepath.Join(dir, entry.Name())))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}

	// Remove dir. Unlike os.Remove, rmdir never unlinks a file.
	if err := unix.Rmdir(dir); err != nil {
		return &os.PathError{Op: "rmdir", Path: dir, Err: err}
	}
	return nil
}

// checkRequiredFiles returns an error if any file in requiredFiles is missing
// or unreadable (e.g., *.pressure files return EOPNOTSUPP on psi=0 kernels).
func checkRequiredFiles(dir string) error {
	for _, name := range requiredFiles {
		if _, err := os.ReadFile(filepath.Join(dir, name)); err != nil {
			return fmt.Errorf("action cgroup lacks readable %s: %w", name, err)
		}
	}
	return nil
}

// NewAction leases the most recently idle slot for one action, after it
// resets the slot's memory.peak to the slot's current usage, or creates a
// slot if none is idle or the reset fails. It returns ErrUnavailable for a
// nil Session, and an error if the session is closed or the slot can't be
// created.
func (s *Session) NewAction() (*Action, error) {
	// Check that the session is open.
	if s == nil {
		return nil, ErrUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errors.New("action cgroup session is closed")
	}

	// Try again to remove the slots whose removal failed. The failures were
	// reported when they happened, and a slot that still has processes
	// stays for the next try.
	_ = s.retryRemovals()

	// Reuse an idle slot, unless its memory.peak can't be reset. The reset
	// happens now rather than when the previous lease ended, because the
	// kernel can reclaim page cache from the idle slot, and the peak would
	// then include usage that no longer counts.
	var errs []error
	if n := len(s.idle); n > 0 {
		slot := s.idle[n-1]
		s.idle = s.idle[:n-1]
		_, err := slot.memoryPeak.WriteAt([]byte("0"), 0)
		if err == nil {
			return &Action{session: s, slot: slot, reused: true}, nil
		}
		errs = append(errs, fmt.Errorf("reset memory.peak: %w", err), s.removeSlot(slot))
	}

	// Create a slot.
	s.created++
	slot, err := newSlot(filepath.Join(s.dir, fmt.Sprintf("action-%d", s.created)))
	if err != nil {
		return nil, errors.Join(append(errs, err)...)
	}
	s.slots = append(s.slots, slot)
	return &Action{session: s, slot: slot}, nil
}

// newSlot creates the slot subgroup dir, and opens it and its memory.peak.
func newSlot(dir string) (*slot, error) {
	// Create the subgroup, and open it for clone3.
	if err := os.Mkdir(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create action cgroup: %w", err)
	}
	dirFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = os.Remove(dir)
		return nil, fmt.Errorf("open action cgroup: %w", err)
	}
	slot := &slot{dir: dir, dirFD: dirFD}

	// Open memory.peak for resetting it, or only for reading if the kernel
	// can't reset it. Probe with a write too: a process with CAP_DAC_OVERRIDE
	// (e.g. root in a container) can open a 0444 memory.peak O_RDWR on Linux
	// before 6.12 even though writes fail.
	path := filepath.Join(dir, "memory.peak")
	slot.memoryPeak, err = os.OpenFile(path, os.O_RDWR, 0)
	if err == nil {
		if _, werr := slot.memoryPeak.WriteAt([]byte("0"), 0); werr == nil {
			slot.resettable = true
		} else {
			_ = slot.memoryPeak.Close()
			slot.memoryPeak, err = os.Open(path)
		}
	} else if errors.Is(err, os.ErrPermission) {
		slot.memoryPeak, err = os.Open(path)
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open memory.peak: %w", err), slot.remove())
	}
	return slot, nil
}

// Attach makes cmd start its process in the action's slot, which clone3
// places it into as it creates it, so that every process of the action is in
// the slot. It must be called before cmd.Start. It does nothing for a nil
// Action.
func (a *Action) Attach(cmd *exec.Cmd) {
	if a == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.UseCgroupFD = true
	cmd.SysProcAttr.CgroupFD = a.slot.dirFD
}

// Metrics returns the counters of the action, whose process must have been
// waited for, with wallTime as its wall time. The cumulative counters are
// their increase since the slot's previous lease ended. If tasks of the
// action are still exiting, Metrics waits up to exitWaitTimeout for them to
// leave the slot, so that the counters are final. Metrics must be called at
// most once. It returns ErrUnavailable for a nil Action.
func (a *Action) Metrics(wallTime time.Duration) (actionmetrics.Telemetry, error) {
	if a == nil || a.slot == nil {
		return actionmetrics.Telemetry{}, ErrUnavailable
	}

	// Read the counters.
	current, err := readMetrics(a.slot.dir, a.slot.memoryPeak, wallTime.Nanoseconds())
	if err != nil {
		return actionmetrics.Telemetry{}, err
	}

	// Subtract the counters at the end of the previous lease, and keep
	// these as the baseline of the next one.
	telemetry := deltaMetrics(current, a.slot.baseline)
	telemetry.PIDsPeakCumulative = a.reused
	a.slot.baseline = current
	a.metricsCollected = true
	a.remainingAfterWait = current.ProcessesRemainingAfterWait
	return telemetry, nil
}

// Close ends the lease, killing any remaining action processes and either
// returning the slot to the idle pool or removing it (retrying failed removals
// on later session operations). It is a no-op if nil or already closed.
func (a *Action) Close() error {
	if a == nil || a.slot == nil || a.closed {
		return nil
	}
	a.closed = true

	// Find out whether processes remain, unless Metrics did. Without the
	// counters at the end of this lease, the next lease couldn't subtract
	// them, so the slot can't be reused. Unlike Metrics, this also counts
	// tasks that are only exiting, which is harmless: the slot isn't reused
	// either way, and the wait after cgroup.kill covers their exit.
	reusable := a.metricsCollected && a.slot.resettable
	populated := a.remainingAfterWait
	var errs []error
	if !a.metricsCollected {
		var err error
		if populated, err = readPopulated(a.slot.dir); err != nil {
			errs = append(errs, err)
		}
	}

	// Kill the remaining processes, and wait for them to exit. Their usage
	// after Metrics read the counters would count toward the next lease, so
	// the slot can't be reused.
	if populated {
		reusable = false
		if err := os.WriteFile(filepath.Join(a.slot.dir, "cgroup.kill"), []byte("1"), 0); err != nil {
			errs = append(errs, fmt.Errorf("kill remaining action processes: %w", err))
		}
		stillPopulated, err := waitUnpopulated(a.slot.dir, killWaitTimeout)
		if err != nil {
			errs = append(errs, err)
		} else if stillPopulated {
			errs = append(errs, fmt.Errorf("action cgroup still has processes %v after cgroup.kill", killWaitTimeout))
		}
	}

	// Return the slot, or remove it.
	errs = append(errs, a.session.release(a.slot, reusable))
	return errors.Join(errs...)
}

// waitUnpopulated polls the cgroup dir until it has no tasks or timeout has
// passed, and reports whether it still has some.
func waitUnpopulated(dir string, timeout time.Duration) (bool, error) {
	deadline := time.Now().Add(timeout)
	for {
		populated, err := readPopulated(dir)
		if err != nil {
			return false, err
		}
		if !populated || time.Now().After(deadline) {
			return populated, nil
		}
		time.Sleep(time.Millisecond)
	}
}

// release returns slot to the idle slots if reusable is true and the
// session is open. Otherwise it removes slot. If the session is closed, it
// also tries again to remove the slots whose removal failed, and removes the
// session's subtree once no slots are left.
func (s *Session) release(slot *slot, reusable bool) error {
	// Keep a reusable slot of an open session for another action.
	s.mu.Lock()
	defer s.mu.Unlock()
	if reusable && !s.closed {
		s.idle = append(s.idle, slot)
		return nil
	}

	// Try again to remove the slots whose removal failed if the session is
	// closed, because NewAction and Session.Close no longer run to do so.
	// The failures were reported when they happened.
	if s.closed {
		_ = s.retryRemovals()
	}

	// Remove the slot, and the subtree of a closed session once it has no
	// slots left.
	err := s.removeSlot(slot)
	if s.closed && len(s.slots) == 0 && len(s.unremoved) == 0 {
		err = errors.Join(err, s.removeDir())
	}
	return err
}

// Close marks the session closed, waits outside s.mu up to closeWaitTimeout
// for unremoved slots to drain, and removes idle slots and the session subtree
// once no active actions remain. It is a no-op if nil or already closed.
func (s *Session) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	unremovedDirs := make([]string, len(s.unremoved))
	for i, slot := range s.unremoved {
		unremovedDirs[i] = slot.dir
	}
	s.mu.Unlock()

	// Wait outside s.mu for processes in unremoved slots to exit so active
	// Action.Close calls can release their slots without blocking.
	if len(unremovedDirs) > 0 {
		deadline := time.Now().Add(closeWaitTimeout)
		for _, dir := range unremovedDirs {
			_, _ = waitUnpopulated(dir, time.Until(deadline))
		}
	}

	// Re-acquire s.mu to remove drained, idle, and session directories.
	s.mu.Lock()
	defer s.mu.Unlock()
	errs := []error{s.retryRemovals()}

	// Remove the idle slots.
	for _, slot := range s.idle {
		errs = append(errs, s.removeSlot(slot))
	}
	s.idle = nil

	// Remove the subtree, unless actions still lease slots in it or a slot
	// couldn't be removed.
	if n := len(s.slots); n != 0 {
		errs = append(errs, fmt.Errorf("close action cgroup session with %d active actions", n))
	} else if len(s.unremoved) == 0 {
		errs = append(errs, s.removeDir())
	}
	return errors.Join(errs...)
}

// removeSlot drops slot from the session's slots, and removes it. If the
// removal fails, it keeps slot in s.unremoved for retryRemovals. s.mu must
// be held.
func (s *Session) removeSlot(slot *slot) error {
	if i := slices.Index(s.slots, slot); i >= 0 {
		s.slots = slices.Delete(s.slots, i, i+1)
	}
	if err := slot.remove(); err != nil {
		s.unremoved = append(s.unremoved, slot)
		return err
	}
	return nil
}

// retryRemovals tries again to remove the slots in s.unremoved, keeps those
// whose removal fails again, and returns their errors. s.mu must be held.
func (s *Session) retryRemovals() error {
	var errs []error
	s.unremoved = slices.DeleteFunc(s.unremoved, func(slot *slot) bool {
		err := slot.remove()
		errs = append(errs, err)
		return err == nil
	})
	return errors.Join(errs...)
}

// removeDir removes the session's subtree once, when no slots remain.
// s.mu must be held.
func (s *Session) removeDir() error {
	if s.dirRemoved {
		return nil
	}
	if err := os.Remove(s.dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove action cgroup session: %w", err)
	}
	s.dirRemoved = true
	return nil
}

// remove closes the files of the slot and removes its subgroup, which must
// have no processes. A subgroup that no longer exists counts as removed.
// remove can be called again after it failed.
func (slot *slot) remove() error {
	var errs []error
	if slot.memoryPeak != nil {
		if err := slot.memoryPeak.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close memory.peak: %w", err))
		}
		slot.memoryPeak = nil
	}
	if slot.dirFD >= 0 {
		if err := unix.Close(slot.dirFD); err != nil {
			errs = append(errs, fmt.Errorf("close action cgroup: %w", err))
		}
		slot.dirFD = -1
	}
	if err := removeCgroupTree(slot.dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		errs = append(errs, fmt.Errorf("remove action cgroup: %w", err))
	}
	return errors.Join(errs...)
}

// deltaMetrics returns current with each cumulative counter replaced by its
// increase over baseline. A counter that decreased, which the kernel's
// cumulative counters don't, yields zero rather than a negative usage.
func deltaMetrics(current, baseline actionmetrics.Telemetry) actionmetrics.Telemetry {
	for _, field := range []struct{ current, baseline *int64 }{
		{&current.CPUUsageNanos, &baseline.CPUUsageNanos},
		{&current.CPUUserNanos, &baseline.CPUUserNanos},
		{&current.CPUSystemNanos, &baseline.CPUSystemNanos},
		{&current.CPUThrottledNanos, &baseline.CPUThrottledNanos},
		{&current.IOReadBytes, &baseline.IOReadBytes},
		{&current.IOReadOperations, &baseline.IOReadOperations},
		{&current.IOWriteBytes, &baseline.IOWriteBytes},
		{&current.IOWriteOperations, &baseline.IOWriteOperations},
		{&current.IODiscardBytes, &baseline.IODiscardBytes},
		{&current.IODiscardOperations, &baseline.IODiscardOperations},
		{&current.IOPressureSomeNanos, &baseline.IOPressureSomeNanos},
		{&current.IOPressureFullNanos, &baseline.IOPressureFullNanos},
		{&current.CPUPressureSomeNanos, &baseline.CPUPressureSomeNanos},
		{&current.CPUPressureFullNanos, &baseline.CPUPressureFullNanos},
		{&current.MemoryPressureSomeNanos, &baseline.MemoryPressureSomeNanos},
		{&current.MemoryPressureFullNanos, &baseline.MemoryPressureFullNanos},
	} {
		*field.current = max(*field.current-*field.baseline, 0)
	}
	return current
}

// readMetrics returns the cumulative counters of the slot subgroup dir, with
// the memory peak read from memoryPeak, dir's memory.peak, and with
// wallTimeNanos as the wall time.
func readMetrics(dir string, memoryPeak io.ReaderAt, wallTimeNanos int64) (actionmetrics.Telemetry, error) {
	// Identify the subgroup, and find out whether processes remain in it.
	// Read this first: if none remain, the counters below are final, and if
	// some do, Close doesn't reuse the slot, whose counters can still grow.
	telemetry := actionmetrics.Telemetry{WallTimeNanos: wallTimeNanos}
	var stat unix.Stat_t
	if err := unix.Stat(dir, &stat); err != nil {
		return actionmetrics.Telemetry{}, fmt.Errorf("stat action cgroup: %w", err)
	}
	telemetry.CgroupID = stat.Ino
	var err error
	if telemetry.ProcessesRemainingAfterWait, err = processesRemain(dir, exitWaitTimeout); err != nil {
		return actionmetrics.Telemetry{}, err
	}

	// Read the CPU time, which cpu.stat has in microseconds.
	cpu, err := readKeyValues(filepath.Join(dir, "cpu.stat"))
	if err != nil {
		return actionmetrics.Telemetry{}, err
	}
	telemetry.CPUUsageNanos = cpu["usage_usec"] * 1000
	telemetry.CPUUserNanos = cpu["user_usec"] * 1000
	telemetry.CPUSystemNanos = cpu["system_usec"] * 1000
	telemetry.CPUThrottledNanos = cpu["throttled_usec"] * 1000

	// Read the stall times.
	for _, pressure := range []struct {
		file       string
		some, full *int64
	}{
		{"cpu.pressure", &telemetry.CPUPressureSomeNanos, &telemetry.CPUPressureFullNanos},
		{"io.pressure", &telemetry.IOPressureSomeNanos, &telemetry.IOPressureFullNanos},
		{"memory.pressure", &telemetry.MemoryPressureSomeNanos, &telemetry.MemoryPressureFullNanos},
	} {
		if *pressure.some, *pressure.full, err = readPressure(filepath.Join(dir, pressure.file)); err != nil {
			return actionmetrics.Telemetry{}, err
		}
	}

	// Read the block I/O.
	ioCounters, err := readIOStat(filepath.Join(dir, "io.stat"))
	if err != nil {
		return actionmetrics.Telemetry{}, err
	}
	telemetry.IOReadBytes = ioCounters["rbytes"]
	telemetry.IOReadOperations = ioCounters["rios"]
	telemetry.IOWriteBytes = ioCounters["wbytes"]
	telemetry.IOWriteOperations = ioCounters["wios"]
	telemetry.IODiscardBytes = ioCounters["dbytes"]
	telemetry.IODiscardOperations = ioCounters["dios"]

	// Read the peaks.
	if telemetry.MemoryPeakBytes, err = readMemoryPeak(memoryPeak); err != nil {
		return actionmetrics.Telemetry{}, err
	}
	if telemetry.PIDsPeak, err = readSingleInt(filepath.Join(dir, "pids.peak")); err != nil {
		return actionmetrics.Telemetry{}, err
	}
	return telemetry, nil
}

// readSelfCgroup returns the path of the calling process's cgroup in the
// cgroup v2 hierarchy, such as "/user.slice/user-1000.slice".
func readSelfCgroup() (string, error) {
	f, err := os.Open("/proc/self/cgroup")
	if err != nil {
		return "", err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		// The cgroup v2 hierarchy has ID 0 and no controller list.
		if path, ok := strings.CutPrefix(scanner.Text(), "0::"); ok {
			return path, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	return "", errors.New("no cgroup v2 entry in /proc/self/cgroup")
}

// hasControllers reports whether the controller list in the file at path,
// such as cgroup.controllers, names every controller in required.
func hasControllers(path string, required []string) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	have := strings.Fields(string(data))
	for _, controller := range required {
		if !slices.Contains(have, controller) {
			return false, nil
		}
	}
	return true, nil
}

// readKeyValues returns the integers of the flat-keyed file at path, which
// has one "key value" pair per line, such as cpu.stat.
func readKeyValues(path string) (map[string]int64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	values := make(map[string]int64)
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("parse %s line %q", filepath.Base(path), strings.TrimSpace(line))
		}
		value, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse %s %s: %w", filepath.Base(path), fields[0], err)
		}
		values[fields[0]] = value
	}
	return values, nil
}

// ioStatKeys are the keys of io.stat that readIOStat sums. Other keys, such
// as those of the iocost controller, can have non-integer values.
var ioStatKeys = []string{"rbytes", "wbytes", "rios", "wios", "dbytes", "dios"}

// readIOStat returns the sum over the devices of each counter of the io.stat
// file at path that ioStatKeys names. Each line of the file holds the
// counters of one device, such as "8:0 rbytes=1024 wbytes=0 rios=1 ...".
func readIOStat(path string) (map[string]int64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read io.stat: %w", err)
	}
	values := make(map[string]int64)
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if !strings.Contains(fields[0], ":") {
			return nil, fmt.Errorf("parse io.stat device in %q", strings.TrimSpace(line))
		}
		for _, field := range fields[1:] {
			name, raw, ok := strings.Cut(field, "=")
			if !ok {
				return nil, fmt.Errorf("parse io.stat field %q", field)
			}
			if !slices.Contains(ioStatKeys, name) {
				continue
			}
			value, err := strconv.ParseInt(raw, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("parse io.stat field %q: %w", field, err)
			}
			values[name] += value
		}
	}
	return values, nil
}

// readPressure returns the total "some" and "full" stall times in the
// pressure file at path, such as io.pressure, in nanoseconds. Its lines look
// like "some avg10=0.00 avg60=0.00 avg300=0.00 total=1234", with the total
// in microseconds.
func readPressure(path string) (someNanos, fullNanos int64, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		var out *int64
		switch fields[0] {
		case "some":
			out = &someNanos
		case "full":
			out = &fullNanos
		default:
			continue
		}
		for _, field := range fields[1:] {
			if raw, ok := strings.CutPrefix(field, "total="); ok {
				value, err := strconv.ParseInt(raw, 10, 64)
				if err != nil {
					return 0, 0, fmt.Errorf("parse %s total: %w", filepath.Base(path), err)
				}
				*out = value * 1000
				break
			}
		}
	}
	return someNanos, fullNanos, nil
}

// readSingleInt returns the integer in the single-value file at path, such
// as pids.peak.
func readSingleInt(path string) (int64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	value, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse %s: %w", filepath.Base(path), err)
	}
	return value, nil
}

// readMemoryPeak returns the integer in memoryPeak, an open memory.peak. It
// reads from offset 0, which makes the kernel generate the value afresh.
func readMemoryPeak(memoryPeak io.ReaderAt) (int64, error) {
	buf := make([]byte, 32)
	n, err := memoryPeak.ReadAt(buf, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, fmt.Errorf("read memory.peak: %w", err)
	}
	value, err := strconv.ParseInt(strings.TrimSpace(string(buf[:n])), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse memory.peak: %w", err)
	}
	return value, nil
}

// processesRemain reports whether processes remain in the slot subgroup dir
// after the wait for the action's process. Tasks that are only exiting count
// only if they are still in dir after timeout. It returns false only once dir
// has no tasks left, so that counters read afterwards are final.
func processesRemain(dir string, timeout time.Duration) (bool, error) {
	// Check whether dir has tasks at all.
	populated, err := readPopulated(dir)
	if err != nil || !populated {
		return false, err
	}

	// A process that cgroup.procs lists remains. Exiting tasks can keep dir
	// populated without being listed. Since Linux 6.19, a task leaves its
	// cgroup only at its final context switch, which can come after its
	// parent has reaped it. Since Linux 7.0, cgroup.procs hides a process
	// once all of its threads have begun to exit.
	procs, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
	if err != nil {
		return false, fmt.Errorf("read cgroup.procs: %w", err)
	}
	if strings.TrimSpace(string(procs)) != "" {
		return true, nil
	}

	// Wait for the exiting tasks to leave. cgroup.procs lists only dir's own
	// processes, so one in a descendant cgroup, which an action can create,
	// counts as remaining too, but only once the wait times out.
	return waitUnpopulated(dir, timeout)
}

// readPopulated reports whether the cgroup dir or one of its descendants has
// processes, from its cgroup.events.
func readPopulated(dir string) (bool, error) {
	values, err := readKeyValues(filepath.Join(dir, "cgroup.events"))
	if err != nil {
		return false, err
	}
	return values["populated"] != 0, nil
}
