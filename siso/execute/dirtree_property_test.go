// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package execute

import (
	"context"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	stdpath "path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

func dtListLinks(dir string) string {
	var lines []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		target, err := os.Readlink(p)
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		lines = append(lines, fmt.Sprintf("  %s -> %s", filepath.ToSlash(rel), target))
		return nil
	})
	return strings.Join(lines, "\n")
}

// TestDirTreeDigestProperty checks, over random file trees, overlapping and
// nested DirNodes, symlinks (at/above WorkDir/cdir, chained, symlink-under-
// symlink, above tree dirs), explicit dirs, RSPFile, WorkDir, CanonicalizeDir,
// and own inputs inside phony directories, that DigestWithDirTrees (action and
// key modes) match flat Cmd.Digest whenever they do not fall back, and never
// succeed when flat errors.
func TestDirTreeDigestProperty(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses symlinks")
	}
	ctx := t.Context()
	seeds := int64(300)
	if v := os.Getenv("DIRTREE_PROPERTY_SEEDS"); v != "" {
		if _, err := fmt.Sscan(v, &seeds); err != nil {
			t.Fatal(err)
		}
	}
	var nextSeed atomic.Int64
	var hits, fallbacks, compared, flatErrs atomic.Int64
	var mu sync.Mutex
	var firstErr error
	var stop atomic.Bool

	workers := min(16, int(seeds))
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for !stop.Load() {
				seed := nextSeed.Add(1)
				if seed > seeds {
					return
				}
				h, f, n, fe, err := dirTreePropertySeed(ctx, seed)
				hits.Add(h)
				fallbacks.Add(f)
				compared.Add(n)
				flatErrs.Add(fe)
				if err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					stop.Store(true)
					return
				}
			}
		})
	}
	wg.Wait()
	if firstErr != nil {
		t.Fatal(firstErr)
	}
	h, f, n := hits.Load(), fallbacks.Load(), compared.Load()
	t.Logf("%d digests compared across %d seeds: dirtree used %d, fell back %d, flat errors %d", n, seeds, h, f, flatErrs.Load())
	if n == 0 || h < n/3 {
		t.Errorf("dirtree used %d of %d (<33%%); expected substantial hit rate", h, n)
	}
}

func dirTreePropertySeed(ctx context.Context, seed int64) (hits, fallbacks, compared, flatErrs int64, retErr error) {
	rnd := rand.New(rand.NewSource(seed))
	dir, err := os.MkdirTemp("", fmt.Sprintf("dirtree-prop-%d-*", seed))
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("seed %d mkdirtemp: %w", seed, err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	mkparent := func(f string) error {
		return os.MkdirAll(filepath.Dir(filepath.Join(dir, f)), 0755)
	}
	write := func(f string, exec bool) error {
		if err := mkparent(f); err != nil {
			return fmt.Errorf("seed %d mkdir %s: %w", seed, f, err)
		}
		mode := os.FileMode(0644)
		if exec {
			mode = 0755
		}
		if err := os.WriteFile(filepath.Join(dir, f), []byte(fmt.Sprintf("%s %d", f, rnd.Intn(3))), mode); err != nil {
			return fmt.Errorf("seed %d write %s: %w", seed, f, err)
		}
		return nil
	}
	symlink := func(target, f string) (bool, error) {
		if err := mkparent(f); err != nil {
			return false, fmt.Errorf("seed %d mkdir %s: %w", seed, f, err)
		}
		if _, err := os.Lstat(filepath.Join(dir, f)); err == nil {
			return false, nil
		}
		if err := os.Symlink(target, filepath.Join(dir, f)); err != nil {
			return false, fmt.Errorf("seed %d symlink %s -> %s: %w", seed, f, target, err)
		}
		return true, nil
	}

	var linkPaths []string
	// Occasionally place a symlink above tree directories (pre -> prereal) or
	// at/above WorkDir or cdir (out/x -> realx, src/wd -> realwd).
	if rnd.Intn(8) == 0 {
		if err := os.MkdirAll(filepath.Join(dir, "prereal/tc"), 0755); err != nil {
			return 0, 0, 0, 0, err
		}
		if ok, err := symlink("prereal", "pre"); err != nil {
			return 0, 0, 0, 0, err
		} else if ok {
			linkPaths = append(linkPaths, "pre")
		}
	}
	if rnd.Intn(8) == 0 {
		if err := os.MkdirAll(filepath.Join(dir, "realx"), 0755); err != nil {
			return 0, 0, 0, 0, err
		}
		if ok, err := symlink("../realx", "out/x"); err != nil {
			return 0, 0, 0, 0, err
		} else if ok {
			linkPaths = append(linkPaths, "out/x")
		}
	}
	if rnd.Intn(8) == 0 {
		if err := os.MkdirAll(filepath.Join(dir, "realwd"), 0755); err != nil {
			return 0, 0, 0, 0, err
		}
		if ok, err := symlink("../realwd", "src/wd"); err != nil {
			return 0, 0, 0, 0, err
		} else if ok {
			linkPaths = append(linkPaths, "src/wd")
		}
	}

	dirs := []string{
		"pre/tc", "pre/tc/d0", "pre/tc/d1", "pre/tc/d0/e0",
		"pre/hdr", "pre/hdr/sub", "frameworks/inc", "frameworks/real",
		"out/Default", "out/Default/gen", "out/x", "abuild/Default", "zbuild/Default",
	}
	var allFiles []string
	if err := write("pre/tc/anchor.h", false); err != nil {
		return 0, 0, 0, 0, err
	}
	allFiles = append(allFiles, "pre/tc/anchor.h")
	nfiles := 10 + rnd.Intn(20)
	for i := range nfiles {
		d := dirs[rnd.Intn(len(dirs))]
		f := fmt.Sprintf("%s/f%d", d, i)
		if err := write(f, rnd.Intn(4) == 0); err != nil {
			return 0, 0, 0, 0, err
		}
		allFiles = append(allFiles, f)
	}
	for _, f := range []string{"src/a.cc", "src/b.h", "out/Default/cmd.rsp"} {
		if err := write(f, false); err != nil {
			return 0, 0, 0, 0, err
		}
	}
	if _, err := symlink("a.cc", "src/link.cc"); err != nil {
		return 0, 0, 0, 0, err
	}
	allFiles = append(allFiles, "src/a.cc", "src/b.h")

	var throughPaths []string
	linkSpecs := [][2]string{
		{"pre/tc/l_file", "anchor.h"},
		{"pre/tc/d0/l_sib", "../d1"},
		{"frameworks/inc/gui", "../real"},
		{"frameworks/inc/chain", "gui"}, // chained symlink to gui -> ../real
		{"pre/hdr/l_cross", "../tc/d0"},
		{"pre/hdr/l_dangle", "does_not_exist"},
		{"out/x/l_in_cdir", "../../src/b.h"},
	}
	for _, spec := range linkSpecs {
		if rnd.Intn(2) == 0 {
			continue
		}
		ok, err := symlink(spec[1], spec[0])
		if err != nil {
			return 0, 0, 0, 0, err
		}
		if ok {
			linkPaths = append(linkPaths, spec[0])
		}
	}
	// Populate through-symlink paths covering both regular files and symlinks
	// (exercising symlink-under-symlink as well as files through dir symlinks).
	allTargets := slices.Concat(allFiles, linkPaths)
	for _, lp := range linkPaths {
		target, err := os.Readlink(filepath.Join(dir, lp))
		if err != nil {
			continue
		}
		resolved := stdpath.Clean(stdpath.Join(stdpath.Dir(lp), target))
		for _, f := range allTargets {
			if strings.HasPrefix(f, resolved+"/") {
				throughPaths = append(throughPaths, lp+strings.TrimPrefix(f, resolved))
			}
		}
	}

	explicitDirs := []string{"pre/tc/d0", "frameworks/real", "out/x", "src"}
	candidatePool := slices.Concat(allFiles, linkPaths, throughPaths)
	candidatePool = append(candidatePool, "pre/tc/missing.h", "pre/hdr/missing2.h")

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("seed %d hashfs.New: %w", seed, err)
	}
	defer func() { _ = hfs.Close(context.WithoutCancel(ctx)) }()

	nTrees := 1 + rnd.Intn(4)
	treePaths := make([][]path.Path, nTrees)
	for _, p := range candidatePool {
		if strings.HasPrefix(p, "out/") || strings.HasPrefix(p, "abuild/") || strings.HasPrefix(p, "zbuild/") {
			continue
		}
		if rnd.Intn(3) != 0 {
			idx := rnd.Intn(nTrees)
			treePaths[idx] = append(treePaths[idx], path.Path(p))
			if rnd.Intn(3) == 0 {
				idx2 := rnd.Intn(nTrees)
				treePaths[idx2] = append(treePaths[idx2], path.Path(p))
			}
		}
	}

	trees := make([]DirTreeInput, 0, nTrees)
	var allTreePaths []path.Path
	for i, ps := range treePaths {
		if len(ps) == 0 {
			continue
		}
		ents, err := hfs.Entries(ctx, dir, ps)
		if err != nil {
			return 0, 0, 0, 0, fmt.Errorf("seed %d Entries: %w", seed, err)
		}
		node, err := merkletree.BuildDirNode(ents)
		if err != nil {
			return 0, 0, 0, 0, fmt.Errorf("seed %d BuildDirNode: %w", seed, err)
		}
		trees = append(trees, DirTreeInput{Key: i, Name: fmt.Sprintf("p%d", i), Node: node})
		allTreePaths = append(allTreePaths, ps...)
	}
	if len(trees) == 0 {
		return 0, 0, 0, 0, nil
	}

	if len(trees) >= 2 && rnd.Intn(2) == 0 {
		mergedNode, err := merkletree.MergeDirNodes(trees[0].Node, trees[1].Node)
		if err == nil {
			wrapper := DirTreeInput{Key: "wrap", Name: "wrap", Node: mergedNode}
			trees = append([]DirTreeInput{wrapper}, trees[2:]...)
		}
	}

	dtc := NewDirTreeState("out", false)
	workDirs := []path.Path{".", "", "out/Default", "abuild/Default", "zbuild/Default", "src/wd", "pre/tc"}
	modes := []DirTreeMode{DirTreeAction, DirTreeKey}
	for step := range 4 {
		var own []path.Path
		for _, p := range candidatePool {
			if rnd.Intn(5) == 0 {
				own = append(own, path.Path(p))
			}
		}
		if rnd.Intn(4) == 0 {
			own = append(own, "src/link.cc")
		}
		if rnd.Intn(5) == 0 {
			own = append(own, path.Path(explicitDirs[rnd.Intn(len(explicitDirs))]))
		}
		if rnd.Intn(6) == 0 {
			own = append(own, "src/../src/a.cc")
		}
		wd := workDirs[rnd.Intn(len(workDirs))]
		canon := rnd.Intn(2) == 0
		var rsp path.Path
		if rnd.Intn(4) == 0 {
			rsp = "out/Default/cmd.rsp"
		}

		flatInputs := slices.Concat(own, allTreePaths)
		flatCmd := &Cmd{
			ID:              fmt.Sprintf("s%d-%d", seed, step),
			Args:            []string{"cc", "src/a.cc"},
			WorkspaceRoot:   dir,
			WorkDir:         wd,
			RSPFile:         rsp,
			CanonicalizeDir: canon,
			Pure:            true,
			HashFS:          hfs,
			Inputs:          flatInputs,
		}
		want, flatErr := flatCmd.Digest(ctx, nil)

		dtCmd := &Cmd{
			ID:              flatCmd.ID,
			Args:            flatCmd.Args,
			WorkspaceRoot:   dir,
			WorkDir:         wd,
			RSPFile:         rsp,
			CanonicalizeDir: canon,
			Pure:            true,
			HashFS:          hfs,
		}
		got, _, ok, dtErr := dtCmd.DigestWithDirTrees(ctx, own, trees, dtc, modes[step%2])
		if flatErr != nil {
			flatErrs++
			if dtErr == nil && ok {
				return hits, fallbacks, compared, flatErrs, fmt.Errorf("seed %d step %d: flat errored (%v), but DigestWithDirTrees succeeded (%s)", seed, step, flatErr, got)
			}
			continue
		}
		if dtErr != nil {
			return hits, fallbacks, compared, flatErrs, fmt.Errorf("seed %d step %d: dirtree digest error: %v", seed, step, dtErr)
		}
		compared++
		if !ok {
			fallbacks++
			continue
		}
		hits++
		if got != want {
			return hits, fallbacks, compared, flatErrs, fmt.Errorf(`seed %d step %d (wd=%q canon=%t rsp=%q): dirtree %s != flat %s
own=%q
treePaths=%q
links:
%s`,
				seed, step, wd, canon, rsp, got, want, own, allTreePaths, dtListLinks(dir))
		}
	}
	return hits, fallbacks, compared, flatErrs, nil
}
