// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build linux

package actioncgroup

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestParseSessionName checks that parseSessionName reads the PID namespace
// and the PID back from a name that sessionName returned, and rejects other
// names, so that NewSession leaves their cgroups alone.
func TestParseSessionName(t *testing.T) {
	for _, tc := range []struct {
		name          string
		input         string
		wantOK        bool
		wantNamespace uint64
		wantPID       int
	}{
		{name: "session_name", input: sessionName(4026531836, 4242, 7), wantOK: true, wantNamespace: 4026531836, wantPID: 4242},
		{name: "other_prefix", input: "app-kajiya.4026531836.4242.7"},
		{name: "without_namespace", input: "kajiya-actions.4242.7"},
		{name: "extra_field", input: "kajiya-actions.4026531836.4242.7.1"},
		{name: "non_numeric_pid", input: "kajiya-actions.4026531836.pid.7"},
		{name: "signed_pid", input: "kajiya-actions.4026531836.+4242.7"},
		{name: "zero_pid", input: "kajiya-actions.4026531836.0.7"},
		{name: "pid_out_of_range", input: "kajiya-actions.4026531836.2147483648.7"},
		{name: "empty_session_number", input: "kajiya-actions.4026531836.4242."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			namespace, pid, ok := parseSessionName(tc.input)
			if got, want := ok, tc.wantOK; got != want {
				t.Fatalf("parseSessionName(%q) ok = %t, want %t", tc.input, got, want)
			}
			if got, want := namespace, tc.wantNamespace; got != want {
				t.Errorf("parseSessionName(%q) namespace = %d, want %d", tc.input, got, want)
			}
			if got, want := pid, tc.wantPID; got != want {
				t.Errorf("parseSessionName(%q) pid = %d, want %d", tc.input, got, want)
			}
		})
	}
}

// fakeCgroup describes a cgroup in a fake cgroup hierarchy for
// TestNewSessionParent.
type fakeCgroup struct {
	// delegates reports whether the cgroup enables the required controllers
	// for its children.
	delegates bool

	// readOnly makes the cgroup's cgroup.subtree_control unwritable, as in a
	// cgroup that the process may not change.
	readOnly bool
}

// TestNewSessionParent checks which cgroup NewSession creates the session
// subtree in, and that it never goes above the nearest service or scope unit's
// cgroup that contains the process's, in fake cgroup hierarchies.
func TestNewSessionParent(t *testing.T) {
	const userService = "/user.slice/user-1000.slice/user@1000.service"
	for _, tc := range []struct {
		name    string
		self    string
		cgroups map[string]fakeCgroup
		// want is the parent of the session, or "" for no session.
		want string
	}{
		{
			name: "service_subgroup",
			self: "/system.slice/kajiya.service/worker",
			cgroups: map[string]fakeCgroup{
				"/system.slice":                {delegates: true},
				"/system.slice/kajiya.service": {delegates: true},
			},
			want: "/system.slice/kajiya.service",
		},
		{
			name: "service_without_delegation",
			self: "/system.slice/kajiya.service",
			cgroups: map[string]fakeCgroup{
				"/system.slice": {delegates: true},
			},
		},
		{
			name: "service_subgroup_without_delegation",
			self: "/system.slice/kajiya.service/worker",
			cgroups: map[string]fakeCgroup{
				"/system.slice":                {delegates: true},
				"/system.slice/kajiya.service": {},
			},
		},
		{
			name: "supervisor_that_fails_to_delegate",
			self: "/system.slice/kajiya.service/supervisor",
			cgroups: map[string]fakeCgroup{
				"/system.slice":                {delegates: true},
				"/system.slice/kajiya.service": {readOnly: true},
			},
		},
		{
			name: "supervisor",
			self: "/system.slice/kajiya.service/supervisor",
			cgroups: map[string]fakeCgroup{
				"/system.slice/kajiya.service": {},
			},
			want: "/system.slice/kajiya.service",
		},
		{
			name: "terminal_scope_in_user_session",
			self: userService + "/app.slice/vte-spawn-1.scope",
			cgroups: map[string]fakeCgroup{
				"/user.slice/user-1000.slice": {delegates: true},
				userService:                   {delegates: true},
				userService + "/app.slice":    {delegates: true},
			},
		},
		{
			name: "scope_subgroup",
			self: userService + "/app.slice/kajiya.scope/worker",
			cgroups: map[string]fakeCgroup{
				userService + "/app.slice":              {delegates: true},
				userService + "/app.slice/kajiya.scope": {delegates: true},
			},
			want: userService + "/app.slice/kajiya.scope",
		},
		{
			name: "scope_subgroup_without_delegation",
			self: userService + "/app.slice/kajiya.scope/worker",
			cgroups: map[string]fakeCgroup{
				userService + "/app.slice":              {delegates: true},
				userService + "/app.slice/kajiya.scope": {},
			},
		},
		{
			name: "scope_supervisor",
			self: userService + "/app.slice/kajiya.scope/supervisor",
			cgroups: map[string]fakeCgroup{
				userService + "/app.slice/kajiya.scope": {},
			},
			want: userService + "/app.slice/kajiya.scope",
		},
		{
			name: "login_session_scope",
			self: "/user.slice/user-1000.slice/session-1.scope",
			cgroups: map[string]fakeCgroup{
				"/user.slice/user-1000.slice": {delegates: true},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Build the hierarchy. Every cgroup on the way from the
			// process's to the root has the required controllers and no
			// processes, and enables controllers as the case says.
			root := t.TempDir()
			for dir := tc.self; ; dir = filepath.Dir(dir) {
				cg := tc.cgroups[dir]
				path := filepath.Join(root, dir)
				if err := os.MkdirAll(path, 0o755); err != nil {
					t.Fatal(err)
				}
				subtree := ""
				if cg.delegates {
					subtree = "cpu io memory pids"
				}
				for name, content := range map[string]string{
					"cgroup.controllers":     "cpu io memory pids",
					"cgroup.procs":           "",
					"cgroup.subtree_control": subtree,
				} {
					if err := os.WriteFile(filepath.Join(path, name), []byte(content), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				if cg.readOnly {
					if os.Geteuid() == 0 {
						t.Skip("root can write a read-only file")
					}
					if err := os.Chmod(filepath.Join(path, "cgroup.subtree_control"), 0o444); err != nil {
						t.Fatal(err)
					}
				}
				if dir == "/" {
					break
				}
			}

			// Create a session, and check where.
			var got string
			_, err := newSession(root, tc.self, func(parent string) (*Session, error) {
				got = parent
				return &Session{dir: filepath.Join(parent, "session")}, nil
			})
			if tc.want == "" {
				if !errors.Is(err, ErrUnavailable) {
					t.Errorf("newSession error = %v, want ErrUnavailable", err)
				}
				if got != "" {
					t.Errorf("newSession created a session under %s, want none", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("newSession: %v", err)
			}
			if want := filepath.Join(root, tc.want); got != want {
				t.Errorf("newSession created a session under %s, want %s", got, want)
			}
		})
	}
}

// TestNewSessionRejectsCgroupOutsideNamespace checks that NewSession reports
// no session, instead of searching forever, for a process whose cgroup lies
// outside its cgroup namespace, as /proc/self/cgroup shows it after a
// migration out of the namespace's root.
func TestNewSessionRejectsCgroupOutsideNamespace(t *testing.T) {
	for _, self := range []string{"/../container_id2", "/../../other.service/worker"} {
		t.Run(filepath.Base(self), func(t *testing.T) {
			// Look for a session in a goroutine, so that a search that
			// doesn't end fails the test.
			root := t.TempDir()
			errc := make(chan error, 1)
			go func() {
				_, err := newSession(root, self, func(parent string) (*Session, error) {
					t.Errorf("newSession created a session under %s, want none", parent)
					return &Session{dir: filepath.Join(parent, "session")}, nil
				})
				errc <- err
			}()

			// Check that it ends without a session.
			select {
			case err := <-errc:
				if !errors.Is(err, ErrUnavailable) {
					t.Errorf("newSession(%q) error = %v, want ErrUnavailable", self, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("newSession(%q) didn't return", self)
			}
		})
	}
}

// TestSessionCloseDoesNotBlockActionClose verifies that Session.Close releases
// s.mu while waiting for unremoved slots to drain so active actions can close.
func TestSessionCloseDoesNotBlockActionClose(t *testing.T) {
	// Build a fake session with one stuck unremoved slot and one active slot.
	sessionDir := filepath.Join(t.TempDir(), "session")
	stuckDir := filepath.Join(sessionDir, "action-1")
	activeDir := filepath.Join(sessionDir, "action-2")
	for _, dir := range []string{stuckDir, activeDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stuckEvents := filepath.Join(stuckDir, "cgroup.events")
	if err := os.WriteFile(stuckEvents, []byte("populated 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stuckSlot := &slot{dir: stuckDir, dirFD: -1}
	activeSlot := &slot{dir: activeDir, dirFD: -1}
	sess := &Session{
		dir:       sessionDir,
		slots:     []*slot{activeSlot},
		unremoved: []*slot{stuckSlot},
	}
	// metricsCollected=true lets Action.Close skip reading cgroup.events so
	// activeDir stays empty for rmdir on a non-cgroupfs filesystem.
	action := &Action{session: sess, slot: activeSlot, metricsCollected: true}

	// Start Session.Close, which will wait for stuckDir to drain.
	closeErr := make(chan error, 1)
	go func() {
		closeErr <- sess.Close()
	}()
	deadline := time.Now().Add(time.Second)
	for {
		sess.mu.Lock()
		closed := sess.closed
		sess.mu.Unlock()
		if closed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Session.Close did not mark session closed")
		}
		time.Sleep(time.Millisecond)
	}

	// Action.Close must complete promptly while Session.Close is still waiting.
	actionErr := make(chan error, 1)
	go func() {
		actionErr <- action.Close()
	}()
	select {
	case err := <-actionErr:
		if err != nil {
			t.Fatalf("Action.Close: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Action.Close blocked while Session.Close waited on unremoved slot")
	}
	select {
	case err := <-closeErr:
		t.Fatalf("Session.Close returned prematurely before stuck slot drained: %v", err)
	default:
	}

	// Remove stuckEvents to unblock waitUnpopulated and empty stuckDir for rmdir.
	if err := os.Remove(stuckEvents); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-closeErr:
		if err != nil {
			t.Fatalf("Session.Close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Session.Close did not finish after stuck slot drained")
	}
	if _, err := os.Stat(sessionDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("sessionDir stat after Close = %v, want ErrNotExist", err)
	}
}
