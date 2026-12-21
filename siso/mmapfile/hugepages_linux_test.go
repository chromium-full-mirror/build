// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package mmapfile

import (
	"bufio"
	"bytes"
	"os"
	"strconv"
	"strings"
	"testing"
	"unsafe"
)

func TestAllocAdvisesHugePages(t *testing.T) {
	if _, err := os.Stat("/sys/kernel/mm/transparent_hugepage/enabled"); err != nil {
		t.Skipf("no transparent huge pages: %v", err)
	}
	data, err := Alloc(4 << 20)
	if err != nil {
		t.Fatal(err)
	}
	defer Free(data)

	smaps, err := os.ReadFile("/proc/self/smaps")
	if err != nil {
		t.Skipf("no smaps: %v", err)
	}
	addr := uint64(uintptr(unsafe.Pointer(&data[0])))
	found := false
	sc := bufio.NewScanner(bytes.NewReader(smaps))
	for sc.Scan() {
		line := sc.Text()
		if !found {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if loStr, hiStr, ok := strings.Cut(fields[0], "-"); ok {
					lo, errLo := strconv.ParseUint(loStr, 16, 64)
					hi, errHi := strconv.ParseUint(hiStr, 16, 64)
					if errLo == nil && errHi == nil && addr >= lo && addr < hi {
						found = true
					}
				}
			}
			continue
		}
		if strings.HasPrefix(line, "VmFlags:") {
			if !strings.Contains(line+" ", " hg ") {
				t.Errorf("mapping containing %#x has %q; want hg", addr, line)
			}
			return
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan smaps: %v", err)
	}
	t.Fatalf("no mapping contains %#x", addr)
}
