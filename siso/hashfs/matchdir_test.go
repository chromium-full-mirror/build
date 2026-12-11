// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs_test

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

// newMatchDirFS creates this tree under a temp dir and returns it with a
// new HashFS that has not loaded anything yet:
//
//	a/f  file "f"
//	a/g  file "g", mode 0755 (not executable on Windows)
//	a/d/ directory
//	a/e/ directory
//	a/s  symlink to f
//	l    symlink to a
func newMatchDirFS(t *testing.T) (*hashfs.HashFS, string) {
	t.Helper()
	// LookupDirCursor returns false below a symlink, so the root must not have
	// a symlink ancestor (e.g. /var/folders on macOS).
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"a/d", "a/e"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "a/f"), []byte("f"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a/g"), []byte("g"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("f", filepath.Join(root, "a/s")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a", filepath.Join(root, "l")); err != nil {
		t.Fatal(err)
	}
	hfs, err := hashfs.New(t.Context(), hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hfs.Close(t.Context()) })
	return hfs, root
}

// loadMatchDirTree loads the tree through Entries, as matchInputRoot's
// slow path does. a/missing does not exist, so hashfs records it as
// missing.
func loadMatchDirTree(t *testing.T, hfs *hashfs.HashFS, root string) {
	t.Helper()
	names := []string{"a/f", "a/g", "a/d", "a/e", "a/s", "a/missing", "l"}
	if _, err := hfs.Entries(t.Context(), root, path.Paths(names)); err != nil {
		t.Fatal(err)
	}
}

type dirChild struct {
	Name         string
	Digest       digest.Digest
	IsExecutable bool
}

func matchDir(ctx context.Context, hfs *hashfs.HashFS, fulldir string, want []dirChild) bool {
	cur, ok := hfs.LookupDirCursor(ctx, fulldir)
	if !ok {
		return false
	}
	for _, w := range want {
		h := path.HashName(w.Name)
		if w.Digest.IsZero() {
			if _, ok := cur.ChildDir(w.Name, h); !ok {
				return false
			}
			continue
		}
		if !cur.MatchFile(w.Name, h, w.Digest, w.IsExecutable) {
			return false
		}
	}
	return true
}

// fileChild returns the dirChild that matches what hashfs records for the
// file name. The executable bit comes from hashfs, not from the mode the
// test wrote, because Windows has no executable bits.
func fileChild(t *testing.T, hfs *hashfs.HashFS, root, name string) dirChild {
	t.Helper()
	ents, err := hfs.Entries(t.Context(), root, path.Paths([]string{name}))
	if err != nil || len(ents) != 1 || ents[0].Data.Digest().IsZero() {
		t.Fatalf("Entries(%q) = %v, %v; want one file", name, ents, err)
	}
	return dirChild{
		Name:         filepath.Base(name),
		Digest:       ents[0].Data.Digest(),
		IsExecutable: ents[0].IsExecutable,
	}
}

func TestDirCursorMatch(t *testing.T) {
	ctx := t.Context()
	hfs, root := newMatchDirFS(t)
	d := dirChild{Name: "d"}

	if matchDir(ctx, hfs, hashfs.MakeFullpath(root, "a"), []dirChild{d}) {
		t.Errorf("matchDir before anything was loaded = true; want false")
	}

	loadMatchDirTree(t, hfs, root)
	f := fileChild(t, hfs, root, "a/f")
	g := fileChild(t, hfs, root, "a/g")
	if f.Digest == g.Digest {
		t.Fatalf("f and g have the same digest %v", f.Digest)
	}

	for _, tc := range []struct {
		name     string
		dir      string // relative to root
		children []dirChild
		want     bool
	}{
		{
			// e and s are not listed: other children don't matter.
			name:     "all_match",
			dir:      "a",
			children: []dirChild{f, g, d},
			want:     true,
		},
		{
			name: "no_children",
			dir:  "a",
			want: true,
		},

		// A file must have exactly the wanted digest and executable
		// bit. g's digest is just some other real digest.
		{
			name:     "f_with_g_digest",
			dir:      "a",
			children: []dirChild{{Name: "f", Digest: g.Digest, IsExecutable: f.IsExecutable}},
		},
		{
			name:     "f_executable_bit_flipped",
			dir:      "a",
			children: []dirChild{{Name: "f", Digest: f.Digest, IsExecutable: !f.IsExecutable}},
		},
		{
			name:     "g_executable_bit_flipped",
			dir:      "a",
			children: []dirChild{{Name: "g", Digest: g.Digest, IsExecutable: !g.IsExecutable}},
		},

		// A zero digest means "want a directory".
		{
			name:     "file_wanted_as_dir",
			dir:      "a",
			children: []dirChild{{Name: "f"}},
		},
		{
			name:     "dir_wanted_as_file",
			dir:      "a",
			children: []dirChild{{Name: "d", Digest: f.Digest}},
		},

		// DirCursor only says true for loaded files and directories.
		{
			name:     "symlink_wanted_as_file",
			dir:      "a",
			children: []dirChild{{Name: "s", Digest: f.Digest}},
		},
		{
			name:     "symlink_wanted_as_dir",
			dir:      "a",
			children: []dirChild{{Name: "s"}},
		},
		{
			name:     "child_recorded_as_missing",
			dir:      "a",
			children: []dirChild{{Name: "missing", Digest: f.Digest}},
		},
		{
			name:     "child_never_loaded",
			dir:      "a",
			children: []dirChild{{Name: "never", Digest: f.Digest}},
		},

		// The directory itself must be loaded and not reached through
		// a symlink.
		{
			name:     "dir_through_symlink",
			dir:      "l",
			children: []dirChild{f, g, d},
		},
		{
			name:     "unknown_dir",
			dir:      "nope",
			children: []dirChild{f, g, d},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fulldir := hashfs.MakeFullpath(root, tc.dir)
			if got := matchDir(ctx, hfs, fulldir, tc.children); got != tc.want {
				t.Errorf("matchDir(%q, %v) = %t; want %t", fulldir, tc.children, got, tc.want)
			}
		})
	}
}

// TestDirCursorAfterMutation checks that changes made through hashfs are
// seen by the next DirCursor lookup.
func TestDirCursorAfterMutation(t *testing.T) {
	ctx := t.Context()
	hfs, root := newMatchDirFS(t)
	loadMatchDirTree(t, hfs, root)
	fulldir := hashfs.MakeFullpath(root, "a")
	oldF := fileChild(t, hfs, root, "a/f")
	g := fileChild(t, hfs, root, "a/g")
	d := dirChild{Name: "d"}

	check := func(name string, children []dirChild, want bool) {
		t.Helper()
		if got := matchDir(ctx, hfs, fulldir, children); got != want {
			t.Errorf("%s: matchDir(%q, %v) = %t; want %t", name, fulldir, children, got, want)
		}
	}

	err := hfs.WriteFile(ctx, root, "a/f", []byte("new"), false, time.Now(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	check("old f after WriteFile", []dirChild{oldF}, false)
	check("new f after WriteFile", []dirChild{fileChild(t, hfs, root, "a/f")}, true)

	if err := hfs.RemoveAll(ctx, root, "a/d"); err != nil {
		t.Fatal(err)
	}
	check("d after RemoveAll a/d", []dirChild{d}, false)
	check("g after RemoveAll a/d", []dirChild{g}, true)

	if err := hfs.RemoveAll(ctx, root, "a"); err != nil {
		t.Fatal(err)
	}
	check("g after RemoveAll a", []dirChild{g}, false)
}

// TestDirCursorDigestError checks that DirCursor does not race with a digest
// that fails while it looks at the entry (run with -race).
func TestDirCursorDigestError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read an unreadable file")
	}
	ctx := t.Context()
	root := t.TempDir()
	full := filepath.Join(root, "a/u")
	if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
		t.Fatal(err)
	}
	// Stat succeeds, but reading it to compute the digest fails.
	if err := os.WriteFile(full, []byte("u"), 0); err != nil {
		t.Fatal(err)
	}
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hfs.Close(ctx) })
	if _, err := hfs.Stat(ctx, root, "a/u"); err != nil {
		t.Fatal(err)
	}

	fulldir := hashfs.MakeFullpath(root, "a")
	want := []dirChild{{Name: "u", Digest: digest.Digest{Hash: "e", SizeBytes: 1}}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		// Computes the digest, which fails.
		hfs.Entries(ctx, root, path.Paths([]string{"a/u"}))
	}()
	// Keep calling matchDir while the digest fails, so that some call
	// reads the entry right after the failure is recorded.
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		if matchDir(ctx, hfs, fulldir, want) {
			t.Fatal("matchDir = true for a file without digest; want false")
		}
	}
	if matchDir(ctx, hfs, fulldir, want) {
		t.Error("matchDir after a failed digest = true; want false")
	}
}

func TestDirCursorAndModeMutations(t *testing.T) {
	ctx := t.Context()
	hfs, root := newMatchDirFS(t)
	loadMatchDirTree(t, hfs, root)
	f := fileChild(t, hfs, root, "a/f")

	rootFull := hashfs.MakeFullpath(root, "")
	rootCur, ok := hfs.LookupDirCursor(ctx, rootFull)
	if !ok || !rootCur.Valid() {
		t.Fatalf("LookupDirCursor(%q) = %v, %t; want valid cursor", rootFull, rootCur, ok)
	}
	// Symlink to directory must not produce a DirCursor.
	if _, ok := rootCur.ChildDir("l", path.HashName("l")); ok {
		t.Error("ChildDir(l) = true for symlink; want false")
	}
	aCur, ok := rootCur.ChildDir("a", path.HashName("a"))
	if !ok || !aCur.Valid() {
		t.Fatalf("ChildDir(a) = %v, %t; want valid cursor", aCur, ok)
	}
	if !aCur.MatchFile("f", path.HashName("f"), f.Digest, f.IsExecutable) {
		t.Fatal("MatchFile(f) = false; want true")
	}
	if _, ok := aCur.ChildDir("d", path.HashName("d")); !ok {
		t.Error("ChildDir(d) = false; want true")
	}
	if aCur.MatchFile("s", path.HashName("s"), f.Digest, false) {
		t.Error("MatchFile(s) = true for symlink; want false")
	}

	// SetExecutables must replace the entry so lock-free MatchFile reflects the new bit.
	if !f.IsExecutable {
		full := path.JoinRoot(root, "a/f")
		hfs.SetExecutables(ctx, map[path.Path]bool{full: true})
		if aCur.MatchFile("f", path.HashName("f"), f.Digest, false) {
			t.Error("MatchFile(f, exec=false) = true after SetExecutables; want false")
		}
		if !aCur.MatchFile("f", path.HashName("f"), f.Digest, true) {
			t.Error("MatchFile(f, exec=true) = false after SetExecutables; want true")
		}
	}

	// Update with same mtime and changed mode must also replace the entry.
	fi, err := hfs.Stat(ctx, root, "a/f")
	if err != nil {
		t.Fatal(err)
	}
	if err := hfs.Update(ctx, root, []hashfs.UpdateEntry{{
		Name:        "a/f",
		ModTime:     fi.ModTime(),
		Mode:        fs.FileMode(0644),
		UpdatedTime: fi.UpdatedTime(),
		IsLocal:     true,
	}}); err != nil {
		t.Fatal(err)
	}
	if !aCur.MatchFile("f", path.HashName("f"), f.Digest, false) {
		t.Error("MatchFile(f, exec=false) = false after Update(mode=0644); want true")
	}
	if aCur.MatchFile("f", path.HashName("f"), f.Digest, true) {
		t.Error("MatchFile(f, exec=true) = true after Update(mode=0644); want false")
	}
}

func TestDirCursor_MatchEmptyFile(t *testing.T) {
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "empty"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := hfs.Close(context.WithoutCancel(ctx)); err != nil {
			t.Error(err)
		}
	})
	if _, err := hfs.Entries(ctx, root, []path.Path{"empty"}); err != nil {
		t.Fatal(err)
	}
	rootFull := hashfs.MakeFullpath(root, "")
	cur, ok := hfs.LookupDirCursor(ctx, rootFull)
	if !ok {
		t.Fatalf("LookupDirCursor(%q) = false; want true", rootFull)
	}
	if !cur.MatchFile("empty", path.HashName("empty"), digest.SHA256.Empty(), false) {
		t.Error("MatchFile(empty) = false; want true")
	}
}

func TestMkdir_KeepsGeneratedDirOnModeMismatch(t *testing.T) {
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := hfs.Close(context.WithoutCancel(ctx)); err != nil {
			t.Error(err)
		}
	})
	origTime := time.Now().Add(-time.Minute).Truncate(time.Second)
	cmdhash := []byte("cmd1")
	if err := hfs.Update(ctx, root, []hashfs.UpdateEntry{{
		Name:        "gen",
		Entry:       &merkletree.Entry{Name: "gen"},
		Mode:        0755 | fs.ModeDir,
		ModTime:     origTime,
		UpdatedTime: origTime,
		CmdHash:     cmdhash,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := hfs.WriteFile(ctx, root, "gen/child", []byte("x"), false, origTime, cmdhash, nil); err != nil {
		t.Fatal(err)
	}
	if err := hfs.Mkdir(ctx, root, "gen", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := hfs.Stat(ctx, root, "gen/child"); err != nil {
		t.Errorf("Stat(gen/child) after Mkdir = %v; want nil", err)
	}
	// Use StatIfExists to read the cached entry without Stat's directory Lstat refresh.
	fi, err := hfs.StatIfExists(ctx, root, "gen")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(fi.CmdHash(), cmdhash) {
		t.Errorf("gen CmdHash() = %q; want %q", fi.CmdHash(), cmdhash)
	}
	if fi.Mode() != 0755|fs.ModeDir {
		t.Errorf("gen Mode() = %v; want %v", fi.Mode(), 0755|fs.ModeDir)
	}
	if !fi.ModTime().Equal(origTime) {
		t.Errorf("gen ModTime() = %v; want %v", fi.ModTime(), origTime)
	}
	if !fi.UpdatedTime().Equal(origTime) {
		t.Errorf("gen UpdatedTime() = %v; want %v", fi.UpdatedTime(), origTime)
	}
	if fi.IsChanged() {
		t.Error("gen IsChanged() = true; want false")
	}
}

func TestUpdateDir_SameCmdHashModeMismatchPreservesChildren(t *testing.T) {
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := hfs.Close(context.WithoutCancel(ctx)); err != nil {
			t.Error(err)
		}
	})
	now := time.Now()
	cmdhash := []byte("cmd1")
	action := digest.Digest{Hash: "act", SizeBytes: 1}
	if err := hfs.Update(ctx, root, []hashfs.UpdateEntry{{
		Name:        "gen",
		Entry:       &merkletree.Entry{Name: "gen"},
		Mode:        0644 | fs.ModeDir,
		ModTime:     now,
		UpdatedTime: now,
		CmdHash:     cmdhash,
		Action:      action,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := hfs.WriteFile(ctx, root, "gen/child", []byte("x"), false, now, cmdhash, nil); err != nil {
		t.Fatal(err)
	}
	if err := hfs.Update(ctx, root, []hashfs.UpdateEntry{{
		Name:        "gen",
		Entry:       &merkletree.Entry{Name: "gen"},
		Mode:        0755 | fs.ModeDir,
		ModTime:     now,
		UpdatedTime: now,
		CmdHash:     cmdhash,
		Action:      action,
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := hfs.Stat(ctx, root, "gen/child"); err != nil {
		t.Errorf("Stat(gen/child) after mode-changing Update = %v; want nil", err)
	}
	fi, err := hfs.Stat(ctx, root, "gen")
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode() != 0755|fs.ModeDir {
		t.Errorf("gen Mode() = %v; want %v", fi.Mode(), 0755|fs.ModeDir)
	}
}

func assertUpdateDirDropsChild(t *testing.T, nextEdge []byte, nextAction digest.Digest) {
	t.Helper()
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := hfs.Close(context.WithoutCancel(ctx)); err != nil {
			t.Error(err)
		}
	})
	now := time.Now()
	cmdhash := []byte("cmd1")
	if err := hfs.Update(ctx, root, []hashfs.UpdateEntry{{
		Name:        "gen",
		Entry:       &merkletree.Entry{Name: "gen"},
		Mode:        0644 | fs.ModeDir,
		ModTime:     now,
		UpdatedTime: now,
		CmdHash:     cmdhash,
		EdgeHash:    []byte("edge1"),
		Action:      digest.Digest{Hash: "act1", SizeBytes: 1},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := hfs.WriteFile(ctx, root, "gen/child", []byte("x"), false, now, cmdhash, nil); err != nil {
		t.Fatal(err)
	}
	if err := hfs.Update(ctx, root, []hashfs.UpdateEntry{{
		Name:        "gen",
		Entry:       &merkletree.Entry{Name: "gen"},
		Mode:        0755 | fs.ModeDir,
		ModTime:     now,
		UpdatedTime: now,
		CmdHash:     cmdhash,
		EdgeHash:    nextEdge,
		Action:      nextAction,
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := hfs.Stat(ctx, root, "gen/child"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat(gen/child) = %v; want %v", err, fs.ErrNotExist)
	}
}

func TestUpdateDir_ActionChangeDoesNotPreserveChildren(t *testing.T) {
	assertUpdateDirDropsChild(t, []byte("edge1"), digest.Digest{Hash: "act2", SizeBytes: 1})
}

func TestUpdateDir_EdgeChangeDoesNotPreserveChildren(t *testing.T) {
	assertUpdateDirDropsChild(t, []byte("edge2"), digest.Digest{Hash: "act1", SizeBytes: 1})
}
