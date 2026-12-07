// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package upstreamexec

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	iradix "github.com/hashicorp/go-immutable-radix/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution/model"
)

// makeAction constructs a minimally-populated *model.Action with the given
// action/command digests and an input trie containing the provided
// directories.
func makeAction(actionD, cmdD digest.Digest, dirs []*model.KajiyaDirectory) *model.Action {
	tx := iradix.New[*model.KajiyaDirectory]().Txn()
	for i, d := range dirs {
		// Synthetic path keys; the tests don't care about the keys, only the
		// values.
		key := []byte("./d" + string(rune('a'+i)) + "/")
		tx.Insert(key, d)
	}
	return &model.Action{
		Fn:            digest.SHA256,
		ActionDigest:  actionD,
		CommandDigest: cmdD,
		InputTrie:     tx.Commit(),
	}
}

// parseFn resolves a digest function by name.
func parseFn(t *testing.T, name string) digest.Function {
	t.Helper()
	fn, err := digest.ParseFunction(name)
	if err != nil {
		t.Fatalf("ParseFunction(%q): %v", name, err)
	}
	return fn
}

// treeSpec describes a directory tree that buildTreeUnder stores under a
// digest function. Its entries must be sorted by name, so that the trees
// built under two functions differ only in their digests.
type treeSpec struct {
	files    []specFile
	symlinks []specLink
	dirs     []specSubdir
}

// specFile is a file in a treeSpec.
type specFile struct {
	name    string
	content string
	props   *repb.NodeProperties
}

// specLink is a symlink in a treeSpec.
type specLink struct{ name, target string }

// specSubdir is a subdirectory in a treeSpec.
type specSubdir struct {
	name string
	spec treeSpec
}

// buildTreeUnder stores every blob of spec in the CAS under fn and returns
// the digest of the root Directory under fn.
func buildTreeUnder(t *testing.T, cas *blobstore.ContentAddressableStorage, fn digest.Function, spec treeSpec) digest.Digest {
	t.Helper()

	// Store the files and subdirectories, and collect the Directory.
	dir := &repb.Directory{}
	for _, f := range spec.files {
		d, err := cas.Put(fn, []byte(f.content))
		if err != nil {
			t.Fatalf("put file %q: %v", f.name, err)
		}
		dir.Files = append(dir.Files, &repb.FileNode{Name: f.name, Digest: d.Proto(), NodeProperties: f.props})
	}
	for _, d := range spec.dirs {
		sub := buildTreeUnder(t, cas, fn, d.spec)
		dir.Directories = append(dir.Directories, &repb.DirectoryNode{Name: d.name, Digest: sub.Proto()})
	}
	for _, l := range spec.symlinks {
		dir.Symlinks = append(dir.Symlinks, &repb.SymlinkNode{Name: l.name, Target: l.target})
	}

	// Store the Directory.
	b, err := proto.Marshal(dir)
	if err != nil {
		t.Fatalf("marshal dir: %v", err)
	}
	d, err := cas.Put(fn, b)
	if err != nil {
		t.Fatalf("put dir: %v", err)
	}
	return d
}

// forget makes m forget the translation for k. Benchmarks use it to make
// translateDirectory translate a directory again.
func (m *dirTranslationMemo) forget(k dirTranslationKey) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.cur, k)
	delete(m.prev, k)
}

// TestTranslateDirectory translates trees of various shapes from SHA-256 to
// GITSHA1 and compares the result with the same tree built under GITSHA1.
func TestTranslateDirectory(t *testing.T) {
	sharedSub := treeSpec{files: []specFile{{name: "s.txt", content: "shared"}}}
	for _, tc := range []struct {
		name string
		spec treeSpec
	}{
		{name: "empty_root", spec: treeSpec{}},
		{name: "flat_files", spec: treeSpec{files: []specFile{
			{name: "a.txt", content: "aaa"},
			{name: "b.txt", content: "bbb"},
		}}},
		{name: "nested", spec: treeSpec{
			files: []specFile{{name: "top.txt", content: "top"}},
			dirs: []specSubdir{{name: "sub", spec: treeSpec{
				files: []specFile{{name: "deep.txt", content: "deep"}},
				dirs:  []specSubdir{{name: "deeper", spec: treeSpec{files: []specFile{{name: "x", content: "x"}}}}},
			}}},
		}},
		{name: "shared_subtree", spec: treeSpec{dirs: []specSubdir{
			{name: "a", spec: sharedSub},
			{name: "b", spec: sharedSub},
		}}},
		{name: "symlinks", spec: treeSpec{
			files:    []specFile{{name: "f", content: "f"}},
			symlinks: []specLink{{name: "l", target: "../f"}},
		}},
		{name: "node_properties_preserved", spec: treeSpec{files: []specFile{{
			name:    "p.txt",
			content: "props",
			props: &repb.NodeProperties{Properties: []*repb.NodeProperty{
				{Name: "MTime", Value: "2026-01-01T00:00:00Z"},
			}},
		}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Translate the tree.
			cas := newMultiFnCAS(t)
			gitFn := gitFn(t)
			e := &Executor{cas: cas}
			src := buildTreeUnder(t, cas, digest.SHA256, tc.spec)
			got, err := e.translateDirectory(digest.SHA256, src, gitFn)
			if err != nil {
				t.Fatalf("translateDirectory: %v", err)
			}

			// Compare it with the tree built under GITSHA1.
			if want := buildTreeUnder(t, cas, gitFn, tc.spec); got != want {
				t.Errorf("translated root = %s, want natively built %s", got, want)
			}
			if !cas.Has(gitFn, got) {
				t.Errorf("translated root %s not present in CAS under gitsha1", got)
			}
		})
	}
}

// TestTranslateDirectory_MemoSkipsSubtree checks that translateDirectory
// answers from its memo without reading the source tree: after one
// translation, the source root can disappear and the same Executor still
// translates it, while a fresh Executor fails.
func TestTranslateDirectory_MemoSkipsSubtree(t *testing.T) {
	// Translate a tree.
	cas := newMultiFnCAS(t)
	gitFn := gitFn(t)
	e := &Executor{cas: cas}
	spec := treeSpec{
		files: []specFile{{name: "a.txt", content: "aaa"}},
		dirs:  []specSubdir{{name: "sub", spec: treeSpec{files: []specFile{{name: "b.txt", content: "bbb"}}}}},
	}
	src := buildTreeUnder(t, cas, digest.SHA256, spec)
	first, err := e.translateDirectory(digest.SHA256, src, gitFn)
	if err != nil {
		t.Fatalf("first translateDirectory: %v", err)
	}

	// Delete the source root and translate it again.
	if err := cas.Delete(digest.SHA256, src); err != nil {
		t.Fatalf("delete source root: %v", err)
	}
	second, err := e.translateDirectory(digest.SHA256, src, gitFn)
	if err != nil {
		t.Fatalf("second translateDirectory: %v", err)
	}
	if got, want := second, first; got != want {
		t.Errorf("memoized translation = %s, want %s", got, want)
	}

	// Check that an Executor without the memo needs the source root.
	e2 := &Executor{cas: cas}
	if _, err := e2.translateDirectory(digest.SHA256, src, gitFn); err == nil {
		t.Errorf("fresh executor translated without the source blob; want error")
	}
}

// TestDirTranslationMemo_Rotation checks that dirTranslationMemo keeps an
// entry that is looked up after a rotation, and forgets an entry that isn't
// looked up for two rotations.
func TestDirTranslationMemo_Rotation(t *testing.T) {
	// Remember two entries and fill the memo until it rotates.
	var m dirTranslationMemo
	gitFn := gitFn(t)
	key := func(name string) dirTranslationKey {
		return dirTranslationKey{digest.SHA256, gitFn, digest.Digest{Hash: name, SizeBytes: 1}}
	}
	val := digest.Digest{Hash: "translated", SizeBytes: 1}
	m.store(key("hot"), val)
	m.store(key("cold"), val)
	for i := range dirTranslationLimit - 2 {
		m.store(key("fill-a-"+strconv.Itoa(i)), val)
	}
	if m.cur != nil || len(m.prev) != dirTranslationLimit {
		t.Fatalf("memo didn't rotate after %d entries: len(cur) = %d, len(prev) = %d", dirTranslationLimit, len(m.cur), len(m.prev))
	}

	// Look up one entry, and fill the memo until it rotates again.
	if _, ok := m.load(key("hot")); !ok {
		t.Fatalf("load(hot) after one rotation: miss, want hit")
	}
	for i := range dirTranslationLimit - 1 {
		m.store(key("fill-b-"+strconv.Itoa(i)), val)
	}

	// Check that the memo has only the entry that was looked up.
	if _, ok := m.load(key("hot")); !ok {
		t.Errorf("load(hot) after two rotations: miss, want hit")
	}
	if _, ok := m.load(key("cold")); ok {
		t.Errorf("load(cold) after two rotations: hit, want miss")
	}
}

// TestCollectTranslatedInputDigests checks that collectTranslatedInputDigests
// returns the forwarded Action and Command and the GITSHA1 digests of every
// directory and file of a SHA-256 input tree, each once, without the empty
// digest and the client's Action and Command.
func TestCollectTranslatedInputDigests(t *testing.T) {
	// Build an input tree with a duplicate file and an empty one.
	cas := newMultiFnCAS(t)
	gitFn := gitFn(t)
	e := &Executor{cas: cas}
	subSpec := treeSpec{files: []specFile{{name: "b.txt", content: "file-b"}}}
	rootSpec := treeSpec{
		files: []specFile{{name: "a.txt", content: "file-a"}},
		dirs:  []specSubdir{{name: "sub", spec: subSpec}},
	}
	rootKD := &model.KajiyaDirectory{
		Digest: buildTreeUnder(t, cas, digest.SHA256, rootSpec),
		Files: []model.KajiyaFile{
			{Name: "a.txt", Digest: digest.SHA256.FromBytes([]byte("file-a"))},
			{Name: "a-copy.txt", Digest: digest.SHA256.FromBytes([]byte("file-a"))},
			{Name: "empty", Digest: digest.SHA256.Empty()},
		},
	}
	subKD := &model.KajiyaDirectory{
		Digest: buildTreeUnder(t, cas, digest.SHA256, subSpec),
		Files:  []model.KajiyaFile{{Name: "b.txt", Digest: digest.SHA256.FromBytes([]byte("file-b"))}},
	}
	action := makeAction(digest.SHA256.FromBytes([]byte("action")), digest.SHA256.FromBytes([]byte("cmd")),
		[]*model.KajiyaDirectory{rootKD, subKD})
	fwd := &model.Action{
		Fn:            gitFn,
		ActionDigest:  gitFn.FromBytes([]byte("forwarded action")),
		CommandDigest: gitFn.FromBytes([]byte("forwarded cmd")),
	}

	// Collect its digests under GITSHA1.
	got, err := e.collectTranslatedInputDigests(action, fwd)
	if err != nil {
		t.Fatalf("collectTranslatedInputDigests: %v", err)
	}

	// Compare them with those of the tree built under GITSHA1.
	count := make(map[digest.Digest]int, len(got))
	for _, d := range got {
		count[d]++
	}
	want := []digest.Digest{
		fwd.ActionDigest,
		fwd.CommandDigest,
		buildTreeUnder(t, cas, gitFn, rootSpec),
		buildTreeUnder(t, cas, gitFn, subSpec),
		gitFn.FromBytes([]byte("file-a")),
		gitFn.FromBytes([]byte("file-b")),
	}
	for _, d := range want {
		if got, want := count[d], 1; got != want {
			t.Errorf("digest %v occurs %d times, want %d", d, got, want)
		}
	}
	if got, want := len(got), len(want); got != want {
		t.Errorf("collectTranslatedInputDigests returned %d digests, want %d", got, want)
	}
}

// plantCyclicDirs writes a cycle of Directory blobs (hashes[0] -> hashes[1] ->
// ... -> hashes[0]) directly into cas under fn so cas.Directory reads them
// without failing size or digest checks, and returns hashes[0]'s digest.
func plantCyclicDirs(t *testing.T, cas *blobstore.ContentAddressableStorage, fn digest.Function, hashes ...string) digest.Digest {
	t.Helper()
	if len(hashes) == 0 {
		t.Fatal("plantCyclicDirs requires at least one hash")
	}

	// Marshal once with a single-byte varint size to learn the fixed-point byte length.
	marshalDir := func(targetHash string, size int64) []byte {
		b, err := proto.Marshal(&repb.Directory{
			Directories: []*repb.DirectoryNode{{
				Name:   "sub",
				Digest: &repb.Digest{Hash: targetHash, SizeBytes: size},
			}},
		})
		if err != nil {
			t.Fatalf("marshal cyclic dir: %v", err)
		}
		return b
	}
	size := int64(len(marshalDir(hashes[0], 1)))

	// Write each directory blob at its forged digest path.
	for i, h := range hashes {
		next := hashes[(i+1)%len(hashes)]
		b := marshalDir(next, size)
		if int64(len(b)) != size {
			t.Fatalf("cyclic dir %d encoded size = %d, want %d", i, len(b), size)
		}
		p := cas.Path(fn, digest.Digest{Hash: h, SizeBytes: size})
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir for cyclic dir: %v", err)
		}
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatalf("write cyclic dir: %v", err)
		}
	}
	return digest.Digest{Hash: hashes[0], SizeBytes: size}
}

// assertCycleError checks that err is non-nil and reports a directory cycle.
func assertCycleError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("got nil error, want directory cycle error")
	}
	if !strings.Contains(err.Error(), "directory cycle") {
		t.Fatalf("error = %q, want substring %q", err, "directory cycle")
	}
}

// TestTranslateDirectory_Cycle checks that translateDirectory rejects cyclic
// directory graphs instead of recursing infinitely.
func TestTranslateDirectory_Cycle(t *testing.T) {
	hashA := strings.Repeat("a", 64)
	hashB := strings.Repeat("b", 64)
	for _, tc := range []struct {
		name   string
		hashes []string
	}{
		{name: "self_cycle", hashes: []string{hashA}},
		{name: "mutual_cycle", hashes: []string{hashA, hashB}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cas := newMultiFnCAS(t)
			e := &Executor{cas: cas}
			root := plantCyclicDirs(t, cas, digest.SHA256, tc.hashes...)
			_, err := e.translateDirectory(digest.SHA256, root, gitFn(t))
			assertCycleError(t, err)
		})
	}
}

// TestFinalizeOutputs_TranslatesResult checks that finalizeOutputs translates
// every digest in a SHA-256 result to GITSHA1 for a GITSHA1 client.
func TestFinalizeOutputs_TranslatesResult(t *testing.T) {
	// Build a SHA-256 result with an output file, stdout and an output
	// directory.
	outData := []byte("out-bytes")
	stdoutData := []byte("stdout!")
	dirSpec := treeSpec{files: []specFile{{name: "f.txt", content: "dir-file"}}}
	cas := newMultiFnCAS(t)
	gitFn := gitFn(t)
	e := &Executor{cas: cas}
	outSha := putBlob(t, cas, outData)
	stdoutSha := putBlob(t, cas, stdoutData)
	srcRoot := buildTreeUnder(t, cas, digest.SHA256, dirSpec)
	ar := &repb.ActionResult{
		OutputFiles:  []*repb.OutputFile{{Path: "out.txt", Digest: outSha.Proto()}},
		StdoutDigest: stdoutSha.Proto(),
		OutputDirectories: []*repb.OutputDirectory{
			{Path: "outdir", RootDirectoryDigest: srcRoot.Proto()},
		},
		ExitCode: 3,
	}

	// Finalize it for a GITSHA1 client.
	if err := e.finalizeOutputs(digest.SHA256, gitFn, ar, make(digestMemo)); err != nil {
		t.Fatalf("finalizeOutputs: %v", err)
	}

	// Check the output file, stdout, stderr and the exit code.
	if got, want := ar.OutputFiles[0].Digest.GetHash(), gitFn.FromBytes(outData).Hash; got != want {
		t.Errorf("output file digest = %s, want gitsha1 %s", got, want)
	}
	if got, want := ar.StdoutDigest.GetHash(), gitFn.FromBytes(stdoutData).Hash; got != want {
		t.Errorf("stdout digest = %s, want gitsha1 %s", got, want)
	}
	if ar.StderrDigest != nil {
		t.Errorf("stderr digest = %v, want nil", ar.StderrDigest)
	}
	if got, want := ar.ExitCode, int32(3); got != want {
		t.Errorf("exit code = %d, want %d", got, want)
	}

	// Check that both digests of the output directory are under GITSHA1 and
	// match the tree built under GITSHA1.
	od := ar.OutputDirectories[0]
	wantRoot := buildTreeUnder(t, cas, gitFn, dirSpec)
	gotRoot, err := gitFn.FromProto(od.RootDirectoryDigest)
	if err != nil {
		t.Fatalf("root digest: %v", err)
	}
	if got, want := gotRoot, wantRoot; got != want {
		t.Errorf("RootDirectoryDigest = %s, want %s", got, want)
	}
	td, err := gitFn.FromProto(od.TreeDigest)
	if err != nil {
		t.Fatalf("tree digest: %v", err)
	}
	tree, err := cas.Tree(gitFn, td)
	if err != nil {
		t.Fatalf("read Tree under gitsha1: %v", err)
	}
	treeRoot, err := gitFn.FromMessage(tree.Root)
	if err != nil {
		t.Fatalf("digest tree root: %v", err)
	}
	if got, want := treeRoot, wantRoot; got != want {
		t.Errorf("Tree.Root digest = %s, want %s", got, want)
	}
	if _, _, err := cas.FlattenDirectory(gitFn, gotRoot); err != nil {
		t.Errorf("FlattenDirectory under gitsha1: %v", err)
	}
}

// TestResolveExecFn checks that resolveExecFn keeps a function that the
// upstream supports, picks the first upstream function for another function
// of the local CAS, and rejects a function that the local CAS lacks.
func TestResolveExecFn(t *testing.T) {
	gitFn := gitFn(t)
	e := &Executor{cas: newMultiFnCAS(t), fns: []digest.Function{digest.SHA256}}
	for _, tc := range []struct {
		name     string
		clientFn digest.Function
		want     digest.Function
		wantCode codes.Code
	}{
		{name: "negotiated_passthrough", clientFn: digest.SHA256, want: digest.SHA256},
		{name: "local_only_translates_to_first_negotiated", clientFn: gitFn, want: digest.SHA256},
		{name: "unconfigured_rejected", clientFn: parseFn(t, "md5"), wantCode: codes.InvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := e.resolveExecFn(tc.clientFn)
			if got, want := status.Code(err), tc.wantCode; got != want {
				t.Fatalf("resolveExecFn(%s) error = %v, want code %v", tc.clientFn, err, want)
			}
			if got, want := got, tc.want; got != want {
				t.Errorf("resolveExecFn(%s) = %s, want %s", tc.clientFn, got, want)
			}
		})
	}
}

// TestPrepareUpstreamAction_MatchesNativeAction checks that a SHA-256 action
// translated to GITSHA1 is the action that a GITSHA1 client sends for the same
// Command and inputs, so that both share the upstream's cache entry.
func TestPrepareUpstreamAction_MatchesNativeAction(t *testing.T) {
	// Translate a SHA-256 action to GITSHA1.
	cas := newMultiFnCAS(t)
	gitFn := gitFn(t)
	e := &Executor{cas: cas}
	action := putActionPair(t, cas)
	fwd, _, err := e.prepareUpstreamAction(action, gitFn)
	if err != nil {
		t.Fatalf("prepareUpstreamAction: %v", err)
	}

	// Build the same action under GITSHA1.
	cmdBytes, err := proto.Marshal(&repb.Command{Arguments: []string{"/bin/true"}})
	if err != nil {
		t.Fatalf("marshal Command: %v", err)
	}
	root, err := gitFn.FromMessage(prepareInputRoot(gitFn))
	if err != nil {
		t.Fatalf("digest input root: %v", err)
	}
	want, err := gitFn.FromMessage(&repb.Action{
		CommandDigest:   gitFn.FromBytes(cmdBytes).Proto(),
		InputRootDigest: root.Proto(),
		Timeout:         durationpb.New(90 * time.Second),
		DoNotCache:      true,
		Salt:            []byte("salty"),
	})
	if err != nil {
		t.Fatalf("digest Action: %v", err)
	}
	if got := fwd.ActionDigest; got != want {
		t.Errorf("translated action digest = %s, want the native action's %s", got, want)
	}
}

// TestPrepareUpstreamAction_StableAcrossExecutors checks that two Executors
// over one CAS forward the same translated action, so that a proxy forwards
// the same action after a restart.
func TestPrepareUpstreamAction_StableAcrossExecutors(t *testing.T) {
	// Translate one action with two Executors.
	cas := newMultiFnCAS(t)
	gitFn := gitFn(t)
	action := putActionPair(t, cas)
	e1 := &Executor{cas: cas}
	e2 := &Executor{cas: cas}
	fwd1, _, err := e1.prepareUpstreamAction(action, gitFn)
	if err != nil {
		t.Fatalf("executor 1 prepareUpstreamAction: %v", err)
	}
	fwd2, _, err := e2.prepareUpstreamAction(action, gitFn)
	if err != nil {
		t.Fatalf("executor 2 prepareUpstreamAction: %v", err)
	}

	// Compare the forwarded actions.
	if got, want := fwd2.ActionDigest, fwd1.ActionDigest; got != want {
		t.Errorf("executor 2 forwarded %s, executor 1 %s", got, want)
	}
}

// BenchmarkTranslateDirectory measures translating a tree of 3906
// directories (depth 5, fanout 5) with 5 distinct files each from SHA-256 to
// GITSHA1. Translating a file's digest reads and hashes the file, and from
// the second iteration on the CAS has the translated directories too. The
// sub-benchmarks differ in what the memo holds:
//
//   - memo=empty: Every iteration starts with an empty memo, so it reads and
//     translates every directory.
//   - memo=hit: The memo has the root.
//   - memo=shared_subtree: The benchmark translates a second root that refers
//     to the same subdirectories, and the memo has every directory but that
//     root.
func BenchmarkTranslateDirectory(b *testing.B) {
	// Build the tree, and a second root with one more file.
	cas := newMultiFnCAS(b)
	gitFn := gitFn(b)
	root, _ := buildBenchTree(b, cas, 5, 5, 5)
	rootDir, err := cas.Directory(digest.SHA256, root)
	if err != nil {
		b.Fatalf("read root: %v", err)
	}
	extra, _, err := cas.PutAll(digest.SHA256, []byte("extra file for the shared-subtree case"))
	if err != nil {
		b.Fatalf("put extra file: %v", err)
	}
	rootDir.Files = append(rootDir.Files, &repb.FileNode{Name: "zzz-extra.o", Digest: extra.Proto()})
	root2 := putDir(b, cas, rootDir)

	// Translate them.
	b.Run("memo=empty", func(b *testing.B) {
		for b.Loop() {
			e := &Executor{cas: cas}
			if _, err := e.translateDirectory(digest.SHA256, root, gitFn); err != nil {
				b.Fatalf("translateDirectory: %v", err)
			}
		}
	})
	b.Run("memo=hit", func(b *testing.B) {
		e := &Executor{cas: cas}
		if _, err := e.translateDirectory(digest.SHA256, root, gitFn); err != nil {
			b.Fatalf("translateDirectory: %v", err)
		}
		for b.Loop() {
			if _, err := e.translateDirectory(digest.SHA256, root, gitFn); err != nil {
				b.Fatalf("translateDirectory: %v", err)
			}
		}
	})
	b.Run("memo=shared_subtree", func(b *testing.B) {
		e := &Executor{cas: cas}
		if _, err := e.translateDirectory(digest.SHA256, root, gitFn); err != nil {
			b.Fatalf("translateDirectory: %v", err)
		}
		for b.Loop() {
			e.dirTranslations.forget(dirTranslationKey{digest.SHA256, gitFn, root2})
			if _, err := e.translateDirectory(digest.SHA256, root2, gitFn); err != nil {
				b.Fatalf("translateDirectory: %v", err)
			}
		}
	})
}
