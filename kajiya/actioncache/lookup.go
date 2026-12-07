// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package actioncache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/fileio"
)

// maxLookupEntries caps how many action digests one lookup key can hold.
// Adding beyond the cap evicts the oldest entry.
const maxLookupEntries = 32

// lookupPath returns the on-disk path of the entry file for a lookup key.
// The key is an arbitrary string, so it is hashed with fn to get a
// filesystem-safe name that fits the standard storage layout.
func (c *ActionCache) lookupPath(fn digest.Function, key string) string {
	dir, ok := c.lookupRoots[fn]
	if !ok {
		dir = filepath.Join(c.dataDir, "acmap", fn.String())
	}
	hash := fn.FromBytes([]byte(key)).Hash
	if c.sharded {
		return filepath.Join(dir, hash[:2], hash)
	}
	return filepath.Join(dir, hash)
}

// lookupLock returns the striped RWMutex guarding the entry file at p.
func (c *ActionCache) lookupLock(p string) *sync.RWMutex {
	h := fnv.New32a()
	h.Write([]byte(p))
	return &c.lookupLocks[h.Sum32()%uint32(len(c.lookupLocks))]
}

// cleanLookupRoot deletes stray temporary files left behind under root
// from an interrupted AddLookup write, stopping early if ctx is canceled.
func cleanLookupRoot(ctx context.Context, root string, hexLen int) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		_, err = blobstore.SkipStrayFile(path, d.Name(), hexLen)
		return err
	})
}

// Lookup returns the action digests associated with key, newest first. The
// returned error wraps fs.ErrNotExist if the key is unknown. It is safe to
// call concurrently with AddLookup.
func (c *ActionCache) Lookup(fn digest.Function, key string) ([]digest.Digest, error) {
	p := c.lookupPath(fn, key)
	lock := c.lookupLock(p)
	lock.RLock()
	buf, err := os.ReadFile(p)
	lock.RUnlock()
	if err != nil {
		return nil, err
	}
	return parseLookupEntries(fn, buf), nil
}

// AddLookup adds actionDigest to the front of key's entries, or moves it
// there if key already lists it. A key keeps at most maxLookupEntries entries
// and drops the oldest. AddLookup is safe for concurrent use, and concurrent
// calls for the same key don't lose each other's updates.
func (c *ActionCache) AddLookup(fn digest.Function, key string, actionDigest digest.Digest) error {
	// Serialize read-modify-write cycles of the same entry file with a
	// striped RWMutex. Don't use singleflight here: merged callers would
	// share one result and drop their own digests.
	p := c.lookupPath(fn, key)
	lock := c.lookupLock(p)
	lock.Lock()
	defer lock.Unlock()

	// Read the current entries; an unknown key has none.
	buf, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	entries := parseLookupEntries(fn, buf)

	// Move actionDigest to the front and evict what exceeds the cap.
	if len(entries) > 0 && entries[0] == actionDigest {
		return nil
	}
	entries = slices.DeleteFunc(entries, func(d digest.Digest) bool { return d == actionDigest })
	entries = slices.Insert(entries, 0, actionDigest)
	entries = entries[:min(len(entries), maxLookupEntries)]

	// Replace the file atomically while holding the write lock, which also
	// prevents concurrent Lookup reads from failing rename on Windows.
	return fileio.WriteFile(p, formatLookupEntries(entries), 0o600)
}

// parseLookupEntries parses an entry file: one "<hash> <sizeBytes>" per line,
// newest first. Malformed lines are skipped with a warning so one bad line
// cannot poison the whole key.
func parseLookupEntries(fn digest.Function, buf []byte) []digest.Digest {
	var entries []digest.Digest
	for line := range bytes.Lines(buf) {
		line = bytes.TrimRight(line, "\n")
		if len(line) == 0 {
			continue
		}
		d, err := parseLookupEntry(fn, line)
		if err != nil {
			slog.Warn("skipping malformed action lookup entry", "line", string(line), "error", err)
			continue
		}
		entries = append(entries, d)
	}
	return entries
}

// parseLookupEntry parses one "<hash> <sizeBytes>" line.
func parseLookupEntry(fn digest.Function, line []byte) (digest.Digest, error) {
	hash, sizeStr, ok := bytes.Cut(line, []byte(" "))
	if !ok {
		return digest.Digest{}, errors.New("no size field")
	}
	size, err := strconv.ParseInt(string(sizeStr), 10, 64)
	if err != nil {
		return digest.Digest{}, err
	}
	return fn.Validate(string(hash), size)
}

// formatLookupEntries renders the entry list back into the on-disk format.
func formatLookupEntries(entries []digest.Digest) []byte {
	var b bytes.Buffer
	for _, d := range entries {
		fmt.Fprintf(&b, "%s %d\n", d.Hash, d.SizeBytes)
	}
	return b.Bytes()
}
