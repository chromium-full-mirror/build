// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	stdpath "path"
	"time"

	"go.chromium.org/build/siso/o11y/trace"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/sync/shardmap"
)

type targetState struct {
	dirtyErr  error
	mtime     time.Time
	changed   bool
	isSymlink bool
}

// targetMap records per-target state during a build, normalizing the key
// (DirTargetPath) so a directory artifact stored as "gen/" and looked up as
// "gen" (or vice versa) always meet under the same key.
type targetMap struct {
	m shardmap.Map[string, targetState]
}

func (t *targetMap) Store(target string, st targetState) {
	t.m.Store(DirTargetPath(target), st)
}

func (t *targetMap) StoreIfMissing(target string, st targetState) {
	t.m.LoadOrStore(DirTargetPath(target), st)
}

func (t *targetMap) Load(target string) (targetState, bool) {
	return t.m.Load(DirTargetPath(target))
}

// needToRun checks whether step needs to run or not.
func (b *Builder) needToRun(ctx context.Context, stepDef StepDef, stepManifest *stepManifest) bool {
	if stepDef.IsPhony() {
		var dirtyErr error
		_, mtime, err := inputMtime(ctx, b, stepDef)

		if errors.Is(err, errDirty) {
			// if phony's inputs are dirty, mark this phony's output as dirty.
			dirtyErr = err
		}
		v1 := slog.Default().Enabled(ctx, slog.LevelDebug)
		for _, outpath := range stepManifest.outputs {
			b.targets.Store(string(outpath), targetState{
				dirtyErr: dirtyErr,
				mtime:    mtime,
			})
			if dirtyErr != nil || v1 {
				lvl := slog.LevelDebug
				if dirtyErr != nil {
					lvl = slog.LevelInfo
				}
				slog.LogAttrs(ctx, lvl, "phony output",
					slog.String("output", string(outpath)),
					slog.Any("dirty", dirtyErr),
					slog.Time("mtime", mtime))
			}
		}
		// nothing to run for phony target.
		return false
	}
	return !b.checkUpToDate(ctx, stepDef, stepManifest)
}

// checkUpToDate returns true if outputs are already up-to-date and
// no need to run command.
func (b *Builder) checkUpToDate(ctx context.Context, stepDef StepDef, stepManifest *stepManifest) bool {
	ctx, span := trace.NewSpan(ctx, "mtime-check")
	defer span.Close(nil)

	generator := stepDef.Binding("generator") != ""

	out0, outmtime, cmdhash, edgehash := outputMtime(ctx, b, stepManifest.outputs, stepManifest.edgeHashOutput)
	lastIn, inmtime, err := inputMtime(ctx, b, stepDef)

	// TODO(b/288419130): make sure it covers all cases as ninja does.

	outname := b.path.MaybeToRelative(ctx, string(out0))
	lastInName := b.path.MaybeToRelative(ctx, lastIn)
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	if err != nil {
		if debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "need rebuild", slog.Any("err", err))
		}
		reason := "missing-inputs"
		switch {
		case errors.Is(err, ErrMissingDeps):
			reason = "missing-deps"
		case errors.Is(err, ErrStaleDeps):
			reason = "stale-deps"
		case errors.Is(err, errDirty):
			reason = "dirty"
		}
		span.SetAttr("run-reason", reason)
		fmt.Fprintf(b.explainWriter, "deps for %s %s: %v\n", outname, reason, err)
		return false
	}
	if outmtime.IsZero() {
		if debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "need rebuild: output doesn't exist")
		}
		span.SetAttr("run-reason", "no-output")
		fmt.Fprintf(b.explainWriter, "output %s doesn't exist\n", outname)
		return false
	}
	if inmtime.After(outmtime) {
		if debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "need rebuild: input newer than output",
				slog.String("input", lastIn),
				slog.String("output", string(out0)),
				slog.Duration("diff", inmtime.Sub(outmtime)),
				slog.Time("in_mtime", inmtime),
				slog.Time("out_mtime", outmtime))
		}
		span.SetAttr("run-reason", "dirty")
		fmt.Fprintf(b.explainWriter, "output %s older than most recent input %s: out:%s in:+%s\n", outname, lastInName, outmtime.Format(time.RFC3339Nano), inmtime.Sub(outmtime))
		return false
	}
	if !generator && !bytes.Equal(cmdhash, stepManifest.cmdHash) {
		if debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "need rebuild: cmdhash differ",
				slog.String("old", base64.StdEncoding.EncodeToString(cmdhash)),
				slog.String("new", base64.StdEncoding.EncodeToString(stepManifest.cmdHash)))
		}
		span.SetAttr("run-reason", "cmdhash-update")
		if len(cmdhash) == 0 {
			fmt.Fprintf(b.explainWriter, "command line not found in log for %s\n", outname)
		} else {
			fmt.Fprintf(b.explainWriter, "command line changed for %s\n", outname)
		}
		return false
	}
	if len(edgehash) == 0 {
		if len(cmdhash) > 0 {
			if debug {
				slog.LogAttrs(ctx, slog.LevelDebug, "need rebuild: no edgehash",
					slog.String("output", string(stepManifest.edgeHashOutput)))
			}
			fmt.Fprintf(b.explainWriter, "edge changed for %s\n", outname)
			return false
		}
		// Output written outside Siso (e.g. a generator) has neither hash.
		slog.WarnContext(ctx, "missing edgehash in output")
	} else if !bytes.Equal(edgehash, stepManifest.edgeHash) {
		reasonExplain := "edge changed"
		if b.stepSandboxed(stepDef) {
			// we might just toggle sandboxing on?
			edgehashNoSandbox := calculateEdgeHash(stepManifest.inputs, stepManifest.outputs, nil)
			if bytes.Equal(edgehash, edgehashNoSandbox) {
				reasonExplain = "toggle sandbox on"
			}
		} else {
			// we might just toggle sandboxing off?
			if bytes.Equal(edgehash, calculateEdgeHash(stepManifest.inputs, stepManifest.outputs, edgeExtraSandbox)) ||
				bytes.Equal(edgehash, calculateEdgeHash(stepManifest.inputs, stepManifest.outputs, edgeExtraSandboxEnforceDepfile)) {
				reasonExplain = "toggle sandbox off"
			}
		}
		if debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "need rebuild: edgehash differ",
				slog.String("reason", reasonExplain),
				slog.String("old", base64.StdEncoding.EncodeToString(edgehash)),
				slog.String("new", base64.StdEncoding.EncodeToString(stepManifest.edgeHash)))
		}
		fmt.Fprintf(b.explainWriter, "%s for %s\n", reasonExplain, outname)
		return false
	}
	if b.clobber {
		if debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "need rebuild: clobber")
		}
		span.SetAttr("run-reason", "clobber")
		// explain once at the beginning of the build.
		return false
	}
	numOuts := len(stepManifest.outputs)
	depFile := stepDef.Depfile(ctx)
	if depFile != "" {
		numOuts++
	}
	localOutputs := make([]path.Path, 0, numOuts)
	seen := make(map[path.Path]bool)
	for _, outPath := range stepManifest.outputs {
		if seen[outPath] {
			continue
		}
		seen[outPath] = true
		if !b.hashFS.NeedFlush(ctx, b.path.WorkspaceRoot, outPath, IsDirTarget(string(outPath))) {
			continue
		}
		localOutputs = append(localOutputs, outPath)
	}
	if depFile != "" {
		switch stepDef.Binding("deps") {
		case "gcc", "msvc":
		default:
			if b.hashFS.NeedFlush(ctx, b.path.WorkspaceRoot, depFile, false) {
				localOutputs = append(localOutputs, depFile)
			}
		}
	}
	if len(localOutputs) > 0 {
		err := b.hashFS.Flush(ctx, b.path.WorkspaceRoot, localOutputs)
		if err != nil {
			slog.InfoContext(ctx, "need rebuild: no local outputs", "outputs", localOutputs, "err", err)
			span.SetAttr("run-reason", "missing-local-outputs")
			fmt.Fprintf(b.explainWriter, "output %s flush error %s: %v\n", outname, localOutputs, err)
			return false
		}
		if debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "flush all outputs", slog.Any("outputs", localOutputs))
		}
	}

	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "skip step: up to date",
			slog.String("input", lastIn),
			slog.String("output", string(out0)),
			slog.Duration("diff", outmtime.Sub(inmtime)))
	}
	span.SetAttr("skip", true)
	return true
}

// outputMtime returns the oldest output, its UpdatedTime, and the command
// hash / edge hash that produced the outputs of the step.
// UpdatedTime equals ModTime unless restat, restat_content, or cutoff-content
// preserved an older ModTime to skip dependents.
// It reads the edge hash from edgeHashOutput.
func outputMtime(ctx context.Context, b *Builder, outputs []path.Path, edgeHashOutput path.Path) (path.Path, time.Time, []byte, []byte) {
	var oerr error
	var outmtime time.Time
	var outcmdhash []byte
	var edgehash []byte
	var out0 path.Path
	v1 := slog.Default().Enabled(ctx, slog.LevelDebug)
	for i, outPath := range outputs {
		statPath := DirTargetPath(string(outPath))
		fi, err := b.hashFS.Stat(ctx, b.path.WorkspaceRoot, path.New(statPath))
		if err != nil {
			if oerr == nil {
				out0 = outPath
				oerr = err
			}
			continue
		}
		if v1 {
			slog.LogAttrs(ctx, slog.LevelDebug, "out-cmdhash",
				slog.Int("index", i),
				slog.String("output", string(outPath)),
				slog.String("cmdhash", base64.StdEncoding.EncodeToString(fi.CmdHash())))
		}
		if i == 0 {
			outcmdhash = fi.CmdHash()
		}
		if !bytes.Equal(outcmdhash, fi.CmdHash()) {
			if v1 {
				slog.LogAttrs(ctx, slog.LevelDebug, "out-cmdhash differ",
					slog.String("output", string(outPath)),
					slog.String("prev", base64.StdEncoding.EncodeToString(outcmdhash)),
					slog.String("curr", base64.StdEncoding.EncodeToString(fi.CmdHash())))
			}
			outcmdhash = nil
		}
		if path.New(statPath) == edgeHashOutput {
			edgehash = fi.EdgeHash()
		}
		t, walkErr := effectiveMtime(b.hashFS.FileSystem(ctx, b.path.WorkspaceRoot), statPath, fi.UpdatedTime(), IsDirTarget(string(outPath)))
		if walkErr != nil {
			// Can't determine the output's mtime: signal not-up-to-date.
			if oerr == nil {
				out0 = outPath
				oerr = walkErr
			}
			slog.WarnContext(ctx, "walk dir output", "output", outPath, "err", walkErr)
			continue
		}
		if outmtime.IsZero() {
			outmtime = t
			out0 = outPath
			continue
		}
		if outmtime.After(t) {
			outmtime = t
			out0 = outPath
		}
	}
	if oerr != nil {
		outmtime = time.Time{}
	}
	return out0, outmtime, outcmdhash, edgehash
}

var errDirty = errors.New("dirty")

// inputMtime returns the last modified input and its modified timestamp.
// it will return errDirty if input file has been updated in the build session.
// With the cutoff-content experiment, it also checks the step's indirect
// inputs, because a cut-off step between them and this step keeps its old
// mtime.
func inputMtime(ctx context.Context, b *Builder, stepDef StepDef) (string, time.Time, error) {
	var inmtime time.Time
	lastIn := ""
	ins := stepDef.TriggerInputs(ctx)
	depsIter, err := stepDef.DepInputs(ctx)
	if err != nil {
		return "", inmtime, fmt.Errorf("failed to load deps: %w", err)
	}
	checkInput := func(in path.Path, mtime time.Time, changed bool) error {
		if inmtime.Before(mtime) {
			inmtime = mtime
			lastIn = string(in)
		}
		if changed {
			return fmt.Errorf("input %s: %w", in, errDirty)
		}
		return nil
	}
	v1 := slog.Default().Enabled(ctx, slog.LevelDebug)
	var retErr error
	appendSeq(ins, depsIter)(func(in path.Path) bool {
		mtime, changed, err := inputStateLog(ctx, b, in, v1)
		if err != nil {
			retErr = fmt.Errorf("input %s: %w", in, err)
			return false
		}
		retErr = checkInput(in, mtime, changed)
		return retErr == nil
	})
	if retErr != nil {
		return "", inmtime, retErr
	}
	if cutoffContentEnabled() {
		in, err := stepDef.NewestIndirectInput(ctx, &b.indirectInputs, func(p path.Path) (InputState, error) {
			mtime, changed, err := inputStateLog(ctx, b, p, v1)
			st := InputState{Newest: p, Mtime: mtime}
			if changed {
				st.Changed = p
			}
			return st, err
		})
		if err != nil {
			return "", inmtime, err
		}
		if in.Changed != "" {
			return "", inmtime, fmt.Errorf("indirect input %s: %w", in.Changed, errDirty)
		}
		if inmtime.Before(in.Mtime) {
			inmtime = in.Mtime
			lastIn = string(in.Newest)
		}
	}
	return lastIn, inmtime, nil
}

// InputState is the newest of a set of inputs and its mtime, and one of
// them that changed in the build session.
type InputState struct {
	Newest  path.Path
	Mtime   time.Time
	Changed path.Path
}

// Merge returns the state of the union of both sets of inputs.
func (s InputState) Merge(o InputState) InputState {
	if s.Mtime.Before(o.Mtime) {
		s.Newest, s.Mtime = o.Newest, o.Mtime
	}
	if s.Changed == "" {
		s.Changed = o.Changed
	}
	return s
}

// inputState returns the mtime of an input and whether it changed in the
// build session, and caches them in b.targets.
func inputState(ctx context.Context, b *Builder, in path.Path) (time.Time, bool, error) {
	return inputStateLog(ctx, b, in, slog.Default().Enabled(ctx, slog.LevelDebug))
}

// inputStateLog implements inputState using a precomputed debug-enabled flag
// for callers in tight loops.
func inputStateLog(ctx context.Context, b *Builder, in path.Path, v1 bool) (time.Time, bool, error) {
	isDir := IsDirTarget(string(in))
	ts, ok := b.targets.Load(string(in))
	if ok {
		if isDir && ts.isSymlink {
			return time.Time{}, false, fmt.Errorf("directory input %q is a symlink; directory targets must be real directories", in)
		}
		// seen/phony target
		return ts.mtime, ts.changed, ts.dirtyErr
	}
	var mtime time.Time
	var changed bool
	lookupPath := DirTargetPath(string(in))
	fsys := b.hashFS.FileSystem(ctx, b.path.WorkspaceRoot)
	var fi fs.FileInfo
	var err error
	if isDir {
		fi, err = b.hashFS.StatMtime(ctx, b.path.WorkspaceRoot, path.New(lookupPath))
		if err == nil && fi.Mode()&fs.ModeSymlink != 0 {
			// Do not cache this dir-only symlink error under the shared
			// normalized key, so non-dir consumers of the same symlink still work.
			return mtime, changed, fmt.Errorf("directory input %q is a symlink; directory targets must be real directories", in)
		}
	} else {
		fi, err = fsys.StatMtime(lookupPath)
	}
	if v1 {
		slog.LogAttrs(ctx, slog.LevelDebug, "input check",
			slog.String("input", string(in)),
			slog.Any("err", err))
	}
	visited := fsys.Visited(fi)
	isLeafSymlink := len(visited) > 0 && visited[0].Mode()&fs.ModeSymlink != 0
	for _, fi := range visited {
		if mtime.Before(fi.ModTime()) {
			mtime = fi.ModTime()
		}
		if !changed {
			changed = fi.IsChanged()
		}
		if len(fi.CmdHash()) > 0 {
			// Generated file: match AOSP Ninja's lstat semantics (don't follow
			// symlinks) and ignore Stat errors for dangling Android outputs.
			err = nil
			break
		}
	}
	if err != nil {
		b.targets.StoreIfMissing(lookupPath, targetState{
			dirtyErr:  err,
			isSymlink: isLeafSymlink,
		})
		return mtime, changed, err
	}
	emtime, walkErr := effectiveMtime(fsys, lookupPath, mtime, isDir)
	if walkErr != nil {
		// Can't determine the input's state: treat as a rebuild reason.
		b.targets.StoreIfMissing(lookupPath, targetState{
			dirtyErr:  walkErr,
			isSymlink: isLeafSymlink,
		})
		return mtime, changed, walkErr
	}
	b.targets.StoreIfMissing(lookupPath, targetState{
		mtime:     emtime,
		changed:   changed,
		isSymlink: isLeafSymlink,
	})
	return emtime, changed, nil
}

// effectiveMtime returns base for a file, or the newest mtime in the tree for
// a directory artifact (a directory's own mtime ignores deep changes). On a walk
// error it returns base and the error.
func effectiveMtime(fsys fs.FS, statPath string, base time.Time, isDir bool) (time.Time, error) {
	if !isDir {
		return base, nil
	}
	eff, err := dirEffectiveMtime(fsys, statPath)
	if err != nil {
		return base, err
	}
	if eff.After(base) {
		return eff, nil
	}
	return base, nil
}

// dirEffectiveMtime walks a directory recursively and returns the maximum mtime across all files and subdirectories.
// It rejects a symlink at dir rather than following it onto another tree.
func dirEffectiveMtime(fsys fs.FS, dir string) (time.Time, error) {
	// Stat the root without following a leaf symlink when fsys supports Lstat.
	var rootInfo fs.FileInfo
	var err error
	if lfs, ok := fsys.(fs.ReadLinkFS); ok {
		rootInfo, err = lfs.Lstat(dir)
		if err != nil {
			return time.Time{}, fmt.Errorf("walk dir %s: %w", dir, err)
		}
		if rootInfo.Mode()&fs.ModeSymlink != 0 {
			return time.Time{}, fmt.Errorf("walk dir %s: directory target is a symlink", dir)
		}
	} else {
		rootInfo, err = fs.Stat(fsys, dir)
		if err != nil {
			return time.Time{}, fmt.Errorf("walk dir %s: %w", dir, err)
		}
	}
	maxMtime := rootInfo.ModTime()
	if !rootInfo.IsDir() {
		return maxMtime, nil
	}

	// Descend into subdirectories before calling ent.Info so HashFS.ReadDir
	// refreshes each subdirectory's cached mtime via entry.updateDir without
	// calling fs.Stat per subdirectory (which fails on virtual subdirs).
	var walk func(d string) error
	walk = func(d string) error {
		ents, err := fs.ReadDir(fsys, d)
		if err != nil {
			return err
		}
		for _, ent := range ents {
			if ent.IsDir() {
				if err := walk(stdpath.Join(d, ent.Name())); err != nil {
					return err
				}
			}
			info, err := ent.Info()
			if err != nil {
				return err
			}
			if info.ModTime().After(maxMtime) {
				maxMtime = info.ModTime()
			}
		}
		return nil
	}
	if err := walk(dir); err != nil {
		return time.Time{}, fmt.Errorf("walk dir %s: %w", dir, err)
	}
	return maxMtime, nil
}

func appendSeq(ins []path.Path, iter func(func(path.Path) bool)) func(yield func(path.Path) bool) {
	// ins should be unique inputs.
	// iter (deps log) should also be unique inputs,
	// but input in iter may be duplicated with input in ins.
	seen := make(map[path.Path]bool, len(ins))
	return func(yield func(path.Path) bool) {
		for _, in := range ins {
			seen[in] = true
			if !yield(in) {
				return
			}
		}
		iter(func(in path.Path) bool {
			if seen[in] {
				return true
			}
			return yield(in)
		})
	}
}
