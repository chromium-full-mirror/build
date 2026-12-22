// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.chromium.org/build/siso/hashfs/osfs"
	"go.chromium.org/build/siso/path"
)

// TestFlush_OneFileCallSlot flushes many outputs while all but one slot of
// osfs.CallSemaphore are taken, verifying that a flush never acquires a
// second slot while holding one (which would deadlock).
func TestFlush_OneFileCallSlot(t *testing.T) {
	mtime := time.Unix(1000000000, 0)
	cmdhash := []byte("cmd")
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hfs, err := New(ctx, Option{
		TempDirsFile: filepath.Join(t.TempDir(), ".siso_tmp_dirs"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := hfs.Close(ctx); err != nil {
			t.Errorf("hfs.Close=%v", err)
		}
	})
	if err := os.WriteFile(filepath.Join(root, "src"), []byte("source"), 0644); err != nil {
		t.Fatal(err)
	}

	var outs []path.Path
	for i := range 100 {
		dir := fmt.Sprintf("out/%d/a/b", i)
		file := path.Path(dir + "/file")
		if err := hfs.WriteFile(ctx, root, file, []byte("data"), false, mtime, cmdhash, nil); err != nil {
			t.Fatalf("WriteFile(%q)=%v", file, err)
		}
		empty := path.Path(dir + "/empty")
		if err := hfs.WriteFile(ctx, root, empty, nil, false, mtime, cmdhash, nil); err != nil {
			t.Fatalf("WriteFile(%q)=%v", empty, err)
		}
		// A copy goes through OSFS.WriteDigestDataTemp (or Clonefile).
		copied := path.Path(dir + "/copy")
		if err := hfs.Copy(ctx, root, "src", copied, mtime, cmdhash, nil); err != nil {
			t.Fatalf("Copy(%q)=%v", copied, err)
		}
		link := path.Path(dir + "/link")
		if err := hfs.Symlink(ctx, root, "file", link, mtime, cmdhash, nil); err != nil {
			t.Fatalf("Symlink(%q)=%v", link, err)
		}
		sub := path.Path(dir + "/sub")
		if err := hfs.Mkdir(ctx, root, sub, cmdhash, nil); err != nil {
			t.Fatalf("Mkdir(%q)=%v", sub, err)
		}
		// A stale directory sits where a file belongs, so that the flush
		// also removes a tree.
		if i%10 == 0 {
			if err := os.MkdirAll(filepath.Join(root, dir, "file", "stale"), 0755); err != nil {
				t.Fatal(err)
			}
		}
		outs = append(outs, file, empty, copied, link, sub)
	}
	for range osfs.CallSemaphore.Capacity() - 1 {
		_, done, err := osfs.CallSemaphore.WaitAcquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer done(nil)
	}
	before := osfs.CallSemaphore.NumRequests()
	flushed := make(chan error, 1)
	go func() { flushed <- hfs.Flush(ctx, root, outs) }()
	select {
	case err := <-flushed:
		if err != nil {
			t.Fatalf("Flush=%v", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("Flush with one free slot of osfs.CallSemaphore didn't finish in 1m; does a file system call wait for a slot while it holds one?")
	}
	for _, out := range outs {
		if _, err := os.Lstat(filepath.Join(root, string(out))); err != nil {
			t.Errorf("flushed %q: %v", out, err)
		}
	}
	if got := osfs.CallSemaphore.NumRequests() - before; got < len(outs) {
		t.Errorf("osfs.CallSemaphore.NumRequests() increased by %d after flushing %d outputs; want at least %d", got, len(outs), len(outs))
	}
}
