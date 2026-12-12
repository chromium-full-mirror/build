// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build unix

package build

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	stdpath "path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"go.chromium.org/build/siso/path"
)

type modelNode struct {
	kind byte   // 0 missing, 'f' file, 'd' directory, 'l' symlink, 'e' error
	data string // digest of a file, target of a symlink, text of an error
}

func (n modelNode) String() string {
	switch n.kind {
	case 0:
		return "missing"
	case 'd':
		return "dir"
	case 'f':
		return "file:" + n.data
	case 'l':
		return "link:" + n.data
	}
	return "err:" + n.data
}

// disk returns what the disk has at rel, without following a final symlink.
func (m *hashfsModel) disk(rel string) modelNode {
	fi, err := os.Lstat(m.abs(rel))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return modelNode{}
		}
		return modelNode{kind: 'e', data: err.Error()}
	}
	switch {
	case fi.IsDir():
		return modelNode{kind: 'd'}
	case fi.Mode().Type() == fs.ModeSymlink:
		target, err := os.Readlink(m.abs(rel))
		if err != nil {
			return modelNode{kind: 'e', data: err.Error()}
		}
		return modelNode{kind: 'l', data: target}
	}
	b, err := os.ReadFile(m.abs(rel))
	if err != nil {
		return modelNode{kind: 'e', data: err.Error()}
	}
	return modelNode{kind: 'f', data: m.digestOf(b).String()}
}

// at returns the node of the union filesystem at exactly rel.
func (m *hashfsModel) at(rel string) modelNode {
	if n, ok := m.pending[rel]; ok {
		return n
	}
	return m.disk(rel)
}

// want returns what HashFS should report for rel: the union of pending
// outputs and the disk, with symlinks in the directory part resolved.
// When walking rel stops at a regular-file ancestor, the second return value
// is that ancestor's base name.
func (m *hashfsModel) want(rel string) (modelNode, string) {
	for range 16 {
		elems := strings.Split(rel, "/")
		var curParts []string
		restart := false
		for i, elem := range elems {
			switch elem {
			case "", ".":
				continue
			case "..":
				if len(curParts) > 0 {
					curParts = curParts[:len(curParts)-1]
				}
				continue
			}
			curParts = append(curParts, elem)
			cur := strings.Join(curParts, "/")
			n := m.at(cur)
			if i == len(elems)-1 {
				return n, ""
			}
			switch n.kind {
			case 'd':
			case 'l':
				var next []string
				if strings.HasPrefix(n.data, "/") {
					trimmed, ok := strings.CutPrefix(n.data, m.ws+"/")
					if !ok {
						return modelNode{kind: 'e', data: "absolute symlink outside workspace: " + n.data}, ""
					}
					next = strings.Split(trimmed, "/")
				} else {
					next = append(slices.Clone(curParts[:len(curParts)-1]), strings.Split(n.data, "/")...)
				}
				next = append(next, elems[i+1:]...)
				rel = strings.Join(next, "/")
				restart = true
			case 0:
				return modelNode{}, ""
			case 'f':
				return modelNode{}, elem
			default:
				return n, ""
			}
			if restart {
				break
			}
		}
		if !restart {
			if len(curParts) == 0 {
				return modelNode{kind: 'd'}, ""
			}
			return m.at(strings.Join(curParts, "/")), ""
		}
	}
	return modelNode{kind: 'e', data: "symlink loop"}, ""
}

// got returns what HashFS reports for rel, along with any non-ErrNotExist Stat error.
func (m *hashfsModel) got(rel string) (modelNode, []byte, error) {
	ctx := m.t.Context()
	fi, err := m.hfs.Stat(ctx, m.ws, path.New(rel))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return modelNode{}, nil, nil
		}
		return modelNode{kind: 'e', data: err.Error()}, nil, err
	}
	switch {
	case fi.IsDir():
		return modelNode{kind: 'd'}, fi.CmdHash(), nil
	case fi.Target() != "":
		return modelNode{kind: 'l', data: fi.Target()}, fi.CmdHash(), nil
	}
	ents, err := m.hfs.Entries(ctx, m.ws, []path.Path{path.New(rel)})
	if err != nil {
		return modelNode{kind: 'e', data: "entries: " + err.Error()}, fi.CmdHash(), nil
	}
	if len(ents) != 1 || ents[0].Data.IsZero() {
		return modelNode{kind: 'e', data: fmt.Sprintf("entries: %d entries, no digest", len(ents))}, fi.CmdHash(), nil
	}
	return modelNode{kind: 'f', data: ents[0].Data.Digest().String()}, fi.CmdHash(), nil
}

// checkPath compares HashFS with the model for one path.
func (m *hashfsModel) checkPath(op, rel string) error {
	want, nonDirElem := m.want(rel)
	if want.kind == 'e' {
		return fmt.Errorf("%s: %s: model=%s", op, rel, want)
	}
	ctx := m.t.Context()
	if want.kind == 'd' {
		if fi, err := m.hfs.StatIfExists(ctx, m.ws, path.New(rel)); err != nil || !fi.IsDir() {
			return fmt.Errorf("%s: %s: StatIfExists=(%v, %v); want dir", op, rel, fi, err)
		}
	} else if want.kind == 0 && nonDirElem == "" {
		if fi, err := m.hfs.StatIfExists(ctx, m.ws, path.New(rel)); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%s: %s: StatIfExists=(%v, %v); want ErrNotExist", op, rel, fi, err)
		}
	}
	got, cmdhash, statErr := m.got(rel)
	if nonDirElem != "" && got.kind == 'e' && statErr != nil &&
		(errors.Is(statErr, syscall.ENOTDIR) || strings.HasPrefix(got.data, "store resolve next dir "+nonDirElem+" failed: ")) {
		got = modelNode{}
	}
	if got != want {
		return fmt.Errorf("%s: %s: model=%s hashfs=%s", op, rel, want, got)
	}
	if wantHash, ok := m.record[rel]; ok && !bytes.Equal(cmdhash, wantHash) {
		return fmt.Errorf("%s: %s: cmdhash=%q; want %q", op, rel, cmdhash, wantHash)
	}
	return nil
}

func (m *hashfsModel) checkAbsentDir(op, dir string) error {
	ctx := m.t.Context()
	if _, ok := m.hfs.LookupDirCursor(ctx, m.abs(dir)); ok {
		return fmt.Errorf("%s: %s: LookupDirCursor(dir) = true", op, dir)
	}
	parent, base := filepath.ToSlash(filepath.Dir(dir)), filepath.Base(dir)
	if cur, ok := m.hfs.LookupDirCursor(ctx, m.abs(parent)); ok {
		if _, ok := cur.ChildDir(base, path.HashName(base)); ok {
			return fmt.Errorf("%s: %s: ChildDir(%s, %s) = true", op, dir, parent, base)
		}
	}
	if fi, err := m.hfs.StatIfExists(ctx, m.ws, path.New(dir)); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s: %s: StatIfExists = (%v, %v), want ErrNotExist", op, dir, fi, err)
	}
	for _, q := range []path.Path{path.New(dir), path.New(dir) + "/"} {
		ents, err := m.hfs.Entries(ctx, m.ws, []path.Path{q})
		if err != nil {
			return fmt.Errorf("%s: Entries(%s): %w", op, q, err)
		}
		if len(ents) != 0 {
			return fmt.Errorf("%s: Entries(%s) = %v, want empty", op, q, ents)
		}
	}
	if dents, err := m.hfs.ReadDir(ctx, m.ws, path.New(dir)); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s: %s: ReadDir = (%d entries, %v), want ErrNotExist", op, dir, len(dents), err)
	}
	return nil
}

func (m *hashfsModel) checkDirEntries(op, dir string) error {
	files := make(map[string]modelNode)
	var subdirs []string
	var walk func(cur string) error
	walk = func(cur string) error {
		names := make(map[string]struct{})
		dents, err := os.ReadDir(m.abs(cur))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%s: os.ReadDir(%s): %w", op, cur, err)
		}
		for _, dent := range dents {
			names[dent.Name()] = struct{}{}
		}
		for rel := range m.pending {
			if filepath.ToSlash(filepath.Dir(rel)) == cur {
				names[filepath.Base(rel)] = struct{}{}
			}
		}
		for name := range names {
			child := cur + "/" + name
			n := m.at(child)
			switch n.kind {
			case 'd':
				subdirs = append(subdirs, child)
				if err := walk(child); err != nil {
					return err
				}
			case 'f', 'l':
				files[child] = n
			case 'e':
				return fmt.Errorf("%s: model error at %s: %s", op, child, n.data)
			}
		}
		return nil
	}
	if err := walk(dir); err != nil {
		return err
	}
	want := make(map[string]modelNode)
	if len(files) == 0 {
		want[dir] = modelNode{kind: 'd'}
	} else {
		maps.Copy(want, files)
		withFile := make(map[string]bool, len(files))
		for p := range files {
			for pd := stdpath.Dir(p); len(pd) > len(dir); pd = stdpath.Dir(pd) {
				if withFile[pd] {
					break
				}
				withFile[pd] = true
			}
		}
		for _, sd := range subdirs {
			if !withFile[sd] {
				want[sd] = modelNode{kind: 'd'}
			}
		}
	}
	q := path.New(dir) + "/"
	ents, err := m.hfs.Entries(m.t.Context(), m.ws, []path.Path{q})
	if err != nil {
		return fmt.Errorf("%s: Entries(%s): %w", op, q, err)
	}
	got := make(map[string]modelNode, len(ents))
	for _, ent := range ents {
		name := string(ent.Name)
		if _, dup := got[name]; dup {
			return fmt.Errorf("%s: Entries(%s): duplicate entry %s", op, q, name)
		}
		switch {
		case ent.Target != "":
			got[name] = modelNode{kind: 'l', data: ent.Target}
		case !ent.Data.IsZero():
			got[name] = modelNode{kind: 'f', data: ent.Data.Digest().String()}
		default:
			got[name] = modelNode{kind: 'd'}
		}
	}
	for name, wantNode := range want {
		gotNode, ok := got[name]
		if !ok {
			return fmt.Errorf("%s: Entries(%s): missing %s (%s)", op, q, name, wantNode)
		}
		if gotNode != wantNode {
			return fmt.Errorf("%s: Entries(%s): %s: model=%s hashfs=%s", op, q, name, wantNode, gotNode)
		}
	}
	for name, gotNode := range got {
		if _, ok := want[name]; !ok {
			return fmt.Errorf("%s: Entries(%s): unexpected %s (%s)", op, q, name, gotNode)
		}
	}
	return nil
}

// checkDir compares the listing HashFS gives for a directory with the
// names and entry types on disk plus pending outputs in that directory.
func (m *hashfsModel) checkDir(op, dir string) error {
	want := make(map[string]fs.FileMode)
	dents, err := os.ReadDir(m.abs(dir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s: os.ReadDir(%s): %w", op, dir, err)
	}
	for _, dent := range dents {
		want[dent.Name()] = dent.Type()
	}
	for rel, n := range m.pending {
		if filepath.ToSlash(filepath.Dir(rel)) != dir {
			continue
		}
		var typ fs.FileMode
		switch n.kind {
		case 'd':
			typ = fs.ModeDir
		case 'l':
			typ = fs.ModeSymlink
		}
		want[filepath.Base(rel)] = typ
	}
	got := make(map[string]fs.FileMode)
	hdents, err := m.hfs.ReadDir(m.t.Context(), m.ws, path.New(dir))
	if err != nil {
		return fmt.Errorf("%s: ReadDir(%s): %w", op, dir, err)
	}
	for _, dent := range hdents {
		if _, dup := got[dent.Name()]; dup {
			return fmt.Errorf("%s: %s: duplicate listing entry %s", op, dir, dent.Name())
		}
		got[dent.Name()] = dent.Type()
	}
	for name, wantType := range want {
		gotType, ok := got[name]
		if !ok {
			return fmt.Errorf("%s: %s: listing misses %s", op, dir, name)
		}
		if gotType != wantType {
			return fmt.Errorf("%s: %s/%s: model type=%v hashfs type=%v", op, dir, name, wantType, gotType)
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			return fmt.Errorf("%s: %s: listing has removed path %s", op, dir, name)
		}
	}
	if slices.Contains(modelMaybeDirs, dir) {
		return m.checkDirEntries(op, dir)
	}
	return nil
}

func (m *hashfsModel) buildUniverse() []string {
	var u []string
	u = append(u, modelDirs...)
	for _, s := range m.steps {
		u = append(u, s.outputs()...)
		if s.dir != "" {
			for _, d := range modelDynDirs {
				if d != s.dir {
					u = append(u, d)
				}
			}
			u = append(u, s.dirMembers...)
		}
	}
	u = append(u, modelScratch...)
	u = append(u, modelAliases...)
	return u
}

// check compares HashFS with the model for a random part of the paths, so
// that not every path is known to HashFS all the time.
func (m *hashfsModel) check(op string, all bool) error {
	for _, dir := range slices.Backward(modelMaybeDirs) {
		if !all && m.rng.IntN(2) == 0 {
			continue
		}
		if m.at(dir).kind == 0 {
			if err := m.checkAbsentDir(op, dir); err != nil {
				return err
			}
		}
	}
	for _, rel := range m.universeList {
		if !all && m.rng.IntN(4) == 0 {
			continue
		}
		if err := m.checkPath(op, rel); err != nil {
			return err
		}
	}
	for _, dir := range modelDirs {
		if !all && m.rng.IntN(2) == 0 {
			continue
		}
		if err := m.checkDir(op, dir); err != nil {
			return err
		}
	}
	for _, dir := range modelMaybeDirs {
		if !all && m.rng.IntN(2) == 0 {
			continue
		}
		if m.at(dir).kind == 'd' {
			if err := m.checkDir(op, dir); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkRestat verifies IsChanged and ModTime after a restat step reports.
func (m *hashfsModel) checkRestat(op string, r *modelRun) error {
	if !r.s.restat {
		return nil
	}
	for _, rel := range r.s.files {
		if r.missing[rel] {
			continue
		}
		pre, hasPre := r.restatPreMtime[rel]
		if !hasPre && r.restatUnchanged[rel] {
			return fmt.Errorf("%s: restat unchanged %s missing pre-mtime", op, rel)
		}
		fi, err := m.hfs.Stat(m.t.Context(), m.ws, path.New(rel))
		if err != nil {
			return fmt.Errorf("%s: restat stat %s: %w", op, rel, err)
		}
		if r.restatUnchanged[rel] {
			if fi.IsChanged() {
				return fmt.Errorf("%s: restat marked unchanged %s as changed (pre=%s got=%s)", op, rel, pre.Format(time.RFC3339Nano), fi.ModTime().Format(time.RFC3339Nano))
			}
			if !fi.ModTime().Equal(pre) {
				return fmt.Errorf("%s: restat changed mtime of unchanged %s (%s -> %s)", op, rel, pre.Format(time.RFC3339Nano), fi.ModTime().Format(time.RFC3339Nano))
			}
			if !r.remote {
				lfi, err := os.Lstat(m.abs(rel))
				if err != nil {
					return fmt.Errorf("%s: restat lstat %s: %w", op, rel, err)
				}
				if !lfi.ModTime().Equal(pre) {
					return fmt.Errorf("%s: restat left stale disk mtime of unchanged %s (want=%s disk=%s)", op, rel, pre.Format(time.RFC3339Nano), lfi.ModTime().Format(time.RFC3339Nano))
				}
			}
		} else {
			if !fi.IsChanged() {
				if hasPre {
					return fmt.Errorf("%s: restat missed changed %s (pre=%s got=%s)", op, rel, pre.Format(time.RFC3339Nano), fi.ModTime().Format(time.RFC3339Nano))
				}
				return fmt.Errorf("%s: restat missed newly created %s (got=%s)", op, rel, fi.ModTime().Format(time.RFC3339Nano))
			}
			if hasPre && !fi.ModTime().After(pre) {
				return fmt.Errorf("%s: restat did not advance mtime of changed %s (pre=%s got=%s)", op, rel, pre.Format(time.RFC3339Nano), fi.ModTime().Format(time.RFC3339Nano))
			}
			if !r.remote {
				lfi, err := os.Lstat(m.abs(rel))
				if err != nil {
					return fmt.Errorf("%s: restat lstat %s: %w", op, rel, err)
				}
				if !lfi.ModTime().Equal(fi.ModTime()) {
					return fmt.Errorf("%s: restat left stale disk mtime of changed %s (want=%s disk=%s)", op, rel, fi.ModTime().Format(time.RFC3339Nano), lfi.ModTime().Format(time.RFC3339Nano))
				}
			}
		}
	}
	return nil
}
