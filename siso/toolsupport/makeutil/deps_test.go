// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package makeutil

import (
	"bytes"
	"fmt"
	"runtime"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// TestNextTokenSlowDoesNotOverAllocate: a short escaped token followed by a
// huge tail must allocate ~its own size, not the tail's (String() returns the
// builder buffer uncopied, so an oversized builder would be retained).
func TestNextTokenSlowDoesNotOverAllocate(t *testing.T) {
	tail := bytes.Repeat([]byte("some/long/path/file.o "), 100000) // ~2 MB
	s := append([]byte(`a\ b `), tail...)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	tok, rest := nextToken(s)
	runtime.ReadMemStats(&after)

	if tok != "a b" {
		t.Fatalf("nextToken token = %q; want %q", tok, "a b")
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 64*1024 {
		t.Errorf("nextToken allocated %d bytes for a 3-byte token; slow path sized the builder to the whole input (len=%d)", alloc, len(s))
	}
	// sanity: the rest still parses to the expected first tail token.
	if next, _ := nextToken(rest); next != "some/long/path/file.o" {
		t.Errorf("rest first token = %q; want %q", next, "some/long/path/file.o")
	}
}

func TestParseDeps(t *testing.T) {
	for _, tc := range []struct {
		name     string
		depsfile []byte
		want     []string
	}{
		{
			name:     "simple",
			depsfile: []byte("foo.o:\tbar baz qux"),
			want: []string{
				"bar",
				"baz",
				"qux",
			},
		},
		{
			name:     "spaceinname",
			depsfile: []byte(`foo\ bar.o: baz\ qux`),
			want: []string{
				"baz qux",
			},
		},
		{
			name:     "newlinewhitespaces",
			depsfile: []byte("foo.o :\tbar\\\n\tbaz\\\r\n  qux"),
			want: []string{
				"bar",
				"baz",
				"qux",
			},
		},
		{
			name:     "backslash-cr",
			depsfile: []byte("foo.o: bar\\\rbaz \\\r"),
			want: []string{
				"bar",
				"baz",
			},
		},
		{
			name:     "backslashes",
			depsfile: []byte("foo\\bar.o: baz\\qux\\\n  quux\\corge"),
			want: []string{
				`baz\qux`,
				`quux\corge`,
			},
		},
		{
			name: "rust-multi",
			depsfile: []byte(`clang_x64_for_rust_host_build_tools/obj/third_party/rust/unicode_ident/v1/lib/libunicode_ident-unicode_ident-1.rlib: ../../third_party/rust/unicode_ident/v1/crate/src/lib.rs ../../third_party/rust/unicode_ident/v1/crate/src/tables.rs

../../third_party/rust/unicode_ident/v1/crate/src/lib.rs:
../../third_party/rust/unicode_ident/v1/crate/src/tables.rs:
`),
			want: []string{
				"../../third_party/rust/unicode_ident/v1/crate/src/lib.rs",
				"../../third_party/rust/unicode_ident/v1/crate/src/tables.rs",
			},
		},
		{
			name: "swift-multi",
			depsfile: []byte(`obj/ios/chrome/browser/shared/ui/util/util_swift/UIView+WindowCoordinates.o : ../../ios/chrome/browser/shared/ui/util/UIView+WindowCoordinates.swift ../../ios/chrome/browser/shared/ui/util/UIView+WindowObserving.swift
obj/ios/chrome/browser/shared/ui/util/util_swift/UIView+WindowObserving.o : ../../ios/chrome/browser/shared/ui/util/UIView+WindowCoordinates.swift ../../ios/chrome/browser/shared/ui/util/UIView+WindowObserving.swift
`),
			want: []string{
				"../../ios/chrome/browser/shared/ui/util/UIView+WindowCoordinates.swift",
				"../../ios/chrome/browser/shared/ui/util/UIView+WindowObserving.swift",
			},
		},
		{
			name:     "win-abs",
			depsfile: []byte(`foo\bar.o: c:\src\foo\bar.c`),
			want: []string{
				`c:\src\foo\bar.c`,
			},
		},
		{
			name: "tailing-backslash",
			depsfile: []byte(`gen/inputs.h: \
	/path/to/a.wsgl \
	/path/to/b.wsgl \
`),
			want: []string{
				"/path/to/a.wsgl",
				"/path/to/b.wsgl",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			got, err := ParseDeps(ctx, tc.depsfile)
			if err != nil {
				t.Errorf("ParseDeps(%q) got err=%v; want nil err", tc.depsfile, err)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("ParseDeps(%q) -want +got:\n%s", tc.depsfile, diff)
			}
		})
	}
}

func TestParseDeps_Error(t *testing.T) {
	for _, tc := range []struct {
		name     string
		depsfile []byte
		want     []string
	}{
		{
			name:     "nooutput",
			depsfile: []byte(": bar baz qux"),
		},
		{
			name:     "multicolon",
			depsfile: []byte(`foo:bar:baz`),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			got, err := ParseDeps(ctx, tc.depsfile)
			if err == nil {
				t.Errorf("ParseDeps(%q)=%q, %v; want err", tc.depsfile, got, err)
			}
		})
	}
}

func TestParseDeps_PoolReuseAndEscapedDuplicates(t *testing.T) {
	ctx := t.Context()

	// Duplicate escaped and unescaped tokens across multiple target lines.
	in1 := []byte("out1.o: dir/a\\ b.h dir/c.h dir/a\\ b.h\nout2.o: dir/c.h dir/d\\ e.h dir/d\\ e.h\n")
	got1, err := ParseDeps(ctx, in1)
	if err != nil {
		t.Fatalf("ParseDeps(in1) err=%v", err)
	}
	// Mutating the caller's input buffer after ParseDeps must not corrupt returned strings.
	for i := range in1 {
		in1[i] = 'X'
	}
	want1 := []string{"dir/a b.h", "dir/c.h", "dir/d e.h"}
	if diff := cmp.Diff(want1, got1); diff != "" {
		t.Errorf("ParseDeps(in1) -want +got:\n%s", diff)
	}

	// Empty dependency list must return a nil slice.
	gotEmpty, err := ParseDeps(ctx, []byte("out.o: \n"))
	if err != nil {
		t.Fatalf("ParseDeps(empty) err=%v", err)
	}
	if gotEmpty != nil {
		t.Errorf("ParseDeps(empty) = %#v; want nil", gotEmpty)
	}

	// Sequential call reusing depsSeenPool must not drop entries seen in call 1.
	got2, err := ParseDeps(ctx, []byte("out3.o: dir/a\\ b.h dir/c.h\n"))
	if err != nil {
		t.Fatalf("ParseDeps(in2) err=%v", err)
	}
	want2 := []string{"dir/a b.h", "dir/c.h"}
	if diff := cmp.Diff(want2, got2); diff != "" {
		t.Errorf("ParseDeps(in2) -want +got:\n%s", diff)
	}

	// Oversized depfile (> maxPooledSeen) must drop the large seen map without breaking follow-ups.
	var big bytes.Buffer
	big.WriteString("big.o:")
	const nBig = maxPooledSeen + 64
	for i := range nBig {
		fmt.Fprintf(&big, " include/h%05d.h", i)
	}
	big.WriteByte('\n')
	gotBig, err := ParseDeps(ctx, big.Bytes())
	if err != nil {
		t.Fatalf("ParseDeps(big) err=%v", err)
	}
	if len(gotBig) != nBig {
		t.Fatalf("len(ParseDeps(big)) = %d, want %d", len(gotBig), nBig)
	}
	got3, err := ParseDeps(ctx, []byte("out4.o: include/h00000.h include/h00001.h\n"))
	if err != nil {
		t.Fatalf("ParseDeps(in3) err=%v", err)
	}
	if diff := cmp.Diff([]string{"include/h00000.h", "include/h00001.h"}, got3); diff != "" {
		t.Errorf("ParseDeps(in3) -want +got:\n%s", diff)
	}
}

func TestParseDeps_Concurrent(t *testing.T) {
	ctx := t.Context()
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Go(func() {
			for iter := range 32 {
				in := fmt.Appendf(nil, "out_%d_%d.o: inc/a_%d.h inc/b\\ %d.h inc/a_%d.h\n", g, iter, g, iter, g)
				got, err := ParseDeps(ctx, in)
				if err != nil {
					t.Errorf("g=%d iter=%d: ParseDeps err=%v", g, iter, err)
					return
				}
				want := []string{
					fmt.Sprintf("inc/a_%d.h", g),
					fmt.Sprintf("inc/b %d.h", iter),
				}
				if diff := cmp.Diff(want, got); diff != "" {
					t.Errorf("g=%d iter=%d: ParseDeps mismatch (-want +got):\n%s", g, iter, diff)
					return
				}
			}
		})
	}
	wg.Wait()
}
