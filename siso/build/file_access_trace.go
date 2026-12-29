// Copyright 2025 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	stdpath "path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/execute/localexec"
	"go.chromium.org/build/siso/o11y/trace"
	"go.chromium.org/build/siso/path"
)

type fileTraceExecutor struct {
	b               *Builder
	executor        execute.Executor
	inputs, outputs []string
}

func newFileTraceExecutor(ctx context.Context, b *Builder, executor execute.Executor) (*fileTraceExecutor, error) {
	if !localexec.TapAvailable(ctx) {
		return nil, errors.New("siso-tap is not available: put siso-tap on PATH or set SISO_TAP_COMMAND")
	}
	return &fileTraceExecutor{
		b:        b,
		executor: executor,
	}, nil
}

func (f *fileTraceExecutor) Run(ctx context.Context, cmd *execute.Cmd) error {
	cmd.Tap = true
	err := f.executor.Run(ctx, cmd)
	if err != nil {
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
	fsys := f.b.hashFS.FileSystem(ctx, f.b.path.WorkspaceRoot)
	var inputs []string
	for _, in := range tapData.Reads {
		rel, err := filepath.Rel(f.b.path.WorkspaceRoot, in)
		if err != nil || !filepath.IsLocal(rel) {
			inputs = append(inputs, in)
			continue
		}
		rel = filepath.ToSlash(rel)
		if _, err := fsys.StatIfExists(rel); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		for _, p := range fsys.ExpandSymlinks(rel) {
			inputs = append(inputs, filepath.Join(f.b.path.WorkspaceRoot, p))
		}
	}
	sort.Strings(inputs)
	f.inputs = slices.Compact(inputs)
	f.outputs = tapData.Writes
	return nil
}

func (f *fileTraceExecutor) logLocalExec(ctx context.Context, step *Step, dur time.Duration) error {
	err := f.checkTrace(ctx, step, dur)
	if err != nil {
		slog.WarnContext(ctx, "failed to check trace", "err", err)
	}
	return err
}

// TODO(b/276390237): Provide user friendly build dependency errors caught by file trace

// checkTrace checks step's inputs/outputs and file access check.
//
//   - pure:true/* -  step has rule and marked as pure
//
//   - pure:false/* - step has no rule nor marked as pure
//
//   - pure:*/true - step's inputs/outputs matches the file access.
//
//   - pure:*/can-be-true - step's inputs/outputs cover the file access.
//     i.e. step's inputs has extra files than file access.
//
//   - pure:*/false - step's inputs/outputs don't cover the file access
//     i.e. file access has extra files more than step's inputs/outputs.
//
// It will return error if pure:true/false case, except
//
// - for deps=gcc/msvc, we believe deps is correct by `clang -M` so never return error.
// - if `keeps-going-impure` experiment flag is set, not return error.
func (f *fileTraceExecutor) checkTrace(ctx context.Context, step *Step, dur time.Duration) error {
	ctx, span := trace.NewSpan(ctx, "check-trace")
	defer span.Close(nil)
	b := f.b
	command := step.def.Binding("command")
	if len(command) > 256 {
		command = command[:256] + "..."
	}
	// TODO: collect files in precomputed trees too.
	allInputs := b.hashFS.FileSystem(ctx, b.path.WorkspaceRoot).ExpandInputs(path.Strings(step.cmd.AllInputs()))
	allOutputs := path.Strings(step.cmd.AllOutputs())
	output := string(step.cmd.PrimaryOutput)
	var inouts []string
	if step.cmd.Restat {
		inouts = allOutputs
		allOutputs = nil
	}
	inadds, indels, inplatforms, inerrs := filesDiff(ctx, b, allInputs, inouts, f.inputs, step.def.Binding("ignore_extra_input_pattern"))
	outadds, outdels, outplatforms, outerrs := filesDiff(ctx, b, allOutputs, inouts, f.outputs, step.def.Binding("ignore_extra_output_pattern"))
	slog.InfoContext(ctx, "check-trace",
		"inputs", len(allInputs),
		"inouts", len(inouts),
		"traced_inputs", len(f.inputs),
		"in_adds", len(inadds),
		"in_dels", len(indels),
		"in_platforms", len(inplatforms),
		"outputs", len(allOutputs),
		"traced_outputs", len(f.outputs),
		"out_adds", len(outadds),
		"out_dels", len(outdels),
		"out_platforms", len(outplatforms))

	if len(inerrs) > 0 {
		slog.WarnContext(ctx, "check-trace input errors", "inerrs", inerrs)
	}
	if len(outerrs) > 0 {
		slog.WarnContext(ctx, "check-trace output errors", "outerrs", outerrs)
	}
	v1 := slog.Default().Enabled(ctx, slog.LevelDebug)
	if len(inadds) == 0 && len(indels) == 0 && len(inerrs) == 0 &&
		len(outadds) == 0 && len(outdels) == 0 && len(outerrs) == 0 {
		slog.InfoContext(ctx, "trace-diff pure")
		if v1 {
			slog.LogAttrs(ctx, slog.LevelDebug, "trace-diff-platform",
				slog.String("step", step.String()),
				slog.Any("inputs", inplatforms),
				slog.Any("outputs", outplatforms))
		}
		var buf bytes.Buffer
		fmt.Fprintf(&buf, `cmd: %s pure:%t/true restat:%t %s
action: %s %s
command: %s %d
in:%d in/out:%d out:%d
inerr:%d outerr:%d

`,
			step, step.cmd.Pure, step.cmd.Restat, dur,
			step.cmd.ActionName, output,
			command, dur.Milliseconds(),
			len(allInputs), len(inouts), len(allOutputs),
			len(inerrs), len(outerrs))
		b.localexecLogWriter.Write(buf.Bytes())
		return nil
	}

	if len(inadds) == 0 && len(inerrs) == 0 &&
		len(outadds) == 0 && len(outerrs) == 0 {
		slog.InfoContext(ctx, "trace-diff can-be-pure")
		if v1 {
			slog.LogAttrs(ctx, slog.LevelDebug, "trace-diff",
				slog.String("step", step.String()),
				slog.Any("in_dels", indels),
				slog.Any("out_dels", outdels))
			slog.LogAttrs(ctx, slog.LevelDebug, "trace-diff-platform",
				slog.String("step", step.String()),
				slog.Any("inputs", inplatforms),
				slog.Any("outputs", outplatforms))
		}

		var buf bytes.Buffer
		fmt.Fprintf(&buf, `cmd: %s pure:%t/can-be-true restat:%t %s
action: %s %s
command: %s %d
in:%d in/out:%d out:%d
inputs:
-%s
outputs:
-%s

`,
			step, step.cmd.Pure, step.cmd.Restat, dur,
			step.cmd.ActionName, output,
			command, dur.Milliseconds(),
			len(allInputs), len(inouts), len(allOutputs),
			strings.Join(indels, "\n-"),
			strings.Join(outdels, "\n-"))
		b.localexecLogWriter.Write(buf.Bytes())
		return nil
	}
	slog.InfoContext(ctx, "trace-diff impure")
	if v1 {
		slog.LogAttrs(ctx, slog.LevelDebug, "trace-diff",
			slog.String("step", step.String()),
			slog.Any("in_adds", inadds),
			slog.Any("in_dels", indels),
			slog.Any("in_errs", inerrs),
			slog.Any("out_adds", outadds),
			slog.Any("out_dels", outdels),
			slog.Any("out_errs", outerrs))
		slog.LogAttrs(ctx, slog.LevelDebug, "trace-diff-platform",
			slog.String("step", step.String()),
			slog.Any("inputs", inplatforms),
			slog.Any("outputs", outplatforms))
	}

	ruleBuf := step.def.RuleFix(ctx, inadds, outadds)

	var buf bytes.Buffer
	fmt.Fprintf(&buf, `cmd: %s pure:%t/false restat:%t %s
action: %s %s
command: %s %d
in:%d in/out:%d out:%d
inerr:%d outerr:%d
inputs:
+%s
-%s
outputs:
+%s
-%s
toolchainInfo:
%s
allInputs:
 %s

`,
		step, step.cmd.Pure, step.cmd.Restat, dur,
		step.cmd.ActionName, output,
		command, dur.Milliseconds(),
		len(allInputs), len(inouts), len(allOutputs),
		len(inerrs), len(outerrs),
		strings.Join(inadds, "\n+"),
		strings.Join(indels, "\n-"),
		strings.Join(outadds, "\n+"),
		strings.Join(outdels, "\n-"),
		ruleBuf,
		strings.Join(allInputs, "\n "))
	b.localexecLogWriter.Write(buf.Bytes())
	if step.cmd.Pure {
		slog.WarnContext(ctx, "impure cmd marked as pure", "deps", step.cmd.Deps)
		return depsImpureCheck(step, command)
	}
	return nil
}

func filesDiff(ctx context.Context, b *Builder, x, opts, y []string, ignorePattern string) (adds, dels, platforms, errs []string) {
	type state int
	const (
		stateRequired state = iota
		stateOptional
		stateDetected
		stateUsed
	)
	seen := make(map[string]state)
	// Strip trailing slashes so declared dir targets match the trace's
	// slash-free relative paths and the directory-coverage walk below.
	for _, s := range x {
		seen[strings.TrimSuffix(s, "/")] = stateRequired
	}
	for _, s := range opts {
		seen[strings.TrimSuffix(s, "/")] = stateOptional
	}
	var ignoreRE *regexp.Regexp
	if ignorePattern != "" {
		var err error
		ignoreRE, err = regexp.Compile(ignorePattern)
		if err != nil {
			slog.WarnContext(ctx, "bad ignore pattern", "pattern", ignorePattern, "err", err)
		}
	}
	v1 := slog.Default().Enabled(ctx, slog.LevelDebug)
	for _, pathname := range y {
		if pathname == "" || pathname == "." {
			continue
		}
		if strings.HasPrefix(pathname, "/proc/") || strings.HasPrefix(pathname, "/dev/") {
			continue
		}
		if strings.Contains(pathname, "/__pycache__/") {
			continue
		}
		if strings.HasSuffix(pathname, ".pyc") {
			continue
		}
		if strings.HasSuffix(pathname, ".cache") && strings.Contains(pathname, "__jinja2_") {
			continue
		}
		if strings.Contains(pathname, ".siso") || (strings.Contains(pathname, "siso.") && strings.Contains(pathname, "INFO")) {
			continue
		}
		if ignoreRE != nil && ignoreRE.MatchString(pathname) {
			continue
		}
		name := pathname
		pathname = b.path.AbsFromRelative(pathname)
		relname, err := filepath.Rel(b.path.WorkspaceRoot, pathname)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: rel %v", name, err))
			continue
		}
		if !filepath.IsLocal(relname) {
			platforms = append(platforms, pathname)
			continue
		}
		// filepath.Rel yields OS-native separators, but declared targets and
		// hashfs keys are forward-slash; normalize so the lookup and the
		// directory-coverage walk below match on Windows.
		relname = filepath.ToSlash(relname)
		if _, ok := seen[relname]; ok {
			seen[relname] = stateDetected
			continue
		}
		// A traced file under a declared directory artifact is expected, not
		// an extra (the dir is declared as a unit). Mark the covering
		// directory detected and skip the file.
		if covered := func() bool {
			for d := path.New(relname).Dir(); d != "." && d != "/"; d = d.Dir() {
				s, ok := seen[string(d)]
				if !ok {
					continue
				}
				if s == stateRequired || s == stateOptional {
					seen[string(d)] = stateDetected
				}
				return true
			}
			return false
		}(); covered {
			continue
		}
		fi, err := b.hashFS.Stat(ctx, b.path.WorkspaceRoot, path.New(relname))
		if errors.Is(err, os.ErrNotExist) {
			if v1 {
				slog.LogAttrs(ctx, slog.LevelDebug, "trace stat missing", slog.String("path", name), slog.Any("err", err))
			}
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: stat %v", name, err))
			continue
		}
		if fi.IsDir() {
			continue
		}
		adds = append(adds, relname)
		seen[relname] = stateUsed
		if target := fi.Target(); target != "" {
			target := stdpath.Join(stdpath.Dir(relname), filepath.ToSlash(target))
			s, ok := seen[target]
			if ok {
				if s == stateRequired {
					seen[target] = stateDetected
				}
				continue
			}
			seen[target] = stateUsed
			adds = append(adds, target)
		}
	}
	for name, s := range seen {
		if s == stateRequired {
			dels = append(dels, name)
		}
	}
	sort.Strings(dels)
	return uniqueFiles(adds), uniqueFiles(dels), uniqueFiles(platforms), errs
}

func depsImpureCheck(step *Step, command string) error {
	// deps="gcc","msvc" doesn't use file access. new *.d will have correct deps.
	switch step.cmd.Deps {
	case "gcc", "msvc":
		return nil
	default:
		if experiments.Enabled("keep-going-impure", "impure cmd %s %s %s marked as pure", step, step.cmd.ActionName, command) {
			return nil
		}
	}
	return fmt.Errorf("impure cmd %s %s %s marked as pure", step, step.cmd.ActionName, command)
}
