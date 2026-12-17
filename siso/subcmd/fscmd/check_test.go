// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package fscmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/subcommands"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/auth/cred"
	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/hashfs"
	pb "go.chromium.org/build/siso/hashfs/proto"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/reapi/merkletree"
	"go.chromium.org/build/siso/reapi/reapitest"
)

func execFSCheck(ctx context.Context, t *testing.T, args ...string) subcommands.ExitStatus {
	t.Helper()
	cmd := Cmd(func() cred.Options { return cred.Options{} })
	flagSet := flag.NewFlagSet("fs", flag.ContinueOnError)
	cmd.SetFlags(flagSet)
	fullArgs := append([]string{"check"}, args...)
	if err := flagSet.Parse(fullArgs); err != nil {
		t.Fatalf("flagSet.Parse(%q)=%v; want nil", fullArgs, err)
	}
	return cmd.Execute(ctx, flagSet)
}

func makeTestWorkspace(t *testing.T) string {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("filepath.EvalSymlinks=%v; want nil", err)
	}
	wsDir := filepath.Join(base, "ws")
	outDir := filepath.Join(wsDir, "out", "Default")
	for _, d := range []string{outDir, filepath.Join(wsDir, "build", "config", "siso")} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatalf("os.MkdirAll(%q)=%v; want nil", d, err)
		}
	}
	return outDir
}

func TestCheckCommand(t *testing.T) {
	ctx := t.Context()
	outDir := makeTestWorkspace(t)

	presentContent := []byte("present-content")
	evictedContent := []byte("evicted-content")
	localContent := []byte("local-header")
	validDirContent := []byte("ok")
	evictedDirContent := []byte("gone")

	presentData := blob.FromBytes(digest.SHA256, "present.o", presentContent)
	evictedData := blob.FromBytes(digest.SHA256, "evicted.o", evictedContent)
	emptyData := blob.FromBytes(digest.SHA256, "empty.stamp", nil)
	localData := blob.FromBytes(digest.SHA256, "local.h", localContent)
	validDirData := blob.FromBytes(digest.SHA256, "valid_dir/ok.txt", validDirContent)
	evictedDirData := blob.FromBytes(digest.SHA256, "evicted_dir/gone.txt", evictedDirContent)

	mtime := time.Now().Add(-time.Minute).Truncate(time.Second)
	localPath := filepath.Join(outDir, "local.h")
	if err := os.WriteFile(localPath, localContent, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(localPath, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	symlinkPath := filepath.Join(outDir, "link.h")
	if err := os.Symlink("local.h", symlinkPath); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"valid_dir", "evicted_dir"} {
		p := filepath.Join(outDir, d)
		if err := os.MkdirAll(p, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}

	statePath := filepath.Join(outDir, stateFile)
	cmdhash := sha256.Sum256([]byte("remote step"))
	actionDg := blob.FromBytes(digest.SHA256, "action", []byte("action-proto")).Digest()
	entries := []merkletree.Entry{
		{Name: "present.o", Data: presentData},
		{Name: "evicted.o", Data: evictedData},
		{Name: "empty.stamp", Data: emptyData},
		{Name: "local.h", Data: localData},
		{Name: "link.h", Target: "local.h"},
		{Name: "valid_dir"},
		{Name: "valid_dir/ok.txt", Data: validDirData},
		{Name: "evicted_dir"},
		{Name: "evicted_dir/gone.txt", Data: evictedDirData},
	}

	hfs, err := hashfs.New(ctx, hashfs.Option{
		StateFile:   statePath,
		OutputLocal: func(context.Context, string, bool) bool { return false },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady=%v", err)
	}
	updates := make([]hashfs.UpdateEntry, 0, len(entries))
	for _, ent := range entries {
		mode := fs.FileMode(0644)
		if ent.Target != "" {
			mode |= fs.ModeSymlink
		} else if ent.Data.IsZero() {
			mode |= fs.ModeDir
		}
		updates = append(updates, hashfs.UpdateEntry{
			Name:    ent.Name,
			Entry:   &ent,
			Mode:    mode,
			ModTime: mtime,
			CmdHash: cmdhash[:],
			Action:  actionDg,
			IsLocal: ent.Name == "local.h" || ent.Name == "link.h",
		})
	}
	if err := hfs.Update(ctx, outDir, updates); err != nil {
		t.Fatalf("Update=%v", err)
	}
	hfs.UpdateBuildLabelMask(ctx, outDir, "target-1", []string{"present.o", "evicted.o", "evicted_dir/gone.txt"})
	if err := os.Chtimes(localPath, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"valid_dir", "evicted_dir"} {
		if err := os.Chtimes(filepath.Join(outDir, d), mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	hfs.SetBuildTargets(ctx, []string{"all"}, true)
	if err := hfs.Close(ctx); err != nil {
		t.Fatalf("Close=%v", err)
	}

	// 1. Check against CAS 1 containing all remote blobs: state file must not
	// be rewritten, and HashFS reload remains clean.
	fake1 := &reapitest.Fake{}
	cl1 := reapitest.New(ctx, t, fake1)
	defer cl1.Close()
	for _, content := range [][]byte{presentContent, evictedContent, validDirContent, evictedDirContent} {
		if _, err := fake1.Put(ctx, content); err != nil {
			t.Fatalf("fake1.Put=%v", err)
		}
	}

	beforeAllExist, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	status := execFSCheck(ctx, t,
		"-C", outDir,
		"--fs_state", stateFile,
		"-reapi_address", fake1.Addr,
		"-reapi_insecure",
		"-reapi_instance", "projects/siso-test/instances/default_instance",
	)
	if status != subcommands.ExitSuccess {
		t.Fatalf("execFSCheck(all exist)=%v; want ExitSuccess", status)
	}
	afterAllExist, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(beforeAllExist, afterAllExist) || !beforeAllExist.ModTime().Equal(afterAllExist.ModTime()) {
		t.Errorf("%s was rewritten when all blobs existed in RBE CAS", statePath)
	}

	// 2. Check against CAS 2 where evicted.o and evicted_dir/gone.txt are missing
	// (and local.h is also absent from CAS, which must still be kept because it
	// exists locally).
	fake2 := &reapitest.Fake{}
	cl2 := reapitest.New(ctx, t, fake2)
	defer cl2.Close()
	for _, content := range [][]byte{presentContent, validDirContent} {
		if _, err := fake2.Put(ctx, content); err != nil {
			t.Fatalf("fake2.Put=%v", err)
		}
	}

	status = execFSCheck(ctx, t,
		"-C", outDir,
		"--fs_state", stateFile,
		"-reapi_address", fake2.Addr,
		"-reapi_insecure",
		"-reapi_instance", "projects/siso-test/instances/default_instance",
	)
	if status != subcommands.ExitSuccess {
		t.Fatalf("execFSCheck(missing blobs)=%v; want ExitSuccess", status)
	}

	st, err := hashfs.Load(ctx, hashfs.Option{StateFile: statePath})
	if err != nil {
		t.Fatalf("hashfs.Load=%v", err)
	}
	if st.BuildTargets != nil {
		t.Errorf("st.BuildTargets=%v; want nil after discarding entries", st.BuildTargets)
	}
	labelPaths := make(map[string]bool, len(st.FileBuildLabels))
	for _, l := range st.FileBuildLabels {
		labelPaths[l.Path] = true
	}
	if !labelPaths[filepath.ToSlash(filepath.Join(outDir, "present.o"))] {
		t.Errorf("FileBuildLabels missing present.o: %v", labelPaths)
	}
	if labelPaths[filepath.ToSlash(filepath.Join(outDir, "evicted.o"))] {
		t.Errorf("FileBuildLabels still has discarded evicted.o: %v", labelPaths)
	}
	if labelPaths[filepath.ToSlash(filepath.Join(outDir, "evicted_dir/gone.txt"))] {
		t.Errorf("FileBuildLabels still has discarded evicted_dir/gone.txt: %v", labelPaths)
	}

	// 3. Running check again against CAS 2 must be a no-op and not rewrite state.
	beforeNoop, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	status = execFSCheck(ctx, t,
		"-C", outDir,
		"--fs_state", stateFile,
		"-reapi_address", fake2.Addr,
		"-reapi_insecure",
		"-reapi_instance", "projects/siso-test/instances/default_instance",
	)
	if status != subcommands.ExitSuccess {
		t.Fatalf("second execFSCheck=%v; want ExitSuccess", status)
	}
	afterNoop, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(beforeNoop, afterNoop) || !beforeNoop.ModTime().Equal(afterNoop.ModTime()) {
		t.Errorf("%s was rewritten on second no-op check", statePath)
	}

	// 4. Reload with HashFS and verify kept/discarded/invalidated entries and IsClean.
	hfs2, err := hashfs.New(ctx, hashfs.Option{
		StateFile:   statePath,
		OutputLocal: func(context.Context, string, bool) bool { return false },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs2.Close(ctx)
	if err := hfs2.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady=%v", err)
	}
	if hfs2.IsClean([]string{"all"}) {
		t.Errorf("IsClean=true after remote blobs were discarded; want false")
	}
	for _, name := range []string{"present.o", "empty.stamp", "local.h", "link.h", "valid_dir", "valid_dir/ok.txt"} {
		fi, err := hfs2.Stat(ctx, outDir, path.Path(name))
		if err != nil {
			t.Errorf("Stat(%q)=%v; want nil", name, err)
			continue
		}
		if !bytes.Equal(fi.CmdHash(), cmdhash[:]) {
			t.Errorf("%q CmdHash=%x; want %x", name, fi.CmdHash(), cmdhash[:])
		}
	}
	for _, missing := range []string{"evicted.o", "evicted_dir/gone.txt"} {
		if _, err := hfs2.Stat(ctx, outDir, path.Path(missing)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Stat(%q) err=%v; want fs.ErrNotExist", missing, err)
		}
	}
	if fi, err := hfs2.Stat(ctx, outDir, "evicted_dir"); err == nil && len(fi.CmdHash()) != 0 {
		t.Errorf("evicted_dir retained CmdHash=%x after inner blob was discarded; want invalidated", fi.CmdHash())
	}
}

func TestCheckCommand_Journal(t *testing.T) {
	ctx := t.Context()
	outDir := makeTestWorkspace(t)

	statePath := filepath.Join(outDir, stateFile)
	evictedDigest := digest.SHA256.FromBytes([]byte("evicted"))
	st := &pb.State{
		DigestFunction: int32(rpb.DigestFunction_SHA256),
		Entries: []*pb.Entry{
			{
				Name:    filepath.ToSlash(filepath.Join(outDir, "evicted.o")),
				Kind:    pb.Entry_KIND_FILE,
				Digest:  &pb.Digest{Hash: evictedDigest.Hash, SizeBytes: evictedDigest.SizeBytes},
				CmdHash: []byte("cmd"),
			},
		},
	}
	if err := hashfs.Save(ctx, st, hashfs.Option{StateFile: statePath}); err != nil {
		t.Fatal(err)
	}

	fake := &reapitest.Fake{}
	cl := reapitest.New(ctx, t, fake)
	defer cl.Close()

	// Refuse when journal has entries.
	journalPath := statePath + ".journal"
	if err := os.WriteFile(journalPath, []byte("\"digest_function=sha256\"\n{\"name\":\"/old/a.o\"}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	status := execFSCheck(ctx, t,
		"-C", outDir,
		"-reapi_address", fake.Addr,
		"-reapi_insecure",
		"-reapi_instance", "projects/siso-test/instances/default_instance",
	)
	if status == subcommands.ExitSuccess {
		t.Fatalf("execFSCheck(with journal entries)=ExitSuccess; want failure")
	}

	// Allow header-only journal left by clean no-op builds.
	if err := os.WriteFile(journalPath, []byte("\"digest_function=sha256\"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	status = execFSCheck(ctx, t,
		"-C", outDir,
		"-reapi_address", fake.Addr,
		"-reapi_insecure",
		"-reapi_instance", "projects/siso-test/instances/default_instance",
	)
	if status != subcommands.ExitSuccess {
		t.Fatalf("execFSCheck(header-only journal)=%v; want ExitSuccess", status)
	}
	got, err := hashfs.Load(ctx, hashfs.Option{StateFile: statePath})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Entries) != 0 {
		t.Errorf("len(Entries)=%d; want 0", len(got.Entries))
	}
}

func TestCheckCommand_DigestFunction(t *testing.T) {
	ctx := t.Context()
	outDir := makeTestWorkspace(t)

	blake3, err := digest.Lookup(rpb.DigestFunction_BLAKE3)
	if err != nil {
		t.Fatal(err)
	}
	presentContent := []byte("blake3-present")
	missingContent := []byte("blake3-missing")
	presentDg := blake3.FromBytes(presentContent)
	missingDg := blake3.FromBytes(missingContent)

	statePath := filepath.Join(outDir, stateFile)
	st := &pb.State{
		DigestFunction: int32(rpb.DigestFunction_BLAKE3),
		Entries: []*pb.Entry{
			{
				Name:    filepath.ToSlash(filepath.Join(outDir, "present.o")),
				Kind:    pb.Entry_KIND_FILE,
				Digest:  &pb.Digest{Hash: presentDg.Hash, SizeBytes: presentDg.SizeBytes},
				CmdHash: []byte("cmd"),
			},
			{
				Name:    filepath.ToSlash(filepath.Join(outDir, "missing.o")),
				Kind:    pb.Entry_KIND_FILE,
				Digest:  &pb.Digest{Hash: missingDg.Hash, SizeBytes: missingDg.SizeBytes},
				CmdHash: []byte("cmd"),
			},
		},
	}
	if err := hashfs.Save(ctx, st, hashfs.Option{StateFile: statePath}); err != nil {
		t.Fatal(err)
	}

	fake := &reapitest.Fake{DigestFunction: blake3}
	cl := reapitest.NewWithOption(ctx, t, fake, reapi.Option{DigestFunction: "blake3"})
	defer cl.Close()
	if _, err := fake.Put(ctx, presentContent); err != nil {
		t.Fatal(err)
	}

	// Default sha256 client must reject blake3 state without modifying it.
	status := execFSCheck(ctx, t,
		"-C", outDir,
		"-reapi_address", fake.Addr,
		"-reapi_insecure",
		"-reapi_instance", "projects/siso-test/instances/default_instance",
	)
	if status == subcommands.ExitSuccess {
		t.Fatalf("execFSCheck(digest mismatch)=ExitSuccess; want failure")
	}

	// Matching -reapi_digest_function=blake3 succeeds and discards only missing.o.
	status = execFSCheck(ctx, t,
		"-C", outDir,
		"-reapi_address", fake.Addr,
		"-reapi_insecure",
		"-reapi_instance", "projects/siso-test/instances/default_instance",
		"-reapi_digest_function", "blake3",
	)
	if status != subcommands.ExitSuccess {
		t.Fatalf("execFSCheck(blake3)=%v; want ExitSuccess", status)
	}
	got, err := hashfs.Load(ctx, hashfs.Option{StateFile: statePath})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Entries) != 1 || filepath.Base(got.Entries[0].Name) != "present.o" {
		t.Errorf("Entries=%v; want only present.o", got.Entries)
	}
}

func TestCheckCommand_MultiBatch(t *testing.T) {
	ctx := t.Context()
	outDir := makeTestWorkspace(t)

	fake := &reapitest.Fake{}
	cl := reapitest.New(ctx, t, fake)
	defer cl.Close()

	const total = 2500 // spans multiple 2000-digest FindMissingBlobs batches
	presentIdx := map[int]bool{
		1:         true,
		1999:      true,
		2000:      true,
		total - 2: true,
	}
	entries := make([]*pb.Entry, 0, total+4)
	sharedMissingDg := digest.SHA256.FromBytes([]byte("shared-missing"))
	sharedPresentContent := []byte("shared-present")
	sharedPresentDg := digest.SHA256.FromBytes(sharedPresentContent)
	if _, err := fake.Put(ctx, sharedPresentContent); err != nil {
		t.Fatalf("fake.Put(shared-present)=%v", err)
	}

	for i := range total {
		content := fmt.Appendf(nil, "blob-%d", i)
		dg := digest.SHA256.FromBytes(content)
		if presentIdx[i] {
			if _, err := fake.Put(ctx, content); err != nil {
				t.Fatalf("fake.Put(%d)=%v", i, err)
			}
		}
		entries = append(entries, &pb.Entry{
			Name:    filepath.ToSlash(filepath.Join(outDir, fmt.Sprintf("obj/%04d.o", i))),
			Kind:    pb.Entry_KIND_FILE,
			Digest:  &pb.Digest{Hash: dg.Hash, SizeBytes: dg.SizeBytes},
			CmdHash: []byte("cmd"),
		})
	}
	// Two entries sharing the same missing digest must both be discarded;
	// two entries sharing the same present digest must both be kept.
	for _, dup := range []string{"dup_miss1.o", "dup_miss2.o"} {
		entries = append(entries, &pb.Entry{
			Name:    filepath.ToSlash(filepath.Join(outDir, dup)),
			Kind:    pb.Entry_KIND_FILE,
			Digest:  &pb.Digest{Hash: sharedMissingDg.Hash, SizeBytes: sharedMissingDg.SizeBytes},
			CmdHash: []byte("cmd"),
		})
	}
	for _, dup := range []string{"dup_ok1.o", "dup_ok2.o"} {
		entries = append(entries, &pb.Entry{
			Name:    filepath.ToSlash(filepath.Join(outDir, dup)),
			Kind:    pb.Entry_KIND_FILE,
			Digest:  &pb.Digest{Hash: sharedPresentDg.Hash, SizeBytes: sharedPresentDg.SizeBytes},
			CmdHash: []byte("cmd"),
		})
	}

	statePath := filepath.Join(outDir, stateFile)
	st := &pb.State{
		DigestFunction: int32(rpb.DigestFunction_SHA256),
		BuildTargets:   &pb.BuildTargets{Targets: []string{"all"}},
		Entries:        entries,
	}
	if err := hashfs.Save(ctx, st, hashfs.Option{StateFile: statePath}); err != nil {
		t.Fatal(err)
	}

	status := execFSCheck(ctx, t,
		"-C", outDir,
		"-reapi_address", fake.Addr,
		"-reapi_insecure",
		"-reapi_instance", "projects/siso-test/instances/default_instance",
	)
	if status != subcommands.ExitSuccess {
		t.Fatalf("execFSCheck(multi-batch)=%v; want ExitSuccess", status)
	}

	got, err := hashfs.Load(ctx, hashfs.Option{StateFile: statePath})
	if err != nil {
		t.Fatal(err)
	}
	if got.BuildTargets != nil {
		t.Errorf("BuildTargets=%v; want nil", got.BuildTargets)
	}
	wantKept := len(presentIdx) + 2
	if len(got.Entries) != wantKept {
		t.Fatalf("len(Entries)=%d; want %d", len(got.Entries), wantKept)
	}
	kept := make(map[string]bool, len(got.Entries))
	for _, e := range got.Entries {
		kept[e.Name] = true
	}
	for _, missing := range []string{
		filepath.ToSlash(filepath.Join(outDir, "obj/0000.o")),
		filepath.ToSlash(filepath.Join(outDir, fmt.Sprintf("obj/%04d.o", total-1))),
		filepath.ToSlash(filepath.Join(outDir, "dup_miss1.o")),
		filepath.ToSlash(filepath.Join(outDir, "dup_miss2.o")),
	} {
		if kept[missing] {
			t.Errorf("missing entry %q was kept; want discarded", missing)
		}
	}
	for _, name := range []string{
		filepath.ToSlash(filepath.Join(outDir, "obj/0001.o")),
		filepath.ToSlash(filepath.Join(outDir, "obj/1999.o")),
		filepath.ToSlash(filepath.Join(outDir, "obj/2000.o")),
		filepath.ToSlash(filepath.Join(outDir, fmt.Sprintf("obj/%04d.o", total-2))),
		filepath.ToSlash(filepath.Join(outDir, "dup_ok1.o")),
		filepath.ToSlash(filepath.Join(outDir, "dup_ok2.o")),
	} {
		if !kept[name] {
			t.Errorf("present entry %q was discarded; want kept", name)
		}
	}
}

func TestCheckCommand_AllLocal(t *testing.T) {
	ctx := t.Context()
	outDir := makeTestWorkspace(t)

	localPath := filepath.Join(outDir, "local.o")
	localContent := []byte("local-obj")
	if err := os.WriteFile(localPath, localContent, 0644); err != nil {
		t.Fatal(err)
	}
	localDg := digest.SHA256.FromBytes(localContent)
	emptyDg := digest.SHA256.Empty()

	statePath := filepath.Join(outDir, stateFile)
	st := &pb.State{
		DigestFunction: int32(rpb.DigestFunction_SHA256),
		BuildTargets:   &pb.BuildTargets{Targets: []string{"all"}},
		Entries: []*pb.Entry{
			{
				Name:    filepath.ToSlash(localPath),
				Kind:    pb.Entry_KIND_FILE,
				Digest:  &pb.Digest{Hash: localDg.Hash, SizeBytes: localDg.SizeBytes},
				CmdHash: []byte("cmd"),
			},
			{
				Name:    filepath.ToSlash(filepath.Join(outDir, "empty.stamp")),
				Kind:    pb.Entry_KIND_FILE,
				Digest:  &pb.Digest{Hash: emptyDg.Hash, SizeBytes: emptyDg.SizeBytes},
				CmdHash: []byte("cmd"),
			},
		},
	}
	if err := hashfs.Save(ctx, st, hashfs.Option{StateFile: statePath}); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}

	// No remote non-empty blobs to check: succeeds without contacting CAS.
	status := execFSCheck(ctx, t,
		"-C", outDir,
		"-reapi_address", "127.0.0.1:1",
		"-reapi_insecure",
		"-reapi_instance", "projects/siso-test/instances/default_instance",
	)
	if status != subcommands.ExitSuccess {
		t.Fatalf("execFSCheck(all local)=%v; want ExitSuccess", status)
	}
	after, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Errorf("%s was rewritten when no remote entries needed checking", statePath)
	}
}

type stubMissingFinder struct {
	mu      sync.Mutex
	batches [][]digest.Digest
	missing []digest.Digest
	err     error
}

func (f *stubMissingFinder) Missing(_ context.Context, blobs []digest.Digest) ([]digest.Digest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make([]digest.Digest, len(blobs))
	copy(cp, blobs)
	f.batches = append(f.batches, cp)
	if f.err != nil {
		return nil, f.err
	}
	return f.missing, nil
}

func TestDiscardMissingEntries_ErrorLeavesStateUnchanged(t *testing.T) {
	ctx := t.Context()
	dg := digest.SHA256.FromBytes([]byte("blob"))
	st := &pb.State{
		BuildTargets: &pb.BuildTargets{Targets: []string{"all"}},
		Entries: []*pb.Entry{
			{
				Name:    "/ws/out/a.o",
				Kind:    pb.Entry_KIND_FILE,
				Digest:  &pb.Digest{Hash: dg.Hash, SizeBytes: dg.SizeBytes},
				CmdHash: []byte("cmd"),
			},
		},
	}
	wantErr := errors.New("rpc unavailable")
	finder := &stubMissingFinder{err: wantErr}
	_, err := discardMissingEntries(ctx, st, []int{0}, finder)
	if !errors.Is(err, wantErr) {
		t.Fatalf("discardMissingEntries err=%v; want %v", err, wantErr)
	}
	if len(st.Entries) != 1 || st.BuildTargets == nil {
		t.Errorf("state was mutated on error: entries=%d buildTargets=%v", len(st.Entries), st.BuildTargets)
	}
}

func TestDiscardMissingEntries_BatchingAndDeduplication(t *testing.T) {
	ctx := t.Context()
	const uniqueCount = findMissingBatchSize + 5
	entries := make([]*pb.Entry, 0, uniqueCount+1)
	candidates := make([]int, 0, uniqueCount+1)
	for i := range uniqueCount {
		dg := digest.SHA256.FromBytes(fmt.Appendf(nil, "b-%d", i))
		entries = append(entries, &pb.Entry{
			Name:   fmt.Sprintf("/ws/out/%d.o", i),
			Kind:   pb.Entry_KIND_FILE,
			Digest: &pb.Digest{Hash: dg.Hash, SizeBytes: dg.SizeBytes},
		})
		candidates = append(candidates, i)
	}
	// Duplicate digest of entry 0 must not be queried twice.
	entries = append(entries, &pb.Entry{
		Name:   "/ws/out/dup.o",
		Kind:   pb.Entry_KIND_FILE,
		Digest: entries[0].Digest,
	})
	candidates = append(candidates, uniqueCount)

	finder := &stubMissingFinder{}
	res, err := discardMissingEntries(ctx, &pb.State{Entries: entries}, candidates, finder)
	if err != nil {
		t.Fatalf("discardMissingEntries=%v; want nil", err)
	}
	if res.checkedEntries != uniqueCount+1 || res.checkedDigests != uniqueCount {
		t.Errorf("checkResult=%+v; want checkedEntries=%d checkedDigests=%d", res, uniqueCount+1, uniqueCount)
	}
	if len(finder.batches) != 2 {
		t.Fatalf("len(batches)=%d; want 2", len(finder.batches))
	}
	totalQueried := 0
	for i, b := range finder.batches {
		if len(b) == 0 || len(b) > findMissingBatchSize {
			t.Errorf("batch[%d] len=%d; want 1..%d", i, len(b), findMissingBatchSize)
		}
		totalQueried += len(b)
	}
	if totalQueried != uniqueCount {
		t.Errorf("totalQueried=%d; want %d", totalQueried, uniqueCount)
	}
}

func TestDiscardMissingEntries_DirInvalidationCmdHash(t *testing.T) {
	ctx := t.Context()
	missingDg := digest.SHA256.FromBytes([]byte("missing"))
	missingPB := &pb.Digest{Hash: missingDg.Hash, SizeBytes: missingDg.SizeBytes}

	st := &pb.State{
		BuildTargets: &pb.BuildTargets{Targets: []string{"all"}},
		Entries: []*pb.Entry{
			// Same CmdHash: enclosing dir output must be discarded.
			{Name: "/ws/out/same_dir", Kind: pb.Entry_KIND_DIR, CmdHash: []byte("cmd-same")},
			{Name: "/ws/out/same_dir/sub", Kind: pb.Entry_KIND_DIR, CmdHash: []byte("cmd-same")},
			{Name: "/ws/out/same_dir/sub/gone.txt", Kind: pb.Entry_KIND_FILE, Digest: missingPB, CmdHash: []byte("cmd-same")},
			// Different CmdHash: unrelated parent dir target must be kept.
			{Name: "/ws/out/other_dir", Kind: pb.Entry_KIND_DIR, CmdHash: []byte("cmd-mkdir")},
			{Name: "/ws/out/other_dir/gone.o", Kind: pb.Entry_KIND_FILE, Digest: missingPB, CmdHash: []byte("cmd-cxx")},
			// Missing child without CmdHash (e.g. actions.copy): enclosing dir must be discarded.
			{Name: "/ws/out/copied_dir", Kind: pb.Entry_KIND_DIR, CmdHash: []byte("cmd-copy")},
			{Name: "/ws/out/copied_dir/gone.txt", Kind: pb.Entry_KIND_FILE, Digest: missingPB},
		},
	}

	finder := &stubMissingFinder{missing: []digest.Digest{missingDg}}
	res, err := discardMissingEntries(ctx, st, []int{2, 4, 6}, finder)
	if err != nil {
		t.Fatalf("discardMissingEntries=%v; want nil", err)
	}
	if res.discardedFiles != 3 || res.discardedDirs != 3 {
		t.Errorf("checkResult=%+v; want discardedFiles=3 discardedDirs=3", res)
	}
	var gotNames []string
	for _, ent := range st.Entries {
		gotNames = append(gotNames, ent.Name)
	}
	wantNames := []string{"/ws/out/other_dir"}
	if diff := cmp.Diff(wantNames, gotNames); diff != "" {
		t.Errorf("remaining Entries mismatch; -want +got:\n%s", diff)
	}
}

func TestCheckCommand_ValidationErrors(t *testing.T) {
	ctx := t.Context()
	outDir := makeTestWorkspace(t)

	t.Run("UnexpectedArgs", func(t *testing.T) {
		status := execFSCheck(ctx, t,
			"-C", outDir,
			"-reapi_address", "127.0.0.1:1",
			"-reapi_insecure",
			"extra-arg",
		)
		if status != subcommands.ExitUsageError {
			t.Errorf("execFSCheck(extra-arg)=%v; want ExitUsageError", status)
		}
	})

	t.Run("InvalidReapiOption", func(t *testing.T) {
		t.Setenv("SISO_PROJECT", "")
		t.Setenv("SISO_REAPI_INSTANCE", "")
		t.Setenv("SISO_REAPI_ADDRESS", "")
		status := execFSCheck(ctx, t, "-C", outDir, "-project", "", "-reapi_instance", "default_instance")
		if status != subcommands.ExitFailure {
			t.Errorf("execFSCheck(invalid reapi)=%v; want ExitFailure", status)
		}
	})
}
