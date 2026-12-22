// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package osfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"testing/iotest"
	"time"
)

// TestCallSemaphore checks that each file system call of OSFS takes
// CallSemaphore once.
func TestCallSemaphore(t *testing.T) {
	ctx := t.Context()
	ofs := New(ctx, "fs", Option{})
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	// Two writes: the buffer holds writeBufSize bytes.
	body := bytes.Repeat([]byte{'x'}, writeBufSize+1)

	for _, tc := range []struct {
		name     string
		call     func() error
		want     int
		allowErr bool // symlinks need a privilege on Windows; the call still counts
	}{
		{name: "Chmod", call: func() error { return ofs.Chmod(ctx, file, 0600) }, want: 1},
		{name: "Chtimes", call: func() error { return ofs.Chtimes(ctx, file, time.Time{}, time.Unix(1, 0)) }, want: 1},
		{name: "Lstat", call: func() error { _, err := ofs.Lstat(ctx, file); return err }, want: 1},
		{name: "MkdirAll", call: func() error { return ofs.MkdirAll(ctx, filepath.Join(dir, "a/b/c"), 0755) }, want: 1},
		{name: "Symlink", call: func() error { return ofs.Symlink(ctx, "file", filepath.Join(dir, "link")) }, want: 1, allowErr: true},
		{name: "Readlink", call: func() error { _, err := ofs.Readlink(ctx, filepath.Join(dir, "link")); return err }, want: 1, allowErr: true},
		{name: "WriteFile", call: func() error { return ofs.WriteFile(ctx, filepath.Join(dir, "written"), []byte("data"), 0644) }, want: 1},
		{name: "CreateFile", call: func() error { return ofs.CreateFile(ctx, filepath.Join(dir, "created"), []byte("data"), 0644) }, want: 1},
		{name: "WriteTempFile", call: func() error {
			_, err := ofs.WriteTempFile(ctx, dir, ".siso_tmp", []byte("data"), 0644)
			return err
		}, want: 1},
		{name: "WriteTempFileInvalidSuffix", call: func() error {
			if _, err := ofs.WriteTempFile(ctx, dir, string(os.PathSeparator)+".siso_tmp", []byte("data"), 0644); err == nil {
				t.Fatal("WriteTempFileInvalidSuffix: got nil error")
			}
			return nil
		}, want: 0},
		{name: "Rename", call: func() error { return ofs.Rename(ctx, filepath.Join(dir, "written"), filepath.Join(dir, "renamed")) }, want: 1},
		{name: "Remove", call: func() error { return ofs.Remove(ctx, filepath.Join(dir, "renamed")) }, want: 1},
		{name: "RemoveAll", call: func() error { return ofs.RemoveAll(ctx, filepath.Join(dir, "a")) }, want: 1},
		{name: "WriteDigestDataTemp", call: func() error {
			_, err := ofs.WriteDigestDataTemp(ctx, dir, ".siso_tmp", promptSource{body: body}, int64(len(body)), 0644, 10*time.Second)
			return err
		}, want: 4}, // open, two writes, close
		{name: "WriteDigestDataTempReadError", call: func() error {
			errSrc := funcSource(func(context.Context) (io.ReadCloser, error) {
				return io.NopCloser(iotest.ErrReader(errors.New("read failed"))), nil
			})
			if _, err := ofs.WriteDigestDataTemp(ctx, dir, ".siso_tmp", errSrc, 1, 0644, 10*time.Second); err == nil {
				t.Fatal("WriteDigestDataTempReadError: got nil error")
			}
			return nil
		}, want: 3}, // open, close, remove
	} {
		before := CallSemaphore.NumRequests()
		if err := tc.call(); err != nil {
			if tc.allowErr {
				t.Logf("%s: %v", tc.name, err)
			} else {
				t.Errorf("%s: %v", tc.name, err)
			}
		}
		if got := CallSemaphore.NumRequests() - before; got != tc.want {
			t.Errorf("%s took CallSemaphore %d times; want %d", tc.name, got, tc.want)
		}
	}
	if n := CallSemaphore.NumServs(); n != 0 {
		t.Errorf("CallSemaphore.NumServs=%d after all calls; want 0", n)
	}
}

// TestCallSemaphore_BeforeTempFileOutsideSlot verifies that BeforeTempFile runs
// before acquiring CallSemaphore, so it can safely re-enter OSFS with only one
// slot available.
func TestCallSemaphore_BeforeTempFileOutsideSlot(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	for range CallSemaphore.Capacity() - 1 {
		_, done, err := CallSemaphore.WaitAcquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer done(nil)
	}

	var calls int
	var before int
	ofs := New(ctx, "fs", Option{
		BeforeTempFile: func(cbCtx context.Context, _ string) {
			calls++
			if got := CallSemaphore.NumRequests(); got != before {
				t.Errorf("CallSemaphore.NumRequests() = %d in BeforeTempFile; want %d", got, before)
			}
			wctx, cancel := context.WithTimeout(cbCtx, 5*time.Second)
			defer cancel()
			_, done, err := CallSemaphore.WaitAcquire(wctx)
			if err != nil {
				t.Errorf("CallSemaphore held during BeforeTempFile: %v", err)
				return
			}
			done(nil)
		},
	})

	before = CallSemaphore.NumRequests()
	if _, err := ofs.WriteTempFile(ctx, dir, ".siso_tmp", []byte("data"), 0644); err != nil {
		t.Fatalf("WriteTempFile: %v", err)
	}
	before = CallSemaphore.NumRequests()
	if _, err := ofs.WriteDigestDataTemp(ctx, dir, ".siso_tmp", promptSource{body: []byte("data")}, int64(len("data")), 0644, 10*time.Second); err != nil {
		t.Fatalf("WriteDigestDataTemp: %v", err)
	}
	if calls != 2 {
		t.Errorf("BeforeTempFile calls = %d; want 2", calls)
	}
}
