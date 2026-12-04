// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package fscmd

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/google/subcommands"

	"go.chromium.org/build/siso/build/ninjabuild"
	"go.chromium.org/build/siso/hashfs"
	pb "go.chromium.org/build/siso/hashfs/proto"
)

func (*relocateCommand) Name() string { return "relocate" }
func (*relocateCommand) Synopsis() string {
	return "relocate siso hashfs state to the current workspace"
}
func (*relocateCommand) Usage() string {
	return `relocate paths in siso hashfs state to the current workspace.

 $ siso fs relocate [-C <dir>] [-from <old_workspace_root>]
`
}

type relocateCommand struct {
	outDir    ninjabuild.DirFlag
	stateFile string
	from      string
}

func (c *relocateCommand) SetFlags(flagSet *flag.FlagSet) {
	c.outDir.RegisterFlags(flagSet)
	flagSet.StringVar(&c.stateFile, "fs_state", stateFile, "fs_state filename")
	flagSet.StringVar(&c.from, "from", "", "old workspace root (auto-detected if empty)")
}

func (c *relocateCommand) Execute(ctx context.Context, _ *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	if err := c.run(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return subcommands.ExitFailure
	}
	return subcommands.ExitSuccess
}

func (c *relocateCommand) run(ctx context.Context) error {
	var oldRoot string
	if c.from != "" {
		// Resolve -from before InitDir changes working directory.
		abs, err := filepath.Abs(c.from)
		if err != nil {
			return fmt.Errorf("invalid -from %q: %w", c.from, err)
		}
		if resolved, err := filepath.EvalSymlinks(abs); err == nil {
			abs = resolved
		} else if parent, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
			// If -from was already moved or removed, resolve symlinks on its parent directory.
			abs = filepath.Join(parent, filepath.Base(abs))
		}
		oldRoot = filepath.ToSlash(filepath.Clean(abs))
	}

	startDir, workspaceRoot, outDir, err := ninjabuild.InitDir(ctx, c.outDir)
	if err != nil {
		return fmt.Errorf("failed to init dir %s: %w", c.outDir.Dir, err)
	}
	defer func() { _ = os.Chdir(startDir) }()

	// Refuse to relocate if an unreconciled journal has entries; hashfs.Save
	// would remove it without relocating those entries.
	journalFile := c.stateFile + ".journal"
	if hasEntries, err := hasJournalEntries(journalFile); err != nil {
		return fmt.Errorf("failed to inspect %s: %w", journalFile, err)
	} else if hasEntries {
		return fmt.Errorf("%s has unreconciled entries; finish or clean up the previous build before relocating", journalFile)
	}

	st, err := hashfs.Load(ctx, hashfs.Option{StateFile: c.stateFile})
	if err != nil {
		return fmt.Errorf("failed to load %s: %w", c.stateFile, err)
	}

	newRoot := filepath.ToSlash(workspaceRoot)
	if oldRoot == "" {
		oldRoot, err = detectOldRoot(st, filepath.ToSlash(outDir))
		if err != nil {
			return err
		}
	}
	if oldRoot == newRoot {
		fmt.Printf("%s is already at %s\n", c.stateFile, newRoot)
		return nil
	}

	n := relocateState(st, oldRoot, newRoot)
	if err := verifyRelocated(st.Entries, newRoot); err != nil {
		return err
	}
	if err := hashfs.Save(ctx, st, hashfs.Option{StateFile: c.stateFile}); err != nil {
		return fmt.Errorf("failed to save %s: %w", c.stateFile, err)
	}
	fmt.Printf("relocated %d paths in %s (%s -> %s)\n", n, c.stateFile, oldRoot, newRoot)
	return nil
}

func cleanStatePath(p string) string {
	if runtime.GOOS == "windows" {
		p = strings.TrimPrefix(p, `\`)
	}
	return filepath.ToSlash(p)
}

// hasJournalEntries reports whether fname exists and contains entries beyond
// the optional "digest_function=..." header line left by clean no-op builds.
func hasJournalEntries(fname string) (bool, error) {
	f, err := os.Open(fname)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		return sc.Err() != nil, nil
	}
	if strings.HasPrefix(sc.Text(), `"digest_function=`) {
		return sc.Scan() || sc.Err() != nil, nil
	}
	return true, nil
}

// detectOldRoot infers the previous workspace root from generated entries,
// which all live under "<oldRoot>/<outDir>/".
func detectOldRoot(st *pb.State, outDir string) (string, error) {
	if outDir == "." {
		return "", fmt.Errorf("workspace root not found for %q; specify -from", outDir)
	}
	marker := "/" + outDir + "/"
	var oldRoot string
	for _, e := range st.Entries {
		if len(e.CmdHash) == 0 {
			continue
		}
		root, after, ok := strings.Cut(cleanStatePath(e.Name), marker)
		if !ok {
			return "", fmt.Errorf("generated entry %q does not match outDir %q; specify -from", e.Name, outDir)
		}
		if strings.Contains(after, marker) {
			return "", fmt.Errorf("ambiguous workspace root in %q (multiple %q segments); specify -from", e.Name, marker)
		}
		if root == "" {
			root = "/"
		}
		if oldRoot != "" && oldRoot != root {
			return "", fmt.Errorf("multiple workspace roots in state: %q and %q; specify -from", oldRoot, root)
		}
		oldRoot = root
	}
	if oldRoot == "" {
		return "", fmt.Errorf("cannot detect old workspace root for outDir %q; specify -from", outDir)
	}
	return oldRoot, nil
}

// verifyRelocated samples relocated entries under newRoot and checks that at
// least half exist on disk, catching wrong or misdetected roots before saving.
func verifyRelocated(entries []*pb.Entry, newRoot string) error {
	newPrefix := strings.TrimSuffix(newRoot, "/") + "/"
	// Prefer source/local entries since remote-only outputs may not exist on disk.
	sample := func(localOnly bool) (checked, existed int) {
		step := max(1, len(entries)/100)
		for i := 0; i < len(entries) && checked < 100; i += step {
			e := entries[i]
			if !strings.HasPrefix(e.Name, newPrefix) || (localOnly && len(e.CmdHash) > 0 && !e.Local) {
				continue
			}
			checked++
			if _, err := os.Lstat(filepath.FromSlash(e.Name)); err == nil {
				existed++
			}
		}
		return checked, existed
	}
	checked, existed := sample(true)
	if checked == 0 {
		checked, existed = sample(false)
	}
	if checked == 0 {
		return fmt.Errorf("no entries relocated under %q", newRoot)
	}
	if existed*2 < checked {
		return fmt.Errorf("only %d/%d sampled relocated entries exist under %q; specify -from explicitly", existed, checked, newRoot)
	}
	return nil
}

// relocateState rewrites paths under oldRoot to newRoot across st and clears
// the fsmonitor token (which belongs to oldRoot).
func relocateState(st *pb.State, oldRoot, newRoot string) int {
	oldPrefix := strings.TrimSuffix(oldRoot, "/") + "/"
	newPrefix := strings.TrimSuffix(newRoot, "/") + "/"
	rewrite := func(p string) (string, bool) {
		s := cleanStatePath(p)
		if s == oldRoot {
			return newRoot, true
		}
		if rel, ok := strings.CutPrefix(s, oldPrefix); ok {
			return newPrefix + rel, true
		}
		return p, false
	}

	var n int
	for _, e := range st.Entries {
		// Keep Entry.Target as-is: snapshots and moves do not rewrite symlink targets.
		if np, ok := rewrite(e.Name); ok {
			e.Name = np
			n++
		}
	}
	for _, list := range [][]string{st.MissingOutputs, st.MissingDigests} {
		for i, p := range list {
			if np, ok := rewrite(p); ok {
				list[i] = np
				n++
			}
		}
	}
	for _, l := range st.FileBuildLabels {
		if np, ok := rewrite(l.Path); ok {
			l.Path = np
			n++
		}
	}
	if n > 0 {
		st.LastChecked = ""
	}
	return n
}
