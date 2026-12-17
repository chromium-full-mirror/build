// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
)

func newTestHashFS(t *testing.T, opt hashfs.Option) (string, *hashfs.HashFS) {
	t.Helper()
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := hashfs.New(ctx, opt)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if err := hfs.Close(context.WithoutCancel(ctx)); err != nil {
			t.Errorf("hfs.Close: %v", err)
		}
	})
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	return dir, hfs
}

func TestFileInfoAccessorsDoNotBlockDuringReadDir(t *testing.T) {
	ctx := t.Context()
	inIgnore := make(chan struct{})
	release := make(chan struct{})
	var armed atomic.Bool
	var once sync.Once
	dir, hfs := newTestHashFS(t, hashfs.Option{
		Ignore: func(ctx context.Context, fname string) bool {
			if armed.Load() {
				once.Do(func() {
					close(inIgnore)
					select {
					case <-release:
					case <-ctx.Done():
					}
				})
			}
			return false
		},
	})

	d := path.New("d")
	if err := os.MkdirAll(filepath.Join(dir, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "d/a"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	fi, err := hfs.Stat(ctx, dir, d)
	if err != nil {
		t.Fatalf("Stat(%q): %v", d, err)
	}

	armed.Store(true)
	readDirDone := make(chan struct{})
	var readDirErr error
	go func() {
		defer close(readDirDone)
		_, readDirErr = hfs.ReadDir(ctx, dir, d)
	}()

	select {
	case <-inIgnore:
	case <-readDirDone:
		t.Fatalf("ReadDir returned before invoking Ignore (err=%v)", readDirErr)
	}
	released := false
	defer func() {
		if !released {
			close(release)
			<-readDirDone
		}
	}()

	// Verify FileInfo metadata accessors return without blocking while ReadDir
	// holds directory.updateMu inside updateDir.
	_ = fi.ModTime()
	_ = fi.UpdatedTime()
	_ = fi.IsChanged()
	_ = fi.IsDir()
	_ = fi.Mode()
	_ = fi.CmdHash()
	_ = fi.EdgeHash()
	_ = fi.Action()
	_ = fi.Sys()
	// Cached lookups must not block on updateDir holding directory.updateMu.
	sfi, err := hfs.StatIfExists(ctx, dir, d)
	if err != nil {
		t.Fatalf("StatIfExists(%q): %v", d, err)
	}
	if !sfi.IsDir() {
		t.Errorf("StatIfExists(%q).IsDir() = false; want true", d)
	}
	// RawEntries reads e.mu.RLock via e.digest() and must not block on updateDir.
	if _, err := hfs.RawEntries(ctx, dir, []path.Path{d}); err != nil {
		t.Fatalf("RawEntries(%q): %v", d, err)
	}

	close(release)
	released = true
	<-readDirDone
	if readDirErr != nil {
		t.Fatalf("ReadDir(%q): %v", d, readDirErr)
	}
}

func mustNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func localUpdateEntry(name path.Path, mode fs.FileMode, mtime, updated time.Time, cmdhash []byte, action digest.Digest, isChanged bool) hashfs.UpdateEntry {
	return hashfs.UpdateEntry{
		Name: name, Mode: mode, ModTime: mtime, UpdatedTime: updated,
		CmdHash: cmdhash, IsChanged: isChanged, IsLocal: true, Action: action,
	}
}

func runUntilStop(eg *errgroup.Group, stop <-chan struct{}, fn func() error) {
	eg.Go(func() error {
		for {
			select {
			case <-stop:
				return nil
			default:
			}
			if err := fn(); err != nil {
				return err
			}
		}
	})
}

func TestConcurrentUpdateRace(t *testing.T) {
	type env struct {
		ctx      context.Context
		dir      string
		hfs      *hashfs.HashFS
		dirRel   path.Path
		fileRel  path.Path
		dirFI    hashfs.FileInfo
		fileFI   hashfs.FileInfo
		origMode fs.FileMode
	}
	for _, tc := range []struct {
		name    string
		writers int
		withCh  bool
		seed    bool
		reader  func(e *env) func() error
		check   func(t *testing.T, e *env)
	}{
		{
			name:    "FileInfo",
			writers: 2,
			reader: func(e *env) func() error {
				return func() error {
					if e.dirFI.Mode() != e.origMode {
						return errors.New("pre-update FileInfo.Mode mutated in place")
					}
					_, _, _, _, _, _ = e.dirFI.IsDir(), e.dirFI.IsChanged(), e.dirFI.Sys(), e.dirFI.CmdHash(), e.dirFI.EdgeHash(), e.dirFI.Action()
					return nil
				}
			},
			check: func(t *testing.T, e *env) {
				if e.dirFI.Mode() != e.origMode {
					t.Errorf("pre-update FileInfo.Mode() = %v; want %v", e.dirFI.Mode(), e.origMode)
				}
			},
		},
		{
			name:   "Entries",
			withCh: true,
			reader: func(e *env) func() error {
				inputs := []path.Path{e.dirRel, e.fileRel}
				return func() error {
					if _, err := e.hfs.Entries(e.ctx, e.dir, inputs); err != nil {
						return err
					}
					_ = e.hfs.State(e.ctx)
					return nil
				}
			},
		},
		{
			name: "Mkdir",
			reader: func(e *env) func() error {
				return func() error {
					return e.hfs.Mkdir(e.ctx, e.dir, e.dirRel, nil, nil)
				}
			},
		},
		{
			name:   "RemoveStaleDirMembers",
			withCh: true,
			seed:   true,
			reader: func(e *env) func() error {
				return func() error {
					return e.hfs.RemoveStaleDirMembers(e.ctx, e.dir, string(e.dirRel))
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir, hfs := newTestHashFS(t, hashfs.Option{})
			dirRel, fileRel := path.New("gen/shared"), path.New("gen/shared/tool.sh")
			mustNoErr(t, os.MkdirAll(filepath.Join(dir, string(dirRel)), 0o755))
			var fileFI hashfs.FileInfo
			if tc.withCh {
				mustNoErr(t, os.WriteFile(filepath.Join(dir, string(fileRel)), []byte("#!/bin/sh\n"), 0o644))
				var err error
				fileFI, err = hfs.Stat(ctx, dir, fileRel)
				mustNoErr(t, err)
			}
			dirFI, err := hfs.Stat(ctx, dir, dirRel)
			mustNoErr(t, err)
			e := &env{ctx: ctx, dir: dir, hfs: hfs, dirRel: dirRel, fileRel: fileRel, dirFI: dirFI, fileFI: fileFI, origMode: dirFI.Mode()}
			if tc.seed {
				now := time.Now()
				mustNoErr(t, hfs.Update(ctx, dir, []hashfs.UpdateEntry{
					localUpdateEntry(dirRel, fs.ModeDir|0o755, now, now, []byte("cmdhash"), digest.Digest{}, true),
					localUpdateEntry(fileRel, 0o644, fileFI.ModTime(), now, []byte("cmdhash"), digest.Digest{}, true),
				}))
			}

			const iterations = 150
			nWriters := max(tc.writers, 1)
			stop := make(chan struct{})
			var writers sync.WaitGroup
			var eg errgroup.Group
			for range nWriters {
				writers.Add(1)
				eg.Go(func() error {
					defer writers.Done()
					for i := range iterations {
						now := time.Now()
						dirMode, fileMode := fs.ModeDir|0o755, fs.FileMode(0o644)
						if i%2 == 1 {
							dirMode, fileMode = fs.ModeDir|0o750, 0o755
						}
						actionSize := int64(i)
						if nWriters > 1 {
							actionSize = 1
						}
						ent := localUpdateEntry(dirRel, dirMode, now, now, []byte("cmdhash"), digest.Digest{Hash: "action", SizeBytes: actionSize}, true)
						ent.EdgeHash = []byte("edgehash")
						ents := []hashfs.UpdateEntry{ent}
						if tc.withCh {
							ents = append(ents, localUpdateEntry(fileRel, fileMode, fileFI.ModTime(), now, []byte("cmdhash"), digest.Digest{}, true))
						}
						if err := hfs.Update(ctx, dir, ents); err != nil {
							return err
						}
					}
					return nil
				})
			}
			go func() {
				writers.Wait()
				close(stop)
			}()
			runUntilStop(&eg, stop, tc.reader(e))
			if err := eg.Wait(); err != nil {
				t.Fatalf("concurrent %s/Update: %v", tc.name, err)
			}
			if tc.check != nil {
				tc.check(t, e)
			}
		})
	}
}

func TestSetExecutablesConcurrentRace(t *testing.T) {
	setupScripts := func(t *testing.T, ctx context.Context, dir string, hfs *hashfs.HashFS, n int) ([]path.Path, []hashfs.FileInfo, map[path.Path]bool) {
		t.Helper()
		rels := make([]path.Path, n)
		fis := make([]hashfs.FileInfo, n)
		execs := make(map[path.Path]bool, n)
		mustNoErr(t, os.MkdirAll(filepath.Join(dir, "bin"), 0o755))
		for i := range n {
			rel := path.New(fmt.Sprintf("bin/tool%02d", i))
			mustNoErr(t, os.WriteFile(filepath.Join(dir, string(rel)), []byte("#!/bin/sh\n"), 0o644))
			fi, err := hfs.Stat(ctx, dir, rel)
			mustNoErr(t, err)
			rels[i], fis[i], execs[path.JoinRoot(dir, rel)] = rel, fi, true
		}
		return rels, fis, execs
	}

	t.Run("read", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		rels, fis, execs := setupScripts(t, ctx, dir, hfs, 10)
		started, stop := make(chan struct{}), make(chan struct{})
		var eg errgroup.Group
		eg.Go(func() error {
			defer close(stop)
			<-started
			reset := make([]hashfs.UpdateEntry, len(rels))
			for iter := range 20 {
				if iter > 0 {
					now := time.Now()
					for i, rel := range rels {
						reset[i] = localUpdateEntry(rel, 0o644, fis[i].ModTime(), now, nil, digest.Digest{}, false)
					}
					if err := hfs.Update(ctx, dir, reset); err != nil {
						return err
					}
				}
				hfs.SetExecutables(ctx, execs)
			}
			return nil
		})
		var once sync.Once
		runUntilStop(&eg, stop, func() error {
			once.Do(func() { close(started) })
			for _, fi := range fis {
				_, _ = fi.Mode(), fi.Sys()
			}
			_, err := hfs.Entries(ctx, dir, rels)
			return err
		})
		mustNoErr(t, eg.Wait())
		for i, rel := range rels {
			after, err := hfs.Stat(ctx, dir, rel)
			mustNoErr(t, err)
			if after.Mode()&0o111 != 0o111 || fis[i].Mode()&0o111 != 0 {
				t.Errorf("%q modes: after=%v orig=%v", rel, after.Mode(), fis[i].Mode())
			}
		}
	})

	t.Run("unchanged_update", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		rels, fis, execs := setupScripts(t, ctx, dir, hfs, 1)
		fileRel, mtime := rels[0], fis[0].ModTime()
		mustNoErr(t, hfs.Update(ctx, dir, []hashfs.UpdateEntry{
			localUpdateEntry(fileRel, 0o644, mtime, mtime, []byte("cmd"), digest.Digest{}, false),
		}))
		fiBefore, err := hfs.Stat(ctx, dir, fileRel)
		mustNoErr(t, err)
		origMode, origModTime, origUpdated, origChanged := fiBefore.Mode(), fiBefore.ModTime(), fiBefore.UpdatedTime(), fiBefore.IsChanged()
		stop := make(chan struct{})
		var eg errgroup.Group
		eg.Go(func() error {
			defer close(stop)
			for i := range 200 {
				ent := localUpdateEntry(fileRel, 0o644, mtime, mtime.Add(time.Duration(i+1)*time.Millisecond), []byte("cmd"), digest.Digest{}, i%2 == 0)
				if err := hfs.Update(ctx, dir, []hashfs.UpdateEntry{ent}); err != nil {
					return err
				}
			}
			return nil
		})
		runUntilStop(&eg, stop, func() error { hfs.SetExecutables(ctx, execs); return nil })
		runUntilStop(&eg, stop, func() error {
			if fiBefore.Mode() != origMode || !fiBefore.ModTime().Equal(origModTime) || !fiBefore.UpdatedTime().Equal(origUpdated) || fiBefore.IsChanged() != origChanged {
				return errors.New("pre-update FileInfo mutated in place")
			}
			return nil
		})
		mustNoErr(t, eg.Wait())
	})

	t.Run("changing_update_and_remove", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		rels, fis, execs := setupScripts(t, ctx, dir, hfs, 4)
		mtime := fis[0].ModTime()
		stop := make(chan struct{})
		var eg errgroup.Group
		eg.Go(func() error {
			defer close(stop)
			for i := range 200 {
				rel := rels[i%len(rels)]
				ent := localUpdateEntry(rel, 0o644, mtime, mtime.Add(time.Duration(i+1)*time.Millisecond), fmt.Appendf(nil, "cmd-%d", i), digest.Digest{}, true)
				if err := hfs.Update(ctx, dir, []hashfs.UpdateEntry{ent}); err != nil {
					return err
				}
				if i%3 == 0 {
					if err := hfs.Remove(ctx, dir, rel); err != nil {
						return err
					}
					if err := hfs.WriteFile(ctx, dir, rel, []byte("#!/bin/sh\n"), false, mtime, fmt.Appendf(nil, "w-%d", i), nil); err != nil {
						return err
					}
				}
			}
			return nil
		})
		runUntilStop(&eg, stop, func() error { hfs.SetExecutables(ctx, execs); return nil })
		mustNoErr(t, eg.Wait())
	})
}

func TestShouldKeepDirectoryReplaceRace(t *testing.T) {
	ctx := t.Context()
	dir, hfs := newTestHashFS(t, hashfs.Option{})
	out := path.New("gen/out")
	mustNoErr(t, os.MkdirAll(filepath.Join(dir, "gen/out"), 0o755))
	_, err := hfs.Stat(ctx, dir, out)
	mustNoErr(t, err)

	var eg errgroup.Group
	stop := make(chan struct{})
	eg.Go(func() error {
		defer close(stop)
		for range 1000 {
			now := time.Now()
			ent := localUpdateEntry(out, fs.ModeDir|0o755, now, now, []byte("cmdhash"), digest.Digest{}, true)
			if err := hfs.Update(ctx, dir, []hashfs.UpdateEntry{ent}); err != nil && !strings.Contains(err.Error(), "store race") {
				return err
			}
		}
		return nil
	})
	runUntilStop(&eg, stop, func() error {
		hfs.ForgetOutputs(ctx, dir, []path.Path{out})
		_, err := hfs.Stat(ctx, dir, out)
		return err
	})
	for range 4 {
		runUntilStop(&eg, stop, func() error {
			if _, err := hfs.ReadDir(ctx, dir, out); err != nil {
				return err
			}
			_, err := hfs.StatIfExists(ctx, dir, out)
			return err
		})
	}
	if err := eg.Wait(); err != nil {
		t.Fatalf("concurrent directory replace: %v", err)
	}
}

func TestConcurrentIdenticalNonDirUpdatesNoStoreRace(t *testing.T) {
	t.Run("update", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		fileRel := path.New("gen/same.o")
		fileAbs := filepath.Join(dir, "gen/same.o")
		mustNoErr(t, os.MkdirAll(filepath.Dir(fileAbs), 0o755))
		mustNoErr(t, os.WriteFile(fileAbs, []byte("obj"), 0o644))
		fi, err := hfs.Stat(ctx, dir, fileRel)
		mustNoErr(t, err)
		mtime := fi.ModTime()
		action := digest.Digest{Hash: "same-action", SizeBytes: 1}
		mustNoErr(t, hfs.Update(ctx, dir, []hashfs.UpdateEntry{
			localUpdateEntry(fileRel, 0o644, mtime, mtime, []byte("cmdhash"), action, false),
		}))
		var eg errgroup.Group
		for g := range 4 {
			eg.Go(func() error {
				for i := range 200 {
					ent := localUpdateEntry(fileRel, 0o644, mtime, mtime.Add(time.Duration(i)*time.Millisecond), []byte("cmdhash"), action, (g+i)%2 == 0)
					if err := hfs.Update(ctx, dir, []hashfs.UpdateEntry{ent}); err != nil {
						return err
					}
				}
				return nil
			})
		}
		if err := eg.Wait(); err != nil {
			t.Fatalf("concurrent identical Update: %v", err)
		}
	})

	t.Run("remove", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		fileRel := path.New("gen/removed.o")
		mustNoErr(t, hfs.Remove(ctx, dir, fileRel))
		var eg errgroup.Group
		for range 4 {
			eg.Go(func() error {
				for range 200 {
					if err := hfs.Remove(ctx, dir, fileRel); err != nil {
						return err
					}
				}
				return nil
			})
		}
		mustNoErr(t, eg.Wait())
	})
}

func TestInMemorySourcePersistRace(t *testing.T) {
	ctx := t.Context()
	dir, hfs := newTestHashFS(t, hashfs.Option{
		StateFile:     filepath.Join(t.TempDir(), ".siso_fs_state"),
		CompressLevel: 1,
		OutputLocal:   func(context.Context, string, bool) bool { return false },
	})
	rel := path.New("gen/libbase.a")
	copyRel := path.New("gen/libbase_copy.a")
	full := path.Path(hashfs.MakeFullpath(dir, string(rel)))
	content := []byte("!<thin>\nobj/base/foo.o\n")
	cmdhash := []byte("ar-cmdhash")
	baseTime := time.Now().Add(-time.Minute).Truncate(time.Second)

	n := 200
	if testing.Short() {
		n = 40
	}
	for i := range n {
		// Re-seed a fresh memOnly entry each iteration so Persist, shouldKeep,
		// SetExecutables, Flush, Copy, and State race on the transition.
		hfs.ForgetOutputs(ctx, dir, []path.Path{rel, copyRel})
		mustNoErr(t, hfs.WriteFile(ctx, dir, rel, content, false, baseTime.Add(time.Duration(i)*time.Millisecond), cmdhash, nil))
		ents, err := hfs.Entries(ctx, dir, []path.Path{rel})
		mustNoErr(t, err)
		if len(ents) != 1 {
			t.Fatalf("iter %d: Entries() = %d; want 1", i, len(ents))
		}
		ds := blob.NewStore()
		ds.Set(ents[0].Data)
		dg := ents[0].Data.Digest()

		var eg errgroup.Group
		start := make(chan struct{})
		eg.Go(func() error {
			<-start
			ds.Persist(ctx, dg)
			return nil
		})
		eg.Go(func() error {
			<-start
			// Unchanged WriteFile triggers shouldKeep clone+swap and tests
			// storeEntry CAS retry against concurrent Persist.
			return hfs.WriteFile(ctx, dir, rel, content, false, baseTime.Add(time.Duration(i+1)*time.Millisecond), cmdhash, nil)
		})
		eg.Go(func() error {
			<-start
			hfs.SetExecutables(ctx, map[path.Path]bool{full: true})
			return nil
		})
		eg.Go(func() error {
			<-start
			_ = hfs.State(ctx)
			if fi, err := hfs.Stat(ctx, dir, rel); err == nil {
				_ = fi.Mode()
				_ = fi.ModTime()
				_ = fi.IsChanged()
				_ = fi.Sys()
			}
			return nil
		})
		eg.Go(func() error {
			<-start
			_ = hfs.Copy(ctx, dir, rel, copyRel, baseTime.Add(time.Duration(i)*time.Millisecond), cmdhash, nil)
			return nil
		})
		if i%2 == 0 {
			eg.Go(func() error {
				<-start
				return hfs.Flush(ctx, dir, []path.Path{rel})
			})
		}
		close(start)
		if err := eg.Wait(); err != nil {
			t.Fatalf("iter %d: %v", i, err)
		}
	}
}
