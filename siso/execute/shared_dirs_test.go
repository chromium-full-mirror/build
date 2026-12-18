// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package execute

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

// sharedDirsWorkspace is a workspace with the inputs of compiles that
// share most of their input directories, like the compiles of a
// Chromium build.
type sharedDirsWorkspace struct {
	root       string
	hashFS     *hashfs.HashFS
	dirDigests *merkletree.DirDigests
	// headers are the headers of each library, sorted.
	headers [][]path.Path
	// steps are the compiles.
	steps []*Cmd
}

// newSharedDirsWorkspace creates headersPerLib headers in each of libs
// libraries, in nested directories, a toolchain, a sysroot, and generated
// headers in the build dir, and nSteps compiles in targets of 10 compiles
// that use headers of a few libraries each, mostly the same within a target.
func newSharedDirsWorkspace(tb testing.TB, libs, headersPerLib, nSteps int) *sharedDirsWorkspace {
	tb.Helper()
	if runtime.GOOS == "windows" {
		tb.Skip("symlink not available on windows")
	}
	ctx := tb.Context()
	root, err := filepath.EvalSymlinks(tb.TempDir())
	if err != nil {
		tb.Fatal(err)
	}
	write := func(name string, mode os.FileMode) {
		fname := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(fname, []byte(name), mode); err != nil {
			tb.Fatal(err)
		}
	}
	w := &sharedDirsWorkspace{
		root:       root,
		dirDigests: merkletree.NewDirDigests(32 << 20),
	}
	for l := range libs {
		var headers []path.Path
		top := []string{"base", "third_party", "components", "out/siso/gen"}[l%4]
		for h := range headersPerLib {
			name := fmt.Sprintf("%s/lib%d/include/sub%d/h%d.h", top, l, h%6, h)
			if h%5 == 0 {
				name = fmt.Sprintf("%s/lib%d/h%d.h", top, l, h)
			}
			write(name, 0644)
			headers = append(headers, path.Path(name))
		}
		slices.Sort(headers)
		w.headers = append(w.headers, headers)
	}
	write("tc/bin/clang", 0755)
	if err := os.Symlink("clang", filepath.Join(root, "tc/bin/clang++")); err != nil {
		tb.Fatal(err)
	}
	write("build/sysroot/usr/include/stdio.h", 0644)
	w.hashFS, err = hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { w.hashFS.Close(ctx) })
	if err := w.hashFS.WaitReady(ctx); err != nil {
		tb.Fatal(err)
	}
	rnd := rand.New(rand.NewSource(1))
	var targetHeaders []path.Path
	var targetDirs []path.Path
	for i := range nSteps {
		if i%10 == 0 {
			targetHeaders, targetDirs = nil, []path.Path{"out/siso/gen", "."}
			for range 3 + rnd.Intn(4) {
				l := rnd.Intn(libs)
				// Most compiles include a library's main headers.
				n := max(1, len(w.headers[l])/2)
				if rnd.Intn(3) == 0 {
					n = len(w.headers[l])
				}
				targetHeaders = append(targetHeaders, w.headers[l][:n]...)
				targetDirs = append(targetDirs, path.Path(filepath.Dir(string(w.headers[l][0]))))
			}
		}
		src := fmt.Sprintf("src/t%d/s%d.cc", i/10, i)
		write(src, 0644)
		ins := []path.Path{"tc/bin/clang++", "tc/bin/clang"}
		scanned := append([]path.Path{path.Path(src)}, targetHeaders...)
		if rnd.Intn(4) == 0 {
			l := rnd.Intn(libs)
			scanned = append(scanned, w.headers[l][rnd.Intn(len(w.headers[l]))])
		}
		slices.Sort(scanned)
		ins = append(ins, slices.Compact(scanned)...)
		ins = append(ins, targetDirs...)
		ins = append(ins, "build/sysroot")
		w.steps = append(w.steps, &Cmd{
			ID:              src,
			Args:            []string{"../../tc/bin/clang++", "-c", "../../" + src},
			WorkspaceRoot:   root,
			WorkDir:         "out/siso",
			Pure:            true,
			Inputs:          ins,
			Outputs:         []path.Path{path.Path(fmt.Sprintf("out/siso/obj/s%d.o", i))},
			HashFS:          w.hashFS,
			DirDigests:      w.dirDigests,
			CanonicalizeDir: i%2 == 0,
			TreeInputs:      []merkletree.TreeEntry{{Name: "build/sysroot", Digest: digest.SHA256.FromBytes([]byte("sysroot"))}},
		})
	}
	return w
}

// TestDigestSharedDirs checks that the action digests of compiles that
// share input directories, computed with the cached directory digests,
// are those of a MerkleTree, also after headers change.
func TestDigestSharedDirs(t *testing.T) {
	ctx := t.Context()
	w := newSharedDirsWorkspace(t, 4, 15, 24)
	check := func(round int) []digest.Digest {
		t.Helper()
		var ds []digest.Digest
		for _, c := range w.steps {
			c.actionDigest = digest.Digest{}
			d, err := c.Digest(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			// With a store, Digest builds a MerkleTree.
			c.actionDigest = digest.Digest{}
			want, err := c.Digest(ctx, blob.NewStore())
			if err != nil {
				t.Fatal(err)
			}
			if d != want {
				t.Errorf("round %d: %s: Digest=%s; with a MerkleTree %s", round, c.ID, d, want)
			}
			ds = append(ds, d)
		}
		return ds
	}
	before := check(0)
	// Change headers in two libraries.
	for _, h := range []path.Path{w.headers[0][3], w.headers[2][0], w.headers[2][len(w.headers[2])-1]} {
		if err := w.hashFS.WriteFile(ctx, w.root, h, []byte("changed"), false, time.Now(), nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	after := check(1)
	if slices.Equal(before, after) {
		t.Errorf("no digest changed after changing headers")
	}
	if !slices.Equal(after, check(2)) {
		t.Errorf("digests changed without changes")
	}
	// Verify nil DirDigests falls back to MerkleTree cleanly.
	fallback := w.steps[0].Clone()
	fallback.DirDigests = nil
	fd, err := fallback.Digest(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if fd != after[0] {
		t.Errorf("nil DirDigests Digest = %s; want %s", fd, after[0])
	}
}

// BenchmarkDigestSharedDirs computes the action digests of 500 compiles
// that share most of their input directories, as the cache lookups of
// a build do.
func BenchmarkDigestSharedDirs(b *testing.B) {
	ctx := b.Context()
	w := newSharedDirsWorkspace(b, 40, 120, 500)
	inputs := 0
	for _, c := range w.steps {
		inputs += len(c.Inputs)
		if _, err := c.Digest(ctx, nil); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		for _, c := range w.steps {
			c.actionDigest = digest.Digest{}
			if _, err := c.Digest(ctx, nil); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*inputs), "ns/input")
}
