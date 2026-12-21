// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package mmapfile

import (
	"testing"
)

// TestAllocFree verifies Alloc and Free across empty, small, and multi-MiB
// allocations, including zero initialization, read/write access, and isolation.
func TestAllocFree(t *testing.T) {
	// Negative sizes are rejected.
	if buf, err := Alloc(-1); err == nil {
		_ = Free(buf)
		t.Errorf("Alloc(-1) succeeded; want error")
	}

	// Empty allocation and empty/nil Free are no-ops.
	empty, err := Alloc(0)
	if err != nil {
		t.Fatalf("Alloc(0): %v", err)
	}
	if empty != nil {
		t.Errorf("Alloc(0) = %v; want nil", empty)
	}
	if err := Free(nil); err != nil {
		t.Errorf("Free(nil): %v", err)
	}
	if err := Free([]byte{}); err != nil {
		t.Errorf("Free([]byte{}): %v", err)
	}

	// Allocated memory is zeroed and readable/writable across pages.
	for _, size := range []int{4 << 10, 4 << 20} {
		buf, err := Alloc(size)
		if err != nil {
			t.Fatalf("Alloc(%d): %v", size, err)
		}
		if len(buf) != size {
			t.Fatalf("len(Alloc(%d)) = %d; want %d", size, len(buf), size)
		}
		for _, idx := range []int{0, size / 2, size - 1} {
			if buf[idx] != 0 {
				t.Errorf("Alloc(%d)[%d] = %d; want 0", size, idx, buf[idx])
			}
		}
		buf[0] = 0x5a
		buf[size/2] = 0xa5
		buf[size-1] = 0xff
		if buf[0] != 0x5a || buf[size/2] != 0xa5 || buf[size-1] != 0xff {
			t.Errorf("Alloc(%d) read back unexpected bytes: %x %x %x", size, buf[0], buf[size/2], buf[size-1])
		}
		if err := Free(buf); err != nil {
			t.Errorf("Free(%d): %v", size, err)
		}
	}

	// Separate allocations do not alias each other.
	a, err := Alloc(8 << 10)
	if err != nil {
		t.Fatalf("Alloc(a): %v", err)
	}
	defer Free(a)
	b, err := Alloc(8 << 10)
	if err != nil {
		t.Fatalf("Alloc(b): %v", err)
	}
	defer Free(b)
	a[0], a[len(a)-1] = 1, 2
	b[0], b[len(b)-1] = 3, 4
	if a[0] != 1 || a[len(a)-1] != 2 || b[0] != 3 || b[len(b)-1] != 4 {
		t.Errorf("separate allocations aliased: a=[%d,%d] b=[%d,%d]", a[0], a[len(a)-1], b[0], b[len(b)-1])
	}
}
