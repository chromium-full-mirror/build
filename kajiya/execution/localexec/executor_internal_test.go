// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution/model"
)

// DefaultMaxParallelismForTest returns the action concurrency that New
// chooses if the caller doesn't.
func DefaultMaxParallelismForTest() int {
	return defaultMaxParallelism()
}

// TestDeleteSandbox_WithoutWorkDir checks that deleteSandbox removes a
// sandbox that has no overlayfs work/ directory.
func TestDeleteSandbox_WithoutWorkDir(t *testing.T) {
	// Create a sandbox with a file in it but no work/ directory.
	dir := filepath.Join(t.TempDir(), "sandbox")
	if err := os.MkdirAll(filepath.Join(dir, "root"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "root", "out.txt"), []byte("out"), 0644); err != nil {
		t.Fatal(err)
	}

	// Delete it.
	deleteSandbox(dir)
	if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Lstat(sandbox) after deleteSandbox: err = %v, want %v", err, fs.ErrNotExist)
	}
}

// TestDeleteSandbox_RestrictedDir checks that deleteSandbox removes a
// sandbox containing a non-empty directory that its owner lacks some
// permissions on.
func TestDeleteSandbox_RestrictedDir(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode fs.FileMode
	}{
		{name: "no_permissions", mode: 0000},
		{name: "not_readable", mode: 0300},
		{name: "not_writable", mode: 0500},
		{name: "not_searchable", mode: 0600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Create a sandbox with a file in a directory, then restrict the
			// directory.
			dir := filepath.Join(t.TempDir(), "sandbox")
			restricted := filepath.Join(dir, "root", "out")
			if err := os.MkdirAll(restricted, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(restricted, "out.txt"), []byte("out"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(restricted, tc.mode); err != nil {
				t.Fatal(err)
			}
			// Runs before t.TempDir's cleanup, which would fail on whatever
			// deleteSandbox leaves behind.
			t.Cleanup(func() { _ = os.Chmod(restricted, 0700) })

			// Delete it.
			deleteSandbox(dir)
			if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("Lstat(sandbox) after deleteSandbox: err = %v, want %v", err, fs.ErrNotExist)
			}
		})
	}
}

// TestExecuteTimeoutKillsSubprocessesWithoutNsjail checks that a timed-out
// action run without nsjail kills its whole process group rather than hanging
// on an orphaned child holding stdout open.
func TestExecuteTimeoutKillsSubprocessesWithoutNsjail(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix sh and sleep")
	}

	// Construct a Files-strategy executor directly so the test runs even on
	// Linux hosts without nsjail in PATH.
	cas, err := blobstore.New(t.Context(), filepath.Join(t.TempDir(), "cas"))
	if err != nil {
		t.Fatalf("blobstore.New: %v", err)
	}
	executor := &Executor{
		cas:             cas,
		sandboxBase:     t.TempDir(),
		sandboxStrategy: Files,
		allowHostFS:     true,
		defaultTimeout:  time.Minute,
	}

	// Store an action whose shell spawns a long-lived child holding stdout.
	putMsg := func(m proto.Message) *repb.Digest {
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatalf("proto.Marshal: %v", err)
		}
		d, err := cas.Put(digest.SHA256, b)
		if err != nil {
			t.Fatalf("cas.Put: %v", err)
		}
		return d.Proto()
	}
	actionDigest, err := digest.SHA256.FromProto(putMsg(&repb.Action{
		CommandDigest:   putMsg(&repb.Command{Arguments: []string{"/bin/sh", "-c", "sleep 600 & wait"}}),
		InputRootDigest: putMsg(&repb.Directory{}),
		Timeout:         durationpb.New(150 * time.Millisecond),
	}))
	if err != nil {
		t.Fatalf("FromProto: %v", err)
	}
	action, err := model.LoadAction(digest.SHA256, actionDigest, cas)
	if err != nil {
		t.Fatalf("LoadAction: %v", err)
	}

	// Execute should time out promptly instead of waiting for sleep.
	start := time.Now()
	_, err = executor.Execute(action)
	elapsed := time.Since(start)
	if _, ok := errors.AsType[*model.TimeoutError](err); !ok {
		t.Fatalf("Execute: err = %v, want *model.TimeoutError", err)
	}
	if elapsed > 3*time.Second {
		t.Errorf("Execute took %v, want prompt timeout after 150ms", elapsed)
	}
}

// TestBuildNsjailConfig_AllowNetwork checks that nsjail gets
// clone_newnet: false, which keeps the action in the host's network
// namespace, if and only if the executor allows network access.
func TestBuildNsjailConfig_AllowNetwork(t *testing.T) {
	for _, tc := range []struct {
		name         string
		allowNetwork bool
	}{
		{name: "allowed", allowNetwork: true},
		{name: "isolated", allowNetwork: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &Executor{nsjailPath: "/usr/bin/nsjail", allowNetwork: tc.allowNetwork}
			cfg := e.buildNsjailConfig(&Sandbox{}, "", &model.Action{Args: []string{"/bin/true"}}, "")
			if got, want := slices.Contains(cfg, "clone_newnet: false"), tc.allowNetwork; got != want {
				t.Errorf("config contains clone_newnet: false = %t, want %t; config: %q", got, want, cfg)
			}
		})
	}
}

// TestCommandResultWithoutProcessState checks that the result of a command
// that never started keeps its output and its virtual execution duration,
// and has no resource usage or telemetry.
func TestCommandResultWithoutProcessState(t *testing.T) {
	result := commandResult(nil, bytes.NewBufferString("out"), bytes.NewBufferString("err"), time.Second, nil)
	if got, want := result.GetExitCode(), int32(-1); got != want {
		t.Errorf("ExitCode = %d, want %d", got, want)
	}
	if got, want := string(result.GetStdoutRaw()), "out"; got != want {
		t.Errorf("StdoutRaw = %q, want %q", got, want)
	}
	if got, want := result.GetExecutionMetadata().GetVirtualExecutionDuration().AsDuration(), time.Second; got != want {
		t.Errorf("VirtualExecutionDuration = %v, want %v", got, want)
	}
	if got := result.GetExecutionMetadata().GetAuxiliaryMetadata(); got != nil {
		t.Errorf("AuxiliaryMetadata = %v, want nil", got)
	}
}

// TestIsActionCgroupStartBlocked checks that ENOSYS, EPERM, and EACCES trigger
// fallback to running without cgroups while other errors do not.
func TestIsActionCgroupStartBlocked(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "enosys", err: syscall.ENOSYS, want: true},
		{name: "eperm", err: syscall.EPERM, want: true},
		{name: "eacces", err: syscall.EACCES, want: true},
		{name: "wrapped_eperm", err: fmt.Errorf("fork/exec: %w", syscall.EPERM), want: true},
		{name: "enoent", err: syscall.ENOENT, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isActionCgroupStartBlocked(tc.err); got != tc.want {
				t.Errorf("isActionCgroupStartBlocked(%v) = %t, want %t", tc.err, got, tc.want)
			}
		})
	}
}
