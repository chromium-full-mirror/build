// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/hashfs/osfs"
	"go.chromium.org/build/siso/o11y/monitoring"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/retry"
)

// tmpFileSuffix is appended to temporary files created during flush so
// updateDir skips them when scanning a directory.
const tmpFileSuffix = ".siso_tmp"

// entry represents a file, directory, or symlink in hashfs.
//
// The type of entry is determined by the following invariants:
//   - directory: directory is not nil. target must be "" and d must be zero.
//   - symlink: target is not "". directory must be nil and d must be zero.
//   - file: directory is nil and target is "". d may be zero
//     (if digest has not been calculated yet).
type entry struct {
	// Immutable once stored in a directory map (lready's channel reference is
	// immutable; channel operations synchronize flush state).
	//
	// lready represents whether it is ready to use local file.
	// true - need to download contents.
	// block - download is in progress.
	// closed/false - file is already downloaded.
	lready chan bool

	size int64
	mode fs.FileMode

	// cmdhash is hash of command lines that generated this file.
	// e.g. hash('touch output.stamp')
	cmdhash []byte

	// edgehash is hash of inputs/outputs paths that generated this file.
	edgehash []byte

	// digest of action that generated this file.
	action digest.Digest

	// local indicates the file is generated locally.
	local bool
	// inPlace allows flushing buf by creating the file in place,
	// without a temp file and rename, when it doesn't exist on disk.
	// Set by WriteFileInPlace.
	inPlace bool
	// isChanged indicates the file is changed in the session.
	isChanged bool
	// diskProbe indicates this entry was created by a read-only local-disk
	// probe (storeProbe), as opposed to an explicit mutation (Update,
	// Remove, etc.).
	diskProbe bool

	target string // symlink.

	src blob.Source // never changes once e is stored; see getErr.
	buf []byte      // from WriteFile.

	directory *directory

	// Atomic fields.
	entryErrLogged atomic.Bool
	unreferenced   atomic.Bool // created by updateDir and not yet referenced
	// metaState publishes ready immutable match metadata (0=not ready/err,
	// 1=ready non-exec file, 2=ready exec file, 3=ready dir, 4=ready
	// symlink). Once non-zero, d, err, target, and mode's executable bit
	// never change on this entry, and directory is fixed before the entry
	// is visible in a parent dirTable.
	metaState atomic.Uint32

	// mu guards err (when src != nil), mtime, mtimeUpdated, updatedTime,
	// isMissingChecked, d, and dch.
	mu  sync.RWMutex
	err error
	// mtime of entry in hashfs.
	mtime        time.Time
	mtimeUpdated bool
	// updatedTime is timestamp when the file has been updated
	// by Update or UpdateFromLocal.
	// need to distinguish from mtime for restat=1.
	// updatedTime should be equal or newer than mtime.
	updatedTime time.Time
	// isMissingChecked indicates the file is checked in ForgetMissings.
	isMissingChecked bool

	d   digest.Digest
	dch chan struct{} // wait for digest computation
}

const (
	metaReadyFile     uint32 = 1
	metaReadyFileExec uint32 = 2
	metaReadyDir      uint32 = 3
	metaReadySymlink  uint32 = 4
)

// publishMetaState sets metaState before e is published into a directory.
func (e *entry) publishMetaState() {
	var state uint32
	if e.err == nil {
		switch {
		case e.target != "":
			state = metaReadySymlink
		case e.directory != nil:
			if e.d.IsZero() {
				state = metaReadyDir
			}
		case !e.d.IsZero():
			if e.mode&0111 != 0 {
				state = metaReadyFileExec
			} else {
				state = metaReadyFile
			}
		}
	}
	e.metaState.Store(state)
}

// publishFileReadyLocked transitions metaState from 0 to ready file under e.mu.
func (e *entry) publishFileReadyLocked() {
	if e.err != nil || e.target != "" || e.directory != nil || e.d.IsZero() {
		return
	}
	if e.mode&0111 != 0 {
		e.metaState.Store(metaReadyFileExec)
	} else {
		e.metaState.Store(metaReadyFile)
	}
}

// clone returns a shallow copy of e with a fresh mutex and cleared dch/unreferenced.
func (e *entry) clone() *entry {
	e.mu.RLock()
	ne := &entry{
		lready:           e.lready,
		size:             e.size,
		mode:             e.mode,
		cmdhash:          e.cmdhash,
		edgehash:         e.edgehash,
		action:           e.action,
		local:            e.local,
		inPlace:          e.inPlace,
		isMissingChecked: e.isMissingChecked,
		target:           e.target,
		src:              e.src,
		buf:              e.buf,
		directory:        e.directory,
		err:              e.err,
		mtime:            e.mtime,
		mtimeUpdated:     e.mtimeUpdated,
		updatedTime:      e.updatedTime,
		isChanged:        e.isChanged,
		diskProbe:        e.diskProbe,
		d:                e.d,
	}
	e.mu.RUnlock()
	ne.publishMetaState()
	return ne
}

func newLocalEntry() *entry {
	e := &entry{}
	e.initLocalReady(true)
	return e
}

func (e *entry) initLocalReady(ready bool) {
	if ready {
		lready := make(chan bool)
		close(lready)
		e.lready = lready
		return
	}
	lready := make(chan bool, 1)
	lready <- true
	e.lready = lready
}

func (e *entry) isLocalReady() bool {
	if e.lready == nil {
		return false
	}
	select {
	case need, ok := <-e.lready:
		if !ok {
			return true
		}
		// Put the cap-1 flush token back. Only the holder of this token can
		// enter flush and close e.lready, so this send cannot block or hit a
		// closed channel.
		e.lready <- need
		return false
	default:
		return false
	}
}

func (e *entry) String() string {
	if err := e.getErr(); err != nil {
		return fmt.Sprintf("err:%v", err)
	}
	return fmt.Sprintf("size:%d mode:%s mtime:%s", e.size, e.mode, e.getMtime())
}

var errNotRegular = errors.New("unexpected filetype not regular")

func (e *entry) init(ctx context.Context, fname string, executables map[path.Path]bool, osfs *osfs.OSFS) {
	fi, err := osfs.Lstat(ctx, fname)
	if errors.Is(err, fs.ErrNotExist) {
		if slog.Default().Enabled(ctx, slog.LevelDebug) {
			slog.LogAttrs(ctx, slog.LevelDebug, "not exist", slog.String("path", fname))
		}
		e.err = err
		return
	}
	if err != nil {
		slog.WarnContext(ctx, "failed to lstat", "path", fname, "err", err)
		e.err = err
		return
	}
	err = waitUntilModTime(ctx, fname, fi.ModTime())
	if err != nil {
		e.err = err
		return
	}
	switch {
	case fi.IsDir():
		if slog.Default().Enabled(ctx, slog.LevelDebug) {
			slog.LogAttrs(ctx, slog.LevelDebug, "tree entry is dir", slog.String("path", fname))
		}
		e.directory = &directory{}
		e.mode = 0644 | fs.ModeDir
		e.metaState.Store(metaReadyDir)
	case fi.Mode().Type() == fs.ModeSymlink:
		e.mode = 0644 | fs.ModeSymlink
		e.target, err = osfs.Readlink(ctx, fname)
		if err != nil {
			e.err = err
		} else if e.target != "" {
			e.metaState.Store(metaReadySymlink)
		}
		if slog.Default().Enabled(ctx, slog.LevelDebug) {
			slog.LogAttrs(ctx, slog.LevelDebug, "tree entry symlink",
				slog.String("path", fname),
				slog.String("target", e.target),
				slog.Any("err", e.err))
		}
	case fi.Mode().IsRegular():
		e.mode = 0644
		if isExecutable(fi, fname, executables) {
			e.mode |= 0111
		}
		e.size = fi.Size()
		e.src = osfs.FileSource(fname, fi.Size())
	default:
		// e.g. fifo in chromiumos build tree?
		// /build/amd64-generic/tmp/portage/chromeos-base/chromeos-chrome-139.0.7206.0_rc-r1/.ipc/in: unknown filetype prwxrwx---
		e.err = fmt.Errorf("entry %s: %s: %w", fname, fi.Mode(), errNotRegular)
		slog.WarnContext(ctx, "tree entry unknown filetype", "path", fname, "mode", fi.Mode())
		return
	}
	if e.mtime.Before(fi.ModTime()) {
		e.mtime = fi.ModTime()
	}
	if e.updatedTime.Before(e.mtime) {
		e.updatedTime = e.mtime
	}
}

func (e *entry) compute(ctx context.Context, fn digest.Function, fname string) error {
	return e.computeWith(ctx, fn, fname, false)
}

func (e *entry) computeWith(ctx context.Context, fn digest.Function, fname string, skipFSDigest bool) error {
	// Fast path: already done, errored, or nothing to compute.
	e.mu.Lock()
	if e.err != nil {
		err := e.err
		e.mu.Unlock()
		return err
	}
	if !e.d.IsZero() || e.src == nil {
		e.mu.Unlock()
		return nil
	}
	e.markReferenced()
	dch := e.dch
	if dch == nil {
		// We're the first caller: claim the computation.
		dch = make(chan struct{})
		e.dch = dch
		src := e.src
		if skipFSDigest {
			if lsrc, ok := src.(blob.LocalFileSource); ok {
				src = localOnlySource{lsrc}
			}
		}
		e.mu.Unlock()

		// Run in a goroutine so callers can bail on context cancellation
		// without blocking on disk I/O. Detach from the first caller's
		// cancellation so a canceled caller does not poison e.err with
		// context.Canceled or fail concurrent/subsequent waiters.
		dctx := context.WithoutCancel(ctx)
		go func() {
			data, err := localDigest(dctx, fn, src, fname)
			e.mu.Lock()
			switch {
			case !e.d.IsZero():
				// ReadFile has set it meanwhile.
			case err != nil:
				e.err = err
			default:
				e.d = data.Digest()
				e.publishFileReadyLocked()
			}
			e.entryErrLogged.Store(false)
			close(dch)
			e.mu.Unlock()
		}()
	} else {
		e.mu.Unlock()
	}

	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-dch:
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.err
}

func (e *entry) digest() (d digest.Digest) {
	if e.metaState.Load() != 0 {
		d = e.d
	} else {
		d, _ = e.digestAndErrSlow()
	}
	return
}

// digestAndErr returns e.d and e.err. Once e is stored, only digest
// computations change them, only for an entry with a src, and neither
// after metaState becomes non-zero (which is only set when e.err == nil).
// Steps share many inputs, so digestAndErr reads them without the lock
// once published, which keeps the lock's cache line from bouncing
// between CPUs.
func (e *entry) digestAndErr() (d digest.Digest, err error) {
	if e.metaState.Load() != 0 {
		d = e.d
	} else {
		d, err = e.digestAndErrSlow()
	}
	return
}

// digestAndErrSlow returns e.d and e.err when metaState is 0 (either an
// entry without a src such as a negative entry, or a regular file whose
// digest has not yet been published).
func (e *entry) digestAndErrSlow() (digest.Digest, error) {
	if e.src == nil {
		return e.d, e.err
	}
	e.mu.RLock()
	d, err := e.d, e.err
	e.mu.RUnlock()
	return d, err
}

// getErr returns e.err. This relies on src never changing after e is
// stored and metaState being non-zero only when e.err == nil.
func (e *entry) getErr() (err error) {
	if e.metaState.Load() == 0 {
		_, err = e.digestAndErrSlow()
	}
	return
}

func (e *entry) setUnreferenced() {
	e.unreferenced.Store(true)
}

func (e *entry) isUnreferenced() bool {
	return e.unreferenced.Load()
}

func (e *entry) markReferenced() bool {
	if !e.unreferenced.Load() {
		return false
	}
	return e.unreferenced.Swap(false)
}

// isMemOnly reports whether the file's content exists in memory only
// (not yet flushed to local disk and not yet confirmed persisted in CAS).
func (e *entry) isMemOnly() bool {
	return len(e.buf) > 0 && e.local && !e.isLocalReady()
}

func (e *entry) getMtime() time.Time {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.mtime
}

func (e *entry) getUpdatedTime() time.Time {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.updatedTime
}

func isNotExistOrNotDir(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

func (e *entry) updateDir(ctx context.Context, hfs *HashFS, dname, origDname string, preserveGenerated bool) []string {
	dname, origDname = trimTrailingSlash(dname), trimTrailingSlash(origDname)
	dir := e.directory
	dir.updateMu.Lock()
	defer dir.updateMu.Unlock()
	defer e.entryErrLogged.Store(false)
	markAbsent := func() {
		if !e.isLocalDir() {
			return
		}
		if hfs.markDirAbsent(ctx, path.Path(dname), dir, preserveGenerated) {
			hfs.invalidateDirInputCachePair(path.Path(dname), path.Path(origDname))
		}
	}
	osDname := osPathFromSlashPrefix(dname)
	lfi, err := hfs.OS.Lstat(ctx, osDname)
	if err != nil || !lfi.IsDir() {
		if isMissingDirOnDisk(lfi, err) {
			markAbsent()
		} else {
			slog.WarnContext(ctx, "updateDir lstat failed", "dir", dname, "err", err)
		}
		return nil
	}
	d, err := os.Open(osDname)
	if err != nil {
		if isNotExistOrNotDir(err) {
			markAbsent()
		} else {
			slog.WarnContext(ctx, "updateDir open failed", "dir", dname, "err", err)
		}
		return nil
	}
	defer d.Close()
	fi, err := d.Stat()
	if err != nil {
		slog.WarnContext(ctx, "updateDir stat failed", "dir", dname, "err", err)
		return nil
	}
	if !fi.IsDir() {
		slog.WarnContext(ctx, "updateDir is not dir", "dir", dname)
		markAbsent()
		return nil
	}
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	prevMtime, epoch := dir.getMtimeAndEpoch()
	if fi.ModTime().Equal(prevMtime) && dir.bumpGenIfPresent() {
		if hfs.hasAbsentTracking() {
			hfs.clearAbsentAncestorsResolved(path.Path(dname), path.Path(origDname))
		}
		if debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "updateDir up-to-date",
				slog.String("dir", dname),
				slog.Time("mtime", e.getMtime()))
		}
		return nil
	}
	if dir.recordPresent() {
		hfs.invalidateDirInputCachePair(path.Path(dname), path.Path(origDname))
	}
	hfs.clearAbsentAncestorsResolved(path.Path(dname), path.Path(origDname))
	var started time.Time
	if debug {
		started = time.Now()
	}
	names, err := d.Readdirnames(-1)
	if err != nil {
		slog.WarnContext(ctx, "updateDir readdirnames failed", "dir", dname, "err", err)
		return nil
	}
	childOpts := statOpts{inReaddir: true, preserveGenerated: preserveGenerated}
	if origDname != "" && origDname != dname {
		childOpts.origRoot = origDname
	}
	if hfs.OnCog() {
		var wg sync.WaitGroup
		for _, name := range names {
			// don't scan temporary file by readdir.
			// it may cause race on windows.
			// b/294318963 b/381947692
			if strings.HasSuffix(name, ".tmp") || strings.HasPrefix(name, ".tempfile.") || strings.HasSuffix(name, tmpFileSuffix) {
				continue
			}
			if hfs.opt.Ignore(ctx, filepath.Join(dname, name)) {
				continue
			}
			wg.Go(func() {
				// update entry in e.directory.
				_, err := hfs.stat(ctx, dname, path.Path(name), childOpts)
				if err != nil {
					slog.WarnContext(ctx, "updateDir stat failed", "name", name, "err", err)
				}
			})
		}
		wg.Wait()
	} else {
		for _, name := range names {
			// don't scan temporary file by readdir.
			// it may cause race on windows.
			// b/294318963 b/381947692
			if strings.HasSuffix(name, ".tmp") || strings.HasPrefix(name, ".tempfile.") || strings.HasSuffix(name, tmpFileSuffix) {
				continue
			}
			if hfs.opt.Ignore(ctx, filepath.Join(dname, name)) {
				continue
			}
			// update entry in e.directory.
			_, err := hfs.stat(ctx, dname, path.Path(name), childOpts)
			if err != nil {
				slog.WarnContext(ctx, "updateDir stat failed", "name", name, "err", err)
			}
		}
	}
	var present map[string]struct{}
	for _, c := range dir.children() {
		name, ee := c.name, c.e
		if !ee.isLocalDir() || (ee.directory.isAbsentOnDisk() && !ee.directory.hasPrunableLocalEntries(preserveGenerated)) {
			continue
		}
		if present == nil {
			present = make(map[string]struct{}, len(names))
			for _, n := range names {
				present[n] = struct{}{}
			}
		}
		if _, ok := present[name]; ok {
			continue
		}
		child := path.Path(dname).Join(name)
		if hfs.markDirAbsent(ctx, child, ee.directory, preserveGenerated) {
			var origChild path.Path
			if origDname != "" && origDname != dname {
				origChild = path.Path(origDname).Join(name)
			}
			hfs.invalidateDirInputCachePair(child, origChild)
		}
	}
	dirMtime := fi.ModTime()
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "updateDir mtime",
			slog.String("dir", dname),
			slog.Int("entries", len(names)),
			slog.Time("old_mtime", prevMtime),
			slog.Time("new_mtime", dirMtime),
			slog.Duration("elapsed", time.Since(started)))
	}
	if dir.setMtimeIfEpoch(epoch, dirMtime) {
		// if local dir is updated after hashfs update, update hashfs mtime.
		e.mu.Lock()
		if e.mtime.Before(dirMtime) {
			e.mtime = dirMtime
		}
		e.mu.Unlock()
	}
	return names
}

// getDir returns directory of entry.
func (e *entry) getDir() *directory {
	if e == nil {
		return nil
	}
	return e.directory
}

// isBuildWithoutBytes reports whether e is a remote output living in CAS.
func (e *entry) isBuildWithoutBytes() bool {
	if e == nil {
		return false
	}
	return !e.local && len(e.cmdhash) > 0 && !e.action.IsZero()
}

// isProtectedOutput reports whether e is a pending remote output or a
// build-without-bytes directory that must not be pruned when missing on disk.
func (e *entry) isProtectedOutput() bool {
	if e == nil {
		return false
	}
	return (e.isDirectory() && e.isBuildWithoutBytes()) || !e.isLocalReady()
}

func (e *entry) isLocalDir() bool {
	return e.getDir() != nil && !e.isProtectedOutput()
}

func (e *entry) isAbsentOnDisk() bool {
	d := e.getDir()
	return d != nil && d.isAbsentOnDisk() && !e.isProtectedOutput()
}

// isAbsentDir reports whether e is an empty anchored directory missing on disk.
func (e *entry) isAbsentDir() bool {
	return e.isAbsentOnDisk() && !e.directory.hasLiveEntries()
}

// isGenerated reports whether this entry is owned by a build step.
func (e *entry) isGenerated() bool {
	if e == nil {
		return false
	}
	return len(e.cmdhash) > 0 || len(e.edgehash) > 0 || !e.action.IsZero() || e.isChanged
}

// applyUpdateMetadata sets the metadata fields from an UpdateEntry.
// Does not set e.mode.
//
// Caller must ensure e is not yet published (e.g. newly created or cloned entry).
func (e *entry) applyUpdateMetadata(ent UpdateEntry) {
	e.mtime = ent.ModTime
	e.cmdhash = ent.CmdHash
	e.edgehash = ent.EdgeHash
	e.action = ent.Action
	e.local = ent.IsLocal
	e.updatedTime = ent.UpdatedTime
	e.isChanged = ent.IsChanged
	e.diskProbe = false
	e.entryErrLogged.Store(false)
}

// isDirectory returns whether the entry is a directory.
func (e *entry) isDirectory() bool {
	return e.directory != nil
}

// isSymlink returns whether the entry is a symlink.
func (e *entry) isSymlink() bool {
	return e.target != ""
}

func (e *entry) flush(ctx context.Context, fname string, osfs *osfs.OSFS, tmpSuffix string, timeout time.Duration, onFlushed func()) (retErr error) {
	defer func() {
		if retErr != nil {
			// flush failed, so may need to flush again.
			slog.WarnContext(ctx, "failed to flush", "path", fname, "err", retErr)
			select {
			case e.lready <- true:
			default:
			}
			return
		}
		if onFlushed != nil {
			onFlushed()
		}
		// flush successfully completed.
		close(e.lready)
	}()

	err := e.getErr()
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return e.flushRemove(ctx, fname, osfs)
	case e.isDirectory():
		return e.flushDir(ctx, fname, osfs)
	case e.isSymlink():
		return e.flushSymlink(ctx, fname, osfs)
	default:
		return e.flushRegularFile(ctx, fname, osfs, tmpSuffix, timeout)
	}
}

// flushRemove removes a file from disk. Removal is safe even while a digest
// read holds the file open: openRead shares FILE_SHARE_DELETE on Windows.
func (e *entry) flushRemove(ctx context.Context, fname string, osfs *osfs.OSFS) error {
	err := osfs.Remove(ctx, fname)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.InfoContext(ctx, "flush remove", "path", fname, "err", err)
		return err
	}
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.LogAttrs(ctx, slog.LevelDebug, "flush remove",
			slog.String("path", fname),
			slog.Any("err", err))
	}
	return nil
}

// removeStaleForFlush removes an on-disk entry whose type no longer matches
// the recorded output. RemoveAll, not Remove: it may be a non-empty directory.
func removeStaleForFlush(ctx context.Context, fname, desc string, osfs *osfs.OSFS) error {
	slog.WarnContext(ctx, "removing stale entry for flush", "path", fname, "kind", desc)
	if err := osfs.RemoveAll(ctx, fname); err != nil {
		return fmt.Errorf("flush %s: remove stale %s: %w", fname, desc, err)
	}
	return nil
}

// staleAncestorMu serializes stale-ancestor removal across concurrent
// flushes. Two outputs below the same stale file must not both act on their
// own Lstat: one would recreate the directory and materialize its output,
// and the other would then RemoveAll that directory (with the sibling's
// fresh output inside) based on its stale view.
var staleAncestorMu sync.Mutex

// mkdirAllForFlush ensures dir exists for an output being flushed below it,
// removing a stale non-directory ancestor: the recorded entry proves every
// component must be a directory, so anything else on the path is a leftover
// from a previous build. A symlink that resolves to a directory is a valid
// component and is kept.
func mkdirAllForFlush(ctx context.Context, dir string, osfs *osfs.OSFS) error {
	err := osfs.MkdirAll(ctx, dir, 0755)
	if err == nil {
		return nil
	}
	staleAncestorMu.Lock()
	defer staleAncestorMu.Unlock()
	// A concurrent flush may have removed the stale ancestor while we waited
	// for the lock; the walk below then acts on the current on-disk state.
	if merr := osfs.MkdirAll(ctx, dir, 0755); merr == nil {
		return nil
	}
	// Walk up to the first existing component. At most one non-directory can
	// exist on the path (nothing can exist below it), so one removal is
	// enough.
	for p := dir; ; {
		fi, lerr := osfs.Lstat(ctx, p)
		if lerr != nil {
			// The component doesn't exist or is unreachable below a
			// non-directory ancestor (ENOTDIR); keep walking up.
			parent := filepath.Dir(p)
			if parent == p {
				return err
			}
			p = parent
			continue
		}
		if fi.IsDir() {
			// MkdirAll failed for some other reason.
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			sfi, serr := os.Stat(p)
			if serr == nil && sfi.IsDir() {
				// A symlink to a directory is a valid component, not what
				// made MkdirAll fail.
				return err
			}
			// A symlink is stale only on positive proof: it resolves to a
			// non-directory, or it is dangling (ENOENT/ENOTDIR). One with an
			// unstatable target (EACCES, EIO, ...) may be intentional;
			// removing it would divert outputs from the symlink's target.
			if serr != nil && !errors.Is(serr, fs.ErrNotExist) && !errors.Is(serr, syscall.ENOTDIR) {
				return serr
			}
		}
		if rerr := removeStaleForFlush(ctx, p, "a non-directory ancestor", osfs); rerr != nil {
			return rerr
		}
		return osfs.MkdirAll(ctx, dir, 0755)
	}
}

func ensureDirForFlush(ctx context.Context, fname string, osfs *osfs.OSFS) error {
	if fi, err := osfs.Lstat(ctx, fname); err == nil && fi.IsDir() {
		return nil
	}
	staleAncestorMu.Lock()
	if fi, err := osfs.Lstat(ctx, fname); err == nil {
		if fi.IsDir() {
			staleAncestorMu.Unlock()
			return nil
		}
		if rerr := removeStaleForFlush(ctx, fname, "a non-directory", osfs); rerr != nil {
			staleAncestorMu.Unlock()
			return rerr
		}
	}
	err := osfs.MkdirAll(ctx, fname, 0755)
	staleAncestorMu.Unlock()
	if err == nil {
		return nil
	}
	return mkdirAllForFlush(ctx, fname, osfs)
}

// flushDir ensures a directory exists on disk with the correct mtime.
func (e *entry) flushDir(ctx context.Context, fname string, osfs *osfs.OSFS) error {
	mtime := e.getMtime()
	fi, err := osfs.Lstat(ctx, fname)
	if err == nil && fi.IsDir() && fi.ModTime().Equal(mtime) {
		e.directory.recordPresent()
		if slog.Default().Enabled(ctx, slog.LevelDebug) {
			slog.LogAttrs(ctx, slog.LevelDebug, "flush dir already exists",
				slog.String("path", fname))
		}
		return nil
	}
	err = ensureDirForFlush(ctx, fname, osfs)
	if err != nil {
		slog.InfoContext(ctx, "flush dir", "path", fname, "err", err)
	} else {
		err = osfs.Chtimes(ctx, fname, time.Time{}, mtime)
		if err != nil {
			slog.InfoContext(ctx, "flush dir chtime", "path", fname, "mtime", mtime, "err", err)
		} else {
			if slog.Default().Enabled(ctx, slog.LevelDebug) {
				slog.LogAttrs(ctx, slog.LevelDebug, "flush dir chtime",
					slog.String("path", fname),
					slog.Time("mtime", mtime))
			}
			e.directory.recordPresent()
		}
	}
	return err
}

// flushSymlink ensures a symlink exists on disk pointing to the correct target.
func (e *entry) flushSymlink(ctx context.Context, fname string, osfs *osfs.OSFS) error {
	target, err := osfs.Readlink(ctx, fname)
	if err == nil && e.target == target {
		return nil
	}
	// Clear whatever occupies the path before creating the symlink, outside
	// e.mu so readers of the entry aren't blocked behind a slow tree removal.
	// Probe with Lstat rather than keying on the Symlink error: on Windows a
	// directory in the way fails with ERROR_ACCESS_DENIED, not ErrExist.
	if _, lerr := osfs.Lstat(ctx, fname); lerr == nil {
		if rerr := removeStaleForFlush(ctx, fname, "a stale entry", osfs); rerr != nil {
			return rerr
		}
	} else {
		// needed for SISO_EXPERIMENTS=disable-ensure-output-dirs,
		// since the parent directory of symlink may not exist yet
		// and symlink below would fail.
		err = mkdirAllForFlush(ctx, filepath.Dir(fname), osfs)
		if err != nil {
			slog.WarnContext(ctx, "flush symlink mkdir failed", "path", fname, "err", err)
			return fmt.Errorf("failed to create directory for %s: %w", fname, err)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	err = osfs.Symlink(ctx, e.target, fname)
	if errors.Is(err, fs.ErrExist) {
		// The path appeared between the Lstat probe and the Symlink (an
		// external writer racing the flush); clear it and retry once.
		if rerr := removeStaleForFlush(ctx, fname, "a raced entry", osfs); rerr != nil {
			return rerr
		}
		err = osfs.Symlink(ctx, e.target, fname)
	}
	if err != nil {
		slog.InfoContext(ctx, "flush symlink", "path", fname, "target", e.target, "err", err)
	} else if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.LogAttrs(ctx, slog.LevelDebug, "flush symlink",
			slog.String("path", fname),
			slog.String("target", e.target))
	}
	// don't change mtimes. it fails if target doesn't exist.
	return err
}

// flushRegularFile writes a regular file to disk from its data source,
// handling hardlinks, clonefile optimization, and mtime updates.
func (e *entry) flushRegularFile(ctx context.Context, fname string, osfs *osfs.OSFS, tmpSuffix string, timeout time.Duration) error {
	started := time.Now()
	mtime := e.getMtime()

	var removeReason string
	fi, err := osfs.Lstat(ctx, fname)
	if err == nil && fi.IsDir() {
		// A stale directory from a previous build is in the way; remove
		// the tree and treat the path as absent.
		if rerr := removeStaleForFlush(ctx, fname, "a directory", osfs); rerr != nil {
			return rerr
		}
		fi, err = nil, fs.ErrNotExist
	}
	if err == nil {
		if e.matchesFileInfo(fi) {
			// TODO: check hash, mode?
			if slog.Default().Enabled(ctx, slog.LevelDebug) {
				slog.LogAttrs(ctx, slog.LevelDebug, "flush already exists", slog.String("path", fname))
			}
			return nil
		}
		removeReason = flushRemoveReason(fi)
		if removeReason == "" {
			if skip, err := e.flushSkipMatchingDigest(ctx, fname, fi, osfs); skip {
				return err
			}
			if !isWritable(fi) {
				// need to be writable. otherwise os.WriteFile fails with permission denied.
				err = osfs.Chmod(ctx, fname, fi.Mode()|0200)
				slog.WarnContext(ctx, "flush file not writable", "path", fname, "mode", fi.Mode(), "err", err)
			}
		}
	}

	err = mkdirAllForFlush(ctx, filepath.Dir(fname), osfs)
	if err != nil {
		slog.WarnContext(ctx, "flush mkdir failed", "path", fname, "err", err)
		return fmt.Errorf("failed to create directory for %s: %w", fname, err)
	}

	d := e.digest()
	removeBeforeWrite := func() {
		if removeReason != "" {
			if err := osfs.Remove(ctx, fname); err != nil {
				slog.WarnContext(ctx, "flush remove failed", "path", fname, "reason", removeReason, "err", err)
			} else if slog.Default().Enabled(ctx, slog.LevelDebug) {
				slog.LogAttrs(ctx, slog.LevelDebug, "flush remove",
					slog.String("path", fname),
					slog.String("reason", removeReason))
			}
		}
	}
	switch {
	case d.SizeBytes == 0:
		removeBeforeWrite()
		if slog.Default().Enabled(ctx, slog.LevelDebug) {
			slog.LogAttrs(ctx, slog.LevelDebug, "flush empty file", slog.String("path", fname))
		}
		err = osfs.WriteFile(ctx, fname, nil, 0644)
	case len(e.buf) > 0:
		err = e.flushBuf(ctx, fname, osfs, tmpSuffix, removeReason)
	case d.IsZero():
		return fmt.Errorf("no data: retrieve %s: ", fname)
	case removeReason == "" && e.isSourceFile(osfs, fname):
		// Source is the target and the file is a regular file (not a hard
		// link), so just fix permissions.
		err = osfs.Chmod(ctx, fname, e.mode)
	default:
		err = e.flushWrite(ctx, fname, osfs, tmpSuffix, started, timeout, removeReason)
	}
	if err != nil {
		return err
	}
	return osfs.Chtimes(ctx, fname, time.Time{}, mtime)
}

// isWritable reports whether the file has owner write permission.
func isWritable(fi os.FileInfo) bool {
	return fi.Mode()&0200 != 0
}

// matchesFileInfo reports whether fi is a regular file with the same size and
// mtime as the entry. The type check rejects a stale symlink whose
// link-string length and mtime coincide with the recorded file.
func (e *entry) matchesFileInfo(fi os.FileInfo) bool {
	return fi.Mode().IsRegular() && fi.Size() == e.digest().SizeBytes && fi.ModTime().Equal(e.getMtime())
}

// flushSkipMatchingDigest checks whether the file on disk already has the
// right content (same size, matching digest). Returns (true, err) if the
// flush can be skipped (with an optional chtimes fix), (false, nil) otherwise.
// Caller must ensure fi is a regular file and not a hard link.
func (e *entry) flushSkipMatchingDigest(ctx context.Context, fname string, fi os.FileInfo, osfs *osfs.OSFS) (bool, error) {
	d := e.digest()
	if fi.Size() != d.SizeBytes {
		return false, nil
	}
	src := osfs.FileSource(fname, fi.Size())
	ld, err := localDigest(ctx, osfs.DigestFunction(), src, fname)
	if err != nil {
		slog.WarnContext(ctx, "flush digest error", "path", fname, "err", err)
		return false, nil
	}
	fileDigest := ld.Digest()
	if fileDigest != d {
		mtime := e.getMtime()
		slog.WarnContext(ctx, "flush exists with mismatch",
			"path", fname,
			"disk_size", fi.Size(),
			"want_size", d.SizeBytes,
			"disk_mtime", fi.ModTime(),
			"want_mtime", mtime,
			"disk_digest", fileDigest,
			"want_digest", d)
		return false, nil
	}
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.LogAttrs(ctx, slog.LevelDebug, "flush already exists with matching hash", slog.String("path", fname))
	}
	mtime := e.getMtime()
	if !fi.ModTime().Equal(mtime) {
		err = osfs.Chtimes(ctx, fname, time.Time{}, mtime)
	}
	return true, err
}

// flushRemoveReason returns why the existing file must be removed before
// writing, or "" if no removal is needed.
func flushRemoveReason(fi os.FileInfo) string {
	switch {
	case isHardlink(fi):
		return "hardlink"
	case !fi.Mode().IsRegular():
		return fmt.Sprintf("non-regular file %s", fi.Mode())
	default:
		return ""
	}
}

// isSourceFile reports whether e.src is a local file at fname,
// meaning the target already has the right content.
func (e *entry) isSourceFile(osfs *osfs.OSFS, fname string) bool {
	lsrc, ok := osfs.AsFileSource(e.src)
	return ok && lsrc.Fname == fname
}

// flushBuf writes e.buf to fname. For an inPlace entry, it creates fname
// directly if it doesn't exist, which saves creating a temp file and
// renaming it. Otherwise it writes fname atomically.
func (e *entry) flushBuf(ctx context.Context, fname string, osfs *osfs.OSFS, tmpSuffix, removeReason string) error {
	if e.inPlace {
		err := osfs.CreateFile(ctx, fname, e.buf, e.mode)
		if !errors.Is(err, fs.ErrExist) {
			if err != nil {
				slog.InfoContext(ctx, "flush from embedded buf in place", "path", fname, "err", err)
			} else if slog.Default().Enabled(ctx, slog.LevelDebug) {
				slog.LogAttrs(ctx, slog.LevelDebug, "flush from embedded buf in place", slog.String("path", fname))
			}
			return err
		}
	}
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.LogAttrs(ctx, slog.LevelDebug, "flush from embedded buf", slog.String("path", fname))
	}
	return writeFileAtomic(ctx, fname, osfs, tmpSuffix, e.buf, e.mode, removeReason)
}

func renameTemp(ctx context.Context, osfs *osfs.OSFS, tmpname, fname string) error {
	err := osfs.Rename(ctx, tmpname, fname)
	if err != nil {
		if rerr := osfs.Remove(ctx, tmpname); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			slog.WarnContext(ctx, "flush remove tmp failed", "path", fname, "tmp", tmpname, "err", rerr)
		}
	}
	return err
}

// writeFileAtomic writes data to fname via a temp file and rename, so a
// concurrent reader or an interrupted flush never observes a truncated or
// partially-written file. rename atomically replaces an existing regular file
// (including a hardlink). A non-regular dst (removeReason != "") is removed
// first, mirroring flushWrite, since rename can't replace a directory.
func writeFileAtomic(ctx context.Context, fname string, osfs *osfs.OSFS, tmpSuffix string, data []byte, perm fs.FileMode, removeReason string) error {
	tmpname, err := osfs.WriteTempFile(ctx, filepath.Dir(fname), tmpSuffix, data, perm)
	if err != nil {
		return err
	}
	if removeReason != "" {
		if err := osfs.Remove(ctx, fname); err != nil {
			slog.WarnContext(ctx, "flush remove failed", "path", fname, "reason", removeReason, "err", err)
		} else if slog.Default().Enabled(ctx, slog.LevelDebug) {
			slog.LogAttrs(ctx, slog.LevelDebug, "flush remove",
				slog.String("path", fname),
				slog.String("reason", removeReason))
		}
	}
	return renameTemp(ctx, osfs, tmpname, fname)
}

// flushWrite writes file data to fname, trying clone first if supported,
// falling back to tmp+rename.
func (e *entry) flushWrite(ctx context.Context, fname string, osfs *osfs.OSFS, tmpSuffix string, started time.Time, timeout time.Duration, removeReason string) error {
	d := e.digest()
	lsrc, ok := osfs.AsFileSource(e.src)

	// Try clone if the OS supports it and the source is a local file.
	// Skip when source == target: Clonefile requires distinct paths, and
	// the tmp+rename path below correctly breaks any hardlink by writing
	// tmp before removing fname.
	type clonefiler interface {
		Clonefile(context.Context, string, string) error
	}
	if osfsc, cok := (any)(osfs).(clonefiler); ok && cok && lsrc.Fname != fname {
		if removeReason != "" {
			if err := osfs.Remove(ctx, fname); err != nil {
				slog.WarnContext(ctx, "flush remove failed", "path", fname, "reason", removeReason, "err", err)
			} else if slog.Default().Enabled(ctx, slog.LevelDebug) {
				slog.LogAttrs(ctx, slog.LevelDebug, "flush remove",
					slog.String("path", fname),
					slog.String("reason", removeReason))
			}
		}
		if slog.Default().Enabled(ctx, slog.LevelDebug) {
			slog.LogAttrs(ctx, slog.LevelDebug, "flush clone from source",
				slog.String("path", fname),
				slog.Any("digest", d),
				slog.String("src", lsrc.Fname))
		}
		err := osfsc.Clonefile(ctx, lsrc.Fname, fname)
		if err == nil {
			return osfs.Chmod(ctx, fname, e.mode)
		}
		slog.WarnContext(ctx, "clonefile failed", "err", err)
	}

	// Copy via tmp file and rename.
	// Write tmp before removing, since e.src may read from fname.
	var srcname string
	if ok {
		srcname = lsrc.Fname
	}
	dir := filepath.Dir(fname)
	var tmpname string
	// Skip the first-byte watchdog for local FileSource: no gRPC
	// InPayload event can fire and a slow local copy would be falsely
	// aborted. Otherwise cancel only attempt 0; retry attempts skip
	// the watchdog so a persistently slow source isn't thrashed.
	_, srcIsLocal := osfs.AsFileSource(e.src)
	attempt := 0
	// Record retry duration only for a retry that follows a watchdog
	// cancellation (codes.Aborted on the prior attempt). A plain retryable
	// gRPC error (e.g. Unavailable) before the watchdog fires would otherwise
	// be miscounted as a bytestream-read first-byte stall.
	retryAfterWatchdog := false
	err := retry.Do(ctx, func() error {
		callCtx := ctx
		if attempt == 0 && !srcIsLocal {
			callCtx = osfs.WithFirstByteTimeout(ctx, 5*time.Second)
		}
		attempt++
		start := time.Now()
		var werr error
		tmpname, werr = osfs.WriteDigestDataTemp(callCtx, dir, tmpSuffix, e.src, d.SizeBytes, e.mode, timeout)
		if retryAfterWatchdog {
			monitoring.RecordRetryDuration(ctx, "bytestream-read", time.Since(start), werr)
		}
		retryAfterWatchdog = status.Code(werr) == codes.Aborted
		return werr
	})
	if err != nil {
		return fmt.Errorf("flush tmp %s size=%d %s: %w", fname, d.SizeBytes, time.Since(started), err)
	}
	if removeReason != "" {
		if err := osfs.Remove(ctx, fname); err != nil {
			slog.WarnContext(ctx, "flush remove failed", "path", fname, "reason", removeReason, "err", err)
		} else if slog.Default().Enabled(ctx, slog.LevelDebug) {
			slog.LogAttrs(ctx, slog.LevelDebug, "flush remove",
				slog.String("path", fname),
				slog.String("reason", removeReason))
		}
	}
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.LogAttrs(ctx, slog.LevelDebug, "flush from source",
			slog.String("path", fname),
			slog.Any("digest", d),
			slog.String("src", srcname))
	}
	return renameTemp(ctx, osfs, tmpname, fname)
}
