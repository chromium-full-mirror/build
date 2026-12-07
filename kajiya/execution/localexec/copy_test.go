// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution/model"
)

// sameFile reports whether the paths a and b refer to the same inode.
func sameFile(t *testing.T, a, b string) bool {
	t.Helper()
	fa, err := os.Lstat(a)
	if err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	fb, err := os.Lstat(b)
	if err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	return os.SameFile(fa, fb)
}

// newCASWithBlob returns a CAS in a temporary directory that holds payload
// under SHA-256, and the payload's digest.
func newCASWithBlob(t *testing.T, payload []byte) (*blobstore.ContentAddressableStorage, digest.Digest) {
	t.Helper()
	cas, err := blobstore.New(t.Context(), filepath.Join(t.TempDir(), "cas"))
	if err != nil {
		t.Fatalf("blobstore.New: %v", err)
	}
	d, err := cas.Put(digest.SHA256, payload)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	return cas, d
}

// TestCopyDirectory_PrivateInputs checks that copyDirectory gives every input
// file, plain or executable, its own inode with the input's mode, so that an
// action that changes it changes neither the CAS nor another sandbox.
func TestCopyDirectory_PrivateInputs(t *testing.T) {
	// Copy a blob as a plain and an executable input into two directories.
	cas, d := newCASWithBlob(t, []byte("original"))
	dir := &model.KajiyaDirectory{Files: []model.KajiyaFile{
		{Name: "data", Digest: d},
		{Name: "tool", Digest: d, Executable: true},
	}}
	roots := []string{t.TempDir(), t.TempDir()}
	for _, root := range roots {
		if err := copyDirectory(cas, digest.SHA256, root, dir, false); err != nil {
			t.Fatalf("copyDirectory: %v", err)
		}
	}
	blob := cas.Path(digest.SHA256, d)
	before, err := os.Stat(blob)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}

	// Check that each input has its own inode and its mode.
	for _, f := range dir.Files {
		p := filepath.Join(roots[0], f.Name)
		for _, other := range []string{filepath.Join(roots[1], f.Name), blob} {
			if sameFile(t, p, other) {
				t.Errorf("%s shares its inode with %s", p, other)
			}
		}
		if runtime.GOOS != "windows" {
			if got, want := lstatMode(t, p), f.Mode(); got != want {
				t.Errorf("%s has mode %v, want %v", f.Name, got, want)
			}
		}
	}

	// Change the mode and content of both inputs in the first directory.
	for _, f := range dir.Files {
		p := filepath.Join(roots[0], f.Name)
		if err := os.Chmod(p, 0o700); err != nil {
			t.Fatalf("Chmod: %v", err)
		}
		if err := os.WriteFile(p, []byte("changed"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}

	// Check that the second directory and the blob are unchanged.
	for _, p := range []string{filepath.Join(roots[1], "data"), filepath.Join(roots[1], "tool"), blob} {
		if got, err := os.ReadFile(p); err != nil || string(got) != "original" {
			t.Errorf("ReadFile(%s) = %q, %v, want %q", p, got, err, "original")
		}
	}
	fi, err := os.Stat(blob)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if fi.Mode() != before.Mode() || !fi.ModTime().Equal(before.ModTime()) {
		t.Errorf("blob changed from %v, %v to %v, %v", before.Mode(), before.ModTime(), fi.Mode(), fi.ModTime())
	}
}
