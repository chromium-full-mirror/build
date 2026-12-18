// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs_test

import (
	mathrand "math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

// statBenchTree creates a Chromium-like tree of source files and generated
// headers in out/siso/gen under a temporary exec root, and returns the root
// and the files in the order a build would stat them: a skewed mix in which
// common headers come up far more often than others.
func statBenchTree(tb testing.TB) (string, []path.Path) {
	tb.Helper()
	dir, err := filepath.EvalSymlinks(tb.TempDir())
	if err != nil {
		tb.Fatal(err)
	}
	root := filepath.Join(dir, "chromium", "src")
	rng := mathrand.New(mathrand.NewPCG(1, 2))
	words := []string{
		"base", "blink", "browser", "cc", "chrome", "common", "components",
		"content", "core", "frame", "gpu", "layout", "media", "mojom",
		"net", "public", "renderer", "services", "third_party", "ui",
		"url", "v8", "views", "viz",
	}
	var dirs []string
	for range 400 {
		depth := 2 + rng.IntN(6)
		elems := make([]string, depth)
		for i := range elems {
			elems[i] = words[rng.IntN(len(words))]
		}
		d := strings.Join(elems, "/")
		dirs = append(dirs, d, "out/siso/gen/"+d)
	}
	var files []path.Path
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			tb.Fatal(err)
		}
		for i := range 10 + rng.IntN(100) {
			f := d + "/" + words[rng.IntN(len(words))] + "_" + words[rng.IntN(len(words))] + strings.Repeat("x", i%7) + ".h"
			if err := os.WriteFile(filepath.Join(root, f), nil, 0o644); err != nil {
				tb.Fatal(err)
			}
			files = append(files, path.Path(f))
		}
	}
	order := make([]path.Path, 1<<16)
	hot := files[:len(files)/20]
	for i := range order {
		if rng.IntN(2) == 0 {
			order[i] = hot[rng.IntN(len(hot))]
		} else {
			order[i] = files[rng.IntN(len(files))]
		}
	}
	return root, order
}

// BenchmarkStatTree measures Stat of files that hashfs already knows, as
// builds stat the inputs of every step. Run it with -cpu 1,8 to see the
// cost of concurrent readers.
func BenchmarkStatTree(b *testing.B) {
	ctx := b.Context()
	root, order := statBenchTree(b)
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		b.Fatal(err)
	}
	defer hfs.Close(ctx)
	for _, f := range order {
		if _, err := hfs.Stat(ctx, root, f); err != nil {
			b.Fatal(err)
		}
	}
	b.Run("hit", func(b *testing.B) {
		var next atomic.Uint32
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			i := int(next.Add(7919))
			for pb.Next() {
				i++
				f := order[i%len(order)]
				if _, err := hfs.Stat(ctx, root, f); err != nil {
					b.Error(err)
					return
				}
			}
		})
	})
}

// BenchmarkAppendEntriesTree measures AppendEntries of 2000 known inputs of
// a Chromium-like tree, as builds collect the input tree of every action.
func BenchmarkAppendEntriesTree(b *testing.B) {
	ctx := b.Context()
	root, order := statBenchTree(b)
	inputs := slices.Compact(slices.Sorted(slices.Values(order[:3000])))[:2000]
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		b.Fatal(err)
	}
	defer hfs.Close(ctx)
	if _, err := hfs.AppendEntries(ctx, nil, root, inputs); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		var ents []merkletree.Entry
		for pb.Next() {
			var err error
			ents, err = hfs.AppendEntries(ctx, ents[:0], root, inputs)
			if err != nil || len(ents) != len(inputs) {
				b.Errorf("AppendEntries = %d entries, %v; want %d, nil", len(ents), err, len(inputs))
				return
			}
		}
	})
}

// BenchmarkFlushTree measures Flush of 2000 inputs of a Chromium-like tree
// that are on the local disk, as builds flush the inputs of every local
// step.
func BenchmarkFlushTree(b *testing.B) {
	ctx := b.Context()
	root, order := statBenchTree(b)
	inputs := slices.Compact(slices.Sorted(slices.Values(order[:3000])))[:2000]
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		b.Fatal(err)
	}
	defer hfs.Close(ctx)
	if _, err := hfs.AppendEntries(ctx, nil, root, inputs); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if err := hfs.Flush(ctx, root, inputs); err != nil {
				b.Error(err)
				return
			}
		}
	})
}
