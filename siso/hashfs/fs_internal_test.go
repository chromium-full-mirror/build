// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/hashfs/osfs"
	pb "go.chromium.org/build/siso/hashfs/proto"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

// TestStatMtimeDeferDigestGate: StatMtime skips the digest queue only in
// non-defer mode (where reload repairs missing digests). In -fs_defer_digest
// mode it must queue the digest, or the digestless input lands in
// missing_digests, keeps IsClean false, and disables fast-nop.
func TestStatMtimeDeferDigestGate(t *testing.T) {
	ctx := t.Context()
	check := func(t *testing.T, deferDigest, wantDigest bool) {
		dir := t.TempDir()
		hfs, err := New(ctx, Option{DeferDigest: deferDigest})
		if err != nil {
			t.Fatal(err)
		}
		fname := filepath.Join(dir, "gen.h")
		const body = "header contents"
		if err := os.WriteFile(fname, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
		past := time.Now().Add(-2 * time.Second)
		if err := os.Chtimes(fname, past, past); err != nil {
			t.Fatal(err)
		}
		if _, err := hfs.StatMtime(ctx, dir, "gen.h"); err != nil {
			t.Fatal(err)
		}
		// hashfs keys its directory tree by forward-slash paths (filepath.ToSlash),
		// so the lookup key must match on Windows where filepath.Join yields backslashes.
		e, _, _, ok := hfs.directory.lookup(ctx, path.Path(filepath.ToSlash(fname)))
		if !ok {
			t.Fatal("entry missing after StatMtime")
		}
		want := blob.FromBytes(digest.SHA256, fname, []byte(body)).Digest()
		if !wantDigest {
			// Close drains pending digests in non-defer mode, so a still-zero
			// digest after it proves StatMtime skipped the queue (not "not yet").
			if err := hfs.Close(ctx); err != nil {
				t.Fatal(err)
			}
			if got := e.digest(); !got.IsZero() {
				t.Fatalf("non-defer StatMtime queued a digest %v; want digestless", got)
			}
			return
		}
		deadline := time.Now().Add(2 * time.Second)
		for e.digest() != want {
			if time.Now().After(deadline) {
				t.Fatalf("defer StatMtime left the input digestless; got %v want %v", e.digest(), want)
			}
			runtime.Gosched()
		}
	}
	t.Run("non-defer-skips", func(t *testing.T) { check(t, false, false) })
	t.Run("defer-queues", func(t *testing.T) { check(t, true, true) })
}

// TestReadFileStaleSizeDigest: when an entry's size is stale (the file grew),
// ReadFull fills the stale-size buffer and returns without checking EOF, so the
// inline digest covers only the prefix and suppresses the full-file digest.
// e.d must not be set from a partial read.
func TestReadFileStaleSizeDigest(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatal(err)
	}
	fname := filepath.Join(dir, "gen.h")
	const prefix = "old small content"
	const grown = prefix + " plus appended bytes the stale entry never saw"
	if err := os.WriteFile(fname, []byte(prefix), 0644); err != nil {
		t.Fatal(err)
	}
	// Avoid init's waitUntilModTime sleeping on a just-written file.
	past := time.Now().Add(-2 * time.Second)
	if err := os.Chtimes(fname, past, past); err != nil {
		t.Fatal(err)
	}
	// A digestless entry capturing the old (small) size.
	e := newLocalEntry()
	e.init(ctx, fname, hfs.getExecutables(), hfs.OS)
	if _, _, err := hfs.directory.store(ctx, path.Path(fname), e); err != nil {
		t.Fatal(err)
	}
	// File grows on disk without a hashfs update.
	if err := os.WriteFile(fname, []byte(grown), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := hfs.ReadFile(ctx, dir, "gen.h"); err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	e2, _, _, ok := hfs.directory.lookup(ctx, path.Path(fname))
	if !ok {
		t.Fatal("entry vanished after ReadFile")
	}
	// ReadFile must never persist the stale-size prefix digest (it would
	// suppress lazyCompute and leave a wrong digest). Valid: zero (deferred)
	// or the full-file digest; the prefix digest is the bug.
	got := e2.digest()
	prefixDigest := blob.FromBytes(digest.SHA256, fname, []byte(prefix)).Digest()
	fullDigest := blob.FromBytes(digest.SHA256, fname, []byte(grown)).Digest()
	if !got.IsZero() && got != fullDigest {
		t.Fatalf("ReadFile stored digest %v; want zero (deferred) or full %v, not the stale prefix %v", got, fullDigest, prefixDigest)
	}
}

func TestDirectoryLookup_Symlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink on windows")
		return
	}
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	setupFile := func(fname string) {
		t.Helper()
		fname = filepath.Join(dir, fname)
		err := os.MkdirAll(filepath.Dir(fname), 0755)
		if err != nil {
			t.Fatal(err)
		}
		err = os.WriteFile(fname, nil, 0644)
		if err != nil {
			t.Fatal(err)
		}
	}
	setupSymlink := func(fname, target string) {
		t.Helper()
		fname = filepath.Join(dir, fname)
		err := os.MkdirAll(filepath.Dir(fname), 0755)
		if err != nil {
			t.Fatal(err)
		}
		err = os.Symlink(target, fname)
		if err != nil {
			t.Fatal(err)
		}
	}

	fileName := "build/mac_files/xcode_binaries/Contents/Developer/Platforms/MacOSX.platform/Developer/SDKs/MacOSX.sdk/somefile"
	setupFile(fileName)
	symlinkName := filepath.Join(filepath.Dir(filepath.Dir(fileName)), "MacOSX13.3.sdk")
	setupSymlink(symlinkName, "MacOSX.sdk")

	d := &directory{isRoot: true}
	osfs := osfs.New(ctx, "fs", osfs.Option{})

	fname := filepath.Join(dir, symlinkName)
	_, _, _, ok := d.lookup(ctx, path.New(fname))
	if ok {
		t.Fatalf("d.lookup(ctx, %q): %t; want false", fname, ok)
	}
	e := newLocalEntry()
	e.init(ctx, fname, nil, osfs)
	_, _, err = d.store(ctx, path.New(fname), e)
	if err != nil {
		t.Fatalf("d.store(ctx, %q) %v; want nil err", fname, err)
	}

	fname = filepath.Join(dir, fileName)
	_, _, _, ok = d.lookup(ctx, path.New(fname))
	if ok {
		t.Fatalf("d.lookup(ctx, %q): %t; want false", fname, ok)
	}
	e = newLocalEntry()
	e.init(ctx, fname, nil, osfs)
	_, _, err = d.store(ctx, path.New(fname), e)
	if err != nil {
		t.Fatalf("d.store(ctx, %q) %v; want nil err", fname, err)
	}

	t.Log(fname)
	_, _, _, ok = d.lookup(ctx, path.New(fname))
	if !ok {
		t.Fatalf("d.lookup(ctx, %q) %t; want true", fname, ok)
	}
	fname = filepath.Dir(fname)
	t.Log(fname)
	_, _, _, ok = d.lookup(ctx, path.New(fname))
	if !ok {
		t.Fatalf("d.lookup(ctx, %q) %t; want true", fname, ok)
	}

	fname = filepath.Join(dir, symlinkName)
	t.Log(fname)
	_, _, _, ok = d.lookup(ctx, path.New(fname))
	if !ok {
		t.Fatalf("d.lookup(ctx, %q) %t; want true", fname, ok)
	}
	fname = filepath.Join(fname, "somefile")
	t.Log(fname)
	_, _, _, ok = d.lookup(ctx, path.New(fname))
	if !ok {
		t.Fatalf("d.lookup(ctx, %q) %t; want true", fname, ok)
	}
}

// TestExpandFlushDirs_DedupesNestedDirs verifies expandFlushDirs does not emit a
// path twice for overlapping directory artifacts (a directory and a nested one
// inside it); a duplicate makes the Flush loop block on a drained e.lready channel.
func TestExpandFlushDirs_DedupesNestedDirs(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(root, "d", "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "d", "top.txt"), []byte("T"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "d", "sub", "a.txt"), []byte("A"), 0644); err != nil {
		t.Fatal(err)
	}
	// Populate the in-memory hashfs tree so d and d/sub are directories.
	if _, err := hfs.ReadDir(ctx, root, "d"); err != nil {
		t.Fatal(err)
	}
	if _, err := hfs.ReadDir(ctx, root, "d/sub"); err != nil {
		t.Fatal(err)
	}

	got := hfs.expandFlushDirs(ctx, root, []string{"d/", "d/sub/"})
	counts := make(map[string]int)
	for _, p := range got {
		counts[p]++
	}
	for p, n := range counts {
		if n > 1 {
			t.Errorf("expandFlushDirs emitted %q %d times; want 1 (result=%v)", p, n, got)
		}
	}
	if counts["d/sub/a.txt"] == 0 {
		t.Errorf("expandFlushDirs dropped d/sub/a.txt: %v", got)
	}
}

func TestClearStaleFileForDirOutput(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	// "d" is a directory, "f" a regular file; stat them to populate hashfs.
	if err := os.MkdirAll(filepath.Join(root, "d", "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "d", "x"), []byte("X"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "f"), []byte("F"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := hfs.Stat(ctx, root, "d"); err != nil {
		t.Fatal(err)
	}
	if _, err := hfs.Stat(ctx, root, "f"); err != nil {
		t.Fatal(err)
	}

	exists := func(name string) bool {
		_, err := os.Stat(filepath.Join(root, name))
		return err == nil
	}

	// A directory recorded under a directory-output target is left alone: it
	// may be a legitimate directory output, not a kind flip.
	if err := hfs.ClearStaleFileForDirOutput(ctx, root, "d"); err != nil {
		t.Fatalf("ClearStaleFileForDirOutput(d): %v", err)
	}
	if !exists("d") {
		t.Errorf("directory wrongly removed for a directory-output target")
	}

	// Missing entry: no-op, no error.
	if err := hfs.ClearStaleFileForDirOutput(ctx, root, "nonexistent"); err != nil {
		t.Errorf("ClearStaleFileForDirOutput(nonexistent): %v; want nil", err)
	}

	// A file recorded under a directory-output target is a genuine
	// file->directory flip: the stale file must be removed.
	if err := hfs.ClearStaleFileForDirOutput(ctx, root, "f"); err != nil {
		t.Fatalf("ClearStaleFileForDirOutput(f): %v", err)
	}
	if exists("f") {
		t.Errorf("stale file not removed when target flipped to a directory output")
	}

	// A stale file present on disk but with no in-memory hashfs entry
	// (state reset/version bump, or a file produced outside siso) must
	// still be cleared by consulting disk; otherwise ensureActionOutputDirs'
	// MkdirAll fails ENOTDIR.
	if err := os.WriteFile(filepath.Join(root, "g"), []byte("G"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := hfs.ClearStaleFileForDirOutput(ctx, root, "g"); err != nil {
		t.Fatalf("ClearStaleFileForDirOutput(g, foreign on-disk file): %v", err)
	}
	if exists("g") {
		t.Errorf("stale on-disk file with no hashfs entry not removed; MkdirAll would fail ENOTDIR")
	}
}

// TestDirectoryLookupSymlink_DrivePath pins symlink resolution through a
// drive-absolute path: "C:" must stay the first path element (no "/"
// sentinel), or the Windows resolve-path join is malformed.
func TestDirectoryLookupSymlink_DrivePath(t *testing.T) {
	ctx := t.Context()
	d := &directory{isRoot: true}

	file := newLocalEntry()
	file.mode = 0644
	if _, _, err := d.store(ctx, path.Path("C:/a/b/f"), file); err != nil {
		t.Fatalf("store file: %v", err)
	}
	link := newLocalEntry()
	link.mode = 0644 | fs.ModeSymlink
	link.target = "b"
	if _, _, err := d.store(ctx, path.Path("C:/a/link"), link); err != nil {
		t.Fatalf("store link: %v", err)
	}
	got, _, _, ok := d.lookup(ctx, path.Path("C:/a/link/f"))
	if !ok {
		t.Fatalf("lookup(C:/a/link/f) failed; want resolution through the symlink")
	}
	if got != file {
		t.Fatalf("lookup(C:/a/link/f) = %v, want the stored file entry", got)
	}
}

func TestExpandDirInputs_EmptyDir(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(root, "empty"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "full"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "full", "a.txt"), []byte("A"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := hfs.ReadDir(ctx, root, "empty"); err != nil {
		t.Fatal(err)
	}
	if _, err := hfs.ReadDir(ctx, root, "full"); err != nil {
		t.Fatal(err)
	}

	got, err := hfs.expandDirInputs(ctx, root, []path.Path{"empty/", "full/"})
	if err != nil {
		t.Fatalf("expandDirInputs: %v", err)
	}
	has := func(p string) bool {
		return slices.Contains(got, path.Path(p))
	}
	// An empty directory input must not vanish: keep the bare dir so the
	// (empty) directory is still represented in the input tree.
	if !has("empty") {
		t.Errorf("expandDirInputs dropped empty directory input: got %v; want it to contain %q", got, "empty")
	}
	// A non-empty directory input still expands to its files.
	if !has("full/a.txt") {
		t.Errorf("expandDirInputs did not expand non-empty dir: got %v", got)
	}
}

// TestEscapingSymlinkNameKeyForm locks the key form for the names computed
// in buildMerkletreeEntries and resolveEscapingSymlink. Both sites join the
// OS-native workspace root with a workspace-relative Path and use the result
// as an hfs.directory key, which is always forward-slash: the join must
// normalize (path.JoinRoot), not concatenate with the OS separator, or on
// Windows the key keeps backslashes and silently stops matching the
// directory. The escape sites must also produce the same key form as every
// other makeFullpath call site so stores and lookups agree.
func TestEscapingSymlinkNameKeyForm(t *testing.T) {
	root := filepath.Join(t.TempDir(), "ws") // OS-native: backslashes on Windows.
	for _, fname := range []path.Path{
		"out/gen/foo.h",
		"a/b/c",
		"./out/foo", // leading dot segment
		"out//dup",  // duplicate slash, as untrusted include directives produce
	} {
		name := path.JoinRoot(root, fname) // the form the escape sites use.
		if strings.ContainsRune(string(name), '\\') {
			t.Errorf("JoinRoot(%q, %q) = %q contains a backslash; violates the Path forward-slash invariant", root, fname, name)
		}
		if got := makeFullpath(root, fname); got != name {
			t.Errorf("makeFullpath(%q, %q) = %q; JoinRoot = %q; want equal", root, fname, got, name)
		}
	}
}

// TestStat_SingleflightJoinsInReaddir verifies that when Stat joins an
// in-flight statNewEntry started by updateDir (inReaddir=true), stat() marks
// the resulting entry referenced and queues its digest computation.
func TestStat_SingleflightJoinsInReaddir(t *testing.T) {
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fname := filepath.Join(dir, "used.h")
	want := writePastFile(t, fname, "header content")

	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatal(err)
	}

	fullname := makeFullpath(dir, "used.h")
	entered := make(chan struct{})
	release := make(chan struct{})
	leaderDone := make(chan struct{})
	go func() {
		defer close(leaderDone)
		_, _, _ = hfs.singleflight.Do(string(fullname), func() (any, error) {
			close(entered)
			<-release
			return hfs.statNewEntry(ctx, dir, "used.h", fullname, statOpts{inReaddir: true})
		})
	}()
	<-entered

	statErr := make(chan error, 1)
	go func() {
		_, err := hfs.Stat(ctx, dir, "used.h")
		statErr <- err
	}()
	time.Sleep(10 * time.Millisecond)
	close(release)

	if err := <-statErr; err != nil {
		t.Fatalf("Stat(used.h): %v", err)
	}
	<-leaderDone

	if err := hfs.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	e, _, _, ok := hfs.directory.lookup(ctx, fullname)
	if !ok {
		t.Fatal("entry missing for used.h")
	}
	if e.isUnreferenced() {
		t.Errorf("e.isUnreferenced() = true after Stat joined singleflight; want false")
	}
	if got := e.digest(); got != want {
		t.Errorf("e.digest() = %v; want %v", got, want)
	}
}

// TestStatHit_DirLockFreeDuringUpdateDir verifies that statHit on a directory
// (e.src == nil) does not acquire e.mu when skipping mtime refresh, so it
// never blocks behind a concurrent updateDir holding the directory's e.mu.
func TestStatHit_DirLockFreeDuringUpdateDir(t *testing.T) {
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}

	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)

	if _, err := hfs.ReadDir(ctx, dir, "."); err != nil {
		t.Fatalf("ReadDir(.): %v", err)
	}
	e, _, _, ok := hfs.directory.lookup(ctx, makeFullpath(dir, "sub"))
	if !ok {
		t.Fatal("entry missing for sub")
	}

	// Simulate updateDir holding e.mu.Lock() on the directory entry.
	e.mu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := hfs.StatIfExists(ctx, dir, "sub")
		done <- err
	}()

	select {
	case err := <-done:
		e.mu.Unlock()
		if err != nil {
			t.Fatalf("StatIfExists(sub): %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		e.mu.Unlock()
		t.Fatal("StatIfExists(sub) blocked on directory e.mu")
	}
}

type blockingSource struct {
	data    []byte
	entered chan struct{}
	release chan struct{}
	opens   atomic.Int32
}

func (s *blockingSource) Open(ctx context.Context) (io.ReadCloser, error) {
	s.opens.Add(1)
	if s.entered != nil {
		select {
		case <-s.entered:
		default:
			close(s.entered)
		}
	}
	if s.release != nil {
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return io.NopCloser(bytes.NewReader(s.data)), nil
}

func (s *blockingSource) String() string { return "blockingSource" }

// TestResolveUpdateEntry_LocalDoesNotReuseRemoteAndUpdatesMode verifies that
// Update(IsLocal=true, Entry!=nil) over an unflushed remote entry with the same
// digest replaces it with a local-ready entry instead of leaving lready unclosed,
// and updates e.mode when reusing a local osfs.FileSource entry.
func TestResolveUpdateEntry_LocalDoesNotReuseRemoteAndUpdatesMode(t *testing.T) {
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)

	content := []byte("same content")
	d := blob.FromBytes(digest.SHA256, "out/a.txt", content).Digest()
	remoteSrc := &blockingSource{data: content}
	now := time.Now().Truncate(time.Second)

	// Record an unflushed remote entry.
	err = hfs.Update(ctx, dir, []UpdateEntry{{
		Name: "out/a.txt",
		Entry: &merkletree.Entry{
			Name: "out/a.txt",
			Data: blob.NewData(remoteSrc, d),
		},
		Mode:        0644,
		ModTime:     now,
		UpdatedTime: now,
		CmdHash:     []byte("cmd1"),
		IsChanged:   true,
		IsLocal:     false,
	}})
	if err != nil {
		t.Fatalf("remote Update: %v", err)
	}

	// Overwrite with IsLocal=true and identical metadata (same cmdhash, mode,
	// digest) to ensure shouldKeep replaces the unflushed remote entry rather
	// than keeping it.
	err = hfs.Update(ctx, dir, []UpdateEntry{{
		Name: "out/a.txt",
		Entry: &merkletree.Entry{
			Name: "out/a.txt",
			Data: blob.FromBytes(digest.SHA256, "out/a.txt", content),
		},
		Mode:        0644,
		ModTime:     now,
		UpdatedTime: now,
		CmdHash:     []byte("cmd1"),
		IsChanged:   false,
		IsLocal:     true,
	}})
	if err != nil {
		t.Fatalf("local Update over remote (same metadata): %v", err)
	}

	e, _, _, ok := hfs.dirLookup(ctx, dir, "out/a.txt")
	if !ok {
		t.Fatal("entry missing for out/a.txt")
	}
	if !e.isLocalReady() {
		t.Error("e.isLocalReady()=false; want true")
	}
	if err := hfs.Flush(ctx, dir, []path.Path{"out/a.txt"}); err != nil {
		t.Fatalf("Flush after local Update: %v", err)
	}
	if opens := remoteSrc.opens.Load(); opens != 0 {
		t.Errorf("remoteSrc.opens=%d; want 0 (unflushed remote entry was wrongly reused)", opens)
	}

	// Also verify updating an existing local osfs.FileSource entry preserves
	// osfs.FileSource and updates mode on a new entry without mutating prev.
	localRel := path.Path("out/b.txt")
	localAbs := filepath.Join(dir, "out", "b.txt")
	if err := os.MkdirAll(filepath.Dir(localAbs), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localAbs, content, 0644); err != nil {
		t.Fatal(err)
	}
	ments, err := hfs.Entries(ctx, dir, []path.Path{localRel})
	if err != nil || len(ments) != 1 {
		t.Fatalf("Entries(%s)=%v, %v", localRel, ments, err)
	}
	prevB, _, _, ok := hfs.dirLookup(ctx, dir, localRel)
	if !ok {
		t.Fatal("pre-update entry missing for out/b.txt")
	}
	ments[0].IsExecutable = true
	err = hfs.Update(ctx, dir, []UpdateEntry{{
		Name:        localRel,
		Entry:       &ments[0],
		Mode:        0755,
		ModTime:     now,
		UpdatedTime: now,
		CmdHash:     []byte("cmd3"),
		IsChanged:   false,
		IsLocal:     true,
	}})
	if err != nil {
		t.Fatalf("local Update over local: %v", err)
	}
	eb, _, _, ok := hfs.dirLookup(ctx, dir, localRel)
	if !ok {
		t.Fatal("entry missing for out/b.txt")
	}
	if eb == prevB {
		t.Error("eb == prevB; want new entry instead of mutating prev in place")
	}
	if prevB.mode&0111 != 0 {
		t.Errorf("prevB.mode=%s was mutated in place", prevB.mode)
	}
	if !eb.isSourceFile(hfs.OS, filepath.ToSlash(localAbs)) {
		t.Errorf("eb.src=%T; want osfs.FileSource for %s", eb.src, localAbs)
	}
	if eb.mode&0111 == 0 {
		t.Errorf("eb.mode=%s; want executable bit set", eb.mode)
	}
}

// TestRetrieveUpdateEntries_InFlightFlushNotLocal verifies that an in-flight
// Flush (which drained the cap-1 lready token) is not reported as IsLocal=true
// by RetrieveUpdateEntries until Flush completes.
func TestRetrieveUpdateEntries_InFlightFlushNotLocal(t *testing.T) {
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)

	content := []byte("remote bytes")
	d := blob.FromBytes(digest.SHA256, "out/r.txt", content).Digest()
	src := &blockingSource{
		data:    content,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	now := time.Now().Truncate(time.Second)

	err = hfs.Update(ctx, dir, []UpdateEntry{{
		Name: "out/r.txt",
		Entry: &merkletree.Entry{
			Name: "out/r.txt",
			Data: blob.NewData(src, d),
		},
		Mode:        0644,
		ModTime:     now,
		UpdatedTime: now,
		CmdHash:     []byte("cmd"),
		IsChanged:   true,
		IsLocal:     false,
	}})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}

	flushErr := make(chan error, 1)
	go func() {
		flushErr <- hfs.Flush(ctx, dir, []path.Path{"out/r.txt"})
	}()

	select {
	case <-src.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Flush to start")
	}

	// Flush has drained e.lready, so len(e.lready)==0 while still in flight.
	ents := hfs.RetrieveUpdateEntries(ctx, dir, []path.Path{"out/r.txt"})
	close(src.release)
	if err := <-flushErr; err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if len(ents) != 1 {
		t.Fatalf("RetrieveUpdateEntries=%d; want 1", len(ents))
	}
	if ents[0].IsLocal {
		t.Error("RetrieveUpdateEntries during in-flight Flush: IsLocal=true; want false")
	}

	ents = hfs.RetrieveUpdateEntries(ctx, dir, []path.Path{"out/r.txt"})
	if len(ents) != 1 || !ents[0].IsLocal {
		t.Errorf("RetrieveUpdateEntries after Flush: got %+v; want IsLocal=true", ents)
	}
}

// TestIsLocalReady_ConcurrentWithFlush verifies that concurrent isLocalReady
// checks against e.lready do not lose the flush token or race with Flush.
func TestIsLocalReady_ConcurrentWithFlush(t *testing.T) {
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)

	content := []byte("concurrent bytes")
	d := blob.FromBytes(digest.SHA256, "out/c.txt", content).Digest()
	src := &blockingSource{data: content}
	now := time.Now().Truncate(time.Second)

	err = hfs.Update(ctx, dir, []UpdateEntry{{
		Name: "out/c.txt",
		Entry: &merkletree.Entry{
			Name: "out/c.txt",
			Data: blob.NewData(src, d),
		},
		Mode:        0644,
		ModTime:     now,
		UpdatedTime: now,
		CmdHash:     []byte("cmd"),
		IsChanged:   true,
		IsLocal:     false,
	}})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}

	e, _, _, ok := hfs.dirLookup(ctx, dir, "out/c.txt")
	if !ok {
		t.Fatal("entry missing for out/c.txt")
	}
	if e.isLocalReady() {
		t.Fatal("isLocalReady before Flush = true; want false")
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			seenReady := false
			for {
				ready := e.isLocalReady()
				if seenReady && !ready {
					t.Error("isLocalReady reverted from true to false")
					return
				}
				if ready {
					seenReady = true
				}
				select {
				case <-stop:
					return
				default:
				}
			}
		})
	}

	if err := hfs.Flush(ctx, dir, []path.Path{"out/c.txt"}); err != nil {
		close(stop)
		wg.Wait()
		t.Fatalf("Flush: %v", err)
	}
	close(stop)
	wg.Wait()

	if !e.isLocalReady() {
		t.Error("isLocalReady after Flush = false; want true")
	}
	if opens := src.opens.Load(); opens != 1 {
		t.Errorf("src.opens=%d; want 1", opens)
	}
}

func mustNoErrInternal(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newInternalTestHashFS(t *testing.T) (string, *HashFS) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	mustNoErrInternal(t, err)
	return dir, newInternalHashFSWithOpt(t, Option{}, true)
}

func newInternalHashFSWithOpt(t *testing.T, opt Option, waitReady bool) *HashFS {
	t.Helper()
	ctx := t.Context()
	hfs, err := New(ctx, opt)
	mustNoErrInternal(t, err)
	t.Cleanup(func() {
		if err := hfs.Close(context.WithoutCancel(ctx)); err != nil {
			t.Errorf("hfs.Close: %v", err)
		}
	})
	if waitReady {
		mustNoErrInternal(t, hfs.WaitReady(ctx))
	}
	return hfs
}

func TestResolveUpdateEntry_ReinitOnCachedError(t *testing.T) {
	for _, tc := range []struct {
		name       string
		newCmdHash []byte
	}{
		{name: "same_cmdhash", newCmdHash: []byte("cmd1")},
		{name: "new_cmdhash", newCmdHash: []byte("cmd2")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir, hfs := newInternalTestHashFS(t)

			fname := filepath.Join(dir, "out.txt")
			const want = "recreated"
			mustNoErrInternal(t, os.WriteFile(fname, []byte(want), 0o644))
			fi, err := os.Lstat(fname)
			mustNoErrInternal(t, err)
			_, err = hfs.Stat(ctx, dir, "out.txt")
			mustNoErrInternal(t, err)
			mustNoErrInternal(t, hfs.Update(ctx, dir, []UpdateEntry{{
				Name: "out.txt", Mode: 0o644, ModTime: fi.ModTime(), UpdatedTime: fi.ModTime(),
				CmdHash: []byte("cmd1"), IsLocal: true, IsChanged: true,
			}}))
			e, _, _, ok := hfs.dirLookup(ctx, dir, "out.txt")
			if !ok {
				t.Fatal("entry missing for out.txt")
			}
			// Simulate a lazyCompute error while mtime and mode still match disk.
			e.mu.Lock()
			e.err = fs.ErrNotExist
			e.mu.Unlock()

			mustNoErrInternal(t, hfs.Update(ctx, dir, []UpdateEntry{{
				Name: "out.txt", Mode: 0o644, ModTime: fi.ModTime(), UpdatedTime: fi.ModTime(),
				CmdHash: tc.newCmdHash, IsLocal: true, IsChanged: true,
			}}))
			if _, err := hfs.Stat(ctx, dir, "out.txt"); err != nil {
				t.Fatalf("Stat(out.txt) after Update = %v; want nil", err)
			}
			got, err := hfs.ReadFile(ctx, dir, "out.txt")
			if err != nil {
				t.Fatalf("ReadFile(out.txt) = %v; want nil", err)
			}
			if string(got) != want {
				t.Errorf("ReadFile(out.txt) = %q; want %q", got, want)
			}
		})
	}
}

func TestResolveUpdateEntry_EqualMtimeReinitNonDisk(t *testing.T) {
	t1 := time.Now().Add(-10 * time.Second).Truncate(time.Second)

	for _, tc := range []struct {
		name        string
		rel         path.Path
		skipWindows bool
		setup       func(t *testing.T, ctx context.Context, dir, abs string, hfs *HashFS) (fs.FileMode, time.Time, func())
		wantTarget  string
	}{
		{
			name: "unflushed_remote",
			rel:  "out/r.txt",
			setup: func(t *testing.T, ctx context.Context, dir, abs string, hfs *HashFS) (fs.FileMode, time.Time, func()) {
				remoteSrc := &blockingSource{data: []byte("remote")}
				mustNoErrInternal(t, hfs.Update(ctx, dir, []UpdateEntry{{
					Name: "out/r.txt", Entry: &merkletree.Entry{Name: "out/r.txt", Data: blob.NewData(remoteSrc, digest.SHA256.FromBytes([]byte("remote")))},
					Mode: 0o644, ModTime: t1, UpdatedTime: t1, CmdHash: []byte("c1"), IsChanged: true,
				}}))
				mustNoErrInternal(t, os.MkdirAll(filepath.Dir(abs), 0o755))
				mustNoErrInternal(t, os.WriteFile(abs, []byte("local-disk"), 0o644))
				mustNoErrInternal(t, os.Chtimes(abs, t1, t1))
				return 0o644, t1, func() {
					if opens := remoteSrc.opens.Load(); opens != 0 {
						t.Errorf("remoteSrc.opens = %d; want 0", opens)
					}
				}
			},
		},
		{
			name: "unflushed_writefile",
			rel:  "out/w.txt",
			setup: func(t *testing.T, ctx context.Context, dir, abs string, hfs *HashFS) (fs.FileMode, time.Time, func()) {
				mustNoErrInternal(t, hfs.WriteFile(ctx, dir, "out/w.txt", []byte("buffered"), false, t1, []byte("c1"), nil))
				mustNoErrInternal(t, os.MkdirAll(filepath.Dir(abs), 0o755))
				mustNoErrInternal(t, os.WriteFile(abs, []byte("local-disk"), 0o644))
				mustNoErrInternal(t, os.Chtimes(abs, t1, t1))
				return 0o644, t1, nil
			},
		},
		{
			name:        "unflushed_symlink",
			rel:         "out/s",
			skipWindows: true,
			setup: func(t *testing.T, ctx context.Context, dir, abs string, hfs *HashFS) (fs.FileMode, time.Time, func()) {
				mustNoErrInternal(t, os.MkdirAll(filepath.Dir(abs), 0o755))
				mustNoErrInternal(t, os.Symlink("disk-target", abs))
				fi, err := os.Lstat(abs)
				mustNoErrInternal(t, err)
				mustNoErrInternal(t, hfs.Symlink(ctx, dir, "stale-target", "out/s", fi.ModTime(), []byte("c1"), nil))
				return 0o644 | fs.ModeSymlink, fi.ModTime(), nil
			},
			wantTarget: "disk-target",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skipWindows && runtime.GOOS == "windows" {
				t.Skip("no symlink test on windows")
			}
			ctx := t.Context()
			dir, hfs := newInternalTestHashFS(t)
			abs := filepath.Join(dir, string(tc.rel))
			mode, mtime, verify := tc.setup(t, ctx, dir, abs, hfs)
			mustNoErrInternal(t, hfs.Update(ctx, dir, []UpdateEntry{{
				Name: tc.rel, Mode: mode, ModTime: mtime, UpdatedTime: mtime,
				CmdHash: []byte("c2"), IsChanged: true, IsLocal: true,
			}}))
			if tc.wantTarget != "" {
				got, err := hfs.Stat(ctx, dir, tc.rel)
				mustNoErrInternal(t, err)
				if got.Target() != tc.wantTarget {
					t.Errorf("Stat(%q).Target() = %q; want %q", tc.rel, got.Target(), tc.wantTarget)
				}
			} else {
				got, err := hfs.ReadFile(ctx, dir, tc.rel)
				mustNoErrInternal(t, err)
				if string(got) != "local-disk" {
					t.Errorf("ReadFile(%q) = %q; want %q", tc.rel, got, "local-disk")
				}
			}
			if verify != nil {
				verify()
			}
		})
	}
}

func TestShouldKeep_ClonesBeforeInheritingMetadata(t *testing.T) {
	ctx := t.Context()
	ee := &entry{
		mode: 0o644, size: 3, cmdhash: []byte("deleted-cmd"),
		edgehash: []byte("deleted-edge"), action: digest.Digest{Hash: "deleted-act", SizeBytes: 1},
	}
	ee.initLocalReady(true)
	e := &entry{mode: 0o644, size: 5, buf: []byte("hello")}
	e.initLocalReady(false)

	result, keep := shouldKeep(ctx, "out/f", ee, e, storeOpts{})
	if keep || result == e {
		t.Fatalf("shouldKeep returned keep=%v samePtr=%v, want false, false", keep, result == e)
	}
	if len(e.cmdhash) != 0 || len(e.edgehash) != 0 || !e.action.IsZero() {
		t.Errorf("caller entry mutated: cmdhash=%q edgehash=%q action=%v", e.cmdhash, e.edgehash, e.action)
	}
	if string(result.cmdhash) != "deleted-cmd" || string(result.edgehash) != "deleted-edge" || result.action != ee.action {
		t.Errorf("cloned entry did not inherit metadata: cmdhash=%q edgehash=%q action=%v", result.cmdhash, result.edgehash, result.action)
	}
}

func TestShouldKeep_UnchangedCloneAndRemoveOverError(t *testing.T) {
	ctx := t.Context()
	base := &entry{mode: 0o644, size: 3, cmdhash: []byte("c1"), local: true}
	base.initLocalReady(true)
	same := &entry{mode: 0o644, size: 3, cmdhash: []byte("c1"), local: true, isChanged: true}
	same.initLocalReady(true)
	cloned, keep := shouldKeep(ctx, "out/f", base, same, storeOpts{})
	if keep || !isUnchangedClone(base, cloned) {
		t.Fatalf("expected unchanged clone; keep=%v isUnchangedClone=%v", keep, isUnchangedClone(base, cloned))
	}
	rm := &entry{err: fs.ErrNotExist}
	rm.initLocalReady(false)
	if isUnchangedClone(base, rm) {
		t.Error("isUnchangedClone(base, rm) = true; want false")
	}
	changed := base.clone()
	changed.cmdhash = []byte("c2")
	if isUnchangedClone(base, changed) {
		t.Error("isUnchangedClone(base, changed) = true; want false")
	}
	restricted := base.clone()
	restricted.mode = 0o700
	widened := restricted.clone()
	widened.mode |= 0o111
	if isExecUpgrade(restricted, widened) {
		t.Error("isExecUpgrade(0700, 0711) = true; want false")
	}

	permErr := &entry{err: fs.ErrPermission}
	permErr.initLocalReady(true)
	res, keep := shouldKeep(ctx, "out/p", permErr, rm, storeOpts{})
	if keep || !errors.Is(res.getErr(), fs.ErrNotExist) || res.isLocalReady() {
		t.Errorf("Remove over ErrPermission: keep=%v err=%v localReady=%v; want false, ErrNotExist, false", keep, res.getErr(), res.isLocalReady())
	}
	notExist := &entry{err: fs.ErrNotExist}
	notExist.initLocalReady(true)
	res, keep = shouldKeep(ctx, "out/n", notExist, rm, storeOpts{})
	if keep || !isUnchangedClone(notExist, res) {
		t.Errorf("Remove over ErrNotExist: keep=%v isUnchangedClone=%v; want false, true", keep, isUnchangedClone(notExist, res))
	}
}

func TestShouldKeep_UnchangedClonesNoLostUpdate(t *testing.T) {
	ctx := t.Context()
	root := &directory{isRoot: true}
	t1 := time.Unix(1700000000, 0)
	t2 := time.Unix(1700000010, 0)
	d := digest.SHA256.FromBytes([]byte("abc"))

	orig := &entry{mode: 0o644, size: 3, d: d, mtime: t1, updatedTime: t1, cmdhash: []byte("cmd"), local: true}
	orig.initLocalReady(true)
	storedOrig, _, err := root.store(ctx, "/out/f", orig)
	mustNoErrInternal(t, err)

	// Simulate SetExecutables snapshotting orig before an unchanged store runs.
	staleExec := storedOrig.clone()
	staleExec.mode |= 0o111

	// Store an unchanged entry with newer mtime/updatedTime/isChanged.
	next := &entry{mode: 0o644, size: 3, d: d, mtime: t2, updatedTime: t2, cmdhash: []byte("cmd"), local: true, isChanged: true}
	next.initLocalReady(true)
	storedNext, _, err := root.store(ctx, "/out/f", next)
	mustNoErrInternal(t, err)
	if storedNext == storedOrig {
		t.Fatalf("unchanged store reused orig entry pointer instead of cloning")
	}
	if !storedOrig.getMtime().Equal(t1) || !storedOrig.getUpdatedTime().Equal(t1) || storedOrig.isChanged {
		t.Errorf("orig entry mutated in place: mtime=%v updated=%v isChanged=%v", storedOrig.getMtime(), storedOrig.getUpdatedTime(), storedOrig.isChanged)
	}
	if !storedNext.getMtime().Equal(t2) || !storedNext.getUpdatedTime().Equal(t2) || !storedNext.isChanged {
		t.Errorf("new entry metadata: mtime=%v updated=%v isChanged=%v", storedNext.getMtime(), storedNext.getUpdatedTime(), storedNext.isChanged)
	}

	// The stale SetExecutables CAS against storedOrig must fail instead of overwriting storedNext.
	_, _, dir, ok := root.lookup(ctx, "/out/f")
	if !ok || dir == nil {
		t.Fatal("lookup /out/f failed")
	}
	if dir.swapChild("f", storedOrig, staleExec) {
		t.Fatal("stale swapChild against orig succeeded; want false so updated timestamps are not lost")
	}
}

func TestShouldKeep_NonProbeFileUpdatePublishesNewPointer(t *testing.T) {
	ctx := t.Context()
	dir, hfs := newInternalTestHashFS(t)

	rel := path.Path("out/f.o")
	abs := filepath.Join(dir, string(rel))
	mustNoErrInternal(t, os.MkdirAll(filepath.Dir(abs), 0o755))
	mustNoErrInternal(t, os.WriteFile(abs, []byte("same-bytes"), 0o644))
	t1 := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	t2 := t1.Add(2 * time.Second)
	mustNoErrInternal(t, os.Chtimes(abs, t1, t1))
	ents1 := hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, []path.Path{rel})
	if len(ents1) != 1 {
		t.Fatalf("RetrieveUpdateEntriesFromLocal(1) = %v, want 1", ents1)
	}
	ents1[0].ModTime, ents1[0].UpdatedTime = t1, t1
	ents1[0].CmdHash, ents1[0].IsChanged = []byte("cmd"), true
	mustNoErrInternal(t, hfs.Update(ctx, dir, ents1))

	full := makeFullpath(dir, rel)
	prevEnt, _, parentDir, ok := hfs.directory.lookup(ctx, full)
	if !ok || prevEnt == nil || parentDir == nil {
		t.Fatalf("lookup(%q) = (%v, %v, %t), want cached entry", full, prevEnt, parentDir, ok)
	}
	mustNoErrInternal(t, hfs.Update(ctx, dir, []UpdateEntry{{
		Name: rel, Mode: 0o644, ModTime: t2, UpdatedTime: t2,
		CmdHash: []byte("cmd"), IsChanged: true, IsLocal: true,
	}}))

	curEnt, _, _, ok := hfs.directory.lookup(ctx, full)
	if !ok || curEnt == nil || curEnt == prevEnt {
		t.Fatalf("after Update(2): got (%p, %t), want distinct entry from %p", curEnt, ok, prevEnt)
	}
	if parentDir.deleteChildIf(string(full.Base()), prevEnt) {
		t.Fatal("deleteChildIf with stale pre-update pointer deleted the newly updated entry")
	}
	if got, _, _, ok := hfs.directory.lookup(ctx, full); !ok || got != curEnt {
		t.Fatalf("lookup(%q) after stale deleteChildIf = (%p, %t), want (%p, true)", full, got, ok, curEnt)
	}
}

func TestStoreProbeConcurrentUpdateAndForgetNoStoreRace(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rival func(ctx context.Context, hfs *HashFS, dir string, rel path.Path, mtime time.Time) error
	}{
		{
			name: "update",
			rival: func(ctx context.Context, hfs *HashFS, dir string, rel path.Path, mtime time.Time) error {
				return hfs.Update(ctx, dir, []UpdateEntry{{
					Name: rel, Mode: 0o644, ModTime: mtime, UpdatedTime: mtime,
					CmdHash: []byte("cmd"), IsLocal: true, IsChanged: true,
				}})
			},
		},
		{
			name: "forget",
			rival: func(ctx context.Context, hfs *HashFS, dir string, rel path.Path, _ time.Time) error {
				hfs.Forget(ctx, dir, []path.Path{rel})
				return nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir, hfs := newInternalTestHashFS(t)

			rel := path.New("out/f.txt")
			full := filepath.Join(dir, "out/f.txt")
			mustNoErrInternal(t, os.MkdirAll(filepath.Dir(full), 0o755))
			mustNoErrInternal(t, os.WriteFile(full, []byte("hello"), 0o644))
			fi, err := os.Lstat(full)
			mustNoErrInternal(t, err)
			fullPath := makeFullpath(dir, rel)

			for range 200 {
				hfs.Forget(ctx, dir, []path.Path{rel})
				neg := newLocalEntry()
				neg.err = fs.ErrNotExist
				_, _, err := hfs.directory.storeProbe(ctx, fullPath, neg)
				mustNoErrInternal(t, err)

				pos := newLocalEntry()
				pos.init(ctx, string(fullPath), hfs.getExecutables(), hfs.OS)

				start := make(chan struct{})
				var wg sync.WaitGroup
				var probeErr, rivalErr error
				wg.Go(func() {
					<-start
					_, _, probeErr = hfs.directory.storeProbe(ctx, fullPath, pos)
				})
				wg.Go(func() {
					<-start
					rivalErr = tc.rival(ctx, hfs, dir, rel, fi.ModTime())
				})
				close(start)
				wg.Wait()
				mustNoErrInternal(t, probeErr)
				mustNoErrInternal(t, rivalErr)
			}
		})
	}
}

func TestResolveUpdateEntry_FreshDirAndTypeTransition(t *testing.T) {
	t.Run("fresh_dir_no_symlink_aliasing", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("no symlink test on windows")
		}
		now := time.Now().Add(-10 * time.Second).Truncate(time.Second)

		for _, tc := range []struct {
			name        string
			replaceFile bool
		}{
			{name: "empty_slot"},
			{name: "cached_non_dir", replaceFile: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx := t.Context()
				dir, hfs := newInternalTestHashFS(t)
				realSub := filepath.Join(dir, "out/real/sub")
				link := filepath.Join(dir, "out/link")
				linkSub := filepath.Join(link, "sub")
				mustNoErrInternal(t, os.MkdirAll(realSub, 0o755))
				mustNoErrInternal(t, os.Symlink("real", link))
				_, err := hfs.Stat(ctx, dir, "out/link/sub")
				mustNoErrInternal(t, err)
				realEnt, _, _, ok := hfs.directory.lookup(ctx, makeFullpath(dir, "out/real/sub"))
				if !ok || realEnt.getDir() == nil {
					t.Fatal("lookup(out/real/sub) failed")
				}
				linkSubFull := makeFullpath(dir, "out/link/sub")
				cloned, resolved, _, published, err := hfs.resolveUpdateEntry(ctx, dir, linkSubFull, UpdateEntry{
					Name: "out/link/sub", Mode: 0o755 | fs.ModeDir, ModTime: now, UpdatedTime: now, CmdHash: []byte("cmd"), IsLocal: true,
				}, true)
				if err != nil || cloned == nil || !published {
					t.Fatalf("resolveUpdateEntry = (%v, resolved=%q, published=%t, err=%v); want published=true", cloned, resolved, published, err)
				}
				if want := makeFullpath(dir, "out/real/sub"); resolved != want {
					t.Fatalf("resolved = %q; want %q", resolved, want)
				}

				mustNoErrInternal(t, os.Remove(link))
				hfs.ForgetOutputs(ctx, dir, []path.Path{"out/link"})
				if tc.replaceFile {
					mustNoErrInternal(t, os.MkdirAll(link, 0o755))
					mustNoErrInternal(t, os.WriteFile(linkSub, []byte("file"), 0o644))
					_, err := hfs.Stat(ctx, dir, "out/link/sub")
					mustNoErrInternal(t, err)
				} else {
					mustNoErrInternal(t, os.MkdirAll(linkSub, 0o755))
				}
				hfs.postStoreEntry(ctx, linkSubFull, resolved, cloned)
				linkEnt, _, _, ok := hfs.directory.lookup(ctx, linkSubFull)
				if tc.replaceFile {
					if !ok || linkEnt.getDir() != nil {
						t.Fatalf("lookup(out/link/sub) after postStoreEntry = (ok=%t, dir=%t); want non-dir file", ok, ok && linkEnt.getDir() != nil)
					}
				} else if ok && linkEnt.getDir() == realEnt.getDir() {
					t.Fatalf("out/link/sub and out/real/sub aliased to the same *directory %p", realEnt.getDir())
				}
			})
		}
	})

	t.Run("equal_mtime_type_transition", func(t *testing.T) {
		t1 := time.Now().Add(-10 * time.Second).Truncate(time.Second)
		for _, tc := range []struct {
			name        string
			rel         path.Path
			skipWindows bool
			setupCached func(t *testing.T, ctx context.Context, hfs *HashFS, dir, abs string)
		}{
			{
				name: "dir_to_file",
				rel:  "out/d",
				setupCached: func(t *testing.T, ctx context.Context, hfs *HashFS, dir, abs string) {
					mustNoErrInternal(t, os.MkdirAll(abs, 0o755))
					mustNoErrInternal(t, os.Chtimes(abs, t1, t1))
					_, err := hfs.Stat(ctx, dir, "out/d")
					mustNoErrInternal(t, err)
				},
			},
			{
				name:        "symlink_to_file",
				rel:         "out/p",
				skipWindows: true,
				setupCached: func(t *testing.T, ctx context.Context, hfs *HashFS, dir, abs string) {
					mustNoErrInternal(t, os.MkdirAll(filepath.Dir(abs), 0o755))
					mustNoErrInternal(t, os.Symlink("target", abs))
					mustNoErrInternal(t, hfs.Update(ctx, dir, []UpdateEntry{{
						Name: "out/p", Entry: &merkletree.Entry{Name: "out/p", Target: "target"},
						Mode: 0o644 | fs.ModeSymlink, ModTime: t1, UpdatedTime: t1,
						CmdHash: []byte("cmd-link"), IsChanged: true, IsLocal: true,
					}}))
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.skipWindows && runtime.GOOS == "windows" {
					t.Skip("no symlink test on windows")
				}
				ctx := t.Context()
				dir, hfs := newInternalTestHashFS(t)
				abs := filepath.Join(dir, string(tc.rel))
				tc.setupCached(t, ctx, hfs, dir, abs)

				mustNoErrInternal(t, os.Remove(abs))
				mustNoErrInternal(t, os.WriteFile(abs, []byte("regular"), 0o644))
				mustNoErrInternal(t, os.Chtimes(abs, t1, t1))
				mustNoErrInternal(t, hfs.Update(ctx, dir, []UpdateEntry{{
					Name: tc.rel, Mode: 0o644, ModTime: t1, UpdatedTime: t1,
					CmdHash: []byte("cmd-reg"), IsChanged: true, IsLocal: true,
				}}))
				ent, _, _, ok := hfs.directory.lookup(ctx, makeFullpath(dir, tc.rel))
				if !ok || ent == nil {
					t.Fatalf("lookup(%q) = (%v, %t); want cached entry", tc.rel, ent, ok)
				}
				if ent.isDirectory() || ent.isSymlink() || !ent.mode.IsRegular() {
					t.Errorf("%q after equal-mtime Update: isDir=%t isSymlink=%t mode=%v; want regular", tc.rel, ent.isDirectory(), ent.isSymlink(), ent.mode)
				}
			})
		}
	})
}

func TestSetExecutablesSyncWithSetState(t *testing.T) {
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	mustNoErrInternal(t, err)
	stateFile := filepath.Join(dir, ".siso_fs_state")
	rel := path.New("bin/tool.sh")
	mustNoErrInternal(t, os.MkdirAll(filepath.Join(dir, "bin"), 0o755))
	mustNoErrInternal(t, os.WriteFile(filepath.Join(dir, string(rel)), []byte("#!/bin/sh\n"), 0o644))
	hfs1, err := New(ctx, Option{StateFile: stateFile})
	mustNoErrInternal(t, err)
	mustNoErrInternal(t, hfs1.WaitReady(ctx))
	_, err = hfs1.Entries(ctx, dir, []path.Path{rel})
	mustNoErrInternal(t, err)
	mustNoErrInternal(t, hfs1.Close(ctx))

	// Calling SetExecutables after SetState finishes, with no WaitReady call,
	// must still apply executable bits immediately.
	hfs2 := newInternalHashFSWithOpt(t, Option{StateFile: stateFile}, false)
	hfs2.setStateMu.Lock()
	sl := hfs2.stateLoad
	hfs2.setStateMu.Unlock()
	if sl != nil {
		<-sl.done
	}
	hfs2.SetExecutables(ctx, map[path.Path]bool{path.JoinRoot(dir, rel): true})
	fi, err := hfs2.Stat(ctx, dir, rel)
	mustNoErrInternal(t, err)
	if fi.Mode()&0o111 != 0o111 {
		t.Errorf("Stat(%q).Mode() = %v; want executable", rel, fi.Mode())
	}
}

func TestCanRetryDirRace(t *testing.T) {
	act1 := digest.Digest{Hash: "a1", SizeBytes: 1}
	act2 := digest.Digest{Hash: "a2", SizeBytes: 2}
	dirEnt := func(cmd, edge string, act digest.Digest) *entry {
		return &entry{mode: fs.ModeDir | 0o755, cmdhash: []byte(cmd), edgehash: []byte(edge), action: act, directory: &directory{}}
	}
	for _, tc := range []struct {
		name string
		cur  *entry
		in   *entry
		want bool
	}{
		{name: "unowned_cur", cur: dirEnt("", "", digest.Digest{}), in: dirEnt("c1", "e1", act1), want: true},
		{name: "unowned_incoming", cur: dirEnt("c1", "e1", act1), in: dirEnt("", "", digest.Digest{}), want: true},
		{name: "same_owner", cur: dirEnt("c1", "e1", act1), in: dirEnt("c1", "e1", act1), want: true},
		{name: "diff_cmdhash", cur: dirEnt("c1", "e1", act1), in: dirEnt("c2", "e1", act1), want: false},
		{name: "diff_edgehash", cur: dirEnt("c1", "e1", act1), in: dirEnt("c1", "e2", act1), want: false},
		{name: "diff_action", cur: dirEnt("c1", "e1", act1), in: dirEnt("c1", "e1", act2), want: false},
		{name: "cur_not_dir", cur: &entry{mode: 0o644}, in: dirEnt("c1", "", digest.Digest{}), want: false},
		{name: "in_not_dir", cur: dirEnt("", "", digest.Digest{}), in: &entry{mode: 0o644}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := canRetryDirRace(tc.cur, tc.in); got != tc.want {
				t.Errorf("canRetryDirRace = %t; want %t", got, tc.want)
			}
		})
	}
}

func TestWaitReady_PreservesStateLoadError(t *testing.T) {
	ctx := t.Context()
	_, hfs := newInternalTestHashFS(t)
	wantErr := errors.New("state load boom")
	sl := &stateLoad{done: make(chan struct{}), err: wantErr}
	close(sl.done)
	hfs.setStateMu.Lock()
	hfs.stateLoad = sl
	hfs.setStateMu.Unlock()

	for i := range 2 {
		if err := hfs.WaitReady(ctx); !errors.Is(err, wantErr) {
			t.Fatalf("WaitReady call %d = %v; want %v", i+1, err, wantErr)
		}
	}
}

func TestApplyExecutables_CanceledCtxStillComputesDigest(t *testing.T) {
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	mustNoErrInternal(t, err)
	hfs, err := New(ctx, Option{})
	mustNoErrInternal(t, err)
	mustNoErrInternal(t, hfs.WaitReady(ctx))
	body := []byte("#!/bin/sh\necho hi\n")
	mustNoErrInternal(t, os.MkdirAll(filepath.Join(dir, "bin"), 0o755))
	mustNoErrInternal(t, os.WriteFile(filepath.Join(dir, "bin/run.sh"), body, 0o644))
	_, err = hfs.StatMtime(ctx, dir, "bin/run.sh")
	mustNoErrInternal(t, err)
	full := path.JoinRoot(dir, "bin/run.sh")

	e, _, _, ok := hfs.dirLookup(ctx, dir, "bin/run.sh")
	if !ok {
		t.Fatal("missing bin/run.sh")
	}
	if !e.digest().IsZero() {
		t.Fatalf("expected zero digest after StatMtime, got %v", e.digest())
	}

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	hfs.SetExecutables(cctx, map[path.Path]bool{full: true})
	ne, _, _, ok := hfs.dirLookup(ctx, dir, "bin/run.sh")
	mustNoErrInternal(t, hfs.Close(ctx))
	if !ok || ne == e {
		t.Fatalf("expected replaced entry for bin/run.sh")
	}
	if got, want := ne.digest(), digest.SHA256.FromBytes(body); got != want {
		t.Errorf("digest after canceled SetExecutables = %v; want %v", got, want)
	}
}

func TestMkdirUpdatesMtimeOnExistingLocalDir(t *testing.T) {
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	mustNoErrInternal(t, err)
	hfs, err := New(ctx, Option{})
	mustNoErrInternal(t, err)
	t.Cleanup(func() { mustNoErrInternal(t, hfs.Close(context.WithoutCancel(ctx))) })

	oldTime := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, tc := range []struct {
		name    string
		rel     path.Path
		mode    fs.FileMode
		cmdhash []byte
		mkdirCh []byte
	}{
		{name: "local_same_cmdhash", rel: "out/a", mode: 0o644 | fs.ModeDir, cmdhash: []byte("cmd1"), mkdirCh: []byte("cmd1")},
		{name: "local_no_cmdhash", rel: "out/b", mode: 0o644 | fs.ModeDir},
		{name: "local_custom_mode", rel: "out/c", mode: 0o755 | fs.ModeDir, cmdhash: []byte("cmd2"), mkdirCh: []byte("cmd2")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mustNoErrInternal(t, os.MkdirAll(filepath.Join(dir, string(tc.rel)), 0o755))
			mustNoErrInternal(t, hfs.Update(ctx, dir, []UpdateEntry{{
				Name:        tc.rel,
				Entry:       &merkletree.Entry{Name: tc.rel},
				Mode:        tc.mode,
				ModTime:     oldTime,
				UpdatedTime: oldTime,
				CmdHash:     tc.cmdhash,
				IsLocal:     true,
			}}))
			mustNoErrInternal(t, hfs.Mkdir(ctx, dir, tc.rel, tc.mkdirCh, nil))
			fi, err := hfs.StatIfExists(ctx, dir, tc.rel)
			mustNoErrInternal(t, err)
			if !fi.ModTime().After(oldTime) {
				t.Errorf("ModTime() = %v; want after %v", fi.ModTime(), oldTime)
			}
			if !fi.UpdatedTime().After(oldTime) {
				t.Errorf("UpdatedTime() = %v; want after %v", fi.UpdatedTime(), oldTime)
			}
			if !fi.IsChanged() {
				t.Errorf("IsChanged() = false; want true")
			}
			if fi.Mode() != tc.mode {
				t.Errorf("Mode() = %v; want %v", fi.Mode(), tc.mode)
			}
		})
	}
}

func TestMkdirJournalsStoredEntryMetadata(t *testing.T) {
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	mustNoErrInternal(t, err)
	stateFile := filepath.Join(dir, ".siso_fs_state")
	hfs := newInternalHashFSWithOpt(t, Option{StateFile: stateFile}, true)

	rel := path.Path("out/d")
	mustNoErrInternal(t, os.MkdirAll(filepath.Join(dir, string(rel)), 0o755))
	oldTime := time.Now().Add(-time.Hour).Truncate(time.Second)
	mustNoErrInternal(t, hfs.Update(ctx, dir, []UpdateEntry{{
		Name:        rel,
		Entry:       &merkletree.Entry{Name: rel},
		Mode:        0o755 | fs.ModeDir,
		ModTime:     oldTime,
		UpdatedTime: oldTime,
		CmdHash:     []byte("cmd1"),
		IsLocal:     true,
	}}))

	mustNoErrInternal(t, hfs.Mkdir(ctx, dir, rel, []byte("cmd1"), nil))
	mustNoErrInternal(t, hfs.journal.Close())

	st := &pb.State{}
	if !loadJournal(ctx, digest.SHA256, stateFile+".journal", st) {
		t.Fatal("loadJournal returned false; want true")
	}
	wantName := string(path.JoinRoot(dir, rel))
	var got *pb.Entry
	for _, ent := range st.Entries {
		if ent.Name == wantName {
			got = ent
		}
	}
	if got == nil {
		t.Fatalf("journal missing entry %q", wantName)
	}
	if !got.Local {
		t.Errorf("journal entry Local=false; want true")
	}
	if !got.IsExecutable {
		t.Errorf("journal entry IsExecutable=false; want true")
	}
}

func TestResolveUpdateEntry_UnchangedClonesNoLostUpdate(t *testing.T) {
	ctx := t.Context()
	dir, hfs := newInternalTestHashFS(t)

	rel := path.Path("out/tool.sh")
	abs := filepath.Join(dir, string(rel))
	mustNoErrInternal(t, os.MkdirAll(filepath.Dir(abs), 0o755))
	mustNoErrInternal(t, os.WriteFile(abs, []byte("#!/bin/sh\n"), 0o644))
	t1 := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	t2 := t1.Add(5 * time.Second)
	mustNoErrInternal(t, os.Chtimes(abs, t1, t1))

	ents := hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, []path.Path{rel})
	if len(ents) != 1 {
		t.Fatalf("RetrieveUpdateEntriesFromLocal = %v; want 1 entry", ents)
	}
	ents[0].UpdatedTime = t1
	ents[0].CmdHash = []byte("cmd")
	ents[0].IsChanged = true
	mustNoErrInternal(t, hfs.Update(ctx, dir, []UpdateEntry{ents[0]}))

	full := makeFullpath(dir, rel)
	cur, resolved, parentDir, ok := hfs.directory.lookup(ctx, full)
	if !ok || parentDir == nil {
		t.Fatal("lookup failed")
	}
	fi, err := hfs.Stat(ctx, dir, rel)
	mustNoErrInternal(t, err)

	stale := cur.clone()
	stale.mode |= 0o111
	stale.publishMetaState()

	same := ents[0]
	same.UpdatedTime = t2
	mustNoErrInternal(t, hfs.Update(ctx, dir, []UpdateEntry{same}))

	if !fi.UpdatedTime().Equal(t1) {
		t.Errorf("earlier FileInfo UpdatedTime = %v; want %v", fi.UpdatedTime(), t1)
	}
	if parentDir.swapChild(entryBaseName(resolved), cur, stale) {
		t.Fatal("stale swapChild succeeded after identical-metadata Update")
	}
	final, _, _, ok := hfs.directory.lookup(ctx, full)
	if !ok || !final.getUpdatedTime().Equal(t2) {
		t.Fatalf("final UpdatedTime = %v (ok=%t); want %v", final.getUpdatedTime(), ok, t2)
	}
}

func TestInvalidateStaleSymlinkAncestors_RelativeLeadingDotDot(t *testing.T) {
	ctx := t.Context()
	dir, hfs := newTestDirHashFS(t)
	must(t, os.Mkdir(filepath.Join(dir, "sub"), 0o755))
	must(t, os.Mkdir(filepath.Join(dir, "x"), 0o755))
	t.Chdir(filepath.Join(dir, "sub"))

	link := &entry{mode: 0o644 | fs.ModeSymlink, target: "../x"}
	link.initLocalReady(false)
	putCachedEntry(t, hfs.directory, "link", link)

	if res := hfs.invalidateStaleSymlinkAncestors(ctx, "", "link/f.txt", nil); !res.ok || res.resolved != "../x/f.txt" || len(res.dropped) != 0 {
		t.Fatalf("res = (%t, %q, %v), want (true, ../x/f.txt, [])", res.ok, res.resolved, res.dropped)
	}
}

func TestForgetAbsentFromLocal_BuildLabelsAndVerifiedDirs(t *testing.T) {
	t.Run("evicted_dir_clears_build_labels", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("no symlink test on windows")
		}
		ctx := t.Context()
		dir, err := filepath.EvalSymlinks(t.TempDir())
		mustNoErrInternal(t, err)
		hfs := newInternalHashFSWithOpt(t, Option{BuildLabel: "test-label"}, true)
		mustWriteFile(t, filepath.Join(dir, "out/sub/nested/a.o"), "a")
		mustWriteFile(t, filepath.Join(dir, "out/sub2/keep.o"), "k")
		must(t, os.MkdirAll(filepath.Join(dir, "out/real"), 0o755))
		mustStatOK(t, hfs, dir, "out/sub/nested/a.o")
		mustStatOK(t, hfs, dir, "out/sub2/keep.o")
		evictedKey := string(makeFullpath(dir, "out/sub/nested/a.o"))
		siblingKey := string(makeFullpath(dir, "out/sub2/keep.o"))
		locked := false
		hfs.WithBuildLabelTrackingLockDo(func() {
			locked = true
			hfs.fileBuildLabels[evictedKey] = 1
			hfs.fileBuildLabels[siblingKey] = 2
		})
		if !locked {
			t.Fatal("WithBuildLabelTrackingLockDo did not run")
		}
		must(t, os.RemoveAll(filepath.Join(dir, "out/sub")))
		must(t, os.Symlink("real", filepath.Join(dir, "out/sub")))
		hfs.ForgetAbsentFromLocal(ctx, dir, []path.Path{"out/sub/f"})
		hfs.WithBuildLabelTrackingLockDo(func() {
			if _, ok := hfs.fileBuildLabels[evictedKey]; ok {
				t.Errorf("fileBuildLabels still retains %q", evictedKey)
			}
			if _, ok := hfs.fileBuildLabels[siblingKey]; !ok {
				t.Errorf("fileBuildLabels lost %q", siblingKey)
			}
		})
	})

	t.Run("uncached_deletes_cache_verified_dirs", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestDirHashFS(t)
		must(t, os.MkdirAll(filepath.Join(dir, "out/tmp/a/b"), 0o755))
		fnames := make([]path.Path, 20)
		for i := range fnames {
			fnames[i] = path.Path("out/tmp/a/b/temp_" + string(rune('a'+i)))
		}
		before := hfs.OS.Stats().Ops
		hfs.ForgetAbsentFromLocal(ctx, dir, fnames)
		maxOps := int64(strings.Count(strings.Trim(filepath.ToSlash(dir), "/"), "/") + 1 + 4)
		if ops := hfs.OS.Stats().Ops - before; ops > maxOps {
			t.Errorf("OS ops = %d, want <= %d", ops, maxOps)
		}
	})
}

func TestCheckAncestor_AbsentDirProtectedAndReappeared(t *testing.T) {
	makeAbsentDir := func(t *testing.T, rel path.Path) (string, *HashFS, string, path.Path, *entry) {
		t.Helper()
		ctx := t.Context()
		dir, hfs := newTestDirHashFS(t)
		subAbs := filepath.Join(dir, string(rel))
		must(t, os.MkdirAll(subAbs, 0o755))
		mustStatOK(t, hfs, dir, rel)
		must(t, os.Remove(subAbs))
		hfs.Forget(ctx, dir, []path.Path{rel})
		subFull := makeFullpath(dir, rel)
		subEnt, _, _, ok := hfs.directory.lookup(ctx, subFull)
		if !ok || subEnt == nil || !subEnt.isAbsentDir() {
			t.Fatalf("expected absent dir for %q", subFull)
		}
		return dir, hfs, subAbs, subFull, subEnt
	}

	t.Run("absent_dir_with_pending_remove_protected", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("no symlink test on windows")
		}
		ctx := t.Context()
		dir, hfs, subAbs, subFull, subEnt := makeAbsentDir(t, "prot_sub")
		must(t, os.MkdirAll(filepath.Join(dir, "prot_real"), 0o755))
		pending := &entry{err: fs.ErrNotExist}
		pending.initLocalReady(false)
		subEnt.directory.loadOrStoreChild("pending", pending)
		must(t, os.Symlink("prot_real", subAbs))
		if res := hfs.invalidateStaleSymlinkAncestors(ctx, dir, makeFullpath(dir, "prot_sub/f"), nil); res.ok {
			t.Fatal("ok=true, want false")
		}
		if got, _, _, ok := hfs.directory.lookup(ctx, subFull); !ok || got != subEnt {
			t.Fatal("protected absent dir was evicted")
		}
	})

	for _, withLive := range []bool{false, true} {
		name := "reappeared_empty"
		if withLive {
			name = "reappeared_with_live_child"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			dir, hfs, subAbs, subFull, subEnt := makeAbsentDir(t, "reappear")
			if withLive {
				now := time.Now().Add(-10 * time.Second).Truncate(time.Second)
				mustUpdateRemoteFile(t, hfs, dir, "reappear/pending.o", "p", "cmd", now, digest.Digest{})
			}
			must(t, os.MkdirAll(subAbs, 0o755))
			res := hfs.invalidateStaleSymlinkAncestors(ctx, dir, makeFullpath(dir, "reappear/f"), nil)
			if !res.ok || subEnt.isAbsentOnDisk() || !slices.Equal(res.presentDirs, []string{string(subFull)}) || hfs.absent.dirs.Load() != 0 {
				t.Errorf("after reappear: ok=%t absent=%t presentDirs=%v absent.dirs=%d", res.ok, subEnt.isAbsentOnDisk(), res.presentDirs, hfs.absent.dirs.Load())
			}
		})
	}

	t.Run("stale_file_missing_dropped", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestDirHashFS(t)
		fileAbs := filepath.Join(dir, "stale_file")
		mustWriteFile(t, fileAbs, "x")
		mustStatOK(t, hfs, dir, "stale_file")
		must(t, os.Remove(fileAbs))
		fileFull := makeFullpath(dir, "stale_file")
		if res := hfs.invalidateStaleSymlinkAncestors(ctx, dir, makeFullpath(dir, "stale_file/child"), nil); !res.ok || !slices.Equal(res.dropped, []string{string(fileFull)}) {
			t.Fatalf("res = (%t, %v), want (true, [%s])", res.ok, res.dropped, fileFull)
		}
		if _, _, _, found := hfs.directory.lookup(ctx, fileFull); found {
			t.Error("stale regular file still cached")
		}
	})

	t.Run("absent_dir_ignores_stale_verifiedDirs_for_dotdot", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("no symlink test on windows")
		}
		ctx := t.Context()
		dir, hfs, _, subFull, _ := makeAbsentDir(t, "out/d")
		now := time.Now().Add(-10 * time.Second).Truncate(time.Second)
		mustUpdateRemoteFile(t, hfs, dir, "out/d/pending.o", "p", "cmd", now, digest.Digest{})
		must(t, os.MkdirAll(filepath.Join(dir, "out/x"), 0o755))
		must(t, os.Symlink("d/../x", filepath.Join(dir, "out/link")))
		mustStatOK(t, hfs, dir, "out/link")
		if res := hfs.invalidateStaleSymlinkAncestors(ctx, dir, makeFullpath(dir, "out/link/f"), map[string]struct{}{string(subFull): {}}); res.ok {
			t.Fatal("ok=true with stale verifiedDirs on absent dir, want false")
		}
	})
}

func TestEvictedDirectoryInvariants(t *testing.T) {
	ctx := t.Context()
	dir, hfs := newTestDirHashFS(t)

	// storeWith rejects detached parent, binds on retry, and replaces detached input dir.
	evicted := &directory{absent: &hfs.absent}
	evicted.detachAndClearAbsent()
	live := &directory{absent: &hfs.absent}
	fresh := &entry{mode: 0o755 | fs.ModeDir, directory: &directory{}}
	fresh.initLocalReady(true)
	if _, _, err := evicted.storeWith(ctx, "sub", fresh, storeOpts{}); !errors.Is(err, errDirEvicted) {
		t.Fatalf("evicted storeWith = %v, want errDirEvicted", err)
	}
	if got, _, err := live.storeWith(ctx, "sub", fresh, storeOpts{}); err != nil || got != fresh {
		t.Fatalf("retry storeWith = (%p, %v), want (%p, nil)", got, err, fresh)
	}
	staleDir := &directory{}
	staleDir.detachAndClearAbsent()
	staleEnt := &entry{mode: 0o755 | fs.ModeDir, directory: staleDir}
	staleEnt.initLocalReady(true)
	if stored, _, err := live.storeWith(ctx, "evicted_in", staleEnt, storeOpts{}); err != nil || stored.getDir() == nil || stored.getDir() == staleDir || stored.getDir().isDetached() {
		t.Errorf("storeWith(detached dir entry) = (%v, %v), want fresh live dir", stored, err)
	}

	// storeNextDir rejects detached parent even when returning a cached symlink target.
	symDir := &directory{absent: &hfs.absent}
	sym := &entry{mode: 0o644 | fs.ModeSymlink, target: "real"}
	sym.initLocalReady(true)
	symDir.loadOrStoreChild("link", sym)
	symDir.detachAndClearAbsent()
	if r := storeNextDir(ctx, symDir, pathElements{origFname: "/link/f", prefix: "/link"}, "link", false, true, storeOpts{}); !r.evicted || r.target != "" {
		t.Errorf("storeNextDir(detached symlink parent) = %+v, want evicted", r)
	}

	// deleteChild does not mutate a detached directory.
	detParent := &directory{absent: &hfs.absent}
	childEnt := &entry{mode: 0o644}
	childEnt.initLocalReady(true)
	detParent.loadOrStoreChild("keep", childEnt)
	detParent.detachAndClearAbsent()
	detParent.deleteChild("keep")
	if got, ok := detParent.child("keep"); !ok || got != childEnt {
		t.Errorf("deleteChild mutated detached directory: got (%v, %t)", got, ok)
	}

	// evictDirIfUnprotected rejects stale generation snapshots after concurrent recordPresent.
	dekkerParent := &directory{absent: &hfs.absent}
	dekkerSub := &directory{absent: &hfs.absent}
	dekkerEnt := &entry{mode: 0o755 | fs.ModeDir, directory: dekkerSub}
	dekkerEnt.initLocalReady(true)
	dekkerParent.loadOrStoreChild("d", dekkerEnt)
	hfs.absent.checkers.Add(1)
	gen := dekkerSub.presentGen.Load()
	dekkerSub.recordPresent()
	hfs.absent.checkers.Add(-1)
	if res := dekkerParent.evictDirIfUnprotected("d", dekkerEnt, gen); res != evictMismatch || dekkerSub.isDetached() {
		t.Errorf("evictDirIfUnprotected(stale gen) = (%v, detached=%t), want (evictMismatch, false)", res, dekkerSub.isDetached())
	}

	// Detached subtree cannot leak absent.dirs.
	must(t, os.MkdirAll(filepath.Join(dir, "out/parent/sub"), 0o755))
	mustStatOK(t, hfs, dir, "out/parent/sub")
	subEnt, _, _, ok := hfs.directory.lookup(ctx, makeFullpath(dir, "out/parent/sub"))
	if !ok || subEnt.getDir() == nil {
		t.Fatal("lookup(out/parent/sub) failed")
	}
	hfs.ForgetOutputs(ctx, dir, []path.Path{"out/parent"})
	if !subEnt.directory.isDetached() {
		t.Error("detached descendant isDetached = false")
	}
	if changed, ok := subEnt.directory.markAbsentIfGen(subEnt.directory.presentGen.Load()); changed || ok || hfs.absent.dirs.Load() != 0 {
		t.Errorf("markAbsentIfGen on detached = (%t, %t, absent=%d), want (false, false, 0)", changed, ok, hfs.absent.dirs.Load())
	}

	// detachIfGen keeps dirAbsentBit set until detachAndClearAbsent; evictDirIfUnprotected decrements absent.dirs once per absent dir.
	var absTracker absentTracker
	absDir := &directory{absent: &absTracker}
	if changed, ok := absDir.markAbsentIfGen(absDir.presentGen.Load()); !changed || !ok || absTracker.dirs.Load() != 1 {
		t.Fatalf("markAbsentIfGen = (%t, %t, dirs=%d), want (true, true, 1)", changed, ok, absTracker.dirs.Load())
	}
	if !absDir.detachIfGen(absDir.presentGen.Load()) {
		t.Fatal("detachIfGen = false, want true")
	}
	if !absDir.isDetached() || !absDir.isAbsentOnDisk() || absTracker.dirs.Load() != 1 {
		t.Errorf("after detachIfGen: detached=%t absent=%t dirs=%d, want (true, true, 1)", absDir.isDetached(), absDir.isAbsentOnDisk(), absTracker.dirs.Load())
	}
	absDir.detachAndClearAbsent()
	if !absDir.isDetached() || absDir.isAbsentOnDisk() || absTracker.dirs.Load() != 0 {
		t.Errorf("after detachAndClearAbsent: detached=%t absent=%t dirs=%d, want (true, false, 0)", absDir.isDetached(), absDir.isAbsentOnDisk(), absTracker.dirs.Load())
	}

	evictParent := &directory{absent: &absTracker}
	evictRoot := &directory{absent: &absTracker}
	evictChild := &directory{absent: &absTracker}
	evictChildEnt := &entry{mode: 0o755 | fs.ModeDir, directory: evictChild}
	evictChildEnt.initLocalReady(true)
	evictRoot.loadOrStoreChild("child", evictChildEnt)
	evictRootEnt := &entry{mode: 0o755 | fs.ModeDir, directory: evictRoot}
	evictRootEnt.initLocalReady(true)
	evictParent.loadOrStoreChild("root", evictRootEnt)
	evictRoot.markAbsentIfGen(evictRoot.presentGen.Load())
	evictChild.markAbsentIfGen(evictChild.presentGen.Load())
	if absTracker.dirs.Load() != 2 {
		t.Fatalf("absent.dirs before evict = %d, want 2", absTracker.dirs.Load())
	}
	if res := evictParent.evictDirIfUnprotected("root", evictRootEnt, evictRoot.presentGen.Load()); res != evictDone {
		t.Fatalf("evictDirIfUnprotected = %v, want evictDone", res)
	}
	if absTracker.dirs.Load() != 0 || evictRoot.isAbsentOnDisk() || evictChild.isAbsentOnDisk() || !evictRoot.isDetached() || !evictChild.isDetached() {
		t.Errorf("after evictDirIfUnprotected: dirs=%d root=(det=%t,abs=%t) child=(det=%t,abs=%t)",
			absTracker.dirs.Load(), evictRoot.isDetached(), evictRoot.isAbsentOnDisk(), evictChild.isDetached(), evictChild.isAbsentOnDisk())
	}
}

func TestErrDirEvictedCancellationDoesNotLeak(t *testing.T) {
	ctx := t.Context()
	dir, hfs := newTestDirHashFS(t)
	mustWriteFile(t, filepath.Join(dir, "out/d/f"), "data")

	// Detach the root directory so storeProbeEntry deterministically returns errDirEvicted.
	hfs.directory.detachAndClearAbsent()

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	full := makeFullpath(dir, "out/d/f")
	e := newLocalEntry()
	e.mode = 0o644
	if _, _, err := hfs.storeProbeEntry(cctx, hfs.directory, "", full, full, e); !errors.Is(err, errDirEvicted) {
		t.Fatalf("storeProbeEntry(detached) = %v, want errDirEvicted", err)
	}

	// Probe sites must return ctx.Err() instead of leaking errDirEvicted.
	if _, _, err := hfs.getOrCreateEntry(cctx, full); !errors.Is(err, context.Canceled) {
		t.Errorf("getOrCreateEntry(canceled) = %v, want context.Canceled", err)
	}
	if _, err := hfs.Stat(cctx, dir, "out/d/f"); !errors.Is(err, context.Canceled) {
		t.Errorf("Stat(canceled) = %v, want context.Canceled", err)
	}
	if ents, _, err := hfs.resolveInputEntries(cctx, dir, []path.Path{"out/d/f"}); !errors.Is(err, context.Canceled) || len(ents) != 0 {
		t.Errorf("resolveInputEntries(canceled) = (%d ents, %v), want (0, context.Canceled)", len(ents), err)
	}
	sym := newLocalEntry()
	sym.mode = 0o644 | fs.ModeSymlink
	sym.target = string(full)
	if _, ok, err := hfs.resolveEscapingSymlink(cctx, makeFullpath(dir, "out/link"), sym, merkletree.Entry{Name: "out/link"}); !errors.Is(err, context.Canceled) || ok {
		t.Errorf("resolveEscapingSymlink(canceled) = (%t, %v), want (false, context.Canceled)", ok, err)
	}
}

func TestStatNewEntry_EvictedDirReplacedBySymlinkDoesNotPoisonTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink test on windows")
	}
	ctx := t.Context()
	dir, hfs := newTestDirHashFS(t)
	must(t, os.MkdirAll(filepath.Join(dir, "out/d"), 0o755))
	mustWriteFile(t, filepath.Join(dir, "out/real/f"), "real-data")
	mustStatOK(t, hfs, dir, "out/d")

	full := makeFullpath(dir, "out/d/f")
	_, _, dDir, ok := hfs.dirLookup(ctx, "", full)
	if ok || dDir == nil {
		t.Fatalf("dirLookup(%q) = (ok=%t, dir=%v), want (false, non-nil)", full, ok, dDir)
	}
	stale := newLocalEntry()
	stale.init(ctx, string(full), nil, hfs.OS)
	if !errors.Is(stale.err, fs.ErrNotExist) {
		t.Fatalf("stale.err = %v, want ErrNotExist", stale.err)
	}
	must(t, os.Remove(filepath.Join(dir, "out/d")))
	must(t, os.Symlink("real", filepath.Join(dir, "out/d")))
	dEnt, _, parentDir, found := hfs.directory.lookup(ctx, makeFullpath(dir, "out/d"))
	if !found || parentDir == nil {
		t.Fatal("lookup(out/d) failed")
	}
	if res := parentDir.evictDirIfUnprotected("d", dEnt, dEnt.directory.presentGen.Load()); res != evictDone {
		t.Fatalf("evictDirIfUnprotected = %v, want evictDone", res)
	}
	if _, _, err := hfs.storeProbeEntry(ctx, dDir, "", full, full, stale); !errors.Is(err, errDirEvicted) {
		t.Fatalf("storeProbeEntry(evicted dir) = %v, want errDirEvicted", err)
	}
	for _, p := range []path.Path{"out/real/f", "out/d/f"} {
		if got, err := hfs.ReadFile(ctx, dir, p); err != nil || string(got) != "real-data" {
			t.Fatalf("ReadFile(%q) = (%q, %v), want real-data", p, got, err)
		}
	}
}

func TestResolveUpdateEntry_ConcurrentEvictionNoLivelock(t *testing.T) {
	ctx := t.Context()
	dir, hfs := newTestDirHashFS(t)
	dAbs := filepath.Join(dir, "out/d")
	now := time.Now().Add(-10 * time.Second).Truncate(time.Second)

	n := 200
	if testing.Short() {
		n = 30
	}
	for i := range n {
		must(t, os.MkdirAll(dAbs, 0o755))
		mustStatOK(t, hfs, dir, "out/d")
		start := make(chan struct{})
		var wg sync.WaitGroup
		var updateErr error
		wg.Go(func() {
			<-start
			updateErr = hfs.Update(ctx, dir, []UpdateEntry{{
				Name: "out/d", Mode: 0o755 | fs.ModeDir, ModTime: now, UpdatedTime: now,
				CmdHash: []byte("cmd-dir"), IsChanged: true, IsLocal: true,
			}})
		})
		wg.Go(func() {
			<-start
			hfs.ForgetOutputs(ctx, dir, []path.Path{"out/d"})
		})
		close(start)
		wg.Wait()
		if updateErr != nil {
			t.Fatalf("iter %d: Update(out/d) = %v", i, updateErr)
		}
		if err := hfs.WriteFile(ctx, dir, "out/d/f.txt", []byte("x"), false, now, []byte("cmd-f"), nil); err != nil {
			t.Fatalf("iter %d: WriteFile(out/d/f.txt) = %v", i, err)
		}
	}
}

func TestInMemorySourcePersist_ImmutableEntryAndClone(t *testing.T) {
	ctx := t.Context()
	dir, hfs := newInternalTestHashFS(t)
	rel := path.Path("out/libbase.a")
	full := makeFullpath(dir, rel)
	content := []byte("!<thin>\nobj/base/foo.o\n")
	cmdhash := []byte("ar-cmdhash")
	t1 := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	t2 := t1.Add(3 * time.Second)

	mustNoErrInternal(t, hfs.WriteFile(ctx, dir, rel, content, false, t1, cmdhash, nil))
	orig, _, _, ok := hfs.directory.lookup(ctx, full)
	if !ok || orig == nil {
		t.Fatalf("lookup(%q) failed", full)
	}
	if !orig.local || !orig.isMemOnly() {
		t.Fatalf("orig local=%t isMemOnly=%t; want true, true", orig.local, orig.isMemOnly())
	}
	ims, ok := orig.src.(inMemorySource)
	if !ok {
		t.Fatalf("orig.src = %T; want inMemorySource", orig.src)
	}

	// Re-write identical content with newer mtime so shouldKeep clones and swaps.
	mustNoErrInternal(t, hfs.WriteFile(ctx, dir, rel, content, false, t2, cmdhash, nil))
	cloned, _, _, ok := hfs.directory.lookup(ctx, full)
	if !ok || cloned == nil || cloned == orig {
		t.Fatalf("after unchanged WriteFile: cloned=%p orig=%p; want distinct entry", cloned, orig)
	}
	if cloned.lready != orig.lready || !cloned.local || !cloned.isMemOnly() {
		t.Fatalf("cloned lreadySame=%t local=%t isMemOnly=%t; want true, true, true", cloned.lready == orig.lready, cloned.local, cloned.isMemOnly())
	}

	// Persist using the pre-clone inMemorySource must swap in a new entry
	// without mutating orig or cloned in place.
	ims.Persist(ctx)

	cur, _, _, ok := hfs.directory.lookup(ctx, full)
	if !ok || cur == nil || cur == orig || cur == cloned {
		t.Fatalf("after Persist: cur=%p orig=%p cloned=%p; want distinct entry", cur, orig, cloned)
	}
	if !orig.local || !cloned.local {
		t.Errorf("pre-persist entries mutated in place: orig.local=%t cloned.local=%t; want true, true", orig.local, cloned.local)
	}
	if cur.local || cur.isMemOnly() {
		t.Errorf("cur local=%t isMemOnly=%t; want false, false", cur.local, cur.isMemOnly())
	}
	if _, stillWrapped := cur.src.(inMemorySource); stillWrapped {
		t.Errorf("cur.src = %T; want unwrapped blob.Data", cur.src)
	}
	if !cur.getMtime().Equal(t2) {
		t.Errorf("cur.mtime = %v; want %v", cur.getMtime(), t2)
	}
}

func TestIsPersistUpgrade(t *testing.T) {
	makeBase := func() *entry {
		e := &entry{
			mode:    0o644,
			size:    4,
			buf:     []byte("data"),
			src:     blob.FromBytes(digest.SHA256, "a", []byte("data")),
			cmdhash: []byte("cmd"),
			local:   true,
		}
		e.initLocalReady(false)
		return e
	}

	for _, tc := range []struct {
		name   string
		mutate func(prev *entry) *entry
		want   bool
	}{
		{
			name: "persist_only",
			mutate: func(prev *entry) *entry {
				cur := prev.clone()
				cur.local = false
				return cur
			},
			want: true,
		},
		{
			name: "exec_and_persist",
			mutate: func(prev *entry) *entry {
				cur := prev.clone()
				cur.mode |= 0o111
				cur.local = false
				return cur
			},
			want: true,
		},
		{
			name: "still_local",
			mutate: func(prev *entry) *entry {
				return prev.clone()
			},
			want: false,
		},
		{
			name: "different_lready",
			mutate: func(prev *entry) *entry {
				cur := prev.clone()
				cur.local = false
				cur.initLocalReady(false)
				return cur
			},
			want: false,
		},
		{
			name: "different_cmdhash",
			mutate: func(prev *entry) *entry {
				cur := prev.clone()
				cur.local = false
				cur.cmdhash = []byte("other")
				return cur
			},
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prev := makeBase()
			cur := tc.mutate(prev)
			if got := isPersistUpgrade(prev, cur); got != tc.want {
				t.Errorf("isPersistUpgrade(%s) = %t; want %t", tc.name, got, tc.want)
			}
		})
	}
}

func TestReadFilePooled(t *testing.T) {
	ctx := t.Context()
	dir, hfs := newTestDirHashFS(t)
	body := []byte("out.o: a.h b.h c.h\n")
	fname := filepath.Join(dir, "out.o.d")
	writePastFile(t, fname, string(body))

	got, release, err := hfs.ReadFilePooled(ctx, dir, "out.o.d")
	if err != nil {
		t.Fatalf("ReadFilePooled: %v", err)
	}
	if !bytes.Equal(got, body) {
		t.Errorf("ReadFilePooled = %q; want %q", got, body)
	}
	// Calling release twice must be idempotent and must not double-put the buffer.
	release()
	release()

	bodyA := []byte("alpha-content-00001")
	bodyB := []byte("beta--content-00002")
	writePastFile(t, filepath.Join(dir, "a.d"), string(bodyA))
	writePastFile(t, filepath.Join(dir, "b.d"), string(bodyB))
	gotA, relA, err := hfs.ReadFilePooled(ctx, dir, "a.d")
	if err != nil {
		t.Fatalf("ReadFilePooled(a.d): %v", err)
	}
	gotB, relB, err := hfs.ReadFilePooled(ctx, dir, "b.d")
	if err != nil {
		t.Fatalf("ReadFilePooled(b.d): %v", err)
	}
	if !bytes.Equal(gotA, bodyA) || !bytes.Equal(gotB, bodyB) {
		t.Errorf("concurrent pooled reads aliased: gotA=%q gotB=%q", gotA, gotB)
	}
	relA()
	relB()

	// Embedded-buffer entry (WriteFile) must not corrupt e.buf on release.
	memBody := []byte("in-memory depfile")
	if err := hfs.WriteFile(ctx, dir, "mem.d", memBody, false, time.Now(), nil, nil); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	gotMem, releaseMem, err := hfs.ReadFilePooled(ctx, dir, "mem.d")
	if err != nil {
		t.Fatalf("ReadFilePooled(mem.d): %v", err)
	}
	if !bytes.Equal(gotMem, memBody) {
		t.Errorf("ReadFilePooled(mem.d) = %q; want %q", gotMem, memBody)
	}
	releaseMem()
	gotAgain, err := hfs.ReadFile(ctx, dir, "mem.d")
	if err != nil || !bytes.Equal(gotAgain, memBody) {
		t.Errorf("ReadFile(mem.d) after release = %q, %v; want %q", gotAgain, err, memBody)
	}

	// Short read (file truncated on disk after e.size was cached, before digest
	// is computed) must return io.ErrUnexpectedEOF with nil buf, a safe
	// release(), and an uncorrupted pool. Use getOrCreateEntry directly so
	// lazyCompute cannot populate e.d before the truncation.
	truncPath := filepath.Join(dir, "trunc.d")
	writePastFile(t, truncPath, strings.Repeat("abcdefgh", 16))
	if _, _, err := hfs.getOrCreateEntry(ctx, makeFullpath(dir, "trunc.d")); err != nil {
		t.Fatalf("getOrCreateEntry(trunc.d): %v", err)
	}
	if err := os.WriteFile(truncPath, []byte("short"), 0o644); err != nil {
		t.Fatalf("truncate trunc.d: %v", err)
	}
	gotShort, relShort, err := hfs.ReadFilePooled(ctx, dir, "trunc.d")
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("ReadFilePooled(trunc.d) err = %v; want io.ErrUnexpectedEOF", err)
	}
	if gotShort != nil {
		t.Errorf("ReadFilePooled(trunc.d) buf len = %d; want nil on pooled error", len(gotShort))
	}
	relShort()
	gotAfterShort, relAfterShort, err := hfs.ReadFilePooled(ctx, dir, "out.o.d")
	if err != nil || !bytes.Equal(gotAfterShort, body) {
		t.Errorf("ReadFilePooled(out.o.d) after short read = %q, %v; want %q", gotAfterShort, err, body)
	}
	relAfterShort()

	// Oversized file (> maxPooledReadFileBuf) falls back to an unpooled buffer.
	bigBody := bytes.Repeat([]byte("z"), maxPooledReadFileBuf+1)
	writePastFile(t, filepath.Join(dir, "big.d"), string(bigBody))
	gotBig, relBig, err := hfs.ReadFilePooled(ctx, dir, "big.d")
	if err != nil {
		t.Fatalf("ReadFilePooled(big.d): %v", err)
	}
	if !bytes.Equal(gotBig, bigBody) {
		t.Errorf("ReadFilePooled(big.d) len=%d mismatch; want len=%d", len(gotBig), len(bigBody))
	}
	relBig()

	// Concurrent pooled reads and releases must not race or alias buffers.
	const nConc = 16
	concBodies := make([][]byte, nConc)
	for i := range nConc {
		concBodies[i] = fmt.Appendf(nil, "out_%02d.o: header_%02d.h %s\n", i, i, strings.Repeat("x", i*17+3))
		writePastFile(t, filepath.Join(dir, fmt.Sprintf("conc_%02d.d", i)), string(concBodies[i]))
	}
	var wg sync.WaitGroup
	for g := range nConc {
		wg.Go(func() {
			for iter := range 16 {
				idx := (g + iter) % nConc
				name := path.Path(fmt.Sprintf("conc_%02d.d", idx))
				got, rel, err := hfs.ReadFilePooled(ctx, dir, name)
				if err != nil {
					t.Errorf("g=%d iter=%d: ReadFilePooled(%q): %v", g, iter, name, err)
					return
				}
				if !bytes.Equal(got, concBodies[idx]) {
					t.Errorf("g=%d iter=%d: ReadFilePooled(%q) = %q; want %q", g, iter, name, got, concBodies[idx])
					rel()
					return
				}
				rel()
			}
		})
	}
	wg.Wait()
}

type readAllTrackingSource struct {
	data         []byte
	openCalls    atomic.Int32
	readAllCalls atomic.Int32
}

func (s *readAllTrackingSource) Open(context.Context) (io.ReadCloser, error) {
	s.openCalls.Add(1)
	return io.NopCloser(bytes.NewReader(s.data)), nil
}

func (s *readAllTrackingSource) ReadAll(context.Context) ([]byte, error) {
	s.readAllCalls.Add(1)
	return bytes.Clone(s.data), nil
}

func (s *readAllTrackingSource) String() string { return "readAllTrackingSource" }

// TestReadFile_RemoteUpdateUsesOpen verifies that reading an unflushed remote
// Update entry streams through Source.Open rather than allBytesReader.ReadAll.
// Unwrapping e.src from blob.Data would route remote .d reads in Chrome from
// zstd-compressed ByteStream.Read onto uncompressed BatchReadBlobs.
func TestReadFile_RemoteUpdateUsesOpen(t *testing.T) {
	ctx := t.Context()
	dir, hfs := newTestDirHashFS(t)
	body := []byte("out.o: a.h b.h c.h\n")
	d := digest.SHA256.FromBytes(body)
	src := &readAllTrackingSource{data: body}

	err := hfs.Update(ctx, dir, []UpdateEntry{{
		Name: "out.o.d",
		Entry: &merkletree.Entry{
			Name: "out.o.d",
			Data: blob.NewData(src, d),
		},
		Mode:    0o644,
		ModTime: time.Now(),
	}})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "out.o.d")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected unflushed remote entry, stat err = %v", err)
	}

	got, err := hfs.ReadFile(ctx, dir, "out.o.d")
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !bytes.Equal(got, body) {
		t.Errorf("ReadFile = %q; want %q", got, body)
	}

	gotPooled, release, err := hfs.ReadFilePooled(ctx, dir, "out.o.d")
	if err != nil {
		t.Fatalf("ReadFilePooled: %v", err)
	}
	if !bytes.Equal(gotPooled, body) {
		t.Errorf("ReadFilePooled = %q; want %q", gotPooled, body)
	}
	release()

	if got := src.readAllCalls.Load(); got != 0 {
		t.Errorf("ReadAll calls = %d; want 0", got)
	}
	if got := src.openCalls.Load(); got != 2 {
		t.Errorf("Open calls = %d; want 2", got)
	}
}

// TestDirectoryLookupEntry checks what lookupEntry returns for each kind of
// path element: hits, misses, missing and non-dir intermediates, symlinks
// and a trailing slash.
func TestDirectoryLookupEntry(t *testing.T) {
	ctx := t.Context()
	file := &entry{}
	gone := &entry{err: fs.ErrNotExist}
	sub := &directory{}
	sub.loadOrStoreChild("f.h", file)
	sub.loadOrStoreChild("file", file)
	sub.loadOrStoreChild("gone", gone)
	sub.loadOrStoreChild("rel", &entry{target: "b"})
	sub.loadOrStoreChild("abs", &entry{target: "/x/y"})
	dirEntry := &entry{directory: sub}
	root := &directory{}
	root.loadOrStoreChild("a", dirEntry)

	for _, tc := range []struct {
		fname     path.Path
		want      *entry
		wantDir   *directory
		resolved  path.Path
		rawTarget path.Path
		ok        bool
	}{
		{fname: "a/f.h", want: file, wantDir: sub, ok: true},
		{fname: "a", want: dirEntry, wantDir: root, ok: true},
		{fname: "a/", want: dirEntry, wantDir: root, ok: true},
		{fname: "a/none.h", wantDir: sub},
		{fname: "a/none/x.h"},
		{fname: "a/gone/x.h", want: missingEntry, ok: true},
		{fname: "a/file/x.h"},
		{fname: "a/rel/x.h", resolved: "a/b/x.h", rawTarget: "b"},
		{fname: "a/abs/x.h", resolved: "/x/y/x.h", rawTarget: "/x/y"},
		{fname: ""},
	} {
		e, dir, resolved, ok := root.lookupEntry(ctx, tc.fname, true)
		if e != tc.want || dir != tc.wantDir || resolved != tc.resolved || ok != tc.ok {
			t.Errorf("lookupEntry(%q, true) = %p, %p, %q, %t; want %p, %p, %q, %t", tc.fname, e, dir, resolved, ok, tc.want, tc.wantDir, tc.resolved, tc.ok)
		}
		e, dir, resolved, ok = root.lookupEntry(ctx, tc.fname, false)
		if e != tc.want || dir != tc.wantDir || resolved != tc.rawTarget || ok != tc.ok {
			t.Errorf("lookupEntry(%q, false) = %p, %p, %q, %t; want %p, %p, %q, %t", tc.fname, e, dir, resolved, ok, tc.want, tc.wantDir, tc.rawTarget, tc.ok)
		}
	}
}
