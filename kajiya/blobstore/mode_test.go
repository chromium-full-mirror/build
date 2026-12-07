// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blobstore

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"uuid"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"
)

// skipWithoutUnixModes skips a test of Unix permission bits on Windows,
// where FileMode.Perm reports only 0666 or 0444, and where the CAS ignores
// modes.
func skipWithoutUnixModes(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no Unix permission bits")
	}
}

// lstatMode returns the mode of the file at path, without following a
// symlink.
func lstatMode(t *testing.T, path string) fs.FileMode {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	return fi.Mode()
}

// assertBlobMode checks that the file of blob (fn, d) has mode 0644.
func assertBlobMode(t *testing.T, cas *ContentAddressableStorage, fn digest.Function, d digest.Digest) {
	t.Helper()
	if got, want := lstatMode(t, cas.Path(fn, d)), fs.FileMode(0o644); got != want {
		t.Errorf("CAS blob mode = %v, want %v", got, want)
	}
}

// writeFileWithMode writes content to path and gives it mode, which may
// include setuid, setgid and sticky bits. It skips the test if the file
// system drops one of them.
func writeFileWithMode(t *testing.T, path string, content []byte, mode fs.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	if got := lstatMode(t, path); got != mode {
		t.Skipf("file system gave the file mode %v instead of %v", got, mode)
	}
}

// filesNamed returns the number of regular files under dir whose name starts
// with prefix.
func filesNamed(t *testing.T, dir, prefix string) int {
	t.Helper()
	n := 0
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() && strings.HasPrefix(d.Name(), prefix) {
			n++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir: %v", err)
	}
	return n
}

// inputPath calls cas.InputPath for blob (SHA-256, d) and fails the test on
// an error.
func inputPath(t *testing.T, cas *ContentAddressableStorage, d digest.Digest, executable bool) string {
	t.Helper()
	p, err := cas.InputPath(digest.SHA256, d, executable)
	if err != nil {
		t.Fatalf("InputPath(executable=%t): %v", executable, err)
	}
	return p
}

// modeFor returns the mode of an input file.
func modeFor(executable bool) fs.FileMode {
	if executable {
		return 0o755
	}
	return 0o644
}

// TestCAS_AtRestMode checks that blobs have mode 0644 however they enter the
// CAS, also when an adopted file has another mode.
func TestCAS_AtRestMode(t *testing.T) {
	skipWithoutUnixModes(t)

	t.Run("put", func(t *testing.T) {
		// Store a blob with Put and check its mode.
		cas := newCAS(t)
		d, err := cas.Put(digest.SHA256, []byte("via put"))
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		assertBlobMode(t, cas, digest.SHA256, d)
	})

	t.Run("ingest_file_of_0755_source", func(t *testing.T) {
		cas := newCAS(t)
		src := filepath.Join(t.TempDir(), "tool")
		if err := os.WriteFile(src, []byte("via ingest"), 0o755); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		m, err := cas.IngestFile(src)
		if err != nil {
			t.Fatalf("IngestFile: %v", err)
		}
		assertBlobMode(t, cas, digest.SHA256, m[digest.SHA256])
	})

	t.Run("upload_writer", func(t *testing.T) {
		// Upload a blob through an upload writer.
		cas := newCAS(t)
		content := []byte("via upload writer")
		d := digest.SHA256.FromBytes(content)
		uw, err := cas.NewUploadWriter(digest.SHA256, d, uuid.New())
		if err != nil {
			t.Fatalf("NewUploadWriter: %v", err)
		}
		if _, err := uw.Write(content); err != nil {
			t.Fatalf("Write: %v", err)
		}
		if err := uw.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Check its mode.
		assertBlobMode(t, cas, digest.SHA256, d)
	})

	for _, mode := range []fs.FileMode{
		0o600, 0o644, 0o755, 0o640, 0o700,
		fs.ModeSetuid | 0o755, fs.ModeSetgid | 0o755, fs.ModeSticky | 0o644,
	} {
		t.Run(fmt.Sprintf("adopt_%04o", uint32(mode)), func(t *testing.T) {
			// Adopt a file with the mode.
			cas := newCAS(t)
			content := []byte("via adopt")
			src := filepath.Join(t.TempDir(), "out")
			writeFileWithMode(t, src, content, mode)
			d := digest.SHA256.FromBytes(content)
			if err := cas.Adopt(digest.SHA256, d, src); err != nil {
				t.Fatalf("Adopt: %v", err)
			}

			// Check the blob's mode.
			assertBlobMode(t, cas, digest.SHA256, d)
		})
	}
}

// TestAdopt_SharedFileKeepsMode adopts staged files that another link
// shares, as when an action creates two outputs as hardlinks of each other,
// and then uses the blob as an input in both modes. The other link must keep
// its mode, which the caller still has to record, and its content.
func TestAdopt_SharedFileKeepsMode(t *testing.T) {
	skipWithoutUnixModes(t)

	for _, mode := range []fs.FileMode{0o600, 0o644, 0o755} {
		t.Run(fmt.Sprintf("mode_%04o", mode), func(t *testing.T) {
			// Stage a file that a second link shares.
			cas := newCAS(t)
			dir := t.TempDir()
			content := []byte("shared output")
			staged := filepath.Join(dir, "staged")
			writeFileWithMode(t, staged, content, mode)
			other := filepath.Join(dir, "other")
			if err := os.Link(staged, other); err != nil {
				t.Fatalf("Link: %v", err)
			}

			// Adopt the file and use the blob in both modes.
			d := digest.SHA256.FromBytes(content)
			if err := cas.Adopt(digest.SHA256, d, staged); err != nil {
				t.Fatalf("Adopt: %v", err)
			}
			for _, executable := range []bool{false, true} {
				if got, want := lstatMode(t, inputPath(t, cas, d, executable)), modeFor(executable); got != want {
					t.Errorf("InputPath(executable=%t) has mode %v, want %v", executable, got, want)
				}
			}

			// Check the other link.
			if got := lstatMode(t, other); got != mode {
				t.Errorf("other link's mode = %v, want %v", got, mode)
			}
			got, err := os.ReadFile(other)
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			if !bytes.Equal(got, content) {
				t.Errorf("other link's content = %q, want %q", got, content)
			}
		})
	}
}

// TestAdopt_RejectsStagedSymlink checks that Adopt refuses to move a staged
// symlink into the CAS, and leaves the mode of the symlink's target alone,
// which os.Chmod would change through the link.
func TestAdopt_RejectsStagedSymlink(t *testing.T) {
	skipWithoutUnixModes(t)

	// Stage a symlink to a private file outside the CAS.
	cas := newCAS(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "private")
	content := []byte("private content")
	if err := os.WriteFile(target, content, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	staged := filepath.Join(dir, "link")
	if err := os.Symlink(target, staged); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	// Adopt it under the digest of the target's content.
	d := digest.SHA256.FromBytes(content)
	err := cas.Adopt(digest.SHA256, d, staged)

	// Check that Adopt failed and changed neither the CAS nor the target.
	if err == nil {
		t.Errorf("Adopt of a symlink succeeded, want an error")
	}
	if cas.Has(digest.SHA256, d) {
		t.Errorf("CAS has the blob after Adopt of a symlink, want it missing")
	}
	if got, want := lstatMode(t, target), fs.FileMode(0o600); got != want {
		t.Errorf("symlink target mode = %v, want %v", got, want)
	}
}

// TestInputPath_RegularSharesBlob checks that a regular input gets the blob's
// own file, so that no copy of the blob exists afterwards.
func TestInputPath_RegularSharesBlob(t *testing.T) {
	// Store a blob and use it twice as a regular input.
	dir := t.TempDir()
	cas, err := New(t.Context(), dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	d, err := cas.Put(digest.SHA256, []byte("regular"))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	p1 := inputPath(t, cas, d, false)
	p2 := inputPath(t, cas, d, false)

	// Check that both uses got the blob's file and no copy exists.
	if want := cas.Path(digest.SHA256, d); p1 != want || p2 != want {
		t.Errorf("InputPath = %q, then %q, want %q", p1, p2, want)
	}
	if got, want := filesNamed(t, dir, d.Hash), 1; got != want {
		t.Errorf("found %d files of the blob, want %d", got, want)
	}
}

// TestInputPath_Executable checks that an executable input gets a file with
// mode 0755 and the blob's content, separate from the blob's file, which
// keeps mode 0644, and that later uses get the same file.
func TestInputPath_Executable(t *testing.T) {
	skipWithoutUnixModes(t)

	// Store a blob and use it as an executable.
	cas := newCAS(t)
	content := []byte("#!/bin/sh\nexit 0\n")
	d, err := cas.Put(digest.SHA256, content)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	p := inputPath(t, cas, d, true)

	// Check the file's mode, inode and content, and the blob's mode.
	if got, want := lstatMode(t, p), fs.FileMode(0o755); got != want {
		t.Errorf("mode = %v, want %v", got, want)
	}
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	blob, err := os.Lstat(cas.Path(digest.SHA256, d))
	if err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	if os.SameFile(fi, blob) {
		t.Error("executable input shares the blob's inode")
	}
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("content = %q, want %q", got, content)
	}
	assertBlobMode(t, cas, digest.SHA256, d)

	// Check that a later use gets the same file.
	if got := inputPath(t, cas, d, true); got != p {
		t.Errorf("InputPath = %q, then %q", p, got)
	}
}

// TestInputPath_ConcurrentAliases uses a blob that the CAS stores under two
// digest functions, as hardlinks of one inode, from many goroutines at once
// under both functions and in both modes. Every use must get a file with its
// mode, and each file must keep its mode.
func TestInputPath_ConcurrentAliases(t *testing.T) {
	skipWithoutUnixModes(t)

	// Store the blob under SHA-256 and GITSHA1.
	gitFn := mustFn(t, repb.DigestFunction_GITSHA1)
	cas := newMultiFnCAS(t, digest.SHA256, gitFn)
	data := []byte("aliased")
	if _, err := cas.Put(digest.SHA256, data); err != nil {
		t.Fatalf("Put: %v", err)
	}

	// Use it from many goroutines at once.
	type use struct {
		fn         digest.Function
		executable bool
		path       string
		err        error
	}
	uses := make([]use, 32)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range uses {
		uses[i].fn = []digest.Function{digest.SHA256, gitFn}[i%2]
		uses[i].executable = i/2%2 == 1
		wg.Go(func() {
			<-start
			u := &uses[i]
			u.path, u.err = cas.InputPath(u.fn, u.fn.FromBytes(data), u.executable)
		})
	}
	close(start)
	wg.Wait()

	// Check every file once all uses are done.
	for _, u := range uses {
		if u.err != nil {
			t.Fatalf("InputPath(%s, executable=%t): %v", u.fn, u.executable, u.err)
		}
		if got, want := lstatMode(t, u.path), modeFor(u.executable); got != want {
			t.Errorf("InputPath(%s, executable=%t) has mode %v, want %v", u.fn, u.executable, got, want)
		}
		got, err := os.ReadFile(u.path)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if !bytes.Equal(got, data) {
			t.Errorf("InputPath(%s, executable=%t) content = %q, want %q", u.fn, u.executable, got, data)
		}
	}
}

// TestInputPath_MissingBlob checks that InputPath fails for a blob that isn't
// in the CAS with a *MissingBlobsError.
func TestInputPath_MissingBlob(t *testing.T) {
	cas := newCAS(t)
	missing := digest.SHA256.FromBytes([]byte("never uploaded"))
	for _, executable := range []bool{false, true} {
		_, err := cas.InputPath(digest.SHA256, missing, executable)
		if _, ok := errors.AsType[*MissingBlobsError](err); !ok {
			t.Errorf("InputPath(executable=%t) error = %v (%T), want a *MissingBlobsError", executable, err, err)
		}
	}
}

// TestInputPath_ConcurrentWrongSize checks that concurrent executable InputPath
// calls with valid and wrong digest sizes do not share singleflight outcomes.
func TestInputPath_ConcurrentWrongSize(t *testing.T) {
	skipWithoutUnixModes(t)

	cas := newCAS(t)
	const workers = 8
	for iter := range 20 {
		// Store a fresh blob with no executable copy yet.
		payload := bytes.Repeat([]byte{byte(iter + 1)}, 64*1024)
		validD, err := cas.Put(digest.SHA256, payload)
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		wrongD := digest.Digest{Hash: validD.Hash, SizeBytes: validD.SizeBytes + 1}

		// Race valid-size and wrong-size callers on the first executable lookup.
		validPaths := make([]string, workers)
		validErrs := make([]error, workers)
		wrongErrs := make([]error, workers)
		start := make(chan struct{})
		done := make(chan struct{}, workers*2)
		for i := range workers {
			go func(idx int) {
				defer func() { done <- struct{}{} }()
				<-start
				validPaths[idx], validErrs[idx] = cas.InputPath(digest.SHA256, validD, true)
			}(i)
			go func(idx int) {
				defer func() { done <- struct{}{} }()
				<-start
				_, wrongErrs[idx] = cas.InputPath(digest.SHA256, wrongD, true)
			}(i)
		}
		close(start)
		for range workers * 2 {
			<-done
		}

		// Verify valid callers succeeded and wrong-size callers got MissingBlobsError.
		for i := range workers {
			if validErrs[i] != nil {
				t.Fatalf("iter %d valid worker %d: InputPath = %v, want nil", iter, i, validErrs[i])
			}
			if got, want := lstatMode(t, validPaths[i]), fs.FileMode(0o755); got != want {
				t.Errorf("iter %d valid worker %d: mode = %v, want %v", iter, i, got, want)
			}
			if _, ok := errors.AsType[*MissingBlobsError](wrongErrs[i]); !ok {
				t.Errorf("iter %d wrong worker %d: err = %v (%T), want *MissingBlobsError", iter, i, wrongErrs[i], wrongErrs[i])
			}
		}
	}
}

// TestInputPath_ContentAndRestart checks that Put and Adopt blobs keep their
// content and executable copy paths across CAS restarts on every platform.
func TestInputPath_ContentAndRestart(t *testing.T) {
	// Store one blob with Put and one with Adopt.
	dir := t.TempDir()
	cas, err := New(t.Context(), dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	put := []byte("stored with put")
	pd, err := cas.Put(digest.SHA256, put)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	adopted := []byte("stored with adopt")
	src := filepath.Join(t.TempDir(), "out")
	if err := os.WriteFile(src, adopted, 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	ad := digest.SHA256.FromBytes(adopted)
	if err := cas.Adopt(digest.SHA256, ad, src); err != nil {
		t.Fatalf("Adopt: %v", err)
	}

	// Check the content of both blobs' files in both modes, before and
	// after the CAS is opened again.
	paths := map[string]bool{}
	check := func(cas *ContentAddressableStorage, restarted bool) {
		t.Helper()
		for _, blob := range []struct {
			d       digest.Digest
			content []byte
		}{{pd, put}, {ad, adopted}} {
			for _, executable := range []bool{false, true} {
				p := inputPath(t, cas, blob.d, executable)
				got, err := os.ReadFile(p)
				if err != nil {
					t.Fatalf("ReadFile: %v", err)
				}
				if !bytes.Equal(got, blob.content) {
					t.Errorf("InputPath(executable=%t) content = %q, want %q", executable, got, blob.content)
				}
				if restarted && !paths[p] {
					t.Errorf("InputPath(executable=%t) = %q after the restart, a path it didn't return before", executable, p)
				}
				paths[p] = true
			}
		}
	}
	check(cas, false)
	cas, err = New(t.Context(), dir)
	if err != nil {
		t.Fatalf("New (restart): %v", err)
	}
	check(cas, true)
}

// TestDelete_RemovesCopies checks that deleting a blob also removes its
// executable copy.
func TestDelete_RemovesCopies(t *testing.T) {
	// Store a blob and use it in both modes.
	dir := t.TempDir()
	cas, err := New(t.Context(), dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	d, err := cas.Put(digest.SHA256, []byte("to be deleted"))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	inputPath(t, cas, d, false)
	inputPath(t, cas, d, true)

	// Delete the blob and check that no file of it is left.
	if err := cas.Delete(digest.SHA256, d); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if got := filesNamed(t, dir, d.Hash); got != 0 {
		t.Errorf("found %d files of the blob after Delete, want none", got)
	}
}

// TestDelete_RemovesCopyBeforeBlob checks that Delete removes the .exe copy
// before the canonical blob, leaving the canonical blob intact if removing
// .exe fails.
func TestDelete_RemovesCopyBeforeBlob(t *testing.T) {
	// Store a blob and replace its .exe path with a non-empty directory so
	// removing the .exe path fails on every OS.
	cas := newCAS(t)
	d, err := cas.Put(digest.SHA256, []byte("delete order"))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	exeDir := cas.Path(digest.SHA256, d) + exeSuffix
	if err := os.Mkdir(exeDir, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(exeDir, "blocker"), []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Verify Delete fails without removing the canonical blob first.
	if err := cas.Delete(digest.SHA256, d); err == nil {
		t.Fatal("Delete succeeded, want error removing non-empty .exe directory")
	}
	if !cas.Has(digest.SHA256, d) {
		t.Error("canonical blob was deleted even though removing .exe failed")
	}
}

// TestValidation_Copies checks that startup validation accepts executable
// copies without counting them as blobs.
func TestValidation_Copies(t *testing.T) {
	skipWithoutUnixModes(t)

	// Count the blobs without and with a copy.
	dir := t.TempDir()
	cas, err := New(t.Context(), dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	d, err := cas.Put(digest.SHA256, []byte("validate me"))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	wantCount, _, err := cas.validate(t.Context())
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	inputPath(t, cas, d, true)
	count, _, err := cas.validate(t.Context())
	if err != nil {
		t.Fatalf("validate with a copy: %v", err)
	}

	// Check that the copy doesn't count and that the CAS opens again.
	if count != wantCount {
		t.Errorf("validate counted %d blobs, want %d", count, wantCount)
	}
	if _, err := New(t.Context(), dir); err != nil {
		t.Fatalf("New (restart): %v", err)
	}
}

// TestMigrate_MovesCopies checks that switching between the flat and the
// sharded layout moves a blob's executable copy along with the blob.
func TestMigrate_MovesCopies(t *testing.T) {
	skipWithoutUnixModes(t)

	for _, tc := range []struct {
		name     string
		from, to bool
	}{
		{name: "flat_to_sharded", from: false, to: true},
		{name: "sharded_to_flat", from: true, to: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Use a blob as an executable in the first layout.
			dir := t.TempDir()
			cas, err := NewWithOpts(t.Context(), dir, Options{Sharded: tc.from})
			if err != nil {
				t.Fatalf("NewWithOpts: %v", err)
			}
			d, err := cas.Put(digest.SHA256, []byte("migrate me"))
			if err != nil {
				t.Fatalf("Put: %v", err)
			}
			inputPath(t, cas, d, true)

			// Switch to the other layout.
			cas, err = NewWithOpts(t.Context(), dir, Options{Sharded: tc.to})
			if err != nil {
				t.Fatalf("NewWithOpts after switching: %v", err)
			}

			// Check that the copy is at its new path, with no other file left.
			p := cas.Path(digest.SHA256, d) + exeSuffix
			if got, want := lstatMode(t, p), fs.FileMode(0o755); got != want {
				t.Errorf("copy's mode = %v, want %v", got, want)
			}
			if got, want := filesNamed(t, dir, d.Hash), 2; got != want {
				t.Errorf("found %d files of the blob, want %d", got, want)
			}
			if got := inputPath(t, cas, d, true); got != p {
				t.Errorf("InputPath = %q, want %q", got, p)
			}
		})
	}
}
