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

func TestRecordOutputs_RejectsUndeclaredOutputs(t *testing.T) {
	ctx := t.Context()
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

	fileDigest := digest.SHA256.FromBytes([]byte("ok")).Proto()
	depDigest := digest.SHA256.FromBytes([]byte("main.o: main.cc")).Proto()
	addDigest := digest.SHA256.FromBytes([]byte("extra")).Proto()

	// Valid declared directory output containing an Android-style absolute
	// symlink member: must still be preserved.
	dirTreeData, err := blob.FromProtoMessage(digest.SHA256, &rpb.Tree{
		Root: &rpb.Directory{
			Symlinks: []*rpb.SymlinkNode{{
				Name:   "modules",
				Target: "/vendor_dlkm/lib/modules",
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Non-slash directory bundle declared in Outputs (e.g. .framework): must still expand.
	bundleTreeData, err := blob.FromProtoMessage(digest.SHA256, &rpb.Tree{
		Root: &rpb.Directory{
			Files: []*rpb.FileNode{{
				Name:   "Info.plist",
				Digest: fileDigest,
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	undeclaredTreeData, err := blob.FromProtoMessage(digest.SHA256, &rpb.Tree{
		Root: &rpb.Directory{
			Files: []*rpb.FileNode{{
				Name:   "leaked.txt",
				Digest: fileDigest,
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ds := blob.NewStore()
	ds.Set(dirTreeData)
	ds.Set(bundleTreeData)
	ds.Set(undeclaredTreeData)
	forbidDS := &forbidDigestDataSource{
		inner:     storeDataSource{s: ds},
		forbidden: map[digest.Digest]bool{undeclaredTreeData.Digest(): true},
	}

	c := &Cmd{
		WorkspaceRoot: root,
		WorkDir:       "out/Default",
		Outputs:       []path.Path{"out/Default/main.o", "out/Default/App.framework"},
		OutputDirs:    []path.Path{"out/Default/gendir"},
		Depfile:       "out/Default/main.o.d",
		HashFS:        hfs,
		CmdHash:       []byte("cmd"),
	}
	c.InitOutputs()
	// Simulate a Starlark-added additional output (present in c.Outputs after InitOutputs).
	c.Outputs = append(c.Outputs, "out/Default/extra.map")

	c.SetActionResult(&rpb.ActionResult{
		OutputFiles: []*rpb.OutputFile{
			{Path: "main.o", Digest: fileDigest},
			{Path: "main.o.d", Digest: depDigest},
			{Path: "extra.map", Digest: addDigest},
			{Path: "../../undeclared_file.txt", Digest: fileDigest},
			{Path: "../../../outside.txt", Digest: fileDigest},
			{Path: "../..", Digest: fileDigest},
			{Path: "../../C:/drive_abs.txt", Digest: fileDigest},
		},
		OutputSymlinks: []*rpb.OutputSymlink{
			{Path: "../../srcdir", Target: "/victim-home"},
			{Path: "../../../outside_link", Target: "/victim-home"},
			{Path: "unrelated_link", Target: "/victim-home"},
			{Path: "../../C:/drive_abs_link", Target: "/victim-home"},
		},
		OutputDirectories: []*rpb.OutputDirectory{
			{Path: "gendir", TreeDigest: dirTreeData.Digest().Proto()},
			{Path: "App.framework", TreeDigest: bundleTreeData.Digest().Proto()},
			{Path: "../../undeclared_dir", TreeDigest: undeclaredTreeData.Digest().Proto()},
		},
	}, false)

	if err := c.RecordOutputs(ctx, forbidDS, time.Now()); err == nil {
		t.Fatalf("RecordOutputs() = nil; want error rejecting undeclared outputs")
	}
	if len(forbidDS.fetched) > 0 {
		t.Errorf("undeclared tree digests were fetched: %v", forbidDS.fetched)
	}

	// Undeclared and workspace-escaping entries must not be recorded in hashfs.
	for _, unwanted := range []path.Path{
		"srcdir",
		"undeclared_file.txt",
		"out/Default/unrelated_link",
		"undeclared_dir",
		"../outside.txt",
		"../outside_link",
		"out/Default/main.o",
	} {
		if fi, err := hfs.Stat(ctx, root, unwanted); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("entry %q recorded in hashfs after rejected result: fi=%v err=%v; want not exist", unwanted, fi, err)
		}
	}

	// Declared outputs (including depfile, Starlark additional output, Android
	// symlink member inside OutputDir, and non-slash bundle) must succeed and
	// be recorded once undeclared entries are absent.
	c.SetActionResult(&rpb.ActionResult{
		OutputFiles: []*rpb.OutputFile{
			{Path: "main.o", Digest: fileDigest},
			{Path: "main.o.d", Digest: depDigest},
			{Path: "extra.map", Digest: addDigest},
		},
		OutputDirectories: []*rpb.OutputDirectory{
			{Path: "gendir", TreeDigest: dirTreeData.Digest().Proto()},
			{Path: "App.framework", TreeDigest: bundleTreeData.Digest().Proto()},
		},
	}, false)
	if err := c.RecordOutputs(ctx, forbidDS, time.Now()); err != nil {
		t.Fatalf("RecordOutputs(declared only) = %v; want nil", err)
	}
	for _, want := range []path.Path{
		"out/Default/main.o",
		"out/Default/main.o.d",
		"out/Default/extra.map",
		"out/Default/gendir/modules",
		"out/Default/App.framework/Info.plist",
	} {
		if _, err := hfs.Stat(ctx, root, want); err != nil {
			t.Errorf("declared output %q missing from hashfs: %v", want, err)
		}
	}
	// Starlark additional output keeps no CmdHash.
	if fi, err := hfs.Stat(ctx, root, "out/Default/extra.map"); err == nil && len(fi.CmdHash()) != 0 {
		t.Errorf("additional output extra.map CmdHash = %x; want empty", fi.CmdHash())
	}
}

type forbidDigestDataSource struct {
	inner     hashfs.DataSource
	forbidden map[digest.Digest]bool
	fetched   []digest.Digest
}

func (f *forbidDigestDataSource) Source(ctx context.Context, d digest.Digest, fname string) blob.Source {
	if f.forbidden[d] {
		f.fetched = append(f.fetched, d)
	}
	return f.inner.Source(ctx, d, fname)
}

func TestRecordOutputs_DepfileSymlinkAndDirRejected(t *testing.T) {
	ctx := t.Context()
	depTreeData, err := blob.FromProtoMessage(digest.SHA256, &rpb.Tree{Root: &rpb.Directory{}})
	if err != nil {
		t.Fatal(err)
	}
	ds := blob.NewStore()
	ds.Set(depTreeData)

	for _, tc := range []struct {
		name   string
		result *rpb.ActionResult
	}{
		{
			name: "symlink",
			result: &rpb.ActionResult{
				OutputSymlinks: []*rpb.OutputSymlink{
					{Path: "main.o.d", Target: "/etc/passwd"},
				},
			},
		},
		{
			name: "dir",
			result: &rpb.ActionResult{
				OutputDirectories: []*rpb.OutputDirectory{
					{Path: "main.o.d", TreeDigest: depTreeData.Digest().Proto()},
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
			forbidDS := &forbidDigestDataSource{
				inner:     storeDataSource{s: ds},
				forbidden: map[digest.Digest]bool{depTreeData.Digest(): true},
			}
			c := &Cmd{
				WorkspaceRoot: root,
				WorkDir:       "out/Default",
				Outputs:       []path.Path{"out/Default/main.o"},
				Depfile:       "out/Default/main.o.d",
				HashFS:        hfs,
				CmdHash:       []byte("cmd"),
			}
			c.InitOutputs()
			c.SetActionResult(tc.result, false)

			if err := c.RecordOutputs(ctx, forbidDS, time.Now()); err == nil {
				t.Fatalf("RecordOutputs() = nil; want error rejecting depfile %s", tc.name)
			}
			if len(forbidDS.fetched) > 0 {
				t.Errorf("depfile OutputDirectory tree was fetched: %v", forbidDS.fetched)
			}
			if fi, err := hfs.Stat(ctx, root, "out/Default/main.o.d"); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("depfile %s recorded in hashfs: fi=%v err=%v; want not exist", tc.name, fi, err)
			}
		})
	}
}

func TestRecordOutputs_RejectsChildUnderOutputSymlink(t *testing.T) {
	ctx := t.Context()
	fileDigest := digest.SHA256.FromBytes([]byte("pwn")).Proto()
	emptyTreeData, err := blob.FromProtoMessage(digest.SHA256, &rpb.Tree{Root: &rpb.Directory{}})
	if err != nil {
		t.Fatal(err)
	}
	ds := blob.NewStore()
	ds.Set(emptyTreeData)

	for _, tc := range []struct {
		name       string
		outputs    []path.Path
		outputDirs []path.Path
		result     *rpb.ActionResult
	}{
		{
			name:    "file_under_regular_output_symlink",
			outputs: []path.Path{"out/Default/foo.o"},
			result: &rpb.ActionResult{
				OutputSymlinks: []*rpb.OutputSymlink{
					{Path: "foo.o", Target: "../../srcdir"},
				},
				OutputFiles: []*rpb.OutputFile{
					{Path: "foo.o/pwned", Digest: fileDigest},
				},
			},
		},
		{
			name:       "file_under_dir_member_symlink",
			outputDirs: []path.Path{"out/Default/gendir"},
			result: &rpb.ActionResult{
				OutputSymlinks: []*rpb.OutputSymlink{
					{Path: "gendir/sub", Target: "../../srcdir"},
				},
				OutputFiles: []*rpb.OutputFile{
					{Path: "gendir/sub/pwned", Digest: fileDigest},
				},
			},
		},
		{
			name:       "file_collides_with_output_symlink",
			outputDirs: []path.Path{"out/Default/gendir"},
			result: &rpb.ActionResult{
				OutputSymlinks: []*rpb.OutputSymlink{
					{Path: "gendir/sub", Target: "../../srcdir/victim"},
				},
				OutputFiles: []*rpb.OutputFile{
					{Path: "gendir/sub", Digest: fileDigest},
				},
			},
		},
		{
			name:       "dir_collides_with_output_symlink",
			outputDirs: []path.Path{"out/Default/gendir"},
			result: &rpb.ActionResult{
				OutputSymlinks: []*rpb.OutputSymlink{
					{Path: "gendir/sub", Target: "../../srcdir"},
				},
				OutputDirectories: []*rpb.OutputDirectory{
					{Path: "gendir/sub", TreeDigest: emptyTreeData.Digest().Proto()},
				},
			},
		},
		{
			name:       "duplicate_output_symlink",
			outputDirs: []path.Path{"out/Default/gendir"},
			result: &rpb.ActionResult{
				OutputSymlinks: []*rpb.OutputSymlink{
					{Path: "gendir/sub", Target: "../../srcdir/a"},
					{Path: "gendir/sub", Target: "../../srcdir/b"},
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
			c := &Cmd{
				WorkspaceRoot: root,
				WorkDir:       "out/Default",
				Outputs:       tc.outputs,
				OutputDirs:    tc.outputDirs,
				HashFS:        hfs,
				CmdHash:       []byte("cmd"),
			}
			c.InitOutputs()
			c.SetActionResult(tc.result, false)

			err = c.RecordOutputs(ctx, storeDataSource{s: ds}, time.Now())
			if !errors.Is(err, ErrOutputKindMismatch) {
				t.Fatalf("RecordOutputs() = %v; want %v", err, ErrOutputKindMismatch)
			}
			if fi, statErr := hfs.Stat(ctx, root, "srcdir/pwned"); !errors.Is(statErr, fs.ErrNotExist) {
				t.Errorf("escaped entry srcdir/pwned recorded in hashfs: fi=%v err=%v", fi, statErr)
			}
		})
	}
}

func TestCheckResultSymlinkAncestors_CaseInsensitive(t *testing.T) {
	fileDigest := digest.SHA256.FromBytes([]byte("pwn")).Proto()
	emptyTreeDigest := digest.SHA256.FromBytes(nil).Proto()

	for _, tc := range []struct {
		name   string
		result *rpb.ActionResult
	}{
		{
			name: "file_under_case_colliding_symlink",
			result: &rpb.ActionResult{
				OutputSymlinks: []*rpb.OutputSymlink{
					{Path: "gendir/SUB", Target: "../../srcdir"},
				},
				OutputFiles: []*rpb.OutputFile{
					{Path: "gendir/sub/pwned", Digest: fileDigest},
				},
			},
		},
		{
			name: "file_at_case_colliding_symlink",
			result: &rpb.ActionResult{
				OutputSymlinks: []*rpb.OutputSymlink{
					{Path: "gendir/SUB", Target: "../../srcdir/victim"},
				},
				OutputFiles: []*rpb.OutputFile{
					{Path: "gendir/sub", Digest: fileDigest},
				},
			},
		},
		{
			name: "dir_at_case_colliding_symlink",
			result: &rpb.ActionResult{
				OutputSymlinks: []*rpb.OutputSymlink{
					{Path: "gendir/SUB", Target: "../../srcdir"},
				},
				OutputDirectories: []*rpb.OutputDirectory{
					{Path: "gendir/sub", TreeDigest: emptyTreeDigest},
				},
			},
		},
		{
			name: "duplicate_case_colliding_symlink",
			result: &rpb.ActionResult{
				OutputSymlinks: []*rpb.OutputSymlink{
					{Path: "gendir/sub", Target: "../../srcdir/a"},
					{Path: "gendir/SUB", Target: "../../srcdir/b"},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Cmd{
				WorkDir:    "out/Default",
				OutputDirs: []path.Path{"out/Default/gendir"},
			}
			c.InitOutputs()
			c.SetActionResult(tc.result, false)

			if err := c.checkResultSymlinkAncestorsWithCase(true); !errors.Is(err, ErrOutputKindMismatch) {
				t.Errorf("checkResultSymlinkAncestorsWithCase(true) = %v; want %v", err, ErrOutputKindMismatch)
			}
			if err := c.checkResultSymlinkAncestorsWithCase(false); err != nil {
				t.Errorf("checkResultSymlinkAncestorsWithCase(false) = %v; want nil", err)
			}
		})
	}
}
