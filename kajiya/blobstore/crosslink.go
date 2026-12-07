// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blobstore

import (
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"
)

// canonicalFunction returns the first collision-resistant function in fns
// (or fns[0] if none) to back cross-function hardlinks without weak-hash
// collisions poisoning stronger functions.
func canonicalFunction(fns []digest.Function) digest.Function {
	for _, fn := range fns {
		switch fn.Value() {
		case repb.DigestFunction_SHA256, repb.DigestFunction_SHA384, repb.DigestFunction_SHA512,
			repb.DigestFunction_BLAKE3, repb.DigestFunction_SHA256TREE, repb.DigestFunction_VSO:
			return fn
		}
	}
	return fns[0]
}

// installAll stores a blob under every function in digests (which must
// include c.canonical) by materializing the canonical file once per content
// and hardlinking the remaining functions.
func (c *ContentAddressableStorage) installAll(digests map[digest.Function]digest.Digest, materialize func(dst string) error) error {
	// Create the canonical file unless it exists.
	canonical := c.canonical
	dc := digests[canonical]
	_, err, _ := c.putSyncer.Do(DigestKey(canonical, dc), func() (any, error) {
		if c.Has(canonical, dc) {
			return nil, nil
		}
		return nil, materialize(c.Path(canonical, dc))
	})
	if err != nil {
		return err
	}

	// Let a test hold every caller here, including those that shared another
	// caller's materialize call.
	if c.beforeLinkForTest != nil {
		c.beforeLinkForTest()
	}

	// Link the canonical file under the other functions, and remember the
	// blob's digests unless a colliding blob already occupied a link.
	allLinked, err := c.linkAll(digests, canonical)
	if err != nil {
		return err
	}
	if allLinked {
		c.translations.record(digests)
	}
	return nil
}

// installStaged moves the staged file at srcPath into the CAS under every
// function in digests, which must include the canonical function. It treats
// srcPath like Adopt does.
func (c *ContentAddressableStorage) installStaged(digests map[digest.Function]digest.Digest, srcPath string) error {
	// Install the blob. Concurrent callers for the same content share one
	// call, so at most one of their files gets moved.
	if err := c.installAll(digests, func(dst string) error {
		return c.installStagedAt(srcPath, dst)
	}); err != nil {
		return err
	}

	// Remove this caller's file unless the shared call moved it into the CAS.
	if err := os.Remove(srcPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// computeAllDigestsFromData returns the digest of data under every configured
// function, given its digest d under fn. It doesn't hash data under fn again.
func (c *ContentAddressableStorage) computeAllDigestsFromData(fn digest.Function, d digest.Digest, data []byte) map[digest.Function]digest.Digest {
	digests := make(map[digest.Function]digest.Digest, len(c.fns))
	digests[fn] = d
	for _, f := range c.fns {
		if f != fn {
			digests[f] = f.FromBytes(data)
		}
	}
	return digests
}

// hashOthersFromPath returns the digest of the file at path under every
// configured function, given its digest d under fn. It reads the file once to
// hash it under the other functions, and fails if the file's size differs
// from d's.
func (c *ContentAddressableStorage) hashOthersFromPath(fn digest.Function, d digest.Digest, path string) (map[digest.Function]digest.Digest, error) {
	// Find the functions that still need a digest.
	var others []digest.Function
	for _, f := range c.fns {
		if f != fn {
			others = append(others, f)
		}
	}

	// Hash the file under them, and add the known digest.
	digests, err := hashFileUnder(others, path, d.SizeBytes)
	if err != nil {
		return nil, err
	}
	digests[fn] = d
	return digests, nil
}

// hashFileUnder reads the file at path once and returns its digest under each
// of fns. size is the file's expected size, which GITSHA1 hashes into its
// header before the content; hashFileUnder fails if the file has another
// size.
func hashFileUnder(fns []digest.Function, path string, size int64) (map[digest.Function]digest.Digest, error) {
	// Create one hasher per function.
	hashers := make([]hash.Hash, len(fns))
	writers := make([]io.Writer, len(fns))
	for i, fn := range fns {
		hashers[i] = fn.NewContentHasher(size)
		writers[i] = hashers[i]
	}

	// Feed the file's content to all of them.
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	n, err := io.Copy(io.MultiWriter(writers...), f)
	if err != nil {
		return nil, err
	}
	if n != size {
		return nil, fmt.Errorf("%s has %d bytes, want %d", path, n, size)
	}

	// Collect the digests.
	digests := make(map[digest.Function]digest.Digest, len(fns))
	for i, fn := range fns {
		digests[fn] = digest.Digest{Hash: hex.EncodeToString(hashers[i].Sum(nil)), SizeBytes: size}
	}
	return digests, nil
}

// linkAll links the canonical file, stored under canonicalFn, under every
// other function in digests. It keeps files that already exist and reports
// whether every function points to the canonical inode.
func (c *ContentAddressableStorage) linkAll(digests map[digest.Function]digest.Digest, canonicalFn digest.Function) (bool, error) {
	srcPath := c.Path(canonicalFn, digests[canonicalFn])
	allLinked := true
	for fn, d := range digests {
		if fn == canonicalFn {
			continue
		}
		linked, err := c.ensureLink(fn, d, srcPath)
		if err != nil {
			return false, err
		}
		if !linked {
			allLinked = false
		}
	}
	return allLinked, nil
}

// ensureLink links srcPath into the CAS under (fn, d) unless a file is
// already there. It reports whether (fn, d) points to the same inode as
// srcPath (false when a distinct colliding blob already occupies the path).
func (c *ContentAddressableStorage) ensureLink(fn digest.Function, d digest.Digest, srcPath string) (bool, error) {
	dstPath := c.Path(fn, d)
	if linked, exists, err := sameExistingFile(srcPath, dstPath); err != nil {
		return false, err
	} else if exists {
		return linked, nil
	}
	res, err, shared := c.putSyncer.Do(DigestKey(fn, d), func() (any, error) {
		if linked, exists, err := sameExistingFile(srcPath, dstPath); err != nil {
			return false, err
		} else if exists {
			return linked, nil
		}
		err := os.Link(srcPath, dstPath)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return false, err
		}
		linked, _, err := sameExistingFile(srcPath, dstPath)
		return linked, err
	})
	if err != nil {
		return false, err
	}
	// A shared call may have been initiated by a colliding blob with a
	// different srcPath, so verify that dstPath matches this caller's inode.
	if shared {
		linked, _, err := sameExistingFile(srcPath, dstPath)
		return linked, err
	}
	return res.(bool), nil
}

// sameExistingFile reports whether dstPath exists and, if so, whether it is
// the same inode as srcPath.
func sameExistingFile(srcPath, dstPath string) (same, exists bool, err error) {
	dstFI, err := os.Stat(dstPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, false, nil
		}
		return false, false, err
	}
	srcFI, err := os.Stat(srcPath)
	if err != nil {
		return false, true, err
	}
	return os.SameFile(srcFI, dstFI), true, nil
}

// AllDigests returns the digest of (fn, d) under every configured function,
// answering from the translation cache when present and otherwise hashing the
// blob once, cross-linking missing functions, and caching the result.
func (c *ContentAddressableStorage) AllDigests(fn digest.Function, d digest.Digest) (map[digest.Function]digest.Digest, error) {
	// Return the known digest if no other function is configured.
	if len(c.fns) <= 1 {
		return map[digest.Function]digest.Digest{fn: d}, nil
	}

	// Answer from the cache if possible.
	if m, ok := c.translations.lookupAll(fn, d); ok {
		return m, nil
	}

	// Verify the blob exists with the expected size before reading it, so a
	// missing or wrong-size blob surfaces as *MissingBlobsError like every
	// other CAS read method.
	if _, err := c.Stat(fn, d); err != nil {
		return nil, err
	}

	// Hash the blob under the other functions.
	digests, err := c.hashOthersFromPath(fn, d, c.Path(fn, d))
	if err != nil {
		return nil, err
	}

	// Store it under all of them. The canonical file, if missing, is a link
	// of the stored blob.
	if err := c.installAll(digests, func(dst string) error {
		return c.LinkTo(fn, d, dst)
	}); err != nil {
		return nil, err
	}
	return digests, nil
}

// IngestFile moves the file at srcPath into the CAS under every configured
// digest function and returns its digest under each of them. It reads the
// file once, to hash it. It treats srcPath like Adopt does.
func (c *ContentAddressableStorage) IngestFile(srcPath string) (map[digest.Function]digest.Digest, error) {
	// Hash the file under every configured function.
	fi, err := os.Stat(srcPath)
	if err != nil {
		return nil, err
	}
	digests, err := hashFileUnder(c.fns, srcPath, fi.Size())
	if err != nil {
		return nil, err
	}

	// Store it under all of them.
	if err := c.installStaged(digests, srcPath); err != nil {
		return nil, err
	}
	return digests, nil
}
