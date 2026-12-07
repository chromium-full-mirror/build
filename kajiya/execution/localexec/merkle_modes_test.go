// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution/model"
)

// lstatMode returns the permission bits of the file at path, without
// following a symlink.
func lstatMode(t *testing.T, path string) fs.FileMode {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	return fi.Mode().Perm()
}

// skipWithoutUnixModes skips a test of Unix permission bits on Windows,
// where FileMode.Perm reports only 0666 or 0444.
func skipWithoutUnixModes(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no Unix permission bits")
	}
}

// TestMaterializeFile_Modes checks that a materialized file has the blob's
// content and, except on Windows, the requested mode.
func TestMaterializeFile_Modes(t *testing.T) {
	for _, executable := range []bool{false, true} {
		t.Run(fmt.Sprintf("executable_%t", executable), func(t *testing.T) {
			// Materialize a blob with the mode.
			want := []byte("payload")
			cas, d := newCASWithBlob(t, want)
			dst := filepath.Join(t.TempDir(), "out")
			f := model.KajiyaFile{Digest: d, Executable: executable}
			if err := MaterializeFile(cas, digest.SHA256, dst, f); err != nil {
				t.Fatalf("MaterializeFile: %v", err)
			}

			// Check the file's content and mode.
			got, err := os.ReadFile(dst)
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			if string(got) != string(want) {
				t.Errorf("content = %q, want %q", got, want)
			}
			if got, want := lstatMode(t, dst), f.Mode(); runtime.GOOS != "windows" && got != want {
				t.Errorf("mode = %v, want %v", got, want)
			}
		})
	}
}

// TestMaterializeFile_SharesInodePerMode checks that executable copies share an
// inode and materializing the same blob as 0644 leaves their 0755 mode intact.
func TestMaterializeFile_SharesInodePerMode(t *testing.T) {
	skipWithoutUnixModes(t)

	// Materialize the blob twice with mode 0755.
	cas, d := newCASWithBlob(t, []byte("#!/bin/sh\nexit 0\n"))
	dir := t.TempDir()
	exe1 := filepath.Join(dir, "exe1")
	exe2 := filepath.Join(dir, "exe2")
	for _, dst := range []string{exe1, exe2} {
		if err := MaterializeFile(cas, digest.SHA256, dst, model.KajiyaFile{Digest: d, Executable: true}); err != nil {
			t.Fatalf("MaterializeFile: %v", err)
		}
	}
	if !sameFile(t, exe1, exe2) {
		t.Error("two executable materializations do not share an inode")
	}

	// Materialize it with mode 0644 and check all modes.
	regular := filepath.Join(dir, "regular")
	if err := MaterializeFile(cas, digest.SHA256, regular, model.KajiyaFile{Digest: d}); err != nil {
		t.Fatalf("MaterializeFile: %v", err)
	}
	if got, want := lstatMode(t, regular), fs.FileMode(0o644); got != want {
		t.Errorf("regular file's mode = %v, want %v", got, want)
	}
	for _, exe := range []string{exe1, exe2} {
		if got, want := lstatMode(t, exe), fs.FileMode(0o755); got != want {
			t.Errorf("%s mode = %v, want %v", filepath.Base(exe), got, want)
		}
	}
}

// TestMaterializeFile_ConcurrentDifferentModes materializes one blob
// concurrently as 0644 and 0755 and checks that every file ends up with its
// own requested mode.
func TestMaterializeFile_ConcurrentDifferentModes(t *testing.T) {
	skipWithoutUnixModes(t)

	// Store the blob.
	cas, d := newCASWithBlob(t, []byte("shared payload"))

	// Materialize the blob from many goroutines at once.
	const n = 32
	root := t.TempDir()
	dsts := make([]string, n)
	files := make([]model.KajiyaFile, n)
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		files[i] = model.KajiyaFile{Digest: d, Executable: i%2 == 1}
		dsts[i] = filepath.Join(root, fmt.Sprintf("dst%d", i))
		wg.Go(func() {
			<-start
			errs[i] = MaterializeFile(cas, digest.SHA256, dsts[i], files[i])
		})
	}
	close(start)
	wg.Wait()

	// Check the modes.
	for i, err := range errs {
		if err != nil {
			t.Fatalf("MaterializeFile(%d): %v", i, err)
		}
	}
	for i := range n {
		if got, want := lstatMode(t, dsts[i]), files[i].Mode(); got != want {
			t.Errorf("dst%d mode = %v, want %v", i, got, want)
		}
	}
}

// TestMaterializeDirectory_DefaultDirModeIsSet checks that a directory gets
// the default mode 0755 even though it was created with another mode, as by
// the os.MkdirTemp (0700) of the TreeRepository.
func TestMaterializeDirectory_DefaultDirModeIsSet(t *testing.T) {
	skipWithoutUnixModes(t)

	// Create a directory with mode 0700.
	cas, _ := newCASWithBlob(t, nil)
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatalf("Chmod: %v", err)
	}

	// Materialize it with the default mode and check its mode.
	dir := &model.KajiyaDirectory{}
	if err := MaterializeDirectory(cas, digest.SHA256, root, dir, false); err != nil {
		t.Fatalf("MaterializeDirectory: %v", err)
	}
	if got, want := lstatMode(t, root), fs.FileMode(0o755); got != want {
		t.Errorf("dir mode = %v, want %v", got, want)
	}
}

// BenchmarkMaterializeFile measures MaterializeFile for a blob's first use as
// an input, for later uses, and for first uses from many goroutines at once.
func BenchmarkMaterializeFile(b *testing.B) {
	for _, executable := range []bool{false, true} {
		b.Run(fmt.Sprintf("executable=%t", executable), func(b *testing.B) {
			benchmarkMaterializeFile(b, executable)
		})
	}
}

// benchmarkMaterializeFile runs the cases of BenchmarkMaterializeFile for
// inputs with the given executable bit.
func benchmarkMaterializeFile(b *testing.B, executable bool) {
	b.Run("state=first", func(b *testing.B) {
		// Use a large blob, so that a byte copy of it shows.
		cas, staging, dst := newMaterializeBenchmarkCAS(b)
		var n int64
		for b.Loop() {
			// Store a blob that was never used as an input.
			b.StopTimer()
			n++
			d, err := adoptSparseBlob(cas, staging, n, 64<<20)
			if err != nil {
				b.Fatal(err)
			}
			b.StartTimer()

			// Materialize it.
			if err := MaterializeFile(cas, digest.SHA256, dst, model.KajiyaFile{Digest: d, Executable: executable}); err != nil {
				b.Fatal(err)
			}

			// Remove the file and the blob, with everything that the CAS
			// made of it.
			b.StopTimer()
			if err := os.Remove(dst); err != nil {
				b.Fatal(err)
			}
			if err := cas.Delete(digest.SHA256, d); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
		}
	})
	b.Run("state=repeat", func(b *testing.B) {
		// Use the blob once.
		cas, _, dst := newMaterializeBenchmarkCAS(b)
		d, err := cas.Put(digest.SHA256, []byte("benchmark payload"))
		if err != nil {
			b.Fatal(err)
		}
		f := model.KajiyaFile{Digest: d, Executable: executable}
		if err := MaterializeFile(cas, digest.SHA256, dst, f); err != nil {
			b.Fatal(err)
		}
		if err := os.Remove(dst); err != nil {
			b.Fatal(err)
		}

		// Materialize the blob and remove the file again.
		for b.Loop() {
			if err := MaterializeFile(cas, digest.SHA256, dst, f); err != nil {
				b.Fatal(err)
			}
			if err := os.Remove(dst); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("state=parallel_first", func(b *testing.B) {
		// Store, materialize and delete a fresh small blob per operation
		// from every goroutine.
		cas, staging, _ := newMaterializeBenchmarkCAS(b)
		dsts := b.TempDir()
		var next atomic.Int64
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				n := next.Add(1)
				d, err := adoptSparseBlob(cas, staging, n, 4096)
				if err != nil {
					b.Error(err)
					return
				}
				dst := filepath.Join(dsts, d.Hash)
				if err := MaterializeFile(cas, digest.SHA256, dst, model.KajiyaFile{Digest: d, Executable: executable}); err != nil {
					b.Error(err)
					return
				}
				if err := os.Remove(dst); err != nil {
					b.Error(err)
					return
				}
				if err := cas.Delete(digest.SHA256, d); err != nil {
					b.Error(err)
					return
				}
			}
		})
	})
}

// newMaterializeBenchmarkCAS returns a CAS in a fresh temporary directory, a
// staging directory on the same file system, and a path for a materialized
// file.
func newMaterializeBenchmarkCAS(b *testing.B) (cas *blobstore.ContentAddressableStorage, staging, dst string) {
	b.Helper()
	dir := b.TempDir()
	cas, err := blobstore.New(b.Context(), filepath.Join(dir, "cas"))
	if err != nil {
		b.Fatal(err)
	}
	staging = filepath.Join(dir, "staging")
	if err := os.Mkdir(staging, 0o755); err != nil {
		b.Fatal(err)
	}
	return cas, staging, filepath.Join(dir, "dst")
}

// adoptSparseBlob adopts a sparse file of size bytes under a synthetic SHA-256
// digest derived from n, avoiding hashing large benchmark blobs.
func adoptSparseBlob(cas *blobstore.ContentAddressableStorage, staging string, n, size int64) (digest.Digest, error) {
	// Create the file.
	d := digest.Digest{Hash: fmt.Sprintf("%064x", n), SizeBytes: size}
	src := filepath.Join(staging, d.Hash)
	f, err := os.OpenFile(src, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return digest.Digest{}, err
	}
	if err := f.Truncate(size); err != nil {
		f.Close()
		return digest.Digest{}, err
	}
	if err := f.Close(); err != nil {
		return digest.Digest{}, err
	}

	// Move it into the CAS.
	return d, cas.Adopt(digest.SHA256, d, src)
}
