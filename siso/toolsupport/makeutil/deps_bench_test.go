// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package makeutil

import (
	"bytes"
	"fmt"
	"testing"
)

func makeBenchDepfile(nLines, nPerLine int, dupFactor int) []byte {
	var buf bytes.Buffer
	for l := range nLines {
		fmt.Fprintf(&buf, "out/soong/.intermediates/frameworks/native/libs/gui/libgui/obj/foo_%d.o: \\\n", l)
		for i := range nPerLine {
			idx := i % (nPerLine / dupFactor)
			fmt.Fprintf(&buf, "  frameworks/native/libs/gui/include/gui/sub%02d/header_%04d.h \\\n", idx%25, idx)
		}
		buf.WriteString("  system/core/libcutils/include/cutils/properties.h\n")
	}
	return buf.Bytes()
}

func BenchmarkParseDeps(b *testing.B) {
	ctx := b.Context()
	cases := []struct {
		name string
		data []byte
	}{
		{"Small20", makeBenchDepfile(1, 20, 1)},
		{"Android350", makeBenchDepfile(1, 350, 1)},
		{"Android600", makeBenchDepfile(1, 600, 1)},
		{"MultiTargetDups400", makeBenchDepfile(2, 200, 2)},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(int64(len(tc.data)))
			b.ReportAllocs()
			for b.Loop() {
				deps, err := ParseDeps(ctx, tc.data)
				if err != nil {
					b.Fatal(err)
				}
				if len(deps) == 0 {
					b.Fatal("empty deps")
				}
			}
		})
	}
}
