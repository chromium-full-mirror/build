// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blobstore

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"
)

// TestFlattenDirectoryMissingSubdirectories verifies that FlattenDirectory
// returns the part of a tree that is in the CAS along with a
// *MissingBlobsError naming every missing subdirectory, and returns nothing
// but the error if the root is missing.
func TestFlattenDirectoryMissingSubdirectories(t *testing.T) {
	// Create an empty CAS.
	cas, err := NewWithOpts(t.Context(), t.TempDir(), Options{})
	if err != nil {
		t.Fatalf("NewWithOpts: %v", err)
	}

	// Store a root that references two subdirectories missing from the CAS,
	// one of them twice.
	lost1 := digest.SHA256.FromBytes([]byte("never stored 1"))
	lost2 := digest.SHA256.FromBytes([]byte("never stored 2"))
	root := &repb.Directory{Directories: []*repb.DirectoryNode{
		{Name: "lost1", Digest: lost1.Proto()},
		{Name: "lost1_copy", Digest: lost1.Proto()},
		{Name: "lost2", Digest: lost2.Proto()},
	}}
	rootBytes, err := proto.Marshal(root)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	rootDigest, err := cas.Put(digest.SHA256, rootBytes)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}

	// Check that FlattenDirectory returns the root and names each missing
	// subdirectory once.
	gotDigests, gotDirs, err := cas.FlattenDirectory(digest.SHA256, rootDigest)
	mbe, ok := errors.AsType[*MissingBlobsError](err)
	if !ok {
		t.Fatalf("FlattenDirectory: err = %v, want a *MissingBlobsError", err)
	}
	if diff := cmp.Diff([]digest.Digest{lost1, lost2}, mbe.Blobs); diff != "" {
		t.Errorf("FlattenDirectory: missing blobs mismatch (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]digest.Digest{rootDigest}, gotDigests); diff != "" {
		t.Errorf("FlattenDirectory: digests mismatch (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]*repb.Directory{root}, gotDirs, protocmp.Transform()); diff != "" {
		t.Errorf("FlattenDirectory: directories mismatch (-want +got):\n%s", diff)
	}

	// Check that a missing root yields no directories.
	gotDigests, gotDirs, err = cas.FlattenDirectory(digest.SHA256, lost1)
	if _, ok := errors.AsType[*MissingBlobsError](err); !ok {
		t.Errorf("FlattenDirectory with a missing root: err = %v, want a *MissingBlobsError", err)
	}
	if len(gotDigests) != 0 || len(gotDirs) != 0 {
		t.Errorf("FlattenDirectory with a missing root returned %d digests and %d directories, want none", len(gotDigests), len(gotDirs))
	}
}

// TestDirectoryRejectsInvalidNodeDigests checks that Directory and Tree reject
// missing or malformed node digests with *MalformedBlobError (*NoDigestError).
func TestDirectoryRejectsInvalidNodeDigests(t *testing.T) {
	// Store a file for the valid messages to reference.
	fn := digest.SHA256
	cas := newCAS(t)
	fileDigest, err := cas.Put(fn, []byte("file content"))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	valid := &repb.Directory{Files: []*repb.FileNode{{Name: "f", Digest: fileDigest.Proto()}}}
	nilFile := &repb.Directory{Files: []*repb.FileNode{{Name: "f"}}}
	nilDir := &repb.Directory{Directories: []*repb.DirectoryNode{{Name: "sub"}}}
	shortFileHash := &repb.Directory{Files: []*repb.FileNode{{Name: "f", Digest: &repb.Digest{Hash: "abc", SizeBytes: 3}}}}
	negativeDirSize := &repb.Directory{Directories: []*repb.DirectoryNode{{Name: "sub", Digest: &repb.Digest{Hash: fileDigest.Hash, SizeBytes: -1}}}}
	readDirectory := func(d digest.Digest) error {
		_, err := cas.Directory(fn, d)
		return err
	}
	readTree := func(d digest.Digest) error {
		_, err := cas.Tree(fn, d)
		return err
	}

	// Store each message and read it back with its reader.
	for _, tc := range []struct {
		name string
		msg  proto.Message
		read func(digest.Digest) error
		// wantMessage is the message type that the *MalformedBlobError
		// names; "" means that reading must succeed.
		wantMessage string
		wantErr     string
		// noDigest means that the error must wrap a *NoDigestError.
		noDigest bool
	}{
		{name: "directory_valid", msg: valid, read: readDirectory},
		{name: "directory_nil_file_digest", msg: nilFile, read: readDirectory, wantMessage: "Directory", wantErr: `FileNode "f" has no digest`, noDigest: true},
		{name: "directory_nil_directory_digest", msg: nilDir, read: readDirectory, wantMessage: "Directory", wantErr: `DirectoryNode "sub" has no digest`, noDigest: true},
		{name: "directory_short_file_hash", msg: shortFileHash, read: readDirectory, wantMessage: "Directory", wantErr: `FileNode "f" has an invalid digest: hash "abc" has invalid length 3`},
		{name: "directory_negative_directory_size", msg: negativeDirSize, read: readDirectory, wantMessage: "Directory", wantErr: `DirectoryNode "sub" has an invalid digest: expected non-negative size`},
		{name: "tree_valid", msg: &repb.Tree{Root: valid, Children: []*repb.Directory{valid}}, read: readTree},
		{name: "tree_nil_file_digest_in_root", msg: &repb.Tree{Root: nilFile}, read: readTree, wantMessage: "Tree", wantErr: `root: FileNode "f" has no digest`, noDigest: true},
		{name: "tree_nil_directory_digest_in_child", msg: &repb.Tree{Root: valid, Children: []*repb.Directory{valid, nilDir}}, read: readTree, wantMessage: "Tree", wantErr: `child 1: DirectoryNode "sub" has no digest`, noDigest: true},
		{name: "tree_short_file_hash_in_child", msg: &repb.Tree{Root: valid, Children: []*repb.Directory{shortFileHash}}, read: readTree, wantMessage: "Tree", wantErr: `child 0: FileNode "f" has an invalid digest`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Store the message.
			b, err := proto.Marshal(tc.msg)
			if err != nil {
				t.Fatalf("proto.Marshal: %v", err)
			}
			d, err := cas.Put(fn, b)
			if err != nil {
				t.Fatalf("Put: %v", err)
			}

			// Read it back and check the error.
			err = tc.read(d)
			if tc.wantMessage == "" {
				if err != nil {
					t.Fatalf("got error %v, want nil", err)
				}
				return
			}
			merr, ok := errors.AsType[*MalformedBlobError](err)
			if !ok {
				t.Fatalf("got error %v, want a *MalformedBlobError", err)
			}
			if got, want := merr.Digest, d; got != want {
				t.Errorf("MalformedBlobError.Digest = %v, want %v", got, want)
			}
			if got, want := merr.Message, tc.wantMessage; got != want {
				t.Errorf("MalformedBlobError.Message = %q, want %q", got, want)
			}
			if got, want := err.Error(), tc.wantErr; !strings.Contains(got, want) {
				t.Errorf("got error %q, want it to contain %q", got, want)
			}
			if _, got := errors.AsType[*NoDigestError](err); got != tc.noDigest {
				t.Errorf("error %v wraps a *NoDigestError: %v, want %v", err, got, tc.noDigest)
			}
		})
	}
}

// TestDirectoryRejectsMalformedBlobs checks that Directory and Tree fail with a
// *MalformedBlobError that names the blob and the message type for a blob that
// doesn't parse as that message, and that a failure to read a blob from the
// CAS is neither a *MalformedBlobError nor a *MissingBlobsError.
func TestDirectoryRejectsMalformedBlobs(t *testing.T) {
	// Store a blob that never parses: its first byte, 'n', is a field tag
	// with the undefined wire type 6.
	fn := digest.SHA256
	cas := newCAS(t)
	malformed, err := cas.Put(fn, []byte("not a message"))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}

	// Put a directory where the CAS expects the file of another blob, which
	// makes reading it fail with an I/O error.
	unreadable := fn.FromBytes([]byte("unreadable"))
	if err := os.MkdirAll(cas.Path(fn, unreadable), 0o755); err != nil {
		t.Fatalf("os.MkdirAll: %v", err)
	}

	// Read each blob with each reader.
	readDirectory := func(d digest.Digest) error {
		_, err := cas.Directory(fn, d)
		return err
	}
	readTree := func(d digest.Digest) error {
		_, err := cas.Tree(fn, d)
		return err
	}
	for _, tc := range []struct {
		name string
		read func(digest.Digest) error
		d    digest.Digest
		// wantMessage is the message type that the *MalformedBlobError
		// names; "" means that the error must not be one.
		wantMessage string
	}{
		{name: "directory_malformed", read: readDirectory, d: malformed, wantMessage: "Directory"},
		{name: "tree_malformed", read: readTree, d: malformed, wantMessage: "Tree"},
		{name: "directory_unreadable", read: readDirectory, d: unreadable},
		{name: "tree_unreadable", read: readTree, d: unreadable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Read the blob.
			err := tc.read(tc.d)
			if err == nil {
				t.Fatal("got no error, want one")
			}

			// Check the error.
			merr, ok := errors.AsType[*MalformedBlobError](err)
			if tc.wantMessage == "" {
				if _, missing := errors.AsType[*MissingBlobsError](err); ok || missing {
					t.Errorf("got error %T (%v), want one that is neither a *MalformedBlobError nor a *MissingBlobsError", err, err)
				}
				return
			}
			if !ok {
				t.Fatalf("got error %v, want a *MalformedBlobError", err)
			}
			if got, want := merr.Digest, tc.d; got != want {
				t.Errorf("MalformedBlobError.Digest = %v, want %v", got, want)
			}
			if got, want := merr.Message, tc.wantMessage; got != want {
				t.Errorf("MalformedBlobError.Message = %q, want %q", got, want)
			}
		})
	}
}
