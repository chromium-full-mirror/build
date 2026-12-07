// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package model

import (
	"fmt"
	"log/slog"
	"testing"

	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
)

// BenchmarkTreeToTrieCachedDirectory measures loading an input tree whose
// only directory, with 8192 files, is in the DirectoryCache.
func BenchmarkTreeToTrieCachedDirectory(b *testing.B) {
	const fileCount = 8192

	// Keep blobstore.New's log line out of the benchmark output, where it
	// would break benchstat's parsing.
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	b.Cleanup(func() { slog.SetDefault(prevLogger) })

	// Store a directory whose files all have the same contents.
	cas, err := blobstore.New(b.Context(), b.TempDir())
	if err != nil {
		b.Fatalf("blobstore.New: %v", err)
	}
	fileDigest, err := cas.Put(digest.SHA256, []byte("shared benchmark contents"))
	if err != nil {
		b.Fatalf("cas.Put: %v", err)
	}
	dir := &repb.Directory{Files: make([]*repb.FileNode, 0, fileCount)}
	for i := range fileCount {
		dir.Files = append(dir.Files, &repb.FileNode{
			Name:   fmt.Sprintf("input-%05d.h", i),
			Digest: fileDigest.Proto(),
		})
	}
	dirData, err := proto.Marshal(dir)
	if err != nil {
		b.Fatalf("proto.Marshal: %v", err)
	}
	rootDigest, err := cas.Put(digest.SHA256, dirData)
	if err != nil {
		b.Fatalf("cas.Put: %v", err)
	}

	// Load the tree once to fill the cache.
	cache := NewDirectoryCache()
	if _, err := treeToTrie(cas, digest.SHA256, rootDigest, cache); err != nil {
		b.Fatalf("treeToTrie: %v", err)
	}

	// Load the tree from the cache.
	b.ReportAllocs()
	for b.Loop() {
		if _, err := treeToTrie(cas, digest.SHA256, rootDigest, cache); err != nil {
			b.Fatalf("treeToTrie: %v", err)
		}
	}
}
