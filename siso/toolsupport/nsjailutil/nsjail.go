// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package nsjailutil provides utilities for nsjail.
package nsjailutil

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/siso/path"
	pb "go.chromium.org/build/siso/toolsupport/nsjailutil/proto"
)

// NSJail manages nsjail environment.
type NSJail struct {
	exePath       string
	workspaceRoot string
	dir           string
	config        *pb.NsJailConfig
}

// Request is a request for nsjail.
type Request struct {
	// nsjail binary path.
	ExePath string `json:"nsjail_path"`

	// nsjail temporary scratch dir.
	JailRootDir string `json:"root_dir"`

	// absolute paths. e.g. /bin
	PublicDirs []string `json:"public_dirs,omitempty"`

	// absolute paths. e.g. /etc/passwd
	PublicFiles []string `json:"public_files,omitempty"`

	// absolute paths. e.g. /dev
	WritableDirs []string `json:"writable_dirs,omitempty"`

	WorkspaceRoot string `json:"workspace_root"`    // absolute path to workspace root
	WorkDir       string `json:"workdir,omitempty"` // working dir, relative to WorkspaceRoot

	// relative to workspace.
	Inputs []string `json:"inputs"`

	// relative to workspace, or absolute path. read/write.
	OutDir string `json:"out_dir"`

	// relative to workspace, or absolute path
	Outputs []string `json:"outputs"`

	// Restat mode.
	Restat bool
}

const (
	// always uses execRootInSandbox for exec root
	// to detect unexpected usage of the absolute path
	// in the action.
	// TODO: no need to support input_root_absolute_path case?
	execRootInSandbox = "/src"
)

// New creates nsjail environment with req from fsys at root dir.
func New(ctx context.Context, fsys fs.FS, req Request) (_ *NSJail, err error) {
	jail := &NSJail{
		config: &pb.NsJailConfig{},
	}
	defer func() {
		if err != nil && jail != nil && jail.dir != "" {
			os.RemoveAll(jail.dir)
		}
	}()
	jail.exePath, err = exec.LookPath(req.ExePath)
	if err != nil {
		return nil, err
	}
	jail.workspaceRoot = req.WorkspaceRoot
	if !filepath.IsAbs(req.JailRootDir) {
		return nil, fmt.Errorf("root_dir is not absolute path: %q", req.JailRootDir)
	}
	if !filepath.IsAbs(req.WorkspaceRoot) {
		return nil, fmt.Errorf("workspace root is not absolute path: %q", req.WorkspaceRoot)
	}
	if filepath.IsAbs(req.WorkDir) {
		return nil, fmt.Errorf("ninja dir is not relative path: %q", req.WorkDir)
	}
	fsys, err = fs.Sub(fsys, strings.TrimPrefix(req.WorkspaceRoot, "/"))
	if err != nil {
		return nil, err
	}
	jail.dir, err = os.MkdirTemp(req.JailRootDir, "nsjail.*")
	if err != nil {
		return nil, err
	}
	for _, output := range req.Outputs {
		if filepath.IsAbs(output) {
			return nil, fmt.Errorf("output is absolute path: %q", output)
		}
		outputPathInSandbox := filepath.Join(execRootInSandbox, output)
		err := os.MkdirAll(filepath.Dir(filepath.Join(jail.dir, outputPathInSandbox)), 0755)
		if err != nil {
			return nil, err
		}
	}
	// equivalent to -q, for quiet execution
	jail.config.LogLevel = pb.LogLevel_WARNING.Enum()
	// disable all rlimits, default to limits set by parent.
	jail.config.DisableRl = new(true)
	// nsjail has a 10 minute time limit by default, disable it.
	jail.config.TimeLimit = proto.Uint32(0)

	jail.config.Cwd = new(filepath.Join(execRootInSandbox, req.WorkDir))
	// TODO: better environment variable sandboxing
	jail.config.KeepEnv = new(true)

	// Some build systems (android) set TMPDIR to a folder in their
	// output directory to avoid memory costs of using /tmp. The absolute
	// path to that folder won't work when in the jail due to the remounting
	// to /src. Since we mount a dedicated folder to /tmp anyways, rewrite
	// TMPDIR to point to it.
	// TODO: Consider adding customizable env vars in the ninja file.
	jail.config.Envar = append(jail.config.Envar, "TMPDIR=/tmp")

	if paths := os.Getenv("SISO_NSJAIL_PUBLIC_DIRS"); paths != "" {
		seen := make(map[string]bool)
		for _, path := range filepath.SplitList(paths) {
			if !filepath.IsAbs(path) {
				path = filepath.Join(req.WorkspaceRoot, req.WorkDir, path)
			}
			if seen[path] {
				continue
			}
			seen[path] = true
			req.PublicDirs = append(req.PublicDirs, path)
		}
	}
	for _, dir := range req.PublicDirs {
		jail.config.Mount = append(jail.config.Mount, &pb.MountPt{
			Src:    new(dir),
			Dst:    new(dir),
			IsBind: new(true),
			IsDir:  new(true),
		})
	}
	for _, file := range req.PublicFiles {
		jail.config.Mount = append(jail.config.Mount, &pb.MountPt{
			Src:    new(file),
			Dst:    new(file),
			IsBind: new(true),
			IsDir:  new(false),
		})
	}
	for _, dir := range req.WritableDirs {
		jail.config.Mount = append(jail.config.Mount, &pb.MountPt{
			Src:    new(dir),
			Dst:    new(dir),
			IsBind: new(true),
			IsDir:  new(true),
			Rw:     new(true),
		})
	}
	jail.config.MountProc = new(true)
	// Add a temp directory. Using a directory in the working directory
	// instead of a tmpfs mount so that we don't have to worry about how
	// big of a tmpfs to make.
	tmpDir := filepath.Join(jail.dir, "tmp")
	err = os.Mkdir(tmpDir, 0755)
	if err != nil {
		return nil, err
	}
	jail.config.Mount = append(jail.config.Mount, &pb.MountPt{
		Src:    new(tmpDir),
		Dst:    new("/tmp"),
		IsBind: new(true),
		IsDir:  new(true),
		Rw:     new(true),
	})

	// Mount the exec root as a tmpfs, read-only in the jail, so that
	// nsjail creates the mount points for the out dir and the inputs
	// on it instead of in a directory on the host.
	jail.config.Mount = append(jail.config.Mount, &pb.MountPt{
		Dst:     new(execRootInSandbox),
		Fstype:  new("tmpfs"),
		Options: new("mode=0755"),
		IsDir:   new(true),
	})

	// Add the out directory.
	// We don't want to encode the absolute path into output files,
	// so use /src/$OUT_DIR as output dir. b/479926946
	if filepath.IsAbs(req.OutDir) {
		return nil, fmt.Errorf("output dir is absolute path: %q", req.OutDir)
	}
	outDirInSandbox := filepath.Join(execRootInSandbox, req.OutDir)
	absOutDir := filepath.Join(jail.dir, outDirInSandbox)
	err = os.MkdirAll(absOutDir, 0755)
	if err != nil {
		return nil, err
	}
	jail.config.Mount = append(jail.config.Mount, &pb.MountPt{
		Src:    new(absOutDir),
		Dst:    new(outDirInSandbox),
		IsBind: new(true),
		IsDir:  new(true),
		Rw:     new(true),
	})

	inputs, err := resolveInputs(fsys, req.Inputs)
	if err != nil {
		return nil, err
	}
	for _, input := range inputs {
		absInputPath := filepath.Join(req.WorkspaceRoot, input.name)
		inputPathInSandbox := filepath.Join(execRootInSandbox, input.name)
		fi := input.fi
		switch {
		case fi.Mode()&fs.ModeType == fs.ModeSymlink:
			// need to use symlink as symlink.
			// android uses dangling symlink, and
			// bind such dangling symlink will fail.
			jail.config.Mount = append(jail.config.Mount, &pb.MountPt{
				Src:       new(input.target),
				Dst:       new(inputPathInSandbox),
				IsSymlink: new(true),
				IsDir:     new(false),
			})
		case fi.IsDir() || fi.Mode().IsRegular():
			jail.config.Mount = append(jail.config.Mount, &pb.MountPt{
				Src:    new(absInputPath),
				Dst:    new(inputPathInSandbox),
				IsBind: new(true),
				IsDir:  new(fi.IsDir()),
			})
		default:
			return nil, fmt.Errorf("unsupported input file type %q: %v", input.name, fi.Mode())
		}
	}

	if req.Restat {
		debug := slog.Default().Enabled(ctx, slog.LevelDebug)
		for _, out := range req.Outputs {
			fi, err := fs.Lstat(fsys, out)
			if err != nil {
				continue
			}
			if !fi.Mode().IsRegular() {
				slog.InfoContext(ctx, "restat output is not a regular file", "path", out)
				continue
			}
			if debug {
				slog.LogAttrs(ctx, slog.LevelDebug, "jail restat output",
					slog.String("path", out),
					slog.Time("mtime", fi.ModTime()))
			}
			absOutputPath := filepath.Join(req.WorkspaceRoot, out)
			outputPathInSandbox := filepath.Join(execRootInSandbox, out)

			// we can't use rw bind mount, since it doesn't work
			// for remove or move.
			err = func() error {
				src, err := os.Open(absOutputPath)
				if err != nil {
					return fmt.Errorf("output src: %w", err)
				}
				defer src.Close()
				fi, err := src.Stat()
				if err != nil {
					return fmt.Errorf("output src: %w", err)
				}
				absOutputPathInSandbox := filepath.Join(jail.dir, outputPathInSandbox)
				dst, err := os.Create(absOutputPathInSandbox)
				if err != nil {
					return fmt.Errorf("output dst: %w", err)
				}
				_, err = io.Copy(dst, src)
				cerr := dst.Close()
				if err != nil {
					return fmt.Errorf("output copy: %w", err)
				}
				if cerr != nil {
					return fmt.Errorf("output close: %w", err)
				}
				err = os.Chtimes(absOutputPathInSandbox, time.Time{}, fi.ModTime())
				if err != nil {
					return fmt.Errorf("output chtimes: %w", err)
				}
				return nil
			}()
			if err != nil {
				return nil, err
			}
		}
	}

	return jail, nil
}

type inputMount struct {
	name   string
	fi     fs.FileInfo
	target string
}

// resolveInputs deduplicates inputs, omits inputs shadowed by a mounted parent
// directory, and rejects inputs nested under a symlink mount (b/579246632).
// Callers are expected to expand intermediate symlink directories before
// calling New.
func resolveInputs(fsys fs.FS, rawInputs []string) ([]inputMount, error) {
	entries := make(map[string]fs.FileInfo, len(rawInputs))
	symlinks := make(map[string]string)
	var inputDirs map[string]bool

	inputs := make([]string, 0, len(rawInputs))
	for _, rawInput := range rawInputs {
		input := filepath.ToSlash(filepath.Clean(rawInput))
		if input == "." {
			continue
		}
		if !filepath.IsLocal(input) {
			return nil, fmt.Errorf("input is not local path: %q", rawInput)
		}
		if _, ok := entries[input]; ok {
			continue
		}
		fi, err := fs.Lstat(fsys, input)
		if err != nil {
			return nil, err
		}
		entries[input] = fi
		switch {
		case fi.IsDir():
			if inputDirs == nil {
				inputDirs = make(map[string]bool)
			}
			inputDirs[input] = true
		case fi.Mode()&fs.ModeType == fs.ModeSymlink:
			var target string
			if tfi, ok := fi.(interface{ Target() string }); ok {
				target = tfi.Target()
			} else {
				target, err = fs.ReadLink(fsys, input)
				if err != nil {
					return nil, err
				}
			}
			symlinks[input] = target
		}
		inputs = append(inputs, input)
	}

	out := make([]inputMount, 0, len(inputs))
loop:
	for _, input := range inputs {
		if len(inputDirs) > 0 || len(symlinks) > 0 {
			for i := range len(input) {
				if input[i] != '/' {
					continue
				}
				dir := input[:i]
				if inputDirs[dir] {
					continue loop
				}
				if target, ok := symlinks[dir]; ok {
					return nil, fmt.Errorf("cannot mount %q under symlink %q -> %q", input, dir, target)
				}
			}
		}
		out = append(out, inputMount{
			name:   input,
			fi:     entries[input],
			target: symlinks[input],
		})
	}
	return out, nil
}

// Dir returns jail dir.
func (j *NSJail) Dir() string {
	return j.dir
}

// ExecRoot returns exec root dir in jail.
func (j *NSJail) ExecRoot() string {
	return filepath.Join(j.dir, execRootInSandbox)
}

// Args creates nsjail config to run args and returns command line to run args under nsjail.
func (j *NSJail) Args(ctx context.Context, args ...string) ([]string, error) {
	config := proto.CloneOf(j.config)
	arg0 := args[0]
	if !filepath.IsAbs(arg0) && !strings.ContainsRune(arg0, filepath.Separator) {
		exePath, err := exec.LookPath(arg0)
		if err != nil {
			return nil, fmt.Errorf("failed to lookpath %q: %v", arg0, err)
		}
		arg0 = exePath
	}

	config.ExecBin = &pb.Exe{
		Path: new(arg0),
		Arg0: new(args[0]),
		Arg:  args[1:],
	}

	configData, err := prototext.MarshalOptions{
		Multiline: true,
		Indent:    " ",
	}.Marshal(config)
	if err != nil {
		return nil, err
	}
	configPath := filepath.Join(j.dir, "nsjail.config")
	err = os.WriteFile(configPath, configData, 0644)
	if err != nil {
		return nil, err
	}
	return []string{j.exePath, "-C", configPath}, nil
}

// Close closes the jail and cleans up jail dir.
func (j *NSJail) Close() error {
	if j == nil || j.dir == "" {
		return nil
	}
	return os.RemoveAll(j.dir)
}

// renameFromJail moves a captured output from the nsjail exec root to its
// workspace location. A directory destination may already hold the previous
// build's files, and os.Rename onto a non-empty directory fails with
// ENOTEMPTY, so remove the destination first. File outputs rename directly.
func renameFromJail(jailPath, destPath string) error {
	if fi, err := os.Lstat(jailPath); err == nil && fi.IsDir() {
		if err := os.RemoveAll(destPath); err != nil {
			return err
		}
	}
	return os.Rename(jailPath, destPath)
}

func (j *NSJail) PostProc(ctx context.Context, outputs []path.Path) error {
	// TODO: reconcile output dirs?
	// OutermostPaths drops entries nested under a directory output:
	// renaming the ancestor moves the whole subtree, so a nested rename
	// would fail (source gone) or clobber a sibling already moved in.
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	for _, output := range outputs {
		outputInJail := filepath.Join(j.ExecRoot(), string(output))
		outputAbs := filepath.Join(j.workspaceRoot, string(output))
		fi, err := os.Lstat(outputAbs)
		jfi, jerr := os.Lstat(outputInJail)
		if err == nil && jerr == nil && fi.ModTime().Equal(jfi.ModTime()) {
			// if no change, we don't need to rename from jail.
			slog.InfoContext(ctx, "restat no change output in jail", "path", outputAbs)
			continue
		}
		if debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "capture output from jail",
				slog.String("src", outputInJail),
				slog.String("dst", outputAbs))
		}
		if err := renameFromJail(outputInJail, outputAbs); err != nil {
			return err
		}
	}
	return nil
}
