// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blobstore

import (
	"slices"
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
	v := NewVirtualPresence(t.Context(), false)
	v.MarkPresent("inv-1", "", digest.SHA256, digest.SHA256.FromBytes([]byte("x")))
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
				if got, want := v.Has(invID, "", tc.fn, tc.d), tc.want; got != want {
					t.Errorf("Has(%q, %v) = %t, want %t", invID, tc.d, got, want)
				}
			}
		})
	}
}

// TestVirtualPresenceMarkAndHas checks that exactly the marked blobs are
// present.
func TestVirtualPresenceMarkAndHas(t *testing.T) {
	v := NewVirtualPresence(t.Context(), false)
	d1 := digest.SHA256.FromBytes([]byte("one"))
	d2 := digest.SHA256.FromBytes([]byte("two"))
	d3 := digest.SHA256.FromBytes([]byte("three"))

	v.MarkPresent("inv", "", digest.SHA256, d1, d2)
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
			if got, want := v.Has("inv", "", digest.SHA256, tc.d), tc.want; got != want {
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
	v := NewVirtualPresence(t.Context(), false)
	d := digest.SHA256.FromBytes([]byte("hello"))
	v.MarkPresent("inv", "", digest.SHA256, d)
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
			if got, want := v.Has("inv", "", tc.fn, tc.d), tc.want; got != want {
				t.Errorf("Has(%v, %v) = %t, want %t", tc.fn, tc.d, got, want)
			}
		})
	}
}

// TestVirtualPresencePerInvocationIsolation checks that a blob marked for
// one invocation is not present for another.
func TestVirtualPresencePerInvocationIsolation(t *testing.T) {
	v := NewVirtualPresence(t.Context(), false)
	d := digest.SHA256.FromBytes([]byte("hello"))
	v.MarkPresent("inv-A", "", digest.SHA256, d)

	if got, want := v.Has("inv-A", "", digest.SHA256, d), true; got != want {
		t.Errorf("Has(inv-A) = %t, want %t", got, want)
	}
	if got, want := v.Has("inv-B", "", digest.SHA256, d), false; got != want {
		t.Errorf("Has(inv-B) = %t, want %t", got, want)
	}
}

// TestVirtualPresenceInstanceNames checks that the instance names of an
// invocation share its view by default, and have views of their own with
// instance isolation, in which the empty instance name is one more name.
func TestVirtualPresenceInstanceNames(t *testing.T) {
	for _, tc := range []struct {
		name             string
		isolateInstances bool
		wantOther        bool
	}{
		{name: "shared", isolateInstances: false, wantOther: true},
		{name: "isolated", isolateInstances: true, wantOther: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Mark a blob under one instance name.
			v := NewVirtualPresence(t.Context(), tc.isolateInstances)
			d := digest.SHA256.FromBytes([]byte("hello"))
			v.MarkPresent("inv", "instance-a", digest.SHA256, d)

			// Check where it is present.
			for _, c := range []struct {
				instance string
				want     bool
			}{
				{instance: "instance-a", want: true},
				{instance: "instance-b", want: tc.wantOther},
				{instance: "", want: tc.wantOther},
			} {
				if got, want := v.Has("inv", c.instance, digest.SHA256, d), c.want; got != want {
					t.Errorf("Has(inv, %q) = %t, want %t", c.instance, got, want)
				}
			}
			if got, want := v.Has("other-inv", "instance-a", digest.SHA256, d), false; got != want {
				t.Errorf("Has(other-inv, instance-a) = %t, want %t", got, want)
			}
		})
	}
}

// TestVirtualPresenceSweepDropsIdleViews checks that the sweeper drops the
// view of an invocation that wasn't seen for virtualPresenceTTL, and keeps
// the view of one that was seen since.
func TestVirtualPresenceSweepDropsIdleViews(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Mark a blob for one invocation, and later for another.
		v := NewVirtualPresence(t.Context(), false)
		d := digest.SHA256.FromBytes([]byte("x"))
		v.MarkPresent("idle", "", digest.SHA256, d)
		time.Sleep(virtualPresenceTTL / 2)
		v.MarkPresent("recent", "", digest.SHA256, d)

		// Wait until the first sweep after the first view expired has run.
		time.Sleep(virtualPresenceTTL/2 + virtualPresenceSweepInterval + time.Second)

		// Check that only the second view is left.
		if got, want := v.Has("idle", "", digest.SHA256, d), false; got != want {
			t.Errorf("Has(idle) = %t, want %t", got, want)
		}
		if got, want := v.Has("recent", "", digest.SHA256, d), true; got != want {
			t.Errorf("Has(recent) = %t, want %t", got, want)
		}
	})
}

// TestVirtualPresenceBatchMethods checks FilterMissing, hasKeys, and
// markPresentKeys, including fn.Empty(), empty invocation IDs, and isolation.
func TestVirtualPresenceBatchMethods(t *testing.T) {
	blake3Fn, err := digest.Lookup(repb.DigestFunction_BLAKE3)
	if err != nil {
		t.Fatal(err)
	}
	d1 := digest.SHA256.FromBytes([]byte("one"))
	d2 := digest.SHA256.FromBytes([]byte("two"))
	d3 := blake3Fn.FromBytes([]byte("three"))
	badZero := digest.Digest{Hash: d1.Hash, SizeBytes: 0}

	// FilterMissing on an unseen invocation and empty slice returns all
	// non-empty digests without creating a view.
	v := NewVirtualPresence(t.Context(), true)
	if got := v.FilterMissing("unseen", "inst-a", digest.SHA256, nil); len(got) != 0 {
		t.Errorf("FilterMissing(nil) = %v, want empty", got)
	}
	gotMissing := v.FilterMissing("unseen", "inst-a", digest.SHA256, []digest.Digest{
		digest.SHA256.Empty(), d1, badZero, d2,
	})
	if want := []digest.Digest{d1, badZero, d2}; !slices.Equal(gotMissing, want) {
		t.Errorf("FilterMissing(unseen) = %v, want %v", gotMissing, want)
	}
	if len(v.invs) != 0 {
		t.Errorf("FilterMissing on unseen invocation created %d views, want 0", len(v.invs))
	}

	// Mark a subset under the empty invocation ID and verify FilterMissing and
	// instance isolation.
	v.MarkPresent("", "inst-a", digest.SHA256, d1, digest.SHA256.Empty())
	gotMissing = v.FilterMissing("", "inst-a", digest.SHA256, []digest.Digest{
		digest.SHA256.Empty(), d1, badZero, d2,
	})
	if want := []digest.Digest{badZero, d2}; !slices.Equal(gotMissing, want) {
		t.Errorf("FilterMissing(empty inv, inst-a) = %v, want %v", gotMissing, want)
	}
	gotMissing = v.FilterMissing("", "inst-b", digest.SHA256, []digest.Digest{
		digest.SHA256.Empty(), d1, d2,
	})
	if want := []digest.Digest{d1, d2}; !slices.Equal(gotMissing, want) {
		t.Errorf("FilterMissing(empty inv, inst-b) = %v, want %v", gotMissing, want)
	}

	// markPresentKeys and hasKeys handle mixed digest functions and empty blobs
	// in a single batch.
	keys := []blobKey{
		{digest.SHA256, digest.SHA256.Empty()},
		{digest.SHA256, d1},
		{digest.SHA256, d2},
		{blake3Fn, blake3Fn.Empty()},
		{blake3Fn, d3},
		{digest.SHA256, badZero},
	}
	if got, want := v.hasKeys("inv-mix", "inst-a", keys), []bool{true, false, false, true, false, false}; !slices.Equal(got, want) {
		t.Errorf("hasKeys before mark = %v, want %v", got, want)
	}
	v.markPresentKeys("inv-mix", "inst-a", []blobKey{
		{digest.SHA256, d1},
		{blake3Fn, d3},
		{digest.SHA256, badZero},
	})
	if got, want := v.hasKeys("inv-mix", "inst-a", keys), []bool{true, true, false, true, true, false}; !slices.Equal(got, want) {
		t.Errorf("hasKeys after mark (inst-a) = %v, want %v", got, want)
	}
	if got, want := v.hasKeys("inv-mix", "inst-b", keys), []bool{true, false, false, true, false, false}; !slices.Equal(got, want) {
		t.Errorf("hasKeys after mark (inst-b) = %v, want %v", got, want)
	}
}
