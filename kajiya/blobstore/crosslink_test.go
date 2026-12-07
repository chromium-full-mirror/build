// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blobstore

import (
	"bytes"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"
)

// gitSHA1AbcHash is the GITSHA1 hash of the bytes "abc", which is what
// `git hash-object` prints for a file with that content.
const gitSHA1AbcHash = "f2ba8f84ab5c1bce84a7b441cb1959cfc7093b7f"

// newMultiFnCAS returns a CAS in a fresh temporary directory that is
// configured with the given digest functions.
func newMultiFnCAS(t *testing.T, fns ...digest.Function) *ContentAddressableStorage {
	t.Helper()
	cas, err := NewWithOpts(t.Context(), t.TempDir(), Options{DigestFunctions: fns})
	if err != nil {
		t.Fatalf("NewWithOpts: %v", err)
	}
	return cas
}

// assertCrossServed checks that cas serves data under both SHA-256 and gitFn,
// and that both files are the same inode.
func assertCrossServed(t *testing.T, cas *ContentAddressableStorage, gitFn digest.Function, data []byte) {
	t.Helper()

	// Check that the blob is served under both functions.
	for _, fn := range []digest.Function{digest.SHA256, gitFn} {
		got, err := cas.Get(fn, fn.FromBytes(data))
		if err != nil {
			t.Fatalf("Get(%s): %v", fn, err)
		}
		if !bytes.Equal(got, data) {
			t.Errorf("Get(%s) = %q, want %q", fn, got, data)
		}
	}

	// Check that both files are the same inode.
	shaFI, err := os.Stat(cas.Path(digest.SHA256, digest.SHA256.FromBytes(data)))
	if err != nil {
		t.Fatalf("Stat(sha256 file): %v", err)
	}
	gitFI, err := os.Stat(cas.Path(gitFn, gitFn.FromBytes(data)))
	if err != nil {
		t.Fatalf("Stat(gitsha1 file): %v", err)
	}
	if !os.SameFile(shaFI, gitFI) {
		t.Errorf("sha256 and gitsha1 files are different inodes, want hardlinks")
	}
}

// TestCrossLink_ConcurrentCrossFunctionInstall checks that a Put under
// SHA-256 and a concurrent Put of the same bytes under GITSHA1 end up with one
// shared inode. Both Puts are held after creating the canonical file and
// before linking, so that each one links while the other is in the same
// window.
func TestCrossLink_ConcurrentCrossFunctionInstall(t *testing.T) {
	gitFn := mustFn(t, repb.DigestFunction_GITSHA1)
	cas := newMultiFnCAS(t, digest.SHA256, gitFn)
	data := []byte("concurrent-cross-function-install")

	// Hold both Puts before linking until both got there.
	var arrived sync.WaitGroup
	arrived.Add(2)
	release := make(chan struct{})
	cas.beforeLinkForTest = func() {
		arrived.Done()
		<-release
	}

	// Run the Puts and release them together.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Go(func() { _, errs[0] = cas.Put(digest.SHA256, data) })
	wg.Go(func() { _, errs[1] = cas.Put(gitFn, data) })
	arrived.Wait()
	close(release)
	wg.Wait()

	// Check that both succeeded and share one inode.
	for i, err := range errs {
		if err != nil {
			t.Fatalf("Put %d: %v", i, err)
		}
	}
	assertCrossServed(t, cas, gitFn, data)
}

// TestCrossLink_Put checks that a blob that Put stores under either function
// is served under both.
func TestCrossLink_Put(t *testing.T) {
	gitFn := mustFn(t, repb.DigestFunction_GITSHA1)
	for _, tc := range []struct {
		name string
		fn   digest.Function
	}{
		{name: "sha256", fn: digest.SHA256},
		{name: "gitsha1", fn: gitFn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cas := newMultiFnCAS(t, digest.SHA256, gitFn)
			data := []byte("abc")
			if _, err := cas.Put(tc.fn, data); err != nil {
				t.Fatalf("Put: %v", err)
			}
			assertCrossServed(t, cas, gitFn, data)
		})
	}
}

// TestCrossLink_Adopt checks that a file that Adopt moves into the CAS under
// either function is served under both, and that the file is gone.
func TestCrossLink_Adopt(t *testing.T) {
	gitFn := mustFn(t, repb.DigestFunction_GITSHA1)
	for _, tc := range []struct {
		name string
		fn   digest.Function
	}{
		{name: "sha256", fn: digest.SHA256},
		{name: "gitsha1", fn: gitFn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Write the file to adopt.
			cas := newMultiFnCAS(t, digest.SHA256, gitFn)
			data := []byte("abc")
			src := filepath.Join(t.TempDir(), "staged")
			if err := os.WriteFile(src, data, 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}

			// Adopt it and check the result.
			if err := cas.Adopt(tc.fn, tc.fn.FromBytes(data), src); err != nil {
				t.Fatalf("Adopt: %v", err)
			}
			if _, err := os.Stat(src); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("Stat(src) after Adopt: err = %v, want %v", err, fs.ErrNotExist)
			}
			assertCrossServed(t, cas, gitFn, data)
		})
	}
}

// TestCrossLink_Adopt_SizeMismatch checks that Adopt fails and leaves the
// file in place if the file's size differs from the digest's, which would
// otherwise give the blob a wrong GITSHA1 digest.
func TestCrossLink_Adopt_SizeMismatch(t *testing.T) {
	// Write a file that is one byte longer than its claimed digest says.
	gitFn := mustFn(t, repb.DigestFunction_GITSHA1)
	cas := newMultiFnCAS(t, digest.SHA256, gitFn)
	src := filepath.Join(t.TempDir(), "staged")
	if err := os.WriteFile(src, []byte("abcd"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	d := digest.SHA256.FromBytes([]byte("abc"))

	// Adopt it and check that it failed without moving the file.
	if err := cas.Adopt(digest.SHA256, d, src); err == nil {
		t.Fatal("Adopt succeeded, want an error")
	}
	if _, err := os.Stat(src); err != nil {
		t.Errorf("Stat(src) after failed Adopt: %v", err)
	}
	if cas.Has(digest.SHA256, d) {
		t.Errorf("Has(sha256) = true after failed Adopt, want false")
	}
}

// TestCrossLink_IngestFile checks that IngestFile returns the file's digest
// under every configured function, moves the file into the CAS, and serves it
// under every function.
func TestCrossLink_IngestFile(t *testing.T) {
	// Write the file to ingest.
	gitFn := mustFn(t, repb.DigestFunction_GITSHA1)
	cas := newMultiFnCAS(t, digest.SHA256, gitFn)
	data := []byte("abc")
	src := filepath.Join(t.TempDir(), "produced")
	if err := os.WriteFile(src, data, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Ingest it and check the digests and the result.
	m, err := cas.IngestFile(src)
	if err != nil {
		t.Fatalf("IngestFile: %v", err)
	}
	if got, want := m[digest.SHA256], digest.SHA256.FromBytes(data); got != want {
		t.Errorf("IngestFile sha256 digest = %v, want %v", got, want)
	}
	if got, want := m[gitFn].Hash, gitSHA1AbcHash; got != want {
		t.Errorf("IngestFile gitsha1 hash = %s, want %s", got, want)
	}
	if _, err := os.Stat(src); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat(src) after IngestFile: err = %v, want %v", err, fs.ErrNotExist)
	}
	assertCrossServed(t, cas, gitFn, data)
}

// TestCrossLink_CollisionUnderWeakFunction checks that a blob whose digest
// under a weak function, configured first, collides with another blob's is
// still served under SHA-256 with its own content. The test plants the other
// blob's content under the colliding MD5 digest instead of using a real MD5
// collision.
func TestCrossLink_CollisionUnderWeakFunction(t *testing.T) {
	// Plant other content of the same size under the blob's MD5 digest.
	md5Fn := mustFn(t, repb.DigestFunction_MD5)
	cas := newMultiFnCAS(t, md5Fn, digest.SHA256)
	data, other := []byte("abc"), []byte("xyz")
	p := cas.Path(md5Fn, md5Fn.FromBytes(data))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, other, 0o600); err != nil {
		t.Fatal(err)
	}

	// Store the blob under SHA-256 and check that SHA-256 serves its content.
	d, err := cas.Put(digest.SHA256, data)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, err := cas.Get(digest.SHA256, d)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Errorf("Get(SHA256) = %q, want %q", got, data)
	}
}

// TestCrossLink_CollisionDoesNotPoisonTranslationCache checks that uploading a
// blob colliding under a weak function does not overwrite the weak digest's
// translation-cache entry (whether cold or already cached).
func TestCrossLink_CollisionDoesNotPoisonTranslationCache(t *testing.T) {
	// Plant blob A under blob B's MD5 digest to simulate an MD5 collision.
	md5Fn := mustFn(t, repb.DigestFunction_MD5)
	cas := newMultiFnCAS(t, md5Fn, digest.SHA256)
	blobA, blobB := []byte("xyz"), []byte("abc")
	md5Digest := md5Fn.FromBytes(blobB)
	shaA := digest.SHA256.FromBytes(blobA)
	p := cas.Path(md5Fn, md5Digest)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, blobA, 0o600); err != nil {
		t.Fatal(err)
	}

	// Store blob B under SHA-256 and check that translating the colliding MD5
	// digest still resolves to blob A's SHA-256 (matching cas.Get).
	shaB, err := cas.Put(digest.SHA256, blobB)
	if err != nil {
		t.Fatalf("Put(blobB): %v", err)
	}
	got, err := cas.TranslateDigest(md5Fn, md5Digest, digest.SHA256)
	if err != nil {
		t.Fatalf("TranslateDigest(MD5 -> SHA256) cold: %v", err)
	}
	if got != shaA {
		t.Errorf("TranslateDigest(MD5 -> SHA256) cold = %v, want blob A %v (not blob B %v)", got, shaA, shaB)
	}
	gotBytes, err := cas.Get(md5Fn, md5Digest)
	if err != nil {
		t.Fatalf("Get(MD5): %v", err)
	}
	if !bytes.Equal(gotBytes, blobA) {
		t.Errorf("Get(MD5) = %q, want %q", gotBytes, blobA)
	}

	// Re-upload blob B now that (MD5, md5Digest) -> shaA is cached, and check
	// that the cached entry for blob A is still preserved.
	if err := cas.Delete(digest.SHA256, shaB); err != nil {
		t.Fatalf("Delete(blobB): %v", err)
	}
	if _, err := cas.Put(digest.SHA256, blobB); err != nil {
		t.Fatalf("second Put(blobB): %v", err)
	}
	got, err = cas.TranslateDigest(md5Fn, md5Digest, digest.SHA256)
	if err != nil {
		t.Fatalf("TranslateDigest(MD5 -> SHA256) warm: %v", err)
	}
	if got != shaA {
		t.Errorf("TranslateDigest(MD5 -> SHA256) warm = %v, want blob A %v (not blob B %v)", got, shaA, shaB)
	}
}

// TestCrossLink_Delete checks that deleting a blob under one function keeps
// it available under the other.
func TestCrossLink_Delete(t *testing.T) {
	// Store a blob under both functions.
	gitFn := mustFn(t, repb.DigestFunction_GITSHA1)
	cas := newMultiFnCAS(t, digest.SHA256, gitFn)
	data := []byte("abc")
	d, err := cas.Put(digest.SHA256, data)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}

	// Delete it under SHA-256 and check that GITSHA1 still serves it.
	if err := cas.Delete(digest.SHA256, d); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if cas.Has(digest.SHA256, d) {
		t.Errorf("Has(sha256) = true after Delete, want false")
	}
	got, err := cas.Get(gitFn, gitFn.FromBytes(data))
	if err != nil {
		t.Fatalf("Get(gitsha1): %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Errorf("Get(gitsha1) = %q, want %q", got, data)
	}
}

// TestCrossLink_SingleFunctionInert checks that a CAS with one digest function
// returns only that function's digest from IngestFile and creates no other
// function's storage root.
func TestCrossLink_SingleFunctionInert(t *testing.T) {
	// Write the file to ingest.
	cas := newMultiFnCAS(t, digest.SHA256)
	data := []byte("abc")
	src := filepath.Join(t.TempDir(), "produced")
	if err := os.WriteFile(src, data, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Ingest it and check that only SHA-256 has a digest and a root.
	m, err := cas.IngestFile(src)
	if err != nil {
		t.Fatalf("IngestFile: %v", err)
	}
	if got, want := len(m), 1; got != want {
		t.Fatalf("IngestFile returned %d digests, want %d", got, want)
	}
	if got, want := m[digest.SHA256], digest.SHA256.FromBytes(data); got != want {
		t.Errorf("IngestFile sha256 digest = %v, want %v", got, want)
	}
	gitFn := mustFn(t, repb.DigestFunction_GITSHA1)
	if _, err := os.Stat(filepath.Join(cas.dataDir, gitFn.String())); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat(gitsha1 root): err = %v, want %v", err, fs.ErrNotExist)
	}
}

// TestCrossLink_PutAll checks that PutAll returns the blob's digest under
// every configured function, or a nil map if only one is configured.
func TestCrossLink_PutAll(t *testing.T) {
	// Store a blob in a CAS with two functions.
	gitFn := mustFn(t, repb.DigestFunction_GITSHA1)
	data := []byte("abc")
	d, m, err := newMultiFnCAS(t, digest.SHA256, gitFn).PutAll(digest.SHA256, data)
	if err != nil {
		t.Fatalf("PutAll: %v", err)
	}
	if got, want := d, digest.SHA256.FromBytes(data); got != want {
		t.Errorf("PutAll digest = %v, want %v", got, want)
	}
	want := map[digest.Function]digest.Digest{digest.SHA256: d, gitFn: gitFn.FromBytes(data)}
	if !maps.Equal(m, want) {
		t.Errorf("PutAll digests = %v, want %v", m, want)
	}

	// Store it in a CAS with one function.
	_, m, err = newMultiFnCAS(t, digest.SHA256).PutAll(digest.SHA256, data)
	if err != nil {
		t.Fatalf("PutAll: %v", err)
	}
	if m != nil {
		t.Errorf("PutAll digests = %v, want nil", m)
	}
}

// TestCrossLink_AllDigests checks that AllDigests returns a stored blob's
// digest under every configured function, also for a blob that is stored
// under a non-canonical function only, which it then stores under all of
// them.
func TestCrossLink_AllDigests(t *testing.T) {
	gitFn := mustFn(t, repb.DigestFunction_GITSHA1)
	data := []byte("abc")
	shaDigest := digest.SHA256.FromBytes(data)
	gitDigest := gitFn.FromBytes(data)

	for _, tc := range []struct {
		name string
		// store stores data in cas and returns the function it used.
		store func(t *testing.T, cas *ContentAddressableStorage) digest.Function
	}{
		{
			name: "stored_by_put",
			store: func(t *testing.T, cas *ContentAddressableStorage) digest.Function {
				if _, err := cas.Put(digest.SHA256, data); err != nil {
					t.Fatalf("Put: %v", err)
				}
				return digest.SHA256
			},
		},
		{
			name: "stored_under_gitsha1_only",
			store: func(t *testing.T, cas *ContentAddressableStorage) digest.Function {
				if err := os.WriteFile(cas.Path(gitFn, gitDigest), data, 0o644); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
				return gitFn
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Store the blob and ask for its digests.
			cas := newMultiFnCAS(t, digest.SHA256, gitFn)
			fn := tc.store(t, cas)
			m, err := cas.AllDigests(fn, fn.FromBytes(data))
			if err != nil {
				t.Fatalf("AllDigests: %v", err)
			}

			// Check the digests and that the blob is stored under both.
			want := map[digest.Function]digest.Digest{digest.SHA256: shaDigest, gitFn: gitDigest}
			if !maps.Equal(m, want) {
				t.Errorf("AllDigests = %v, want %v", m, want)
			}
			if got, want := m[gitFn].Hash, gitSHA1AbcHash; got != want {
				t.Errorf("AllDigests gitsha1 hash = %s, want %s", got, want)
			}
			assertCrossServed(t, cas, gitFn, data)
		})
	}
}

// TestCrossLink_AllDigests_SingleFunction checks that with one configured
// function, AllDigests returns that function's digest alone.
func TestCrossLink_AllDigests_SingleFunction(t *testing.T) {
	cas := newMultiFnCAS(t, digest.SHA256)
	d, err := cas.Put(digest.SHA256, []byte("abc"))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	m, err := cas.AllDigests(digest.SHA256, d)
	if err != nil {
		t.Fatalf("AllDigests: %v", err)
	}
	if want := map[digest.Function]digest.Digest{digest.SHA256: d}; !maps.Equal(m, want) {
		t.Errorf("AllDigests = %v, want %v", m, want)
	}
}

// TestTranslateDigest_Errors checks that TranslateDigest fails for an
// unconfigured target function and for a blob that isn't stored, and that
// it returns the digest unchanged when both functions are the same, even an
// unconfigured one.
func TestTranslateDigest_Errors(t *testing.T) {
	// Store a blob under two of the three functions.
	fns := []digest.Function{
		digest.SHA256,
		mustFn(t, repb.DigestFunction_GITSHA1),
		mustFn(t, repb.DigestFunction_BLAKE3),
	}
	cas := newMultiFnCAS(t, fns[0], fns[1])
	data := []byte("abc")
	if _, err := cas.Put(digest.SHA256, data); err != nil {
		t.Fatalf("Put: %v", err)
	}

	// Translate to the third function.
	if _, err := cas.TranslateDigest(digest.SHA256, digest.SHA256.FromBytes(data), fns[2]); err == nil {
		t.Errorf("TranslateDigest to unconfigured function: no error")
	}

	// Translate from and to the third function.
	d := fns[2].FromBytes(data)
	got, err := cas.TranslateDigest(fns[2], d, fns[2])
	if err != nil {
		t.Fatalf("identity TranslateDigest: %v", err)
	}
	if want := d; got != want {
		t.Errorf("identity TranslateDigest = %v, want %v", got, want)
	}

	// Translate a blob that isn't stored.
	missing := digest.SHA256.FromBytes([]byte("never stored"))
	if _, err := cas.TranslateDigest(digest.SHA256, missing, fns[1]); err == nil {
		t.Errorf("TranslateDigest of missing blob: no error")
	}
}
