// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package merkletree

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"runtime"
	"strings"

	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
)

// ValidateDirectoryEntries reports an error wrapping ErrBadPath if any entry
// name in dir is not a single local path segment or collides with another entry
// in dir (case-insensitively on Windows and macOS).
func ValidateDirectoryEntries(dir *rpb.Directory) error {
	return validateDirectoryEntries(dir, runtime.GOOS == "windows", runtime.GOOS == "windows" || runtime.GOOS == "darwin")
}

func validateEntryName(name string, isWindows bool) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
		return fmt.Errorf("invalid entry name %q: %w", name, ErrBadPath)
	}
	if isWindows && (strings.ContainsAny(name, `\:`) || strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ")) {
		return fmt.Errorf("invalid entry name %q: %w", name, ErrBadPath)
	}
	if !filepath.IsLocal(name) {
		return fmt.Errorf("invalid entry name %q: %w", name, ErrBadPath)
	}
	return nil
}

func validateDirectoryEntries(dir *rpb.Directory, isWindows, caseInsensitive bool) error {
	if dir == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(dir.Files)+len(dir.Symlinks)+len(dir.Directories))
	check := func(name string) error {
		if err := validateEntryName(name, isWindows); err != nil {
			return err
		}
		key := name
		if caseInsensitive {
			key = strings.ToLower(name)
		}
		if _, dup := seen[key]; dup {
			return fmt.Errorf("duplicate entry name %q: %w", name, ErrBadPath)
		}
		seen[key] = struct{}{}
		return nil
	}
	for _, f := range dir.Files {
		if err := check(f.Name); err != nil {
			return err
		}
	}
	for _, s := range dir.Symlinks {
		if err := check(s.Name); err != nil {
			return err
		}
	}
	for _, d := range dir.Directories {
		if err := check(d.Name); err != nil {
			return err
		}
	}
	return nil
}

// Traverse traverses a directory recursively, and returns the found files, symlinks and directories.
// The base directory name is prepended to each path of the entries.
// It returns an error wrapping ErrBadPath if any entry name is not a single path segment
// or appears more than once within a directory.
// The directories not registered in the blob.Store will be ignored.
func Traverse(ctx context.Context, fn digest.Function, base string, dir *rpb.Directory, ds *blob.Store) ([]*rpb.OutputFile, []*rpb.OutputSymlink, []*rpb.OutputDirectory, error) {
	return traverse(ctx, fn, base, dir, ds, runtime.GOOS == "windows", runtime.GOOS == "windows" || runtime.GOOS == "darwin")
}

func traverse(ctx context.Context, fn digest.Function, base string, dir *rpb.Directory, ds *blob.Store, isWindows, caseInsensitive bool) ([]*rpb.OutputFile, []*rpb.OutputSymlink, []*rpb.OutputDirectory, error) {
	if dir == nil {
		return nil, nil, nil, nil
	}
	if err := validateDirectoryEntries(dir, isWindows, caseInsensitive); err != nil {
		return nil, nil, nil, err
	}

	var files []*rpb.OutputFile
	for _, f := range dir.Files {
		files = append(files, &rpb.OutputFile{
			Path:         filepath.Join(base, f.Name),
			Digest:       f.Digest,
			IsExecutable: f.IsExecutable,
		})
	}

	var symlinks []*rpb.OutputSymlink
	for _, s := range dir.Symlinks {
		symlinks = append(symlinks, &rpb.OutputSymlink{
			Path:   filepath.Join(base, s.Name),
			Target: s.Target,
		})
	}

	var dirs []*rpb.OutputDirectory
	for _, subd := range dir.Directories {
		subdirname := filepath.Join(base, subd.Name)
		dg := digest.FromProto(subd.Digest)
		db, found := ds.Get(dg)
		if !found {
			// TODO(b/269199873): revisit error handling.
			slog.ErrorContext(ctx, "blob.Store missing directory", "dir", subdirname, "digest", dg)
			continue
		}
		subdir := &rpb.Directory{}
		err := readProto(ctx, db, subdir)
		if err != nil {
			// TODO(b/269199873): revisit error handling.
			slog.ErrorContext(ctx, "invalid rpb.Directory proto", "dir", subdirname, "digest", dg, "err", err)
			continue
		}
		dirs = append(dirs, &rpb.OutputDirectory{
			Path:       subdirname,
			TreeDigest: fn.Empty().Proto(),
		})
		sfiles, ssymlinks, sdirs, err := traverse(ctx, fn, subdirname, subdir, ds, isWindows, caseInsensitive)
		if err != nil {
			return nil, nil, nil, err
		}
		files = append(files, sfiles...)
		symlinks = append(symlinks, ssymlinks...)
		dirs = append(dirs, sdirs...)
	}
	return files, symlinks, dirs, nil
}

func readProto(ctx context.Context, data blob.Data, m proto.Message) error {
	b, err := blob.DataToBytes(ctx, data)
	if err != nil {
		return err
	}
	return proto.Unmarshal(b, m)
}
