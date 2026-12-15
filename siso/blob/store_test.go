// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blob

import (
	"context"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"go.chromium.org/build/hashigo/digest"
)

func TestStore(t *testing.T) {
	cmpOpts := []cmp.Option{
		cmp.AllowUnexported(Data{}),
		cmp.AllowUnexported(byteSource{}),
	}

	ds := NewStore()
	d1 := FromBytes(digest.SHA256, "123", []byte{1, 2, 3})
	dg1 := d1.Digest()

	// It should fail because the Data is not set yet.
	_, ok := ds.Get(dg1)
	if ok {
		t.Errorf("ds.Get(%v) = _, true, want false", dg1)
	}

	// Set the 1st data.
	ds.Set(d1)

	// This time, it should be able to retrieve the stored Data.
	dGot, ok := ds.Get(dg1)
	if !ok {
		t.Errorf("ds.Get(%v) = _, false, want true", dg1)
	}
	if diff := cmp.Diff(d1, dGot, cmpOpts...); diff != "" {
		t.Errorf("ds.Get(%v): diff -want +got:\n%s", dg1, diff)
	}
	sGot, ok := ds.GetSource(dg1)
	if !ok {
		t.Errorf("ds.GetSource(%v) = _, false, want true", dg1)
	}
	if diff := cmp.Diff(d1.source, sGot, cmpOpts...); diff != "" {
		t.Errorf("ds.GetSource(%v): diff -want +got:\n%s", dg1, diff)
	}

	// Set the 2nd data.
	d2 := FromBytes(digest.SHA256, "abc", []byte("abc"))
	dg2 := d2.Digest()
	ds.Set(d2)

	// check size
	sizeGot := ds.Size()
	sizeWant := 2
	if sizeGot != sizeWant {
		t.Errorf("ds.Size() = %d, want %d", sizeGot, sizeWant)
	}

	// list digests
	listGot := ds.List()
	listWant := []digest.Digest{dg1, dg2}
	ignoreOrder := cmpopts.SortSlices(func(x, y digest.Digest) bool { return x.String() < y.String() })
	if diff := cmp.Diff(listWant, listGot, ignoreOrder); diff != "" {
		t.Errorf("ds.List(): diff -want +got:\n%s", diff)
	}
}

type fakePersisterSource struct {
	Data
	calls int
}

func (f *fakePersisterSource) Persist(context.Context) {
	f.calls++
}

func TestStore_PersistMultipleSameDigest(t *testing.T) {
	ds := NewStore()
	base := FromBytes(digest.SHA256, "shared", []byte("same content"))
	dg := base.Digest()

	p1 := &fakePersisterSource{Data: base}
	p2 := &fakePersisterSource{Data: base}
	ds.Set(NewData(p1, dg))
	ds.Set(NewData(p2, dg))
	// Overwrite with a non-persister source of the same digest; both
	// previously registered persisters must still be notified.
	ds.Set(base)

	ds.Persist(t.Context(), dg)
	if p1.calls != 1 {
		t.Errorf("p1.calls = %d; want 1", p1.calls)
	}
	if p2.calls != 1 {
		t.Errorf("p2.calls = %d; want 1", p2.calls)
	}
}

func TestStore_PersistDeleteClearsPersisters(t *testing.T) {
	ds := NewStore()
	base := FromBytes(digest.SHA256, "del", []byte("deleted content"))
	dg := base.Digest()

	p := &fakePersisterSource{Data: base}
	ds.Set(NewData(p, dg))
	ds.Delete(dg)

	ds.Persist(t.Context(), dg)
	if p.calls != 0 {
		t.Errorf("p.calls = %d after Delete; want 0", p.calls)
	}
}
