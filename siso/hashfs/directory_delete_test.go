// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

// TestDirectoryDeleteKeepsPopulatedDir is a regression test for the racing
// "missing outputs" failure fixed in commit 17c8f73e.
//
// In racing mode a step's RecordOutputsFromLocal -> RetrieveUpdateEntriesFromLocal
// clears the negative cache of parent directories by calling directory.delete on
// ancestor dir nodes. Deleting a directory node also evicts all of its children,
// so when a concurrent racing step has recorded a remote-won (is_local=false)
// output in the same directory, that sibling entry lives under the same hashfs
// dir node and would be orphaned -- b.outputs() can then no longer Stat it and
// the step fails with a spurious "missing outputs".
//
// directory.delete must never evict a directory node that still has children.
func TestDirectoryDeleteKeepsPopulatedDir(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer hfs.Close(ctx)

	// A concurrent racing step recorded a remote-won output (is_local=false,
	// digest only -- not written to local disk) under outdir/. This creates a
	// virtual "outdir" dir node in hashfs holding the sibling entry.
	sibling := path.Path("outdir/sibling.o")
	sd := digest.Digest{Hash: "siblinghash", SizeBytes: 4}
	err = hfs.Update(ctx, dir, []UpdateEntry{{
		Name:    sibling,
		Entry:   &merkletree.Entry{Name: sibling, Data: blob.NewData(nil, sd)},
		Mode:    0o644,
		CmdHash: []byte("cmdhash"),
	}})
	if err != nil {
		t.Fatalf("Update(%q): %v", sibling, err)
	}
	if _, err := hfs.Stat(ctx, dir, sibling); err != nil {
		t.Fatalf("Stat(%q) before delete: %v; want nil", sibling, err)
	}

	// This is exactly what RetrieveUpdateEntriesFromLocal's parent-directory
	// negative-cache clearing does while a different step records its own local
	// output in outdir/: directory.delete on the parent dir node, which keeps a
	// populated directory.
	hfs.directory.delete(ctx, path.Path(filepath.ToSlash(filepath.Join(dir, "outdir"))))

	// The remote-won sibling must survive: deleting a populated dir node is
	// never a valid cache invalidation.
	if _, err := hfs.Stat(ctx, dir, sibling); err != nil {
		t.Errorf("Stat(%q) after directory.delete(outdir) = %v; want nil (sibling was orphaned)", sibling, err)
	}
}

// TestDirectoryDeleteKeepsEmptyDir is a regression test for the racing orphan
// window the populated-dir guard does not close: directory.delete must never evict
// a directory node, not even an empty one.
//
// In storeEntry, Update(outdir/sibling.o) publishes the outdir directory node into
// its parent map (storeNextDir) BEFORE it stores sibling.o under it. If a concurrent
// parent-cache-clearing directory.delete(outdir) runs in that gap, the old guard's
// Range sees no children and unlinks outdir; the in-flight Update then stores
// sibling.o into an orphaned directory, so the "missing outputs" failure recurs. The
// fix is to never evict a directory node (the empty-vs-populated check is racy);
// real directory removal goes through deleteForce/RemoveAll.
func TestDirectoryDeleteKeepsEmptyDir(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer hfs.Close(ctx)

	// Build an empty virtual directory node: record a child (remote-won, not on
	// local disk) to create out/sub, then force-remove the child so out/sub is an
	// empty directory node that exists only in hashfs (not on disk). A surviving
	// Stat(out/sub) therefore proves the entry itself was not evicted.
	child := path.Path("out/sub/child")
	cd := digest.Digest{Hash: "childhash", SizeBytes: 4}
	err = hfs.Update(ctx, dir, []UpdateEntry{{
		Name:    child,
		Entry:   &merkletree.Entry{Name: child, Data: blob.NewData(nil, cd)},
		Mode:    0o644,
		CmdHash: []byte("cmdhash"),
	}})
	if err != nil {
		t.Fatalf("Update(%q): %v", child, err)
	}
	hfs.directory.deleteForce(ctx, path.Path(filepath.ToSlash(filepath.Join(dir, string(child)))))
	outSub := path.Path(filepath.ToSlash(filepath.Join(dir, "out/sub")))
	if e, _, _, ok := hfs.directory.lookup(ctx, outSub); !ok || e == nil || e.getDir() == nil {
		t.Fatalf("precondition: out/sub is not an empty in-memory dir node (ok=%v)", ok)
	}

	// Clearing a parent's negative cache must not evict the (empty) directory node.
	hfs.directory.delete(ctx, outSub)

	if e, _, _, ok := hfs.directory.lookup(ctx, outSub); !ok || e == nil || e.getDir() == nil {
		t.Errorf("out/sub dir node evicted by directory.delete (ok=%v); want it preserved", ok)
	}
}

// TestForgetMissingsInDir_PrunesUnderMissingGeneratedDir is a regression test for
// the deleteNotGenerated path: when a generated output directory is itself gone on
// local disk, its stale non-generated children must still be pruned. The generated
// check must apply only to leaves, not skip the whole directory before recursing.
// Covers both entry points: ForgetMissingsInDir on the generated dir directly, and
// on its parent (so deleteNotGeneratedLeaves recurses into a generated subdir).
func TestForgetMissingsInDir_PrunesUnderMissingGeneratedDir(t *testing.T) {
	for _, target := range []string{"out/gendir", "out"} {
		t.Run(target, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			dir, err := filepath.EvalSymlinks(dir)
			if err != nil {
				t.Fatal(err)
			}
			hfs, err := New(ctx, Option{})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer hfs.Close(ctx)

			// out/gendir is a generated output dir (cmdhash) now GONE on local disk;
			// out/gendir/stale is a non-generated child cached under it. Neither is
			// written to disk.
			if err := hfs.Update(ctx, dir, []UpdateEntry{{
				Name:    "out/gendir",
				Entry:   &merkletree.Entry{Name: "out/gendir"},
				Mode:    0o755 | fs.ModeDir,
				CmdHash: []byte("dircmdhash"),
			}}); err != nil {
				t.Fatalf("Update(out/gendir): %v", err)
			}
			stale := path.Path("out/gendir/stale")
			sd := digest.Digest{Hash: "stalehash", SizeBytes: 4}
			if err := hfs.Update(ctx, dir, []UpdateEntry{{
				Name:  stale,
				Entry: &merkletree.Entry{Name: stale, Data: blob.NewData(nil, sd)},
				Mode:  0o644,
			}}); err != nil {
				t.Fatalf("Update(%q): %v", stale, err)
			}
			staleFull := path.Path(filepath.ToSlash(filepath.Join(dir, string(stale))))
			if _, _, _, ok := hfs.directory.lookup(ctx, staleFull); !ok {
				t.Fatalf("precondition: %s not in hashfs", stale)
			}

			hfs.ForgetMissingsInDir(ctx, dir, path.Path(target))

			if _, _, _, ok := hfs.directory.lookup(ctx, staleFull); ok {
				t.Errorf("ForgetMissingsInDir(%q) left stale child %s reachable under a missing generated dir", target, stale)
			}
			// The generated dir node itself stays anchored (never unlinked).
			genFull := path.Path(filepath.ToSlash(filepath.Join(dir, "out/gendir")))
			if e, _, _, ok := hfs.directory.lookup(ctx, genFull); !ok || e.getDir() == nil {
				t.Errorf("ForgetMissingsInDir(%q) evicted the generated dir node out/gendir (ok=%v); want it preserved", target, ok)
			}
		})
	}
}

// TestForgetMissingsInDir_ReconcilesGeneratedDir is a regression test for the
// b/350662100 reconcile path: ForgetMissingsInDir on a generated output directory
// (cmdhash-stamped, like a recorded output dir) that still exists on disk must
// descend into it and prune children the step removed on disk. Skipping the whole
// directory just because its own entry is generated leaves stale removed files
// reachable.
func TestForgetMissingsInDir_ReconcilesGeneratedDir(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer hfs.Close(ctx)

	// out/gendir is a generated output directory (cmdhash, as recorded output dirs
	// are - execute/cmd.go), present on local disk.
	if err := os.MkdirAll(filepath.Join(dir, "out/gendir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := hfs.Update(ctx, dir, []UpdateEntry{{
		Name:    "out/gendir",
		Entry:   &merkletree.Entry{Name: "out/gendir"},
		Mode:    0o755 | fs.ModeDir,
		CmdHash: []byte("dircmdhash"),
	}}); err != nil {
		t.Fatalf("Update(out/gendir): %v", err)
	}
	// A non-generated file the step removed: cached under gendir, gone on disk.
	stale := path.Path("out/gendir/stale")
	sd := digest.Digest{Hash: "stalehash", SizeBytes: 4}
	if err := hfs.Update(ctx, dir, []UpdateEntry{{
		Name:  stale,
		Entry: &merkletree.Entry{Name: stale, Data: blob.NewData(nil, sd)},
		Mode:  0o644,
	}}); err != nil {
		t.Fatalf("Update(%q): %v", stale, err)
	}
	staleFull := path.Path(filepath.ToSlash(filepath.Join(dir, string(stale))))
	if _, _, _, ok := hfs.directory.lookup(ctx, staleFull); !ok {
		t.Fatalf("precondition: %s not in hashfs", stale)
	}

	hfs.ForgetMissingsInDir(ctx, dir, "out/gendir")

	if _, _, _, ok := hfs.directory.lookup(ctx, staleFull); ok {
		t.Errorf("ForgetMissingsInDir(out/gendir) left stale removed file %s reachable; the generated dir was not reconciled", stale)
	}
}

// TestForgetOutputsDropsOutputDirChildren verifies the exact-output invalidation
// path used after a racing remote win: declared output directories are owned by
// the step, so stale children from the canceled local racer must be forgotten.
func TestForgetOutputsDropsOutputDirChildren(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer hfs.Close(ctx)

	child := path.Path("out/sub/child")
	cd := digest.Digest{Hash: "childhash", SizeBytes: 4}
	err = hfs.Update(ctx, dir, []UpdateEntry{{
		Name:    child,
		Entry:   &merkletree.Entry{Name: child, Data: blob.NewData(nil, cd)},
		Mode:    0o644,
		CmdHash: []byte("cmdhash"),
	}})
	if err != nil {
		t.Fatalf("Update(%q): %v", child, err)
	}
	childFull := path.Path(filepath.ToSlash(filepath.Join(dir, string(child))))
	if _, _, _, ok := hfs.directory.lookup(ctx, childFull); !ok {
		t.Fatalf("precondition: %s not in hashfs", child)
	}

	hfs.ForgetOutputs(ctx, dir, []path.Path{"out"})

	if _, _, _, ok := hfs.directory.lookup(ctx, childFull); ok {
		t.Errorf("ForgetOutputs(out) left stale child %s reachable", child)
	}
}

// TestRetrieveUpdateEntriesFromLocal_RemovedDirDropsChildren is a regression test
// for the review follow-up to the Mode A guard: the child-preserving delete must
// not be used when the exact path itself disappeared from local disk.
//
// When a local action removes an output directory that hashfs still caches as a
// populated directory, RetrieveUpdateEntriesFromLocal sees Lstat(out/sub) ==
// ErrNotExist for the path itself and must drop the whole stale subtree. The
// child-preserving delete early-returns on a populated dir, leaving cached children
// (e.g. out/sub/child) reachable via Stat/ReadDir even though out/sub is gone. The
// "keep populated dir" guard is only correct for ancestor negative-cache clearing
// (where the parent still exists on disk); an exact-path removal needs deleteForce.
func TestRetrieveUpdateEntriesFromLocal_RemovedDirDropsChildren(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer hfs.Close(ctx)

	// hashfs caches out/sub as a populated directory (here via a recorded child,
	// not written to local disk), but out/sub does not exist on local disk - the
	// action that produced it removed it.
	child := path.Path("out/sub/child")
	cd := digest.Digest{Hash: "childhash", SizeBytes: 4}
	err = hfs.Update(ctx, dir, []UpdateEntry{{
		Name:    child,
		Entry:   &merkletree.Entry{Name: child, Data: blob.NewData(nil, cd)},
		Mode:    0o644,
		CmdHash: []byte("cmdhash"),
	}})
	if err != nil {
		t.Fatalf("Update(%q): %v", child, err)
	}
	if _, err := hfs.Stat(ctx, dir, child); err != nil {
		t.Fatalf("Stat(%q) precondition: %v; want nil", child, err)
	}

	// Record local outputs as RecordOutputsFromLocal does: out/sub is gone on disk
	// (ErrNotExist for the path itself), so its stale cached subtree must go.
	hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, []path.Path{"out/sub"})

	// The cached child must no longer be reachable: out/sub was removed, so a Stat
	// of out/sub/child must report it gone, not return the stale entry.
	if _, err := hfs.Stat(ctx, dir, child); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat(%q) after removing out/sub = %v; want fs.ErrNotExist (stale child survived)", child, err)
	}
}

// TestForgetMissingsInDir_RemovedDirDropsChildren is a regression test for the
// review follow-up: when a cached subdirectory is removed on local disk,
// ForgetMissingsInDir must drop stale cached children under it.
//
// The subtlety is that ForgetMissingsInDir gates every path through hfs.Stat, which
// for a directory does an internal disk Lstat and returns ErrNotExist when the dir
// is gone - so a removed subdir is skipped before reaching the per-file Lstat/delete
// loop, and Stat does not itself drop the cached children, leaving them
// reachable. The fix prunes stale non-generated leaves at that Stat==ErrNotExist
// point while keeping directory nodes anchored for concurrent child stores.
func TestForgetMissingsInDir_RemovedDirDropsChildren(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer hfs.Close(ctx)

	// out/sub is a real on-disk directory with a child; cache it, then remove the
	// subdirectory from disk (as a step that rewrites an output dir would).
	if err := os.MkdirAll(filepath.Join(dir, "out/sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "out/sub/child"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := hfs.ReadDir(ctx, dir, "out/sub"); err != nil {
		t.Fatalf("ReadDir(out/sub): %v", err)
	}
	if _, err := hfs.Stat(ctx, dir, "out/sub/child"); err != nil {
		t.Fatalf("Stat(out/sub/child) precondition: %v; want nil", err)
	}
	if err := os.RemoveAll(filepath.Join(dir, "out/sub")); err != nil {
		t.Fatal(err)
	}

	hfs.ForgetMissingsInDir(ctx, dir, "out")

	if _, err := hfs.Stat(ctx, dir, "out/sub/child"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat(out/sub/child) after ForgetMissingsInDir(out) = %v; want fs.ErrNotExist (stale child survived)", err)
	}
}

// TestForgetMissingsInDir_KeepsEmptyDirNode covers the storeNextDir publication
// window: an in-flight child store can publish an empty directory node before
// storing the child below it. Reconcile pruning must not unlink that directory.
func TestForgetMissingsInDir_KeepsEmptyDirNode(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer hfs.Close(ctx)

	child := path.Path("out/sub/child")
	cd := digest.Digest{Hash: "childhash", SizeBytes: 4}
	err = hfs.Update(ctx, dir, []UpdateEntry{{
		Name:    child,
		Entry:   &merkletree.Entry{Name: child, Data: blob.NewData(nil, cd)},
		Mode:    0o644,
		CmdHash: []byte("cmdhash"),
	}})
	if err != nil {
		t.Fatalf("Update(%q): %v", child, err)
	}
	hfs.directory.deleteForce(ctx, path.Path(filepath.ToSlash(filepath.Join(dir, string(child)))))
	outSub := path.Path(filepath.ToSlash(filepath.Join(dir, "out/sub")))
	if e, _, _, ok := hfs.directory.lookup(ctx, outSub); !ok || e == nil || e.getDir() == nil {
		t.Fatalf("precondition: out/sub is not an empty in-memory dir node (ok=%v)", ok)
	}

	hfs.ForgetMissingsInDir(ctx, dir, "out")

	if e, _, _, ok := hfs.directory.lookup(ctx, outSub); !ok || e == nil || e.getDir() == nil {
		t.Errorf("out/sub dir node evicted by ForgetMissingsInDir (ok=%v); want it preserved", ok)
	}
}

// TestForgetMissingsInDir_KeepsGeneratedDescendant is a regression test for a
// review follow-up to the removed-subdir fix: pruning a missing non-generated
// directory must not delete step-generated descendants under it.
//
// An intermediate directory created by storeNextDir is always isChanged=false even
// when it holds a generated (IsChanged) output - e.g. a remote-won is_local=false
// file never materialized on local disk. Force-removing the whole subtree based on
// the directory's own flag would evict that generated output and reintroduce
// spurious "missing outputs". The prune must check the whole subtree and keep it
// when any descendant is changed.
func TestForgetMissingsInDir_KeepsGeneratedDescendant(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer hfs.Close(ctx)

	// A generated (IsChanged), remote-won output under out/sub, not on local disk.
	// The intermediate out and out/sub dir nodes are isChanged=false.
	gen := path.Path("out/sub/gen.o")
	gd := digest.Digest{Hash: "genhash", SizeBytes: 5}
	err = hfs.Update(ctx, dir, []UpdateEntry{{
		Name:      gen,
		Entry:     &merkletree.Entry{Name: gen, Data: blob.NewData(nil, gd)},
		Mode:      0o644,
		CmdHash:   []byte("cmdhash"),
		IsChanged: true,
	}})
	if err != nil {
		t.Fatalf("Update(%q): %v", gen, err)
	}
	genFull := path.Path(filepath.ToSlash(filepath.Join(dir, string(gen))))
	if _, _, _, ok := hfs.directory.lookup(ctx, genFull); !ok {
		t.Fatalf("precondition: generated %s not in hashfs", gen)
	}

	// out is gone on local disk (it only held the remote-won output); reconciling
	// it must not evict the generated descendant.
	hfs.ForgetMissingsInDir(ctx, dir, "out")

	if _, _, _, ok := hfs.directory.lookup(ctx, genFull); !ok {
		t.Errorf("generated output %s was pruned by ForgetMissingsInDir; want preserved", gen)
	}
}

// TestForgetMissingsInDir_KeepsUnchangedGeneratedDescendant verifies restat_content
// style outputs: unchanged generated outputs can keep CmdHash while IsChanged is
// false, and still must not be pruned from a missing virtual directory.
func TestForgetMissingsInDir_KeepsUnchangedGeneratedDescendant(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer hfs.Close(ctx)

	gen := path.Path("out/sub/gen.o")
	gd := digest.Digest{Hash: "genhash", SizeBytes: 5}
	err = hfs.Update(ctx, dir, []UpdateEntry{{
		Name:    gen,
		Entry:   &merkletree.Entry{Name: gen, Data: blob.NewData(nil, gd)},
		Mode:    0o644,
		CmdHash: []byte("cmdhash"),
	}})
	if err != nil {
		t.Fatalf("Update(%q): %v", gen, err)
	}
	genFull := path.Path(filepath.ToSlash(filepath.Join(dir, string(gen))))
	if _, _, _, ok := hfs.directory.lookup(ctx, genFull); !ok {
		t.Fatalf("precondition: generated %s not in hashfs", gen)
	}

	hfs.ForgetMissingsInDir(ctx, dir, "out")

	if _, _, _, ok := hfs.directory.lookup(ctx, genFull); !ok {
		t.Errorf("unchanged generated output %s was pruned by ForgetMissingsInDir; want preserved", gen)
	}
}

// TestDirectoryDelete_DirReplacedByFile is a regression test for a review
// follow-up to the Mode A guard. When an output path that hashfs has cached as a
// populated directory becomes a regular file on disk, RecordOutputsFromLocal ->
// RetrieveUpdateEntriesFromLocal must be able to invalidate the stale directory
// entry so it can be replaced by the file. The "don't evict populated dirs"
// guard must apply only to parent negative-cache clearing, not to this explicit
// type-change invalidation of the path itself; otherwise the stale directory
// entry survives and hashfs reports out/p as a directory (ReadFile fails).
func TestDirectoryDelete_DirReplacedByFile(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer hfs.Close(ctx)

	// hashfs caches "out/p" as a populated directory.
	if err := os.MkdirAll(filepath.Join(dir, "out/p"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "out/p/child"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := hfs.ReadDir(ctx, dir, "out/p"); err != nil {
		t.Fatalf("ReadDir(out/p): %v", err)
	}
	if fi, err := hfs.Stat(ctx, dir, "out/p"); err != nil || !fi.IsDir() {
		t.Fatalf("precondition: Stat(out/p) isDir=%v err=%v; want dir", fi.IsDir(), err)
	}

	// On disk the path becomes a regular file (the action now produces a file at
	// out/p instead of a directory).
	if err := os.RemoveAll(filepath.Join(dir, "out/p")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "out/p"), []byte("now a file"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Record the local output, as RecordOutputsFromLocal does.
	ents := hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, []path.Path{"out/p"})
	if err := hfs.Update(ctx, dir, ents); err != nil {
		t.Fatalf("Update(out/p): %v", err)
	}

	// hashfs must now see out/p as a regular file, and reading it must succeed.
	fi, err := hfs.Stat(ctx, dir, "out/p")
	if err != nil {
		t.Fatalf("Stat(out/p) after type change: %v", err)
	}
	if fi.IsDir() {
		t.Errorf("Stat(out/p).IsDir() = true; want false (stale directory entry survived the type change)")
	}
	buf, err := hfs.ReadFile(ctx, dir, "out/p")
	if err != nil {
		t.Errorf("ReadFile(out/p) after type change: %v; want success", err)
	} else if string(buf) != "now a file" {
		t.Errorf("ReadFile(out/p) = %q; want %q", buf, "now a file")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func mustWriteFile(t *testing.T, p, data string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(t, os.WriteFile(p, []byte(data), 0o644))
}

func newTestDirHashFS(t *testing.T) (string, *HashFS) {
	t.Helper()
	return newInternalTestHashFS(t)
}

func mustStatErr(t *testing.T, hfs *HashFS, dir string, rel path.Path, want error) {
	t.Helper()
	if _, err := hfs.Stat(t.Context(), dir, rel); !errors.Is(err, want) {
		t.Fatalf("Stat(%q) = %v, want %v", rel, err, want)
	}
}

func mustStatOK(t *testing.T, hfs *HashFS, dir string, rel path.Path) {
	t.Helper()
	mustStatErr(t, hfs, dir, rel, nil)
}

func mustReadDirErr(t *testing.T, hfs *HashFS, dir string, rel path.Path, want error) {
	t.Helper()
	if _, err := hfs.ReadDir(t.Context(), dir, rel); !errors.Is(err, want) {
		t.Fatalf("ReadDir(%q) = %v, want %v", rel, err, want)
	}
}

func assertStatIfExists(t *testing.T, hfs *HashFS, dir string, rel path.Path, want error) {
	t.Helper()
	if _, err := hfs.StatIfExists(t.Context(), dir, rel); !errors.Is(err, want) {
		t.Errorf("StatIfExists(%q) = %v, want %v", rel, err, want)
	}
}

func mustUpdateDir(t *testing.T, hfs *HashFS, dir string, rel path.Path, cmd string, mt time.Time, isLocal bool, act digest.Digest) {
	t.Helper()
	var cmdHash []byte
	if cmd != "" {
		cmdHash = []byte(cmd)
	}
	must(t, hfs.Update(t.Context(), dir, []UpdateEntry{{
		Name: rel, Entry: &merkletree.Entry{Name: rel}, Mode: 0o755 | fs.ModeDir,
		ModTime: mt, UpdatedTime: mt, CmdHash: cmdHash, Action: act, IsChanged: true, IsLocal: isLocal,
	}}))
}

func mustUpdateRemoteFile(t *testing.T, hfs *HashFS, dir string, rel path.Path, data, cmd string, mt time.Time, act digest.Digest) {
	t.Helper()
	var cmdHash []byte
	if cmd != "" {
		cmdHash = []byte(cmd)
	}
	must(t, hfs.Update(t.Context(), dir, []UpdateEntry{{
		Name: rel, Entry: &merkletree.Entry{Name: rel, Data: blob.FromBytes(digest.SHA256, string(rel), []byte(data))},
		Mode: 0o644, ModTime: mt, UpdatedTime: mt, CmdHash: cmdHash, Action: act, IsLocal: false,
	}}))
}

func assertReadDirNames(t *testing.T, hfs *HashFS, dir string, rel path.Path, want ...string) {
	t.Helper()
	dents, err := hfs.ReadDir(t.Context(), dir, rel)
	must(t, err)
	got := make([]string, len(dents))
	for i, de := range dents {
		got[i] = de.Name()
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("ReadDir(%q) = %v, want %v", rel, got, want)
	}
}

func assertEntryNames(t *testing.T, hfs *HashFS, dir string, q path.Path, want ...path.Path) {
	t.Helper()
	ents, err := hfs.Entries(t.Context(), dir, []path.Path{q})
	must(t, err)
	got := make([]path.Path, len(ents))
	for i, ent := range ents {
		got[i] = ent.Name
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("Entries(%q) = %v, want %v", q, got, want)
	}
}

func stateContainsPath(hfs *HashFS, ctx context.Context, want string) bool {
	for _, ent := range hfs.State(ctx).Entries {
		if ent.Name == want {
			return true
		}
	}
	return false
}

func setupAbsentDir(t *testing.T, rel path.Path, withKeep bool) (string, *HashFS, string) {
	t.Helper()
	ctx := t.Context()
	dir, hfs := newTestDirHashFS(t)
	abs := filepath.Join(dir, string(rel))
	must(t, os.MkdirAll(abs, 0o755))
	if withKeep {
		mustWriteFile(t, filepath.Join(filepath.Dir(abs), "keep"), "k")
	}
	mustReadDirErr(t, hfs, dir, rel.Dir(), nil)
	must(t, os.Remove(abs))
	hfs.Forget(ctx, dir, []path.Path{rel})
	return dir, hfs, abs
}

func TestRemovedDirHiddenAndNestedLocalFiles(t *testing.T) {
	t1 := time.Now().Add(-20 * time.Second).Truncate(time.Second)

	t.Run("hide_recreate_and_mkdir", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs, subAbs := setupAbsentDir(t, "out/parent/sub", true)
		mustStatErr(t, hfs, dir, "out/parent/sub", fs.ErrNotExist)
		assertStatIfExists(t, hfs, dir, "out/parent/sub", fs.ErrNotExist)
		mustReadDirErr(t, hfs, dir, "out/parent/sub", fs.ErrNotExist)
		assertReadDirNames(t, hfs, dir, "out/parent", "keep")
		assertEntryNames(t, hfs, dir, "out/parent/", "out/parent/keep")

		must(t, os.Mkdir(subAbs, 0o755))
		mustStatOK(t, hfs, dir, "out/parent/sub")
		assertReadDirNames(t, hfs, dir, "out/parent", "keep", "sub")
		mustWriteFile(t, filepath.Join(subAbs, "new.txt"), "n")
		assertEntryNames(t, hfs, dir, "out/parent/", "out/parent/keep", "out/parent/sub/new.txt")

		must(t, hfs.Mkdir(ctx, dir, "out/mk/a", nil, nil))
		must(t, os.Remove(filepath.Join(dir, "out/mk/a")))
		hfs.Forget(ctx, dir, []path.Path{"out/mk/a"})
		assertStatIfExists(t, hfs, dir, "out/mk/a", fs.ErrNotExist)
		assertReadDirNames(t, hfs, dir, "out/mk")
	})

	for _, name := range []string{"Forget", "ReadDir_parent", "ReadDir_removed", "Stat_removed", "ForgetMissingsInDir"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			dir, hfs := newTestDirHashFS(t)
			mustWriteFile(t, filepath.Join(dir, "out/parent/keep"), "k")
			mustWriteFile(t, filepath.Join(dir, "out/parent/a/f.txt"), "f")
			mustWriteFile(t, filepath.Join(dir, "out/parent/a/b/g.txt"), "g")
			must(t, os.MkdirAll(filepath.Join(dir, "out/parent/a/empty"), 0o755))
			must(t, os.Chtimes(filepath.Join(dir, "out/parent"), t1, t1))
			for _, d := range []path.Path{"out/parent", "out/parent/a", "out/parent/a/b", "out/parent/a/empty"} {
				mustReadDirErr(t, hfs, dir, d, nil)
			}
			must(t, os.RemoveAll(filepath.Join(dir, "out/parent/a")))
			pt := t1
			if name != "ForgetMissingsInDir" {
				pt = t1.Add(5 * time.Second)
			}
			must(t, os.Chtimes(filepath.Join(dir, "out/parent"), pt, pt))
			switch name {
			case "Forget":
				hfs.Forget(ctx, dir, []path.Path{"out/parent/a"})
			case "ReadDir_parent":
				mustReadDirErr(t, hfs, dir, "out/parent", nil)
			case "ReadDir_removed":
				mustReadDirErr(t, hfs, dir, "out/parent/a", fs.ErrNotExist)
			case "Stat_removed":
				mustStatErr(t, hfs, dir, "out/parent/a", fs.ErrNotExist)
			case "ForgetMissingsInDir":
				hfs.ForgetMissingsInDir(ctx, dir, "out/parent")
			}
			assertReadDirNames(t, hfs, dir, "out/parent", "keep")
			for _, d := range []path.Path{"out/parent/a", "out/parent/a/b", "out/parent/a/empty"} {
				assertStatIfExists(t, hfs, dir, d, fs.ErrNotExist)
				mustReadDirErr(t, hfs, dir, d, fs.ErrNotExist)
			}
			mustStatErr(t, hfs, dir, "out/parent/a/f.txt", fs.ErrNotExist)
			assertEntryNames(t, hfs, dir, "out/parent/", "out/parent/keep")
		})
	}

	t.Run("mixed_local_pending_and_locally_generated", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestDirHashFS(t)
		mustWriteFile(t, filepath.Join(dir, "out/parent/keep"), "k")
		mustWriteFile(t, filepath.Join(dir, "out/parent/a/stale.txt"), "s")
		mustReadDirErr(t, hfs, dir, "out/parent/a", nil)
		mustUpdateRemoteFile(t, hfs, dir, "out/parent/a/remote.o", "r", "cmd", t1, digest.Digest{})
		must(t, os.RemoveAll(filepath.Join(dir, "out/parent/a")))
		hfs.Forget(ctx, dir, []path.Path{"out/parent/a"})
		assertReadDirNames(t, hfs, dir, "out/parent", "a", "keep")
		assertReadDirNames(t, hfs, dir, "out/parent/a", "remote.o")
		hfs.ForgetOutputs(ctx, dir, []path.Path{"out/parent/a/remote.o"})
		assertReadDirNames(t, hfs, dir, "out/parent", "keep")

		// ForgetMissingsInDir must preserve locally generated files (IsLocal: true, zero Action).
		mustWriteFile(t, filepath.Join(dir, "out/gen/a/src.txt"), "s")
		mustWriteFile(t, filepath.Join(dir, "out/gen/a/gen_local.o"), "g")
		mustReadDirErr(t, hfs, dir, "out/gen/a", nil)
		must(t, hfs.Update(ctx, dir, []UpdateEntry{{
			Name:  "out/gen/a/gen_local.o",
			Entry: &merkletree.Entry{Name: "out/gen/a/gen_local.o", Data: blob.FromBytes(digest.SHA256, "out/gen/a/gen_local.o", []byte("g"))},
			Mode:  0o644, ModTime: t1, UpdatedTime: t1, CmdHash: []byte("local-cmd"), IsChanged: true, IsLocal: true,
		}}))
		must(t, os.RemoveAll(filepath.Join(dir, "out/gen/a")))
		hfs.ForgetMissingsInDir(ctx, dir, "out/gen")
		if _, _, _, ok := hfs.directory.lookup(ctx, makeFullpath(dir, "out/gen/a/src.txt")); ok {
			t.Errorf("non-generated src.txt survived ForgetMissingsInDir")
		}
		if fi, err := hfs.StatIfExists(ctx, dir, "out/gen/a/gen_local.o"); err != nil || string(fi.CmdHash()) != "local-cmd" {
			t.Errorf("locally generated gen_local.o = (%v, %v), want preserved with local-cmd", fi, err)
		}
	})
}

func TestRemovedDirWithPendingBWoBAndFlush(t *testing.T) {
	mtime := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	act := digest.Digest{Hash: "act", SizeBytes: 4}

	t.Run("pending_child_visible_and_flush_materializes", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestDirHashFS(t)
		sub := filepath.Join(dir, "out/parent/sub")
		must(t, os.MkdirAll(sub, 0o755))
		mustWriteFile(t, filepath.Join(dir, "out/parent/keep"), "k")
		mustUpdateDir(t, hfs, dir, "out/parent/sub", "cmd-dir", mtime, true, digest.Digest{})
		must(t, os.Remove(sub))
		hfs.Forget(ctx, dir, []path.Path{"out/parent/sub"})

		mustUpdateRemoteFile(t, hfs, dir, "out/parent/sub/remote.o", "hello", "cmd-child", mtime, digest.Digest{})
		assertReadDirNames(t, hfs, dir, "out/parent", "keep", "sub")
		must(t, hfs.Flush(ctx, dir, []path.Path{"out/parent/sub/"}))
		if got, err := os.ReadFile(filepath.Join(dir, "out/parent/sub/remote.o")); err != nil || string(got) != "hello" {
			t.Fatalf("ReadFile = %q, %v; want hello", got, err)
		}
		if fi, err := os.Lstat(sub); err != nil || !fi.ModTime().Equal(mtime) {
			t.Errorf("Lstat = (%v, %v), want mtime %v", fi, err, mtime)
		}
	})

	t.Run("pending_remote_dir_and_flushed_bwob_children", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestDirHashFS(t)
		sub := filepath.Join(dir, "out/parent/sub")
		must(t, os.MkdirAll(sub, 0o755))
		mustUpdateDir(t, hfs, dir, "out/parent/rdir", "cmd", mtime, false, act)
		assertReadDirNames(t, hfs, dir, "out/parent", "rdir", "sub")
		t2 := mtime.Add(2 * time.Second)
		mustUpdateDir(t, hfs, dir, "out/parent/sub", "cmd-dir", mtime, true, digest.Digest{})
		mustUpdateDir(t, hfs, dir, "out/parent/sub", "cmd-dir", t2, true, digest.Digest{})
		mustUpdateRemoteFile(t, hfs, dir, "out/parent/sub/bwob.o", "b", "cmd-child", t2, act)
		mustUpdateDir(t, hfs, dir, "out/parent/sub/bwob_dir", "cmd-bdir", t2, false, act)
		must(t, hfs.Flush(ctx, dir, []path.Path{"out/parent/sub/bwob.o", "out/parent/sub/bwob_dir"}))
		must(t, os.RemoveAll(sub))
		hfs.Forget(ctx, dir, []path.Path{"out/parent/sub"})
		must(t, hfs.Flush(ctx, dir, []path.Path{"out/parent/sub"}))
		if _, err := os.Lstat(sub); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Lstat(%q) after Flush = %v, want ErrNotExist (dir must not be recreated)", sub, err)
		}
		assertStatIfExists(t, hfs, dir, "out/parent/sub/bwob.o", fs.ErrNotExist)
		if fi, err := hfs.StatIfExists(ctx, dir, "out/parent/sub/bwob_dir"); err != nil || string(fi.CmdHash()) != "cmd-bdir" {
			t.Errorf("StatIfExists(bwob_dir) = (%v, %v), want preserved with cmd-bdir", fi, err)
		}
	})

	for _, tc := range []struct {
		name             string
		absentDir, child path.Path
	}{
		{"flush_direct_child", "out/parent/sub", "out/parent/sub/remote.o"},
		{"flush_nested_grandchild", "out/parent/a", "out/parent/a/b/remote.o"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir, hfs, _ := setupAbsentDir(t, tc.absentDir, false)
			mustUpdateRemoteFile(t, hfs, dir, tc.child, "r", "cmd", mtime, digest.Digest{})
			must(t, hfs.Flush(ctx, dir, []path.Path{tc.child}))
			must(t, os.Remove(filepath.Join(dir, string(tc.child))))
			hfs.ForgetOutputs(ctx, dir, []path.Path{tc.child})
			assertStatIfExists(t, hfs, dir, tc.absentDir, nil)
		})
	}

	t.Run("pending_dir_matching_mtime_and_parent_file_ENOTDIR", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs, sub := setupAbsentDir(t, "out/parent/sub", false)
		must(t, os.Mkdir(sub, 0o755))
		must(t, os.Chtimes(sub, mtime, mtime))
		mustUpdateDir(t, hfs, dir, "out/parent/sub", "cmd-dir", mtime, false, digest.Digest{})
		must(t, hfs.Flush(ctx, dir, []path.Path{"out/parent/sub"}))
		assertStatIfExists(t, hfs, dir, "out/parent/sub", nil)
		mustUpdateDir(t, hfs, dir, "out/parent/sub", "cmd-dir", mtime.Add(2*time.Second), true, digest.Digest{})
		must(t, os.RemoveAll(filepath.Join(dir, "out/parent")))
		mustWriteFile(t, filepath.Join(dir, "out/parent"), "file")
		hfs.Forget(ctx, dir, []path.Path{"out/parent/sub"})
		must(t, hfs.Flush(ctx, dir, []path.Path{"out/parent/sub"}))
		mustReadDirErr(t, hfs, dir, "out/parent/sub", fs.ErrNotExist)
	})
}

func TestRemovedAnchoredDir_ShouldKeepAndMkdirRecreate(t *testing.T) {
	t1 := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	t2 := t1.Add(2 * time.Second)
	const cmd = "cmd-dir"

	setupCmdAbsent := func(t *testing.T, initialCmd string, isLocal bool) (string, *HashFS, string) {
		t.Helper()
		ctx := t.Context()
		dir, hfs := newTestDirHashFS(t)
		sub := filepath.Join(dir, "out/parent/sub")
		if isLocal {
			must(t, os.MkdirAll(sub, 0o755))
		}
		mustUpdateDir(t, hfs, dir, "out/parent/sub", initialCmd, t1, isLocal, digest.Digest{})
		if !isLocal {
			must(t, hfs.Flush(ctx, dir, []path.Path{"out/parent/sub"}))
		}
		must(t, os.Remove(sub))
		hfs.Forget(ctx, dir, []path.Path{"out/parent/sub"})
		return dir, hfs, sub
	}
	reload := func(t *testing.T, hfs *HashFS) *HashFS {
		t.Helper()
		ctx := t.Context()
		r, err := NewFromState(ctx, hfs.State(ctx), Option{})
		must(t, err)
		t.Cleanup(func() { must(t, r.Close(context.WithoutCancel(ctx))) })
		must(t, r.WaitReady(ctx))
		return r
	}

	for _, tc := range []struct {
		name      string
		mkCmd     []byte
		preCreate bool
	}{
		{"mkdir_same_cmdhash_missing", []byte(cmd), false},
		{"mkdir_same_cmdhash_existing", []byte(cmd), true},
		{"mkdir_no_cmdhash_missing", nil, false},
		{"mkdir_no_cmdhash_existing", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir, hfs, sub := setupCmdAbsent(t, cmd, true)
			if tc.preCreate {
				must(t, os.Mkdir(sub, 0o755))
			}
			must(t, hfs.Mkdir(ctx, dir, "out/parent/sub", tc.mkCmd, nil))
			fi, err := hfs.StatIfExists(ctx, dir, "out/parent/sub")
			must(t, err)
			lfi, err := os.Lstat(sub)
			must(t, err)
			if !fi.ModTime().After(t1) || fi.ModTime().Before(lfi.ModTime()) || !fi.UpdatedTime().After(t1) || !fi.IsChanged() || string(fi.CmdHash()) != cmd {
				t.Errorf("unexpected metadata: mtime=%v disk=%v updated=%v changed=%v cmd=%q", fi.ModTime(), lfi.ModTime(), fi.UpdatedTime(), fi.IsChanged(), fi.CmdHash())
			}
			if tc.preCreate {
				if rfi, err := reload(t, hfs).StatIfExists(ctx, dir, "out/parent/sub"); err != nil || !rfi.ModTime().Equal(fi.ModTime()) || string(rfi.CmdHash()) != cmd {
					t.Errorf("reloaded = (%v, %v), want mtime=%v cmd=%q", rfi, err, fi.ModTime(), cmd)
				}
			}
		})
	}

	t.Run("updates_and_reload", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs, sub := setupCmdAbsent(t, cmd, true)
		must(t, os.Mkdir(sub, 0o755))
		must(t, os.Chtimes(sub, t2, t2))
		mustUpdateDir(t, hfs, dir, "out/parent/sub", cmd, t2, true, digest.Digest{})
		assertStatIfExists(t, hfs, dir, "out/parent/sub", nil)
		if rfi, err := reload(t, hfs).StatIfExists(ctx, dir, "out/parent/sub"); err != nil || !rfi.ModTime().Equal(t2) || string(rfi.CmdHash()) != cmd {
			t.Errorf("reloaded = (%v, %v), want mtime=%v cmd=%q", rfi, err, t2, cmd)
		}

		for _, initialLocal := range []bool{true, false} {
			dir2, hfs2, sub2 := setupCmdAbsent(t, cmd, initialLocal)
			mustUpdateDir(t, hfs2, dir2, "out/parent/sub", cmd, t2, false, digest.Digest{})
			must(t, hfs2.Flush(ctx, dir2, []path.Path{"out/parent/sub"}))
			_, err := os.Lstat(sub2)
			must(t, err)
			assertStatIfExists(t, hfs2, dir2, "out/parent/sub", nil)
		}

		dir3, hfs3, sub3 := setupCmdAbsent(t, "cmd-dir-1", true)
		child := path.Path("out/parent/sub/remote.o")
		mustUpdateRemoteFile(t, hfs3, dir3, child, "r", "cmd-child", t2, digest.Digest{})
		mustUpdateDir(t, hfs3, dir3, "out/parent/sub", "cmd-dir-2", t2, false, digest.Digest{})
		assertStatIfExists(t, hfs3, dir3, child, nil)
		must(t, os.Mkdir(sub3, 0o755))
		mustUpdateDir(t, hfs3, dir3, "out/parent/sub", "cmd-dir-2", t2, true, digest.Digest{})
		hfs3.ForgetOutputs(ctx, dir3, []path.Path{child})
		assertStatIfExists(t, hfs3, dir3, "out/parent/sub", nil)
	})
}

func TestRemovedAnchoredDir_AncestorsAndSymlinkCache(t *testing.T) {
	t1 := time.Now().Add(-30 * time.Second).Truncate(time.Second)

	for _, tc := range []struct {
		name                                  string
		preCreate, useReset, symlink, cacheLn bool
	}{
		{"Mkdir_nested", false, false, false, false},
		{"Mkdir_existing", true, false, false, false},
		{"ResetDirOutput", false, true, false, false},
		{"Mkdir_through_symlink", false, false, true, false},
		{"ResetDirOutput_cached_symlink", false, true, true, true},
		{"ResetDirOutput_uncached_symlink", false, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.symlink && runtime.GOOS == "windows" {
				t.Skip("no symlink test on windows")
			}
			ctx := t.Context()
			dir, hfs, subAbs := setupAbsentDir(t, "out/real/sub", true)
			targetDir := path.Path("out/real/sub/leaf")
			if tc.symlink {
				must(t, os.Symlink("real", filepath.Join(dir, "out/link")))
				if tc.cacheLn {
					mustStatOK(t, hfs, dir, "out/link")
				}
				targetDir = "out/link/sub/leaf"
			}
			assertEntryNames(t, hfs, dir, "out/real/", "out/real/keep")
			if tc.preCreate {
				must(t, os.MkdirAll(filepath.Join(subAbs, "leaf"), 0o755))
			}
			if tc.useReset {
				must(t, hfs.ResetDirOutput(ctx, dir, string(targetDir)))
			} else {
				must(t, hfs.Mkdir(ctx, dir, targetDir, nil, nil))
				must(t, os.Remove(filepath.Join(subAbs, "leaf")))
				hfs.ForgetOutputs(ctx, dir, []path.Path{"out/real/sub/leaf"})
			}
			assertStatIfExists(t, hfs, dir, "out/real/sub", nil)
			assertEntryNames(t, hfs, dir, "out/real/", "out/real/keep", "out/real/sub")
		})
	}

	t.Run("child_probe_and_nested_hit", func(t *testing.T) {
		for _, name := range []string{"Stat", "Stat_abs", "Entries", "nested_Stat", "nested_ReadDir"} {
			t.Run(name, func(t *testing.T) {
				ctx := t.Context()
				nested := name == "nested_Stat" || name == "nested_ReadDir"
				dir, hfs := newTestDirHashFS(t)
				bAbs := filepath.Join(dir, "out/a/b")
				must(t, hfs.Mkdir(ctx, dir, "out/a/b", []byte("cmd-b"), nil))
				if nested {
					must(t, hfs.Mkdir(ctx, dir, "out/a/b/c", []byte("cmd-b"), nil))
				}
				mustWriteFile(t, filepath.Join(dir, "out/a/keep.txt"), "k")
				must(t, os.RemoveAll(bAbs))
				mustStatErr(t, hfs, dir, "out/a/b", fs.ErrNotExist)
				assertEntryNames(t, hfs, dir, "out/a/", "out/a/keep.txt")
				child, want := path.Path("out/a/b/f.txt"), []path.Path{"out/a/b/f.txt", "out/a/keep.txt"}
				if nested {
					must(t, os.MkdirAll(filepath.Join(bAbs, "c"), 0o755))
					child, want = "out/a/b/c", []path.Path{"out/a/b", "out/a/b/c", "out/a/keep.txt"}
				} else {
					mustWriteFile(t, filepath.Join(bAbs, "f.txt"), "hello")
				}
				switch name {
				case "Stat":
					mustStatOK(t, hfs, dir, "out/a/b/f.txt")
				case "Stat_abs":
					mustStatOK(t, hfs, "", path.New(filepath.Join(dir, "out/a/b/f.txt")))
				case "Entries":
					assertEntryNames(t, hfs, dir, "out/a/b/f.txt", "out/a/b/f.txt")
				case "nested_Stat":
					mustStatOK(t, hfs, dir, "out/a/b/c")
				case "nested_ReadDir":
					mustReadDirErr(t, hfs, dir, "out/a/b/c", nil)
				}
				if !stateContainsPath(hfs, ctx, string(makeFullpath(dir, "out/a/b"))) {
					t.Errorf("State() dropped out/a/b")
				}
				assertEntryNames(t, hfs, dir, "out/a/", want...)
				must(t, os.Remove(filepath.Join(dir, string(child))))
				hfs.Forget(ctx, dir, []path.Path{child})
				assertStatIfExists(t, hfs, dir, "out/a/b", nil)
			})
		}
	})

	t.Run("symlink_cache_and_flush", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("no symlink test on windows")
		}
		for _, name := range []string{"Stat_sub", "ReadDir_sub", "ReadDir_parent"} {
			t.Run(name, func(t *testing.T) {
				dir, hfs := newTestDirHashFS(t)
				parentAbs, subAbs := filepath.Join(dir, "out/real/parent"), filepath.Join(dir, "out/real/parent/sub")
				must(t, os.MkdirAll(subAbs, 0o755))
				mustWriteFile(t, filepath.Join(parentAbs, "keep"), "k")
				must(t, os.Symlink("real", filepath.Join(dir, "out/link")))
				must(t, os.Chtimes(parentAbs, t1, t1))
				mustStatOK(t, hfs, dir, "out/link")
				mustReadDirErr(t, hfs, dir, "out/link/parent", nil)
				wantBoth := []path.Path{"out/link/parent/keep", "out/link/parent/sub"}
				assertEntryNames(t, hfs, dir, "out/link/parent/", wantBoth...)
				cacheKey := string(makeFullpath(dir, "out/link/parent"))
				must(t, os.Remove(subAbs))
				if name == "ReadDir_parent" {
					must(t, os.Chtimes(parentAbs, t1.Add(5*time.Second), t1.Add(5*time.Second)))
				}
				switch name {
				case "Stat_sub":
					mustStatErr(t, hfs, dir, "out/link/parent/sub", fs.ErrNotExist)
				case "ReadDir_sub":
					mustReadDirErr(t, hfs, dir, "out/link/parent/sub", fs.ErrNotExist)
				case "ReadDir_parent":
					mustReadDirErr(t, hfs, dir, "out/link/parent", nil)
				}
				if _, cached := hfs.dirInputCache.Load(cacheKey); cached {
					t.Errorf("dirInputCache[%q] still cached after remove", cacheKey)
				}
				assertEntryNames(t, hfs, dir, "out/link/parent/", "out/link/parent/keep")
				must(t, os.Mkdir(subAbs, 0o755))
				if name == "ReadDir_parent" {
					must(t, os.Chtimes(parentAbs, t1.Add(10*time.Second), t1.Add(10*time.Second)))
				}
				switch name {
				case "Stat_sub":
					mustStatOK(t, hfs, dir, "out/link/parent/sub")
				case "ReadDir_sub":
					mustReadDirErr(t, hfs, dir, "out/link/parent/sub", nil)
				case "ReadDir_parent":
					mustReadDirErr(t, hfs, dir, "out/link/parent", nil)
				}
				assertEntryNames(t, hfs, dir, "out/link/parent/", wantBoth...)
			})
		}

		for _, kind := range []string{"pending_file", "pending_dir", "local_ready_absent_dir"} {
			t.Run("flush_"+kind, func(t *testing.T) {
				ctx := t.Context()
				dir, hfs := newTestDirHashFS(t)
				aAbs := filepath.Join(dir, "out/a")
				must(t, hfs.Mkdir(ctx, dir, "out/a", []byte("cmd-a"), nil))
				if kind == "local_ready_absent_dir" {
					must(t, hfs.Mkdir(ctx, dir, "out/real/sub", []byte("cmd-sub"), nil))
				} else {
					must(t, os.MkdirAll(filepath.Join(dir, "out/real"), 0o755))
				}
				must(t, os.RemoveAll(aAbs))
				mustStatErr(t, hfs, dir, "out/a", fs.ErrNotExist)
				if kind == "local_ready_absent_dir" {
					must(t, os.RemoveAll(filepath.Join(dir, "out/real/sub")))
					mustStatErr(t, hfs, dir, "out/real/sub", fs.ErrNotExist)
					must(t, hfs.Update(ctx, dir, []UpdateEntry{{
						Name: "out/a/link", Entry: &merkletree.Entry{Name: "out/a/link", Target: "../real"},
						Mode: 0o777 | fs.ModeSymlink, ModTime: t1, CmdHash: []byte("cmd-link"), IsLocal: false,
					}}))
				}
				must(t, os.MkdirAll(aAbs, 0o755))
				must(t, os.Symlink("../real", filepath.Join(aAbs, "link")))
				flushTarget := path.Path("out/a/link/sub")
				switch kind {
				case "pending_file":
					flushTarget = "out/a/link/f.txt"
					mustUpdateRemoteFile(t, hfs, dir, flushTarget, "d", "cmd-f", t1, digest.Digest{})
				case "pending_dir":
					mustUpdateDir(t, hfs, dir, flushTarget, "cmd-sub", t1, false, digest.Digest{})
				case "local_ready_absent_dir":
					mustUpdateRemoteFile(t, hfs, dir, "out/real/sub/remote.o", "r", "cmd-r", t1, digest.Digest{})
				}
				must(t, hfs.Flush(ctx, dir, []path.Path{flushTarget}))
				if !stateContainsPath(hfs, ctx, string(makeFullpath(dir, "out/a"))) {
					t.Errorf("State() dropped pre-symlink ancestor out/a after %s Flush", kind)
				}
			})
		}

		t.Run("stat_child_and_clearAbsentAncestorsPair", func(t *testing.T) {
			ctx := t.Context()
			dir, hfs, subAbs := setupAbsentDir(t, "out/real/parent/sub", true)
			must(t, os.Symlink("real", filepath.Join(dir, "out/link")))
			mustStatOK(t, hfs, dir, "out/link")
			origKey, resolvedKey := string(makeFullpath(dir, "out/link/parent")), string(makeFullpath(dir, "out/real/parent"))
			assertEntryNames(t, hfs, dir, "out/link/parent/", "out/link/parent/keep")
			assertEntryNames(t, hfs, dir, "out/real/parent/", "out/real/parent/keep")
			// While sub is still missing on disk, clearAbsentAncestorsPair must not clear it.
			hfs.clearAbsentAncestorsPair(makeFullpath(dir, "out/link/parent/sub/f.txt"), makeFullpath(dir, "out/real/parent/sub/f.txt"))
			for _, k := range []string{origKey, resolvedKey} {
				if _, cached := hfs.dirInputCache.Load(k); !cached {
					t.Errorf("dirInputCache[%q] cleared while sub still missing on disk", k)
				}
			}
			// Once sub exists on disk again, clearAbsentAncestorsPair heals it and invalidates both aliases.
			must(t, os.MkdirAll(subAbs, 0o755))
			hfs.clearAbsentAncestorsPair(makeFullpath(dir, "out/link/parent/sub/f.txt"), makeFullpath(dir, "out/real/parent/sub/f.txt"))
			for _, k := range []string{origKey, resolvedKey} {
				if _, cached := hfs.dirInputCache.Load(k); cached {
					t.Errorf("dirInputCache[%q] still cached after clearAbsentAncestorsPair", k)
				}
			}
			must(t, os.RemoveAll(subAbs))
			mustStatErr(t, hfs, dir, "out/real/parent/sub", fs.ErrNotExist)
			assertEntryNames(t, hfs, dir, "out/link/parent/", "out/link/parent/keep")
			mustWriteFile(t, filepath.Join(subAbs, "f.txt"), "hello")
			mustStatOK(t, hfs, dir, "out/link/parent/sub/f.txt")
			assertEntryNames(t, hfs, dir, "out/link/parent/", "out/link/parent/keep", "out/link/parent/sub/f.txt")
			must(t, os.Remove(filepath.Join(subAbs, "f.txt")))
			hfs.Forget(ctx, dir, []path.Path{"out/real/parent/sub/f.txt"})
			assertStatIfExists(t, hfs, dir, "out/real/parent/sub", nil)
		})
	})
}

func TestRemovedAnchoredDir_LookupsStateAndCounter(t *testing.T) {
	now := time.Now().Add(-10 * time.Second).Truncate(time.Second)

	t.Run("entries_matchdir_readfile_copy_ownedby_clearstale", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestDirHashFS(t)
		sub := filepath.Join(dir, "out/parent/sub")
		must(t, os.MkdirAll(sub, 0o755))
		mustUpdateDir(t, hfs, dir, "out/parent/sub", "cmd-dir", now, true, digest.Digest{})
		mustReadDirErr(t, hfs, dir, "out/parent", nil)
		must(t, os.Remove(sub))
		hfs.Forget(ctx, dir, []path.Path{"out/parent/sub"})

		for _, q := range []path.Path{"out/parent/sub", "out/parent/sub/"} {
			assertEntryNames(t, hfs, dir, q)
		}
		parentCur, parentOK := hfs.LookupDirCursor(ctx, string(makeFullpath(dir, "out/parent")))
		if parentOK {
			if _, ok := parentCur.ChildDir("sub", path.HashName("sub")); ok {
				t.Errorf("ChildDir matched absent dir")
			}
		}
		if _, ok := hfs.LookupDirCursor(ctx, string(makeFullpath(dir, "out/parent/sub"))); ok {
			t.Errorf("LookupDirCursor matched absent dir")
		}
		if _, err := hfs.ReadFile(ctx, dir, "out/parent/sub"); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("ReadFile = %v, want ErrNotExist", err)
		}
		if err := hfs.Copy(ctx, dir, "out/parent/sub", "out/parent/copy", now, nil, nil); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Copy = %v, want ErrNotExist", err)
		}
		if hfs.ownedBy(ctx, makeFullpath(dir, "out/parent/sub"), []byte("cmd-dir")) {
			t.Errorf("ownedBy = true, want false")
		}
		must(t, hfs.Flush(ctx, dir, []path.Path{"out/parent/sub/"}))
		errEnt := newLocalEntry()
		errEnt.err = fs.ErrPermission
		_, _, err := hfs.directory.store(ctx, makeFullpath(dir, "out/parent/sub/denied"), errEnt)
		must(t, err)
		assertStatIfExists(t, hfs, dir, "out/parent/sub", fs.ErrNotExist)
		mustWriteFile(t, sub, "file")
		mustStatErr(t, hfs, dir, "out/parent/sub", fs.ErrNotExist)
		must(t, hfs.ClearStaleFileForDirOutput(ctx, dir, "out/parent/sub"))
		if _, err := os.Lstat(sub); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Lstat = %v, want ErrNotExist", err)
		}

		// ClearStaleFileForDirOutput on an absent dir with a pending child.
		dir2, hfs2, sub2 := setupAbsentDir(t, "out/parent/sub", false)
		mustUpdateRemoteFile(t, hfs2, dir2, "out/parent/sub/pending.o", "p", "cmd", now, digest.Digest{})
		mustWriteFile(t, sub2, "stale-file")
		must(t, hfs2.ClearStaleFileForDirOutput(ctx, dir2, "out/parent/sub"))
		if _, err := os.Lstat(sub2); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Lstat(sub2) = %v, want ErrNotExist", err)
		}
	})

	t.Run("resolveEscapingSymlink_and_Forget_uncached_symlink", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("no symlink test on windows")
		}
		ctx := t.Context()
		base, hfs := newTestDirHashFS(t)
		ws, extDir := filepath.Join(base, "ws"), filepath.Join(base, "ext/removed")
		must(t, os.MkdirAll(ws, 0o755))
		must(t, os.MkdirAll(extDir, 0o755))
		must(t, os.Symlink(extDir, filepath.Join(ws, "link")))
		mustStatOK(t, hfs, "", path.New(extDir))
		must(t, os.Remove(extDir))
		hfs.Forget(ctx, "", []path.Path{path.New(extDir)})
		assertEntryNames(t, hfs, ws, "link")

		mustWriteFile(t, filepath.Join(ws, "out/real/keep.txt"), "k")
		must(t, os.Symlink("real", filepath.Join(ws, "out/link")))
		mustStatOK(t, hfs, ws, "out/link")
		assertEntryNames(t, hfs, ws, "out/real/", "out/real/keep.txt")
		realKey := string(makeFullpath(ws, "out/real"))
		hfs.Forget(ctx, ws, []path.Path{"out/link/uncached.txt"})
		if _, cached := hfs.dirInputCache.Load(realKey); cached {
			t.Errorf("dirInputCache[%q] still cached after Forget", realKey)
		}
	})

	t.Run("state_virtual_dir_and_counter", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestDirHashFS(t)
		sub := filepath.Join(dir, "out/parent/sub")
		mustUpdateDir(t, hfs, dir, "out/parent/sub", "cmd-dir", now, false, digest.Digest{})
		must(t, hfs.Flush(ctx, dir, []path.Path{"out/parent/sub"}))
		must(t, os.Remove(sub))
		hfs.Forget(ctx, dir, []path.Path{"out/parent/sub"})
		if got := hfs.absent.dirs.Load(); got != 1 {
			t.Errorf("absent.dirs = %d, want 1", got)
		}
		reloaded, err := NewFromState(ctx, hfs.State(ctx), Option{})
		must(t, err)
		t.Cleanup(func() { must(t, reloaded.Close(context.WithoutCancel(ctx))) })
		must(t, reloaded.WaitReady(ctx))
		assertStatIfExists(t, reloaded, dir, "out/parent/sub", fs.ErrNotExist)

		child := path.Path("out/parent/sub/remote.o")
		mustUpdateRemoteFile(t, hfs, dir, child, "r", "cmd-child", now, digest.Digest{})
		if stateContainsPath(hfs, ctx, string(makeFullpath(dir, "out/parent/sub"))) || !stateContainsPath(hfs, ctx, string(makeFullpath(dir, child))) {
			t.Errorf("State() absent dir / pending child mismatch")
		}
		hfs.ForgetOutputs(ctx, dir, []path.Path{"out/parent/sub"})
		if got := hfs.absent.dirs.Load(); got != 0 {
			t.Errorf("absent.dirs = %d, want 0", got)
		}

		must(t, os.MkdirAll(filepath.Join(dir, "out/parent/a"), 0o755))
		mustReadDirErr(t, hfs, dir, "out/parent/a", nil)
		vchild := path.Path("out/parent/a/b/remote.o")
		mustUpdateRemoteFile(t, hfs, dir, vchild, "r", "cmd", now, digest.Digest{})
		if got := hfs.absent.dirs.Load(); got != 1 {
			t.Errorf("absent.dirs = %d, want 1", got)
		}
		hfs.ForgetOutputs(ctx, dir, []path.Path{vchild})
		assertReadDirNames(t, hfs, dir, "out/parent/a")
		assertStatIfExists(t, hfs, dir, "out/parent/a/b", fs.ErrNotExist)
		mustUpdateRemoteFile(t, hfs, dir, vchild, "r", "cmd", now, digest.Digest{})
		must(t, hfs.Flush(ctx, dir, []path.Path{"out/parent/a/b"}))
		if got := hfs.absent.dirs.Load(); got != 0 {
			t.Errorf("absent.dirs = %d, want 0", got)
		}
		hfs.ForgetOutputs(ctx, dir, []path.Path{vchild})
		assertStatIfExists(t, hfs, dir, "out/parent/a/b", nil)
	})
}

func TestForgetMissingsInDir_ENOTDIRAndSymlinkCache(t *testing.T) {
	t1 := time.Now().Add(-20 * time.Second).Truncate(time.Second)

	t.Run("ENOTDIR", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestDirHashFS(t)
		mustWriteFile(t, filepath.Join(dir, "out/parent/sub/f.txt"), "f")
		mustStatOK(t, hfs, dir, "out/parent/sub/f.txt")
		must(t, os.RemoveAll(filepath.Join(dir, "out/parent")))
		mustWriteFile(t, filepath.Join(dir, "out/parent"), "now-file")
		hfs.ForgetMissingsInDir(ctx, dir, "out/parent/sub/f.txt")
		if _, _, _, ok := hfs.directory.lookup(ctx, makeFullpath(dir, "out/parent/sub/f.txt")); ok {
			t.Errorf("lookup(f.txt) = true, want false after needCheck ENOTDIR")
		}
		if _, err := hfs.Stat(ctx, dir, "out/parent/sub/f.txt"); !isNotExistOrNotDir(err) {
			t.Errorf("Stat(f.txt) = %v, want ErrNotExist or ENOTDIR", err)
		}

		dir2, hfs2 := newTestDirHashFS(t)
		must(t, os.MkdirAll(filepath.Join(dir2, "out/parent"), 0o755))
		mustUpdateDir(t, hfs2, dir2, "out/parent/sub", "cmd-sub", t1, false, digest.Digest{})
		mustUpdateRemoteFile(t, hfs2, dir2, "out/parent/sub/stale.txt", "s", "", t1, digest.Digest{})
		must(t, os.RemoveAll(filepath.Join(dir2, "out/parent")))
		mustWriteFile(t, filepath.Join(dir2, "out/parent"), "now-file")
		opsBefore := hfs2.OS.Stats().Ops
		hfs2.ForgetMissingsInDir(ctx, dir2, "out/parent/sub")
		// 1 Lstat in statHit + 1 guarded Lstat in deleteNotGeneratedEntry (not 3 via needCheck).
		if gotOps := hfs2.OS.Stats().Ops - opsBefore; gotOps != 2 {
			t.Errorf("OS ops = %d, want 2", gotOps)
		}
		if _, _, _, ok := hfs2.directory.lookup(ctx, makeFullpath(dir2, "out/parent/sub/stale.txt")); ok {
			t.Errorf("lookup(stale.txt) = true, want false after Stat-error ENOTDIR")
		}
	})

	t.Run("symlink_cache", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("no symlink test on windows")
		}
		ctx := t.Context()
		dir, hfs := newTestDirHashFS(t)
		realSub := filepath.Join(dir, "out/real/sub")
		mustWriteFile(t, filepath.Join(realSub, "keep.txt"), "k")
		mustWriteFile(t, filepath.Join(realSub, "gone.txt"), "g")
		must(t, os.Symlink("real", filepath.Join(dir, "out/link")))
		must(t, os.Chtimes(realSub, t1, t1))
		mustStatOK(t, hfs, dir, "out/link")
		assertEntryNames(t, hfs, dir, "out/link/sub/", "out/link/sub/gone.txt", "out/link/sub/keep.txt")
		assertEntryNames(t, hfs, dir, "out/real/sub/", "out/real/sub/gone.txt", "out/real/sub/keep.txt")
		must(t, os.Remove(filepath.Join(realSub, "gone.txt")))
		must(t, os.Chtimes(realSub, t1, t1))
		hfs.ForgetMissingsInDir(ctx, dir, "out/link/sub")
		assertEntryNames(t, hfs, dir, "out/link/sub/", "out/link/sub/keep.txt")
		assertEntryNames(t, hfs, dir, "out/real/sub/", "out/real/sub/keep.txt")
		assertEntryNames(t, hfs, dir, "out/real/", "out/real/sub/keep.txt")
		must(t, os.RemoveAll(realSub))
		hfs.ForgetMissingsInDir(ctx, dir, "out/link/sub")
		assertEntryNames(t, hfs, dir, "out/real/", "out/real")
	})
}

func TestClearAbsentAncestors_DetachedAndPresentGen(t *testing.T) {
	t.Run("symlink_clamps_and_verifies_disk", func(t *testing.T) {
		dir, hfs := newTestDirHashFS(t)
		targetAbs := filepath.Join(dir, "b")
		targetPath := path.Path(filepath.ToSlash(targetAbs))
		linkPath := path.Path(filepath.ToSlash(filepath.Join(dir, "a/link")))

		targetDir := &directory{absent: &hfs.absent}
		de := &entry{mode: 0o755 | fs.ModeDir, directory: targetDir}
		de.initLocalReady(true)
		putCachedEntry(t, hfs.directory, targetPath, de)
		targetDir.markAbsentIfGen(targetDir.presentGen.Load())
		link := &entry{mode: 0o644 | fs.ModeSymlink, target: "../b"}
		link.initLocalReady(true)
		putCachedEntry(t, hfs.directory, linkPath, link)

		// While target does not exist on disk, clearAbsentAncestorsPair must not clear it.
		hfs.clearAbsentAncestorsPair(linkPath.Join("f.txt"), "")
		if !targetDir.isAbsentOnDisk() || hfs.absent.dirs.Load() != 1 {
			t.Fatalf("missing target cleared prematurely: absent=%t counter=%d", targetDir.isAbsentOnDisk(), hfs.absent.dirs.Load())
		}

		// Once target exists as a real directory on disk, clearAbsentAncestorsPair heals it.
		must(t, os.MkdirAll(targetAbs, 0o755))
		hfs.clearAbsentAncestorsPair(linkPath.Join("f.txt"), "")
		if targetDir.isAbsentOnDisk() || hfs.absent.dirs.Load() != 0 {
			t.Fatalf("clearAbsentAncestorsPair failed after recreate: absent=%t counter=%d", targetDir.isAbsentOnDisk(), hfs.absent.dirs.Load())
		}
	})

	t.Run("detached_and_rollback_mtime", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestDirHashFS(t)
		must(t, os.MkdirAll(filepath.Join(dir, "out/sub"), 0o755))
		mustStatOK(t, hfs, dir, "out/sub")
		subEnt, _, _, ok := hfs.directory.lookup(ctx, makeFullpath(dir, "out/sub"))
		if !ok || subEnt.getDir() == nil {
			t.Fatal("lookup(out/sub) failed")
		}
		sub := subEnt.directory
		wantMtime := time.Unix(1700000000, 0)
		sub.mtime = wantMtime
		staleGen := sub.presentGen.Load()
		sub.presentGen.Add(1)
		if changed, ok := sub.markAbsentIfGen(staleGen); changed || ok || !sub.mtime.Equal(wantMtime) {
			t.Fatalf("stale markAbsentIfGen = (%t, %t, mtime=%v), want (false, false, %v)", changed, ok, sub.mtime, wantMtime)
		}

		genBeforeDetach := sub.presentGen.Load()
		hfs.ForgetOutputs(ctx, dir, []path.Path{"out/sub"})
		if changed, ok := sub.markAbsentIfGen(genBeforeDetach); changed || ok {
			t.Errorf("markAbsentIfGen(pre-detach) = (%t, %t), want (false, false)", changed, ok)
		}
		if changed, ok := sub.markAbsentIfGen(sub.presentGen.Load()); changed || ok {
			t.Errorf("markAbsentIfGen(post-detach) = (%t, %t), want (false, false)", changed, ok)
		}
		if got := hfs.absent.dirs.Load(); got != 0 {
			t.Errorf("absent.dirs = %d after detached markAbsentIfGen, want 0", got)
		}
	})

	t.Run("clearAbsentAncestorsForStat_bumps_presentGen", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestDirHashFS(t)
		must(t, os.MkdirAll(filepath.Join(dir, "out/parent/child"), 0o755))
		mustStatOK(t, hfs, dir, "out/parent/child")
		parentEnt, _, _, ok := hfs.directory.lookup(ctx, makeFullpath(dir, "out/parent"))
		if !ok || parentEnt.getDir() == nil {
			t.Fatal("lookup(out/parent) failed")
		}
		parentDir := parentEnt.directory
		hfs.absent.checkers.Add(1)
		defer hfs.absent.checkers.Add(-1)
		genBefore := parentDir.presentGen.Load()

		mustStatOK(t, hfs, dir, "out/parent/child")
		if got := parentDir.presentGen.Load(); got <= genBefore {
			t.Errorf("presentGen = %d after child Stat, want > %d", got, genBefore)
		}
		if _, ok := parentDir.markAbsentIfGen(genBefore); ok {
			t.Error("markAbsentIfGen with stale gen succeeded after child Stat")
		}
	})
}

type flushDrainSource struct {
	entered, canceled, release chan struct{}
	exited                     atomic.Bool
}

func (s *flushDrainSource) Open(ctx context.Context) (io.ReadCloser, error) {
	close(s.entered)
	<-ctx.Done()
	close(s.canceled)
	<-s.release
	s.exited.Store(true)
	return nil, ctx.Err()
}

func (s *flushDrainSource) String() string { return "flushDrainSource" }

func TestRemovedAnchoredDir_FlushDrainsPendingOnMkdirError(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("chmod read-only directory requires non-root unix")
	}
	ctx := t.Context()
	dir, hfs := newTestDirHashFS(t)
	locked := filepath.Join(dir, "out/locked")
	must(t, os.MkdirAll(locked, 0o755))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	src := &flushDrainSource{entered: make(chan struct{}), canceled: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(src.release) })
	defer release()

	now := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	d := blob.FromBytes(digest.SHA256, "out/a.txt", []byte("data")).Digest()
	must(t, hfs.Update(ctx, dir, []UpdateEntry{{
		Name: "out/a.txt", Entry: &merkletree.Entry{Name: "out/a.txt", Data: blob.NewData(src, d)},
		Mode: 0o644, ModTime: now, UpdatedTime: now, CmdHash: []byte("cmd-a"), IsLocal: false,
	}}))
	mustUpdateRemoteFile(t, hfs, dir, "out/locked/sub/remote.txt", "r", "cmd-r", now, digest.Digest{})

	gate := &entry{lready: make(chan bool, 1), mode: 0o644}
	unblockGate := sync.OnceFunc(func() { close(gate.lready) })
	defer unblockGate()
	_, _, err := hfs.directory.store(ctx, makeFullpath(dir, "out/b.txt"), gate)
	must(t, err)
	must(t, os.Chmod(locked, 0o555))

	flushErr := make(chan error, 1)
	go func() { flushErr <- hfs.Flush(ctx, dir, []path.Path{"out/a.txt", "out/b.txt", "out/locked/sub"}) }()

	<-src.entered
	unblockGate()
	<-src.canceled
	select {
	case err := <-flushErr:
		t.Fatalf("Flush returned %v before draining in-flight member flush", err)
	default:
	}
	release()
	if err := <-flushErr; !errors.Is(err, fs.ErrPermission) || !src.exited.Load() {
		t.Fatalf("Flush = %v (exited=%t), want permission error after exit", err, src.exited.Load())
	}
}

func TestMarkDirAbsent_RaceWithMkdirAndUpdate(t *testing.T) {
	now := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	for _, name := range []string{"Stat", "ReadDir_dir", "ReadDir_parent", "Forget"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			dir, hfs := newTestDirHashFS(t)
			dAbs, fAbs := filepath.Join(dir, "out/d"), filepath.Join(dir, "out/d/out.o")
			ent := []UpdateEntry{{
				Name: "out/d/out.o", Entry: &merkletree.Entry{Name: "out/d/out.o", Data: blob.FromBytes(digest.SHA256, "out/d/out.o", []byte("ok"))},
				Mode: 0o644, ModTime: now, UpdatedTime: now, CmdHash: []byte("cmd-out"), IsChanged: true, IsLocal: true,
			}}
			for range 25 {
				must(t, os.MkdirAll(dAbs, 0o755))
				mustStatOK(t, hfs, dir, "out/d")
				mustReadDirErr(t, hfs, dir, "out", nil)
				must(t, os.RemoveAll(dAbs))
				start := make(chan struct{})
				var wg sync.WaitGroup
				var mkErr, upErr error
				wg.Go(func() {
					<-start
					switch name {
					case "Stat":
						_, _ = hfs.Stat(ctx, dir, "out/d")
					case "ReadDir_dir":
						_, _ = hfs.ReadDir(ctx, dir, "out/d")
					case "ReadDir_parent":
						_, _ = hfs.ReadDir(ctx, dir, "out")
					case "Forget":
						hfs.Forget(ctx, dir, []path.Path{"out/d"})
					}
				})
				wg.Go(func() {
					<-start
					if mkErr = hfs.Mkdir(ctx, dir, "out/d", nil, nil); mkErr == nil {
						if upErr = os.WriteFile(fAbs, []byte("ok"), 0o644); upErr == nil {
							upErr = hfs.Update(ctx, dir, ent)
						}
					}
				})
				close(start)
				wg.Wait()
				must(t, mkErr)
				must(t, upErr)
				assertStatIfExists(t, hfs, dir, "out/d", nil)
				if fi, err := hfs.StatIfExists(ctx, dir, "out/d/out.o"); err != nil || string(fi.CmdHash()) != "cmd-out" {
					t.Fatalf("StatIfExists(out/d/out.o) = (%v, %v), want cmd-out", fi, err)
				}
			}
		})
	}
}

func TestStoreIntoDetachedParent_NoAbsentLeak(t *testing.T) {
	ctx := t.Context()
	var absent absentTracker
	root := &directory{isRoot: true, absent: &absent}
	parent := &directory{absent: &absent}
	parentEnt := &entry{mode: 0o755 | fs.ModeDir, directory: parent}
	parentEnt.initLocalReady(true)
	root.loadOrStoreChild("detached", parentEnt)

	neg := &entry{err: fs.ErrNotExist, diskProbe: true}
	neg.initLocalReady(true)
	parent.loadOrStoreChild("neg", neg)
	root.deleteChild("detached")

	missing := filepath.ToSlash(filepath.Join(t.TempDir(), "missing"))
	pe := pathElements{origFname: path.New(missing + "/a.o"), prefix: missing}
	sub, target, miss := storeNextDir(ctx, parent, pe, "missing", false, false, storeOpts{})
	if sub == nil || target != "" || miss || sub.isAbsentOnDisk() || sub.presentGen.Load()&dirDetachedBit == 0 || absent.dirs.Load() != 0 {
		t.Fatalf("storeNextDir(detached) = (%v, %q, %t, absent=%t, detached=%t, dirs=%d), want detached non-absent dir with dirs=0",
			sub, target, miss, sub != nil && sub.isAbsentOnDisk(), sub != nil && sub.presentGen.Load()&dirDetachedBit != 0, absent.dirs.Load())
	}

	remote := &entry{mode: 0o644}
	remote.initLocalReady(false)
	if _, _, err := parent.store(ctx, path.New(missing+"/sub/remote.o"), remote); err != nil {
		t.Fatalf("parent.store(nested remote) = %v", err)
	}
	for _, name := range []path.Path{"fresh_dir", "neg"} {
		dirEnt := &entry{mode: 0o755 | fs.ModeDir, directory: &directory{absent: &absent}}
		dirEnt.initLocalReady(true)
		got, _, err := parent.store(ctx, name, dirEnt)
		if err != nil {
			t.Fatalf("parent.store(%q) = %v", name, err)
		}
		if d := got.getDir(); d == nil || d.presentGen.Load()&dirDetachedBit == 0 {
			t.Fatalf("stored %q dir = %v, want detached", name, d)
		} else if _, ok := d.markAbsentIfGen(d.presentGen.Load()); ok {
			t.Errorf("markAbsentIfGen(%q) = ok, want false on detached dir", name)
		}
	}
	if got := absent.dirs.Load(); got != 0 {
		t.Errorf("absent.dirs = %d, want 0", got)
	}
}

func TestUpdateDir_MtimeMuNoDeadlock(t *testing.T) {
	ctx := t.Context()
	dir, hfs := newTestDirHashFS(t)
	dAbs := filepath.Join(dir, "out/d")
	subAbs := filepath.Join(dAbs, "sub")
	must(t, os.MkdirAll(subAbs, 0o755))
	must(t, os.WriteFile(filepath.Join(subAbs, "a.txt"), []byte("a"), 0o644))
	mustReadDirErr(t, hfs, dir, "out/d", nil)
	mustReadDirErr(t, hfs, dir, "out/d/sub", nil)

	// Concurrently run ReadDir (holds updateMu) and Stat/Forget (takes mtimeMu in markAbsentIfGen).
	var wg sync.WaitGroup
	for range 20 {
		must(t, os.MkdirAll(subAbs, 0o755))
		must(t, os.WriteFile(filepath.Join(subAbs, "a.txt"), []byte("a"), 0o644))
		start := make(chan struct{})
		wg.Go(func() {
			<-start
			_, _ = hfs.ReadDir(ctx, dir, "out/d")
		})
		wg.Go(func() {
			<-start
			_ = os.RemoveAll(dAbs)
			_, _ = hfs.Stat(ctx, dir, "out/d")
			hfs.Forget(ctx, dir, []path.Path{"out/d"})
		})
		close(start)
		wg.Wait()
	}

	// Verify setMtimeIfEpoch rejects stale epoch after markAbsentIfGen zeroes mtime.
	must(t, os.MkdirAll(dAbs, 0o755))
	mustStatOK(t, hfs, dir, "out/d")
	ent, _, _, ok := hfs.directory.lookup(ctx, makeFullpath(dir, "out/d"))
	if !ok || ent.getDir() == nil {
		t.Fatal("lookup(out/d) failed")
	}
	sub := ent.directory
	_, epoch := sub.getMtimeAndEpoch()
	gen := sub.presentGen.Load()
	if changed, ok := sub.markAbsentIfGen(gen); !changed || !ok {
		t.Fatalf("markAbsentIfGen = (%t, %t); want (true, true)", changed, ok)
	}
	if sub.setMtimeIfEpoch(epoch, time.Now()) {
		t.Error("setMtimeIfEpoch succeeded on absent directory")
	}
	if gotMtime, _ := sub.getMtimeAndEpoch(); !gotMtime.IsZero() {
		t.Errorf("getMtimeAndEpoch() mtime = %v; want zero", gotMtime)
	}
	sub.recordPresent()
	if sub.setMtimeIfEpoch(epoch, time.Now()) {
		t.Error("setMtimeIfEpoch succeeded with stale epoch after recordPresent")
	}
}

func TestDirCursor_AbsentChildZeroAllocs(t *testing.T) {
	ctx := t.Context()
	dir, hfs := newTestDirHashFS(t)
	dAbs := filepath.Join(dir, "out/d")
	must(t, os.MkdirAll(filepath.Join(dAbs, "gone"), 0o755))
	must(t, os.WriteFile(filepath.Join(dAbs, "keep.txt"), []byte("k"), 0o644))
	past := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	must(t, os.Chtimes(dAbs, past, past))
	mustReadDirErr(t, hfs, dir, "out/d", nil)
	must(t, os.RemoveAll(filepath.Join(dAbs, "gone")))
	mustReadDirErr(t, hfs, dir, "out/d", nil)

	fi, err := hfs.Stat(ctx, dir, "out/d/keep.txt")
	must(t, err)
	hfs.digester.compute(ctx, string(makeFullpath(dir, "out/d/keep.txt")), fi.e)
	keepDigest := fi.e.digest()
	keepHash := path.HashName("keep.txt")
	goneHash := path.HashName("gone")
	fulldir := string(makeFullpath(dir, "out/d"))

	cur, ok := hfs.LookupDirCursor(ctx, fulldir)
	if !ok {
		t.Fatal("LookupDirCursor(out/d) = false; want true with absent sibling")
	}
	if !cur.MatchFile("keep.txt", keepHash, keepDigest, false) {
		t.Fatal("MatchFile(keep.txt) = false; want true with absent sibling")
	}
	if _, ok := cur.ChildDir("gone", goneHash); ok {
		t.Fatal("ChildDir(gone) = true; want false for absent dir child")
	}
	if allocs := testing.AllocsPerRun(20, func() {
		if _, ok := cur.ChildDir("gone", goneHash); ok {
			t.Error("ChildDir(gone) unexpectedly returned true")
		}
	}); allocs != 0 {
		t.Errorf("ChildDir with absent dir child allocs = %v; want 0", allocs)
	}
}

func TestEnsureDirForFlush_ReplacesStaleFile(t *testing.T) {
	ctx := t.Context()
	dir, hfs := newTestDirHashFS(t)
	dAbs := filepath.Join(dir, "out/d")
	must(t, os.MkdirAll(dAbs, 0o755))
	mustStatOK(t, hfs, dir, "out/d")
	must(t, os.RemoveAll(dAbs))
	if _, err := hfs.Stat(ctx, dir, "out/d"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Stat(out/d) = %v; want ErrNotExist", err)
	}
	now := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	mustUpdateRemoteFile(t, hfs, dir, "out/d/child.txt", "hello", "cmd-child", now, digest.Digest{})

	// Put a stale regular file at out/d; Flush must replace it via ensureDirForFlush.
	must(t, os.WriteFile(dAbs, []byte("stale"), 0o644))
	must(t, hfs.Flush(ctx, dir, []path.Path{"out/d", "out/d/child.txt"}))
	if got, err := os.ReadFile(filepath.Join(dAbs, "child.txt")); err != nil || string(got) != "hello" {
		t.Fatalf("ReadFile(out/d/child.txt) = (%q, %v); want (\"hello\", nil)", got, err)
	}
}

func TestStatNewEntry_AbsentAnchoredDirReturnsError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink on windows")
	}
	ctx := t.Context()
	dir, hfs := newTestDirHashFS(t)
	dAbs := filepath.Join(dir, "out/real/d")
	emptyAbs := filepath.Join(dir, "out/real/empty")
	must(t, os.MkdirAll(dAbs, 0o755))
	must(t, os.MkdirAll(emptyAbs, 0o755))
	mustStatOK(t, hfs, dir, "out/real/d")
	mustStatOK(t, hfs, dir, "out/real/empty")
	must(t, os.RemoveAll(dAbs))
	must(t, os.RemoveAll(emptyAbs))
	if _, err := hfs.Stat(ctx, dir, "out/real/d"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Stat(out/real/d) = %v; want ErrNotExist", err)
	}
	if _, err := hfs.Stat(ctx, dir, "out/real/empty"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Stat(out/real/empty) = %v; want ErrNotExist", err)
	}
	// Add a pending child so out/real/d is absent-on-disk but not isAbsentDir().
	now := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	mustUpdateRemoteFile(t, hfs, dir, "out/real/d/pending.txt", "p", "cmd-p", now, digest.Digest{})

	// Stat through an uncached symlink forces statNewEntry -> storeProbeEntry
	// to collide with the cached absent anchored directories.
	must(t, os.Symlink("real", filepath.Join(dir, "out/link1")))
	must(t, os.Symlink("real", filepath.Join(dir, "out/link2")))
	if _, err := hfs.Stat(ctx, dir, "out/link1/d"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat(out/link1/d) = %v; want ErrNotExist", err)
	}
	assertStatIfExists(t, hfs, dir, "out/link1/d", nil)
	assertStatIfExists(t, hfs, dir, "out/link2/empty", fs.ErrNotExist)
}

func TestStatHit_FileReplacedDirMarksAbsent(t *testing.T) {
	ctx := t.Context()
	dir, hfs := newTestDirHashFS(t)
	dAbs := filepath.Join(dir, "out/d")
	must(t, os.MkdirAll(dAbs, 0o755))
	must(t, os.WriteFile(filepath.Join(dAbs, "a.txt"), []byte("a"), 0o644))
	mustReadDirErr(t, hfs, dir, "out/d", nil)

	// Replace local dir with a regular file on disk.
	must(t, os.RemoveAll(dAbs))
	must(t, os.WriteFile(dAbs, []byte("file"), 0o644))
	if _, err := hfs.Stat(ctx, dir, "out/d"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Stat(out/d replaced by file) = %v; want ErrNotExist", err)
	}
	assertStatIfExists(t, hfs, dir, "out/d", fs.ErrNotExist)
	if _, err := hfs.StatIfExists(ctx, dir, "out/d/a.txt"); !isNotExistOrNotDir(err) {
		t.Errorf("StatIfExists(out/d/a.txt) = %v; want ErrNotExist or ENOTDIR", err)
	}
}

func TestForget_HealsRecreatedAbsentDir(t *testing.T) {
	ctx := t.Context()
	dir, hfs := newTestDirHashFS(t)
	dAbs := filepath.Join(dir, "out/d")
	must(t, os.MkdirAll(dAbs, 0o755))
	mustStatOK(t, hfs, dir, "out/d")
	must(t, os.RemoveAll(dAbs))
	if _, err := hfs.Stat(ctx, dir, "out/d"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Stat(out/d) = %v; want ErrNotExist", err)
	}
	assertStatIfExists(t, hfs, dir, "out/d", fs.ErrNotExist)

	// Recreate on disk and call Forget: it must heal the absent directory.
	must(t, os.MkdirAll(dAbs, 0o755))
	hfs.Forget(ctx, dir, []path.Path{"out/d"})
	assertStatIfExists(t, hfs, dir, "out/d", nil)
	if got := hfs.absent.dirs.Load(); got != 0 {
		t.Errorf("absent.dirs = %d after Forget heal; want 0", got)
	}
}

func TestCopy_ClearsOnlySourceAncestors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink on windows")
	}
	ctx := t.Context()
	dir, hfs := newTestDirHashFS(t)
	srcAbs := filepath.Join(dir, "src_dir/a.txt")
	must(t, os.MkdirAll(filepath.Dir(srcAbs), 0o755))
	must(t, os.WriteFile(srcAbs, []byte("abc"), 0o644))
	must(t, os.MkdirAll(filepath.Join(dir, "alias_dir"), 0o755))
	must(t, os.Symlink("../src_dir/a.txt", filepath.Join(dir, "alias_dir/link.txt")))

	mustStatOK(t, hfs, dir, "src_dir")
	mustStatOK(t, hfs, dir, "alias_dir")
	// Remove alias_dir on disk and mark it absent while caching the symlink entry under it.
	mustStatOK(t, hfs, dir, "alias_dir/link.txt")
	aliasEnt, _, _, ok := hfs.directory.lookup(ctx, makeFullpath(dir, "alias_dir"))
	if !ok || aliasEnt.getDir() == nil {
		t.Fatal("lookup(alias_dir) failed")
	}
	must(t, os.RemoveAll(filepath.Join(dir, "alias_dir")))
	aliasEnt.directory.markAbsentIfGen(aliasEnt.directory.presentGen.Load())

	now := time.Now().Truncate(time.Second)
	must(t, hfs.Copy(ctx, dir, "src_dir/a.txt", "dst.txt", now, []byte("cmd-cp"), nil))
	if !aliasEnt.directory.isAbsentOnDisk() {
		t.Error("alias_dir unexpectedly cleared by Copy of src_dir/a.txt")
	}
}

func TestResolveInputEntries_UnflushedSymlinkAndAbsentProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink on windows")
	}
	ctx := t.Context()
	dir, hfs := newTestDirHashFS(t)
	realDir := filepath.Join(dir, "real")
	must(t, os.MkdirAll(realDir, 0o755))
	must(t, os.WriteFile(filepath.Join(realDir, "file.txt"), []byte("payload"), 0o644))

	// Record an unflushed symlink in HashFS pointing to real (not created on disk).
	now := time.Now().Truncate(time.Second)
	must(t, hfs.Update(ctx, dir, []UpdateEntry{{
		Name:        "vlink",
		Entry:       &merkletree.Entry{Name: "vlink", Target: "real"},
		Mode:        0o644 | fs.ModeSymlink,
		ModTime:     now,
		UpdatedTime: now,
		CmdHash:     []byte("cmd-link"),
		IsLocal:     false,
	}}))

	entries, err := hfs.Entries(ctx, dir, []path.Path{"vlink/file.txt"})
	must(t, err)
	if len(entries) != 1 || entries[0].Name != "vlink/file.txt" || entries[0].Data.Digest().IsZero() {
		t.Fatalf("Entries(vlink/file.txt) = %+v; want 1 hashed entry", entries)
	}

	// Verify positive probe rejected against an absent parent returns ErrNotExist without storing.
	goneDir := filepath.Join(dir, "gone")
	must(t, os.MkdirAll(goneDir, 0o755))
	mustStatOK(t, hfs, dir, "gone")
	must(t, os.RemoveAll(goneDir))
	if _, err := hfs.Stat(ctx, dir, "gone"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Stat(gone) = %v; want ErrNotExist", err)
	}
	goneEnt, _, _, ok := hfs.directory.lookup(ctx, makeFullpath(dir, "gone"))
	if !ok || goneEnt.getDir() == nil {
		t.Fatal("lookup(gone) failed")
	}
	staleProbe := newLocalEntry()
	staleProbe.mode = 0o644
	staleProbe.initLocalReady(true)
	if _, _, err := goneEnt.directory.storeProbe(ctx, "stale.txt", staleProbe); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("storeProbe into absent dir = %v; want ErrNotExist", err)
	}
	if _, found := goneEnt.directory.child("stale.txt"); found {
		t.Error("stale.txt was unexpectedly stored in absent directory")
	}
}

func TestInvalidateDirInputCache_TrimsTrailingSlash(t *testing.T) {
	dir, hfs := newTestDirHashFS(t)
	subAbs := filepath.Join(dir, "out/d/sub")
	must(t, os.MkdirAll(subAbs, 0o755))
	must(t, os.WriteFile(filepath.Join(subAbs, "a.txt"), []byte("a"), 0o644))

	assertEntryNames(t, hfs, dir, "out/d/sub/", "out/d/sub/a.txt")
	subKey := string(makeFullpath(dir, "out/d/sub"))
	if _, ok := hfs.dirInputCache.Load(subKey); !ok {
		t.Fatalf("dirInputCache missing %q after Entries", subKey)
	}
	// Passing parent path with trailing slash must still invalidate out/d/sub.
	hfs.invalidateDirInputCache(string(makeFullpath(dir, "out/d")) + "/")
	if _, ok := hfs.dirInputCache.Load(subKey); ok {
		t.Errorf("dirInputCache still holds %q after trailing-slash invalidation", subKey)
	}
}

func TestDeleteNotGeneratedEntry_BWoBConcurrentMaterialization(t *testing.T) {
	ctx := t.Context()
	now := time.Now().Truncate(time.Second)
	act := digest.Digest{Hash: "bwob-dir-act", SizeBytes: 3}

	t.Run("materialized_on_disk", func(t *testing.T) {
		dir, hfs := newTestDirHashFS(t)
		bwobAbs := filepath.Join(dir, "out/bwob")
		must(t, os.MkdirAll(bwobAbs, 0o755))
		must(t, os.WriteFile(filepath.Join(bwobAbs, "keep.txt"), []byte("k"), 0o644))
		must(t, hfs.Update(ctx, dir, []UpdateEntry{{
			Name:        "out/bwob",
			Entry:       &merkletree.Entry{Name: "out/bwob"},
			Mode:        0o755 | fs.ModeDir,
			ModTime:     now,
			UpdatedTime: now,
			CmdHash:     []byte("cmd-bwob"),
			Action:      act,
			IsLocal:     false,
		}}))
		mustStatOK(t, hfs, dir, "out/bwob/keep.txt")

		bwobFull := makeFullpath(dir, "out/bwob")
		ent, _, parentDir, ok := hfs.directory.lookup(ctx, bwobFull)
		if !ok || ent.getDir() == nil {
			t.Fatal("lookup(out/bwob) failed")
		}
		hfs.directory.deleteNotGeneratedEntry(ctx, hfs, ent, parentDir, bwobFull)
		if _, err := hfs.StatIfExists(ctx, dir, "out/bwob/keep.txt"); err != nil {
			t.Errorf("StatIfExists(out/bwob/keep.txt) = %v; want nil when BWoB dir exists on disk", err)
		}
	})

	t.Run("concurrent_materialization", func(t *testing.T) {
		for range 40 {
			dir, hfs := newTestDirHashFS(t)
			must(t, hfs.Update(ctx, dir, []UpdateEntry{{
				Name:        "out/bwob",
				Entry:       &merkletree.Entry{Name: "out/bwob"},
				Mode:        0o755 | fs.ModeDir,
				ModTime:     now,
				UpdatedTime: now,
				CmdHash:     []byte("cmd-bwob"),
				Action:      act,
				IsLocal:     false,
			}}))
			bwobFull := makeFullpath(dir, "out/bwob")
			ent, _, parentDir, ok := hfs.directory.lookup(ctx, bwobFull)
			if !ok || ent.getDir() == nil {
				t.Fatal("lookup(out/bwob) failed")
			}
			stale := newLocalEntry()
			stale.mode = 0o644
			stale.initLocalReady(true)
			ent.directory.loadOrStoreChild("stale.txt", stale)

			childAbs := filepath.Join(dir, "out/bwob/child")
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Go(func() {
				<-start
				hfs.directory.deleteNotGeneratedEntry(ctx, hfs, ent, parentDir, bwobFull)
			})
			wg.Go(func() {
				<-start
				if err := os.MkdirAll(childAbs, 0o755); err != nil {
					t.Errorf("MkdirAll(child): %v", err)
					return
				}
				if err := os.WriteFile(filepath.Join(childAbs, "fresh.txt"), []byte("f"), 0o644); err != nil {
					t.Errorf("WriteFile(fresh.txt): %v", err)
					return
				}
				if _, err := hfs.Stat(ctx, dir, "out/bwob/child/fresh.txt"); err != nil {
					t.Errorf("Stat(fresh.txt): %v", err)
				}
			})
			close(start)
			wg.Wait()

			if _, err := hfs.StatIfExists(ctx, dir, "out/bwob/child/fresh.txt"); err != nil {
				t.Fatalf("StatIfExists(out/bwob/child/fresh.txt) = %v; want nil", err)
			}
			childEnt, _, _, ok := hfs.directory.lookup(ctx, makeFullpath(dir, "out/bwob/child"))
			if !ok || childEnt.isAbsentOnDisk() {
				t.Fatalf("child dir after concurrent materialization: ok=%t absent=%t; want present", ok, childEnt != nil && childEnt.isAbsentOnDisk())
			}
		}
	})
}

func TestUpdateDir_CommitsMtimeWhileCheckersActive(t *testing.T) {
	ctx := t.Context()
	dir, hfs := newTestDirHashFS(t)
	dAbs := filepath.Join(dir, "out/d")
	must(t, os.MkdirAll(dAbs, 0o755))
	must(t, os.WriteFile(filepath.Join(dAbs, "f.txt"), []byte("hello"), 0o644))
	wantMtime := time.Now().Add(-20 * time.Second).Truncate(time.Second)
	must(t, os.Chtimes(dAbs, wantMtime, wantMtime))

	mustStatOK(t, hfs, dir, "out/d")
	hfs.absent.checkers.Add(1)
	defer hfs.absent.checkers.Add(-1)

	mustReadDirErr(t, hfs, dir, "out/d", nil)
	ent, _, _, ok := hfs.directory.lookup(ctx, makeFullpath(dir, "out/d"))
	if !ok || ent.getDir() == nil {
		t.Fatal("lookup(out/d) failed")
	}
	gotMtime, _ := ent.directory.getMtimeAndEpoch()
	if !gotMtime.Equal(wantMtime) {
		t.Errorf("directory mtime = %v; want %v while absent.checkers > 0", gotMtime, wantMtime)
	}
}

func TestPruneAbsentChildren_CompletesAndRespectsGen(t *testing.T) {
	ctx := t.Context()
	dir, hfs := newTestDirHashFS(t)
	subAbs := filepath.Join(dir, "out/d/sub")
	must(t, os.MkdirAll(subAbs, 0o755))
	must(t, os.WriteFile(filepath.Join(subAbs, "f.txt"), []byte("f"), 0o644))
	mustStatOK(t, hfs, dir, "out/d/sub/f.txt")
	must(t, os.RemoveAll(filepath.Join(dir, "out/d")))

	ent, _, _, ok := hfs.directory.lookup(ctx, makeFullpath(dir, "out/d"))
	if !ok || ent.getDir() == nil {
		t.Fatal("lookup(out/d) failed")
	}
	sub := ent.directory
	gen := sub.presentGen.Load()
	if changed, ok := sub.markAbsentIfGen(gen); !changed || !ok {
		t.Fatalf("markAbsentIfGen = (%t, %t); want (true, true)", changed, ok)
	}
	absentGen := (gen & dirGenMask) | dirAbsentBit
	if !hfs.pruneAbsentChildren(sub, absentGen, sub, absentGen, true, false) {
		t.Fatal("pruneAbsentChildren = false; want true")
	}
	if !ent.isAbsentDir() {
		t.Errorf("out/d isAbsentDir = false; want true after full prune")
	}
	if _, err := hfs.StatIfExists(ctx, dir, "out/d/sub/f.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("StatIfExists(out/d/sub/f.txt) = %v; want ErrNotExist", err)
	}
}

func TestDirCursor_BWoBDirZeroAllocs(t *testing.T) {
	ctx := t.Context()
	dir, hfs := newTestDirHashFS(t)
	must(t, os.MkdirAll(filepath.Join(dir, "out/d"), 0o755))
	now := time.Now().Truncate(time.Second)
	act := digest.Digest{Hash: "bwob-match-act", SizeBytes: 3}
	must(t, hfs.Update(ctx, dir, []UpdateEntry{{
		Name:        "out/d/bwob",
		Entry:       &merkletree.Entry{Name: "out/d/bwob"},
		Mode:        0o755 | fs.ModeDir,
		ModTime:     now,
		UpdatedTime: now,
		CmdHash:     []byte("cmd-bwob"),
		Action:      act,
		IsLocal:     false,
	}}))

	fulldir := string(makeFullpath(dir, "out/d"))
	cur, ok := hfs.LookupDirCursor(ctx, fulldir)
	if !ok {
		t.Fatal("LookupDirCursor(out/d) = false; want true")
	}
	bwobHash := path.HashName("bwob")
	if childCur, ok := cur.ChildDir("bwob", bwobHash); !ok || !childCur.Valid() {
		t.Fatal("ChildDir(bwob) = false; want valid DirCursor")
	}
	if allocs := testing.AllocsPerRun(20, func() {
		if _, ok := hfs.LookupDirCursor(ctx, fulldir); !ok {
			t.Error("LookupDirCursor(out/d) returned false")
		}
		if _, ok := cur.ChildDir("bwob", bwobHash); !ok {
			t.Error("ChildDir(bwob) returned false")
		}
	}); allocs != 0 {
		t.Errorf("LookupDirCursor/ChildDir on BWoB dir allocs = %v; want 0", allocs)
	}
}

func TestStatNewEntry_UncachedSymlinkToAbsentDirReplacedByFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlink on windows")
	}
	ctx := t.Context()
	dir, hfs := newTestDirHashFS(t)
	subAbs := filepath.Join(dir, "out/real/sub")
	must(t, os.MkdirAll(subAbs, 0o755))
	mustStatOK(t, hfs, dir, "out/real/sub")
	now := time.Now().Truncate(time.Second)
	mustUpdateRemoteFile(t, hfs, dir, "out/real/sub/pending.o", "p", "cmd-p", now, digest.Digest{Hash: "act-p", SizeBytes: 1})

	must(t, os.RemoveAll(subAbs))
	if _, err := hfs.Stat(ctx, dir, "out/real/sub"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Stat(out/real/sub) after remove = %v; want ErrNotExist", err)
	}
	must(t, os.WriteFile(subAbs, []byte("file-now"), 0o644))
	must(t, os.Symlink("real", filepath.Join(dir, "out/link")))

	if _, err := hfs.Stat(ctx, dir, "out/link/sub"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("first Stat(out/link/sub) = %v; want ErrNotExist", err)
	}
	if _, err := hfs.Stat(ctx, dir, "out/link/sub"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("second Stat(out/link/sub) = %v; want ErrNotExist", err)
	}
}

func TestAbsentDir_PrunedCleanFastPath(t *testing.T) {
	ctx := t.Context()
	dir, hfs := newTestDirHashFS(t)
	now := time.Now().Truncate(time.Second)
	act := digest.Digest{Hash: "act-clean", SizeBytes: 1}

	mustUpdateRemoteFile(t, hfs, dir, "out/v/sub/p1.o", "p1", "cmd1", now, act)
	mustUpdateRemoteFile(t, hfs, dir, "out/v/sub/p2.o", "p2", "cmd2", now, act)

	vEnt, _, _, ok := hfs.directory.lookup(ctx, makeFullpath(dir, "out/v"))
	if !ok || vEnt.directory == nil {
		t.Fatal("lookup(out/v) failed")
	}
	if !vEnt.directory.isAbsentClean() {
		t.Fatal("virtual remote dir out/v isAbsentClean() = false; want true")
	}
	if vEnt.directory.hasPrunableLocalEntries(false) {
		t.Fatal("out/v hasPrunableLocalEntries(false) = true; want false")
	}

	// Storing a local-ready child beneath out/v/sub dirties both absent ancestors.
	stale := newLocalEntry()
	stale.mode = 0o644
	if _, _, err := hfs.directory.store(ctx, makeFullpath(dir, "out/v/sub/stale.txt"), stale); err != nil {
		t.Fatalf("store stale child: %v", err)
	}
	if vEnt.directory.isAbsentClean() {
		t.Fatal("out/v remained isAbsentClean() after storing local-ready descendant")
	}
	if !vEnt.directory.hasPrunableLocalEntries(false) {
		t.Fatal("out/v hasPrunableLocalEntries(false) = false; want true")
	}
	if !hfs.markDirAbsentIfStillMissing(ctx, makeFullpath(dir, "out/v"), vEnt.directory) {
		t.Fatal("markDirAbsentIfStillMissing(out/v) = false; want true")
	}
	if !vEnt.directory.isAbsentClean() {
		t.Fatal("out/v isAbsentClean() = false after prune; want true")
	}
	if _, _, _, ok := hfs.directory.lookup(ctx, makeFullpath(dir, "out/v/sub/stale.txt")); ok {
		t.Fatal("stale.txt still present after markDirAbsentIfStillMissing")
	}
	if _, err := hfs.StatIfExists(ctx, dir, "out/v/sub/p1.o"); err != nil {
		t.Fatalf("pending remote p1.o lost after prune: %v", err)
	}
}

func TestAbsentDir_PrunedCleanInvalidation(t *testing.T) {
	assertHidden := func(t *testing.T, hfs *HashFS, dir string, parentRel, childName string) {
		t.Helper()
		ctx := t.Context()
		childRel := path.Path(parentRel + "/" + childName)
		_, _ = hfs.Stat(ctx, dir, childRel)
		if _, err := hfs.StatIfExists(ctx, dir, childRel); err == nil {
			t.Errorf("StatIfExists(%s) = nil after Stat reported missing; want %v", childRel, fs.ErrNotExist)
		}
		dents, err := hfs.ReadDir(ctx, dir, path.Path(parentRel))
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", parentRel, err)
		}
		for _, de := range dents {
			if de.Name() == childName {
				t.Errorf("ReadDir(%s) still lists removed dir %q", parentRel, childName)
			}
		}
	}

	t.Run("intermediate_dir", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestDirHashFS(t)
		mt := time.Now().Add(-10 * time.Second).Truncate(time.Second)
		act := digest.Digest{Hash: "act", SizeBytes: 4}
		must(t, os.MkdirAll(filepath.Join(dir, "out"), 0o755))
		mustReadDirErr(t, hfs, dir, "out", nil)

		mustUpdateRemoteFile(t, hfs, dir, "out/w/v/a.o", "a", "cmd-a", mt, act)
		must(t, os.MkdirAll(filepath.Join(dir, "out/w/v/sub"), 0o755))
		mustUpdateRemoteFile(t, hfs, dir, "out/w/v/sub/b.o", "b", "cmd-b", mt, act)

		must(t, os.RemoveAll(filepath.Join(dir, "out/w")))
		hfs.ForgetOutputs(ctx, dir, []path.Path{"out/w/v/a.o", "out/w/v/sub/b.o"})
		assertHidden(t, hfs, dir, "out", "w")
	})

	t.Run("intermediate_symlink", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("no symlink test on windows")
		}
		ctx := t.Context()
		dir, hfs := newTestDirHashFS(t)
		mt := time.Now().Add(-10 * time.Second).Truncate(time.Second)
		act := digest.Digest{Hash: "act", SizeBytes: 4}
		must(t, os.MkdirAll(filepath.Join(dir, "out"), 0o755))
		mustReadDirErr(t, hfs, dir, "out", nil)

		mustUpdateRemoteFile(t, hfs, dir, "out/w/v/a.o", "a", "cmd-a", mt, act)
		must(t, os.MkdirAll(filepath.Join(dir, "out/w/v"), 0o755))
		must(t, os.MkdirAll(filepath.Join(dir, "out/target"), 0o755))
		must(t, os.Symlink("../../target", filepath.Join(dir, "out/w/v/link")))
		mustUpdateRemoteFile(t, hfs, dir, "out/w/v/link/b.o", "b", "cmd-b", mt, act)

		must(t, os.RemoveAll(filepath.Join(dir, "out/w")))
		hfs.ForgetOutputs(ctx, dir, []path.Path{"out/w/v/a.o", "out/target/b.o"})
		assertHidden(t, hfs, dir, "out", "w")
	})

	t.Run("resolve_update_swap_child", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestDirHashFS(t)
		mt := time.Now().Add(-10 * time.Second).Truncate(time.Second)
		act := digest.Digest{Hash: "act", SizeBytes: 4}
		must(t, os.MkdirAll(filepath.Join(dir, "out"), 0o755))
		mustReadDirErr(t, hfs, dir, "out", nil)

		if err := hfs.Update(ctx, dir, []UpdateEntry{{
			Name:    "out/w/v/sub",
			Entry:   &merkletree.Entry{Name: "out/w/v/sub"},
			ModTime: mt,
			Mode:    fs.ModeDir | 0o755,
			CmdHash: []byte("cmd-dir"),
			Action:  act,
			IsLocal: false,
		}}); err != nil {
			t.Fatalf("Update remote dir: %v", err)
		}
		if err := hfs.Update(ctx, dir, []UpdateEntry{{
			Name:    "out/w/v/sub",
			ModTime: mt,
			Mode:    fs.ModeDir | 0o755,
			IsLocal: true,
		}}); err != nil {
			t.Fatalf("Update local dir: %v", err)
		}
		assertHidden(t, hfs, dir, "out", "w")
	})

	t.Run("forget_missings_then_stat", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestDirHashFS(t)
		mt := time.Now().Add(-10 * time.Second).Truncate(time.Second)
		act := digest.Digest{Hash: "act", SizeBytes: 4}
		must(t, os.MkdirAll(filepath.Join(dir, "out/d"), 0o755))
		must(t, os.WriteFile(filepath.Join(dir, "out/d/g.o"), []byte("gen"), 0o644))
		ents := hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, []path.Path{"out/d/g.o"})
		for i := range ents {
			ents[i].CmdHash = []byte("cmd-g")
			ents[i].Action = act
			ents[i].ModTime = mt
		}
		if err := hfs.Update(ctx, dir, ents); err != nil {
			t.Fatalf("Update local gen: %v", err)
		}
		mustReadDirErr(t, hfs, dir, "out", nil)

		must(t, os.RemoveAll(filepath.Join(dir, "out/d")))
		hfs.ForgetMissingsInDir(ctx, dir, "out")
		assertHidden(t, hfs, dir, "out", "d")
	})
}
