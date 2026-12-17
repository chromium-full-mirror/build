// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninja

import (
	"testing"
)

func TestInitOutputLocal_Minimum(t *testing.T) {
	ctx := t.Context()
	outputLocal, err := initOutputLocal(ctx, "minimum")
	if err != nil {
		t.Fatalf("initOutputLocal(%q): %v", "minimum", err)
	}
	for _, tc := range []struct {
		fname string
		want  bool
	}{
		{fname: "gen/foo.h", want: true},
		{fname: "gen/foo.hxx", want: true},
		{fname: "gen/foo.hpp", want: true},
		{fname: "gen/foo.inc", want: true},
		{fname: "gen/foo.c", want: true},
		{fname: "gen/foo.cc", want: true},
		{fname: "gen/foo.cxx", want: true},
		{fname: "gen/foo.cpp", want: true},
		{fname: "gen/foo.m", want: true},
		{fname: "gen/foo.mm", want: true},
		{fname: "gen/foo.json", want: true},
		{fname: "gen/foo.js", want: true},
		{fname: "gen/foo.ts", want: true},
		{fname: "gen/foo.py", want: true},
		{fname: "obj/foo/javac/foo.jar.jdeps", want: true},
		{fname: "obj/foo.o", want: false},
		{fname: "obj/foo.a", want: false},
		{fname: "obj/foo.d", want: false},
		{fname: "obj/foo.jar", want: false},
		// "cxx" without a leading dot must not match by extension.
		{fname: "gen/foocxx", want: false},
	} {
		if got := outputLocal(ctx, tc.fname, false); got != tc.want {
			t.Errorf("outputLocal(%q, false)=%t; want %t", tc.fname, got, tc.want)
		}
	}
}

func TestInitOutputLocal_DirDecidedAsUnit(t *testing.T) {
	ctx := t.Context()

	greedy, err := initOutputLocal(ctx, "greedy")
	if err != nil {
		t.Fatalf("initOutputLocal(%q): %v", "greedy", err)
	}
	for _, dir := range []string{"obj/foo.o", "obj/foo.obj", "obj/foo.a", "obj/foo.d", "obj/foo.stamp", "obj/foo.pcm"} {
		if got := greedy(ctx, dir, false); got {
			t.Errorf("greedy(%q, false)=%t; want false for intermediate file", dir, got)
		}
		if got := greedy(ctx, dir, true); !got {
			t.Errorf("greedy(%q, true)=%t; want true for directory output", dir, got)
		}
	}

	minimum, err := initOutputLocal(ctx, "minimum")
	if err != nil {
		t.Fatalf("initOutputLocal(%q): %v", "minimum", err)
	}
	for _, dir := range []string{"gen/foo.h", "gen/foo.c", "gen/foo.json", "gen/foo.py", "obj/foo.jar.jdeps"} {
		if got := minimum(ctx, dir, false); !got {
			t.Errorf("minimum(%q, false)=%t; want true for source-like file", dir, got)
		}
		if got := minimum(ctx, dir, true); got {
			t.Errorf("minimum(%q, true)=%t; want false for directory output", dir, got)
		}
	}
}

func TestInitOutputLocal_PatternsMatchDirOutput(t *testing.T) {
	ctx := t.Context()

	patterns, err := initOutputLocal(ctx, "patterns:out/siso/gendir")
	if err != nil {
		t.Fatal(err)
	}
	if got := patterns(ctx, "out/siso/gendir", true); !got {
		t.Errorf("patterns(%q, true)=%t; want true", "out/siso/gendir", got)
	}
	if got := patterns(ctx, "out/siso/other", true); got {
		t.Errorf("patterns(%q, true)=%t; want false", "out/siso/other", got)
	}

	pathfilter, err := initOutputLocal(ctx, `pathfilter:{"patterns":["out/siso/gendir"]}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := pathfilter(ctx, "out/siso/gendir", true); !got {
		t.Errorf("pathfilter(%q, true)=%t; want true", "out/siso/gendir", got)
	}
}
