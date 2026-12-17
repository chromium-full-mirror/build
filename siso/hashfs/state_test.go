// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	mathrand "math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/hashfs"
	pb "go.chromium.org/build/siso/hashfs/proto"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

// mockState returns a mock hashfs state with two entries for testing.
func mockState(t *testing.T) *pb.State {
	t.Helper()

	// Add enough entries to make sure that the state file is > 100kB, so that we exercise
	// enough of any block-based compression code.
	state := &pb.State{}
	randomBytes := make([]byte, 1024)
	if _, err := rand.Read(randomBytes); err != nil {
		t.Fatalf("rand.Read(...)=%v; want nil error", err)
	}
	for i := range 100 {
		state.Entries = append(state.Entries, &pb.Entry{
			Id: &pb.FileID{
				ModTime: int64(i),
			},
			Name:    fmt.Sprintf("file%d", i),
			CmdHash: randomBytes,
		})
	}

	// Ensure that the state file when serialized is > 500kB.
	b, err := proto.Marshal(state)
	if err != nil {
		t.Fatalf("proto.Marshal(%v)=%v; want nil error", state, err)
	}
	if len(b) < 100*1024 {
		t.Fatalf("len(b)=%d; want >100kB", len(b))
	}

	return state
}

func TestLoadMissingStateFile(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
	}

	// Handle the case where the state file doesn't exist.
	t.Logf("initial load (fs state doesn't exist)")
	loadedState, err := hashfs.Load(ctx, opts)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Load(...)=%v, %v; want %v", loadedState, err, fs.ErrNotExist)
	}
}

func TestLoadSaveEmptyState(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
	}

	// Saving an empty state works.
	t.Logf("initial save (empty state)")
	savedState := &pb.State{}
	if err := hashfs.Save(ctx, savedState, opts); err != nil {
		t.Errorf("Save(...)=%v; want nil", err)
	}

	// Loading the saved empty state file works.
	t.Logf("second load (empty state)")
	loadedState, err := hashfs.Load(ctx, opts)
	if err != nil {
		t.Errorf("Load(...)=%v, %v; want nil err", loadedState, err)
	}

	// Loaded state should be equal to the saved state.
	if diff := cmp.Diff(savedState, loadedState, protocmp.Transform()); diff != "" {
		t.Errorf("Load(...) diff -want +got:\n%s", diff)
	}
}

func TestLoadSave(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	savedState := mockState(t)

	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
		UseMmap:       true,
	}

	// Save a mock state.
	if err := hashfs.Save(ctx, savedState, opts); err != nil {
		t.Fatalf("Save(...)=%v; want nil", err)
	}

	// Verify the file starts with the zstd magic (empty frame prefix).
	b, err := os.ReadFile(opts.StateFile)
	if err != nil {
		t.Fatalf("Could not read %q: %v", opts.StateFile, err)
	}
	// Zstd magic is 0xFD2FB528 (little-endian: 0x28 0xB5 0x2F 0xFD).
	if got, want := b[:4], []byte{0x28, 0xb5, 0x2f, 0xfd}; !bytes.Equal(got, want) {
		t.Errorf("Save(...) magic = %x, want %x (zstd magic)", got, want)
	}

	// Load the saved state.
	loadedState, err := hashfs.Load(ctx, opts)
	if err != nil {
		t.Fatalf("Load(...)=%v, %v; want nil err", loadedState, err)
	}

	// Compare the loaded state with the saved state.
	if diff := cmp.Diff(savedState, loadedState, protocmp.Transform()); diff != "" {
		t.Errorf("Load(...) diff -want +got:\n%s", diff)
	}
}

// TestLoadSaveSmallState tests saving and loading a small state (~3kB) split
// across many compression threads, where individual chunks (~100B) may cause
// zstd's EncodeAll to reallocate its destination buffer during sequence encoding.
func TestLoadSaveSmallState(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	savedState := &pb.State{}
	for i := range 20 {
		savedState.Entries = append(savedState.Entries, &pb.Entry{
			Id:      &pb.FileID{ModTime: int64(i + 1)},
			Name:    fmt.Sprintf("/path/to/workspace/out/siso/gen/dir%d/file%d.h", i/3, i),
			Digest:  &pb.Digest{Hash: fmt.Sprintf("%064x", i+1), SizeBytes: int64(i * 10)},
			CmdHash: []byte("someCommandHash"),
		})
	}

	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	for _, useMmap := range []bool{false, true} {
		t.Run(fmt.Sprintf("mmap_%v", useMmap), func(t *testing.T) {
			opts := hashfs.Option{
				StateFile:       filepath.Join(dir, fmt.Sprintf(".siso_fs_state_%v", useMmap)),
				CompressLevel:   1,
				CompressThreads: 32,
				UseMmap:         useMmap,
			}
			if err := hashfs.Save(ctx, savedState, opts); err != nil {
				t.Fatalf("Save(...)=%v; want nil", err)
			}
			loadedState, err := hashfs.Load(ctx, opts)
			if err != nil {
				t.Fatalf("Load(...)=%v, %v; want nil err", loadedState, err)
			}
			if diff := cmp.Diff(savedState, loadedState, protocmp.Transform()); diff != "" {
				t.Errorf("Load(...) diff -want +got:\n%s", diff)
			}
		})
	}
}

// TestLoadLegacyGzip tests that old gzip-compressed state files can still be loaded.
func TestLoadLegacyGzip(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	savedState := mockState(t)

	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	stateFile := filepath.Join(dir, ".siso_fs_state")

	// Manually create a gzip-compressed state file (simulating an old siso version).
	data, err := proto.Marshal(savedState)
	if err != nil {
		t.Fatalf("proto.Marshal(...)=%v; want nil", err)
	}
	var buf bytes.Buffer
	gw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		t.Fatalf("gzip.NewWriterLevel(...)=%v; want nil", err)
	}
	if _, err := gw.Write(data); err != nil {
		t.Fatalf("gzip.Write(...)=%v; want nil", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip.Close(...)=%v; want nil", err)
	}
	if err := os.WriteFile(stateFile, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("WriteFile(...)=%v; want nil", err)
	}

	// Loading the gzip file should work via backward compat.
	opts := hashfs.Option{
		StateFile:     stateFile,
		CompressLevel: 1,
	}
	loadedState, err := hashfs.Load(ctx, opts)
	if err != nil {
		t.Fatalf("Load(...)=%v, %v; want nil err", loadedState, err)
	}
	if diff := cmp.Diff(savedState, loadedState, protocmp.Transform()); diff != "" {
		t.Errorf("Load(...) diff -want +got:\n%s", diff)
	}
}

func TestState(t *testing.T) {
	ctx := t.Context()

	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
	}

	hashFS, err := hashfs.New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)

	err = hashFS.WaitReady(ctx)
	if err != nil {
		t.Fatalf("WaitReady=%v; want nil", err)
	}

	err = hashFS.WriteFile(ctx, dir, path.Path("stamp"), nil, false, time.Now(), []byte("dummy-cmdhash"), nil)
	if err != nil {
		t.Errorf("WriteFile(...)=%v; want nil error", err)
	}

	st := hashFS.State(ctx)
	m := hashfs.StateMap(digest.SHA256, st)
	_, ok := m[filepath.ToSlash(filepath.Join(dir, "stamp"))]
	if !ok {
		names := make([]string, 0, len(m))
		for k := range m {
			names = append(names, k)
		}
		sort.Strings(names)
		t.Errorf("stamp entry not exists? %q", names)
	}
}

func TestStateRecordsDigestFunction(t *testing.T) {
	ctx := t.Context()

	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	blake3, err := digest.Lookup(rpb.DigestFunction_BLAKE3)
	if err != nil {
		t.Fatal(err)
	}

	opts := hashfs.Option{
		StateFile:      filepath.Join(dir, ".siso_fs_state"),
		CompressLevel:  1,
		DigestFunction: blake3,
	}
	hashFS, err := hashfs.New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	if err := hashFS.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady=%v; want nil", err)
	}

	st := hashFS.State(ctx)
	if got, want := st.GetDigestFunction(), int32(rpb.DigestFunction_BLAKE3); got != want {
		t.Errorf("State().DigestFunction = %d, want %d", got, want)
	}
}

// TestStateDigestFunction verifies that read-only consumers can recover the
// function that computed a persisted state, so StateMap keeps the entries
// instead of discarding them under a hardcoded SHA-256.
func TestStateDigestFunction(t *testing.T) {
	blake3, err := digest.Lookup(rpb.DigestFunction_BLAKE3)
	if err != nil {
		t.Fatal(err)
	}
	st := &pb.State{
		DigestFunction: int32(rpb.DigestFunction_BLAKE3),
		Entries:        []*pb.Entry{{Name: "foo"}},
	}
	fn, err := hashfs.StateDigestFunction(st)
	if err != nil {
		t.Fatalf("StateDigestFunction=%v; want nil", err)
	}
	if got, want := fn, blake3; got != want {
		t.Errorf("StateDigestFunction = %v, want %v", got, want)
	}
	if _, ok := hashfs.StateMap(fn, st)["foo"]; !ok {
		t.Errorf("StateMap(StateDigestFunction(st), st) discarded entries")
	}

	// A legacy state without a recorded function means SHA-256.
	fn, err = hashfs.StateDigestFunction(&pb.State{})
	if err != nil {
		t.Fatalf("StateDigestFunction(empty)=%v; want nil", err)
	}
	if got, want := fn, digest.SHA256; got != want {
		t.Errorf("StateDigestFunction(empty) = %v, want %v", got, want)
	}
}

// TestNewDiscardsStateOnDigestFunctionChange verifies that reopening an out dir
// under a different -reapi_digest_function discards the persisted (now stale)
// digests rather than trusting them. Reopening under the same function keeps
// them.
func TestNewDiscardsStateOnDigestFunctionChange(t *testing.T) {
	ctx := t.Context()

	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
	}
	stampName := filepath.ToSlash(filepath.Join(dir, "stamp"))

	// Build state under sha256 (the default) and persist it.
	hashFS1, err := hashfs.New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := hashFS1.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady=%v; want nil", err)
	}
	if err := hashFS1.WriteFile(ctx, dir, "stamp", nil, false, time.Now(), []byte("dummy-cmdhash"), nil); err != nil {
		t.Fatalf("WriteFile(...)=%v; want nil", err)
	}
	st1 := hashFS1.State(ctx)
	if _, ok := hashfs.StateMap(digest.SHA256, st1)[stampName]; !ok {
		t.Fatalf("stamp entry missing from persisted state")
	}
	hashFS1.Close(ctx)
	if err := hashfs.Save(ctx, st1, opts); err != nil {
		t.Fatalf("Save(...)=%v; want nil", err)
	}

	// Reopen under the same function: the entry survives.
	hashFSSame, err := hashfs.New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := hashFSSame.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady=%v; want nil", err)
	}
	if _, ok := hashfs.StateMap(digest.SHA256, hashFSSame.State(ctx))[stampName]; !ok {
		t.Errorf("stamp entry discarded when reopened under the same digest function")
	}
	hashFSSame.Close(ctx)

	// Reopen under a different function: the stale entry is discarded.
	blake3, err := digest.Lookup(rpb.DigestFunction_BLAKE3)
	if err != nil {
		t.Fatal(err)
	}
	opts2 := opts
	opts2.DigestFunction = blake3
	hashFS2, err := hashfs.New(ctx, opts2)
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS2.Close(ctx)
	if err := hashFS2.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady=%v; want nil", err)
	}
	if _, ok := hashfs.StateMap(blake3, hashFS2.State(ctx))[stampName]; ok {
		t.Errorf("stamp entry survived a digest function change; want discarded")
	}
}

// TestStateKeepsEntriesAcrossReopenNonSHA256 verifies that the digest
// function recorded in the persisted state survives a save/load round trip:
// state built and reopened under BLAKE3 keeps its entries. If the recorded
// function were dropped on save, the state would read back as SHA-256 and the
// reopen under BLAKE3 would wrongly discard it — a case neither the same-
// function (sha256) keep test nor the function-change discard test can catch.
func TestStateKeepsEntriesAcrossReopenNonSHA256(t *testing.T) {
	ctx := t.Context()

	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	blake3, err := digest.Lookup(rpb.DigestFunction_BLAKE3)
	if err != nil {
		t.Fatal(err)
	}
	opts := hashfs.Option{
		StateFile:      filepath.Join(dir, ".siso_fs_state"),
		CompressLevel:  1,
		DigestFunction: blake3,
	}
	stampName := filepath.ToSlash(filepath.Join(dir, "stamp"))

	// Build state under BLAKE3 and persist it.
	hashFS1, err := hashfs.New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := hashFS1.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady=%v; want nil", err)
	}
	if err := hashFS1.WriteFile(ctx, dir, "stamp", nil, false, time.Now(), []byte("dummy-cmdhash"), nil); err != nil {
		t.Fatalf("WriteFile(...)=%v; want nil", err)
	}
	st1 := hashFS1.State(ctx)
	if _, ok := hashfs.StateMap(blake3, st1)[stampName]; !ok {
		t.Fatalf("stamp entry missing from persisted state")
	}
	hashFS1.Close(ctx)
	if err := hashfs.Save(ctx, st1, opts); err != nil {
		t.Fatalf("Save(...)=%v; want nil", err)
	}

	// Reopen under BLAKE3: the entry survives the round trip.
	hashFS2, err := hashfs.New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS2.Close(ctx)
	if err := hashFS2.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady=%v; want nil", err)
	}
	if _, ok := hashfs.StateMap(blake3, hashFS2.State(ctx))[stampName]; !ok {
		t.Errorf("stamp entry discarded on reopen under the recorded digest function; want kept")
	}
}

// TestSetStateDiscardsOnDigestFunctionMismatch verifies the guard added to the
// direct state-ingest paths (SetState and StateMap), which subcommands use
// without going through HashFS.New's pre-journal check. A state whose recorded
// digest function differs from the current one must be discarded rather than
// trusted under the new function.
func TestSetStateDiscardsOnDigestFunctionMismatch(t *testing.T) {
	ctx := t.Context()

	// Current function is the default sha256; the state claims blake3.
	state := &pb.State{
		DigestFunction: int32(rpb.DigestFunction_BLAKE3),
		Entries: []*pb.Entry{
			{
				Id:      &pb.FileID{ModTime: 1},
				Name:    "stale/file",
				CmdHash: []byte("cmdhash"),
			},
		},
	}

	// StateMap discards the mismatched entries.
	if m := hashfs.StateMap(digest.SHA256, state); len(m) != 0 {
		t.Errorf("StateMap() over mismatched state = %d entries, want 0", len(m))
	}

	// SetState discards them too: the entry must not be loaded into the tree.
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	if err := hashFS.SetState(ctx, state); err != nil {
		t.Fatalf("SetState(...)=%v; want nil", err)
	}
	if err := hashFS.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady=%v; want nil", err)
	}
	if _, ok := hashfs.StateMap(digest.SHA256, hashFS.State(ctx))[filepath.ToSlash(filepath.Join(dir, "stale/file"))]; ok {
		t.Errorf("stale entry loaded despite digest function mismatch; want discarded")
	}
	if m := hashfs.StateMap(digest.SHA256, hashFS.State(ctx)); len(m) != 0 {
		t.Errorf("HashFS state after mismatched SetState = %d entries, want 0", len(m))
	}

	// A matching state (sha256, recorded as UNKNOWN/0) is kept by StateMap.
	matching := &pb.State{
		Entries: []*pb.Entry{
			{Id: &pb.FileID{ModTime: 1}, Name: "kept/file", CmdHash: []byte("cmdhash")},
		},
	}
	if m := hashfs.StateMap(digest.SHA256, matching); len(m) != 1 {
		t.Errorf("StateMap() over matching state = %d entries, want 1", len(m))
	}
}

// TestJournalDigestFunctionMismatch verifies that a journal left behind by a
// crashed build under a different -reapi_digest_function is not merged into
// the persisted state of the next build. BLAKE3 and SHA-256 digests are both
// 64 hex chars, so nothing downstream would catch the poisoned entries.
func TestJournalDigestFunctionMismatch(t *testing.T) {
	ctx := t.Context()

	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
	}
	blake3, err := digest.Lookup(rpb.DigestFunction_BLAKE3)
	if err != nil {
		t.Fatal(err)
	}
	optsBlake3 := opts
	optsBlake3.DigestFunction = blake3
	stampName := filepath.ToSlash(filepath.Join(dir, "stamp"))
	poisonName := filepath.ToSlash(filepath.Join(dir, "poison"))
	recoverName := filepath.ToSlash(filepath.Join(dir, "recover"))

	// A sha256 build completes: state file tagged sha256, journal removed.
	hashFS1, err := hashfs.New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := hashFS1.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady=%v; want nil", err)
	}
	if err := hashFS1.WriteFile(ctx, dir, "stamp", nil, false, time.Now(), []byte("dummy-cmdhash"), nil); err != nil {
		t.Fatalf("WriteFile(...)=%v; want nil", err)
	}
	st1 := hashFS1.State(ctx)
	hashFS1.Close(ctx)
	if err := hashfs.Save(ctx, st1, opts); err != nil {
		t.Fatalf("Save(...)=%v; want nil", err)
	}

	// A blake3 build starts (discarding the sha256 state in memory only),
	// journals an update, and crashes before saving: no Close, so the
	// sha256 state file survives next to a blake3 journal.
	hashFS2, err := hashfs.New(ctx, optsBlake3)
	if err != nil {
		t.Fatal(err)
	}
	if err := hashFS2.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady=%v; want nil", err)
	}
	if err := hashFS2.WriteFile(ctx, dir, "poison", nil, false, time.Now(), []byte("dummy-cmdhash"), nil); err != nil {
		t.Fatalf("WriteFile(...)=%v; want nil", err)
	}

	// The next sha256 build must load the sha256 state but refuse the
	// blake3 journal.
	hashFS3, err := hashfs.New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := hashFS3.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady=%v; want nil", err)
	}
	m := hashfs.StateMap(digest.SHA256, hashFS3.State(ctx))
	if _, ok := m[stampName]; !ok {
		t.Errorf("sha256 state entry %s lost; want kept", stampName)
	}
	if _, ok := m[poisonName]; ok {
		t.Errorf("blake3 journal entry %s merged into sha256 state; want discarded", poisonName)
	}

	// A same-function journal is still merged: crash a sha256 build and
	// check the next sha256 build reconciles its journal into the state
	// file.
	if err := hashFS3.WriteFile(ctx, dir, "recover", nil, false, time.Now(), []byte("dummy-cmdhash"), nil); err != nil {
		t.Fatalf("WriteFile(...)=%v; want nil", err)
	}
	hashFS4, err := hashfs.New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := hashFS4.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady=%v; want nil", err)
	}
	defer hashFS4.Close(ctx)
	if _, ok := hashfs.StateMap(digest.SHA256, hashFS4.State(ctx))[recoverName]; !ok {
		t.Errorf("sha256 journal entry %s not merged under sha256; want merged", recoverName)
	}
}

// TestJournalLegacyHeaderless verifies that a journal without a
// digest-function header (written by an older siso, which only supported
// sha256) is loaded under sha256 and discarded under any other function.
func TestJournalLegacyHeaderless(t *testing.T) {
	ctx := t.Context()

	writeLegacyJournal := func(t *testing.T, fname, entName string) {
		t.Helper()
		var buf bytes.Buffer
		err := hashfs.JournalEntry(&buf, &pb.Entry{
			Id:      &pb.FileID{ModTime: 1},
			Name:    entName,
			CmdHash: []byte("dummy-cmdhash"),
		})
		if err != nil {
			t.Fatalf("JournalEntry(...)=%v; want nil", err)
		}
		if err := os.WriteFile(fname, buf.Bytes(), 0644); err != nil {
			t.Fatalf("WriteFile(%s)=%v; want nil", fname, err)
		}
	}

	t.Run("sha256", func(t *testing.T) {
		dir := t.TempDir()
		dir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		opts := hashfs.Option{
			StateFile:     filepath.Join(dir, ".siso_fs_state"),
			CompressLevel: 1,
		}
		legacyName := filepath.ToSlash(filepath.Join(dir, "legacy"))
		if err := hashfs.Save(ctx, &pb.State{}, opts); err != nil {
			t.Fatalf("Save(...)=%v; want nil", err)
		}
		writeLegacyJournal(t, opts.StateFile+".journal", legacyName)

		hashFS, err := hashfs.New(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		if err := hashFS.WaitReady(ctx); err != nil {
			t.Fatalf("WaitReady=%v; want nil", err)
		}
		hashFS.Close(ctx)
		// Reconciliation saves the merged state as the new base state.
		st, err := hashfs.Load(ctx, opts)
		if err != nil {
			t.Fatalf("Load(...)=%v; want nil", err)
		}
		if _, ok := hashfs.StateMap(digest.SHA256, st)[legacyName]; !ok {
			t.Errorf("legacy journal entry %s not merged under sha256; want merged", legacyName)
		}
	})

	t.Run("blake3", func(t *testing.T) {
		dir := t.TempDir()
		dir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		blake3, err := digest.Lookup(rpb.DigestFunction_BLAKE3)
		if err != nil {
			t.Fatal(err)
		}
		opts := hashfs.Option{
			StateFile:      filepath.Join(dir, ".siso_fs_state"),
			CompressLevel:  1,
			DigestFunction: blake3,
		}
		legacyName := filepath.ToSlash(filepath.Join(dir, "legacy"))
		// The base state is blake3-tagged so it passes the state guard
		// and only the journal's function decides the journal's fate.
		if err := hashfs.Save(ctx, &pb.State{DigestFunction: int32(rpb.DigestFunction_BLAKE3)}, opts); err != nil {
			t.Fatalf("Save(...)=%v; want nil", err)
		}
		writeLegacyJournal(t, opts.StateFile+".journal", legacyName)

		hashFS, err := hashfs.New(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		if err := hashFS.WaitReady(ctx); err != nil {
			t.Fatalf("WaitReady=%v; want nil", err)
		}
		defer hashFS.Close(ctx)
		if _, ok := hashfs.StateMap(blake3, hashFS.State(ctx))[legacyName]; ok {
			t.Errorf("legacy (sha256) journal entry %s merged under blake3; want discarded", legacyName)
		}
	})
}

// TestNewFreshBuildNonSHA256 verifies that a fresh build (no state file yet)
// under a non-SHA-256 digest function does not spuriously discard: an empty
// state carries no digests, so its own crashed build's journal must still be
// recovered.
func TestNewFreshBuildNonSHA256(t *testing.T) {
	ctx := t.Context()

	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	blake3, err := digest.Lookup(rpb.DigestFunction_BLAKE3)
	if err != nil {
		t.Fatal(err)
	}
	opts := hashfs.Option{
		StateFile:      filepath.Join(dir, ".siso_fs_state"),
		CompressLevel:  1,
		DigestFunction: blake3,
	}
	stampName := filepath.ToSlash(filepath.Join(dir, "stamp"))

	// First-ever blake3 build journals an update and crashes before
	// saving: no state file, only a blake3 journal.
	hashFS1, err := hashfs.New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := hashFS1.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady=%v; want nil", err)
	}
	if err := hashFS1.WriteFile(ctx, dir, "stamp", nil, false, time.Now(), []byte("dummy-cmdhash"), nil); err != nil {
		t.Fatalf("WriteFile(...)=%v; want nil", err)
	}

	// The next blake3 build must recover the journal.
	hashFS2, err := hashfs.New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := hashFS2.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady=%v; want nil", err)
	}
	defer hashFS2.Close(ctx)
	if _, ok := hashfs.StateMap(blake3, hashFS2.State(ctx))[stampName]; !ok {
		t.Errorf("blake3 journal entry %s not merged in fresh blake3 build; want merged", stampName)
	}
}

func TestState_Dir(t *testing.T) {
	ctx := t.Context()

	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
	}

	hashFS, err := hashfs.New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)

	err = hashFS.WaitReady(ctx)
	if err != nil {
		t.Fatalf("WaitReady=%v; want nil", err)
	}

	mtime := time.Now()
	h := sha256.New()
	fmt.Fprint(h, "step command")
	cmdhash := h.Sum(nil)
	cmdhashStr := base64.StdEncoding.EncodeToString(cmdhash)
	d := blob.FromBytes(digest.SHA256, "action digest", []byte("action proto")).Digest()
	t.Logf("record gen/generate_all dir. mtime=%s cmdhash=%s d=%s", mtime, cmdhashStr, d)
	err = update(ctx, hashFS, dir, []merkletree.Entry{
		{
			Name: "gen/generate_all",
		},
	}, mtime, cmdhash, d)
	if err != nil {
		t.Fatalf("Update %v; want nil err", err)
	}

	st := hashFS.State(ctx)
	m := hashfs.StateMap(digest.SHA256, st)
	ent, ok := m[filepath.ToSlash(filepath.Join(dir, "gen/generate_all"))]
	if !ok {
		t.Errorf("gen/generate_all entry not exists?")
	}
	if ent == nil {
		t.Fatalf("gen/generate_all entry is nil")
	}
	if ent.Id.ModTime != mtime.UnixNano() {
		t.Errorf("mtime=%d want=%d", ent.Id.ModTime, mtime.UnixNano())
	}
	if !bytes.Equal(ent.CmdHash, cmdhash) {
		t.Errorf("cmdhash=%s want=%s", base64.StdEncoding.EncodeToString(ent.CmdHash), cmdhashStr)
	}
	if ent.Action.Hash != d.Hash || ent.Action.SizeBytes != d.SizeBytes {
		t.Errorf("action=%s want=%s", ent.Action, d)
	}
}

func TestState_BadDirEntry(t *testing.T) {
	ctx := t.Context()

	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
	}
	mtime := time.Now()
	h := sha256.New()
	fmt.Fprint(h, "step command")
	cmdhash := h.Sum(nil)
	cmdhashStr := base64.StdEncoding.EncodeToString(cmdhash)
	d := blob.FromBytes(digest.SHA256, "action digest", []byte("action proto")).Digest()

	func() {
		t.Logf("-- generate .siso_fs_state for gen/output_file as dir")
		hashFS, err := hashfs.New(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		defer hashFS.Close(ctx)

		err = hashFS.WaitReady(ctx)
		if err != nil {
			t.Fatalf("WaitReady=%v; want nil", err)
		}

		t.Logf("-- record gen/output_file. mtime=%s cmdhash=%s d=%s", mtime, cmdhashStr, d)
		err = update(ctx, hashFS, dir, []merkletree.Entry{
			{
				Name: "gen/output_file",
				// couldn't calculate file's digest.
			},
		}, mtime, cmdhash, d)
		if err != nil {
			t.Fatalf("Update %v; want nil err", err)
		}
	}()

	st, err := hashfs.Load(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	m := hashfs.StateMap(digest.SHA256, st)
	ent, ok := m[filepath.ToSlash(filepath.Join(dir, "gen/output_file"))]
	if !ok {
		t.Errorf("gen/output_file entry not exists?")
	}
	if ent == nil {
		t.Fatalf("gen/output_file entry is nil")
	}
	if ent.Id.ModTime != mtime.UnixNano() {
		t.Errorf("mtime=%d want=%d", ent.Id.ModTime, mtime.UnixNano())
	}
	if !bytes.Equal(ent.CmdHash, cmdhash) {
		t.Errorf("cmdhash=%s want=%s", base64.StdEncoding.EncodeToString(ent.CmdHash), cmdhashStr)
	}
	if ent.Action.Hash != d.Hash || ent.Action.SizeBytes != d.SizeBytes {
		t.Errorf("action=%s want=%s", ent.Action, d)
	}

	t.Logf("-- ensure gen/output_file exists on disk")
	err = os.MkdirAll(filepath.Join(dir, "gen"), 0755)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(filepath.Join(dir, "gen/output_file"), []byte("output file"), 0644)
	if err != nil {
		t.Fatal(err)
	}
	err = os.Chtimes(filepath.Join(dir, "gen/output_file"), time.Time{}, mtime)
	if err != nil {
		t.Fatal(err)
	}

	t.Logf("-- gen/output_file is dir in fs_state, but file on disk. should be invalidated")
	hashFS, err := hashfs.New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)

	err = hashFS.WaitReady(ctx)
	if err != nil {
		t.Fatalf("WaitReady=%v; want nil", err)
	}
	if hashFS.IsClean([]string{}) {
		t.Error("IsClean=true; want false")
	}
	st = hashFS.State(ctx)
	m = hashfs.StateMap(digest.SHA256, st)
	_, ok = m[filepath.ToSlash(filepath.Join(dir, "gen/output_file"))]
	if ok {
		t.Errorf("gen/output_file entry exists; want not exists")
	}
}

func TestState_Symlink(t *testing.T) {
	ctx := t.Context()

	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
	}

	err = os.WriteFile(filepath.Join(dir, "target.0"), []byte("target.0"), 0644)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(filepath.Join(dir, "target.1"), []byte("target.1"), 0644)
	if err != nil {
		t.Fatal(err)
	}
	err = os.Symlink("target.0", filepath.Join(dir, "symlink"))
	if err != nil {
		t.Fatal(err)
	}

	func() {
		hashFS, err := hashfs.New(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			err := hashFS.Close(ctx)
			if err != nil {
				t.Errorf("close=%v", err)
			}
		}()
		err = hashFS.WaitReady(ctx)
		if err != nil {
			t.Fatalf("WaitReady=%v; want nil", err)
		}
		fi, err := hashFS.Stat(ctx, dir, path.Path("symlink"))
		if err != nil {
			t.Fatalf("Stat(%q)=%v", "symlink", err)
		}
		if fi.Mode()&fs.ModeSymlink != fs.ModeSymlink {
			t.Errorf("mode=%v; want symlink", fi.Mode())
		}
		if fi.Target() != "target.0" {
			t.Errorf("target=%q; want=%q", fi.Target(), "target.0")
		}
		// make dirty to write state file
		err = hashFS.WriteFile(ctx, dir, path.Path("stamp"), nil, false, time.Now(), []byte("dummy-cmdhash"), nil)
		if err != nil {
			t.Errorf("WriteFile(...)=%v; want nil error", err)
		}
	}()
	st, err := hashfs.Load(ctx, opts)
	if err != nil {
		t.Fatalf("load %v", err)
	}
	m := hashfs.StateMap(digest.SHA256, st)
	e, ok := m[filepath.ToSlash(filepath.Join(dir, "symlink"))]
	if !ok {
		t.Errorf("no symlnk: %v", m)
	}
	if e.Target != "target.0" {
		t.Errorf("symlink target=%q; want=%q", e.Target, "target.0")
	}

	t.Logf("-- modify symlink")
	err = os.Remove(filepath.Join(dir, "symlink"))
	if err != nil {
		t.Fatal(err)
	}
	err = os.Symlink("target.1", filepath.Join(dir, "symlink"))
	if err != nil {
		t.Fatal(err)
	}
	func() {
		hashFS, err := hashfs.New(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			err := hashFS.Close(ctx)
			if err != nil {
				t.Errorf("close=%v", err)
			}
		}()
		err = hashFS.WaitReady(ctx)
		if err != nil {
			t.Fatalf("WaitReady=%v; want nil", err)
		}
		fi, err := hashFS.Stat(ctx, dir, path.Path("symlink"))
		if err != nil {
			t.Fatalf("Stat(%q)=%v", "symlink", err)
		}
		if fi.Mode()&fs.ModeSymlink != fs.ModeSymlink {
			t.Errorf("mode=%v; want symlink", fi.Mode())
		}
		if fi.Target() != "target.1" {
			t.Errorf("target=%q; want=%q", fi.Target(), "target.1")
		}
	}()
}

func TestState_HardlinkedLocalOutputsReload(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no hardlink test on windows")
	}
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "out/a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "out/b"), 0o755); err != nil {
		t.Fatal(err)
	}

	f1Abs := filepath.Join(dir, "out/a/f1")
	f2Abs := filepath.Join(dir, "out/b/f2")
	removedAbs := filepath.Join(dir, "out/a/removed_src")
	if err := os.WriteFile(f1Abs, []byte("shared-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(removedAbs, []byte("gone"), 0o644); err != nil {
		t.Fatal(err)
	}
	t1 := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	t2 := time.Now().Add(-5 * time.Second).Truncate(time.Second)

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer hfs.Close(ctx)

	// Stat removed_src so it is recorded in state; removing it before reload
	// marks ies.dirty during SetState.
	if _, err := hfs.Stat(ctx, dir, "out/a/removed_src"); err != nil {
		t.Fatalf("Stat(removed_src): %v", err)
	}

	ents1 := hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, []path.Path{"out/a/f1"})
	for i := range ents1 {
		ents1[i].ModTime = t1
		ents1[i].UpdatedTime = t1
		ents1[i].CmdHash = []byte("cmd1")
		ents1[i].IsChanged = true
		ents1[i].IsLocal = true
	}
	if err := hfs.Update(ctx, dir, ents1); err != nil {
		t.Fatalf("Update(f1): %v", err)
	}

	if err := os.Link(f1Abs, f2Abs); err != nil {
		t.Fatalf("Link: %v", err)
	}
	ents2 := hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, []path.Path{"out/b/f2"})
	for i := range ents2 {
		ents2[i].ModTime = t2
		ents2[i].UpdatedTime = t2
		ents2[i].CmdHash = []byte("cmd2")
		ents2[i].IsChanged = true
		ents2[i].IsLocal = true
	}
	if err := hfs.Update(ctx, dir, ents2); err != nil {
		t.Fatalf("Update(f2): %v", err)
	}
	st := hfs.State(ctx)

	if err := os.Remove(removedAbs); err != nil {
		t.Fatal(err)
	}

	reloaded, err := hashfs.New(ctx, hashfs.Option{
		OutputLocal: func(context.Context, string, bool) bool { return false },
	})
	if err != nil {
		t.Fatalf("New reloaded: %v", err)
	}
	defer reloaded.Close(ctx)
	if err := reloaded.SetState(ctx, st); err != nil {
		t.Fatalf("SetState: %v", err)
	}
	if err := reloaded.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}

	for _, tc := range []struct {
		rel     path.Path
		abs     string
		cmdhash string
	}{
		{"out/a/f1", f1Abs, "cmd1"},
		{"out/b/f2", f2Abs, "cmd2"},
	} {
		fi, err := reloaded.Stat(ctx, dir, tc.rel)
		if err != nil {
			t.Fatalf("Stat(%q) after reload = %v; want nil", tc.rel, err)
		}
		if got := string(fi.CmdHash()); got != tc.cmdhash {
			t.Errorf("Stat(%q).CmdHash() = %q, want %q", tc.rel, got, tc.cmdhash)
		}
		lfi, err := os.Lstat(tc.abs)
		if err != nil {
			t.Fatalf("Lstat(%q) after reload = %v; want file preserved on disk", tc.rel, err)
		}
		if !lfi.ModTime().Equal(t2) {
			t.Errorf("Lstat(%q).ModTime() = %v, want %v (shared hardlink mtime must not be rolled back)", tc.rel, lfi.ModTime(), t2)
		}
	}
	if err := reloaded.Flush(ctx, dir, []path.Path{"out/a/f1", "out/b/f2"}); err != nil {
		t.Fatalf("Flush after reload: %v", err)
	}
}

func TestState_LocalOnlyEntryAfterLocalNotDeleted(t *testing.T) {
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "out"), 0o755); err != nil {
		t.Fatal(err)
	}
	fAbs := filepath.Join(dir, "out/local_only")
	if err := os.WriteFile(fAbs, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	t2 := time.Now().Add(-5 * time.Second).Truncate(time.Second)

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer hfs.Close(ctx)
	ents := hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, []path.Path{"out/local_only"})
	for i := range ents {
		ents[i].ModTime = t2
		ents[i].UpdatedTime = t2
		ents[i].CmdHash = []byte("local-cmd")
		ents[i].IsChanged = true
		ents[i].IsLocal = true
	}
	if err := hfs.Update(ctx, dir, ents); err != nil {
		t.Fatalf("Update: %v", err)
	}
	st := hfs.State(ctx)

	// Disk file has different content and an older mtime than saved state.
	if err := os.WriteFile(fAbs, []byte("different-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	t1 := t2.Add(-5 * time.Second)
	if err := os.Chtimes(fAbs, t1, t1); err != nil {
		t.Fatal(err)
	}

	reloaded, err := hashfs.New(ctx, hashfs.Option{
		OutputLocal: func(context.Context, string, bool) bool { return false },
	})
	if err != nil {
		t.Fatalf("New reloaded: %v", err)
	}
	defer reloaded.Close(ctx)
	if err := reloaded.SetState(ctx, st); err != nil {
		t.Fatalf("SetState: %v", err)
	}
	if err := reloaded.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}

	// Reload must drop the stale local-only entry instead of removing the file
	// from disk and leaving a broken CAS-backed pending entry.
	gotBytes, err := os.ReadFile(fAbs)
	if err != nil {
		t.Fatalf("ReadFile(%q) after reload = %v; want on-disk file preserved", fAbs, err)
	}
	if string(gotBytes) != "different-content" {
		t.Errorf("disk content = %q, want %q", gotBytes, "different-content")
	}
	fi, err := reloaded.Stat(ctx, dir, "out/local_only")
	if err != nil {
		t.Fatalf("Stat(out/local_only): %v", err)
	}
	if len(fi.CmdHash()) != 0 {
		t.Errorf("CmdHash() = %q, want empty (stale local-only entry should be invalidated)", fi.CmdHash())
	}
}

func reloadStateHashFS(ctx context.Context, t *testing.T, st *pb.State, opt hashfs.Option) *hashfs.HashFS {
	t.Helper()
	hfs, err := hashfs.New(ctx, opt)
	if err != nil {
		t.Fatalf("New reloaded: %v", err)
	}
	t.Cleanup(func() {
		if err := hfs.Close(context.WithoutCancel(ctx)); err != nil {
			t.Errorf("reloaded.Close: %v", err)
		}
	})
	if err := hfs.SetState(ctx, st); err != nil {
		t.Fatalf("SetState: %v", err)
	}
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	return hfs
}

func checkFlushedSymlink(ctx context.Context, hfs *hashfs.HashFS, dir string, rel path.Path, wantTarget string, wantCmdHash []byte) error {
	fi, err := hfs.Stat(ctx, dir, rel)
	if err != nil {
		return fmt.Errorf("Stat(%q) after reload: %w", rel, err)
	}
	if got := fi.Target(); got != wantTarget {
		return fmt.Errorf("Stat(%q).Target() = %q, want %q", rel, got, wantTarget)
	}
	if got := string(fi.CmdHash()); got != string(wantCmdHash) {
		return fmt.Errorf("Stat(%q).CmdHash() = %q, want %q", rel, got, wantCmdHash)
	}
	if err := hfs.Flush(ctx, dir, []path.Path{rel}); err != nil {
		return fmt.Errorf("Flush(%q): %w", rel, err)
	}
	gotTarget, err := os.Readlink(filepath.Join(dir, string(rel)))
	if err != nil {
		return fmt.Errorf("Readlink(%q) after Flush: %w", rel, err)
	}
	if gotTarget != wantTarget {
		return fmt.Errorf("Readlink(%q) = %q, want %q", rel, gotTarget, wantTarget)
	}
	return nil
}

func checkPendingRemoteTree(ctx context.Context, hfs *hashfs.HashFS, dir string, dirs, files []path.Path, wantCmdHash []byte) error {
	for _, d := range dirs {
		fi, err := hfs.Stat(ctx, dir, d)
		if err != nil {
			return fmt.Errorf("Stat(%q): %w", d, err)
		}
		if !fi.IsDir() || string(fi.CmdHash()) != string(wantCmdHash) {
			return fmt.Errorf("Stat(%q) isDir=%v cmdhash=%q, want dir %q", d, fi.IsDir(), fi.CmdHash(), wantCmdHash)
		}
	}
	for _, f := range files {
		fi, err := hfs.Stat(ctx, dir, f)
		if err != nil {
			return fmt.Errorf("Stat(%q): %w", f, err)
		}
		if fi.IsDir() || string(fi.CmdHash()) != string(wantCmdHash) {
			return fmt.Errorf("Stat(%q) isDir=%v cmdhash=%q, want file %q", f, fi.IsDir(), fi.CmdHash(), wantCmdHash)
		}
	}
	return nil
}

func symlinkUpdateEntry(rel path.Path, target string, mtime time.Time, cmdhash []byte, isLocal bool) hashfs.UpdateEntry {
	return hashfs.UpdateEntry{
		Name:        rel,
		Entry:       &merkletree.Entry{Name: rel, Target: target},
		Mode:        0o644 | fs.ModeSymlink,
		ModTime:     mtime,
		UpdatedTime: mtime,
		CmdHash:     cmdhash,
		IsChanged:   true,
		IsLocal:     isLocal,
	}
}

func makeRemoteDirState(ctx context.Context, t *testing.T, dirs, files []path.Path, savedTime time.Time, cmdhash []byte, action digest.Digest) (string, *pb.State) {
	t.Helper()
	dir, hfs := newTestHashFS(t, hashfs.Option{})
	entries := make([]hashfs.UpdateEntry, 0, len(dirs)+len(files))
	for _, d := range dirs {
		entries = append(entries, hashfs.UpdateEntry{
			Name:        d,
			Entry:       &merkletree.Entry{Name: d},
			Mode:        0o755 | fs.ModeDir,
			ModTime:     savedTime,
			UpdatedTime: savedTime,
			CmdHash:     cmdhash,
			Action:      action,
			IsChanged:   true,
			IsLocal:     false,
		})
	}
	for _, f := range files {
		data := blob.FromBytes(digest.SHA256, string(f), []byte(fmt.Sprintf("remote-%s", f)))
		entries = append(entries, hashfs.UpdateEntry{
			Name:        f,
			Entry:       &merkletree.Entry{Name: f, Data: data},
			Mode:        0o644,
			ModTime:     savedTime,
			UpdatedTime: savedTime,
			CmdHash:     cmdhash,
			Action:      action,
			IsChanged:   true,
			IsLocal:     false,
		})
	}
	if err := hfs.Update(ctx, dir, entries); err != nil {
		t.Fatalf("Update: %v", err)
	}
	return dir, hfs.State(ctx)
}

func writePastFile(t *testing.T, p, body string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func writePastSymlink(t *testing.T, target, p string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
	if err := lchtimes(p, mtime); err != nil {
		t.Fatal(err)
	}
}

func mkdirPast(t *testing.T, p string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func TestState_PendingRemoteSymlinkMissingOnDisk(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink on windows")
	}
	linkRel := path.New("out/link")
	cmdhash := []byte("remote-link-cmd")

	for _, tc := range []struct {
		name        string
		outputLocal bool
	}{
		{name: "output_local_false", outputLocal: false},
		{name: "output_local_true_drops_missing", outputLocal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir, hfs := newTestHashFS(t, hashfs.Option{})
			past := time.Now().Add(-5 * time.Second).Truncate(time.Second)
			if err := hfs.Update(ctx, dir, []hashfs.UpdateEntry{
				symlinkUpdateEntry(linkRel, "target.1", past, cmdhash, false),
			}); err != nil {
				t.Fatalf("Update: %v", err)
			}
			reloaded := reloadStateHashFS(ctx, t, hfs.State(ctx), hashfs.Option{
				OutputLocal: func(context.Context, string, bool) bool { return tc.outputLocal },
			})
			if tc.outputLocal {
				if _, err := reloaded.Stat(ctx, dir, linkRel); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("Stat(%q) with OutputLocal=true = %v, want ErrNotExist", linkRel, err)
				}
				return
			}
			if err := checkFlushedSymlink(ctx, reloaded, dir, linkRel, "target.1", cmdhash); err != nil {
				t.Errorf("checkFlushedSymlink: %v", err)
			}
		})
	}
}

func TestState_PendingRemoteSymlinkReplacesStaleOnDisk(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink on windows")
	}
	past := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	savedTime := past.Add(time.Second)
	cmdhash := []byte("remote-link-cmd")

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, abs string)
	}{
		{name: "stale_symlink", setup: func(t *testing.T, abs string) { writePastSymlink(t, "old_target", abs, past) }},
		{name: "stale_file", setup: func(t *testing.T, abs string) { writePastFile(t, abs, "old", past) }},
		{name: "stale_empty_dir", setup: func(t *testing.T, abs string) { mkdirPast(t, abs, past) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir, hfs := newTestHashFS(t, hashfs.Option{})
			rel := path.New("out/link")
			abs := filepath.Join(dir, string(rel))
			tc.setup(t, abs)

			if err := hfs.Update(ctx, dir, []hashfs.UpdateEntry{
				symlinkUpdateEntry(rel, "new_target", savedTime, cmdhash, false),
			}); err != nil {
				t.Fatalf("Update: %v", err)
			}
			reloaded := reloadStateHashFS(ctx, t, hfs.State(ctx), hashfs.Option{
				OutputLocal: func(context.Context, string, bool) bool { return false },
			})
			if _, err := os.Lstat(abs); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("Lstat(%q) after reload = %v, want ErrNotExist", rel, err)
			}
			if err := checkFlushedSymlink(ctx, reloaded, dir, rel, "new_target", cmdhash); err != nil {
				t.Errorf("checkFlushedSymlink: %v", err)
			}
		})
	}

	t.Run("stale_nonempty_dir_invalidated", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		rel := path.New("out/link")
		abs := filepath.Join(dir, string(rel))
		untracked := filepath.Join(abs, "keep.txt")
		writePastFile(t, untracked, "keep", past)
		if err := os.Chtimes(abs, past, past); err != nil {
			t.Fatal(err)
		}

		if err := hfs.Update(ctx, dir, []hashfs.UpdateEntry{
			symlinkUpdateEntry(rel, "new_target", savedTime, cmdhash, false),
		}); err != nil {
			t.Fatalf("Update: %v", err)
		}
		reloaded := reloadStateHashFS(ctx, t, hfs.State(ctx), hashfs.Option{
			OutputLocal: func(context.Context, string, bool) bool { return false },
		})
		if got, err := os.ReadFile(untracked); err != nil || string(got) != "keep" {
			t.Fatalf("untracked file (%q, %v); want (\"keep\", nil)", got, err)
		}
		fi, err := reloaded.Stat(ctx, dir, rel)
		if err != nil {
			t.Fatalf("Stat(%q): %v", rel, err)
		}
		if !fi.IsDir() || len(fi.CmdHash()) != 0 {
			t.Errorf("Stat(%q): isDir=%v cmdhash=%q; want dir with empty cmdhash", rel, fi.IsDir(), fi.CmdHash())
		}
	})
}

func TestState_MatchedOnDiskSymlinkIsLocalReady(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink on windows")
	}
	ctx := t.Context()
	dir, hfs := newTestHashFS(t, hashfs.Option{})
	linkRel := path.New("out/link")
	linkAbs := filepath.Join(dir, string(linkRel))
	past := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	writePastSymlink(t, "target.0", linkAbs, past)
	savedTime := past.Add(time.Second)

	if err := hfs.Update(ctx, dir, []hashfs.UpdateEntry{
		symlinkUpdateEntry(linkRel, "target.0", savedTime, []byte("local-link-cmd"), true),
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	reloaded := reloadStateHashFS(ctx, t, hfs.State(ctx), hashfs.Option{})

	if err := os.Remove(linkAbs); err != nil {
		t.Fatal(err)
	}
	if err := reloaded.Flush(ctx, dir, []path.Path{linkRel}); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if _, err := os.Lstat(linkAbs); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Lstat(%q) after remove+Flush = %v, want ErrNotExist (reloaded symlink was left pending)", linkRel, err)
	}
}

func TestState_PendingRemoteDirReplacesStaleEntry(t *testing.T) {
	cmdhash := []byte("remote-dir-cmd")
	action := blob.FromBytes(digest.SHA256, "action", []byte("remote-dir-action")).Digest()
	past := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	savedTime := past.Add(time.Second)

	for _, tc := range []struct {
		name      string
		dirs      []path.Path
		files     []path.Path
		skipOnWin bool
		setup     func(t *testing.T, dir, abs string) []string
		flushDir  bool
	}{
		{
			name:     "empty_file",
			dirs:     []path.Path{"out/d"},
			setup:    func(t *testing.T, _, abs string) []string { writePastFile(t, abs, "stale", past); return nil },
			flushDir: true,
		},
		{
			name:      "empty_symlink",
			dirs:      []path.Path{"out/d"},
			skipOnWin: true,
			setup:     func(t *testing.T, _, abs string) []string { writePastSymlink(t, "old_target", abs, past); return nil },
			flushDir:  true,
		},
		{
			name:  "populated_file",
			dirs:  []path.Path{"out/d", "out/d/sub"},
			files: []path.Path{"out/d/m00", "out/d/m01", "out/d/sub/n00", "out/d/sub/n01"},
			setup: func(t *testing.T, _, abs string) []string { writePastFile(t, abs, "stale", past); return nil },
		},
		{
			name:      "populated_symlink",
			dirs:      []path.Path{"out/d", "out/d/sub"},
			files:     []path.Path{"out/d/m00", "out/d/m01", "out/d/sub/n00", "out/d/sub/n01"},
			skipOnWin: true,
			setup: func(t *testing.T, dir, abs string) []string {
				unrelated := []string{filepath.Join(dir, "out/other/m00"), filepath.Join(dir, "out/other/sub/n00")}
				for _, p := range unrelated {
					writePastFile(t, p, "keep-unrelated", past)
				}
				writePastSymlink(t, "other", abs, past)
				return unrelated
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skipOnWin && runtime.GOOS == "windows" {
				t.Skip("no symlink on windows")
			}
			ctx := t.Context()
			dir, st := makeRemoteDirState(ctx, t, tc.dirs, tc.files, savedTime, cmdhash, action)
			abs := filepath.Join(dir, "out/d")
			unrelated := tc.setup(t, dir, abs)

			reloaded := reloadStateHashFS(ctx, t, st, hashfs.Option{
				OutputLocal: func(context.Context, string, bool) bool { return false },
			})
			if _, err := os.Lstat(abs); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("Lstat(out/d) = %v, want ErrNotExist", err)
			}
			for _, p := range unrelated {
				if got, err := os.ReadFile(p); err != nil || string(got) != "keep-unrelated" {
					t.Errorf("unrelated file %q = (%q, %v), want (\"keep-unrelated\", nil)", p, got, err)
				}
			}
			if err := checkPendingRemoteTree(ctx, reloaded, dir, tc.dirs, tc.files, cmdhash); err != nil {
				t.Errorf("checkPendingRemoteTree: %v", err)
			}
			if tc.flushDir {
				if err := reloaded.Flush(ctx, dir, []path.Path{"out/d"}); err != nil {
					t.Fatalf("Flush(out/d): %v", err)
				}
				lfi, err := os.Lstat(abs)
				if err != nil || !lfi.IsDir() {
					t.Errorf("Lstat(out/d) after Flush = (%v, %v), want dir", lfi, err)
				}
			}
		})
	}
}

func TestState_PendingRemoteDirOutputLocalPreservesStaleFile(t *testing.T) {
	ctx := t.Context()
	cmdhash := []byte("remote-dir-cmd")
	action := blob.FromBytes(digest.SHA256, "action", []byte("remote-dir-action")).Digest()
	past := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	savedTime := past.Add(time.Second)

	rel := path.New("out/d")
	dir, st := makeRemoteDirState(ctx, t, []path.Path{rel}, nil, savedTime, cmdhash, action)
	abs := filepath.Join(dir, string(rel))
	writePastFile(t, abs, "keep", past)

	reloaded := reloadStateHashFS(ctx, t, st, hashfs.Option{
		OutputLocal: func(context.Context, string, bool) bool { return true },
	})
	lfi, err := os.Lstat(abs)
	if err != nil || !lfi.Mode().IsRegular() {
		t.Fatalf("Lstat(%q) after reload = (%v, %v), want regular file", rel, lfi, err)
	}
	fi, err := reloaded.Stat(ctx, dir, rel)
	if err != nil {
		t.Fatalf("Stat(%q): %v", rel, err)
	}
	if fi.IsDir() {
		t.Errorf("Stat(%q).IsDir() = true, want false (stale entry invalidated)", rel)
	}
}

func TestState_PendingRemoteDirReplacesStaleNonEmptyDir(t *testing.T) {
	cmdhash := []byte("remote-dir-cmd")
	action := blob.FromBytes(digest.SHA256, "action", []byte("remote-dir-action")).Digest()
	past := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	savedTime := past.Add(time.Second)
	dirs := []path.Path{"out/d", "out/d/sub"}
	files := []path.Path{"out/d/m00", "out/d/sub/n00"}

	t.Run("tracked_children", func(t *testing.T) {
		ctx := t.Context()
		dir, st := makeRemoteDirState(ctx, t, dirs, files, savedTime, cmdhash, action)
		for _, f := range files {
			writePastFile(t, filepath.Join(dir, string(f)), "stale-disk", past)
		}
		for _, d := range []string{"out/d/sub", "out/d"} {
			if err := os.Chtimes(filepath.Join(dir, d), past, past); err != nil {
				t.Fatal(err)
			}
		}

		reloaded := reloadStateHashFS(ctx, t, st, hashfs.Option{
			OutputLocal: func(context.Context, string, bool) bool { return false },
		})
		if _, err := os.Lstat(filepath.Join(dir, "out/d")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Lstat(out/d) = %v, want ErrNotExist", err)
		}
		if err := checkPendingRemoteTree(ctx, reloaded, dir, dirs, files, cmdhash); err != nil {
			t.Errorf("checkPendingRemoteTree: %v", err)
		}
	})

	t.Run("untracked_child_preserved", func(t *testing.T) {
		ctx := t.Context()
		dir, st := makeRemoteDirState(ctx, t, []path.Path{"out/d"}, []path.Path{"out/d/m00"}, savedTime, cmdhash, action)
		staleFile := filepath.Join(dir, "out/d/m00")
		keepFile := filepath.Join(dir, "out/d/keep.txt")
		writePastFile(t, staleFile, "disk", past)
		writePastFile(t, keepFile, "disk", past)
		if err := os.Chtimes(filepath.Join(dir, "out/d"), past, past); err != nil {
			t.Fatal(err)
		}

		reloaded := reloadStateHashFS(ctx, t, st, hashfs.Option{
			OutputLocal: func(context.Context, string, bool) bool { return false },
		})
		if _, err := os.Lstat(staleFile); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Lstat(out/d/m00) = %v, want ErrNotExist", err)
		}
		if got, err := os.ReadFile(keepFile); err != nil || string(got) != "disk" {
			t.Fatalf("untracked file (%q, %v); want (\"disk\", nil)", got, err)
		}
		fiDir, err := reloaded.Stat(ctx, dir, "out/d")
		if err != nil {
			t.Fatalf("Stat(out/d): %v", err)
		}
		if len(fiDir.CmdHash()) != 0 {
			t.Errorf("Stat(out/d).CmdHash() = %q, want empty (dir invalidated due to untracked child)", fiDir.CmdHash())
		}
		fiChild, err := reloaded.Stat(ctx, dir, "out/d/m00")
		if err != nil {
			t.Fatalf("Stat(out/d/m00): %v", err)
		}
		if string(fiChild.CmdHash()) != string(cmdhash) {
			t.Errorf("Stat(out/d/m00).CmdHash() = %q, want %q", fiChild.CmdHash(), cmdhash)
		}
	})

	t.Run("stale_dir_already_removed_before_pass4", func(t *testing.T) {
		ctx := t.Context()
		dir, st := makeRemoteDirState(ctx, t, []path.Path{"out/d"}, []path.Path{"out/d/m00"}, savedTime, cmdhash, action)
		dirAbs := filepath.Join(dir, "out/d")
		fileAbs := filepath.Join(dir, "out/d/m00")
		writePastFile(t, fileAbs, "stale", past)
		if err := os.Chtimes(dirAbs, past, past); err != nil {
			t.Fatal(err)
		}
		st.LastChecked = "tok"
		mon := onceHook(filepath.ToSlash(fileAbs), true, func() error {
			return os.RemoveAll(dirAbs)
		})
		reloaded := reloadStateHashFS(ctx, t, st, hashfs.Option{
			OutputLocal: func(context.Context, string, bool) bool { return false },
			FSMonitor:   mon,
		})
		if err := checkPendingRemoteTree(ctx, reloaded, dir, []path.Path{"out/d"}, []path.Path{"out/d/m00"}, cmdhash); err != nil {
			t.Errorf("checkPendingRemoteTree: %v", err)
		}
	})
}

type hookFSMonitor struct {
	onFileInfo func(ent *pb.Entry) (fs.FileInfo, error)
}

func (m hookFSMonitor) ClockToken(context.Context) (string, error) { return "tok", nil }
func (m hookFSMonitor) Scan(context.Context, string) (hashfs.FileInfoer, error) {
	return m, nil
}
func (m hookFSMonitor) FileInfo(_ context.Context, ent *pb.Entry) (fs.FileInfo, error) {
	return m.onFileInfo(ent)
}

func onceHook(target string, notExist bool, fn func() error) hookFSMonitor {
	var triggered atomic.Bool
	return hookFSMonitor{onFileInfo: func(ent *pb.Entry) (fs.FileInfo, error) {
		if ent.Name == target && triggered.CompareAndSwap(false, true) {
			if err := fn(); err != nil {
				return nil, err
			}
			if notExist {
				return nil, fs.ErrNotExist
			}
		}
		return os.Lstat(ent.Name)
	}}
}

type modeOverrideFileInfo struct {
	fs.FileInfo
	mode fs.FileMode
}

func (fi modeOverrideFileInfo) Mode() fs.FileMode { return fi.mode }

func TestState_BlockedNonDirAncestorSkipsDescendants(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink on windows")
	}
	cmdhash := []byte("remote-dir-cmd")
	action := blob.FromBytes(digest.SHA256, "action", []byte("remote-dir-action")).Digest()
	past := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	savedTime := past.Add(time.Second)
	dirs := []path.Path{"out/d", "out/d/sub"}
	files := []path.Path{"out/d/m00", "out/d/sub/n00"}

	for _, tc := range []struct {
		name        string
		linkMtime   time.Time
		outputLocal func(dir, name string) bool
	}{
		{"current_mtime_symlink", savedTime, func(string, string) bool { return false }},
		{"output_local_mismatch", past, func(dir, name string) bool { return name == filepath.ToSlash(filepath.Join(dir, "out/d")) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir, st := makeRemoteDirState(ctx, t, dirs, files, savedTime, cmdhash, action)
			unrelated := []string{filepath.Join(dir, "out/other/m00"), filepath.Join(dir, "out/other/sub/n00")}
			for _, p := range unrelated {
				writePastFile(t, p, "keep-unrelated", past)
			}
			linkAbs := filepath.Join(dir, "out/d")
			writePastSymlink(t, "other", linkAbs, tc.linkMtime)
			reloaded := reloadStateHashFS(ctx, t, st, hashfs.Option{
				OutputLocal: func(_ context.Context, name string, _ bool) bool { return tc.outputLocal(dir, name) },
			})
			if target, err := os.Readlink(linkAbs); err != nil || target != "other" {
				t.Fatalf("Readlink(out/d) = (%q, %v), want (\"other\", nil)", target, err)
			}
			for _, p := range unrelated {
				if got, err := os.ReadFile(p); err != nil || string(got) != "keep-unrelated" {
					t.Errorf("ReadFile(%q) = (%q, %v), want (\"keep-unrelated\", nil)", p, got, err)
				}
			}
			if fi, err := reloaded.Stat(ctx, dir, "out/d"); err != nil || fi.Mode()&fs.ModeSymlink == 0 || len(fi.CmdHash()) != 0 {
				t.Errorf("Stat(out/d) = (%v, %v), want invalidated symlink", fi, err)
			}
			if fiChild, err := reloaded.Stat(ctx, dir, "out/d/m00"); err != nil || len(fiChild.CmdHash()) != 0 {
				t.Errorf("Stat(out/d/m00) = (%v, %v), want empty cmdhash", fiChild, err)
			}
			prevGen := reloaded.PreviouslyGeneratedFiles()
			for _, rel := range []string{"out/d", "out/d/m00", "out/d/sub"} {
				if slices.Contains(prevGen, path.JoinRoot(dir, path.Path(rel))) {
					t.Errorf("PreviouslyGeneratedFiles() unexpectedly contains blocked %q", rel)
				}
			}
		})
	}
}

func TestState_ReloadSafetyAndCanonicalPaths(t *testing.T) {
	cmdhash := []byte("remote-dir-cmd")
	action := blob.FromBytes(digest.SHA256, "action", []byte("remote-dir-action")).Digest()
	past := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	savedTime := past.Add(time.Second)
	outputLocalFalse := func(context.Context, string, bool) bool { return false }

	t.Run("uncleaned_and_deep_dir_names", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("no symlink on windows")
		}
		ctx := t.Context()
		dir, st := makeRemoteDirState(ctx, t, []path.Path{"out/d", "out/d/sub"}, []path.Path{"out/d/m00"}, savedTime, cmdhash, action)
		dirPrefix := filepath.ToSlash(filepath.Join(dir, "out/d"))
		for _, ent := range st.Entries {
			if ent.Name == dirPrefix {
				ent.Name = dirPrefix + "/x/..//"
			}
		}
		st.Entries = append(st.Entries, &pb.Entry{
			Id:      &pb.FileID{ModTime: savedTime.UnixNano()},
			Name:    filepath.ToSlash(dir) + "/" + strings.Repeat("a/", 50000) + "deep",
			CmdHash: cmdhash,
			Kind:    pb.Entry_KIND_DIR,
		})
		unrelated := filepath.Join(dir, "out/other/m00")
		writePastFile(t, unrelated, "keep-unrelated", past)
		writePastSymlink(t, "other", filepath.Join(dir, "out/d"), past)
		reloaded := reloadStateHashFS(ctx, t, st, hashfs.Option{OutputLocal: outputLocalFalse})
		if got, err := os.ReadFile(unrelated); err != nil || string(got) != "keep-unrelated" {
			t.Errorf("ReadFile(%q) = (%q, %v), want (\"keep-unrelated\", nil)", unrelated, got, err)
		}
		if err := checkPendingRemoteTree(ctx, reloaded, dir, []path.Path{"out/d", "out/d/sub"}, []path.Path{"out/d/m00"}, cmdhash); err != nil {
			t.Errorf("checkPendingRemoteTree: %v", err)
		}
	})

	t.Run("unix_double_slash_canonicalized", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("no symlink on windows")
		}
		ctx := t.Context()
		dir, st := makeRemoteDirState(ctx, t, []path.Path{"out/d"}, []path.Path{"out/d/m00"}, savedTime, cmdhash, action)
		dirKey := filepath.ToSlash(filepath.Join(dir, "out/d"))
		for _, ent := range st.Entries {
			if ent.Name == dirKey {
				ent.Name = "/" + ent.Name
			}
		}
		unrelated := filepath.Join(dir, "out/other/m00")
		writePastFile(t, unrelated, "keep", past)
		writePastSymlink(t, "other", filepath.Join(dir, "out/d"), savedTime)
		reloaded := reloadStateHashFS(ctx, t, st, hashfs.Option{OutputLocal: outputLocalFalse})
		if got, err := os.ReadFile(unrelated); err != nil || string(got) != "keep" {
			t.Errorf("ReadFile(%q) = (%q, %v), want (\"keep\", nil)", unrelated, got, err)
		}
		if fi, err := reloaded.Stat(ctx, dir, "out/d/m00"); err != nil || len(fi.CmdHash()) != 0 {
			t.Errorf("Stat(out/d/m00) = (%v, %v); want empty cmdhash", fi, err)
		}
		prevGen := reloaded.PreviouslyGeneratedFiles()
		for _, rel := range []string{"out/d", "out/d/m00"} {
			if slices.Contains(prevGen, path.JoinRoot(dir, path.Path(rel))) {
				t.Errorf("PreviouslyGeneratedFiles() unexpectedly contains blocked %q", rel)
			}
		}
	})

	t.Run("journal_replay_non_dir_ancestor", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("no symlink on windows")
		}
		ctx := t.Context()
		dir, st := makeRemoteDirState(ctx, t, []path.Path{"out/d", "out/d/sub"}, []path.Path{"out/d/m00"}, savedTime, cmdhash, action)
		dirAbs := filepath.ToSlash(filepath.Join(dir, "out/d"))
		for _, ent := range st.Entries {
			if ent.Name == dirAbs {
				ent.Kind = pb.Entry_KIND_SYMLINK
				ent.Target = "other"
				ent.Local = true
			}
		}
		mkdirPast(t, filepath.Join(dir, "out/other/sub"), past)
		unrelated := filepath.Join(dir, "out/other/m00")
		writePastFile(t, unrelated, "keep", past)
		writePastSymlink(t, "other", filepath.Join(dir, "out/d"), savedTime)
		reloaded := reloadStateHashFS(ctx, t, st, hashfs.Option{OutputLocal: outputLocalFalse})
		if got, err := os.ReadFile(unrelated); err != nil || string(got) != "keep" {
			t.Errorf("ReadFile(%q) = (%q, %v), want (\"keep\", nil)", unrelated, got, err)
		}
		if fi, err := os.Lstat(filepath.Join(dir, "out/other/sub")); err != nil || !fi.IsDir() {
			t.Errorf("Lstat(out/other/sub) = (%v, %v); want dir", fi, err)
		}
		if fi, err := reloaded.Stat(ctx, dir, "out/d"); err != nil || fi.Mode()&fs.ModeSymlink == 0 || fi.Target() != "other" {
			t.Errorf("Stat(out/d) = (%v, %v); want symlink -> other", fi, err)
		}
		prevGen := reloaded.PreviouslyGeneratedFiles()
		for _, rel := range []string{"out/d/m00", "out/d/sub"} {
			if slices.Contains(prevGen, path.JoinRoot(dir, path.Path(rel))) {
				t.Errorf("PreviouslyGeneratedFiles() unexpectedly contains blocked descendant %q", rel)
			}
		}
	})

	t.Run("irregular_dir_junction_blocked", func(t *testing.T) {
		ctx := t.Context()
		dir, st := makeRemoteDirState(ctx, t, []path.Path{"out/d"}, []path.Path{"out/d/m00"}, savedTime, cmdhash, action)
		dirAbs := filepath.Join(dir, "out/d")
		fileAbs := filepath.Join(dir, "out/d/m00")
		writePastFile(t, fileAbs, "disk-content", past)
		if err := os.Chtimes(dirAbs, savedTime, savedTime); err != nil {
			t.Fatal(err)
		}
		dirKey := filepath.ToSlash(dirAbs)
		st.LastChecked = "tok"
		mon := hookFSMonitor{onFileInfo: func(ent *pb.Entry) (fs.FileInfo, error) {
			fi, err := os.Lstat(ent.Name)
			if err == nil && ent.Name == dirKey {
				return modeOverrideFileInfo{FileInfo: fi, mode: fs.ModeDir | fs.ModeIrregular | 0o755}, nil
			}
			return fi, err
		}}
		reloaded := reloadStateHashFS(ctx, t, st, hashfs.Option{OutputLocal: outputLocalFalse, FSMonitor: mon})
		if got, err := os.ReadFile(fileAbs); err != nil || string(got) != "disk-content" {
			t.Errorf("ReadFile(%q) = (%q, %v), want (\"disk-content\", nil)", fileAbs, got, err)
		}
		if fi, err := os.Lstat(fileAbs); err != nil || !fi.ModTime().Equal(past) {
			t.Errorf("Lstat(out/d/m00) mtime = (%v, %v); want untouched %v", fi, err, past)
		}
		if fi, err := reloaded.Stat(ctx, dir, "out/d"); err != nil || len(fi.CmdHash()) != 0 {
			t.Errorf("Stat(out/d) = (%v, %v); want invalidated dir", fi, err)
		}
		if fi, err := reloaded.Stat(ctx, dir, "out/d/m00"); err != nil || len(fi.CmdHash()) != 0 {
			t.Errorf("Stat(out/d/m00) = (%v, %v); want empty cmdhash", fi, err)
		}
		prevGen := reloaded.PreviouslyGeneratedFiles()
		for _, rel := range []string{"out/d", "out/d/m00"} {
			if slices.Contains(prevGen, path.JoinRoot(dir, path.Path(rel))) {
				t.Errorf("PreviouslyGeneratedFiles() unexpectedly contains blocked junction %q", rel)
			}
		}
	})

	t.Run("windows_ntfs_junction_blocked", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("windows NTFS junction test")
		}
		ctx := t.Context()
		dir, st := makeRemoteDirState(ctx, t, []path.Path{"out/d"}, []path.Path{"out/d/m00"}, savedTime, cmdhash, action)
		targetDir := filepath.Join(dir, "out/other")
		unrelated := filepath.Join(targetDir, "m00")
		writePastFile(t, unrelated, "keep-unrelated", past)
		linkAbs := filepath.Join(dir, "out/d")
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", linkAbs, targetDir).CombinedOutput(); err != nil {
			t.Fatalf("mklink /J failed: %v\n%s", err, out)
		}
		reloaded := reloadStateHashFS(ctx, t, st, hashfs.Option{OutputLocal: outputLocalFalse})
		if got, err := os.ReadFile(unrelated); err != nil || string(got) != "keep-unrelated" {
			t.Errorf("ReadFile(%q) = (%q, %v), want (\"keep-unrelated\", nil)", unrelated, got, err)
		}
		gotState := reloaded.State(ctx)
		for _, rel := range []string{"out/d", "out/d/m00"} {
			want := filepath.ToSlash(filepath.Join(dir, rel))
			for _, ent := range gotState.Entries {
				if strings.EqualFold(filepath.ToSlash(ent.Name), want) {
					t.Errorf("State(ctx).Entries unexpectedly contains blocked junction entry %q", ent.Name)
				}
			}
		}
		if fi, err := reloaded.Stat(ctx, dir, "out/d/m00"); err == nil && len(fi.CmdHash()) != 0 {
			t.Errorf("Stat(out/d/m00) = (%v, nil); want error or empty cmdhash", fi)
		}
		prevGen := reloaded.PreviouslyGeneratedFiles()
		for _, rel := range []string{"out/d", "out/d/m00"} {
			if slices.Contains(prevGen, path.JoinRoot(dir, path.Path(rel))) {
				t.Errorf("PreviouslyGeneratedFiles() unexpectedly contains blocked junction %q", rel)
			}
		}
	})
}

// TestState_DirOutput_ReloadPreservesCmdHash verifies that after save/load of a
// directory output's state, every entry (root dir, subdir, inner files) is
// present and still carries the CmdHash marking it a generated output.
//
// The CmdHash gates reconciliation (initFile/initDir, handleBeforeLocal,
// handleAfterLocal); if it regresses, stale or tainted inner files silently
// survive across builds. This drives the entries directly, as the remote path
// does; the local path is covered by e2e TestBuild_DirOutputLocalReloadCmdHash.
func TestState_DirOutput_ReloadPreservesCmdHash(t *testing.T) {
	ctx := t.Context()

	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 3,
	}

	// Materialize the tree on disk so reconciliation does not invalidate the
	// entries for a missing local file.
	subdir := filepath.Join(dir, "gendir/sub")
	if err := os.MkdirAll(subdir, 0755); err != nil {
		t.Fatal(err)
	}
	helloPath := filepath.Join(dir, "gendir/hello.txt")
	nestedPath := filepath.Join(dir, "gendir/sub/nested.txt")
	if err := os.WriteFile(helloPath, []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nestedPath, []byte("nested"), 0644); err != nil {
		t.Fatal(err)
	}

	mtime := time.Now()
	h := sha256.New()
	fmt.Fprint(h, "dir output step")
	cmdhash := h.Sum(nil)
	actionDg := blob.FromBytes(digest.SHA256, "action digest", []byte("action proto")).Digest()

	helloData := blob.FromBytes(digest.SHA256, "gendir/hello.txt", []byte("hello"))
	nestedData := blob.FromBytes(digest.SHA256, "gendir/sub/nested.txt", []byte("nested"))

	entries := []merkletree.Entry{
		{Name: "gendir"},
		{Name: "gendir/sub"},
		{
			Name: "gendir/hello.txt",
			Data: helloData,
		},
		{
			Name: "gendir/sub/nested.txt",
			Data: nestedData,
		},
	}

	func() {
		hashFS, err := hashfs.New(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := hashFS.Close(ctx); err != nil {
				t.Errorf("close=%v", err)
			}
		}()
		if err := hashFS.WaitReady(ctx); err != nil {
			t.Fatalf("WaitReady=%v; want nil", err)
		}
		if err := update(ctx, hashFS, dir, entries, mtime, cmdhash, actionDg); err != nil {
			t.Fatalf("update=%v; want nil", err)
		}
	}()

	st, err := hashfs.Load(ctx, opts)
	if err != nil {
		t.Fatalf("Load=%v; want nil", err)
	}
	m := hashfs.StateMap(digest.SHA256, st)
	for _, rel := range []string{"gendir", "gendir/sub", "gendir/hello.txt", "gendir/sub/nested.txt"} {
		key := filepath.ToSlash(filepath.Join(dir, rel))
		ent, ok := m[key]
		if !ok {
			t.Errorf("%s entry not present after reload", rel)
			continue
		}
		if !bytes.Equal(ent.CmdHash, cmdhash) {
			t.Errorf("%s CmdHash=%x; want %x (inner dir-output entries must keep cmdhash for reconciliation)", rel, ent.CmdHash, cmdhash)
		}
	}
}

// TestState_DirOutput_StaleInnerFileReconcile verifies reload reconcile of an
// inner dir-output file externally modified on disk (mtime newer than recorded),
// across both modes:
//
//   - Default (KeepTainted=false): the stale entry is not trusted; a later Stat
//     reflects disk truth, not the recorded mtime.
//   - KeepTainted=true: the cmdhash tag keeps the generated member as tainted
//     (mtime advanced, cmdhash preserved); an untagged member would be dropped,
//     so the tag is load-bearing.
func TestState_DirOutput_StaleInnerFileReconcile(t *testing.T) {
	ctx := t.Context()

	// setup records a cmdhash-tagged member, rewrites it on disk with a newer
	// mtime (the drift the reconcile must notice), then reloads with keepTainted.
	setup := func(t *testing.T, keepTainted bool) (*hashfs.HashFS, string, []byte, time.Time) {
		t.Helper()
		dir := t.TempDir()
		dir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		opts := hashfs.Option{
			StateFile:     filepath.Join(dir, ".siso_fs_state"),
			CompressLevel: 3,
			KeepTainted:   keepTainted,
		}
		if err := os.MkdirAll(filepath.Join(dir, "gendir"), 0755); err != nil {
			t.Fatal(err)
		}
		innerPath := filepath.Join(dir, "gendir/hello.txt")
		if err := os.WriteFile(innerPath, []byte("original"), 0644); err != nil {
			t.Fatal(err)
		}
		recordedMtime := time.Now().Add(-1 * time.Hour).Truncate(time.Second)
		if err := os.Chtimes(innerPath, recordedMtime, recordedMtime); err != nil {
			t.Fatal(err)
		}

		h := sha256.New()
		fmt.Fprint(h, "dir output step")
		cmdhash := h.Sum(nil)
		actionDg := blob.FromBytes(digest.SHA256, "action digest", []byte("action proto")).Digest()
		recordedData := blob.FromBytes(digest.SHA256, "gendir/hello.txt", []byte("original"))

		func() {
			hashFS, err := hashfs.New(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := hashFS.Close(ctx); err != nil {
					t.Errorf("close=%v", err)
				}
			}()
			if err := hashFS.WaitReady(ctx); err != nil {
				t.Fatalf("WaitReady=%v; want nil", err)
			}
			if err := update(ctx, hashFS, dir, []merkletree.Entry{
				{Name: "gendir"},
				{Name: "gendir/hello.txt", Data: recordedData},
			}, recordedMtime, cmdhash, actionDg); err != nil {
				t.Fatalf("update=%v; want nil", err)
			}
		}()

		// recordedMtime+1h, so the disk mtime is unambiguously newer.
		newMtime := recordedMtime.Add(1 * time.Hour)
		if err := os.WriteFile(innerPath, []byte("modified"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(innerPath, newMtime, newMtime); err != nil {
			t.Fatal(err)
		}

		hashFS2, err := hashfs.New(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { hashFS2.Close(ctx) })
		if err := hashFS2.WaitReady(ctx); err != nil {
			t.Fatalf("WaitReady=%v; want nil", err)
		}
		return hashFS2, dir, cmdhash, newMtime
	}

	// Default mode: the stale member is not trusted. A Stat reflects disk
	// truth; dropping the entry entirely is equally acceptable.
	t.Run("DefaultInvalidates", func(t *testing.T) {
		hashFS2, dir, _, newMtime := setup(t, false)
		fi, err := hashFS2.Stat(ctx, dir, "gendir/hello.txt")
		if err != nil {
			if os.IsNotExist(err) {
				return
			}
			t.Fatalf("Stat=%v; want nil or NotExist", err)
		}
		if !fi.ModTime().Equal(newMtime) {
			t.Errorf("post-reload mtime=%v; want %v (disk mtime; reload must not trust the stale recorded mtime)", fi.ModTime(), newMtime)
		}
	})

	// KeepTainted mode: the cmdhash tag keeps the generated member as tainted
	// (mtime advanced, cmdhash preserved) instead of dropping it; an untagged
	// member would be invalidated, so the tag is load-bearing.
	t.Run("KeepTaintedPreservesCmdHash", func(t *testing.T) {
		hashFS2, dir, cmdhash, newMtime := setup(t, true)
		fi, err := hashFS2.Stat(ctx, dir, "gendir/hello.txt")
		if err != nil {
			t.Fatalf("Stat=%v; want nil (a kept-tainted generated entry must survive, not be dropped)", err)
		}
		if !fi.ModTime().Equal(newMtime) {
			t.Errorf("kept-tainted mtime=%v; want %v (disk drift must be reflected)", fi.ModTime(), newMtime)
		}
		m := hashfs.StateMap(digest.SHA256, hashFS2.State(ctx))
		ent, ok := m[filepath.ToSlash(filepath.Join(dir, "gendir/hello.txt"))]
		if !ok {
			t.Fatalf("gendir/hello.txt absent from state; a kept-tainted generated entry must survive reload")
		}
		if !bytes.Equal(ent.GetCmdHash(), cmdhash) {
			t.Errorf("CmdHash=%x; want %x (the tag that keeps the member as generated output)", ent.GetCmdHash(), cmdhash)
		}
		wantDg := blob.FromBytes(digest.SHA256, "gendir/hello.txt", []byte("modified")).Digest()
		if gotHash := ent.GetDigest().GetHash(); gotHash != wantDg.Hash {
			t.Errorf("Digest.Hash=%s; want %s (digest of modified content)", gotHash, wantDg.Hash)
		}
	})
}

// TestState_DirOutput_BuildWithoutBytesReload verifies a directory output
// recorded build-without-bytes (output_local=false: subtree in CAS, only the
// root on disk) survives save/reload with every entry present and unchanged;
// otherwise a consumer's directory input looks changed and re-runs.
func TestState_DirOutput_BuildWithoutBytesReload(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	opts := hashfs.Option{
		StateFile:   filepath.Join(dir, ".siso_fs_state"),
		OutputLocal: func(context.Context, string, bool) bool { return false },
	}
	// Only the declared output root exists on disk (ensureActionOutputDirs
	// pre-creates it); the subtree stays in CAS.
	if err := os.MkdirAll(filepath.Join(dir, "gendir"), 0755); err != nil {
		t.Fatal(err)
	}

	mtime := time.Now()
	h := sha256.New()
	fmt.Fprint(h, "dir output step")
	cmdhash := h.Sum(nil)
	actionDg := blob.FromBytes(digest.SHA256, "action digest", []byte("action proto")).Digest()

	entries := []merkletree.Entry{
		{Name: "gendir"},
		{Name: "gendir/sub"},
		{Name: "gendir/hello.txt", Data: blob.FromBytes(digest.SHA256, "gendir/hello.txt", []byte("hello"))},
		{Name: "gendir/sub/nested.txt", Data: blob.FromBytes(digest.SHA256, "gendir/sub/nested.txt", []byte("nested"))},
	}
	want := []string{"gendir", "gendir/sub", "gendir/hello.txt", "gendir/sub/nested.txt"}

	func() {
		hashFS, err := hashfs.New(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := hashFS.Close(ctx); err != nil {
				t.Errorf("close=%v", err)
			}
		}()
		if err := hashFS.WaitReady(ctx); err != nil {
			t.Fatalf("WaitReady=%v", err)
		}
		if err := update(ctx, hashFS, dir, entries, mtime, cmdhash, actionDg); err != nil {
			t.Fatalf("update=%v", err)
		}
	}()

	// Reload many times: the concurrent storeDirs store can race a parent
	// directory against its child and orphan the subtree (the race the
	// directory.store fix closes). That race is timing-dependent, so a
	// single reload would catch a regression only about half the time.
	for i := range 50 {
		hashFS2, err := hashfs.New(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		if err := hashFS2.WaitReady(ctx); err != nil {
			t.Fatalf("WaitReady=%v", err)
		}
		for _, rel := range want {
			fi, err := hashFS2.Stat(ctx, dir, path.Path(rel))
			if err != nil {
				t.Fatalf("reload %d: %s dropped: %v; a build-without-bytes directory output (output_local=false) must keep every entry across reload even though it is not on local disk", i, rel, err)
			}
			if fi.IsChanged() {
				t.Fatalf("reload %d: %s reloaded as changed; an unchanged build-without-bytes directory output must reload not-changed so the consumer is not re-triggered", i, rel)
			}
		}
		if err := hashFS2.Close(ctx); err != nil {
			t.Errorf("reload %d: close=%v", i, err)
		}
	}
}

func TestState_ReadDirSiblingsNotRecorded(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"sub/used.h", "sub/used_deferred.h", "sub/used_mtime.h", "sub/used_info.h", "sub/used_flush.h", "sub/used_read.h", "sub/unused.angledata.gz"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"sub/used_empty.stamp", "sub/unused_empty.stamp"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0644); err != nil {
			t.Fatal(err)
		}
	}

	deferredFull := filepath.ToSlash(filepath.Join(dir, "sub/used_deferred.h"))
	mtimeFull := filepath.ToSlash(filepath.Join(dir, "sub/used_mtime.h"))
	readFull := filepath.ToSlash(filepath.Join(dir, "sub/used_read.h"))
	hashfs.SetNoLazyForTest(deferredFull, readFull)
	defer hashfs.SetNoLazyForTest()

	opts := hashfs.Option{
		StateFile: filepath.Join(dir, ".siso_fs_state"),
	}
	hashFS, err := hashfs.New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := hashFS.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady=%v", err)
	}

	// ReadDir populates directory entries via updateDir (inReaddir=true, needCompute=false).
	dents, err := hashFS.ReadDir(ctx, dir, "sub")
	if err != nil {
		t.Fatalf("ReadDir=%v", err)
	}
	// DirEntry.Info marks used_info.h as referenced, Flush used_flush.h, and
	// ReadFile's lazyCompute used_read.h.
	for _, de := range dents {
		if de.Name() != "used_info.h" {
			continue
		}
		if _, err := de.Info(); err != nil {
			t.Fatalf("Info(sub/used_info.h)=%v", err)
		}
	}
	if err := hashFS.Flush(ctx, dir, []path.Path{"sub/used_flush.h"}); err != nil {
		t.Fatalf("Flush(sub/used_flush.h)=%v", err)
	}
	if _, err := hashFS.ReadFile(ctx, dir, "sub/used_read.h"); err != nil {
		t.Fatalf("ReadFile(sub/used_read.h)=%v", err)
	}
	// Stat promotes used.h and used_deferred.h on statHit (needCompute=true),
	// and StatMtime marks used_mtime.h as referenced without computing digest,
	// leaving unused.angledata.gz unreferenced.
	if _, err := hashFS.Stat(ctx, dir, "sub/used.h"); err != nil {
		t.Fatalf("Stat(sub/used.h)=%v", err)
	}
	if _, err := hashFS.Stat(ctx, dir, "sub/used_deferred.h"); err != nil {
		t.Fatalf("Stat(sub/used_deferred.h)=%v", err)
	}
	if _, err := hashFS.StatMtime(ctx, dir, "sub/used_mtime.h"); err != nil {
		t.Fatalf("StatMtime(sub/used_mtime.h)=%v", err)
	}
	if _, err := hashFS.Entries(ctx, dir, []path.Path{"sub/used_empty.stamp"}); err != nil {
		t.Fatalf("Entries(sub/used_empty.stamp)=%v", err)
	}
	if err := hashFS.Close(ctx); err != nil {
		t.Fatalf("Close=%v", err)
	}

	st, err := hashfs.Load(ctx, opts)
	if err != nil {
		t.Fatalf("Load=%v", err)
	}
	m := hashfs.StateMap(digest.SHA256, st)
	usedFull := filepath.ToSlash(filepath.Join(dir, "sub/used.h"))
	if ent, ok := m[usedFull]; !ok || ent.Digest == nil {
		t.Errorf("StateMap[%q]=%v, %t; want entry with digest", usedFull, ent, ok)
	}
	unusedFull := filepath.ToSlash(filepath.Join(dir, "sub/unused.angledata.gz"))
	if ent, ok := m[unusedFull]; ok {
		t.Errorf("StateMap[%q]=%v; want not recorded in Entries", unusedFull, ent)
	}
	usedEmptyFull := filepath.ToSlash(filepath.Join(dir, "sub/used_empty.stamp"))
	if ent, ok := m[usedEmptyFull]; !ok || ent.Digest == nil || ent.Digest.Hash != digest.SHA256.Empty().Hash || ent.Digest.SizeBytes != 0 {
		t.Errorf("StateMap[%q]=%v, %t; want entry with empty digest", usedEmptyFull, ent, ok)
	}
	unusedEmptyFull := filepath.ToSlash(filepath.Join(dir, "sub/unused_empty.stamp"))
	if ent, ok := m[unusedEmptyFull]; ok {
		t.Errorf("StateMap[%q]=%v; want not recorded in Entries", unusedEmptyFull, ent)
	}
	if ent, ok := m[deferredFull]; !ok || ent.Kind != pb.Entry_KIND_FILE || ent.Digest != nil {
		t.Errorf("StateMap[%q]=%v, %t; want KIND_FILE entry without digest", deferredFull, ent, ok)
	}
	if ent, ok := m[mtimeFull]; !ok || ent.Kind != pb.Entry_KIND_FILE || ent.Digest != nil {
		t.Errorf("StateMap[%q]=%v, %t; want KIND_FILE entry without digest", mtimeFull, ent, ok)
	}
	for _, name := range []string{"sub/used_info.h", "sub/used_flush.h", "sub/used_read.h"} {
		full := filepath.ToSlash(filepath.Join(dir, name))
		if ent, ok := m[full]; !ok || ent.Kind != pb.Entry_KIND_FILE {
			t.Errorf("StateMap[%q]=%v, %t; want KIND_FILE entry", full, ent, ok)
		}
	}
}

func evalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func openStateHashFS(t *testing.T, opts hashfs.Option) *hashfs.HashFS {
	t.Helper()
	ctx := t.Context()
	hfs, err := hashfs.New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hfs.Close(context.WithoutCancel(ctx)) })
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady=%v; want nil", err)
	}
	return hfs
}

func TestState_WriteFileUnflushedOmitted(t *testing.T) {
	ctx := t.Context()
	dir := evalTempDir(t)
	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
	}
	outName := filepath.ToSlash(filepath.Join(dir, "libbase.a"))
	content := []byte("!<thin>\nobj/base/foo.o\n")
	cmdhash := []byte("ar-cmdhash")

	// WriteFile with non-empty content without Flush, then simulate crash
	// (reopen before Close so journal reconciliation runs).
	hfs1 := openStateHashFS(t, opts)
	if err := hfs1.WriteFile(ctx, dir, "libbase.a", content, false, time.Now(), cmdhash, nil); err != nil {
		t.Fatalf("WriteFile=%v; want nil", err)
	}
	if ent, ok := hashfs.StateMap(digest.SHA256, hfs1.State(ctx))[outName]; ok {
		t.Errorf("State() contains unflushed WriteFile entry %v; want omitted", ent)
	}

	hfs2 := openStateHashFS(t, opts)
	if ent, ok := hashfs.StateMap(digest.SHA256, hfs2.State(ctx))[outName]; ok {
		t.Errorf("journal-recovered State() contains unflushed entry %v; want omitted", ent)
	}
}

func TestState_WriteFileUnflushedOmittedOnSave(t *testing.T) {
	ctx := t.Context()
	dir := evalTempDir(t)
	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
	}
	outName := filepath.ToSlash(filepath.Join(dir, "libbase.a"))

	hfs, err := hashfs.New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady=%v; want nil", err)
	}
	if err := hfs.WriteFile(ctx, dir, "libbase.a", []byte("!<thin>\nobj/base/foo.o\n"), false, time.Now(), []byte("ar-cmdhash"), nil); err != nil {
		t.Fatalf("WriteFile=%v; want nil", err)
	}
	if err := hfs.Close(ctx); err != nil {
		t.Fatalf("Close=%v; want nil", err)
	}
	st, err := hashfs.Load(ctx, opts)
	if err != nil {
		t.Fatalf("Load=%v; want nil", err)
	}
	if ent, ok := hashfs.StateMap(digest.SHA256, st)[outName]; ok {
		t.Errorf("saved State contains unflushed WriteFile entry %v; want omitted", ent)
	}
}

func TestState_WriteFileFlushedLocalAndJournaled(t *testing.T) {
	ctx := t.Context()
	dir := evalTempDir(t)
	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
	}
	outName := filepath.ToSlash(filepath.Join(dir, "libbase.a"))
	content := []byte("!<thin>\nobj/base/foo.o\n")
	wantDigest := blob.FromBytes(digest.SHA256, outName, content).Digest()
	cmdhash := []byte("ar-cmdhash")

	hfs1 := openStateHashFS(t, opts)
	if err := hfs1.WriteFile(ctx, dir, "libbase.a", content, false, time.Now(), cmdhash, nil); err != nil {
		t.Fatalf("WriteFile=%v; want nil", err)
	}
	if err := hfs1.Flush(ctx, dir, []path.Path{"libbase.a"}); err != nil {
		t.Fatalf("Flush=%v; want nil", err)
	}

	ent := hashfs.StateMap(digest.SHA256, hfs1.State(ctx))[outName]
	if ent == nil {
		t.Fatalf("State() missing flushed entry %q", outName)
	}
	if !ent.Local {
		t.Errorf("State()[%q].Local = false; want true", outName)
	}
	if got := (digest.Digest{Hash: ent.GetDigest().GetHash(), SizeBytes: ent.GetDigest().GetSizeBytes()}); got != wantDigest {
		t.Errorf("State()[%q].Digest = %v; want %v", outName, got, wantDigest)
	}

	// Crash before Close: journal must recover the flushed entry with Local=true.
	hfs2 := openStateHashFS(t, opts)
	if ent2 := hashfs.StateMap(digest.SHA256, hfs2.State(ctx))[outName]; ent2 == nil || !ent2.Local {
		t.Errorf("journal-recovered State()[%q] = %v; want non-nil with Local=true", outName, ent2)
	}
}

func TestState_WriteFileFlushedMissingLocalInvalidated(t *testing.T) {
	ctx := t.Context()
	dir := evalTempDir(t)
	stateFile := filepath.Join(dir, ".siso_fs_state")
	outName := filepath.ToSlash(filepath.Join(dir, "libbase.a"))

	hfs1, err := hashfs.New(ctx, hashfs.Option{
		StateFile:     stateFile,
		CompressLevel: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := hfs1.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady=%v; want nil", err)
	}
	if err := hfs1.WriteFile(ctx, dir, "libbase.a", []byte("!<thin>\nobj/base/foo.o\n"), false, time.Now(), []byte("ar-cmdhash"), nil); err != nil {
		t.Fatalf("WriteFile=%v; want nil", err)
	}
	if err := hfs1.Flush(ctx, dir, []path.Path{"libbase.a"}); err != nil {
		t.Fatalf("Flush=%v; want nil", err)
	}
	if err := hfs1.Close(ctx); err != nil {
		t.Fatalf("Close=%v; want nil", err)
	}

	// If the local file is later deleted from disk, OutputLocal=false must
	// still drop it rather than assuming it is in RBE-CAS.
	if err := os.Remove(filepath.Join(dir, "libbase.a")); err != nil {
		t.Fatal(err)
	}
	hfs2 := openStateHashFS(t, hashfs.Option{
		StateFile:   stateFile,
		OutputLocal: func(context.Context, string, bool) bool { return false },
	})
	if ent, ok := hashfs.StateMap(digest.SHA256, hfs2.State(ctx))[outName]; ok {
		t.Errorf("State() kept missing Local=true entry %v; want invalidated", ent)
	}
}

func TestState_CopyOfFlushedWriteFileUnflushedOmitted(t *testing.T) {
	ctx := t.Context()
	dir := evalTempDir(t)
	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
	}
	dstName := filepath.ToSlash(filepath.Join(dir, "b"))
	cmdhash := []byte("cmdhash")

	hfs1 := openStateHashFS(t, opts)
	if err := hfs1.WriteFile(ctx, dir, "a", []byte("payload"), false, time.Now(), cmdhash, nil); err != nil {
		t.Fatalf("WriteFile=%v; want nil", err)
	}
	if err := hfs1.Flush(ctx, dir, []path.Path{"a"}); err != nil {
		t.Fatalf("Flush(a)=%v; want nil", err)
	}
	if err := hfs1.Copy(ctx, dir, "a", "b", time.Now(), cmdhash, nil); err != nil {
		t.Fatalf("Copy=%v; want nil", err)
	}
	if ent, ok := hashfs.StateMap(digest.SHA256, hfs1.State(ctx))[dstName]; ok {
		t.Errorf("State() contains unflushed Copy dst %v; want omitted", ent)
	}

	// Crash before flushing b: journal must not contain b.
	hfs2 := openStateHashFS(t, opts)
	if ent, ok := hashfs.StateMap(digest.SHA256, hfs2.State(ctx))[dstName]; ok {
		t.Errorf("journal-recovered State() contains unflushed Copy dst %v; want omitted", ent)
	}
}

func TestState_CopyOfFlushedWriteFileFlushedLocal(t *testing.T) {
	ctx := t.Context()
	dir := evalTempDir(t)
	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
	}
	dstName := filepath.ToSlash(filepath.Join(dir, "b"))
	cmdhash := []byte("cmdhash")

	hfs := openStateHashFS(t, opts)
	if err := hfs.WriteFile(ctx, dir, "a", []byte("payload"), false, time.Now(), cmdhash, nil); err != nil {
		t.Fatalf("WriteFile=%v; want nil", err)
	}
	if err := hfs.Flush(ctx, dir, []path.Path{"a"}); err != nil {
		t.Fatalf("Flush(a)=%v; want nil", err)
	}
	if err := hfs.Copy(ctx, dir, "a", "b", time.Now(), cmdhash, nil); err != nil {
		t.Fatalf("Copy=%v; want nil", err)
	}
	if err := hfs.Flush(ctx, dir, []path.Path{"b"}); err != nil {
		t.Fatalf("Flush(b)=%v; want nil", err)
	}
	if ent := hashfs.StateMap(digest.SHA256, hfs.State(ctx))[dstName]; ent == nil || !ent.Local {
		t.Errorf("State()[%q] = %v; want non-nil with Local=true", dstName, ent)
	}
}

func TestState_LocalAfterLocalInvalidated(t *testing.T) {
	ctx := t.Context()
	dir := evalTempDir(t)
	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
		OutputLocal:   func(context.Context, string, bool) bool { return false },
	}
	fname := filepath.Join(dir, "libbase.a")
	past := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	if err := os.WriteFile(fname, []byte("old"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(fname, past, past); err != nil {
		t.Fatal(err)
	}
	newDigest := blob.FromBytes(digest.SHA256, fname, []byte("new-content")).Digest()
	st := &pb.State{
		Entries: []*pb.Entry{
			{
				Id: &pb.FileID{
					ModTime: past.Add(5 * time.Second).UnixNano(),
				},
				Name: filepath.ToSlash(fname),
				Digest: &pb.Digest{
					Hash:      newDigest.Hash,
					SizeBytes: newDigest.SizeBytes,
				},
				CmdHash:     []byte("cmdhash"),
				UpdatedTime: past.Add(5 * time.Second).UnixNano(),
				Local:       true,
				Kind:        pb.Entry_KIND_FILE,
			},
		},
	}
	if err := hashfs.Save(ctx, st, opts); err != nil {
		t.Fatalf("Save=%v; want nil", err)
	}
	hfs := openStateHashFS(t, opts)
	if hfs.IsClean([]string{}) {
		t.Errorf("IsClean=true; want false")
	}
	if ent, ok := hashfs.StateMap(digest.SHA256, hfs.State(ctx))[filepath.ToSlash(fname)]; ok {
		t.Errorf("State() kept stale Local=true entry %v; want invalidated", ent)
	}
	if _, err := os.Stat(fname); err != nil {
		t.Errorf("disk file was removed: %v; want preserved", err)
	}
}

func TestState_WriteFileFlushThroughSymlinkDirJournal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink requires privilege on windows")
	}
	ctx := t.Context()
	dir := evalTempDir(t)
	if err := os.MkdirAll(filepath.Join(dir, "realdir"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("realdir", filepath.Join(dir, "linkdir")); err != nil {
		t.Fatal(err)
	}
	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
	}
	resolvedName := filepath.ToSlash(filepath.Join(dir, "realdir/out.a"))
	linkName := filepath.ToSlash(filepath.Join(dir, "linkdir/out.a"))

	hfs1 := openStateHashFS(t, opts)
	if err := hfs1.WriteFile(ctx, dir, "linkdir/out.a", []byte("!<thin>\n"), false, time.Now(), []byte("ar-cmdhash"), nil); err != nil {
		t.Fatalf("WriteFile=%v; want nil", err)
	}
	if err := hfs1.Flush(ctx, dir, []path.Path{"linkdir/out.a"}); err != nil {
		t.Fatalf("Flush=%v; want nil", err)
	}

	// Crash before Close: journal must record the resolved path.
	hfs2 := openStateHashFS(t, opts)
	m := hashfs.StateMap(digest.SHA256, hfs2.State(ctx))
	if ent := m[resolvedName]; ent == nil || !ent.Local {
		t.Errorf("State()[%q] = %v; want non-nil with Local=true", resolvedName, ent)
	}
	if ent, ok := m[linkName]; ok {
		t.Errorf("State() contains unresolved symlink path %q = %v; want omitted", linkName, ent)
	}
}

func persistHashFSEntries(t *testing.T, ctx context.Context, hfs *hashfs.HashFS, dir string, files ...path.Path) {
	t.Helper()
	ents, err := hfs.Entries(ctx, dir, files)
	if err != nil {
		t.Fatalf("Entries(%v)=%v; want nil", files, err)
	}
	if len(ents) != len(files) {
		t.Fatalf("len(Entries(%v))=%d; want %d", files, len(ents), len(files))
	}
	ds := blob.NewStore()
	for _, ent := range ents {
		ds.Set(ent.Data)
	}
	for _, dg := range ds.List() {
		ds.Persist(ctx, dg)
	}
}

func TestState_WriteFilePersistedToCAS(t *testing.T) {
	ctx := t.Context()
	dir := evalTempDir(t)
	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
		OutputLocal:   func(context.Context, string, bool) bool { return false },
	}
	outName := filepath.ToSlash(filepath.Join(dir, "libbase.a"))
	content := []byte("!<thin>\nobj/base/foo.o\n")
	wantDigest := blob.FromBytes(digest.SHA256, outName, content).Digest()

	hfs1 := openStateHashFS(t, opts)
	if err := hfs1.WriteFile(ctx, dir, "libbase.a", content, false, time.Now(), []byte("ar-cmdhash"), nil); err != nil {
		t.Fatalf("WriteFile=%v; want nil", err)
	}
	if ent, ok := hashfs.StateMap(digest.SHA256, hfs1.State(ctx))[outName]; ok {
		t.Fatalf("State() contains unpersisted WriteFile entry %v; want omitted", ent)
	}

	// Simulate RBE-CAS upload confirming the blob is persisted (without disk flush).
	persistHashFSEntries(t, ctx, hfs1, dir, "libbase.a")

	ent := hashfs.StateMap(digest.SHA256, hfs1.State(ctx))[outName]
	if ent == nil || ent.Local {
		t.Fatalf("State()[%q] = %v; want non-nil with Local=false", outName, ent)
	}
	if got := (digest.Digest{Hash: ent.GetDigest().GetHash(), SizeBytes: ent.GetDigest().GetSizeBytes()}); got != wantDigest {
		t.Errorf("State()[%q].Digest = %v; want %v", outName, got, wantDigest)
	}

	// Crash before Close: journal must recover the entry with Local=false
	// even though it does not exist on disk (output_local_strategy=minimum).
	hfs2 := openStateHashFS(t, opts)
	if ent2 := hashfs.StateMap(digest.SHA256, hfs2.State(ctx))[outName]; ent2 == nil || ent2.Local {
		t.Errorf("journal-recovered State()[%q] = %v; want non-nil with Local=false", outName, ent2)
	}
}

func TestState_CopyOfCASPersistedWriteFileImmediate(t *testing.T) {
	ctx := t.Context()
	dir := evalTempDir(t)
	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
		OutputLocal:   func(context.Context, string, bool) bool { return false },
	}
	copyName := filepath.ToSlash(filepath.Join(dir, "libbase_copy.a"))
	cmdhash := []byte("ar-cmdhash")

	hfs1 := openStateHashFS(t, opts)
	if err := hfs1.WriteFile(ctx, dir, "libbase.a", []byte("!<thin>\nobj/base/foo.o\n"), false, time.Now(), cmdhash, nil); err != nil {
		t.Fatalf("WriteFile=%v; want nil", err)
	}
	persistHashFSEntries(t, ctx, hfs1, dir, "libbase.a")

	// Copying a CAS-persisted WriteFile does not require a disk flush.
	if err := hfs1.Copy(ctx, dir, "libbase.a", "libbase_copy.a", time.Now(), cmdhash, nil); err != nil {
		t.Fatalf("Copy=%v; want nil", err)
	}
	if ent := hashfs.StateMap(digest.SHA256, hfs1.State(ctx))[copyName]; ent == nil || ent.Local {
		t.Errorf("State()[%q] = %v; want non-nil with Local=false", copyName, ent)
	}

	hfs2 := openStateHashFS(t, opts)
	if ent2 := hashfs.StateMap(digest.SHA256, hfs2.State(ctx))[copyName]; ent2 == nil || ent2.Local {
		t.Errorf("journal-recovered State()[%q] = %v; want non-nil with Local=false", copyName, ent2)
	}
}

func TestState_WriteFileCopyPersistIsolated(t *testing.T) {
	ctx := t.Context()
	dir := evalTempDir(t)
	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
		OutputLocal:   func(context.Context, string, bool) bool { return false },
	}
	aName := filepath.ToSlash(filepath.Join(dir, "a"))
	bName := filepath.ToSlash(filepath.Join(dir, "b"))
	cmdhash := []byte("cmdhash")

	hfs := openStateHashFS(t, opts)
	if err := hfs.WriteFile(ctx, dir, "a", []byte("shared payload"), false, time.Now(), cmdhash, nil); err != nil {
		t.Fatalf("WriteFile(a)=%v; want nil", err)
	}
	if err := hfs.Copy(ctx, dir, "a", "b", time.Now(), cmdhash, nil); err != nil {
		t.Fatalf("Copy(a,b)=%v; want nil", err)
	}

	// Persisting only b must persist b (not a).
	persistHashFSEntries(t, ctx, hfs, dir, "b")
	m := hashfs.StateMap(digest.SHA256, hfs.State(ctx))
	if ent := m[bName]; ent == nil || ent.Local {
		t.Errorf("State()[%q] = %v; want non-nil with Local=false", bName, ent)
	}
	if ent, ok := m[aName]; ok {
		t.Errorf("State()[%q] = %v; want omitted before a is persisted", aName, ent)
	}
}

func TestState_WriteFileSharedDigestPersistedTogether(t *testing.T) {
	ctx := t.Context()
	dir := evalTempDir(t)
	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
		OutputLocal:   func(context.Context, string, bool) bool { return false },
	}
	aName := filepath.ToSlash(filepath.Join(dir, "a"))
	cName := filepath.ToSlash(filepath.Join(dir, "c"))
	cmdhash := []byte("cmdhash")

	hfs := openStateHashFS(t, opts)
	if err := hfs.WriteFile(ctx, dir, "a", []byte("shared payload"), false, time.Now(), cmdhash, nil); err != nil {
		t.Fatalf("WriteFile(a)=%v; want nil", err)
	}
	if err := hfs.Copy(ctx, dir, "a", "c", time.Now(), cmdhash, nil); err != nil {
		t.Fatalf("Copy(a,c)=%v; want nil", err)
	}

	// Persisting a and c together in one blob.Store (same digest) must persist both.
	persistHashFSEntries(t, ctx, hfs, dir, "a", "c")
	m := hashfs.StateMap(digest.SHA256, hfs.State(ctx))
	for _, name := range []string{aName, cName} {
		if ent := m[name]; ent == nil || ent.Local {
			t.Errorf("State()[%q] = %v; want non-nil with Local=false", name, ent)
		}
	}
}

func TestState_WriteFilePersistedThroughSymlinkDirJournal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink requires privilege on windows")
	}
	ctx := t.Context()
	dir := evalTempDir(t)
	if err := os.MkdirAll(filepath.Join(dir, "realdir"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("realdir", filepath.Join(dir, "linkdir")); err != nil {
		t.Fatal(err)
	}
	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
		OutputLocal:   func(context.Context, string, bool) bool { return false },
	}
	resolvedName := filepath.ToSlash(filepath.Join(dir, "realdir/out.a"))
	linkName := filepath.ToSlash(filepath.Join(dir, "linkdir/out.a"))

	hfs1 := openStateHashFS(t, opts)
	if err := hfs1.WriteFile(ctx, dir, "linkdir/out.a", []byte("!<thin>\n"), false, time.Now(), []byte("ar-cmdhash"), nil); err != nil {
		t.Fatalf("WriteFile=%v; want nil", err)
	}
	persistHashFSEntries(t, ctx, hfs1, dir, "linkdir/out.a")

	// Crash before Close: journal must record the resolved path with Local=false.
	hfs2 := openStateHashFS(t, opts)
	m := hashfs.StateMap(digest.SHA256, hfs2.State(ctx))
	if ent := m[resolvedName]; ent == nil || ent.Local {
		t.Errorf("State()[%q] = %v; want non-nil with Local=false", resolvedName, ent)
	}
	if ent, ok := m[linkName]; ok {
		t.Errorf("State() contains unresolved symlink path %q = %v; want omitted", linkName, ent)
	}
}

func TestState_WriteFileNoCmdHashNotPersistedByCAS(t *testing.T) {
	ctx := t.Context()
	dir := evalTempDir(t)
	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
		OutputLocal:   func(context.Context, string, bool) bool { return false },
	}
	rspName := filepath.ToSlash(filepath.Join(dir, "step.rsp"))

	hfs := openStateHashFS(t, opts)
	if err := hfs.WriteFile(ctx, dir, "step.rsp", []byte("-DFLAG"), false, time.Now(), nil, nil); err != nil {
		t.Fatalf("WriteFile=%v; want nil", err)
	}
	persistHashFSEntries(t, ctx, hfs, dir, "step.rsp")
	if ent, ok := hashfs.StateMap(digest.SHA256, hfs.State(ctx))[rspName]; ok {
		t.Errorf("State() contains no-cmdhash RSP entry %v; want omitted", ent)
	}
}

func TestState_WriteFilePersistedAfterFlushClearsLocal(t *testing.T) {
	ctx := t.Context()
	dir := evalTempDir(t)
	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
		OutputLocal:   func(context.Context, string, bool) bool { return false },
	}
	outName := filepath.ToSlash(filepath.Join(dir, "libbase.a"))

	hfs1 := openStateHashFS(t, opts)
	if err := hfs1.WriteFile(ctx, dir, "libbase.a", []byte("!<thin>\nobj/base/foo.o\n"), false, time.Now(), []byte("ar-cmdhash"), nil); err != nil {
		t.Fatalf("WriteFile=%v; want nil", err)
	}
	if err := hfs1.Flush(ctx, dir, []path.Path{"libbase.a"}); err != nil {
		t.Fatalf("Flush=%v; want nil", err)
	}
	if ent := hashfs.StateMap(digest.SHA256, hfs1.State(ctx))[outName]; ent == nil || !ent.Local {
		t.Fatalf("State()[%q] after Flush = %v; want non-nil with Local=true", outName, ent)
	}
	persistHashFSEntries(t, ctx, hfs1, dir, "libbase.a")
	if ent := hashfs.StateMap(digest.SHA256, hfs1.State(ctx))[outName]; ent == nil || ent.Local {
		t.Errorf("State()[%q] after CAS Persist = %v; want non-nil with Local=false", outName, ent)
	}

	// Crash recovery after removing the local disk file: journal must have
	// updated Local=false so OutputLocal=false keeps the CAS-persisted entry.
	if err := os.Remove(filepath.Join(dir, "libbase.a")); err != nil {
		t.Fatal(err)
	}
	hfs2 := openStateHashFS(t, opts)
	if ent := hashfs.StateMap(digest.SHA256, hfs2.State(ctx))[outName]; ent == nil || ent.Local {
		t.Errorf("journal-recovered State()[%q] after Flush+Persist = %v; want non-nil with Local=false", outName, ent)
	}
}

func TestState_WriteFilePersistedAfterShouldKeepClone(t *testing.T) {
	ctx := t.Context()
	dir := evalTempDir(t)
	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
		OutputLocal:   func(context.Context, string, bool) bool { return false },
	}
	outName := filepath.ToSlash(filepath.Join(dir, "libbase.a"))
	content := []byte("!<thin>\nobj/base/foo.o\n")
	cmdhash := []byte("ar-cmdhash")
	t1 := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	t2 := t1.Add(5 * time.Second)

	hfs1 := openStateHashFS(t, opts)
	if err := hfs1.WriteFile(ctx, dir, "libbase.a", content, false, t1, cmdhash, nil); err != nil {
		t.Fatalf("WriteFile(t1)=%v; want nil", err)
	}

	// Capture the pre-clone inMemorySource (as an in-flight UploadAll does).
	ents, err := hfs1.Entries(ctx, dir, []path.Path{"libbase.a"})
	if err != nil || len(ents) != 1 {
		t.Fatalf("Entries()=%d,%v; want 1,nil", len(ents), err)
	}
	ds := blob.NewStore()
	ds.Set(ents[0].Data)

	// Re-write identical content with newer mtime so shouldKeep clones and swaps the entry.
	if err := hfs1.WriteFile(ctx, dir, "libbase.a", content, false, t2, cmdhash, nil); err != nil {
		t.Fatalf("WriteFile(t2)=%v; want nil", err)
	}
	if ent, ok := hashfs.StateMap(digest.SHA256, hfs1.State(ctx))[outName]; ok {
		t.Fatalf("State() contains unpersisted cloned entry %v; want omitted", ent)
	}

	// Completing the pre-clone Persist must clear Local on the cloned live entry
	// while preserving t2, and journal it.
	for _, dg := range ds.List() {
		ds.Persist(ctx, dg)
	}
	ent := hashfs.StateMap(digest.SHA256, hfs1.State(ctx))[outName]
	if ent == nil || ent.Local {
		t.Fatalf("State()[%q] = %v; want non-nil with Local=false", outName, ent)
	}
	if got := ent.GetId().GetModTime(); got != t2.UnixNano() {
		t.Errorf("State()[%q].ModTime = %d; want %d", outName, got, t2.UnixNano())
	}

	// Crash before Close: journal must recover the cloned entry with Local=false and t2.
	hfs2 := openStateHashFS(t, opts)
	ent2 := hashfs.StateMap(digest.SHA256, hfs2.State(ctx))[outName]
	if ent2 == nil || ent2.Local {
		t.Fatalf("journal-recovered State()[%q] = %v; want non-nil with Local=false", outName, ent2)
	}
	if got := ent2.GetId().GetModTime(); got != t2.UnixNano() {
		t.Errorf("journal-recovered State()[%q].ModTime = %d; want %d", outName, got, t2.UnixNano())
	}
}

func TestState_WriteFilePersistedAfterSetExecutablesClone(t *testing.T) {
	ctx := t.Context()
	dir := evalTempDir(t)
	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
		OutputLocal:   func(context.Context, string, bool) bool { return false },
	}
	outName := filepath.ToSlash(filepath.Join(dir, "tool.sh"))

	hfs1 := openStateHashFS(t, opts)
	if err := hfs1.WriteFile(ctx, dir, "tool.sh", []byte("#!/bin/sh\necho hi\n"), false, time.Now(), []byte("gen-tool"), nil); err != nil {
		t.Fatalf("WriteFile=%v; want nil", err)
	}

	ents, err := hfs1.Entries(ctx, dir, []path.Path{"tool.sh"})
	if err != nil || len(ents) != 1 {
		t.Fatalf("Entries()=%d,%v; want 1,nil", len(ents), err)
	}
	ds := blob.NewStore()
	ds.Set(ents[0].Data)

	// SetExecutables clones and swaps the entry to add 0111.
	hfs1.SetExecutables(ctx, map[path.Path]bool{path.Path(hashfs.MakeFullpath(dir, "tool.sh")): true})

	for _, dg := range ds.List() {
		ds.Persist(ctx, dg)
	}
	if ent := hashfs.StateMap(digest.SHA256, hfs1.State(ctx))[outName]; ent == nil || ent.Local || !ent.IsExecutable {
		t.Fatalf("State()[%q] = %v; want non-nil with Local=false, IsExecutable=true", outName, ent)
	}

	hfs2 := openStateHashFS(t, opts)
	if ent2 := hashfs.StateMap(digest.SHA256, hfs2.State(ctx))[outName]; ent2 == nil || ent2.Local || !ent2.IsExecutable {
		t.Fatalf("journal-recovered State()[%q] = %v; want non-nil with Local=false, IsExecutable=true", outName, ent2)
	}
}

func TestState_WriteFileStalePersistIgnoredAfterOverwrite(t *testing.T) {
	ctx := t.Context()
	dir := evalTempDir(t)
	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
		OutputLocal:   func(context.Context, string, bool) bool { return false },
	}
	outName := filepath.ToSlash(filepath.Join(dir, "libbase.a"))
	cmdhash := []byte("ar-cmdhash")

	hfs1 := openStateHashFS(t, opts)
	if err := hfs1.WriteFile(ctx, dir, "libbase.a", []byte("old content"), false, time.Now(), cmdhash, nil); err != nil {
		t.Fatalf("WriteFile(old)=%v; want nil", err)
	}
	ents, err := hfs1.Entries(ctx, dir, []path.Path{"libbase.a"})
	if err != nil || len(ents) != 1 {
		t.Fatalf("Entries()=%d,%v; want 1,nil", len(ents), err)
	}
	staleDS := blob.NewStore()
	staleDS.Set(ents[0].Data)

	// Overwrite with different content (new entry, still unpersisted).
	if err := hfs1.WriteFile(ctx, dir, "libbase.a", []byte("new content"), false, time.Now(), cmdhash, nil); err != nil {
		t.Fatalf("WriteFile(new)=%v; want nil", err)
	}
	for _, dg := range staleDS.List() {
		staleDS.Persist(ctx, dg)
	}
	if ent, ok := hashfs.StateMap(digest.SHA256, hfs1.State(ctx))[outName]; ok {
		t.Errorf("State() contains overwritten entry %v after stale Persist; want omitted", ent)
	}

	hfs2 := openStateHashFS(t, opts)
	if ent, ok := hashfs.StateMap(digest.SHA256, hfs2.State(ctx))[outName]; ok {
		t.Errorf("journal-recovered State() contains overwritten entry %v after stale Persist; want omitted", ent)
	}
}

func TestState_WriteFileFlushedAfterCloneJournaled(t *testing.T) {
	ctx := t.Context()
	dir := evalTempDir(t)
	opts := hashfs.Option{
		StateFile:     filepath.Join(dir, ".siso_fs_state"),
		CompressLevel: 1,
	}
	outName := filepath.ToSlash(filepath.Join(dir, "tool.sh"))

	hfs1 := openStateHashFS(t, opts)
	if err := hfs1.WriteFile(ctx, dir, "tool.sh", []byte("#!/bin/sh\necho hi\n"), false, time.Now(), []byte("gen-tool"), nil); err != nil {
		t.Fatalf("WriteFile=%v; want nil", err)
	}
	hfs1.SetExecutables(ctx, map[path.Path]bool{path.Path(hashfs.MakeFullpath(dir, "tool.sh")): true})
	if err := hfs1.Flush(ctx, dir, []path.Path{"tool.sh"}); err != nil {
		t.Fatalf("Flush=%v; want nil", err)
	}
	if ent := hashfs.StateMap(digest.SHA256, hfs1.State(ctx))[outName]; ent == nil || !ent.Local || !ent.IsExecutable {
		t.Fatalf("State()[%q] = %v; want non-nil with Local=true, IsExecutable=true", outName, ent)
	}

	hfs2 := openStateHashFS(t, opts)
	if ent2 := hashfs.StateMap(digest.SHA256, hfs2.State(ctx))[outName]; ent2 == nil || !ent2.Local || !ent2.IsExecutable {
		t.Fatalf("journal-recovered State()[%q] = %v; want non-nil with Local=true, IsExecutable=true", outName, ent2)
	}
}

// createLargeBenchmarkState builds a protobuf state that approximates real
// Chromium build state data in terms of field population rates, path
// structure, and entry variety. The goal is to produce compression ratios
// close to those observed on real state files.
func createLargeBenchmarkState(tb testing.TB, numEntries int) *pb.State {
	tb.Helper()

	state := &pb.State{}
	state.Entries = make([]*pb.Entry, 0, numEntries)

	// Use a deterministic seed so benchmarks are reproducible.
	rng := mathrand.New(mathrand.NewPCG(42, 0))

	now := time.Now().UnixNano()

	// Word list for generating Chromium-like path components.
	// Directory names and file stems are built by combining 2-3 words.
	words := []string{
		"access", "audio", "base", "bindings", "browser", "build",
		"cache", "chrome", "client", "common", "content", "controller",
		"core", "decoder", "device", "engine", "event", "extension",
		"factory", "file", "frame", "gpu", "handler", "host",
		"impl", "input", "layer", "loader", "manager", "media",
		"model", "network", "platform", "renderer", "resource",
		"scheduler", "service", "stream", "test", "view",
	}

	// pick returns a word from the list using the next random bits.
	pick := func() string {
		return words[rng.IntN(len(words))]
	}

	// combine joins 2-3 words with underscores to build a path component.
	combine := func() string {
		if rng.IntN(3) == 0 {
			return pick() + "_" + pick() + "_" + pick()
		}
		return pick() + "_" + pick()
	}

	exts := []string{
		".h", ".h", ".h", ".h", ".h", // ~26%
		".o", ".o", ".o", ".o", // ~20%
		".cc", ".cc", ".cc", // ~17%
		".js", ".ts", ".ninja", ".pak", ".info", ".cpp",
		".rs", ".gn", ".json", ".c", ".map", ".html",
		".rsp", ".idl", ".css", ".py", ".java", ".xml",
		".svg", ".png", ".txt",
	}

	// Root the synthetic paths at a real temp directory. The children never
	// exist, so SetState's updateFromDisk lstat is a fast ENOENT on every OS.
	// A fixed absolute prefix is not portable: on macOS /home is an autofs
	// automount, so stat'ing paths under /home/... blocks in the automounter.
	prefix := tb.TempDir() + "/"

	// Pre-generate hash pools with realistic reuse rates from real data:
	//   CmdHash:  ~90k unique values shared across ~178k entries (49% reuse)
	//   Action:   ~80k unique values shared across ~134k entries (40% reuse)
	//   Digest:   ~336k unique values across ~374k entries (10% reuse)
	//   EdgeHash: ~91k unique values across ~94k entries (4% reuse, nearly unique)
	cmdHashPool := make([][32]byte, 90_000)
	for j := range cmdHashPool {
		cmdHashPool[j] = sha256.Sum256(fmt.Appendf(nil, "cmd-pool-%d", j))
	}
	actionHashPool := make([][32]byte, 80_000)
	for j := range actionHashPool {
		actionHashPool[j] = sha256.Sum256(fmt.Appendf(nil, "action-pool-%d", j))
	}

	// Generate entries in groups that share a directory, like real build
	// targets that produce multiple .o files in the same obj/ subdirectory.
	// This creates the long shared-prefix patterns that compressors exploit.
	seen := make(map[string]bool, numEntries)
	i := 0
	for i < numEntries {
		// Build a directory path: top/sub/mid, optionally with a leaf.
		top := pick()
		sub := pick()
		mid := combine()
		isBuildOutput := rng.IntN(100) < 52

		// Each group has 5-30 files in the same directory, sharing the
		// same CmdHash and often the same Action (like a real build target).
		groupSize := 5 + rng.IntN(26)
		groupCmdHash := cmdHashPool[rng.IntN(len(cmdHashPool))]
		groupActionHash := actionHashPool[rng.IntN(len(actionHashPool))]

		for g := range groupSize {
			if i >= numEntries {
				break
			}

			stem := combine()
			ext := exts[rng.IntN(len(exts))]

			var name string
			if isBuildOutput {
				if rng.IntN(100) < 60 {
					name = fmt.Sprintf("%sout/debug/obj/%s/%s/%s/%s/%s%s", prefix, top, sub, mid, pick(), stem, ext)
				} else {
					name = fmt.Sprintf("%sout/debug/obj/%s/%s/%s/%s%s", prefix, top, sub, mid, stem, ext)
				}
			} else {
				if rng.IntN(100) < 60 {
					name = fmt.Sprintf("%s%s/%s/%s/%s/%s%s", prefix, top, sub, mid, pick(), stem, ext)
				} else {
					name = fmt.Sprintf("%s%s/%s/%s/%s%s", prefix, top, sub, mid, stem, ext)
				}
			}

			// Skip duplicates — append group-local index if needed.
			if seen[name] {
				name = fmt.Sprintf("%s_%d", name[:len(name)-len(ext)], g) + ext
				if seen[name] {
					continue
				}
			}
			seen[name] = true

			entry := &pb.Entry{
				Id:          &pb.FileID{ModTime: now - rng.Int64N(7*24*3600)*1e9},
				Name:        name,
				UpdatedTime: now - rng.Int64N(3600)*1e9,
			}

			// 99.8% have a digest (10% reuse rate — mostly unique).
			if rng.IntN(1000) < 998 {
				h := sha256.Sum256(fmt.Appendf(nil, "content-%d-%d", i, g))
				entry.Digest = &pb.Digest{
					Hash:      fmt.Sprintf("%x", h),
					SizeBytes: rng.Int64N(10 * 1024 * 1024),
				}
			}

			// CmdHash 47.6%: entries in the same group share the hash.
			if rng.IntN(1000) < 476 {
				entry.CmdHash = groupCmdHash[:]
			}
			// EdgeHash 25.1%: nearly unique per entry.
			if rng.IntN(1000) < 251 {
				h := sha256.Sum256(fmt.Appendf(nil, "edge-%d-%d", i, g))
				entry.EdgeHash = h[:]
			}
			// Action 35.7%: entries in the same group share the action.
			if rng.IntN(1000) < 357 {
				entry.Action = &pb.Digest{
					Hash:      fmt.Sprintf("%x", groupActionHash),
					SizeBytes: rng.Int64N(1024 * 1024),
				}
			}

			if rng.IntN(1000) < 5 {
				entry.IsExecutable = true
			}
			if rng.IntN(1000) < 119 {
				entry.Local = true
			}
			if rng.IntN(1000) < 2 {
				entry.Target = fmt.Sprintf("../target_%d", i%50)
			}

			state.Entries = append(state.Entries, entry)
			i++
		}
	}

	// Sort entries by name, matching real data where entries are ordered
	// alphabetically. This is critical for compression: adjacent entries
	// share long path prefixes, giving LZ77 much better matches.
	sort.Slice(state.Entries, func(i, j int) bool {
		return state.Entries[i].Name < state.Entries[j].Name
	})

	return state
}

func BenchmarkCompression(b *testing.B) {
	st := createLargeBenchmarkState(b, 375_000)
	data, err := proto.Marshal(st)
	if err != nil {
		b.Fatal(err)
	}
	b.Logf("uncompressed state size: %d bytes (%.1f MB, %d entries)", len(data), float64(len(data))/(1024*1024), len(st.Entries))

	levels := []int{1}
	maxThreads := runtime.GOMAXPROCS(0)
	var threadCounts []int
	for n := 1; n <= maxThreads; n *= 2 {
		threadCounts = append(threadCounts, n)
	}
	if threadCounts[len(threadCounts)-1] != maxThreads {
		threadCounts = append(threadCounts, maxThreads)
	}

	type compressionCase struct {
		name string
		opts hashfs.Option
	}
	var cases []compressionCase
	for _, level := range levels {
		for _, threads := range threadCounts {
			cases = append(cases, compressionCase{
				name: fmt.Sprintf("zstd/level=%d/threads=%d", level, threads),
				opts: hashfs.Option{
					CompressLevel:   level,
					CompressThreads: threads,
					UseMmap:         true,
				},
			})
		}
	}

	ctx := b.Context()

	b.Run("save", func(b *testing.B) {
		for _, tc := range cases {
			b.Run(tc.name, func(b *testing.B) {
				benchDir := b.TempDir()
				opts := tc.opts
				opts.StateFile = filepath.Join(benchDir, ".siso_fs_state")
				b.ReportAllocs()
				for b.Loop() {
					if err := hashfs.Save(ctx, st, opts); err != nil {
						b.Fatal(err)
					}
				}
				fi, err := os.Stat(opts.StateFile)
				if err != nil {
					b.Fatal(err)
				}
				b.ReportMetric(float64(fi.Size())/(1024*1024), "compressed-MB")
				b.ReportMetric(float64(len(data))/float64(fi.Size()), "ratio")
			})
		}
	})

	b.Run("load", func(b *testing.B) {
		for _, tc := range cases {
			b.Run(tc.name, func(b *testing.B) {
				benchDir := b.TempDir()
				opts := tc.opts
				opts.StateFile = filepath.Join(benchDir, ".siso_fs_state")
				if err := hashfs.Save(ctx, st, opts); err != nil {
					b.Fatal(err)
				}
				b.ReportAllocs()
				for b.Loop() {
					loaded, err := hashfs.Load(ctx, opts)
					if err != nil {
						b.Fatal(err)
					}
					if len(loaded.Entries) != len(st.Entries) {
						b.Fatalf("mismatch entries got=%d want=%d", len(loaded.Entries), len(st.Entries))
					}
				}
			})
		}
	})
}

// BenchmarkSetStateLoad loads a large, Chromium-like fs state into a fresh
// HashFS, as build startup does.
func BenchmarkSetStateLoad(b *testing.B) {
	state := createLargeBenchmarkState(b, 400000)
	ctx := b.Context()
	b.ReportAllocs()
	var keep *hashfs.HashFS
	for b.Loop() {
		hfs, err := hashfs.New(ctx, hashfs.Option{})
		if err != nil {
			b.Fatal(err)
		}
		if err := hfs.SetState(ctx, state); err != nil {
			b.Fatal(err)
		}
		if err := hfs.WaitReady(ctx); err != nil {
			b.Fatal(err)
		}
		keep = hfs
	}
	runtime.KeepAlive(keep)
}

// BenchmarkSetStateLoadBFS measures SetState on entries in breadth-first order,
// matching the order HashFS.State writes to .siso_fs_state.
func BenchmarkSetStateLoadBFS(b *testing.B) {
	state := createLargeBenchmarkState(b, 400000)
	sort.Slice(state.Entries, func(i, j int) bool {
		a, b := state.Entries[i].Name, state.Entries[j].Name
		da, db := strings.Count(a, "/"), strings.Count(b, "/")
		if da != db {
			return da < db
		}
		return a < b
	})
	ctx := b.Context()
	b.ReportAllocs()
	var keep *hashfs.HashFS
	for b.Loop() {
		hfs, err := hashfs.New(ctx, hashfs.Option{})
		if err != nil {
			b.Fatal(err)
		}
		if err := hfs.SetState(ctx, state); err != nil {
			b.Fatal(err)
		}
		if err := hfs.WaitReady(ctx); err != nil {
			b.Fatal(err)
		}
		keep = hfs
	}
	runtime.KeepAlive(keep)
}

func TestState_PreviouslyGeneratedFiles_OwnedDirMembers(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	makeDir := func(rel string) int64 {
		t.Helper()
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(full, 0755); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Lstat(full)
		if err != nil {
			t.Fatal(err)
		}
		return fi.ModTime().UnixNano()
	}
	makeFile := func(rel, content string) (int64, *pb.Digest) {
		t.Helper()
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Lstat(full)
		if err != nil {
			t.Fatal(err)
		}
		d := blob.FromBytes(digest.SHA256, rel, []byte(content)).Digest()
		return fi.ModTime().UnixNano(), &pb.Digest{Hash: d.Hash, SizeBytes: d.SizeBytes}
	}

	// Create files before statting dirs so dir mtimes match disk.
	baseMtime, baseDg := makeFile("pkg/base.txt", "base")
	deepMtime, deepDg := makeFile("pkg/sub/deep.txt", "deep")
	extraMtime, extraDg := makeFile("pkg/extra.txt", "extra")
	foreignMemberMtime, foreignMemberDg := makeFile("pkg/foreign_dir/x.txt", "x")
	standaloneMtime, standaloneDg := makeFile("other.o", "obj")
	pkgMtime := makeDir("pkg")
	subMtime := makeDir("pkg/sub")
	foreignDirMtime := makeDir("pkg/foreign_dir")

	h1 := []byte("cmd-pkg")
	h2 := []byte("cmd-extra")
	h3 := []byte("cmd-foreign-dir")
	h4 := []byte("cmd-other")

	nameOf := func(rel string) string {
		return filepath.ToSlash(filepath.Join(dir, rel))
	}
	st := &pb.State{
		Entries: []*pb.Entry{
			{Id: &pb.FileID{ModTime: pkgMtime}, Name: nameOf("pkg"), CmdHash: h1},
			{Id: &pb.FileID{ModTime: baseMtime}, Name: nameOf("pkg/base.txt"), Digest: baseDg, CmdHash: h1},
			{Id: &pb.FileID{ModTime: subMtime}, Name: nameOf("pkg/sub"), CmdHash: h1},
			{Id: &pb.FileID{ModTime: deepMtime}, Name: nameOf("pkg/sub/deep.txt"), Digest: deepDg, CmdHash: h1},
			{Id: &pb.FileID{ModTime: extraMtime}, Name: nameOf("pkg/extra.txt"), Digest: extraDg, CmdHash: h2},
			{Id: &pb.FileID{ModTime: foreignDirMtime}, Name: nameOf("pkg/foreign_dir"), CmdHash: h3},
			{Id: &pb.FileID{ModTime: foreignMemberMtime}, Name: nameOf("pkg/foreign_dir/x.txt"), Digest: foreignMemberDg, CmdHash: h3},
			{Id: &pb.FileID{ModTime: standaloneMtime}, Name: nameOf("other.o"), Digest: standaloneDg, CmdHash: h4},
		},
	}

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := hfs.Close(ctx); err != nil {
			t.Errorf("Close=%v", err)
		}
	}()
	if err := hfs.SetState(ctx, st); err != nil {
		t.Fatal(err)
	}

	got := hfs.PreviouslyGeneratedFiles()
	slices.Sort(got)
	want := []path.Path{
		path.Path(nameOf("other.o")),
		path.Path(nameOf("pkg")),
		path.Path(nameOf("pkg/extra.txt")),
		path.Path(nameOf("pkg/foreign_dir")),
	}
	slices.Sort(want)
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("PreviouslyGeneratedFiles() mismatch (-want +got):\n%s", diff)
	}
}
