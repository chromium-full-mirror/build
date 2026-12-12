// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
	"go.chromium.org/build/siso/reapi/reapitest"
)

// benchInputRoot builds an input root with add, which adds files and
// symlinks to it and writes them under dir, and returns a
// reapiTwoPhaseCaching for dir with the input root digest and its number
// of inputs.
func benchInputRoot(b *testing.B, add func(dir string, file func(name string), symlink func(target, name string))) (reapiTwoPhaseCaching, digest.Digest, int) {
	b.Helper()
	ctx := b.Context()
	dir, err := filepath.EvalSymlinks(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	ds := blob.NewStore()
	tree := merkletree.New(digest.SHA256, ds)
	n := 0
	file := func(name string) {
		content := []byte("content " + filepath.Base(name))
		fname := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			b.Fatal(err)
		}
		// A name below a symlink to a directory reaches a file that
		// was already written, with the same content, as the content
		// depends only on the base name.
		if _, err := os.Lstat(fname); err != nil {
			if err := os.WriteFile(fname, content, 0644); err != nil {
				b.Fatal(err)
			}
		}
		if err := tree.Set(merkletree.Entry{Name: path.Path(name), Data: blob.FromBytes(digest.SHA256, name, content)}); err != nil {
			b.Fatal(err)
		}
		n++
	}
	symlink := func(target, name string) {
		fname := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			b.Fatal(err)
		}
		if err := os.Symlink(target, fname); err != nil {
			b.Fatal(err)
		}
		if err := tree.Set(merkletree.Entry{Name: path.Path(name), Target: target}); err != nil {
			b.Fatal(err)
		}
		n++
	}
	add(dir, file, symlink)
	inputRootDigest, err := tree.Build(ctx)
	if err != nil {
		b.Fatal(err)
	}
	reclient := reapitest.New(ctx, b, &reapitest.Fake{})
	if _, err := reclient.UploadAll(ctx, ds); err != nil {
		b.Fatal(err)
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { hashFS.Close(context.WithoutCancel(ctx)) })
	if err := hashFS.WaitReady(ctx); err != nil {
		b.Fatal(err)
	}
	rt := reapiTwoPhaseCaching{b: &Builder{
		path:        NewPath(dir, "out/siso"),
		hashFS:      hashFS,
		reapiclient: reclient,
	}}
	return rt, inputRootDigest, n
}

func benchMatchInputRootCount(b *testing.B, rt reapiTwoPhaseCaching, d digest.Digest, want int) {
	b.Helper()
	ctx := b.Context()
	if got, err := rt.matchInputRootCount(ctx, d); err != nil || got != want {
		b.Fatalf("matchInputRootCount = %d, %v; want %d, nil", got, err, want)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := rt.matchInputRootCount(ctx, d); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkMatchInputRoot matches an input root of 4000 files in 40
// directories against the local files, after a first walk filled the
// directory caches, as for the second and later 2PC candidates. Unlike the
// other benchmarks, it measures matchInputRoot, which also builds the
// input paths, rather than matchInputRootCount.
func BenchmarkMatchInputRoot(b *testing.B) {
	ctx := b.Context()
	rt, inputRootDigest, n := benchInputRoot(b, func(_ string, file func(string), _ func(string, string)) {
		for d := range 40 {
			for f := range 100 {
				file(fmt.Sprintf("frameworks/base/dir%02d/file%03d.h", d, f))
			}
		}
	})
	inputs, err := rt.matchInputRoot(ctx, inputRootDigest)
	if err != nil {
		b.Fatal(err)
	}
	if len(inputs) != n {
		b.Fatalf("matchInputRoot returned %d inputs; want %d", len(inputs), n)
	}
	b.ReportAllocs()
	for b.Loop() {
		_, err := rt.matchInputRoot(ctx, inputRootDigest)
		if err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkMatchInputRootSymlinks counts the inputs of an input root of
// 40 directories, each with 90 files and 10 symlinks to them.
func BenchmarkMatchInputRootSymlinks(b *testing.B) {
	if runtime.GOOS == "windows" {
		b.Skip("uses symlinks")
	}
	rt, d, n := benchInputRoot(b, func(_ string, file func(string), symlink func(string, string)) {
		for d := range 40 {
			for f := range 90 {
				file(fmt.Sprintf("prebuilts/clang/dir%02d/file%03d.h", d, f))
			}
			for f := range 10 {
				symlink(fmt.Sprintf("file%03d.h", f), fmt.Sprintf("prebuilts/clang/dir%02d/link%03d.h", d, f))
			}
		}
	})
	benchMatchInputRootCount(b, rt, d, n)
}

// BenchmarkMatchInputRootSymlinkDir counts the inputs of an input root of
// 40 directories, each with 100 files and a symlink to a directory that
// the input root has as a directory with one file.
func BenchmarkMatchInputRootSymlinkDir(b *testing.B) {
	if runtime.GOOS == "windows" {
		b.Skip("uses symlinks")
	}
	rt, d, n := benchInputRoot(b, func(dir string, file func(string), symlink func(string, string)) {
		file("external/inc/common.h")
		for d := range 40 {
			sub := fmt.Sprintf("external/lib/dir%02d", d)
			for f := range 100 {
				file(fmt.Sprintf("%s/file%03d.h", sub, f))
			}
			if err := os.Symlink("../../inc", filepath.Join(dir, sub, "inc")); err != nil {
				b.Fatal(err)
			}
			file(sub + "/inc/common.h")
		}
	})
	benchMatchInputRootCount(b, rt, d, n)
}
