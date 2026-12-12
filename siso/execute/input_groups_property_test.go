// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package execute

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	stdpath "path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
)

// TestInputGroupsDigestProperty checks, over random file trees, groups and
// own inputs, that Digest without a blob store and DigestWithInputGroups
// are the same with InputGroups as with the group paths in Inputs (the
// property key(groups) == key(flat)). The trees have files, executables,
// symlinks to files and directories inside and outside the group dir
// (also to the group dir itself and dangling), files under the group dir
// that aren't in the group, symlinked directories in group paths, unclean
// own inputs, a working directory in the group dir and overlapping
// groups. Own inputs include chained dir symlinks, dir symlinks under
// other dirs, in the working dir and its canonical dir, above them and
// above the group dir, with paths through them, and the working dir
// may be a symlink or canonicalized.
func TestInputGroupsDigestProperty(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses symlinks")
	}
	ctx := t.Context()
	seeds := int64(300)
	if v := os.Getenv("INPUT_GROUPS_PROPERTY_SEEDS"); v != "" {
		// longer runs to search for counterexamples.
		if _, err := fmt.Sscan(v, &seeds); err != nil {
			t.Fatal(err)
		}
	}
	// Seeds spend most time in filesystem syscalls, so use a fixed pool
	// rather than capping by GOMAXPROCS.
	workers := 16
	if int64(workers) > seeds {
		workers = int(seeds)
	}
	var nextSeed, hits, fallbacks, compared atomic.Int64
	var reasonsMu sync.Mutex
	reasons := make(map[string]int64)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			localReasons := make(map[string]int64)
			defer func() {
				reasonsMu.Lock()
				for k, v := range localReasons {
					reasons[k] += v
				}
				reasonsMu.Unlock()
			}()
			for {
				if t.Failed() {
					return
				}
				seed := nextSeed.Add(1)
				if seed > seeds {
					return
				}
				h, f, n, err := inputGroupsPropertySeed(ctx, seed, localReasons)
				if err != nil {
					t.Error(err)
					return
				}
				hits.Add(h)
				fallbacks.Add(f)
				compared.Add(n)
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	gotHits, gotFallbacks, gotCompared := hits.Load(), fallbacks.Load(), compared.Load()
	t.Logf("%d digests compared: subtree used %d, fell back %d; reasons %v", gotCompared, gotHits, gotFallbacks, reasons)
	// The test must exercise both paths.
	if gotHits < gotCompared/10 || gotFallbacks < gotCompared/10 {
		t.Errorf("subtree used %d, fell back %d of %d; want both >= 10%%", gotHits, gotFallbacks, gotCompared)
	}
	for _, r := range []string{"subset", "overlap_split", "split"} {
		if reasons[r] == 0 {
			t.Errorf("no digest with reason %s", r)
		}
	}
}

// inputGroupsPropertySeed checks the digests of one seed, and adds the
// counts of the reasons of its input group cache to reasons.
func inputGroupsPropertySeed(ctx context.Context, seed int64, reasons map[string]int64) (hits, fallbacks, compared int64, err error) {
	rnd := rand.New(rand.NewSource(seed))
	// Remove each seed's tree when done; long runs would otherwise run
	// out of inodes in a tmpfs before the test ends.
	dir, err := os.MkdirTemp("", "input-groups-property")
	if err != nil {
		return 0, 0, 0, fmt.Errorf("seed %d: %w", seed, err)
	}
	defer os.RemoveAll(dir)
	var setupErr error
	mkparent := func(f string) {
		if setupErr != nil {
			return
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, f)), 0755); err != nil {
			setupErr = err
		}
	}
	write := func(f string, exec bool) {
		mkparent(f)
		if setupErr != nil {
			return
		}
		mode := os.FileMode(0644)
		if exec {
			mode = 0755
		}
		if err := os.WriteFile(filepath.Join(dir, f), []byte(fmt.Sprintf("%s %d", f, rnd.Intn(3))), mode); err != nil {
			setupErr = err
		}
	}
	symlink := func(target, f string) bool {
		mkparent(f)
		if setupErr != nil {
			return false
		}
		if _, err := os.Lstat(filepath.Join(dir, f)); err == nil {
			return false
		}
		if err := os.Symlink(target, filepath.Join(dir, f)); err != nil {
			setupErr = err
			return false
		}
		return true
	}
	gdir := "pre/tc"
	if rnd.Intn(4) == 0 {
		gdir = "pre/tc/lib"
	}
	// a symlink above the group dir.
	preLink := rnd.Intn(6) == 0
	if preLink {
		if err := os.MkdirAll(filepath.Join(dir, "prereal"), 0755); err != nil {
			return 0, 0, 0, fmt.Errorf("seed %d: %w", seed, err)
		}
		symlink("prereal", "pre")
	}
	subdirs := []string{"", "d0", "d1", "d0/e0", "d1/e1", "d2/e2/f2"}
	var groupFiles, extras []string
	nfiles := 6 + rnd.Intn(20)
	for i := range nfiles {
		sd := subdirs[rnd.Intn(len(subdirs))]
		f := stdJoin(gdir, sd, fmt.Sprintf("f%d", i))
		write(f, rnd.Intn(4) == 0)
		if rnd.Intn(5) == 0 {
			extras = append(extras, f)
			continue
		}
		groupFiles = append(groupFiles, f)
	}
	if len(groupFiles) == 0 {
		f := stdJoin(gdir, "f")
		write(f, false)
		groupFiles = append(groupFiles, f)
	}
	write("src/a.cc", false)
	write("src/b.h", false)
	write("other/x.h", false)
	symlink("a.cc", "src/link.cc")
	// symlinks in the group dir.
	targets := []string{
		"f0", "../f1", "d1", "../d1", "e1", "..", "../..", ".",
		"../../../src/a.cc", "../../other", "missing", "d0/e0",
	}
	allFiles := append(append([]string{}, groupFiles...), extras...)
	// through returns a path through the symlink f (with target) to a file
	// under the directory it resolves to, or "".
	through := func(f, target string) string {
		resolved := stdpath.Clean(stdpath.Join(stdpath.Dir(f), target))
		var cands []string
		for _, a := range allFiles {
			if rest, ok := strings.CutPrefix(a, resolved+"/"); ok {
				cands = append(cands, rest)
			}
		}
		if len(cands) == 0 {
			return ""
		}
		return f + "/" + cands[rnd.Intn(len(cands))]
	}
	nlinks := rnd.Intn(4)
	for i := range nlinks {
		sd := subdirs[rnd.Intn(3)]
		f := stdJoin(gdir, sd, fmt.Sprintf("l%d", i))
		target := targets[rnd.Intn(len(targets))]
		if !symlink(target, f) {
			continue
		}
		groupFiles = append(groupFiles, f)
		// sometimes also paths through the link.
		for k := rnd.Intn(3); k > 0; k-- {
			if p := through(f, target); p != "" {
				groupFiles = append(groupFiles, p)
			}
		}
	}
	// own symlinks into the group dir, used with paths through them.
	var ownThrough []string
	for i, target := range []string{"../" + gdir, "../" + gdir + "/d0"} {
		f := fmt.Sprintf("src/tclink%d", i)
		symlink(target, f)
		ownThrough = append(ownThrough, f)
		for range 3 {
			if p := through(f, target); p != "" {
				ownThrough = append(ownThrough, p)
			}
		}
	}
	// chained own dir symlinks, and symlinks under other dirs.
	write("other/sub/y.h", false)
	symlink("chain2", "src/chain1")
	symlink("../"+gdir, "src/chain2")
	symlink("../cb", "ca/link")
	symlink("../"+gdir+"/d0", "cb/sub")
	symlink("../../src", "other/sub/up")
	symlink("../"+gdir+"/d1", "other/tclink")
	chains := []string{"src/chain1", "src/chain2", "ca/link", "cb/sub", "ca/link/sub", "other/sub/up", "other/sub/up/b.h", "other/tclink", "other/sub/y.h"}
	for _, l := range [][2]string{{"src/chain1", "../" + gdir}, {"src/chain2", "../" + gdir}, {"ca/link/sub", "../../" + gdir + "/d0"}, {"other/tclink", "../" + gdir + "/d1"}} {
		if p := through(l[0], l[1]); p != "" {
			chains = append(chains, p)
		}
	}
	// the working dir candidates and their canonical dir out/x, and
	// symlinks in, at or above them.
	var outs []string
	switch rnd.Intn(6) {
	case 0:
		symlink([]string{"../" + gdir, "../" + gdir + "/newdir", "../other"}[rnd.Intn(3)], "out/x")
		outs = append(outs, "out/x")
	case 1:
		symlink([]string{gdir, gdir + "/d1", "other", "src"}[rnd.Intn(4)], "out")
		outs = append(outs, "out")
	}
	for _, f := range []string{"out/Default/gen/a.h", "out/x/gen/b.h", "out/x/sub/d.h", "zbuild/Default/z.h", "zbuild/Default/sub/e.h"} {
		// out or out/x may be a dangling symlink.
		fname := filepath.Join(dir, f)
		if os.MkdirAll(filepath.Dir(fname), 0755) != nil || os.WriteFile(fname, []byte(f), 0644) != nil {
			continue
		}
		outs = append(outs, f)
	}
	for _, l := range [][2]string{{"../../" + gdir, "out/Default/sub"}, {"../../" + gdir + "/d1", "out/x/lnk"}, {"../../other", "zbuild/Default/lnk"}} {
		if os.MkdirAll(filepath.Dir(filepath.Join(dir, l[1])), 0755) != nil {
			continue
		}
		if symlink(l[0], l[1]) {
			outs = append(outs, l[1])
			if p := through(l[1], l[0]); p != "" {
				outs = append(outs, p)
			}
		}
	}
	// an own dir symlink to a dir outside the group dir, used with a
	// path through it.
	symlink("../other", "src/otherlink")
	otherThrough := []string{"src/otherlink", "src/otherlink/x.h", "other/x.h"}
	rnd.Shuffle(len(groupFiles), func(i, j int) { groupFiles[i], groupFiles[j] = groupFiles[j], groupFiles[i] })

	if setupErr != nil {
		return 0, 0, 0, fmt.Errorf("seed %d: %w", seed, setupErr)
	}
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		return 0, 0, 0, fmt.Errorf("seed %d: %w", seed, err)
	}
	defer hashFS.Close(ctx)
	if err := hashFS.WaitReady(ctx); err != nil {
		return 0, 0, 0, fmt.Errorf("seed %d: %w", seed, err)
	}
	gc := NewInputGroupCache("")
	defer func() {
		for _, s := range []*groupStats{&gc.key, &gc.action} {
			s.reasons.Range(func(k, v any) bool {
				reasons[k.(string)] += v.(*atomic.Int64).Load()
				return true
			})
		}
	}()

	group := InputGroup{Key: "g", Name: "g", Paths: path.Paths(groupFiles)}
	for step := range 8 {
		var inputs []string
		pick := func(cands []string) {
			if len(cands) > 0 {
				inputs = append(inputs, cands[rnd.Intn(len(cands))])
			}
		}
		inputs = append(inputs, "src/a.cc")
		for k := rnd.Intn(5); k > 0; k-- {
			switch rnd.Intn(11) {
			case 0:
				pick(groupFiles)
			case 1:
				pick(extras)
			case 2:
				inputs = append(inputs, "src/link.cc")
			case 3:
				pick(extras)
				if n := len(inputs); n > 0 && inputs[n-1] != "src/a.cc" {
					inputs[n-1] = "src/../" + inputs[n-1]
				}
			case 4:
				inputs = append(inputs, "pre")
			case 5:
				pick(ownThrough)
				pick(ownThrough)
			case 6:
				pick(otherThrough)
				pick(otherThrough)
			case 7:
				pick(chains)
				pick(chains)
			case 8:
				pick(outs)
				pick(outs)
				if preLink && rnd.Intn(2) == 0 {
					inputs = append(inputs, "pre")
				}
			default:
				inputs = append(inputs, "src/b.h", "other/x.h")
			}
		}
		groups := []InputGroup{group}
		if rnd.Intn(3) == 0 {
			// a second group: disjoint, nested, the same dir, or a
			// subset of the group, or groups nested in a subdir.
			switch rnd.Intn(7) {
			case 0:
				groups = append(groups, InputGroup{Key: "src", Name: "src", Paths: []path.Path{"src/b.h", "src/a.cc"}})
			case 1:
				// nested in or the same dir as the group, with files
				// that aren't in the group.
				sub := groupFiles[:1]
				if len(extras) > 0 {
					sub = append([]string{extras[rnd.Intn(len(extras))]}, sub...)
				}
				groups = append(groups, InputGroup{Key: fmt.Sprintf("sub%d", step), Name: "sub", Paths: path.Paths(sub)})
			case 2, 3:
				// some paths of the group, in any order, and
				// maybe one that doesn't exist.
				var sub []string
				for _, i := range rnd.Perm(len(groupFiles))[:1+rnd.Intn(len(groupFiles))] {
					sub = append(sub, groupFiles[i])
				}
				if rnd.Intn(3) == 0 {
					sub = append(sub, stdJoin(gdir, "d0", "missing"))
				}
				g := InputGroup{Key: fmt.Sprintf("subset%d", step), Name: "subset", Paths: path.Paths(sub)}
				if rnd.Intn(2) == 0 {
					groups = append(groups, g)
				} else {
					groups = append([]InputGroup{g}, groups...)
				}
			case 4, 5:
				// group files and others under a subdir, and
				// maybe a second such group (a chain or
				// disjoint).
				for k := range 1 + rnd.Intn(2) {
					sd := stdJoin(gdir, subdirs[1+rnd.Intn(len(subdirs)-1)])
					var sub []string
					for _, f := range allFiles {
						if strings.HasPrefix(f, sd+"/") && rnd.Intn(3) != 0 {
							sub = append(sub, f)
						}
					}
					if len(sub) == 0 {
						continue
					}
					groups = append(groups, InputGroup{Key: fmt.Sprintf("nested%d-%d", step, k), Name: "nested", Paths: path.Paths(sub)})
				}
			default:
				groups = append(groups, InputGroup{Key: "other", Name: "other", Paths: []path.Path{"other/x.h"}})
			}
		}
		workDir := path.Path("out")
		switch rnd.Intn(16) {
		case 0:
			workDir = path.Path(gdir + "/d0")
		case 1:
			// a directory that isn't in the group tree.
			workDir = path.Path(gdir + "/wd")
		case 2, 3:
			workDir = "out/Default"
		case 4:
			workDir = "out/x"
		case 5, 6:
			workDir = "zbuild/Default"
		case 7:
			// own symlinks.
			workDir = path.Path([]string{"src/tclink0", "out/Default/sub", "zbuild/Default/lnk", "src/chain1"}[rnd.Intn(4)])
			inputs = append(inputs, string(workDir))
		}
		// canonicalizeDir moves the entries in out/Default and
		// zbuild/Default to out/x.
		canonicalize := rnd.Intn(3) == 0
		// DigestWithInputGroups or Digest.
		useAction := rnd.Intn(2) == 0
		c := &Cmd{
			ID:              fmt.Sprintf("seed%d-step%d", seed, step),
			Args:            []string{"cc"},
			WorkspaceRoot:   dir,
			WorkDir:         workDir,
			Pure:            true,
			HashFS:          hashFS,
			Inputs:          path.Paths(inputs),
			InputGroups:     groups,
			InputGroupCache: gc,
			CanonicalizeDir: canonicalize,
		}
		// rsp file outside the group dir, in it but not in the group,
		// or a group file.
		var rspFile path.Path
		switch rnd.Intn(8) {
		case 0:
			// out may be a dangling symlink.
			rspFile = "out/x.rsp"
			fname := filepath.Join(dir, string(rspFile))
			if os.MkdirAll(filepath.Dir(fname), 0755) != nil || os.WriteFile(fname, []byte(rspFile), 0644) != nil {
				rspFile = ""
			}
		case 1:
			rspFile = path.Path(gdir + "/d0/x.rsp")
			write(string(rspFile), false)
			if setupErr != nil {
				return 0, 0, 0, fmt.Errorf("seed %d: %w", seed, setupErr)
			}
		case 2:
			rspFile = path.Path(groupFiles[rnd.Intn(len(groupFiles))])
		}
		c.RSPFile = rspFile
		fc := &Cmd{
			RSPFile:         rspFile,
			ID:              c.ID,
			Args:            c.Args,
			WorkspaceRoot:   dir,
			WorkDir:         workDir,
			Pure:            true,
			HashFS:          hashFS,
			Inputs:          c.flattenInputGroups(),
			CanonicalizeDir: canonicalize,
		}
		want, werr := fc.Digest(ctx, nil)
		stats := gc.Stats
		if useAction {
			stats = gc.ActionStats
		}
		st0 := stats()
		var got digest.Digest
		var gerr error
		if useAction {
			var ok bool
			got, ok, gerr = c.DigestWithInputGroups(ctx)
			if gerr == nil && !ok {
				// the caller computes the flat digest.
				got, gerr = want, werr
			}
		} else {
			got, gerr = c.Digest(ctx, nil)
		}
		st1 := stats()
		if (werr != nil) != (gerr != nil) {
			//goanalyzer:ignore rawstring failure message format
			return 0, 0, 0, fmt.Errorf("seed %d step %d: errors differ: groups %v, flat %v\ngroup %q\ninputs %q", seed, step, gerr, werr, groupFiles, inputs)
		}
		if werr != nil {
			continue
		}
		compared++
		h, f := st1.Spliced-st0.Spliced, st1.Fallbacks-st0.Fallbacks
		if h+f != 1 {
			return 0, 0, 0, fmt.Errorf("seed %d step %d: spliced %d, fallbacks %d; want one key", seed, step, h, f)
		}
		hits += h
		fallbacks += f
		if got != want {
			//goanalyzer:ignore rawstring failure message format
			return 0, 0, 0, fmt.Errorf("seed %d step %d: Digest with groups %v != flat %v (action=%t canonicalize=%t)\ngdir %s workdir %s\ngroup %q\ninputs %q\nlinks: %s", seed, step, got, want, useAction, canonicalize, gdir, workDir, groupFiles, inputs, listLinks(dir))
		}
	}
	return hits, fallbacks, compared, nil
}

func stdJoin(elems ...string) string {
	return filepath.ToSlash(filepath.Join(elems...))
}

func listLinks(dir string) string {
	var s string
	filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err == nil && fi.Mode()&os.ModeSymlink != 0 {
			tgt, _ := os.Readlink(p)
			rel, _ := filepath.Rel(dir, p)
			s += fmt.Sprintf("%s -> %s; ", rel, tgt)
		}
		return nil
	})
	return s
}
