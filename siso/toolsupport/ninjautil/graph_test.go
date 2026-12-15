// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjautil

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// This tests that the hash is different when an rspfile is appended onto a command with just
// a \x1f separating them. This used to fail, it's a regression test.
func TestEdge_CmdHash_CommandRspfileBoundary(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	manifest := "rule with_rsp\n" +
		"  command = echo foo\n" +
		"  rspfile = $out.rsp\n" +
		"  rspfile_content = bar\n" +
		"rule with_unit_separator\n" +
		"  command = echo foo\x1fbar\n" +
		"\n" +
		"build out1: with_rsp\n" +
		"build out2: with_unit_separator\n"

	if err := os.WriteFile(filepath.Join(dir, "build.ninja"), []byte(manifest), 0644); err != nil {
		t.Fatal(err)
	}

	state := NewState()
	p := NewManifestParser(state)
	p.SetWd(dir)
	if err := p.Load(ctx, "build.ninja"); err != nil {
		t.Fatalf("Load: %v", err)
	}

	edgeFor := func(target string) *Edge {
		t.Helper()
		node, ok := state.LookupNodeByPath(target)
		if !ok {
			t.Fatalf("missing target %q", target)
		}
		edge, ok := node.InEdge()
		if !ok {
			t.Fatalf("target %q has no in-edge", target)
		}
		return edge
	}

	hashWithRsp := edgeFor("out1").CmdHash(nil)
	hashWithUnitSep := edgeFor("out2").CmdHash(nil)
	if bytes.Equal(hashWithRsp, hashWithUnitSep) {
		t.Errorf("CmdHash collided between command+rspfile_content and command containing \\x1f: %x", hashWithRsp)
	}
}
