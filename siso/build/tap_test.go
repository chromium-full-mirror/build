// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/golang/glog"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/execute"
	pb "go.chromium.org/build/siso/execute/proto"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
	"go.chromium.org/build/siso/reapi/reapitest"
)

func init() {
	glog.Infof("create log file before setting TMPDIR")
}

func setTapResult(cmd *execute.Cmd, reads, writes, deletes []string) error {
	tapData := &pb.TapResult{
		Reads:   reads,
		Writes:  writes,
		Deletes: deletes,
	}
	any, err := anypb.New(tapData)
	if err != nil {
		return err
	}
	res := &rpb.ActionResult{
		ExecutionMetadata: &rpb.ExecutedActionMetadata{
			AuxiliaryMetadata: []*anypb.Any{any},
		},
	}
	cmd.SetActionResult(res, false)
	return nil
}

func setupDirForTapTest(t *testing.T) (string, string) {
	tmpdir := t.TempDir()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmpdir)
	t.Setenv("TMP", tmpdir)
	if path.New(dir).HasPrefix(path.New(tmpdir)) {
		t.Fatalf("dir=%q under TMPDIR=%q", dir, tmpdir)
	}
	wsDir := filepath.Join(dir, "workspace")
	if err := os.MkdirAll(wsDir, 0755); err != nil {
		t.Fatal(err)
	}
	customTmpDir := filepath.Join(dir, "workspace/out/soong/.temp")
	if err := os.MkdirAll(customTmpDir, 0755); err != nil {
		t.Fatal(err)
	}
	return dir, tmpdir
}

func TestTapCanonicalizeCmd_NoTapData(t *testing.T) {
	ctx := t.Context()
	dir, _ := setupDirForTapTest(t)
	wsDir := filepath.Join(dir, "workspace")

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)
	err = hfs.WaitReady(ctx)
	if err != nil {
		t.Fatal(err)
	}

	b := &Builder{
		hashFS: hfs,
		path:   NewPath(wsDir, "out/siso"),
	}

	cmd := &execute.Cmd{
		WorkspaceRoot: wsDir,
	}

	err = b.tapCanonicalizeCmd(ctx, cmd)
	if err == nil {
		t.Errorf("tapCanonicalizeCmd(cmd) = nil; want error")
	}
}

func TestTapCanonicalizeCmd(t *testing.T) {
	ctx := t.Context()
	dir, tmpDir := setupDirForTapTest(t)
	wsDir := filepath.Join(dir, "workspace")

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	setupFile := func(root, rel string) string {
		t.Helper()
		abs := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte("content"), 0644); err != nil {
			t.Fatal(err)
		}
		return abs
	}
	setupDir := func(root, rel string) string {
		t.Helper()
		abs := filepath.Join(root, rel)
		if err := os.MkdirAll(abs, 0755); err != nil {
			t.Fatal(err)
		}
		return abs
	}

	b := &Builder{
		hashFS: hfs,
		path:   NewPath(wsDir, "out/siso"),
	}

	existingInput := setupFile(wsDir, "input_existing.h")
	newInput := setupFile(wsDir, "input_new.h")
	nonExistentInput := filepath.Join(wsDir, "input_nonexistent.h")
	outsideInput := setupFile(tmpDir, "outside_input.h")

	existingOutput := setupFile(wsDir, "out/siso/output_existing.o")
	newOutput := setupFile(wsDir, "out/siso/output_new.o")
	dirOutput := setupDir(wsDir, "out/siso/output_dir")

	toDeleteFile := setupFile(wsDir, "to_delete.txt")

	// Cache toDeleteFile in hashFS first
	_, err = hfs.Stat(ctx, wsDir, path.New("to_delete.txt"))
	if err != nil {
		t.Fatalf("hfs.Stat to_delete.txt failed: %v", err)
	}

	// Remove toDeleteFile from disk to simulate action deletion
	if err := os.Remove(toDeleteFile); err != nil {
		t.Fatal(err)
	}

	cmd := &execute.Cmd{
		WorkspaceRoot: wsDir,
		Inputs:        []path.Path{path.New("input_existing.h")},
		Outputs:       []path.Path{path.New("out/siso/output_existing.o")},
	}

	err = setTapResult(cmd,
		[]string{existingInput, newInput, nonExistentInput, outsideInput},
		[]string{existingOutput, newOutput, dirOutput},
		[]string{toDeleteFile},
	)
	if err != nil {
		t.Fatal(err)
	}

	err = b.tapCanonicalizeCmd(ctx, cmd)
	if err != nil {
		t.Fatalf("tapCanonicalizeCmd returned error: %v", err)
	}

	if !cmd.Pure {
		t.Errorf("cmd.Pure = false; want true")
	}

	wantInputs := []path.Path{path.New("input_existing.h"), path.New("input_new.h")}
	if !slices.Equal(cmd.Inputs, wantInputs) {
		t.Errorf("cmd.Inputs = %v; want %v", cmd.Inputs, wantInputs)
	}

	wantOutputs := []path.Path{path.New("out/siso/output_existing.o"), path.New("out/siso/output_new.o")}
	if !slices.Equal(cmd.Outputs, wantOutputs) {
		t.Errorf("cmd.Outputs = %v; want %v", cmd.Outputs, wantOutputs)
	}

	wantOutputDirs := []path.Path{path.New("out/siso/output_dir")}
	if !slices.Equal(cmd.OutputDirs, wantOutputDirs) {
		t.Errorf("cmd.OutputDirs = %v; want %v", cmd.OutputDirs, wantOutputDirs)
	}

	// Verify to_delete.txt is forgotten from hashFS and returns ErrNotExist
	_, err = hfs.Stat(ctx, wsDir, path.New("to_delete.txt"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("hfs.Stat(to_delete.txt) = %v; want %v after forget", err, fs.ErrNotExist)
	}
}

func TestTapCanonicalizeCmd_IgnoreOSTMPDIR(t *testing.T) {
	ctx := t.Context()
	dir, _ := setupDirForTapTest(t)
	wsDir := filepath.Join(dir, "workspace")
	customTmpDir := filepath.Join(dir, "workspace/out/soong/.temp")
	t.Setenv("TMPDIR", customTmpDir)
	t.Setenv("TMP", customTmpDir)

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)
	err = hfs.WaitReady(ctx)
	if err != nil {
		t.Fatal(err)
	}

	setupFile := func(abs string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte("content"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	wsInput := filepath.Join(wsDir, "input.h")
	setupFile(wsInput)

	tmpRead := filepath.Join(os.TempDir(), "tmp_read.h")
	setupFile(tmpRead)
	defer os.Remove(tmpRead)

	customTmpRead := filepath.Join(customTmpDir, "custom_tmp_read.h")
	setupFile(customTmpRead)

	customTmpWrite := filepath.Join(customTmpDir, "custom_tmp_write.o")
	setupFile(customTmpWrite)

	b := &Builder{
		hashFS: hfs,
		path:   NewPath(wsDir, "out/siso"),
	}

	cmd := &execute.Cmd{
		WorkspaceRoot: wsDir,
	}

	err = setTapResult(cmd,
		[]string{wsInput, tmpRead, customTmpRead},
		[]string{customTmpWrite},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	err = b.tapCanonicalizeCmd(ctx, cmd)
	if err != nil {
		t.Fatalf("tapCanonicalizeCmd returned error: %v", err)
	}

	wantInputs := []path.Path{path.New("input.h")}
	if !slices.Equal(cmd.Inputs, wantInputs) {
		t.Errorf("cmd.Inputs = %v; want %v (tmp reads should be ignored)", cmd.Inputs, wantInputs)
	}

	if len(cmd.Outputs) != 0 {
		t.Errorf("cmd.Outputs = %v; want empty (tmp writes should be ignored)", cmd.Outputs)
	}
}

func TestTapCanonicalizeCmd_IgnoreCmdEnvTMPDIR(t *testing.T) {
	ctx := t.Context()
	dir, _ := setupDirForTapTest(t)
	wsDir := filepath.Join(dir, "workspace")
	customTmpDir := filepath.Join(dir, "workspace/out/soong/.temp")

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)
	err = hfs.WaitReady(ctx)
	if err != nil {
		t.Fatal(err)
	}

	setupFile := func(abs string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte("content"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	wsInput := filepath.Join(wsDir, "input.h")
	setupFile(wsInput)

	tmpRead := filepath.Join(os.TempDir(), "tmp_read.h")
	setupFile(tmpRead)
	defer os.Remove(tmpRead)

	customTmpRead := filepath.Join(customTmpDir, "custom_tmp_read.h")
	setupFile(customTmpRead)

	customTmpWrite := filepath.Join(customTmpDir, "custom_tmp_write.o")
	setupFile(customTmpWrite)

	b := &Builder{
		hashFS: hfs,
		path:   NewPath(wsDir, "out/siso"),
	}

	cmd := &execute.Cmd{
		WorkspaceRoot: wsDir,
		Env:           []string{"TMPDIR=" + customTmpDir},
	}

	err = setTapResult(cmd,
		[]string{wsInput, tmpRead, customTmpRead},
		[]string{customTmpWrite},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	err = b.tapCanonicalizeCmd(ctx, cmd)
	if err != nil {
		t.Fatalf("tapCanonicalizeCmd returned error: %v", err)
	}

	wantInputs := []path.Path{path.New("input.h")}
	if !slices.Equal(cmd.Inputs, wantInputs) {
		t.Errorf("cmd.Inputs = %v; want %v (tmp reads should be ignored)", cmd.Inputs, wantInputs)
	}

	if len(cmd.Outputs) != 0 {
		t.Errorf("cmd.Outputs = %v; want empty (tmp writes should be ignored)", cmd.Outputs)
	}
}

func TestTapCanonicalizeCmd_Symlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink test on windows")
		return
	}

	ctx := t.Context()
	dir, tmpDir := setupDirForTapTest(t)
	wsDir := filepath.Join(dir, "workspace")

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	setupFile := func(rel string) {
		t.Helper()
		abs := filepath.Join(wsDir, rel)
		if err := os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte("content"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	setupSymlink := func(rel, target string) string {
		t.Helper()
		abs := filepath.Join(wsDir, rel)
		if err := os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, abs); err != nil {
			t.Fatal(err)
		}
		return abs
	}

	setupFile("target.h")
	symlinkInput := setupSymlink("symlink.h", "target.h")
	setupFile("dir/target2.h")
	subSymlinkInput := setupSymlink("symlink_sub.h", "dir/target2.h")
	outsideFile := filepath.Join(tmpDir, "outside.h")
	if err := os.WriteFile(outsideFile, []byte("content"), 0644); err != nil {
		t.Fatal(err)
	}
	outsideSymlinkInput := setupSymlink("symlink_outside.h", outsideFile)
	setupFile("src/real.h")
	outputSymlink := setupSymlink("out/siso/gen/link.h", "../../../src/real.h")

	b := &Builder{
		hashFS: hfs,
		path:   NewPath(wsDir, "out/siso"),
	}

	cmd := &execute.Cmd{
		WorkspaceRoot: wsDir,
		Outputs:       []path.Path{path.New("out/siso/gen/link.h")},
	}

	err = setTapResult(cmd,
		[]string{symlinkInput, subSymlinkInput, outsideSymlinkInput, outputSymlink},
		[]string{outputSymlink},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	err = b.tapCanonicalizeCmd(ctx, cmd)
	if err != nil {
		t.Fatalf("tapCanonicalizeCmd returned error: %v", err)
	}

	wantInputs := []path.Path{
		path.New("symlink.h"),
		path.New("target.h"),
		path.New("symlink_sub.h"),
		path.New("dir/target2.h"),
		path.New("symlink_outside.h"),
		path.New("src/real.h"),
	}
	if !slices.Equal(cmd.Inputs, wantInputs) {
		t.Errorf("cmd.Inputs = %v; want %v", cmd.Inputs, wantInputs)
	}

	wantOutputs := []path.Path{
		path.New("out/siso/gen/link.h"),
	}
	if !slices.Equal(cmd.Outputs, wantOutputs) {
		t.Errorf("cmd.Outputs = %v; want %v", cmd.Outputs, wantOutputs)
	}
}

func TestTapCanonicalizeCmd_TapDetectedZero(t *testing.T) {
	dir, tmpDir := setupDirForTapTest(t)
	wsDir := filepath.Join(dir, "workspace")
	customTmpDir := filepath.Join(dir, "workspace/out/soong/.temp")

	setupFile := func(root, rel string) string {
		t.Helper()
		abs := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte("content"), 0644); err != nil {
			t.Fatal(err)
		}
		return abs
	}

	outsideInput := setupFile(tmpDir, "outside_input.h")
	outsideOutput := setupFile(tmpDir, "outside_output.o")
	customTmpInput := setupFile(customTmpDir, "custom_tmp_read.h")
	customTmpOutput := setupFile(customTmpDir, "custom_tmp_write.o")

	for _, tc := range []struct {
		name    string
		env     []string
		reads   []string
		writes  []string
		deletes []string
	}{
		{
			name: "empty",
		},
		{
			name:   "outside_workspace",
			reads:  []string{outsideInput},
			writes: []string{outsideOutput},
		},
		{
			name:   "nonexistent_files",
			reads:  []string{filepath.Join(wsDir, "nonexistent.h")},
			writes: []string{filepath.Join(wsDir, "out/siso/nonexistent.o")},
		},
		{
			name:   "only_tmpdir",
			env:    []string{"TMPDIR=" + customTmpDir},
			reads:  []string{customTmpInput},
			writes: []string{customTmpOutput},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			hfs, err := hashfs.New(ctx, hashfs.Option{})
			if err != nil {
				t.Fatal(err)
			}
			defer hfs.Close(ctx)
			if err := hfs.WaitReady(ctx); err != nil {
				t.Fatal(err)
			}

			b := &Builder{
				hashFS: hfs,
				path:   NewPath(wsDir, "out/siso"),
			}

			cmd := &execute.Cmd{
				WorkspaceRoot: wsDir,
				Env:           tc.env,
			}

			err = setTapResult(cmd, tc.reads, tc.writes, tc.deletes)
			if err != nil {
				t.Fatal(err)
			}

			err = b.tapCanonicalizeCmd(ctx, cmd)
			if err == nil {
				t.Fatalf("tapCanonicalizeCmd returned nil error; want error")
			}
			t.Logf("tapCanonicalizeCmd: %v", err)
			if cmd.Pure {
				t.Errorf("cmd.Pure = true; want false")
			}
		})
	}
}

func TestTapCanonicalizeCmd_OutputDir(t *testing.T) {
	ctx := t.Context()
	dir, _ := setupDirForTapTest(t)
	wsDir := filepath.Join(dir, "workspace")

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	setupFile := func(root, rel string) string {
		t.Helper()
		abs := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte("content"), 0644); err != nil {
			t.Fatal(err)
		}
		return abs
	}

	b := &Builder{
		hashFS: hfs,
		path:   NewPath(wsDir, "out/siso"),
	}

	existingInput := setupFile(wsDir, "input.h")
	existingOutput := setupFile(wsDir, "out/siso/output.o")
	fileInDirOutput := setupFile(wsDir, "out/siso/output_dir/nested/file.txt")
	fileInAuxDirOutput := setupFile(wsDir, "out/siso/aux_dir/log.txt")
	standaloneOutput := setupFile(wsDir, "out/siso/standalone.txt")

	cmd := &execute.Cmd{
		WorkspaceRoot:          wsDir,
		Inputs:                 []path.Path{path.New("input.h")},
		Outputs:                []path.Path{path.New("out/siso/output.o")},
		OutputDirs:             []path.Path{path.New("out/siso/output_dir")},
		AuxiliaryLogOutputDirs: []path.Path{path.New("out/siso/aux_dir")},
	}

	err = setTapResult(cmd,
		[]string{existingInput},
		[]string{existingOutput, fileInDirOutput, fileInAuxDirOutput, standaloneOutput},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	err = b.tapCanonicalizeCmd(ctx, cmd)
	if err != nil {
		t.Fatalf("tapCanonicalizeCmd returned error: %v", err)
	}

	if !cmd.Pure {
		t.Errorf("cmd.Pure = false; want true")
	}

	wantOutputs := []path.Path{path.New("out/siso/output.o"), path.New("out/siso/standalone.txt")}
	if !slices.Equal(cmd.Outputs, wantOutputs) {
		t.Errorf("cmd.Outputs = %v; want %v", cmd.Outputs, wantOutputs)
	}
}

// Regression test for b/570100436:
//   - Declared outputs that unlink-before-write (reported in both Writes and
//     Deletes by rbetap) must retain their CmdHash/EdgeHash recorded by
//     RecordOutputsFromLocal.
//   - Tap-discovered undeclared outputs (whether overwritten in-place, unlinked
//     then recreated, or previously negative-cached as ErrNotExist in HashFS)
//     must be updated from local disk with fresh digests.
//   - Files that were written then deleted during execution (absent on local
//     disk when the command finishes) must be forgotten and excluded from
//     cmd.Outputs.
func TestTapCanonicalizeCmd_UnlinkBeforeWriteAndDiscoveredOutputs(t *testing.T) {
	ctx := t.Context()
	dir, _ := setupDirForTapTest(t)
	wsDir := filepath.Join(dir, "workspace")

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	writeFile := func(rel, content string) string {
		t.Helper()
		abs := filepath.Join(wsDir, rel)
		if err := os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		return abs
	}

	b := &Builder{
		hashFS: hfs,
		path:   NewPath(wsDir, "out/siso"),
	}

	inputAbs := writeFile("input.txt", "input")

	// Pre-populate files from a prior build / prior step in HashFS.
	declaredRel := path.New("out/siso/declared.o")
	declaredAbs := writeFile(string(declaredRel), "old declared")

	discoveredStaleRel := path.New("out/siso/discovered_stale.o")
	discoveredStaleAbs := writeFile(string(discoveredStaleRel), "old stale")

	discoveredRecreatedRel := path.New("out/siso/discovered_recreated.o")
	discoveredRecreatedAbs := writeFile(string(discoveredRecreatedRel), "old recreated")

	tempDeletedRel := path.New("out/siso/temp_deleted.o")
	tempDeletedAbs := writeFile(string(tempDeletedRel), "temp content")

	// Force HashFS to cache the old entries and digests (and a negative entry
	// for discovered_neg.o) before the command runs.
	preExecPaths := []path.Path{declaredRel, discoveredStaleRel, discoveredRecreatedRel, tempDeletedRel}
	if _, err := hfs.Entries(ctx, wsDir, preExecPaths); err != nil {
		t.Fatalf("hfs.Entries(ctx, %q, %v) = _, %v; want _, nil", wsDir, preExecPaths, err)
	}
	discoveredNegRel := path.New("out/siso/discovered_neg.o")
	if fi, err := hfs.Stat(ctx, wsDir, discoveredNegRel); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("hfs.Stat(ctx, %q, %q) = %v, %v; want nil, %v", wsDir, discoveredNegRel, fi, err, fs.ErrNotExist)
	}

	// Simulate command execution on local disk:
	// 1. declared.o is unlinked and recreated with new content.
	writeFile(string(declaredRel), "new declared")
	// 2. discovered_stale.o is overwritten in place (not in Deletes).
	writeFile(string(discoveredStaleRel), "new stale")
	// 3. discovered_recreated.o is unlinked and recreated (in both Writes and Deletes).
	writeFile(string(discoveredRecreatedRel), "new recreated")
	// 4. discovered_neg.o is newly created on disk (in Writes only).
	discoveredNegAbs := writeFile(string(discoveredNegRel), "new neg")
	// 5. temp_deleted.o is written then deleted before the command exits.
	if err := os.Remove(tempDeletedAbs); err != nil {
		t.Fatal(err)
	}

	cmdHash := []byte("declared-cmd-hash")
	edgeHash := []byte("declared-edge-hash")
	cmd := &execute.Cmd{
		WorkspaceRoot:  wsDir,
		WorkDir:        "out/siso",
		Inputs:         []path.Path{path.New("input.txt")},
		Outputs:        []path.Path{declaredRel},
		CmdHash:        cmdHash,
		EdgeHash:       edgeHash,
		EdgeHashOutput: declaredRel,
		HashFS:         hfs,
	}
	cmd.InitOutputs()

	// LocalExec.Run calls RecordOutputsFromLocal before Builder.execLocal calls tapCanonicalizeCmd.
	if err := cmd.RecordOutputsFromLocal(ctx, b.start); err != nil {
		t.Fatalf("cmd.RecordOutputsFromLocal(ctx, %v) = %v; want nil", b.start, err)
	}

	err = setTapResult(cmd,
		[]string{inputAbs},
		[]string{declaredAbs, discoveredStaleAbs, discoveredRecreatedAbs, discoveredNegAbs, tempDeletedAbs},
		[]string{declaredAbs, discoveredRecreatedAbs, tempDeletedAbs},
	)
	if err != nil {
		t.Fatal(err)
	}

	if err := b.tapCanonicalizeCmd(ctx, cmd); err != nil {
		t.Fatalf("b.tapCanonicalizeCmd(ctx, cmd) = %v; want nil", err)
	}

	// 1. Declared output must retain its CmdHash and EdgeHash in HashFS.
	fi, err := hfs.Stat(ctx, wsDir, declaredRel)
	if err != nil {
		t.Fatalf("hfs.Stat(ctx, %q, %q) = nil, %v; want _, nil", wsDir, declaredRel, err)
	}
	if got := fi.CmdHash(); !slices.Equal(got, cmdHash) {
		t.Errorf("fi.CmdHash() for %q = %q; want %q", declaredRel, got, cmdHash)
	}
	if got := fi.EdgeHash(); !slices.Equal(got, edgeHash) {
		t.Errorf("fi.EdgeHash() for %q = %q; want %q", declaredRel, got, edgeHash)
	}

	// 2. cmd.Outputs must include declared output and all 3 live discovered outputs,
	//    and exclude temp_deleted.o.
	wantOutputs := []path.Path{
		declaredRel,
		discoveredStaleRel,
		discoveredRecreatedRel,
		discoveredNegRel,
	}
	if !slices.Equal(cmd.Outputs, wantOutputs) {
		t.Errorf("cmd.Outputs = %v; want %v", cmd.Outputs, wantOutputs)
	}

	// 3. temp_deleted.o must be forgotten from HashFS.
	if fi, err := hfs.Stat(ctx, wsDir, tempDeletedRel); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("hfs.Stat(ctx, %q, %q) = %v, %v; want nil, %v", wsDir, tempDeletedRel, fi, err, fs.ErrNotExist)
	}

	// 4. All live outputs in HashFS must reflect the new on-disk contents.
	for _, tc := range []struct {
		rel  path.Path
		want string
	}{
		{declaredRel, "new declared"},
		{discoveredStaleRel, "new stale"},
		{discoveredRecreatedRel, "new recreated"},
		{discoveredNegRel, "new neg"},
	} {
		got, err := hfs.ReadFile(ctx, wsDir, tc.rel)
		if err != nil || string(got) != tc.want {
			t.Errorf("hfs.ReadFile(ctx, %q, %q) = %q, %v; want %q, nil", wsDir, tc.rel, got, err, tc.want)
		}
	}
}

func TestTapCanonicalizeCmd_ReadsWithWritesAndDeletes(t *testing.T) {
	ctx := t.Context()
	dir, _ := setupDirForTapTest(t)
	wsDir := filepath.Join(dir, "workspace")

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	writeFile := func(rel, content string) string {
		t.Helper()
		abs := filepath.Join(wsDir, rel)
		if err := os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		return abs
	}

	b := &Builder{
		hashFS: hfs,
		path:   NewPath(wsDir, "out/siso"),
	}

	inputRel := path.New("input.txt")
	inputAbs := writeFile(string(inputRel), "input")

	discoveredInputRel := path.New("discovered_input.txt")
	discoveredInputAbs := writeFile(string(discoveredInputRel), "discovered input")

	// Pre-populate files from a prior build in HashFS.
	declaredRWRel := path.New("out/siso/declared_rw.o")
	declaredRWAbs := writeFile(string(declaredRWRel), "old declared rw")

	declaredRestatRel := path.New("out/siso/declared_restat.o")
	declaredRestatAbs := writeFile(string(declaredRestatRel), "unchanged declared restat")

	discoveredReadWriteRel := path.New("out/siso/discovered_read_write.o")
	discoveredReadWriteAbs := writeFile(string(discoveredReadWriteRel), "old read-before-write")

	discoveredRWDRel := path.New("out/siso/discovered_rwd.o")
	discoveredRWDAbs := writeFile(string(discoveredRWDRel), "old rwd")

	tempRWDRel := path.New("out/siso/temp_rwd.o")
	tempRWDAbs := writeFile(string(tempRWDRel), "old temp")

	deletedReadRel := path.New("out/siso/deleted_read.o")
	deletedReadAbs := writeFile(string(deletedReadRel), "to be read and deleted")

	preExecPaths := []path.Path{
		declaredRWRel,
		declaredRestatRel,
		discoveredReadWriteRel,
		discoveredRWDRel,
		tempRWDRel,
		deletedReadRel,
	}
	if _, err := hfs.Entries(ctx, wsDir, preExecPaths); err != nil {
		t.Fatalf("hfs.Entries(ctx, %q, %v) = _, %v; want _, nil", wsDir, preExecPaths, err)
	}

	// Simulate command execution on local disk:
	// 1. declared_rw.o is read and updated.
	writeFile(string(declaredRWRel), "new declared rw")
	// 2. declared_restat.o is read only and left untouched on disk (restat).
	// 3. discovered_write_read.o is newly created and read back (write-before-read).
	discoveredWriteReadRel := path.New("out/siso/discovered_write_read.o")
	discoveredWriteReadAbs := writeFile(string(discoveredWriteReadRel), "new write-before-read")
	// 4. discovered_read_write.o is read then overwritten (read-before-write).
	writeFile(string(discoveredReadWriteRel), "new read-before-write")
	// 5. discovered_rwd.o is read, unlinked, and recreated (in Reads, Writes, Deletes).
	writeFile(string(discoveredRWDRel), "new rwd")
	// 6. temp_rwd.o is written, read, and unlinked before exit (in Reads, Writes, Deletes).
	if err := os.Remove(tempRWDAbs); err != nil {
		t.Fatal(err)
	}
	// 7. deleted_read.o is read and unlinked without write (in Reads and Deletes).
	if err := os.Remove(deletedReadAbs); err != nil {
		t.Fatal(err)
	}

	cmd := &execute.Cmd{
		WorkspaceRoot: wsDir,
		WorkDir:       "out/siso",
		Inputs:        []path.Path{inputRel},
		Outputs:       []path.Path{declaredRWRel, declaredRestatRel},
		HashFS:        hfs,
	}
	cmd.InitOutputs()

	if err := cmd.RecordOutputsFromLocal(ctx, b.start); err != nil {
		t.Fatalf("cmd.RecordOutputsFromLocal(ctx, %v) = %v; want nil", b.start, err)
	}

	err = setTapResult(cmd,
		[]string{
			inputAbs,
			discoveredInputAbs,
			declaredRWAbs,
			declaredRestatAbs,
			discoveredWriteReadAbs,
			discoveredReadWriteAbs,
			discoveredRWDAbs,
			tempRWDAbs,
			deletedReadAbs,
		},
		[]string{
			declaredRWAbs,
			discoveredWriteReadAbs,
			discoveredReadWriteAbs,
			discoveredRWDAbs,
			tempRWDAbs,
		},
		[]string{
			discoveredRWDAbs,
			tempRWDAbs,
			deletedReadAbs,
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if err := b.tapCanonicalizeCmd(ctx, cmd); err != nil {
		t.Fatalf("b.tapCanonicalizeCmd(ctx, cmd) = %v; want nil", err)
	}

	if !cmd.Pure {
		t.Errorf("cmd.Pure = false; want true")
	}

	// Only pure reads (declared input and discovered input) should be in cmd.Inputs;
	// outputs (declared or discovered) and deleted files must not be treated as inputs.
	wantInputs := []path.Path{inputRel, discoveredInputRel}
	if !slices.Equal(cmd.Inputs, wantInputs) {
		t.Errorf("cmd.Inputs = %v; want %v", cmd.Inputs, wantInputs)
	}

	wantOutputs := []path.Path{
		declaredRWRel,
		declaredRestatRel,
		discoveredWriteReadRel,
		discoveredReadWriteRel,
		discoveredRWDRel,
	}
	if !slices.Equal(cmd.Outputs, wantOutputs) {
		t.Errorf("cmd.Outputs = %v; want %v", cmd.Outputs, wantOutputs)
	}

	for _, delRel := range []path.Path{tempRWDRel, deletedReadRel} {
		if fi, err := hfs.Stat(ctx, wsDir, delRel); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("hfs.Stat(ctx, %q, %q) = %v, %v; want nil, %v", wsDir, delRel, fi, err, fs.ErrNotExist)
		}
	}

	for _, tc := range []struct {
		rel  path.Path
		want string
	}{
		{declaredRWRel, "new declared rw"},
		{declaredRestatRel, "unchanged declared restat"},
		{discoveredWriteReadRel, "new write-before-read"},
		{discoveredReadWriteRel, "new read-before-write"},
		{discoveredRWDRel, "new rwd"},
	} {
		got, err := hfs.ReadFile(ctx, wsDir, tc.rel)
		if err != nil || string(got) != tc.want {
			t.Errorf("hfs.ReadFile(ctx, %q, %q) = %q, %v; want %q, nil", wsDir, tc.rel, got, err, tc.want)
		}
	}
}

func TestTapCanonicalizeCmd_RestatReadsOnly(t *testing.T) {
	ctx := t.Context()
	dir, _ := setupDirForTapTest(t)
	wsDir := filepath.Join(dir, "workspace")

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	writeFile := func(rel, content string) string {
		t.Helper()
		abs := filepath.Join(wsDir, rel)
		if err := os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		return abs
	}

	b := &Builder{
		hashFS: hfs,
		path:   NewPath(wsDir, "out/siso"),
	}

	inputRel := path.New("input.txt")
	inputAbs := writeFile(string(inputRel), "input")

	declaredOutRel := path.New("out/siso/output.o")
	declaredOutAbs := writeFile(string(declaredOutRel), "existing output")

	cmd := &execute.Cmd{
		WorkspaceRoot: wsDir,
		WorkDir:       "out/siso",
		Inputs:        []path.Path{inputRel},
		Outputs:       []path.Path{declaredOutRel},
		HashFS:        hfs,
	}
	cmd.InitOutputs()

	// In an incremental restat build, the action reads inputs and reads the
	// existing declared output to compare contents, then exits without writing.
	err = setTapResult(cmd,
		[]string{inputAbs, declaredOutAbs},
		nil,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	if err := b.tapCanonicalizeCmd(ctx, cmd); err != nil {
		t.Fatalf("b.tapCanonicalizeCmd(ctx, cmd) = %v; want nil", err)
	}

	if !cmd.Pure {
		t.Errorf("cmd.Pure = false; want true")
	}

	wantInputs := []path.Path{inputRel}
	if !slices.Equal(cmd.Inputs, wantInputs) {
		t.Errorf("cmd.Inputs = %v; want %v", cmd.Inputs, wantInputs)
	}

	wantOutputs := []path.Path{declaredOutRel}
	if !slices.Equal(cmd.Outputs, wantOutputs) {
		t.Errorf("cmd.Outputs = %v; want %v", cmd.Outputs, wantOutputs)
	}
}

func TestTapCanonicalizeCmd_ClearsTreeInputs(t *testing.T) {
	ctx := t.Context()
	dir, _ := setupDirForTapTest(t)
	wsDir := filepath.Join(dir, "workspace")

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	writeFile := func(rel, content string) string {
		t.Helper()
		abs := filepath.Join(wsDir, rel)
		if err := os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		return abs
	}

	srcAbs := writeFile("src/foo.cc", "int main() { return 0; }\n")
	includedAbs := writeFile("sysroot/include/included.h", "// included\n")
	writeFile("sysroot/include/unread.h", "// unread v1\n")
	extraAbs := writeFile("sysroot/include/extra.inc", "// extra v1\n")
	outAbs := writeFile("out/siso/foo.o", "obj")

	// Precomputed :headers subtree for sysroot/include, omitting extra.inc.
	subDS := blob.NewStore()
	subTree := merkletree.New(digest.SHA256, subDS)
	for name, content := range map[string]string{
		"included.h": "// included\n",
		"unread.h":   "// unread v1\n",
	} {
		if err := subTree.Set(merkletree.Entry{
			Name: path.Path(name),
			Data: blob.FromBytes(digest.SHA256, name, []byte(content)),
		}); err != nil {
			t.Fatal(err)
		}
	}
	subDigest, err := subTree.Build(ctx)
	if err != nil {
		t.Fatal(err)
	}

	reclient := reapitest.New(ctx, t, &reapitest.Fake{})
	if _, err := reclient.UploadAll(ctx, subDS); err != nil {
		t.Fatal(err)
	}

	b := &Builder{
		hashFS:      hfs,
		path:        NewPath(wsDir, "out/siso"),
		reapiclient: reclient,
	}

	cmd := &execute.Cmd{
		ID:            "test",
		Args:          []string{"clang++", "-c", "../../src/foo.cc", "-o", "foo.o"},
		WorkspaceRoot: wsDir,
		WorkDir:       "out/siso",
		Outputs:       []path.Path{"out/siso/foo.o"},
		TreeInputs: []merkletree.TreeEntry{
			{
				Name:   "sysroot/include",
				Digest: subDigest,
			},
		},
		HashFS: hfs,
	}
	cmd.InitOutputs()

	if err := setTapResult(cmd, []string{srcAbs, includedAbs, extraAbs}, []string{outAbs}, nil); err != nil {
		t.Fatal(err)
	}
	if err := b.tapCanonicalizeCmd(ctx, cmd); err != nil {
		t.Fatalf("tapCanonicalizeCmd: %v", err)
	}
	if len(cmd.TreeInputs) != 0 {
		t.Errorf("len(cmd.TreeInputs) = %d; want 0", len(cmd.TreeInputs))
	}

	ds := blob.NewStore()
	actionDigest, err := cmd.Digest(ctx, ds)
	if err != nil {
		t.Fatalf("cmd.Digest: %v", err)
	}
	actionData, ok := ds.Get(actionDigest)
	if !ok {
		t.Fatalf("action %s not in store", actionDigest)
	}
	buf, err := blob.DataToBytes(ctx, actionData)
	if err != nil {
		t.Fatal(err)
	}
	action := &rpb.Action{}
	if err := proto.Unmarshal(buf, action); err != nil {
		t.Fatal(err)
	}
	if _, err := reclient.UploadAll(ctx, ds); err != nil {
		t.Fatal(err)
	}

	rt := reapiTwoPhaseCaching{b: b}
	inputRootDigest := digest.FromProto(action.GetInputRootDigest())

	inputs, err := rt.matchInputRoot(ctx, inputRootDigest)
	if err != nil {
		t.Fatalf("matchInputRoot(initial) = %v; want nil", err)
	}
	slices.Sort(inputs)
	wantInputs := []path.Path{
		"out/siso",
		"src/foo.cc",
		"sysroot/include/extra.inc",
		"sysroot/include/included.h",
	}
	if diff := cmp.Diff(wantInputs, inputs); diff != "" {
		t.Errorf("matchInputRoot inputs -want +got:\n%s", diff)
	}

	// Modifying the tapped file that was omitted from TreeInputs must miss.
	if err := hfs.WriteFile(ctx, wsDir, "sysroot/include/extra.inc", []byte("// extra v2\n"), false, time.Now(), nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.matchInputRoot(ctx, inputRootDigest); err == nil {
		t.Errorf("matchInputRoot after editing tapped file extra.inc = nil; want mismatch error")
	}

	// Restoring extra.inc and modifying an unread file from TreeInputs must still hit.
	if err := hfs.WriteFile(ctx, wsDir, "sysroot/include/extra.inc", []byte("// extra v1\n"), false, time.Now(), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := hfs.WriteFile(ctx, wsDir, "sysroot/include/unread.h", []byte("// unread v2\n"), false, time.Now(), nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.matchInputRoot(ctx, inputRootDigest); err != nil {
		t.Errorf("matchInputRoot after editing unread file unread.h = %v; want nil", err)
	}
}

func TestTapCanonicalizeCmd_PreservesExistingFileOnDelete(t *testing.T) {
	ctx := t.Context()
	dir, _ := setupDirForTapTest(t)
	wsDir := filepath.Join(dir, "workspace")

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	inputAbs := filepath.Join(wsDir, "input.h")
	if err := os.WriteFile(inputAbs, []byte("input"), 0o644); err != nil {
		t.Fatal(err)
	}
	outputAbs := filepath.Join(wsDir, "out/siso/output.o")
	if err := os.MkdirAll(filepath.Dir(outputAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outputAbs, []byte("output"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Cache an existing file with a cmdhash and materialize it on disk.
	existingRel := path.New("existing.txt")
	existingAbs := filepath.Join(wsDir, string(existingRel))
	existingCmdHash := []byte("existing-cmdhash")
	if err := hfs.WriteFile(ctx, wsDir, existingRel, []byte("existing"), false, time.Now(), existingCmdHash, nil); err != nil {
		t.Fatalf("hfs.WriteFile(%q) = %v; want nil", existingRel, err)
	}
	if err := hfs.Flush(ctx, wsDir, []path.Path{existingRel}); err != nil {
		t.Fatalf("hfs.Flush(%q) = %v; want nil", existingRel, err)
	}

	// Cache a second file and actually remove it from local disk.
	removedRel := path.New("removed.txt")
	removedAbs := filepath.Join(wsDir, string(removedRel))
	if err := os.WriteFile(removedAbs, []byte("removed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := hfs.Stat(ctx, wsDir, removedRel); err != nil {
		t.Fatalf("hfs.Stat(%q) = %v; want nil", removedRel, err)
	}
	if err := os.Remove(removedAbs); err != nil {
		t.Fatal(err)
	}

	b := &Builder{
		hashFS: hfs,
		path:   NewPath(wsDir, "out/siso"),
	}
	cmd := &execute.Cmd{
		WorkspaceRoot: wsDir,
		WorkDir:       "out/siso",
		Inputs:        []path.Path{path.New("input.h")},
		Outputs:       []path.Path{path.New("out/siso/output.o")},
		HashFS:        hfs,
	}
	cmd.InitOutputs()

	if err := setTapResult(cmd,
		[]string{inputAbs},
		[]string{outputAbs},
		[]string{existingAbs, removedAbs},
	); err != nil {
		t.Fatal(err)
	}

	if err := b.tapCanonicalizeCmd(ctx, cmd); err != nil {
		t.Fatalf("b.tapCanonicalizeCmd(ctx, cmd) = %v; want nil", err)
	}

	// File that still exists on disk must not be forgotten from HashFS.
	fi, err := hfs.Stat(ctx, wsDir, existingRel)
	if err != nil {
		t.Fatalf("hfs.Stat(%q) = %v; want nil", existingRel, err)
	}
	if !slices.Equal(fi.CmdHash(), existingCmdHash) {
		t.Errorf("hfs.Stat(%q).CmdHash() = %q; want %q (existing file was forgotten)", existingRel, fi.CmdHash(), existingCmdHash)
	}

	// File that was removed on disk must be forgotten from HashFS.
	if _, err := hfs.Stat(ctx, wsDir, removedRel); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("hfs.Stat(%q) = %v; want %v", removedRel, err, fs.ErrNotExist)
	}
}

func TestTapCanonicalizeCmd_PreservesExistingSymlinkOnDelete(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink test on windows")
	}

	ctx := t.Context()
	tmpdir := t.TempDir()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmpdir)
	t.Setenv("TMP", tmpdir)
	wsDir := filepath.Join(dir, "workspace")
	cartOut := filepath.Join(dir, "cart_out")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cartOut, "siso"), 0o755); err != nil {
		t.Fatal(err)
	}
	outLink := filepath.Join(wsDir, "out")
	if err := os.Symlink(cartOut, outLink); err != nil {
		t.Fatal(err)
	}

	inputAbs := filepath.Join(wsDir, "input.h")
	if err := os.WriteFile(inputAbs, []byte("input"), 0o644); err != nil {
		t.Fatal(err)
	}
	outputAbs := filepath.Join(wsDir, "out/siso/output.o")
	if err := os.WriteFile(outputAbs, []byte("output"), 0o644); err != nil {
		t.Fatal(err)
	}
	removedLinkAbs := filepath.Join(wsDir, "removed_link.h")
	if err := os.Symlink("input.h", removedLinkAbs); err != nil {
		t.Fatal(err)
	}

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	// Cache both symlinks (stamp out with a cmdhash so eviction is observable)
	// and write an in-memory file under the symlinked out/.
	outCmdHash := []byte("out-symlink-cmdhash")
	if err := hfs.Symlink(ctx, wsDir, cartOut, "out", time.Now(), outCmdHash, nil); err != nil {
		t.Fatalf("hfs.Symlink(out) = %v; want nil", err)
	}
	if fi, err := hfs.Stat(ctx, wsDir, "removed_link.h"); err != nil || fi.Target() != "input.h" {
		t.Fatalf("hfs.Stat(removed_link.h) = %v, %v; want symlink to input.h", fi, err)
	}
	rspRel := path.New("out/siso/rsp.args")
	rspContent := []byte("--args\n")
	if err := hfs.WriteFile(ctx, wsDir, rspRel, rspContent, false, time.Now(), nil, nil); err != nil {
		t.Fatalf("hfs.WriteFile(%q) = %v; want nil", rspRel, err)
	}

	// Remove removed_link.h from disk while out stays present on disk.
	if err := os.Remove(removedLinkAbs); err != nil {
		t.Fatal(err)
	}

	b := &Builder{
		hashFS: hfs,
		path:   NewPath(wsDir, "out/siso"),
	}
	cmd := &execute.Cmd{
		WorkspaceRoot: wsDir,
		WorkDir:       "out/siso",
		Inputs:        []path.Path{path.New("input.h")},
		Outputs:       []path.Path{path.New("out/siso/output.o")},
		HashFS:        hfs,
	}
	cmd.InitOutputs()

	if err := setTapResult(cmd,
		[]string{inputAbs},
		[]string{outputAbs},
		[]string{outLink, removedLinkAbs},
	); err != nil {
		t.Fatal(err)
	}

	if err := b.tapCanonicalizeCmd(ctx, cmd); err != nil {
		t.Fatalf("b.tapCanonicalizeCmd(ctx, cmd) = %v; want nil", err)
	}

	// Symlink still present on disk must remain cached and keep children reachable.
	fi, err := hfs.Stat(ctx, wsDir, "out")
	if err != nil {
		t.Fatalf("hfs.Stat(out) after tapCanonicalizeCmd = %v; want nil", err)
	}
	if fi.Target() != cartOut {
		t.Errorf("hfs.Stat(out).Target() = %q; want %q", fi.Target(), cartOut)
	}
	if !slices.Equal(fi.CmdHash(), outCmdHash) {
		t.Errorf("hfs.Stat(out).CmdHash() = %q; want %q (existing symlink was forgotten)", fi.CmdHash(), outCmdHash)
	}
	gotRsp, err := hfs.ReadFile(ctx, wsDir, rspRel)
	if err != nil || string(gotRsp) != string(rspContent) {
		t.Errorf("hfs.ReadFile(%q) = %q, %v; want %q, nil", rspRel, gotRsp, err, rspContent)
	}

	// Genuinely deleted symlink must be forgotten.
	if _, err := hfs.Stat(ctx, wsDir, "removed_link.h"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("hfs.Stat(removed_link.h) = %v; want %v", err, fs.ErrNotExist)
	}
}

func setupTapCanonicalizeTest(t *testing.T) (string, *hashfs.HashFS, string, func(writes, deletes []string) *execute.Cmd) {
	t.Helper()
	ctx := t.Context()
	dir, _ := setupDirForTapTest(t)
	wsDir := filepath.Join(dir, "workspace")

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := hfs.Close(context.WithoutCancel(ctx)); err != nil {
			t.Errorf("hfs.Close: %v", err)
		}
	})
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	inputAbs := filepath.Join(wsDir, "input.h")
	if err := os.WriteFile(inputAbs, []byte("input"), 0o644); err != nil {
		t.Fatal(err)
	}
	outputAbs := filepath.Join(wsDir, "out/siso/output.o")
	if err := os.MkdirAll(filepath.Dir(outputAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outputAbs, []byte("output"), 0o644); err != nil {
		t.Fatal(err)
	}

	run := func(writes, deletes []string) *execute.Cmd {
		t.Helper()
		b := &Builder{
			hashFS: hfs,
			path:   NewPath(wsDir, "out/siso"),
		}
		cmd := &execute.Cmd{
			WorkspaceRoot: wsDir,
			WorkDir:       "out/siso",
			Inputs:        []path.Path{"input.h"},
			Outputs:       []path.Path{"out/siso/output.o"},
			HashFS:        hfs,
		}
		cmd.InitOutputs()
		if err := setTapResult(cmd, []string{inputAbs}, writes, deletes); err != nil {
			t.Fatal(err)
		}
		if err := b.tapCanonicalizeCmd(ctx, cmd); err != nil {
			t.Fatalf("tapCanonicalizeCmd: %v", err)
		}
		return cmd
	}
	return wsDir, hfs, outputAbs, run
}

func TestTapCanonicalizeCmd_PreservesPendingOutputOnDelete(t *testing.T) {
	ctx := t.Context()
	wsDir, hfs, outputAbs, runTap := setupTapCanonicalizeTest(t)

	pendingRel := path.New("out/siso/remote_only.o")
	pendingAbs := filepath.Join(wsDir, string(pendingRel))
	pendingCmdHash := []byte("remote-cmd")
	mt := time.Now().Add(-time.Second).Truncate(time.Second)
	if err := hfs.WriteFile(ctx, wsDir, pendingRel, []byte("remote-bytes"), false, mt, pendingCmdHash, nil); err != nil {
		t.Fatalf("WriteFile(%q): %v", pendingRel, err)
	}

	runTap([]string{outputAbs}, []string{pendingAbs})

	fi, err := hfs.Stat(ctx, wsDir, pendingRel)
	if err != nil {
		t.Fatalf("Stat(%q) = %v, want nil (pending output must not be forgotten)", pendingRel, err)
	}
	if !slices.Equal(fi.CmdHash(), pendingCmdHash) {
		t.Errorf("Stat(%q).CmdHash() = %q, want %q", pendingRel, fi.CmdHash(), pendingCmdHash)
	}
}

func TestTapCanonicalizeCmd_NewSymlinkInWritesResolvesDelete(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink test on windows")
	}
	ctx := t.Context()
	wsDir, hfs, outputAbs, runTap := setupTapCanonicalizeTest(t)

	mt := time.Now().Add(-time.Second).Truncate(time.Second)
	if err := hfs.WriteFile(ctx, wsDir, "out/a/old.txt", []byte("old"), false, mt, []byte("old-cmd"), nil); err != nil {
		t.Fatalf("WriteFile(out/a/old.txt): %v", err)
	}
	if err := hfs.Flush(ctx, wsDir, []path.Path{"out/a/old.txt"}); err != nil {
		t.Fatalf("Flush(out/a/old.txt): %v", err)
	}

	// Step creates symlink out/t/d -> ../a and removes out/t/d/old.txt.
	linkAbs := filepath.Join(wsDir, "out/t/d")
	if err := os.MkdirAll(filepath.Dir(linkAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../a", linkAbs); err != nil {
		t.Fatal(err)
	}
	delThroughLinkAbs := filepath.Join(linkAbs, "old.txt")
	if err := os.Remove(delThroughLinkAbs); err != nil {
		t.Fatal(err)
	}

	runTap([]string{outputAbs, linkAbs}, []string{delThroughLinkAbs})

	if _, err := hfs.Stat(ctx, wsDir, "out/a/old.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat(out/a/old.txt) = %v, want ErrNotExist", err)
	}
}

func TestTapCanonicalizeCmd_ReplacedSymlinkInWritesProtectsOldTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink test on windows")
	}
	ctx := t.Context()
	wsDir, hfs, outputAbs, runTap := setupTapCanonicalizeTest(t)

	keepCmdHash := []byte("keep-cmd")
	mt := time.Now().Add(-time.Second).Truncate(time.Second)
	if err := hfs.WriteFile(ctx, wsDir, "out/a/keep.o", []byte("keep"), false, mt, keepCmdHash, nil); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := hfs.Flush(ctx, wsDir, []path.Path{"out/a/keep.o"}); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	linkAbs := filepath.Join(wsDir, "out/t/d")
	if err := os.MkdirAll(filepath.Dir(linkAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../a", linkAbs); err != nil {
		t.Fatal(err)
	}
	if _, err := hfs.Stat(ctx, wsDir, "out/t/d"); err != nil {
		t.Fatalf("Stat(out/t/d): %v", err)
	}

	// Step replaces symlink out/t/d with a real directory and reports an untouched delete for out/t/d/keep.o.
	if err := os.Remove(linkAbs); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(linkAbs, 0o755); err != nil {
		t.Fatal(err)
	}

	runTap([]string{outputAbs, linkAbs}, []string{filepath.Join(linkAbs, "keep.o")})

	fi, err := hfs.Stat(ctx, wsDir, "out/a/keep.o")
	if err != nil {
		t.Fatalf("Stat(out/a/keep.o) = %v, want nil", err)
	}
	if !slices.Equal(fi.CmdHash(), keepCmdHash) {
		t.Errorf("Stat(out/a/keep.o).CmdHash() = %q, want %q", fi.CmdHash(), keepCmdHash)
	}
	dfi, err := hfs.Stat(ctx, wsDir, "out/t/d")
	if err != nil {
		t.Fatalf("Stat(out/t/d) = %v, want nil", err)
	}
	if !dfi.IsDir() {
		t.Errorf("Stat(out/t/d).IsDir() = false, want true (mode=%v)", dfi.Mode())
	}
}

func TestTapCanonicalizeCmd_AbsentWritePreservesPendingRemoteOutput(t *testing.T) {
	act := digest.Digest{Hash: "remote-act", SizeBytes: 12}
	for _, tc := range []struct {
		name      string
		writeRel  string
		inDeletes bool
		withStale bool
	}{
		{name: "shared_dir_writes_and_deletes", writeRel: "out/shared", inDeletes: true, withStale: true},
		{name: "shared_dir_writes_only", writeRel: "out/shared", inDeletes: false, withStale: true},
		{name: "file_writes_and_deletes", writeRel: "out/shared/remote.o", inDeletes: true},
		{name: "file_writes_only", writeRel: "out/shared/remote.o", inDeletes: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			wsDir, hfs, outputAbs, runTap := setupTapCanonicalizeTest(t)

			staleRel := path.New("out/shared/stale.o")
			if tc.withStale {
				staleAbs := filepath.Join(wsDir, string(staleRel))
				if err := os.MkdirAll(filepath.Dir(staleAbs), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(staleAbs, []byte("stale"), 0o644); err != nil {
					t.Fatal(err)
				}
				if _, err := hfs.Stat(ctx, wsDir, staleRel); err != nil {
					t.Fatalf("Stat(%q): %v", staleRel, err)
				}
				if err := os.RemoveAll(filepath.Join(wsDir, "out/shared")); err != nil {
					t.Fatal(err)
				}
			}

			pendingRel := path.New("out/shared/remote.o")
			pendingCmdHash := []byte("remote-cmd")
			mt := time.Now().Add(-time.Second).Truncate(time.Second)
			if err := hfs.Update(ctx, wsDir, []hashfs.UpdateEntry{{
				Name: pendingRel,
				Entry: &merkletree.Entry{
					Name: pendingRel,
					Data: blob.FromBytes(digest.SHA256, string(pendingRel), []byte("remote-bytes")),
				},
				Mode:        0o644,
				ModTime:     mt,
				UpdatedTime: mt,
				CmdHash:     pendingCmdHash,
				Action:      act,
				IsChanged:   true,
				IsLocal:     false,
			}}); err != nil {
				t.Fatalf("Update(%q): %v", pendingRel, err)
			}

			writeAbs := filepath.Join(wsDir, tc.writeRel)
			var deletes []string
			if tc.inDeletes {
				deletes = []string{writeAbs}
			}
			cmd := runTap([]string{outputAbs, writeAbs}, deletes)

			wantOutputs := []path.Path{"out/siso/output.o"}
			if !slices.Equal(cmd.Outputs, wantOutputs) {
				t.Errorf("cmd.Outputs = %v, want %v", cmd.Outputs, wantOutputs)
			}
			fi, err := hfs.Stat(ctx, wsDir, pendingRel)
			if err != nil {
				t.Fatalf("Stat(%q) = %v, want nil (pending remote output must be preserved)", pendingRel, err)
			}
			if !slices.Equal(fi.CmdHash(), pendingCmdHash) {
				t.Errorf("Stat(%q).CmdHash() = %q, want %q", pendingRel, fi.CmdHash(), pendingCmdHash)
			}
			if tc.withStale {
				if _, err := hfs.Stat(ctx, wsDir, staleRel); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("Stat(%q) = %v, want ErrNotExist", staleRel, err)
				}
			}
		})
	}
}

func TestTapCanonicalizeCmd_IgnoresTmpdirDeletesAndDuplicateAbsentWrites(t *testing.T) {
	mt := time.Now().Add(-time.Second).Truncate(time.Second)

	t.Run("ignores_tmpdir_deletes", func(t *testing.T) {
		ctx := t.Context()
		wsDir, hfs, outputAbs, _ := setupTapCanonicalizeTest(t)
		tmpDir := filepath.Join(wsDir, "out/soong/.temp")
		tmpRel := path.New("out/soong/.temp/scratch.tmp")
		tmpFile := filepath.Join(tmpDir, "scratch.tmp")
		if err := hfs.WriteFile(ctx, wsDir, tmpRel, []byte("tmp"), false, mt, []byte("tmp-cmd"), nil); err != nil {
			t.Fatal(err)
		}
		if err := hfs.Flush(ctx, wsDir, []path.Path{tmpRel}); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(tmpFile); err != nil {
			t.Fatal(err)
		}
		b := &Builder{hashFS: hfs, path: NewPath(wsDir, "out/siso")}
		cmd := &execute.Cmd{
			WorkspaceRoot: wsDir, WorkDir: "out/siso",
			Env:     []string{"TMPDIR=" + tmpDir},
			Inputs:  []path.Path{"input.h"},
			Outputs: []path.Path{"out/siso/output.o"},
			HashFS:  hfs,
		}
		cmd.InitOutputs()
		if err := setTapResult(cmd, []string{filepath.Join(wsDir, "input.h")}, []string{outputAbs}, []string{tmpFile}); err != nil {
			t.Fatal(err)
		}
		if err := b.tapCanonicalizeCmd(ctx, cmd); err != nil {
			t.Fatalf("tapCanonicalizeCmd: %v", err)
		}
		// Ignored TMPDIR delete must not have been passed to ForgetAbsentFromLocal.
		if _, err := hfs.StatIfExists(ctx, wsDir, tmpRel); err != nil {
			t.Errorf("StatIfExists(TMPDIR file) = %v, want nil (delete should have been ignored)", err)
		}
	})

	t.Run("duplicate_absent_write_does_not_count_as_detected", func(t *testing.T) {
		ctx := t.Context()
		wsDir, hfs, _, _ := setupTapCanonicalizeTest(t)
		pendingRel := path.New("out/siso/dup_pending.o")
		pendingAbs := filepath.Join(wsDir, string(pendingRel))
		if err := hfs.WriteFile(ctx, wsDir, pendingRel, []byte("p"), false, mt, []byte("cmd-p"), nil); err != nil {
			t.Fatal(err)
		}
		b := &Builder{hashFS: hfs, path: NewPath(wsDir, "out/siso")}
		cmd := &execute.Cmd{
			WorkspaceRoot: wsDir, WorkDir: "out/siso",
			Outputs: []path.Path{"out/siso/output.o"},
			HashFS:  hfs,
		}
		cmd.InitOutputs()
		if err := setTapResult(cmd, nil, []string{pendingAbs, pendingAbs}, nil); err != nil {
			t.Fatal(err)
		}
		if err := b.tapCanonicalizeCmd(ctx, cmd); err == nil {
			t.Fatal("tapCanonicalizeCmd = nil, want tap detected=0 error for duplicate absent write")
		}
		if fi, err := hfs.Stat(ctx, wsDir, pendingRel); err != nil || string(fi.CmdHash()) != "cmd-p" {
			t.Errorf("Stat(%q) = (%v, %v), want pending output preserved", pendingRel, fi, err)
		}
	})
}

func TestTapCanonicalizeCmd_ReadsValidationAndFailClosed(t *testing.T) {
	mt := time.Now().Add(-time.Second).Truncate(time.Second)
	act := digest.Digest{Hash: "foreign-act", SizeBytes: 8}

	newCmd := func(t *testing.T, wsDir string, hfs *hashfs.HashFS, reads, writes, deletes []string) (*Builder, *execute.Cmd) {
		t.Helper()
		b := &Builder{hashFS: hfs, path: NewPath(wsDir, "out/siso")}
		cmd := &execute.Cmd{
			WorkspaceRoot: wsDir,
			WorkDir:       "out/siso",
			Inputs:        []path.Path{"input.h"},
			Outputs:       []path.Path{"out/siso/output.o"},
			HashFS:        hfs,
		}
		cmd.InitOutputs()
		if err := setTapResult(cmd, reads, writes, deletes); err != nil {
			t.Fatal(err)
		}
		return b, cmd
	}

	t.Run("benign_enotdir_read_probe_discarded", func(t *testing.T) {
		ctx := t.Context()
		wsDir, hfs, outputAbs, _ := setupTapCanonicalizeTest(t)
		regAbs := filepath.Join(wsDir, "out/siso/reg.txt")
		if err := os.WriteFile(regAbs, []byte("file"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := hfs.Stat(ctx, wsDir, "out/siso/reg.txt"); err != nil {
			t.Fatal(err)
		}
		b, cmd := newCmd(t, wsDir, hfs,
			[]string{filepath.Join(wsDir, "input.h"), filepath.Join(regAbs, "nonexistent")},
			[]string{outputAbs}, nil)
		if err := b.tapCanonicalizeCmd(ctx, cmd); err != nil {
			t.Fatalf("tapCanonicalizeCmd = %v, want nil", err)
		}
		if !cmd.Pure {
			t.Error("cmd.Pure = false, want true")
		}
		if slices.Contains(cmd.Inputs, path.Path("out/siso/reg.txt/nonexistent")) {
			t.Errorf("ENOTDIR probe leaked into cmd.Inputs: %v", cmd.Inputs)
		}
	})

	t.Run("lstat_and_stat_unexpected_errors_fail_closed", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 0000 permission test requires non-root POSIX")
		}
		ctx := t.Context()
		wsDir, hfs, outputAbs, _ := setupTapCanonicalizeTest(t)
		privDir := filepath.Join(wsDir, "out/siso/priv")
		if err := os.MkdirAll(privDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(privDir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(privDir, 0o755) })
		badPath := filepath.Join(privDir, "child.o")

		// Unexpected OS.Lstat error in Writes fails closed.
		b, cmd := newCmd(t, wsDir, hfs, []string{filepath.Join(wsDir, "input.h")}, []string{outputAbs, badPath}, nil)
		if err := b.tapCanonicalizeCmd(ctx, cmd); err == nil {
			t.Fatal("tapCanonicalizeCmd(Writes EACCES) = nil, want error")
		}
		if cmd.Pure {
			t.Error("cmd.Pure = true after Writes EACCES, want false")
		}

		// Unexpected fsys.Stat error in Reads fails closed.
		b, cmd = newCmd(t, wsDir, hfs, []string{filepath.Join(wsDir, "input.h"), badPath}, []string{outputAbs}, nil)
		if err := b.tapCanonicalizeCmd(ctx, cmd); err == nil {
			t.Fatal("tapCanonicalizeCmd(Reads EACCES) = nil, want error")
		}
		if cmd.Pure {
			t.Error("cmd.Pure = true after Reads EACCES, want false")
		}
	})

	t.Run("pending_remote_reads_discarded_and_not_leaked", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			inWrites    bool
			inDeletes   bool
			parentOnly  bool
			viaDangling bool
		}{
			{name: "read_only_probe"},
			{name: "absent_write_parent", inWrites: true, parentOnly: true},
			{name: "deleted_parent", inDeletes: true, parentOnly: true},
			{name: "local_dangling_symlink", viaDangling: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.viaDangling && runtime.GOOS == "windows" {
					t.Skip("no symlink test on windows")
				}
				ctx := t.Context()
				wsDir, hfs, outputAbs, _ := setupTapCanonicalizeTest(t)
				pendingRel := path.New("out/shared/remote.o")
				if err := hfs.Update(ctx, wsDir, []hashfs.UpdateEntry{{
					Name:        pendingRel,
					Entry:       &merkletree.Entry{Name: pendingRel, Data: blob.FromBytes(digest.SHA256, string(pendingRel), []byte("r"))},
					Mode:        0o644,
					ModTime:     mt,
					UpdatedTime: mt,
					CmdHash:     []byte("remote-cmd"),
					Action:      act,
					IsLocal:     false,
				}}); err != nil {
					t.Fatal(err)
				}
				readAbs := filepath.Join(wsDir, string(pendingRel))
				if tc.viaDangling {
					linkAbs := filepath.Join(wsDir, "out/siso/dangling.o")
					if err := os.Symlink("../shared/remote.o", linkAbs); err != nil {
						t.Fatal(err)
					}
					readAbs = linkAbs
				}
				writes := []string{outputAbs}
				var deletes []string
				target := filepath.Join(wsDir, string(pendingRel))
				if tc.parentOnly {
					target = filepath.Join(wsDir, "out/shared")
				}
				if tc.inWrites {
					writes = append(writes, target)
				}
				if tc.inDeletes {
					deletes = append(deletes, target)
				}
				b, cmd := newCmd(t, wsDir, hfs, []string{filepath.Join(wsDir, "input.h"), readAbs}, writes, deletes)
				if err := b.tapCanonicalizeCmd(ctx, cmd); err != nil {
					t.Fatalf("tapCanonicalizeCmd = %v, want nil", err)
				}
				if slices.Contains(cmd.Inputs, pendingRel) {
					t.Errorf("pending output %q leaked into cmd.Inputs: %v", pendingRel, cmd.Inputs)
				}
			})
		}
	})

	t.Run("disk_collision_with_unflushed_or_protected_fails_closed", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			skipWindows bool
			setup       func(t *testing.T, ctx context.Context, wsDir string, hfs *hashfs.HashFS) string
		}{
			{
				name: "unflushed_remote_file",
				setup: func(t *testing.T, ctx context.Context, wsDir string, hfs *hashfs.HashFS) string {
					rel := path.New("out/siso/collide.h")
					abs := filepath.Join(wsDir, string(rel))
					if err := os.WriteFile(abs, []byte("local"), 0o644); err != nil {
						t.Fatal(err)
					}
					if err := hfs.WriteFile(ctx, wsDir, rel, []byte("remote"), false, mt, []byte("remote-cmd"), nil); err != nil {
						t.Fatal(err)
					}
					return abs
				},
			},
			{
				name:        "unflushed_dangling_remote_symlink",
				skipWindows: true,
				setup: func(t *testing.T, ctx context.Context, wsDir string, hfs *hashfs.HashFS) string {
					rel := path.New("out/siso/collide_link.h")
					abs := filepath.Join(wsDir, string(rel))
					if err := os.WriteFile(abs, []byte("local"), 0o644); err != nil {
						t.Fatal(err)
					}
					if err := hfs.Update(ctx, wsDir, []hashfs.UpdateEntry{{
						Name:        rel,
						Entry:       &merkletree.Entry{Name: rel, Target: "missing_target"},
						Mode:        0o644 | fs.ModeSymlink,
						ModTime:     mt,
						UpdatedTime: mt,
						CmdHash:     []byte("remote-cmd"),
						Action:      act,
						IsLocal:     false,
					}}); err != nil {
						t.Fatal(err)
					}
					return abs
				},
			},
			{
				name: "flushed_bwob_dir_replaced_by_file",
				setup: func(t *testing.T, ctx context.Context, wsDir string, hfs *hashfs.HashFS) string {
					rel := path.New("out/siso/bdir")
					abs := filepath.Join(wsDir, string(rel))
					if err := hfs.Update(ctx, wsDir, []hashfs.UpdateEntry{{
						Name:        rel,
						Entry:       &merkletree.Entry{Name: rel},
						Mode:        0o755 | fs.ModeDir,
						ModTime:     mt,
						UpdatedTime: mt,
						CmdHash:     []byte("bwob-cmd"),
						Action:      act,
						IsLocal:     false,
					}}); err != nil {
						t.Fatal(err)
					}
					if err := hfs.Flush(ctx, wsDir, []path.Path{rel}); err != nil {
						t.Fatal(err)
					}
					if err := os.Remove(abs); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(abs, []byte("file"), 0o644); err != nil {
						t.Fatal(err)
					}
					return abs
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.skipWindows && runtime.GOOS == "windows" {
					t.Skip("no symlink test on windows")
				}
				ctx := t.Context()
				wsDir, hfs, outputAbs, _ := setupTapCanonicalizeTest(t)
				readAbs := tc.setup(t, ctx, wsDir, hfs)
				b, cmd := newCmd(t, wsDir, hfs, []string{filepath.Join(wsDir, "input.h"), readAbs}, []string{outputAbs}, nil)
				if err := b.tapCanonicalizeCmd(ctx, cmd); err == nil {
					t.Fatalf("tapCanonicalizeCmd(%s) = nil, want collision error", tc.name)
				}
				if cmd.Pure {
					t.Errorf("cmd.Pure = true after %s collision, want false", tc.name)
				}
			})
		}
	})

	t.Run("shallow_before_deep_sort_repointed_symlink", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("no symlink test on windows")
		}
		ctx := t.Context()
		wsDir, hfs, outputAbs, runTap := setupTapCanonicalizeTest(t)
		if err := hfs.WriteFile(ctx, wsDir, "out/a/keep.o", []byte("a"), false, mt, []byte("cmd-a"), nil); err != nil {
			t.Fatal(err)
		}
		if err := hfs.Flush(ctx, wsDir, []path.Path{"out/a/keep.o"}); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wsDir, "out/b"), 0o755); err != nil {
			t.Fatal(err)
		}
		linkAbs := filepath.Join(wsDir, "out/t/d")
		if err := os.MkdirAll(filepath.Dir(linkAbs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../a", linkAbs); err != nil {
			t.Fatal(err)
		}
		if _, err := hfs.Stat(ctx, wsDir, "out/t/d"); err != nil {
			t.Fatal(err)
		}
		// Repoint symlink out/t/d -> ../b and write child; pass deep path before shallow path.
		if err := os.Remove(linkAbs); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../b", linkAbs); err != nil {
			t.Fatal(err)
		}
		childAbs := filepath.Join(linkAbs, "keep.o")
		if err := os.WriteFile(childAbs, []byte("b"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTap([]string{outputAbs, childAbs, linkAbs, childAbs}, nil)

		fi, err := hfs.Stat(ctx, wsDir, "out/a/keep.o")
		if err != nil || string(fi.CmdHash()) != "cmd-a" {
			t.Errorf("out/a/keep.o = (%v, %v), want preserved cmd-a", fi, err)
		}
		if got, err := hfs.ReadFile(ctx, wsDir, "out/b/keep.o"); err != nil || string(got) != "b" {
			t.Errorf("ReadFile(out/b/keep.o) = (%q, %v), want b", got, err)
		}
	})

	t.Run("foreign_owned_dir_and_workspace_root_skipped", func(t *testing.T) {
		ctx := t.Context()
		wsDir, hfs, outputAbs, _ := setupTapCanonicalizeTest(t)
		foreignDirRel := path.New("out/foreign_dir")
		foreignDirAbs := filepath.Join(wsDir, string(foreignDirRel))
		if err := os.MkdirAll(foreignDirAbs, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := hfs.Update(ctx, wsDir, []hashfs.UpdateEntry{{
			Name:        foreignDirRel,
			Entry:       &merkletree.Entry{Name: foreignDirRel},
			Mode:        0o755 | fs.ModeDir,
			ModTime:     mt,
			UpdatedTime: mt,
			CmdHash:     []byte("foreign-dir-cmd"),
			Action:      act,
			IsLocal:     true,
		}}); err != nil {
			t.Fatal(err)
		}

		// Touching foreign_dir and WorkspaceRoot in Writes/Deletes must preserve foreign_dir and ignore ".".
		b, cmd := newCmd(t, wsDir, hfs,
			[]string{filepath.Join(wsDir, "input.h")},
			[]string{outputAbs, foreignDirAbs, wsDir},
			[]string{foreignDirAbs, wsDir})
		if err := b.tapCanonicalizeCmd(ctx, cmd); err != nil {
			t.Fatalf("tapCanonicalizeCmd = %v, want nil", err)
		}
		if slices.Contains(cmd.OutputDirs, foreignDirRel) || slices.Contains(cmd.Outputs, foreignDirRel) {
			t.Errorf("foreign dir %q added to outputs=%v outputDirs=%v", foreignDirRel, cmd.Outputs, cmd.OutputDirs)
		}
		if slices.Contains(cmd.Outputs, path.Path(".")) || slices.Contains(cmd.OutputDirs, path.Path(".")) {
			t.Errorf("WorkspaceRoot '.' added to outputs=%v outputDirs=%v", cmd.Outputs, cmd.OutputDirs)
		}
		fi, err := hfs.StatIfExists(ctx, wsDir, foreignDirRel)
		if err != nil || string(fi.CmdHash()) != "foreign-dir-cmd" || fi.Action() != act {
			t.Errorf("foreign dir metadata mutated: fi=%v cmd=%q act=%v err=%v", fi, fi.CmdHash(), fi.Action(), err)
		}
	})

	t.Run("canceled_ctx_fails_closed", func(t *testing.T) {
		ctx := t.Context()
		wsDir, hfs, outputAbs, _ := setupTapCanonicalizeTest(t)
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		b, cmd := newCmd(t, wsDir, hfs,
			[]string{filepath.Join(wsDir, "input.h")},
			[]string{outputAbs},
			[]string{filepath.Join(wsDir, "out/siso/deleted.o")})
		if err := b.tapCanonicalizeCmd(cctx, cmd); !errors.Is(err, context.Canceled) {
			t.Fatalf("tapCanonicalizeCmd(canceled) = %v, want context.Canceled", err)
		}
		if cmd.Pure {
			t.Error("cmd.Pure = true on canceled ctx, want false")
		}
	})

	t.Run("shared_empty_dir_output_across_two_steps", func(t *testing.T) {
		ctx := t.Context()
		wsDir, hfs, outputAbs, _ := setupTapCanonicalizeTest(t)
		sharedRel := path.New("out/siso/shared_empty")
		sharedAbs := filepath.Join(wsDir, string(sharedRel))
		if err := os.MkdirAll(sharedAbs, 0o755); err != nil {
			t.Fatal(err)
		}
		inputAbs := filepath.Join(wsDir, "input.h")

		b1, cmd1 := newCmd(t, wsDir, hfs, []string{inputAbs, sharedAbs}, []string{outputAbs, sharedAbs}, nil)
		cmd1.SetActionDigest(digest.Digest{Hash: "step1-act", SizeBytes: 9})
		if err := b1.tapCanonicalizeCmd(ctx, cmd1); err != nil {
			t.Fatalf("step 1 tapCanonicalizeCmd = %v", err)
		}
		if !slices.Contains(cmd1.OutputDirs, sharedRel) {
			t.Fatalf("step 1 OutputDirs = %v; want %q", cmd1.OutputDirs, sharedRel)
		}

		// Step 2 also runs mkdir -p on the same empty dir; it must still record
		// sharedRel in OutputDirs and not add it as an input when also read.
		b2, cmd2 := newCmd(t, wsDir, hfs, []string{inputAbs, sharedAbs}, []string{outputAbs, sharedAbs}, nil)
		if err := b2.tapCanonicalizeCmd(ctx, cmd2); err != nil {
			t.Fatalf("step 2 tapCanonicalizeCmd = %v", err)
		}
		if !slices.Contains(cmd2.OutputDirs, sharedRel) {
			t.Errorf("step 2 OutputDirs = %v; want %q", cmd2.OutputDirs, sharedRel)
		}
		if slices.Contains(cmd2.Inputs, sharedRel) {
			t.Errorf("step 2 Inputs = %v; should not include %q", cmd2.Inputs, sharedRel)
		}
	})

	t.Run("read_partially_flushed_remote_dir_succeeds", func(t *testing.T) {
		ctx := t.Context()
		wsDir, hfs, outputAbs, _ := setupTapCanonicalizeTest(t)
		rdirRel := path.New("out/siso/rdir")
		rdirAbs := filepath.Join(wsDir, string(rdirRel))
		fileRel := path.New("out/siso/rdir/a.h")
		fileAbs := filepath.Join(wsDir, string(fileRel))
		if err := hfs.Update(ctx, wsDir, []hashfs.UpdateEntry{
			{
				Name:        rdirRel,
				Entry:       &merkletree.Entry{Name: rdirRel},
				Mode:        0o755 | fs.ModeDir,
				ModTime:     mt,
				UpdatedTime: mt,
				CmdHash:     []byte("remote-dir-cmd"),
				Action:      act,
				IsLocal:     false,
			},
			{
				Name:        fileRel,
				Entry:       &merkletree.Entry{Name: fileRel, Data: blob.FromBytes(digest.SHA256, string(fileRel), []byte("hdr"))},
				Mode:        0o644,
				ModTime:     mt,
				UpdatedTime: mt,
				CmdHash:     []byte("remote-dir-cmd"),
				Action:      act,
				IsLocal:     false,
			},
		}); err != nil {
			t.Fatal(err)
		}
		// Flush only the member file: rdir now exists on disk while its HashFS
		// directory entry remains non-local-ready.
		if err := hfs.Flush(ctx, wsDir, []path.Path{fileRel}); err != nil {
			t.Fatalf("Flush(%q) = %v", fileRel, err)
		}
		b, cmd := newCmd(t, wsDir, hfs, []string{filepath.Join(wsDir, "input.h"), rdirAbs, fileAbs}, []string{outputAbs}, nil)
		if err := b.tapCanonicalizeCmd(ctx, cmd); err != nil {
			t.Fatalf("tapCanonicalizeCmd = %v; want nil", err)
		}
		if !cmd.Pure {
			t.Error("cmd.Pure = false; want true")
		}
		if !slices.Contains(cmd.Inputs, rdirRel) || !slices.Contains(cmd.Inputs, fileRel) {
			t.Errorf("cmd.Inputs = %v; want %q and %q", cmd.Inputs, rdirRel, fileRel)
		}
	})
}
