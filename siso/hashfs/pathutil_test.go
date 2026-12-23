// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.chromium.org/build/siso/path"
)

func putCachedEntry(t testing.TB, root *directory, fname path.Path, e *entry) {
	t.Helper()
	d := root
	s := strings.TrimRight(string(fname), "/")
	for s != "" {
		s = strings.TrimPrefix(s, "/")
		elem, rest, ok := strings.Cut(s, "/")
		if !ok {
			if sub := e.getDir(); sub != nil && sub.absent == nil && d.absent != nil {
				sub.absent = d.absent
				if sub.isAbsentOnDisk() {
					d.absent.dirs.Add(1)
				}
			}
			d.deleteChild(s)
			d.loadOrStoreChild(s, e)
			return
		}
		if dent, loaded := d.child(elem); loaded {
			sub := dent.getDir()
			if sub == nil {
				t.Fatalf("putCachedEntry(%q): ancestor %q is not a directory", fname, elem)
			}
			d = sub
		} else {
			sub := &directory{absent: d.absent}
			dent := &entry{mode: 0o755 | fs.ModeDir, directory: sub}
			dent.initLocalReady(true)
			d.deleteChild(elem)
			d.loadOrStoreChild(elem, dent)
			d = sub
		}
		s = rest
	}
	t.Fatalf("putCachedEntry(%q): empty path", fname)
}

func TestIsFilesystemRoot(t *testing.T) {
	for _, tc := range []struct {
		prefix, goos string
		want         bool
	}{
		{"", "windows", true},
		{"/", "windows", true},
		{"/a", "windows", false},
		{"C:", "windows", true},
		{"C:/", "windows", true},
		{"C:/a", "windows", false},
		{"C:a", "windows", false},
		{"1:", "windows", false},
		{"//", "windows", true},
		{"//server", "windows", true},
		{"//server/share", "windows", true},
		{"//server/share/", "windows", true},
		{"//server/share/sub", "windows", false},
		{"///a", "windows", false},
		{"//?/C:", "windows", true},
		{"//?/C:/", "windows", true},
		{"//./C:", "windows", true},
		{"//./C:/", "windows", true},
		{"//?/C:/sub", "windows", false},
		{"//?/UNC", "windows", true},
		{"//?/UNC/server", "windows", true},
		{"//?/UNC/server/share", "windows", true},
		{"//./unc/server/share/", "windows", true},
		{"//?/UNC/server/share/sub", "windows", false},
		{"//?/UNC//a", "windows", false},
		{"//?/UNC/server//a", "windows", false},
		{"", "linux", true},
		{"/", "linux", true},
		{"//", "linux", true},
		{"/a", "linux", false},
		{"C:", "linux", false},
		{"C:/", "linux", false},
		{"//server", "linux", false},
		{"//server/share", "linux", false},
		{"//?/C:", "linux", false},
		{"//?/UNC/server/share", "linux", false},
	} {
		if got := isFilesystemRootForOS(tc.prefix, tc.goos); got != tc.want {
			t.Errorf("isFilesystemRootForOS(%q, %q) = %t, want %t", tc.prefix, tc.goos, got, tc.want)
		}
	}
}

func TestSplitSlashRoot(t *testing.T) {
	for _, tc := range []struct {
		in, goos, wantRoot, wantRest string
		wantAbs                      bool
	}{
		{"//?/C:", "windows", "//?/C:/", "", true},
		{"//?/C:/", "windows", "//?/C:/", "", true},
		{"//?/C:/sub/a", "windows", "//?/C:/", "sub/a", true},
		{"//./C:", "windows", "//./C:/", "", true},
		{"//./C:/", "windows", "//./C:/", "", true},
		{"//./C:/sub/a", "windows", "//./C:/", "sub/a", true},
		{"C:/sub", "windows", "C:/", "sub", true},
		{"//srv/shr/sub", "windows", "//srv/shr", "sub", true},
		{"//?/UNC/srv/shr/sub", "windows", "//?/UNC/srv/shr", "sub", true},
		{"//?/C:/sub", "linux", "/", "?/C:/sub", true},
	} {
		root, rest, ok := splitSlashRootForOS(tc.in, tc.goos)
		if root != tc.wantRoot || rest != tc.wantRest || ok != tc.wantAbs {
			t.Errorf("splitSlashRootForOS(%q, %q) = (%q, %q, %t), want (%q, %q, %t)", tc.in, tc.goos, root, rest, ok, tc.wantRoot, tc.wantRest, tc.wantAbs)
		}
	}
}

func TestIsSyntheticRootPrefix(t *testing.T) {
	for _, tc := range []struct {
		prefix, goos string
		want         bool
	}{
		{"", "linux", true},
		{"/", "linux", false},
		{"C:", "linux", false},
		{"C:/", "linux", false},
		{"//", "linux", false},
		{"//srv", "linux", false},
		{"//?/C:", "linux", false},
		{"//?/UNC", "linux", false},
		{"", "windows", true},
		{"/", "windows", false},
		{"C:", "windows", false},
		{"C:/", "windows", false},
		{"//", "windows", true},
		{"//srv", "windows", true},
		{"//srv/share", "windows", false},
		{"//?/C:", "windows", false},
		{"//?/UNC", "windows", true},
		{"//?/UNC/srv", "windows", true},
		{"//?/UNC/srv/share", "windows", false},
	} {
		if got := isSyntheticRootPrefixForOS(tc.prefix, tc.goos); got != tc.want {
			t.Errorf("isSyntheticRootPrefixForOS(%q, %q) = %t, want %t", tc.prefix, tc.goos, got, tc.want)
		}
	}
}

func TestOSPathFromSlashPrefix(t *testing.T) {
	for _, tc := range []struct {
		prefix, goos, want string
	}{
		{"/a/b", "linux", "/a/b"},
		{"//server/share/a/b", "linux", "//server/share/a/b"},
		{"/a/b", "windows", `\a\b`},
		{"", "windows", ""},
		{"C:", "windows", `C:\`},
		{"C:/", "windows", `C:\`},
		{"C:/a/b", "windows", `C:\a\b`},
		{"1:", "windows", "1:"},
		{"//", "windows", `\\`},
		{"//server/share/a/b", "windows", `\\server\share\a\b`},
		{"//?/C:", "windows", `\\?\C:\`},
		{"//?/UNC/server/share/a", "windows", `\\?\UNC\server\share\a`},
	} {
		if got := osPathFromSlashPrefixForOS(tc.prefix, tc.goos); got != tc.want {
			t.Errorf("osPathFromSlashPrefixForOS(%q, %q) = %q, want %q", tc.prefix, tc.goos, got, tc.want)
		}
	}
	wantNative := "//server/share/a/b"
	if runtime.GOOS == "windows" {
		wantNative = `\\server\share\a\b`
	}
	if got := osPathFromSlashPrefix("//server/share/a/b"); got != wantNative {
		t.Errorf("osPathFromSlashPrefix = %q, want %q", got, wantNative)
	}
}

func TestNormalizeTreePath(t *testing.T) {
	for _, tc := range []struct {
		in   path.Path
		goos string
		want path.Path
	}{
		{"///server/share/file", "windows", "/server/share/file"},
		{"////server/share/file", "windows", "/server/share/file"},
		{"///", "windows", "/"},
		{"//server/share/file", "windows", "//server/share/file"},
		{"//", "windows", "//"},
		{"//server/share/file", "linux", "/server/share/file"},
		{"///server/share/file", "linux", "/server/share/file"},
	} {
		if got := normalizeTreePathForOS(tc.in, tc.goos); got != tc.want {
			t.Errorf("normalizeTreePathForOS(%q, %q) = %q; want %q", tc.in, tc.goos, got, tc.want)
		}
	}
}

func TestTrimTrailingSlash(t *testing.T) {
	for _, tc := range []struct {
		in, goos, want string
	}{
		{"/a/b", "linux", "/a/b"},
		{"/a/b/", "linux", "/a/b"},
		{"/a/b///", "linux", "/a/b"},
		{"/", "linux", "/"},
		{"///", "linux", "/"},
		{"//", "windows", "//"},
		{"C:/", "windows", "C:/"},
		{"C:///", "windows", "C:/"},
		{"C:/a/b/", "windows", "C:/a/b"},
		{"//?/C:/", "windows", "//?/C:/"},
		{"//?/C:/a/", "windows", "//?/C:/a"},
		{"//srv/shr/", "windows", "//srv/shr/"},
		{"//srv/shr/a/", "windows", "//srv/shr/a"},
	} {
		if got := trimTrailingSlashForOS(tc.in, tc.goos); got != tc.want {
			t.Errorf("trimTrailingSlashForOS(%q, %q) = %q; want %q", tc.in, tc.goos, got, tc.want)
		}
	}
	for _, tc := range []struct{ in, goos string }{
		{"/a/b", "linux"},
		{"/a/b/", "linux"},
		{"/", "linux"},
		{"C:/a/b", "windows"},
		{"C:/", "windows"},
		{"//srv/shr/a", "windows"},
	} {
		if allocs := testing.AllocsPerRun(10, func() { _ = trimTrailingSlashForOS(tc.in, tc.goos) }); allocs != 0 {
			t.Errorf("trimTrailingSlashForOS(%q, %q) allocs = %v; want 0", tc.in, tc.goos, allocs)
		}
	}
}

// minAllocsPerRun retries testing.AllocsPerRun up to 10 times while it
// exceeds limit, because background goroutines from earlier tests in this
// package can add spurious allocations to a single measurement.
func minAllocsPerRun(runs int, limit float64, f func()) float64 {
	avg := testing.AllocsPerRun(runs, f)
	for i := 0; i < 10 && avg > limit; i++ {
		avg = min(avg, testing.AllocsPerRun(runs, f))
	}
	return avg
}

func TestResolveSymlinkClean(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prefix string
		target string
		rest   string
		goos   string
		want   path.Path
	}{
		{"unc_parent", "//server/share/a/link", "../b", "f.txt", "windows", "//server/share/b/f.txt"},
		{"unc_clamp_dotdot", "//server/share/link", "../../b", "f.txt", "windows", "//server/share/b/f.txt"},
		{"unc_to_share_root", "//server/share/a/link", "..", "", "windows", "//server/share"},
		{"ext_unc_clamp_dotdot", "//?/UNC/server/share/link", "../../b", "f.txt", "windows", "//?/UNC/server/share/b/f.txt"},
		{"ext_unc_abs_target", "/a/link", "//./UNC/other/share2/../../dir", "f.txt", "windows", "//./UNC/other/share2/dir/f.txt"},
		{"ext_drive_clamp_dotdot", "//?/C:/link", "../../b", "f.txt", "windows", "//?/C:/b/f.txt"},
		{"ext_drive_to_root", "//?/C:/link", "..", "", "windows", "//?/C:/"},
		{"ext_dot_drive_to_root", "//./C:/a/link", "../..", "", "windows", "//./C:/"},
		{"unc_abs_target", "//server/share/link", "//other/share2/dir", "f.txt", "windows", "//other/share2/dir/f.txt"},
		{"unc_abs_share_root", "//server/share/link", "//other/share2", "", "windows", "//other/share2"},
		{"unc_bare_root_target", "/a/link", "//", "f.txt", "windows", "//f.txt"},
		{"unc_rest_clamps", "//server/share/link", "//other/share2/dir", "../../f.txt", "windows", "//other/share2/f.txt"},
		{"unc_rest_to_root", "//server/share/link", "//other/share2/dir", "..", "windows", "//other/share2"},
		{"drive_abs_target", "/a/link", "C:/../../dir", "f.txt", "windows", "C:/dir/f.txt"},
		{"drive_parent", "C:/a/link", "../b", "f.txt", "windows", "C:/b/f.txt"},
		{"drive_clamp_dotdot", "C:/link", "../../b", "f.txt", "windows", "C:/b/f.txt"},
		{"win_drive_relative_rooted", "C:/a/link", `\dir\sub`, "f.txt", "windows", "C:/dir/sub/f.txt"},
		{"win_triple_slash_no_drive_inherit", "C:/a/link", "///dir", "f.txt", "windows", "/dir/f.txt"},
		{"win_ext_drive_rooted", "//?/C:/a/link", `\dir`, "f.txt", "windows", "//?/C:/dir/f.txt"},
		{"win_backslash_prefix_and_relative", `C:\a\link`, `..\b`, "f.txt", "windows", "C:/b/f.txt"},
		{"win_backslash_unc", "C:/a/link", `\\srv2\share2\dir`, "f.txt", "windows", "//srv2/share2/dir/f.txt"},
		{"linux_literal_backslash", "/a/link", `foo\bar`, "f.txt", "linux", `/a/foo\bar/f.txt`},
		{"linux_drive_like_relative", "/ws/sub/link", "C:/dir", "file", "linux", "/ws/sub/C:/dir/file"},
		{"linux_double_slash_dotdot", "/ws/link", "//a/b/../../etc/passwd", "", "linux", "/etc/passwd"},
		{"linux_double_slash_root", "/a/link", "//", "etc/passwd", "linux", "/etc/passwd"},
		{"linux_double_slash_prefix_abs", "//a/b/link", "/etc/passwd", "", "linux", "/etc/passwd"},
		{"unix_clamp_dotdot", "/a/link", "../../b", "f.txt", "linux", "/b/f.txt"},
		{"rel_parent", "a/link", "../x", "f.txt", "linux", "x/f.txt"},
		{"rel_two_dotdots", "a/link", "../../x", "f.txt", "linux", "../x/f.txt"},
		{"rel_bare_dot_empty_rest", "link", ".", "", "linux", "."},
		{"rel_bare_dotdot_empty_rest", "link", "..", "", "linux", ".."},
		{"rel_leading_dotdot_grow", "../a/link", "../../x", "f.txt", "linux", "../../x/f.txt"},
		{"internal_dotdot", "a/link", "sub/../x", "f.txt", "linux", "a/x/f.txt"},
		{"consecutive_slashes", "/a/link", "real///sub", "f.txt", "linux", "/a/real/sub/f.txt"},
		{"unix_rel_simple", "/ws/out/soong/a/link", "real/sub", "include/foo.h", "linux", "/ws/out/soong/a/real/sub/include/foo.h"},
		{"unix_rel_multi_dotdot", "/ws/out/soong/.intermediates/a/b/link", "../../../../prebuilts/clang", "include/stddef.h", "linux", "/ws/out/prebuilts/clang/include/stddef.h"},
		{"unix_rel_trailing_slash", "/ws/a/link", "../real/", "f.txt", "linux", "/ws/real/f.txt"},
		{"unix_rel_trailing_slash_empty_rest", "/ws/a/link", "../real/", "", "linux", "/ws/real"},
		{"unix_rel_dot_prefix", "/ws/a/link", "./sub/dir", "f.txt", "linux", "/ws/a/sub/dir/f.txt"},
		{"unix_rel_dot_only", "/ws/a/link", ".", "f.txt", "linux", "/ws/a/f.txt"},
		{"unix_rel_dot_only_empty_rest", "/ws/a/link", ".", "", "linux", "/ws/a"},
		{"unix_rel_to_root", "/a/link", "..", "", "linux", "/"},
		{"unix_abs_with_rest", "/ws/a/link", "/prebuilts/clang/dir", "include/foo.h", "linux", "/prebuilts/clang/dir/include/foo.h"},
		{"unix_abs_trailing_slash", "/ws/a/link", "/prebuilts/clang/dir/", "include/foo.h", "linux", "/prebuilts/clang/dir/include/foo.h"},
		{"unix_prefix_with_dotdot", "/ws/x/../a/link", "../b", "f.txt", "linux", "/ws/b/f.txt"},
		{"unix_rest_with_dotdot", "/ws/a/link", "real/sub", "../f.txt", "linux", "/ws/a/real/f.txt"},
		{"unix_rel_bailout_internal_dotdot", "/ws/a/b/link", "../c/../d", "f.txt", "linux", "/ws/a/d/f.txt"},
		{"unix_rel_bailout_double_slash", "/ws/a/b/link", "..//c", "f.txt", "linux", "/ws/a/c/f.txt"},
		{"unix_prefix_trailing_slash", "/a/link/", "b", "f.txt", "linux", "/a/b/f.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveSymlinkCleanForOS(tc.prefix, tc.target, tc.rest, tc.goos); got != tc.want {
				t.Errorf("resolveSymlinkCleanForOS(%q, %q, %q, %q) = %q, want %q", tc.prefix, tc.target, tc.rest, tc.goos, got, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		name      string
		prefix    string
		target    string
		rest      string
		goos      string
		maxAllocs float64
	}{
		{"rel_simple", "/ws/out/soong/a/b/link", "real/sub", "include/foo.h", "linux", 1},
		{"rel_dotdot", "/ws/out/soong/.intermediates/a/b/link", "../../../../prebuilts/clang/linux-x86", "include/c++/v1/vector", "linux", 1},
		{"abs_target", "/ws/out/soong/.intermediates/a/b/link", "/ws/prebuilts/clang/linux-x86", "include/c++/v1/vector", "linux", 1},
		{"to_root", "/a/link", "..", "", "linux", 0},
	} {
		if allocs := minAllocsPerRun(100, tc.maxAllocs, func() { _ = resolveSymlinkCleanForOS(tc.prefix, tc.target, tc.rest, tc.goos) }); allocs > tc.maxAllocs {
			t.Errorf("resolveSymlinkCleanForOS(%s) allocs = %v; want <= %v", tc.name, allocs, tc.maxAllocs)
		}
	}
}

func BenchmarkResolveSymlinkClean(b *testing.B) {
	for _, bc := range []struct {
		name   string
		prefix string
		target string
		rest   string
	}{
		{"rel_simple", "/ws/out/soong/a/b/link", "real/sub", "include/foo.h"},
		{"rel_dotdot", "/ws/out/soong/.intermediates/a/b/link", "../../../../prebuilts/clang/linux-x86", "include/c++/v1/vector"},
		{"abs_target", "/ws/out/soong/.intermediates/a/b/link", "/ws/prebuilts/clang/linux-x86", "include/c++/v1/vector"},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = resolveSymlinkCleanForOS(bc.prefix, bc.target, bc.rest, "linux")
			}
		})
	}
}

// newDirLookupSymlinkFixture builds a HashFS with an intermediate relative
// symlink and returns the target entry, relative path, and expected resolved
// path for dirLookup tests and benchmarks.
func newDirLookupSymlinkFixture(tb testing.TB) (*HashFS, *entry, path.Path, path.Path) {
	tb.Helper()
	hfs := &HashFS{directory: &directory{isRoot: true}}
	link := &entry{mode: 0o644 | fs.ModeSymlink, target: "../../../../prebuilts/clang/linux-x86"}
	link.initLocalReady(true)
	putCachedEntry(tb, hfs.directory, "/ws/out/soong/.intermediates/a/b/link", link)
	targetFile := &entry{mode: 0o644}
	targetFile.initLocalReady(true)
	const wantResolved = path.Path("/ws/out/prebuilts/clang/linux-x86/include/c++/v1/vector")
	putCachedEntry(tb, hfs.directory, wantResolved, targetFile)
	const rel = path.Path("out/soong/.intermediates/a/b/link/include/c++/v1/vector")
	return hfs, targetFile, rel, wantResolved
}

func BenchmarkDirLookupSymlink(b *testing.B) {
	ctx := b.Context()
	hfs, targetFile, rel, wantResolved := newDirLookupSymlinkFixture(b)
	got, resolved, _, ok := hfs.dirLookup(ctx, "/ws", rel)
	if !ok || got != targetFile || resolved != wantResolved {
		b.Fatalf("dirLookup = (%p, %q, %t), want (%p, %q, true)", got, resolved, ok, targetFile, wantResolved)
	}
	b.ReportAllocs()
	for b.Loop() {
		_, _, _, ok := hfs.dirLookup(ctx, "/ws", rel)
		if !ok {
			b.Fatal("dirLookup failed")
		}
	}
}

func TestDirLookup_SymlinkAllocs(t *testing.T) {
	ctx := t.Context()
	hfs, targetFile, rel, wantResolved := newDirLookupSymlinkFixture(t)
	allocs := minAllocsPerRun(100, 2, func() {
		got, resolved, _, ok := hfs.dirLookup(ctx, "/ws", rel)
		if !ok || got != targetFile || resolved != wantResolved {
			t.Fatalf("dirLookup = (%p, %q, %t), want (%p, %q, true)", got, resolved, ok, targetFile, wantResolved)
		}
	})
	if allocs > 2 {
		t.Errorf("dirLookup through symlink allocs = %v; want <= 2", allocs)
	}
}

func TestResolveSymlinkPrefix(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prefix string
		target string
		rest   string
		goos   string
		want   string
	}{
		{"unc_parent", "//server/share/a/link", "../b", "f.txt", "windows", "//server/share/b/f.txt"},
		{"unc_clamp_dotdot", "//server/share/link", "../../b", "f.txt", "windows", "//server/share/b/f.txt"},
		{"unc_to_share_root", "//server/share/a/link", "..", "", "windows", "//server/share"},
		{"ext_unc_clamp_dotdot", "//?/UNC/server/share/link", "../../b", "f.txt", "windows", "//?/UNC/server/share/b/f.txt"},
		{"ext_unc_abs_target", "/a/link", "//./UNC/other/share2/../../dir", "f.txt", "windows", "//./UNC/other/share2/dir/f.txt"},
		{"ext_drive_clamp_dotdot", "//?/C:/link", "../../b", "f.txt", "windows", "//?/C:/b/f.txt"},
		{"ext_drive_to_root", "//?/C:/link", "..", "", "windows", "//?/C:/"},
		{"ext_dot_drive_to_root", "//./C:/a/link", "../..", "", "windows", "//./C:/"},
		{"unc_abs_target", "//server/share/link", "//other/share2/dir", "f.txt", "windows", "//other/share2/dir/f.txt"},
		{"unc_rest_preserves_dotdot", "//server/share/link", "//other/share2/dir", "../../f.txt", "windows", "//other/share2/dir/../../f.txt"},
		{"drive_abs_target", "/a/link", "C:/../../dir", "f.txt", "windows", "C:/dir/f.txt"},
		{"drive_parent", "C:/a/link", "../b", "f.txt", "windows", "C:/b/f.txt"},
		{"win_drive_relative_rooted", "C:/a/link", `\dir\sub`, "f.txt", "windows", "C:/dir/sub/f.txt"},
		{"win_triple_slash_no_drive_inherit", "C:/a/link", "///dir", "f.txt", "windows", "/dir/f.txt"},
		{"win_ext_drive_rooted", "//?/C:/a/link", `\dir`, "f.txt", "windows", "//?/C:/dir/f.txt"},
		{"win_backslash_prefix_and_relative", `C:\a\link`, `..\b`, "f.txt", "windows", "C:/b/f.txt"},
		{"win_backslash_unc", "C:/a/link", `\\srv2\share2\dir`, "f.txt", "windows", "//srv2/share2/dir/f.txt"},
		{"linux_literal_backslash", "/a/link", `foo\bar`, "f.txt", "linux", `/a/foo\bar/f.txt`},
		{"linux_drive_like_relative", "/ws/sub/link", "C:/dir", "file", "linux", "/ws/sub/C:/dir/file"},
		{"unix_clamp_dotdot", "/a/link", "../../b", "f.txt", "linux", "/b/f.txt"},
		{"rel_parent", "a/link", "../x", "f.txt", "linux", "x/f.txt"},
		{"rel_two_dotdots", "a/link", "../../x", "f.txt", "linux", "../x/f.txt"},
		{"rel_bare_dot_empty_rest", "link", ".", "", "linux", "."},
		{"rel_bare_dotdot_empty_rest", "link", "..", "", "linux", ".."},
		{"rel_leading_dotdot_grow", "../a/link", "../../x", "f.txt", "linux", "../../x/f.txt"},
		{"internal_dotdot_preserved", "a/link", "sub/../x", "f.txt", "linux", "a/sub/../x/f.txt"},
		{"consecutive_slashes", "/a/link", "real///sub", "f.txt", "linux", "/a/real/sub/f.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveSymlinkPrefixForOS(tc.prefix, tc.target, tc.rest, tc.goos); got != tc.want {
				t.Errorf("resolveSymlinkPrefixForOS(%q, %q, %q, %q) = %q, want %q", tc.prefix, tc.target, tc.rest, tc.goos, got, tc.want)
			}
		})
	}
}

func TestDirectoryLookupAndStore_UNCAndDrive(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Run("posix_double_slash_normalizes_to_root", func(t *testing.T) {
			ctx := t.Context()
			root := &directory{isRoot: true}
			link := &entry{mode: 0o644 | fs.ModeSymlink, target: "real"}
			link.initLocalReady(true)
			putCachedEntry(t, root, "/a/link", link)
			targetFile := &entry{mode: 0o644}
			targetFile.initLocalReady(true)
			putCachedEntry(t, root, "/a/real/f.txt", targetFile)

			gotEnt, gotResolved, _, ok := root.lookup(ctx, "//a/link/f.txt")
			if !ok || gotEnt != targetFile || gotResolved != "/a/real/f.txt" {
				t.Fatalf("lookup(//a/link/f.txt) = (%v, %q, %t), want (%p, /a/real/f.txt, true)", gotEnt, gotResolved, ok, targetFile)
			}
			updated := &entry{mode: 0o644, size: 7}
			updated.initLocalReady(true)
			storedEnt, storedResolved, err := root.store(ctx, "//a/link/f.txt", updated)
			if err != nil || storedEnt != updated || storedResolved != "/a/real/f.txt" {
				t.Errorf("store(//a/link/f.txt) = (%p, %q, %v), want (%p, /a/real/f.txt, nil)", storedEnt, storedResolved, err, updated)
			}
		})
		return
	}
	for _, tc := range []struct {
		name         string
		linkPath     path.Path
		linkTarget   string
		queryPath    path.Path
		wantResolved path.Path
	}{
		{"unc_relative_parent", "//server/share/a/link", "../b", "//server/share/a/link/f.txt", "//server/share/b/f.txt"},
		{"unc_abs_target", "//server/share/link", "//other/share2/dir", "//server/share/link/f.txt", "//other/share2/dir/f.txt"},
		{"ext_unc_clamp_dotdot", "//?/UNC/server/share/link", "../../b", "//?/UNC/server/share/link/f.txt", "//?/UNC/server/share/b/f.txt"},
		{"drive_relative_parent", "C:/a/link", "../b", "C:/a/link/f.txt", "C:/b/f.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root := &directory{isRoot: true}
			link := &entry{mode: 0o644 | fs.ModeSymlink, target: tc.linkTarget}
			link.initLocalReady(true)
			putCachedEntry(t, root, tc.linkPath, link)

			targetFile := &entry{mode: 0o644}
			targetFile.initLocalReady(true)
			putCachedEntry(t, root, tc.wantResolved, targetFile)

			gotEnt, gotResolved, _, ok := root.lookup(ctx, tc.queryPath)
			if !ok || gotEnt != targetFile || gotResolved != tc.wantResolved {
				t.Fatalf("lookup(%q) = (%v, %q, %t), want (%p, %q, true)", tc.queryPath, gotEnt, gotResolved, ok, targetFile, tc.wantResolved)
			}

			updated := &entry{mode: 0o644, size: 7}
			updated.initLocalReady(true)
			storedEnt, storedResolved, err := root.store(ctx, tc.queryPath, updated)
			if err != nil || storedEnt != updated || storedResolved != tc.wantResolved {
				t.Errorf("store(%q) = (%p, %q, %v), want (%p, %q, nil)", tc.queryPath, storedEnt, storedResolved, err, updated, tc.wantResolved)
			}
		})
	}
}

func TestDirLookup_SymlinkRootAncestor(t *testing.T) {
	t.Run("dotdot_escaping_symlink", func(t *testing.T) {
		ctx := t.Context()
		hfs := &HashFS{directory: &directory{isRoot: true}}

		rootLink := &entry{mode: 0o644 | fs.ModeSymlink, target: "/other/dir"}
		rootLink.initLocalReady(true)
		putCachedEntry(t, hfs.directory, "/ws/link", rootLink)

		innerLink := &entry{mode: 0o644 | fs.ModeSymlink, target: "../../../x"}
		innerLink.initLocalReady(true)
		putCachedEntry(t, hfs.directory, "/other/dir/sub/a/l", innerLink)

		wantEnt := &entry{mode: 0o644, size: 1}
		wantEnt.initLocalReady(true)
		putCachedEntry(t, hfs.directory, "/other/x/f", wantEnt)

		decoyEnt := &entry{mode: 0o644, size: 2}
		decoyEnt.initLocalReady(true)
		putCachedEntry(t, hfs.directory, "/ws/x/f", decoyEnt)

		gotEnt, gotResolved, _, ok := hfs.dirLookup(ctx, "/ws/link/sub", "a/l/f")
		if !ok || gotEnt != wantEnt || gotResolved != "/other/x/f" {
			t.Fatalf("dirLookup(/ws/link/sub, a/l/f) = (%p, %q, %t), want (%p, %q, true)", gotEnt, gotResolved, ok, wantEnt, "/other/x/f")
		}
	})

	t.Run("relative_symlink_drive_like_no_escape", func(t *testing.T) {
		ctx := t.Context()
		hfs := &HashFS{directory: &directory{isRoot: true}}

		dotLink := &entry{mode: 0o644 | fs.ModeSymlink, target: "."}
		dotLink.initLocalReady(true)
		putCachedEntry(t, hfs.directory, "/ws/link", dotLink)

		dotdotLink := &entry{mode: 0o644 | fs.ModeSymlink, target: "../D:/secret_dir"}
		dotdotLink.initLocalReady(true)
		putCachedEntry(t, hfs.directory, "/ws/a/link", dotdotLink)

		wantDot := &entry{mode: 0o644, size: 1}
		wantDot.initLocalReady(true)
		putCachedEntry(t, hfs.directory, "/ws/D:/secret", wantDot)

		wantDotDot := &entry{mode: 0o644, size: 2}
		wantDotDot.initLocalReady(true)
		putCachedEntry(t, hfs.directory, "/ws/D:/secret_dir/f", wantDotDot)

		decoy := &entry{mode: 0o644, size: 9}
		decoy.initLocalReady(true)
		putCachedEntry(t, hfs.directory, "D:/secret", decoy)
		putCachedEntry(t, hfs.directory, "D:/secret_dir/f", decoy)

		if gotEnt, gotResolved, _, ok := hfs.dirLookup(ctx, "/ws", "link/D:/secret"); !ok || gotEnt != wantDot || gotResolved != "/ws/D:/secret" {
			t.Errorf("dirLookup(/ws, link/D:/secret) = (%p, %q, %t); want (%p, /ws/D:/secret, true)", gotEnt, gotResolved, ok, wantDot)
		}
		if gotEnt, gotResolved, _, ok := hfs.dirLookup(ctx, "/ws", "a/link/f"); !ok || gotEnt != wantDotDot || gotResolved != "/ws/D:/secret_dir/f" {
			t.Errorf("dirLookup(/ws, a/link/f) = (%p, %q, %t); want (%p, /ws/D:/secret_dir/f, true)", gotEnt, gotResolved, ok, wantDotDot)
		}
	})

	if runtime.GOOS != "windows" {
		t.Run("linux_drive_like_relative_symlink", func(t *testing.T) {
			ctx := t.Context()
			hfs := &HashFS{directory: &directory{isRoot: true}}

			link := &entry{mode: 0o644 | fs.ModeSymlink, target: "C:/dir"}
			link.initLocalReady(true)
			putCachedEntry(t, hfs.directory, "/ws/sub/link", link)

			wantEnt := &entry{mode: 0o644, size: 3}
			wantEnt.initLocalReady(true)
			putCachedEntry(t, hfs.directory, "/ws/sub/C:/dir/file", wantEnt)

			decoy := &entry{mode: 0o644, size: 9}
			decoy.initLocalReady(true)
			putCachedEntry(t, hfs.directory, "C:/dir/file", decoy)

			if gotEnt, gotResolved, _, ok := hfs.dirLookup(ctx, "/ws/sub", "link/file"); !ok || gotEnt != wantEnt || gotResolved != "/ws/sub/C:/dir/file" {
				t.Errorf("dirLookup(/ws/sub, link/file) = (%p, %q, %t); want (%p, /ws/sub/C:/dir/file, true)", gotEnt, gotResolved, ok, wantEnt)
			}
			if _, gotResolved, _, ok := hfs.dirLookup(ctx, "/ws/sub", "link/missing"); ok || gotResolved != "/ws/sub/C:/dir/missing" {
				t.Errorf("dirLookup(/ws/sub, link/missing) = (%q, %t); want (/ws/sub/C:/dir/missing, false)", gotResolved, ok)
			}
		})
		return
	}
	t.Run("windows_drive_rooted_target", func(t *testing.T) {
		ctx := t.Context()
		hfs := &HashFS{directory: &directory{isRoot: true}}

		rootLink := &entry{mode: 0o644 | fs.ModeSymlink, target: "D:/real"}
		rootLink.initLocalReady(true)
		putCachedEntry(t, hfs.directory, "C:/link", rootLink)

		innerLink := &entry{mode: 0o644 | fs.ModeSymlink, target: `\dir`}
		innerLink.initLocalReady(true)
		putCachedEntry(t, hfs.directory, "D:/real/sub/a/l", innerLink)

		wantEnt := &entry{mode: 0o644, size: 1}
		wantEnt.initLocalReady(true)
		putCachedEntry(t, hfs.directory, "D:/dir/f", wantEnt)

		decoyEnt := &entry{mode: 0o644, size: 2}
		decoyEnt.initLocalReady(true)
		putCachedEntry(t, hfs.directory, "C:/dir/f", decoyEnt)

		gotEnt, gotResolved, _, ok := hfs.dirLookup(ctx, "C:/link/sub", "a/l/f")
		if !ok || gotEnt != wantEnt || gotResolved != "D:/dir/f" {
			t.Fatalf("dirLookup(C:/link/sub, a/l/f) = (%p, %q, %t), want (%p, %q, true)", gotEnt, gotResolved, ok, wantEnt, "D:/dir/f")
		}
	})
}

func TestStoreEntry_RootLeafGuard(t *testing.T) {
	ctx := t.Context()
	if runtime.GOOS != "windows" {
		t.Skip("windows root leaf guard test")
	}
	root := &directory{isRoot: true}

	neg := newLocalEntry()
	neg.err = fs.ErrNotExist
	for _, p := range []path.Path{"//nonexistent-srv/share", "//nonexistent-srv", "Z:/"} {
		got, _, err := root.storeProbe(ctx, p, neg)
		if err != nil || got != neg {
			t.Errorf("storeProbe(%q, neg) = (%p, %v), want (%p, nil)", p, got, err, neg)
		}
		if _, _, _, ok := root.lookup(ctx, p); ok {
			t.Errorf("lookup(%q) unexpectedly found negative-cached root", p)
		}
		if _, _, _, ok := root.lookup(ctx, "//nonexistent-srv"); ok {
			t.Errorf("lookup(//nonexistent-srv) unexpectedly cached orphan ancestor after storeProbe(%q)", p)
		}
		nonDir := &entry{mode: 0o644}
		nonDir.initLocalReady(true)
		if _, _, err := root.store(ctx, p, nonDir); err == nil {
			t.Errorf("store(%q, non-dir) = nil, want error", p)
		}
		if _, _, _, ok := root.lookup(ctx, "//nonexistent-srv"); ok {
			t.Errorf("lookup(//nonexistent-srv) unexpectedly cached orphan ancestor after store(%q, non-dir)", p)
		}
	}
}

func TestStatNewEntry_RecomputesResolvedFullname(t *testing.T) {
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	realDir := filepath.Join(dir, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realDir, "target.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hfs.Close(context.WithoutCancel(ctx)) })

	root := filepath.ToSlash(dir)
	if err := hfs.Symlink(ctx, root, "real", "link", time.Now(), nil, nil); err != nil {
		t.Fatalf("Symlink(link -> real): %v", err)
	}
	e, err := hfs.statNewEntry(ctx, root, "link/target.txt", path.JoinRoot(root, "link/target.txt"), statOpts{})
	if err != nil {
		t.Fatalf("statNewEntry(link/target.txt): %v", err)
	}
	if e.size != 5 {
		t.Errorf("statNewEntry(link/target.txt).size = %d; want 5", e.size)
	}
	got, resolved, _, ok := hfs.dirLookup(ctx, root, "real/target.txt")
	if !ok || got != e || resolved != "real/target.txt" {
		t.Errorf("dirLookup(real/target.txt) = (%p, %q, %t); want (%p, real/target.txt, true)", got, resolved, ok, e)
	}
}

func TestStoreNextDir_MissingRootPrefixDoesNotCachePositiveDir(t *testing.T) {
	ctx := t.Context()
	missingOnDisk := filepath.Join(t.TempDir(), "nonexistent-root")
	for _, tc := range []struct {
		origFname path.Path
		prefix    string
		elem      string
	}{
		{"Z:/missing.txt", "Z:", "Z:"},
		{"//nonexistent-srv/share/missing.txt", "//nonexistent-srv/share", "share"},
	} {
		isSynthetic := isSyntheticRootPrefixForOS(tc.prefix, "windows")
		isRootPrefix := isFilesystemRootForOS(tc.prefix, "windows")

		root := &directory{isRoot: true}
		pe := pathElements{origFname: tc.origFname, prefix: tc.prefix}
		r := storeNewIntermediateDir(ctx, root, pe, tc.elem, true, false, storeOpts{isProbe: true}, isSynthetic, isRootPrefix, func(string) string {
			return missingOnDisk
		})
		if r.dir != nil || r.target != "" || !r.missing || r.evicted {
			t.Errorf("negative probe storeNewIntermediateDir(%q) = %+v; want missing", tc.prefix, r)
		}
		if ent, ok := root.child(tc.elem); ok {
			t.Errorf("negative probe cached %q = %v; want absent", tc.elem, ent)
		}

		r = storeNewIntermediateDir(ctx, root, pe, tc.elem, false, false, storeOpts{}, isSynthetic, isRootPrefix, func(string) string {
			return missingOnDisk
		})
		if r.dir == nil || r.target != "" || r.missing || r.evicted {
			t.Errorf("positive store storeNewIntermediateDir(%q) = %+v; want non-nil dir", tc.prefix, r)
		}
		if ent, ok := root.child(tc.elem); !ok || ent.getErr() != nil || ent.getDir() == nil || !ent.isLocalReady() {
			t.Errorf("positive store cached %q = (%v, %t); want local-ready dir with nil err", tc.elem, ent, ok)
		}
	}

	if runtime.GOOS == "windows" {
		var unusedDrive string
		for d := byte('Z'); d >= 'A'; d-- {
			if _, err := os.Lstat(string(d) + `:\`); err != nil {
				unusedDrive = string(d) + ":"
				break
			}
		}
		if unusedDrive != "" {
			root := &directory{isRoot: true}
			neg := newLocalEntry()
			neg.err = fs.ErrNotExist
			got, _, err := root.storeProbe(ctx, path.Path(unusedDrive+"/missing.txt"), neg)
			if err != nil || !errors.Is(got.getErr(), fs.ErrNotExist) {
				t.Errorf("storeProbe(%s/missing.txt) = (%v, %v); want ErrNotExist", unusedDrive, got, err)
			}
			if ent, _, _, ok := root.lookup(ctx, path.Path(unusedDrive)); ok {
				t.Errorf("lookup(%s) = %v; want not cached", unusedDrive, ent)
			}
		}
	}
}

func TestStoreNextDir_UNCRootPrefixSkipsNegativeCache(t *testing.T) {
	ctx := t.Context()
	if runtime.GOOS != "windows" {
		fullRoot := &directory{isRoot: true}
		neg := newLocalEntry()
		neg.err = fs.ErrNotExist
		got, _, err := fullRoot.storeProbe(ctx, "//nonexistent-unc-server-siso-test/share/ws/missing.txt", neg)
		if err != nil || !errors.Is(got.getErr(), fs.ErrNotExist) {
			t.Fatalf("storeProbe(//nonexistent...) = (%v, %v), want ErrNotExist", got, err)
		}
		ent, _, _, found := fullRoot.lookup(ctx, "/nonexistent-unc-server-siso-test")
		if !found || !errors.Is(ent.getErr(), fs.ErrNotExist) {
			t.Errorf("lookup(/nonexistent-unc-server-siso-test) = (%v, %t), want cached ErrNotExist", ent, found)
		}
		return
	}
	for _, tc := range []struct {
		prefix string
		elem   string
	}{
		{"//", ""},
		{"//nonexistent-unc-server-siso-test", "nonexistent-unc-server-siso-test"},
		{"//?/UNC", "UNC"},
		{"//?/UNC/nonexistent-unc-server-siso-test", "nonexistent-unc-server-siso-test"},
	} {
		var absent absentTracker
		root := &directory{isRoot: true, absent: &absent}
		pe := pathElements{
			origFname: "//nonexistent-unc-server-siso-test/share/ws/missing.txt",
			prefix:    tc.prefix,
		}
		r := storeNextDir(ctx, root, pe, tc.elem, true, false, storeOpts{isProbe: true})
		if r.dir == nil || r.target != "" || r.missing || r.evicted || r.dir.isAbsentOnDisk() || absent.dirs.Load() != 0 {
			t.Fatalf("storeNextDir(%q) = (%v, %q, %t, %t, absent=%t, count=%d), want non-nil present dir", tc.prefix, r.dir, r.target, r.missing, r.evicted, r.dir != nil && r.dir.isAbsentOnDisk(), absent.dirs.Load())
		}
		ent, ok := root.child(tc.elem)
		if !ok || ent.getErr() != nil || ent.getDir() == nil || !ent.isLocalReady() {
			t.Fatalf("cached %q = (%v, %t), want local-ready dir with nil err", tc.prefix, ent, ok)
		}
	}
}

func TestIsAtOrAboveAndRewriteRoot(t *testing.T) {
	for _, tc := range []struct {
		prefix, root string
		above        bool
	}{
		{"/a", "/", false},
		{"/", "/", true},
		{"//srv/sh", "/", false},
		{"//srv/sh", "//", false},
		{"C:/a", "C:/", false},
		{"C:/", "C:/", true},
		{"C:/", "C:", true},
		{"C:", "C:/ws", true},
		{"/ws/a", "/ws", false},
		{"/ws", "/ws", true},
		{"/a", "/a/ws", true},
		{"/a", "/ab/ws", false},
		{"/ws2/a", "/ws", false},
		{"/ws", "", false},
		{"out/sub", ".", false},
		{".", ".", true},
		{"..", ".", false},
		{"../out", ".", false},
		{"/ws/out", ".", false},
		{"/ws/out/../../other", "/ws", false},
		{"/ws/..", "/ws", false},
		{"/ws/./a", "/ws", false},
	} {
		if got := isAtOrAbove(tc.prefix, tc.root); got != tc.above {
			t.Errorf("isAtOrAbove(%q, %q) = %t, want %t", tc.prefix, tc.root, got, tc.above)
		}
	}

	for _, tc := range []struct {
		s    string
		want bool
	}{
		{"", false},
		{"a/b/c", false},
		{"a/..b/c", false},
		{"a/./c", false},
		{"..", true},
		{"../a", true},
		{"a/../b", true},
		{"a/..", true},
	} {
		if got := hasDotDotSegment(tc.s); got != tc.want {
			t.Errorf("hasDotDotSegment(%q) = %t, want %t", tc.s, got, tc.want)
		}
	}

	for _, tc := range []struct {
		root, prefix, target, goos, want string
	}{
		{"/a/link/sub", "/a/link", "real", "linux", "/a/real/sub"},
		{"/a/link", "/a/link", "real", "linux", "/a/real"},
		{"/a/link/sub", "/a/link", "/", "linux", "/sub"},
		{"/other/ws", "/a/link", "real", "linux", "/other/ws"},
		{".", ".", "real", "linux", "."},
		{"C:/ws", "C:", "D:/real", "windows", "D:/real/ws"},
		{"C:/ws", "C:/ws", "D:/", "windows", "D:/"},
	} {
		if got := rewriteRootForSymlinkForOS(tc.root, tc.prefix, tc.target, tc.goos); got != tc.want {
			t.Errorf("rewriteRootForSymlinkForOS(%q, %q, %q, %q) = %q, want %q", tc.root, tc.prefix, tc.target, tc.goos, got, tc.want)
		}
	}
}

// TestNeedPathClean checks that needPathClean detects "." and ".." path
// elements anywhere in a path, including after earlier dots and at the end.
func TestNeedPathClean(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"", false},
		{"a/b/foo.h", false},
		{"dir.v1/sub.v2/foo.h", false},
		{".hidden/..foo/bar./baz../...", false},
		{".", true},
		{"..", true},
		{"./foo", true},
		{"../foo", true},
		{"a/.", true},
		{"a/..", true},
		{"a/b/.", true},
		{"a/b/..", true},
		{"dir.v1/../foo", true},
		{"a.b/./c", true},
		{"a.b/.", true},
		{"a.b/..", true},
		{"a//b", true},
		{`a\b`, true},
	} {
		if got := needPathClean(tc.name); got != tc.want {
			t.Errorf("needPathClean(%q) = %t; want %t", tc.name, got, tc.want)
		}
	}
}

// TestDirLookup_SymlinkRootAndDotElements checks that dirLookup resolves a
// symlinked workspace root and paths with dot elements after earlier dots.
func TestDirLookup_SymlinkRootAndDotElements(t *testing.T) {
	ctx := t.Context()
	hfs := &HashFS{directory: &directory{isRoot: true}}

	rootLink := &entry{mode: 0o644 | fs.ModeSymlink, target: "/real/ws"}
	rootLink.initLocalReady(true)
	putCachedEntry(t, hfs.directory, "/ws/link", rootLink)

	fooEnt := &entry{mode: 0o644, size: 1}
	fooEnt.initLocalReady(true)
	putCachedEntry(t, hfs.directory, "/real/ws/foo", fooEnt)

	cEnt := &entry{mode: 0o644, size: 2}
	cEnt.initLocalReady(true)
	putCachedEntry(t, hfs.directory, "/real/ws/a.b/c", cEnt)

	subEnt := &entry{mode: 0o755 | fs.ModeDir, directory: &directory{}}
	subEnt.initLocalReady(true)
	putCachedEntry(t, hfs.directory, "/real/ws/sub", subEnt)

	subFooEnt := &entry{mode: 0o644, size: 3}
	subFooEnt.initLocalReady(true)
	putCachedEntry(t, hfs.directory, "/real/ws/sub/foo", subFooEnt)

	wsEnt, _, _, ok := hfs.directory.lookup(ctx, "/real/ws")
	if !ok {
		t.Fatal("lookup(/real/ws) failed")
	}

	for _, tc := range []struct {
		root         string
		fname        path.Path
		wantEnt      *entry
		wantResolved path.Path
		wantOK       bool
	}{
		{"/ws/link", "foo", fooEnt, "/real/ws/foo", true},
		{"/ws/link/sub", "foo", subFooEnt, "/real/ws/sub/foo", true},
		{"/ws/link/sub", "missing", nil, "/real/ws/sub/missing", false},
		{"/ws/link/unseen", "foo", nil, "/real/ws/unseen/foo", false},
		{"/ws/link/foo", "bar", nil, "/real/ws/foo/bar", false},
		{"/real/ws", "dir.v1/../foo", fooEnt, "/real/ws/foo", true},
		{"/real/ws", "a.b/./c", cEnt, "/real/ws/a.b/c", true},
		{"/real/ws", "sub/.", subEnt, "/real/ws/sub", true},
		{"/real/ws", "sub/..", wsEnt, "/real/ws", true},
	} {
		gotEnt, gotResolved, _, ok := hfs.dirLookup(ctx, tc.root, tc.fname)
		if ok != tc.wantOK || gotEnt != tc.wantEnt || gotResolved != tc.wantResolved {
			t.Errorf("dirLookup(%q, %q) = (%p, %q, %t); want (%p, %q, %t)", tc.root, tc.fname, gotEnt, gotResolved, ok, tc.wantEnt, tc.wantResolved, tc.wantOK)
		}
	}
}
