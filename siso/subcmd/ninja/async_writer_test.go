// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninja

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.chromium.org/build/siso/build"
)

// stuckWriter is a file whose writes wait until unstick is closed.
type stuckWriter struct {
	unstick chan struct{}
	buf     bytes.Buffer
	writes  int
	err     error
}

func (w *stuckWriter) Write(p []byte) (int, error) {
	<-w.unstick
	w.writes++
	if w.err != nil {
		return 0, w.err
	}
	return w.buf.Write(p)
}

func TestAsyncWriter_KeepsLineOrderOfEachWriter(t *testing.T) {
	const writers, lines = 16, 1000
	var file bytes.Buffer
	w := newAsyncWriter(&file, 64)
	var wg sync.WaitGroup
	for g := range writers {
		wg.Go(func() {
			for i := range lines {
				fmt.Fprintf(w, "step %d line %d\n", g, i)
			}
		})
	}
	wg.Wait()
	if err := w.Close(); err != nil {
		t.Fatalf("Close()=%v; want nil", err)
	}

	var next [writers]int
	for line := range strings.Lines(file.String()) {
		var g, i int
		if _, err := fmt.Sscanf(line, "step %d line %d\n", &g, &i); err != nil {
			t.Fatalf("line %q: %v", line, err)
		}
		if i != next[g] {
			t.Fatalf("step %d: got line %d; want line %d", g, i, next[g])
		}
		next[g]++
	}
	for g, n := range next {
		if n != lines {
			t.Errorf("step %d: got %d lines; want %d", g, n, lines)
		}
	}
}

func TestAsyncWriter_DoesNotWaitForFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		file := &stuckWriter{unstick: make(chan struct{})}
		w := newAsyncWriter(file, 1<<20)
		var lines []string
		for i := range 100 {
			lines = append(lines, fmt.Sprintf("line %d\n", i))
		}
		io.WriteString(w, lines[0])
		synctest.Wait()
		for _, line := range lines[1:] {
			io.WriteString(w, line)
		}
		close(file.unstick)
		if err := w.Close(); err != nil {
			t.Fatalf("Close()=%v; want nil", err)
		}
		if got, want := file.buf.String(), strings.Join(lines, ""); got != want {
			t.Errorf("file=%q; want %q", got, want)
		}
		if file.writes != 2 {
			t.Errorf("file got %d writes; want 2", file.writes)
		}
	})
}

func TestAsyncWriter_WaitsWhenFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		file := &stuckWriter{unstick: make(chan struct{})}
		w := newAsyncWriter(file, 10)
		io.WriteString(w, "longer than max\n")
		synctest.Wait()
		io.WriteString(w, "fits\n")
		wrote := make(chan struct{})
		go func() {
			io.WriteString(w, "too much\n")
			close(wrote)
		}()
		synctest.Wait()
		select {
		case <-wrote:
			t.Error("Write returned while the file was stuck and pending was full")
		default:
		}
		close(file.unstick)
		<-wrote
		if err := w.Close(); err != nil {
			t.Fatalf("Close()=%v; want nil", err)
		}
		want := "longer than max\n" + "fits\n" + "too much\n"
		if got := file.buf.String(); got != want {
			t.Errorf("file=%q; want %q", got, want)
		}
	})
}

func TestAsyncWriter_CloseUnblocksWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		file := &stuckWriter{unstick: make(chan struct{})}
		w := newAsyncWriter(file, 10)
		io.WriteString(w, "longer than max\n")
		synctest.Wait()
		io.WriteString(w, "fits\n")
		writeErr := make(chan error, 1)
		go func() {
			_, err := io.WriteString(w, "too much\n")
			writeErr <- err
		}()
		synctest.Wait()
		closeErr := make(chan error, 1)
		go func() {
			closeErr <- w.Close()
		}()
		if err := <-writeErr; !errors.Is(err, os.ErrClosed) {
			t.Errorf("blocked Write=%v; want %v", err, os.ErrClosed)
		}
		close(file.unstick)
		if err := <-closeErr; err != nil {
			t.Fatalf("Close()=%v; want nil", err)
		}
		if got, want := file.buf.String(), "longer than max\nfits\n"; got != want {
			t.Errorf("file=%q; want %q", got, want)
		}
	})
}

type failingWriter struct{ err error }

func (w failingWriter) Write(p []byte) (int, error) { return 0, w.err }

func TestAsyncWriter_Close(t *testing.T) {
	file := failingWriter{err: errors.New("disk full")}
	w := newAsyncWriter(file, 1<<20)
	io.WriteString(w, "line\n")
	if err := w.Close(); !errors.Is(err, file.err) {
		t.Errorf("Close()=%v; want %v", err, file.err)
	}
	if err := w.Close(); !errors.Is(err, file.err) {
		t.Errorf("second Close()=%v; want %v", err, file.err)
	}
	if _, err := io.WriteString(w, "late\n"); !errors.Is(err, os.ErrClosed) {
		t.Errorf("Write after Close=%v; want %v", err, os.ErrClosed)
	}
}

func TestAsyncWriter_CloseWithoutWrite(t *testing.T) {
	var file bytes.Buffer
	w := newAsyncWriter(&file, 1<<20)
	if err := w.Close(); err != nil {
		t.Fatalf("Close()=%v; want nil", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("second Close()=%v; want nil", err)
	}
	if _, err := io.WriteString(w, "late\n"); !errors.Is(err, os.ErrClosed) {
		t.Errorf("Write after Close=%v; want %v", err, os.ErrClosed)
	}
}

type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) { return len(p) - 1, nil }

func TestAsyncWriter_ShortWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newAsyncWriter(shortWriter{}, 1<<20)
		if _, err := io.WriteString(w, "line\n"); err != nil {
			t.Fatalf("first Write=%v; want nil", err)
		}
		synctest.Wait()
		if _, err := io.WriteString(w, "more\n"); !errors.Is(err, io.ErrShortWrite) {
			t.Errorf("Write after short write=%v; want %v", err, io.ErrShortWrite)
		}
		if err := w.Close(); !errors.Is(err, io.ErrShortWrite) {
			t.Errorf("Close()=%v; want %v", err, io.ErrShortWrite)
		}
	})
}

func TestInitLogWriters_Rollback(t *testing.T) {
	dir := t.TempDir()
	c := &Command{
		logDir:             dir,
		failureSummaryFile: "siso_failed_summary",
		failedCommandsFile: "siso_failed_commands.sh",
		explainFile:        "siso_explain",
		localexecLogFile:   "siso_localexec",
		metricsJSON:        filepath.Join("nonexistent", "siso_metrics.json"),
	}
	buildPath := build.NewPath(dir, ".")
	writers, done, err := c.initLogWriters(t.Context(), buildPath)
	if err == nil {
		t.Fatal("initLogWriters()=nil; want error")
	}
	if done != nil {
		t.Errorf("done=%v; want nil", done)
	}
	if writers.explainWriter == nil {
		t.Fatal("explainWriter=nil; want non-nil")
	}
	if writers.localexecLogWriter == nil {
		t.Fatal("localexecLogWriter=nil; want non-nil")
	}
	if writers.failedCommandsWriter == nil {
		t.Fatal("failedCommandsWriter=nil; want non-nil")
	}
	if _, err := io.WriteString(writers.explainWriter, "late\n"); !errors.Is(err, os.ErrClosed) {
		t.Errorf("explainWriter after rollback=%v; want %v", err, os.ErrClosed)
	}
	if _, err := io.WriteString(writers.localexecLogWriter, "late\n"); !errors.Is(err, os.ErrClosed) {
		t.Errorf("localexecLogWriter after rollback=%v; want %v", err, os.ErrClosed)
	}
	if _, err := io.WriteString(writers.failedCommandsWriter, "late\n"); !errors.Is(err, os.ErrClosed) {
		t.Errorf("failedCommandsWriter after rollback=%v; want %v", err, os.ErrClosed)
	}
	if _, err := os.Stat(filepath.Join(dir, c.failureSummaryFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Stat(%s)=%v; want %v", c.failureSummaryFile, err, os.ErrNotExist)
	}
}

func TestInitLogWriters_Cleanup(t *testing.T) {
	dir := t.TempDir()
	c := &Command{
		logDir:             dir,
		failureSummaryFile: "siso_failed_summary",
		failedCommandsFile: "siso_failed_commands.sh",
		explainFile:        "siso_explain",
	}
	buildPath := build.NewPath(dir, ".")
	writers, done, err := c.initLogWriters(t.Context(), buildPath)
	if err != nil {
		t.Fatalf("initLogWriters()=%v; want nil", err)
	}
	if _, err := io.WriteString(writers.explainWriter, "reason\n"); err != nil {
		t.Fatalf("Write(explainWriter)=%v; want nil", err)
	}
	buildErr := errors.New("build failed")
	done(&buildErr)
	if _, err := io.WriteString(writers.explainWriter, "late\n"); !errors.Is(err, os.ErrClosed) {
		t.Errorf("explainWriter after cleanup=%v; want %v", err, os.ErrClosed)
	}
	gotExplain, err := os.ReadFile(filepath.Join(dir, c.explainFile))
	if err != nil {
		t.Fatalf("ReadFile(%s)=%v", c.explainFile, err)
	}
	if string(gotExplain) != "reason\n" {
		t.Errorf("explain=%q; want %q", gotExplain, "reason\n")
	}
	gotSummary, err := os.ReadFile(filepath.Join(dir, c.failureSummaryFile))
	if err != nil {
		t.Fatalf("ReadFile(%s)=%v", c.failureSummaryFile, err)
	}
	if want := "error: build failed\n"; string(gotSummary) != want {
		t.Errorf("failure summary=%q; want %q", gotSummary, want)
	}
}

func TestAsyncWriter_EmptyWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		file := &stuckWriter{unstick: make(chan struct{})}
		w := newAsyncWriter(file, 10)
		if n, err := w.Write(nil); n != 0 || err != nil {
			t.Fatalf("Write(nil)=(%d, %v); want (0, nil)", n, err)
		}
		io.WriteString(w, "first\n")
		synctest.Wait()
		io.WriteString(w, "longer than max\n")
		if n, err := w.Write(nil); n != 0 || err != nil {
			t.Fatalf("Write(nil) while full=(%d, %v); want (0, nil)", n, err)
		}
		if n, err := w.Write([]byte{}); n != 0 || err != nil {
			t.Fatalf("Write(empty) while full=(%d, %v); want (0, nil)", n, err)
		}
		close(file.unstick)
		if err := w.Close(); err != nil {
			t.Fatalf("Close()=%v; want nil", err)
		}
		if got, want := file.buf.String(), "first\nlonger than max\n"; got != want {
			t.Errorf("file=%q; want %q", got, want)
		}
		if file.writes != 2 {
			t.Errorf("file got %d writes; want 2", file.writes)
		}
		if n, err := w.Write(nil); n != 0 || !errors.Is(err, os.ErrClosed) {
			t.Errorf("Write(nil) after Close=(%d, %v); want (0, %v)", n, err, os.ErrClosed)
		}
	})
}

func TestAsyncWriter_StickyError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		errDiskFull := errors.New("disk full")
		file := &stuckWriter{unstick: make(chan struct{}), err: errDiskFull}
		w := newAsyncWriter(file, 10)
		io.WriteString(w, "longer than max\n")
		synctest.Wait()
		io.WriteString(w, "fits\n")
		writeErr := make(chan error, 1)
		go func() {
			_, err := io.WriteString(w, "too much\n")
			writeErr <- err
		}()
		synctest.Wait()
		close(file.unstick)
		if err := <-writeErr; !errors.Is(err, errDiskFull) {
			t.Errorf("blocked Write=%v; want %v", err, errDiskFull)
		}
		if _, err := io.WriteString(w, "more\n"); !errors.Is(err, errDiskFull) {
			t.Errorf("Write after error=%v; want %v", err, errDiskFull)
		}
		if _, err := w.Write(nil); !errors.Is(err, errDiskFull) {
			t.Errorf("Write(nil) after error=%v; want %v", err, errDiskFull)
		}
		if err := w.Close(); !errors.Is(err, errDiskFull) {
			t.Errorf("Close()=%v; want %v", err, errDiskFull)
		}
		if file.writes != 1 {
			t.Errorf("file got %d writes; want 1", file.writes)
		}
		if _, err := io.WriteString(w, "late\n"); !errors.Is(err, os.ErrClosed) {
			t.Errorf("Write after Close=%v; want %v", err, os.ErrClosed)
		}
	})
}

type capWriter struct {
	caps []int
}

func (w *capWriter) Write(p []byte) (int, error) {
	w.caps = append(w.caps, cap(p))
	return len(p), nil
}

func TestAsyncWriter_DropsOversizedBuffer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const maxPending = 16
		var file capWriter
		w := newAsyncWriter(&file, maxPending)
		if _, err := w.Write(bytes.Repeat([]byte("x"), 1024)); err != nil {
			t.Fatalf("oversized Write=%v; want nil", err)
		}
		synctest.Wait()
		io.WriteString(w, "a\n")
		synctest.Wait()
		io.WriteString(w, "b\n")
		synctest.Wait()
		if err := w.Close(); err != nil {
			t.Fatalf("Close()=%v; want nil", err)
		}
		if len(file.caps) != 3 {
			t.Fatalf("got %d writes; want 3", len(file.caps))
		}
		if file.caps[0] < 1024 {
			t.Errorf("caps[0]=%d; want >= 1024", file.caps[0])
		}
		for i := 1; i < len(file.caps); i++ {
			if file.caps[i] > 2*maxPending {
				t.Errorf("caps[%d]=%d; want <= %d", i, file.caps[i], 2*maxPending)
			}
		}
	})
}

// slowFile serializes concurrent writes (like a shared open file) and
// makes each one take delay, like a write(2) that waits for a busy disk.
type slowFile struct {
	mu    sync.Mutex
	delay time.Duration
}

func (f *slowFile) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	time.Sleep(f.delay)
	return len(p), nil
}

// BenchmarkExplainLog measures how long steps wait to write their explain
// line when 512 steps write at the same time, to a file in TMPDIR or to a
// slowFile.
func BenchmarkExplainLog(b *testing.B) {
	const steps = 512
	for _, file := range []string{"file", "slow"} {
		for _, writer := range []string{"direct", "async"} {
			b.Run(file+"/"+writer, func(b *testing.B) {
				var w io.Writer
				switch file {
				case "file":
					f, err := os.Create(filepath.Join(b.TempDir(), "siso_explain"))
					if err != nil {
						b.Fatal(err)
					}
					defer f.Close()
					w = f
				case "slow":
					w = &slowFile{delay: time.Millisecond}
				}
				var aw *asyncWriter
				if writer == "async" {
					aw = newAsyncWriter(w, maxPendingLog)
					w = aw
				}
				var next, total atomic.Int64
				var writeErr atomic.Pointer[error]
				var wg sync.WaitGroup
				b.ResetTimer()
				for range steps {
					wg.Go(func() {
						for i := next.Add(1); i <= int64(b.N); i = next.Add(1) {
							start := time.Now()
							if _, err := fmt.Fprintf(w, "output obj/chrome/browser/foo/bar%d.o doesn't exist\n", i); err != nil {
								writeErr.CompareAndSwap(nil, &err)
							}
							total.Add(int64(time.Since(start)))
						}
					})
				}
				wg.Wait()
				if aw != nil {
					if err := aw.Close(); err != nil {
						b.Fatal(err)
					}
				}
				b.StopTimer()
				if errp := writeErr.Load(); errp != nil {
					b.Fatal(*errp)
				}
				b.ReportMetric(float64(total.Load())/float64(b.N), "wait-ns/line")
			})
		}
	}
}
