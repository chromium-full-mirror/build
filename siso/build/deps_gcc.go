// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/o11y/trace"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
	"go.chromium.org/build/siso/scandeps"
	"go.chromium.org/build/siso/toolsupport/gccutil"
	"go.chromium.org/build/siso/toolsupport/makeutil"
	"go.chromium.org/build/siso/toolsupport/scandepsparams"
)

type depsGCC struct {
	// for unittest
	treeInput func(context.Context, string) (merkletree.TreeEntry, error)
}

func (gcc depsGCC) fixCmdInputs(ctx context.Context, b *Builder, cmd *execute.Cmd) ([]string, error) {
	params, err := gccutil.ExtractScanDepsParams(ctx, cmd.Args, cmd.Env, b.hashFS.FileSystem(ctx, filepath.Join(cmd.WorkspaceRoot, string(cmd.WorkDir))))
	if err != nil {
		return nil, err
	}
	for i := range params.Files {
		params.Files[i] = b.path.MaybeFromRelative(ctx, params.Files[i])
	}
	for i := range params.Dirs {
		params.Dirs[i] = b.path.MaybeFromRelative(ctx, params.Dirs[i])
	}
	for i := range params.QuoteDirs {
		params.QuoteDirs[i] = b.path.MaybeFromRelative(ctx, params.QuoteDirs[i])
	}
	for i := range params.Frameworks {
		params.Frameworks[i] = b.path.MaybeFromRelative(ctx, params.Frameworks[i])
	}
	for i := range params.Sysroots {
		params.Sysroots[i] = b.path.MaybeFromRelative(ctx, params.Sysroots[i])
	}
	var inputs []string
	if len(params.Sources) == 0 {
		// If ExtractScanDepsParams doesn't return Sources, such action uses inputs from ninja build file directly, as the action doesn't need include scanning.
		// e.g. clang modules, rust and etc.
		inputs = path.Strings(cmd.Inputs)
	}
	// include files detected by command line. i.e. sanitaizer ignore lists.
	// These would not be in depsfile, different from Sources.
	inputs = append(inputs, params.Files...)
	// include directories must be included, even if no include files there.
	// without the dirs, it may fail for `#include "../config.h"`
	inputs = append(inputs, params.Dirs...)
	inputs = append(inputs, params.QuoteDirs...)
	// also frameworks include dirs.
	inputs = append(inputs, params.Frameworks...)
	// sysroot directory must be included, even if no include files there.
	// or error with
	// clang++: error: no such sysroot directory: ...
	// [-Werror, -Wmissing-sysroot]
	inputs = append(inputs, params.Sysroots...)
	inputs = b.expandInputs(ctx, inputs)

	fn := func(ctx context.Context, dir string) (merkletree.TreeEntry, error) {
		return b.treeInput(ctx, dir, ":headers", nil, cmd.RemoteInputs)
	}
	if gcc.treeInput != nil {
		fn = gcc.treeInput
	}
	precomputedDirs := make([]string, 0, len(params.Sysroots)+len(params.Frameworks))
	precomputedDirs = append(precomputedDirs, params.Sysroots...)
	precomputedDirs = append(precomputedDirs, params.Frameworks...)
	treeEntries, err := treeInputs(ctx, fn, precomputedDirs, append(params.Dirs, params.QuoteDirs...))
	if err != nil {
		return nil, err
	}
	cmd.TreeInputs = append(cmd.TreeInputs, treeEntries...)
	return inputs, nil
}

// TODO: crbug.com/502431091 - Specify dwo as output in Ninja file.
func (depsGCC) fixForSplitDwarf(ctx context.Context, cmd *execute.Cmd) {
	hasSplitDwarf := slices.Contains(cmd.Args, "-gsplit-dwarf")
	if !hasSplitDwarf {
		return
	}
	dwo := ""
	for _, out := range cmd.Outputs {
		if before, ok := strings.CutSuffix(string(out), ".o"); ok { // TODO: or ".obj" for win?
			dwo = before + ".dwo"
			continue
		}
	}
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.LogAttrs(ctx, slog.LevelDebug, "add dwo output", slog.String("dwo", dwo))
	}
	cmd.Outputs = uniquePathFiles(cmd.Outputs, []path.Path{path.New(dwo)})
}

func (depsGCC) DepsAfterRun(ctx context.Context, b *Builder, step *Step) (_ []string, err error) {
	ctx, span := trace.NewSpan(ctx, "gcc-deps")
	defer span.Close(nil)
	if step.cmd.Deps != "gcc" {
		return nil, fmt.Errorf("gcc-deps; unexpected deps=%q %s", step.cmd.Deps, step)
	}
	buf, release, err := b.hashFS.ReadFilePooled(ctx, step.cmd.WorkspaceRoot, step.cmd.Depfile)
	if err != nil {
		return nil, fmt.Errorf("gcc-deps: failed to get depfile %q of %s: %w", step.cmd.Depfile, step, err)
	}
	span.SetAttr("depfile", step.cmd.Depfile)
	span.SetAttr("deps-file-size", len(buf))

	_, dspan := trace.NewSpan(ctx, "parse-deps")
	deps, err := makeutil.ParseDeps(ctx, buf)
	release()
	if err != nil {
		return nil, DepsError{Err: fmt.Errorf("gcc-deps: failed to parse depfile %q: %w", step.cmd.Depfile, err)}
	}
	err = checkDeps(ctx, b, step, deps)
	if err != nil {
		return nil, fmt.Errorf("error in GCC deps check with depfile %q: %w", step.cmd.Depfile, err)
	}
	dspan.SetAttr("deps", len(deps))
	dspan.Close(nil)
	return deps, nil
}

func (gcc depsGCC) DepsCmd(ctx context.Context, b *Builder, step *Step) ([]path.Path, error) {
	depsIns, err := gcc.depsInputs(ctx, b, step)
	if err != nil {
		return nil, err
	}
	if step.def.Binding("use_remote_exec_wrapper") == "" && b.reapiclient != nil {
		// no need to upload precomputed subtree in inputs
		// when remote exec wrapper is used or not using reapi.
		// b/283867642
		inputs, err := gcc.fixCmdInputs(ctx, b, step.cmd)
		if err != nil {
			return nil, err
		}
		depsIns = append(depsIns, inputs...)
	}
	gcc.fixForSplitDwarf(ctx, step.cmd)
	return path.Paths(depsIns), err
}

func (gcc depsGCC) depsInputs(ctx context.Context, b *Builder, step *Step) ([]string, error) {
	ins, err := gcc.scandeps(ctx, b, step)
	if errors.Is(err, scandeps.ErrRequireClangScandeps) {
		slog.WarnContext(ctx, "use clang scandeps", "err", err)
		step.metrics.ClangScandeps = true
		ins, err = gcc.scandepsByClang(ctx, b, step)
	}
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		step.metrics.ScandepsErr = true
		return nil, err
	}
	return ins, nil
}

func (depsGCC) scandeps(ctx context.Context, b *Builder, step *Step) ([]string, error) {
	var ins []string
	var noSources bool
	err := b.scanDepsSema.Do(ctx, step.weight, func(ctx context.Context) error {
		debug := step.def.Binding("debug") == "true"
		v1 := slog.Default().Enabled(ctx, slog.LevelDebug)
		logLevel := slog.LevelDebug
		if debug {
			logLevel = slog.LevelInfo
		}
		ctx, span := b.scandepsStarted(ctx, step)
		defer span.Close(nil)
		params, err := gccutil.ExtractScanDepsParams(ctx, step.cmd.Args, step.cmd.Env, b.hashFS.FileSystem(ctx, filepath.Join(step.cmd.WorkspaceRoot, string(step.cmd.WorkDir))))
		if err != nil {
			return err
		}
		if len(params.Sources) == 0 {
			// If ExtractScanDepsParams doesn't return Sources, such action uses inputs from ninja build file directly, as the action doesn't need include scanning.
			// e.g. clang modules, rust and etc.
			noSources = true
			if v1 || debug {
				slog.LogAttrs(ctx, logLevel, "no source extracted")
			}
			return nil
		}

		timeout := step.cmd.Timeout
		if !b.localFallbackEnabled(step) {
			// no-fallback has longer timeout for scandeps
			timeout = 2 * timeout
		}
		req, workspaceRoot, err := CreateScanDepsRequestGCC(ctx, b.path, params, step.cmd.Platform, step.cmd.UseSystemInput, timeout)
		if err != nil {
			return err
		}
		if v1 || debug {
			buf, berr := json.Marshal(req)
			if berr != nil {
				return berr
			}
			slog.LogAttrs(ctx, logLevel, "scandeps req", slog.String("req", string(buf)))
		}
		started := time.Now()
		scanResults, err := scanReachable(ctx, b, step, workspaceRoot, req)
		if err == nil {
			ins = path.Strings(scanResults)
		}
		if v1 || debug {
			slog.LogAttrs(ctx, logLevel, "scandeps result",
				slog.Int("inputs", len(ins)),
				slog.Duration("elapsed", time.Since(started)),
				slog.Any("err", err))
		}
		if err != nil {
			buf, berr := json.Marshal(req)
			slog.WarnContext(ctx, "scandeps failed", "req", string(buf), "marshal_err", berr, "err", err)
			return err
		}
		ins = append(ins, params.Files...)
		if workspaceRoot != b.path.WorkspaceRoot {
			// make ins[i] full absolute paths.
			for i := range ins {
				ins[i] = filepath.Join(workspaceRoot, ins[i])
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if noSources {
		// fixCmdInputs reads the step's own inputs.
		ensureExpanded(ctx, b, step)
	}
	for i := range ins {
		ins[i] = b.path.Intern(ins[i])
	}
	return ins, nil
}

func (gcc depsGCC) scandepsByClang(ctx context.Context, b *Builder, step *Step) ([]string, error) {
	expanded := ensureExpanded(ctx, b, step)
	cwd := b.path.AbsBase()
	err := b.prepareLocalInputs(ctx, step, expanded)
	if err != nil {
		return nil, fmt.Errorf("prepare for gcc deps: %w", err)
	}
	dargs, err := gccutil.DepsArgs(step.cmd.Args)
	if err != nil {
		return nil, err
	}
	ins, err := gccutil.Deps(ctx, dargs, nil, cwd)
	if err != nil {
		return nil, err
	}
	var inputs []string
	for _, in := range ins {
		// TODO: need to preserve intermediate dirs
		// e.g.
		//  /usr/local/google/home/ukai/src/chromium/src/native_client/toolchain/linux_x86/nacl_x86_glibc/bin/../lib/gcc/x86_64-nacl/4.4.3/../../../../x86_64-nacl/include/stdint.h
		inpath := b.path.MaybeFromRelative(ctx, in)
		fi, err := b.hashFS.Stat(ctx, b.path.WorkspaceRoot, path.New(inpath))
		if err != nil {
			slog.WarnContext(ctx, "missing input", "path", inpath, "err", err)
			continue
		}
		inputs = append(inputs, inpath)
		if target := fi.Target(); target != "" {
			// checks all intermediate symlink dirs if leaf is symlink.
			inputs = append(inputs, gcc.expandSymlinkDirs(ctx, b, inpath)...)
		}
	}
	sort.Strings(inputs)
	return inputs, nil
}

func (depsGCC) expandSymlinkDirs(ctx context.Context, b *Builder, inpath string) []string {
	fsys := b.hashFS.FileSystem(ctx, b.path.WorkspaceRoot)
	return fsys.ExpandSymlinks(inpath)
}

func CreateScanDepsRequestGCC(ctx context.Context, p *Path, params scandepsparams.ScanDepsParams, platform map[string]string, allowExternals bool, timeout time.Duration) (scandeps.Request, string, error) {
	// externals stores non local paths.
	// usually error, but can be used for scandeps for cros chroot case.
	var externals []string
	canonicalize := func(s string) path.Path {
		pp := path.New(p.MaybeFromRelative(ctx, s))
		if !filepath.IsLocal(string(pp)) {
			externals = append(externals, string(pp))
		}
		return pp
	}
	canonicalizeAll := func(ss []string) []path.Path {
		ps := make([]path.Path, len(ss))
		for i, s := range ss {
			ps[i] = canonicalize(s)
		}
		return ps
	}
	sources := canonicalizeAll(params.Sources)
	includes := canonicalizeAll(params.Includes)
	// Also canonicalize Files for the caller (used outside the Request).
	for i, s := range params.Files {
		params.Files[i] = string(canonicalize(s))
	}
	dirs := canonicalizeAll(params.Dirs)
	quoteDirs := canonicalizeAll(params.QuoteDirs)
	frameworks := canonicalizeAll(params.Frameworks)
	sysroots := canonicalizeAll(params.Sysroots)

	workspaceRoot := p.WorkspaceRoot
	if len(externals) > 0 && !allowExternals {
		// If allowExternals is true, use workspaceRoot as is.
		// If checkRemoteChroot is true (e.g. gcc) and it is remote chroot (container image),
		// use "/" as workspaceRoot and convert paths to be relative to "/".
		// Otherwise, return error.
		isRemoteChroot := false
		if _, ok := platform["dockerChrootPath"]; ok {
			isRemoteChroot = true
		}

		if !isRemoteChroot {
			v := externals[:min(len(externals), 5)]
			return scandeps.Request{}, "", fmt.Errorf("%w %d %q...: platform=%q", errNotInsideWorkspace, len(externals), v, platform)
		}
		// Convert paths from relative to workspace to relative to /
		// e.g.
		//  workspaceRoot: /path/to/chromium/src
		//     path:  ../../../../usr/include
		// ->
		//  workspaceRoot: /
		//     path:  usr/include
		workspaceRoot = "/"
		rebaseToSystemRoot := func(pp path.Path) path.Path {
			return path.FromClean(filepath.Join(p.WorkspaceRoot, string(pp))[1:])
		}
		rebaseAll := func(ps []path.Path) {
			for i, pp := range ps {
				ps[i] = rebaseToSystemRoot(pp)
			}
		}
		rebaseAll(sources)
		rebaseAll(includes)
		for i, s := range params.Files {
			params.Files[i] = string(rebaseToSystemRoot(path.FromClean(s)))
		}
		rebaseAll(dirs)
		rebaseAll(quoteDirs)
		rebaseAll(frameworks)
		rebaseAll(sysroots)
	}

	req := scandeps.Request{
		Defines:    params.Defines,
		Sources:    sources,
		Includes:   includes,
		Dirs:       dirs,
		QuoteDirs:  quoteDirs,
		Frameworks: frameworks,
		Sysroots:   sysroots,
		Timeout:    timeout,
	}
	return req, workspaceRoot, nil
}

func (depsGCC) DepsClean(ctx context.Context, b *Builder, step *Step, err error) {
	// don't remove depfile if it is used as output.
	if slices.Contains(step.cmd.Outputs, step.cmd.Depfile) {
		return
	}
	if err != nil {
		slog.WarnContext(ctx, "preserve depfile", "depfile", step.cmd.Depfile, "err", err)
		return
	}
	if !b.keepDepfile {
		b.hashFS.Remove(ctx, step.cmd.WorkspaceRoot, step.cmd.Depfile)
	}
	b.hashFS.Flush(ctx, step.cmd.WorkspaceRoot, []path.Path{step.cmd.Depfile})
}
