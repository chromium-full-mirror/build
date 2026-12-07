// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package model

import (
	"errors"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
)

// putProto marshals m, stores it in cas, and returns its proto digest.
func putProto(t *testing.T, cas *blobstore.ContentAddressableStorage, m proto.Message) *repb.Digest {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	d, err := cas.Put(digest.SHA256, b)
	if err != nil {
		t.Fatalf("cas.Put: %v", err)
	}
	return d.Proto()
}

// newCAS returns a fresh CAS rooted in t.TempDir().
func newCAS(t *testing.T) *blobstore.ContentAddressableStorage {
	t.Helper()
	cas, err := blobstore.New(t.Context(), t.TempDir())
	if err != nil {
		t.Fatalf("blobstore.New: %v", err)
	}
	return cas
}

// inputRootBuilder builds a small REAPI input tree in a CAS.
type inputRootBuilder struct {
	t   *testing.T
	cas *blobstore.ContentAddressableStorage
}

// dir uploads a Directory containing the given file names and subdirectory
// nodes, and returns its digest. files must be sorted and unique.
func (b *inputRootBuilder) dir(files []string, subDirs []*repb.DirectoryNode) *repb.Digest {
	b.t.Helper()
	d := &repb.Directory{}
	for _, name := range files {
		fd, err := b.cas.Put(digest.SHA256, []byte("contents of "+name))
		if err != nil {
			b.t.Fatalf("cas.Put file: %v", err)
		}
		d.Files = append(d.Files, &repb.FileNode{
			Name:   name,
			Digest: fd.Proto(),
		})
	}
	d.Directories = subDirs
	return putProto(b.t, b.cas, d)
}

// uploadAction stores an Action with the given Command and input-root digests.
func uploadAction(t *testing.T, cas *blobstore.ContentAddressableStorage, cmd *repb.Command, inputRootDigest *repb.Digest) digest.Digest {
	t.Helper()
	cmdDigest := putProto(t, cas, cmd)
	a := &repb.Action{
		CommandDigest:   cmdDigest,
		InputRootDigest: inputRootDigest,
	}
	b, err := proto.Marshal(a)
	if err != nil {
		t.Fatalf("marshal action: %v", err)
	}
	d, err := cas.Put(digest.SHA256, b)
	if err != nil {
		t.Fatalf("cas.Put action: %v", err)
	}
	return d
}

// findOutputs returns the outputs that ka records in the directory with the
// given trie key (e.g. "" for root, "src/" for a subdir). It fails the test
// if the directory is not in ka's input trie.
func findOutputs(t *testing.T, ka *Action, key string) []KajiyaOutput {
	t.Helper()
	if _, ok := ka.InputTrie.Get([]byte(key)); !ok {
		t.Fatalf("trie key %q not present", key)
	}
	return ka.Outputs[key]
}

// TestLoadAction_DefaultWorkingDir verifies that an empty WorkingDirectory
// (which defaults to ".") validates against the input root.
func TestLoadAction_DefaultWorkingDir(t *testing.T) {
	cas := newCAS(t)
	b := &inputRootBuilder{t: t, cas: cas}
	rootDigest := b.dir([]string{"main.go"}, nil)

	cmd := &repb.Command{
		Arguments: []string{"echo"},
		// WorkingDirectory left empty -> defaults to ".".
	}
	actionDigest := uploadAction(t, cas, cmd, rootDigest)

	ka, err := LoadAction(digest.SHA256, actionDigest, cas)
	if err != nil {
		t.Fatalf("LoadAction: %v", err)
	}
	if got, want := ka.WorkingDir, "."; got != want {
		t.Errorf("WorkingDir = %q, want %q", got, want)
	}
	if _, ok := ka.InputTrie.Get([]byte("")); !ok {
		t.Errorf("expected root entry under empty trie key")
	}
}

// TestLoadAction_RootLevelOutput verifies that an output file named at the
// root of the input tree is recorded under Action.Outputs[""].
func TestLoadAction_RootLevelOutput(t *testing.T) {
	cas := newCAS(t)
	b := &inputRootBuilder{t: t, cas: cas}
	rootDigest := b.dir([]string{"main.go"}, nil)

	cmd := &repb.Command{
		Arguments:   []string{"compile"},
		OutputPaths: []string{"remote.out"},
	}
	actionDigest := uploadAction(t, cas, cmd, rootDigest)

	ka, err := LoadAction(digest.SHA256, actionDigest, cas)
	if err != nil {
		t.Fatalf("LoadAction: %v", err)
	}
	outs := findOutputs(t, ka, "")
	if len(outs) != 1 {
		t.Fatalf("root outputs = %v, want exactly one entry", outs)
	}
	if got, want := outs[0].Name, "remote.out"; got != want {
		t.Errorf("output name = %q, want %q", got, want)
	}
	if got, want := outs[0].Type, Unknown; got != want {
		t.Errorf("output type = %v, want %v", got, want)
	}
}

// TestLoadAction_NestedOutputUnderRoot verifies that an output path whose
// parent is a subdirectory of the root is recorded under that subdirectory's
// key in Action.Outputs.
func TestLoadAction_NestedOutputUnderRoot(t *testing.T) {
	cas := newCAS(t)
	b := &inputRootBuilder{t: t, cas: cas}
	genDigest := b.dir(nil, nil) // empty "gen" subdir
	rootDigest := b.dir(nil, []*repb.DirectoryNode{
		{Name: "gen", Digest: genDigest},
	})

	cmd := &repb.Command{
		Arguments:   []string{"compile"},
		OutputPaths: []string{"gen/foo.o"},
	}
	actionDigest := uploadAction(t, cas, cmd, rootDigest)

	ka, err := LoadAction(digest.SHA256, actionDigest, cas)
	if err != nil {
		t.Fatalf("LoadAction: %v", err)
	}
	if outs := findOutputs(t, ka, ""); len(outs) != 0 {
		t.Errorf("root outputs = %v, want none", outs)
	}
	outs := findOutputs(t, ka, "gen/")
	if len(outs) != 1 {
		t.Fatalf("gen/ outputs = %v, want exactly one entry", outs)
	}
	if got, want := outs[0].Name, "foo.o"; got != want {
		t.Errorf("output name = %q, want %q", got, want)
	}
}

// TestLoadAction_OutputUnderWorkingDir verifies that outputs are joined with
// WorkingDir before parent lookup, so an output named "foo.o" under
// WorkingDirectory="src" is recorded under Action.Outputs["src/"].
func TestLoadAction_OutputUnderWorkingDir(t *testing.T) {
	cas := newCAS(t)
	b := &inputRootBuilder{t: t, cas: cas}
	srcDigest := b.dir([]string{"main.go"}, nil)
	rootDigest := b.dir(nil, []*repb.DirectoryNode{
		{Name: "src", Digest: srcDigest},
	})

	cmd := &repb.Command{
		Arguments:        []string{"compile"},
		WorkingDirectory: "src",
		OutputPaths:      []string{"foo.o"},
	}
	actionDigest := uploadAction(t, cas, cmd, rootDigest)

	ka, err := LoadAction(digest.SHA256, actionDigest, cas)
	if err != nil {
		t.Fatalf("LoadAction: %v", err)
	}
	outs := findOutputs(t, ka, "src/")
	if len(outs) != 1 {
		t.Fatalf("src/ outputs = %v, want exactly one entry", outs)
	}
	if got, want := outs[0].Name, "foo.o"; got != want {
		t.Errorf("output name = %q, want %q", got, want)
	}
}

// TestLoadAction_OutputErrorPropagates verifies that errors from addOutputs
// surface from LoadAction as *InvalidActionError, so the gRPC layer can map
// them to codes.InvalidArgument rather than retriable codes.Internal. We use
// an output path that escapes the input root, which is rejected by the
// IsLocal check on every OS.
func TestLoadAction_OutputErrorPropagates(t *testing.T) {
	cas := newCAS(t)
	b := &inputRootBuilder{t: t, cas: cas}
	rootDigest := b.dir([]string{"main.go"}, nil)

	cmd := &repb.Command{
		Arguments:   []string{"compile"},
		OutputPaths: []string{"../escape.out"},
	}
	actionDigest := uploadAction(t, cas, cmd, rootDigest)

	_, err := LoadAction(digest.SHA256, actionDigest, cas)
	if err == nil {
		t.Fatal("LoadAction succeeded; want error for escaping output path")
	}
	if _, ok := errors.AsType[*InvalidActionError](err); !ok {
		t.Errorf("LoadAction err = %T (%v); want *InvalidActionError", err, err)
	}
}

// TestLoadAction_RejectsInvalidNames checks that LoadAction rejects invalid
// names and paths.
func TestLoadAction_RejectsInvalidNames(t *testing.T) {
	tests := []struct {
		name    string
		root    func(fileDigest, dirDigest *repb.Digest) *repb.Directory
		outputs []string
	}{
		{
			name: "file_name_dot",
			root: func(f, _ *repb.Digest) *repb.Directory {
				return &repb.Directory{Files: []*repb.FileNode{{Name: ".", Digest: f}}}
			},
		},
		{
			name: "directory_name_dotdot",
			root: func(_, d *repb.Digest) *repb.Directory {
				return &repb.Directory{Directories: []*repb.DirectoryNode{{Name: "..", Digest: d}}}
			},
		},
		{
			name: "symlink_name_dotdot",
			root: func(_, _ *repb.Digest) *repb.Directory {
				return &repb.Directory{Symlinks: []*repb.SymlinkNode{{Name: "..", Target: "a"}}}
			},
		},
		{
			name: "file_name_with_nul",
			root: func(f, _ *repb.Digest) *repb.Directory {
				return &repb.Directory{Files: []*repb.FileNode{{Name: "a\x00b", Digest: f}}}
			},
		},
		{
			name: "directory_name_with_nul",
			root: func(_, d *repb.Digest) *repb.Directory {
				return &repb.Directory{Directories: []*repb.DirectoryNode{{Name: "a\x00b", Digest: d}}}
			},
		},
		{
			name: "symlink_target_with_nul",
			root: func(_, _ *repb.Digest) *repb.Directory {
				return &repb.Directory{Symlinks: []*repb.SymlinkNode{{Name: "link", Target: "a\x00b"}}}
			},
		},
		{
			name:    "output_with_nul",
			root:    func(_, _ *repb.Digest) *repb.Directory { return &repb.Directory{} },
			outputs: []string{"a\x00b.o"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Store an action with the invalid name, target or output path.
			cas := newCAS(t)
			fd, err := cas.Put(digest.SHA256, []byte("contents"))
			if err != nil {
				t.Fatalf("cas.Put: %v", err)
			}
			rootDigest := putProto(t, cas, tc.root(fd.Proto(), putProto(t, cas, &repb.Directory{})))
			cmd := &repb.Command{Arguments: []string{"compile"}, OutputPaths: tc.outputs}
			actionDigest := uploadAction(t, cas, cmd, rootDigest)

			// Check that loading it fails as an invalid action.
			_, err = LoadAction(digest.SHA256, actionDigest, cas)
			if _, ok := errors.AsType[*InvalidActionError](err); !ok {
				t.Errorf("LoadAction err = %v; want *InvalidActionError", err)
			}
		})
	}
}

// TestLoadAction_InvalidDirectoryBlob checks that LoadAction rejects malformed
// input directories with *InvalidActionError while keeping CAS I/O errors distinct.
func TestLoadAction_InvalidDirectoryBlob(t *testing.T) {
	// notADirectory never parses: its first byte, 'n', is a field tag with
	// the undefined wire type 6.
	notADirectory := []byte("not a Directory")
	marshal := func(m proto.Message) []byte {
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatalf("proto.Marshal: %v", err)
		}
		return b
	}

	for _, tc := range []struct {
		name string
		// path is the blob's path in the input tree, "" for the input root.
		path string
		// blob is the blob's content; nil makes the blob unreadable.
		blob []byte
		// wantMsgs are the parts of the *InvalidActionError's message;
		// nil means that the error must not be one.
		wantMsgs []string
	}{
		{name: "root_not_a_directory", path: "", blob: notADirectory, wantMsgs: []string{"input root: blob ", "is not a valid Directory message"}},
		{name: "nested_not_a_directory", path: "src/sub", blob: notADirectory, wantMsgs: []string{`directory "src/sub": blob `, "is not a valid Directory message"}},
		{name: "root_file_without_digest", path: "", blob: marshal(&repb.Directory{Files: []*repb.FileNode{{Name: "f"}}}), wantMsgs: []string{"input root: blob ", `is not a valid Directory message: FileNode "f" has no digest`}},
		{name: "nested_directory_without_digest", path: "src/sub", blob: marshal(&repb.Directory{Directories: []*repb.DirectoryNode{{Name: "d"}}}), wantMsgs: []string{`directory "src/sub": blob `, `is not a valid Directory message: DirectoryNode "d" has no digest`}},
		{name: "nested_file_with_malformed_digest", path: "src/sub", blob: marshal(&repb.Directory{Files: []*repb.FileNode{{Name: "f", Digest: &repb.Digest{Hash: "abc", SizeBytes: 3}}}}), wantMsgs: []string{`directory "src/sub": blob `, `is not a valid Directory message: FileNode "f" has an invalid digest`}},
		{name: "root_directory_with_malformed_digest", path: "", blob: marshal(&repb.Directory{Directories: []*repb.DirectoryNode{{Name: "d", Digest: &repb.Digest{Hash: strings.Repeat("g", 64), SizeBytes: 1}}}}), wantMsgs: []string{"input root: blob ", `is not a valid Directory message: DirectoryNode "d" has an invalid digest`}},
		{name: "nested_unreadable", path: "src/sub"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Store the blob. A directory where the CAS expects the blob's
			// file makes reading it fail with an I/O error.
			cas := newCAS(t)
			var d *repb.Digest
			if tc.blob == nil {
				unreadable := digest.SHA256.FromBytes([]byte("unreadable"))
				if err := os.MkdirAll(cas.Path(digest.SHA256, unreadable), 0o755); err != nil {
					t.Fatalf("os.MkdirAll: %v", err)
				}
				d = unreadable.Proto()
			} else {
				stored, err := cas.Put(digest.SHA256, tc.blob)
				if err != nil {
					t.Fatalf("cas.Put: %v", err)
				}
				d = stored.Proto()
			}

			// Store the directories above it on its path, and an action
			// with the topmost one as its input root.
			if tc.path != "" {
				for _, name := range slices.Backward(strings.Split(tc.path, "/")) {
					d = putProto(t, cas, &repb.Directory{Directories: []*repb.DirectoryNode{{Name: name, Digest: d}}})
				}
			}
			actionDigest := uploadAction(t, cas, &repb.Command{Arguments: []string{"compile"}}, d)

			// Load the action and check the error.
			_, err := LoadAction(digest.SHA256, actionDigest, cas)
			if err == nil {
				t.Fatal("LoadAction succeeded, want an error")
			}
			_, invalid := errors.AsType[*InvalidActionError](err)
			if tc.wantMsgs == nil {
				if _, missing := errors.AsType[*blobstore.MissingBlobsError](err); invalid || missing {
					t.Errorf("LoadAction: err = %T (%v), want an error that is neither an *InvalidActionError nor a *blobstore.MissingBlobsError", err, err)
				}
				return
			}
			if !invalid {
				t.Fatalf("LoadAction: err = %T (%v), want an *InvalidActionError", err, err)
			}
			for _, want := range tc.wantMsgs {
				if got := err.Error(); !strings.Contains(got, want) {
					t.Errorf("LoadAction: err = %q, want it to contain %q", got, want)
				}
			}
		})
	}
}

// TestLoadAction_NameInTwoChildLists checks that LoadAction rejects an input
// Directory that uses one name for two kinds of children, such as a file and
// a subdirectory, as an invalid action.
func TestLoadAction_NameInTwoChildLists(t *testing.T) {
	// Store the children's blobs.
	cas := newCAS(t)
	fileDigest, err := cas.Put(digest.SHA256, []byte("contents of x"))
	if err != nil {
		t.Fatalf("cas.Put: %v", err)
	}
	file := &repb.FileNode{Name: "x", Digest: fileDigest.Proto()}
	symlink := &repb.SymlinkNode{Name: "x", Target: "y"}
	subDir := &repb.DirectoryNode{Name: "x", Digest: putProto(t, cas, &repb.Directory{})}

	for _, tc := range []struct {
		name    string
		dir     *repb.Directory
		wantMsg string
	}{
		{name: "file_and_directory", dir: &repb.Directory{Files: []*repb.FileNode{file}, Directories: []*repb.DirectoryNode{subDir}}, wantMsg: `"x" is both a file and a directory`},
		{name: "symlink_and_directory", dir: &repb.Directory{Symlinks: []*repb.SymlinkNode{symlink}, Directories: []*repb.DirectoryNode{subDir}}, wantMsg: `"x" is both a symlink and a directory`},
		{name: "file_and_symlink", dir: &repb.Directory{Files: []*repb.FileNode{file}, Symlinks: []*repb.SymlinkNode{symlink}}, wantMsg: `"x" is both a file and a symlink`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Store an action whose input root holds the directory as src.
			root := putProto(t, cas, &repb.Directory{Directories: []*repb.DirectoryNode{{Name: "src", Digest: putProto(t, cas, tc.dir)}}})
			actionDigest := uploadAction(t, cas, &repb.Command{Arguments: []string{"compile"}}, root)

			// Load the action and check the error.
			_, err := LoadAction(digest.SHA256, actionDigest, cas)
			if _, ok := errors.AsType[*InvalidActionError](err); !ok {
				t.Fatalf("LoadAction: err = %v, want an *InvalidActionError", err)
			}
			if got := err.Error(); !strings.Contains(got, tc.wantMsg) {
				t.Errorf("LoadAction: err = %q, want it to contain %q", got, tc.wantMsg)
			}
		})
	}
}

// TestLoadAction_InvalidActionOrCommandBlob checks that LoadAction rejects
// malformed Action/Command blobs or digests with *InvalidActionError.
func TestLoadAction_InvalidActionOrCommandBlob(t *testing.T) {
	// notAMessage never parses: its first byte, 'n', is a field tag with the
	// undefined wire type 6.
	notAMessage := []byte("not a message")
	bad := digest.SHA256.FromBytes(notAMessage)

	// stored holds the digests of the blobs that an Action can reference: a
	// valid Command and input root, notAMessage, and a blob that can't be
	// read.
	type stored struct {
		cmd, root, bad, unreadable *repb.Digest
	}
	marshal := func(m proto.Message) []byte {
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatalf("proto.Marshal: %v", err)
		}
		return b
	}

	for _, tc := range []struct {
		name string
		// action returns the Action blob.
		action func(s stored) []byte
		// wantMsgs are the parts of the *InvalidActionError's message;
		// nil means that the error must not be one.
		wantMsgs []string
	}{
		{
			name:     "action_not_an_action",
			action:   func(stored) []byte { return notAMessage },
			wantMsgs: []string{"blob " + bad.String() + " is not a valid Action message"},
		},
		{
			name:     "command_not_a_command",
			action:   func(s stored) []byte { return marshal(&repb.Action{CommandDigest: s.bad, InputRootDigest: s.root}) },
			wantMsgs: []string{"blob " + bad.String() + " is not a valid Command message"},
		},
		{
			name:     "no_command_digest",
			action:   func(s stored) []byte { return marshal(&repb.Action{InputRootDigest: s.root}) },
			wantMsgs: []string{"invalid command_digest"},
		},
		{
			name: "malformed_input_root_digest",
			action: func(s stored) []byte {
				return marshal(&repb.Action{CommandDigest: s.cmd, InputRootDigest: &repb.Digest{Hash: "abc", SizeBytes: 3}})
			},
			wantMsgs: []string{"invalid input_root_digest", `hash "abc"`},
		},
		{
			name: "command_unreadable",
			action: func(s stored) []byte {
				return marshal(&repb.Action{CommandDigest: s.unreadable, InputRootDigest: s.root})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Store the blobs that the Action can reference. A directory
			// where the CAS expects a blob's file makes reading the blob
			// fail with an I/O error.
			cas := newCAS(t)
			s := stored{
				cmd:  putProto(t, cas, &repb.Command{Arguments: []string{"compile"}}),
				root: putProto(t, cas, &repb.Directory{}),
			}
			if _, err := cas.Put(digest.SHA256, notAMessage); err != nil {
				t.Fatalf("cas.Put: %v", err)
			}
			s.bad = bad.Proto()
			unreadable := digest.SHA256.FromBytes([]byte("unreadable"))
			if err := os.MkdirAll(cas.Path(digest.SHA256, unreadable), 0o755); err != nil {
				t.Fatalf("os.MkdirAll: %v", err)
			}
			s.unreadable = unreadable.Proto()

			// Store the Action.
			actionDigest, err := cas.Put(digest.SHA256, tc.action(s))
			if err != nil {
				t.Fatalf("cas.Put: %v", err)
			}

			// Load the action and check the error.
			_, err = LoadAction(digest.SHA256, actionDigest, cas)
			if err == nil {
				t.Fatal("LoadAction succeeded, want an error")
			}
			_, invalid := errors.AsType[*InvalidActionError](err)
			if tc.wantMsgs == nil {
				if _, missing := errors.AsType[*blobstore.MissingBlobsError](err); invalid || missing {
					t.Errorf("LoadAction: err = %T (%v), want an error that is neither an *InvalidActionError nor a *blobstore.MissingBlobsError", err, err)
				}
				return
			}
			if !invalid {
				t.Fatalf("LoadAction: err = %T (%v), want an *InvalidActionError", err, err)
			}
			for _, want := range tc.wantMsgs {
				if got := err.Error(); !strings.Contains(got, want) {
					t.Errorf("LoadAction: err = %q, want it to contain %q", got, want)
				}
			}
		})
	}
}

// TestIsAbsSymlinkTarget checks which symlink targets count as absolute,
// including the Windows forms that only Windows recognizes.
func TestIsAbsSymlinkTarget(t *testing.T) {
	for _, tc := range []struct {
		target string
		want   bool
		// windowsOnly marks a target that is absolute only on Windows.
		windowsOnly bool
	}{
		{target: "/etc/passwd", want: true},
		{target: "a/b", want: false},
		{target: "../a", want: false},
		{target: "./a", want: false},
		{target: `\etc\passwd`, want: true, windowsOnly: true},
		{target: `C:\x`, want: true, windowsOnly: true},
		{target: "C:x", want: true, windowsOnly: true},
		{target: `\\srv\share\x`, want: true, windowsOnly: true},
		{target: `a\b`, want: false},
	} {
		want := tc.want && (!tc.windowsOnly || runtime.GOOS == "windows")
		if got := IsAbsSymlinkTarget(tc.target); got != want {
			t.Errorf("IsAbsSymlinkTarget(%q) = %v, want %v", tc.target, got, want)
		}
	}
}

// TestLoadAction_AbsoluteSymlinkTarget checks that an input symlink whose
// target is an absolute REAPI path fails the action with an
// *InvalidActionError on every OS.
func TestLoadAction_AbsoluteSymlinkTarget(t *testing.T) {
	cas := newCAS(t)
	rootDigest := putProto(t, cas, &repb.Directory{Symlinks: []*repb.SymlinkNode{{Name: "link", Target: "/etc/passwd"}}})
	actionDigest := uploadAction(t, cas, &repb.Command{Arguments: []string{"echo"}}, rootDigest)

	_, err := LoadAction(digest.SHA256, actionDigest, cas)
	if _, ok := errors.AsType[*InvalidActionError](err); !ok {
		t.Errorf("LoadAction err = %v, want an *InvalidActionError", err)
	}
}

// TestLoadAction_WindowsReservedOutputName is a regression test for the
// case where an output path's basename is a Windows DOS reserved name. The
// production trigger was a chromium build action declaring "aux.out" on
// Windows Server bots, which filepath.IsLocal rejects. Pre-fix that
// rejection bubbled up as codes.Internal and triggered Siso's retry loop,
// causing a multi-minute hang on Windows CI.
//
// We use the bare basename "aux" because the with-extension form is
// rejected only on Windows versions whose RtlIsDosDeviceName_U still
// flags "aux.<ext>" (e.g. Windows Server 2019, Windows 10); Windows 11
// allows it. The bare basename is rejected on every Windows version.
// On non-Windows hosts filepath.IsLocal does not consider DOS names
// reserved, so the action loads cleanly; the test is skipped there.
func TestLoadAction_WindowsReservedOutputName(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("filepath.IsLocal only flags DOS reserved names on Windows")
	}
	cas := newCAS(t)
	b := &inputRootBuilder{t: t, cas: cas}
	rootDigest := b.dir([]string{"main.go"}, nil)

	cmd := &repb.Command{
		Arguments:   []string{"compile"},
		OutputPaths: []string{"aux"},
	}
	actionDigest := uploadAction(t, cas, cmd, rootDigest)

	_, err := LoadAction(digest.SHA256, actionDigest, cas)
	if err == nil {
		t.Fatal("LoadAction succeeded; want error for DOS-reserved output path on Windows")
	}
	if _, ok := errors.AsType[*InvalidActionError](err); !ok {
		t.Errorf("LoadAction err = %T (%v); want *InvalidActionError", err, err)
	}
}

// TestLoadAction_WindowsReservedInputName checks that LoadAction rejects input
// files, directories, and symlinks with Windows DOS reserved names on Windows.
func TestLoadAction_WindowsReservedInputName(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("filepath.IsLocal only flags DOS reserved names on Windows")
	}

	tests := []struct {
		name string
		root func(fileDigest, dirDigest *repb.Digest) *repb.Directory
	}{
		{
			name: "file",
			root: func(f, _ *repb.Digest) *repb.Directory {
				return &repb.Directory{Files: []*repb.FileNode{{Name: "aux", Digest: f}}}
			},
		},
		{
			name: "directory",
			root: func(_, d *repb.Digest) *repb.Directory {
				return &repb.Directory{Directories: []*repb.DirectoryNode{{Name: "aux", Digest: d}}}
			},
		},
		{
			name: "symlink",
			root: func(_, _ *repb.Digest) *repb.Directory {
				return &repb.Directory{Symlinks: []*repb.SymlinkNode{{Name: "aux", Target: "a"}}}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Store an action with a DOS-reserved input node name.
			cas := newCAS(t)
			fd, err := cas.Put(digest.SHA256, []byte("contents"))
			if err != nil {
				t.Fatalf("cas.Put: %v", err)
			}
			rootDigest := putProto(t, cas, tc.root(fd.Proto(), putProto(t, cas, &repb.Directory{})))
			actionDigest := uploadAction(t, cas, &repb.Command{Arguments: []string{"compile"}}, rootDigest)

			// Check that loading fails with *InvalidActionError.
			_, err = LoadAction(digest.SHA256, actionDigest, cas)
			if _, ok := errors.AsType[*InvalidActionError](err); !ok {
				t.Errorf("LoadAction err = %T (%v); want *InvalidActionError", err, err)
			}
		})
	}
}

// TestIsValidNodeName checks Unix and Windows path-component validation.
func TestIsValidNodeName(t *testing.T) {
	tests := []struct {
		node    string
		windows bool
		want    bool
	}{
		{node: "file.txt", windows: false, want: true},
		{node: "file.txt", windows: true, want: true},
		{node: "", windows: false, want: false},
		{node: ".", windows: false, want: false},
		{node: "..", windows: false, want: false},
		{node: "a/b", windows: false, want: false},
		{node: "a\x00b", windows: false, want: false},
		{node: `a\b`, windows: false, want: true},
		{node: `a\b`, windows: true, want: false},
		{node: `..\escape`, windows: true, want: false},
		{node: `C:\evil`, windows: true, want: false},
		{node: "C:evil", windows: true, want: false},
		{node: "a:b", windows: false, want: true},
		{node: "a:b", windows: true, want: false},
	}
	for _, tc := range tests {
		if got := isValidNodeName(tc.node, tc.windows); got != tc.want {
			t.Errorf("isValidNodeName(%q, windows=%t) = %t, want %t", tc.node, tc.windows, got, tc.want)
		}
	}
}

// TestLoadAction_OutputDirectoryFormat checks that LoadAction records each
// output_directory_format.
func TestLoadAction_OutputDirectoryFormat(t *testing.T) {
	for _, tc := range []struct {
		name   string
		format repb.Command_OutputDirectoryFormat
	}{
		{name: "tree_only", format: repb.Command_TREE_ONLY},
		{name: "directory_only", format: repb.Command_DIRECTORY_ONLY},
		{name: "tree_and_directory", format: repb.Command_TREE_AND_DIRECTORY},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Store an action whose Command sets the format.
			cas := newCAS(t)
			b := &inputRootBuilder{t: t, cas: cas}
			actionDigest := uploadAction(t, cas, &repb.Command{
				Arguments:             []string{"/bin/true"},
				OutputDirectoryFormat: tc.format,
			}, b.dir(nil, nil))

			// Load it, and check the recorded format.
			ka, err := LoadAction(digest.SHA256, actionDigest, cas)
			if err != nil {
				t.Fatalf("LoadAction: %v", err)
			}
			if got, want := ka.OutputDirectoryFormat, tc.format; got != want {
				t.Errorf("OutputDirectoryFormat = %v, want %v", got, want)
			}
		})
	}
}

// TestLoadAction_UnknownOutputDirectoryFormatIsTreeOnly checks that LoadAction
// records an output_directory_format that it doesn't know as TREE_ONLY.
func TestLoadAction_UnknownOutputDirectoryFormatIsTreeOnly(t *testing.T) {
	// Store an action whose Command sets an undefined format.
	cas := newCAS(t)
	b := &inputRootBuilder{t: t, cas: cas}
	actionDigest := uploadAction(t, cas, &repb.Command{
		Arguments:             []string{"/bin/true"},
		OutputDirectoryFormat: 99,
	}, b.dir(nil, nil))

	// Load it, and check that it asks for a Tree only.
	ka, err := LoadAction(digest.SHA256, actionDigest, cas)
	if err != nil {
		t.Fatalf("LoadAction: %v", err)
	}
	if got, want := ka.OutputDirectoryFormat, repb.Command_TREE_ONLY; got != want {
		t.Errorf("OutputDirectoryFormat = %v, want %v", got, want)
	}
}

// TestLoadAction_InputRootAbsolutePath checks that LoadAction reads a single
// non-empty, NUL-free InputRootAbsolutePath (including Windows paths).
func TestLoadAction_InputRootAbsolutePath(t *testing.T) {
	for _, tc := range []struct {
		name    string
		values  []string // values of the property; none leaves it unset
		want    string   // Action.InputRootAbsolutePath
		wantEff string   // Action.EffectiveInputRootAbsolutePath()
		wantErr bool
	}{
		{name: "unset", wantEff: "/mnt"},
		{name: "absolute_clean_path", values: []string{"/build/work"}, want: "/build/work", wantEff: "/build/work"},
		{name: "windows_path", values: []string{`C:\b\f\w`}, want: `C:\b\f\w`, wantEff: `C:\b\f\w`},
		{name: "empty_value", values: []string{""}, wantErr: true},
		{name: "nul_byte", values: []string{"/build\x00/work"}, wantErr: true},
		{name: "multiple_values", values: []string{"/a", "/b"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Store an action whose platform sets the property to the values.
			// REAPI allows a property name to repeat.
			platform := &repb.Platform{}
			for _, v := range tc.values {
				platform.Properties = append(platform.Properties, &repb.Platform_Property{Name: "InputRootAbsolutePath", Value: v})
			}
			cas := newCAS(t)
			b := &inputRootBuilder{t: t, cas: cas}
			actionDigest := uploadAction(t, cas, &repb.Command{
				Arguments: []string{"/bin/true"},
				Platform:  platform, //nolint:staticcheck // LoadAction falls back to it for clients older than REAPI v2.2.
			}, b.dir(nil, nil))

			// Load it, and check the error or the path.
			ka, err := LoadAction(digest.SHA256, actionDigest, cas)
			if tc.wantErr {
				if _, ok := errors.AsType[*InvalidActionError](err); !ok {
					t.Errorf("LoadAction: err = %v, want an *InvalidActionError", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadAction: %v", err)
			}
			if got, want := ka.InputRootAbsolutePath, tc.want; got != want {
				t.Errorf("InputRootAbsolutePath = %q, want %q", got, want)
			}
			if got, want := ka.EffectiveInputRootAbsolutePath(), tc.wantEff; got != want {
				t.Errorf("EffectiveInputRootAbsolutePath() = %q, want %q", got, want)
			}
		})
	}
}

// TestLoadActionMetadata_DefersInputTree checks that LoadActionMetadata
// leaves InputTrie nil, that LoadInputTree then loads the tree and populates
// Action.Outputs, and that a second LoadInputTree call keeps that tree.
func TestLoadActionMetadata_DefersInputTree(t *testing.T) {
	// Store an action with an output in a subdirectory.
	cas := newCAS(t)
	b := &inputRootBuilder{t: t, cas: cas}
	rootDigest := b.dir(nil, []*repb.DirectoryNode{{Name: "gen", Digest: b.dir(nil, nil)}})
	actionDigest := uploadAction(t, cas, &repb.Command{
		Arguments:   []string{"compile"},
		OutputPaths: []string{"gen/foo.o"},
	}, rootDigest)

	// Load the action without its input tree.
	ka, err := LoadActionMetadata(digest.SHA256, actionDigest, cas)
	if err != nil {
		t.Fatalf("LoadActionMetadata: %v", err)
	}
	if ka.InputTrie != nil {
		t.Fatal("LoadActionMetadata set InputTrie, want nil")
	}

	// Load the input tree and check that the output is recorded in Action.Outputs.
	if err := ka.LoadInputTree(cas, nil); err != nil {
		t.Fatalf("LoadInputTree: %v", err)
	}
	trie := ka.InputTrie
	outs := findOutputs(t, ka, "gen/")
	if got, want := len(outs), 1; got != want {
		t.Fatalf("gen/ has %d outputs, want %d", got, want)
	}
	if got, want := outs[0].Name, "foo.o"; got != want {
		t.Errorf("output name = %q, want %q", got, want)
	}

	// Load it again, which keeps the loaded tree.
	if err := ka.LoadInputTree(cas, nil); err != nil {
		t.Fatalf("second LoadInputTree: %v", err)
	}
	if ka.InputTrie != trie {
		t.Error("second LoadInputTree replaced InputTrie")
	}
}

// TestLoadInputTree_Errors checks that LoadActionMetadata accepts an action
// whose input tree or output paths are invalid, and that every LoadInputTree
// call rejects it and leaves InputTrie and Outputs nil: a failed call must
// not let the next one skip the checks.
func TestLoadInputTree_Errors(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  *repb.Command
		// missingRoot leaves the input root out of the CAS.
		missingRoot bool
		// missingFile adds a file to the input root whose content isn't in
		// the CAS.
		missingFile bool
	}{
		{name: "working_dir_not_in_input_root", cmd: &repb.Command{Arguments: []string{"compile"}, WorkingDirectory: "src"}},
		{name: "output_escapes_input_root", cmd: &repb.Command{Arguments: []string{"compile"}, OutputPaths: []string{"../escape.out"}}},
		{name: "unsorted_outputs", cmd: &repb.Command{Arguments: []string{"compile"}, OutputPaths: []string{"b.o", "a.o"}}},
		{name: "missing_input_root", cmd: &repb.Command{Arguments: []string{"compile"}}, missingRoot: true},
		{name: "missing_input_file", cmd: &repb.Command{Arguments: []string{"compile"}}, missingFile: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Store the action, and its input root unless the test case
			// leaves it out.
			cas := newCAS(t)
			b := &inputRootBuilder{t: t, cas: cas}
			rootDigest := b.dir([]string{"main.go"}, nil)
			switch {
			case tc.missingRoot:
				d, err := digest.SHA256.FromMessage(&repb.Directory{Directories: []*repb.DirectoryNode{{Name: "sub", Digest: rootDigest}}})
				if err != nil {
					t.Fatalf("FromMessage: %v", err)
				}
				rootDigest = d.Proto()
			case tc.missingFile:
				rootDigest = putProto(t, cas, &repb.Directory{Files: []*repb.FileNode{{Name: "gone.go", Digest: digest.SHA256.FromBytes([]byte("gone")).Proto()}}})
			}
			actionDigest := uploadAction(t, cas, tc.cmd, rootDigest)

			// Load the action without its input tree.
			ka, err := LoadActionMetadata(digest.SHA256, actionDigest, cas)
			if err != nil {
				t.Fatalf("LoadActionMetadata: %v", err)
			}

			// Check that loading the input tree fails every time.
			for i := range 2 {
				err := ka.LoadInputTree(cas, nil)
				if tc.missingRoot || tc.missingFile {
					if _, ok := errors.AsType[*blobstore.MissingBlobsError](err); !ok {
						t.Errorf("LoadInputTree call %d: err = %v, want a *blobstore.MissingBlobsError", i+1, err)
					}
				} else if _, ok := errors.AsType[*InvalidActionError](err); !ok {
					t.Errorf("LoadInputTree call %d: err = %v, want an *InvalidActionError", i+1, err)
				}
				if ka.InputTrie != nil {
					t.Errorf("LoadInputTree call %d set InputTrie, want nil", i+1)
				}
				if ka.Outputs != nil {
					t.Errorf("LoadInputTree call %d set Outputs to %v, want nil", i+1, ka.Outputs)
				}
			}
		})
	}
}

// TestLoadActionMetadata_RejectsEmptyArguments checks that LoadActionMetadata
// rejects commands with no arguments or an empty first argument.
func TestLoadActionMetadata_RejectsEmptyArguments(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		wantMsg string
	}{
		{name: "no_arguments", args: nil, wantMsg: "command has no arguments"},
		{name: "empty_first_argument", args: []string{"", "arg"}, wantMsg: "command first argument must not be empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Store an action with the invalid command arguments.
			cas := newCAS(t)
			rootDigest := putProto(t, cas, &repb.Directory{})
			actionDigest := uploadAction(t, cas, &repb.Command{Arguments: tc.args}, rootDigest)

			// Verify LoadActionMetadata rejects it as an invalid action.
			_, err := LoadActionMetadata(digest.SHA256, actionDigest, cas)
			if _, ok := errors.AsType[*InvalidActionError](err); !ok {
				t.Fatalf("LoadActionMetadata: err = %T (%v), want *InvalidActionError", err, err)
			}
			if got := err.Error(); !strings.Contains(got, tc.wantMsg) {
				t.Errorf("LoadActionMetadata: err = %q, want it to contain %q", got, tc.wantMsg)
			}
		})
	}
}
