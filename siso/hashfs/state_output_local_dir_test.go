// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

// TestState_OutputLocalProbeIsDir checks that state loading probes OutputLocal
// with the entry's directory-ness so a CAS-only directory entry named like a
// source file (include.h) is not forgotten by extension under a minimum-style
// strategy.
func TestState_OutputLocalProbeIsDir(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	probes := map[string]bool{}
	outputLocal := func(_ context.Context, fname string, isDir bool) bool {
		mu.Lock()
		probes[fname] = isDir
		mu.Unlock()
		if isDir {
			return false
		}
		return filepath.Ext(fname) == ".h"
	}
	opts := hashfs.Option{
		StateFile:   filepath.Join(dir, ".siso_fs_state"),
		OutputLocal: outputLocal,
	}
	if err := os.MkdirAll(filepath.Join(dir, "gendir"), 0o755); err != nil {
		t.Fatal(err)
	}

	mtime := time.Now()
	h := sha256.New()
	fmt.Fprint(h, "dir output step")
	cmdhash := h.Sum(nil)
	actionDg := blob.FromBytes(digest.SHA256, "action digest", []byte("action proto")).Digest()

	entries := []merkletree.Entry{
		{Name: "gendir"},
		{Name: "gendir/include.h"},
		{Name: "gendir/include.h/nested.txt", Data: blob.FromBytes(digest.SHA256, "gendir/include.h/nested.txt", []byte("nested"))},
	}
	want := []string{"gendir", "gendir/include.h", "gendir/include.h/nested.txt"}

	func() {
		hashFS, err := hashfs.New(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := hashFS.Close(ctx); err != nil {
				t.Errorf("close=%v", err)
			}
		}()
		if err := hashFS.WaitReady(ctx); err != nil {
			t.Fatalf("WaitReady=%v", err)
		}
		if err := update(ctx, hashFS, dir, entries, mtime, cmdhash, actionDg); err != nil {
			t.Fatalf("update=%v", err)
		}
	}()

	hashFS2, err := hashfs.New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := hashFS2.Close(ctx); err != nil {
			t.Errorf("close=%v", err)
		}
	}()
	if err := hashFS2.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady=%v", err)
	}
	for _, rel := range want {
		if _, err := hashFS2.Stat(ctx, dir, path.Path(rel)); err != nil {
			t.Errorf("Stat(%s) after reload = %v; want entry preserved", rel, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	probedIncludeDir := false
	for fname, isDir := range probes {
		if strings.HasSuffix(fname, "gendir/include.h") {
			probedIncludeDir = true
			if !isDir {
				t.Errorf("outputLocal(%q) probed with isDir=false; want true", fname)
			}
		}
	}
	if !probedIncludeDir {
		t.Errorf("outputLocal was never probed for gendir/include.h; probes=%v", probes)
	}
}

// TestState_OutputLocalProbeIsDir_ReplaceStaleLocal checks that
// canReplaceStaleLocal probes OutputLocal with isDir=true for a KIND_DIR entry
// named like a source file, so a stale local file at that path is removed
// rather than blocking the directory subtree.
func TestState_OutputLocalProbeIsDir_ReplaceStaleLocal(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	outputLocal := func(_ context.Context, fname string, isDir bool) bool {
		if isDir {
			return false
		}
		return filepath.Ext(fname) == ".h"
	}
	opts := hashfs.Option{
		StateFile:   filepath.Join(dir, ".siso_fs_state"),
		OutputLocal: outputLocal,
	}
	if err := os.MkdirAll(filepath.Join(dir, "gendir"), 0o755); err != nil {
		t.Fatal(err)
	}

	savedTime := time.Now().Truncate(time.Second)
	pastTime := savedTime.Add(-time.Hour)
	h := sha256.New()
	fmt.Fprint(h, "dir output step")
	cmdhash := h.Sum(nil)
	actionDg := blob.FromBytes(digest.SHA256, "action digest", []byte("action proto")).Digest()

	entries := []merkletree.Entry{
		{Name: "gendir"},
		{Name: "gendir/include.h"},
		{Name: "gendir/include.h/nested.txt", Data: blob.FromBytes(digest.SHA256, "gendir/include.h/nested.txt", []byte("nested"))},
	}

	func() {
		hashFS, err := hashfs.New(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := hashFS.Close(ctx); err != nil {
				t.Errorf("close=%v", err)
			}
		}()
		if err := hashFS.WaitReady(ctx); err != nil {
			t.Fatalf("WaitReady=%v", err)
		}
		if err := update(ctx, hashFS, dir, entries, savedTime, cmdhash, actionDg); err != nil {
			t.Fatalf("update=%v", err)
		}
	}()

	// Place a stale regular file where the CAS-only KIND_DIR entry lives.
	staleFile := filepath.Join(dir, "gendir/include.h")
	if err := os.WriteFile(staleFile, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(staleFile, pastTime, pastTime); err != nil {
		t.Fatal(err)
	}

	hashFS2, err := hashfs.New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := hashFS2.Close(ctx); err != nil {
			t.Errorf("close=%v", err)
		}
	}()
	if err := hashFS2.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady=%v", err)
	}
	if _, err := os.Lstat(staleFile); !os.IsNotExist(err) {
		t.Errorf("Lstat(%q) = %v; want stale local file removed", staleFile, err)
	}
	for _, rel := range []string{"gendir/include.h", "gendir/include.h/nested.txt"} {
		if _, err := hashFS2.Stat(ctx, dir, path.Path(rel)); err != nil {
			t.Errorf("Stat(%s) after reload = %v; want dir entry preserved", rel, err)
		}
	}
}

func TestNeedFlush_CanonicalPathAndIsDir(t *testing.T) {
	ctx := t.Context()
	var gotName string
	var gotIsDir bool
	hfs, err := hashfs.New(ctx, hashfs.Option{
		OutputLocal: func(_ context.Context, fname string, isDir bool) bool {
			gotName = fname
			gotIsDir = isDir
			return isDir
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := hfs.Close(ctx); err != nil {
			t.Errorf("close=%v", err)
		}
	}()

	absDir := "/abs/out/gendir"
	wsRoot := "/ws"
	wantRelDir := "/ws/out/gendir"
	wantRelFile := "/ws/out/foo.o"
	if runtime.GOOS == "windows" {
		absDir = "C:/abs/out/gendir"
		wsRoot = `C:\ws`
		wantRelDir = "C:/ws/out/gendir"
		wantRelFile = "C:/ws/out/foo.o"
	}
	if !hfs.NeedFlush(ctx, wsRoot, path.Path(absDir+"/"), true) {
		t.Errorf("NeedFlush(%q, true) = false; want true", absDir+"/")
	}
	if gotName != absDir || !gotIsDir {
		t.Errorf("OutputLocal got (%q, %t); want (%q, true)", gotName, gotIsDir, absDir)
	}
	if !hfs.NeedFlush(ctx, wsRoot, "out/gendir/", true) {
		t.Errorf("NeedFlush(out/gendir/, true) = false; want true")
	}
	if gotName != wantRelDir || !gotIsDir {
		t.Errorf("OutputLocal got (%q, %t); want (%q, true)", gotName, gotIsDir, wantRelDir)
	}
	if hfs.NeedFlush(ctx, wsRoot, "out/foo.o", false) {
		t.Errorf("NeedFlush(out/foo.o, false) = true; want false")
	}
	if gotName != wantRelFile || gotIsDir {
		t.Errorf("OutputLocal got (%q, %t); want (%q, false)", gotName, gotIsDir, wantRelFile)
	}
}
