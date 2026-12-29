// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.
package build

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/google/subcommands"
	"github.com/landlock-lsm/go-landlock/landlock"
	ll "github.com/landlock-lsm/go-landlock/landlock/syscall"

	"go.chromium.org/build/siso/execute"
)

// errOutputUnderWorkspaceRoot is returned when a Landlock action declares an
// output directly under the workspace root, which would make the whole root
// writable.
var errOutputUnderWorkspaceRoot = errors.New(
	"output files cannot be directly under the workspace root, or " +
		"else the whole root would be made writable, " +
		"defeating the point of action sandboxing",
)

type landlockExecutor struct {
	innerExecutor        execute.Executor
	tool                 string
	defaultReadableDirs  []string
	defaultReadableFiles []string
	defaultWritableDirs  []string
}

var _ execute.Executor = (*landlockExecutor)(nil)

func newLandlockExecutor(executor execute.Executor, sandboxConfig map[string]string) *landlockExecutor {
	defaultReadableDirs := splitPaths(sandboxConfig["default_readable_dirs"])
	defaultReadableFiles := splitPaths(sandboxConfig["default_readable_files"])
	defaultWritableDirs := splitPaths(sandboxConfig["default_writable_dirs"])
	return &landlockExecutor{
		innerExecutor: executor,
		// Users can provide a custom tool to do the landlocking.
		// If not provided, siso will re-exec itself as the tool.
		// Using a custom tool can be faster due to siso's large size.
		tool:                 sandboxConfig["landlock_tool_path"],
		defaultReadableDirs:  defaultReadableDirs,
		defaultReadableFiles: defaultReadableFiles,
		defaultWritableDirs:  defaultWritableDirs,
	}
}

func splitPaths(s string) []string {
	paths := []string{}
	for _, p := range filepath.SplitList(s) {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths
}

func resolvePath(p, workspaceRoot string) string {
	if !filepath.IsAbs(p) && workspaceRoot != "" {
		return filepath.Join(workspaceRoot, p)
	}
	return p
}

func (l *landlockExecutor) Run(ctx context.Context, cmd *execute.Cmd) error {
	workspaceRoot := filepath.Clean(cmd.WorkspaceRoot)
	if !filepath.IsAbs(workspaceRoot) {
		return fmt.Errorf("workspace root is not an absolute path: %q", cmd.WorkspaceRoot)
	}

	// We allow full read/write access to any directory that contains an output
	// file. This is because it's a common pattern to create a $out.tmp file
	// in the same directory and read/write to it. Unfortunately this means that
	// some unrelated files in the same directory can be read/written by the
	// action, but this is the best we can do with landlock AFAICT.
	// We also can't read these directories and add denylist rules for all the
	// existing files in them because landlock starts with 0 permissions and
	// only supports adding permissions. Once they've been added they can't
	// be taken away again.
	allOutputs := cmd.AllOutputs()

	outputDirsWithSlash := make([]string, 0, len(allOutputs))
	for _, out := range allOutputs {
		d := filepath.Dir(out.String())
		// Outputs can be absolute or contain leading ".." (from build.ninja,
		// depfiles, or Starlark handlers), so resolve against workspaceRoot
		// and reject any directory at or above workspaceRoot.
		if isAncestor(resolvePath(d, workspaceRoot), workspaceRoot) {
			return fmt.Errorf("%w: %s", errOutputUnderWorkspaceRoot, out.String())
		}
		outputDirsWithSlash = append(outputDirsWithSlash, d+"/")
	}
	slices.Sort(outputDirsWithSlash)

	var outputDirs []string
	var lastAncestor string
	for _, d := range outputDirsWithSlash {
		if lastAncestor != "" && strings.HasPrefix(d, lastAncestor) {
			continue
		}
		lastAncestor = d
		if !filepath.IsAbs(d) {
			d = filepath.Join(workspaceRoot, d)
		} else {
			d = d[:len(d)-1]
		}
		outputDirs = append(outputDirs, d)
	}

	tmpdir := os.Getenv("TMPDIR")
	if tmpdir != "" {
		// The action resolves a relative TMPDIR against its physical working
		// directory, so follow symlinks in WorkDir before collapsing "..".
		if filepath.IsAbs(tmpdir) {
			tmpdir = filepath.Clean(tmpdir)
		} else {
			workDir := filepath.Join(workspaceRoot, string(cmd.WorkDir))
			if resolved, err := filepath.EvalSymlinks(workDir); err == nil {
				workDir = resolved
			}
			tmpdir = filepath.Join(workDir, tmpdir)
		}
		isWorkspaceAncestor := isAncestor(tmpdir, workspaceRoot)
		if !isWorkspaceAncestor {
			if resolvedRoot, err := filepath.EvalSymlinks(workspaceRoot); err == nil {
				isWorkspaceAncestor = isAncestor(tmpdir, resolvedRoot)
			}
		}
		if !slices.ContainsFunc(outputDirs, func(d string) bool {
			return isAncestor(d, tmpdir)
		}) && !isWorkspaceAncestor {
			outputDirs = append(outputDirs, tmpdir)
		}
	}
	// Even if TMPDIR is set, some actions don't respect it and use /tmp instead.
	if tmpdir != "/tmp" && !isAncestor("/tmp", workspaceRoot) {
		outputDirs = append(outputDirs, "/tmp")
	}

	for _, d := range l.defaultWritableDirs {
		outputDirs = append(outputDirs, resolvePath(d, workspaceRoot))
	}

	allInputs := cmd.AllInputs()
	roDirs := make([]string, 0, len(l.defaultReadableDirs)+len(allInputs))
	for _, d := range l.defaultReadableDirs {
		roDirs = append(roDirs, resolvePath(d, workspaceRoot))
	}
	roFiles := make([]string, 0, len(l.defaultReadableFiles)+len(allInputs))
	for _, f := range l.defaultReadableFiles {
		roFiles = append(roFiles, resolvePath(f, workspaceRoot))
	}
	for _, in := range allInputs {
		p := resolvePath(in.String(), workspaceRoot)
		info, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			// This shouldn't happen, but if it does, just
			// continue running the command and let it fail.
		} else if err != nil {
			return err
		} else if info.Mode()&fs.ModeSymlink != 0 {
			// Landlock never restricts access to readlink.
			// Don't add it as an roFile because landlock
			// will read through the link and give access to
			// the underlying file.
			// It would also cause a failure if we added
			// a dangling symlink to roFiles.
			// This requires rules to add dependencies on
			// both the symlink themselves and the targets
			// of the symlinks to be able to read the symlinks
			// properly, that's intentional.
			// The nsjail sandboxing works the same way.
		} else if info.Mode()&fs.ModeDir != 0 {
			roDirs = append(roDirs, p)
		} else {
			roFiles = append(roFiles, p)
		}
	}

	req := landlockRequest{
		// Some tools, like rustc, expect to be able to list a directory to find
		// input files. We allow reading all directories in the system to allow
		// this behavior, as we don't know how many parent directories up it's
		// going to start reading from.
		AllowGlobalReaddir: true,
		RODirs:             roDirs,
		ROFiles:            roFiles,
		RWDirs:             outputDirs,
		Args:               cmd.Args,
	}

	data, err := json.MarshalIndent(&req, "", "  ")
	if err != nil {
		return err
	}

	f, err := os.CreateTemp("", "landlock_config_*.json")
	if err != nil {
		return err
	}
	path := f.Name()
	if !filepath.IsAbs(path) {
		wd, err := os.Getwd()
		if err != nil {
			f.Close()
			os.Remove(path)
			return err
		}
		// Prefix wd without filepath.Join/Clean so a relative TMPDIR with
		// ".." after a symlink still resolves to the file CreateTemp opened.
		if strings.HasSuffix(wd, string(os.PathSeparator)) {
			path = wd + path
		} else {
			path = wd + string(os.PathSeparator) + path
		}
	}

	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return err
	}

	var args []string
	if l.tool == "" {
		sisoBin, err := os.Executable()
		if err != nil {
			os.Remove(path)
			return err
		}
		args = []string{sisoBin, "landlock", path}
	} else {
		args = []string{l.tool, path}
	}

	cmd.StdoutWriter()
	cmd.StderrWriter()
	newCmd := &execute.Cmd{}
	*newCmd = *cmd
	newCmd.Args = args
	slog.InfoContext(ctx, "run landlock", "args", newCmd.Args)
	err = l.innerExecutor.Run(ctx, newCmd)
	cmd.SetActionResult(newCmd.ActionResult())
	if err != nil {
		return fmt.Errorf("failed to run landlocked command with config %s: %w", path, err)
	}
	if err := os.Remove(path); err != nil {
		slog.WarnContext(ctx, "failed to remove landlock config", "path", path, "err", err)
	}
	return nil
}

type landlockRequest struct {
	AllowGlobalReaddir bool
	RODirs             []string
	RWDirs             []string
	ROFiles            []string
	Args               []string
}

// Cmd returns the Command for the `landlock` subcommand,
// which accepts a json file of type landlockRequest and runs
// a subcommand under the given landlock restrictions.
func LandlockCmd() *LandLockCommand {
	return &LandLockCommand{}
}

type LandLockCommand struct{}

var _ subcommands.Command = (*LandLockCommand)(nil)

func (l *LandLockCommand) Execute(ctx context.Context, f *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	if len(f.Args()) != 1 {
		fmt.Fprintf(os.Stderr, "Expected exactly 1 argument, got %d\n", len(f.Args()))
		return subcommands.ExitFailure
	}
	data, err := os.ReadFile(f.Arg(0))
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to read %s: %s\n", f.Arg(0), err)
		return subcommands.ExitFailure
	}
	var req landlockRequest
	if err := json.Unmarshal(data, &req); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to unmarshal %s: %s\n", f.Arg(0), err)
		return subcommands.ExitFailure
	}

	rules := make([]landlock.Rule, 0, 4)
	if req.AllowGlobalReaddir {
		rules = append(rules, landlock.PathAccess(ll.AccessFSReadDir, "/"))
	}
	rules = append(rules, landlock.RODirs(req.RODirs...))
	rules = append(rules, landlock.ROFiles(req.ROFiles...))
	rules = append(rules, landlock.RWDirs(req.RWDirs...).WithRefer())

	if err := landlock.V5.RestrictPaths(rules...); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to enable landlock: %s\n", err)
		return subcommands.ExitFailure
	}

	c := exec.Command(req.Args[0], req.Args[1:]...)
	c.Stdin = os.Stdin
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr
	if err := c.Run(); err != nil {
		if exitError, ok := errors.AsType[*exec.ExitError](err); ok {
			if ws, ok := exitError.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				return subcommands.ExitStatus(128 + int(ws.Signal()))
			}
			return subcommands.ExitStatus(exitError.ExitCode())
		}
		fmt.Fprintf(os.Stderr, "Failed to execute command %s: %s\n", strings.Join(req.Args, " "), err)
		return subcommands.ExitFailure
	}

	return subcommands.ExitSuccess
}

func (l *LandLockCommand) Name() string {
	return "landlock"
}

func (l *LandLockCommand) SetFlags(*flag.FlagSet) {
	// no flags, just 1 positional argument
}

func (l *LandLockCommand) Synopsis() string {
	return "runs a command with landlock"
}

func (l *LandLockCommand) Usage() string {
	return "landlock <config json>\n"
}

// isAncestor returns true if p1 is an ancestor of p2.
// Identical directories are considered ancestors.
// Requires that both p1 and p2 are absolute, clean paths.
func isAncestor(p1, p2 string) bool {
	rel, err := filepath.Rel(p1, p2)
	if err != nil {
		return false
	}
	return filepath.IsLocal(rel)
}
