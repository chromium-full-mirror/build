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
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.chromium.org/build/siso/hashfs/osfs"
)

const tmpDirHeaderPrefix = "run="

// tmpDirLog records, once per directory, every directory in which flush creates
// a randomized temporary file during the current HashFS lifetime.
//
// Records are NUL-terminated (starting with "run=<16-hex>\x00") so paths with
// newlines or arbitrary bytes round-trip unambiguously and a trailing write
// truncated by a crash is ignored instead of matching a shorter prefix. The
// file is created lazily on the first temp-file flush and removed on close, so
// clean builds pay a single Lstat returning ENOENT at startup.
type tmpDirLog struct {
	path   string
	runID  string
	suffix string

	// seen holds directories already written to f. A directory is inserted
	// only after WriteString completes under mu, so a concurrent flush into
	// the same directory waits before creating its temp file.
	seen     sync.Map // string -> struct{}
	disabled atomic.Bool

	mu      sync.Mutex
	f       *os.File
	created bool
	closed  bool
}

func newTmpDirLog(ctx context.Context, path string) *tmpDirLog {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	swept := sweepTempDirs(ctx, path)
	runID := fmt.Sprintf("%016x", rand.Uint64())
	l := &tmpDirLog{
		path:   path,
		runID:  runID,
		suffix: "." + runID + tmpFileSuffix,
	}
	if !swept {
		// Preserve the existing un-swept log (e.g. startup sweep was canceled
		// or failed to read) so a subsequent run can finish cleaning it up.
		l.disabled.Store(true)
	}
	return l
}

func (l *tmpDirLog) record(ctx context.Context, dir string) {
	if l == nil || l.disabled.Load() || dir == "" {
		return
	}
	dir = filepath.Clean(dir)
	if !filepath.IsAbs(dir) {
		abs, err := filepath.Abs(dir)
		if err != nil {
			slog.WarnContext(ctx, "tmp dirs abs failed", "dir", dir, "err", err)
			return
		}
		dir = abs
	}
	if strings.IndexByte(dir, 0) >= 0 {
		return
	}
	if _, ok := l.seen.Load(dir); ok {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || l.disabled.Load() {
		return
	}
	if _, ok := l.seen.Load(dir); ok {
		return
	}
	var payload string
	if l.f == nil {
		f, err := openTempDirsFile(l.path)
		if err != nil {
			slog.WarnContext(ctx, "tmp dirs create failed", "path", l.path, "err", err)
			l.disabled.Store(true)
			return
		}
		l.f = f
		l.created = true
		payload = tmpDirHeaderPrefix + l.runID + "\x00" + dir + "\x00"
	} else {
		payload = dir + "\x00"
	}
	if _, err := io.WriteString(l.f, payload); err != nil {
		slog.WarnContext(ctx, "tmp dirs write failed", "path", l.path, "err", err)
		_ = l.f.Close()
		l.f = nil
		l.disabled.Store(true)
		return
	}
	l.seen.Store(dir, struct{}{})
}

func (l *tmpDirLog) close(ctx context.Context) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return
	}
	l.closed = true
	l.disabled.Store(true)
	if l.f != nil {
		if err := l.f.Close(); err != nil {
			slog.WarnContext(ctx, "tmp dirs close failed", "path", l.path, "err", err)
		}
		l.f = nil
	}
	if l.created {
		if err := os.Remove(l.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.WarnContext(ctx, "tmp dirs remove failed", "path", l.path, "err", err)
		}
	}
}

func openTempDirsFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, fs.ErrExist) {
		if rerr := os.Remove(path); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			return nil, err
		}
		f, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	}
	return f, err
}

func sweepTempDirs(ctx context.Context, path string) bool {
	started := time.Now()
	data, ok, err := readRegularTempDirsFile(ctx, path)
	if err != nil {
		slog.WarnContext(ctx, "sweep tmp dirs read failed", "path", path, "err", err)
		return false
	}
	if !ok {
		return true
	}
	removeLog := func() {
		if rerr := os.Remove(path); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			slog.WarnContext(ctx, "sweep tmp dirs remove failed", "path", path, "err", rerr)
		}
	}
	parts := bytes.Split(data, []byte{0})
	if len(parts) < 2 {
		slog.InfoContext(ctx, "sweep tmp dirs incomplete header, removing", "path", path)
		removeLog()
		return true
	}
	runID, ok := strings.CutPrefix(string(parts[0]), tmpDirHeaderPrefix)
	if !ok || !osfs.IsTempRandHex(runID) {
		slog.WarnContext(ctx, "sweep tmp dirs invalid header, removing", "path", path)
		removeLog()
		return true
	}
	// Ignore parts[len(parts)-1] (after the last NUL) so a record truncated by
	// a crash is never interpreted as a shorter directory path.
	var dirs []string
	seen := make(map[string]struct{}, len(parts)-2)
	for _, raw := range parts[1 : len(parts)-1] {
		if len(raw) == 0 {
			continue
		}
		d := filepath.Clean(string(raw))
		if _, dup := seen[d]; dup {
			continue
		}
		seen[d] = struct{}{}
		dirs = append(dirs, d)
	}
	suffix := "." + runID + tmpFileSuffix
	var removed atomic.Int64
	if len(dirs) > 0 {
		var wg sync.WaitGroup
		sem := make(chan struct{}, min(len(dirs), max(runtime.GOMAXPROCS(0)*2, 4)))
		for _, dir := range dirs {
			if ctx.Err() != nil {
				break
			}
			sem <- struct{}{}
			wg.Go(func() {
				defer func() { <-sem }()
				if ctx.Err() != nil {
					return
				}
				removed.Add(sweepTempDir(ctx, dir, suffix))
			})
		}
		wg.Wait()
	}
	slog.InfoContext(ctx, "sweep tmp dirs removed stale files", "removed", removed.Load(), "dirs", len(dirs), "elapsed", time.Since(started))
	if ctx.Err() != nil {
		return false
	}
	removeLog()
	return true
}

func readRegularTempDirsFile(ctx context.Context, path string) ([]byte, bool, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if !fi.Mode().IsRegular() {
		slog.WarnContext(ctx, "sweep tmp dirs not a regular file, removing", "path", path, "mode", fi.Mode())
		if rerr := os.Remove(path); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			slog.WarnContext(ctx, "sweep tmp dirs remove failed", "path", path, "err", rerr)
		}
		return nil, false, nil
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer f.Close()
	ffi, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	if !os.SameFile(fi, ffi) {
		slog.WarnContext(ctx, "sweep tmp dirs changed before open, skipping", "path", path)
		return nil, false, nil
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

func sweepTempDir(ctx context.Context, dir, suffix string) int64 {
	f, err := os.Open(dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.WarnContext(ctx, "sweep tmp dir open failed", "dir", dir, "err", err)
		}
		return 0
	}
	names, err := f.Readdirnames(-1)
	_ = f.Close()
	if err != nil {
		slog.WarnContext(ctx, "sweep tmp dir readdirnames failed", "dir", dir, "err", err)
		return 0
	}
	var removed int64
	for _, name := range names {
		if !osfs.IsTempFileName(name, suffix) {
			continue
		}
		p := filepath.Join(dir, name)
		fi, err := os.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if err := os.Remove(p); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				slog.WarnContext(ctx, "sweep tmp file remove failed", "path", p, "err", err)
			}
			continue
		}
		removed++
	}
	return removed
}
