// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"golang.org/x/sync/errgroup"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/hashfs/osfs"
	pb "go.chromium.org/build/siso/hashfs/proto"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
	"go.chromium.org/build/siso/resource"
)

func TestActiveFlushGate(t *testing.T) {
	ctx := t.Context()

	// Default: no adaptive gate installed, so the static semaphore.
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatalf("hashfs.New(...)=_, %v; want nil err", err)
	}
	defer hfs.Close(ctx)
	if got := hfs.ActiveFlushGate(); got != hashfs.FlushSemaphore {
		t.Errorf("ActiveFlushGate() with no FlushGate = %v; want the static FlushSemaphore", got)
	}

	// With the adaptive-flush experiment, the installed gate is used.
	gate := resource.NewNetwork("fs-flush", 16, 4, 1<<20)
	defer gate.Close()
	hfsGate, err := hashfs.New(ctx, hashfs.Option{FlushGate: gate})
	if err != nil {
		t.Fatalf("hashfs.New(... FlushGate)=_, %v; want nil err", err)
	}
	defer hfsGate.Close(ctx)
	if got := hfsGate.ActiveFlushGate(); got != gate {
		t.Errorf("ActiveFlushGate() with FlushGate set = %v; want the installed gate", got)
	}
}

func TestStamp(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	opt := hashfs.Option{}
	hfs, err := hashfs.New(ctx, opt)
	if err != nil {
		t.Fatalf("New=%v", err)
	}
	var wg sync.WaitGroup
	defer func() {
		go func() {
			wg.Wait()
			err := hfs.Close(ctx)
			if err != nil {
				t.Errorf("hfs.Close=%v", err)
			}
		}()
	}()
	// `go test -count=1000` would easily catch the race.
	for i := range 100 {
		fname := filepath.ToSlash(filepath.Join("obj/components", fmt.Sprintf("%d.stamp", i)))
		wg.Add(1)
		t.Run(fname, func(t *testing.T) {
			defer wg.Done()
			t.Parallel()
			var cmdhash []byte
			now := time.Now()
			_, err := hfs.Stat(ctx, dir, path.Path(fname))
			if err == nil {
				t.Fatalf("Stat(%s)=_, %v; want nil error", fname, err)
			}
			t.Logf("Write(%q, %v)", fname, now)
			err = hfs.WriteFile(ctx, dir, path.Path(fname), nil, false, now, cmdhash, nil)
			if err != nil {
				t.Errorf("Write(%s)=%v; want nil error", fname, err)
			}
			fi, err := hfs.Stat(ctx, dir, path.Path(fname))
			if err != nil {
				t.Fatalf("Stat(%s)=_, %v; want nil error", fname, err)
			}
			if got, want := fi.Name(), filepath.Base(fname); got != want {
				t.Errorf("fi.Name()=%q; want=%q", got, want)
			}
			if fi.Size() != 0 {
				t.Errorf("fi.Size()=%d; want=0", fi.Size())
			}
			if got, want := fi.Mode(), fs.FileMode(0644); got != want {
				t.Errorf("fi.Mode()=%v; want=%v", got, want)
			}
			if got, want := fi.ModTime(), now; !got.Equal(want) {
				t.Errorf("fi.ModTime()=%v; want=%v", got, want)
			}
			if fi.IsDir() {
				t.Errorf("fi.IsDir()=true; want=false")
			}
			fullname := filepath.ToSlash(filepath.Join(dir, fname))
			got, ok := fi.Sys().(merkletree.Entry)
			if !ok {
				t.Fatalf("fi.Sys()=%T, want merkletree.Entry", fi.Sys())
			}
			if string(got.Name) != fullname {
				t.Errorf("entry.Name=%q, want=%q", got.Name, fullname)
			}
			if got.Data.Digest() != digest.SHA256.Empty() {
				t.Errorf("entry.Data.Digest=%v, want=%v", got.Data.Digest(), digest.SHA256.Empty())
			}
		})
	}
}

func setupFiles(tb testing.TB, dir string, files map[string]string) {
	tb.Helper()
	for k, v := range files {
		fname := filepath.Join(dir, k)
		err := os.MkdirAll(filepath.Dir(fname), 0755)
		if err != nil {
			tb.Fatal(err)
		}
		err = os.WriteFile(fname, []byte(v), 0644)
		if err != nil {
			tb.Fatal(err)
		}
		tb.Logf("writefile(%q, %q)", fname, v)
	}
}

func TestReadDir(t *testing.T) {
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	setupFiles(t, dir, map[string]string{
		"base/base.h":        "",
		"base/debug/debug.h": "",
		"base/version.h":     "",
	})
	ctx := t.Context()
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatalf("hashfs.New(...)=_, %v; want nil err", err)
	}
	defer hashFS.Close(ctx)
	t.Logf("base/debug")
	dents, err := hashFS.ReadDir(ctx, dir, path.Path("base/debug"))
	if err != nil {
		t.Errorf("hashfs.ReadDir(ctx, %q, %q)=%v, %v; want nil err", dir, "base/debug", dents, err)
	}
	if got, want := len(dents), 1; got != want {
		t.Errorf("len(dents)=%d; want=%d", got, want)
	} else {
		if got, want := dents[0].Name(), "debug.h"; got != want {
			t.Errorf("Name=%q; want=%q", got, want)
		}
		if got, want := dents[0].IsDir(), false; got != want {
			t.Errorf("IsDir=%t; want=%t", got, want)
		}
	}

	t.Logf("check base/base.h")
	fi, err := hashFS.Stat(ctx, dir, path.Path("base/base.h"))
	if err != nil {
		t.Errorf("hashfs.Stat(ctx, %q, %q)=%v, %v; want, nil err", dir, "base/base.h", fi, err)
	}

	t.Logf("base")
	dents, err = hashFS.ReadDir(ctx, dir, path.Path("base"))
	if err != nil {
		t.Errorf("hashfs.ReadDir(ctx, %q, %q)=%v, %v; want nil err", dir, "base", dents, err)
	}
	if got, want := len(dents), 3; got != want {
		t.Errorf("len(dents)=%d; want=%d", got, want)
	}
	got := make([]string, 0, len(dents))
	for _, dent := range dents {
		got = append(got, dent.Name())
		// debug is dir, others are not.
		isDir := dent.Name() == "debug"
		if got, want := dent.IsDir(), isDir; got != want {
			t.Errorf("%s IsDir=%t; want=%t", dent.Name(), got, want)
		}
	}
	sort.Strings(got)
	want := []string{"base.h", "debug", "version.h"}
	sort.Strings(want)
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("names; -want +got:\n%s", diff)
	}

	t.Logf("create gen/base/*.h")
	err = os.MkdirAll(filepath.Join(dir, "out/siso/gen/base"), 0755)
	if err != nil {
		t.Errorf("mkdir %s/out/siso/gen/base: %v", dir, err)
	}
	for i := range 100 {
		err = os.WriteFile(filepath.Join(dir, "out/siso/gen/base", fmt.Sprintf("buildflag-%d.h", i)), nil, 0644)
		if err != nil {
			t.Errorf("writefile %s/out/siso/gen/base/buildflag-%d.h: %v", dir, i, err)
		}
	}
	// concurrent access
	var eg errgroup.Group
	var names [2][]string
	eg.Go(func() error {
		dents, err := hashFS.ReadDir(ctx, dir, path.Path("out/siso/gen/base"))
		for _, dent := range dents {
			names[0] = append(names[0], dent.Name())
		}
		sort.Strings(names[0])
		return err
	})
	eg.Go(func() error {
		dents, err := hashFS.ReadDir(ctx, dir, path.Path("out/siso/gen/base"))
		for _, dent := range dents {
			names[1] = append(names[1], dent.Name())
		}
		sort.Strings(names[1])
		return err
	})
	err = eg.Wait()
	if err != nil {
		t.Errorf("hashfs.ReadDir(ctx, %q, %q) %v; want nil err", dir, "out/siso/gen/base", err)
	}
	if diff := cmp.Diff(names[0], names[1]); diff != "" {
		t.Errorf("readdir diff -first +second:\n%s", diff)
	}
}

func TestMkdir(t *testing.T) {
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	setupFiles(t, dir, map[string]string{
		"out/siso/gen/v8/stamp": "",
	})

	ctx := t.Context()
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatalf("hashfs.New(...)=_, %v; want nil err", err)
	}
	defer hashFS.Close(ctx)
	t.Logf("check out/siso/gen/v8/include")
	_, err = hashFS.Stat(ctx, dir, path.Path("out/siso/gen/v8/include"))
	if err == nil {
		t.Fatalf("hashfs.Stat(ctx, %q, %q)=_, nil; want err", dir, "out/siso/gen/v8/include")
	}

	err = hashFS.Mkdir(ctx, dir, path.Path("out/siso/gen/v8/include/inspector"), nil, nil)
	if err != nil {
		t.Errorf("hashfs.Mkdir(ctx, %q, %q)=%v; want nil err", dir, "out/siso/gen/v8/include/inspector", err)
	}

	fi, err := hashFS.Stat(ctx, dir, path.Path("out/siso/gen/v8/include"))
	if err != nil || !fi.IsDir() {
		t.Errorf("hashfs.Stat(ctx, %q, %q)=%v, %v; want dir, nil err", dir, "out/siso/gen/v8/include", fi, err)
	}
	mtimeInclude := fi.ModTime()
	if mtimeInclude.IsZero() {
		t.Errorf("out/siso/gen/v8/include mtime: %s", mtimeInclude)
	}
	t.Logf("out/siso/gen/v8/include mtime: %s", mtimeInclude)

	fi, err = hashFS.Stat(ctx, dir, path.Path("out/siso/gen/v8/include/inspector"))
	if err != nil || !fi.IsDir() {
		t.Errorf("hashfs.Stat(ctx, %q, %q)=%v, %v; want dir, nil err", dir, "out/siso/gen/v8/include/inspector", fi, err)
	}
	mtimeInspector := fi.ModTime()
	if mtimeInspector.IsZero() {
		t.Errorf("out/siso/gen/v8/include/inspector mtime: %s", mtimeInspector)
	}
	t.Logf("out/siso/gen/v8/include/inspector mtime: %s", mtimeInspector)

	time.Sleep(100 * time.Millisecond)
	now := time.Now()
	if now.Equal(mtimeInspector) {
		t.Errorf("mtime inspector=%v; now=%v", mtimeInspector, now)
	}
	t.Logf("mkdir again. mtime should be updated %s", now)
	err = hashFS.Mkdir(ctx, dir, path.Path("out/siso/gen/v8/include/inspector"), nil, nil)
	if err != nil {
		t.Errorf("hashfs.Mkdir(ctx, %q, %q)=%v; want nil err", dir, "out/siso/gen/v8/include/inspector", err)
	}

	fi, err = hashFS.Stat(ctx, dir, path.Path("out/siso/gen/v8/include"))
	if err != nil || !fi.IsDir() {
		t.Errorf("hashfs.Stat(ctx, %q, %q)=%v, %v; want dir, nil err", dir, "out/siso/gen/v8/include", fi, err)
	}
	if !fi.ModTime().Equal(mtimeInclude) {
		t.Errorf("%q mtime: %s -> %s", "out/siso/gen/v8/include", mtimeInclude, fi.ModTime())
	}

	fi, err = hashFS.Stat(ctx, dir, path.Path("out/siso/gen/v8/include/inspector"))
	if err != nil || !fi.IsDir() {
		t.Errorf("hashfs.Stat(ctx, %q, %q)=%v, %v; want dir, nil err", dir, "out/siso/gen/v8/include/inspector", fi, err)
	}
	if fi.ModTime().Before(now) {
		t.Errorf("%q after %s mtime: %s -> %s", "out/siso/gen/v8/include/inspector", now, mtimeInspector, fi.ModTime())
	}
}

func TestStat_Race(t *testing.T) {
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	fname := "third_party/breakpad/breakpad/src/google_breakpad/common/minidump_format.h"
	setupFiles(t, dir, map[string]string{
		fname: "",
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatalf("hashfs.New(...)=_, %v; want nil err", err)
	}
	defer hashFS.Close(ctx)
	var eg errgroup.Group
	// keep most cpus busy
	var count atomic.Int64
	const n = 1000
	for range runtime.GOMAXPROCS(0) - 1 {
		eg.Go(func() error {
			for count.Load() < n {
				// REQUIRED: In standard Go, async preemption handles this.
				// However, with -race, preemption is cooperative. Without this yield, this tight
				// loop will starve the writer goroutines and hang the test.
				runtime.Gosched()
			}
			return nil
		})
	}
	for range n {
		eg.Go(func() error {
			defer count.Add(1)
			fi, err := hashFS.Stat(ctx, dir, path.Path(fname))
			if err != nil {
				return err
			}
			if !fi.Mode().IsRegular() {
				return fmt.Errorf("mode is not regular")
			}
			return nil
		})
	}
	err = eg.Wait()
	if err != nil {
		t.Errorf("hashFS.Stat(ctx, %q, %q): %v; want nil", dir, fname, err)
	}
}

func TestStat_NonExistentIntermediateDirectory(t *testing.T) {
	ctx := t.Context()
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatalf("hashfs.New(...)=_, %v; want nil err", err)
	}
	defer func() {
		if err := hfs.Close(ctx); err != nil {
			t.Errorf("hfs.Close=%v", err)
		}
	}()

	dir := t.TempDir()
	existDir := filepath.Join(dir, "exist_dir")

	if err := os.Mkdir(existDir, 0755); err != nil {
		t.Fatalf("os.Mkdir(%q)=%v; want nil err", existDir, err)
	}

	if _, err := hfs.Stat(ctx, dir, path.Path("exist_dir")); err != nil {
		t.Errorf("hfs.Stat(ctx, %q, %q)=_, %v; want nil err", dir, "exist_dir", err)
	}

	if _, err := hfs.Stat(ctx, dir, path.Path("exist_dir/not_exist_dir")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("hfs.Stat(ctx, %q, %q)=_, %v; want %v", dir, "exist_dir/not_exist_dir", err, fs.ErrNotExist)
	}

	if _, err := hfs.Stat(ctx, dir, path.Path("exist_dir/not_exist_dir/foo")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("hfs.Stat(ctx, %q, %q)=_, %v; want %v", dir, "exist_dir/not_exist_dir/foo", err, fs.ErrNotExist)
	}

	if _, err := hfs.Stat(ctx, dir, path.Path("exist_dir/not_exist_dir")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("hfs.Stat(ctx, %q, %q)=_, %v; want %v", dir, "exist_dir/not_exist_dir", err, fs.ErrNotExist)
	}
}

func BenchmarkStat(b *testing.B) {
	ctx := b.Context()
	dir := b.TempDir()
	opt := hashfs.Option{}
	hfs, err := hashfs.New(ctx, opt)
	if err != nil {
		b.Fatalf("New=%v", err)
	}
	defer func() {
		err := hfs.Close(ctx)
		if err != nil {
			b.Fatalf("hfs.Close=%v", err)
		}
	}()
	fname := "out/siso/gen/base/base/base.o.d"
	b.Run("not_exist", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, err := hfs.Stat(ctx, dir, path.Path(fname))
			if !errors.Is(err, fs.ErrNotExist) {
				b.Fatalf("hfs.Stat(ctx,%q,%q)=%v; want %v", dir, fname, err, fs.ErrNotExist)
			}
		}
	})

	setupFiles(b, dir, map[string]string{
		fname: "",
	})
	hfs.Forget(ctx, dir, []path.Path{path.Path(fname)})

	b.Run("emptyfile", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, err := hfs.Stat(ctx, dir, path.Path(fname))
			if err != nil {
				b.Fatalf("hfs.Stat(ctx,%q,%q)=%v; want nil", dir, fname, err)
			}
		}
	})
}

// minAllocsPerRun retries testing.AllocsPerRun up to 10 times while it
// exceeds limit, because the digester workers that hashfs.New starts
// allocate once when they first wait.
func minAllocsPerRun(runs int, limit float64, f func()) float64 {
	avg := testing.AllocsPerRun(runs, f)
	for i := 0; i < 10 && avg > limit; i++ {
		avg = min(avg, testing.AllocsPerRun(runs, f))
	}
	return avg
}

func TestStatAllocs(t *testing.T) {
	allocBase := 0.0
	if runtime.GOOS == "windows" {
		// TODO(ukai): why it has allocations on windows only?
		// The JoinRoot cache can bring the warm path to zero, so this
		// is an upper bound, not an expected value; both subtests
		// assert avg <= allocBase.
		allocBase = 4.0
	}

	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	opt := hashfs.Option{}
	hfs, err := hashfs.New(ctx, opt)
	if err != nil {
		t.Fatalf("New=%v", err)
	}
	defer func() {
		err := hfs.Close(ctx)
		if err != nil {
			t.Fatalf("hfs.Close=%v", err)
		}
	}()
	fname := "base.o.d"
	t.Run("not_exist", func(t *testing.T) {
		num := 1000
		if slog.Default().Enabled(ctx, slog.LevelDebug) {
			num = 1
		}
		stat := func() {
			_, err := hfs.Stat(ctx, dir, path.Path(fname))
			if !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("hfs.Stat(ctx,%q,%q)=%v; want %v", dir, fname, err, fs.ErrNotExist)
			}
		}
		avg := minAllocsPerRun(num, allocBase, stat)
		if avg > allocBase+0 {
			t.Errorf("alloc=%f; want <= %f", avg, allocBase+0)
		}
	})

	setupFiles(t, dir, map[string]string{
		fname: "",
	})
	hfs.Forget(ctx, dir, []path.Path{path.Path(fname)})

	t.Run("emptyfile", func(t *testing.T) {
		num := 1000
		if slog.Default().Enabled(ctx, slog.LevelDebug) {
			num = 1
		}
		stat := func() {
			_, err := hfs.Stat(ctx, dir, path.Path(fname))
			if err != nil {
				t.Fatalf("hfs.Stat(ctx,%q,%q)=%v; want nil", dir, fname, err)
			}
		}
		avg := minAllocsPerRun(num, allocBase, stat)
		if avg > allocBase+0 {
			t.Errorf("alloc=%f; want <= %f", avg, allocBase+0)
		}
	})
}

func TestStat_IntermediateDir(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	opt := hashfs.Option{}
	hfs, err := hashfs.New(ctx, opt)
	if err != nil {
		t.Fatalf("New=%v", err)
	}
	defer func() {
		err := hfs.Close(ctx)
		if err != nil {
			t.Fatalf("hfs.Close=%v", err)
		}
	}()
	fname := "mojo/public/interfaces/bindings/tests/data/validation/data"
	setupFiles(t, dir, map[string]string{
		fname: "",
	})
	dname := filepath.Dir(fname)
	lfi, err := os.Lstat(filepath.Join(dir, dname))
	if err != nil {
		t.Fatalf("stat(%q)=%v; want nil err", dname, err)
	}
	time.Sleep(1 * time.Microsecond)
	_, err = hfs.Stat(ctx, dir, path.Path(fname))
	if err != nil {
		t.Fatalf("Stat(%q)=%v; want nil err", fname, err)
	}
	fi, err := hfs.Stat(ctx, dir, path.Path(dname))
	if err != nil {
		t.Fatalf("Stat(%q)=%v; want nil err", dname, err)
	}
	if !lfi.ModTime().Equal(fi.ModTime()) {
		t.Errorf("%q modtime local=%v hfs=%v", dname, lfi.ModTime(), fi.ModTime())
	}
}

func TestStat_Dir(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	opt := hashfs.Option{}
	hfs, err := hashfs.New(ctx, opt)
	if err != nil {
		t.Fatalf("New=%v", err)
	}
	defer func() {
		err := hfs.Close(ctx)
		if err != nil {
			t.Fatalf("hfs.Close=%v", err)
		}
	}()
	dirname := "out/siso/ios_cwt_chromedriver_tests_module.xctest"
	cmdhash := sha256.Sum256([]byte("command line"))
	err = hfs.Mkdir(ctx, dir, path.Path(dirname), cmdhash[:], nil)
	if err != nil {
		t.Errorf("Mkdir(ctx, %q, %q, %q)=%v; want nil err", dir, dirname, cmdhash, err)
	}
	fi, err := hfs.Stat(ctx, dir, path.Path(dirname))
	if err != nil {
		t.Fatalf("Stat(ctx, %q, %q)=_, %v; want nil err", dir, dirname, err)
	}
	mtime := fi.ModTime()
	t.Logf("dir=%s mtime=%s", dirname, mtime)
	time.Sleep(100 * time.Millisecond)
	fname := filepath.Join(dir, dirname, "somefile")
	err = os.WriteFile(fname, nil, 0644)
	if err != nil {
		t.Fatalf("WriteFile(%q, nil, 0644)=%v; want nil err", fname, err)
	}
	fulldirname := filepath.Join(dir, dirname)
	lfi, err := os.Lstat(fulldirname)
	if err != nil {
		t.Fatalf("Lstat(%q)=_, %v; want nil err", fulldirname, err)
	}
	if lfi.ModTime().Equal(fi.ModTime()) {
		t.Errorf("local mtime=%v should not equal to old hfs mtime=%v", lfi.ModTime(), fi.ModTime())
	}
	fi, err = hfs.Stat(ctx, dir, path.Path(dirname))
	if err != nil {
		t.Fatalf("Stat(ctx, %q, %q)=_, %v; want nil err", dir, dirname, err)
	}
	if !lfi.ModTime().Equal(fi.ModTime()) {
		t.Errorf("fi.ModTime()=%v; want %v", fi.ModTime(), lfi.ModTime())
	}
}

// TestStatIfExists_DirVanished: StatIfExists trusts a cached dir entry and
// reports it exists (skips the refresh Lstat); Stat re-Lstats and returns
// ErrNotExist. resolveSymlinkForInputDeps (the only caller) needs only
// existence, and its subtree is additive to per-file inputs.
func TestStatIfExists_DirVanished(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatalf("New=%v", err)
	}
	defer func() {
		if err := hfs.Close(ctx); err != nil {
			t.Fatalf("hfs.Close=%v", err)
		}
	}()

	dirname := "out/siso/gen"
	cmdhash := sha256.Sum256([]byte("command line"))
	if err := hfs.Mkdir(ctx, dir, path.Path(dirname), cmdhash[:], nil); err != nil {
		t.Fatalf("Mkdir(ctx, %q, %q)=%v; want nil err", dir, dirname, err)
	}
	// Populate the cache entry for the directory.
	if _, err := hfs.Stat(ctx, dir, path.Path(dirname)); err != nil {
		t.Fatalf("Stat(ctx, %q, %q)=_, %v; want nil err", dir, dirname, err)
	}
	// Remove the directory from disk behind hashfs's back, leaving the
	// in-memory entry as a directory not present on disk.
	if err := os.RemoveAll(filepath.Join(dir, dirname)); err != nil {
		t.Fatalf("RemoveAll=%v", err)
	}

	// StatIfExists trusts the cached directory entry: it skips the
	// mtime-refresh Lstat and reports the directory as existing.
	fi, err := hfs.StatIfExists(ctx, dir, path.Path(dirname))
	if err != nil {
		t.Errorf("StatIfExists(ctx, %q, %q)=_, %v; want nil err", dir, dirname, err)
	} else if !fi.IsDir() {
		t.Errorf("StatIfExists(ctx, %q, %q).IsDir()=false; want true", dir, dirname)
	}

	// Stat re-Lstats and observes the directory is gone from disk.
	if _, err := hfs.Stat(ctx, dir, path.Path(dirname)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat(ctx, %q, %q)=_, %v; want %v", dir, dirname, err, fs.ErrNotExist)
	}
}

func TestStat_Symlink_FileInfoPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("no symlink on windows")
		return
	}
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	opt := hashfs.Option{}
	hfs, err := hashfs.New(ctx, opt)
	if err != nil {
		t.Fatalf("New=%v", err)
	}
	defer func() {
		err := hfs.Close(ctx)
		if err != nil {
			t.Fatalf("hfs.Close=%v", err)
		}
	}()
	err = os.MkdirAll(filepath.Join(dir, "system/core/include"), 0755)
	if err != nil {
		t.Fatal(err)
	}
	err = os.Symlink("../libutils/include/utils/", filepath.Join(dir, "system/core/include/utils"))
	if err != nil {
		t.Fatal(err)
	}
	err = os.MkdirAll(filepath.Join(dir, "system/core/libutils/include/utils"), 0755)
	if err != nil {
		t.Fatal(err)
	}
	err = os.Symlink("../../binder/include/utils/Errors.h", filepath.Join(dir, "system/core/libutils/include/utils/Errors.h"))
	if err != nil {
		t.Fatal(err)
	}
	err = os.MkdirAll(filepath.Join(dir, "system/core/libutils/binder/include/utils"), 0755)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(filepath.Join(dir, "system/core/libutils/binder/include/utils/Errors.h"), nil, 0644)
	if err != nil {
		t.Fatal(err)
	}

	fi, err := hfs.Stat(ctx, dir, path.Path("system/core/include/utils"))
	if err != nil {
		t.Fatalf("Stat(%q)=%v, %v; want nil err", "system/core/include/utils", fi, err)
	}
	if got, want := fi.Target(), "../libutils/include/utils/"; got != want {
		t.Errorf("fi.Target()=%q; want=%q", got, want)
	}
	fi, err = hfs.Stat(ctx, dir, path.Path("system/core/include/utils/Errors.h"))
	if err != nil {
		t.Fatalf("Stat=%v, %v; want nil err", fi, err)
	}
	if got, want := fi.Target(), "../../binder/include/utils/Errors.h"; got != want {
		t.Errorf("fi.Target()=%q; want=%q", got, want)
	}
	if got, want := string(fi.Path()), filepath.Join(dir, "system/core/libutils/include/utils/Errors.h"); got != want {
		t.Errorf("fi.Path()=%q; want=%q", got, want)
	}
}

func computeUpdateEntries(pre, post []hashfs.UpdateEntry, restat bool, updatedTime time.Time, cmdHash []byte) []hashfs.UpdateEntry {
	// match with execute.(*Cmd).computeOutputEntries
	m := make(map[string]hashfs.UpdateEntry)
	if restat {
		for _, ent := range pre {
			m[string(ent.Name)] = ent
		}
	}
	entries := make([]hashfs.UpdateEntry, 0, len(post))
	for _, ent := range post {
		ent.CmdHash = cmdHash
		ent.UpdatedTime = updatedTime
		ent.IsLocal = true
		pent := m[string(ent.Name)]
		if !restat {
			ent.ModTime = updatedTime
			ent.IsChanged = true
		} else if !pent.ModTime.Equal(ent.ModTime) {
			ent.IsChanged = true
		}
		entries = append(entries, ent)
	}
	return entries
}

func TestUpdate_FromLocal(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	opt := hashfs.Option{}
	hfs, err := hashfs.New(ctx, opt)
	if err != nil {
		t.Fatalf("New=%v", err)
	}
	defer func() {
		if hfs == nil {
			return
		}
		err := hfs.Close(ctx)
		if err != nil {
			t.Fatalf("hfs.Close=%v", err)
		}
	}()

	fname := "out/siso/gen/foo.stamp"
	fullname := filepath.ToSlash(filepath.Join(dir, fname))
	_, err = hfs.Stat(ctx, dir, path.Path(fname))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Stat(ctx, %q,%q)=%v; want %v", dir, fname, err, fs.ErrNotExist)
	}

	pre := hfs.RetrieveUpdateEntries(ctx, dir, []path.Path{path.Path(fname)})

	setupFiles(t, dir, map[string]string{
		fname: "",
	})
	lfi, err := os.Lstat(fullname)
	if err != nil {
		t.Fatalf("lstat(%q)=%v; want nil", fullname, err)
	}
	time.Sleep(1 * time.Microsecond)
	now := time.Now()
	if now.Equal(lfi.ModTime()) {
		t.Fatalf("lfi.ModTime: %v should not be equal to now: %v", lfi.ModTime(), now)
	}
	h := sha256.New()
	h.Write([]byte("command line"))
	cmdhash := h.Sum(nil)

	post := hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, []path.Path{path.Path(fname)})
	entries := computeUpdateEntries(pre, post, false, now, cmdhash)
	err = hfs.Update(ctx, dir, entries)
	if err != nil {
		t.Errorf("Update(ctx, %q, {%q}, %v, cmdhash)=%v; want nil err", dir, fname, now, err)
	}
	fi, err := hfs.Stat(ctx, dir, path.Path(fname))
	if err != nil {
		t.Fatalf("Stat(ctx, %q, %q)=_, %v; want nil err", dir, fname, err)
	}
	if !now.Equal(fi.ModTime()) {
		t.Errorf("fi.ModTime: %v should equal to now: %v", fi.ModTime(), now)
	}
	if !now.Equal(fi.UpdatedTime()) {
		t.Errorf("fi.UpdatedTime: %v should equal to now: %v", fi.UpdatedTime(), now)
	}
	if !fi.IsChanged() {
		t.Errorf("fi.IsChanged()=%t; want true", fi.IsChanged())
	}
	m := hashfs.StateMap(digest.SHA256, hfs.State(ctx))
	hfs = nil
	e, ok := m[fullname]
	if !ok {
		var keys []string
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		t.Fatalf("entry for %s not found: %q", fullname, keys)
	}
	if e.Id.ModTime != now.UnixNano() {
		t.Errorf("entry modtime=%d want=%d", e.Id.ModTime, now.UnixNano())
	}
	if !bytes.Equal(e.CmdHash, cmdhash) {
		t.Errorf("entry cmdhash=%q want=%q", base64.StdEncoding.EncodeToString(e.CmdHash), base64.StdEncoding.EncodeToString(cmdhash))
	}
	lfi, err = os.Lstat(fullname)
	if err != nil {
		t.Fatalf("lstat(%q)=%v; want nil", fullname, err)
	}
	if e.Id.ModTime != lfi.ModTime().UnixNano() {
		t.Errorf("entry modtime=%d lfi=%d", e.Id.ModTime, lfi.ModTime().UnixNano())
	}
}

func TestUpdate_FromLocal_update(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	opt := hashfs.Option{}
	hfs, err := hashfs.New(ctx, opt)
	if err != nil {
		t.Fatalf("New=%v", err)
	}
	defer func() {
		if hfs == nil {
			return
		}
		err := hfs.Close(ctx)
		if err != nil {
			t.Fatalf("hfs.Close=%v", err)
		}
	}()

	fname := "out/siso/gen/foo.stamp"
	setupFiles(t, dir, map[string]string{
		fname: "0",
	})
	fullname := filepath.ToSlash(filepath.Join(dir, fname))
	_, err = hfs.Stat(ctx, dir, path.Path(fname))
	if err != nil {
		t.Fatalf("Stat(ctx, %q,%q)=%v; want nil", dir, fname, err)
	}
	pre := hfs.RetrieveUpdateEntries(ctx, dir, []path.Path{path.Path(fname)})

	if pre[0].Entry.Data.Digest().IsZero() {
		t.Fatalf("digest for %s is zero?", pre[0].Entry.Data.Digest())
	}

	time.Sleep(1 * time.Microsecond)
	setupFiles(t, dir, map[string]string{
		fname: "1",
	})
	h := sha256.New()
	h.Write([]byte("command line"))
	cmdhash := h.Sum(nil)
	post := hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, []path.Path{path.Path(fname)})
	now := time.Now()
	entries := computeUpdateEntries(pre, post, false, now, cmdhash)
	err = hfs.Update(ctx, dir, entries)
	if err != nil {
		t.Errorf("Update(ctx, %q, {%q}, %v, cmdhash)=%v; want nil err", dir, fname, now, err)
	}

	pre = hfs.RetrieveUpdateEntries(ctx, dir, []path.Path{path.Path(fname)})
	time.Sleep(1 * time.Microsecond)
	setupFiles(t, dir, map[string]string{
		fname: "2",
	})
	post = hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, []path.Path{path.Path(fname)})
	now = time.Now()
	entries = computeUpdateEntries(pre, post, false, now, cmdhash)
	err = hfs.Update(ctx, dir, entries)
	if err != nil {
		t.Errorf("Update(ctx, %q, {%q}, %v, cmdhash)=%v; want nil err", dir, fname, now, err)
	}

	ents, err := hfs.Entries(ctx, dir, []path.Path{path.Path(fname)})
	if err != nil || len(ents) != 1 {
		t.Fatalf("enties %d, %v: want 1, nil", len(ents), err)
	}
	t.Logf("digest %s -> %s", pre[0].Entry.Data.Digest(), ents[0].Data.Digest())
	if pre[0].Entry.Data.Digest() == ents[0].Data.Digest() {
		t.Errorf("digest not changed? %s", pre[0].Entry.Data.Digest())
	}

	fi, err := hfs.Stat(ctx, dir, path.Path(fname))
	if err != nil {
		t.Fatalf("Stat(ctx, %q, %q)=_, %v; want nil err", dir, fname, err)
	}
	if !now.Equal(fi.ModTime()) {
		t.Errorf("fi.ModTime: %v should equal to now: %v", fi.ModTime(), now)
	}
	if !now.Equal(fi.UpdatedTime()) {
		t.Errorf("fi.UpdatedTime: %v should equal to now: %v", fi.UpdatedTime(), now)
	}
	if !fi.IsChanged() {
		t.Errorf("fi.IsChanged()=%t; want true", fi.IsChanged())
	}
	m := hashfs.StateMap(digest.SHA256, hfs.State(ctx))
	hfs = nil
	e, ok := m[fullname]
	if !ok {
		var keys []string
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		t.Fatalf("entry for %s not found: %q", fullname, keys)
	}
	if e.Id.ModTime != now.UnixNano() {
		t.Errorf("entry modtime=%d want=%d", e.Id.ModTime, now.UnixNano())
	}
	if !bytes.Equal(e.CmdHash, cmdhash) {
		t.Errorf("entry cmdhash=%q want=%q", base64.StdEncoding.EncodeToString(e.CmdHash), base64.StdEncoding.EncodeToString(cmdhash))
	}
	lfi, err := os.Lstat(fullname)
	if err != nil {
		t.Fatalf("lstat(%q)=%v; want nil", fullname, err)
	}
	if e.Id.ModTime != lfi.ModTime().UnixNano() {
		t.Errorf("entry modtime=%d lfi=%d", e.Id.ModTime, lfi.ModTime().UnixNano())
	}
}

// Test IsChanged is true after Update from local with restat,
// if stamp file didn't exist before.
func TestUpdate_FromLocal_Restat_update(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	opt := hashfs.Option{}
	hfs, err := hashfs.New(ctx, opt)
	if err != nil {
		t.Fatalf("New=%v", err)
	}
	defer func() {
		if hfs == nil {
			return
		}
		err := hfs.Close(ctx)
		if err != nil {
			t.Fatalf("hfs.Close=%v", err)
		}
	}()

	fname := "out/siso/gen/foo.stamp"
	fullname := filepath.ToSlash(filepath.Join(dir, fname))
	_, err = hfs.Stat(ctx, dir, path.Path(fname))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Stat(ctx, %q,%q)=%v; want %v", dir, fname, err, fs.ErrNotExist)
	}
	pre := hfs.RetrieveUpdateEntries(ctx, dir, []path.Path{path.Path(fname)})

	setupFiles(t, dir, map[string]string{
		fname: "",
	})
	lfi, err := os.Lstat(fullname)
	if err != nil {
		t.Fatalf("lstat(%q)=%v; want nil", fullname, err)
	}
	time.Sleep(1 * time.Microsecond)
	now := time.Now()
	if now.Equal(lfi.ModTime()) {
		t.Fatalf("lfi.ModTime: %v should not be equal to now: %v", lfi.ModTime(), now)
	}
	h := sha256.New()
	h.Write([]byte("command line"))
	cmdhash := h.Sum(nil)
	post := hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, []path.Path{path.Path(fname)})
	entries := computeUpdateEntries(pre, post, true, now, cmdhash)
	err = hfs.Update(ctx, dir, entries)
	if err != nil {
		t.Errorf("Update(ctx, %q, {%q}, %v, cmdhash)=%v; want nil err", dir, fname, now, err)
	}
	fi, err := hfs.Stat(ctx, dir, path.Path(fname))
	if err != nil {
		t.Fatalf("Stat(ctx, %q, %q)=_, %v; want nil err", dir, fname, err)
	}
	if !lfi.ModTime().Equal(fi.ModTime()) {
		t.Errorf("fi.ModTime: %v should equal to %v", fi.ModTime(), lfi.ModTime())
	}
	if !now.Equal(fi.UpdatedTime()) {
		t.Errorf("fi.UpdatedTime: %v should equal to now: %v", fi.UpdatedTime(), now)
	}
	if !fi.IsChanged() {
		t.Errorf("fi.IsChanged()=%t; want true", fi.IsChanged())
	}
	m := hashfs.StateMap(digest.SHA256, hfs.State(ctx))
	hfs = nil
	e, ok := m[fullname]
	if !ok {
		var keys []string
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		t.Fatalf("entry for %s not found: %q", fullname, keys)
	}
	if e.Id.ModTime != lfi.ModTime().UnixNano() {
		t.Errorf("entry modtime=%d want=%d", e.Id.ModTime, now.UnixNano())
	}
	if !bytes.Equal(e.CmdHash, cmdhash) {
		t.Errorf("entry cmdhash=%q want=%q", base64.StdEncoding.EncodeToString(e.CmdHash), base64.StdEncoding.EncodeToString(cmdhash))
	}
	lfi, err = os.Lstat(fullname)
	if err != nil {
		t.Fatalf("lstat(%q)=%v; want nil", fullname, err)
	}
	if e.Id.ModTime != lfi.ModTime().UnixNano() {
		t.Errorf("entry modtime=%d lfi=%d", e.Id.ModTime, lfi.ModTime().UnixNano())
	}
}

// Test IsChanged is false after Update from local with restat,
// if stamp file is not changed.
func TestUpdate_FromLocal_Restat_noupdate(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	opt := hashfs.Option{}
	hfs, err := hashfs.New(ctx, opt)
	if err != nil {
		t.Fatalf("New=%v", err)
	}
	defer func() {
		if hfs == nil {
			return
		}
		err := hfs.Close(ctx)
		if err != nil {
			t.Fatalf("hfs.Close=%v", err)
		}
	}()

	fname := "out/siso/gen/foo.stamp"
	fullname := filepath.ToSlash(filepath.Join(dir, fname))
	setupFiles(t, dir, map[string]string{
		fname: "",
	})
	_, err = hfs.Stat(ctx, dir, path.Path(fname))
	if errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Stat(ctx, %q,%q)=%v; want nil", dir, fname, err)
	}
	lfi, err := os.Lstat(fullname)
	if err != nil {
		t.Fatalf("lstat(%q)=%v; want nil", fullname, err)
	}
	pre := hfs.RetrieveUpdateEntries(ctx, dir, []path.Path{path.Path(fname)})

	time.Sleep(1 * time.Microsecond)
	now := time.Now()
	if now.Equal(lfi.ModTime()) {
		t.Fatalf("lfi.ModTime: %v should not be equal to now: %v", lfi.ModTime(), now)
	}
	h := sha256.New()
	h.Write([]byte("command line"))
	cmdhash := h.Sum(nil)
	post := hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, []path.Path{path.Path(fname)})
	entries := computeUpdateEntries(pre, post, true, now, cmdhash)
	err = hfs.Update(ctx, dir, entries)
	if err != nil {
		t.Errorf("Update(ctx, %q, {%q}, %v, cmdhash)=%v; want nil err", dir, fname, now, err)
	}
	fi, err := hfs.Stat(ctx, dir, path.Path(fname))
	if err != nil {
		t.Fatalf("Stat(ctx, %q, %q)=_, %v; want nil err", dir, fname, err)
	}
	if !lfi.ModTime().Equal(fi.ModTime()) {
		t.Errorf("fi.ModTime: %v should equal to %v", fi.ModTime(), lfi.ModTime())
	}
	if !now.Equal(fi.UpdatedTime()) {
		t.Errorf("fi.UpdatedTime: %v should equal to now: %v", fi.UpdatedTime(), now)
	}
	if fi.IsChanged() {
		t.Errorf("fi.IsChanged()=%t; want false", fi.IsChanged())
	}
	m := hashfs.StateMap(digest.SHA256, hfs.State(ctx))
	hfs = nil
	e, ok := m[fullname]
	if !ok {
		var keys []string
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		t.Fatalf("entry for %s not found: %q", fullname, keys)
	}
	if e.Id.ModTime != lfi.ModTime().UnixNano() {
		t.Errorf("entry modtime=%d want=%d", e.Id.ModTime, now.UnixNano())
	}
	if !bytes.Equal(e.CmdHash, cmdhash) {
		t.Errorf("entry cmdhash=%q want=%q", base64.StdEncoding.EncodeToString(e.CmdHash), base64.StdEncoding.EncodeToString(cmdhash))
	}
	lfi, err = os.Lstat(fullname)
	if err != nil {
		t.Fatalf("lstat(%q)=%v; want nil", fullname, err)
	}
	if e.Id.ModTime != lfi.ModTime().UnixNano() {
		t.Errorf("entry modtime=%d lfi=%d", e.Id.ModTime, lfi.ModTime().UnixNano())
	}
}

func TestUpdate_FromLocal_Dir(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	opt := hashfs.Option{}
	hfs, err := hashfs.New(ctx, opt)
	if err != nil {
		t.Fatalf("New=%v", err)
	}
	defer func() {
		if hfs == nil {
			return
		}
		err := hfs.Close(ctx)
		if err != nil {
			t.Fatalf("hfs.Close=%v", err)
		}
	}()

	outname := "out/siso/gen/foo.stamp"
	outdirname := "out/siso/gen"
	pre := hfs.RetrieveUpdateEntries(ctx, dir, []path.Path{path.Path(outname), path.Path(outdirname)})

	setupFiles(t, dir, map[string]string{
		outname: "",
	})
	h := sha256.New()
	h.Write([]byte("command line"))
	cmdhash := h.Sum(nil)
	now := time.Now()

	post := hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, []path.Path{path.Path(outname), path.Path(outdirname)})
	entries := computeUpdateEntries(pre, post, false, now, cmdhash)
	err = hfs.Update(ctx, dir, entries)
	if err != nil {
		t.Errorf("Update(ctx, %q, {%q, %q}, %v, cmdhash)=%v; want nil err", dir, outname, outdirname, now, err)
	}

	// make sure outdirname not clobber outname entry.
	fi, err := hfs.Stat(ctx, dir, path.Path(outname))
	if err != nil {
		t.Fatalf("Stat(ctx, %q, %q)=_, %v; want nil err", dir, outname, err)
	}
	if !fi.IsChanged() {
		t.Errorf("fi.IsChanged()=%t; want true", fi.IsChanged())
	}
	if !bytes.Equal(cmdhash, fi.CmdHash()) {
		t.Errorf("fi.CmdHash=%q; want=%q", fi.CmdHash(), cmdhash)
	}
	m := hashfs.StateMap(digest.SHA256, hfs.State(ctx))
	hfs = nil
	fullname := filepath.ToSlash(filepath.Join(dir, outname))
	e, ok := m[fullname]
	if !ok {
		var keys []string
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		t.Fatalf("entry for %s not found: %q", fullname, keys)
	}
	if e.Id.ModTime != now.UnixNano() {
		t.Errorf("entry modtime=%d want=%d", e.Id.ModTime, now.UnixNano())
	}
	if !bytes.Equal(e.CmdHash, cmdhash) {
		t.Errorf("entry cmdhash=%q want=%q", base64.StdEncoding.EncodeToString(e.CmdHash), base64.StdEncoding.EncodeToString(cmdhash))
	}
	lfi, err := os.Lstat(fullname)
	if err != nil {
		t.Fatalf("lstat(%q)=%v; want nil", fullname, err)
	}
	if e.Id.ModTime != lfi.ModTime().UnixNano() {
		t.Errorf("entry modtime=%d lfi=%d", e.Id.ModTime, lfi.ModTime().UnixNano())
	}
}

func TestUpdate_FromLocal_AbsSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink test on windows")
		return
	}
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	dir2 := t.TempDir()
	dir2, err = filepath.EvalSymlinks(dir2)
	if err != nil {
		t.Fatal(err)
	}
	setupSymlink := func(t *testing.T, fname, target string) string {
		t.Helper()
		fullname := filepath.Join(dir, fname)
		err := os.MkdirAll(filepath.Dir(fullname), 0755)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("symlink %s -> %s", fullname, target)
		err = os.Symlink(target, fullname)
		if err != nil {
			t.Fatal(err)
		}
		return fullname
	}
	setupFile := func(t *testing.T, fname, content string) string {
		t.Helper()
		fullname := filepath.Join(dir2, fname)
		err := os.MkdirAll(filepath.Dir(fullname), 0755)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("writefile %s", fullname)
		err = os.WriteFile(fullname, []byte(content), 0644)
		if err != nil {
			t.Fatal(err)
		}
		return fullname
	}

	realfullname := setupFile(t, "cache/xcode/x.app/Info.plist", "")
	symlinkTarget := filepath.Join(dir2, "cache/xcode")
	symlinkname := setupSymlink(t, "out/siso/sdk/xcode_links", symlinkTarget)
	opt := hashfs.Option{}
	hfs, err := hashfs.New(ctx, opt)
	if err != nil {
		t.Fatalf("New=%v", err)
	}
	defer func() {
		if hfs == nil {
			return
		}
		err := hfs.Close(ctx)
		if err != nil {
			t.Fatalf("hfs.Close=%v", err)
		}
	}()

	outname := "out/siso/sdk/xcode_links/x.app/Info.plist"

	pre := hfs.RetrieveUpdateEntries(ctx, dir, []path.Path{path.Path(outname)})
	h := sha256.New()
	h.Write([]byte("command line"))
	cmdhash := h.Sum(nil)
	now := time.Now()

	post := hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, []path.Path{path.Path(outname)})
	entries := computeUpdateEntries(pre, post, true, now, cmdhash)
	err = hfs.Update(ctx, dir, entries)
	if err != nil {
		t.Errorf("Update(ctx, %q, {%q}, %v, cmdhash)=%v, want nil err", dir, outname, now, err)
	}
	stats := hfs.OS.Stats()
	fi, err := hfs.Stat(ctx, dir, path.Path(outname))
	if err != nil {
		t.Fatalf("Stat(ctx, %q, %q)=_, %v; want nil err", dir, outname, err)
	}
	if fi.IsChanged() {
		// restat=true, so no update
		t.Errorf("fi.IsChanged()=%t; want false", fi.IsChanged())
	}
	if !bytes.Equal(cmdhash, fi.CmdHash()) {
		t.Errorf("fi.CmdHash=%q; want=%q", fi.CmdHash(), cmdhash)
	}
	if !now.Equal(fi.UpdatedTime()) {
		t.Errorf("fi.UpdatedTime=%v; want=%v", fi.UpdatedTime(), now)
	}
	nstats := hfs.OS.Stats()
	if stats.Ops != nstats.Ops {
		t.Errorf("Stat access fs? old=%#v new=%#v", stats, nstats)
	}

	t.Logf("refresh")
	err = hfs.Refresh(ctx)
	if err != nil {
		t.Errorf("Refresh(ctx,%q)=%v; want nil err", dir, err)
	}

	fi, err = hfs.Stat(ctx, dir, path.Path(outname))
	if err != nil {
		t.Fatalf("Stat(ctx, %q, %q)=_, %v; want nil err", dir, outname, err)
	}
	if fi.IsChanged() {
		// restat=true, so no update
		t.Errorf("fi.IsChanged()=%t; want false", fi.IsChanged())
	}
	if !bytes.Equal(cmdhash, fi.CmdHash()) {
		t.Errorf("fi.CmdHash=%q; want=%q", fi.CmdHash(), cmdhash)
	}

	m := hashfs.StateMap(digest.SHA256, hfs.State(ctx))
	hfs = nil
	e, ok := m[realfullname]
	if !ok {
		var keys []string
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		t.Fatalf("entry for %s not found: %q", realfullname, keys)
	}
	if e.Id.ModTime != fi.ModTime().UnixNano() {
		t.Errorf("entry modtime=%d want=%d", e.Id.ModTime, fi.ModTime().UnixNano())
	}
	if !bytes.Equal(e.CmdHash, cmdhash) {
		t.Errorf("entry cmdhash=%q want=%q", base64.StdEncoding.EncodeToString(e.CmdHash), base64.StdEncoding.EncodeToString(cmdhash))
	}
	if e.UpdatedTime != now.UnixNano() {
		t.Errorf("entry updated_time=%v; want=%v", e.UpdatedTime, now.UnixNano())
	}
	e, ok = m[symlinkname]
	if !ok {
		var keys []string
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		t.Fatalf("symlnk entry for %s not found: %q", symlinkname, keys)
	}
	if e.Target != symlinkTarget {
		t.Errorf("target=%q; want=%q", e.Target, symlinkTarget)
	}
}

func TestUpdate_FromLocal_NonLocalSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink test on windows")
		return
	}
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	dir2 := t.TempDir()
	dir2, err = filepath.EvalSymlinks(dir2)
	if err != nil {
		t.Fatal(err)
	}
	setupSymlink := func(t *testing.T, fname, target string) string {
		t.Helper()
		fullname := filepath.Join(dir, fname)
		err := os.MkdirAll(filepath.Dir(fullname), 0755)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("symlink %s -> %s", fullname, target)
		err = os.Symlink(target, fullname)
		if err != nil {
			t.Fatal(err)
		}
		return fullname
	}
	setupFile := func(t *testing.T, fname, content string) string {
		t.Helper()
		fullname := filepath.Join(dir2, fname)
		err := os.MkdirAll(filepath.Dir(fullname), 0755)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("writefile %s", fullname)
		err = os.WriteFile(fullname, []byte(content), 0644)
		if err != nil {
			t.Fatal(err)
		}
		return fullname
	}

	realfullname := setupFile(t, "cache/xcode/x.app/Info.plist", "")
	target := filepath.Join(dir2, "cache/xcode")
	symlinkTarget, err := filepath.Rel(filepath.Join(dir, "out/siso/sdk"), target)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("symlink relpath: %s", symlinkTarget)
	symlinkname := setupSymlink(t, "out/siso/sdk/xcode_links", symlinkTarget)
	opt := hashfs.Option{}
	hfs, err := hashfs.New(ctx, opt)
	if err != nil {
		t.Fatalf("New=%v", err)
	}
	defer func() {
		if hfs == nil {
			return
		}
		err := hfs.Close(ctx)
		if err != nil {
			t.Fatalf("hfs.Close=%v", err)
		}
	}()

	outname := "out/siso/sdk/xcode_links/x.app/Info.plist"
	pre := hfs.RetrieveUpdateEntries(ctx, dir, []path.Path{path.Path(outname)})
	h := sha256.New()
	h.Write([]byte("command line"))
	cmdhash := h.Sum(nil)
	now := time.Now()
	post := hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, []path.Path{path.Path(outname)})
	entries := computeUpdateEntries(pre, post, true, now, cmdhash)
	err = hfs.Update(ctx, dir, entries)
	if err != nil {
		t.Errorf("Update(ctx, %q, {%q}, %v, cmdhash)=%v, want nil err", dir, outname, now, err)
	}
	fi, err := hfs.Stat(ctx, dir, path.Path(outname))
	if err != nil {
		t.Fatalf("Stat(ctx, %q, %q)=_, %v; want nil err", dir, outname, err)
	}
	stats := hfs.OS.Stats()
	if fi.IsChanged() {
		// restat=true, so no update
		t.Errorf("fi.IsChanged()=%t; want false", fi.IsChanged())
	}
	if !bytes.Equal(cmdhash, fi.CmdHash()) {
		t.Errorf("fi.CmdHash=%q; want=%q", fi.CmdHash(), cmdhash)
	}
	if !now.Equal(fi.UpdatedTime()) {
		t.Errorf("fi.UpdatedTime=%v; want=%v", fi.UpdatedTime(), now)
	}
	nstats := hfs.OS.Stats()
	if stats.Ops != nstats.Ops {
		t.Errorf("Stat access fs? old=%#v new=%#v", stats, nstats)
	}
	t.Logf("refresh")
	err = hfs.Refresh(ctx)
	if err != nil {
		t.Errorf("Refresh(ctx,%q)=%v; want nil err", dir, err)
	}

	fi, err = hfs.Stat(ctx, dir, path.Path(outname))
	if err != nil {
		t.Fatalf("Stat(ctx, %q, %q)=_, %v; want nil err", dir, outname, err)
	}
	if fi.IsChanged() {
		// restat=true, so no update
		t.Errorf("fi.IsChanged()=%t; want false", fi.IsChanged())
	}
	if !bytes.Equal(cmdhash, fi.CmdHash()) {
		t.Errorf("fi.CmdHash=%q; want=%q", fi.CmdHash(), cmdhash)
	}

	m := hashfs.StateMap(digest.SHA256, hfs.State(ctx))
	hfs = nil
	e, ok := m[realfullname]
	if !ok {
		var keys []string
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		t.Fatalf("entry for %s not found: %q", realfullname, keys)
	}
	if e.Id.ModTime != fi.ModTime().UnixNano() {
		t.Errorf("entry modtime=%d want=%d", e.Id.ModTime, fi.ModTime().UnixNano())
	}
	if !bytes.Equal(e.CmdHash, cmdhash) {
		t.Errorf("entry cmdhash=%q want=%q", base64.StdEncoding.EncodeToString(e.CmdHash), base64.StdEncoding.EncodeToString(cmdhash))
	}
	if e.UpdatedTime != now.UnixNano() {
		t.Errorf("entry updated_time=%v; want=%v", e.UpdatedTime, now.UnixNano())
	}
	e, ok = m[symlinkname]
	if !ok {
		var keys []string
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		t.Fatalf("symlnk entry for %s not found: %q", symlinkname, keys)
	}
	if e.Target != symlinkTarget {
		t.Errorf("target=%q; want=%q", e.Target, symlinkTarget)
	}
}

// TestUpdate_SymlinkNoChtimes verifies that Update does not call
// os.Chtimes on symlink outputs. os.Chtimes follows symlinks, so calling
// it on a symlink would change the target's mtime, invalidating the
// target in .siso_fs_state.
func TestUpdate_SymlinkNoChtimes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink test on windows")
	}
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	// Create a target file with a known mtime.
	targetPath := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(targetPath, []byte("content"), 0644); err != nil {
		t.Fatal(err)
	}
	targetMtime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(targetPath, time.Time{}, targetMtime); err != nil {
		t.Fatal(err)
	}

	// Create a symlink in the output directory.
	outDir := filepath.Join(dir, "out")
	if err := os.MkdirAll(outDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetPath, filepath.Join(outDir, "link.txt")); err != nil {
		t.Fatal(err)
	}

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)

	// Update with a symlink entry that is local and changed.
	// This is the combination that triggers Chtimes for regular files.
	// It must NOT trigger Chtimes for symlinks.
	entries := []hashfs.UpdateEntry{
		{
			Name: "out/link.txt",
			Entry: &merkletree.Entry{
				Name:   "out/link.txt",
				Target: targetPath,
			},
			Mode:      fs.ModeSymlink | 0644,
			ModTime:   time.Now(),
			IsLocal:   true,
			IsChanged: true,
		},
	}
	if err := hfs.Update(ctx, dir, entries); err != nil {
		t.Fatalf("Update=%v", err)
	}

	// Verify the target file's mtime was NOT changed.
	fi, err := os.Lstat(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.ModTime().Equal(targetMtime) {
		t.Errorf("target mtime changed from %v to %v; Chtimes was incorrectly called on symlink", targetMtime, fi.ModTime())
	}
}

func TestSymlinkDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink test on windows")
		return
	}
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	setupSymlink := func(t *testing.T, fname, target string) {
		t.Helper()
		fullname := filepath.Join(dir, fname)
		err := os.MkdirAll(filepath.Dir(fullname), 0755)
		if err != nil {
			t.Fatal(err)
		}
		err = os.Symlink(target, fullname)
		if err != nil {
			t.Fatal(err)
		}
	}
	setupFile := func(t *testing.T, fname, content string) {
		t.Helper()
		fullname := filepath.Join(dir, fname)
		err := os.MkdirAll(filepath.Dir(fullname), 0755)
		if err != nil {
			t.Fatal(err)
		}
		err = os.WriteFile(fullname, []byte(content), 0644)
		if err != nil {
			t.Fatal(err)
		}
	}

	testcases := []struct {
		name          string
		realfile      string
		symlink       string
		target        string
		symlinkedfile string
	}{
		{
			name:          "macosx",
			realfile:      "build/mac_files/xcode_binaries/Contents/Developer/Platforms/MacOSX.platform/Developer/SDKs/MacOSX.sdk/somefile",
			symlink:       "build/mac_files/xcode_binaries/Contents/Developer/Platforms/MacOSX.platform/Developer/SDKs/MacOSX13.3.sdk",
			target:        "MacOSX.sdk",
			symlinkedfile: "build/mac_files/xcode_binaries/Contents/Developer/Platforms/MacOSX.platform/Developer/SDKs/MacOSX13.3.sdk/somefile",
		},
		{
			name:          "cros",
			realfile:      "build/cros_cache/chrome-sdk/tarballs/sysroot_chromeos-base_chromeos-chrome.tar.xz/chromiumos-image-archive-amd64-generic-public-R117-15563.0.0-sysroot_chromeos-base_chromeos-chrome.tar.xz/usr/include/stdio.h",
			symlink:       "build/cros_cache/chrome-sdk/symlinks/amd64-generic+15563.0.0+sysroot_chromeos-base_chromeos-chrome.tar.xz",
			target:        "../tarballs/sysroot_chromeos-base_chromeos-chrome.tar.xz/chromiumos-image-archive-amd64-generic-public-R117-15563.0.0-sysroot_chromeos-base_chromeos-chrome.tar.xz",
			symlinkedfile: "build/cros_cache/chrome-sdk/symlinks/amd64-generic+15563.0.0+sysroot_chromeos-base_chromeos-chrome.tar.xz/usr/include/stdio.h",
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			setupFile(t, tc.realfile, "")
			setupSymlink(t, tc.symlink, tc.target)
			t.Run("SymlinkFirst", func(t *testing.T) {
				hfs, err := hashfs.New(ctx, hashfs.Option{})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					err := hfs.Close(ctx)
					if err != nil {
						t.Fatal(err)
					}
				})
				fi, err := hfs.Stat(ctx, dir, path.Path(tc.symlink))
				if err != nil {
					t.Fatal(err)
				}
				if fi.Target() != tc.target {
					t.Errorf("hfs.Stat(ctx, dir, %q) target=%q; want=%q", tc.symlink, fi.Target(), tc.target)
				}

				fi, err = hfs.Stat(ctx, dir, path.Path(tc.realfile))
				if err != nil {
					t.Fatal(err)
				}
				if !fi.Mode().IsRegular() {
					t.Errorf("hfs.Stat(ctx, dir, %q) mode=%s; want regular", tc.realfile, fi.Mode())
				}
				fi, err = hfs.Stat(ctx, dir, path.Path(tc.symlinkedfile))
				if err != nil {
					t.Fatal(err)
				}
				if !fi.Mode().IsRegular() {
					t.Errorf("hfs.Stat(ctx, dir, %q) mode=%s; want regular", tc.symlinkedfile, fi.Mode())
				}
			})

			t.Run("SymlinkFileFirst", func(t *testing.T) {
				hfs, err := hashfs.New(ctx, hashfs.Option{})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					err := hfs.Close(ctx)
					if err != nil {
						t.Fatal(err)
					}
				})
				fi, err := hfs.Stat(ctx, dir, path.Path(tc.symlinkedfile))
				if err != nil {
					t.Fatal(err)
				}
				if !fi.Mode().IsRegular() {
					t.Errorf("hfs.Stat(ctx, dir, %q) mode=%s; want regular", tc.symlinkedfile, fi.Mode())
				}
			})

			t.Run("DirFirst", func(t *testing.T) {
				hfs, err := hashfs.New(ctx, hashfs.Option{})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					err := hfs.Close(ctx)
					if err != nil {
						t.Fatal(err)
					}
				})

				fi, err := hfs.Stat(ctx, dir, path.Path(tc.realfile))
				if err != nil {
					t.Fatal(err)
				}
				if !fi.Mode().IsRegular() {
					t.Errorf("hfs.Stat(ctx, dir, %q) mode=%s; want regular", tc.realfile, fi.Mode())
				}

				fi, err = hfs.Stat(ctx, dir, path.Path(tc.symlinkedfile))
				if err != nil {
					t.Fatal(err)
				}
				if !fi.Mode().IsRegular() {
					t.Errorf("hfs.Stat(ctx, dir, %q) mode=%s; want regular", tc.symlinkedfile, fi.Mode())
				}

				fi, err = hfs.Stat(ctx, dir, path.Path(tc.symlink))
				if err != nil {
					t.Fatal(err)
				}
				if fi.Target() != tc.target {
					t.Errorf("hfs.Stat(ctx, dir, %q) target=%q; want=%q", tc.symlink, fi.Target(), tc.target)
				}
			})
		})
	}
}

func TestFlusTohHardlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no hardlink on windows")
		return
	}
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	setupFiles(t, dir, map[string]string{
		"chrome/VERSION": "",
	})
	t.Logf("ln chrome/VERSION out/siso/cronet")
	err = os.MkdirAll(filepath.Join(dir, "out/siso/cronet"), 0755)
	if err != nil {
		t.Fatal(err)
	}
	err = os.Link(filepath.Join(dir, "chrome/VERSION"), filepath.Join(dir, "out/siso/cronet/VERSION"))
	if err != nil {
		t.Fatal(err)
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	verfi, err := os.Stat(filepath.Join(dir, "chrome/VERSION"))
	if err != nil {
		t.Fatalf("Stat(%q) %v; want nil err", "chrome/VERSION", err)
	}
	t.Logf("%T", verfi.Sys())

	verfi2, err := hashFS.Stat(ctx, dir, path.Path("chrome/VERSION"))
	if err != nil {
		t.Fatalf("hashFS.Stat(ctx, dir, %q) %v; want nil err", "chrome/VERSION", err)
	}
	t.Logf("%T", verfi2.Sys())
	if !verfi.ModTime().Equal(verfi2.ModTime()) {
		t.Errorf("modtime differ %q os %v vs hashfs %v", "chrome/VERSION", verfi.ModTime(), verfi2.ModTime())
	}

	now := time.Now()
	cmdhash := []byte("cmdhash")
	t.Logf("copy chrome/VERSION to out/siso/cronet/VERSION at %s", now)
	err = hashFS.Copy(ctx, dir, path.Path("chrome/VERSION"), path.Path("out/siso/cronet/VERSION"), now, cmdhash, nil)
	if err != nil {
		t.Fatalf("hashFS.Copy(ctx, dir, %q, %q, now, cmdhash)=%v; want nil err", "chrome/VERSION", "out/siso/chronet/VERSION", err)
	}
	t.Logf("flush out/siso/cronet/VERSION")
	err = hashFS.Flush(ctx, dir, []path.Path{"out/siso/cronet/VERSION"})
	if err != nil {
		t.Fatalf("hashFS.Flush(ctx, dir, %q)=%v; want nil err", "out/siso/cronet/VERSION", err)
	}
	ofi, err := os.Stat(filepath.Join(dir, "chrome/VERSION"))
	if err != nil {
		t.Fatalf("Stat(%q) %v; want nil err", "chrome/VERSION", err)
	}
	nfi, err := os.Stat(filepath.Join(dir, "out/siso/cronet/VERSION"))
	if err != nil {
		t.Fatalf("Stat(%q) %v; want nil err", "out/siso/cronet/VERSION", err)
	}
	if !verfi.ModTime().Equal(ofi.ModTime()) {
		t.Errorf("modtime unexpected updated %q %v -> %v", "chrome/VERSION", verfi.ModTime(), ofi.ModTime())
	}
	if ofi.ModTime().Equal(nfi.ModTime()) {
		t.Errorf("modtime unexpected matches %q %v == %q %v", "chrome/VERSION", ofi.ModTime(), "out/siso/cronet/VERSION", nfi.ModTime())
	}
	if !nfi.ModTime().Equal(now) {
		t.Errorf("modtime not set correctly %q %v != %v", "out/siso/cronet/VERSION", nfi.ModTime(), now)
	}
}

// TestFlushHardlinkSameSource tests that flushing a file that shares an
// inode with another (via hardlink) whose entry source points to itself
// (e.g. Copy to self with new mtime) does not modify the mtime of the
// other file sharing the inode.
func TestFlushHardlinkSameSource(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no hardlink on windows")
		return
	}
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	setupFiles(t, dir, map[string]string{
		"subdir/original": "some data",
	})
	// Create a hardlink so both paths share the same inode.
	err = os.Link(
		filepath.Join(dir, "subdir/original"),
		filepath.Join(dir, "subdir/hardlink"),
	)
	if err != nil {
		t.Fatal(err)
	}

	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)

	// Stat both files into hashfs. The entry for "subdir/hardlink"
	// gets src = FileSource("subdir/hardlink"), i.e. source == target.
	_, err = hashFS.Stat(ctx, dir, "subdir/original")
	if err != nil {
		t.Fatal(err)
	}
	_, err = hashFS.Stat(ctx, dir, "subdir/hardlink")
	if err != nil {
		t.Fatal(err)
	}

	origFi, err := os.Stat(filepath.Join(dir, "subdir/original"))
	if err != nil {
		t.Fatal(err)
	}
	origMtime := origFi.ModTime()

	// Copy hardlink to itself with a new mtime.
	// This keeps the entry's source pointing at "subdir/hardlink"
	// but changes the entry's mtime.
	time.Sleep(10 * time.Millisecond)
	now := time.Now()
	err = hashFS.Copy(ctx, dir, "subdir/hardlink", "subdir/hardlink", now, []byte("cmdhash"), nil)
	if err != nil {
		t.Fatal(err)
	}

	err = hashFS.Flush(ctx, dir, []path.Path{"subdir/hardlink"})
	if err != nil {
		t.Fatal(err)
	}

	// The hardlink should have been broken and given the new mtime.
	hlFi, err := os.Stat(filepath.Join(dir, "subdir/hardlink"))
	if err != nil {
		t.Fatal(err)
	}
	if !hlFi.ModTime().Equal(now) {
		t.Errorf("hardlink mtime = %v, want %v", hlFi.ModTime(), now)
	}

	// The original file's mtime must NOT have changed.
	oFi, err := os.Stat(filepath.Join(dir, "subdir/original"))
	if err != nil {
		t.Fatal(err)
	}
	if !oFi.ModTime().Equal(origMtime) {
		t.Errorf("original mtime changed: %v -> %v (hardlink not broken)", origMtime, oFi.ModTime())
	}
}

// to test up cog for xattr test, see http://shortn/_m41XtnJUGu
var (
	xattrTestDir  = flag.String("xattr_test_dir", "", "workspace dir for TestXattr")
	xattrTestPath = flag.String("xattr_test_path", "", "test path for TestXattr")
	xattrName     = flag.String("xattr_test_name", "", "xattr name for TestXattr")
)

func TestXattr(t *testing.T) {
	if *xattrTestDir == "" || *xattrTestPath == "" || *xattrName == "" {
		t.Skip("use --xattr_test_dir, --xattr_test_path, --xattr_name")
	}
	dir := *xattrTestDir
	file := *xattrTestPath
	ctx := t.Context()
	wantDigest := func() digest.Digest {
		hashFS, err := hashfs.New(ctx, hashfs.Option{})
		if err != nil {
			t.Fatal(err)
		}
		defer hashFS.Close(ctx)
		ents, err := hashFS.Entries(ctx, dir, []path.Path{path.Path(file)})
		if err != nil {
			t.Fatal(err)
		}
		if len(ents) == 0 {
			t.Fatalf("hashFS.Entries(ctx, %q, %q); no ents", dir, file)
		}
		return ents[0].Data.Digest()
	}()
	t.Logf("digest of %s/%s = %v", dir, file, wantDigest)

	hashFS, err := hashfs.New(ctx, hashfs.Option{
		OSFSOption: osfs.Option{
			DigestXattrName: *xattrName,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	ents, err := hashFS.Entries(ctx, dir, []path.Path{path.Path(file)})
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) == 0 {
		t.Fatalf("hashFS.Entries(ctx, %q, %q); no ents", dir, file)
	}
	if got := ents[0].Data.Digest(); got != wantDigest {
		t.Errorf("digest %v; want %v", got, wantDigest)
	}
	stats := hashFS.OS.Stats()
	if stats.RBytes > 0 {
		t.Errorf("read %d; want 0", stats.RBytes)
	}
}

func TestRefresh(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hashFS.Close(ctx)
	setupFiles(t, dir, map[string]string{
		"out/siso/gen/expected.json": "[]",
	})
	fi, err := hashFS.Stat(ctx, dir, path.Path("out/siso/gen/expected.json"))
	if err != nil {
		t.Fatalf("hashfs.Stat(ctx, %q, %q)=%v, %v; want nil err", dir, "out/siso/gen/expected.json", fi, err)
	}
	omtime := fi.ModTime()
	time.Sleep(1 * time.Microsecond)
	setupFiles(t, dir, map[string]string{
		"out/siso/gen/expected.json": `["foo"]`,
	})
	fullname := filepath.Join(dir, "out/siso/gen/expected.json")
	err = os.Chtimes(fullname, time.Time{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	lfi, err := os.Stat(fullname)
	if err != nil {
		t.Fatalf("stat(%q)=%v, %v; want nil err", fullname, lfi, err)
	}
	nmtime := lfi.ModTime()
	if !nmtime.After(omtime) {
		t.Errorf("disk mtime=%v must be newer than state mtime=%v", nmtime, omtime)
	}
	err = hashFS.Refresh(ctx)
	if err != nil {
		t.Fatalf("hashFS.Refresh(ctx, %q)=%v; want nil err", dir, err)
	}
	// fullname should be invalidated after Refresh, so not exist in state,
	// or properly refreshed.
	m := hashfs.StateMap(digest.SHA256, hashFS.State(ctx))
	ent, ok := m[fullname]
	if ok {
		// if exists, mtime should match with local disk.
		if ent.Id == nil {
			t.Fatalf("entry for %s: Id should exists", fullname)
		}
		mtime := time.Unix(0, ent.Id.ModTime)
		if !mtime.Equal(nmtime) {
			t.Fatalf("entry for %s exists: mtime=%s; want=%s", fullname, mtime, nmtime)
		}
	}
}

var flushTestNames []string

func init() {
	flushTestNames = []string{
		"empty-dir",
		"subdir",
		"subdir/empty-file",
		"subdir/some-file",
	}
	if runtime.GOOS != "windows" {
		flushTestNames = append(flushTestNames, "subdir/hardlink", "subdir/symlink")
	}
	flushTestNames = append(flushTestNames, "new-entry", "new-subdir/new-entry")
}

func setupForFlush(t *testing.T) (*hashfs.HashFS, string) {
	t.Helper()
	ctx := t.Context()

	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	dirname := filepath.Join(dir, "empty-dir")
	err = os.MkdirAll(dirname, 0755)
	if err != nil {
		t.Fatal(err)
	}
	dirname = filepath.Join(dir, "subdir")
	err = os.MkdirAll(dirname, 0755)
	if err != nil {
		t.Fatal(err)
	}
	fname := filepath.Join(dirname, "empty-file")
	err = os.WriteFile(fname, nil, 0644)
	if err != nil {
		t.Fatal(err)
	}
	fname = filepath.Join(dirname, "some-file")
	err = os.WriteFile(fname, []byte("some data"), 0644)
	if err != nil {
		t.Fatal(err)
	}
	lfi, err := os.Lstat(fname)
	if err != nil {
		t.Fatal(err)
	}
	someFileMtime := lfi.ModTime()

	if runtime.GOOS != "windows" {
		lname := filepath.Join(dirname, "hardlink")
		err = os.Link(fname, lname)
		if err != nil {
			t.Fatal(err)
		}

		lfi, err := os.Lstat(lname)
		if err != nil {
			t.Fatal(err)
		}
		if !someFileMtime.Equal(lfi.ModTime()) {
			t.Fatalf("hardlink mtime %v != some-file mtime %v", lfi.ModTime(), someFileMtime)
		}

		sname := filepath.Join(dirname, "symlink")
		err = os.Symlink(filepath.Base(fname), sname)
		if err != nil {
			t.Fatal(err)
		}
	}

	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hashFS.Close(ctx) })

	for _, name := range flushTestNames {
		_, err := hashFS.Stat(ctx, dir, path.Path(name))
		switch name {
		case "new-entry", "new-subdir/new-entry":
			if err == nil {
				t.Errorf("Stat(ctx, dir, %q)=_, %v; want error", name, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("Stat(ctx, dir, %q)=_, %v; want nil err", name, err)
		}
	}
	return hashFS, dir
}

func TestMkdirFlush(t *testing.T) {
	ctx := t.Context()

	for _, name := range flushTestNames {
		t.Run(name, func(t *testing.T) {
			hashFS, dir := setupForFlush(t)
			err := hashFS.Mkdir(ctx, dir, path.Path(name), nil, nil)
			switch name {
			case "empty-dir", "subdir", "new-entry", "new-subdir/new-entry":
				if err != nil {
					t.Fatalf("Mkdir(ctx, dir, %q)=%v; want nil err", name, err)
				}
			default:
				if err == nil {
					t.Fatalf("Mkdir(ctx, dir, %q)=%v; want not a directory err", name, err)
				}
				return
			}
			fi, err := hashFS.Stat(ctx, dir, path.Path(name))
			if err != nil {
				t.Fatalf("Stat(ctx, dir, %q)=%v, %v; want nil err", name, fi, err)
			}
			mtime := fi.ModTime()
			err = hashFS.Flush(ctx, dir, []path.Path{path.Path(name)})
			if err != nil {
				t.Fatalf("Flush(ctx, dir, {%q})=%v; want nil err", name, err)
			}
			lfi, err := os.Lstat(filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("Lstat(%q)=%v, %v; want nil err", name, lfi, err)
			}
			if !lfi.IsDir() {
				t.Errorf("isdir=%t; want true", lfi.IsDir())
			}
			if !mtime.Equal(lfi.ModTime()) {
				t.Errorf("mtime: hashfs=%v disk=%v", mtime, lfi.ModTime())
			}
		})
	}
}

func TestMkdirFlush_mtime(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		err := hfs.Close(ctx)
		if err != nil {
			t.Errorf("hfs.Close=%v", err)
		}
	})

	h := sha256.New()
	h.Write([]byte("command line"))
	cmdhash := h.Sum(nil)
	dirname := "out/siso/ios/build/bots/scripts"
	err = hfs.Mkdir(ctx, dir, path.Path(dirname), cmdhash, nil)
	if err != nil {
		t.Fatalf("mkdir(ctx, %q, %q, %q)=%v; want nil err", dir, dirname, cmdhash, err)
	}
	fi, err := hfs.Stat(ctx, dir, path.Path(dirname))
	if err != nil {
		t.Fatalf("stat(ctx, %q, %q)=_, %v; want nil err", dir, dirname, err)
	}
	time.Sleep(100 * time.Millisecond)
	now := time.Now()
	if now.Equal(fi.ModTime()) {
		t.Errorf("now=%v should not equal to mtime=%v", now, fi.ModTime())
	}
	fullpath := filepath.Join(dir, dirname)
	err = os.Chtimes(fullpath, time.Time{}, now)
	if err != nil {
		t.Errorf("os.Chtimes(%s, %v, %v)=%v; want nil err", fullpath, time.Time{}, now, err)
	}
	lfi, err := os.Lstat(fullpath)
	if err != nil {
		t.Errorf("os.Lstat(%s)=_, %v; want nil err", fullpath, err)
	}
	if fi.ModTime().Equal(lfi.ModTime()) {
		t.Errorf("fi.mtime=%v should not equal to lfi.modtime=%v", fi.ModTime(), lfi.ModTime())
	}
	err = hfs.Flush(ctx, dir, []path.Path{path.Path(dirname)})
	if err != nil {
		t.Errorf("flush(ctx, %q, {%q})=%v; want nil err", dir, dirname, err)
	}
	lfi, err = os.Lstat(fullpath)
	if err != nil {
		t.Errorf("os.Lstat(%s)=_, %v; want nil err", fullpath, err)
	}
	if !fi.ModTime().Equal(lfi.ModTime()) {
		t.Errorf("fi.mtime=%v should be equal to lfi.modtime=%v", fi.ModTime(), lfi.ModTime())
	}
}

// TestFlushDir_ExpandsChildren verifies flushing a directory entry materializes
// its children to disk, not just the directory node, so a remote directory
// output whose contents are still in CAS lands fully for a local consumer.
func TestFlushDir_ExpandsChildren(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	h := sha256.New()
	h.Write([]byte("dir output step"))
	cmdhash := h.Sum(nil)
	now := time.Now()

	mkFile := func(name, content string) hashfs.UpdateEntry {
		return hashfs.UpdateEntry{
			Name:        path.Path(name),
			Entry:       &merkletree.Entry{Name: path.Path(name), Data: blob.FromBytes(digest.SHA256, name, []byte(content))},
			Mode:        0644,
			ModTime:     now,
			CmdHash:     cmdhash,
			UpdatedTime: now,
			IsChanged:   true,
		}
	}
	mkDir := func(name string) hashfs.UpdateEntry {
		return hashfs.UpdateEntry{
			Name:        path.Path(name),
			Entry:       &merkletree.Entry{Name: path.Path(name)},
			Mode:        fs.ModeDir | 0755,
			ModTime:     now,
			CmdHash:     cmdhash,
			UpdatedTime: now,
			IsChanged:   true,
		}
	}
	entries := []hashfs.UpdateEntry{
		mkDir("gen"),
		mkFile("gen/a", "AAA"),
		mkDir("gen/sub"),
		mkFile("gen/sub/b", "BBB"),
	}
	if err := hfs.Update(ctx, dir, entries); err != nil {
		t.Fatal(err)
	}

	// Precondition: children are recorded in hashfs but not on disk.
	for _, rel := range []string{"gen/a", "gen/sub/b"} {
		if _, err := os.Lstat(filepath.Join(dir, rel)); err == nil {
			t.Fatalf("precondition: %q already on disk", rel)
		}
	}

	// Flush only the directory artifact (trailing slash); its children must
	// come with it.
	if err := hfs.Flush(ctx, dir, []path.Path{"gen/"}); err != nil {
		t.Fatalf("Flush(gen/)=%v", err)
	}

	for _, tc := range []struct{ rel, want string }{
		{"gen/a", "AAA"},
		{"gen/sub/b", "BBB"},
	} {
		got, err := os.ReadFile(filepath.Join(dir, tc.rel))
		if err != nil {
			t.Errorf("flushed dir child %q not on disk: %v", tc.rel, err)
			continue
		}
		if string(got) != tc.want {
			t.Errorf("%q = %q; want %q", tc.rel, got, tc.want)
		}
	}
}

// TestFlushDir_RestoresMtime verifies Flush restores each materialized
// directory's mtime to its recorded value. Writing members into a directory
// bumps the directory's on-disk mtime, so without the post-flush restore the
// directory would mismatch its .siso_fs_state mtime on reload and be
// spuriously invalidated, forcing a needless rebuild.
func TestFlushDir_RestoresMtime(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	h := sha256.New()
	h.Write([]byte("dir output step"))
	cmdhash := h.Sum(nil)
	// A recorded mtime that's clearly in the past: if the restore is
	// skipped, the member writes leave each directory's mtime at the
	// current time, an hour later than this value.
	recorded := time.Now().Add(-time.Hour)

	mkFile := func(name, content string) hashfs.UpdateEntry {
		return hashfs.UpdateEntry{
			Name:        path.Path(name),
			Entry:       &merkletree.Entry{Name: path.Path(name), Data: blob.FromBytes(digest.SHA256, name, []byte(content))},
			Mode:        0644,
			ModTime:     recorded,
			CmdHash:     cmdhash,
			UpdatedTime: recorded,
			IsChanged:   true,
		}
	}
	mkDir := func(name string) hashfs.UpdateEntry {
		return hashfs.UpdateEntry{
			Name:        path.Path(name),
			Entry:       &merkletree.Entry{Name: path.Path(name)},
			Mode:        fs.ModeDir | 0755,
			ModTime:     recorded,
			CmdHash:     cmdhash,
			UpdatedTime: recorded,
			IsChanged:   true,
		}
	}
	if err := hfs.Update(ctx, dir, []hashfs.UpdateEntry{
		mkDir("gen"),
		mkFile("gen/a", "AAA"),
		mkDir("gen/sub"),
		mkFile("gen/sub/b", "BBB"),
	}); err != nil {
		t.Fatal(err)
	}

	if err := hfs.Flush(ctx, dir, []path.Path{"gen/"}); err != nil {
		t.Fatalf("Flush(gen/)=%v", err)
	}

	// Both the root and the subdirectory had members written into them, so
	// both must be restored to the recorded mtime, not the wall-clock time
	// of the member writes.
	for _, rel := range []string{"gen", "gen/sub"} {
		fi, err := os.Lstat(filepath.Join(dir, rel))
		if err != nil {
			t.Fatalf("Lstat(%q)=%v", rel, err)
		}
		if !fi.ModTime().Equal(recorded) {
			t.Errorf("flushed dir %q mtime = %v; want recorded %v (member writes bumped it and the post-flush restore did not reset it)", rel, fi.ModTime(), recorded)
		}
	}
}

// TestFlushDir_RestoresLocalReadyDirMtime covers a generated directory that
// is already local-ready when a trailing-slash flush writes new members
// beneath it. The member writes bump the directory's on-disk mtime, so it
// must be restored to the recorded value even though the directory needed no
// materialization itself; otherwise the saved state no longer matches disk
// and the next build spuriously invalidates the directory output.
func TestFlushDir_RestoresLocalReadyDirMtime(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}

	h := sha256.New()
	h.Write([]byte("dir output step"))
	cmdhash := h.Sum(nil)
	// A recorded mtime that's clearly in the past: if the restore is
	// skipped, the directory's mtime stays at the current time, an hour
	// later than this value.
	recorded := time.Now().Add(-time.Hour)

	mkFile := func(name, content string) hashfs.UpdateEntry {
		return hashfs.UpdateEntry{
			Name:        path.Path(name),
			Entry:       &merkletree.Entry{Name: path.Path(name), Data: blob.FromBytes(digest.SHA256, name, []byte(content))},
			Mode:        0644,
			ModTime:     recorded,
			CmdHash:     cmdhash,
			UpdatedTime: recorded,
			IsChanged:   true,
		}
	}
	if err := hfs.Update(ctx, dir, []hashfs.UpdateEntry{
		{
			Name:        "gen",
			Entry:       &merkletree.Entry{Name: "gen"},
			Mode:        fs.ModeDir | 0755,
			ModTime:     recorded,
			CmdHash:     cmdhash,
			UpdatedTime: recorded,
			IsChanged:   true,
		},
		mkFile("gen/a", "AAA"),
	}); err != nil {
		t.Fatal(err)
	}
	// First flush materializes gen and sets its mtime; gen is local-ready from
	// here on.
	if err := hfs.Flush(ctx, dir, []path.Path{"gen/"}); err != nil {
		t.Fatalf("Flush(gen/)=%v", err)
	}
	fi, err := os.Lstat(filepath.Join(dir, "gen"))
	if err != nil {
		t.Fatal(err)
	}
	if !fi.ModTime().Equal(recorded) {
		t.Fatalf("materialized dir mtime = %v; want recorded %v", fi.ModTime(), recorded)
	}

	// A later step generates another member without flushing it.
	if err := hfs.Update(ctx, dir, []hashfs.UpdateEntry{
		mkFile("gen/b", "BBB"),
	}); err != nil {
		t.Fatal(err)
	}
	// This flush takes the local-ready path for gen, then writes gen/b into it.
	if err := hfs.Flush(ctx, dir, []path.Path{"gen/"}); err != nil {
		t.Fatalf("Flush(gen/)=%v", err)
	}

	b, err := os.ReadFile(filepath.Join(dir, "gen/b"))
	if err != nil || string(b) != "BBB" {
		t.Fatalf("gen/b = %q, err=%v; want %q written by the flush", b, err, "BBB")
	}
	fi, err = os.Lstat(filepath.Join(dir, "gen"))
	if err != nil {
		t.Fatal(err)
	}
	if !fi.ModTime().Equal(recorded) {
		t.Errorf("local-ready dir mtime after member flush = %v; want recorded %v (member write bumped it and the restore skipped the local-ready dir)", fi.ModTime(), recorded)
	}
}

func TestWriteEmptyFlush(t *testing.T) {
	ctx := t.Context()

	for _, name := range flushTestNames {
		t.Run(name, func(t *testing.T) {
			hashFS, dir := setupForFlush(t)
			now := time.Now()
			err := hashFS.WriteFile(ctx, dir, path.Path(name), nil, false, now, []byte("cmdhash"), nil)
			if err != nil {
				t.Fatalf("WriteFile(ctx, dir, %q, nil, false, now, cmdhash)=%v; want nil err", name, err)
			}
			fi, err := hashFS.Stat(ctx, dir, path.Path(name))
			if err != nil {
				t.Fatalf("Stat(ctx, dir, %q)=%v, %v; want nil err", name, fi, err)
			}
			if !fi.IsChanged() {
				t.Errorf("IsChanged=%t; want true", fi.IsChanged())
			}
			mtime := fi.ModTime()
			if !mtime.Equal(now) {
				t.Errorf("mtime %v != %v", mtime, now)
			}
			err = hashFS.Flush(ctx, dir, []path.Path{path.Path(name)})
			if err != nil {
				t.Fatalf("Flush(ctx, dir, {%q})=%v; want nil err", name, err)
			}
			lfi, err := os.Lstat(filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("Lstat(%q)=%v, %v; want nil err", name, lfi, err)
			}
			if !lfi.Mode().IsRegular() {
				t.Errorf("isRegular=%t; want true", lfi.Mode().IsRegular())
			}
			if !mtime.Equal(lfi.ModTime()) {
				t.Errorf("mtime: hashfs=%v disk=%v", mtime, lfi.ModTime())
			}
			if name == "hardlink" {
				ofi, err := os.Lstat(filepath.Join(dir, "subdir/some-file"))
				if err != nil {
					t.Fatalf("Lstat(%q)=%v, %v; want nil err", "subdir/some-file", ofi, err)
				}
				if ofi.ModTime().Equal(lfi.ModTime()) {
					t.Errorf("mtime hardlink changes some-file: %v", ofi.ModTime())
				}
			}
		})
	}
}

func TestWriteDataFlush(t *testing.T) {
	ctx := t.Context()

	for _, name := range flushTestNames {
		t.Run(name, func(t *testing.T) {
			hashFS, dir := setupForFlush(t)
			now := time.Now()
			err := hashFS.WriteFile(ctx, dir, path.Path(name), []byte("new data"), false, now, []byte("new-cmd-hash"), nil)
			if err != nil {
				t.Fatalf("WriteFile(ctx, dir, %q, data, false, now, cmdhash)=%v; want nil err", name, err)
			}
			fi, err := hashFS.Stat(ctx, dir, path.Path(name))
			if err != nil {
				t.Fatalf("Stat(ctx, dir, %q)=%v, %v; want nil err", name, fi, err)
			}
			if !fi.IsChanged() {
				t.Errorf("IsChanged=%t; want true", fi.IsChanged())
			}

			mtime := fi.ModTime()
			if !mtime.Equal(now) {
				t.Errorf("mtime %v != %v", mtime, now)
			}
			err = hashFS.Flush(ctx, dir, []path.Path{path.Path(name)})
			if err != nil {
				t.Fatalf("Flush(ctx, dir, {%q})=%v; want nil err", name, err)
			}
			lfi, err := os.Lstat(filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("Lstat(%q)=%v, %v; want nil err", name, lfi, err)
			}
			if !lfi.Mode().IsRegular() {
				t.Errorf("isRegular=%t; want true", lfi.Mode().IsRegular())
			}
			if !mtime.Equal(lfi.ModTime()) {
				t.Errorf("mtime: hashfs=%v disk=%v", mtime, lfi.ModTime())
			}
			if name == "hardlink" {
				ofi, err := os.Lstat(filepath.Join(dir, "subdir/some-file"))
				if err != nil {
					t.Fatalf("Lstat(%q)=%v, %v; want nil err", "subdir/some-file", ofi, err)
				}
				if ofi.ModTime().Equal(lfi.ModTime()) {
					t.Errorf("mtime hardlink changes some-file: %v", ofi.ModTime())
				}
			}
		})
	}
}

func update(ctx context.Context, hfs *hashfs.HashFS, dir string, entries []merkletree.Entry, mtime time.Time, cmdhash []byte, action digest.Digest) error {
	ents := make([]hashfs.UpdateEntry, 0, len(entries))
	for _, ent := range entries {
		mode := fs.FileMode(0644)
		switch {
		case !ent.Data.IsZero():
			if ent.IsExecutable {
				mode |= 0111
			}
		case ent.Target != "":
			mode = 0644 | fs.ModeSymlink
		default: // directory
			mode = 0755 | fs.ModeDir
		}

		ents = append(ents, hashfs.UpdateEntry{
			Name:        ent.Name,
			Entry:       &ent,
			Mode:        mode,
			ModTime:     mtime,
			CmdHash:     cmdhash,
			Action:      action,
			UpdatedTime: mtime,
			IsChanged:   true,
		})
	}
	return hfs.Update(ctx, dir, ents)
}

func TestUpdate_WithLocalFlush(t *testing.T) {
	ctx := t.Context()
	osfs := osfs.New(ctx, "fs", osfs.Option{})

	for _, name := range flushTestNames {
		t.Run(name, func(t *testing.T) {
			hashFS, dir := setupForFlush(t)
			now := time.Now()
			switch name {
			case "empty-dir", "subdir", "new-entry", "new-subdir/new-entry":
				return
			}
			data, err := blob.FromLocalFile(ctx, digest.SHA256, osfs.FileSource(filepath.Join(dir, name), -1))
			if err != nil {
				t.Fatalf("blob.FromLocalFile(ctx, {%q})=%v, %v; want nil err", filepath.Join(dir, name), data, err)
			}
			err = update(ctx, hashFS, dir, []merkletree.Entry{
				{
					Name: path.Path(name),
					Data: data,
				},
			}, now, []byte("new-cmd-hash"), digest.Digest{})
			if err != nil {
				t.Fatalf("update(ctx, dir, []{%q}, now, cmdhash, actionDigest)=%v; want nil err", name, err)
			}
			fi, err := hashFS.Stat(ctx, dir, path.Path(name))
			if err != nil {
				t.Fatalf("Stat(ctx, dir, %q)=%v, %v; want nil err", name, fi, err)
			}
			mtime := fi.ModTime()
			if !mtime.Equal(now) {
				t.Errorf("mtime %v != %v", mtime, now)
			}
			err = hashFS.Flush(ctx, dir, []path.Path{path.Path(name)})
			if err != nil {
				t.Fatalf("Flush(ctx, dir, {%q})=%v; want nil err", name, err)
			}
			lfi, err := os.Lstat(filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("Lstat(%q)=%v, %v; want nil err", name, lfi, err)
			}
			if !lfi.Mode().IsRegular() {
				t.Errorf("isRegular=%t; want true", lfi.Mode().IsRegular())
			}
			if !mtime.Equal(lfi.ModTime()) {
				t.Errorf("mtime: hashfs=%v disk=%v", mtime, lfi.ModTime())
			}
			if name == "hardlink" {
				ofi, err := os.Lstat(filepath.Join(dir, "subdir/some-file"))
				if err != nil {
					t.Fatalf("Lstat(%q)=%v, %v; want nil err", "subdir/some-file", ofi, err)
				}
				if ofi.ModTime().Equal(lfi.ModTime()) {
					t.Errorf("mtime hardlink changes some-file: %v", ofi.ModTime())
				}
			}
		})
	}
}

func TestSymlinkFlush(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("no symlink on windows")
		return
	}
	ctx := t.Context()

	for _, name := range flushTestNames {
		t.Run(name, func(t *testing.T) {
			hashFS, dir := setupForFlush(t)
			target := filepath.Join(dir, "subdir/some-file")
			// macOS `os.RemoveAll` takes a very long time processing a self-referencing symlink loop.
			// Rename it so that it is no longer self-referencing.
			if name == "subdir/some-file" {
				t.Cleanup(func() {
					if err := os.Rename(filepath.Join(dir, name), filepath.Join(dir, "subdir/some-file.test-cleanup-rename")); err != nil {
						t.Logf("cleanup rename failed: %v", err)
					}
				})
			}
			now := time.Now()
			err := hashFS.Symlink(ctx, dir, target, path.Path(name), now, []byte("cmdhash"), nil)
			if err != nil {
				t.Fatalf("Symlink(ctx, dir, %q, %q, now, cmdhash)=%v; want nil err", target, name, err)
			}
			fi, err := hashFS.Stat(ctx, dir, path.Path(name))
			if err != nil {
				t.Fatalf("Stat(ctx, dir, %q)=%v, %v; want nil err", name, fi, err)
			}
			mtime := fi.ModTime()
			if !mtime.Equal(now) {
				t.Errorf("mtime %v != %v", mtime, now)
			}
			err = hashFS.Flush(ctx, dir, []path.Path{path.Path(name)})
			if err != nil {
				t.Fatalf("Flush(ctx, dir, {%q})=%v; want nil err", name, err)
			}
			lfi, err := os.Lstat(filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("Lstat(%q)=%v, %v; want nil err", name, lfi, err)
			}
			if lfi.Mode().Type() != fs.ModeSymlink {
				t.Errorf("mode.type=%s; want %s", lfi.Mode().Type(), fs.ModeSymlink)
			}
			// does not care mtime of symlink itself.
			// TODO: check mtime of symlink?
		})
	}
}

func TestRemoveFlush(t *testing.T) {
	ctx := t.Context()

	for _, name := range flushTestNames {
		t.Run(name, func(t *testing.T) {
			hashFS, dir := setupForFlush(t)
			err := hashFS.Remove(ctx, dir, path.Path(name))
			if err != nil {
				t.Fatalf("Remove(ctx, dir, %q)=%v; want nil err", name, err)
			}
			fi, err := hashFS.Stat(ctx, dir, path.Path(name))
			if !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("Stat(ctx, dir, %q)=%v, %v; want %v", name, fi, err, fs.ErrNotExist)
			}
			err = hashFS.Flush(ctx, dir, []path.Path{path.Path(name)})
			if name == "subdir" {
				if err == nil {
					t.Errorf("Flush(ctx, dir, {%q})=%v; want %v", name, err, syscall.ENOTEMPTY)
				}
				return
			}
			if err != nil {
				t.Fatalf("Flush(ctx, dir, {%q})=%v; want nil err", name, err)
			}
			lfi, err := os.Lstat(filepath.Join(dir, name))
			if !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("Lstat(%q)=%v, %v; want %v", name, lfi, err, fs.ErrNotExist)
			}
		})
	}
}

func TestEntries_Symlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("no symlink on windows")
	}
	ctx := t.Context()
	dir := t.TempDir()

	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		err := hashFS.Close(ctx)
		if err != nil {
			t.Error(err)
		}
	})

	err = os.Mkdir(filepath.Join(dir, "dir"), 0755)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Join(dir, "dir", "foo"), nil, 0644)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink("dir", filepath.Join(dir, "symlink_dir"))
	if err != nil {
		t.Fatal(err)
	}

	ents, err := hashFS.Entries(ctx, dir, []path.Path{"dir", "symlink_dir", "dir/foo", "symlink_dir/foo"})
	if err != nil {
		t.Fatal(err)
	}

	want := []merkletree.Entry{
		{Name: "dir"},
		{Name: "symlink_dir", Target: "dir"},
		{Name: "dir/foo", Data: blob.FromBytes(digest.SHA256, "", nil)},
		{Name: "symlink_dir/foo", Data: blob.FromBytes(digest.SHA256, "", nil)},
	}

	if diff := cmp.Diff(want, ents, cmp.Transformer("digest", func(d blob.Data) digest.Digest {
		return d.Digest()
	})); diff != "" {
		t.Errorf("hashFS.Entries() diff -want +got:\n%s", diff)
	}
}

func TestEntries_EscapedSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("no symlink on windows")
	}
	ctx := t.Context()
	workspaceRoot := t.TempDir()
	externalDir := t.TempDir()
	externalRelPath, err := filepath.Rel(workspaceRoot, externalDir)
	if err != nil || filepath.IsLocal(externalRelPath) {
		t.Fatalf("externalDir %q is not outside workspaceRoot %q: rel=%s, %v", externalDir, workspaceRoot, externalRelPath, err)
	}
	t.Logf("workspaceRoot=%s externalDir=%s externalRelPath=%s", workspaceRoot, externalDir, externalRelPath)

	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		err := hashFS.Close(ctx)
		if err != nil {
			t.Error(err)
		}
	}()

	createFile := func(root, name, data string) merkletree.Entry {
		err := hashFS.WriteFile(ctx, root, path.Path(name), []byte(data), false, time.Now(), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		ents, err := hashFS.Entries(ctx, root, []path.Path{path.Path(name)})
		if err != nil {
			t.Fatal(err)
		}
		if len(ents) != 1 {
			t.Fatalf("len(ents)=%d; want 1", len(ents))
		}
		t.Logf("%s/%s=%s", root, name, ents[0].Data.Digest())
		return ents[0]
	}
	createSymlink := func(root, name, target string) {
		err := hashFS.Symlink(ctx, root, target, path.Path(name), time.Now(), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
	}

	entMap := make(map[string]merkletree.Entry)

	entMap["/ext/file"] = createFile(externalDir, "file", "/ext/file")
	entMap["/ext/subdir/file"] = createFile(externalDir, "subdir/file", "/ext/subdir/file")
	createSymlink(workspaceRoot, "absEscapedSymlink", filepath.Join(externalDir, "file"))
	createSymlink(workspaceRoot, "absEscapedSymlinkDir", externalDir)
	createSymlink(workspaceRoot, "escapedSymlink", filepath.Join(externalRelPath, "file"))
	createSymlink(workspaceRoot, "escapedSymlinkDir", externalRelPath)

	entMap["file"] = createFile(workspaceRoot, "file", "file")
	createSymlink(workspaceRoot, "localSymlink", "file")
	entMap["subdir/file"] = createFile(workspaceRoot, "subdir/file", "subdir/file")
	createSymlink(workspaceRoot, "subdir/localSymlink", "../file")

	ents, err := hashFS.Entries(ctx, workspaceRoot, []path.Path{
		"absEscapedSymlink",
		"absEscapedSymlinkDir",
		"absEscapedSymlinkDir/file",
		"absEscapedSymlinkDir/subdir/file",
		"escapedSymlink",
		"escapedSymlinkDir",
		"escapedSymlinkDir/file",
		"escapedSymlinkDir/subdir/file",
		"file",
		"localSymlink",
		"subdir/file",
		"subdir/localSymlink",
	})
	if err != nil {
		t.Fatalf("hashFS.Entries()=%v; want nil err", err)
	}

	entForPath := func(key, name string) merkletree.Entry {
		ent := entMap[key]
		ent.Name = path.Path(name)
		return ent
	}

	want := []merkletree.Entry{
		entForPath("/ext/file", "absEscapedSymlink"),
		{Name: "absEscapedSymlinkDir"},
		entForPath("/ext/file", "absEscapedSymlinkDir/file"),
		entForPath("/ext/subdir/file", "absEscapedSymlinkDir/subdir/file"),
		entForPath("/ext/file", "escapedSymlink"),
		{Name: "escapedSymlinkDir"},
		entForPath("/ext/file", "escapedSymlinkDir/file"),
		entForPath("/ext/subdir/file", "escapedSymlinkDir/subdir/file"),
		entForPath("file", "file"),
		{Name: "localSymlink", Target: "file"},
		entForPath("subdir/file", "subdir/file"),
		{Name: "subdir/localSymlink", Target: "../file"},
	}

	if diff := cmp.Diff(want, ents, cmp.Transformer("digest", func(d blob.Data) digest.Digest {
		return d.Digest()
	})); diff != "" {
		t.Errorf("inputRoot: -want +got:\n%s", diff)
	}
}

func TestEntries_EscapedSymlinkChain(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("no symlink on windows")
	}
	ctx := t.Context()
	baseDir := t.TempDir()
	baseDir, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(baseDir, "ws")
	if err := os.MkdirAll(ws, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(baseDir, "real/deep/sub"), 0755); err != nil {
		t.Fatal(err)
	}
	wantPayload := []byte("correct contents")
	if err := os.WriteFile(filepath.Join(baseDir, "real/payload"), wantPayload, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baseDir, "payload"), []byte("different contents"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real/deep", filepath.Join(baseDir, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../payload", filepath.Join(baseDir, "real/deep/sub/link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../alias/sub/link", filepath.Join(ws, "link")); err != nil {
		t.Fatal(err)
	}

	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := hashFS.Close(ctx); err != nil {
			t.Error(err)
		}
	}()

	want := []merkletree.Entry{
		{
			Name: "link",
			Data: blob.FromBytes(digest.SHA256, "real/payload", wantPayload),
		},
	}
	for i := range 2 {
		ents, err := hashFS.Entries(ctx, ws, []path.Path{"link"})
		if err != nil {
			t.Fatalf("call %d: hashFS.Entries()=%v; want nil err", i, err)
		}
		if diff := cmp.Diff(want, ents, cmp.Transformer("digest", func(d blob.Data) digest.Digest {
			return d.Digest()
		})); diff != "" {
			t.Errorf("call %d: Entries diff -want +got:\n%s", i, diff)
		}
	}
}

func TestEntries_SymlinkUnderSymlinkDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("no symlink on windows")
	}
	for _, tc := range []struct {
		name     string
		symlinks map[string]string
		files    []string
		root     string
		input    path.Path
		// wantFile is the file whose contents the input resolves to.
		wantFile   string
		wantTarget string
	}{
		{
			name: "EscapingTargetOutsideRoot",
			symlinks: map[string]string{
				"top/r/ws/a":        "x/y",
				"top/r/ws/x/y/link": "../../../payload",
			},
			files:    []string{"top/r/payload", "top/payload"},
			root:     "top/r/ws",
			input:    "a/link",
			wantFile: "top/r/payload",
		},
		{
			name: "EscapingTargetInsideRoot",
			symlinks: map[string]string{
				"top/ws/a":          "x/y/z",
				"top/ws/x/y/z/link": "../../../payload",
			},
			files:    []string{"top/ws/payload", "payload"},
			root:     "top/ws",
			input:    "a/link",
			wantFile: "top/ws/payload",
		},
		{
			name: "LocalTargetUnderEscapingDir",
			symlinks: map[string]string{
				"ws/out":         "../outside",
				"outside/lib.so": "lib.so.1",
			},
			files:      []string{"outside/lib.so.1"},
			root:       "ws",
			input:      "out/lib.so",
			wantTarget: "lib.so.1",
		},
		{
			name: "EscapingTargetUnderEscapingDir",
			symlinks: map[string]string{
				"top/ws/out":         "../../outside/sub",
				"outside/sub/lib.so": "../../lib.so.1",
			},
			files:    []string{"lib.so.1", "top/lib.so.1"},
			root:     "top/ws",
			input:    "out/lib.so",
			wantFile: "lib.so.1",
		},
		{
			name: "ChainBackIntoRoot",
			symlinks: map[string]string{
				"top/ws/link":  "../../outside/link",
				"outside/link": "../top/ws/payload",
			},
			files:    []string{"top/ws/payload"},
			root:     "top/ws",
			input:    "link",
			wantFile: "top/ws/payload",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			baseDir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range tc.files {
				fname := filepath.Join(baseDir, f)
				if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(fname, []byte(f), 0644); err != nil {
					t.Fatal(err)
				}
			}
			for name, target := range tc.symlinks {
				fname := filepath.Join(baseDir, name)
				if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, fname); err != nil {
					t.Fatal(err)
				}
			}

			hashFS, err := hashfs.New(ctx, hashfs.Option{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := hashFS.Close(ctx); err != nil {
					t.Error(err)
				}
			}()

			want := []merkletree.Entry{{Name: tc.input, Target: tc.wantTarget}}
			if tc.wantFile != "" {
				want[0].Data = blob.FromBytes(digest.SHA256, tc.wantFile, []byte(tc.wantFile))
			}
			for i := range 2 {
				ents, err := hashFS.Entries(ctx, filepath.Join(baseDir, tc.root), []path.Path{tc.input})
				if err != nil {
					t.Fatalf("call %d: hashFS.Entries()=%v; want nil err", i, err)
				}
				if diff := cmp.Diff(want, ents, cmp.Transformer("digest", func(d blob.Data) digest.Digest {
					return d.Digest()
				})); diff != "" {
					t.Errorf("call %d: Entries diff -want +got:\n%s", i, diff)
				}
			}
		})
	}
}

func TestEntries_NonExistentIntermediateDirectory(t *testing.T) {
	ctx := t.Context()

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatalf("hashfs.New(...)=_, %v; want nil err", err)
	}
	defer func() {
		if err := hfs.Close(ctx); err != nil {
			t.Errorf("hfs.Close=%v", err)
		}
	}()

	dir := t.TempDir()

	ents, err := hfs.Entries(ctx, dir, []path.Path{path.Path("not_exist_dir")})
	if err != nil {
		t.Fatalf("hfs.Entries(ctx, _, _)=_, %v; want nil err", err)
	}

	if len(ents) != 0 {
		t.Fatalf("len(ent)=%d; want 0", len(ents))
	}

	if _, err := hfs.Stat(ctx, dir, path.Path("not_exist_dir/foo")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("hfs.Stat(ctx, %q, %q)=_, %v; want %v", dir, "not_exist_dir/foo", err, fs.ErrNotExist)
	}

	ents, err = hfs.Entries(ctx, dir, []path.Path{path.Path("not_exist_dir")})
	if err != nil {
		t.Fatalf("hfs.Entries(ctx, _, _)=_, %v; want nil err", err)
	}

	if len(ents) != 0 {
		t.Fatalf("len(ent)=%d; want 0", len(ents))
	}
}

func TestForget_UnexpectedRemoveRspFileUnderSymlinkDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("no symlink on windows")
		return
	}
	ctx := t.Context()

	t.Logf("-- setup")
	diskDir := t.TempDir()
	androidOut := filepath.Join(diskDir, "android_out")
	err := os.MkdirAll(androidOut, 0755)
	if err != nil {
		t.Fatal(err)
	}
	srcDir := t.TempDir()
	t.Chdir(srcDir)
	err = os.Symlink(androidOut, "out")
	if err != nil {
		t.Fatal(err)
	}
	rspFile := "out/soong/.intermediate/module/stubs.jar.rsp"
	t.Logf("-- first build. create rsp file")
	func() {
		hfs, err := hashfs.New(ctx, hashfs.Option{
			StateFile: "out/.siso_fs_state",
		})
		if err != nil {
			t.Fatalf("hashfs.New(...)=_, %v; want nil err", err)
		}
		defer func() {
			if err := hfs.Close(ctx); err != nil {
				t.Fatalf("hfs.Close=%v", err)
			}
		}()
		err = hfs.WriteFile(ctx, srcDir, path.Path(rspFile), nil, false, time.Now(), nil, nil)
		if err != nil {
			t.Errorf("hfs.Write %q: %v", rspFile, err)
		}
		err = hfs.Flush(ctx, srcDir, []path.Path{path.Path(rspFile)})
		if err != nil {
			t.Errorf("hfs.Flush %q: %v", rspFile, err)
		}
	}()
	_, err = os.Lstat(filepath.Join(srcDir, rspFile))
	if err != nil {
		t.Errorf("lstat %q: %v", rspFile, err)
	}
	t.Logf("-- next build. unexpected remove rsp file during build")
	func() {
		hfs, err := hashfs.New(ctx, hashfs.Option{
			StateFile: "out/.siso_fs_state",
		})
		if err != nil {
			t.Fatalf("hashfs.New(...)=_, %v; want nil err", err)
		}
		defer func() {
			if err := hfs.Close(ctx); err != nil {
				t.Fatalf("hfs.Close=%v", err)
			}
		}()
		err = hfs.WaitReady(ctx)
		if err != nil {
			t.Fatalf("hfs.WaitReady=%v; want nil", err)
		}
		_, err = hfs.Stat(ctx, srcDir, path.Path(rspFile))
		if err != nil {
			t.Errorf("Stat %q: %v", rspFile, err)
		}
		// force compute digest.
		_, err = hfs.Entries(ctx, srcDir, []path.Path{path.Path(rspFile)})
		if err != nil {
			t.Errorf("Entries %q: %v", rspFile, err)
		}
		t.Logf("-- unexpected remove %q", rspFile)
		err = os.Remove(filepath.Join(srcDir, rspFile))
		if err != nil {
			t.Errorf("remove %q: %v", rspFile, err)
		}

		_, err = hfs.Stat(ctx, srcDir, path.Path(rspFile))
		if err != nil {
			t.Errorf("Stat %q: %v", rspFile, err)
		}

		_, err = hfs.OS.Lstat(ctx, filepath.Join(srcDir, rspFile))
		if !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("os.Lstat %q: %v", rspFile, err)
		}
		hfs.Forget(ctx, srcDir, []path.Path{path.Path(rspFile)})
		_, err = hfs.Stat(ctx, srcDir, path.Path(rspFile))
		if !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Stat %q: %v; want fs.ErrNotExist", rspFile, err)
		}
		err = hfs.WriteFile(ctx, srcDir, path.Path(rspFile), nil, false, time.Now(), nil, nil)
		if err != nil {
			t.Errorf("hfs.Write %q: %v", rspFile, err)
		}
		err = hfs.Flush(ctx, srcDir, []path.Path{path.Path(rspFile)})
		if err != nil {
			t.Errorf("hfs.Flush %q: %v", rspFile, err)
		}
	}()

}

// TestRetrieveUpdateEntriesFromLocal_SharedParent verifies that RetrieveUpdateEntriesFromLocal
// correctly retrieves all entries even when multiple files share the same parent directories,
// triggering the visitedDirs optimization to skip redundant parent directory invalidation.
func TestRetrieveUpdateEntriesFromLocal_SharedParent(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	opt := hashfs.Option{}
	hfs, err := hashfs.New(ctx, opt)
	if err != nil {
		t.Fatalf("New=%v", err)
	}
	defer func() {
		err := hfs.Close(ctx)
		if err != nil {
			t.Fatalf("hfs.Close=%v", err)
		}
	}()

	setupFiles(t, dir, map[string]string{
		"out/foo/a.txt":   "a",
		"out/foo/b.txt":   "b",
		"out/foo/c/d.txt": "d",
	})

	fnames := []string{
		"out/foo/a.txt",
		"out/foo/b.txt",
		"out/foo/c/d.txt",
	}

	ents := hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, path.Paths(fnames))
	if len(ents) != len(fnames) {
		t.Errorf("RetrieveUpdateEntriesFromLocal returned %d entries; want %d", len(ents), len(fnames))
	}

	for _, fname := range fnames {
		found := false
		for _, ent := range ents {
			if ent.Name == path.Path(filepath.ToSlash(fname)) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("entry for %s not found in returned entries", fname)
		}
	}
}

func TestUpdate_LocalRestoreMtime(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	stateFile := filepath.Join(dir, ".siso_fs_state")
	hfs, err := hashfs.New(ctx, hashfs.Option{StateFile: stateFile})
	if err != nil {
		t.Fatalf("New=%v", err)
	}
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady=%v", err)
	}

	setupFiles(t, dir, map[string]string{
		"out/foo.out": "same content",
		"out/bar.out": "direct content",
	})
	fullpath := filepath.Join(dir, "out/foo.out")
	barPath := filepath.Join(dir, "out/bar.out")
	oldTime := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	updatedTime := time.Now().Truncate(time.Second)

	ents := hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, []path.Path{"out/foo.out"})
	if len(ents) != 1 {
		t.Fatalf("len(ents)=%d; want 1", len(ents))
	}
	ments, err := hfs.Entries(ctx, dir, []path.Path{"out/foo.out"})
	if err != nil || len(ments) != 1 {
		t.Fatalf("Entries=(%v, %v); want 1 entry", ments, err)
	}
	ents[0].Entry = &ments[0]
	ents[0].ModTime = oldTime
	ents[0].UpdatedTime = updatedTime
	ents[0].CmdHash = []byte("cmdhash")
	ents[0].IsChanged = false

	// Also verify direct local Update with Entry!=nil and no prior hashfs entry.
	ents = append(ents, hashfs.UpdateEntry{
		Name: "out/bar.out",
		Entry: &merkletree.Entry{
			Name: "out/bar.out",
			Data: blob.FromBytes(digest.SHA256, "out/bar.out", []byte("direct content")),
		},
		Mode:        0644,
		ModTime:     oldTime,
		UpdatedTime: updatedTime,
		CmdHash:     []byte("cmdhash"),
		IsChanged:   false,
		IsLocal:     true,
	})

	if err := hfs.Update(ctx, dir, ents); err != nil {
		t.Fatalf("Update=%v", err)
	}
	for _, p := range []string{fullpath, barPath} {
		lfi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		if !lfi.ModTime().Equal(oldTime) {
			t.Errorf("disk mtime(%s)=%v; want %v", p, lfi.ModTime(), oldTime)
		}
	}
	fi, err := hfs.Stat(ctx, dir, "out/foo.out")
	if err != nil {
		t.Fatal(err)
	}
	if !fi.ModTime().Equal(oldTime) {
		t.Errorf("hashfs mtime=%v; want %v", fi.ModTime(), oldTime)
	}
	if fi.IsChanged() {
		t.Errorf("hashfs IsChanged=true; want false")
	}

	// Reloading .siso_fs_state must see disk mtime == state mtime (clean).
	hfs.SetBuildTargets(ctx, []string{"all"}, true)
	if err := hfs.Close(ctx); err != nil {
		t.Fatalf("Close=%v", err)
	}
	hfs2, err := hashfs.New(ctx, hashfs.Option{StateFile: stateFile})
	if err != nil {
		t.Fatalf("New(reload)=%v", err)
	}
	defer func() {
		if err := hfs2.Close(ctx); err != nil {
			t.Errorf("Close(reload)=%v", err)
		}
	}()
	if err := hfs2.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady(reload)=%v", err)
	}
	if !hfs2.IsClean([]string{"all"}) {
		t.Errorf("reloaded HashFS is dirty; want clean after mtime restore")
	}
	fi2, err := hfs2.Stat(ctx, dir, "out/foo.out")
	if err != nil {
		t.Fatal(err)
	}
	if !fi2.ModTime().Equal(oldTime) {
		t.Errorf("reloaded mtime=%v; want %v", fi2.ModTime(), oldTime)
	}
}

func TestDirectoryUpdateAppliesMetadata(t *testing.T) {
	ctx := t.Context()
	dir, hfs := newTestHashFS(t, hashfs.Option{})
	cmdhash := []byte("dir-cmd")
	now := time.Now().Truncate(time.Second)
	remoteAction := digest.Digest{Hash: "remote-action", SizeBytes: 1}

	for _, tc := range []struct {
		name    string
		rel     path.Path
		setup   func()
		updates []hashfs.UpdateEntry
	}{
		{
			name: "intermediate_dir",
			rel:  "gen/inter",
			setup: func() {
				mustNoErr(t, os.MkdirAll(filepath.Join(dir, "gen/inter"), 0o755))
				mustNoErr(t, os.WriteFile(filepath.Join(dir, "gen/inter/child.txt"), []byte("x"), 0o644))
				_, err := hfs.Stat(ctx, dir, "gen/inter/child.txt")
				mustNoErr(t, err)
			},
			updates: []hashfs.UpdateEntry{
				localUpdateEntry("gen/inter", fs.ModeDir|0o750, now, now, cmdhash, digest.Digest{}, true),
				localUpdateEntry("gen/inter", fs.ModeDir|0o700, now, now, cmdhash, digest.Digest{}, true),
			},
		},
		{
			name:  "mkdir_dir",
			rel:   "gen/mkdir_dir",
			setup: func() { mustNoErr(t, hfs.Mkdir(ctx, dir, "gen/mkdir_dir", cmdhash, nil)) },
			updates: []hashfs.UpdateEntry{
				localUpdateEntry("gen/mkdir_dir", fs.ModeDir|0o750, now, now, cmdhash, digest.Digest{}, true),
				localUpdateEntry("gen/mkdir_dir", fs.ModeDir|0o700, now, now, nil, digest.Digest{}, true),
			},
		},
		{
			name: "remote_dir",
			rel:  "gen/remote_dir",
			updates: []hashfs.UpdateEntry{
				{Name: "gen/remote_dir", Entry: &merkletree.Entry{Name: "gen/remote_dir"}, Mode: fs.ModeDir | 0o755, ModTime: now, UpdatedTime: now, CmdHash: cmdhash, Action: remoteAction, IsChanged: true},
				{Name: "gen/remote_dir", Entry: &merkletree.Entry{Name: "gen/remote_dir"}, Mode: fs.ModeDir | 0o750, ModTime: now, UpdatedTime: now, CmdHash: cmdhash, Action: remoteAction, IsChanged: true},
			},
		},
	} {
		if tc.setup != nil {
			tc.setup()
		}
		for _, u := range tc.updates {
			mustNoErr(t, hfs.Update(ctx, dir, []hashfs.UpdateEntry{u}))
			fi, err := hfs.Stat(ctx, dir, tc.rel)
			mustNoErr(t, err)
			if got := fi.Mode(); got != u.Mode {
				t.Errorf("%s Stat(%q).Mode() = %v; want %v", tc.name, tc.rel, got, u.Mode)
			}
			if !bytes.Equal(fi.CmdHash(), u.CmdHash) {
				t.Errorf("%s Stat(%q).CmdHash() = %x; want %x", tc.name, tc.rel, fi.CmdHash(), u.CmdHash)
			}
		}
	}
}

func TestSetExecutablesEdgeCases(t *testing.T) {
	ctx := t.Context()
	dir, hfs := newTestHashFS(t, hashfs.Option{})

	refBody, unrefBody := []byte("#!/bin/sh\necho ref\n"), []byte("#!/bin/sh\necho unref\n")
	mustNoErr(t, os.MkdirAll(filepath.Join(dir, "sub/subdir"), 0o700))
	for name, body := range map[string][]byte{
		"sub/ref.sh":    refBody,
		"sub/unref.sh":  unrefBody,
		"sub/false.sh":  []byte("#!/bin/sh\n"),
		"sub/ownerx.sh": []byte("#!/bin/sh\n"),
	} {
		mustNoErr(t, os.WriteFile(filepath.Join(dir, name), body, 0o644))
	}
	fiOwnerX, err := hfs.Stat(ctx, dir, "sub/ownerx.sh")
	mustNoErr(t, err)
	mustNoErr(t, hfs.Update(ctx, dir, []hashfs.UpdateEntry{
		localUpdateEntry("sub/ownerx.sh", 0o700, fiOwnerX.ModTime(), fiOwnerX.ModTime(), []byte("c"), digest.Digest{}, true),
	}))
	_, err = hfs.ReadDir(ctx, dir, "sub")
	mustNoErr(t, err)
	for _, rel := range []path.Path{"sub/ref.sh", "sub/false.sh", "sub/subdir"} {
		_, err := hfs.Stat(ctx, dir, rel)
		mustNoErr(t, err)
	}
	if _, err := hfs.Stat(ctx, dir, "sub/missing.sh"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Stat(sub/missing.sh) = %v; want ErrNotExist", err)
	}

	hfs.SetExecutables(ctx, map[path.Path]bool{
		path.JoinRoot(dir, "sub/ref.sh"):     true,
		path.JoinRoot(dir, "sub/unref.sh"):   true,
		path.JoinRoot(dir, "sub/false.sh"):   false,
		path.JoinRoot(dir, "sub/ownerx.sh"):  true,
		path.JoinRoot(dir, "sub/subdir"):     true,
		path.JoinRoot(dir, "sub/missing.sh"): true,
	})

	if _, err := hfs.Stat(ctx, dir, "sub/missing.sh"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat(sub/missing.sh) after SetExecutables = %v; want ErrNotExist", err)
	}
	for _, rel := range []path.Path{"sub/false.sh", "sub/subdir"} {
		fi, err := hfs.Stat(ctx, dir, rel)
		mustNoErr(t, err)
		if fi.Mode()&0o111 != 0 {
			t.Errorf("%q mode = %v; want non-executable", rel, fi.Mode())
		}
	}
	fiOwnerX, err = hfs.Stat(ctx, dir, "sub/ownerx.sh")
	mustNoErr(t, err)
	if fiOwnerX.Mode() != 0o700 {
		t.Errorf("sub/ownerx.sh mode = %v; want 0700 untouched", fiOwnerX.Mode())
	}

	stateExec := func() map[string]bool {
		m := make(map[string]bool)
		for _, ent := range hfs.State(ctx).GetEntries() {
			m[ent.GetName()] = ent.GetIsExecutable()
		}
		return m
	}
	refFull := string(path.JoinRoot(dir, "sub/ref.sh"))
	unrefFull := string(path.JoinRoot(dir, "sub/unref.sh"))
	before := stateExec()
	if !before[refFull] {
		t.Errorf("State() before Stat(unref.sh): ref.sh executable = false; want true")
	}
	if !before[unrefFull] {
		t.Errorf("State() before Stat(unref.sh): unref.sh executable = false; want true")
	}

	fiUnref, err := hfs.Stat(ctx, dir, "sub/unref.sh")
	mustNoErr(t, err)
	if fiUnref.Mode()&0o111 != 0o111 {
		t.Errorf("sub/unref.sh mode = %v; want executable", fiUnref.Mode())
	}
	if !stateExec()[unrefFull] {
		t.Errorf("State() after Stat(unref.sh): unref.sh missing or non-executable")
	}
	ents, err := hfs.Entries(ctx, dir, []path.Path{"sub/ref.sh", "sub/unref.sh"})
	mustNoErr(t, err)
	wantDigests := map[path.Path]digest.Digest{
		"sub/ref.sh":   digest.SHA256.FromBytes(refBody),
		"sub/unref.sh": digest.SHA256.FromBytes(unrefBody),
	}
	for _, ent := range ents {
		if want, ok := wantDigests[ent.Name]; !ok || ent.Data.Digest() != want || !ent.IsExecutable {
			t.Errorf("Entries(%q) = (digest=%v, exec=%t); want (%v, true)", ent.Name, ent.Data.Digest(), ent.IsExecutable, want)
		}
	}
}

func TestSetExecutablesBeforeWaitReady(t *testing.T) {
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	mustNoErr(t, err)
	stateFile := filepath.Join(dir, ".siso_fs_state")

	const n = 3
	rels := make([]path.Path, n)
	execs := make(map[path.Path]bool, n)
	mustNoErr(t, os.MkdirAll(filepath.Join(dir, "bin"), 0o755))
	for i := range n {
		rel := path.New(fmt.Sprintf("bin/tool%02d", i))
		mustNoErr(t, os.WriteFile(filepath.Join(dir, string(rel)), []byte("#!/bin/sh\n"), 0o644))
		rels[i] = rel
		execs[path.JoinRoot(dir, rel)] = true
	}

	hfs1, err := hashfs.New(ctx, hashfs.Option{StateFile: stateFile})
	mustNoErr(t, err)
	mustNoErr(t, hfs1.WaitReady(ctx))
	_, err = hfs1.Entries(ctx, dir, rels)
	mustNoErr(t, err)
	mustNoErr(t, hfs1.Close(ctx))

	hfs2, err := hashfs.New(ctx, hashfs.Option{StateFile: stateFile})
	mustNoErr(t, err)
	t.Cleanup(func() { mustNoErr(t, hfs2.Close(context.WithoutCancel(ctx))) })
	hfs2.SetExecutables(ctx, execs)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := hfs2.WaitReady(ctx); err != nil {
				t.Errorf("WaitReady(2): %v", err)
				return
			}
			for _, rel := range rels {
				fi, err := hfs2.Stat(ctx, dir, rel)
				if err != nil {
					t.Errorf("Stat(%q) = %v; want nil", rel, err)
					return
				}
				if fi.Mode()&0o111 != 0o111 {
					t.Errorf("Stat(%q) mode = %v; want executable", rel, fi.Mode())
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestEntries_DirInputSymlinkRootRejected(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink not available on windows")
	}
	ctx := t.Context()
	root, hfs := newTestHashFS(t, hashfs.Option{})

	outside, err := filepath.EvalSymlinks(t.TempDir())
	mustNoErr(t, err)
	mustNoErr(t, os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o644))
	mustNoErr(t, os.Symlink(outside, filepath.Join(root, "linkdir")))

	// A symlink at the directory-target root must be rejected without walking outside.
	if ents, err := hfs.Entries(ctx, root, []path.Path{"linkdir/"}); err == nil {
		t.Fatalf("Entries(linkdir/) = %v, nil; want error rejecting symlink root", ents)
	}
	if ents, err := hfs.RawEntries(ctx, root, []path.Path{"linkdir/"}); err == nil {
		t.Fatalf("RawEntries(linkdir/) = %v, nil; want error rejecting symlink root", ents)
	}
	// Uncached absolute path with a double trailing slash must also be rejected
	// rather than passing a trailing slash to POSIX Lstat.
	mustNoErr(t, os.Symlink(outside, filepath.Join(root, "abslink")))
	absDoubleSlash := path.Path(filepath.ToSlash(filepath.Join(root, "abslink")) + "//")
	if ents, err := hfs.Entries(ctx, root, []path.Path{absDoubleSlash}); err == nil {
		t.Fatalf("Entries(%q) = %v, nil; want error rejecting symlink root", absDoubleSlash, ents)
	}
	// Dangling symlink at the directory-target root must also be rejected.
	mustNoErr(t, os.Symlink(filepath.Join(outside, "nonexistent"), filepath.Join(root, "dangling")))
	if ents, err := hfs.Entries(ctx, root, []path.Path{"dangling/"}); err == nil {
		t.Fatalf("Entries(dangling/) = %v, nil; want error rejecting symlink root", ents)
	}

	// An intermediate symlink (like Android OUT_DIR) with a real directory leaf must still work.
	realOut, err := filepath.EvalSymlinks(t.TempDir())
	mustNoErr(t, err)
	mustNoErr(t, os.MkdirAll(filepath.Join(realOut, "gen"), 0o755))
	mustNoErr(t, os.WriteFile(filepath.Join(realOut, "gen/a.txt"), []byte("ok"), 0o644))
	mustNoErr(t, os.Symlink(realOut, filepath.Join(root, "out")))

	ents, err := hfs.Entries(ctx, root, []path.Path{"out/gen/"})
	if err != nil {
		t.Fatalf("Entries(out/gen/) through symlinked ancestor err = %v; want nil", err)
	}
	if len(ents) != 1 || ents[0].Name != "out/gen/a.txt" {
		t.Errorf("Entries(out/gen/) = %v; want [out/gen/a.txt]", ents)
	}
}

// TestFlush_CachedDirReplaced checks that Flush writes the output in a
// directory that replaced one Stat had found, not an entry of the old one.
func TestFlush_CachedDirReplaced(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatalf("hashfs.New=%v", err)
	}
	defer func() {
		if err := hfs.Close(ctx); err != nil {
			t.Errorf("hfs.Close=%v", err)
		}
	}()
	setupFiles(t, dir, map[string]string{
		"gen/d/out.txt": "old content",
	})
	for range 2 {
		if _, err := hfs.Stat(ctx, dir, "gen/d/out.txt"); err != nil {
			t.Fatalf("Stat(gen/d/out.txt)=%v", err)
		}
	}
	if err := hfs.RemoveAll(ctx, dir, "gen/d"); err != nil {
		t.Fatalf("RemoveAll(gen/d)=%v", err)
	}
	mtime := time.Date(2026, 11, 23, 1, 2, 3, 0, time.UTC)
	outputs := []merkletree.Entry{{
		Name: "gen/d/out.txt",
		Data: blob.FromBytes(digest.SHA256, "gen/d/out.txt", []byte("new content")),
	}}
	if err := update(ctx, hfs, dir, outputs, mtime, []byte("cmdhash"), digest.Digest{}); err != nil {
		t.Fatalf("update(...)=%v", err)
	}
	if err := hfs.Flush(ctx, dir, []path.Path{"gen/d/out.txt"}); err != nil {
		t.Fatalf("Flush(gen/d/out.txt)=%v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "gen/d/out.txt"))
	if err != nil {
		t.Fatalf("ReadFile(gen/d/out.txt)=%v", err)
	}
	if string(got) != "new content" {
		t.Errorf("gen/d/out.txt=%q; want %q", got, "new content")
	}
	fi, err := os.Lstat(filepath.Join(dir, "gen/d/out.txt"))
	if err != nil {
		t.Fatalf("Lstat(gen/d/out.txt)=%v", err)
	}
	if !fi.ModTime().Equal(mtime) {
		t.Errorf("mtime=%v; want %v", fi.ModTime(), mtime)
	}
}

type setStateSyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *setStateSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *setStateSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestSetStateLoggerMirrorsSlog verifies that HashFS.SetState mirrors its
// slog output to Option.SetStateLogger via sisolog.WithWriter while excluding
// background goroutine logs (which use the original context).
func TestSetStateLoggerMirrorsSlog(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()

	var logBuf setStateSyncBuffer
	hfs, err := hashfs.New(ctx, hashfs.Option{
		SetStateLogger: &logBuf,
	})
	if err != nil {
		t.Fatalf("hashfs.New: %v", err)
	}
	defer hfs.Close(ctx)

	st := &pb.State{
		Entries: []*pb.Entry{
			{
				Name:   filepath.ToSlash(filepath.Join(dir, "missing_generated.txt")),
				Id:     &pb.FileID{ModTime: time.Now().UnixNano()},
				Digest: &pb.Digest{Hash: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", SizeBytes: 0},
				Action: &pb.Digest{Hash: "deadbeef", SizeBytes: 1},
			},
		},
	}
	if err := hfs.SetState(ctx, st); err != nil {
		t.Fatalf("hfs.SetState: %v", err)
	}
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatalf("hfs.WaitReady: %v", err)
	}

	got := logBuf.String()
	for _, want := range []string{"hashfs.SetState\n", "load state done", "hashfs.SetState done\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("SetStateLogger output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "set state done") {
		t.Errorf("SetStateLogger unexpectedly received background goroutine log:\n%s", got)
	}
}
