// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blobstore

import (
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io/fs"
	"log/slog"
	"os"
	"uuid"

	"go.chromium.org/build/hashigo/digest"
)

// DigestMismatchError represents an error where the actual digest differs from the expected digest during verification.
type DigestMismatchError struct {
	Actual   digest.Digest
	Expected digest.Digest
}

// Error returns a human-readable error message.
func (e *DigestMismatchError) Error() string {
	if e.Actual.Hash == "" {
		return fmt.Sprintf("size mismatch: got %d, want %d", e.Actual.SizeBytes, e.Expected.SizeBytes)
	}
	return fmt.Sprintf("hash mismatch: got %s, want %s", e.Actual, e.Expected)
}

// UploadTooLargeError represents an error where the uploaded blob is larger than the expected size.
type UploadTooLargeError struct {
	Actual   int64
	Expected int64
}

// Error returns a human-readable error message.
func (e *UploadTooLargeError) Error() string {
	return fmt.Sprintf("upload too large: got %d bytes, want %d bytes", e.Actual, e.Expected)
}

// ErrBlobExists is returned by NewUploadWriter if the CAS already contains the expected digest.
var ErrBlobExists = errors.New("blob already exists")

// UploadWriter is an io.WriteCloser that will add the written data as a new blob to the CAS if the calculated digest
// matches the given digest upon calling Close().
//
// UploadWriter stages the data in a temporary file. A caller ends every upload
// with Close or Discard, which remove that file unless Close moves it into the
// CAS.
type UploadWriter struct {
	fn             digest.Function
	expectedDigest digest.Digest

	cas    *ContentAddressableStorage
	file   *os.File
	path   string // The staging file's path, or "" once it is gone.
	hasher hash.Hash
	size   int64
}

// NewUploadWriter creates a new UploadWriter for the given digest. If the CAS already contains the digest,
// NewUploadWriter will return ErrBlobExists.
func (c *ContentAddressableStorage) NewUploadWriter(fn digest.Function, d digest.Digest, uploadID uuid.UUID) (*UploadWriter, error) {
	if c.Has(fn, d) {
		return nil, ErrBlobExists
	}

	// Build the hasher for the blob's digest function. For git-framing
	// functions this seeds the "blob <size>\0" header, so the streamed Write
	// calls only contribute raw content.
	hasher := fn.NewContentHasher(d.SizeBytes)

	// Stage the upload in a file of its own, because a client retries an
	// interrupted upload with the same ID, possibly before the interrupted
	// attempt has removed its file. The name starts with the upload ID only to
	// tell whose file it is.
	f, err := os.CreateTemp(c.tmpDir, uploadID.String()+"-")
	if err != nil {
		return nil, err
	}

	return &UploadWriter{
		fn:             fn,
		expectedDigest: d,
		cas:            c,
		file:           f,
		path:           f.Name(),
		hasher:         hasher,
	}, nil
}

// Discard abandons the upload and removes the staging file. It does nothing
// after Close or an earlier Discard, so a caller can defer it right after
// NewUploadWriter.
func (uw *UploadWriter) Discard() {
	// Close the staging file unless Close did.
	if uw.file != nil {
		if err := uw.file.Close(); err != nil {
			slog.Warn("failed to close temporary file", "path", uw.path, "error", err)
		}
		uw.file = nil
	}

	// Remove the staging file unless it is gone.
	if uw.path == "" {
		return
	}
	if err := os.Remove(uw.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("failed to remove temporary file", "path", uw.path, "error", err)
	}
	uw.path = ""
}

// Write writes the given data to the file and updates the hash and size.
// If the CAS already contains the expected digest, Write will return ErrBlobExists.
// Write keeps the staging file on error, for Close or Discard to remove.
func (uw *UploadWriter) Write(p []byte) (n int, err error) {
	if uw.file == nil {
		return 0, fs.ErrInvalid
	}

	if uw.cas.Has(uw.fn, uw.expectedDigest) {
		return 0, ErrBlobExists
	}

	n, err = uw.file.Write(p)
	if n > 0 {
		uw.hasher.Write(p[:n])
		uw.size += int64(n)
	}
	if err == nil && uw.size > uw.expectedDigest.SizeBytes {
		err = &UploadTooLargeError{Actual: uw.size, Expected: uw.expectedDigest.SizeBytes}
	}

	return n, err
}

// Close finishes the upload, verifies that the digest matches the expected value, and then moves the temporary file
// into the CAS. If any of this fails, Close removes the temporary file instead.
func (uw *UploadWriter) Close() (err error) {
	// Ensure that the writer can only be closed once.
	if uw.file == nil {
		return fs.ErrInvalid
	}

	// Remove the staging file if the upload fails.
	defer func() {
		if err != nil {
			uw.Discard()
		}
	}()

	// Close the staging file and verify its digest.
	err = uw.file.Close()
	uw.file = nil
	if err != nil {
		return err
	}
	if d := uw.digest(); d != uw.expectedDigest {
		return &DigestMismatchError{Actual: d, Expected: uw.expectedDigest}
	}

	// Move the staging file into the CAS. Once Adopt succeeds, the file is
	// gone from its staging path.
	if err := uw.cas.Adopt(uw.fn, uw.expectedDigest, uw.path); err != nil {
		return err
	}
	uw.path = ""
	return nil
}

// digest returns the digest of the data that has been written so far.
func (uw *UploadWriter) digest() digest.Digest {
	return digest.Digest{
		Hash:      hex.EncodeToString(uw.hasher.Sum(nil)),
		SizeBytes: uw.size,
	}
}
