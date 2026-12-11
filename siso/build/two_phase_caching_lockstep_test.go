// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"fmt"
	"io/fs"
	"iter"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/reapi/merkletree"
	"go.chromium.org/build/siso/reapi/reapitest"
	"go.chromium.org/build/siso/sync/semaphore"
)

// referenceMatchInputRoot implements matchInputRoot using only CAS Proto reads
// and HashFS.Entries as an independent equivalence oracle.
func referenceMatchInputRoot(ctx context.Context, b *Builder, inputRootDigest digest.Digest) ([]path.Path, error) {
	var inputs, emptyDirs []path.Path
	var walk func(dname string, dd digest.Digest) error
	walk = func(dname string, dd digest.Digest) error {
		var pdir rpb.Directory
		if err := b.reapiclient.Proto(ctx, dd, &pdir); err != nil {
			return err
		}
		dir := reapi.NewDir(&pdir)
		if dir.IsEmpty() {
			if dname != "" {
				emptyDirs = append(emptyDirs, path.Path(dname))
			}
			return nil
		}
		var names []path.Path
		m := make(map[path.Path]merkletree.Entry)
		for j := range dir.NumFiles() {
			name, dg, isExec := dir.File(j)
			p := path.Path(filepath.ToSlash(filepath.Join(dname, name)))
			names = append(names, p)
			m[p] = merkletree.Entry{Name: p, Data: blob.NewData(nil, dg), IsExecutable: isExec}
		}
		for j := range dir.NumDirectories() {
			name, _ := dir.Directory(j)
			p := path.Path(filepath.ToSlash(filepath.Join(dname, name)))
			names = append(names, p)
			m[p] = merkletree.Entry{Name: p}
		}
		for j := range dir.NumSymlinks() {
			name, target := dir.Symlink(j)
			p := path.Path(filepath.ToSlash(filepath.Join(dname, name)))
			names = append(names, p)
			m[p] = merkletree.Entry{Name: p, Target: target}
		}
		ents, err := b.hashFS.Entries(ctx, b.path.WorkspaceRoot, names)
		if err != nil {
			return err
		}
		if len(ents) != len(names) {
			return fmt.Errorf("missing entries in %q", dname)
		}
		for _, ent := range ents {
			e, ok := m[ent.Name]
			if !ok {
				return fmt.Errorf("unexpected %q", ent.Name)
			}
			if !e.Data.IsZero() {
				if ent.Data.Digest() != e.Data.Digest() || ent.IsExecutable != e.IsExecutable {
					return fmt.Errorf("file mismatch %q", ent.Name)
				}
				inputs = append(inputs, e.Name)
				continue
			}
			if e.Target != "" {
				if ent.Target != e.Target {
					return fmt.Errorf("symlink mismatch %q", ent.Name)
				}
				inputs = append(inputs, e.Name)
				continue
			}
			if !ent.Data.IsZero() {
				return fmt.Errorf("file where dir expected %q", ent.Name)
			}
			if ent.Target != "" {
				fsys := b.hashFS.FileSystem(ctx, b.path.WorkspaceRoot)
				fi, err := fsys.StatIfExists(string(ent.Name))
				if err != nil || !fi.IsDir() {
					return fmt.Errorf("symlink not dir %q", ent.Name)
				}
			}
		}
		for j := range dir.NumDirectories() {
			name, sd := dir.Directory(j)
			subname := filepath.ToSlash(filepath.Join(dname, name))
			if err := walk(subname, sd); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk("", inputRootDigest); err != nil {
		return nil, err
	}
	slices.Sort(emptyDirs)
	return append(inputs, slices.Compact(emptyDirs)...), nil
}

func TestMatchInputRoot_EquivalenceRandom(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("two phase caching test is only on linux")
	}
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream_%t", stream), func(t *testing.T) {
			ctx := t.Context()
			for seed := range uint64(12) {
				rng := rand.New(rand.NewPCG(seed+1, seed+101))
				dir, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}

				// Build a shared subtree and per-step files on disk.
				var sharedEntries []merkletree.Entry
				for d := range 4 {
					sub := fmt.Sprintf("shared/d%d", d)
					if err := os.MkdirAll(filepath.Join(dir, sub), 0755); err != nil {
						t.Fatal(err)
					}
					for f := range 3 + rng.IntN(4) {
						rel := fmt.Sprintf("%s/h%d.h", sub, f)
						var body []byte
						if rng.IntN(5) != 0 {
							body = fmt.Appendf(nil, "seed=%d d=%d f=%d", seed, d, f)
						}
						execBit := rng.IntN(3) == 0
						mode := fs.FileMode(0644)
						if execBit {
							mode = 0755
						}
						if err := os.WriteFile(filepath.Join(dir, rel), body, mode); err != nil {
							t.Fatal(err)
						}
						sharedEntries = append(sharedEntries, merkletree.Entry{
							Name:         path.Path(rel),
							Data:         blob.FromBytes(digest.SHA256, rel, body),
							IsExecutable: execBit,
						})
					}
				}
				// Extra local-only file must not affect matching.
				if err := os.WriteFile(filepath.Join(dir, "shared/d0/untracked.tmp"), []byte("extra"), 0644); err != nil {
					t.Fatal(err)
				}

				// Add symlinks, symlink-to-dir, and empty directories.
				var stepEntries []merkletree.Entry
				stepEntries = append(stepEntries, sharedEntries...)
				if err := os.MkdirAll(filepath.Join(dir, "real_inc/nested"), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "real_inc/nested/hdr.h"), []byte("hdr"), 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("real_inc", filepath.Join(dir, "link_dir")); err != nil {
					t.Fatal(err)
				}
				if rng.IntN(2) == 0 {
					stepEntries = append(stepEntries, merkletree.Entry{
						Name: "link_dir/nested/hdr.h",
						Data: blob.FromBytes(digest.SHA256, "hdr.h", []byte("hdr")),
					})
				}
				if err := os.Symlink("shared/d0/h0.h", filepath.Join(dir, "sym_file")); err != nil {
					t.Fatal(err)
				}
				if rng.IntN(2) == 0 {
					stepEntries = append(stepEntries, merkletree.Entry{
						Name:   "sym_file",
						Target: "shared/d0/h0.h",
					})
				}
				for _, empty := range []string{"empty_a", "empty_b/inner"} {
					if err := os.MkdirAll(filepath.Join(dir, empty), 0755); err != nil {
						t.Fatal(err)
					}
					if rng.IntN(2) == 0 {
						stepEntries = append(stepEntries, merkletree.Entry{Name: path.Path(empty)})
					}
				}
				// Per-step unique file so root2 is cold while shared/ is already cached.
				if err := os.MkdirAll(filepath.Join(dir, "src"), 0755); err != nil {
					t.Fatal(err)
				}
				for _, src := range []string{"src/a.cc", "src/b.cc"} {
					if err := os.WriteFile(filepath.Join(dir, src), []byte(src), 0644); err != nil {
						t.Fatal(err)
					}
				}

				fakere := &reapitest.Fake{}
				reclient := reapitest.NewWithOption(ctx, t, fakere, reapi.Option{WalkDirStream: stream})
				buildRoot := func(ents []merkletree.Entry) digest.Digest {
					ds := blob.NewStore()
					tree := merkletree.New(digest.SHA256, ds)
					for _, ent := range ents {
						tree.Set(ent)
					}
					d, err := tree.Build(ctx)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := reclient.UploadAll(ctx, ds); err != nil {
						t.Fatal(err)
					}
					return d
				}

				// Root 1 warms shared/ in walkdirCache.
				root1 := buildRoot(append(slices.Clone(stepEntries), merkletree.Entry{
					Name: "src/a.cc",
					Data: blob.FromBytes(digest.SHA256, "src/a.cc", []byte("src/a.cc")),
				}))

				// Root 2 has a cold root + cold src/ but shares cached shared/.
				root2Ents := append(slices.Clone(stepEntries), merkletree.Entry{
					Name: "src/b.cc",
					Data: blob.FromBytes(digest.SHA256, "src/b.cc", []byte("src/b.cc")),
				})
				// On odd seeds inject a random mismatch into root2Ents.
				if seed%2 == 1 {
					switch rng.IntN(5) {
					case 0: // digest mismatch
						idx := rng.IntN(len(sharedEntries))
						root2Ents[idx].Data = blob.FromBytes(digest.SHA256, "wrong", []byte("wrong-content"))
					case 1: // exec bit mismatch
						idx := rng.IntN(len(sharedEntries))
						root2Ents[idx].IsExecutable = !root2Ents[idx].IsExecutable
					case 2: // missing file
						root2Ents = append(root2Ents, merkletree.Entry{
							Name: "shared/d0/missing.h",
							Data: blob.FromBytes(digest.SHA256, "missing.h", []byte("x")),
						})
					case 3: // symlink target mismatch
						root2Ents = slices.DeleteFunc(root2Ents, func(e merkletree.Entry) bool {
							return e.Name == "sym_file"
						})
						root2Ents = append(root2Ents, merkletree.Entry{
							Name:   "sym_file",
							Target: "wrong_target",
						})
					case 4: // file where dir expected
						root2Ents = slices.DeleteFunc(root2Ents, func(e merkletree.Entry) bool {
							return e.Name == "shared/d0/h0.h"
						})
						root2Ents = append(root2Ents, merkletree.Entry{
							Name: "shared/d0/h0.h/child.h",
							Data: blob.FromBytes(digest.SHA256, "child.h", []byte("x")),
						})
					}
				}
				root2 := buildRoot(root2Ents)

				hfs, err := hashfs.New(ctx, hashfs.Option{})
				if err != nil {
					t.Fatal(err)
				}
				defer hfs.Close(context.WithoutCancel(ctx))
				if err := hfs.WaitReady(ctx); err != nil {
					t.Fatal(err)
				}
				b := &Builder{
					path:        NewPath(dir, "out/siso"),
					hashFS:      hfs,
					reapiclient: reclient,
				}
				rt := reapiTwoPhaseCaching{b: b}

				// Warm root1 (caches shared/ in walkdirCache and populates HashFS).
				if _, err := rt.matchInputRoot(ctx, root1); err != nil {
					t.Fatalf("seed %d warm root1: %v", seed, err)
				}

				// Compare root2 on cold-root (pass 0) and warm-root (pass 1).
				for pass := range 2 {
					gotCount, errCount := rt.matchInputRootCount(ctx, root2)
					gotInputs, errInputs := rt.matchInputRoot(ctx, root2)
					wantInputs, errOracle := referenceMatchInputRoot(ctx, b, root2)
					if (errCount != nil) != (errOracle != nil) {
						t.Fatalf("seed %d pass %d: matchInputRootCount err=%v; oracle err=%v", seed, pass, errCount, errOracle)
					}
					if (errInputs != nil) != (errOracle != nil) {
						t.Fatalf("seed %d pass %d: matchInputRoot err=%v; oracle err=%v", seed, pass, errInputs, errOracle)
					}
					if errOracle != nil {
						continue
					}
					if gotCount != len(wantInputs) {
						t.Errorf("seed %d pass %d: count=%d; want %d", seed, pass, gotCount, len(wantInputs))
					}
					slices.Sort(gotInputs)
					slices.Sort(wantInputs)
					if diff := cmp.Diff(wantInputs, gotInputs); diff != "" {
						t.Errorf("seed %d pass %d: inputs diff -oracle +got:\n%s", seed, pass, diff)
					}
				}
			}
		})
	}
}

func TestMatchInputRoot_MidWalkMutation(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("two phase caching test is only on linux")
	}
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const ndirs = 10
	const nfilesPerDir = 16
	ds := blob.NewStore()
	tree := merkletree.New(digest.SHA256, ds)
	for d := range ndirs {
		sub := fmt.Sprintf("pkg/d%02d", d)
		if err := os.MkdirAll(filepath.Join(dir, sub), 0755); err != nil {
			t.Fatal(err)
		}
		for f := range nfilesPerDir {
			rel := fmt.Sprintf("%s/f%02d.h", sub, f)
			body := fmt.Appendf(nil, "content-%d-%d", d, f)
			if err := os.WriteFile(filepath.Join(dir, rel), body, 0644); err != nil {
				t.Fatal(err)
			}
			tree.Set(merkletree.Entry{
				Name: path.Path(rel),
				Data: blob.FromBytes(digest.SHA256, rel, body),
			})
		}
	}
	rootDigest, err := tree.Build(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reclient := reapitest.NewWithOption(ctx, t, &reapitest.Fake{}, reapi.Option{WalkDirStream: true})
	if _, err := reclient.UploadAll(ctx, ds); err != nil {
		t.Fatal(err)
	}
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(context.WithoutCancel(ctx))
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	rt := reapiTwoPhaseCaching{b: &Builder{
		path:        NewPath(dir, "out/siso"),
		hashFS:      hfs,
		reapiclient: reclient,
	}}

	// Warm walkdirCache and HashFS.
	const wantTotal = ndirs * nfilesPerDir
	n, err := rt.matchInputRootCount(ctx, rootDigest)
	if err != nil || n != wantTotal {
		t.Fatalf("initial matchInputRootCount = %d, %v; want %d, nil", n, err, wantTotal)
	}

	// Concurrent readers and writers exercising WriteFile, Remove, SetExecutables,
	// and same-mtime Update mode flips under -race.
	var stop atomic.Bool
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			for !stop.Load() {
				cnt, err := rt.matchInputRootCount(ctx, rootDigest)
				if err == nil && cnt != wantTotal {
					t.Errorf("matchInputRootCount returned %d; want %d", cnt, wantTotal)
					return
				}
			}
		})
	}
	target := path.Path("pkg/d05/f07.h")
	origBody := []byte("content-5-7")
	fullTarget := path.JoinRoot(dir, target)
	for i := range 25 {
		if err := hfs.WriteFile(ctx, dir, target, fmt.Appendf(nil, "mut-%d", i), false, time.Now(), nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := hfs.Remove(ctx, dir, target); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		if err := hfs.WriteFile(ctx, dir, target, origBody, false, now, nil, nil); err != nil {
			t.Fatal(err)
		}
		hfs.SetExecutables(ctx, map[path.Path]bool{fullTarget: true})
		if err := hfs.Update(ctx, dir, []hashfs.UpdateEntry{{
			Name:        target,
			ModTime:     now,
			Mode:        fs.FileMode(0644),
			UpdatedTime: now,
			IsLocal:     true,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	stop.Store(true)
	wg.Wait()

	// After restoring, match must succeed.
	if n, err := rt.matchInputRootCount(ctx, rootDigest); err != nil || n != wantTotal {
		t.Fatalf("post-restore matchInputRootCount = %d, %v; want %d, nil", n, err, wantTotal)
	}

	// Flip executable bit via SetExecutables: must immediately mismatch.
	hfs.SetExecutables(ctx, map[path.Path]bool{fullTarget: true})
	if _, err := rt.matchInputRootCount(ctx, rootDigest); err == nil {
		t.Fatal("matchInputRootCount = nil after SetExecutables; want mismatch")
	}
}

type fakeActionCacheMap struct {
	actions []*rpb.Action
}

func (f fakeActionCacheMap) Add(context.Context, string, digest.Digest) error {
	return nil
}

func (f fakeActionCacheMap) List(context.Context, string, int) iter.Seq2[*rpb.Action, error] {
	return func(yield func(*rpb.Action, error) bool) {
		for _, a := range f.actions {
			if !yield(a, nil) {
				return
			}
		}
	}
}

func TestCheckInputCountMetric(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("two phase caching test is only on linux")
	}
	for _, tc := range []struct {
		name       string
		files      map[string]string
		wantInputs int
	}{
		{name: "zero_inputs", files: nil, wantInputs: 0},
		{name: "three_inputs", files: map[string]string{"a.h": "a", "sub/b.h": "b", "sub/c.h": "c"}, wantInputs: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			ds := blob.NewStore()
			tree := merkletree.New(digest.SHA256, ds)
			for rel, body := range tc.files {
				full := filepath.Join(dir, rel)
				if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(body), 0644); err != nil {
					t.Fatal(err)
				}
				tree.Set(merkletree.Entry{
					Name: path.Path(rel),
					Data: blob.FromBytes(digest.SHA256, rel, []byte(body)),
				})
			}
			inputRootDigest, err := tree.Build(ctx)
			if err != nil {
				t.Fatal(err)
			}

			hfs, err := hashfs.New(ctx, hashfs.Option{})
			if err != nil {
				t.Fatal(err)
			}
			defer hfs.Close(context.WithoutCancel(ctx))
			if err := hfs.WaitReady(ctx); err != nil {
				t.Fatal(err)
			}

			cmd := &execute.Cmd{
				ID:            "test-step",
				Args:          []string{"true"},
				WorkspaceRoot: dir,
				WorkDir:       "out/siso",
				Inputs:        []path.Path{"trigger.txt"},
				Outputs:       []path.Path{"out/siso/out.txt"},
				HashFS:        hfs,
			}
			cmdDigest, err := cmd.CommandDigest(ctx, ds)
			if err != nil {
				t.Fatal(err)
			}
			action := &rpb.Action{
				CommandDigest:   cmdDigest.Proto(),
				InputRootDigest: inputRootDigest.Proto(),
			}
			actionData, err := blob.FromProtoMessage(digest.SHA256, action)
			if err != nil {
				t.Fatal(err)
			}
			ds.Set(actionData)

			outData := blob.FromBytes(digest.SHA256, "out.txt", []byte("ok"))
			ds.Set(outData)
			fakere := &reapitest.Fake{}
			reclient := reapitest.NewWithOption(ctx, t, fakere, reapi.Option{WalkDirStream: true})
			if _, err := reclient.UploadAll(ctx, ds); err != nil {
				t.Fatal(err)
			}
			if err := reclient.UpdateActionResult(ctx, actionData.Digest(), &rpb.ActionResult{
				OutputFiles: []*rpb.OutputFile{{
					Path:   "out.txt",
					Digest: outData.Digest().Proto(),
				}},
			}); err != nil {
				t.Fatal(err)
			}
			cache, err := NewCache(ctx, CacheOptions{
				Store:      reclient.CacheStore(),
				EnableRead: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			b := &Builder{
				path:           NewPath(dir, "out/siso"),
				hashFS:         hfs,
				reapiclient:    reclient,
				cache:          cache,
				cacheSema:      semaphore.New("cache", 1),
				statusReporter: noopStatusReporter{},
				stats:          newStats(1),
				start:          time.Now(),
			}
			rt := reapiTwoPhaseCaching{
				b:              b,
				actionCacheMap: fakeActionCacheMap{actions: []*rpb.Action{action}},
			}
			step := &Step{
				def:           fakeStepDef{},
				cmd:           cmd,
				outputPaths:   []string{"out.txt"},
				startReported: &sync.Once{},
				state:         &stepState{},
			}
			if err := rt.Check(ctx, "key", step); err != nil {
				t.Fatalf("Check: %v", err)
			}
			if step.metrics.Inputs != tc.wantInputs {
				t.Errorf("step.metrics.Inputs = %d; want %d", step.metrics.Inputs, tc.wantInputs)
			}
		})
	}
}

func TestCheckCacheMissResetsMatchedInputs(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("two phase caching test is only on linux")
	}
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.h"), []byte("a"), 0644); err != nil {
		t.Fatal(err)
	}
	ds := blob.NewStore()
	tree := merkletree.New(digest.SHA256, ds)
	tree.Set(merkletree.Entry{Name: "a.h", Data: blob.FromBytes(digest.SHA256, "a.h", []byte("a"))})
	inputRootDigest, err := tree.Build(ctx)
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(context.WithoutCancel(ctx))
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	origInputs := []path.Path{"trigger1.txt", "trigger2.txt"}
	cmd := &execute.Cmd{
		ID:            "miss-step",
		Args:          []string{"true"},
		WorkspaceRoot: dir,
		WorkDir:       "out/siso",
		Inputs:        origInputs,
		Outputs:       []path.Path{"out/siso/out.txt"},
		HashFS:        hfs,
	}
	cmdDigest, err := cmd.CommandDigest(ctx, ds)
	if err != nil {
		t.Fatal(err)
	}
	action := &rpb.Action{
		CommandDigest:   cmdDigest.Proto(),
		InputRootDigest: inputRootDigest.Proto(),
	}
	// Do NOT upload an ActionResult so execRemoteCache misses after input_root matches.
	reclient := reapitest.NewWithOption(ctx, t, &reapitest.Fake{}, reapi.Option{WalkDirStream: true})
	if _, err := reclient.UploadAll(ctx, ds); err != nil {
		t.Fatal(err)
	}
	cache, err := NewCache(ctx, CacheOptions{
		Store:      reclient.CacheStore(),
		EnableRead: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	b := &Builder{
		path:           NewPath(dir, "out/siso"),
		hashFS:         hfs,
		reapiclient:    reclient,
		cache:          cache,
		cacheSema:      semaphore.New("cache", 1),
		statusReporter: noopStatusReporter{},
		stats:          newStats(1),
		start:          time.Now(),
	}
	rt := reapiTwoPhaseCaching{
		b:              b,
		actionCacheMap: fakeActionCacheMap{actions: []*rpb.Action{action}},
	}
	step := &Step{
		def:           fakeStepDef{},
		cmd:           cmd,
		outputPaths:   []string{"out.txt"},
		startReported: &sync.Once{},
		state:         &stepState{},
	}
	if err := rt.Check(ctx, "key", step); err == nil {
		t.Fatal("Check = nil on missing ActionResult; want cache miss error")
	}
	if step.hasMatchedInputs || step.matchedInputs != 0 {
		t.Errorf("after miss: hasMatchedInputs=%t matchedInputs=%d; want false, 0", step.hasMatchedInputs, step.matchedInputs)
	}
	if !slices.Equal(step.cmd.Inputs, origInputs) {
		t.Errorf("after miss: step.cmd.Inputs = %q; want %q", step.cmd.Inputs, origInputs)
	}
	step.metrics.done(ctx, b, step, b.start)
	if step.metrics.Inputs != len(origInputs) {
		t.Errorf("after miss: step.metrics.Inputs = %d; want %d", step.metrics.Inputs, len(origInputs))
	}
}
