// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	"context"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"syscall"
	"testing"

	pb "go.chromium.org/build/siso/hashfs/proto"
)

func TestCleanStateNameForOS(t *testing.T) {
	for _, tc := range []struct{ in, goos, want string }{
		{"//tmp/out/d", "linux", "/tmp/out/d"},
		{"///tmp/out/d", "darwin", "/tmp/out/d"},
		{"/tmp/out/d/x/..//", "linux", "/tmp/out/d"},
		{"/:/foo", "linux", "/:/foo"},
		{"C:/../foo", "windows", "C:/foo"},
		{"C:/..", "windows", "C:/"},
		{"C:/", "windows", "C:/"},
		{"C:/a/b", "windows", "C:/a/b"},
		{"C:/a/b/..", "windows", "C:/a"},
		{"//server/share/../foo", "windows", "//server/share/foo"},
		{"//server/share/a/b", "windows", "//server/share/a/b"},
		{"//server/share/", "windows", "//server/share"},
		{"//server/share", "windows", "//server/share"},
		{"//?/C:/a/b", "windows", "//?/C:/a/b"},
		{"//?/C:/..", "windows", "//?/C:/"},
		{"//?/UNC/server/share/a/../b", "windows", "//?/UNC/server/share/b"},
		{"//?/UNC/server/share/", "windows", "//?/UNC/server/share"},
		{"//?/Volume{1234}/x/../y", "windows", "//?/Volume{1234}/y"},
		{"//./pipe/x/y", "windows", "//./pipe/x/y"},
		{"///foo/bar", "windows", "/foo/bar"},
	} {
		if got := cleanStateNameForOS(tc.in, tc.goos); got != tc.want {
			t.Errorf("cleanStateNameForOS(%q, %q) = %q; want %q", tc.in, tc.goos, got, tc.want)
		}
	}
	for _, tc := range []struct{ clean, goos string }{
		{"/ws/out/f.o", "linux"},
		{"/ws/.hidden/..file", "linux"},
		{"C:/ws/out/f.o", "windows"},
		{"C:/", "windows"},
		{"//srv/shr/out/f.o", "windows"},
		{"//srv/shr", "windows"},
	} {
		if allocs := testing.AllocsPerRun(10, func() { _ = cleanStateNameForOS(tc.clean, tc.goos) }); allocs != 0 {
			t.Errorf("cleanStateNameForOS(%q, %q) allocs = %v; want 0", tc.clean, tc.goos, allocs)
		}
	}
}

func TestHasBlockedAncestorInMap(t *testing.T) {
	deep := strings.Repeat("a/", 50000) + "leaf"
	for _, tc := range []struct {
		goos, blocked, query string
		want                 bool
	}{
		{"linux", "/:", "/:/foo", true},
		{"linux", "1:", "1:/foo", true},
		{"linux", "/a/b", "/a/b", false},
		{"linux", "/ws/out/D", "/ws/out/d/m00", false},
		{"linux", "/tmp/out/d", "/tmp/out/d/" + deep, true},
		{"linux", "/tmp/other/d", "/tmp/out/d/" + deep, false},
		{"darwin", "/ws/out/D", "/ws/out/d/m00", false},
		{"darwin", "/ws/out/d", "/ws/out/D/m00", false},
		{"windows", "C:/Out/d", "c:/out/d/m00", true},
		{"windows", "C:/", "c:/foo", true},
		{"windows", "C:/", "c:/", false},
		{"windows", "//srv/shr/d", "//SRV/SHR/d/m00", true},
		{"windows", "//srv/shr", "//SRV/SHR/d", true},
		{"windows", "//srv/shr", "//SRV/SHR", false},
		{"windows", "1:", "1:/foo", true},
	} {
		k := blockedDirKey(tc.blocked, tc.goos)
		m := map[string]struct{}{k: {}}
		if got := hasBlockedAncestorInMap(m, len(k), tc.query, tc.goos); got != tc.want {
			t.Errorf("hasBlockedAncestorInMap(%q, %q, %q) = %v; want %v", tc.blocked, tc.query, tc.goos, got, tc.want)
		}
	}

	deepWin := "C:/" + strings.Repeat("a/", 500) + "leaf"
	if allocs := testing.AllocsPerRun(10, func() {
		count := 0
		for p, ok := parentStateDir(deepWin, "windows"); ok; p, ok = parentStateDir(p, "windows") {
			count++
		}
		if count != 501 {
			t.Errorf("ancestor count = %d; want 501", count)
		}
	}); allocs != 0 {
		t.Errorf("deep Windows parentStateDir walk allocs = %v; want 0", allocs)
	}
}

func TestIsDirNotEmptyErr(t *testing.T) {
	for _, err := range []error{syscall.ENOTEMPTY, syscall.EEXIST} {
		if !isDirNotEmptyErr(err) {
			t.Errorf("isDirNotEmptyErr(%v) = false; want true", err)
		}
	}
	for _, err := range []error{syscall.ELOOP, syscall.ENOTDIR, fs.ErrNotExist, fs.ErrPermission} {
		if isDirNotEmptyErr(err) {
			t.Errorf("isDirNotEmptyErr(%v) = true; want false", err)
		}
	}
}

func TestPrepareBlocksMixedCaseNonDirAncestors(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name       string
		goos       string
		nonDir     string
		descendant string
		wantBlock  bool
	}{
		{"darwin_case_sensitive_upper", "darwin", "/ws/out/D", "/ws/out/d/m00", false},
		{"darwin_case_sensitive_lower", "darwin", "/ws/out/d", "/ws/out/D/m00", false},
		{"windows_drive_mixed", "windows", "C:/Out/d", "c:/out/d/m00", true},
		{"windows_unc_mixed", "windows", "//srv/shr/D", "//SRV/SHR/d/m00", true},
		{"linux_case_sensitive", "linux", "/ws/out/D", "/ws/out/d/m00", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ies := &initialEntryStates{
				ignore: func(context.Context, string) bool { return false },
			}
			st := &pb.State{
				Entries: []*pb.Entry{
					{Name: tc.nonDir, Target: "other", Kind: pb.Entry_KIND_SYMLINK},
					{Name: tc.descendant, Kind: pb.Entry_KIND_FILE},
				},
			}
			slices.SortFunc(st.Entries, func(a, b *pb.Entry) int { return strings.Compare(a.Name, b.Name) })
			ies.prepareForOS(ctx, st, tc.goos)
			got := hasBlockedAncestorInMap(ies.blockedDirs, ies.maxBlockedDirLen, tc.descendant, tc.goos)
			if got != tc.wantBlock {
				t.Errorf("hasBlockedAncestor(%q) = %v; want %v (blockedDirs=%v)", tc.descendant, got, tc.wantBlock, ies.blockedDirs)
			}
		})
	}
}

func TestPrepareSortedStackAndUnsortedFallback(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name    string
		entries []*pb.Entry
		blocked []string
		unblock []string
	}{
		{
			name: "sorted_interleaved_punctuation",
			entries: []*pb.Entry{
				{Name: "/ws/out/d", Target: "other", Kind: pb.Entry_KIND_SYMLINK},
				{Name: "/ws/out/d-1", Kind: pb.Entry_KIND_FILE},
				{Name: "/ws/out/d-1/sub", Kind: pb.Entry_KIND_FILE},
				{Name: "/ws/out/d.txt", Kind: pb.Entry_KIND_FILE},
				{Name: "/ws/out/d/m00", Kind: pb.Entry_KIND_FILE},
				{Name: "/ws/out/d0/ok", Kind: pb.Entry_KIND_FILE},
			},
			blocked: []string{"/ws/out/d/m00", "/ws/out/d-1/sub"},
			unblock: []string{"/ws/out/d0/ok", "/ws/out/d.txt"},
		},
		{
			name: "unsorted_not_checked",
			entries: []*pb.Entry{
				{Name: "/ws/out/d/m00", Kind: pb.Entry_KIND_FILE},
				{Name: "/ws/out/d", Target: "other", Kind: pb.Entry_KIND_SYMLINK},
			},
			unblock: []string{"/ws/out/d/m00"},
		},
		{
			name: "raw_sorted_reordered_by_clean",
			entries: []*pb.Entry{
				{Name: "/ws/out//d", Target: "other", Kind: pb.Entry_KIND_SYMLINK},
				{Name: "/ws/out/a", Kind: pb.Entry_KIND_FILE},
				{Name: "/ws/out/d/m00", Kind: pb.Entry_KIND_FILE},
			},
			blocked: []string{"/ws/out/d/m00"},
			unblock: []string{"/ws/out/a"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ies := &initialEntryStates{
				ignore: func(context.Context, string) bool { return false },
			}
			ies.prepareForOS(ctx, &pb.State{Entries: tc.entries}, "linux")
			for _, q := range tc.blocked {
				if !hasBlockedAncestorInMap(ies.blockedDirs, ies.maxBlockedDirLen, q, "linux") {
					t.Errorf("hasBlockedAncestor(%q) = false; want true", q)
				}
			}
			for _, q := range tc.unblock {
				if hasBlockedAncestorInMap(ies.blockedDirs, ies.maxBlockedDirLen, q, "linux") {
					t.Errorf("hasBlockedAncestor(%q) = true; want false", q)
				}
			}
		})
	}

	t.Run("windows_raw_sorted_reordered_by_backslash", func(t *testing.T) {
		ies := &initialEntryStates{
			ignore: func(context.Context, string) bool { return false },
		}
		st := &pb.State{
			Entries: []*pb.Entry{
				{Name: `C:/Out/d/m00`, Kind: pb.Entry_KIND_FILE},
				{Name: `C:\Out\d`, Target: "other", Kind: pb.Entry_KIND_SYMLINK},
			},
		}
		ies.prepareForOS(ctx, st, "windows")
		if !hasBlockedAncestorInMap(ies.blockedDirs, ies.maxBlockedDirLen, "c:/out/d/m00", "windows") {
			t.Errorf("hasBlockedAncestor(c:/out/d/m00) = false; want true")
		}
	})

	t.Run("parallel_chunk_boundary", func(t *testing.T) {
		const n = 35000
		entries := make([]*pb.Entry, 0, n+2)
		for i := range n {
			entries = append(entries, &pb.Entry{
				Name: fmt.Sprintf("/ws/out/a/%05d", i),
				Kind: pb.Entry_KIND_FILE,
			})
		}
		// Place a non-dir entry right before its child across the midpoint boundary.
		mid := n / 2
		entries[mid-1] = &pb.Entry{Name: entries[mid-1].Name, Target: "other", Kind: pb.Entry_KIND_SYMLINK}
		entries[mid] = &pb.Entry{Name: entries[mid-1].Name + "/child", Kind: pb.Entry_KIND_FILE}
		ies := &initialEntryStates{
			ignore: func(context.Context, string) bool { return false },
		}
		ies.prepareForOS(ctx, &pb.State{Entries: entries}, "linux")
		if !hasBlockedAncestorInMap(ies.blockedDirs, ies.maxBlockedDirLen, entries[mid].Name, "linux") {
			t.Errorf("hasBlockedAncestor(%q) = false; want true", entries[mid].Name)
		}
	})
}

func TestOwnedByGeneratedDir(t *testing.T) {
	h1 := []byte("cmd-pkg")
	h2 := []byte("cmd-other")
	for _, tc := range []struct {
		name    string
		goos    string
		dir     string
		query   string
		cmdhash []byte
		want    bool
	}{
		{
			name:    "windows_mixed_drive_and_dir_case",
			goos:    "windows",
			dir:     "C:/Ws/Out/Pkg",
			query:   "c:/ws/out/pkg/base.txt",
			cmdhash: h1,
			want:    true,
		},
		{
			name:    "windows_unc_mixed_case",
			goos:    "windows",
			dir:     "//srv/shr/Pkg",
			query:   "//SRV/SHR/pkg/sub/a.txt",
			cmdhash: h1,
			want:    true,
		},
		{
			name:    "windows_foreign_cmdhash",
			goos:    "windows",
			dir:     "C:/Ws/Out/Pkg",
			query:   "c:/ws/out/pkg/extra.txt",
			cmdhash: h2,
			want:    false,
		},
		{
			name:    "linux_case_sensitive",
			goos:    "linux",
			dir:     "/ws/out/Pkg",
			query:   "/ws/out/pkg/base.txt",
			cmdhash: h1,
			want:    false,
		},
		{
			name:    "linux_exact_match",
			goos:    "linux",
			dir:     "/ws/out/pkg",
			query:   "/ws/out/pkg/sub/base.txt",
			cmdhash: h1,
			want:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dirCmdHash := map[string][]byte{
				blockedDirKey(tc.dir, tc.goos): h1,
			}
			if got := ownedByGeneratedDir(tc.query, tc.cmdhash, dirCmdHash, tc.goos); got != tc.want {
				t.Errorf("ownedByGeneratedDir(%q, %q, dir=%q, goos=%q) = %t; want %t", tc.query, tc.cmdhash, tc.dir, tc.goos, got, tc.want)
			}
		})
	}
}
