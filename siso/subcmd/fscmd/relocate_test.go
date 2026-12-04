// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package fscmd

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/testing/protocmp"

	"go.chromium.org/build/siso/build/ninjabuild"
	"go.chromium.org/build/siso/hashfs"
	pb "go.chromium.org/build/siso/hashfs/proto"
	"go.chromium.org/build/siso/path"
)

// TestRelocateState verifies old-root detection (including mismatched,
// ambiguous, and empty states) and path rewriting across all path fields.
func TestRelocateState(t *testing.T) {
	st := &pb.State{
		LastChecked:  "c:old",
		BuildTargets: &pb.BuildTargets{Targets: []string{"chrome"}},
		Entries: []*pb.Entry{
			{Name: "/old/ws/out/Default/a.o", CmdHash: []byte("h")},
			{Name: "/old/ws/link", Target: "../rel"},
			{Name: "/old/ws2/sibling.cc"},
			{Name: "/usr/include/stdio.h"},
		},
		MissingOutputs:  []string{"/old/ws/out/Default/m.o", "/other/m.o"},
		MissingDigests:  []string{"/old/ws/src/b.cc", "/other/b.cc"},
		FileBuildLabels: []*pb.FileBuildLabel{{Path: "/old/ws/out/Default/a.o", Mask: 1}, {Path: "/other/x.o", Mask: 2}},
	}
	if got, err := detectOldRoot(st, "out/Default"); err != nil || got != "/old/ws" {
		t.Fatalf("detectOldRoot(out/Default) = (%q, %v); want (/old/ws, nil)", got, err)
	}
	if _, err := detectOldRoot(st, "out/Other"); err == nil {
		t.Errorf("detectOldRoot(out/Other) = nil; want error")
	}
	ambiguous := &pb.State{
		Entries: []*pb.Entry{{Name: "/home/foo/out/Default/src/out/Default/a.o", CmdHash: []byte("h")}},
	}
	if _, err := detectOldRoot(ambiguous, "out/Default"); err == nil {
		t.Errorf("detectOldRoot(ambiguous) = nil; want error")
	}
	if _, err := detectOldRoot(&pb.State{}, "out/Default"); err == nil {
		t.Errorf("detectOldRoot(empty) = nil; want error")
	}

	want := &pb.State{
		BuildTargets: &pb.BuildTargets{Targets: []string{"chrome"}},
		Entries: []*pb.Entry{
			{Name: "/new/ws/out/Default/a.o", CmdHash: []byte("h")},
			{Name: "/new/ws/link", Target: "../rel"},
			{Name: "/old/ws2/sibling.cc"},
			{Name: "/usr/include/stdio.h"},
		},
		MissingOutputs:  []string{"/new/ws/out/Default/m.o", "/other/m.o"},
		MissingDigests:  []string{"/new/ws/src/b.cc", "/other/b.cc"},
		FileBuildLabels: []*pb.FileBuildLabel{{Path: "/new/ws/out/Default/a.o", Mask: 1}, {Path: "/other/x.o", Mask: 2}},
	}
	if got := relocateState(st, "/old/ws", "/new/ws"); got != 5 {
		t.Errorf("relocateState() = %d; want 5", got)
	}
	if diff := cmp.Diff(want, st, protocmp.Transform()); diff != "" {
		t.Errorf("relocateState diff (-want +got):\n%s", diff)
	}
}

// TestRelocateCommand persists a HashFS state in ws1, moves ws1 to ws2, and
// verifies journal handling, wrong -from rejection, in-place relocation, no-op
// re-run without updating .siso_fs_state, and HashFS reload.
func TestRelocateCommand(t *testing.T) {
	ctx := t.Context()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("filepath.EvalSymlinks=%v; want nil", err)
	}
	ws1 := filepath.Join(base, "ws1")
	out1 := filepath.Join(ws1, "out", "Default")
	// build/config/siso marks ws1 as the workspace root for ninjabuild.InitDir.
	for _, d := range []string{out1, filepath.Join(ws1, "build", "config", "siso")} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatalf("os.MkdirAll(%q)=%v; want nil", d, err)
		}
	}

	opts := hashfs.Option{StateFile: filepath.Join(out1, stateFile), CompressLevel: 1}
	hfs, err := hashfs.New(ctx, opts)
	if err != nil {
		t.Fatalf("hashfs.New=%v; want nil", err)
	}
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatalf("hfs.WaitReady=%v; want nil", err)
	}
	mtime := time.Now().Add(-time.Minute).Truncate(time.Second)
	if err := hfs.WriteFile(ctx, out1, "a.o", []byte("obj"), false, mtime, []byte("cmd-a"), nil); err != nil {
		t.Fatalf("hfs.WriteFile=%v; want nil", err)
	}
	if err := hfs.Flush(ctx, out1, []path.Path{"a.o"}); err != nil {
		t.Fatalf("hfs.Flush=%v; want nil", err)
	}
	if err := hfs.Close(ctx); err != nil {
		t.Fatalf("hfs.Close=%v; want nil", err)
	}

	ws2 := filepath.Join(base, "ws2")
	out2 := filepath.Join(ws2, "out", "Default")
	if err := os.Rename(ws1, ws2); err != nil {
		t.Fatalf("os.Rename=%v; want nil", err)
	}

	cmd := &relocateCommand{
		outDir:    ninjabuild.DirFlag{Dir: out2, ConfigRepoDir: "build/config/siso"},
		stateFile: stateFile,
	}

	// Refuse when journal has entries, but allow header-only journal from clean builds.
	journalPath := filepath.Join(out2, stateFile+".journal")
	if err := os.WriteFile(journalPath, []byte("\"digest_function=sha256\"\n{\"name\":\"/old/a.o\"}\n"), 0644); err != nil {
		t.Fatalf("os.WriteFile(journal)=%v; want nil", err)
	}
	if err := cmd.run(ctx); err == nil {
		t.Fatalf("cmd.run(with journal entries)=nil; want error")
	}
	if err := os.WriteFile(journalPath, []byte("\"digest_function=sha256\"\n"), 0644); err != nil {
		t.Fatalf("os.WriteFile(header journal)=%v; want nil", err)
	}

	// Wrong -from is rejected before saving because relocated paths do not exist.
	wrongFrom := &relocateCommand{outDir: cmd.outDir, stateFile: stateFile, from: base}
	if err := wrongFrom.run(ctx); err == nil {
		t.Fatalf("wrongFrom.run=nil; want error")
	}

	if err := cmd.run(ctx); err != nil {
		t.Fatalf("cmd.run=%v; want nil", err)
	}

	// Second run when already at ws2 must be a no-op and leave .siso_fs_state untouched.
	statePath := filepath.Join(out2, stateFile)
	before, err := os.Stat(statePath)
	if err != nil {
		t.Fatalf("os.Stat(%q)=%v; want nil", statePath, err)
	}
	if err := cmd.run(ctx); err != nil {
		t.Fatalf("second cmd.run=%v; want nil", err)
	}
	after, err := os.Stat(statePath)
	if err != nil {
		t.Fatalf("os.Stat(%q)=%v; want nil", statePath, err)
	}
	if !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Errorf("%s was updated on no-op relocate", statePath)
	}

	hfs2, err := hashfs.New(ctx, hashfs.Option{StateFile: statePath})
	if err != nil {
		t.Fatalf("hashfs.New(ws2)=%v; want nil", err)
	}
	defer hfs2.Close(ctx)
	if err := hfs2.WaitReady(ctx); err != nil {
		t.Fatalf("hfs2.WaitReady=%v; want nil", err)
	}
	fi, err := hfs2.Stat(ctx, out2, "a.o")
	if err != nil || !bytes.Equal(fi.CmdHash(), []byte("cmd-a")) {
		t.Errorf("hfs2.Stat(ws2/a.o) = (%v, %v); want cmdhash %q", fi, err, "cmd-a")
	}
}
