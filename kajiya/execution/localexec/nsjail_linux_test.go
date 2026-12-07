// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"go.chromium.org/build/kajiya/execution/model"
)

// TestNsjailRunsImageOnLockedMount checks that nsjail runs an action with
// the arguments of nsjailArgs and the configuration of buildNsjailConfig when
// the image lies on a nosuid,nodev tmpfs mounted in an outer user namespace,
// whose flags nsjail's user namespace can't clear. nsjail's read-only
// remount of the root fails there with EPERM. It also checks that the action
// can't write to the image root, which every action on the image shares.
func TestNsjailRunsImageOnLockedMount(t *testing.T) {
	skipUnlessNsjailWorks(t)
	if _, err := exec.LookPath("mount"); err != nil {
		t.Skip("mount not found in PATH")
	}

	// Build the nsjail command line that runs /bin/probe in the image, with
	// its working directory at /build/work.
	nsjailPath, err := exec.LookPath("nsjail")
	if err != nil {
		t.Fatalf("LookPath(nsjail): %v", err)
	}
	dir := t.TempDir()
	mnt := filepath.Join(dir, "mnt")
	if err := os.Mkdir(mnt, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	imageDir := filepath.Join(mnt, "image")
	e := &Executor{nsjailPath: nsjailPath}
	action := &model.Action{Args: []string{"/bin/probe"}, InputRootAbsolutePath: "/build/work"}
	configPath := filepath.Join(dir, "nsjail.cfg")
	if err := os.WriteFile(configPath, []byte(strings.Join(e.buildNsjailConfig(&Sandbox{}, imageDir, action, ""), "\n")), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	args := append(e.nsjailArgs(configPath), action.Args...)

	// Build the probe, a program that prints its working directory and then
	// the error of creating a file in /, without needing a C library, which
	// the image doesn't have.
	probePath := filepath.Join(dir, "probe")
	const probeSource = `package main

import (
	"fmt"
	"os"
)

func main() {
	wd, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	fmt.Println(wd)
	fmt.Println(os.WriteFile("/probe", nil, 0o644))
}
`
	if err := os.WriteFile(probePath, buildStaticProgram(t, probeSource), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// In a new user and mount namespace, mount a nosuid,nodev tmpfs, create
	// the image with every mount point on it, and run the command line.
	// Exit code 77 means that the tmpfs can't be mounted.
	const script = `mount -t tmpfs -o nosuid,nodev tmpfs "$1" || exit 77
mkdir -p "$2/bin" "$2/build/work" "$2/dev" "$2/proc" "$2/tmp" && cp "$3" "$2/bin/probe" || exit 1
shift 3
exec "$@"`
	cmd := exec.Command("/bin/sh", append([]string{"-c", script, "sh", mnt, imageDir, probePath}, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Skipf("can't start a process in a new user namespace: %v", err)
	}
	err = cmd.Wait()

	// Check that the action ran in its working directory and that creating
	// a file in the image root failed because the root is read-only.
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && exitErr.ExitCode() == 77 {
		t.Skipf("can't mount a tmpfs in a user namespace: %s", bytes.TrimSpace(stderr.Bytes()))
	}
	if err != nil {
		t.Fatalf("nsjail: %v, stderr: %s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	if got, want := stdout.String(), "/build/work\nopen /probe: read-only file system\n"; got != want {
		t.Errorf("probe output = %q, want %q (working directory, error of creating a file in /)", got, want)
	}
}
