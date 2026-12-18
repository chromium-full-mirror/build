// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjautil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/google/go-cmp/cmp"
)

// TODO(b/267409605): At minimum have test parity with
// https://github.com/ninja-build/ninja/blob/d4017a2b1ea642f12dabe05ec99b2a16c93e99aa/src/deps_log_test.cc

func TestReadWriteDepsLog(t *testing.T) {
	ctx := t.Context()
	fname := filepath.Join(t.TempDir(), "mydepslog")
	t1 := time.Unix(1, 0)
	t2 := time.Unix(2, 0)

	dl1, err := NewDepsLog(ctx, fname)
	if err != nil {
		t.Errorf("NewDepsLog(ctx, %s)=_, %v; want nil error", fname, err)
	}
	r, err := dl1.Record(ctx, "out.o", t1, []string{"foo.h", "bar.h"})
	if err != nil || !r {
		t.Errorf(`dl1.Record(ctx, "out.o", %v, []string{"foo.h", "bar.h"})=%t, %v; want true, nil error`, t1, r, err)
	}
	r, err = dl1.Record(ctx, "out2.o", t2, []string{"foo.h", "bar2.h"})
	if err != nil || !r {
		t.Errorf(`dl1.Record(ctx, "out2.o", %v, []string{"foo.h", "bar2.h"})=%t, %v; want true, nil error`, t2, r, err)
	}
	// Get will not see recorded entry in the same session.
	var want []string
	deps, mtime, err := dl1.RetrievePaths(ctx, "out.o")
	if err == nil {
		t.Errorf(`d1.RetrievePaths(ctx, "out.o")=_, _, %v; want _, _, error`, err)
	}
	if diff := cmp.Diff(deps, want); diff != "" {
		t.Errorf(`d1.RetrievePaths(ctx, "out.o")=%v, _, _ mismatch (-got +want):\n%s`, deps, diff)
	}
	if mtime.Equal(t1) {
		t.Errorf(`d1.RetrievePaths(ctx, "out.o")=_, %v, _; want _, %v, _`, mtime, t1)
	}

	err = dl1.Close()
	if err != nil {
		t.Errorf("dl1.Close=%v; want nil error", err)
	}
	t.Logf("second deplog")
	dl2, err := NewDepsLog(ctx, fname)
	if err != nil {
		t.Errorf(`NewDepsLog(ctx, %s)=_, %v; want nil error`, fname, err)
	}
	defer func() {
		err := dl2.Close()
		if err != nil {
			t.Errorf("dl2.Close=%v; want nil error", err)
		}
	}()

	deps, mtime, err = dl2.RetrievePaths(ctx, "out.o")
	if err != nil {
		t.Errorf(`dl2.RetrievePaths(ctx, "out.o")=_, _, %v; want _, _, nil error`, err)
	}
	want = []string{"foo.h", "bar.h"}
	if diff := cmp.Diff(deps, want); diff != "" {
		t.Errorf(`dl2.RetrievePaths(ctx, "out.o")=%v, _, _ mismatch (-got +want):\n%s`, deps, diff)
	}
	if !mtime.Equal(t1) {
		t.Errorf(`dl2.RetrivePaths(ctx, "out.o")=_, %v, _; want _, %v, _`, mtime, t1)
	}
	want = []string{"foo.h", "bar2.h"}
	deps, mtime, err = dl2.RetrievePaths(ctx, "out2.o")
	if err != nil {
		t.Errorf(`dl2.RetrievePaths(ctx, "out2.o")=_, _, %v; want _, _, nil error`, err)
	}
	if diff := cmp.Diff(deps, want); diff != "" {
		t.Errorf(`dl2.RetrievePaths(ctx, "out2.o")=%v, _, _ mismatch (-got +want):\n%s`, deps, diff)
	}
	if !mtime.Equal(t2) {
		t.Errorf(`dl2.RetrievePaths(ctx, "out2.o")=_, %v, _; want _, %v, _`, mtime, t2)
	}
}

func TestRecompact(t *testing.T) {
	ctx := t.Context()
	fname := filepath.Join(t.TempDir(), "mydepslog")
	t1 := time.Unix(1, 0)
	t2 := time.Unix(2, 0)
	t3 := time.Unix(3, 0)

	var fileSize1 int64
	t.Logf("Write some deps to the file and grab its size.")
	{
		dl, err := NewDepsLog(ctx, fname)
		if err != nil {
			t.Fatalf("NewDepsLog(ctx, %s)=_, %v; want nil error", fname, err)
		}
		r, err := dl.Record(ctx, "out.o", t1, []string{"foo.h", "bar.h"})
		if err != nil || !r {
			t.Fatalf(`dl.Record(ctx, "out.o", %v, {"foo.h", "bar.h")=%t, %v; want true, nil error`, t1, r, err)
		}
		r, err = dl.Record(ctx, "other_out.o", t2, []string{"foo.h", "baz.h"})
		if err != nil || !r {
			t.Fatalf(`dl.Record(ctx, "other_out.o", %v, {"foo.h", "baz.h")=%t, %v; want true, nil error`, t2, r, err)
		}
		err = dl.Close()
		if err != nil {
			t.Fatalf("dl.Close()=%v; want nil err", err)
		}

		fi, err := os.Stat(fname)
		if err != nil {
			t.Fatalf("Stat(%q)=_, %v; want nil err", fname, err)
		}
		fileSize1 = fi.Size()
		t.Logf("depslog size=%d", fileSize1)
	}

	var fileSize2 int64
	t.Logf("Now reload the file, and add slightly different deps.")
	{
		dl, err := NewDepsLog(ctx, fname)
		if err != nil {
			t.Fatalf("NewDepsLog(ctx, %s)=_, %v; want nil error", fname, err)
		}
		r, err := dl.Record(ctx, "out.o", t3, []string{"foo.h"})
		if err != nil || !r {
			t.Fatalf(`dl.Record(ctx, "out.o", %v, {"foo.h"})=%t, %v; want true, nil error`, t1, r, err)
		}
		err = dl.Close()
		if err != nil {
			t.Fatalf("dl.Close()=%v; want nil err", err)
		}

		fi, err := os.Stat(fname)
		if err != nil {
			t.Fatalf("Stat(%q)=_, %v; want nil err", fname, err)
		}
		fileSize2 = fi.Size()
		t.Logf("depslog size=%d", fileSize2)
	}
	if fileSize2 <= fileSize1 {
		t.Errorf("deps log size %d must be bigger than %d", fileSize2, fileSize1)
	}

	var fileSize3 int64
	t.Logf("Now reload the file, verify the new deps have replaced the old, then recompact.")
	{
		dl, err := NewDepsLog(ctx, fname)
		if err != nil {
			t.Fatalf("NewDepsLog(ctx, %s)=_, %v; want nil error", fname, err)
		}
		deps, ts, err := dl.RetrievePaths(ctx, "out.o")
		want := []string{"foo.h"}
		if !cmp.Equal(deps, want) || !ts.Equal(t3) || err != nil {
			t.Errorf(`dl.RetrievePaths(ctx, "out.o")=%v, %v, %v; want %v, %v, %v`, deps, ts, err, want, t3, nil)
		}

		deps, ts, err = dl.RetrievePaths(ctx, "other_out.o")
		want = []string{"foo.h", "baz.h"}
		if !cmp.Equal(deps, want) || !ts.Equal(t2) || err != nil {
			t.Errorf(`d1.RetrievePaths(ctx, "other_out.o")=%v, %v, %v; want %v, %v, %v`, deps, ts, err, want, t2, nil)
		}

		err = dl.Recompact(ctx)
		if err != nil {
			t.Errorf("dl.Recompact(ctx)=%v; want nil err", err)
		}

		t.Logf("The in-memory deps graph should still be valid after recompaction.")
		deps, ts, err = dl.RetrievePaths(ctx, "out.o")
		want = []string{"foo.h"}
		if !cmp.Equal(deps, want) || !ts.Equal(t3) || err != nil {
			t.Errorf(`dl.RetrievePaths(ctx, "out.o")=%v, %v, %v; want %v, %v, %v`, deps, ts, err, want, t3, nil)
		}
		deps, ts, err = dl.RetrievePaths(ctx, "other_out.o")
		want = []string{"foo.h", "baz.h"}
		if !cmp.Equal(deps, want) || !ts.Equal(t2) || err != nil {
			t.Errorf(`d1.RetrievePaths("other_out.o")=%v, %v, %v; want %v, %v, %v`, deps, ts, err, want, t2, nil)
		}

		err = dl.Close()
		if err != nil {
			t.Fatalf("dl.Close()=%v; want nil err", err)
		}

		t.Logf("The file should have shrunk a bit for the smaller deps.")
		fi, err := os.Stat(fname)
		if err != nil {
			t.Fatalf("Stat(%q)=_, %v; want nil err", fname, err)
		}
		fileSize3 = fi.Size()
		t.Logf("depslog size=%d", fileSize3)
	}
	if fileSize3 >= fileSize2 {
		t.Errorf("deps log size %d must be smaller than %d", fileSize3, fileSize2)
	}
}

func TestDepsLog_broken(t *testing.T) {
	ctx := t.Context()
	fname := filepath.Join(t.TempDir(), "mydepslog")
	t1 := time.Unix(1, 0)
	t2 := time.Unix(2, 0)

	t.Logf("-- create deps log")
	dl1, err := NewDepsLog(ctx, fname)
	if err != nil {
		t.Fatalf("NewDepsLog(ctx, %q)=_, %v; want nil error", fname, err)
	}
	r, err := dl1.Record(ctx, "out.o", t1, []string{"foo.h", "bar.h"})
	if err != nil || !r {
		t.Fatalf(`dl1.Record(ctx, "out.o", %v, []string{"foo.h", "bar.h"})=%t, %v; want true, nil error`, t1, r, err)
	}
	r, err = dl1.Record(ctx, "out2.o", t2, []string{"foo.h", "bar2.h"})
	if err != nil || !r {
		t.Fatalf(`dl1.Record(ctx, "out2.o", %v, []string{"foo.h", "bar2.h"})=%t, %v; want true, nil error`, t2, r, err)
	}
	err = dl1.Close()
	if err != nil {
		t.Fatalf("dl1.Close=%v; want nil error", err)
	}
	t.Logf("-- truncate deps log")
	fi, err := os.Stat(fname)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != 144 {
		t.Errorf("deps log size=%d; want 144", fi.Size())
	}
	err = os.Truncate(fname, 144-5*8-1)
	if err != nil {
		t.Errorf("truncate(%d)=%v; want nil error", 144-5*8-1, err)
	}
	t.Logf("-- load deps log again. expect recompact")
	dl2, err := NewDepsLog(ctx, fname)
	if err != nil {
		t.Errorf("NewDepsLog(ctx, %q)=_, %v; want nil error", fname, err)
	}
	if !dl2.needsRecompact {
		t.Errorf("dl2.needsRecompact=%t; want true", dl2.needsRecompact)
	}
	err = dl2.Recompact(ctx)
	if err != nil {
		t.Errorf("dl2.Recompact=%v; want nil error", err)
	}
	err = dl2.Close()
	if err != nil {
		t.Errorf("dl2.Close=%v; want nil error", err)
	}
	t.Logf("-- load deps log again, no recompact")
	dl3, err := NewDepsLog(ctx, fname)
	if err != nil {
		t.Errorf("NewDepsLog(ctx, %q)=_, %v; want nil error", fname, err)
	}
	if dl3.needsRecompact {
		t.Errorf("dl3.needsRecompact=%t; want false", dl3.needsRecompact)
	}
	err = dl3.Close()
	if err != nil {
		t.Errorf("dl3.Close=%v; want nil error", err)
	}
}

func TestRecompact_DroppedPath(t *testing.T) {
	ctx := t.Context()
	fname := filepath.Join(t.TempDir(), "mydepslog")
	t1 := time.Unix(1, 0)
	t2 := time.Unix(2, 0)
	t3 := time.Unix(3, 0)

	dl, err := NewDepsLog(ctx, fname)
	if err != nil {
		t.Fatalf("NewDepsLog(ctx, %q)=_, %v; want nil error", fname, err)
	}
	if _, err := dl.Record(ctx, "out.o", t1, []string{"foo.h", "bar.h"}); err != nil {
		t.Fatalf("dl.Record out.o: %v", err)
	}
	if _, err := dl.Record(ctx, "other_out.o", t2, []string{"foo.h", "baz.h"}); err != nil {
		t.Fatalf("dl.Record other_out.o: %v", err)
	}
	if _, err := dl.Record(ctx, "out.o", t3, []string{"foo.h"}); err != nil {
		t.Fatalf("dl.Record out.o update: %v", err)
	}
	dl.Reset()

	if err := dl.Recompact(ctx); err != nil {
		t.Fatalf("dl.Recompact(ctx)=%v; want nil error", err)
	}
	defer func() {
		if err := dl.Close(); err != nil {
			t.Errorf("dl.Close()=%v; want nil error", err)
		}
	}()

	// "bar.h" was dropped from "out.o" before Recompact and must report
	// ErrNoDepsLog rather than leaving a stale rPathIdx entry pointing at
	// a shifted path in rPaths.
	if deps, _, err := dl.RetrievePaths(ctx, "bar.h"); !errors.Is(err, ErrNoDepsLog) {
		t.Errorf(`dl.RetrievePaths(ctx, "bar.h")=%v, _, %v; want %v`, deps, err, ErrNoDepsLog)
	}
}

func TestRecord_SnapshotIsolation(t *testing.T) {
	ctx := t.Context()
	fname := filepath.Join(t.TempDir(), "mydepslog")
	t1 := time.Unix(1, 0)
	t2 := time.Unix(2, 0)
	t3 := time.Unix(3, 0)
	t4 := time.Unix(4, 0)

	dl1, err := NewDepsLog(ctx, fname)
	if err != nil {
		t.Fatalf("NewDepsLog(ctx, %q)=_, %v; want nil error", fname, err)
	}

	if _, err := dl1.Record(ctx, "out.o", t1, []string{"foo.h", "bar.h"}); err != nil {
		t.Fatalf("dl1.Record t1: %v", err)
	}
	dl1.Reset()

	// Overwriting an existing target after Reset must not mutate the read
	// snapshot before the next Reset is called.
	if _, err := dl1.Record(ctx, "out.o", t2, []string{"foo.h"}); err != nil {
		t.Fatalf("dl1.Record t2: %v", err)
	}
	deps, mtime, err := dl1.RetrievePaths(ctx, "out.o")
	if err != nil {
		t.Fatalf(`dl1.RetrievePaths(ctx, "out.o") before Reset: %v`, err)
	}
	if diff := cmp.Diff([]string{"foo.h", "bar.h"}, deps); diff != "" {
		t.Errorf("RetrievePaths after Reset+Record mismatch (-want +got):\n%s", diff)
	}
	if !mtime.Equal(t1) {
		t.Errorf("RetrievePaths mtime after Reset+Record=%v; want %v", mtime, t1)
	}

	// Overwriting an existing target after Recompact must not mutate the read
	// snapshot before Reset.
	dl1.Reset()
	if err := dl1.Recompact(ctx); err != nil {
		t.Fatalf("dl1.Recompact: %v", err)
	}
	if _, err := dl1.Record(ctx, "out.o", t3, []string{"bar.h"}); err != nil {
		t.Fatalf("dl1.Record t3: %v", err)
	}
	deps, mtime, err = dl1.RetrievePaths(ctx, "out.o")
	if err != nil {
		t.Fatalf(`dl1.RetrievePaths(ctx, "out.o") after Recompact+Record: %v`, err)
	}
	if diff := cmp.Diff([]string{"foo.h"}, deps); diff != "" {
		t.Errorf("RetrievePaths after Recompact+Record mismatch (-want +got):\n%s", diff)
	}
	if !mtime.Equal(t2) {
		t.Errorf("RetrievePaths mtime after Recompact+Record=%v; want %v", mtime, t2)
	}
	if err := dl1.Close(); err != nil {
		t.Fatalf("dl1.Close: %v", err)
	}

	// Overwriting an existing target after NewDepsLog reopen must not mutate
	// the read snapshot before Reset.
	dl2, err := NewDepsLog(ctx, fname)
	if err != nil {
		t.Fatalf("NewDepsLog reopen: %v", err)
	}
	defer func() {
		if err := dl2.Close(); err != nil {
			t.Errorf("dl2.Close()=%v; want nil error", err)
		}
	}()
	if _, err := dl2.Record(ctx, "out.o", t4, []string{"foo.h", "bar.h"}); err != nil {
		t.Fatalf("dl2.Record t4: %v", err)
	}
	deps, mtime, err = dl2.RetrievePaths(ctx, "out.o")
	if err != nil {
		t.Fatalf(`dl2.RetrievePaths(ctx, "out.o") after NewDepsLog+Record: %v`, err)
	}
	if diff := cmp.Diff([]string{"bar.h"}, deps); diff != "" {
		t.Errorf("RetrievePaths after NewDepsLog+Record mismatch (-want +got):\n%s", diff)
	}
	if !mtime.Equal(t3) {
		t.Errorf("RetrievePaths mtime after NewDepsLog+Record=%v; want %v", mtime, t3)
	}
}

func TestUpdate_GrowsGeometrically(t *testing.T) {
	ctx := t.Context()
	const n = 100000
	rec := &depsRecord{}
	allocs := testing.AllocsPerRun(1, func() {
		d := &DepsLog{}
		for i := range n {
			d.update(ctx, int32(i), rec)
		}
	})
	if allocs > 100 {
		t.Errorf("update of %d new outputs: allocs=%v; want <= 100", n, allocs)
	}

	// A sparse jump that crosses capacity must retain earlier entries and leave nil gaps.
	d := &DepsLog{}
	first := &depsRecord{mtime: 1}
	second := &depsRecord{mtime: 2}
	if existed := d.update(ctx, 2, first); existed {
		t.Errorf("update(2) existed=true; want false")
	}
	jumpID := int32(cap(d.deps) + 50)
	if existed := d.update(ctx, jumpID, second); existed {
		t.Errorf("update(%d) existed=true; want false", jumpID)
	}
	if got, want := len(d.deps), int(jumpID)+1; got != want {
		t.Fatalf("len(d.deps)=%d; want %d", got, want)
	}
	if d.deps[2] != first {
		t.Errorf("d.deps[2]=%v; want %v", d.deps[2], first)
	}
	if d.deps[jumpID] != second {
		t.Errorf("d.deps[%d]=%v; want %v", jumpID, d.deps[jumpID], second)
	}
	for i := range d.deps {
		if i == 2 || i == int(jumpID) {
			continue
		}
		if d.deps[i] != nil {
			t.Errorf("d.deps[%d]=%v; want nil", i, d.deps[i])
			break
		}
	}
	if existed := d.update(ctx, 2, second); !existed {
		t.Errorf("second update(2) existed=false; want true")
	}
}

func TestRecord_DropsInputsAndDeduplicates(t *testing.T) {
	if got := unsafe.Sizeof(depsRecord{}); got > 48 {
		t.Errorf("sizeof(depsRecord) = %d, want <= 48", got)
	}
	ctx := t.Context()
	fname := filepath.Join(t.TempDir(), "mydepslog")
	t1 := time.Unix(10, 0)
	t2 := time.Unix(20, 0)

	dl, err := NewDepsLog(ctx, fname)
	if err != nil {
		t.Fatalf("NewDepsLog: %v", err)
	}
	defer func() {
		if err := dl.Close(); err != nil {
			t.Error(err)
		}
	}()

	updated, err := dl.Record(ctx, "out.o", t1, []string{"a.h", "b.h"})
	if err != nil || !updated {
		t.Fatalf("Record(1) = %t, %v; want true, nil", updated, err)
	}
	outID := dl.pathIdx["out.o"]
	if dr := dl.deps[outID]; !dr.dropped || dr.inputs != nil {
		t.Errorf("record after Record: dropped=%t inputs=%v; want dropped=true, inputs=nil", dr.dropped, dr.inputs)
	}

	// Exact duplicate must not rewrite.
	updated, err = dl.Record(ctx, "out.o", t1, []string{"a.h", "b.h"})
	if err != nil || updated {
		t.Fatalf("Record(dup) = %t, %v; want false, nil", updated, err)
	}

	// Reordered deps with same length and mtime must update.
	updated, err = dl.Record(ctx, "out.o", t1, []string{"b.h", "a.h"})
	if err != nil || !updated {
		t.Fatalf("Record(reordered) = %t, %v; want true, nil", updated, err)
	}

	// Different mtime must update.
	updated, err = dl.Record(ctx, "out.o", t2, []string{"b.h", "a.h"})
	if err != nil || !updated {
		t.Fatalf("Record(mtime) = %t, %v; want true, nil", updated, err)
	}

	// Empty deps list round-trips cleanly.
	updated, err = dl.Record(ctx, "empty.o", t1, nil)
	if err != nil || !updated {
		t.Fatalf("Record(empty) = %t, %v; want true, nil", updated, err)
	}
	updated, err = dl.Record(ctx, "empty.o", t1, nil)
	if err != nil || updated {
		t.Fatalf("Record(empty dup) = %t, %v; want false, nil", updated, err)
	}

	// Reset reloads from disk and exposes full inputs for RetrievePaths and Recompact.
	dl.Reset()
	got, mtime, err := dl.RetrievePaths(ctx, "out.o")
	if err != nil {
		t.Fatalf("RetrievePaths(out.o) after Reset: %v", err)
	}
	if diff := cmp.Diff([]string{"b.h", "a.h"}, got); diff != "" {
		t.Errorf("RetrievePaths(out.o) mismatch (-want +got):\n%s", diff)
	}
	if !mtime.Equal(t2) {
		t.Errorf("mtime = %v; want %v", mtime, t2)
	}
	gotEmpty, _, err := dl.RetrievePaths(ctx, "empty.o")
	if err != nil || len(gotEmpty) != 0 {
		t.Errorf("RetrievePaths(empty.o) = %v, %v; want empty, nil", gotEmpty, err)
	}
	if err := dl.Recompact(ctx); err != nil {
		t.Fatalf("Recompact: %v", err)
	}
	got2, _, err := dl.RetrievePaths(ctx, "out.o")
	if err != nil {
		t.Fatalf("RetrievePaths(out.o) after Recompact: %v", err)
	}
	if diff := cmp.Diff([]string{"b.h", "a.h"}, got2); diff != "" {
		t.Errorf("RetrievePaths(out.o) after Recompact mismatch (-want +got):\n%s", diff)
	}

	// Recording > 1000 overwrites of one target and calling Reset must propagate needsRecompact.
	for i := range 1005 {
		if _, err := dl.Record(ctx, "out.o", time.Unix(int64(100+i), 0), []string{"a.h"}); err != nil {
			t.Fatalf("Record overwrite %d: %v", i, err)
		}
	}
	dl.Reset()
	if !dl.NeedsRecompact() {
		t.Errorf("NeedsRecompact() after >1000 overwrites + Reset = false; want true")
	}
}

func TestDepsLog_RecordThenRecompactWithoutReset(t *testing.T) {
	ctx := t.Context()
	fname := filepath.Join(t.TempDir(), "mydepslog")
	t1 := time.Unix(10, 0)
	t2 := time.Unix(20, 0)
	t3 := time.Unix(30, 0)

	// Seed pre-build snapshot on disk.
	seed, err := NewDepsLog(ctx, fname)
	if err != nil {
		t.Fatalf("NewDepsLog(seed): %v", err)
	}
	if _, err := seed.Record(ctx, "orig.o", t1, []string{"a.h", "b.h"}); err != nil {
		t.Fatalf("seed.Record: %v", err)
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("seed.Close: %v", err)
	}

	dl, err := NewDepsLog(ctx, fname)
	if err != nil {
		t.Fatalf("NewDepsLog: %v", err)
	}
	defer func() {
		if err := dl.Close(); err != nil {
			t.Error(err)
		}
	}()

	// Record a new entry (dropping its inputs), then Recompact directly without Reset.
	if _, err := dl.Record(ctx, "new.o", t2, []string{"c.h"}); err != nil {
		t.Fatalf("Record(new.o): %v", err)
	}
	if err := dl.Recompact(ctx); err != nil {
		t.Fatalf("Recompact: %v", err)
	}
	// Recompact rewrites from the pre-build snapshot d.rDeps using keepInputs=true,
	// so orig.o must retain its full input slice in memory and on disk.
	got, mtime, err := dl.RetrievePaths(ctx, "orig.o")
	if err != nil {
		t.Fatalf("RetrievePaths(orig.o) after Recompact: %v", err)
	}
	if diff := cmp.Diff([]string{"a.h", "b.h"}, got); diff != "" {
		t.Errorf("RetrievePaths(orig.o) after Recompact mismatch (-want +got):\n%s", diff)
	}
	if !mtime.Equal(t1) {
		t.Errorf("orig.o mtime = %v; want %v", mtime, t1)
	}
	if origID, ok := dl.pathIdx["orig.o"]; !ok || dl.deps[origID].dropped {
		t.Errorf("orig.o after Recompact: ok=%t dropped=%v; want ok=true, dropped=false", ok, ok && dl.deps[origID].dropped)
	}

	// Recording after Recompact (which closed d.w and renamed the file) must reopen and persist.
	if updated, err := dl.Record(ctx, "after.o", t3, []string{"d.h", "e.h"}); err != nil || !updated {
		t.Fatalf("Record(after.o) = %t, %v; want true, nil", updated, err)
	}
	dl.Reset()
	gotAfter, mtimeAfter, err := dl.RetrievePaths(ctx, "after.o")
	if err != nil {
		t.Fatalf("RetrievePaths(after.o) after Reset: %v", err)
	}
	if diff := cmp.Diff([]string{"d.h", "e.h"}, gotAfter); diff != "" {
		t.Errorf("RetrievePaths(after.o) mismatch (-want +got):\n%s", diff)
	}
	if !mtimeAfter.Equal(t3) {
		t.Errorf("after.o mtime = %v; want %v", mtimeAfter, t3)
	}
}

func TestDepsLog_ConcurrentRecordAndRetrieve(t *testing.T) {
	ctx := t.Context()
	fname := filepath.Join(t.TempDir(), "mydepslog")
	t1 := time.Unix(10, 0)

	seed, err := NewDepsLog(ctx, fname)
	if err != nil {
		t.Fatalf("NewDepsLog(seed): %v", err)
	}
	for i := range 8 {
		out := fmt.Sprintf("pre_%d.o", i)
		deps := []string{fmt.Sprintf("pre_%d_a.h", i), fmt.Sprintf("pre_%d_b.h", i)}
		if _, err := seed.Record(ctx, out, t1, deps); err != nil {
			t.Fatalf("seed.Record(%s): %v", out, err)
		}
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("seed.Close: %v", err)
	}

	dl, err := NewDepsLog(ctx, fname)
	if err != nil {
		t.Fatalf("NewDepsLog: %v", err)
	}
	defer func() {
		if err := dl.Close(); err != nil {
			t.Error(err)
		}
	}()

	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			for iter := range 16 {
				out := fmt.Sprintf("w%d_%d.o", w, iter)
				deps := []string{"shared.h", fmt.Sprintf("w%d_%d.h", w, iter)}
				if _, err := dl.Record(ctx, out, time.Unix(int64(100+iter), 0), deps); err != nil {
					t.Errorf("Record(%s): %v", out, err)
					return
				}
			}
		})
	}
	for range 4 {
		wg.Go(func() {
			for iter := range 32 {
				idx := iter % 8
				out := fmt.Sprintf("pre_%d.o", idx)
				ids, _, err := dl.RetrieveIDs(ctx, out)
				if err != nil || len(ids) != 2 {
					t.Errorf("RetrieveIDs(%s) = %v, %v; want len 2", out, ids, err)
					return
				}
				for _, id := range ids {
					if _, err := dl.Path(int(id)); err != nil {
						t.Errorf("Path(%d): %v", id, err)
						return
					}
				}
				paths, _, err := dl.RetrievePaths(ctx, out)
				if err != nil || len(paths) != 2 {
					t.Errorf("RetrievePaths(%s) = %v, %v; want len 2", out, paths, err)
					return
				}
			}
		})
	}
	wg.Wait()

	dl.Reset()
	if err := dl.Recompact(ctx); err != nil {
		t.Fatalf("Recompact: %v", err)
	}
	got, _, err := dl.RetrievePaths(ctx, "w0_0.o")
	if err != nil {
		t.Fatalf("RetrievePaths(w0_0.o) after Reset+Recompact: %v", err)
	}
	if diff := cmp.Diff([]string{"shared.h", "w0_0.h"}, got); diff != "" {
		t.Errorf("RetrievePaths(w0_0.o) mismatch (-want +got):\n%s", diff)
	}
}

func TestDepsLog_OversizedRecordDoesNotCorruptState(t *testing.T) {
	ctx := t.Context()
	fname := filepath.Join(t.TempDir(), "mydepslog")
	t1 := time.Unix(10, 0)
	t2 := time.Unix(20, 0)

	dl, err := NewDepsLog(ctx, fname)
	if err != nil {
		t.Fatalf("NewDepsLog: %v", err)
	}
	defer func() {
		if err := dl.Close(); err != nil {
			t.Error(err)
		}
	}()

	if updated, err := dl.Record(ctx, "good.o", t1, []string{"a.h"}); err != nil || !updated {
		t.Fatalf("Record(good.o) = %t, %v; want true, nil", updated, err)
	}
	goodID := dl.pathIdx["good.o"]
	origRec := dl.deps[goodID]

	// Exceed maxRecordSize using one repeated dep path so recordDeps rejects it before writing.
	oversized := make([]string, maxRecordSize/4+1)
	for i := range oversized {
		oversized[i] = "a.h"
	}
	if updated, err := dl.Record(ctx, "good.o", t2, oversized); err == nil || updated {
		t.Fatalf("Record(oversized) = %t, %v; want false, error", updated, err)
	}
	if dl.deps[goodID] != origRec {
		t.Errorf("oversized Record mutated d.deps[good.o]")
	}
	if len(dl.depIDsBuf) != 0 {
		t.Errorf("len(depIDsBuf) after oversized Record = %d; want 0", len(dl.depIDsBuf))
	}

	// Deduplication of good.o and recording a fresh target still work cleanly.
	if updated, err := dl.Record(ctx, "good.o", t1, []string{"a.h"}); err != nil || updated {
		t.Errorf("Record(good.o dup) = %t, %v; want false, nil", updated, err)
	}
	if updated, err := dl.Record(ctx, "ok.o", t2, []string{"b.h"}); err != nil || !updated {
		t.Errorf("Record(ok.o) = %t, %v; want true, nil", updated, err)
	}
	dl.Reset()
	got, mtime, err := dl.RetrievePaths(ctx, "good.o")
	if err != nil || !mtime.Equal(t1) || cmp.Diff([]string{"a.h"}, got) != "" {
		t.Errorf("RetrievePaths(good.o) = %v, %v, %v; want [a.h], %v, nil", got, mtime, err, t1)
	}
}
