// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	"strings"

	"go.chromium.org/build/siso/path"
)

// dirKey names the directory dir relative to root.
type dirKey struct {
	root, dir string
}

// clone returns a copy of k that doesn't keep alive the strings, such as a
// parsed depfile, that k's strings are slices of.
func (k dirKey) clone() dirKey {
	return dirKey{root: strings.Clone(k.root), dir: strings.Clone(k.dir)}
}

// cachedDir is the directory that dirLookup found for a dirKey while
// HashFS.refreshGen was gen, by walking only directories, no symlinks.
type cachedDir struct {
	gen uint64
	dir *directory
}

// dirKeyOf splits fname into the key of its directory under root and its
// base name, which is empty if fname ends with a slash.
func dirKeyOf(root string, fname path.Path) (dirKey, string) {
	dir, base := "", string(fname)
	if i := strings.LastIndexByte(base, '/'); i >= 0 {
		dir, base = base[:i], base[i+1:]
	}
	return dirKey{root: root, dir: dir}, base
}
