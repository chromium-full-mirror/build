// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	"fmt"
	"runtime"
	"runtime/metrics"
	"testing"

	"go.chromium.org/build/siso/path"
)

// liveHeap returns the number of heap objects and of scannable heap
// bytes that the value returned by f keeps alive. Call it before other
// allocations of the benchmark: the runtime's count of small pointer-free
// objects lags when their spans are reused.
func liveHeap(f func() any) (objects, scanBytes float64) {
	read := func() (uint64, uint64) {
		s := []metrics.Sample{{Name: "/gc/heap/objects:objects"}, {Name: "/gc/scan/heap:bytes"}}
		metrics.Read(s)
		return s[0].Value.Uint64(), s[1].Value.Uint64()
	}
	runtime.GC()
	o0, b0 := read()
	v := f()
	runtime.GC()
	o1, b1 := read()
	runtime.KeepAlive(v)
	return float64(o1) - float64(o0), float64(b1) - float64(b0)
}

// benchTree returns the paths of nfiles files in a tree like an Android
// out dir: deep paths, many small directories and a few large ones.
func benchTree(nfiles int) []path.Path {
	fnames := make([]path.Path, nfiles)
	for i := range fnames {
		switch i % 4 {
		case 0:
			// a large directory.
			fnames[i] = path.Path(fmt.Sprintf("/src/out/soong/.intermediates/large%d/file%d.o", i%3, i))
		default:
			// small directories of ~4 files.
			fnames[i] = path.Path(fmt.Sprintf("/src/out/soong/.intermediates/pkg%d/sub%d/gen/file%d.java", i/400, i/16, i%4))
		}
	}
	return fnames
}

// newBenchDirectory returns a root directory with the files of fnames.
// The entries are shared, as only the directories are measured.
func newBenchDirectory(b *testing.B, fnames []path.Path) *directory {
	ctx := b.Context()
	root := &directory{isRoot: true}
	e := &entry{}
	for _, fname := range fnames {
		if _, _, err := root.store(ctx, fname, e); err != nil {
			b.Fatal(err)
		}
	}
	return root
}

// BenchmarkDirectoryStore stores files into a fresh directory tree, and
// reports the heap objects and scannable bytes that the tree keeps per
// file, including the directories and their entries.
func BenchmarkDirectoryStore(b *testing.B) {
	fnames := benchTree(100000)
	objects, scan := liveHeap(func() any { return newBenchDirectory(b, fnames) })
	b.ReportAllocs()
	for b.Loop() {
		newBenchDirectory(b, fnames)
	}
	b.ReportMetric(objects/float64(len(fnames)), "objects/file")
	b.ReportMetric(scan/float64(len(fnames)), "scanB/file")
}

// BenchmarkDirectoryLookupParallel looks up files from many goroutines,
// which contend on the top directories.
func BenchmarkDirectoryLookupParallel(b *testing.B) {
	fnames := benchTree(100000)
	root := newBenchDirectory(b, fnames)
	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			if _, _, _, ok := root.lookup(ctx, fnames[i%len(fnames)]); !ok {
				b.Errorf("lookup(%q) failed", fnames[i%len(fnames)])
				return
			}
			i += 7919
		}
	})
}

// BenchmarkDirectoryChildParallel looks up children of one directory from
// many goroutines, as all lookups do in the top directories.
func BenchmarkDirectoryChildParallel(b *testing.B) {
	for _, n := range []int{4, 1000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			var d directory
			names := make([]string, n)
			for i := range names {
				names[i] = fmt.Sprintf("child%d", i)
				d.loadOrStoreChild(names[i], &entry{})
			}
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				i := 0
				for pb.Next() {
					if _, ok := d.child(names[i%n]); !ok {
						b.Errorf("child(%q) failed", names[i%n])
						return
					}
					i += 7
				}
			})
		})
	}
}
