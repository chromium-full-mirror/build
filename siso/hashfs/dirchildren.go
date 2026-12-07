// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import "slices"

// maxSmallDir is the number of children up to which a directory keeps
// them in a slice rather than a map.
const maxSmallDir = 8

// dirChild is a child of a directory: an entry and its name.
type dirChild struct {
	name string
	e    *entry
}

// The methods below access the children of a directory, a map from name
// to *entry, under d.mu. They have the semantics of the sync.Map methods
// of the same kind, but keep the children in a slice, or in a map once
// there are more than maxSmallDir, so that a directory holds a couple of
// heap objects rather than a few per child for the GC to mark.
// d.mu is a leaf lock: nothing else is locked while it is held.

func (d *directory) childLocked(name string) (*entry, bool) {
	if d.large != nil {
		e, ok := d.large[name]
		return e, ok
	}
	for i := range d.small {
		if d.small[i].name == name {
			return d.small[i].e, true
		}
	}
	return nil, false
}

func (d *directory) storeChildLocked(name string, e *entry) {
	if d.large != nil {
		d.large[name] = e
		return
	}
	for i := range d.small {
		if d.small[i].name == name {
			d.small[i].e = e
			return
		}
	}
	if len(d.small) < maxSmallDir {
		d.small = append(d.small, dirChild{name: name, e: e})
		return
	}
	d.large = make(map[string]*entry, 2*maxSmallDir)
	for _, c := range d.small {
		d.large[c.name] = c.e
	}
	d.large[name] = e
	d.small = nil
}

func (d *directory) deleteChildLocked(name string) {
	if d.large != nil {
		delete(d.large, name)
		return
	}
	for i := range d.small {
		if d.small[i].name == name {
			d.small = slices.Delete(d.small, i, i+1)
			return
		}
	}
}

// child returns the child entry name, if any.
func (d *directory) child(name string) (*entry, bool) {
	d.mu.RLock()
	e, ok := d.childLocked(name)
	d.mu.RUnlock()
	return e, ok
}

// loadOrStoreChild returns the child entry name if present, with loaded
// true. Otherwise it stores and returns e, with loaded false.
func (d *directory) loadOrStoreChild(name string, e *entry) (actual *entry, loaded bool) {
	d.mu.RLock()
	actual, loaded = d.childLocked(name)
	d.mu.RUnlock()
	if loaded {
		return actual, true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if actual, loaded = d.childLocked(name); loaded {
		return actual, true
	}
	d.storeChildLocked(name, e)
	return e, false
}

// swapChild replaces the child entry name with newEntry if it is old, and
// reports whether it did.
func (d *directory) swapChild(name string, old, newEntry *entry) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if cur, ok := d.childLocked(name); !ok || cur != old {
		return false
	}
	d.storeChildLocked(name, newEntry)
	return true
}

// deleteChildIf deletes the child entry name if it is old, and reports
// whether it did.
func (d *directory) deleteChildIf(name string, old *entry) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if cur, ok := d.childLocked(name); !ok || cur != old {
		return false
	}
	d.deleteChildLocked(name)
	return true
}

// deleteChild deletes the child entry name.
func (d *directory) deleteChild(name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deleteChildLocked(name)
}

// children returns a snapshot of the children, in no particular order.
// Each was a child at some point during the call.
func (d *directory) children() []dirChild {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.large == nil {
		return slices.Clone(d.small)
	}
	cs := make([]dirChild, 0, len(d.large))
	for name, e := range d.large {
		cs = append(cs, dirChild{name: name, e: e})
	}
	return cs
}
