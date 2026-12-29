// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package syncbuf

import (
	"bytes"
	"sync"
	"testing"
)

// TestBuffer checks basic write, snapshot, isolation, and reset behavior.
func TestBuffer(t *testing.T) {
	var b Buffer

	// An empty buffer returns an empty string and empty slice.
	if got := b.String(); got != "" {
		t.Fatalf("empty String() = %q; want %q", got, "")
	}
	if got := b.Bytes(); len(got) != 0 {
		t.Fatalf("empty Bytes() = %q; want empty", got)
	}

	// Sequential writes accumulate and Bytes returns an isolated copy.
	if n, err := b.Write([]byte("hello ")); err != nil || n != 6 {
		t.Fatalf("Write(%q) = (%d, %v); want (6, nil)", "hello ", n, err)
	}
	if n, err := b.Write([]byte("world")); err != nil || n != 5 {
		t.Fatalf("Write(%q) = (%d, %v); want (5, nil)", "world", n, err)
	}
	if got, want := b.String(), "hello world"; got != want {
		t.Errorf("String() = %q; want %q", got, want)
	}
	snap := b.Bytes()
	if !bytes.Equal(snap, []byte("hello world")) {
		t.Errorf("Bytes() = %q; want %q", snap, "hello world")
	}
	snap[0] = 'X'
	if got, want := b.String(), "hello world"; got != want {
		t.Errorf("mutating Bytes() corrupted buffer: String() = %q; want %q", got, want)
	}

	// Reset clears all buffered data.
	b.Reset()
	if got := b.String(); got != "" {
		t.Errorf("after Reset, String() = %q; want %q", got, "")
	}
	if got := b.Bytes(); len(got) != 0 {
		t.Errorf("after Reset, Bytes() = %q; want empty", got)
	}
}

// TestBuffer_Concurrent exercises concurrent writes, snapshots, and resets
// under the race detector.
func TestBuffer_Concurrent(t *testing.T) {
	var b Buffer
	var wg sync.WaitGroup

	// Launch concurrent writers and readers.
	for range 4 {
		wg.Go(func() {
			for range 100 {
				if _, err := b.Write([]byte("line\n")); err != nil {
					t.Errorf("Write: %v", err)
				}
			}
		})
	}
	for range 2 {
		wg.Go(func() {
			for range 100 {
				_ = b.String()
				if snap := b.Bytes(); len(snap) > 0 {
					snap[0] = 'X'
				}
			}
		})
	}
	wg.Wait()

	// All 4 * 100 writes must have been recorded intact.
	want := bytes.Repeat([]byte("line\n"), 4*100)
	if got := b.Bytes(); !bytes.Equal(got, want) {
		t.Errorf("Bytes() mismatch: got %d bytes, want %d (%d copies of %q)", len(got), len(want), 4*100, "line\n")
	}

	// Concurrent Reset alongside writes must not race.
	wg.Go(func() {
		for range 50 {
			_, _ = b.Write([]byte("more\n"))
		}
	})
	wg.Go(func() {
		for range 50 {
			b.Reset()
		}
	})
	wg.Wait()
}
