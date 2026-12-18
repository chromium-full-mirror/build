// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/path"
)

// TestEntries_CanceledDigestDoesNotPoisonEntry verifies that canceling a
// caller's context while digest computation is in flight (such as when a
// racing step finishes first and cancels its per-step context) does not
// poison the shared entry for subsequent Entries, Stat, or ReadDir calls.
func TestEntries_CanceledDigestDoesNotPoisonEntry(t *testing.T) {
	ctx := t.Context()
	fix := setupBlockingInput(ctx, t)

	raceCtx, raceCancel := context.WithCancel(ctx)
	defer raceCancel()

	raceDone := make(chan error, 1)
	go func() {
		_, err := fix.hfs.Entries(raceCtx, fix.dir, []path.Path{"in.txt"})
		raceDone <- err
	}()

	<-fix.started
	raceCancel()
	if err := <-raceDone; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Entries(raceCtx, [in.txt]) error = %v, want nil or %v", err, context.Canceled)
	}

	fix.release()

	ents, err := fix.hfs.Entries(ctx, fix.dir, []path.Path{"in.txt"})
	if err != nil {
		t.Fatalf("Entries(ctx, [in.txt]) unexpected error: %v", err)
	}
	if len(ents) != 1 {
		t.Errorf("len(Entries(ctx, [in.txt])) = %d, want 1", len(ents))
	} else if got := ents[0].Data.Digest(); got != fix.want {
		t.Errorf("Entries(ctx, [in.txt])[0].Data.Digest() = %v, want %v", got, fix.want)
	}

	if _, err := fix.hfs.Stat(ctx, fix.dir, "in.txt"); err != nil {
		t.Errorf("Stat(ctx, %q) error = %v, want nil", "in.txt", err)
	}

	dents, err := fix.hfs.ReadDir(ctx, fix.dir, ".")
	if err != nil {
		t.Fatalf("ReadDir(ctx, %q) unexpected error: %v", ".", err)
	}
	if len(dents) != 1 {
		t.Errorf("len(ReadDir(ctx, %q)) = %d, want 1", ".", len(dents))
	}
}

// TestEntryCompute_CanceledCallerDoesNotFailWaiter verifies that when the
// first caller of entry.compute cancels its context while localDigest is
// blocked on disk I/O, the canceled caller returns context.Canceled promptly
// while concurrent and subsequent callers with active contexts still succeed
// once the read completes.
func TestEntryCompute_CanceledCallerDoesNotFailWaiter(t *testing.T) {
	ctx := t.Context()
	fix := setupBlockingInput(ctx, t)

	raceCtx, raceCancel := context.WithCancel(ctx)
	defer raceCancel()

	err1Ch := make(chan error, 1)
	go func() {
		err1Ch <- fix.entry.compute(raceCtx, digest.SHA256, fix.fname)
	}()

	<-fix.started

	err2Ch := make(chan error, 1)
	go func() {
		err2Ch <- fix.entry.compute(ctx, digest.SHA256, fix.fname)
	}()

	raceCancel()
	if err := <-err1Ch; !errors.Is(err, context.Canceled) {
		t.Fatalf("entry.compute(raceCtx, %q) error = %v, want %v", fix.fname, err, context.Canceled)
	}

	err3Ch := make(chan error, 1)
	go func() {
		err3Ch <- fix.entry.compute(ctx, digest.SHA256, fix.fname)
	}()

	fix.release()

	if err := <-err2Ch; err != nil {
		t.Errorf("concurrent entry.compute(ctx, %q) error = %v, want nil", fix.fname, err)
	}
	if err := <-err3Ch; err != nil {
		t.Errorf("subsequent entry.compute(ctx, %q) error = %v, want nil", fix.fname, err)
	}
	if got := fix.entry.digest(); got != fix.want {
		t.Errorf("entry.digest() = %v, want %v", got, fix.want)
	}
}

func TestEntryCompute_PreservesDigestOnLateError(t *testing.T) {
	ctx := t.Context()
	fix := setupBlockingInput(ctx, t)
	fix.entry.src.(*blockingLocalFileSource).openErr = errors.New("injected open error")

	errCh := make(chan error, 1)
	go func() {
		errCh <- fix.entry.compute(ctx, digest.SHA256, fix.fname)
	}()
	<-fix.started

	if _, err := fix.hfs.ReadFile(ctx, fix.dir, "in.txt"); err != nil {
		t.Fatalf("ReadFile() = %v; want nil", err)
	}
	fix.release()

	if err := <-errCh; err != nil {
		t.Fatalf("entry.compute() = %v; want nil once digest is populated", err)
	}
	ents, err := fix.hfs.Entries(ctx, fix.dir, []path.Path{"in.txt"})
	if err != nil {
		t.Fatalf("Entries() = %v; want nil", err)
	}
	if len(ents) != 1 || ents[0].Data.Digest() != fix.want {
		t.Fatalf("Entries() = %v; want 1 entry with digest %v", ents, fix.want)
	}
}

func TestUpdateDir_ConcurrentClonedEntry(t *testing.T) {
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a"), []byte("a"), 0644); err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := hfs.Close(context.WithoutCancel(ctx)); err != nil {
			t.Error(err)
		}
	})
	orig := &entry{
		mode:      0644 | fs.ModeDir,
		directory: &directory{},
	}
	clone := orig.clone()
	clone.mode = 0755 | fs.ModeDir
	clone.publishMetaState()

	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, ent := range []*entry{orig, clone} {
		wg.Go(func() {
			<-start
			ent.updateDir(ctx, hfs, dir, dir, false)
		})
	}
	close(start)
	wg.Wait()
}

func TestSetExecutables_RequeuesPendingDigest(t *testing.T) {
	ctx := t.Context()
	fix := setupBlockingInput(ctx, t)
	errCh := make(chan error, 1)
	go func() {
		errCh <- fix.entry.compute(ctx, digest.SHA256, fix.fname)
	}()
	<-fix.started

	full := makeFullpath(fix.dir, "in.txt")
	fix.hfs.SetExecutables(ctx, map[path.Path]bool{full: true})
	fix.release()
	if err := <-errCh; err != nil {
		t.Fatalf("old entry.compute() = %v; want nil", err)
	}
	rootFull := MakeFullpath(fix.dir, "")
	cur, ok := fix.hfs.LookupDirCursor(ctx, rootFull)
	if !ok {
		t.Fatalf("LookupDirCursor(%q) = false; want true", rootFull)
	}
	// Wait for the background digester to finish the re-queued clone.
	deadline := time.Now().Add(5 * time.Second)
	for !cur.MatchFile("in.txt", path.HashName("in.txt"), fix.want, true) {
		if time.Now().After(deadline) {
			t.Fatal("MatchFile(in.txt, exec=true) stayed false after SetExecutables; clone digest was not re-queued")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestReadsDuringFailingDigest verifies that reading an entry's error does
// not race with a failing digest computation that records it.
func TestReadsDuringFailingDigest(t *testing.T) {
	readDir := func(ctx context.Context, t *testing.T, fix *blockingInputFixture) {
		t.Helper()
		if _, err := fix.hfs.ReadDir(ctx, fix.dir, "."); err != nil {
			t.Errorf("ReadDir(ctx, %q) unexpected error: %v", ".", err)
		}
	}
	for _, tc := range []struct {
		name string
		// prepare runs before the digest computation starts.
		prepare func(ctx context.Context, t *testing.T, fix *blockingInputFixture)
		read    func(ctx context.Context, t *testing.T, fix *blockingInputFixture)
	}{
		{
			name: "ReadDir",
			// A scanned directory makes later ReadDir calls skip
			// updateDir, which would lock in.txt before the read.
			prepare: readDir,
			read:    readDir,
		},
		{
			name: "ownedBy",
			read: func(ctx context.Context, t *testing.T, fix *blockingInputFixture) {
				fix.hfs.ownedBy(ctx, makeFullpath(fix.dir, "in.txt"), nil)
			},
		},
		{
			name: "State",
			read: func(ctx context.Context, t *testing.T, fix *blockingInputFixture) {
				fix.hfs.State(ctx)
			},
		},
		{
			name: "lookupThroughFile",
			read: func(ctx context.Context, t *testing.T, fix *blockingInputFixture) {
				fix.hfs.directory.lookup(ctx, makeFullpath(fix.dir, "in.txt/x"))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			fix := setupBlockingInput(ctx, t)
			openErr := errors.New("injected open error")
			fix.entry.src.(*blockingLocalFileSource).openErr = openErr
			if tc.prepare != nil {
				tc.prepare(ctx, t, fix)
			}

			computeErr := make(chan error, 1)
			go func() {
				computeErr <- fix.entry.compute(ctx, digest.SHA256, fix.fname)
			}()
			<-fix.started

			var wg sync.WaitGroup
			wg.Go(func() {
				for range 100 {
					tc.read(ctx, t, fix)
				}
			})
			fix.release()
			wg.Wait()

			if err := <-computeErr; !errors.Is(err, openErr) {
				t.Errorf("entry.compute(ctx, %q) error = %v, want %v", fix.fname, err, openErr)
			}
		})
	}
}

// TestCopyDuringCanceledDigest verifies that Copy with a canceled context
// does not race with a digest computation that finishes afterwards.
func TestCopyDuringCanceledDigest(t *testing.T) {
	ctx := t.Context()
	// A round misses the race when Copy locks the entry only after the
	// digest is written, so run several.
	for range 10 {
		fix := setupBlockingInput(ctx, t)
		computeErr := make(chan error, 1)
		go func() {
			computeErr <- fix.entry.compute(ctx, digest.SHA256, fix.fname)
		}()
		<-fix.started

		cctx, cancel := context.WithCancel(ctx)
		cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			// The error is irrelevant; only the race matters.
			_ = fix.hfs.Copy(cctx, fix.dir, "in.txt", "out.txt", time.Now(), []byte("cmd"), nil)
		}()
		fix.release()
		<-done
		if err := <-computeErr; err != nil {
			t.Errorf("entry.compute(ctx, %q) error = %v, want nil", fix.fname, err)
		}
	}
}

// TestCopyCanceledDuringDigest verifies that Copy gives up when its context
// is canceled while the source's digest is computed, instead of recording
// the copy.
func TestCopyCanceledDuringDigest(t *testing.T) {
	ctx := t.Context()
	fix := setupBlockingInput(ctx, t)
	computeErr := make(chan error, 1)
	go func() {
		computeErr <- fix.entry.compute(ctx, digest.SHA256, fix.fname)
	}()
	<-fix.started

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	err := fix.hfs.Copy(cctx, fix.dir, "in.txt", "out.txt", time.Now(), []byte("cmd"), nil)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Copy(canceled ctx) error = %v, want %v", err, context.Canceled)
	}
	if _, _, _, ok := fix.hfs.directory.lookup(ctx, makeFullpath(fix.dir, "out.txt")); ok {
		t.Errorf("directory.lookup(%q) = true after a canceled Copy, want false", "out.txt")
	}
	fix.release()
	if err := <-computeErr; err != nil {
		t.Errorf("entry.compute(ctx, %q) error = %v, want nil", fix.fname, err)
	}
}

// TestCopyCanceledSymlink verifies that Copy of a symlink also gives up on a
// canceled context.
func TestCopyCanceledSymlink(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	if err := os.Symlink("target", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	t.Cleanup(func() {
		if err := hfs.Close(context.WithoutCancel(ctx)); err != nil {
			t.Errorf("hfs.Close() error = %v, want nil", err)
		}
	})
	if _, err := hfs.Stat(ctx, dir, "link"); err != nil {
		t.Fatalf("Stat(%q) failed: %v", "link", err)
	}

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	err = hfs.Copy(cctx, dir, "link", "out", time.Now(), []byte("cmd"), nil)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Copy(canceled ctx) error = %v, want %v", err, context.Canceled)
	}
	if _, _, _, ok := hfs.directory.lookup(ctx, makeFullpath(dir, "out")); ok {
		t.Errorf("directory.lookup(%q) = true after a canceled Copy, want false", "out")
	}
}

// TestDigestReadsDuringCompute checks that reads of an entry's digest
// don't race with its computation, and that they take no lock once the
// digest is published in metaState.
func TestDigestReadsDuringCompute(t *testing.T) {
	ctx := t.Context()
	fix := setupBlockingInput(ctx, t)
	computeErr := make(chan error, 1)
	go func() {
		computeErr <- fix.entry.compute(ctx, digest.SHA256, fix.fname)
	}()
	<-fix.started

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 1000 {
				d, err := fix.entry.digestAndErr()
				if err != nil || (!d.IsZero() && d != fix.want) {
					t.Errorf("digestAndErr() = %v, %v; want zero or %v, nil", d, err, fix.want)
					return
				}
			}
		})
	}
	fix.release()
	wg.Wait()
	if err := <-computeErr; err != nil {
		t.Fatalf("entry.compute(ctx, %q) error = %v, want nil", fix.fname, err)
	}
	if d, err := fix.entry.digestAndErr(); d != fix.want || err != nil {
		t.Fatalf("digestAndErr() = %v, %v; want %v, nil", d, err, fix.want)
	}

	fix.entry.mu.Lock()
	defer fix.entry.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fix.entry.digestAndErr()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Errorf("digestAndErr() of a set digest waits for the entry's lock")
	}
}

// TestDigestComputeKeepsSetDigest checks that a digest computation that
// fails after another one, such as ReadFile's, has set and published the
// digest, changes neither the digest nor the error, as digestAndErr expects.
func TestDigestComputeKeepsSetDigest(t *testing.T) {
	ctx := t.Context()
	fix := setupBlockingInput(ctx, t)
	fix.entry.src.(*blockingLocalFileSource).openErr = errors.New("injected open error")
	computeErr := make(chan error, 1)
	go func() {
		computeErr <- fix.entry.compute(ctx, digest.SHA256, fix.fname)
	}()
	<-fix.started

	fix.entry.mu.Lock()
	fix.entry.d = fix.want
	fix.entry.publishFileReadyLocked()
	fix.entry.mu.Unlock()
	if d, err := fix.entry.digestAndErr(); d != fix.want || err != nil {
		t.Fatalf("digestAndErr() = %v, %v; want %v, nil", d, err, fix.want)
	}
	fix.release()
	if err := <-computeErr; err != nil {
		t.Errorf("entry.compute(ctx, %q) error = %v, want nil", fix.fname, err)
	}
	if d, err := fix.entry.digestAndErr(); d != fix.want || err != nil {
		t.Errorf("digestAndErr() = %v, %v; want %v, nil", d, err, fix.want)
	}
}

type blockingInputFixture struct {
	hfs     *HashFS
	dir     string
	fname   string
	entry   *entry
	want    digest.Digest
	started <-chan struct{}
	release func()
}

func setupBlockingInput(ctx context.Context, t *testing.T) *blockingInputFixture {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("filepath.EvalSymlinks(t.TempDir()) failed: %v", err)
	}
	fname := filepath.Join(dir, "in.txt")
	want := writePastFile(t, fname, "shared input content")

	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}

	started := make(chan struct{})
	releaseCh := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releaseCh) })
	}

	cleanupCtx := context.WithoutCancel(ctx)
	t.Cleanup(func() {
		release()
		if err := hfs.Close(cleanupCtx); err != nil {
			t.Errorf("hfs.Close() error = %v, want nil", err)
		}
	})

	// StatMtime with DeferDigest=false populates the directory entry without
	// queueing background lazyCompute work, keeping digest timing deterministic.
	if _, err := hfs.StatMtime(ctx, dir, "in.txt"); err != nil {
		t.Fatalf("StatMtime(%q, %q) failed: %v", dir, "in.txt", err)
	}
	e, _, _, ok := hfs.directory.lookup(ctx, makeFullpath(dir, "in.txt"))
	if !ok {
		t.Fatalf("directory.lookup(%q) = false, want true", fname)
	}
	lsrc, ok := e.src.(blob.LocalFileSource)
	if !ok {
		t.Fatalf("e.src = %T, want blob.LocalFileSource", e.src)
	}
	e.mu.Lock()
	e.src = &blockingLocalFileSource{
		LocalFileSource: lsrc,
		started:         started,
		release:         releaseCh,
	}
	e.mu.Unlock()

	return &blockingInputFixture{
		hfs:     hfs,
		dir:     dir,
		fname:   fname,
		entry:   e,
		want:    want,
		started: started,
		release: release,
	}
}

type blockingLocalFileSource struct {
	blob.LocalFileSource
	startedOnce sync.Once
	started     chan<- struct{}
	release     <-chan struct{}
	openErr     error
}

func (s *blockingLocalFileSource) Open(ctx context.Context) (io.ReadCloser, error) {
	s.startedOnce.Do(func() { close(s.started) })
	<-s.release
	if s.openErr != nil {
		return nil, s.openErr
	}
	return s.LocalFileSource.Open(ctx)
}
