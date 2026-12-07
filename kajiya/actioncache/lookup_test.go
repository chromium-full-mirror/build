// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package actioncache

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.chromium.org/build/hashigo/digest"
)

// newCacheForTest returns an ActionCache whose data directory and CAS are in
// temporary directories.
func newCacheForTest(t *testing.T) *ActionCache {
	t.Helper()
	ac, err := New(t.Context(), t.TempDir(), newTestCAS(t))
	if err != nil {
		t.Fatalf("actioncache.New: %v", err)
	}
	return ac
}

// testDigest returns a syntactically valid digest derived from s.
func testDigest(s string) digest.Digest {
	return digest.SHA256.FromBytes([]byte(s))
}

// TestAddLookup_Order checks that Lookup returns the digests added to a key
// newest first, each digest once at the position of its latest addition.
func TestAddLookup_Order(t *testing.T) {
	a, b, c := testDigest("a"), testDigest("b"), testDigest("c")
	for _, tc := range []struct {
		name string
		adds []digest.Digest
		want []digest.Digest
	}{
		{name: "single", adds: []digest.Digest{a}, want: []digest.Digest{a}},
		{name: "newest_first", adds: []digest.Digest{a, b, c}, want: []digest.Digest{c, b, a}},
		{name: "readd_moves_to_front", adds: []digest.Digest{a, b, a}, want: []digest.Digest{a, b}},
		{name: "readd_newest_is_noop", adds: []digest.Digest{a, a, a}, want: []digest.Digest{a}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Add the digests in order.
			ac := newCacheForTest(t)
			for _, d := range tc.adds {
				if err := ac.AddLookup(digest.SHA256, "some-key", d); err != nil {
					t.Fatalf("AddLookup: %v", err)
				}
			}

			// Check the entries.
			got, err := ac.Lookup(digest.SHA256, "some-key")
			if err != nil {
				t.Fatalf("Lookup: %v", err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("Lookup = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestLookup_UnknownKey checks that Lookup of a key that was never added
// fails with fs.ErrNotExist.
func TestLookup_UnknownKey(t *testing.T) {
	ac := newCacheForTest(t)

	_, err := ac.Lookup(digest.SHA256, "no-such-key")
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Lookup error = %v, want fs.ErrNotExist", err)
	}
}

// TestAddLookup_CapEvictsOldest checks that adding one digest more than
// maxLookupEntries to a key evicts the oldest one.
func TestAddLookup_CapEvictsOldest(t *testing.T) {
	// Add one digest more than the cap.
	ac := newCacheForTest(t)
	for i := range maxLookupEntries + 1 {
		if err := ac.AddLookup(digest.SHA256, "some-key", testDigest(fmt.Sprint(i))); err != nil {
			t.Fatalf("AddLookup: %v", err)
		}
	}

	// Check that the newest digest is first and the oldest one is gone.
	got, err := ac.Lookup(digest.SHA256, "some-key")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if gotLen, want := len(got), maxLookupEntries; gotLen != want {
		t.Fatalf("len(Lookup) = %d, want %d", gotLen, want)
	}
	if gotFirst, want := got[0], testDigest(fmt.Sprint(maxLookupEntries)); gotFirst != want {
		t.Errorf("Lookup[0] = %v, want %v", gotFirst, want)
	}
	if oldest := testDigest("0"); slices.Contains(got, oldest) {
		t.Errorf("Lookup still contains evicted oldest entry %v", oldest)
	}
}

// TestAddLookup_KeysAreIndependent checks that keys don't share entries,
// including keys that are unsafe as file names.
func TestAddLookup_KeysAreIndependent(t *testing.T) {
	// Add a different digest to each key.
	ac := newCacheForTest(t)
	keys := map[string]digest.Digest{
		"key one\nwith newline": testDigest("a"),
		"../../../etc/passwd":   testDigest("b"),
	}
	for key, d := range keys {
		if err := ac.AddLookup(digest.SHA256, key, d); err != nil {
			t.Fatalf("AddLookup(%q): %v", key, err)
		}
	}

	// Check that each key holds only its own digest.
	for key, d := range keys {
		got, err := ac.Lookup(digest.SHA256, key)
		if err != nil {
			t.Fatalf("Lookup(%q): %v", key, err)
		}
		if want := []digest.Digest{d}; !slices.Equal(got, want) {
			t.Errorf("Lookup(%q) = %v, want %v", key, got, want)
		}
	}
}

// TestAddLookup_ConcurrentDistinctDigests verifies that concurrent AddLookup
// calls for the same key do not lose digests: every caller's digest must be
// present in the entry list afterwards.
func TestAddLookup_ConcurrentDistinctDigests(t *testing.T) {
	// Add as many distinct digests to one key at once as the cap allows, so
	// that none is evicted.
	ac := newCacheForTest(t)
	const n = maxLookupEntries
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Go(func() {
			<-start
			errs[i] = ac.AddLookup(digest.SHA256, "key", testDigest(fmt.Sprintf("action-%d", i)))
		})
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("AddLookup(%d): %v", i, err)
		}
	}

	// Check that every digest is in the key's entries.
	got, err := ac.Lookup(digest.SHA256, "key")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	for i := range n {
		if d := testDigest(fmt.Sprintf("action-%d", i)); !slices.Contains(got, d) {
			t.Errorf("digest %d (%s) missing from lookup entries", i, d.Hash)
		}
	}
}

// TestParseLookupEntries_SkipsMalformedLines checks that parseLookupEntries
// returns the well-formed entries of a file in order and skips the others.
func TestParseLookupEntries_SkipsMalformedLines(t *testing.T) {
	a, b := testDigest("a"), testDigest("b")
	lines := []string{
		fmt.Sprintf("%s %d", a.Hash, a.SizeBytes),
		"no-size-field",
		a.Hash + " not-a-number",
		a.Hash + " -1",
		"abcd 3",
		"",
		fmt.Sprintf("%s %d", b.Hash, b.SizeBytes),
	}
	buf := []byte(strings.Join(lines, "\n") + "\n")

	if got, want := parseLookupEntries(digest.SHA256, buf), []digest.Digest{a, b}; !slices.Equal(got, want) {
		t.Errorf("parseLookupEntries = %v, want %v", got, want)
	}
}

// TestCleanLookupRoot_CanceledContext checks that cleanLookupRoot stops early
// when ctx is canceled.
func TestCleanLookupRoot_CanceledContext(t *testing.T) {
	dir := t.TempDir()
	stray := filepath.Join(dir, "tmp-file.tmp")
	if err := os.WriteFile(stray, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := cleanLookupRoot(ctx, dir, digest.SHA256.HexLen()); !errors.Is(err, context.Canceled) {
		t.Errorf("cleanLookupRoot(canceled) = %v, want context.Canceled", err)
	}
}
