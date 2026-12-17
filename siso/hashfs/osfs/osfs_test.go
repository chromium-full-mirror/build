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
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/reapi/firstbyte"
)

// stallingSource is a blob.Source whose Reader.Read blocks until the
// per-call ctx is cancelled. Models a wedged ByteStream Read where the
// server has accepted the stream but no DATA frames are arriving.
type stallingSource struct{}

func (stallingSource) Open(ctx context.Context) (io.ReadCloser, error) {
	return &stallingReader{ctx: ctx}, nil
}

func (stallingSource) String() string { return "stalling-source" }

type stallingReader struct {
	ctx context.Context
}

func (r *stallingReader) Read(_ []byte) (int, error) {
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}

func (r *stallingReader) Close() error { return nil }

// promptSource returns the given content immediately on the first
// Read. Used to verify the pre-first-byte watchdog stands down once
// data starts flowing.
type promptSource struct{ body []byte }

func (p promptSource) Open(_ context.Context) (io.ReadCloser, error) {
	return &promptReader{body: p.body}, nil
}
func (promptSource) String() string { return "prompt-source" }

type promptReader struct {
	body []byte
	pos  int
}

func (r *promptReader) Read(buf []byte) (int, error) {
	if r.pos >= len(r.body) {
		return 0, io.EOF
	}
	n := copy(buf, r.body[r.pos:])
	r.pos += n
	return n, nil
}
func (r *promptReader) Close() error { return nil }

func TestWriteDigestData_FirstByteTimeout_Fires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ofs := New(t.Context(), "test", Option{})
		target := filepath.Join(t.TempDir(), "out.bin")
		ctx := ofs.WithFirstByteTimeout(t.Context(), 100*time.Millisecond)

		// timeout=10s so the no-ops watchdog can't be the one to fire.
		err := ofs.WriteDigestData(ctx, target, stallingSource{}, 0o600, 10*time.Second)
		if err == nil {
			t.Fatalf("WriteDigestData: nil err on stalled source")
		}
		if !strings.Contains(err.Error(), "no first byte in 100ms") {
			t.Errorf("err did not name the pre-first-byte watchdog: %v", err)
		}
		st, ok := status.FromError(unwrap(err))
		if !ok {
			t.Fatalf("error is not a status: %v", err)
		}
		if st.Code() != codes.Aborted {
			t.Errorf("status code = %v, want Aborted (retryable)", st.Code())
		}
	})
}

func TestWriteDigestData_FirstByteTimeout_DoesNotFireWhenDataFlows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ofs := New(t.Context(), "test", Option{})
		target := filepath.Join(t.TempDir(), "out.bin")
		ctx := ofs.WithFirstByteTimeout(t.Context(), 50*time.Millisecond)
		body := []byte("hello world")
		err := ofs.WriteDigestData(ctx, target, promptSource{body: body}, 0o600, 10*time.Second)
		if err != nil {
			t.Fatalf("WriteDigestData: %v", err)
		}
	})
}

// signalingSource fires firstbyte.Handler's InPayload inside Open
// (mimicking a decoder that observed the first DATA frame), then
// serves the body lazily.
type signalingSource struct{ body []byte }

func (s signalingSource) Open(ctx context.Context) (io.ReadCloser, error) {
	h := firstbyte.Handler
	rpcCtx := h.TagRPC(ctx, &stats.RPCTagInfo{FullMethodName: "/google.bytestream.ByteStream/Read"})
	h.HandleRPC(rpcCtx, &stats.InPayload{}) // closes firstbyte.Signal
	return io.NopCloser(bytes.NewReader(s.body)), nil
}

func (signalingSource) String() string { return "signaling-source" }

// Watchdog stands down on gRPC InPayload, not user-space Read; a
// source firing InPayload inside Open keeps it quiet.
func TestWriteDigestData_FirstByteSignal_StandsDownWatchdog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ofs := New(t.Context(), "test", Option{})
		target := filepath.Join(t.TempDir(), "out.bin")
		// 25ms watchdog; signal fires inside Open, so watchdog must not fire.
		ctx := ofs.WithFirstByteTimeout(t.Context(), 25*time.Millisecond)
		body := []byte("hello world")
		err := ofs.WriteDigestData(ctx, target, signalingSource{body: body}, 0o600, 10*time.Second)
		if err != nil {
			t.Fatalf("WriteDigestData: %v", err)
		}
	})
}

// No WithFirstByteTimeout on ctx -> no pre-first-byte watchdog; the
// no-ops watchdog at the caller-supplied timeout is the only one armed.
func TestWriteDigestData_FirstByteTimeout_Disabled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ofs := New(t.Context(), "test", Option{})
		target := filepath.Join(t.TempDir(), "out.bin")
		err := ofs.WriteDigestData(t.Context(), target, stallingSource{}, 0o600, 100*time.Millisecond)
		if err == nil {
			t.Fatalf("WriteDigestData: nil err with both watchdogs nominally active")
		}
		if strings.Contains(err.Error(), "no first byte") {
			t.Errorf("watchdog not opted in but pre-first-byte fired: %v", err)
		}
		if !strings.Contains(err.Error(), "no ops in 100ms") {
			t.Errorf("expected existing no-ops watchdog to fire, got: %v", err)
		}
	})
}

// slowCtxIgnoringSource models a local FileSource that ignores ctx
// (file.Read does not honor ctx) and serves its body slowly enough for
// the pre-first-byte watchdog to fire mid-copy. Used to verify a
// successful copy is not turned into Aborted just because a watchdog
// cancelled ctx in the background.
type slowCtxIgnoringSource struct {
	body  []byte
	delay time.Duration
}

func (s slowCtxIgnoringSource) Open(_ context.Context) (io.ReadCloser, error) {
	return &slowReader{body: s.body, delay: s.delay}, nil
}
func (slowCtxIgnoringSource) String() string { return "slow-ctx-ignoring-source" }

type slowReader struct {
	body  []byte
	pos   int
	delay time.Duration
}

func (r *slowReader) Read(buf []byte) (int, error) {
	if r.pos >= len(r.body) {
		return 0, io.EOF
	}
	time.Sleep(r.delay)
	n := copy(buf, r.body[r.pos:])
	r.pos += n
	return n, nil
}
func (r *slowReader) Close() error { return nil }

// 30ms watchdog, 50ms-per-read source -> watchdog fires before the
// first Read returns. Reader ignores ctx; io.Copy completes normally.
// WriteDigestData must report success.
func TestWriteDigestData_FalseAbort_LocalSourceCompletesAfterWatchdog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ofs := New(t.Context(), "test", Option{})
		target := filepath.Join(t.TempDir(), "out.bin")
		ctx := ofs.WithFirstByteTimeout(t.Context(), 30*time.Millisecond)
		body := []byte("hello world")
		src := slowCtxIgnoringSource{body: body, delay: 50 * time.Millisecond}
		err := ofs.WriteDigestData(ctx, target, src, 0o600, 10*time.Second)
		if err != nil {
			t.Fatalf("WriteDigestData: %v (watchdog cancel must not override successful copy)", err)
		}
	})
}

// cancelOnReadSource cancels the caller's ctx on first Read, then serves
// its body ignoring ctx. Models a caller giving up mid-copy while a local
// source (whose Read does not honor ctx) runs to completion.
type cancelOnReadSource struct {
	body   []byte
	cancel context.CancelCauseFunc
	cause  error
}

func (s cancelOnReadSource) Open(_ context.Context) (io.ReadCloser, error) {
	return &cancelOnReadReader{body: s.body, cancel: s.cancel, cause: s.cause}, nil
}
func (cancelOnReadSource) String() string { return "cancel-on-read-source" }

type cancelOnReadReader struct {
	body     []byte
	pos      int
	cancel   context.CancelCauseFunc
	cause    error
	canceled bool
}

func (r *cancelOnReadReader) Read(buf []byte) (int, error) {
	if !r.canceled {
		r.cancel(r.cause) // caller gives up mid-copy
		r.canceled = true
	}
	if r.pos >= len(r.body) {
		return 0, io.EOF
	}
	n := copy(buf, r.body[r.pos:])
	r.pos += n
	return n, nil
}
func (r *cancelOnReadReader) Close() error { return nil }

// A caller cancellation during a copy that still completes must surface
// as the caller's cause, not be dropped as success (else flushWrite
// renames/Chtimes after the caller gave up). No watchdog is armed here.
func TestWriteDigestData_CallerCancel_SurfacesAfterSuccessfulCopy(t *testing.T) {
	ofs := New(t.Context(), "test", Option{})
	target := filepath.Join(t.TempDir(), "out.bin")

	wantErr := errors.New("flush canceled by caller")
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	src := cancelOnReadSource{body: []byte("hello world"), cancel: cancel, cause: wantErr}

	// timeout=10s so the no-ops watchdog can't fire first.
	err := ofs.WriteDigestData(ctx, target, src, 0o600, 10*time.Second)
	if err == nil {
		t.Fatalf("WriteDigestData: nil err; caller cancellation dropped after a successful copy")
	}
	if !errors.Is(err, wantErr) {
		t.Errorf("err = %v, want caller cause %v", err, wantErr)
	}
}

// pausingSource models a ByteStream download whose Open receives its
// probe (firing firstbyte.Signal), pauses the no_ops watchdog during a
// local wait, and then returns a reader (which may itself stall).
type pausingSource struct {
	pauseDur  time.Duration
	afterOpen func(ctx context.Context) (io.ReadCloser, error)
}

func (s pausingSource) Open(ctx context.Context) (io.ReadCloser, error) {
	h := firstbyte.Handler
	rpcCtx := h.TagRPC(ctx, &stats.RPCTagInfo{FullMethodName: "/google.bytestream.ByteStream/Read"})
	h.HandleRPC(rpcCtx, &stats.InPayload{})

	resume := firstbyte.PauseWatchdog(ctx)
	defer resume()
	t := time.NewTimer(s.pauseDur)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
	resume()
	return s.afterOpen(ctx)
}

func (pausingSource) String() string { return "pausing-source" }

// Waiting past the no_ops timeout while paused (for example waiting for
// a stream decoder) must not abort the download.
func TestWriteDigestData_NoOpsPausedDuringLocalWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ofs := New(t.Context(), "test", Option{})
		target := filepath.Join(t.TempDir(), "out.bin")
		body := []byte("decoded after long decoder wait")
		src := pausingSource{
			pauseDur: 5 * 30 * time.Second,
			afterOpen: func(_ context.Context) (io.ReadCloser, error) {
				return &promptReader{body: body}, nil
			},
		}
		ctx := ofs.WithFirstByteTimeout(t.Context(), 5*time.Second)
		if err := ofs.WriteDigestData(ctx, target, src, 0o600, 30*time.Second); err != nil {
			t.Fatalf("WriteDigestData: %v; want nil when paused during local wait", err)
		}
		got, err := os.ReadFile(target)
		if err != nil || !bytes.Equal(got, body) {
			t.Errorf("wrote %q, %v; want %q", got, err, body)
		}
	})
}

// After a local pause finishes, a genuinely stalled stream must still
// trip the no_ops watchdog after a full timeout interval.
func TestWriteDigestData_NoOpsFiresAfterResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ofs := New(t.Context(), "test", Option{})
		target := filepath.Join(t.TempDir(), "out.bin")
		src := pausingSource{
			pauseDur: 2 * 30 * time.Second,
			afterOpen: func(ctx context.Context) (io.ReadCloser, error) {
				return &stallingReader{ctx: ctx}, nil
			},
		}
		start := time.Now()
		err := ofs.WriteDigestData(t.Context(), target, src, 0o600, 30*time.Second)
		elapsed := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "no ops in 30s") {
			t.Fatalf("WriteDigestData err = %v; want no ops in 30s", err)
		}
		if st, ok := status.FromError(unwrap(err)); !ok || st.Code() != codes.Aborted {
			t.Errorf("status = %v; want Aborted", st)
		}
		if elapsed < 90*time.Second {
			t.Errorf("aborted after %s; want >= 90s (60s pause + 30s timeout)", elapsed)
		}
	})
}

// A pause that finishes shortly before the original timeout tick must
// grant a fresh timeout after resume rather than aborting immediately.
func TestWriteDigestData_NoOpsFreshTimeoutAfterShortPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ofs := New(t.Context(), "test", Option{})
		target := filepath.Join(t.TempDir(), "out.bin")
		body := []byte("arrived 10s after resume")
		src := pausingSource{
			pauseDur: 25 * time.Second,
			afterOpen: func(ctx context.Context) (io.ReadCloser, error) {
				// Take 10 s after resume (crossing t=30s from start, well within 30s post-resume).
				t := time.NewTimer(10 * time.Second)
				defer t.Stop()
				select {
				case <-t.C:
					return &promptReader{body: body}, nil
				case <-ctx.Done():
					return nil, context.Cause(ctx)
				}
			},
		}
		if err := ofs.WriteDigestData(t.Context(), target, src, 0o600, 30*time.Second); err != nil {
			t.Fatalf("WriteDigestData: %v; want nil when post-resume wait is within timeout", err)
		}
	})
}

// A short pause followed immediately by a stall must abort roughly one
// timeout after resume (not two full timeouts).
func TestWriteDigestData_NoOpsStallAfterShortPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ofs := New(t.Context(), "test", Option{})
		target := filepath.Join(t.TempDir(), "out.bin")
		src := pausingSource{
			pauseDur: 2 * time.Second,
			afterOpen: func(ctx context.Context) (io.ReadCloser, error) {
				return &stallingReader{ctx: ctx}, nil
			},
		}
		start := time.Now()
		err := ofs.WriteDigestData(t.Context(), target, src, 0o600, 30*time.Second)
		elapsed := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "no ops in 30s") {
			t.Fatalf("WriteDigestData err = %v; want no ops in 30s", err)
		}
		if elapsed < 32*time.Second || elapsed > 33*time.Second {
			t.Errorf("aborted after %s; want ~32s (2s pause + 30s timeout)", elapsed)
		}
	})
}

// Caller cancellation must still end a download immediately while the
// no_ops watchdog is paused.
func TestWriteDigestData_CallerCancelWhilePaused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ofs := New(t.Context(), "test", Option{})
		target := filepath.Join(t.TempDir(), "out.bin")
		wantErr := errors.New("build canceled")
		ctx, cancel := context.WithCancelCause(t.Context())
		src := pausingSource{
			pauseDur: 10 * time.Minute,
			afterOpen: func(_ context.Context) (io.ReadCloser, error) {
				return &promptReader{body: []byte("unreachable")}, nil
			},
		}
		errc := make(chan error, 1)
		go func() {
			errc <- ofs.WriteDigestData(ctx, target, src, 0o600, 30*time.Second)
		}()
		time.Sleep(45 * time.Second)
		cancel(wantErr)
		if err := <-errc; !errors.Is(err, wantErr) {
			t.Errorf("WriteDigestData err = %v; want %v", err, wantErr)
		}
	})
}

// FileSource.Size() must report the size of the file that Open reads. Open uses
// os.Open (follows symlinks), so for a symlink to a file the unknown-size branch
// must Stat (target size), not Lstat (the link's own length).
func TestFileSourceSizeFollowsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.txt")
	content := []byte("hello git world")
	if err := os.WriteFile(target, content, 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	ofs := New(t.Context(), "test", Option{})
	got, err := ofs.FileSource(link, -1).Size()
	if err != nil {
		t.Fatalf("Size() = %v", err)
	}
	if want := int64(len(content)); got != want {
		t.Errorf("Size() = %d, want target size %d (not symlink length)", got, want)
	}
}

// GITSHA1 (git-framing) writes the size header from Size() and enforces it
// against the bytes Open reads. A symlink-to-file FileSource with unknown size
// must therefore report the target's size, else the read-size check fails.
func TestFileSourceGitSHA1OverSymlink(t *testing.T) {
	fn, err := digest.ParseFunction("gitsha1")
	if err != nil {
		t.Fatalf("ParseFunction(gitsha1): %v", err)
	}

	dir := t.TempDir()
	target := filepath.Join(dir, "target.txt")
	content := []byte("hello git world")
	if err := os.WriteFile(target, content, 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	ofs := New(t.Context(), "test", Option{})
	data, err := blob.FromLocalFile(t.Context(), fn, ofs.FileSource(link, -1))
	if err != nil {
		t.Fatalf("FromLocalFile(gitsha1, symlink): %v", err)
	}
	if got, want := data.Digest().SizeBytes, int64(len(content)); got != want {
		t.Errorf("digest size = %d, want %d", got, want)
	}
}

func unwrap(err error) error {
	for {
		u := errors.Unwrap(err)
		if u == nil {
			return err
		}
		err = u
	}
}

// swapWriteSem replaces package-level writeSem for the duration of t.
// Callers must not use t.Parallel().
func swapWriteSem(t *testing.T, limit int) chan struct{} {
	t.Helper()
	orig := writeSem
	sem := make(chan struct{}, limit)
	writeSem = sem
	t.Cleanup(func() { writeSem = orig })
	return sem
}

type funcSource func(context.Context) (io.ReadCloser, error)

func (f funcSource) Open(ctx context.Context) (io.ReadCloser, error) { return f(ctx) }
func (funcSource) String() string                                    { return "func-source" }

type writeFunc func([]byte) (int, error)

func (f writeFunc) Write(p []byte) (int, error) { return f(p) }

func TestWriteSem_Default(t *testing.T) {
	if runtime.GOOS == "windows" {
		if writeSem == nil || cap(writeSem) < 4 || cap(writeSem) > 16 {
			t.Fatalf("writeSem cap = %d (nil=%v); want in [4, 16] on Windows", cap(writeSem), writeSem == nil)
		}
		return
	}
	if writeSem != nil {
		t.Fatalf("writeSem != nil on %s; want nil", runtime.GOOS)
	}
}

func TestMeasuringWriter_BoundsConcurrency(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		swapWriteSem(t, 2)

		var active atomic.Int32
		release := make(chan struct{})
		dst := writeFunc(func(p []byte) (int, error) {
			active.Add(1)
			<-release
			active.Add(-1)
			return len(p), nil
		})

		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				w := &measuringWriter{ctx: t.Context(), w: dst}
				if _, err := w.Write([]byte("x")); err != nil {
					t.Errorf("Write: %v", err)
				}
			})
		}
		synctest.Wait()
		if got := active.Load(); got != 2 {
			t.Errorf("concurrent writes = %d; want 2", got)
		}
		close(release)
		wg.Wait()
	})
}

func TestWriteDigestData_WatchdogPausedWhileWriteBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sem := swapWriteSem(t, 1)
		sem <- struct{}{}

		ofs := New(t.Context(), "test", Option{})
		target := filepath.Join(t.TempDir(), "out.bin")
		body := bytes.Repeat([]byte("a"), 256*1024)
		var openCtx atomic.Pointer[context.Context]
		src := funcSource(func(ctx context.Context) (io.ReadCloser, error) {
			openCtx.Store(&ctx)
			return io.NopCloser(bytes.NewReader(body)), nil
		})

		errCh := make(chan error, 1)
		go func() {
			errCh <- ofs.WriteDigestData(t.Context(), target, src, 0o600, 100*time.Millisecond)
		}()

		synctest.Wait()
		time.Sleep(350 * time.Millisecond)
		ctxPtr := openCtx.Load()
		if ctxPtr == nil {
			t.Fatalf("src.Open was not called")
		}
		if err := (*ctxPtr).Err(); err != nil {
			t.Fatalf("watchdog canceled reader ctx while blocked on writeSem: %v", err)
		}
		<-sem

		if err := <-errCh; err != nil {
			t.Fatalf("WriteDigestData: %v", err)
		}
		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("ReadFile(%q): %v", target, err)
		}
		if !bytes.Equal(got, body) {
			t.Errorf("written length = %d; want %d with matching content", len(got), len(body))
		}
	})
}

func TestWriteDigestData_WatchdogFiresAfterWriteWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sem := swapWriteSem(t, 1)
		sem <- struct{}{}

		ofs := New(t.Context(), "test", Option{})
		target := filepath.Join(t.TempDir(), "out.bin")
		src := funcSource(func(ctx context.Context) (io.ReadCloser, error) {
			return io.NopCloser(io.MultiReader(
				bytes.NewReader(make([]byte, writeBufSize)),
				&stallingReader{ctx: ctx},
			)), nil
		})

		errCh := make(chan error, 1)
		go func() {
			errCh <- ofs.WriteDigestData(t.Context(), target, src, 0o600, 100*time.Millisecond)
		}()

		synctest.Wait()
		time.Sleep(250 * time.Millisecond)
		released := time.Now()
		<-sem

		if err := <-errCh; status.Code(unwrap(err)) != codes.Aborted {
			t.Errorf("status code = %v (err=%v); want Aborted", status.Code(unwrap(err)), err)
		}
		if elapsed := time.Since(released); elapsed < 100*time.Millisecond {
			t.Errorf("watchdog fired %s after writeSem release; want >= 100ms", elapsed)
		}
	})
}

func TestWriteDigestData_ReadErrorDoesNotBlockOnWriteSem(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sem := swapWriteSem(t, 1)
		sem <- struct{}{}

		ofs := New(t.Context(), "test", Option{})
		target := filepath.Join(t.TempDir(), "out.bin")
		wantErr := errors.New("stream reset")
		src := funcSource(func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(io.MultiReader(
				bytes.NewReader(make([]byte, 4*1024)),
				iotest.ErrReader(wantErr),
			)), nil
		})

		if err := ofs.WriteDigestData(t.Context(), target, src, 0o600, 10*time.Second); !errors.Is(err, wantErr) {
			t.Errorf("WriteDigestData err = %v; want %v", err, wantErr)
		}
	})
}

func TestWriteDigestData_FalseAbortWithWriteSem(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		swapWriteSem(t, 1)

		ofs := New(t.Context(), "test", Option{})
		target := filepath.Join(t.TempDir(), "out.bin")
		ctx := ofs.WithFirstByteTimeout(t.Context(), 30*time.Millisecond)
		src := slowCtxIgnoringSource{body: []byte("hello world"), delay: 50 * time.Millisecond}
		if err := ofs.WriteDigestData(ctx, target, src, 0o600, 10*time.Second); err != nil {
			t.Fatalf("WriteDigestData: %v (watchdog cancel must not abort writeSem)", err)
		}
	})
}

func TestWriteDigestData_CancelWhileWriteBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sem := swapWriteSem(t, 1)
		sem <- struct{}{}

		ofs := New(t.Context(), "test", Option{})
		target := filepath.Join(t.TempDir(), "out.bin")
		ctx, cancel := context.WithCancelCause(t.Context())
		wantCause := errors.New("caller canceled")
		src := promptSource{body: bytes.Repeat([]byte("z"), 128*1024)}

		errCh := make(chan error, 1)
		go func() {
			errCh <- ofs.WriteDigestData(ctx, target, src, 0o600, 10*time.Second)
		}()

		synctest.Wait()
		cancel(wantCause)
		if err := <-errCh; !errors.Is(err, wantCause) {
			t.Errorf("WriteDigestData err = %v; want %v", err, wantCause)
		}
	})
}
