// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package merkletree

import (
	"errors"
	"testing"

	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
)

func TestValidateEntryName_WindowsSeparators(t *testing.T) {
	for _, bad := range []string{`a\b`, `..\outside`, `C:foo`, `C:`, `sub.`, `sub `, `. `, `.. `, `foo...`, `foo  `} {
		if err := validateEntryName(bad, true); !errors.Is(err, ErrBadPath) {
			t.Errorf("validateEntryName(%q, true) = %v; want %v", bad, err, ErrBadPath)
		}
	}
	for _, ok := range []string{"normal.txt", ".hidden", "a.b"} {
		if err := validateEntryName(ok, true); err != nil {
			t.Errorf("validateEntryName(%q, true) = %v; want nil", ok, err)
		}
	}
	// Trailing dots and spaces are valid on POSIX filesystems.
	for _, ok := range []string{"sub.", "sub "} {
		if err := validateEntryName(ok, false); err != nil {
			t.Errorf("validateEntryName(%q, false) = %v; want nil", ok, err)
		}
	}
}

func TestTraverse_CaseInsensitiveDuplicates(t *testing.T) {
	ctx := t.Context()
	marshalDir := func(name string, d *rpb.Directory) blob.Data {
		t.Helper()
		b, err := proto.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		return blob.FromBytes(digest.SHA256, name, b)
	}
	emptyDirData := marshalDir("empty", &rpb.Directory{})
	nestedCollidingDir := &rpb.Directory{
		Symlinks:    []*rpb.SymlinkNode{{Name: "sub", Target: "/outside"}},
		Directories: []*rpb.DirectoryNode{{Name: "SUB", Digest: emptyDirData.Digest().Proto()}},
	}
	nestedData := marshalDir("nested", nestedCollidingDir)
	ds := blob.NewStore()
	ds.Set(emptyDirData)
	ds.Set(nestedData)

	for _, tc := range []struct {
		name string
		dir  *rpb.Directory
	}{
		{
			name: "symlink_and_dir_case_collision",
			dir:  nestedCollidingDir,
		},
		{
			name: "file_case_collision",
			dir: &rpb.Directory{
				Files: []*rpb.FileNode{{Name: "foo.txt"}, {Name: "FOO.TXT"}},
			},
		},
		{
			name: "nested_dir_case_collision",
			dir: &rpb.Directory{
				Directories: []*rpb.DirectoryNode{{Name: "child", Digest: nestedData.Digest().Proto()}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, err := traverse(ctx, digest.SHA256, "out", tc.dir, ds, false, true); !errors.Is(err, ErrBadPath) {
				t.Errorf("traverse(caseInsensitive=true) err = %v; want %v", err, ErrBadPath)
			}
		})
	}

	t.Run("case_sensitive_allows_distinct_case", func(t *testing.T) {
		dir := &rpb.Directory{
			Files: []*rpb.FileNode{{Name: "xt_MARK.h"}, {Name: "xt_mark.h"}},
		}
		if _, _, _, err := traverse(ctx, digest.SHA256, "out", dir, ds, false, false); err != nil {
			t.Errorf("traverse(caseInsensitive=false) err = %v; want nil", err)
		}
	})
}
