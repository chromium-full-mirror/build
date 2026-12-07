// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	"fmt"
	"slices"
	"sync"
	"testing"
)

func TestDirectoryChildren(t *testing.T) {
	var d directory
	names := func() []string {
		var ns []string
		for _, c := range d.children() {
			ns = append(ns, c.name)
		}
		slices.Sort(ns)
		return ns
	}
	// Up to maxSmallDir children in small, then in large.
	var want []string
	es := make(map[string]*entry)
	for i := range 2 * maxSmallDir {
		name := fmt.Sprintf("f%02d", i)
		e := &entry{}
		es[name] = e
		if got, loaded := d.loadOrStoreChild(name, e); got != e || loaded {
			t.Fatalf("loadOrStoreChild(%q)=%p, %t; want %p, false", name, got, loaded, e)
		}
		if got, loaded := d.loadOrStoreChild(name, &entry{}); got != e || !loaded {
			t.Fatalf("loadOrStoreChild(%q) again=%p, %t; want %p, true", name, got, loaded, e)
		}
		want = append(want, name)
		if large := i >= maxSmallDir; (d.large != nil) != large || (d.small != nil) == large {
			t.Fatalf("after %d children: small=%d large=%v; want large=%t", i+1, len(d.small), d.large != nil, large)
		}
		if diff := slices.Compare(names(), want); diff != 0 {
			t.Fatalf("children()=%q; want %q", names(), want)
		}
	}
	for name, e := range es {
		if got, ok := d.child(name); got != e || !ok {
			t.Errorf("child(%q)=%p, %t; want %p, true", name, got, ok, e)
		}
	}
	if _, ok := d.child("missing"); ok {
		t.Errorf(`child("missing"): ok=true; want false`)
	}
}

func TestDirectoryChildrenSwapDelete(t *testing.T) {
	for _, n := range []int{1, maxSmallDir, 2 * maxSmallDir} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			var d directory
			for i := range n {
				d.loadOrStoreChild(fmt.Sprintf("f%d", i), &entry{})
			}
			old, _ := d.child("f0")
			e := &entry{}
			if d.swapChild("f0", e, e) {
				t.Errorf("swapChild(f0, wrong old) = true; want false")
			}
			if d.swapChild("missing", nil, e) {
				t.Errorf("swapChild(missing) = true; want false")
			}
			if !d.swapChild("f0", old, e) {
				t.Errorf("swapChild(f0, old) = false; want true")
			}
			if got, _ := d.child("f0"); got != e {
				t.Errorf("child(f0)=%p after swap; want %p", got, e)
			}
			if d.deleteChildIf("f0", old) {
				t.Errorf("deleteChildIf(f0, old) = true; want false")
			}
			if !d.deleteChildIf("f0", e) {
				t.Errorf("deleteChildIf(f0, e) = false; want true")
			}
			if _, ok := d.child("f0"); ok {
				t.Errorf("child(f0) after deleteChildIf: ok=true; want false")
			}
			if n > 1 {
				d.deleteChild("f1")
				if _, ok := d.child("f1"); ok {
					t.Errorf("child(f1) after deleteChild: ok=true; want false")
				}
			}
			d.deleteChild("missing")
			if got, want := len(d.children()), max(n-2, 0); got != want {
				t.Errorf("len(children())=%d; want %d", got, want)
			}
			for _, c := range d.children() {
				if c.e == nil {
					t.Errorf("children() has nil entry for %q", c.name)
				}
			}
		})
	}
}

// TestDirectoryChildrenConcurrent runs the operations concurrently, to
// check, with -race, that they're safe, and that loadOrStoreChild agrees
// on one entry per name.
func TestDirectoryChildrenConcurrent(t *testing.T) {
	var d directory
	const names = 64
	const goroutines = 8
	got := make([][names]*entry, goroutines)
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Go(func() {
			for i := range names {
				name := fmt.Sprintf("f%d", i)
				e, _ := d.loadOrStoreChild(name, &entry{})
				got[g][i] = e
				d.child(name)
				d.children()
			}
		})
	}
	wg.Wait()
	for i := range names {
		want, _ := d.child(fmt.Sprintf("f%d", i))
		for g := range goroutines {
			if got[g][i] != want {
				t.Errorf("goroutine %d got %p for f%d; want %p", g, got[g][i], i, want)
			}
		}
	}

	// Concurrent swaps of a name: each succeeds only from the entry it
	// read.
	var swaps sync.WaitGroup
	for range goroutines {
		swaps.Go(func() {
			for range 100 {
				old, _ := d.child("f0")
				d.swapChild("f0", old, &entry{})
				d.deleteChildIf("f1", nil)
			}
		})
	}
	swaps.Wait()
	if e, ok := d.child("f0"); !ok || e == nil {
		t.Errorf("child(f0)=%p, %t; want an entry", e, ok)
	}
}
