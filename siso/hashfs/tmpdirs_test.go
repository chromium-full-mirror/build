// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/hashfs/osfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

func evalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func simulateCrashCleanup(t *testing.T, hfs *HashFS) {
	t.Helper()
	t.Cleanup(func() {
		hfs.digester.stop(context.WithoutCancel(t.Context()))
		if hfs.tmpDirs != nil {
			hfs.tmpDirs.mu.Lock()
			if hfs.tmpDirs.f != nil {
				_ = hfs.tmpDirs.f.Close()
				hfs.tmpDirs.f = nil
			}
			hfs.tmpDirs.mu.Unlock()
		}
	})
}

func closeTempDirsHandleForTest(t *testing.T, hfs *HashFS) {
	t.Helper()
	if hfs.tmpDirs == nil {
		return
	}
	hfs.tmpDirs.mu.Lock()
	defer hfs.tmpDirs.mu.Unlock()
	if hfs.tmpDirs.f != nil {
		if err := hfs.tmpDirs.f.Close(); err != nil {
			t.Fatal(err)
		}
		hfs.tmpDirs.f = nil
	}
}

func parseTempDirsLogForTest(t *testing.T, data []byte) (string, []string) {
	t.Helper()
	if len(data) == 0 || data[len(data)-1] != 0 {
		t.Fatalf("log %q does not end with NUL", data)
	}
	parts := bytes.Split(data[:len(data)-1], []byte{0})
	runID, ok := strings.CutPrefix(string(parts[0]), tmpDirHeaderPrefix)
	if !ok {
		t.Fatalf("invalid header %q", parts[0])
	}
	dirs := make([]string, 0, len(parts)-1)
	for _, p := range parts[1:] {
		dirs = append(dirs, string(p))
	}
	return runID, dirs
}

func TestTmpDirs_NoTempFileNoLog(t *testing.T) {
	ctx := t.Context()
	root := evalTempDir(t)
	logFile := filepath.Join(t.TempDir(), ".siso_tmp_dirs")

	hfs, err := New(ctx, Option{TempDirsFile: logFile})
	if err != nil {
		t.Fatal(err)
	}
	// WriteFileInPlace into an absent path skips temp-file creation.
	if err := hfs.WriteFileInPlace(ctx, root, "gen/out.rsp", []byte("in-place"), false, time.Unix(1000000000, 0), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := hfs.Flush(ctx, root, []path.Path{"gen/out.rsp"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(logFile); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("logFile created without temp file: err=%v", err)
	}
	if err := hfs.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(logFile); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("logFile exists after Close: err=%v", err)
	}
}

func TestTmpDirs_CleanLifecycleAndDedup(t *testing.T) {
	ctx := t.Context()
	root := evalTempDir(t)
	logFile := filepath.Join(t.TempDir(), ".siso_tmp_dirs")
	mtime := time.Unix(1000000000, 0)

	hfs, err := New(ctx, Option{TempDirsFile: logFile})
	if err != nil {
		t.Fatal(err)
	}
	var files []path.Path
	for i := range 20 {
		rel := path.Path(fmt.Sprintf("gen/file_%d", i))
		if err := hfs.WriteFile(ctx, root, rel, []byte("payload"), false, mtime, nil, nil); err != nil {
			t.Fatal(err)
		}
		files = append(files, rel)
	}
	srcRel := path.Path("src/blob")
	data := blob.FromBytes(digest.SHA256, string(srcRel), []byte("streamed"))
	if err := hfs.Update(ctx, root, []UpdateEntry{
		{
			Name:    srcRel,
			Entry:   &merkletree.Entry{Name: srcRel, Data: data},
			Size:    int64(len("streamed")),
			Mode:    0o644,
			ModTime: mtime,
		},
	}); err != nil {
		t.Fatal(err)
	}
	files = append(files, srcRel)

	if err := hfs.Flush(ctx, root, files); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("ReadFile(%s)=%v", logFile, err)
	}
	runID, dirs := parseTempDirsLogForTest(t, raw)
	if runID != hfs.tmpDirs.runID {
		t.Errorf("runID=%q, want %q", runID, hfs.tmpDirs.runID)
	}
	slices.Sort(dirs)
	wantDirs := []string{
		filepath.Clean(filepath.Join(root, "gen")),
		filepath.Clean(filepath.Join(root, "src")),
	}
	if !slices.Equal(dirs, wantDirs) {
		t.Errorf("dirs=%q, want %q", dirs, wantDirs)
	}
	if err := hfs.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(logFile); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("logFile still exists after Close: err=%v", err)
	}
}

type inspectOnReadSource struct {
	body   []byte
	onRead func()
}

func (s inspectOnReadSource) Open(context.Context) (io.ReadCloser, error) {
	return &inspectReader{r: bytes.NewReader(s.body), onRead: s.onRead}, nil
}

func (inspectOnReadSource) String() string { return "inspect-on-read" }

type inspectReader struct {
	r      *bytes.Reader
	onRead func()
	done   bool
}

func (r *inspectReader) Read(p []byte) (int, error) {
	if !r.done {
		r.done = true
		r.onRead()
	}
	return r.r.Read(p)
}

func (*inspectReader) Close() error { return nil }

func TestTmpDirs_RecordsBeforeCreateAndSweepsAfterCrash(t *testing.T) {
	ctx := t.Context()
	root := evalTempDir(t)
	logFile := filepath.Join(t.TempDir(), ".siso_tmp_dirs")
	genDir := filepath.Join(root, "gen")
	mtime := time.Unix(1000000000, 0)

	hfs1, err := New(ctx, Option{TempDirsFile: logFile})
	if err != nil {
		t.Fatal(err)
	}
	simulateCrashCleanup(t, hfs1)

	var sawTmpName string
	var sawDirLogged bool
	payload := []byte("hello world")
	d := blob.FromBytes(digest.SHA256, "gen/out", payload).Digest()
	src := inspectOnReadSource{
		body: payload,
		onRead: func() {
			if raw, err := os.ReadFile(logFile); err == nil {
				_, dirs := parseTempDirsLogForTest(t, raw)
				sawDirLogged = slices.Contains(dirs, filepath.Clean(genDir))
			}
			entries, err := os.ReadDir(genDir)
			if err != nil {
				return
			}
			for _, e := range entries {
				if osfs.IsTempFileName(e.Name(), hfs1.tmpDirs.suffix) {
					sawTmpName = e.Name()
				}
			}
		},
	}
	if err := hfs1.Update(ctx, root, []UpdateEntry{
		{
			Name:    "gen/out",
			Entry:   &merkletree.Entry{Name: "gen/out", Data: blob.NewData(src, d)},
			Size:    int64(len(payload)),
			Mode:    0o644,
			ModTime: mtime,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := hfs1.Flush(ctx, root, []path.Path{"gen/out"}); err != nil {
		t.Fatal(err)
	}
	if !sawDirLogged {
		t.Errorf("expected %s to be recorded in %s before first Read", genDir, logFile)
	}
	if sawTmpName == "" {
		t.Fatalf("did not observe in-flight temp file with suffix %q in %s", hfs1.tmpDirs.suffix, genDir)
	}

	// Simulate an unclean exit: leave hfs1's logFile and matching temp files
	// behind without calling hfs1.Close.
	suffix := hfs1.tmpDirs.suffix
	otherSuffix := ".ffffffffffffffff" + tmpFileSuffix
	if otherSuffix == suffix {
		otherSuffix = ".eeeeeeeeeeeeeeee" + tmpFileSuffix
	}
	removeList := []string{
		filepath.Join(genDir, sawTmpName),
		filepath.Join(genDir, ".0123456789abcdef"+suffix),
	}
	for _, p := range removeList {
		if err := os.WriteFile(p, []byte("stale"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	keepFiles := []string{
		filepath.Join(genDir, "out"),
		filepath.Join(genDir, ".out"+tmpFileSuffix),
		filepath.Join(genDir, ".0123456789abcdef"+tmpFileSuffix),
		filepath.Join(genDir, ".0123456789abcdef"+otherSuffix),
		filepath.Join(genDir, ".out.0123456789abcdef"+suffix),
	}
	for _, p := range keepFiles[1:] {
		if err := os.WriteFile(p, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	keepDir := filepath.Join(genDir, ".2222222222222222"+suffix)
	if err := os.Mkdir(keepDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var keepLink string
	var linkTarget string
	if runtime.GOOS != "windows" {
		linkTarget = filepath.Join(t.TempDir(), "target")
		if err := os.WriteFile(linkTarget, []byte("keep-target"), 0o600); err != nil {
			t.Fatal(err)
		}
		keepLink = filepath.Join(genDir, ".3333333333333333"+suffix)
		if err := os.Symlink(linkTarget, keepLink); err != nil {
			t.Fatal(err)
		}
	}
	// Release the open handle so Windows allows the next New to remove logFile
	// (an actual killed process releases handles automatically).
	closeTempDirsHandleForTest(t, hfs1)

	hfs2, err := New(ctx, Option{TempDirsFile: logFile})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cerr := hfs2.Close(ctx); cerr != nil {
			t.Errorf("Close=%v", cerr)
		}
	}()

	for _, p := range removeList {
		if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("stale temp file %s still exists: err=%v", p, err)
		}
	}
	for _, p := range keepFiles {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("file %s should be kept: err=%v", p, err)
		}
	}
	if _, err := os.Lstat(keepDir); err != nil {
		t.Errorf("dir %s should be kept: err=%v", keepDir, err)
	}
	if keepLink != "" {
		if _, err := os.Lstat(keepLink); err != nil {
			t.Errorf("symlink %s should be kept: err=%v", keepLink, err)
		}
		if buf, err := os.ReadFile(linkTarget); err != nil || string(buf) != "keep-target" {
			t.Errorf("symlink target=%q, %v; want %q", buf, err, "keep-target")
		}
	}
	if _, err := os.Lstat(logFile); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("logFile still exists after sweep: err=%v", err)
	}
}

func TestTmpDirs_MalformedAndTruncatedLog(t *testing.T) {
	const runID = "0123456789abcdef"
	suffix := "." + runID + tmpFileSuffix

	t.Run("truncated_trailing_path_ignored", func(t *testing.T) {
		parent := evalTempDir(t)
		sub := filepath.Join(parent, "sub")
		if err := os.Mkdir(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		staleInParent := filepath.Join(parent, ".1111111111111111"+suffix)
		if err := os.WriteFile(staleInParent, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		// No trailing NUL after sub (and even if truncated right at parent).
		logFile := filepath.Join(t.TempDir(), ".siso_tmp_dirs")
		if err := os.WriteFile(logFile, []byte("run="+runID+"\x00"+parent), 0o644); err != nil {
			t.Fatal(err)
		}
		hfs, err := New(t.Context(), Option{TempDirsFile: logFile})
		if err != nil {
			t.Fatal(err)
		}
		defer hfs.Close(t.Context())
		if _, err := os.Lstat(staleInParent); err != nil {
			t.Errorf("truncated path was swept: err=%v", err)
		}
		if _, err := os.Lstat(logFile); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("logFile not removed: err=%v", err)
		}
	})

	for _, tc := range []struct {
		name    string
		content string
	}{
		{name: "incomplete_header", content: "run=0123"},
		{name: "invalid_header_prefix", content: "bad=" + runID + "\x00"},
		{name: "invalid_header_hex", content: "run=not-hex-value!!!\x00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := evalTempDir(t)
			stale := filepath.Join(dir, ".1111111111111111"+suffix)
			if err := os.WriteFile(stale, []byte("keep"), 0o644); err != nil {
				t.Fatal(err)
			}
			logFile := filepath.Join(t.TempDir(), ".siso_tmp_dirs")
			if err := os.WriteFile(logFile, []byte(tc.content+dir+"\x00"), 0o644); err != nil {
				t.Fatal(err)
			}
			hfs, err := New(t.Context(), Option{TempDirsFile: logFile})
			if err != nil {
				t.Fatal(err)
			}
			defer hfs.Close(t.Context())
			if _, err := os.Lstat(stale); err != nil {
				t.Errorf("file should not be swept: err=%v", err)
			}
			if _, err := os.Lstat(logFile); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("logFile not removed: err=%v", err)
			}
		})
	}

	t.Run("missing_dir_skipped", func(t *testing.T) {
		dir := evalTempDir(t)
		missing := filepath.Join(dir, "gone")
		stale := filepath.Join(dir, ".1111111111111111"+suffix)
		if err := os.WriteFile(stale, []byte("stale"), 0o644); err != nil {
			t.Fatal(err)
		}
		logFile := filepath.Join(t.TempDir(), ".siso_tmp_dirs")
		if err := os.WriteFile(logFile, []byte("run="+runID+"\x00"+missing+"\x00"+dir+"\x00"), 0o644); err != nil {
			t.Fatal(err)
		}
		hfs, err := New(t.Context(), Option{TempDirsFile: logFile})
		if err != nil {
			t.Fatal(err)
		}
		defer hfs.Close(t.Context())
		if _, err := os.Lstat(stale); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("stale file not swept: err=%v", err)
		}
	})
}

func TestTmpDirs_CanceledStartupPreservesLog(t *testing.T) {
	const runID = "0123456789abcdef"
	suffix := "." + runID + tmpFileSuffix
	root := evalTempDir(t)
	stale := filepath.Join(root, ".1111111111111111"+suffix)
	if err := os.WriteFile(stale, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(t.TempDir(), ".siso_tmp_dirs")
	logData := []byte("run=" + runID + "\x00" + root + "\x00")
	if err := os.WriteFile(logFile, logData, 0o644); err != nil {
		t.Fatal(err)
	}

	cctx, cancel := context.WithCancel(t.Context())
	cancel()
	hfs1, err := New(cctx, Option{TempDirsFile: logFile})
	if err != nil {
		t.Fatal(err)
	}
	// Even if a flush runs later on hfs1 and it closes, the unswept log must remain intact.
	hfs1.tmpDirs.record(t.Context(), filepath.Join(root, "other"))
	if err := hfs1.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(stale); err != nil {
		t.Errorf("stale file swept despite canceled ctx: err=%v", err)
	}
	if got, err := os.ReadFile(logFile); err != nil || !bytes.Equal(got, logData) {
		t.Fatalf("logFile=%q, %v; want %q", got, err, logData)
	}

	hfs2, err := New(t.Context(), Option{TempDirsFile: logFile})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs2.Close(t.Context())
	if _, err := os.Lstat(stale); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("stale file not swept on retry: err=%v", err)
	}
	if _, err := os.Lstat(logFile); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("logFile still exists after retry sweep: err=%v", err)
	}
}

func TestTmpDirs_SymlinkAtLogPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privilege on windows")
	}
	const runID = "0123456789abcdef"
	dir := evalTempDir(t)
	stale := filepath.Join(dir, ".1111111111111111."+runID+tmpFileSuffix)
	if err := os.WriteFile(stale, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	target := filepath.Join(outside, "target")
	if err := os.WriteFile(target, []byte("run="+runID+"\x00"+dir+"\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(t.TempDir(), ".siso_tmp_dirs")
	if err := os.Symlink(target, logFile); err != nil {
		t.Fatal(err)
	}

	hfs, err := New(t.Context(), Option{TempDirsFile: logFile})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(t.Context())

	if _, err := os.Lstat(logFile); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("symlink logFile not removed: err=%v", err)
	}
	if _, err := os.Lstat(stale); err != nil {
		t.Errorf("symlinked log target was followed for sweep: err=%v", err)
	}
	if buf, err := os.ReadFile(target); err != nil || string(buf) != "run="+runID+"\x00"+dir+"\x00" {
		t.Errorf("target modified: %q, %v", buf, err)
	}

	// Re-plant a symlink right before openTempDirsFile writes.
	if err := os.Symlink(target, logFile); err != nil {
		t.Fatal(err)
	}
	f, err := openTempDirsFile(logFile)
	if err != nil {
		t.Fatalf("openTempDirsFile=%v", err)
	}
	if _, err := f.WriteString("fresh"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(logFile)
	if err != nil || !fi.Mode().IsRegular() {
		t.Errorf("logFile after openTempDirsFile: fi=%v, err=%v; want regular", fi, err)
	}
	if buf, err := os.ReadFile(target); err != nil || string(buf) != "run="+runID+"\x00"+dir+"\x00" {
		t.Errorf("target overwritten via symlink: %q, %v", buf, err)
	}
}

func TestTmpDirs_NewlineInDirPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("newlines are not valid in windows paths")
	}
	ctx := t.Context()
	root := evalTempDir(t)
	nlDir := filepath.Join(root, "line1\nline2")
	otherDir := filepath.Join(root, "line1")
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(t.TempDir(), ".siso_tmp_dirs")

	hfs1, err := New(ctx, Option{TempDirsFile: logFile})
	if err != nil {
		t.Fatal(err)
	}
	simulateCrashCleanup(t, hfs1)

	if err := hfs1.WriteFile(ctx, root, "line1\nline2/out", []byte("ok"), false, time.Unix(1000000000, 0), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := hfs1.Flush(ctx, root, []path.Path{"line1\nline2/out"}); err != nil {
		t.Fatal(err)
	}
	staleNL := filepath.Join(nlDir, ".1111111111111111"+hfs1.tmpDirs.suffix)
	staleOther := filepath.Join(otherDir, ".1111111111111111"+hfs1.tmpDirs.suffix)
	for _, p := range []string{staleNL, staleOther} {
		if err := os.WriteFile(p, []byte("tmp"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	hfs2, err := New(ctx, Option{TempDirsFile: logFile})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs2.Close(ctx)
	if _, err := os.Lstat(staleNL); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("stale file in newline dir not swept: err=%v", err)
	}
	if _, err := os.Lstat(staleOther); err != nil {
		t.Errorf("unrecorded dir %s should not be swept: err=%v", otherDir, err)
	}
}

func TestTmpDirs_LongBasenameAndReadDirSkip(t *testing.T) {
	ctx := t.Context()
	root := evalTempDir(t)
	logFile := filepath.Join(t.TempDir(), ".siso_tmp_dirs")
	// 250-byte UTF-8 basename (exceeded 255 bytes with the old .<base>.siso_tmp).
	base := strings.Repeat("a", 210) + "é" + strings.Repeat("b", 38)

	hfs, err := New(ctx, Option{TempDirsFile: logFile})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cerr := hfs.Close(ctx); cerr != nil {
			t.Errorf("Close=%v", cerr)
		}
	}()
	rel := path.Path("gen/" + base)
	if err := hfs.WriteFile(ctx, root, rel, []byte("payload"), false, time.Unix(1000000000, 0), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := hfs.Flush(ctx, root, []path.Path{rel}); err != nil {
		t.Fatalf("Flush=%v", err)
	}
	genDir := filepath.Join(root, "gen")
	assertNoTempFiles(t, genDir)

	if err := os.WriteFile(filepath.Join(genDir, ".0123456789abcdef"+hfs.tmpDirs.suffix), []byte("tmp"), 0o644); err != nil {
		t.Fatal(err)
	}
	entries, err := hfs.ReadDir(ctx, root, "gen")
	if err != nil {
		t.Fatalf("ReadDir=%v", err)
	}
	if len(entries) != 1 || entries[0].Name() != base {
		t.Errorf("ReadDir entries len=%d, want 1 (%q)", len(entries), base)
	}
}
