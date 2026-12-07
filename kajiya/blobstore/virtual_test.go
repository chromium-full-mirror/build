// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blobstore

import (
	"testing"
	"testing/synctest"
	"time"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"
)

// TestVirtualPresenceEmptyBlobAlwaysPresent checks that the empty blob of
// the digest function is present in every view, including the view of an
// invocation that was never seen, and that no other size-0 digest is.
func TestVirtualPresenceEmptyBlobAlwaysPresent(t *testing.T) {
	blake3Fn, err := digest.Lookup(repb.DigestFunction_BLAKE3)
	if err != nil {
		t.Fatal(err)
	}
	v := NewVirtualPresence(t.Context())
	v.MarkPresent("inv-1", digest.SHA256, digest.SHA256.FromBytes([]byte("x")))
	for _, tc := range []struct {
		name string
		fn   digest.Function
		d    digest.Digest
		want bool
	}{
		{name: "sha256_empty", fn: digest.SHA256, d: digest.SHA256.Empty(), want: true},
		{name: "blake3_empty", fn: blake3Fn, d: blake3Fn.Empty(), want: true},
		{name: "other_function_empty", fn: digest.SHA256, d: blake3Fn.Empty(), want: false},
		{name: "size_0_with_content_hash", fn: digest.SHA256, d: digest.Digest{Hash: digest.SHA256.FromBytes([]byte("x")).Hash}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, invID := range []string{"inv-1", "never-seen"} {
				if got, want := v.Has(invID, tc.fn, tc.d), tc.want; got != want {
					t.Errorf("Has(%q, %v) = %t, want %t", invID, tc.d, got, want)
				}
			}
		})
	}
}

// TestVirtualPresenceMarkAndHas checks that exactly the marked blobs are
// present.
func TestVirtualPresenceMarkAndHas(t *testing.T) {
	v := NewVirtualPresence(t.Context())
	d1 := digest.SHA256.FromBytes([]byte("one"))
	d2 := digest.SHA256.FromBytes([]byte("two"))
	d3 := digest.SHA256.FromBytes([]byte("three"))

	v.MarkPresent("inv", digest.SHA256, d1, d2)
	for _, tc := range []struct {
		name string
		d    digest.Digest
		want bool
	}{
		{name: "first_marked", d: d1, want: true},
		{name: "second_marked", d: d2, want: true},
		{name: "unmarked", d: d3, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, want := v.Has("inv", digest.SHA256, tc.d), tc.want; got != want {
				t.Errorf("Has(%v) = %t, want %t", tc.d, got, want)
			}
		})
	}
}

// TestVirtualPresenceKeysByFunctionAndDigest checks that a marked blob is
// present only under its own digest function and size, also when another
// function or size has the same hash.
func TestVirtualPresenceKeysByFunctionAndDigest(t *testing.T) {
	blake3Fn, err := digest.Lookup(repb.DigestFunction_BLAKE3)
	if err != nil {
		t.Fatal(err)
	}
	v := NewVirtualPresence(t.Context())
	d := digest.SHA256.FromBytes([]byte("hello"))
	v.MarkPresent("inv", digest.SHA256, d)
	for _, tc := range []struct {
		name string
		fn   digest.Function
		d    digest.Digest
		want bool
	}{
		{name: "marked", fn: digest.SHA256, d: d, want: true},
		{name: "other_function", fn: blake3Fn, d: d, want: false},
		{name: "other_size", fn: digest.SHA256, d: digest.Digest{Hash: d.Hash, SizeBytes: d.SizeBytes + 1}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, want := v.Has("inv", tc.fn, tc.d), tc.want; got != want {
				t.Errorf("Has(%v, %v) = %t, want %t", tc.fn, tc.d, got, want)
			}
		})
	}
}

// TestVirtualPresencePerInvocationIsolation checks that a blob marked for
// one invocation is not present for another.
func TestVirtualPresencePerInvocationIsolation(t *testing.T) {
	v := NewVirtualPresence(t.Context())
	d := digest.SHA256.FromBytes([]byte("hello"))
	v.MarkPresent("inv-A", digest.SHA256, d)

	if got, want := v.Has("inv-A", digest.SHA256, d), true; got != want {
		t.Errorf("Has(inv-A) = %t, want %t", got, want)
	}
	if got, want := v.Has("inv-B", digest.SHA256, d), false; got != want {
		t.Errorf("Has(inv-B) = %t, want %t", got, want)
	}
}

// TestVirtualPresenceSweepDropsIdleViews checks that the sweeper drops the
// view of an invocation that wasn't seen for virtualPresenceTTL, and keeps
// the view of one that was seen since.
func TestVirtualPresenceSweepDropsIdleViews(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Mark a blob for one invocation, and later for another.
		v := NewVirtualPresence(t.Context())
		d := digest.SHA256.FromBytes([]byte("x"))
		v.MarkPresent("idle", digest.SHA256, d)
		time.Sleep(virtualPresenceTTL / 2)
		v.MarkPresent("recent", digest.SHA256, d)

		// Wait until the first sweep after the first view expired has run.
		time.Sleep(virtualPresenceTTL/2 + virtualPresenceSweepInterval + time.Second)

		// Check that only the second view is left.
		if got, want := v.Has("idle", digest.SHA256, d), false; got != want {
			t.Errorf("Has(idle) = %t, want %t", got, want)
		}
		if got, want := v.Has("recent", digest.SHA256, d), true; got != want {
			t.Errorf("Has(recent) = %t, want %t", got, want)
		}
	})
}
