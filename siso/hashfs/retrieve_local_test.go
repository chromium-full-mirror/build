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
	"sync"
	"testing"
	"time"

	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

func retrieveAndUpdateLocal(t *testing.T, hfs *hashfs.HashFS, dir string, rels []path.Path, cmdhash string) {
	t.Helper()
	ctx := t.Context()
	ents := hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, rels)
	if len(ents) != len(rels) {
		t.Fatalf("RetrieveUpdateEntriesFromLocal(%v) len = %d, want %d", rels, len(ents), len(rels))
	}
	now := pastTime(time.Second)
	for i := range ents {
		ents[i].ModTime, ents[i].UpdatedTime = now, now
		ents[i].CmdHash, ents[i].IsChanged = []byte(cmdhash), true
	}
	mustNoErr(t, hfs.Update(ctx, dir, ents))
}

func mustWritePending(t *testing.T, hfs *hashfs.HashFS, dir string, rel path.Path, body, cmdhash string) {
	t.Helper()
	mustNoErr(t, hfs.WriteFile(t.Context(), dir, rel, []byte(body), false, pastTime(time.Second), []byte(cmdhash), nil))
}

func updatePendingSymlink(t *testing.T, hfs *hashfs.HashFS, dir string, rel path.Path, target, cmdhash string) {
	t.Helper()
	now := pastTime(time.Second)
	mustNoErr(t, hfs.Update(t.Context(), dir, []hashfs.UpdateEntry{{
		Name: rel, Entry: &merkletree.Entry{Name: rel, Target: target},
		Mode: 0o777 | fs.ModeSymlink, ModTime: now, UpdatedTime: now,
		CmdHash: []byte(cmdhash), IsChanged: true,
	}}))
}

func assertRetrieveEmpty(t *testing.T, hfs *hashfs.HashFS, dir string, rels ...path.Path) {
	t.Helper()
	if got := hfs.RetrieveUpdateEntriesFromLocal(t.Context(), dir, rels); len(got) != 0 {
		t.Fatalf("RetrieveUpdateEntriesFromLocal(%v) = %v, want empty", rels, got)
	}
}

func TestRetrieveUpdateEntriesFromLocal_NonDirAndDirTransitions(t *testing.T) {
	t.Run("file_replaced_by_dir_parent", func(t *testing.T) {
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		writeAndFlush(t, hfs, dir, "out/gen", "old-file", "old-cmd")
		mustRemove(t, dir, "out/gen")
		mustWrite(t, dir, "out/gen/child", "new-child")

		retrieveAndUpdateLocal(t, hfs, dir, []path.Path{"out/gen/child"}, "child-cmd")
		if !mustStat(t, hfs, dir, "out/gen").IsDir() {
			t.Error("Stat(out/gen).IsDir() = false, want true")
		}
		if got, err := hfs.ReadFile(t.Context(), dir, "out/gen/child"); err != nil || string(got) != "new-child" {
			t.Errorf("ReadFile = %q, %v; want new-child", got, err)
		}
	})

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, dir string, hfs *hashfs.HashFS)
	}{
		{"regular_file_to_dir", func(t *testing.T, dir string, hfs *hashfs.HashFS) {
			writeAndFlush(t, hfs, dir, "out/target", "old-file", "old-cmd")
			mustRemove(t, dir, "out/target")
		}},
		{"negative_cache_to_dir", func(t *testing.T, dir string, hfs *hashfs.HashFS) {
			mustMkdir(t, dir, "out")
			assertNotExist(t, hfs, dir, "out/target")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, hfs := newTestHashFS(t, hashfs.Option{})
			tc.setup(t, dir, hfs)
			mustMkdir(t, dir, "out/target")
			retrieveAndUpdateLocal(t, hfs, dir, []path.Path{"out/target"}, "dir-cmd")
			if !mustStat(t, hfs, dir, "out/target").IsDir() {
				t.Error("Stat(out/target).IsDir() = false, want true")
			}
		})
	}

	t.Run("symlink_replaced_by_dir_parent", func(t *testing.T) {
		skipSymlinkOnWindows(t)
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		writeAndFlush(t, hfs, dir, "out/real/keep", "real-keep", "keep-cmd")
		mustSymlink(t, dir, "real", "out/link")
		mustStat(t, hfs, dir, "out/link")
		mustRemove(t, dir, "out/link")
		mustWrite(t, dir, "out/link/keep", "dir-keep")

		retrieveAndUpdateLocal(t, hfs, dir, []path.Path{"out/link/keep"}, "dir-cmd")
		assertCmdHash(t, hfs, dir, "out/real/keep", "keep-cmd")
		if got, err := hfs.ReadFile(t.Context(), dir, "out/link/keep"); err != nil || string(got) != "dir-keep" {
			t.Errorf("ReadFile = %q, %v; want dir-keep", got, err)
		}
	})
}

func TestRetrieveUpdateEntriesFromLocal_CachedDirParentReplacedBySymlink(t *testing.T) {
	skipSymlinkOnWindows(t)

	t.Run("target_dir_and_dirInputCache", func(t *testing.T) {
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		mustMkdir(t, dir, "out/d", "out/real")
		mustWrite(t, dir, "out/real/existing.txt", "old")
		mustStat(t, hfs, dir, "out/d")
		assertEntriesLen(t, hfs, dir, "out/real/", 1)

		mustRemove(t, dir, "out/d")
		mustSymlink(t, dir, "real", "out/d")
		mustWrite(t, dir, "out/real/child", "via-link")
		retrieveAndUpdateLocal(t, hfs, dir, []path.Path{"out/d/child"}, "child-cmd")

		assertSymlinkTarget(t, hfs, dir, "out/d", "real")
		assertCmdHash(t, hfs, dir, "out/real/child", "child-cmd")
		assertEntriesLen(t, hfs, dir, "out/real/", 2)
	})

	t.Run("target_parent_was_file", func(t *testing.T) {
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		mustMkdir(t, dir, "out/d")
		writeAndFlush(t, hfs, dir, "out/real", "was-file", "old-cmd")
		mustStat(t, hfs, dir, "out/d")
		mustRemove(t, dir, "out/d", "out/real")
		mustSymlink(t, dir, "real", "out/d")
		mustWrite(t, dir, "out/real/child", "ok")

		retrieveAndUpdateLocal(t, hfs, dir, []path.Path{"out/d/child"}, "child-cmd")
		if !mustStat(t, hfs, dir, "out/real").IsDir() {
			t.Error("Stat(out/real).IsDir() = false, want true")
		}
		mustStat(t, hfs, dir, "out/real/child")
	})

	t.Run("target_leaf_was_dir", func(t *testing.T) {
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		mustMkdir(t, dir, "out/d", "out/real/child")
		writeAndFlush(t, hfs, dir, "out/real/child/old.txt", "old", "old-cmd")
		updateLocalFromDisk(t, hfs, dir, "out/real/child", pastTime(5*time.Second), "old-dir-cmd")
		mustStat(t, hfs, dir, "out/d")
		mustRemove(t, dir, "out/d", "out/real/child")
		mustSymlink(t, dir, "real", "out/d")
		mustWrite(t, dir, "out/real/child", "now-file")

		ents := hfs.RetrieveUpdateEntriesFromLocal(t.Context(), dir, []path.Path{"out/d/child"})
		if len(ents) != 1 || len(ents[0].CmdHash) != 0 {
			t.Fatalf("RetrieveUpdateEntriesFromLocal = %+v, want 1 entry with empty CmdHash", ents)
		}
		if mustStat(t, hfs, dir, "out/real/child").IsDir() {
			t.Error("Stat(out/real/child).IsDir() = true, want false")
		}
	})

	for _, tc := range []struct {
		name                        string
		symRoot, symAbove, statReal bool
	}{
		{name: "nested_depth2"},
		{name: "nested_depth2_uncached_symlink_root", symRoot: true, statReal: true},
		{name: "nested_depth2_symlink_above_root", symRoot: true, symAbove: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, hfs := newTestHashFS(t, hashfs.Option{})
			realRoot, callRoot := base, base
			if tc.symRoot {
				realRoot, callRoot = setupSymlinkedWorkspace(t, base, tc.symAbove)
			}
			statRoot := callRoot
			if tc.statReal {
				statRoot = realRoot
			}
			mustMkdir(t, realRoot, "out/d/sub", "out/real/sub")
			mustStat(t, hfs, statRoot, "out/d/sub")
			mustRemove(t, realRoot, "out/d")
			mustSymlink(t, realRoot, "real", "out/d")
			mustWrite(t, realRoot, "out/real/sub/child", "via-link")

			retrieveAndUpdateLocal(t, hfs, callRoot, []path.Path{"out/d/sub/child"}, "child-cmd")
			assertSymlinkTarget(t, hfs, callRoot, "out/d", "real")
			assertCmdHash(t, hfs, callRoot, "out/real/sub/child", "child-cmd")
		})
	}

	t.Run("nested_depth2_missing_and_protected", func(t *testing.T) {
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		mustMkdir(t, dir, "out/d/sub", "out/real/sub")
		mustStat(t, hfs, dir, "out/d/sub")
		writeAndFlush(t, hfs, dir, "out/real/sub/gone", "gone", "cmd-gone")
		mustWritePending(t, hfs, dir, "out/real/sub/pending", "pending", "cmd-pending")
		mustRemove(t, dir, "out/real/sub/gone", "out/d")
		mustSymlink(t, dir, "real", "out/d")

		assertRetrieveEmpty(t, hfs, dir, "out/d/sub/pending", "out/d/sub/gone")
		assertNotExist(t, hfs, dir, "out/real/sub/gone")
		assertCmdHash(t, hfs, dir, "out/real/sub/pending", "cmd-pending")
	})
}

func TestRetrieveUpdateEntriesFromLocal_MissingThroughRemovedSymlinkPreservesPending(t *testing.T) {
	skipSymlinkOnWindows(t)
	dir, hfs := newTestHashFS(t, hashfs.Option{})
	mustWritePending(t, hfs, dir, "out/real/pending.o", "pending", "pending-cmd")
	mustSymlink(t, dir, "real", "out/link")
	mustStat(t, hfs, dir, "out/link")
	mustRemove(t, dir, "out/link")

	assertRetrieveEmpty(t, hfs, dir, "out/link/pending.o")
	assertNotExist(t, hfs, dir, "out/link")
	assertCmdHash(t, hfs, dir, "out/real/pending.o", "pending-cmd")
}

func TestRetrieveUpdateEntriesFromLocal_CanceledAndUnreadableGuards(t *testing.T) {
	t.Run("canceled_context", func(t *testing.T) {
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		writeAndFlush(t, hfs, dir, "out/keep.o", "keep", "cmd-keep")
		mustRemove(t, dir, "out/keep.o")
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if got := hfs.RetrieveUpdateEntriesFromLocal(canceled, dir, []path.Path{"out/keep.o"}); len(got) != 0 {
			t.Errorf("RetrieveUpdateEntriesFromLocal(canceled) = %v, want []", got)
		}
		assertCmdHash(t, hfs, dir, "out/keep.o", "cmd-keep")
	})

	t.Run("unreadable_parent", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("requires non-root unix chmod semantics")
		}
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		writeAndFlush(t, hfs, dir, "out/priv/keep", "secret", "keep-cmd")
		privDir := filepath.Join(dir, "out/priv")
		mustNoErr(t, os.Chmod(privDir, 0o000))
		t.Cleanup(func() { mustNoErr(t, os.Chmod(privDir, 0o755)) })
		mustWrite(t, dir, "out/other/f", "ok")

		ents := hfs.RetrieveUpdateEntriesFromLocal(t.Context(), dir, []path.Path{"out/priv/keep", "out/other/f"})
		if len(ents) != 1 || ents[0].Name != "out/other/f" {
			t.Errorf("RetrieveUpdateEntriesFromLocal = %v, want [out/other/f]", ents)
		}
		mustNoErr(t, os.Chmod(privDir, 0o755))
		assertCmdHash(t, hfs, dir, "out/priv/keep", "keep-cmd")
	})
}

func TestRetrieveUpdateEntriesFromLocal_DirInputCacheInvalidation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		linkParent string
		linkTarget string
		reportPath path.Path
	}{
		{"cached_symlink_parent", "out/link", "real", "out/link/dir/b.txt"},
		{"uncached_symlink_parent", "out/sub/link", "../real/dir", "out/sub/link/b.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			skipSymlinkOnWindows(t)
			dir, hfs := newTestHashFS(t, hashfs.Option{})
			mustWrite(t, dir, "out/real/dir/a.txt", "a")
			mustSymlink(t, dir, tc.linkTarget, tc.linkParent)
			assertEntriesLen(t, hfs, dir, "out/real/dir/", 1)

			mustWrite(t, dir, "out/real/dir/b.txt", "b")
			retrieveAndUpdateLocal(t, hfs, dir, []path.Path{tc.reportPath}, "cmd-b")
			assertEntriesLen(t, hfs, dir, "out/real/dir/", 2)
		})
	}

	for _, tc := range []struct {
		name       string
		writeRel   path.Path
		wantBefore path.Path
		removeRel  string
		reportRel  path.Path
	}{
		{"missing_file_under_pending_symlink", "out/real/dir/a", "out/link/dir/a", "out/real/dir/a", "out/link/dir/a"},
		{"missing_subdir_under_pending_symlink", "out/real/dir/sub/f", "out/link/dir/sub/f", "out/real/dir/sub", "out/link/dir/sub"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			skipSymlinkOnWindows(t)
			ctx := t.Context()
			dir, hfs := newTestHashFS(t, hashfs.Option{})
			writeAndFlush(t, hfs, dir, tc.writeRel, "x", "cmd")
			updatePendingSymlink(t, hfs, dir, "out/link", "real", "cmd-link")
			before, err := hfs.Entries(ctx, dir, []path.Path{"out/link/dir/"})
			if err != nil || len(before) != 1 || before[0].Name != tc.wantBefore {
				t.Fatalf("Entries(before) = %v, %v; want [%s]", before, err, tc.wantBefore)
			}
			mustRemove(t, dir, tc.removeRel)
			assertRetrieveEmpty(t, hfs, dir, tc.reportRel)
			after, err := hfs.Entries(ctx, dir, []path.Path{"out/link/dir/"})
			if err != nil || len(after) != 1 || after[0].Name != "out/link/dir" {
				t.Errorf("Entries(after) = %v, %v; want [out/link/dir]", after, err)
			}
		})
	}

	for _, tc := range []struct {
		name        string
		extraLinks  []string
		cachedFiles []path.Path
		report      []path.Path
		checkLinks  []path.Path
	}{
		{
			name:        "evicted_target_dir_replaced_by_file_invalidates_symlink_cache",
			cachedFiles: []path.Path{"out/real/d/f"},
			report:      []path.Path{"out/link/d/f"},
			checkLinks:  []path.Path{"out/link/d"},
		},
		{
			name:        "evicted_target_dir_uncached_child_invalidates_symlink_cache",
			cachedFiles: []path.Path{"out/real/d/f"},
			report:      []path.Path{"out/link/d/uncached"},
			checkLinks:  []path.Path{"out/link/d"},
		},
		{
			name:        "prior_batch_path_evicted_target_invalidates_symlink_cache",
			cachedFiles: []path.Path{"out/real/d/f", "out/real/d/g"},
			report:      []path.Path{"out/real/d/f", "out/link/d/g"},
			checkLinks:  []path.Path{"out/link/d"},
		},
		{
			name:        "two_symlinks_same_evicted_target_invalidate_both_caches",
			extraLinks:  []string{"out/link2"},
			cachedFiles: []path.Path{"out/real/d/f"},
			report:      []path.Path{"out/link/d/f", "out/link2/d/f"},
			checkLinks:  []path.Path{"out/link/d", "out/link2/d"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			skipSymlinkOnWindows(t)
			ctx := t.Context()
			dir, hfs := newTestHashFS(t, hashfs.Option{})
			for _, f := range tc.cachedFiles {
				writeAndFlush(t, hfs, dir, f, "x", "cmd")
			}
			for _, link := range append([]string{"out/link"}, tc.extraLinks...) {
				mustSymlink(t, dir, "real", link)
				mustStat(t, hfs, dir, path.Path(link))
				assertEntriesLen(t, hfs, dir, path.Path(link+"/d/"), len(tc.cachedFiles))
			}

			mustRemove(t, dir, "out/real/d")
			mustWrite(t, dir, "out/real/d", "now-file")
			assertRetrieveEmpty(t, hfs, dir, tc.report...)
			for _, link := range tc.checkLinks {
				after, err := hfs.Entries(ctx, dir, []path.Path{path.Path(string(link) + "/")})
				if err != nil || len(after) != 1 || after[0].Name != link {
					t.Errorf("Entries(%s/) after target dir->file = %v, %v; want [%s]", link, after, err, link)
				}
			}
		})
	}

	for _, tc := range []struct {
		name                  string
		useSymlink            bool
		entriesDir, reportRel path.Path
	}{
		{"new_dir_direct", false, "out/parent/", "out/parent/newdir"},
		{"new_dir_through_symlink", true, "out/link/parent/", "out/link/parent/newdir"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.useSymlink {
				skipSymlinkOnWindows(t)
			}
			dir, hfs := newTestHashFS(t, hashfs.Option{})
			parentRel := "out/parent"
			if tc.useSymlink {
				parentRel = "out/real/parent"
				mustSymlink(t, dir, "real", "out/link")
			}
			mustWrite(t, dir, parentRel+"/keep", "k")
			if tc.useSymlink {
				mustStat(t, hfs, dir, "out/link")
			}
			assertEntriesLen(t, hfs, dir, tc.entriesDir, 1)
			mustMkdir(t, dir, parentRel+"/newdir")
			got := hfs.RetrieveUpdateEntriesFromLocal(t.Context(), dir, []path.Path{tc.reportRel})
			if len(got) != 1 || got[0].Name != tc.reportRel {
				t.Fatalf("RetrieveUpdateEntriesFromLocal = %v, want [%s]", got, tc.reportRel)
			}
			assertEntriesLen(t, hfs, dir, tc.entriesDir, 2)
		})
	}
}

func TestRetrieveUpdateEntriesFromLocal_ResolvedParentsAndSymlinkChains(t *testing.T) {
	skipSymlinkOnWindows(t)

	t.Run("dotdot_and_consecutive_slashes", func(t *testing.T) {
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		mustMkdir(t, dir, "out/deep/er", "out/deep/x")
		writeAndFlush(t, hfs, dir, "out/deep/x/existing.o", "old", "cmd-old")
		mustSymlink(t, dir, "deep//er", "out/sub")
		mustSymlink(t, dir, "sub//..//x", "out/link")
		assertEntriesLen(t, hfs, dir, "out/deep/x/", 1)

		mustWrite(t, dir, "out/deep/x/new.o", "new")
		retrieveAndUpdateLocal(t, hfs, dir, []path.Path{"out/link/new.o"}, "cmd-new")
		assertEntriesLen(t, hfs, dir, "out/deep/x/", 2)

		mustRemove(t, dir, "out/deep/x/new.o")
		assertRetrieveEmpty(t, hfs, dir, "out/link/new.o")
		assertNotExist(t, hfs, dir, "out/deep/x/new.o")
	})

	t.Run("stale_non_dir_behind_symlink_ancestor", func(t *testing.T) {
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		mustWrite(t, dir, "out/real", "file")
		mustSymlink(t, dir, "real", "out/link")
		mustStat(t, hfs, dir, "out/link")
		mustStat(t, hfs, dir, "out/real")
		mustRemove(t, dir, "out/real")
		mustWrite(t, dir, "out/real/a.txt", "a")
		mustWrite(t, dir, "out/real/b.txt", "b")

		retrieveAndUpdateLocal(t, hfs, dir, []path.Path{"out/link/a.txt", "out/link/b.txt"}, "cmd")
		for _, rel := range []path.Path{"out/link/a.txt", "out/link/b.txt", "out/real/a.txt", "out/real/b.txt"} {
			if mustStat(t, hfs, dir, rel).IsDir() {
				t.Errorf("Stat(%s).IsDir() = true, want false", rel)
			}
		}
	})

	t.Run("missing_multi_hop_retargeted_symlink", func(t *testing.T) {
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		mustWritePending(t, hfs, dir, "out/real/pending.o", "pending", "pending-cmd")
		mustMkdir(t, dir, "out/other")
		mustSymlink(t, dir, "real", "out/l2")
		mustSymlink(t, dir, "l2", "out/l1")
		mustStat(t, hfs, dir, "out/l1")
		mustStat(t, hfs, dir, "out/l2")
		mustRemove(t, dir, "out/l2")
		mustSymlink(t, dir, "other", "out/l2")

		assertRetrieveEmpty(t, hfs, dir, "out/l1/pending.o")
		assertCmdHash(t, hfs, dir, "out/real/pending.o", "pending-cmd")
		assertSymlinkTarget(t, hfs, dir, "out/l2", "other")
	})

	t.Run("cached_file_to_dir_with_symlink_and_target_dir_to_file", func(t *testing.T) {
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		mustMkdir(t, dir, "out/real/target")
		mustWrite(t, dir, "out/l2", "file")
		mustSymlink(t, dir, "l2", "out/l1")
		mustStat(t, hfs, dir, "out/l1")
		assertEntriesLen(t, hfs, dir, "out/l2", 1)
		mustStat(t, hfs, dir, "out/real/target")

		mustRemove(t, dir, "out/l2", "out/real/target")
		mustSymlink(t, dir, "../real", "out/l2/sub")
		mustWrite(t, dir, "out/real/target", "now-file")
		retrieveAndUpdateLocal(t, hfs, dir, []path.Path{"out/l1/sub/target"}, "cmd-target")
		if got, err := hfs.ReadFile(t.Context(), dir, "out/real/target"); err != nil || string(got) != "now-file" {
			t.Errorf("ReadFile = (%q, %v), want now-file", got, err)
		}
	})

	t.Run("same_batch_pending_symlink_update_clears_resolved_parents", func(t *testing.T) {
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		mustMkdir(t, dir, "out/real/b", "out/other")
		mustStat(t, hfs, dir, "out/other")
		writeAndFlush(t, hfs, dir, "out/real/b/old.txt", "old", "old-cmd")
		updateLocalFromDisk(t, hfs, dir, "out/real/b", pastTime(5*time.Second), "old-dir-cmd")
		mustRemove(t, dir, "out/real/b")
		mustWrite(t, dir, "out/real/a", "a")
		mustWrite(t, dir, "out/real/b", "b")
		mustSymlink(t, dir, "real", "out/l2")
		mustSymlink(t, dir, "l2", "out/l1")
		mustStat(t, hfs, dir, "out/l1")
		updatePendingSymlink(t, hfs, dir, "out/l2", "other", "pending-l2")

		ents := hfs.RetrieveUpdateEntriesFromLocal(t.Context(), dir, []path.Path{"out/l1/a", "out/l2", "out/l1/b"})
		if len(ents) != 3 || len(ents[2].CmdHash) != 0 {
			t.Fatalf("RetrieveUpdateEntriesFromLocal = %+v, want 3 entries with empty ents[2].CmdHash", ents)
		}
		if mustStat(t, hfs, dir, "out/real/b").IsDir() {
			t.Error("Stat(out/real/b).IsDir() = true, want false")
		}
		assertSymlinkTarget(t, hfs, dir, "out/l2", "real")
	})

	t.Run("uncleaned_abs_dotdot_through_symlink_skips_lexical_parent", func(t *testing.T) {
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		mustMkdir(t, dir, "out/deep/er", "out/deep/x")
		mustSymlink(t, dir, "deep/er", "out/sub")
		mustWrite(t, dir, "out/deep/x/f.o", "ok")
		writeAndFlush(t, hfs, dir, "out/x", "unrelated-file", "cmd-x")
		mustStat(t, hfs, dir, "out/sub")

		// Uncleaned abs path whose lexical parent is out/x (a file on disk), while OS path is out/deep/x/f.o.
		uncleaned := path.Path(filepath.ToSlash(dir) + "/out/sub/../x/f.o")
		ents := hfs.RetrieveUpdateEntriesFromLocal(t.Context(), dir, []path.Path{uncleaned})
		if len(ents) != 1 || ents[0].Name != uncleaned {
			t.Fatalf("RetrieveUpdateEntriesFromLocal = %+v, want [%s]", ents, uncleaned)
		}
		assertCmdHash(t, hfs, dir, "out/x", "cmd-x")
	})
}

func TestRetrieveUpdateEntriesFromLocal_MissingThroughPendingRemoteSymlink(t *testing.T) {
	skipSymlinkOnWindows(t)
	ctx := t.Context()
	dir, hfs := newTestHashFS(t, hashfs.Option{})
	writeAndFlush(t, hfs, dir, "out/a/f0", "live", "cmd-f0")
	writeAndFlush(t, hfs, dir, "out/a/gone", "gone", "cmd-gone")
	mustRemove(t, dir, "out/a/gone")
	writeAndFlush(t, hfs, dir, "out/a/sub/enotdir", "sub", "cmd-sub")
	mustRemove(t, dir, "out/a/sub")
	mustWrite(t, dir, "out/a/sub", "file")
	mustWritePending(t, hfs, dir, "out/a/p0", "pending", "cmd-p0")
	writeAndFlush(t, hfs, dir, "out/a/gone_dir/child", "c", "cmd-child")
	mustRemove(t, dir, "out/a/gone_dir")
	updatePendingSymlink(t, hfs, dir, "out/t/d", "../a", "cmd-link")

	assertRetrieveEmpty(t, hfs, dir, "out/t/d/f0", "out/t/d/p0", "out/t/d/gone", "out/t/d/sub/enotdir", "out/t/d/gone_dir")
	assertCmdHash(t, hfs, dir, "out/a/f0", "cmd-f0")
	assertCmdHash(t, hfs, dir, "out/a/p0", "cmd-p0")
	assertNotExist(t, hfs, dir, "out/a/gone")
	if !mustStat(t, hfs, dir, "out/a/sub").Mode().IsRegular() {
		t.Error("out/a/sub want regular file")
	}
	_, err := hfs.StatIfExists(ctx, dir, "out/a/sub/enotdir")
	assertNonDirParentError(t, err, "sub")
	for _, p := range []path.Path{"out/a/gone_dir", "out/a/gone_dir/child"} {
		if _, err := hfs.StatIfExists(ctx, dir, p); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("StatIfExists(%q) = %v, want ErrNotExist", p, err)
		}
	}
}

func TestRetrieveUpdateEntriesFromLocal_ConcurrentRetargetedSymlink(t *testing.T) {
	skipSymlinkOnWindows(t)
	rounds := 20
	if testing.Short() {
		rounds = 5
	}
	ctx := t.Context()
	dir, hfs := newTestHashFS(t, hashfs.Option{})
	for i := range rounds {
		realRel := fmt.Sprintf("out/real_%d", i)
		otherRel := fmt.Sprintf("out/other_%d", i)
		linkRel := fmt.Sprintf("out/link_%d", i)
		mustMkdir(t, dir, realRel, otherRel)
		mustSymlink(t, dir, filepath.Base(realRel), linkRel)
		mustStat(t, hfs, dir, path.Path(linkRel))
		pend := path.Path(otherRel + "/f")
		mustWritePending(t, hfs, dir, pend, "pending", "cmd-pending")
		mustRemove(t, dir, linkRel)
		mustSymlink(t, dir, filepath.Base(otherRel), linkRel)

		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				<-start
				if got := hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, []path.Path{path.Path(linkRel + "/f")}); len(got) != 0 {
					t.Errorf("RetrieveUpdateEntriesFromLocal = %v, want empty", got)
				}
			})
		}
		close(start)
		wg.Wait()
		assertCmdHash(t, hfs, dir, pend, "cmd-pending")
	}
}

func TestRetrieveUpdateEntriesFromLocal_SymlinkRootAndEmptyRoot(t *testing.T) {
	skipSymlinkOnWindows(t)
	for _, tc := range []struct {
		name  string
		above bool
	}{
		{"uncached_symlink_at_root", false},
		{"uncached_symlink_above_root", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, hfs := newTestHashFS(t, hashfs.Option{})
			realRoot, callRoot := setupSymlinkedWorkspace(t, base, tc.above)
			mustMkdir(t, realRoot, "out")
			mustWritePending(t, hfs, realRoot, "out/f0", "pending", "cmd-old")
			assertRetrieveEmpty(t, hfs, callRoot, "out/f0")
			assertNotExist(t, hfs, realRoot, "out/f0")
			assertNotExist(t, hfs, callRoot, "out/f0")
		})
	}

	for _, emptyRoot := range []bool{false, true} {
		name := "uncached_workspace_symlink_preserves_pending"
		if emptyRoot {
			name = "empty_root_uncached_workspace_symlink_preserves_pending"
		}
		t.Run(name, func(t *testing.T) {
			base, hfs := newTestHashFS(t, hashfs.Option{})
			realRoot, linkRoot := setupSymlinkedWorkspace(t, base, false)
			mustMkdir(t, realRoot, "out/sub", "out/other")
			mustSymlink(t, realRoot, "../other", "out/sub/link")
			mustWritePending(t, hfs, realRoot, "out/other/p.o", "pending", "cmd-pending")

			if emptyRoot {
				abs := path.Path(filepath.ToSlash(filepath.Join(realRoot, "out/sub/link/p.o")))
				assertRetrieveEmpty(t, hfs, "", abs)
			} else {
				assertRetrieveEmpty(t, hfs, linkRoot, "out/sub/link/p.o")
			}
			assertCmdHash(t, hfs, realRoot, "out/other/p.o", "cmd-pending")
		})
	}
}

func TestRetrieveUpdateEntriesFromLocal_NestedAbsentDirsCleared(t *testing.T) {
	assertHasState := func(t *testing.T, hfs *hashfs.HashFS, dir string, rels ...string) {
		t.Helper()
		st := hfs.State(t.Context()).Entries
		for _, anc := range rels {
			want := hashfs.MakeFullpath(dir, anc)
			found := false
			for _, ent := range st {
				if ent.Name == want {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("State() dropped %q", want)
			}
		}
	}
	setupNested := func(t *testing.T) (string, *hashfs.HashFS) {
		t.Helper()
		ctx := t.Context()
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		for _, d := range []path.Path{"out/a", "out/a/b", "out/a/b/c", "out/a/b/c/d"} {
			mustNoErr(t, hfs.Mkdir(ctx, dir, d, []byte("cmd-"+string(d)), nil))
		}
		mustWrite(t, dir, "out/keep.txt", "k")
		mustRemove(t, dir, "out/a")
		assertNotExist(t, hfs, dir, "out/a")
		assertEntriesLen(t, hfs, dir, "out/", 1)
		return dir, hfs
	}

	t.Run("abs_path_file", func(t *testing.T) {
		dir, hfs := setupNested(t)
		mustWrite(t, dir, "out/a/b/c/f.txt", "data")
		if got := hfs.RetrieveUpdateEntriesFromLocal(t.Context(), "", []path.Path{path.New(filepath.Join(dir, "out/a/b/c/f.txt"))}); len(got) != 1 {
			t.Fatalf("RetrieveUpdateEntriesFromLocal = %v, want 1", got)
		}
		assertHasState(t, hfs, dir, "out/a", "out/a/b", "out/a/b/c")
		assertEntriesLen(t, hfs, dir, "out/", 2)
	})

	t.Run("relative_nested_dir", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := setupNested(t)
		mustMkdir(t, dir, "out/a/b/c/d")
		if got := hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, []path.Path{"out/a/b/c/d"}); len(got) != 1 {
			t.Fatalf("RetrieveUpdateEntriesFromLocal = %v, want 1", got)
		}
		assertHasState(t, hfs, dir, "out/a", "out/a/b", "out/a/b/c", "out/a/b/c/d")
		mustRemove(t, dir, "out/a/b/c")
		hfs.Forget(ctx, dir, []path.Path{"out/a/b/c"})
		for _, p := range []path.Path{"out/a/b", "out/a"} {
			mustNoErr(t, func() error { _, err := hfs.StatIfExists(ctx, dir, p); return err }())
		}
	})

	t.Run("cached_symlink_parent", func(t *testing.T) {
		skipSymlinkOnWindows(t)
		ctx := t.Context()
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		for _, d := range []path.Path{"out/a", "out/a/b", "out/real"} {
			mustNoErr(t, hfs.Mkdir(ctx, dir, d, []byte("cmd-"+string(d)), nil))
		}
		mustSymlink(t, dir, "../../real", "out/a/b/link")
		mustStat(t, hfs, dir, "out/a/b/link")
		mustRemove(t, dir, "out/a")
		assertNotExist(t, hfs, dir, "out/a")
		mustSymlink(t, dir, "../../real", "out/a/b/link")
		mustWrite(t, dir, "out/real/f.txt", "data")
		if got := hfs.RetrieveUpdateEntriesFromLocal(ctx, dir, []path.Path{"out/a/b/link/f.txt"}); len(got) != 1 {
			t.Fatalf("RetrieveUpdateEntriesFromLocal = %v, want 1", got)
		}
		assertHasState(t, hfs, dir, "out/a", "out/a/b")
	})
}

func TestRetrieveUpdateEntriesFromLocal_BWoBAndPendingAncestors(t *testing.T) {
	for _, tc := range []struct {
		name         string
		symTarget    string
		entry, child path.Path
	}{
		{"flushed_bwob_file_ancestor_replaced", "", "out/bwob.o", "out/bwob.o/child.txt"},
		{"flushed_bwob_symlink_ancestor_replaced", "real", "out/link", "out/link/child.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.symTarget != "" {
				skipSymlinkOnWindows(t)
			}
			dir, hfs := newTestHashFS(t, hashfs.Option{})
			writeBWoB(t, hfs, dir, tc.entry, tc.symTarget, false, true)
			mustRemove(t, dir, string(tc.entry))
			mustWrite(t, dir, string(tc.child), "child")
			retrieveAndUpdateLocal(t, hfs, dir, []path.Path{tc.child}, "cmd-child")
			if !mustStat(t, hfs, dir, tc.entry).IsDir() {
				t.Errorf("Stat(%q).IsDir() = false, want true", tc.entry)
			}
			mustStat(t, hfs, dir, tc.child)
		})
	}

	t.Run("enotdir_and_trailing_slash_missing", func(t *testing.T) {
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		mustMkdir(t, dir, "out/d/sub")
		mustStat(t, hfs, dir, "out/d")
		mustWritePending(t, hfs, dir, "out/d/sub/pending.o", "keep", "cmd-p")
		mustRemove(t, dir, "out/d")
		mustWrite(t, dir, "out/d", "now-regular-file")
		assertRetrieveEmpty(t, hfs, dir, "out/d/sub", "out/d/sub/pending.o")
		assertCmdHash(t, hfs, dir, "out/d/sub/pending.o", "cmd-p")

		writeAndFlush(t, hfs, dir, "out/gen/f", "x", "cmd-f")
		assertEntriesLen(t, hfs, dir, "out/gen/", 1)
		mustRemove(t, dir, "out/gen")
		assertRetrieveEmpty(t, hfs, "", path.Path(filepath.ToSlash(filepath.Join(dir, "out/gen"))+"/"))
		assertNotExist(t, hfs, dir, "out/gen")
		assertNotExist(t, hfs, dir, "out/gen/f")
	})

	t.Run("outside_root_symlink_pending_rebuilt_locally", func(t *testing.T) {
		skipSymlinkOnWindows(t)
		ctx := t.Context()
		base, hfs := newTestHashFS(t, hashfs.Option{})
		wsDir := filepath.Join(base, "ws")
		mustMkdir(t, base, "ws/out", "outside")
		mustSymlink(t, wsDir, "../../outside", "out/gen")
		mustStat(t, hfs, wsDir, "out/gen")
		mustWritePending(t, hfs, wsDir, "out/gen/a.txt", "remote-old", "cmd-remote")

		// Local step rebuilds out/gen/a.txt through the outside-root symlink.
		mustWrite(t, base, "outside/a.txt", "local-new")
		retrieveAndUpdateLocal(t, hfs, wsDir, []path.Path{"out/gen/a.txt"}, "cmd-local")
		mustNoErr(t, hfs.Flush(ctx, wsDir, []path.Path{"out/gen/a.txt"}))
		gotDisk, err := os.ReadFile(filepath.Join(base, "outside/a.txt"))
		mustNoErr(t, err)
		if string(gotDisk) != "local-new" {
			t.Errorf("disk content after Flush = %q; want %q", gotDisk, "local-new")
		}
		gotFS, err := hfs.ReadFile(ctx, wsDir, "out/gen/a.txt")
		mustNoErr(t, err)
		if string(gotFS) != "local-new" {
			t.Errorf("HashFS ReadFile = %q; want %q", gotFS, "local-new")
		}
	})

	t.Run("missing_through_valid_in_root_symlink_drops_pending", func(t *testing.T) {
		skipSymlinkOnWindows(t)
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		mustMkdir(t, dir, "out/real")
		mustSymlink(t, dir, "real", "out/link")
		mustStat(t, hfs, dir, "out/link")
		mustWritePending(t, hfs, dir, "out/real/a.txt", "remote-old", "cmd-remote")

		assertRetrieveEmpty(t, hfs, dir, "out/link/a.txt")
		assertNotExist(t, hfs, dir, "out/real/a.txt")
	})

	t.Run("unflushed_remove_ancestor_cleared_for_local_child", func(t *testing.T) {
		ctx := t.Context()
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		writeAndFlush(t, hfs, dir, "out/p/old.txt", "old", "cmd-old")
		mustNoErr(t, hfs.RemoveAll(ctx, dir, "out/p"))
		mustWrite(t, dir, "out/p/new.txt", "new")

		retrieveAndUpdateLocal(t, hfs, dir, []path.Path{"out/p/new.txt"}, "cmd-new")
		got, err := hfs.ReadFile(ctx, dir, "out/p/new.txt")
		mustNoErr(t, err)
		if string(got) != "new" {
			t.Errorf("ReadFile(out/p/new.txt) = %q; want %q", got, "new")
		}
	})

	t.Run("batch_order_independent_child_before_ancestor", func(t *testing.T) {
		skipSymlinkOnWindows(t)
		dir, hfs := newTestHashFS(t, hashfs.Option{})
		mustSymlink(t, dir, "l2", "out/l1")
		mustStat(t, hfs, dir, "out/l1")
		updatePendingSymlink(t, hfs, dir, "out/l2", "old", "cmd-l2")
		writeAndFlush(t, hfs, dir, "out/new/b", "stale-b", "cmd-old-b")
		mustSymlink(t, dir, "new", "out/l2")
		mustWrite(t, dir, "out/new/b", "fresh-b")
		retrieveAndUpdateLocal(t, hfs, dir, []path.Path{"out/l1/b", "out/l2"}, "cmd-new")
		if got, err := hfs.ReadFile(t.Context(), dir, "out/l1/b"); err != nil || string(got) != "fresh-b" {
			t.Errorf("ReadFile(out/l1/b) = (%q, %v), want fresh-b", got, err)
		}
		assertSymlinkTarget(t, hfs, dir, "out/l2", "new")

		mustWritePending(t, hfs, dir, "out/d", "pending-file", "cmd-d-old")
		mustWrite(t, dir, "out/d/b", "dir-child")
		retrieveAndUpdateLocal(t, hfs, dir, []path.Path{"out/d/b", "out/d"}, "cmd-d-new")
		if !mustStat(t, hfs, dir, "out/d").IsDir() {
			t.Error("Stat(out/d).IsDir() = false, want true")
		}
		if got, err := hfs.ReadFile(t.Context(), dir, "out/d/b"); err != nil || string(got) != "dir-child" {
			t.Errorf("ReadFile(out/d/b) = (%q, %v), want dir-child", got, err)
		}
	})
}
