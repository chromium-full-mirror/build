// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	log "github.com/golang/glog"

	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/execute/localexec"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/path"
)

var errNoTapData = errors.New("no tap data")

func pathInOrUnder(p path.Path, set map[path.Path]bool) bool {
	if len(set) == 0 {
		return false
	}
	for cur := p; ; {
		if set[cur] {
			return true
		}
		if cur == "" || cur == "." {
			return false
		}
		parent := cur.Dir()
		if parent == cur {
			return false
		}
		cur = parent
	}
}

func (b *Builder) tapCanonicalizeCmd(ctx context.Context, cmd *execute.Cmd) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	res, _ := cmd.ActionResult()
	tapData, tapped := localexec.ExtractTapResult(res)
	if !tapped {
		return errNoTapData
	}
	if tapData.Error != "" {
		return fmt.Errorf("tap error: %v", tapData.Error)
	}

	var nInputs, nOutputs int
	var nInputsDiscarded, nOutputsDiscarded int
	var nOutputsInDir int
	// ignore out of workspace root
	seen := make(map[path.Path]bool)
	// os.TempDir() is $TMPDIR or /tmp.
	ignores := map[path.Path]struct{}{path.New(os.TempDir()): {}}
	ignored := 0
	if len(cmd.Env) > 0 {
		for _, env := range cmd.Env {
			tmpdir, ok := strings.CutPrefix(env, "TMPDIR=")
			if ok {
				if !filepath.IsAbs(tmpdir) {
					clog.Warningf(ctx, "ignore TMPDIR: not absolute path: %q", tmpdir)
					continue
				}
				ignores[path.New(tmpdir)] = struct{}{}
			}
		}
	}
	shouldIgnore := func(op string, p path.Path) bool {
		for ignore := range ignores {
			if p.HasPrefix(ignore) {
				if log.V(1) {
					clog.Infof(ctx, "ignore %s %q in %q", op, p, ignore)
				}
				return true
			}
		}
		return false
	}
	underOutputDir := func(p path.Path) bool {
		for _, dir := range cmd.OutputDirs {
			if p.HasPrefix(dir) {
				if log.V(1) {
					clog.Infof(ctx, "in dir %q under %q", p, dir)
				}
				return true
			}
		}
		for _, dir := range cmd.AuxiliaryLogOutputDirs {
			if p.HasPrefix(dir) {
				if log.V(1) {
					clog.Infof(ctx, "in dir %q under %q", p, dir)
				}
				return true
			}
		}
		return false
	}
	var tapDetected int

	fsys := b.hashFS.FileSystem(ctx, b.path.WorkspaceRoot)

	// remember declared outputs.
	for _, output := range cmd.AllOutputs() {
		seen[output] = true
		nOutputs++
	}

	// Process writes before deletes so newly written directories and symlinks are in HashFS.
	var tapDiscoveredOutputs []path.Path
	discoveredSeen := make(map[path.Path]bool)
	var delPaths []path.Path
	delSeen := make(map[path.Path]bool, len(tapData.Deletes))
	absentOnDisk := make(map[path.Path]bool)
	for _, output := range tapData.Writes {
		if shouldIgnore("writes", path.New(output)) {
			ignored++
			continue
		}
		rel, err := filepath.Rel(b.path.WorkspaceRoot, output)
		if err != nil {
			clog.Warningf(ctx, "writes relpath %q: %v", output, err)
			nOutputsDiscarded++
			continue
		}
		if !filepath.IsLocal(rel) || rel == "." {
			nOutputsDiscarded++
			continue
		}
		relPath := path.New(rel)
		if delSeen[relPath] {
			nOutputsDiscarded++
			continue
		}
		if discoveredSeen[relPath] {
			continue
		}
		if seen[relPath] {
			_, err := b.hashFS.Stat(ctx, b.path.WorkspaceRoot, relPath)
			if err != nil {
				nOutputsDiscarded++
				continue
			}
			tapDetected++
			continue
		}
		if underOutputDir(relPath) {
			seen[relPath] = true
			_, err := b.hashFS.Stat(ctx, b.path.WorkspaceRoot, relPath)
			if err != nil {
				nOutputsDiscarded++
				continue
			}
			tapDetected++
			// relPath is covered by cmd.OutputDirs or
			// AuxiliaryLogOutputDirs, so no need to
			// add as output files. b/555559994
			nOutputsInDir++
			continue
		}
		_, lerr := b.hashFS.OS.Lstat(ctx, filepath.Join(b.path.WorkspaceRoot, string(relPath)))
		if errors.Is(lerr, fs.ErrNotExist) || errors.Is(lerr, syscall.ENOTDIR) {
			nOutputsDiscarded++
			absentOnDisk[relPath] = true
			delSeen[relPath] = true
			delPaths = append(delPaths, relPath)
			continue
		}
		if lerr != nil {
			return fmt.Errorf("tap lstat %q: %w", relPath, lerr)
		}
		discoveredSeen[relPath] = true
		tapDiscoveredOutputs = append(tapDiscoveredOutputs, relPath)
	}
	var outputDirs []path.Path
	var skippedLiveDirs map[path.Path]bool
	var nOutputsDiscovered int
	if len(tapDiscoveredOutputs) > 0 {
		slices.SortStableFunc(tapDiscoveredOutputs, func(a, b path.Path) int {
			return cmp.Compare(strings.Count(string(a), "/"), strings.Count(string(b), "/"))
		})
		// Capture undeclared writes that exist on disk (including unlink-before-write).
		tapDiscoveredEnts := b.hashFS.RetrieveUpdateEntriesFromLocal(ctx, b.path.WorkspaceRoot, tapDiscoveredOutputs)
		if err := ctx.Err(); err != nil {
			return err
		}
		nOutputsDiscarded += len(tapDiscoveredOutputs) - len(tapDiscoveredEnts)
		now := time.Now()
		updateEnts := make([]hashfs.UpdateEntry, 0, len(tapDiscoveredEnts))
		for _, ent := range tapDiscoveredEnts {
			if ent.Mode.IsDir() && (len(ent.CmdHash) > 0 || len(ent.EdgeHash) > 0 || !ent.Action.IsZero()) {
				if skippedLiveDirs == nil {
					skippedLiveDirs = make(map[path.Path]bool)
				}
				skippedLiveDirs[ent.Name] = true
				if len(ent.CmdHash) == 0 && len(ent.EdgeHash) == 0 {
					seen[ent.Name] = true
					outputDirs = append(outputDirs, ent.Name)
				}
				continue
			}
			seen[ent.Name] = true
			tapDetected++
			ent.ModTime = now
			ent.UpdatedTime = now
			ent.IsChanged = true
			ent.IsLocal = true
			// cmdhash is only set for declared outputs
			ent.Action = cmd.ActionDigest()
			updateEnts = append(updateEnts, ent)
			if ent.Mode.IsDir() {
				outputDirs = append(outputDirs, ent.Name)
				continue
			}
			cmd.Outputs = append(cmd.Outputs, ent.Name)
		}
		if len(updateEnts) > 0 {
			err := b.hashFS.Update(ctx, b.path.WorkspaceRoot, updateEnts)
			if err != nil {
				return fmt.Errorf("tap update entries %q: %w", tapDiscoveredOutputs, err)
			}
			nOutputsDiscovered = len(updateEnts)
		}
	}

	// Handle deletes after writes; ForgetAbsentFromLocal preserves pending and on-disk entries.
	for _, del := range tapData.Deletes {
		if shouldIgnore("deletes", path.New(del)) {
			ignored++
			continue
		}
		rel, err := filepath.Rel(b.path.WorkspaceRoot, del)
		if err != nil {
			clog.Warningf(ctx, "deletes relpath %q: %v", del, err)
			continue
		}
		if !filepath.IsLocal(rel) || rel == "." {
			continue
		}
		relPath := path.New(rel)
		if seen[relPath] || skippedLiveDirs[relPath] || underOutputDir(relPath) || delSeen[relPath] {
			// declared outputs, live discovered outputs, and output dirs are already updated from local disk.
			// ForgetAbsentFromLocal would lose cmdhash etc.
			continue
		}
		delSeen[relPath] = true
		delPaths = append(delPaths, relPath)
	}
	if len(delPaths) > 0 {
		clog.Infof(ctx, "delete %q", delPaths)
		b.hashFS.ForgetAbsentFromLocal(ctx, b.path.WorkspaceRoot, delPaths)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	emptyDirs := slices.DeleteFunc(outputDirs, func(outDir path.Path) bool {
		for _, out := range cmd.Outputs {
			if out.HasPrefix(outDir) {
				return true
			}
		}
		dents, err := b.hashFS.ReadDir(ctx, b.path.WorkspaceRoot, outDir)
		if err != nil || len(dents) > 0 {
			return true
		}
		// empty directory
		return false

	})
	cmd.OutputDirs = append(cmd.OutputDirs, emptyDirs...)

	// need to preserve declared inputs.
	for _, input := range cmd.AllInputs() {
		seen[input] = true
		nInputs++
	}
	lstatOnDisk := func(absPath string) (fs.FileInfo, bool, error) {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		lfi, lerr := b.hashFS.OS.Lstat(ctx, absPath)
		if errors.Is(lerr, fs.ErrNotExist) || errors.Is(lerr, syscall.ENOTDIR) {
			return nil, false, nil
		}
		if lerr != nil {
			return nil, false, fmt.Errorf("tap lstat %q: %w", absPath, lerr)
		}
		return lfi, true, nil
	}
	for _, input := range tapData.Reads {
		if shouldIgnore("reads", path.New(input)) {
			ignored++
			continue
		}
		rel, err := filepath.Rel(b.path.WorkspaceRoot, input)
		if err != nil {
			clog.Warningf(ctx, "reads relpath %q: %v", input, err)
			nInputsDiscarded++
			continue
		}
		if !filepath.IsLocal(rel) {
			nInputsDiscarded++
			continue
		}
		relPath := path.New(rel)
		if pathInOrUnder(relPath, absentOnDisk) {
			nInputsDiscarded++
			continue
		}
		if pathInOrUnder(relPath, delSeen) {
			_, exists, lerr := lstatOnDisk(filepath.Join(b.path.WorkspaceRoot, filepath.FromSlash(string(relPath))))
			if lerr != nil {
				return lerr
			}
			if !exists {
				if relPath != "." {
					absentOnDisk[relPath] = true
				}
				nInputsDiscarded++
				continue
			}
		}
		fi, err := fsys.Stat(string(relPath))
		statMissing := errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
		if err != nil && !statMissing {
			return fmt.Errorf("tap stat %q: %w", relPath, err)
		}
		discard := statMissing
		for _, vfi := range fsys.Visited(fi) {
			if !vfi.IsProtectedOutput() && len(absentOnDisk) == 0 && len(delSeen) == 0 {
				continue
			}
			vPath := filepath.FromSlash(string(vfi.Path()))
			var vrelPath path.Path
			var isLocalRel bool
			if vrel, rerr := filepath.Rel(b.path.WorkspaceRoot, vPath); rerr == nil && filepath.IsLocal(vrel) {
				vrelPath = path.New(vrel)
				isLocalRel = true
			}
			if !vfi.IsProtectedOutput() {
				if isLocalRel && pathInOrUnder(vrelPath, absentOnDisk) {
					discard = true
					continue
				}
				if !isLocalRel || !pathInOrUnder(vrelPath, delSeen) {
					continue
				}
			}
			lfi, exists, lerr := lstatOnDisk(vPath)
			if lerr != nil {
				return lerr
			}
			if !exists {
				if isLocalRel && vrelPath != "." {
					absentOnDisk[vrelPath] = true
				}
				discard = true
				continue
			}
			if !vfi.IsLocalReady() && (!vfi.IsDir() || !lfi.IsDir()) {
				return fmt.Errorf("tap read %q collides with unflushed remote entry %q", relPath, vfi.Path())
			}
			if vfi.IsProtectedOutput() && lfi.Mode().Type() != vfi.Mode().Type() {
				return fmt.Errorf("tap read %q collides with protected entry %q (disk=%v hashfs=%v)", relPath, vfi.Path(), lfi.Mode().Type(), vfi.Mode().Type())
			}
		}
		if discard {
			nInputsDiscarded++
			continue
		}
		tapDetected++
		visited := fsys.VisitedPaths(fi)
		if !seen[relPath] {
			cmd.Inputs = append(cmd.Inputs, relPath)
			seen[relPath] = true
		}
		for _, p := range visited {
			pPath := path.New(p)
			if seen[pPath] {
				continue
			}
			seen[pPath] = true
			cmd.Inputs = append(cmd.Inputs, pPath)
		}
	}
	clear(seen)

	cmd.InitOutputs()
	clog.Infof(ctx, "tap canonicalized detected=%d inputs=%d (discarded:%d) ->%d outputs=%d (indir:%d discarded:%d discovered:%d emptyDir:%d) ->%d ignored=%d", tapDetected, nInputs, nInputsDiscarded, len(cmd.Inputs), nOutputs, nOutputsInDir, nOutputsDiscarded, nOutputsDiscovered, len(emptyDirs), len(cmd.Outputs), ignored)
	if tapDetected == 0 {
		return fmt.Errorf("tap detected=0: %s", tapData)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// now tap results are applied to cmd, so we can consider
	// this cmd is pure, thus cacheable.
	cmd.TreeInputs = nil
	cmd.Pure = true

	return nil
}
