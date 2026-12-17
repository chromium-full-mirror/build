// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package exporter_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/reapi/merkletree"
	"go.chromium.org/build/siso/reapi/merkletree/exporter"
)

type fakeClient struct {
	blobs map[digest.Digest][]byte
	root  *rpb.Directory
	store *blob.Store
}

func (f *fakeClient) DigestFunction() digest.Function { return digest.SHA256 }

func (f *fakeClient) Get(_ context.Context, d digest.Digest, _ string) ([]byte, error) {
	b, ok := f.blobs[d]
	if !ok {
		return nil, os.ErrNotExist
	}
	return b, nil
}

func (f *fakeClient) FetchTree(_ context.Context, _ string, _ digest.Digest, ds *blob.Store) (*rpb.Directory, error) {
	if f.store != nil {
		for _, d := range f.store.List() {
			if data, ok := f.store.Get(d); ok {
				ds.Set(data)
			}
		}
	}
	return f.root, nil
}

func TestExport_RejectsInvalidAndDuplicateNames(t *testing.T) {
	ctx := t.Context()
	fileBytes := []byte("payload")
	fileDigest := digest.SHA256.FromBytes(fileBytes)
	emptyDirBytes, err := proto.Marshal(&rpb.Directory{})
	if err != nil {
		t.Fatal(err)
	}
	emptyDirDigest := digest.SHA256.FromBytes(emptyDirBytes)

	for _, tc := range []struct {
		name string
		dir  *rpb.Directory
	}{
		{
			name: "escaping_file",
			dir:  &rpb.Directory{Files: []*rpb.FileNode{{Name: "../escape.txt", Digest: fileDigest.Proto()}}},
		},
		{
			name: "escaping_symlink",
			dir:  &rpb.Directory{Symlinks: []*rpb.SymlinkNode{{Name: "../link", Target: "/etc/passwd"}}},
		},
		{
			name: "escaping_dir",
			dir:  &rpb.Directory{Directories: []*rpb.DirectoryNode{{Name: "../dir", Digest: emptyDirDigest.Proto()}}},
		},
		{
			name: "duplicate_symlink_and_dir",
			dir: &rpb.Directory{
				Symlinks:    []*rpb.SymlinkNode{{Name: "sub", Target: "/outside"}},
				Directories: []*rpb.DirectoryNode{{Name: "sub", Digest: emptyDirDigest.Proto()}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			outDir := filepath.Join(parent, "out")
			dirBytes, err := proto.Marshal(tc.dir)
			if err != nil {
				t.Fatal(err)
			}
			rootDigest := digest.SHA256.FromBytes(dirBytes)
			fc := &fakeClient{
				blobs: map[digest.Digest][]byte{
					rootDigest:     dirBytes,
					fileDigest:     fileBytes,
					emptyDirDigest: emptyDirBytes,
				},
			}
			e := exporter.New(fc)
			if _, err := e.Export(ctx, outDir, rootDigest, nil); !errors.Is(err, merkletree.ErrBadPath) {
				t.Fatalf("Export() err = %v; want %v", err, merkletree.ErrBadPath)
			}
			for _, leaked := range []string{"escape.txt", "link", "dir"} {
				if _, err := os.Lstat(filepath.Join(parent, leaked)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("leaked %q outside export dir: lstat err = %v", leaked, err)
				}
			}
		})
	}

	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		t.Run("case_colliding_symlink_and_dir", func(t *testing.T) {
			parent := t.TempDir()
			outDir := filepath.Join(parent, "out")
			dirBytes, err := proto.Marshal(&rpb.Directory{
				Symlinks:    []*rpb.SymlinkNode{{Name: "sub", Target: "/outside"}},
				Directories: []*rpb.DirectoryNode{{Name: "SUB", Digest: emptyDirDigest.Proto()}},
			})
			if err != nil {
				t.Fatal(err)
			}
			rootDigest := digest.SHA256.FromBytes(dirBytes)
			fc := &fakeClient{
				blobs: map[digest.Digest][]byte{
					rootDigest:     dirBytes,
					emptyDirDigest: emptyDirBytes,
				},
			}
			e := exporter.New(fc)
			if _, err := e.Export(ctx, outDir, rootDigest, nil); !errors.Is(err, merkletree.ErrBadPath) {
				t.Fatalf("Export() err = %v; want %v", err, merkletree.ErrBadPath)
			}
		})
	}
}
