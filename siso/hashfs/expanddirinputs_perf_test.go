// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

// mkTreeForDigest materializes a synthetic generated-output tree under root/gen
// with nFiles regular files across a few subdirectories.
func mkTreeForDigest(t testing.TB, root string, nFiles int) {
	t.Helper()
	const dir = "gen"
	const subdirs = 8
	for i := range nFiles {
		rel := filepath.Join(dir, fmt.Sprintf("sub%d", i%subdirs), fmt.Sprintf("f%d.dat", i))
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, fmt.Appendf(nil, "content-%d-payload", i), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func newDigestHashFS(t testing.TB) (*HashFS, string) {
	t.Helper()
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hfs.Close(context.WithoutCancel(ctx)) })
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	return hfs, root
}

// TestExpandDirInputs_IncludesEmptySubdir is a regression test: a directory
// input containing an empty subdirectory must expand to include that subdir, so
// a remote action's input tree matches local disk. The output side preserves
// empty dirs (dirOutputTree); the input side must too.
func TestExpandDirInputs_IncludesEmptySubdir(t *testing.T) {
	hfs, root := newDigestHashFS(t)
	if err := os.MkdirAll(filepath.Join(root, "d", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "d", "file.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := hfs.expandDirInputs(t.Context(), root, []path.Path{"d/"})
	if err != nil {
		t.Fatalf("expandDirInputs(d/): %v", err)
	}
	if !slices.Contains(got, "d/empty") {
		t.Errorf("expandDirInputs(d/) = %v; want it to include the empty subdir d/empty", got)
	}
}

// TestExpandDirInputs_AmortizedAcrossActions proves a directory input consumed
// by many actions in one build is walked once, not once per consuming action.
func TestExpandDirInputs_AmortizedAcrossActions(t *testing.T) {
	ctx := t.Context()
	hfs, root := newDigestHashFS(t)
	const nFiles = 30
	mkTreeForDigest(t, root, nFiles)

	const actions = 5
	expandDirInputsWalks.Store(0)
	for range actions {
		got, err := hfs.expandDirInputs(ctx, root, []path.Path{"gen/"})
		if err != nil {
			t.Fatalf("expandDirInputs: %v", err)
		}
		if len(got) != nFiles {
			t.Fatalf("expandDirInputs returned %d files; want %d", len(got), nFiles)
		}
	}
	if walks := expandDirInputsWalks.Load(); walks != 1 {
		t.Errorf("expandDirInputs walked the tree %d times for %d consumers; want 1 (not amortized across actions)", walks, actions)
	}
}

// TestExpandDirInputs_InvalidatedOnUpdate verifies that recording an output
// under a cached directory input drops the cached expansion, so the next
// consumer re-walks and sees the new file (a producer can finish after an
// earlier consumer expanded the same directory).
func TestExpandDirInputs_InvalidatedOnUpdate(t *testing.T) {
	ctx := t.Context()
	hfs, root := newDigestHashFS(t)
	mkTreeForDigest(t, root, 5)

	expandDirInputsWalks.Store(0)
	if _, err := hfs.expandDirInputs(ctx, root, []path.Path{"gen/"}); err != nil { // walk 1, caches
		t.Fatal(err)
	}
	if _, err := hfs.expandDirInputs(ctx, root, []path.Path{"gen/"}); err != nil { // cache hit, no walk
		t.Fatal(err)
	}
	if walks := expandDirInputsWalks.Load(); walks != 1 {
		t.Fatalf("before mutation: walks=%d; want 1 (second expand should hit cache)", walks)
	}

	data := blob.FromBytes(digest.SHA256, "newf", []byte("NEW"))
	if err := hfs.Update(ctx, root, []UpdateEntry{{
		Name:    "gen/sub0/newf",
		Entry:   &merkletree.Entry{Data: data},
		Mode:    0644,
		ModTime: time.Unix(1000, 0),
	}}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	if _, err := hfs.expandDirInputs(ctx, root, []path.Path{"gen/"}); err != nil { // must re-walk
		t.Fatal(err)
	}
	if walks := expandDirInputsWalks.Load(); walks != 2 {
		t.Errorf("Update under a cached dir input did not invalidate it: walks=%d; want 2 (stale expansion)", walks)
	}
}

// TestExpandDirInputs_InvalidatedOnRemoveAll verifies removal under a cached
// directory input drops the cached expansion, so the next consumer re-walks
// and the removed file no longer appears.
func TestExpandDirInputs_InvalidatedOnRemoveAll(t *testing.T) {
	ctx := t.Context()
	hfs, root := newDigestHashFS(t)
	mkTreeForDigest(t, root, 6)

	first, err := hfs.expandDirInputs(ctx, root, []path.Path{"gen/"})
	if err != nil {
		t.Fatal(err)
	}
	victim := first[0]
	if !slices.Contains(first, victim) {
		t.Fatalf("setup: %q not in expansion %v", victim, first)
	}

	if err := hfs.RemoveAll(ctx, root, victim); err != nil {
		t.Fatalf("RemoveAll(%q): %v", victim, err)
	}

	second, err := hfs.expandDirInputs(ctx, root, []path.Path{"gen/"})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(second, victim) {
		t.Errorf("removed file %q still in expansion %v (stale cache after RemoveAll)", victim, second)
	}
}

// TestExpandDirInputs_InvalidatedOnParentRemoveAll verifies removal of a
// parent of a cached directory input drops the cached expansion.
func TestExpandDirInputs_InvalidatedOnParentRemoveAll(t *testing.T) {
	ctx := t.Context()
	hfs, root := newDigestHashFS(t)
	mkTreeForDigest(t, root, 5)

	expandDirInputsWalks.Store(0)
	if _, err := hfs.expandDirInputs(ctx, root, []path.Path{"gen/sub0/"}); err != nil {
		t.Fatal(err)
	}
	if err := hfs.RemoveAll(ctx, root, path.Path("gen")); err != nil {
		t.Fatal(err)
	}
	if _, err := hfs.expandDirInputs(ctx, root, []path.Path{"gen/sub0/"}); err != nil {
		t.Fatal(err)
	}
	if w := expandDirInputsWalks.Load(); w != 2 {
		t.Errorf("RemoveAll(gen) did not invalidate gen/sub0/: walks=%d; want 2", w)
	}
}

// TestExpandDirInputs_InvalidatedByAllMutations covers the remaining
// structural-mutation hooks (Remove, Forget, ForgetMissingsInDir) that must
// drop a cached directory-input expansion (Update and RemoveAll are above).
func TestExpandDirInputs_InvalidatedByAllMutations(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, hfs *HashFS, root, victim string)
	}{
		{"Remove", func(t *testing.T, hfs *HashFS, root, victim string) {
			if err := hfs.Remove(ctx, root, path.Path(victim)); err != nil {
				t.Fatal(err)
			}
		}},
		{"Forget", func(t *testing.T, hfs *HashFS, root, victim string) {
			hfs.Forget(ctx, root, []path.Path{path.Path(victim)})
		}},
		{"ForgetMissingsInDir", func(t *testing.T, hfs *HashFS, root, victim string) {
			hfs.ForgetMissingsInDir(ctx, root, "gen")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hfs, root := newDigestHashFS(t)
			mkTreeForDigest(t, root, 8)

			first, err := hfs.expandDirInputs(ctx, root, []path.Path{"gen/"})
			if err != nil {
				t.Fatal(err)
			}
			if len(first) == 0 {
				t.Fatal("empty expansion in setup")
			}
			// Warm the cache, then count only post-warm walks.
			expandDirInputsWalks.Store(0)
			if _, err := hfs.expandDirInputs(ctx, root, []path.Path{"gen/"}); err != nil {
				t.Fatal(err)
			}
			if w := expandDirInputsWalks.Load(); w != 0 {
				t.Fatalf("%s: cache not warm, pre-mutation expand re-walked (walks=%d)", tc.name, w)
			}

			tc.mutate(t, hfs, root, string(first[0]))

			if _, err := hfs.expandDirInputs(ctx, root, []path.Path{"gen/"}); err != nil {
				t.Fatal(err)
			}
			if w := expandDirInputsWalks.Load(); w != 1 {
				t.Errorf("%s did not invalidate the cached dir-input expansion: post-mutation walks=%d; want 1", tc.name, w)
			}
		})
	}
}

// BenchmarkExpandDirInputs measures the per-call cost of expanding a directory
// input on a warm cache (the per-consumer fan-out cost), reporting walks/op.
func BenchmarkExpandDirInputs(b *testing.B) {
	ctx := b.Context()
	hfs, root := newDigestHashFS(b)
	mkTreeForDigest(b, root, 1000)
	if _, err := hfs.expandDirInputs(ctx, root, []path.Path{"gen/"}); err != nil { // warm
		b.Fatal(err)
	}

	expandDirInputsWalks.Store(0)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := hfs.expandDirInputs(ctx, root, []path.Path{"gen/"}); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(expandDirInputsWalks.Load())/float64(b.N), "walks/op")
}

// BenchmarkEntries measures Entries for 1000 file inputs, without and
// with a directory input over the same files.
func BenchmarkEntries(b *testing.B) {
	const nFiles = 1000
	files := make([]path.Path, 0, nFiles)
	for i := range nFiles {
		files = append(files, path.Path(fmt.Sprintf("gen/sub%d/f%d.dat", i%8, i)))
	}
	for _, bc := range []struct {
		name   string
		inputs []path.Path
		want   int
	}{
		{"NoDirInput", files, nFiles},
		// Entries keeps the files listed twice, explicitly and in gen/.
		{"DirInput", append([]path.Path{"gen/"}, files...), 2 * nFiles},
	} {
		b.Run(bc.name, func(b *testing.B) {
			ctx := b.Context()
			hfs, root := newDigestHashFS(b)
			mkTreeForDigest(b, root, nFiles)
			ents, err := hfs.Entries(ctx, root, bc.inputs)
			if err != nil {
				b.Fatal(err)
			}
			if len(ents) != bc.want {
				b.Fatalf("Entries returned %d entries; want %d", len(ents), bc.want)
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := hfs.Entries(ctx, root, bc.inputs); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func newDirInputCacheForBench(n int) *HashFS {
	hfs := &HashFS{}
	for i := range n {
		hfs.dirInputCache.Store(fmt.Sprintf("/work/out/soong/.intermediates/vendor/module%d/android_arm64/gen", i), []path.Path(nil))
	}
	hfs.dirInputCached.Store(true)
	return hfs
}

// TestInvalidateDirInputCacheAllocs checks that checking the cached
// directories against unrelated paths doesn't allocate.
func TestInvalidateDirInputCacheAllocs(t *testing.T) {
	hfs := newDirInputCacheForBench(100)
	p := "/work/out/soong/.intermediates/frameworks/base/core/java/android/app/Activity.java"
	// AllocsPerRun also counts allocations of goroutines left running
	// by other tests, so take the minimum of a few attempts.
	n := testing.AllocsPerRun(100, func() { hfs.invalidateDirInputCache(p) })
	for i := 0; i < 10 && n != 0; i++ {
		n = min(n, testing.AllocsPerRun(100, func() { hfs.invalidateDirInputCache(p) }))
	}
	if n != 0 {
		t.Errorf("invalidateDirInputCache allocs=%v; want 0", n)
	}
}

func BenchmarkInvalidateDirInputCache(b *testing.B) {
	hfs := newDirInputCacheForBench(100)
	p := "/work/out/soong/.intermediates/frameworks/base/core/java/android/app/Activity.java"
	b.ReportAllocs()
	for b.Loop() {
		hfs.invalidateDirInputCache(p)
	}
}

// TestExpandDirInputs_UpdateDuringWalk checks that an update under a
// directory input during its walk keeps the walk's result out of the cache,
// so the next expansion walks again and sees the new file.
func TestExpandDirInputs_UpdateDuringWalk(t *testing.T) {
	for _, tc := range []struct {
		name        string
		otherCached bool
	}{
		{name: "first_walk"},
		{name: "other_dir_cached", otherCached: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			mkTreeForDigest(t, root, 5)

			trigger := filepath.Join(root, "gen", "sub0", "f0.dat")
			var hfs *HashFS
			var updated bool
			hfs, err = New(ctx, Option{
				Ignore: func(ctx context.Context, p string) bool {
					if !updated && p == trigger {
						updated = true
						data := blob.FromBytes(digest.SHA256, "newf", []byte("NEW"))
						if err := hfs.Update(ctx, root, []UpdateEntry{{
							Name:    "gen/newsub/newf",
							Entry:   &merkletree.Entry{Data: data},
							Mode:    0644,
							ModTime: time.Unix(1000, 0),
						}}); err != nil {
							t.Errorf("Update: %v", err)
						}
					}
					return false
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { hfs.Close(context.WithoutCancel(ctx)) })
			if err := hfs.WaitReady(ctx); err != nil {
				t.Fatal(err)
			}

			if tc.otherCached {
				if err := os.MkdirAll(filepath.Join(root, "other"), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, "other", "a"), []byte("A"), 0644); err != nil {
					t.Fatal(err)
				}
				if _, err := hfs.expandDirInputs(ctx, root, []path.Path{"other/"}); err != nil {
					t.Fatal(err)
				}
			}

			// ReadDir("gen") already ran before updateDir visits gen/sub0/f0.dat,
			// so this walk misses gen/newsub/newf while Update invalidates the mark.
			first, err := hfs.expandDirInputs(ctx, root, []path.Path{"gen/"})
			if err != nil {
				t.Fatal(err)
			}
			if !updated {
				t.Fatal("Ignore hook did not fire during walk")
			}
			if slices.Contains(first, "gen/newsub/newf") {
				t.Fatalf("first expandDirInputs(gen/) unexpectedly contained gen/newsub/newf: %v", first)
			}

			got, err := hfs.expandDirInputs(ctx, root, []path.Path{"gen/"})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(got, "gen/newsub/newf") {
				t.Errorf("expandDirInputs(gen/) after an update during the previous walk = %v; want it to contain gen/newsub/newf", got)
			}
		})
	}
}

// TestExpandDirInputs_ConcurrentWalks checks that a concurrent cold walk does
// not overwrite an in-flight walk's mark in dirInputCache, so the first walk
// still caches its result when it finishes.
func TestExpandDirInputs_ConcurrentWalks(t *testing.T) {
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const nFiles = 5
	mkTreeForDigest(t, root, nFiles)

	trigger := filepath.Join(root, "gen", "sub0", "f0.dat")
	inWalk := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	hfs, err := New(ctx, Option{
		Ignore: func(ctx context.Context, p string) bool {
			if p == trigger {
				once.Do(func() {
					close(inWalk)
					select {
					case <-release:
					case <-ctx.Done():
					}
				})
			}
			return false
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hfs.Close(context.WithoutCancel(ctx)) })
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	var releaseOnce sync.Once
	releaseWalk := func() { releaseOnce.Do(func() { close(release) }) }

	expandDirInputsWalks.Store(0)
	var got1 []path.Path
	var err1 error
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		got1, err1 = hfs.expandDirInputs(ctx, root, []path.Path{"gen/"})
	}()
	defer func() {
		releaseWalk()
		<-done1
	}()

	select {
	case <-inWalk:
	case <-done1:
		t.Fatal("first walk returned before Ignore hook fired")
	}

	key := string(makeFullpath(root, "gen"))
	v, ok := hfs.dirInputCache.Load(key)
	mark, isWalk := v.(*dirInputWalk)
	if !ok || !isWalk {
		t.Fatalf("dirInputCache[%q] during first walk = %T (ok=%v); want *dirInputWalk", key, v, ok)
	}

	var got2 []path.Path
	var err2 error
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		got2, err2 = hfs.expandDirInputs(ctx, root, []path.Path{"gen/"})
	}()
	defer func() {
		releaseWalk()
		<-done2
	}()

	// Wait until the second caller has passed LoadOrStore and started walking.
	deadline := time.Now().Add(5 * time.Second)
	for expandDirInputsWalks.Load() < 2 {
		select {
		case <-done2:
			t.Fatal("second walk returned before incrementing expandDirInputsWalks")
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for second walk to start")
		}
		runtime.Gosched()
	}

	if got, _ := hfs.dirInputCache.Load(key); got != mark {
		t.Errorf("second concurrent walk replaced mark %p with %v", mark, got)
	}

	releaseWalk()
	<-done1
	<-done2
	if err1 != nil {
		t.Errorf("first walk err = %v; want nil", err1)
	}
	if err2 != nil {
		t.Errorf("second walk err = %v; want nil", err2)
	}
	if len(got1) != nFiles || len(got2) != nFiles {
		t.Fatalf("concurrent expandDirInputs returned %d and %d files; want %d", len(got1), len(got2), nFiles)
	}

	// The first walk's CompareAndSwap should have cached the result.
	got3, err := hfs.expandDirInputs(ctx, root, []path.Path{"gen/"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got3) != nFiles {
		t.Fatalf("post-walk expandDirInputs returned %d files; want %d", len(got3), nFiles)
	}
	if walks := expandDirInputsWalks.Load(); walks != 2 {
		t.Errorf("post-walk expandDirInputs walked again: walks=%d; want 2", walks)
	}
}

// TestExpandDirInputs_ClearsMarkOnErrorAndEmpty checks that an erroring or
// empty-directory walk removes its in-flight mark from dirInputCache instead
// of leaving a stale sentinel that would disable caching for that directory.
func TestExpandDirInputs_ClearsMarkOnErrorAndEmpty(t *testing.T) {
	ctx := t.Context()
	hfs, root := newDigestHashFS(t)
	if err := os.MkdirAll(filepath.Join(root, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, dir := range []string{"missing", "empty"} {
		t.Run(dir, func(t *testing.T) {
			got, err := hfs.expandDirInputs(ctx, root, []path.Path{path.Path(dir + "/")})
			if err != nil {
				t.Fatalf("expandDirInputs(%s/): %v", dir, err)
			}
			if !slices.Equal(got, []path.Path{path.Path(dir)}) {
				t.Errorf("expandDirInputs(%s/) = %v; want [%s]", dir, got, dir)
			}
			key := string(makeFullpath(root, path.New(dir)))
			if v, ok := hfs.dirInputCache.Load(key); ok {
				t.Errorf("dirInputCache[%q] after %s walk = %T; want no entry", key, dir, v)
			}
		})
	}
}
