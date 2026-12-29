// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package importer is an importer of directory tree into RBE-CAS.
package importer

import (
	"context"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/hashfs/osfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

// Importer is an importer.
type Importer struct {
	// Fn is the content digest function. The zero value means SHA-256.
	Fn digest.Function
}

// Import imports dir into digest store and returns digest of root.
func (im Importer) Import(ctx context.Context, dir string, ds *blob.Store) (digest.Digest, error) {
	fn := im.Fn
	if fn.IsZero() {
		fn = digest.SHA256
	}
	v3 := slog.Default().Enabled(ctx, slog.LevelDebug-2)
	var entries []merkletree.Entry
	// TODO: pass osfs from subcommand?
	osfs := osfs.New(ctx, "fs", osfs.Option{DigestFunction: fn})
	err := filepath.WalkDir(dir, func(fpath string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if dir == fpath {
			return nil
		}
		name := strings.TrimPrefix(filepath.ToSlash(fpath), dir+"/")
		if d.IsDir() {
			if v3 {
				slog.LogAttrs(ctx, slog.LevelDebug-2, "add dir", slog.String("path", name))
			}
			entries = append(entries, merkletree.Entry{
				Name: path.Path(name),
			})
			return nil
		}
		if d.Type()&fs.ModeSymlink == fs.ModeSymlink {
			target, err := os.Readlink(fpath)
			if err != nil {
				return err
			}
			if v3 {
				slog.LogAttrs(ctx, slog.LevelDebug-2, "add symlink",
					slog.String("path", name),
					slog.String("target", target))
			}
			entries = append(entries, merkletree.Entry{
				Name:   path.Path(name),
				Target: target,
			})
			return nil
		}
		if d.Type()&fs.ModeType != 0 {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		data, err := blob.FromLocalFile(ctx, fn, osfs.FileSource(fpath, fi.Size()))
		if err != nil {
			return err
		}
		if v3 {
			slog.LogAttrs(ctx, slog.LevelDebug-2, "add file",
				slog.String("path", name),
				slog.Any("digest", data.Digest()))
		}
		entries = append(entries, merkletree.Entry{
			Name:         path.Path(name),
			Data:         data,
			IsExecutable: (fi.Mode()&fs.ModePerm)&0111 != 0,
		})
		return nil
	})
	if err != nil {
		return digest.Digest{}, err
	}

	inputTree := merkletree.New(fn, ds)
	for _, ent := range entries {
		if v3 {
			slog.LogAttrs(ctx, slog.LevelDebug-2, "set entry", slog.String("name", string(ent.Name)))
		}
		err = inputTree.Set(ent)
		if err != nil {
			return digest.Digest{}, err
		}
	}
	return inputTree.Build(ctx)
}
