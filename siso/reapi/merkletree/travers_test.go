// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package merkletree_test

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/golang/glog"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/testing/protocmp"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/reapi/merkletree"
)

func TestTraverse(t *testing.T) {
	ctx := t.Context()
	defer glog.Flush()

	ds := blob.NewStore()
	mt := merkletree.New(digest.SHA256, ds)

	file1 := blob.FromBytes(digest.SHA256, "file1", []byte{1})
	file2 := blob.FromBytes(digest.SHA256, "file2", []byte{2})

	// Set test entries.
	for _, e := range []merkletree.Entry{
		{
			Name: "file1",
			Data: file1,
		},
		{
			Name:   "link1",
			Target: "file1",
		},
		{
			Name: "dir1",
		},
		{
			Name: "dir2/file2",
			Data: file2,
		},
		{
			Name: "dir2/dir3",
		},
		{
			Name: "dir2/dir3/file1",
			Data: blob.FromBytes(digest.SHA256, "file1", []byte{1}),
		},
		{
			Name:   "dir2/dir3/link2",
			Target: "../file2",
		},
	} {
		err := mt.Set(e)
		if err != nil {
			t.Fatalf("failed to set %v", e)
		}
	}
	_, err := mt.Build(ctx)
	if err != nil {
		t.Fatalf("failed to build merkletree: %v", err)
	}

	files, links, dirs, err := merkletree.Traverse(ctx, digest.SHA256, "root", mt.RootDirectory(), ds)
	if err != nil {
		t.Fatalf("merkletree.Traverse() err = %v; want nil", err)
	}

	// Assertions
	wantFiles := []*rpb.OutputFile{
		{
			Path:   filepath.Join("root", "file1"),
			Digest: file1.Digest().Proto(),
		},
		{
			Path:   filepath.Join("root", "dir2", "file2"),
			Digest: file2.Digest().Proto(),
		},
		{
			Path:   filepath.Join("root", "dir2", "dir3", "file1"),
			Digest: file1.Digest().Proto(),
		},
	}
	ignoreOpts := []cmp.Option{
		protocmp.Transform(),
		protocmp.IgnoreFields(new(rpb.OutputFile), "digest"),
	}
	if diff := cmp.Diff(wantFiles, files, ignoreOpts...); diff != "" {
		t.Errorf("merkletree.Traverse(...) = files, _, _: -want +got\n%s", diff)
	}

	wantLinks := []*rpb.OutputSymlink{
		{
			Path:   filepath.Join("root", "link1"),
			Target: "file1",
		},
		{
			Path:   filepath.Join("root", "dir2", "dir3", "link2"),
			Target: "../file2",
		},
	}
	ignoreOpts = []cmp.Option{
		protocmp.Transform(),
	}
	if diff := cmp.Diff(wantLinks, links, ignoreOpts...); diff != "" {
		t.Errorf("merkletree.Traverse(...) = _, _, _: -want +got\n%s", diff)
	}

	wantDirs := []*rpb.OutputDirectory{
		{
			Path: filepath.Join("root", "dir1"),
		},
		{
			Path: filepath.Join("root", "dir2"),
		},
		{
			Path: filepath.Join("root", "dir2", "dir3"),
		},
	}
	ignoreOpts = []cmp.Option{
		protocmp.Transform(),
		protocmp.IgnoreFields(new(rpb.OutputDirectory), "tree_digest"),
	}
	if diff := cmp.Diff(wantDirs, dirs, ignoreOpts...); diff != "" {
		t.Errorf("merkletree.Traverse(...) = _, _, dirs: -want +got\n%s", diff)
	}
}

func TestTraverse_InvalidEntryName(t *testing.T) {
	ctx := t.Context()
	fileDigest := digest.SHA256.FromBytes([]byte("x")).Proto()
	emptyDirData, err := blob.FromProtoMessage(digest.SHA256, &rpb.Directory{})
	if err != nil {
		t.Fatal(err)
	}
	ds := blob.NewStore()
	ds.Set(emptyDirData)

	for _, tc := range []struct {
		name string
		dir  *rpb.Directory
	}{
		{
			name: "empty_file",
			dir:  &rpb.Directory{Files: []*rpb.FileNode{{Name: "", Digest: fileDigest}}},
		},
		{
			name: "dot_file",
			dir:  &rpb.Directory{Files: []*rpb.FileNode{{Name: ".", Digest: fileDigest}}},
		},
		{
			name: "dotdot_file",
			dir:  &rpb.Directory{Files: []*rpb.FileNode{{Name: "..", Digest: fileDigest}}},
		},
		{
			name: "slash_file",
			dir:  &rpb.Directory{Files: []*rpb.FileNode{{Name: "../outside", Digest: fileDigest}}},
		},
		{
			name: "abs_file",
			dir:  &rpb.Directory{Files: []*rpb.FileNode{{Name: "/etc/passwd", Digest: fileDigest}}},
		},
		{
			name: "slash_symlink",
			dir:  &rpb.Directory{Symlinks: []*rpb.SymlinkNode{{Name: "../../srcdir", Target: "/outside"}}},
		},
		{
			name: "dotdot_dir",
			dir:  &rpb.Directory{Directories: []*rpb.DirectoryNode{{Name: "..", Digest: emptyDirData.Digest().Proto()}}},
		},
		{
			name: "slash_dir",
			dir:  &rpb.Directory{Directories: []*rpb.DirectoryNode{{Name: "a/b", Digest: emptyDirData.Digest().Proto()}}},
		},
		{
			name: "nul_file",
			dir:  &rpb.Directory{Files: []*rpb.FileNode{{Name: "a\x00b", Digest: fileDigest}}},
		},
		{
			name: "missing_digest_invalid_dir",
			dir:  &rpb.Directory{Directories: []*rpb.DirectoryNode{{Name: "../missing", Digest: fileDigest}}},
		},
		{
			name: "duplicate_symlink_and_dir",
			dir: &rpb.Directory{
				Symlinks:    []*rpb.SymlinkNode{{Name: "sub", Target: "/outside"}},
				Directories: []*rpb.DirectoryNode{{Name: "sub", Digest: emptyDirData.Digest().Proto()}},
			},
		},
		{
			name: "duplicate_file_and_symlink",
			dir: &rpb.Directory{
				Files:    []*rpb.FileNode{{Name: "dup", Digest: fileDigest}},
				Symlinks: []*rpb.SymlinkNode{{Name: "dup", Target: "/outside"}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, err := merkletree.Traverse(ctx, digest.SHA256, "root", tc.dir, ds)
			if !errors.Is(err, merkletree.ErrBadPath) {
				t.Errorf("Traverse() err = %v; want %v", err, merkletree.ErrBadPath)
			}
		})
	}

	t.Run("nested_subdir_invalid_name", func(t *testing.T) {
		nestedDirData, err := blob.FromProtoMessage(digest.SHA256, &rpb.Directory{
			Files: []*rpb.FileNode{{Name: "../escape", Digest: fileDigest}},
		})
		if err != nil {
			t.Fatal(err)
		}
		nestedDS := blob.NewStore()
		nestedDS.Set(nestedDirData)
		rootDir := &rpb.Directory{
			Directories: []*rpb.DirectoryNode{{Name: "sub", Digest: nestedDirData.Digest().Proto()}},
		}
		if _, _, _, err := merkletree.Traverse(ctx, digest.SHA256, "root", rootDir, nestedDS); !errors.Is(err, merkletree.ErrBadPath) {
			t.Errorf("Traverse(nested) err = %v; want %v", err, merkletree.ErrBadPath)
		}
	})
}
