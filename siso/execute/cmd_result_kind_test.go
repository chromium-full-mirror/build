// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package execute

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

func TestRecordOutputs_DirOutputWrongKind(t *testing.T) {
	ctx := t.Context()
	emptyTreeData, err := blob.FromProtoMessage(digest.SHA256, &rpb.Tree{Root: &rpb.Directory{}})
	if err != nil {
		t.Fatal(err)
	}
	fileDigest := digest.SHA256.FromBytes([]byte("x")).Proto()
	parentFileTreeData, err := blob.FromProtoMessage(digest.SHA256, &rpb.Tree{
		Root: &rpb.Directory{
			Files: []*rpb.FileNode{{Name: "b", Digest: fileDigest}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	parentSymlinkTreeData, err := blob.FromProtoMessage(digest.SHA256, &rpb.Tree{
		Root: &rpb.Directory{
			Symlinks: []*rpb.SymlinkNode{{Name: "b", Target: "/outside"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	innerSymlinkTreeData, err := blob.FromProtoMessage(digest.SHA256, &rpb.Tree{
		Root: &rpb.Directory{
			Symlinks: []*rpb.SymlinkNode{{Name: "link", Target: "/system/bin/sh"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name       string
		outputs    []path.Path
		outputDirs []path.Path
		result     *rpb.ActionResult
		wantErr    string
	}{
		{
			name: "dir_output_as_directory",
			result: &rpb.ActionResult{
				OutputDirectories: []*rpb.OutputDirectory{{
					Path:       "gendir",
					TreeDigest: emptyTreeData.Digest().Proto(),
				}},
			},
		},
		{
			name: "dir_output_with_inner_symlink_allowed",
			result: &rpb.ActionResult{
				OutputDirectories: []*rpb.OutputDirectory{{
					Path:       "gendir",
					TreeDigest: innerSymlinkTreeData.Digest().Proto(),
				}},
			},
		},
		{
			name:    "non_slash_framework_dir_allowed",
			outputs: []path.Path{"out/Default/Foo.framework"},
			result: &rpb.ActionResult{
				OutputDirectories: []*rpb.OutputDirectory{{
					Path:       "Foo.framework",
					TreeDigest: emptyTreeData.Digest().Proto(),
				}},
			},
		},
		{
			name: "dir_output_as_file",
			result: &rpb.ActionResult{
				OutputFiles: []*rpb.OutputFile{{
					Path:   "gendir",
					Digest: fileDigest,
				}},
			},
			wantErr: "produced a file",
		},
		{
			name: "dir_output_as_unnormalized_file_path",
			result: &rpb.ActionResult{
				OutputFiles: []*rpb.OutputFile{{
					Path:   "./sub/../gendir/",
					Digest: fileDigest,
				}},
			},
			wantErr: "produced a file",
		},
		{
			name: "dir_output_as_symlink",
			result: &rpb.ActionResult{
				OutputSymlinks: []*rpb.OutputSymlink{{
					Path:   "gendir",
					Target: "/outside",
				}},
			},
			wantErr: "produced a symlink",
		},
		{
			name: "dir_output_as_both_dir_and_symlink",
			result: &rpb.ActionResult{
				OutputDirectories: []*rpb.OutputDirectory{{
					Path:       "gendir",
					TreeDigest: emptyTreeData.Digest().Proto(),
				}},
				OutputSymlinks: []*rpb.OutputSymlink{{
					Path:   "gendir",
					Target: "/outside",
				}},
			},
			wantErr: "produced a symlink",
		},
		{
			name: "dir_output_as_deprecated_file_symlink",
			result: &rpb.ActionResult{
				OutputFileSymlinks: []*rpb.OutputSymlink{{ //nolint:staticcheck // testing deprecated field fallback
					Path:   "gendir",
					Target: "/outside",
				}},
			},
			wantErr: "produced a symlink",
		},
		{
			name: "dir_output_as_deprecated_directory_symlink",
			result: &rpb.ActionResult{
				OutputDirectorySymlinks: []*rpb.OutputSymlink{{ //nolint:staticcheck // testing deprecated field fallback
					Path:   "gendir",
					Target: "/outside",
				}},
			},
			wantErr: "produced a symlink",
		},
		{
			name:       "ancestor_of_dir_output_as_symlink",
			outputDirs: []path.Path{"out/Default/a/b"},
			result: &rpb.ActionResult{
				OutputSymlinks: []*rpb.OutputSymlink{{
					Path:   "a",
					Target: "/outside",
				}},
				OutputDirectories: []*rpb.OutputDirectory{{
					Path:       "a/b",
					TreeDigest: emptyTreeData.Digest().Proto(),
				}},
			},
			wantErr: "produced as a symlink",
		},
		{
			name:       "ancestor_of_dir_output_as_file",
			outputDirs: []path.Path{"out/Default/a/b"},
			result: &rpb.ActionResult{
				OutputFiles: []*rpb.OutputFile{{
					Path:   "a",
					Digest: fileDigest,
				}},
			},
			wantErr: "produced as a file",
		},
		{
			name:       "expanded_parent_tree_injects_file_at_dir_output",
			outputs:    []path.Path{"out/Default/a"},
			outputDirs: []path.Path{"out/Default/a/b"},
			result: &rpb.ActionResult{
				OutputDirectories: []*rpb.OutputDirectory{{
					Path:       "a",
					TreeDigest: parentFileTreeData.Digest().Proto(),
				}},
			},
			wantErr: "produced a file",
		},
		{
			name:       "expanded_parent_tree_injects_symlink_at_dir_output",
			outputs:    []path.Path{"out/Default/a"},
			outputDirs: []path.Path{"out/Default/a/b"},
			result: &rpb.ActionResult{
				OutputDirectories: []*rpb.OutputDirectory{{
					Path:       "a",
					TreeDigest: parentSymlinkTreeData.Digest().Proto(),
				}},
			},
			wantErr: "produced a symlink",
		},
		{
			name: "sibling_file_alongside_dir",
			result: &rpb.ActionResult{
				OutputFiles: []*rpb.OutputFile{{
					Path:   "gen.o",
					Digest: fileDigest,
				}},
				OutputDirectories: []*rpb.OutputDirectory{{
					Path:       "gendir",
					TreeDigest: emptyTreeData.Digest().Proto(),
				}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			hfs, err := hashfs.New(ctx, hashfs.Option{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := hfs.Close(context.WithoutCancel(ctx)); err != nil {
					t.Errorf("hfs.Close: %v", err)
				}
			}()
			ds := blob.NewStore()
			ds.Set(emptyTreeData)
			ds.Set(parentFileTreeData)
			ds.Set(parentSymlinkTreeData)
			ds.Set(innerSymlinkTreeData)

			outputs := tc.outputs
			if outputs == nil {
				outputs = []path.Path{"out/Default/gen.o"}
			}
			outputDirs := tc.outputDirs
			if outputDirs == nil {
				outputDirs = []path.Path{"out/Default/gendir"}
			}
			c := &Cmd{
				WorkspaceRoot: root,
				WorkDir:       "out/Default",
				Outputs:       outputs,
				OutputDirs:    outputDirs,
				HashFS:        hfs,
				CmdHash:       []byte("cmd"),
			}
			c.InitOutputs()
			c.SetActionResult(tc.result, false)

			err = c.RecordOutputs(ctx, storeDataSource{s: ds}, time.Now())
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("RecordOutputs() = %v; want nil", err)
				}
				return
			}
			if !errors.Is(err, ErrOutputKindMismatch) || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("RecordOutputs() = %v; want %v containing %q", err, ErrOutputKindMismatch, tc.wantErr)
			}
			if _, statErr := hfs.Stat(ctx, root, outputDirs[0]); !errors.Is(statErr, fs.ErrNotExist) {
				t.Errorf("hfs.Stat(%s) = %v; want %v", outputDirs[0], statErr, fs.ErrNotExist)
			}
		})
	}
}

func TestRecordOutputs_DirOutputInvalidTreeEntryName(t *testing.T) {
	ctx := t.Context()
	fileDigest := digest.SHA256.FromBytes([]byte("x")).Proto()
	emptyDirData, err := blob.FromProtoMessage(digest.SHA256, &rpb.Directory{})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		tree *rpb.Tree
	}{
		{
			name: "escaping_symlink_name",
			tree: &rpb.Tree{
				Root: &rpb.Directory{
					Symlinks: []*rpb.SymlinkNode{{
						Name:   "../../../srcdir",
						Target: "/outside",
					}},
				},
			},
		},
		{
			name: "escaping_file_name",
			tree: &rpb.Tree{
				Root: &rpb.Directory{
					Files: []*rpb.FileNode{{
						Name:   "../escape.txt",
						Digest: fileDigest,
					}},
				},
			},
		},
		{
			name: "dotdot_directory_name",
			tree: &rpb.Tree{
				Root: &rpb.Directory{
					Directories: []*rpb.DirectoryNode{{
						Name:   "..",
						Digest: emptyDirData.Digest().Proto(),
					}},
				},
				Children: []*rpb.Directory{{}},
			},
		},
		{
			name: "abs_file_name",
			tree: &rpb.Tree{
				Root: &rpb.Directory{
					Files: []*rpb.FileNode{{
						Name:   "/etc/passwd",
						Digest: fileDigest,
					}},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			hfs, err := hashfs.New(ctx, hashfs.Option{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := hfs.Close(context.WithoutCancel(ctx)); err != nil {
					t.Errorf("hfs.Close: %v", err)
				}
			}()
			treeData, err := blob.FromProtoMessage(digest.SHA256, tc.tree)
			if err != nil {
				t.Fatal(err)
			}
			ds := blob.NewStore()
			ds.Set(treeData)

			c := &Cmd{
				WorkspaceRoot: root,
				WorkDir:       "out/Default",
				OutputDirs:    []path.Path{"out/Default/gendir"},
				HashFS:        hfs,
				CmdHash:       []byte("cmd"),
			}
			c.InitOutputs()
			c.SetActionResult(&rpb.ActionResult{
				OutputDirectories: []*rpb.OutputDirectory{{
					Path:       "gendir",
					TreeDigest: treeData.Digest().Proto(),
				}},
			}, false)

			err = c.RecordOutputs(ctx, storeDataSource{s: ds}, time.Now())
			if !errors.Is(err, merkletree.ErrBadPath) {
				t.Fatalf("RecordOutputs() = %v; want %v", err, merkletree.ErrBadPath)
			}
			if _, statErr := hfs.Stat(ctx, root, "out/Default/gendir"); !errors.Is(statErr, fs.ErrNotExist) {
				t.Errorf("hfs.Stat(out/Default/gendir) = %v; want %v", statErr, fs.ErrNotExist)
			}
		})
	}
}
