// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	"context"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/path"
)

// DirChild is one expected direct child of a directory, for MatchDir.
type DirChild struct {
	// Name is the base name.
	Name string
	// Digest is the expected content of a file. Zero for a directory.
	Digest digest.Digest
	// IsExecutable is the expected executable bit of a file.
	IsExecutable bool
}

// DirCursor is a live, read-only handle to a recorded non-symlink directory
// in HashFS. It caches no match state; every lookup reads live HashFS
// directory tables and lock-free published entry metadata.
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
	if e.metaState.Load() == metaReadyDir {
		return DirCursor{d: e.directory}, true
	}
	return DirCursor{}, false
}

// MatchFile reports whether direct child name (with precomputed
// h = path.HashName(name)) is already recorded as a non-symlink file with
// exact digest dg and executable bit isExec. Lock-free and allocation-free.
func (c DirCursor) MatchFile(name string, h uint32, dg digest.Digest, isExec bool) bool {
	ce, ok := c.d.childHash(name, h)
	if !ok {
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

// ChildDir returns a live DirCursor for direct child directory name (with
// precomputed h = path.HashName(name)) if it is already recorded as a
// non-symlink directory with no error. Lock-free and allocation-free.
func (c DirCursor) ChildDir(name string, h uint32) (DirCursor, bool) {
	ce, ok := c.d.childHash(name, h)
	if !ok {
		return DirCursor{}, false
	}
	if ce.metaState.Load() != metaReadyDir {
		return DirCursor{}, false
	}
	return DirCursor{d: ce.directory}, true
}

// MatchDir reports whether every child in want is recorded directly under
// the directory fulldir, a full path as returned by MakeFullpath: a file
// with exactly the given digest and executable bit, or a directory.
func (hfs *HashFS) MatchDir(ctx context.Context, fulldir string, want []DirChild) bool {
	cur, ok := hfs.LookupDirCursor(ctx, fulldir)
	if !ok {
		return false
	}
	for _, w := range want {
		h := path.HashName(w.Name)
		if w.Digest.IsZero() {
			if _, ok := cur.ChildDir(w.Name, h); !ok {
				return false
			}
			continue
		}
		if !cur.MatchFile(w.Name, h, w.Digest, w.IsExecutable) {
			return false
		}
	}
	return true
}
