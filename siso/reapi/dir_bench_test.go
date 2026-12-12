// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package reapi

import (
	"fmt"
	"runtime"
	"sync"
	"testing"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"
)

// BenchmarkLoadChildDir measures parent-to-child hops through cached child
// links, as WalkTree takes for each directory of a cached input root, with
// the GC idle and with an allocating goroutine that keeps it busy.
func BenchmarkLoadChildDir(b *testing.B) {
	const fanout, depth = 4, 5
	var c Client
	c.walkdirCache.Init(1<<30, walkdirEntryBytes)
	ndirs := 0
	var build func(level int) (digest.Digest, *Dir)
	build = func(level int) (digest.Digest, *Dir) {
		dir := &rpb.Directory{Files: []*rpb.FileNode{{Name: "file", Digest: digest.SHA256.Empty().Proto()}}}
		var childDigests []digest.Digest
		if level < depth {
			for i := range fanout {
				cd, _ := build(level + 1)
				childDigests = append(childDigests, cd)
				dir.Directories = append(dir.Directories, &rpb.DirectoryNode{Name: fmt.Sprintf("d%d", i), Digest: cd.Proto()})
			}
		}
		ndirs++
		d := digest.SHA256.FromBytes(fmt.Appendf(nil, "dir-%d", ndirs))
		parent, _ := c.walkdirCache.LoadOrStoreHandle(d, NewDir(dir))
		for i, cd := range childDigests {
			_, h, ok := c.walkdirCache.LoadHandle(cd)
			if !ok {
				b.Fatalf("child %s not cached", cd)
			}
			parent.storeChildDir(i, h)
		}
		return d, parent
	}
	_, root := build(0)
	hops := ndirs - 1

	walk := func(stack []*Dir) ([]*Dir, bool) {
		stack = append(stack[:0], root)
		for len(stack) > 0 {
			d := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for i := range d.NumDirectories() {
				child := d.loadChildDir(i)
				if child == nil {
					return stack, false
				}
				stack = append(stack, child)
			}
		}
		return stack, true
	}

	for _, gc := range []string{"idle", "busy"} {
		b.Run("gc="+gc, func(b *testing.B) {
			if gc == "busy" {
				b.Cleanup(busyGC())
			}
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				var stack []*Dir
				for pb.Next() {
					var ok bool
					stack, ok = walk(stack)
					if !ok {
						b.Error("child link missing")
						return
					}
				}
			})
			b.StopTimer()
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(hops), "ns/hop")
		})
	}
	// Keep the cache, which holds the child directories, alive.
	runtime.KeepAlive(&c)
}

// busyGC starts a goroutine that allocates pointerful objects into a 64 MiB
// live set, so that the GC keeps cycling and sweeping spans, and returns a
// func that stops it.
func busyGC() (stop func()) {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		live := make([]*[16]*int, 1<<19)
		for i := 0; ; i++ {
			if i%1024 == 0 {
				select {
				case <-done:
					return
				default:
				}
			}
			live[i%len(live)] = new([16]*int)
		}
	})
	return func() {
		close(done)
		wg.Wait()
	}
}
