// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

func pastTime(d time.Duration) time.Time { return time.Now().Add(-d).Truncate(time.Second) }

func mustMkdir(t *testing.T, base string, rels ...string) {
	t.Helper()
	for _, rel := range rels {
		mustNoErr(t, os.MkdirAll(filepath.Join(base, rel), 0o755))
	}
}

func mustWrite(t *testing.T, base, rel, body string) {
	t.Helper()
	p := filepath.Join(base, rel)
	mustNoErr(t, os.MkdirAll(filepath.Dir(p), 0o755))
	mustNoErr(t, os.WriteFile(p, []byte(body), 0o644))
}

func mustRemove(t *testing.T, base string, rels ...string) {
	t.Helper()
	for _, rel := range rels {
		mustNoErr(t, os.RemoveAll(filepath.Join(base, rel)))
	}
}

func mustSymlink(t *testing.T, base, target, rel string) {
	t.Helper()
	p := filepath.Join(base, rel)
	mustNoErr(t, os.MkdirAll(filepath.Dir(p), 0o755))
	mustNoErr(t, os.Symlink(target, p))
}

func mustStat(t *testing.T, hfs *hashfs.HashFS, dir string, rel path.Path) hashfs.FileInfo {
	t.Helper()
	fi, err := hfs.Stat(t.Context(), dir, rel)
	mustNoErr(t, err)
	return fi
}

func assertCmdHash(t *testing.T, hfs *hashfs.HashFS, dir string, rel path.Path, want string) {
	t.Helper()
	if fi := mustStat(t, hfs, dir, rel); string(fi.CmdHash()) != want {
		t.Errorf("Stat(%q).CmdHash = %q, want %q", rel, fi.CmdHash(), want)
	}
}

func assertNotExist(t *testing.T, hfs *hashfs.HashFS, dir string, rel path.Path) {
	t.Helper()
	if _, err := hfs.Stat(t.Context(), dir, rel); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat(%q) = %v, want ErrNotExist", rel, err)
	}
}

func assertSymlinkTarget(t *testing.T, hfs *hashfs.HashFS, dir string, rel path.Path, want string) {
	t.Helper()
	if fi := mustStat(t, hfs, dir, rel); fi.Target() != want {
		t.Errorf("Stat(%q).Target() = %q, want %q", rel, fi.Target(), want)
	}
}

func assertEntriesLen(t *testing.T, hfs *hashfs.HashFS, dir string, query path.Path, want int) {
	t.Helper()
	if ents, err := hfs.Entries(t.Context(), dir, []path.Path{query}); err != nil || len(ents) != want {
		t.Fatalf("Entries(%q) = (%d, %v), want %d", query, len(ents), err, want)
	}
}

func assertNonDirParentError(t *testing.T, err error, elem string) {
	t.Helper()
	if err == nil || (!errors.Is(err, syscall.ENOTDIR) && !errors.Is(err, fs.ErrNotExist) && !strings.HasPrefix(err.Error(), "store resolve next dir "+elem+" failed: ")) {
		t.Errorf("err = %v, want ENOTDIR, ErrNotExist, or store resolve next dir %s failed", err, elem)
	}
}

func writeAndFlush(t *testing.T, hfs *hashfs.HashFS, dir string, rel path.Path, body, cmdhash string) {
	t.Helper()
	ctx := t.Context()
	mustNoErr(t, hfs.WriteFile(ctx, dir, rel, []byte(body), false, pastTime(2*time.Second), []byte(cmdhash), nil))
	mustNoErr(t, hfs.Flush(ctx, dir, []path.Path{rel}))
}

func writeBWoB(t *testing.T, hfs *hashfs.HashFS, dir string, rel path.Path, symTarget string, isDir, flush bool) {
	t.Helper()
	ctx := t.Context()
	mt := pastTime(10 * time.Second)
	mtEntry := &merkletree.Entry{Name: rel}
	mode := fs.FileMode(0o644)
	switch {
	case isDir:
		mode = 0o755 | fs.ModeDir
	case symTarget != "":
		mode |= fs.ModeSymlink
		mtEntry.Target = symTarget
	default:
		mtEntry.Data = blob.FromBytes(digest.SHA256, string(rel), []byte("bwob"))
	}
	mustNoErr(t, hfs.Update(ctx, dir, []hashfs.UpdateEntry{{
		Name: rel, Entry: mtEntry, Mode: mode, ModTime: mt, UpdatedTime: mt,
		CmdHash: []byte("cmd-bwob"), Action: digest.Digest{Hash: "act", SizeBytes: 4},
		IsChanged: true, IsLocal: false,
	}}))
	if flush {
		mustNoErr(t, hfs.Flush(ctx, dir, []path.Path{rel}))
	}
}

func updateLocalFromDisk(t *testing.T, hfs *hashfs.HashFS, dir string, rel path.Path, mtime time.Time, cmdhash string) {
	t.Helper()
	ctx := t.Context()
	ents := hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, []path.Path{rel})
	if len(ents) != 1 {
		t.Fatalf("RetrieveUpdateEntriesFromLocal(%q) len = %d, want 1", rel, len(ents))
	}
	ents[0].ModTime, ents[0].UpdatedTime = mtime, mtime
	ents[0].CmdHash, ents[0].IsChanged, ents[0].IsLocal = []byte(cmdhash), true, true
	mustNoErr(t, hfs.Update(ctx, dir, ents))
}

func setupSymlinkedWorkspace(t *testing.T, base string, above bool) (realRoot, callRoot string) {
	t.Helper()
	if above {
		realRoot = filepath.Join(base, "real_parent", "ws")
		mustMkdir(t, realRoot, "")
		mustSymlink(t, base, "real_parent", "link_parent")
		return realRoot, filepath.Join(base, "link_parent", "ws")
	}
	realRoot = filepath.Join(base, "real_ws")
	mustMkdir(t, realRoot, "")
	mustSymlink(t, base, "real_ws", "link_ws")
	return realRoot, filepath.Join(base, "link_ws")
}

func skipSymlinkOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("no symlink test on windows")
	}
}

func TestForgetAbsentFromLocal_HardlinkAndLazyComputeErr(t *testing.T) {
	t.Run("hardlink_with_drifted_mtime", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("no hardlink test on windows")
		}
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		mustMkdir(t, dir, "out/a", "out/b")
		mustWrite(t, dir, "out/a/f1", "payload")
		updateLocalFromDisk(t, hfs, dir, "out/a/f1", pastTime(10*time.Second), "cmd1")
		mustNoErr(t, os.Link(filepath.Join(dir, "out/a/f1"), filepath.Join(dir, "out/b/f2")))
		updateLocalFromDisk(t, hfs, dir, "out/b/f2", pastTime(5*time.Second), "cmd2")
		hfs.ForgetAbsentFromLocal(t.Context(), dir, []path.Path{"out/a/f1"})
		assertCmdHash(t, hfs, dir, "out/a/f1", "cmd1")
	})

	t.Run("drops_lazy_compute_err_not_exist", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		mustWrite(t, dir, "out/raced", "v1")
		mustWrite(t, dir, "out/keep", "keep")
		updateLocalFromDisk(t, hfs, dir, "out/raced", pastTime(10*time.Second), "cmd-raced")
		assertEntriesLen(t, hfs, dir, "out/", 2)

		uents2 := hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, []path.Path{"out/raced"})
		if len(uents2) != 1 {
			t.Fatalf("len(uents2) = %d, want 1", len(uents2))
		}
		mustRemove(t, dir, "out/raced")
		t2 := pastTime(5 * time.Second)
		uents2[0].ModTime, uents2[0].UpdatedTime = t2, t2
		uents2[0].CmdHash, uents2[0].IsChanged = []byte("cmd-raced-2"), true
		mustNoErr(t, hfs.Update(ctx, dir, uents2))
		assertNotExist(t, hfs, dir, "out/raced")

		hfs.ForgetAbsentFromLocal(ctx, dir, []path.Path{"out/raced"})
		mustWrite(t, dir, "out/raced", "v3")
		if fi := mustStat(t, hfs, dir, "out/raced"); fi.Size() != 2 {
			t.Errorf("Size = %d, want 2", fi.Size())
		}
		assertEntriesLen(t, hfs, dir, "out/", 2)
	})
}

func TestForgetAbsentFromLocal_SymlinkAndAncestorTransitions(t *testing.T) {
	skipSymlinkOnWindows(t)
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, dir string, hfs *hashfs.HashFS)
		query path.Path
		check func(t *testing.T, dir string, hfs *hashfs.HashFS)
	}{
		{
			name: "stale_symlink_replaced_by_dir_preserves_old_target",
			setup: func(t *testing.T, dir string, hfs *hashfs.HashFS) {
				mustSymlink(t, dir, "real", "out/link")
				writeAndFlush(t, hfs, dir, "out/real/keep.o", "keep", "keep-cmd")
				mustStat(t, hfs, dir, "out/link")
				mustRemove(t, dir, "out/link")
				mustMkdir(t, dir, "out/link")
			},
			query: "out/link/keep.o",
			check: func(t *testing.T, dir string, hfs *hashfs.HashFS) {
				assertCmdHash(t, hfs, dir, "out/real/keep.o", "keep-cmd")
				if !mustStat(t, hfs, dir, "out/link").IsDir() {
					t.Error("out/link want dir")
				}
			},
		},
		{
			name: "symlink_inside_uncached_dir",
			setup: func(t *testing.T, dir string, hfs *hashfs.HashFS) {
				mustSymlink(t, dir, "../real", "out/sub/link")
				writeAndFlush(t, hfs, dir, "out/real/f", "data", "cmd")
				mustRemove(t, dir, "out/real/f")
			},
			query: "out/sub/link/f",
			check: func(t *testing.T, dir string, hfs *hashfs.HashFS) { assertNotExist(t, hfs, dir, "out/real/f") },
		},
		{
			name: "symlink_replaced_by_dir_with_deeper_symlink",
			setup: func(t *testing.T, dir string, hfs *hashfs.HashFS) {
				mustMkdir(t, dir, "out/old")
				mustSymlink(t, dir, "old", "out/sub")
				writeAndFlush(t, hfs, dir, "out/real/f", "data", "cmd")
				mustStat(t, hfs, dir, "out/sub")
				mustRemove(t, dir, "out/sub", "out/real/f")
				mustSymlink(t, dir, "../real", "out/sub/link")
			},
			query: "out/sub/link/f",
			check: func(t *testing.T, dir string, hfs *hashfs.HashFS) {
				assertNotExist(t, hfs, dir, "out/real/f")
				if !mustStat(t, hfs, dir, "out/sub").IsDir() {
					t.Error("out/sub want dir")
				}
			},
		},
		{
			name: "absent_anchored_dir_replaced_by_symlink",
			setup: func(t *testing.T, dir string, hfs *hashfs.HashFS) {
				mustMkdir(t, dir, "out/sub")
				mustStat(t, hfs, dir, "out/sub")
				mustRemove(t, dir, "out/sub")
				hfs.Forget(t.Context(), dir, []path.Path{"out/sub"})
				writeAndFlush(t, hfs, dir, "out/real/f", "x", "cmd")
				mustRemove(t, dir, "out/real/f")
				mustSymlink(t, dir, "real", "out/sub")
			},
			query: "out/sub/f",
			check: func(t *testing.T, dir string, hfs *hashfs.HashFS) {
				assertNotExist(t, hfs, dir, "out/real/f")
				assertSymlinkTarget(t, hfs, dir, "out/sub", "real")
			},
		},
		{
			name: "stale_file_replaced_by_second_hop_symlink",
			setup: func(t *testing.T, dir string, hfs *hashfs.HashFS) {
				mustWrite(t, dir, "out/l2", "file")
				mustSymlink(t, dir, "l2", "out/l1")
				writeAndFlush(t, hfs, dir, "out/real/f", "x", "cmd")
				mustStat(t, hfs, dir, "out/l1")
				assertEntriesLen(t, hfs, dir, "out/l2", 1)
				mustRemove(t, dir, "out/l2", "out/real/f")
				mustSymlink(t, dir, "real", "out/l2")
			},
			query: "out/l1/f",
			check: func(t *testing.T, dir string, hfs *hashfs.HashFS) {
				assertNotExist(t, hfs, dir, "out/real/f")
				assertSymlinkTarget(t, hfs, dir, "out/l2", "real")
			},
		},
		{
			name: "retargeted_symlink_deletes_new_target_only",
			setup: func(t *testing.T, dir string, hfs *hashfs.HashFS) {
				mustSymlink(t, dir, "a", "out/link")
				writeAndFlush(t, hfs, dir, "out/a/f", "a", "cmd-a")
				writeAndFlush(t, hfs, dir, "out/b/f", "b", "cmd-b")
				mustStat(t, hfs, dir, "out/link")
				mustRemove(t, dir, "out/link", "out/b/f")
				mustSymlink(t, dir, "b", "out/link")
			},
			query: "out/link/f",
			check: func(t *testing.T, dir string, hfs *hashfs.HashFS) {
				mustStat(t, hfs, dir, "out/a/f")
				assertNotExist(t, hfs, dir, "out/b/f")
				assertSymlinkTarget(t, hfs, dir, "out/link", "b")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, hfs := newTestHashFS(t, hashfs.Option{})
			tc.setup(t, dir, hfs)
			hfs.ForgetAbsentFromLocal(t.Context(), dir, []path.Path{tc.query})
			tc.check(t, dir, hfs)
		})
	}
}

func TestForgetAbsentFromLocal_DirAndParentEdgeCases(t *testing.T) {
	t.Run("file_replaced_dir_ENOTDIR_dot_and_absent_subdir", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		writeAndFlush(t, hfs, dir, "out/d/f", "x", "cmd")
		mustMkdir(t, dir, "out/d/empty_sub")
		mustStat(t, hfs, dir, "out/d/empty_sub")
		mustRemove(t, dir, "out/d/empty_sub")
		hfs.Forget(ctx, dir, []path.Path{"out/d/empty_sub"})
		mustRemove(t, dir, "out/d")
		mustWrite(t, dir, "out/d", "file")

		hfs.ForgetAbsentFromLocal(ctx, dir, []path.Path{"out/d/empty_sub"})
		_, err := hfs.Stat(ctx, dir, "out/d/f")
		assertNonDirParentError(t, err, "d")
		if !mustStat(t, hfs, dir, "out/d").Mode().IsRegular() {
			t.Error("out/d want regular file")
		}

		writeAndFlush(t, hfs, dir, "out/d2/f", "x", "cmd")
		if runtime.GOOS != "windows" {
			mustSymlink(t, dir, "d2/.", "out/link_dot")
			mustStat(t, hfs, dir, "out/link_dot")
		}
		mustRemove(t, dir, "out/d2")
		mustWrite(t, dir, "out/d2", "file")
		query := path.Path("out/d2/f")
		if runtime.GOOS != "windows" {
			query = "out/link_dot/f"
		}
		hfs.ForgetAbsentFromLocal(ctx, dir, []path.Path{query})
		_, err = hfs.Stat(ctx, dir, "out/d2/f")
		assertNonDirParentError(t, err, "d2")
		if !mustStat(t, hfs, dir, "out/d2").Mode().IsRegular() {
			t.Error("out/d2 want regular file")
		}
	})

	t.Run("moved_dir_and_absent_dir_with_pending", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		mustWrite(t, dir, "out/dir1/a.txt", "a")
		mustWrite(t, dir, "out/dir1/sub/b.txt", "b")
		now := pastTime(5 * time.Second)
		for _, p := range []path.Path{"out/dir1", "out/dir1/a.txt", "out/dir1/sub/b.txt"} {
			updateLocalFromDisk(t, hfs, dir, p, now, "cmd-"+string(p))
		}
		_, err := hfs.ReadDir(ctx, dir, "out")
		mustNoErr(t, err)
		mustNoErr(t, os.Rename(filepath.Join(dir, "out/dir1"), filepath.Join(dir, "out/dir2")))
		hfs.ForgetAbsentFromLocal(ctx, dir, []path.Path{"out/dir1"})
		for _, p := range []path.Path{"out/dir1", "out/dir1/a.txt", "out/dir1/sub", "out/dir1/sub/b.txt"} {
			if _, err := hfs.StatIfExists(ctx, dir, p); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("StatIfExists(%q) = %v, want ErrNotExist", p, err)
			}
		}
		dents, err := hfs.ReadDir(ctx, dir, "out")
		mustNoErr(t, err)
		if slices.ContainsFunc(dents, func(de hashfs.DirEntry) bool { return de.Name() == "dir1" }) {
			t.Error("ReadDir(out) still lists moved dir1")
		}

		mustMkdir(t, dir, "out/pdir")
		updateLocalFromDisk(t, hfs, dir, "out/pdir", now, "cmd-pdir")
		mustNoErr(t, hfs.WriteFile(ctx, dir, "out/pdir/pending", []byte("p"), false, pastTime(time.Second), []byte("cmd-p"), nil))
		mustRemove(t, dir, "out/pdir")
		hfs.ForgetAbsentFromLocal(ctx, dir, []path.Path{"out/pdir"})
		hfs.ForgetAbsentFromLocal(ctx, dir, []path.Path{"out/pdir"})
		mustStat(t, hfs, dir, "out/pdir/pending")
	})
}

func TestForgetAbsentFromLocal_CanceledAndUnreadableGuards(t *testing.T) {
	skipSymlinkOnWindows(t)
	dir, hfs := newTestHashFS(t, hashfs.Option{})
	mustMkdir(t, dir, "out/a", "out/priv")
	mustSymlink(t, dir, "../a", "out/priv/link")
	writeAndFlush(t, hfs, dir, "out/a/f", "a", "cmd-a")
	mustStat(t, hfs, dir, "out/priv/link")
	mustRemove(t, dir, "out/a/f")

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	hfs.ForgetAbsentFromLocal(canceled, dir, []path.Path{"out/priv/link/f"})
	assertCmdHash(t, hfs, dir, "out/a/f", "cmd-a")
	if os.Geteuid() == 0 {
		return
	}
	privDir := filepath.Join(dir, "out/priv")
	mustNoErr(t, os.Chmod(privDir, 0o000))
	t.Cleanup(func() { mustNoErr(t, os.Chmod(privDir, 0o755)) })
	hfs.ForgetAbsentFromLocal(t.Context(), dir, []path.Path{"out/priv/link/f"})
	// Unreadable ancestor at or above root with ".." in rest must abort, not collapse lexically.
	privSub := filepath.Join(dir, "out/priv/sub")
	hfs.ForgetAbsentFromLocal(t.Context(), privSub, []path.Path{path.Path(filepath.ToSlash(privSub) + "/../../a/f")})
	mustNoErr(t, os.Chmod(privDir, 0o755))
	assertCmdHash(t, hfs, dir, "out/a/f", "cmd-a")
}

func TestForgetAbsentFromLocal_LiveDirReplacedBySymlink(t *testing.T) {
	skipSymlinkOnWindows(t)
	for _, tc := range []struct {
		name, subDir                                        string
		targetRel, queryRel                                 path.Path
		pending, symRoot, symAbove, uncachedRoot, emptyRoot bool
	}{
		{name: "depth1", subDir: "out/sub", targetRel: "out/real/f", queryRel: "out/sub/f"},
		{name: "depth2", subDir: "out/sub/nested", targetRel: "out/real/nested/f", queryRel: "out/sub/nested/f"},
		{name: "protected_pending", subDir: "out/sub", targetRel: "out/real/f", queryRel: "out/sub/f", pending: true},
		{name: "symlink_at_root", subDir: "out/sub", targetRel: "out/real/f", queryRel: "out/sub/f", symRoot: true},
		{name: "uncached_symlink_at_root", subDir: "out/sub", targetRel: "out/real/f", queryRel: "out/sub/f", symRoot: true, uncachedRoot: true},
		{name: "symlink_above_root", subDir: "out/sub", targetRel: "out/real/f", queryRel: "out/sub/f", symRoot: true, symAbove: true},
		{name: "empty_root_abs", subDir: "out/sub", targetRel: "out/real/f", queryRel: "out/sub/f", emptyRoot: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			base, hfs := newTestHashFS(t, hashfs.Option{})
			realRoot, callRoot := base, base
			if tc.symRoot {
				realRoot, callRoot = setupSymlinkedWorkspace(t, base, tc.symAbove)
			}
			cacheRoot := callRoot
			if tc.uncachedRoot {
				cacheRoot = realRoot
			}
			mustMkdir(t, realRoot, tc.subDir)
			mustStat(t, hfs, cacheRoot, path.Path(tc.subDir))
			if tc.pending {
				mustNoErr(t, hfs.WriteFile(ctx, cacheRoot, "out/sub/pending", []byte("keep"), false, pastTime(time.Second), []byte("cmd-pending"), nil))
			}
			writeAndFlush(t, hfs, cacheRoot, tc.targetRel, "x", "cmd")
			mustRemove(t, realRoot, string(tc.targetRel), "out/sub")
			mustSymlink(t, realRoot, "real", "out/sub")

			rootArg, queryArg := callRoot, tc.queryRel
			if tc.emptyRoot {
				rootArg = ""
				queryArg = path.Path(filepath.ToSlash(filepath.Join(callRoot, string(tc.queryRel))))
			}
			if tc.pending {
				hfs.ForgetAbsentFromLocal(ctx, rootArg, []path.Path{queryArg})
				assertCmdHash(t, hfs, cacheRoot, "out/sub/pending", "cmd-pending")
				mustStat(t, hfs, cacheRoot, tc.targetRel)
				return
			}
			hfs.ForgetAbsentFromLocal(ctx, rootArg, []path.Path{queryArg})
			assertNotExist(t, hfs, cacheRoot, tc.targetRel)
			assertSymlinkTarget(t, hfs, cacheRoot, "out/sub", "real")
		})
	}
}

func TestForgetAbsentFromLocal_SymlinkThenDotDot(t *testing.T) {
	skipSymlinkOnWindows(t)
	t.Run("valid_symlink_target", func(t *testing.T) {
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		mustMkdir(t, dir, "out/deep/er", "out/deep/x", "out/x")
		mustSymlink(t, dir, "deep///er", "out/sub")
		mustSymlink(t, dir, "sub/../x", "out/link")
		writeAndFlush(t, hfs, dir, "out/deep/x/gone.o", "deep", "cmd-deep")
		writeAndFlush(t, hfs, dir, "out/x/gone.o", "lexical", "cmd-lex")
		mustRemove(t, dir, "out/deep/x/gone.o", "out/x/gone.o")
		hfs.ForgetAbsentFromLocal(t.Context(), dir, []path.Path{"out/link/gone.o"})
		assertNotExist(t, hfs, dir, "out/deep/x/gone.o")
		mustStat(t, hfs, dir, "out/x/gone.o")
	})

	for _, tc := range []struct{ name, mode string }{
		{"missing_cached_dir", "missing"},
		{"file_replaced_cached_dir", "file"},
		{"pending_remote_dir", "pending_dir"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, hfs := newTestHashFS(t, hashfs.Option{})
			mustMkdir(t, dir, "out/x")
			mustSymlink(t, dir, "sub/../x", "out/link")
			mustStat(t, hfs, dir, "out/link")
			writeAndFlush(t, hfs, dir, "out/x/f", "keep", "cmd-x")
			mustRemove(t, dir, "out/x/f")
			if tc.mode == "pending_dir" {
				writeBWoB(t, hfs, dir, "out/sub", "", true, false)
			} else {
				mustMkdir(t, dir, "out/sub")
				mustStat(t, hfs, dir, "out/sub")
				mustRemove(t, dir, "out/sub")
				if tc.mode == "file" {
					mustWrite(t, dir, "out/sub", "file")
				}
			}
			hfs.ForgetAbsentFromLocal(t.Context(), dir, []path.Path{"out/link/f"})
			assertCmdHash(t, hfs, dir, "out/x/f", "cmd-x")
			if tc.mode == "file" && !mustStat(t, hfs, dir, "out/sub").Mode().IsRegular() {
				t.Error("out/sub want regular file")
			}
		})
	}
}

func TestForgetAbsentFromLocal_ConcurrentRaces(t *testing.T) {
	startBG := func(t *testing.T, hfs *hashfs.HashFS, dir string, rel path.Path) {
		t.Helper()
		ctx, stop := t.Context(), make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					hfs.ForgetAbsentFromLocal(ctx, dir, []path.Path{rel})
				}
			}
		})
		t.Cleanup(func() { close(stop); wg.Wait() })
	}

	t.Run("pending_write_not_lost", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		p := path.New("gen/p")
		mustMkdir(t, dir, "gen")
		startBG(t, hfs, dir, p)
		n := 500
		if testing.Short() {
			n = 50
		}
		for i := range n {
			hfs.Forget(ctx, dir, []path.Path{p})
			mustWrite(t, dir, "gen/p", "old")
			mustStat(t, hfs, dir, p)
			mustRemove(t, dir, "gen/p")
			mustNoErr(t, hfs.WriteFile(ctx, dir, p, []byte("new"), false, pastTime(time.Second), []byte("cmd-b"), nil))
			if fi := mustStat(t, hfs, dir, p); string(fi.CmdHash()) != "cmd-b" {
				t.Fatalf("iter %d: CmdHash = %q, want cmd-b", i, fi.CmdHash())
			}
		}
	})

	t.Run("dir_recreation_not_marked_absent", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		mustMkdir(t, dir, "out/d")
		mustStat(t, hfs, dir, "out/d")
		startBG(t, hfs, dir, "out/d")
		n := 200
		if testing.Short() {
			n = 40
		}
		for i := range n {
			mustRemove(t, dir, "out/d")
			mustNoErr(t, hfs.Mkdir(ctx, dir, "out/d", []byte("cmd-dir"), nil))
			dents, err := hfs.ReadDir(ctx, dir, "out")
			mustNoErr(t, err)
			if !slices.ContainsFunc(dents, func(de hashfs.DirEntry) bool { return de.Name() == "d" }) {
				t.Fatalf("iter %d: out/d hidden as absentOnDisk", i)
			}
		}
	})

	t.Run("dir_eviction_does_not_orphan_store", func(t *testing.T) {
		skipSymlinkOnWindows(t)
		ctx := t.Context()
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		mustMkdir(t, dir, "out/real")
		rounds := 100
		if testing.Short() {
			rounds = 20
		}
		for i := range rounds {
			dRel := fmt.Sprintf("out/d_%d", i)
			mustMkdir(t, dir, dRel)
			mustStat(t, hfs, dir, path.Path(dRel))
			mustRemove(t, dir, dRel)
			mustSymlink(t, dir, "real", dRel)
			outRel := path.Path(fmt.Sprintf("%s/out_%d.o", dRel, i))
			start := make(chan struct{})
			var wg sync.WaitGroup
			var writeErr error
			wg.Go(func() { <-start; hfs.ForgetAbsentFromLocal(ctx, dir, []path.Path{path.Path(dRel + "/other")}) })
			wg.Go(func() {
				<-start
				writeErr = hfs.WriteFile(ctx, dir, outRel, []byte("payload"), false, pastTime(time.Second), []byte("cmd-out"), nil)
			})
			close(start)
			wg.Wait()
			mustNoErr(t, writeErr)
			assertCmdHash(t, hfs, dir, outRel, "cmd-out")
		}
	})
}

func TestForgetAbsentFromLocal_BWoBAndPendingProtection(t *testing.T) {
	for _, tc := range []struct {
		name          string
		symTarget     string
		isDir, flush  bool
		entry, target path.Path
		remove        string
		wantPreserved bool
	}{
		{"pending_file_preserved", "", false, false, "out/sub/p.o", "out/sub/p.o", "", true},
		{"pending_symlink_preserved", "real", false, false, "out/link", "out/link/child.txt", "", true},
		{"unflushed_bwob_dir_preserved", "", true, false, "out/bdir", "out/bdir", "", true},
		{"flushed_bwob_dir_preserved", "", true, true, "out/bdir", "out/bdir", "out/bdir", true},
		{"flushed_bwob_file_deleted_pruned", "", false, true, "out/sub/bwob.o", "out/sub/bwob.o", "out/sub", false},
		{"flushed_bwob_file_under_dir_pruned", "", false, true, "out/sub/bwob.o", "out/sub", "out/sub", false},
		{"flushed_bwob_file_ancestor_dropped", "", false, true, "out/bwob.o", "out/bwob.o/child.txt", "out/bwob.o", false},
		{"flushed_bwob_symlink_ancestor_dropped", "real", false, true, "out/link", "out/link/child.txt", "out/link", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.symTarget != "" {
				skipSymlinkOnWindows(t)
			}
			dir, hfs := newTestHashFS(t, hashfs.Option{})
			writeBWoB(t, hfs, dir, tc.entry, tc.symTarget, tc.isDir, tc.flush)
			if tc.remove != "" {
				mustRemove(t, dir, tc.remove)
			}
			hfs.ForgetAbsentFromLocal(t.Context(), dir, []path.Path{tc.target})
			if tc.wantPreserved {
				assertCmdHash(t, hfs, dir, tc.entry, "cmd-bwob")
			} else if _, err := hfs.StatIfExists(t.Context(), dir, tc.entry); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("StatIfExists(%q) = %v, want ErrNotExist", tc.entry, err)
			}
		})
	}
}

func TestForgetAbsentFromLocal_EvictedDirAndLeafReplacement(t *testing.T) {
	t.Run("dir_replaced_by_symlink_to_uncached_or_negative_or_absent_target", func(t *testing.T) {
		skipSymlinkOnWindows(t)
		for _, tc := range []struct {
			name  string
			setup func(t *testing.T, dir string, hfs *hashfs.HashFS)
		}{
			{
				name:  "uncached_absent",
				setup: func(t *testing.T, dir string, hfs *hashfs.HashFS) {},
			},
			{
				name: "negative_cached",
				setup: func(t *testing.T, dir string, hfs *hashfs.HashFS) {
					assertNotExist(t, hfs, dir, "out/real/f")
				},
			},
			{
				name: "already_absent_dir",
				setup: func(t *testing.T, dir string, hfs *hashfs.HashFS) {
					mustMkdir(t, dir, "out/real/f")
					mustStat(t, hfs, dir, "out/real/f")
					mustRemove(t, dir, "out/real/f")
					hfs.Forget(t.Context(), dir, []path.Path{"out/real/f"})
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir, hfs := newTestHashFS(t, hashfs.Option{})
				mustMkdir(t, dir, "out/real")
				tc.setup(t, dir, hfs)
				writeAndFlush(t, hfs, dir, "out/sub/f", "x", "cmd")
				mustRemove(t, dir, "out/sub")
				mustSymlink(t, dir, "real", "out/sub")
				hfs.ForgetAbsentFromLocal(t.Context(), dir, []path.Path{"out/sub/f"})
				assertSymlinkTarget(t, hfs, dir, "out/sub", "real")
				assertNotExist(t, hfs, dir, "out/sub/f")
			})
		}
	})

	t.Run("leaf_dir_replaced_by_file_or_symlink_evicted", func(t *testing.T) {
		for _, kind := range []string{"file", "symlink", "already_absent_replaced"} {
			t.Run(kind, func(t *testing.T) {
				if kind != "file" {
					skipSymlinkOnWindows(t)
				}
				ctx := t.Context()
				dir, hfs := newTestHashFS(t, hashfs.Option{})
				mustMkdir(t, dir, "out/real/child")
				writeAndFlush(t, hfs, dir, "out/sub/child/stale.o", "s", "cmd-s")
				mustStat(t, hfs, dir, "out/sub/child")
				if kind == "already_absent_replaced" {
					mustRemove(t, dir, "out/sub")
					hfs.ForgetAbsentFromLocal(ctx, dir, []path.Path{"out/sub"})
					mustSymlink(t, dir, "real", "out/sub")
					hfs.ForgetAbsentFromLocal(ctx, dir, []path.Path{"out/sub"})
					assertSymlinkTarget(t, hfs, dir, "out/sub", "real")
					return
				}
				mustRemove(t, dir, "out/sub")
				if kind == "file" {
					mustWrite(t, dir, "out/sub", "now-file")
				} else {
					mustSymlink(t, dir, "real", "out/sub")
				}
				hfs.ForgetAbsentFromLocal(ctx, dir, []path.Path{"out/sub"})
				if kind == "file" {
					if fi := mustStat(t, hfs, dir, "out/sub"); !fi.Mode().IsRegular() {
						t.Errorf("Stat(out/sub).Mode() = %v, want regular file", fi.Mode())
					}
				} else {
					assertSymlinkTarget(t, hfs, dir, "out/sub", "real")
					if _, err := hfs.StatIfExists(ctx, dir, "out/sub/child/stale.o"); !errors.Is(err, fs.ErrNotExist) {
						t.Errorf("StatIfExists(out/sub/child/stale.o) = %v, want ErrNotExist", err)
					}
				}
			})
		}
	})

	t.Run("negative_cached_entries_pruned", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		mustMkdir(t, dir, "out/d")
		assertNotExist(t, hfs, dir, "out/d/missing.o")
		hfs.ForgetAbsentFromLocal(ctx, dir, []path.Path{"out/d/missing.o"})
		mustWrite(t, dir, "out/d/missing.o", "new")
		mustStat(t, hfs, dir, "out/d/missing.o")

		mustRemove(t, dir, "out/d")
		hfs.ForgetAbsentFromLocal(ctx, dir, []path.Path{"out/d"})
		assertNotExist(t, hfs, dir, "out/d/neg2.o")
		hfs.ForgetAbsentFromLocal(ctx, dir, []path.Path{"out/d"})
		if _, err := hfs.StatIfExists(ctx, dir, "out/d"); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("StatIfExists(out/d) = %v, want ErrNotExist", err)
		}

		mustMkdir(t, dir, "out/d2")
		assertNotExist(t, hfs, dir, "out/d2/neg.o")
		mustRemove(t, dir, "out/d2")
		mustWrite(t, dir, "out/d2", "file")
		hfs.ForgetAbsentFromLocal(ctx, dir, []path.Path{"out/d2/neg.o"})
		if !mustStat(t, hfs, dir, "out/d2").Mode().IsRegular() {
			t.Error("out/d2 want regular file")
		}
	})

	t.Run("dot_root_bwob_symlink_and_symlink_dir_input_cache", func(t *testing.T) {
		skipSymlinkOnWindows(t)
		ctx := t.Context()

		// root == "." still evicts stale directories.
		dotDir, dotHFS := newTestHashFS(t, hashfs.Option{})
		t.Chdir(dotDir)
		mustMkdir(t, dotDir, "out/sub", "out/real")
		writeAndFlush(t, dotHFS, ".", "out/sub/f", "x", "cmd")
		mustRemove(t, dotDir, "out/sub")
		mustSymlink(t, dotDir, "real", "out/sub")
		dotHFS.ForgetAbsentFromLocal(ctx, ".", []path.Path{"out/sub/f"})
		assertSymlinkTarget(t, dotHFS, ".", "out/sub", "real")

		// BWoB dir coinciding with an on-disk symlink must abort without traversing symlink.
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		mustMkdir(t, dir, "out/outside/sub")
		mustSymlink(t, dir, "../../target", "out/outside/sub/inner")
		mustSymlink(t, dir, "outside", "out/bdir")
		writeBWoB(t, hfs, dir, "out/bdir", "", true, false)
		writeAndFlush(t, hfs, dir, "out/target/keep.o", "k", "cmd-keep")
		mustRemove(t, dir, "out/target/keep.o")
		hfs.ForgetAbsentFromLocal(ctx, dir, []path.Path{"out/bdir/sub/inner/keep.o"})
		assertCmdHash(t, hfs, dir, "out/target/keep.o", "cmd-keep")

		// Symlink-keyed dirInputCache invalidated when downstream dir drops for uncached leaf.
		mustMkdir(t, dir, "out/real2/dir/sub")
		mustWrite(t, dir, "out/real2/dir/sub/a.txt", "a")
		mustSymlink(t, dir, "real2", "out/link2")
		assertEntriesLen(t, hfs, dir, "out/link2/dir/", 1)
		mustRemove(t, dir, "out/real2/dir/sub")
		mustWrite(t, dir, "out/real2/dir/sub", "now-file")
		hfs.ForgetAbsentFromLocal(ctx, dir, []path.Path{"out/link2/dir/sub/uncached"})
		ents, err := hfs.Entries(ctx, dir, []path.Path{"out/link2/dir/"})
		mustNoErr(t, err)
		if len(ents) != 1 || ents[0].Name != "out/link2/dir/sub" {
			t.Errorf("Entries(out/link2/dir/) = %v, want [out/link2/dir/sub]", ents)
		}

		// Evicting an already-absent leaf dir replaced by a file still invalidates symlink dirInputCache.
		mustMkdir(t, dir, "out/real3/dir/sub")
		mustWrite(t, dir, "out/real3/dir/keep.txt", "k")
		mustSymlink(t, dir, "real3", "out/link3")
		mustStat(t, hfs, dir, "out/real3/dir/sub")
		mustRemove(t, dir, "out/real3/dir/sub")
		hfs.ForgetAbsentFromLocal(ctx, dir, []path.Path{"out/real3/dir/sub"})
		past := time.Now().Add(-10 * time.Second).Truncate(time.Second)
		mustNoErr(t, os.Chtimes(filepath.Join(dir, "out/real3/dir"), past, past))
		ents, err = hfs.Entries(ctx, dir, []path.Path{"out/link3/dir/"})
		mustNoErr(t, err)
		if len(ents) != 1 || ents[0].Name != "out/link3/dir/keep.txt" {
			t.Fatalf("Entries(out/link3/dir/) before replace = %v, want [out/link3/dir/keep.txt]", ents)
		}
		mustWrite(t, dir, "out/real3/dir/sub", "now-file")
		hfs.ForgetAbsentFromLocal(ctx, dir, []path.Path{"out/link3/dir/sub"})
		ents, err = hfs.Entries(ctx, dir, []path.Path{"out/link3/dir/"})
		mustNoErr(t, err)
		var gotNames []path.Path
		for _, ent := range ents {
			gotNames = append(gotNames, ent.Name)
		}
		slices.Sort(gotNames)
		if !slices.Equal(gotNames, []path.Path{"out/link3/dir/keep.txt", "out/link3/dir/sub"}) {
			t.Errorf("Entries(out/link3/dir/) = %v, want [out/link3/dir/keep.txt out/link3/dir/sub]", gotNames)
		}
	})

	t.Run("fileinfo_protected_and_enotdir_probe", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		mustWrite(t, dir, "out/reg", "body")
		fi := mustStat(t, hfs, dir, "out/reg")
		if fi.IsProtectedOutput() || !fi.IsLocalReady() {
			t.Errorf("local file: protected=%t localReady=%t, want false, true", fi.IsProtectedOutput(), fi.IsLocalReady())
		}
		_, err := hfs.Stat(ctx, dir, "out/reg/child")
		if !errors.Is(err, syscall.ENOTDIR) && !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Stat(out/reg/child) = %v, want ENOTDIR or ErrNotExist", err)
		}
		writeBWoB(t, hfs, dir, "out/pending.o", "", false, false)
		pfi := mustStat(t, hfs, dir, "out/pending.o")
		if !pfi.IsProtectedOutput() || pfi.IsLocalReady() {
			t.Errorf("pending file: protected=%t localReady=%t, want true, false", pfi.IsProtectedOutput(), pfi.IsLocalReady())
		}
		writeBWoB(t, hfs, dir, "out/bdir", "", true, true)
		bfi := mustStat(t, hfs, dir, "out/bdir")
		if !bfi.IsProtectedOutput() || !bfi.IsLocalReady() {
			t.Errorf("flushed BWoB dir: protected=%t localReady=%t, want true, true", bfi.IsProtectedOutput(), bfi.IsLocalReady())
		}
	})
}
