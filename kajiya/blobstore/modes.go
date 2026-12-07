// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blobstore

import (
	"errors"
	"io/fs"
	"os"
	"runtime"

	"go.chromium.org/build/hashigo/digest"
)

// exeSuffix is appended to a blob's path to name its copy with mode 0755.
const exeSuffix = ".exe"

// unixModes is false on Windows, which has no Unix permission bits. The CAS
// gives its files no modes there.
const unixModes = runtime.GOOS != "windows"

// verifyBlobPath checks that the canonical blob at p exists with d.SizeBytes,
// returning *MissingBlobsError if missing or mismatched.
func verifyBlobPath(fn digest.Function, d digest.Digest, p string) error {
	fi, err := os.Lstat(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return &MissingBlobsError{Fn: fn, Blobs: []digest.Digest{d}}
		}
		return err
	}
	if fi.Size() != d.SizeBytes {
		return &MissingBlobsError{Fn: fn, Blobs: []digest.Digest{d}}
	}
	return nil
}

// InputPath returns a read-only path for blob (fn, d) with mode 0755 if
// executable is set (0644 otherwise, ignored on Windows), or *MissingBlobsError.
func (c *ContentAddressableStorage) InputPath(fn digest.Function, d digest.Digest, executable bool) (string, error) {
	// Ordinary inputs use the canonical blob directly.
	p := c.Path(fn, d)
	if !executable || !unixModes {
		if err := verifyBlobPath(fn, d, p); err != nil {
			return "", err
		}
		return p, nil
	}
	path := p + exeSuffix
	hasCopy := func() bool {
		fi, err := os.Lstat(path)
		return err == nil && fi.Mode().IsRegular() && fi.Size() == d.SizeBytes
	}
	if hasCopy() {
		return path, nil
	}

	// Verify the canonical blob and size before coalescing on path so callers
	// with mismatched sizes never share singleflight results with valid ones.
	if err := verifyBlobPath(fn, d, p); err != nil {
		return "", err
	}

	// Publish an executable copy, coalescing concurrent callers so no install
	// replaces a copy another caller is linking.
	_, err, _ := c.putSyncer.Do(path, func() (any, error) {
		if hasCopy() {
			return nil, nil
		}
		if err := installClone(p, path, 0o755); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil, &MissingBlobsError{Fn: fn, Blobs: []digest.Digest{d}}
			}
			return nil, err
		}
		return nil, nil
	})
	if err != nil {
		return "", err
	}
	return path, nil
}
