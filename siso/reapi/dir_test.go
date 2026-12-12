// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package reapi

import (
	"fmt"
	"runtime"
	"runtime/metrics"
	"testing"
	"unsafe"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/sync/clockcache"
)

func testDirectories() []*rpb.Directory {
	d1 := digest.SHA256.FromBytes([]byte("1")).Proto()
	d2 := digest.SHA256.FromBytes([]byte("22")).Proto()
	props := &rpb.NodeProperties{
		Mtime:    timestamppb.Now(),
		UnixMode: wrapperspb.UInt32(0o755),
	}
	return []*rpb.Directory{
		{},
		{Files: []*rpb.FileNode{{Name: "a.h", Digest: d1}}},
		{
			Files: []*rpb.FileNode{
				{Name: "a.h", Digest: d1},
				{Name: "run.sh", Digest: d2, IsExecutable: true, NodeProperties: props},
				{Name: "empty"},
			},
			Directories: []*rpb.DirectoryNode{
				{Name: "sub", Digest: d2},
				{Name: "ディレクトリ", Digest: d1},
			},
			Symlinks: []*rpb.SymlinkNode{
				{Name: "link", Target: "../a.h", NodeProperties: props},
				{Name: "dangling", Target: "/nonexistent"},
			},
			NodeProperties: props,
		},
		{Symlinks: []*rpb.SymlinkNode{{Name: "only", Target: "x"}}},
		{Directories: []*rpb.DirectoryNode{{Name: "d"}}},
	}
}

// wantDir returns dir as a Dir keeps it: without node properties.
func wantDir(dir *rpb.Directory) *rpb.Directory {
	dir = proto.Clone(dir).(*rpb.Directory)
	dir.NodeProperties = nil
	// A Dir doesn't tell an empty digest from none, and Proto
	// returns none for both.
	for _, f := range dir.Files {
		f.NodeProperties = nil
		f.Digest = digest.FromProto(f.Digest).Proto()
	}
	for _, d := range dir.Directories {
		d.Digest = digest.FromProto(d.Digest).Proto()
	}
	for _, s := range dir.Symlinks {
		s.NodeProperties = nil
	}
	return dir
}

func TestDir(t *testing.T) {
	for i, dir := range testDirectories() {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			b, err := proto.Marshal(dir)
			if err != nil {
				t.Fatal(err)
			}
			d, err := ParseDir(b)
			if err != nil {
				t.Fatalf("ParseDir=%v", err)
			}
			if diff := cmp.Diff(wantDir(dir), d.Proto(), protocmp.Transform()); diff != "" {
				t.Errorf("ParseDir(...).Proto() diff -want +got:\n%s", diff)
			}
			if diff := cmp.Diff(wantDir(dir), NewDir(dir).Proto(), protocmp.Transform()); diff != "" {
				t.Errorf("NewDir(...).Proto() diff -want +got:\n%s", diff)
			}
			if d.NumFiles() != len(dir.Files) || d.NumDirectories() != len(dir.Directories) || d.NumSymlinks() != len(dir.Symlinks) {
				t.Errorf("ParseDir: %d files, %d dirs, %d symlinks; want %d, %d, %d", d.NumFiles(), d.NumDirectories(), d.NumSymlinks(), len(dir.Files), len(dir.Directories), len(dir.Symlinks))
			}
			if got, want := d.IsEmpty(), len(dir.Files)+len(dir.Directories)+len(dir.Symlinks) == 0; got != want {
				t.Errorf("IsEmpty()=%t; want %t", got, want)
			}
			for i, f := range dir.Files {
				name, dg, x := d.File(i)
				if name != f.Name || dg != digest.FromProto(f.Digest) || x != f.IsExecutable {
					t.Errorf("File(%d)=%q, %v, %t; want %q, %v, %t", i, name, dg, x, f.Name, digest.FromProto(f.Digest), f.IsExecutable)
				}
			}
			for i, sd := range dir.Directories {
				if name, dg := d.Directory(i); name != sd.Name || dg != digest.FromProto(sd.Digest) {
					t.Errorf("Directory(%d)=%q, %v; want %q, %v", i, name, dg, sd.Name, digest.FromProto(sd.Digest))
				}
			}
			for i, s := range dir.Symlinks {
				if name, target := d.Symlink(i); name != s.Name || target != s.Target {
					t.Errorf("Symlink(%d)=%q, %q; want %q, %q", i, name, target, s.Name, s.Target)
				}
			}
		})
	}
}

// TestParseDirWire checks ParseDir against proto.Unmarshal on wire bytes
// that proto.Marshal doesn't produce.
func TestParseDirWire(t *testing.T) {
	str := func(num protowire.Number, s string) []byte {
		b := protowire.AppendTag(nil, num, protowire.BytesType)
		return protowire.AppendString(b, s)
	}
	msg := func(num protowire.Number, parts ...[]byte) []byte {
		var v []byte
		for _, p := range parts {
			v = append(v, p...)
		}
		b := protowire.AppendTag(nil, num, protowire.BytesType)
		return protowire.AppendBytes(b, v)
	}
	varint := func(num protowire.Number, v uint64) []byte {
		b := protowire.AppendTag(nil, num, protowire.VarintType)
		return protowire.AppendVarint(b, v)
	}
	cat := func(parts ...[]byte) []byte {
		var b []byte
		for _, p := range parts {
			b = append(b, p...)
		}
		return b
	}
	dg := func(hash string, size uint64) []byte {
		return msg(2, str(1, hash), varint(2, size))
	}
	for _, tc := range []struct {
		name string
		b    []byte
	}{
		{"interleaved", cat(
			msg(1, str(1, "f1"), dg("aa", 1)),
			msg(2, str(1, "d1"), dg("bb", 2)),
			msg(3, str(1, "s1"), str(2, "t1")),
			msg(1, str(1, "f2"), dg("cc", 3), varint(4, 1)),
		)},
		{"repeated_name", msg(1, str(1, "old"), str(1, "new"), dg("aa", 1))},
		{"merged_digest", msg(1, str(1, "f"), msg(2, str(1, "aa")), msg(2, varint(2, 7)))},
		{"merged_digest_override", msg(1, str(1, "f"), dg("aa", 1), dg("bb", 2))},
		{"unknown_fields", cat(
			varint(99, 5),
			msg(1, str(1, "f"), varint(77, 1), dg("aa", 1), str(55, "x")),
			msg(2, str(1, "d"), msg(2, str(1, "bb"), varint(9, 1))),
		)},
		{"is_executable_large", msg(1, str(1, "f"), varint(4, 300))},
		{"field_order", msg(1, dg("aa", 1), varint(4, 1), str(1, "f"))},
		{"negative_size", msg(1, str(1, "f"), dg("aa", 1<<63))},
		{"wrong_wire_type_name", msg(1, varint(1, 5), dg("aa", 1))},
		{"wrong_wire_type_files", varint(1, 5)},
		{"wrong_wire_type_exec", msg(1, str(1, "f"), str(4, "x"))},
		{"invalid_utf8_name", msg(1, str(1, "\xff"), dg("aa", 1))},
		{"invalid_utf8_hash", msg(2, str(1, "d"), dg("\xfe", 1))},
		{"invalid_utf8_overridden", msg(1, str(1, "\xff"), str(1, "ok"))},
		{"truncated", msg(1, str(1, "f"), dg("aa", 1))[:5]},
		{"bad_tag", []byte{0x00}},
		{"group", cat(protowire.AppendTag(nil, 8, protowire.StartGroupType), protowire.AppendTag(nil, 8, protowire.EndGroupType))},
		{"invalid_utf8_target", msg(3, str(1, "s"), str(2, "\xff"))},
		{"invalid_file_node_properties", msg(1, str(1, "f"), msg(6, msg(1, str(1, "\xff"))))},
		{"invalid_symlink_node_properties", msg(3, str(1, "s"), msg(4, msg(1, str(1, "\xff"))))},
		{"merged_digest_keeps_size", msg(1, str(1, "f"), dg("aa", 1), msg(2, str(1, "bb")))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkParseDir(t, tc.b)
		})
	}
}

// checkParseDir checks that ParseDir(b) fails if and only if
// proto.Unmarshal fails, and otherwise returns the same directory.
func checkParseDir(t *testing.T, b []byte) {
	t.Helper()
	want := &rpb.Directory{}
	wantErr := proto.Unmarshal(b, want)
	got, err := ParseDir(b)
	if (err != nil) != (wantErr != nil) {
		t.Fatalf("ParseDir(%q) err=%v; proto.Unmarshal err=%v", b, err, wantErr)
	}
	if err != nil {
		return
	}
	if diff := cmp.Diff(wantDir(want), got.Proto(), protocmp.Transform(), protocmp.IgnoreUnknown()); diff != "" {
		t.Errorf("ParseDir(%q) diff -want +got:\n%s", b, diff)
	}
}

func FuzzParseDir(f *testing.F) {
	for _, dir := range testDirectories() {
		b, err := proto.Marshal(dir)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		checkParseDir(t, b)
	})
}

func TestParseDirAllocs(t *testing.T) {
	if raceEnabled {
		t.Skip("allocations differ with the race detector")
	}
	// Without node properties, which ParseDir leaves to proto.Unmarshal.
	dir := wantDir(testDirectories()[2])
	b, err := proto.Marshal(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseDir(b); err != nil {
		t.Fatal(err)
	}
	// The Dir, its bytes and its nodes.
	if n := testing.AllocsPerRun(100, func() {
		if _, err := ParseDir(b); err != nil {
			t.Fatal(err)
		}
	}); n != 3 {
		t.Errorf("ParseDir: %v allocs; want 3", n)
	}
}

// BenchmarkParseDir compares ParseDir with proto.Unmarshal of a directory
// with 20 files and 4 subdirectories, and reports the heap objects that
// the result keeps.
func BenchmarkParseDir(b *testing.B) {
	dir := &rpb.Directory{}
	for i := range 20 {
		name := fmt.Sprintf("header_%02d.h", i)
		dir.Files = append(dir.Files, &rpb.FileNode{Name: name, Digest: digest.SHA256.FromBytes([]byte(name)).Proto()})
	}
	for i := range 4 {
		name := fmt.Sprintf("sub%d", i)
		dir.Directories = append(dir.Directories, &rpb.DirectoryNode{Name: name, Digest: digest.SHA256.FromBytes([]byte(name)).Proto()})
	}
	data, err := proto.Marshal(dir)
	if err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		parse func() any
	}{
		{"proto.Unmarshal", func() any {
			d := &rpb.Directory{}
			if err := proto.Unmarshal(data, d); err != nil {
				b.Fatal(err)
			}
			return d
		}},
		{"ParseDir", func() any {
			d, err := ParseDir(data)
			if err != nil {
				b.Fatal(err)
			}
			return d
		}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			const n = 1000
			objects, scan := liveHeap(func() any {
				ds := make([]any, n)
				for i := range ds {
					ds[i] = tc.parse()
				}
				return ds
			})
			b.ReportAllocs()
			for b.Loop() {
				tc.parse()
			}
			b.ReportMetric(objects/n, "objects/dir")
			b.ReportMetric(scan/n, "scanB/dir")
		})
	}
}

// liveHeap returns the number of heap objects and of scannable heap
// bytes that the value returned by f keeps alive. Call it before other
// allocations of the benchmark: the runtime's count of small pointer-free
// objects lags when their spans are reused.
func liveHeap(f func() any) (objects, scanBytes float64) {
	read := func() (uint64, uint64) {
		s := []metrics.Sample{{Name: "/gc/heap/objects:objects"}, {Name: "/gc/scan/heap:bytes"}}
		metrics.Read(s)
		return s[0].Value.Uint64(), s[1].Value.Uint64()
	}
	runtime.GC()
	o0, b0 := read()
	v := f()
	runtime.GC()
	o1, b1 := read()
	runtime.KeepAlive(v)
	return float64(o1) - float64(o0), float64(b1) - float64(b0)
}

func TestDirHashesAndChildDirLinks(t *testing.T) {
	if got := unsafe.Sizeof(dirNode{}); got != 32 {
		t.Errorf("sizeof(dirNode) = %d; want 32", got)
	}
	if got := unsafe.Sizeof(Dir{}); got != 64 {
		t.Errorf("sizeof(Dir) = %d; want 64", got)
	}
	for i, orig := range testDirectories() {
		b, err := proto.Marshal(orig)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name string
			d    *Dir
		}{
			{"parse", mustParseDir(t, b)},
			{"new", NewDir(orig)},
		} {
			for j := range tc.d.NumFiles() {
				name, h, dg, exec := tc.d.FileWithHash(j)
				wn, wdg, wexec := tc.d.File(j)
				if name != wn || dg != wdg || exec != wexec || h != path.HashName(name) {
					t.Errorf("case %d %s FileWithHash(%d) mismatch: got (%q, %#x, %v, %t)", i, tc.name, j, name, h, dg, exec)
				}
			}
			for j := range tc.d.NumDirectories() {
				name, h, dg := tc.d.DirectoryWithHash(j)
				wn, wdg := tc.d.Directory(j)
				if name != wn || dg != wdg || h != path.HashName(name) {
					t.Errorf("case %d %s DirectoryWithHash(%d) mismatch: got (%q, %#x, %v)", i, tc.name, j, name, h, dg)
				}
			}
			for j := range tc.d.NumSymlinks() {
				name, h, target := tc.d.SymlinkWithHash(j)
				wn, wtarget := tc.d.Symlink(j)
				if name != wn || target != wtarget || h != path.HashName(name) {
					t.Errorf("case %d %s SymlinkWithHash(%d) mismatch: got (%q, %#x, %q)", i, tc.name, j, name, h, target)
				}
			}
		}
	}

	parent := NewDir(&rpb.Directory{
		Directories: []*rpb.DirectoryNode{
			{Name: "sub", Digest: digest.SHA256.Empty().Proto()},
		},
	})
	if got := parent.loadChildDir(0); got != nil {
		t.Fatalf("initial loadChildDir(0) = %p; want nil", got)
	}
	var cache clockcache.Cache[string, Dir]
	cache.Init(1, func(string, *Dir) int64 { return 1 })
	child := NewDir(&rpb.Directory{})
	_, h := cache.LoadOrStoreHandle("sub", child)
	parent.storeChildDir(0, h)
	if got := parent.loadChildDir(0); got != child {
		t.Fatalf("loadChildDir(0) = %p; want %p", got, child)
	}
	// Evicting the child from the cache clears the link on load.
	cache.LoadOrStore("other", NewDir(&rpb.Directory{}))
	if got := parent.loadChildDir(0); got != nil {
		t.Fatalf("loadChildDir(0) after eviction = %p; want nil", got)
	}
	if links := parent.childDirs.Load(); links.ptrs[0].Load() != nil {
		t.Fatal("evicted child link slot was not cleared")
	}
	// An evicted handle is not linked again.
	parent.storeChildDir(0, h)
	if links := parent.childDirs.Load(); links.ptrs[0].Load() != nil {
		t.Error("storeChildDir linked an evicted handle")
	}
}

func mustParseDir(t *testing.T, b []byte) *Dir {
	t.Helper()
	d, err := ParseDir(b)
	if err != nil {
		t.Fatalf("ParseDir: %v", err)
	}
	return d
}
