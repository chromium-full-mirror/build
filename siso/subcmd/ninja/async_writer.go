// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninja

import (
	"io"
	"os"
	"sync"
)

// maxPendingLog is how many bytes of a log an asyncWriter holds before
// Write waits for the file.
const maxPendingLog = 4 << 20

// asyncWriter writes to w on its own goroutine, so that Write waits for w
// only when maxPending bytes are already waiting. Each write to w takes
// everything written since the previous one, in the order of the Writes.
type asyncWriter struct {
	w          io.Writer
	maxPending int
	done       chan struct{}

	mu      sync.Mutex
	pending []byte
	closed  bool
	err     error
	hasData sync.Cond
	taken   sync.Cond
}

func newAsyncWriter(w io.Writer, maxPending int) *asyncWriter {
	a := &asyncWriter{
		w:          w,
		maxPending: maxPending,
		done:       make(chan struct{}),
	}
	a.hasData.L = &a.mu
	a.taken.L = &a.mu
	go a.run()
	return a
}

// Write queues p for w. It returns os.ErrClosed after Close, or the
// error from w once a write fails.
func (a *asyncWriter) Write(p []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for len(p) > 0 && !a.closed && a.err == nil && len(a.pending) > 0 && len(a.pending)+len(p) > a.maxPending {
		a.taken.Wait()
	}
	if a.closed {
		return 0, os.ErrClosed
	}
	if a.err != nil {
		return 0, a.err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if len(a.pending) == 0 {
		a.hasData.Signal()
	}
	a.pending = append(a.pending, p...)
	return len(p), nil
}

func (a *asyncWriter) run() {
	defer close(a.done)
	var buf []byte
	a.mu.Lock()
	for {
		for len(a.pending) == 0 && !a.closed {
			a.hasData.Wait()
		}
		if len(a.pending) == 0 {
			a.pending = nil
			a.mu.Unlock()
			return
		}
		buf, a.pending = a.pending, buf[:0]
		a.taken.Broadcast()
		a.mu.Unlock()
		n, err := a.w.Write(buf)
		if err == nil && n != len(buf) {
			err = io.ErrShortWrite
		}
		if cap(buf) > 2*a.maxPending {
			buf = nil
		}
		a.mu.Lock()
		if err != nil {
			a.err = err
			a.pending = nil
			a.taken.Broadcast()
			a.mu.Unlock()
			return
		}
	}
}

// Close flushes any pending data to w and returns the write error, if any.
func (a *asyncWriter) Close() error {
	a.mu.Lock()
	a.closed = true
	a.hasData.Signal()
	a.taken.Broadcast()
	a.mu.Unlock()
	<-a.done
	return a.err
}
