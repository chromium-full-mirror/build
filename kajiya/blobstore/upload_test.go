// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blobstore

import (
	"os"
	"testing"
	"uuid"

	"go.chromium.org/build/hashigo/digest"
)

// TestUploadWriterRemovesStagingFile checks that an UploadWriter leaves no
// staging file behind once its upload ends with Discard or Close, whether
// Close succeeds or not, and that a Discard after Close keeps the blob.
func TestUploadWriterRemovesStagingFile(t *testing.T) {
	data := []byte("upload me")
	d := digest.SHA256.FromBytes(data)
	for _, tc := range []struct {
		name       string
		write      []byte
		close      bool
		wantStored bool
	}{
		{name: "discard_mid_upload", write: data[:4]},
		{name: "close_with_wrong_content", write: []byte("UPLOAD ME"), close: true},
		{name: "close", write: data, close: true, wantStored: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Write the data to an UploadWriter.
			cas := newCAS(t)
			uw, err := cas.NewUploadWriter(digest.SHA256, d, uuid.New())
			if err != nil {
				t.Fatalf("NewUploadWriter: %v", err)
			}
			if _, err := uw.Write(tc.write); err != nil {
				t.Fatalf("Write: %v", err)
			}

			// End the upload.
			if tc.close {
				err := uw.Close()
				if got, want := err != nil, !tc.wantStored; got != want {
					t.Errorf("Close error = %v, want error: %t", err, want)
				}
			} else {
				uw.Discard()
			}

			// Check the staging directory and the CAS, also after a Discard,
			// which does nothing once the upload has ended.
			for _, when := range []string{"after the upload ended", "after a later Discard"} {
				entries, err := os.ReadDir(cas.tmpDir)
				if err != nil {
					t.Fatalf("ReadDir: %v", err)
				}
				if got, want := len(entries), 0; got != want {
					t.Errorf("%s: got %d staging files, want %d", when, got, want)
				}
				if got, want := cas.Has(digest.SHA256, d), tc.wantStored; got != want {
					t.Errorf("%s: Has = %t, want %t", when, got, want)
				}
				uw.Discard()
			}
		})
	}
}

// TestUploadWriterSameUploadID checks that two attempts of an upload with the
// same upload ID stage the data in files of their own, so that the second can
// start before the first ends, and discarding the first doesn't keep the
// second from storing the blob.
func TestUploadWriterSameUploadID(t *testing.T) {
	// Start two attempts of the same upload.
	cas := newCAS(t)
	data := []byte("upload me twice")
	d := digest.SHA256.FromBytes(data)
	uploadID := uuid.New()
	first, err := cas.NewUploadWriter(digest.SHA256, d, uploadID)
	if err != nil {
		t.Fatalf("first NewUploadWriter: %v", err)
	}
	if _, err := first.Write(data[:4]); err != nil {
		t.Fatalf("first Write: %v", err)
	}
	second, err := cas.NewUploadWriter(digest.SHA256, d, uploadID)
	if err != nil {
		t.Fatalf("second NewUploadWriter: %v", err)
	}

	// Abandon the first attempt, and finish the second.
	first.Discard()
	if _, err := second.Write(data); err != nil {
		t.Fatalf("second Write: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	// Check that the blob is stored.
	if got, want := cas.Has(digest.SHA256, d), true; got != want {
		t.Errorf("Has = %t, want %t", got, want)
	}
}
