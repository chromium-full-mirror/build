// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	"context"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/path"
)

// DirCursor is a live, read-only handle to a recorded non-symlink directory
// in HashFS. It caches no match state; every lookup reads live HashFS
// directory tables and lock-free published entry metadata.
//
// MatchFile, HasReadyFile, and ChildDir only answer "known to match";
// returning false covers unloaded, missing, symlink, pending-digest, errored,
// and mismatched entries, so callers must fall back to HashFS.Entries or
// HashFS.Stat. A DirCursor pins the *directory it was resolved to: file-level
// updates under that directory are seen live, while replacing or force-deleting
// the directory itself is observed on the next lookup from an ancestor.
type DirCursor struct {
	d *directory
}

// Valid reports whether c points to a directory.
func (c DirCursor) Valid() bool {
	return c.d != nil
}

// LookupDirCursor resolves fulldir (a full path as returned by MakeFullpath)
// without crossing symlinks and returns a live DirCursor.
func (hfs *HashFS) LookupDirCursor(ctx context.Context, fulldir string) (DirCursor, bool) {
	e, fname, _, ok := hfs.directory.lookup(ctx, path.Path(fulldir))
	if !ok || e == nil || string(fname) != fulldir {
		return DirCursor{}, false
	}
	if e.metaState.Load() == metaReadyDir && !e.directory.isDetached() && !e.isAbsentDir() {
		return DirCursor{d: e.directory}, true
	}
	return DirCursor{}, false
}

// MatchFile reports whether direct child name (with precomputed
// h = path.HashName(name)) is already recorded as a non-symlink file with
// exact digest dg and executable bit isExec. Lock-free and allocation-free.
func (c DirCursor) MatchFile(name string, h uint32, dg digest.Digest, isExec bool) bool {
	if c.d == nil || c.d.isDetached() {
		return false
	}
	ce, ok := c.d.childHash(name, h)
	if !ok || c.d.isDetached() {
		return false
	}
	want := metaReadyFile
	if isExec {
		want = metaReadyFileExec
	}
	if ce.metaState.Load() != want {
		return false
	}
	return ce.d.SizeBytes == dg.SizeBytes && ce.d.Hash == dg.Hash
}

// MatchSymlink reports whether direct child name (with precomputed
// h = path.HashName(name)) is already recorded as a symlink to target. It
// compares the raw target as recorded, without resolving a target that
// escapes a root as HashFS.Entries does. Lock-free and allocation-free.
func (c DirCursor) MatchSymlink(name string, h uint32, target string) bool {
	if c.d == nil || c.d.isDetached() {
		return false
	}
	ce, ok := c.d.childHash(name, h)
	if !ok || c.d.isDetached() {
		return false
	}
	if ce.metaState.Load() != metaReadySymlink {
		return false
	}
	return ce.target == target
}

// ChildDir returns a live DirCursor for direct child directory name (with
// precomputed h = path.HashName(name)) if it is already recorded as a
// non-symlink directory with no error. Lock-free and allocation-free.
func (c DirCursor) ChildDir(name string, h uint32) (DirCursor, bool) {
	if c.d == nil || c.d.isDetached() {
		return DirCursor{}, false
	}
	ce, ok := c.d.childHash(name, h)
	if !ok || c.d.isDetached() {
		return DirCursor{}, false
	}
	if ce.metaState.Load() != metaReadyDir || ce.directory.isDetached() || ce.isAbsentDir() {
		return DirCursor{}, false
	}
	return DirCursor{d: ce.directory}, true
}

// ChildDirByName is like ChildDir, computing the hash of name.
func (c DirCursor) ChildDirByName(name string) (DirCursor, bool) {
	return c.ChildDir(name, path.HashName(name))
}

// HasReadyFile reports whether direct child name is already recorded as a
// non-symlink regular file with a known digest and no error. When
// requireSource is true, it also requires the entry to have no cmdhash
// (a source file, not a generated file). Lock-free and allocation-free.
func (c DirCursor) HasReadyFile(name string, requireSource bool) bool {
	if c.d == nil || c.d.isDetached() {
		return false
	}
	ce, ok := c.d.child(name)
	if !ok || c.d.isDetached() {
		return false
	}
	st := ce.metaState.Load()
	if st != metaReadyFile && st != metaReadyFileExec {
		return false
	}
	return !requireSource || len(ce.cmdhash) == 0
}
