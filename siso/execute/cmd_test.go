// Copyright 2024 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package execute

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

func TestCanonicalizeDir(t *testing.T) {
	for _, tc := range []struct {
		name           string
		cmd            *Cmd
		ents           []merkletree.Entry
		treeInputs     []merkletree.TreeEntry
		wantEnts       []merkletree.Entry
		wantTreeInputs []merkletree.TreeEntry
	}{
		{
			name: "empty-dir",
			cmd: &Cmd{
				WorkDir: "",
			},
			ents: []merkletree.Entry{
				{
					Name: "out/Default",
				},
			},
			treeInputs: []merkletree.TreeEntry{
				{
					Name: "toolchain",
				},
			},
			wantEnts: []merkletree.Entry{
				{
					Name: "out/Default",
				},
			},
			wantTreeInputs: []merkletree.TreeEntry{
				{
					Name: "toolchain",
				},
			},
		},
		{
			name: "dot-dir",
			cmd: &Cmd{
				WorkDir: "",
			},
			ents: []merkletree.Entry{
				{
					Name: "out/Default",
				},
			},
			treeInputs: []merkletree.TreeEntry{
				{
					Name: "toolchain",
				},
			},
			wantEnts: []merkletree.Entry{
				{
					Name: "out/Default",
				},
			},
			wantTreeInputs: []merkletree.TreeEntry{
				{
					Name: "toolchain",
				},
			},
		},
		{
			name: "canonicalize-dir",
			cmd: &Cmd{
				WorkDir: "out/Default",
			},
			ents: []merkletree.Entry{
				{
					Name: "out/Default/file",
				},
				{
					Name: "out/Default/dir/file",
				},
				{
					Name: "file",
				},
				{
					Name: "dir/file",
				},
			},
			treeInputs: []merkletree.TreeEntry{
				{
					Name: "toolchain",
				},
				{
					Name: "out/Default/sdk",
				},
			},
			wantEnts: []merkletree.Entry{
				{
					Name: "out/x/file",
				},
				{
					Name: "out/x/dir/file",
				},
				{
					Name: "file",
				},
				{
					Name: "dir/file",
				},
			},
			wantTreeInputs: []merkletree.TreeEntry{
				{
					Name: "toolchain",
				},
				{
					Name: "out/x/sdk",
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			ents, treeInputs := tc.cmd.canonicalizeDir(ctx, tc.ents, tc.treeInputs)
			if diff := cmp.Diff(ents, tc.wantEnts, cmp.Comparer(cmpDigestData)); diff != "" {
				t.Errorf("ents: -got +want:\n%s", diff)
			}
			if diff := cmp.Diff(treeInputs, tc.wantTreeInputs); diff != "" {
				t.Errorf("treeInputs: -got +want:\n%s", diff)
			}
		})
	}
}

func cmpDigestData(a, b blob.Data) bool {
	return a.Digest() == b.Digest()
}

func TestEntriesFromResult_Auxiliary(t *testing.T) {
	ctx := t.Context()
	now := time.Now()

	d1 := digest.Digest{Hash: "hash1", SizeBytes: 1}
	d2 := digest.Digest{Hash: "hash2", SizeBytes: 2}
	tree := &rpb.Tree{
		Root: &rpb.Directory{
			Files: []*rpb.FileNode{
				{
					Name:   "file",
					Digest: d1.Proto(),
				},
			},
		},
	}
	treeData, err := blob.FromProtoMessage(digest.SHA256, tree)
	if err != nil {
		t.Fatal(err)
	}
	d3 := treeData.Digest()

	cmd := &Cmd{
		WorkDir: "out/Default",
		Outputs: []path.Path{
			"out/Default/main.o",
		},
		AuxiliaryLogOutputFiles: []path.Path{
			"out/Default/aux.d",
		},
		AuxiliaryLogOutputDirs: []path.Path{
			"out/Default/aux_dir",
		},
		outfiles: map[path.Path]bool{
			"out/Default/main.o": true,
		},
		actionResult: &rpb.ActionResult{
			OutputFiles: []*rpb.OutputFile{
				{Path: "main.o", Digest: d1.Proto()},
				{Path: "aux.d", Digest: d2.Proto()},
			},
			OutputDirectories: []*rpb.OutputDirectory{
				{Path: "aux_dir", TreeDigest: d3.Proto()},
			},
		},
	}

	ds := mockDataSource{}
	entries, additionalEntries := cmd.entriesFromResult(ctx, ds, now)

	// Verify main outputs (entries)
	wantEntries := []hashfs.UpdateEntry{
		{
			Name: "out/Default/main.o",
			Entry: &merkletree.Entry{
				Name: "out/Default/main.o",
				Data: blob.NewData(ds.Source(ctx, d1, "out/Default/main.o"), d1),
			},
			UpdatedTime: now,
			ModTime:     now,
			IsChanged:   true,
			Mode:        0644,
		},
	}
	if diff := cmp.Diff(entries, wantEntries, cmpopts.IgnoreUnexported(hashfs.UpdateEntry{}, merkletree.Entry{}, blob.Data{}), cmpopts.IgnoreFields(hashfs.UpdateEntry{}, "Action")); diff != "" {
		t.Errorf("entries mismatch (-got +want):\n%s", diff)
	}
	// cmp.Diff ignores blob.Data's unexported fields, so the content digest
	// is not compared above. Assert it explicitly: main.o must carry d1.
	if len(entries) == 1 {
		if got := entries[0].Entry.Data.Digest(); got != d1 {
			t.Errorf("main.o entry digest = %v, want %v", got, d1)
		}
	}

	// Verify additional outputs (should be empty for auxiliary outputs)
	if len(additionalEntries) != 0 {
		t.Errorf("additionalEntries: got %q, want empty", additionalEntries)
	}

}

// TestEntriesFromResult_DirOutput verifies entriesFromResult produces a CmdHash'd directory entry for the root plus CmdHash'd file entries for files under the directory output.
func TestEntriesFromResult_DirOutput(t *testing.T) {
	ctx := t.Context()
	now := time.Now()

	d1 := digest.Digest{Hash: "hash1", SizeBytes: 5}
	treeDg := digest.Digest{Hash: "tree1", SizeBytes: 10}

	cmd := &Cmd{
		WorkDir: "out/Default",
		OutputDirs: []path.Path{
			"out/Default/gendir",
		},
		outfiles: map[path.Path]bool{
			"out/Default/gendir": true,
		},
		outdirs: map[path.Path]bool{
			"out/Default/gendir": true,
		},
		CmdHash: []byte("test-cmd-hash"),
		actionResult: &rpb.ActionResult{
			OutputFiles: []*rpb.OutputFile{
				{Path: "gendir/hello.txt", Digest: d1.Proto()},
			},
			OutputDirectories: []*rpb.OutputDirectory{
				{Path: "gendir", TreeDigest: treeDg.Proto()},
			},
		},
	}

	ds := mockDataSource{}
	entries, additionalEntries := cmd.entriesFromResult(ctx, ds, now)

	// gendir/hello.txt is in entries with CmdHash because isOutputFile walks up
	// to "out/Default/gendir", which is in outfiles.
	wantEntries := []hashfs.UpdateEntry{
		{
			Name: "out/Default/gendir/hello.txt",
			Entry: &merkletree.Entry{
				Name: "out/Default/gendir/hello.txt",
				Data: blob.NewData(ds.Source(ctx, d1, "out/Default/gendir/hello.txt"), d1),
			},
			UpdatedTime: now,
			ModTime:     now,
			IsChanged:   true,
			Mode:        0644,
			CmdHash:     []byte("test-cmd-hash"),
		},
		{
			Name: "out/Default/gendir",
			Entry: &merkletree.Entry{
				Name: "out/Default/gendir",
			},
			UpdatedTime: now,
			ModTime:     now,
			IsChanged:   true,
			Mode:        fs.FileMode(0755) | fs.ModeDir,
			CmdHash:     []byte("test-cmd-hash"),
		},
	}
	if diff := cmp.Diff(entries, wantEntries, cmpopts.IgnoreUnexported(hashfs.UpdateEntry{}, merkletree.Entry{}, blob.Data{}), cmpopts.IgnoreFields(hashfs.UpdateEntry{}, "Action")); diff != "" {
		t.Errorf("entries mismatch (-got +want):\n%s", diff)
	}
	// cmp.Diff ignores blob.Data's unexported fields, so assert the flattened
	// file's content digest explicitly: gendir/hello.txt must carry d1.
	gotHello := false
	for _, e := range entries {
		if e.Name != "out/Default/gendir/hello.txt" {
			continue
		}
		gotHello = true
		if got := e.Entry.Data.Digest(); got != d1 {
			t.Errorf("gendir/hello.txt digest = %v, want %v", got, d1)
		}
	}
	if !gotHello {
		t.Errorf("entries missing out/Default/gendir/hello.txt; got %v", entries)
	}
	if len(additionalEntries) != 0 {
		t.Errorf("additionalEntries: got %d, want 0", len(additionalEntries))
	}
}

// TestEntriesFromResult_DirOutput_SubdirsHaveCmdHash verifies every dir entry of a directory output carries CmdHash, not just the root.
// CmdHash marks an entry as generated output and drives state-reload reconciliation; subdirs are as much a product of the step as the root.
func TestEntriesFromResult_DirOutput_SubdirsHaveCmdHash(t *testing.T) {
	ctx := t.Context()
	now := time.Now()

	d1 := digest.Digest{Hash: "hash1", SizeBytes: 5}
	rootTreeDg := digest.Digest{Hash: "tree1", SizeBytes: 10}
	subTreeDg := digest.Digest{Hash: "tree2", SizeBytes: 8}
	deepTreeDg := digest.Digest{Hash: "tree3", SizeBytes: 6}

	cmd := &Cmd{
		WorkDir: "out/Default",
		OutputDirs: []path.Path{
			"out/Default/gendir",
		},
		outfiles: map[path.Path]bool{
			"out/Default/gendir": true,
		},
		outdirs: map[path.Path]bool{
			"out/Default/gendir": true,
		},
		CmdHash: []byte("test-cmd-hash"),
		actionResult: &rpb.ActionResult{
			OutputFiles: []*rpb.OutputFile{
				{Path: "gendir/hello.txt", Digest: d1.Proto()},
				{Path: "gendir/sub/nested.txt", Digest: d1.Proto()},
			},
			// The root dir and every subdir from merkletree.Traverse.
			OutputDirectories: []*rpb.OutputDirectory{
				{Path: "gendir", TreeDigest: rootTreeDg.Proto()},
				{Path: "gendir/sub", TreeDigest: subTreeDg.Proto()},
				{Path: "gendir/sub/deep", TreeDigest: deepTreeDg.Proto()},
			},
		},
	}

	ds := mockDataSource{}
	entries, _ := cmd.entriesFromResult(ctx, ds, now)

	// Every dir entry (root and subdirs) must be present with CmdHash.
	want := map[string]bool{
		"out/Default/gendir":          false,
		"out/Default/gendir/sub":      false,
		"out/Default/gendir/sub/deep": false,
	}
	for i := range entries {
		if _, ok := want[string(entries[i].Name)]; !ok {
			continue
		}
		want[string(entries[i].Name)] = true
		if len(entries[i].CmdHash) == 0 {
			t.Errorf("%s CmdHash is empty; want non-empty", entries[i].Name)
		}
	}
	for name, found := range want {
		if !found {
			t.Errorf("missing dir entry %s", name)
		}
	}
}

// TestEntriesFromResult_DirOutput_SymlinkInside verifies a symlink inside a directory output (flattened into result.OutputSymlinks) is recorded as a CmdHash'd entry.
func TestEntriesFromResult_DirOutput_SymlinkInside(t *testing.T) {
	ctx := t.Context()
	now := time.Now()

	treeDg := digest.Digest{Hash: "tree1", SizeBytes: 10}

	cmd := &Cmd{
		WorkDir: "out/Default",
		OutputDirs: []path.Path{
			"out/Default/gendir",
		},
		outfiles: map[path.Path]bool{
			"out/Default/gendir": true,
		},
		outdirs: map[path.Path]bool{
			"out/Default/gendir": true,
		},
		CmdHash: []byte("test-cmd-hash"),
		actionResult: &rpb.ActionResult{
			OutputSymlinks: []*rpb.OutputSymlink{
				{Path: "gendir/link", Target: "hello.txt"},
			},
			OutputDirectories: []*rpb.OutputDirectory{
				{Path: "gendir", TreeDigest: treeDg.Proto()},
			},
		},
	}

	ds := mockDataSource{}
	entries, additionalEntries := cmd.entriesFromResult(ctx, ds, now)

	var linkEnt *hashfs.UpdateEntry
	for i := range entries {
		if entries[i].Name == "out/Default/gendir/link" {
			linkEnt = &entries[i]
			break
		}
	}
	if linkEnt == nil {
		t.Fatalf("missing symlink entry out/Default/gendir/link; got entries: %v", entries)
	}
	if len(linkEnt.CmdHash) == 0 {
		t.Errorf("symlink CmdHash is empty; want non-empty")
	}
	if linkEnt.Mode&fs.ModeSymlink == 0 {
		t.Errorf("symlink mode = %v; want ModeSymlink bit set", linkEnt.Mode)
	}
	if linkEnt.Entry.Target != "hello.txt" {
		t.Errorf("symlink target = %q; want %q", linkEnt.Entry.Target, "hello.txt")
	}
	if len(additionalEntries) != 0 {
		t.Errorf("additionalEntries: got %d, want 0", len(additionalEntries))
	}
}

func TestIsOutputFile(t *testing.T) {
	cmd := &Cmd{
		outfiles: map[path.Path]bool{
			"out/Default/main.o": true,
			"out/Default/gendir": true,
		},
		outdirs: map[path.Path]bool{
			"out/Default/gendir": true,
		},
	}
	for _, tc := range []struct {
		name string
		path string
		want bool
	}{
		{name: "exact_match", path: "out/Default/main.o", want: true},
		{name: "file_under_file_output", path: "out/Default/main.o/nested", want: false},
		{name: "dir_match", path: "out/Default/gendir", want: true},
		{name: "file_under_dir", path: "out/Default/gendir/foo.txt", want: true},
		{name: "nested_under_dir", path: "out/Default/gendir/sub/bar.txt", want: true},
		{name: "deeply_nested_under_dir", path: "out/Default/gendir/a/b/c/d/e.txt", want: true},
		{name: "unrelated_file", path: "out/Default/other.o", want: false},
		{name: "partial_prefix", path: "out/Default/gendir_extra/foo.txt", want: false},
		{name: "absolute_path_no_match", path: "/usr/local/bin/tool", want: false},
		{name: "root_path", path: "/", want: false},
		{name: "empty_path", path: "", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := cmd.isOutputFile(path.Path(tc.path))
			if got != tc.want {
				t.Errorf("isOutputFile(%q) = %v; want %v", tc.path, got, tc.want)
			}
		})
	}
}

// TestIsOutputFile_ForwardSlashSemantics verifies isOutputFile uses path.Dir (always forward slash), not filepath.Dir.
// Regression guard: c.outfiles keys are forward-slash, so a filepath.Dir walk would fail to match parents on Windows (Linux can't prove this alone, since the two are identical there).
func TestIsOutputFile_ForwardSlashSemantics(t *testing.T) {
	cmd := &Cmd{
		outfiles: map[path.Path]bool{
			"out/Default/gendir": true,
		},
		outdirs: map[path.Path]bool{
			"out/Default/gendir": true,
		},
	}
	if !cmd.isOutputFile("out/Default/gendir/a/b/c.txt") {
		t.Error("isOutputFile should match a nested file under an output dir regardless of platform")
	}
}

type mockDataSource struct{}

func (mockDataSource) Source(ctx context.Context, d digest.Digest, name string) blob.Source {
	return nil
}

func (mockDataSource) Close(ctx context.Context) error { return nil }

// TestRecordPreOutputs verifies the pre-execution output snapshot for a racing
// remote racer (sharing hashFS with the local racer; the caller records outputs
// after the race is decided):
//
//   - Outputs that already exist on disk must be snapshotted, so that when the
//     remote side wins, runRacing's RecordOutputs can compare pre/post content
//     and honor restat_content. (My earlier fix skipped the snapshot entirely
//     and regressed this.)
//   - Outputs that do not exist yet must NOT be recorded as negative hashFS
//     entries: doing so races the local racer producing the same file and
//     poisons the cmdhash-less depfile, surfacing as a spurious
//     "failed to get depfile". (The original code regressed this.)
//
// This test fails for both wrong implementations and passes only for the
// existing-only snapshot.
func TestRecordPreOutputs(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "out"), 0o755); err != nil {
		t.Fatal(err)
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatalf("hashfs.New: %v", err)
	}
	defer hashFS.Close(ctx)

	// Three outputs the racing remote racer snapshots before execution:
	//   onDisk     - already materialized on local disk (a rebuild)
	//   hashfsOnly - left only in hashFS/CAS by a prior remote result, not on disk
	//   depfile    - absent from both disk and hashFS (a fresh action)
	onDisk := "out/ondisk.o"
	hashfsOnly := "out/remote.o"
	depfile := "out/foo.o.d"
	if err := os.WriteFile(filepath.Join(dir, onDisk), []byte("old object"), 0o644); err != nil {
		t.Fatal(err)
	}
	rd := digest.Digest{Hash: "remotehash", SizeBytes: 7}
	if err := hashFS.Update(ctx, dir, []hashfs.UpdateEntry{{
		Name:    path.Path(hashfsOnly),
		Entry:   &merkletree.Entry{Name: path.Path(hashfsOnly), Data: blob.NewData(nil, rd)},
		Mode:    0o644,
		CmdHash: []byte("cmdhash"),
	}}); err != nil {
		t.Fatalf("Update(%q): %v", hashfsOnly, err)
	}

	cmd := &Cmd{
		WorkspaceRoot: dir,
		Outputs:       []path.Path{path.Path(onDisk), path.Path(hashfsOnly)},
		Depfile:       path.Path(depfile),
		HashFS:        hashFS,
	}

	cmd.RecordPreOutputs(ctx)

	// (1) restat: both the on-disk output and the hashFS-only (cached, not
	// materialized locally) output must be in the snapshot (and preserved
	// across Clone), so a later RecordOutputs can compare pre/post content.
	// Dropping either dirties downstream steps under restat_content.
	for name, c := range map[string]*Cmd{"orig": cmd, "clone": cmd.Clone()} {
		got := map[string]bool{}
		for _, e := range c.preOutputEntries {
			got[string(e.Name)] = true
		}
		for _, want := range []string{onDisk, hashfsOnly} {
			if !got[want] {
				t.Errorf("%s: preOutputEntries missing %q; restat_content snapshot lost (have %v)", name, want, got)
			}
		}
	}

	// (2) no poison: the depfile is absent from both disk and hashFS, so it must
	// not be recorded as a negative hashFS entry. After the command writes it,
	// reading it back must succeed.
	if err := os.WriteFile(filepath.Join(dir, depfile), []byte("foo.o: foo.c\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := hashFS.ReadFile(ctx, dir, path.Path(depfile)); err != nil {
		t.Errorf("ReadFile(%q) after RecordPreOutputs = %v; want success (absent output must not be poisoned)", depfile, err)
	}
}

// TestEntriesFromResult_DirOutput_AuxiliaryInnerFile verifies a file inside a directory output is still recorded when its path is also an auxiliary log output.
// The auxiliary skip (IsAuxiliary && !outfiles[fname]) must not swallow inner files, which are never in c.outfiles (only the dir root is).
func TestEntriesFromResult_DirOutput_AuxiliaryInnerFile(t *testing.T) {
	ctx := t.Context()
	now := time.Now()

	d1 := digest.Digest{Hash: "hash1", SizeBytes: 5}
	cmd := &Cmd{
		WorkDir:                 "out/Default",
		OutputDirs:              []path.Path{"out/Default/gendir"},
		AuxiliaryLogOutputFiles: []path.Path{"out/Default/gendir/info.json"},
		outfiles: map[path.Path]bool{
			"out/Default/gendir": true,
		},
		outdirs: map[path.Path]bool{
			"out/Default/gendir": true,
		},
		CmdHash: []byte("test-cmd-hash"),
		actionResult: &rpb.ActionResult{
			OutputFiles: []*rpb.OutputFile{
				{Path: "gendir/info.json", Digest: d1.Proto()},
			},
		},
	}

	ds := mockDataSource{}
	entries, _ := cmd.entriesFromResult(ctx, ds, now)
	found := false
	for _, e := range entries {
		if e.Name == "out/Default/gendir/info.json" {
			found = true
		}
	}
	if !found {
		t.Errorf("dir-output inner file out/Default/gendir/info.json not recorded (dropped by auxiliary skip)")
	}
}

// TestRecordOutputsFromLocal_JailDepfile exercises the nsjail capture path with a depfile: each output (including the depfile) must be moved out of the jail exactly once.
// AllOutputs already includes the depfile, so a duplicate append would os.Rename it twice and the second rename fails ENOENT.
func TestRecordOutputsFromLocal_JailDepfile(t *testing.T) {
	ctx := t.Context()

	root := t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	jail := filepath.Join(root, "jail")
	if err := os.MkdirAll(jail, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jail, "foo.o"), []byte("obj"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jail, "foo.o.d"), []byte("foo.o: foo.c\n"), 0644); err != nil {
		t.Fatal(err)
	}

	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	if err := hashFS.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	c := &Cmd{
		WorkspaceRoot: root,
		PostProc: func(ctx context.Context, outputs []path.Path) error {
			for _, out := range outputs {
				outInJail := filepath.Join(jail, string(out))
				outAbs := filepath.Join(root, string(out))
				err := os.Rename(outInJail, outAbs)
				if err != nil {
					return err
				}
			}
			return nil
		},
		Outputs: []path.Path{"foo.o"},
		Depfile: "foo.o.d",
		HashFS:  hashFS,
	}
	c.InitOutputs()

	if err := c.RecordOutputsFromLocal(ctx, time.Now()); err != nil {
		t.Fatalf("RecordOutputsFromLocal: %v (depfile renamed twice out of jail)", err)
	}
	for _, out := range []string{"foo.o", "foo.o.d"} {
		if _, err := os.Stat(filepath.Join(root, out)); err != nil {
			t.Errorf("output %q not captured from jail: %v", out, err)
		}
	}
}

// TestRecordOutputsFromLocal_JailDepfileAlsoOutput covers a depfile path that is also a declared output: AllOutputs lists it twice but the jail capture must rename it only once.
func TestRecordOutputsFromLocal_JailDepfileAlsoOutput(t *testing.T) {
	ctx := t.Context()

	root := t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	jail := filepath.Join(root, "jail")
	if err := os.MkdirAll(jail, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jail, "foo.o"), []byte("obj"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jail, "foo.o.d"), []byte("foo.o: foo.c\n"), 0644); err != nil {
		t.Fatal(err)
	}

	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	if err := hashFS.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	// foo.o.d is both a declared output and the depfile.
	c := &Cmd{
		WorkspaceRoot: root,
		PostProc: func(ctx context.Context, outputs []path.Path) error {
			for _, out := range outputs {
				outInJail := filepath.Join(jail, string(out))
				outAbs := filepath.Join(root, string(out))
				err := os.Rename(outInJail, outAbs)
				if err != nil {
					return err
				}
			}
			return nil
		},
		Outputs: []path.Path{"foo.o", "foo.o.d"},
		Depfile: "foo.o.d",
		HashFS:  hashFS,
	}
	c.InitOutputs()

	if err := c.RecordOutputsFromLocal(ctx, time.Now()); err != nil {
		t.Fatalf("RecordOutputsFromLocal: %v (depfile-as-output renamed twice out of jail)", err)
	}
	for _, out := range []string{"foo.o", "foo.o.d"} {
		if _, err := os.Stat(filepath.Join(root, out)); err != nil {
			t.Errorf("output %q not captured from jail: %v", out, err)
		}
	}
}

// TestComputeOutputEntries_EdgeHashOutput checks that only EdgeHashOutput
// gets the edge hash, whatever the order of the entries and of Outputs is.
func TestComputeOutputEntries_EdgeHashOutput(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  *Cmd
	}{
		{
			name: "dir-only",
			cmd: &Cmd{
				OutputDirs:     []path.Path{"out/Default/gen"},
				EdgeHashOutput: "out/Default/gen",
			},
		},
		{
			// A two-phase cache hit puts the outputs that tap discovered,
			// and the directories, into Outputs.
			name: "dir-only-after-cache-replay",
			cmd: &Cmd{
				Outputs:        []path.Path{"out/Default/a.txt", "out/Default/gen"},
				OutputDirs:     []path.Path{"out/Default/gen"},
				EdgeHashOutput: "out/Default/gen",
			},
		},
		{
			name: "dir-before-file",
			cmd: &Cmd{
				Outputs:        []path.Path{"out/Default/a.txt"},
				OutputDirs:     []path.Path{"out/Default/gen"},
				EdgeHashOutput: "out/Default/gen",
			},
		},
		{
			name: "file-before-dir",
			cmd: &Cmd{
				Outputs:        []path.Path{"out/Default/a.txt"},
				OutputDirs:     []path.Path{"out/Default/gen"},
				EdgeHashOutput: "out/Default/a.txt",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.cmd
			c.WorkDir = "out/Default"
			c.EdgeHash = []byte("edge-hash")
			c.CmdHash = []byte("cmd-hash")
			// entriesFromResult emits files before the directory node.
			entries := []hashfs.UpdateEntry{
				{Name: "out/Default/a.txt", Entry: &merkletree.Entry{Name: "out/Default/a.txt"}, Mode: 0644, IsChanged: true},
				{Name: "out/Default/gen/inner.txt", Entry: &merkletree.Entry{Name: "out/Default/gen/inner.txt"}, Mode: 0644, IsChanged: true},
				{Name: "out/Default/gen", Entry: &merkletree.Entry{Name: "out/Default/gen"}, Mode: fs.ModeDir | 0755, IsChanged: true},
			}
			for _, e := range c.computeOutputEntries(entries, time.Unix(2000, 0), c.CmdHash) {
				want := ""
				if e.Name == c.EdgeHashOutput {
					want = "edge-hash"
				}
				if string(e.EdgeHash) != want {
					t.Errorf("EdgeHash of %s=%q; want %q", e.Name, e.EdgeHash, want)
				}
			}
		})
	}
}

func TestComputeOutputEntries_RestatContentEmptyFile(t *testing.T) {
	emptyData := blob.FromBytes(digest.SHA256, "empty", nil)
	preTime := time.Unix(1000, 0)
	postTime := time.Unix(2000, 0)

	c := &Cmd{
		WorkDir:       "out/Default",
		Outputs:       []path.Path{"out/Default/foo.stamp"},
		RestatContent: true,
		CmdHash:       []byte("cmd-hash"),
		EdgeHash:      []byte("edge-hash"),
		preOutputEntries: []hashfs.UpdateEntry{
			{
				Name:    "out/Default/foo.stamp",
				Entry:   &merkletree.Entry{Name: "out/Default/foo.stamp", Data: emptyData},
				ModTime: preTime,
			},
		},
	}
	entries := []hashfs.UpdateEntry{
		{
			Name:      "out/Default/foo.stamp",
			Entry:     &merkletree.Entry{Name: "out/Default/foo.stamp", Data: emptyData},
			ModTime:   postTime,
			IsChanged: true,
		},
	}
	got := c.computeOutputEntries(entries, postTime, c.CmdHash)
	if len(got) != 1 {
		t.Fatalf("len(got)=%d; want 1", len(got))
	}
	if got[0].IsChanged {
		t.Errorf("got[0].IsChanged=%v; want false", got[0].IsChanged)
	}
	if !got[0].ModTime.Equal(preTime) {
		t.Errorf("got[0].ModTime=%v; want %v", got[0].ModTime, preTime)
	}
	if !got[0].UpdatedTime.Equal(postTime) {
		t.Errorf("got[0].UpdatedTime=%v; want %v", got[0].UpdatedTime, postTime)
	}
}

func TestRecordOutputsFromLocal_RestatContent(t *testing.T) {
	preTime := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	now := time.Now().Truncate(time.Second)

	tests := []struct {
		name          string
		restat        bool
		restatContent bool
		preOnDisk     bool
		preContent    string
		postContent   string
		skipWrite     bool
		keepPreMtime  bool
		wantChanged   bool
		wantMtime     time.Time
	}{
		{
			name:          "local_overwrite_same_content",
			restat:        true,
			restatContent: true,
			preOnDisk:     true,
			preContent:    "hello world",
			postContent:   "hello world",
			wantChanged:   false,
			wantMtime:     preTime,
		},
		{
			name:          "local_overwrite_same_mtime_diff_size",
			restat:        true,
			restatContent: true,
			preOnDisk:     true,
			preContent:    "hello",
			postContent:   "hello world",
			keepPreMtime:  true,
			wantChanged:   true,
			wantMtime:     now,
		},
		{
			name:          "bwob_remote_pre_local_overwrite_same_content",
			restat:        true,
			restatContent: true,
			preOnDisk:     false,
			preContent:    "hello world",
			postContent:   "hello world",
			wantChanged:   false,
			wantMtime:     preTime,
		},
		{
			name:          "bwob_remote_pre_local_overwrite_diff_content_same_size",
			restat:        true,
			restatContent: true,
			preOnDisk:     false,
			preContent:    "hello world",
			postContent:   "HELLO WORLD",
			wantChanged:   true,
			wantMtime:     now,
		},
		{
			name:          "bwob_remote_pre_local_overwrite_diff_size",
			restat:        true,
			restatContent: true,
			preOnDisk:     false,
			preContent:    "hello",
			postContent:   "hello world",
			wantChanged:   true,
			wantMtime:     now,
		},
		{
			name:          "local_untouched_preserves_mtime",
			restat:        true,
			restatContent: true,
			preOnDisk:     true,
			preContent:    "hello world",
			skipWrite:     true,
			wantChanged:   false,
			wantMtime:     preTime,
		},
		{
			name:          "local_overwrite_empty_file_same_content",
			restat:        true,
			restatContent: true,
			preOnDisk:     false,
			preContent:    "",
			postContent:   "",
			wantChanged:   false,
			wantMtime:     preTime,
		},
		{
			name:          "restat_content_false_uses_mtime",
			restat:        true,
			restatContent: false,
			preOnDisk:     false,
			preContent:    "hello world",
			postContent:   "hello world",
			wantChanged:   true,
		},
		{
			name:          "restat_content_false_untouched_preserves_mtime",
			restat:        true,
			restatContent: false,
			preOnDisk:     true,
			preContent:    "hello world",
			skipWrite:     true,
			wantChanged:   false,
			wantMtime:     preTime,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			hfs, err := hashfs.New(ctx, hashfs.Option{})
			if err != nil {
				t.Fatal(err)
			}
			defer hfs.Close(ctx)
			if err := hfs.WaitReady(ctx); err != nil {
				t.Fatal(err)
			}

			outRel := path.Path("out/Default/foo.jar")
			outAbs := filepath.Join(dir, filepath.FromSlash(string(outRel)))
			if err := os.MkdirAll(filepath.Dir(outAbs), 0755); err != nil {
				t.Fatal(err)
			}

			preData := blob.FromBytes(digest.SHA256, string(outRel), []byte(tc.preContent))
			if tc.preOnDisk {
				if err := os.WriteFile(outAbs, []byte(tc.preContent), 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(outAbs, time.Time{}, preTime); err != nil {
					t.Fatal(err)
				}
			}
			err = hfs.Update(ctx, dir, []hashfs.UpdateEntry{{
				Name: outRel,
				Entry: &merkletree.Entry{
					Name: outRel,
					Data: preData,
				},
				Size:        int64(len(tc.preContent)),
				Mode:        0644,
				ModTime:     preTime,
				UpdatedTime: preTime,
				CmdHash:     []byte("prev-cmd"),
				IsLocal:     tc.preOnDisk,
			}})
			if err != nil {
				t.Fatal(err)
			}

			c := &Cmd{
				WorkspaceRoot: dir,
				WorkDir:       "out/Default",
				Outputs:       []path.Path{outRel},
				Restat:        tc.restat,
				RestatContent: tc.restatContent,
				HashFS:        hfs,
				CmdHash:       []byte("new-cmd"),
				EdgeHash:      []byte("edge"),
			}
			c.InitOutputs()
			c.RecordPreOutputs(ctx)

			if !tc.skipWrite {
				if err := os.WriteFile(outAbs, []byte(tc.postContent), 0644); err != nil {
					t.Fatal(err)
				}
				if tc.keepPreMtime {
					if err := os.Chtimes(outAbs, time.Time{}, preTime); err != nil {
						t.Fatal(err)
					}
				}
			}

			if err := c.RecordOutputsFromLocal(ctx, now); err != nil {
				t.Fatalf("RecordOutputsFromLocal: %v", err)
			}

			fi, err := hfs.Stat(ctx, dir, outRel)
			if err != nil {
				t.Fatalf("Stat: %v", err)
			}
			if fi.IsChanged() != tc.wantChanged {
				t.Errorf("IsChanged=%t; want %t", fi.IsChanged(), tc.wantChanged)
			}
			if !tc.wantMtime.IsZero() {
				if !fi.ModTime().Equal(tc.wantMtime) {
					t.Errorf("hashfs ModTime=%v; want %v", fi.ModTime(), tc.wantMtime)
				}
				lfi, err := os.Lstat(outAbs)
				if err != nil {
					t.Fatal(err)
				}
				if !lfi.ModTime().Equal(tc.wantMtime) {
					t.Errorf("disk ModTime=%v; want %v", lfi.ModTime(), tc.wantMtime)
				}
			}
		})
	}
}

func TestRecordOutputsFromLocal_RestatContent_DirOutput(t *testing.T) {
	preTime := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	now := time.Now().Truncate(time.Second)

	ctx := t.Context()
	dir := t.TempDir()
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	outRel := path.Path("out/Default/Foo.framework")
	outAbs := filepath.Join(dir, filepath.FromSlash(string(outRel)))
	nestedAbs := filepath.Join(outAbs, "inner.txt")
	if err := os.MkdirAll(outAbs, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nestedAbs, []byte("v1"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(outAbs, time.Time{}, preTime); err != nil {
		t.Fatal(err)
	}
	err = hfs.Update(ctx, dir, []hashfs.UpdateEntry{{
		Name:        outRel,
		Entry:       &merkletree.Entry{Name: outRel},
		Mode:        fs.ModeDir | 0755,
		ModTime:     preTime,
		UpdatedTime: preTime,
		CmdHash:     []byte("prev-cmd"),
		IsLocal:     true,
	}})
	if err != nil {
		t.Fatal(err)
	}

	c := &Cmd{
		WorkspaceRoot: dir,
		WorkDir:       "out/Default",
		Outputs:       []path.Path{outRel},
		Restat:        true,
		RestatContent: true,
		HashFS:        hfs,
		CmdHash:       []byte("new-cmd"),
		EdgeHash:      []byte("edge"),
	}
	c.InitOutputs()
	c.RecordPreOutputs(ctx)

	// Editing an existing nested file leaves the directory's own mtime unchanged.
	if err := os.WriteFile(nestedAbs, []byte("v2"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(outAbs, time.Time{}, preTime); err != nil {
		t.Fatal(err)
	}

	if err := c.RecordOutputsFromLocal(ctx, now); err != nil {
		t.Fatalf("RecordOutputsFromLocal: %v", err)
	}
	fi, err := hfs.Stat(ctx, dir, outRel)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if !fi.IsChanged() {
		t.Errorf("IsChanged=false; want true for directory output under RestatContent")
	}
}

type severityTextHandler struct {
	buf *syncBuf
}

func (severityTextHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h severityTextHandler) Handle(_ context.Context, r slog.Record) error {
	sev := "Info"
	switch {
	case r.Level >= slog.LevelError:
		sev = "Error"
	case r.Level >= slog.LevelWarn:
		sev = "Warning"
	}
	_, err := fmt.Fprintf(h.buf, "%s %s\n", sev, r.Message)
	return err
}

func (h severityTextHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h severityTextHandler) WithGroup(string) slog.Handler      { return h }

func captureSeverityLog(t *testing.T, buf *syncBuf) {
	t.Helper()
	orig := slog.Default()
	origLogWriter := log.Writer()
	origLogFlags := log.Flags()
	slog.SetDefault(slog.New(severityTextHandler{buf: buf}))
	t.Cleanup(func() {
		slog.SetDefault(orig)
		log.SetOutput(origLogWriter)
		log.SetFlags(origLogFlags)
	})
}

func TestRecordOutputsFromLocal_EmptyRestatLogging(t *testing.T) {
	preTime := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	now := time.Now().Truncate(time.Second)

	tests := []struct {
		name          string
		restat        bool
		restatContent bool
		noPre         bool
		isDir         bool
		isDepfile     bool
		preContent    string
		postContent   string
		skipWrite     bool
		wantLogs      []string
		forbidLogs    []string
	}{
		{
			name:          "restat_content_true_empty_rewritten_warns",
			restat:        true,
			restatContent: true,
			preContent:    "",
			postContent:   "",
			wantLogs:      []string{`Warning restat_content: local empty output mtime restored "out/Default/foo.stamp"`},
			forbidLogs:    []string{"restat: empty file"},
		},
		{
			name:          "restat_content_true_empty_untouched_silent",
			restat:        true,
			restatContent: true,
			preContent:    "",
			skipWrite:     true,
			forbidLogs:    []string{"Warning", "restat_content:", "restat: empty file"},
		},
		{
			name:          "restat_content_true_nonempty_rewritten_info_only",
			restat:        true,
			restatContent: true,
			preContent:    "hello",
			postContent:   "hello",
			wantLogs:      []string{`Info restat_content: local output mtime restored "out/Default/foo.stamp"`},
			forbidLogs:    []string{"Warning", "restat: empty file"},
		},
		{
			name:          "restat_content_true_empty_depfile_no_warning",
			restat:        true,
			restatContent: true,
			isDepfile:     true,
			preContent:    "",
			postContent:   "",
			forbidLogs:    []string{"Warning", "restat: empty file"},
		},
		{
			name:          "restat_content_false_empty_rewritten_info",
			restat:        true,
			restatContent: false,
			preContent:    "",
			postContent:   "",
			wantLogs:      []string{`Info restat: empty file "out/Default/foo.stamp"`, "(restat_content=false)"},
			forbidLogs:    []string{"Warning", "restat_content: local"},
		},
		{
			name:          "restat_content_false_empty_untouched_silent",
			restat:        true,
			restatContent: false,
			preContent:    "",
			skipWrite:     true,
			forbidLogs:    []string{"Warning", "restat: empty file"},
		},
		{
			name:          "restat_content_false_nonempty_rewritten_silent",
			restat:        true,
			restatContent: false,
			preContent:    "hello",
			postContent:   "hello",
			forbidLogs:    []string{"Warning", "restat: empty file"},
		},
		{
			name:          "restat_content_false_empty_new_file_silent",
			restat:        true,
			restatContent: false,
			noPre:         true,
			postContent:   "",
			forbidLogs:    []string{"Warning", "restat: empty file"},
		},
		{
			name:          "restat_content_false_dir_silent",
			restat:        true,
			restatContent: false,
			isDir:         true,
			forbidLogs:    []string{"Warning restat", "restat: empty file", "restat_content:"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			hfs, err := hashfs.New(ctx, hashfs.Option{})
			if err != nil {
				t.Fatal(err)
			}
			defer hfs.Close(ctx)
			if err := hfs.WaitReady(ctx); err != nil {
				t.Fatal(err)
			}

			outRel := path.Path("out/Default/foo.stamp")
			outAbs := filepath.Join(dir, filepath.FromSlash(string(outRel)))
			if err := os.MkdirAll(filepath.Dir(outAbs), 0755); err != nil {
				t.Fatal(err)
			}

			if !tc.noPre {
				if tc.isDir {
					if err := os.MkdirAll(outAbs, 0755); err != nil {
						t.Fatal(err)
					}
					if err := os.Chtimes(outAbs, time.Time{}, preTime); err != nil {
						t.Fatal(err)
					}
					err = hfs.Update(ctx, dir, []hashfs.UpdateEntry{{
						Name:        outRel,
						Entry:       &merkletree.Entry{Name: outRel},
						Mode:        fs.ModeDir | 0755,
						ModTime:     preTime,
						UpdatedTime: preTime,
						CmdHash:     []byte("prev-cmd"),
						IsLocal:     true,
					}})
				} else {
					if err := os.WriteFile(outAbs, []byte(tc.preContent), 0644); err != nil {
						t.Fatal(err)
					}
					if err := os.Chtimes(outAbs, time.Time{}, preTime); err != nil {
						t.Fatal(err)
					}
					preData := blob.FromBytes(digest.SHA256, string(outRel), []byte(tc.preContent))
					err = hfs.Update(ctx, dir, []hashfs.UpdateEntry{{
						Name: outRel,
						Entry: &merkletree.Entry{
							Name: outRel,
							Data: preData,
						},
						Size:        int64(len(tc.preContent)),
						Mode:        0644,
						ModTime:     preTime,
						UpdatedTime: preTime,
						CmdHash:     []byte("prev-cmd"),
						IsLocal:     true,
					}})
				}
				if err != nil {
					t.Fatal(err)
				}
			}

			c := &Cmd{
				WorkspaceRoot: dir,
				WorkDir:       "out/Default",
				Outputs:       []path.Path{outRel},
				Restat:        tc.restat,
				RestatContent: tc.restatContent,
				HashFS:        hfs,
				CmdHash:       []byte("new-cmd"),
				EdgeHash:      []byte("edge"),
			}
			if tc.isDepfile {
				c.Depfile = outRel
			}
			c.InitOutputs()
			c.RecordPreOutputs(ctx)

			if tc.isDir {
				if err := os.Chtimes(outAbs, time.Time{}, now); err != nil {
					t.Fatal(err)
				}
			} else if !tc.skipWrite {
				if err := os.WriteFile(outAbs, []byte(tc.postContent), 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(outAbs, time.Time{}, now); err != nil {
					t.Fatal(err)
				}
			}

			var logBuf syncBuf
			captureSeverityLog(t, &logBuf)
			if err := c.RecordOutputsFromLocal(ctx, now); err != nil {
				t.Fatalf("RecordOutputsFromLocal: %v", err)
			}

			logs := logBuf.String()
			for _, want := range tc.wantLogs {
				if !strings.Contains(logs, want) {
					t.Errorf("logs missing %q;\ngot:\n%s", want, logs)
				}
			}
			for _, forbid := range tc.forbidLogs {
				if strings.Contains(logs, forbid) {
					t.Errorf("logs unexpectedly contain %q;\ngot:\n%s", forbid, logs)
				}
			}
		})
	}
}

func TestRecordOutputs_EmptyRestatLogging(t *testing.T) {
	preTime := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	now := time.Now().Truncate(time.Second)

	tests := []struct {
		name          string
		restat        bool
		restatContent bool
		noPre         bool
		isDepfile     bool
		preContent    string
		postContent   string
		wantLogs      []string
		forbidLogs    []string
	}{
		{
			name:          "restat_content_true_empty_restored_warns",
			restat:        true,
			restatContent: true,
			preContent:    "",
			postContent:   "",
			wantLogs:      []string{`Warning restat_content: remote empty output mtime restored "out/Default/foo.stamp"`},
			forbidLogs:    []string{"restat: empty file"},
		},
		{
			name:          "restat_content_true_empty_new_file_silent",
			restat:        true,
			restatContent: true,
			noPre:         true,
			postContent:   "",
			forbidLogs:    []string{"Warning", "restat: empty file"},
		},
		{
			name:          "restat_content_true_nonempty_restored_no_warning",
			restat:        true,
			restatContent: true,
			preContent:    "hello",
			postContent:   "hello",
			forbidLogs:    []string{"Warning", "restat: empty file"},
		},
		{
			name:          "restat_content_true_empty_depfile_no_warning",
			restat:        true,
			restatContent: true,
			isDepfile:     true,
			preContent:    "",
			postContent:   "",
			forbidLogs:    []string{"Warning", "restat: empty file"},
		},
		{
			name:          "restat_content_false_empty_info",
			restat:        true,
			restatContent: false,
			preContent:    "",
			postContent:   "",
			wantLogs:      []string{`Info restat: empty file "out/Default/foo.stamp"`, "(restat_content=false)"},
			forbidLogs:    []string{"Warning", "restat_content: remote"},
		},
		{
			name:          "restat_content_false_nonempty_silent",
			restat:        true,
			restatContent: false,
			preContent:    "hello",
			postContent:   "hello",
			forbidLogs:    []string{"Warning", "restat: empty file"},
		},
		{
			name:          "restat_content_false_empty_new_file_silent",
			restat:        true,
			restatContent: false,
			noPre:         true,
			postContent:   "",
			forbidLogs:    []string{"Warning", "restat: empty file"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			hfs, err := hashfs.New(ctx, hashfs.Option{})
			if err != nil {
				t.Fatal(err)
			}
			defer hfs.Close(ctx)
			if err := hfs.WaitReady(ctx); err != nil {
				t.Fatal(err)
			}

			outRel := path.Path("out/Default/foo.stamp")
			ds := blob.NewStore()
			if !tc.noPre {
				preData := blob.FromBytes(digest.SHA256, string(outRel), []byte(tc.preContent))
				ds.Set(preData)
				err = hfs.Update(ctx, dir, []hashfs.UpdateEntry{{
					Name: outRel,
					Entry: &merkletree.Entry{
						Name: outRel,
						Data: preData,
					},
					Size:        int64(len(tc.preContent)),
					Mode:        0644,
					ModTime:     preTime,
					UpdatedTime: preTime,
					CmdHash:     []byte("prev-cmd"),
				}})
				if err != nil {
					t.Fatal(err)
				}
			}

			c := &Cmd{
				WorkspaceRoot: dir,
				WorkDir:       "out/Default",
				Outputs:       []path.Path{outRel},
				Restat:        tc.restat,
				RestatContent: tc.restatContent,
				HashFS:        hfs,
				CmdHash:       []byte("new-cmd"),
				EdgeHash:      []byte("edge"),
			}
			if tc.isDepfile {
				c.Outputs = nil
				c.Depfile = outRel
			}
			c.InitOutputs()
			c.RecordPreOutputs(ctx)

			postData := blob.FromBytes(digest.SHA256, string(outRel), []byte(tc.postContent))
			ds.Set(postData)
			c.SetActionResult(&rpb.ActionResult{
				OutputFiles: []*rpb.OutputFile{
					{Path: "foo.stamp", Digest: postData.Digest().Proto()},
				},
			}, false)

			var logBuf syncBuf
			captureSeverityLog(t, &logBuf)
			if err := c.RecordOutputs(ctx, storeDataSource{s: ds}, now); err != nil {
				t.Fatalf("RecordOutputs: %v", err)
			}

			logs := logBuf.String()
			for _, want := range tc.wantLogs {
				if !strings.Contains(logs, want) {
					t.Errorf("logs missing %q;\ngot:\n%s", want, logs)
				}
			}
			for _, forbid := range tc.forbidLogs {
				if strings.Contains(logs, forbid) {
					t.Errorf("logs unexpectedly contain %q;\ngot:\n%s", forbid, logs)
				}
			}
		})
	}
}

func TestContentCutoff(t *testing.T) {
	data := func(s string) blob.Data {
		return blob.FromBytes(digest.SHA256, s, []byte(s))
	}
	ent := func(name string, d blob.Data, isLocal bool) hashfs.UpdateEntry {
		return hashfs.UpdateEntry{
			Name:      path.Path(name),
			Entry:     &merkletree.Entry{Name: path.Path(name), Data: d},
			ModTime:   time.Unix(2000, 0),
			IsLocal:   isLocal,
			IsChanged: true,
		}
	}
	preEnt := func(name string, d blob.Data) hashfs.UpdateEntry {
		e := ent(name, d, false)
		e.ModTime = time.Unix(1000, 0)
		return e
	}
	empty := data("")
	for _, tc := range []struct {
		name       string
		pre        []hashfs.UpdateEntry
		entries    []hashfs.UpdateEntry
		want       bool
		wantReason string
	}{
		{
			name:       "unchanged",
			pre:        []hashfs.UpdateEntry{preEnt("out/a", data("a")), preEnt("out/b", empty)},
			entries:    []hashfs.UpdateEntry{ent("out/a", data("a"), false), ent("out/b", empty, false)},
			want:       true,
			wantReason: "unchanged",
		},
		{
			name:       "one_output_changed",
			pre:        []hashfs.UpdateEntry{preEnt("out/a", data("a")), preEnt("out/b", data("b"))},
			entries:    []hashfs.UpdateEntry{ent("out/a", data("a"), false), ent("out/b", data("B"), false)},
			wantReason: "changed out/b",
		},
		{
			name:       "no_pre_entry",
			pre:        []hashfs.UpdateEntry{preEnt("out/a", data("a"))},
			entries:    []hashfs.UpdateEntry{ent("out/a", data("a"), false), ent("out/b", data("b"), false)},
			wantReason: "no pre entry out/b",
		},
		{
			name:       "local",
			pre:        []hashfs.UpdateEntry{preEnt("out/a", data("a"))},
			entries:    []hashfs.UpdateEntry{ent("out/a", data("a"), true)},
			wantReason: "local out/a",
		},
		{
			name:       "no_digest",
			pre:        []hashfs.UpdateEntry{{Name: "out/a", ModTime: time.Unix(1000, 0)}},
			entries:    []hashfs.UpdateEntry{ent("out/a", data("a"), false)},
			wantReason: "no digest out/a",
		},
		{
			name:       "all_outputs_empty",
			pre:        []hashfs.UpdateEntry{preEnt("out/a.stamp", empty)},
			entries:    []hashfs.UpdateEntry{ent("out/a.stamp", empty, false)},
			wantReason: "all outputs empty",
		},
		{
			name:       "changed_depfile_ignored",
			pre:        []hashfs.UpdateEntry{preEnt("out/a", data("a")), preEnt("out/a.d", data("a: x"))},
			entries:    []hashfs.UpdateEntry{ent("out/a", data("a"), false), ent("out/a.d", data("a: y"), false)},
			want:       true,
			wantReason: "unchanged",
		},
		{
			name:       "only_depfile",
			pre:        []hashfs.UpdateEntry{preEnt("out/a.d", data("a: x"))},
			entries:    []hashfs.UpdateEntry{ent("out/a.d", data("a: x"), false)},
			wantReason: "no outputs",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Cmd{
				Depfile:          "out/a.d",
				CutoffContent:    true,
				preOutputEntries: tc.pre,
			}
			got, reason := c.contentCutoff(tc.entries)
			if got != tc.want || reason != tc.wantReason {
				t.Errorf("contentCutoff()=%t, %q; want %t, %q", got, reason, tc.want, tc.wantReason)
			}
		})
	}
}

func TestApplyContentCutoff(t *testing.T) {
	d := blob.FromBytes(digest.SHA256, "a", []byte("a"))
	preTime := time.Unix(1000, 0)
	postTime := time.Unix(2000, 0)
	c := &Cmd{
		WorkDir:       "out/Default",
		Outputs:       []path.Path{"out/Default/a"},
		Depfile:       "out/Default/a.d",
		CutoffContent: true,
		CmdHash:       []byte("cmd-hash"),
		preOutputEntries: []hashfs.UpdateEntry{
			{Name: "out/Default/a", Entry: &merkletree.Entry{Name: "out/Default/a", Data: d}, ModTime: preTime},
			{Name: "out/Default/a.d", Entry: &merkletree.Entry{Name: "out/Default/a.d", Data: d}, ModTime: preTime},
		},
	}
	entries := []hashfs.UpdateEntry{
		{Name: "out/Default/a", Entry: &merkletree.Entry{Name: "out/Default/a", Data: d}, ModTime: postTime, IsChanged: true},
		{Name: "out/Default/a.d", Entry: &merkletree.Entry{Name: "out/Default/a.d", Data: d}, ModTime: postTime, IsChanged: true},
	}
	cutoff, reason := c.contentCutoff(entries)
	if !cutoff {
		t.Fatalf("contentCutoff()=false, %q; want true", reason)
	}
	got := c.computeOutputEntries(entries, postTime, c.CmdHash)
	c.applyContentCutoff(got)
	if got[0].IsChanged || !got[0].ModTime.Equal(preTime) || !got[0].UpdatedTime.Equal(postTime) {
		t.Errorf("output: IsChanged=%t ModTime=%v UpdatedTime=%v; want false, %v, %v", got[0].IsChanged, got[0].ModTime, got[0].UpdatedTime, preTime, postTime)
	}
	// The depfile is recorded as usual.
	if !got[1].IsChanged || !got[1].ModTime.Equal(postTime) {
		t.Errorf("depfile: IsChanged=%t ModTime=%v; want true, %v", got[1].IsChanged, got[1].ModTime, postTime)
	}
}

// singleFileDirTree registers a REAPI tree blob (and its content blob) for a
// directory containing exactly one file, and returns the tree digest.
func singleFileDirTree(t *testing.T, ds *blob.Store, member, content string) digest.Digest {
	t.Helper()
	cd := blob.FromBytes(digest.SHA256, member, []byte(content))
	ds.Set(cd)
	tree := &rpb.Tree{Root: &rpb.Directory{Files: []*rpb.FileNode{{Name: member, Digest: cd.Digest().Proto()}}}}
	td, err := blob.FromProtoMessage(digest.SHA256, tree)
	if err != nil {
		t.Fatal(err)
	}
	ds.Set(td)
	return td.Digest()
}

// TestRecordOutputs_DirTreeReplacesStaleMembers is a regression test: when a
// remote/cache directory output is re-recorded with a different tree, members
// from the previous tree must not linger. Recording flattens and upserts the
// new tree but, without an explicit prune, HashFS.Update merges it into the old
// one (the local path avoids this by reading disk truth), so a consumer could
// still see the removed member.
func TestRecordOutputs_DirTreeReplacesStaleMembers(t *testing.T) {
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hashFS.Close(ctx) })
	if err := hashFS.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	ds := blob.NewStore()
	td1 := singleFileDirTree(t, ds, "old.txt", "OLD")
	td2 := singleFileDirTree(t, ds, "new.txt", "NEW")

	c := &Cmd{
		WorkspaceRoot: root,
		HashFS:        hashFS,
		OutputDirs:    []path.Path{"gen"},
		CmdHash:       []byte("cmd"),
		EdgeHash:      []byte("edge"),
	}
	c.InitOutputs()
	result := func(td digest.Digest) *rpb.ActionResult {
		return &rpb.ActionResult{OutputDirectories: []*rpb.OutputDirectory{{Path: "gen", TreeDigest: td.Proto()}}}
	}
	dsrc := storeDataSource{s: ds}

	c.SetActionResult(result(td1), false)
	if err := c.RecordOutputs(ctx, dsrc, time.Now()); err != nil {
		t.Fatalf("RecordOutputs #1: %v", err)
	}
	if _, err := hashFS.Stat(ctx, root, "gen/old.txt"); err != nil {
		t.Fatalf("after #1: gen/old.txt should be recorded: %v", err)
	}

	// Re-record the same dir output (same cmd/edge/action) with a different tree.
	c.SetActionResult(result(td2), false)
	if err := c.RecordOutputs(ctx, dsrc, time.Now()); err != nil {
		t.Fatalf("RecordOutputs #2: %v", err)
	}
	if _, err := hashFS.Stat(ctx, root, "gen/new.txt"); err != nil {
		t.Errorf("after #2: gen/new.txt missing: %v", err)
	}
	if _, err := hashFS.Stat(ctx, root, "gen/old.txt"); err == nil {
		t.Errorf("after #2: gen/old.txt still present; the new tree must replace the old, not merge")
	}
}

// TestInputTree_RejectsDirectoryRemoteInput verifies a directory (trailing-slash) RemoteInputs value is rejected.
// HashFS.Entries would expand it into files, so no entry would match it and the remap would be silently dropped.
func TestInputTree_RejectsDirectoryRemoteInput(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "remote"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "remote/extracted"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	if err := hashFS.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	c := &Cmd{
		WorkspaceRoot: root,
		WorkDir:       "out/siso",
		HashFS:        hashFS,
		Inputs:        []path.Path{"remote/extracted"},
		RemoteInputs: map[path.Path]path.Path{
			"remote/extracted": "obj/extracted/",
		},
	}
	_, err = c.inputTree(ctx)
	if !errors.Is(err, errDirRemoteInput) {
		t.Errorf("inputTree error = %v; want %v", err, errDirRemoteInput)
	}
}

// TestInputTree_RemoteInputsReplaceOnlyStepInputs checks that a remote
// input replaces an input the step has and stays out of the tree of a
// step that doesn't have it.
func TestInputTree_RemoteInputsReplaceOnlyStepInputs(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	for _, f := range []string{"src/a.cc", "tools/host/tool", "tools/x64/tool", "gperf/host/gperf", "gperf/x64/gperf"} {
		if err := os.MkdirAll(filepath.Join(root, filepath.Dir(f)), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, f), []byte(f), 0644); err != nil {
			t.Fatal(err)
		}
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	if err := hashFS.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	want, err := hashFS.Entries(ctx, root, []path.Path{"tools/x64/tool"})
	if err != nil {
		t.Fatal(err)
	}

	c := &Cmd{
		WorkspaceRoot: root,
		WorkDir:       "out/siso",
		HashFS:        hashFS,
		Inputs:        []path.Path{"src/a.cc", "tools/host/tool"},
		RemoteInputs: map[path.Path]path.Path{
			"tools/host/tool":  "tools/x64/tool",
			"gperf/host/gperf": "gperf/x64/gperf",
		},
	}
	buf, err := c.inputTree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[path.Path]merkletree.Entry{}
	for _, e := range *buf {
		got[e.Name] = e
	}
	if _, ok := got["gperf/host/gperf"]; ok {
		t.Errorf("inputTree has gperf/host/gperf, which the step doesn't have")
	}
	tool, ok := got["tools/host/tool"]
	if !ok {
		t.Fatalf("inputTree lacks tools/host/tool")
	}
	if tool.Data.Digest() != want[0].Data.Digest() {
		t.Errorf("tools/host/tool digest=%v; want %v of tools/x64/tool", tool.Data.Digest(), want[0].Data.Digest())
	}
	if _, ok := got["src/a.cc"]; !ok {
		t.Errorf("inputTree lacks src/a.cc")
	}
}

// TestDeclaredOutputsAndAllOutputs verifies DeclaredOutputs returns file and directory outputs without the depfile, and AllOutputs adds the depfile.
func TestDeclaredOutputsAndAllOutputs(t *testing.T) {
	for _, tc := range []struct {
		name         string
		cmd          Cmd
		wantDeclared []string
		wantAll      []string
	}{
		{
			name:         "files_only",
			cmd:          Cmd{Outputs: []path.Path{"a.o", "b.o"}},
			wantDeclared: []string{"a.o", "b.o"},
			wantAll:      []string{"a.o", "b.o"},
		},
		{
			name:         "files_and_dirs",
			cmd:          Cmd{Outputs: []path.Path{"a.o"}, OutputDirs: []path.Path{"gen"}},
			wantDeclared: []string{"a.o", "gen"},
			wantAll:      []string{"a.o", "gen"},
		},
		{
			name:         "files_and_depfile",
			cmd:          Cmd{Outputs: []path.Path{"a.o"}, Depfile: "a.o.d"},
			wantDeclared: []string{"a.o"},
			wantAll:      []string{"a.o", "a.o.d"},
		},
		{
			name:         "files_dirs_and_depfile",
			cmd:          Cmd{Outputs: []path.Path{"a.o"}, OutputDirs: []path.Path{"gen"}, Depfile: "a.o.d"},
			wantDeclared: []string{"a.o", "gen"},
			wantAll:      []string{"a.o", "gen", "a.o.d"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if diff := cmp.Diff(tc.wantDeclared, path.Strings(tc.cmd.DeclaredOutputs())); diff != "" {
				t.Errorf("DeclaredOutputs (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantAll, path.Strings(tc.cmd.AllOutputs())); diff != "" {
				t.Errorf("AllOutputs (-want +got):\n%s", diff)
			}
		})
	}
}

// TestAllOutputsNoAlias verifies AllOutputs does not write the depfile into Outputs' backing array (which can have spare capacity from stepFileOutputs).
func TestAllOutputsNoAlias(t *testing.T) {
	outputs := make([]path.Path, 1, 4) // len 1, cap 4: spare capacity
	outputs[0] = "a.o"
	c := Cmd{Outputs: outputs, Depfile: "a.o.d"}
	_ = c.AllOutputs()
	// The depfile must not have leaked into Outputs' backing array.
	full := c.Outputs[:cap(c.Outputs)]
	for _, s := range full[len(c.Outputs):] {
		if s == "a.o.d" {
			t.Errorf("AllOutputs wrote depfile into Outputs' backing array: %v", full)
		}
	}
}

func TestOutermostPaths(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   []string
		want []string
	}{
		{"file_nested_in_dir_output", []string{"gen/foo.h", "gen"}, []string{"gen"}},
		{"nested_dir_outputs", []string{"gen", "gen/sub"}, []string{"gen"}},
		{"siblings_no_parent_output", []string{"gen/a.o", "gen/b.o"}, []string{"gen/a.o", "gen/b.o"}},
		{"exact_duplicate_depfile_also_output", []string{"foo.o", "foo.o.d", "foo.o.d"}, []string{"foo.o", "foo.o.d"}},
		{"unrelated", []string{"gen", "other.o"}, []string{"gen", "other.o"}},
		// Sorted order can interleave a sibling between a directory root and
		// its contents ('.' < '/'): "gen/foo.stamp" sorts between "gen/foo"
		// and "gen/foo/a.o". The sibling must stay; the nested file must go.
		{"interleaved_sibling", []string{"gen/foo", "gen/foo.stamp", "gen/foo/a.o"}, []string{"gen/foo", "gen/foo.stamp"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := OutermostPaths(path.Paths(tc.in))
			if diff := cmp.Diff(tc.want, path.Strings(got), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("OutermostPaths(%v) mismatch (-want +got):\n%s", tc.in, diff)
			}
		})
	}
}

// TestRecordOutputsFromLocal_JailNestedDirOutput covers a directory output with a file output nested inside it: the jail capture must rename only the outermost output (the directory).
// Renaming the nested file separately and then the directory would let the directory's RemoveAll of its pre-created destination clobber the just-moved nested file.
func TestRecordOutputsFromLocal_JailNestedDirOutput(t *testing.T) {
	ctx := t.Context()

	root := t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	jail := filepath.Join(root, "jail")
	// The action produced gen/ with a nested file under it.
	if err := os.MkdirAll(filepath.Join(jail, "gen"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jail, "gen", "foo.h"), []byte("H"), 0644); err != nil {
		t.Fatal(err)
	}
	// Mimic ensureActionOutputDirs pre-creating the dir output's destination.
	if err := os.MkdirAll(filepath.Join(root, "gen"), 0755); err != nil {
		t.Fatal(err)
	}

	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	if err := hashFS.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	c := &Cmd{
		WorkspaceRoot: root,
		PostProc: func(ctx context.Context, outputs []path.Path) error {
			for _, out := range outputs {
				outInJail := filepath.Join(jail, string(out))
				outAbs := filepath.Join(root, string(out))
				if fi, err := os.Lstat(outInJail); err == nil && fi.IsDir() {
					if err := os.RemoveAll(outAbs); err != nil {
						return err
					}
				}
				err := os.Rename(outInJail, outAbs)
				if err != nil {
					return err
				}
			}
			return nil
		},
		Outputs:    []path.Path{"gen/foo.h"},
		OutputDirs: []path.Path{"gen"},
		HashFS:     hashFS,
	}
	c.InitOutputs()

	if err := c.RecordOutputsFromLocal(ctx, time.Now()); err != nil {
		t.Fatalf("RecordOutputsFromLocal: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "gen", "foo.h")); err != nil {
		t.Errorf("nested output gen/foo.h lost during jail capture: %v (the directory output's RemoveAll clobbered it)", err)
	}
}

func TestRecordOutputsFromLocal_OutputDirWrongKindNormalized(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name      string
		outputDir path.Path
		symlink   bool
		wantErr   string
	}{
		{
			name:      "trailing_slash_file",
			outputDir: "gen/",
			wantErr:   "produced a non-directory",
		},
		{
			name:      "uncleaned_file",
			outputDir: "sub/../gen",
			wantErr:   "produced a non-directory",
		},
		{
			name:      "trailing_slash_symlink",
			outputDir: "gen/",
			symlink:   true,
			wantErr:   "produced a symlink",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			root, err := filepath.EvalSymlinks(root)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(root, "sub"), 0755); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(root, "gen")
			if tc.symlink {
				realDir := filepath.Join(root, "real")
				if err := os.MkdirAll(realDir, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(realDir, target); err != nil {
					t.Skipf("symlink unsupported: %v", err)
				}
			} else {
				if err := os.WriteFile(target, []byte("not a dir"), 0644); err != nil {
					t.Fatal(err)
				}
			}
			hashFS, err := hashfs.New(ctx, hashfs.Option{})
			if err != nil {
				t.Fatal(err)
			}
			defer hashFS.Close(ctx)
			if err := hashFS.WaitReady(ctx); err != nil {
				t.Fatal(err)
			}
			c := &Cmd{
				WorkspaceRoot: root,
				OutputDirs:    []path.Path{tc.outputDir},
				HashFS:        hashFS,
			}
			c.InitOutputs()
			err = c.RecordOutputsFromLocal(ctx, time.Now())
			if err == nil {
				t.Fatalf("RecordOutputsFromLocal() = nil; want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("RecordOutputsFromLocal() err = %v; want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestNormalizeEnvVars(t *testing.T) {
	for _, tc := range []struct {
		name          string
		substitutions map[string]string
		trimPrefixes  []string
		env           []string
		excludes      map[string]bool
		want          map[string]string
	}{
		{
			name: "replace_cwd_and_strip_prefix",
			substitutions: map[string]string{
				"/home/user/project": "CWD",
			},
			trimPrefixes: []string{"CWD/"},
			env: []string{
				"DIST_DIR=/home/user/project/out/dist",
				"OTHER_DIR=/other/path",
			},
			want: map[string]string{
				"DIST_DIR":  "out/dist",
				"OTHER_DIR": "/other/path",
			},
		},
		{
			name: "replace_cwd_without_trim_prefixes",
			substitutions: map[string]string{
				"/home/user/project": "CWD",
			},
			env: []string{
				"DIST_DIR=/home/user/project/out/dist",
			},
			want: map[string]string{
				"DIST_DIR": "CWD/out/dist",
			},
		},
		{
			name: "relative_path",
			substitutions: map[string]string{
				"/home/user/project": "CWD",
			},
			trimPrefixes: []string{"CWD/"},
			env: []string{
				"DIST_DIR=out/dist",
			},
			want: map[string]string{
				"DIST_DIR": "out/dist",
			},
		},
		{
			name: "excludes",
			substitutions: map[string]string{
				"/home/user/project": "CWD",
			},
			trimPrefixes: []string{"CWD/"},
			env: []string{
				"HOME=/home/user",
				"USER=user",
			},
			excludes: map[string]bool{
				"HOME": true,
				"USER": true,
			},
			want: map[string]string{},
		},
		{
			name: "path_list",
			substitutions: map[string]string{
				"/home/user/project": "CWD",
			},
			trimPrefixes: []string{"CWD/"},
			env: []string{
				"PATH=/home/user/project/bin" + string(os.PathListSeparator) + "/usr/bin" + string(os.PathListSeparator) + "/home/user/project/out/.path" + string(os.PathListSeparator) + "rel/path",
			},
			want: map[string]string{
				"PATH": "CWD/bin" + string(os.PathListSeparator) + "/usr/bin" + string(os.PathListSeparator) + "CWD/out/.path" + string(os.PathListSeparator) + "rel/path",
			},
		},
		{
			name: "cwd_prefix_without_slash",
			substitutions: map[string]string{
				"/home/user/project": "CWD",
			},
			trimPrefixes: []string{"CWD/"},
			env: []string{
				"SOME_VAR=/home/user/project_suffix",
			},
			want: map[string]string{
				"SOME_VAR": "CWD_suffix",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := NormalizeEnvVars(tc.env, tc.substitutions, tc.trimPrefixes, func(key string) bool {
				return !tc.excludes[key]
			})
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("NormalizeEnvVars() diff -want +got:\n%s", diff)
			}
		})
	}
}

func TestEnvVars(t *testing.T) {
	c := &Cmd{
		WorkspaceRoot:    "/home/user/project",
		Env:              []string{"Z=last", "A=1", "MALFORMED", "A=2", "M=mid=val", "HOME=/home/user", "DIST_DIR=/home/user/project/out/dist"},
		EnvCacheKeyOmits: map[string]bool{"HOME": true},
		EnvCacheKeySubstitutions: map[string]string{
			"/home/user/project": "CWD",
		},
		EnvCacheKeyTrimPrefixes: []string{"CWD/"},
	}
	got := c.EnvVars()
	want := []*rpb.Command_EnvironmentVariable{
		{Name: "A", Value: "2"},
		{Name: "DIST_DIR", Value: "out/dist"},
		{Name: "M", Value: "mid=val"},
		{Name: "Z", Value: "last"},
	}
	if diff := cmp.Diff(want, got, cmpopts.IgnoreUnexported(rpb.Command_EnvironmentVariable{})); diff != "" {
		t.Errorf("EnvVars() diff -want +got:\n%s", diff)
	}
}

func TestCommandDigest_DotWorkDir(t *testing.T) {
	ctx := t.Context()
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)

	// WorkDir "." is what a build rooted at the workspace root produces.
	// Two phase caching disables CanonicalizeDir, and CommandDigest must
	// still emit working_directory "" so the digest matches non-2PC builds.
	cmdDotCanon := &Cmd{
		Args:            []string{"cc", "-c", "foo.c"},
		WorkDir:         ".",
		CanonicalizeDir: true,
		HashFS:          hashFS,
	}
	cmdDotNoCanon := &Cmd{
		Args:            []string{"cc", "-c", "foo.c"},
		WorkDir:         ".",
		CanonicalizeDir: false,
		HashFS:          hashFS,
	}
	cmdEmptyNoCanon := &Cmd{
		Args:            []string{"cc", "-c", "foo.c"},
		WorkDir:         "",
		CanonicalizeDir: false,
		HashFS:          hashFS,
	}

	ds := blob.NewStore()
	d1, err := cmdDotCanon.CommandDigest(ctx, ds)
	if err != nil {
		t.Fatal(err)
	}
	d2, err := cmdDotNoCanon.CommandDigest(ctx, ds)
	if err != nil {
		t.Fatal(err)
	}
	d3, err := cmdEmptyNoCanon.CommandDigest(ctx, ds)
	if err != nil {
		t.Fatal(err)
	}

	if d1 != d2 {
		t.Errorf("CommandDigest mismatch for dot WorkDir: CanonicalizeDir=true got %s, CanonicalizeDir=false got %s", d1, d2)
	}
	if d1 != d3 {
		t.Errorf("CommandDigest mismatch: WorkDir=\".\" got %s, WorkDir=\"\" got %s", d1, d3)
	}

	for _, tc := range []struct {
		name   string
		digest digest.Digest
	}{
		{"dot-canon", d1},
		{"dot-nocanon", d2},
		{"empty-nocanon", d3},
	} {
		data, ok := ds.Get(tc.digest)
		if !ok {
			t.Fatalf("%s: digest not found in blob store: %s", tc.name, tc.digest)
		}
		b, err := blob.DataToBytes(ctx, data)
		if err != nil {
			t.Fatalf("%s: failed to read blob: %v", tc.name, err)
		}
		cmd := &rpb.Command{}
		if err := proto.Unmarshal(b, cmd); err != nil {
			t.Fatalf("%s: failed to unmarshal command: %v", tc.name, err)
		}
		if cmd.WorkingDirectory != "" {
			t.Errorf("%s: WorkingDirectory = %q; want %q", tc.name, cmd.WorkingDirectory, "")
		}
	}
}

func TestCommandDigest_NonRootWorkDir(t *testing.T) {
	ctx := t.Context()
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)

	cmdCanon := &Cmd{
		Args:            []string{"cc", "-c", "foo.c"},
		WorkDir:         "out/Default",
		CanonicalizeDir: true,
		HashFS:          hashFS,
	}
	cmdNoCanon := &Cmd{
		Args:            []string{"cc", "-c", "foo.c"},
		WorkDir:         "out/Default",
		CanonicalizeDir: false,
		HashFS:          hashFS,
	}

	ds := blob.NewStore()
	dCanon, err := cmdCanon.CommandDigest(ctx, ds)
	if err != nil {
		t.Fatal(err)
	}
	dNoCanon, err := cmdNoCanon.CommandDigest(ctx, ds)
	if err != nil {
		t.Fatal(err)
	}
	if dCanon == dNoCanon {
		t.Errorf("expected different digests for out/Default with CanonicalizeDir true vs false")
	}

	dataCanon, ok := ds.Get(dCanon)
	if !ok {
		t.Fatalf("dCanon not found in blob store")
	}
	bCanon, err := blob.DataToBytes(ctx, dataCanon)
	if err != nil {
		t.Fatal(err)
	}
	cCanon := &rpb.Command{}
	if err := proto.Unmarshal(bCanon, cCanon); err != nil {
		t.Fatal(err)
	}
	if cCanon.WorkingDirectory != "out/x" {
		t.Errorf("CanonicalizeDir=true WorkingDirectory = %q; want %q", cCanon.WorkingDirectory, "out/x")
	}

	dataNoCanon, ok := ds.Get(dNoCanon)
	if !ok {
		t.Fatalf("dNoCanon not found in blob store")
	}
	bNoCanon, err := blob.DataToBytes(ctx, dataNoCanon)
	if err != nil {
		t.Fatal(err)
	}
	cNoCanon := &rpb.Command{}
	if err := proto.Unmarshal(bNoCanon, cNoCanon); err != nil {
		t.Fatal(err)
	}
	if cNoCanon.WorkingDirectory != "out/Default" {
		t.Errorf("CanonicalizeDir=false WorkingDirectory = %q; want %q", cNoCanon.WorkingDirectory, "out/Default")
	}
}

func TestCommandDigest_RemoteChrootDotWorkDir(t *testing.T) {
	ctx := t.Context()
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)

	cmdChrootDot := &Cmd{
		Args:            []string{"cc", "-c", "foo.c"},
		WorkspaceRoot:   "/workspace",
		WorkDir:         ".",
		CanonicalizeDir: false,
		HashFS:          hashFS,
		Platform:        map[string]string{"dockerChrootPath": "."},
	}
	cmdChrootEmpty := &Cmd{
		Args:            []string{"cc", "-c", "foo.c"},
		WorkspaceRoot:   "/workspace",
		WorkDir:         "",
		CanonicalizeDir: true,
		HashFS:          hashFS,
		Platform:        map[string]string{"dockerChrootPath": "."},
	}

	ds := blob.NewStore()
	dDot, err := cmdChrootDot.CommandDigest(ctx, ds)
	if err != nil {
		t.Fatal(err)
	}
	dEmpty, err := cmdChrootEmpty.CommandDigest(ctx, ds)
	if err != nil {
		t.Fatal(err)
	}
	if dDot != dEmpty {
		t.Errorf("chroot digest mismatch: %s != %s", dDot, dEmpty)
	}

	dataDot, ok := ds.Get(dDot)
	if !ok {
		t.Fatalf("dDot not found in blob store")
	}
	b, err := blob.DataToBytes(ctx, dataDot)
	if err != nil {
		t.Fatal(err)
	}
	cmd := &rpb.Command{}
	if err := proto.Unmarshal(b, cmd); err != nil {
		t.Fatal(err)
	}
	if cmd.WorkingDirectory != "workspace" {
		t.Errorf("chroot WorkingDirectory = %q; want %q", cmd.WorkingDirectory, "workspace")
	}
}

func TestCmdWorkingDirectory(t *testing.T) {
	for _, tc := range []struct {
		name            string
		workDir         path.Path
		canonicalizeDir bool
		workspaceRoot   string
		platform        map[string]string
		want            string
	}{
		{
			name:            "dot_canon_true",
			workDir:         ".",
			canonicalizeDir: true,
			want:            "",
		},
		{
			name:            "dot_canon_false",
			workDir:         ".",
			canonicalizeDir: false,
			want:            "",
		},
		{
			name:            "empty",
			workDir:         "",
			canonicalizeDir: false,
			want:            "",
		},
		{
			name:            "empty_canon_true",
			workDir:         "",
			canonicalizeDir: true,
			want:            "",
		},
		{
			name:            "out_default_canon_true",
			workDir:         "out/Default",
			canonicalizeDir: true,
			want:            "out/x",
		},
		{
			name:            "out_default_canon_false",
			workDir:         "out/Default",
			canonicalizeDir: false,
			want:            "out/Default",
		},
		{
			name:          "remote_chroot",
			workDir:       ".",
			workspaceRoot: "/workspace",
			platform:      map[string]string{"dockerChrootPath": "."},
			want:          "workspace",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := &Cmd{
				WorkDir:         tc.workDir,
				CanonicalizeDir: tc.canonicalizeDir,
				WorkspaceRoot:   tc.workspaceRoot,
				Platform:        tc.platform,
			}
			got := cmd.WorkingDirectory()
			if got != tc.want {
				t.Errorf("cmd.WorkingDirectory() = %q, want %q", got, tc.want)
			}
		})
	}
}

type countingDataSource struct {
	inner   hashfs.DataSource
	fetches int
}

func (s *countingDataSource) Source(ctx context.Context, d digest.Digest, name string) blob.Source {
	s.fetches++
	return s.inner.Source(ctx, d, name)
}

func putTree(t *testing.T, ds *blob.Store, tree *rpb.Tree) digest.Digest {
	t.Helper()
	b, err := proto.Marshal(tree)
	if err != nil {
		t.Fatal(err)
	}
	td := blob.FromBytes(digest.SHA256, "tree", b)
	ds.Set(td)
	return td.Digest()
}

type recordOutputsFixture struct {
	ds       *blob.Store
	fileData blob.Data
	fd       *rpb.Digest
	cmd      *Cmd
	root     string
	hfs      *hashfs.HashFS
	cds      *countingDataSource
}

func newRecordOutputsFixture(t *testing.T, workDir path.Path) recordOutputsFixture {
	t.Helper()
	ctx := t.Context()
	ds := blob.NewStore()
	fileData := blob.FromBytes(digest.SHA256, "file", []byte("ok"))
	ds.Set(fileData)
	hfs, root := newHashFS(t)
	// Seed a pre-existing output entry so rejection tests can verify
	// HashFS.ForgetOutputs is never invoked.
	if err := hfs.Update(ctx, root, []hashfs.UpdateEntry{{
		Name:    "out/Default/foo.o",
		Entry:   &merkletree.Entry{Name: "out/Default/foo.o", Data: fileData},
		Mode:    0o644,
		CmdHash: []byte("prev"),
	}}); err != nil {
		t.Fatalf("seed HashFS out/Default/foo.o: %v", err)
	}
	c := &Cmd{
		WorkspaceRoot:           root,
		WorkDir:                 workDir,
		Outputs:                 []path.Path{"out/Default/foo.o"},
		OutputDirs:              []path.Path{"out/Default/gendir"},
		Depfile:                 "out/Default/foo.o.d",
		AuxiliaryLogOutputFiles: []path.Path{"out/Default/debug.log"},
		AuxiliaryLogOutputDirs:  []path.Path{"out/Default/aux_dir"},
		CmdHash:                 []byte("cmd"),
		HashFS:                  hfs,
	}
	c.InitOutputs()
	c.SetActionDigest(digest.SHA256.FromBytes([]byte("action")))
	return recordOutputsFixture{
		ds:       ds,
		fileData: fileData,
		fd:       fileData.Digest().Proto(),
		cmd:      c,
		root:     root,
		hfs:      hfs,
		cds:      &countingDataSource{inner: storeDataSource{s: ds}},
	}
}

func TestRecordOutputs_RequestedAndAuxiliary(t *testing.T) {
	ctx := t.Context()
	f := newRecordOutputsFixture(t, "out/Default")
	goodTree := putTree(t, f.ds, &rpb.Tree{
		Root: &rpb.Directory{
			Files: []*rpb.FileNode{{Name: "a.txt", Digest: f.fd}},
		},
	})
	badAuxTree := putTree(t, f.ds, &rpb.Tree{
		Root: &rpb.Directory{
			Files: []*rpb.FileNode{{Name: "../evil", Digest: f.fd}},
		},
	})
	// Simulate fixForSplitDwarf / Starlark handler adding outputs after InitOutputs.
	f.cmd.Outputs = append(f.cmd.Outputs, "out/Default/foo.dwo", "out/above.o", "out/Default/./gen.h")
	f.cmd.SetActionResult(&rpb.ActionResult{
		OutputFiles: []*rpb.OutputFile{
			{Path: "foo.o", Digest: f.fd},
			{Path: "foo.o.d", Digest: f.fd},
			{Path: "foo.dwo", Digest: f.fd},
			{Path: "../above.o", Digest: f.fd},
			{Path: "gen.h", Digest: f.fd},
			{Path: "debug.log", Digest: f.fd},
		},
		OutputDirectories: []*rpb.OutputDirectory{
			{Path: "gendir", TreeDigest: goodTree.Proto()},
			// Intentionally invalid tree to verify aux_dir is not expanded.
			{Path: "aux_dir", TreeDigest: badAuxTree.Proto()},
		},
	}, false)
	if err := f.cmd.RecordOutputs(ctx, f.cds, time.Now().Truncate(time.Second)); err != nil {
		t.Fatalf("RecordOutputs: %v", err)
	}
	for _, want := range []struct {
		p           path.Path
		wantCmdHash bool
	}{
		{"out/Default/foo.o", true},
		{"out/Default/gendir", true},
		{"out/Default/gendir/a.txt", true},
		{"out/Default/foo.o.d", false},
		{"out/Default/foo.dwo", false},
		{"out/above.o", false},
		{"out/Default/gen.h", false},
	} {
		fi, err := f.hfs.Stat(ctx, f.root, want.p)
		if err != nil {
			t.Errorf("Stat(%q) = %v; want nil", want.p, err)
			continue
		}
		if got := len(fi.CmdHash()) > 0; got != want.wantCmdHash {
			t.Errorf("Stat(%q) hasCmdHash=%t; want %t", want.p, got, want.wantCmdHash)
		}
	}
	for _, aux := range []path.Path{"out/Default/debug.log", "out/Default/aux_dir"} {
		if _, err := f.hfs.Stat(ctx, f.root, aux); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Stat(%q) = %v; want ErrNotExist (auxiliary output must stay excluded)", aux, err)
		}
	}
}

func TestRecordOutputs_ExactMatchOutputDirForFileOutput(t *testing.T) {
	ctx := t.Context()
	now := time.Now().Truncate(time.Second)
	f := newRecordOutputsFixture(t, "out/Default")
	emptyTree := putTree(t, f.ds, &rpb.Tree{Root: &rpb.Directory{}})
	subDir := &rpb.Directory{
		Files: []*rpb.FileNode{{Name: "b.txt", Digest: f.fd}},
	}
	subDirData, err := blob.FromProtoMessage(digest.SHA256, subDir)
	if err != nil {
		t.Fatalf("FromProtoMessage(subDir): %v", err)
	}
	goodTree := putTree(t, f.ds, &rpb.Tree{
		Root: &rpb.Directory{
			Files:       []*rpb.FileNode{{Name: "a.txt", Digest: f.fd}},
			Symlinks:    []*rpb.SymlinkNode{{Name: "link", Target: "a.txt"}},
			Directories: []*rpb.DirectoryNode{{Name: "sub", Digest: subDirData.Digest().Proto()}},
		},
		Children: []*rpb.Directory{subDir},
	})
	f.cmd.Outputs = append(f.cmd.Outputs, "out/Default/empty_dir", "out/Default/appex")
	f.cmd.InitOutputs()
	// Also test an exact-match OutputDirectory added after InitOutputs (not in
	// c.outfiles): the directory node keeps CmdHash so HashFS.Stat treats it as
	// present without bytes, while its file descendants stay without CmdHash.
	f.cmd.Outputs = append(f.cmd.Outputs, "out/Default/extra_appex")
	f.cmd.SetActionResult(&rpb.ActionResult{
		OutputFiles: []*rpb.OutputFile{{Path: "foo.o", Digest: f.fd}},
		OutputDirectories: []*rpb.OutputDirectory{
			{Path: "empty_dir", TreeDigest: emptyTree.Proto()},
			{Path: "appex", TreeDigest: goodTree.Proto()},
			{Path: "extra_appex", TreeDigest: goodTree.Proto()},
		},
	}, false)
	if err := f.cmd.RecordOutputs(ctx, f.cds, now); err != nil {
		t.Fatalf("RecordOutputs #1: %v", err)
	}
	if err := f.cmd.RecordOutputs(ctx, f.cds, now); err != nil {
		t.Fatalf("RecordOutputs #2 (already expanded): %v", err)
	}
	for _, want := range []struct {
		p           path.Path
		wantCmdHash string
	}{
		{"out/Default/empty_dir", "cmd"},
		{"out/Default/appex", "cmd"},
		{"out/Default/appex/a.txt", "cmd"},
		{"out/Default/appex/link", "cmd"},
		{"out/Default/appex/sub", "cmd"},
		{"out/Default/appex/sub/b.txt", "cmd"},
		{"out/Default/extra_appex", "cmd"},
		{"out/Default/extra_appex/a.txt", ""},
	} {
		fi, err := f.hfs.Stat(ctx, f.root, want.p)
		if err != nil {
			t.Errorf("Stat(%q) = %v; want nil", want.p, err)
			continue
		}
		if got := string(fi.CmdHash()); got != want.wantCmdHash {
			t.Errorf("Stat(%q) CmdHash = %q; want %q", want.p, got, want.wantCmdHash)
		}
	}
}

func TestRecordOutputs_OverlappingNonSlashBundleOutputs(t *testing.T) {
	ctx := t.Context()
	now := time.Now().Truncate(time.Second)
	f := newRecordOutputsFixture(t, "out/Default")
	subDir := &rpb.Directory{
		Files:    []*rpb.FileNode{{Name: "b.txt", Digest: f.fd}},
		Symlinks: []*rpb.SymlinkNode{{Name: "link", Target: "b.txt"}},
	}
	subDirData, err := blob.FromProtoMessage(digest.SHA256, subDir)
	if err != nil {
		t.Fatalf("FromProtoMessage(subDir): %v", err)
	}
	subTree := putTree(t, f.ds, &rpb.Tree{Root: subDir})
	bundleTree := putTree(t, f.ds, &rpb.Tree{
		Root: &rpb.Directory{
			Files:       []*rpb.FileNode{{Name: "Info.plist", Digest: f.fd}},
			Symlinks:    []*rpb.SymlinkNode{{Name: "Resources", Target: "Versions/Current/Resources"}},
			Directories: []*rpb.DirectoryNode{{Name: "sub", Digest: subDirData.Digest().Proto()}},
		},
		Children: []*rpb.Directory{subDir},
	})
	f.cmd.Outputs = append(f.cmd.Outputs,
		"out/Default/App.framework",
		"out/Default/App.framework/sub",
		"out/Default/App.framework/Info.plist",
		"out/Default/App.framework/Resources",
	)
	f.cmd.InitOutputs()
	f.cmd.SetActionResult(&rpb.ActionResult{
		OutputFiles:    []*rpb.OutputFile{{Path: "App.framework/Info.plist", Digest: f.fd}},
		OutputSymlinks: []*rpb.OutputSymlink{{Path: "App.framework/Resources", Target: "Versions/Current/Resources"}},
		OutputDirectories: []*rpb.OutputDirectory{
			{Path: "App.framework", TreeDigest: bundleTree.Proto()},
			{Path: "App.framework/sub", TreeDigest: subTree.Proto()},
		},
	}, false)
	if err := f.cmd.RecordOutputs(ctx, f.cds, now); err != nil {
		t.Fatalf("RecordOutputs #1: %v", err)
	}
	if err := f.cmd.RecordOutputs(ctx, f.cds, now); err != nil {
		t.Fatalf("RecordOutputs #2 (already expanded): %v", err)
	}
	for _, want := range []struct {
		p      path.Path
		target string
	}{
		{"out/Default/App.framework/Resources", "Versions/Current/Resources"},
		{"out/Default/App.framework/sub/link", "b.txt"},
	} {
		fi, err := f.hfs.Stat(ctx, f.root, want.p)
		if err != nil {
			t.Errorf("Stat(%q) = %v; want nil", want.p, err)
			continue
		}
		if got := fi.Target(); got != want.target {
			t.Errorf("Stat(%q) Target = %q; want %q", want.p, got, want.target)
		}
	}
}

func TestRecordOutputs_DualPopulatedSymlinks(t *testing.T) {
	ctx := t.Context()
	f := newRecordOutputsFixture(t, "out/Default")
	f.cmd.SetActionResult(&rpb.ActionResult{
		OutputSymlinks: []*rpb.OutputSymlink{{Path: "foo.o", Target: "bar.o"}},
		OutputFileSymlinks: []*rpb.OutputSymlink{ //nolint:staticcheck // testing v2.0 compatibility
			{Path: "foo.o", Target: "bar.o"},
		},
	}, false)
	if err := f.cmd.RecordOutputs(ctx, f.cds, time.Now().Truncate(time.Second)); err != nil {
		t.Fatalf("RecordOutputs (dual-populated symlinks): %v", err)
	}
}

func TestRecordOutputs_DeprecatedSymlinks(t *testing.T) {
	ctx := t.Context()
	f := newRecordOutputsFixture(t, "out/Default")
	// Use a non-OutputDir declared output: declared OutputDirs must be real
	// directories (symlinks are rejected with ErrOutputKindMismatch).
	f.cmd.Outputs = append(f.cmd.Outputs, "out/Default/bundle")
	f.cmd.InitOutputs()
	f.cmd.SetActionResult(&rpb.ActionResult{
		OutputFileSymlinks: []*rpb.OutputSymlink{ //nolint:staticcheck // testing v2.0 compatibility
			{Path: "foo.o", Target: "bar.o"},
		},
		OutputDirectorySymlinks: []*rpb.OutputSymlink{ //nolint:staticcheck // testing v2.0 compatibility
			{Path: "bundle", Target: "other"},
		},
	}, false)
	if err := f.cmd.RecordOutputs(ctx, f.cds, time.Now().Truncate(time.Second)); err != nil {
		t.Fatalf("RecordOutputs (deprecated symlinks): %v", err)
	}
}

func TestRecordOutputs_RejectsDeclaredEscapingOutput(t *testing.T) {
	for _, tc := range []struct {
		name     string
		workDir  path.Path
		declared path.Path
		raw      string
	}{
		{name: "parent_escape", workDir: "out/Default", declared: "../outside", raw: "../../../outside"},
		{name: "workdir_dot", workDir: ".", declared: ".", raw: "."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newRecordOutputsFixture(t, tc.workDir)
			f.cmd.Outputs = append(f.cmd.Outputs, tc.declared)
			res := &rpb.ActionResult{OutputFiles: []*rpb.OutputFile{{Path: tc.raw, Digest: f.fd}}}
			f.cmd.SetActionResult(res, false)
			if err := f.cmd.RecordOutputs(ctx, f.cds, time.Now().Truncate(time.Second)); err == nil {
				t.Errorf("RecordOutputs(%v) = nil; want error (workDir=%q, declared=%q)", res, tc.workDir, tc.declared)
			}
			if f.cds.fetches != 0 {
				t.Errorf("DataSource.Source called %d times for %q (workDir=%q); want 0", f.cds.fetches, tc.raw, tc.workDir)
			}
			if f.cmd.dirOutputsExpanded {
				t.Errorf("dirOutputsExpanded = true after RecordOutputs(%v); want false", res)
			}
			if fi, err := f.hfs.Stat(ctx, f.root, "out/Default/foo.o"); err != nil {
				t.Errorf("Stat(out/Default/foo.o) = %v; want pre-existing entry preserved", err)
			} else if got := string(fi.CmdHash()); got != "prev" {
				t.Errorf("out/Default/foo.o CmdHash = %q; want %q", got, "prev")
			}
		})
	}
}

func TestRecordOutputs_RejectsInvalidOutputs(t *testing.T) {
	ds := blob.NewStore()
	fd := blob.FromBytes(digest.SHA256, "file", []byte("ok")).Digest().Proto()
	otherFD := blob.FromBytes(digest.SHA256, "other", []byte("diff")).Digest().Proto()
	emptyTree := putTree(t, ds, &rpb.Tree{Root: &rpb.Directory{}}).Proto()
	goodTree := putTree(t, ds, &rpb.Tree{
		Root: &rpb.Directory{
			Files: []*rpb.FileNode{{Name: "a.txt", Digest: fd}},
		},
	}).Proto()

	for _, tc := range []struct {
		name    string
		res     *rpb.ActionResult
		wantErr error
	}{
		{
			name: "unrequested_file",
			res:  &rpb.ActionResult{OutputFiles: []*rpb.OutputFile{{Path: "extra.o", Digest: fd}}},
		},
		{
			name: "unrequested_file_nil_digest",
			res:  &rpb.ActionResult{OutputFiles: []*rpb.OutputFile{{Path: "extra.o"}}},
		},
		{
			name: "unrequested_symlink",
			res:  &rpb.ActionResult{OutputSymlinks: []*rpb.OutputSymlink{{Path: "evil", Target: "/etc/passwd"}}},
		},
		{
			name: "unrequested_symlink_empty_target",
			res:  &rpb.ActionResult{OutputSymlinks: []*rpb.OutputSymlink{{Path: "evil"}}},
		},
		{
			name: "unrequested_deprecated_file_symlink",
			res: &rpb.ActionResult{
				OutputSymlinks: []*rpb.OutputSymlink{{Path: "foo.o", Target: "bar.o"}},
				OutputFileSymlinks: []*rpb.OutputSymlink{ //nolint:staticcheck // testing v2.0 validation
					{Path: "evil", Target: "/etc/passwd"},
				},
			},
		},
		{
			name: "unrequested_deprecated_dir_symlink",
			res: &rpb.ActionResult{
				OutputDirectorySymlinks: []*rpb.OutputSymlink{ //nolint:staticcheck // testing v2.0 validation
					{Path: "evil_dir", Target: "/etc"},
				},
			},
		},
		{
			name: "unrequested_dir_not_fetched",
			res: &rpb.ActionResult{
				OutputDirectories: []*rpb.OutputDirectory{{Path: "evil_dir", TreeDigest: goodTree}},
			},
		},
		{
			name: "valid_dir_not_fetched_when_file_unrequested",
			res: &rpb.ActionResult{
				OutputFiles:       []*rpb.OutputFile{{Path: "extra.o", Digest: fd}},
				OutputDirectories: []*rpb.OutputDirectory{{Path: "gendir", TreeDigest: goodTree}},
			},
		},
		{
			name: "workspace_root_dot_escape",
			res:  &rpb.ActionResult{OutputFiles: []*rpb.OutputFile{{Path: "../..", Digest: fd}}},
		},
		{
			name: "parent_escape",
			res:  &rpb.ActionResult{OutputFiles: []*rpb.OutputFile{{Path: "../../../outside", Digest: fd}}},
		},
		{
			name: "leading_slash_matching_output_name",
			res:  &rpb.ActionResult{OutputFiles: []*rpb.OutputFile{{Path: "/foo.o", Digest: fd}}},
		},
		{
			name: "absolute_path",
			res:  &rpb.ActionResult{OutputFiles: []*rpb.OutputFile{{Path: "/etc/passwd", Digest: fd}}},
		},
		{
			name: "windows_drive_abs",
			res:  &rpb.ActionResult{OutputFiles: []*rpb.OutputFile{{Path: "C:/foo.o", Digest: fd}}},
		},
		{
			name: "backslash_path",
			res:  &rpb.ActionResult{OutputFiles: []*rpb.OutputFile{{Path: `gendir\a.txt`, Digest: fd}}},
		},
		{
			name: "unclean_dot_slash",
			res:  &rpb.ActionResult{OutputFiles: []*rpb.OutputFile{{Path: "./foo.o", Digest: fd}}},
		},
		{
			name: "unclean_inner_dotdot",
			res:  &rpb.ActionResult{OutputFiles: []*rpb.OutputFile{{Path: "a/../foo.o", Digest: fd}}},
		},
		{
			name: "empty_path",
			res:  &rpb.ActionResult{OutputFiles: []*rpb.OutputFile{{Path: "", Digest: fd}}},
		},
		{
			name: "file_nested_under_file_output",
			res:  &rpb.ActionResult{OutputFiles: []*rpb.OutputFile{{Path: "foo.o/passwd", Digest: fd}}},
		},
		{
			name: "symlink_and_nested_file_under_file_output",
			res: &rpb.ActionResult{
				OutputSymlinks: []*rpb.OutputSymlink{{Path: "foo.o", Target: "/etc"}},
				OutputFiles:    []*rpb.OutputFile{{Path: "foo.o/passwd", Digest: fd}},
			},
		},
		{
			name: "symlink_and_dir_conflict_on_file_output",
			res: &rpb.ActionResult{
				OutputSymlinks:    []*rpb.OutputSymlink{{Path: "foo.o", Target: "/etc"}},
				OutputDirectories: []*rpb.OutputDirectory{{Path: "foo.o", TreeDigest: emptyTree}},
			},
		},
		{
			name: "symlink_and_nested_file_under_dir_output",
			res: &rpb.ActionResult{
				OutputSymlinks: []*rpb.OutputSymlink{{Path: "gendir", Target: "/etc"}},
				OutputFiles:    []*rpb.OutputFile{{Path: "gendir/passwd", Digest: fd}},
			},
		},
		{
			name: "file_at_dir_output_root",
			res:  &rpb.ActionResult{OutputFiles: []*rpb.OutputFile{{Path: "gendir", Digest: fd}}},
		},
		{
			name: "dir_at_depfile",
			res:  &rpb.ActionResult{OutputDirectories: []*rpb.OutputDirectory{{Path: "foo.o.d", TreeDigest: emptyTree}}},
		},
		{
			name: "file_under_aux_dir",
			res:  &rpb.ActionResult{OutputFiles: []*rpb.OutputFile{{Path: "aux_dir/a.txt", Digest: fd}}},
		},
		{
			name:    "duplicate_output_symlink_same_target",
			wantErr: ErrOutputKindMismatch,
			res: &rpb.ActionResult{
				OutputSymlinks: []*rpb.OutputSymlink{
					{Path: "foo.o", Target: "bar.o"},
					{Path: "foo.o", Target: "bar.o"},
				},
			},
		},
		{
			name: "duplicate_output_dir_same_digest",
			res: &rpb.ActionResult{
				OutputDirectories: []*rpb.OutputDirectory{
					{Path: "gendir", TreeDigest: emptyTree},
					{Path: "gendir", TreeDigest: emptyTree},
				},
			},
		},
		{
			name: "duplicate_output_dir_diff_digest",
			res: &rpb.ActionResult{
				OutputDirectories: []*rpb.OutputDirectory{
					{Path: "gendir", TreeDigest: emptyTree},
					{Path: "gendir", TreeDigest: goodTree},
				},
			},
		},
		{
			name: "conflicting_duplicate_output_file_digest",
			res: &rpb.ActionResult{
				OutputFiles: []*rpb.OutputFile{
					{Path: "foo.o", Digest: fd},
					{Path: "foo.o", Digest: otherFD},
				},
			},
		},
		{
			name: "conflicting_duplicate_output_file_executable",
			res: &rpb.ActionResult{
				OutputFiles: []*rpb.OutputFile{
					{Path: "foo.o", Digest: fd, IsExecutable: false},
					{Path: "foo.o", Digest: fd, IsExecutable: true},
				},
			},
		},
		{
			name: "file_nested_under_file_in_dir_output",
			res: &rpb.ActionResult{
				OutputFiles: []*rpb.OutputFile{
					{Path: "gendir/f", Digest: fd},
					{Path: "gendir/f/child", Digest: fd},
				},
			},
		},
		{
			name: "symlink_nested_under_file_in_dir_output",
			res: &rpb.ActionResult{
				OutputFiles:    []*rpb.OutputFile{{Path: "gendir/f", Digest: fd}},
				OutputSymlinks: []*rpb.OutputSymlink{{Path: "gendir/f/link", Target: "x"}},
			},
		},
		{
			name: "dir_nested_under_file_in_dir_output",
			res: &rpb.ActionResult{
				OutputFiles:       []*rpb.OutputFile{{Path: "gendir/f", Digest: fd}},
				OutputDirectories: []*rpb.OutputDirectory{{Path: "gendir/f/sub", TreeDigest: emptyTree}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newRecordOutputsFixture(t, "out/Default")
			f.cmd.SetActionResult(tc.res, false)
			if err := f.cmd.RecordOutputs(ctx, f.cds, time.Now().Truncate(time.Second)); err == nil {
				t.Errorf("RecordOutputs(%v) = nil; want error", tc.res)
			} else if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Errorf("RecordOutputs(%v) = %v; want %v", tc.res, err, tc.wantErr)
			}
			if f.cds.fetches != 0 {
				t.Errorf("DataSource.Source called %d times for %v; want 0 before validation passes", f.cds.fetches, tc.res)
			}
			if f.cmd.dirOutputsExpanded {
				t.Errorf("dirOutputsExpanded = true after RecordOutputs(%v); want false", tc.res)
			}
			if fi, err := f.hfs.Stat(ctx, f.root, "out/Default/foo.o"); err != nil {
				t.Errorf("Stat(out/Default/foo.o) = %v; want pre-existing entry preserved", err)
			} else if got := string(fi.CmdHash()); got != "prev" {
				t.Errorf("out/Default/foo.o CmdHash = %q; want %q", got, "prev")
			}
		})
	}
}

func TestRecordOutputs_RejectsInvalidExpandedTree(t *testing.T) {
	otherFD := blob.FromBytes(digest.SHA256, "other", []byte("diff")).Digest().Proto()
	for _, tc := range []struct {
		name    string
		tree    func(fd *rpb.Digest, subDigest *rpb.Digest, subDir *rpb.Directory) *rpb.Tree
		files   []*rpb.OutputFile
		syms    []*rpb.OutputSymlink
		wantErr error
	}{
		{
			name: "invalid_node_name",
			tree: func(fd, _ *rpb.Digest, _ *rpb.Directory) *rpb.Tree {
				return &rpb.Tree{
					Root: &rpb.Directory{
						Files: []*rpb.FileNode{{Name: "../evil", Digest: fd}},
					},
				}
			},
		},
		{
			name: "duplicate_symlink_and_dir",
			tree: func(_, subDigest *rpb.Digest, subDir *rpb.Directory) *rpb.Tree {
				return &rpb.Tree{
					Root: &rpb.Directory{
						Symlinks:    []*rpb.SymlinkNode{{Name: "sub", Target: "/etc"}},
						Directories: []*rpb.DirectoryNode{{Name: "sub", Digest: subDigest}},
					},
					Children: []*rpb.Directory{subDir},
				}
			},
		},
		{
			name: "collides_with_symlink",
			tree: func(_, subDigest *rpb.Digest, subDir *rpb.Directory) *rpb.Tree {
				return &rpb.Tree{
					Root: &rpb.Directory{
						Directories: []*rpb.DirectoryNode{{Name: "sub", Digest: subDigest}},
					},
					Children: []*rpb.Directory{subDir},
				}
			},
			syms: []*rpb.OutputSymlink{{Path: "gendir/sub", Target: "/etc"}},
		},
		{
			name: "conflicting_file_with_expanded_tree",
			tree: func(fd, _ *rpb.Digest, _ *rpb.Directory) *rpb.Tree {
				return &rpb.Tree{
					Root: &rpb.Directory{
						Files: []*rpb.FileNode{{Name: "a", Digest: fd}},
					},
				}
			},
			files: []*rpb.OutputFile{{Path: "gendir/a", Digest: otherFD}},
		},
		{
			name: "conflicting_symlink_with_expanded_tree",
			tree: func(_, _ *rpb.Digest, _ *rpb.Directory) *rpb.Tree {
				return &rpb.Tree{
					Root: &rpb.Directory{
						Symlinks: []*rpb.SymlinkNode{{Name: "link", Target: "orig"}},
					},
				}
			},
			syms:    []*rpb.OutputSymlink{{Path: "gendir/link", Target: "other"}},
			wantErr: ErrOutputKindMismatch,
		},
		{
			name: "file_ancestor_of_expanded_tree",
			tree: func(_, subDigest *rpb.Digest, subDir *rpb.Directory) *rpb.Tree {
				return &rpb.Tree{
					Root: &rpb.Directory{
						Directories: []*rpb.DirectoryNode{{Name: "sub", Digest: subDigest}},
					},
					Children: []*rpb.Directory{subDir},
				}
			},
			files: []*rpb.OutputFile{{Path: "gendir/sub", Digest: otherFD}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecordOutputsFixture(t, "out/Default")
			subDir := &rpb.Directory{Files: []*rpb.FileNode{{Name: "x", Digest: f.fd}}}
			subDirData, err := blob.FromProtoMessage(digest.SHA256, subDir)
			if err != nil {
				t.Fatalf("FromProtoMessage(subDir): %v", err)
			}
			td := putTree(t, f.ds, tc.tree(f.fd, subDirData.Digest().Proto(), subDir))
			ctx := t.Context()
			res := &rpb.ActionResult{
				OutputFiles:       tc.files,
				OutputSymlinks:    tc.syms,
				OutputDirectories: []*rpb.OutputDirectory{{Path: "gendir", TreeDigest: td.Proto()}},
			}
			f.cmd.SetActionResult(res, false)
			if err := f.cmd.RecordOutputs(ctx, f.cds, time.Now().Truncate(time.Second)); err == nil {
				t.Errorf("RecordOutputs(%v) = nil; want error", res)
			} else if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Errorf("RecordOutputs(%v) = %v; want %v", res, err, tc.wantErr)
			}
			if f.cmd.dirOutputsExpanded {
				t.Errorf("dirOutputsExpanded = true after RecordOutputs(%v); want false", res)
			}
			if fi, err := f.hfs.Stat(ctx, f.root, "out/Default/foo.o"); err != nil {
				t.Errorf("Stat(out/Default/foo.o) = %v; want pre-existing entry preserved", err)
			} else if got := string(fi.CmdHash()); got != "prev" {
				t.Errorf("out/Default/foo.o CmdHash = %q; want %q", got, "prev")
			}
		})
	}
}

func TestValidateActionResultConflicts_CaseInsensitive(t *testing.T) {
	fd := digest.SHA256.FromBytes([]byte("x")).Proto()
	td := digest.SHA256.FromBytes(nil).Proto()
	for _, tc := range []struct {
		name     string
		expanded bool
		files    []*rpb.OutputFile
		syms     []*rpb.OutputSymlink
		dirs     []*rpb.OutputDirectory
	}{
		{
			name:  "file_under_case_colliding_file",
			files: []*rpb.OutputFile{{Path: "gendir/F", Digest: fd}, {Path: "gendir/f/child", Digest: fd}},
		},
		{
			name:  "case_colliding_file",
			files: []*rpb.OutputFile{{Path: "gendir/foo", Digest: fd}, {Path: "gendir/FOO", Digest: fd}},
		},
		{
			name: "case_colliding_symlink_pre_expansion",
			syms: []*rpb.OutputSymlink{{Path: "gendir/link", Target: "a"}, {Path: "gendir/LINK", Target: "a"}},
		},
		{
			name:     "case_colliding_symlink_post_expansion",
			expanded: true,
			syms:     []*rpb.OutputSymlink{{Path: "gendir/link", Target: "a"}, {Path: "gendir/LINK", Target: "a"}},
		},
		{
			name: "case_colliding_dir_pre_expansion",
			dirs: []*rpb.OutputDirectory{{Path: "gendir/sub", TreeDigest: td}, {Path: "gendir/SUB", TreeDigest: td}},
		},
		{
			name:     "case_colliding_dir_post_expansion",
			expanded: true,
			dirs:     []*rpb.OutputDirectory{{Path: "gendir/sub", TreeDigest: td}, {Path: "gendir/SUB", TreeDigest: td}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateActionResultConflictsWithCase("out/Default", tc.files, tc.syms, tc.dirs, tc.expanded, true); !errors.Is(err, ErrOutputKindMismatch) {
				t.Errorf("caseInsensitive=true err = %v; want %v", err, ErrOutputKindMismatch)
			}
			if err := validateActionResultConflictsWithCase("out/Default", tc.files, tc.syms, tc.dirs, tc.expanded, false); err != nil {
				t.Errorf("caseInsensitive=false err = %v; want nil", err)
			}
		})
	}
}

// TestRecordOutputs_DepfileAlsoAuxiliary verifies that listing a depfile as an
// auxiliary output does not allow it to be recorded as a symlink or directory
// unless it is also a declared output.
func TestRecordOutputs_DepfileAlsoAuxiliary(t *testing.T) {
	ds := blob.NewStore()
	fd := blob.FromBytes(digest.SHA256, "dep", []byte("foo.o: foo.c")).Digest().Proto()
	emptyTree := putTree(t, ds, &rpb.Tree{Root: &rpb.Directory{}}).Proto()

	for _, tc := range []struct {
		name        string
		auxFiles    []path.Path
		auxDirs     []path.Path
		extraOutput path.Path
		res         *rpb.ActionResult
		wantErr     bool
	}{
		{
			name:     "symlink_via_aux_files",
			auxFiles: []path.Path{"out/Default/foo.o.d"},
			res: &rpb.ActionResult{
				OutputSymlinks: []*rpb.OutputSymlink{{Path: "foo.o.d", Target: "bar.o"}},
			},
			wantErr: true,
		},
		{
			name:    "symlink_via_aux_dirs",
			auxDirs: []path.Path{"out/Default/foo.o.d"},
			res: &rpb.ActionResult{
				OutputSymlinks: []*rpb.OutputSymlink{{Path: "foo.o.d", Target: "bar.o"}},
			},
			wantErr: true,
		},
		{
			name:    "dir_via_aux_dirs",
			auxDirs: []path.Path{"out/Default/foo.o.d"},
			res: &rpb.ActionResult{
				OutputDirectories: []*rpb.OutputDirectory{{Path: "foo.o.d", TreeDigest: emptyTree}},
			},
			wantErr: true,
		},
		{
			name:     "regular_file_via_aux_files",
			auxFiles: []path.Path{"out/Default/foo.o.d"},
			res: &rpb.ActionResult{
				OutputFiles: []*rpb.OutputFile{{Path: "foo.o.d", Digest: fd}},
			},
		},
		{
			name:        "symlink_when_also_declared_output",
			auxFiles:    []path.Path{"out/Default/foo.o.d"},
			extraOutput: "out/Default/foo.o.d",
			res: &rpb.ActionResult{
				OutputSymlinks: []*rpb.OutputSymlink{{Path: "foo.o.d", Target: "bar.o"}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newRecordOutputsFixture(t, "out/Default")
			f.cmd.AuxiliaryLogOutputFiles = append(f.cmd.AuxiliaryLogOutputFiles, tc.auxFiles...)
			f.cmd.AuxiliaryLogOutputDirs = append(f.cmd.AuxiliaryLogOutputDirs, tc.auxDirs...)
			if tc.extraOutput != "" {
				f.cmd.Outputs = append(f.cmd.Outputs, tc.extraOutput)
				f.cmd.InitOutputs()
			}
			f.cmd.SetActionResult(tc.res, false)

			err := f.cmd.RecordOutputs(ctx, f.cds, time.Now().Truncate(time.Second))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("RecordOutputs() = nil; want error")
				}
				if f.cds.fetches != 0 {
					t.Errorf("DataSource.Source called %d times; want 0", f.cds.fetches)
				}
				if _, statErr := f.hfs.Stat(ctx, f.root, "out/Default/foo.o.d"); !errors.Is(statErr, fs.ErrNotExist) {
					t.Errorf("Stat(out/Default/foo.o.d) = %v; want ErrNotExist", statErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("RecordOutputs() = %v; want nil", err)
			}
			if _, statErr := f.hfs.Stat(ctx, f.root, "out/Default/foo.o.d"); statErr != nil {
				t.Errorf("Stat(out/Default/foo.o.d) = %v; want nil", statErr)
			}
		})
	}
}

// TestResolveResultOutputPath_WindowsRules verifies Windows colon and trailing
// dot or space rejection, plus reserved-name exemption for auxiliary-only paths.
func TestResolveResultOutputPath_WindowsRules(t *testing.T) {
	stubIsLocal := func(p string) bool {
		return p != "out/Default/aux.d" && filepath.IsLocal(p)
	}
	allowAux := func(p path.Path) bool {
		return p == "out/Default/aux.d" || p == "out/Default/aux."
	}
	for _, tc := range []struct {
		name          string
		raw           string
		isWindows     bool
		allowReserved func(path.Path) bool
		wantErr       bool
	}{
		{name: "trailing_dot_windows", raw: "foo.", isWindows: true, wantErr: true},
		{name: "trailing_dot_posix", raw: "foo.", isWindows: false},
		{name: "trailing_space_windows", raw: "foo ", isWindows: true, wantErr: true},
		{name: "trailing_space_posix", raw: "foo ", isWindows: false},
		{name: "interior_trailing_dot_windows", raw: "gendir/sub./evil", isWindows: true, wantErr: true},
		{name: "interior_trailing_space_windows", raw: "gendir/sub /evil", isWindows: true, wantErr: true},
		{name: "colon_windows", raw: "gendir/a:b", isWindows: true, wantErr: true},
		{name: "drive_rel_windows", raw: "C:foo", isWindows: true, wantErr: true},
		{name: "leading_dot_windows", raw: "gendir/.hidden", isWindows: true},
		{name: "reserved_without_allow", raw: "aux.d", isWindows: true, wantErr: true},
		{name: "reserved_with_allow", raw: "aux.d", isWindows: true, allowReserved: allowAux},
		{name: "trailing_dot_with_allow_rejected", raw: "aux.", isWindows: true, allowReserved: allowAux, wantErr: true},
		{name: "escape_dot_with_allow_rejected", raw: "../..", isWindows: true, allowReserved: func(path.Path) bool { return true }, wantErr: true},
		{name: "escape_parent_with_allow_rejected", raw: "../../../outside", isWindows: true, allowReserved: func(path.Path) bool { return true }, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := resolveResultOutputPathForOS("out/Default", tc.raw, tc.isWindows, stubIsLocal, tc.allowReserved)
			if (err != nil) != tc.wantErr {
				t.Errorf("resolveResultOutputPathForOS(%q, isWindows=%t) err = %v; wantErr=%t", tc.raw, tc.isWindows, err, tc.wantErr)
			}
		})
	}
}

// TestValidateActionResultOutputs_WindowsReservedAuxAndSegments verifies
// reserved Windows device names are skipped only for strictly auxiliary outputs
// and trailing-dot segments under declared output dirs are rejected on Windows.
func TestValidateActionResultOutputs_WindowsReservedAuxAndSegments(t *testing.T) {
	fd := digest.SHA256.FromBytes([]byte("x")).Proto()
	td := digest.SHA256.FromBytes(nil).Proto()
	stubIsLocal := func(p string) bool {
		switch p {
		case "out/Default/aux.d", "out/Default/nul", "out/Default/gendir/aux.d", "out/Default/App.framework/aux.d":
			return false
		}
		return filepath.IsLocal(p)
	}
	for _, tc := range []struct {
		name      string
		configure func(c *Cmd)
		res       *rpb.ActionResult
		wantErr   bool
	}{
		{
			name: "aux_only_reserved_allowed",
			configure: func(c *Cmd) {
				c.AuxiliaryLogOutputFiles = []path.Path{"out/Default/aux.d"}
				c.AuxiliaryLogOutputDirs = []path.Path{"out/Default/nul"}
			},
			res: &rpb.ActionResult{
				OutputFiles:       []*rpb.OutputFile{{Path: "aux.d", Digest: fd}},
				OutputDirectories: []*rpb.OutputDirectory{{Path: "nul", TreeDigest: td}},
			},
		},
		{
			name: "reserved_also_declared_output_rejected",
			configure: func(c *Cmd) {
				c.Outputs = append(c.Outputs, "out/Default/aux.d")
				c.InitOutputs()
				c.AuxiliaryLogOutputFiles = []path.Path{"out/Default/aux.d"}
			},
			res: &rpb.ActionResult{
				OutputFiles: []*rpb.OutputFile{{Path: "aux.d", Digest: fd}},
			},
			wantErr: true,
		},
		{
			name: "reserved_also_depfile_rejected",
			configure: func(c *Cmd) {
				c.Depfile = "out/Default/aux.d"
				c.AuxiliaryLogOutputFiles = []path.Path{"out/Default/aux.d"}
			},
			res: &rpb.ActionResult{
				OutputFiles: []*rpb.OutputFile{{Path: "aux.d", Digest: fd}},
			},
			wantErr: true,
		},
		{
			name: "reserved_under_output_dir_rejected",
			configure: func(c *Cmd) {
				c.AuxiliaryLogOutputFiles = []path.Path{"out/Default/gendir/aux.d"}
			},
			res: &rpb.ActionResult{
				OutputFiles: []*rpb.OutputFile{{Path: "gendir/aux.d", Digest: fd}},
			},
			wantErr: true,
		},
		{
			name: "reserved_under_legacy_dir_valued_output_rejected",
			configure: func(c *Cmd) {
				c.Outputs = append(c.Outputs, "out/Default/App.framework")
				c.InitOutputs()
				c.AuxiliaryLogOutputFiles = []path.Path{"out/Default/App.framework/aux.d"}
			},
			res: &rpb.ActionResult{
				OutputDirectories: []*rpb.OutputDirectory{{Path: "App.framework", TreeDigest: td}},
				OutputFiles:       []*rpb.OutputFile{{Path: "App.framework/aux.d", Digest: fd}},
			},
			wantErr: true,
		},
		{
			name: "trailing_dot_under_output_dir_rejected",
			res: &rpb.ActionResult{
				OutputSymlinks: []*rpb.OutputSymlink{{Path: "gendir/sub", Target: "x"}},
				OutputFiles:    []*rpb.OutputFile{{Path: "gendir/sub./evil", Digest: fd}},
			},
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Cmd{
				WorkDir:    "out/Default",
				Outputs:    []path.Path{"out/Default/foo.o"},
				OutputDirs: []path.Path{"out/Default/gendir"},
			}
			c.InitOutputs()
			if tc.configure != nil {
				tc.configure(c)
			}
			c.SetActionResult(tc.res, false)
			err := c.validateActionResultOutputsForOS(true, true, stubIsLocal)
			if (err != nil) != tc.wantErr {
				t.Errorf("validateActionResultOutputsForOS() err = %v; wantErr=%t", err, tc.wantErr)
			}
		})
	}
}

// TestRecordOutputs_ReservedAuxWithDirExpansion ensures a reserved-name
// auxiliary output stays accepted across post-expansion conflict validation and
// is omitted from HashFS.
func TestRecordOutputs_ReservedAuxWithDirExpansion(t *testing.T) {
	ctx := t.Context()
	f := newRecordOutputsFixture(t, "out/Default")
	goodTree := putTree(t, f.ds, &rpb.Tree{
		Root: &rpb.Directory{
			Files: []*rpb.FileNode{{Name: "a.txt", Digest: f.fd}},
		},
	})
	f.cmd.AuxiliaryLogOutputFiles = append(f.cmd.AuxiliaryLogOutputFiles, "out/Default/aux.d")
	f.cmd.AuxiliaryLogOutputDirs = append(f.cmd.AuxiliaryLogOutputDirs, "out/Default/nul")
	f.cmd.SetActionResult(&rpb.ActionResult{
		OutputFiles: []*rpb.OutputFile{
			{Path: "foo.o", Digest: f.fd},
			{Path: "aux.d", Digest: f.fd},
		},
		OutputDirectories: []*rpb.OutputDirectory{
			{Path: "gendir", TreeDigest: goodTree.Proto()},
			{Path: "nul", TreeDigest: goodTree.Proto()},
		},
	}, false)

	if err := f.cmd.RecordOutputs(ctx, f.cds, time.Now().Truncate(time.Second)); err != nil {
		t.Fatalf("RecordOutputs() = %v; want nil", err)
	}
	if _, err := f.hfs.Stat(ctx, f.root, "out/Default/gendir/a.txt"); err != nil {
		t.Errorf("Stat(out/Default/gendir/a.txt) = %v; want nil", err)
	}
	for _, aux := range []path.Path{"out/Default/aux.d", "out/Default/nul"} {
		if _, err := f.hfs.Stat(ctx, f.root, aux); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Stat(%q) = %v; want ErrNotExist", aux, err)
		}
	}
}

// TestValidateActionResultConflicts_CaseInsensitiveAllocs verifies the ancestor
// walk reuses the lowercased map key instead of re-allocating per depth level.
func TestValidateActionResultConflicts_CaseInsensitiveAllocs(t *testing.T) {
	if testing.CoverMode() != "" {
		t.Skip("coverage instrumentation alters allocation counts")
	}
	fd := digest.SHA256.FromBytes([]byte("x")).Proto()
	shallow := []*rpb.OutputFile{
		{Path: "a/f1", Digest: fd},
		{Path: "a/f2", Digest: fd},
	}
	deep := []*rpb.OutputFile{
		{Path: strings.Repeat("a/", 12) + "f1", Digest: fd},
		{Path: strings.Repeat("a/", 12) + "f2", Digest: fd},
	}
	shallowAllocs := testing.AllocsPerRun(50, func() {
		if err := validateActionResultConflictsWithCase("out/Default", shallow, nil, nil, false, true); err != nil {
			t.Fatal(err)
		}
	})
	deepAllocs := testing.AllocsPerRun(50, func() {
		if err := validateActionResultConflictsWithCase("out/Default", deep, nil, nil, false, true); err != nil {
			t.Fatal(err)
		}
	})
	if deepAllocs != shallowAllocs {
		t.Errorf("allocs grew with path depth: shallow=%v deep=%v", shallowAllocs, deepAllocs)
	}
}

// TestValidateActionResultConflicts_UnicodeKelvinSignAncestor verifies that a
// non-ASCII top-level segment folding to a drive-like prefix ("k:") on macOS
// still detects a nested output traversing a symlink at that segment.
func TestValidateActionResultConflicts_UnicodeKelvinSignAncestor(t *testing.T) {
	fd := digest.SHA256.FromBytes([]byte("x")).Proto()
	posixIsLocal := func(p string) bool {
		return p != "" && p != "." && p != ".." && !strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "../")
	}
	err := validateActionResultConflictsForOS(
		"",
		[]*rpb.OutputFile{{Path: "\u212a:/evil", Digest: fd}},
		[]*rpb.OutputSymlink{{Path: "\u212a:", Target: "outside"}},
		nil,
		false,
		true,  // caseInsensitive (macOS)
		false, // isWindows
		posixIsLocal,
		nil,
	)
	if !errors.Is(err, ErrOutputKindMismatch) {
		t.Errorf("validateActionResultConflictsForOS() err = %v; want %v", err, ErrOutputKindMismatch)
	}
}
