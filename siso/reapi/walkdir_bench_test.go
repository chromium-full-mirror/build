// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package reapi_test

import (
	"fmt"
	"testing"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/reapi/merkletree"
	"go.chromium.org/build/siso/reapi/reapitest"
)

func buildBenchTree(b *testing.B, cl *reapi.Client, nTop, nSub, nFiles int) digest.Digest {
	b.Helper()
	ctx := b.Context()
	ds := blob.NewStore()
	tree := merkletree.New(digest.SHA256, ds)
	for i := range nTop {
		for j := range nSub {
			for k := range nFiles {
				name := fmt.Sprintf("frameworks/base/pkg%02d/sub%02d/file%02d.h", i, j, k)
				if err := tree.Set(merkletree.Entry{
					Name: path.Path(name),
					Data: blob.FromBytes(digest.SHA256, name, fmt.Appendf(nil, "%d-%d-%d", i, j, k)),
				}); err != nil {
					b.Fatal(err)
				}
			}
		}
	}
	d, err := tree.Build(ctx)
	if err != nil {
		b.Fatal(err)
	}
	if _, err := cl.UploadAll(ctx, ds); err != nil {
		b.Fatal(err)
	}
	return d
}

// BenchmarkWalkDirCached measures WalkDir when all directories hit walkdirCache
// (exercises cachedTreeIter and WalkDir subdir name joining).
func BenchmarkWalkDirCached(b *testing.B) {
	ctx := b.Context()
	cl := reapitest.NewWithOption(ctx, b, &reapitest.Fake{}, reapi.Option{
		WalkDirStream: true,
	})
	d := buildBenchTree(b, cl, 20, 10, 5) // ~223 directories, 1000 files
	// Warm the cache.
	var count int
	if err := cl.WalkDir(ctx, d, func(string, digest.Digest, *rpb.Directory) error {
		count++
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		n := 0
		if err := cl.WalkDir(ctx, d, func(string, digest.Digest, *rpb.Directory) error {
			n++
			return nil
		}); err != nil {
			b.Fatal(err)
		}
		if n != count {
			b.Fatalf("visited %d dirs; want %d", n, count)
		}
	}
}

// BenchmarkWalkDirStreamCold measures WalkDir through getTreeIter when
// walkdirCache is empty at the start of each walk (exercises getTreeIter
// maps/slices and WalkDir subdir joining). A 1-byte walkdirCache keeps
// no directory.
func BenchmarkWalkDirStreamCold(b *testing.B) {
	ctx := b.Context()
	cl := reapitest.NewWithOption(ctx, b, &reapitest.Fake{}, reapi.Option{
		WalkDirStream:     true,
		WalkDirCacheBytes: 1,
	})
	d := buildBenchTree(b, cl, 10, 10, 5) // ~113 directories, 500 files
	var count int
	if err := cl.WalkDir(ctx, d, func(string, digest.Digest, *rpb.Directory) error {
		count++
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		n := 0
		if err := cl.WalkDir(ctx, d, func(string, digest.Digest, *rpb.Directory) error {
			n++
			return nil
		}); err != nil {
			b.Fatal(err)
		}
		if n != count {
			b.Fatalf("visited %d dirs; want %d", n, count)
		}
	}
}
