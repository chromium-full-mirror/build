// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/stats"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/hashfs/osfs"
	"go.chromium.org/build/siso/reapi/firstbyte"
	"go.chromium.org/build/siso/reapi/retry"
)

// remoteSource simulates a ByteStream read that delivers its first 1-byte
// message immediately and the rest spaced by gap. The first hung attempts
// hang after the first message.
type remoteSource struct {
	messages int
	gap      time.Duration
	hung     int32
	opens    atomic.Int32
}

func (s *remoteSource) Open(ctx context.Context) (io.ReadCloser, error) {
	attempt := s.opens.Add(1)
	rpcCtx := firstbyte.Handler.TagRPC(ctx, &stats.RPCTagInfo{FullMethodName: "/google.bytestream.ByteStream/Read"})
	return &remoteReader{src: s, ctx: rpcCtx, hangs: attempt <= s.hung}, nil
}

func (*remoteSource) String() string { return "remote-source" }

type remoteReader struct {
	src      *remoteSource
	ctx      context.Context
	hangs    bool
	received int
	end      sync.Once
}

func (r *remoteReader) Read(buf []byte) (int, error) {
	switch {
	case r.received == r.src.messages:
		return 0, io.EOF
	case r.received > 0 && r.hangs:
		<-r.ctx.Done()
		return 0, r.ctx.Err()
	case r.received > 0:
		select {
		case <-r.ctx.Done():
			return 0, r.ctx.Err()
		case <-time.After(r.src.gap):
		}
	}
	r.received++
	firstbyte.Handler.HandleRPC(r.ctx, &stats.InPayload{Length: 1, WireLength: 1})
	buf[0] = 'x'
	return 1, nil
}

func (r *remoteReader) Close() error {
	r.end.Do(func() { firstbyte.Handler.HandleRPC(r.ctx, &stats.End{}) })
	return nil
}

const testNoProgress = 30 * time.Second

// flushRemote flushes a file of src's size from src and returns the
// file's name, how long flushWrite took and its error.
func flushRemote(t *testing.T, src *remoteSource) (string, time.Duration, error) {
	t.Helper()
	ofs := osfs.New(t.Context(), "test", osfs.Option{})
	fname := filepath.Join(t.TempDir(), "out")
	e := &entry{
		d:    digest.Digest{Hash: "remote", SizeBytes: int64(src.messages)},
		src:  src,
		mode: 0o644,
	}
	start := time.Now()
	err := e.flushWrite(t.Context(), fname, ofs, tmpFileSuffix, start, testNoProgress, "")
	return fname, time.Since(start), err
}

func TestFlushWrite_SlowSteadyDownloadCompletes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := &remoteSource{messages: 40, gap: 20 * time.Second}
		fname, took, err := flushRemote(t, src)
		if err != nil {
			t.Fatalf("flushWrite() = %v after %s, want nil", err, took)
		}
		if took < 13*time.Minute {
			t.Errorf("flushWrite() took %s, want at least 13m: the test must outlast 10 minutes", took)
		}
		if got := src.opens.Load(); got != 1 {
			t.Errorf("attempts = %d, want 1", got)
		}
		got, err := os.ReadFile(fname)
		if err != nil {
			t.Fatal(err)
		}
		if want := strings.Repeat("x", 40); string(got) != want {
			t.Errorf("content = %q, want %q", got, want)
		}
	})
}

func TestFlushWrite_StalledDownloadIsRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := &remoteSource{messages: 3, gap: time.Second, hung: 1}
		_, took, err := flushRemote(t, src)
		if err != nil {
			t.Fatalf("flushWrite() = %v after %s, want nil", err, took)
		}
		if got := src.opens.Load(); got != 2 {
			t.Errorf("attempts = %d, want 2", got)
		}
		// The first attempt progresses in its first interval and is
		// canceled at the end of the second.
		if took < 2*testNoProgress || took > 2*testNoProgress+5*time.Second {
			t.Errorf("flushWrite() took %s, want a little over %s", took, 2*testNoProgress)
		}
	})
}

func TestFlushWrite_RetriesEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := &remoteSource{messages: 3, gap: time.Second, hung: 1000}
		_, took, err := flushRemote(t, src)
		if !errors.Is(err, retry.ErrTooManyRetries) {
			t.Fatalf("flushWrite() = %v after %s, want %v", err, took, retry.ErrTooManyRetries)
		}
		if got := src.opens.Load(); got != 11 {
			t.Errorf("attempts = %d, want 11", got)
		}
	})
}

func TestFlushWrite_LocalFileSource(t *testing.T) {
	ctx := t.Context()
	ofs := osfs.New(ctx, "test", osfs.Option{})
	dir := t.TempDir()
	want := bytes.Repeat([]byte("local"), 100<<10)
	srcname := filepath.Join(dir, "src")
	if err := os.WriteFile(srcname, want, 0o644); err != nil {
		t.Fatal(err)
	}
	fname := filepath.Join(dir, "out")
	e := &entry{
		d:    digest.Digest{Hash: "local", SizeBytes: int64(len(want))},
		src:  ofs.FileSource(srcname, int64(len(want))),
		mode: 0o644,
	}
	if err := e.flushWrite(ctx, fname, ofs, tmpFileSuffix, time.Now(), testNoProgress, ""); err != nil {
		t.Fatalf("flushWrite() = %v, want nil", err)
	}
	got, err := os.ReadFile(fname)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("content differs: %d bytes, want %d", len(got), len(want))
	}
}
