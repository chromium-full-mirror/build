// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	log "github.com/golang/glog"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/path"
)

type absentTracker struct {
	dirs     atomic.Int64
	checkers atomic.Int64
}

const (
	dirDetachedBit    uint64 = 1 << 63
	dirAbsentBit      uint64 = 1 << 62
	dirPrunedCleanBit uint64 = 1 << 61
	dirGenMask        uint64 = dirPrunedCleanBit - 1
)

// directory is per-directory entry map to reduce mutex contention.
// TODO: use generics as DirMap<K,V>?
type directory struct {
	// updateMu serializes updateDir scans.
	updateMu sync.Mutex
	// mtimeMu is a leaf lock guarding mtime, absentEpoch, and markAbsentIfGen's absent transition.
	mtimeMu sync.Mutex
	// mtime on the local disk when it reads the dir.
	mtime       time.Time
	absentEpoch uint64
	// inline, mid and large map the basename of a file in the directory
	// to its *entry. mu serializes their changes; reads take no lock.
	// See dirchildren.go.
	mu     sync.Mutex
	inline [inlineChildren]dirSlot
	mid    atomic.Pointer[[midChildren]dirSlot]
	large  atomic.Pointer[dirTable]

	absent *absentTracker
	// presentGen packs the generation counter (bits 0..60), dirPrunedCleanBit
	// (bit 61), dirAbsentBit (bit 62), and dirDetachedBit (bit 63).
	presentGen atomic.Uint64
	// isRoot is true if its' the root directory of the hashfs.
	isRoot bool
}

func (d *directory) getMtimeAndEpoch() (time.Time, uint64) {
	d.mtimeMu.Lock()
	defer d.mtimeMu.Unlock()
	return d.mtime, d.absentEpoch
}

func (d *directory) setMtimeIfEpoch(epoch uint64, mtime time.Time) bool {
	d.mtimeMu.Lock()
	defer d.mtimeMu.Unlock()
	if d.presentGen.Load()&(dirAbsentBit|dirDetachedBit) != 0 || d.absentEpoch != epoch {
		return false
	}
	d.mtime = mtime
	return true
}

func (d *directory) isDetached() bool {
	return d.presentGen.Load()&dirDetachedBit != 0
}

func (d *directory) isAbsentOnDisk() bool {
	return d.presentGen.Load()&dirAbsentBit != 0
}

func (d *directory) isAbsentClean() bool {
	return d.presentGen.Load()&(dirAbsentBit|dirPrunedCleanBit) == dirAbsentBit|dirPrunedCleanBit
}

func (d *directory) markAbsentDirty() {
	for {
		cur := d.presentGen.Load()
		if cur&dirAbsentBit == 0 || cur&dirDetachedBit != 0 {
			return
		}
		next := (cur & dirAbsentBit) | ((cur + 1) & dirGenMask)
		if d.presentGen.CompareAndSwap(cur, next) {
			return
		}
	}
}

func (d *directory) markPrunedCleanIfGen(absentGen uint64) {
	if absentGen&dirAbsentBit == 0 || absentGen&(dirDetachedBit|dirPrunedCleanBit) != 0 {
		return
	}
	d.presentGen.CompareAndSwap(absentGen, absentGen|dirPrunedCleanBit)
}

func entryMayBePrunable(e *entry) bool {
	if e == nil || e.isProtectedOutput() {
		return false
	}
	if sub := e.getDir(); sub != nil && sub.isAbsentClean() {
		return false
	}
	return true
}

var errDirEvicted = errors.New("hashfs directory evicted")

func (d *directory) markAbsentIfGen(gen uint64) (changed, ok bool) {
	if gen&dirDetachedBit != 0 {
		return false, false
	}
	d.mtimeMu.Lock()
	defer d.mtimeMu.Unlock()
	cur := d.presentGen.Load()
	if cur&dirDetachedBit != 0 || cur&dirGenMask != gen&dirGenMask {
		return false, false
	}
	if cur&dirAbsentBit != 0 {
		return false, true
	}
	if d.absent != nil {
		d.absent.dirs.Add(1)
	}
	if !d.presentGen.CompareAndSwap(cur, cur|dirAbsentBit) {
		if d.absent != nil {
			d.absent.dirs.Add(-1)
		}
		return false, false
	}
	d.mtime = time.Time{}
	d.absentEpoch++
	return true, true
}

func (d *directory) bumpPresent(clearAbsent bool) bool {
	for {
		noCheckers := d.absent != nil && d.absent.checkers.Load() == 0
		cur := d.presentGen.Load()
		if cur&dirDetachedBit != 0 {
			return false
		}
		wasAbsent := cur&dirAbsentBit != 0
		if wasAbsent && !clearAbsent {
			return false
		}
		if !wasAbsent && noCheckers {
			return !clearAbsent
		}
		if d.presentGen.CompareAndSwap(cur, (cur+1)&dirGenMask) {
			if wasAbsent && d.absent != nil {
				d.absent.dirs.Add(-1)
			}
			return wasAbsent == clearAbsent
		}
	}
}

func (d *directory) recordPresent() bool    { return d.bumpPresent(true) }
func (d *directory) bumpGenIfPresent() bool { return d.bumpPresent(false) }

func (d *directory) detachIfGen(gen uint64) bool {
	if gen&dirDetachedBit != 0 {
		return false
	}
	for {
		cur := d.presentGen.Load()
		if cur&dirDetachedBit != 0 || cur&dirGenMask != gen&dirGenMask {
			return false
		}
		if d.presentGen.CompareAndSwap(cur, cur|dirDetachedBit) {
			return true
		}
	}
}

func (d *directory) detachAndClearAbsent() {
	for {
		cur := d.presentGen.Load()
		if cur&dirDetachedBit != 0 && cur&(dirAbsentBit|dirPrunedCleanBit) == 0 {
			return
		}
		if d.presentGen.CompareAndSwap(cur, (cur|dirDetachedBit)&^(dirAbsentBit|dirPrunedCleanBit)) {
			if cur&dirAbsentBit != 0 && d.absent != nil {
				d.absent.dirs.Add(-1)
			}
			return
		}
	}
}
func (d *directory) hasPendingEntries() bool {
	return !d.forEachChild(func(_ string, ee *entry) bool {
		if ee.getErr() != nil {
			return true
		}
		if !ee.isLocalReady() {
			return false
		}
		sub := ee.getDir()
		return sub == nil || !sub.hasPendingEntries()
	})
}

func (d *directory) hasPrunableLocalEntries(preserveGenerated bool) bool {
	if d.isAbsentClean() {
		return false
	}
	gen := d.presentGen.Load()
	prunable := !d.forEachChild(func(_ string, ee *entry) bool {
		if ee.isProtectedOutput() {
			return true
		}
		if sub := ee.getDir(); sub != nil {
			return ee.isAbsentOnDisk() && !sub.hasPrunableLocalEntries(preserveGenerated)
		}
		return preserveGenerated && ee.isGenerated()
	})
	if !prunable && !preserveGenerated && gen&dirAbsentBit != 0 && gen&dirDetachedBit == 0 {
		d.markPrunedCleanIfGen(gen &^ dirPrunedCleanBit)
	}
	return prunable
}

func (d *directory) hasLiveEntries() bool {
	return !d.forEachChild(func(_ string, ee *entry) bool {
		return ee.getErr() != nil || ee.isAbsentDir()
	})
}

func (d *directory) String() string {
	if d == nil {
		return "<nil>"
	}
	// better to dump all entries?
	return fmt.Sprintf("&directory{%p}", d)
}

type pathElements struct {
	origFname path.Path
	prefix    string
}

// lookup fname in directory and returns an entry of the fname,
// real file name and directory entry that contains the entry,
// and bool indicates file exists or not.
func (d *directory) lookup(ctx context.Context, fname path.Path) (*entry, path.Path, *directory, bool) {
	// expect d.isRoot == true
	fname = normalizeTreePath(fname)
	for range maxSymlinks {
		e, dir, resolved, ok := d.lookupEntry(ctx, fname)
		if e != nil || dir != nil {
			return e, fname, dir, ok
		}
		if resolved != "" {
			if !d.isRoot {
				clog.Warningf(ctx, "hashfs directory lookup must be called from root directory")
			}
			fname = resolved
			continue
		}
		return nil, fname, nil, false
	}
	return nil, fname, nil, false
}

var missingEntry = func() *entry {
	e := &entry{
		err: fs.ErrNotExist,
	}
	e.initLocalReady(true)
	return e
}()

func (d *directory) lookupEntry(ctx context.Context, fname path.Path) (*entry, *directory, path.Path, bool) {
	// A directory target is named with a trailing slash ("gen/"); path
	// components never contain one, so it maps to the same entry as the
	// bare name.
	fname = normalizeTreePath(path.Path(strings.TrimRight(string(fname), "/")))
	pe := pathElements{
		origFname: fname,
	}
	full := string(fname)
	s := full
	for s != "" {
		s = strings.TrimPrefix(s, "/")
		elem, rest, ok := strings.Cut(s, "/")
		if !ok {
			e, ok := d.child(s)
			if !ok {
				return nil, d, "", false
			}
			return e, d, "", true
		}
		pe.prefix = full[:len(full)-len(rest)-1]
		if runtime.GOOS == "windows" && elem == "" && pe.prefix == "/" && isUNCRootPrefix(full) {
			pe.prefix = "//"
		}
		s = rest
		r := resolveNextDir(ctx, d, lookupNextDir, pe, elem, s)
		if r.dir == nil {
			if r.missing {
				return missingEntry, nil, "", true
			}
			return nil, nil, path.Path(r.target), false
		}
		d = r.dir
	}
	if log.V(1) {
		clog.Infof(ctx, "lookup %s fname empty", pe.origFname)
	}
	return nil, nil, "", false
}

type storeOpts struct {
	isProbe       bool
	isMkdir       bool
	hfs           *HashFS
	origFname     path.Path
	resolvedFname path.Path
}

func (o storeOpts) notifyPresent(p path.Path) {
	if o.hfs == nil {
		return
	}
	if o.origFname != "" && o.origFname != p && !o.origFname.HasPrefix(p) {
		o.hfs.invalidateDirInputCachePair(p, o.origFname)
		return
	}
	o.hfs.invalidateDirInputCache(string(p))
}

func (d *directory) store(ctx context.Context, fname path.Path, e *entry) (*entry, path.Path, error) {
	return d.storeWith(ctx, fname, e, storeOpts{})
}

// storeProbe stores an entry populated by a read-only local-disk probe after
// a lookup miss. Unlike store, it never evicts or mutates an entry already
// populated by a concurrent mutation or probe, except that a positive probe
// may replace an earlier negative disk probe.
func (d *directory) storeProbe(ctx context.Context, fname path.Path, e *entry) (*entry, path.Path, error) {
	return d.storeWith(ctx, fname, e, storeOpts{isProbe: true})
}

func (d *directory) storeWith(ctx context.Context, fname path.Path, e *entry, opts storeOpts) (*entry, path.Path, error) {
	fname = normalizeTreePath(fname)
	if opts.isProbe {
		e.diskProbe = true
	}
	origFname := fname
	for symlinks := 0; symlinks < maxSymlinks; {
		ent, resolved, err := d.storeEntry(ctx, fname, e, opts)
		if errors.Is(err, errDirEvicted) {
			if d.isDetached() || opts.isProbe {
				return nil, fname, errDirEvicted
			}
			if ctx.Err() != nil {
				return nil, fname, ctx.Err()
			}
			fname = origFname
			symlinks = 0
			continue
		}
		if resolved != "" {
			fname = resolved
			symlinks++
			continue
		}
		return ent, fname, err
	}
	return nil, fname, fmt.Errorf("store %s: %w", fname, syscall.ELOOP)
}

func markStoredDirPresent(localEntry, keep bool, e, res *entry, fname path.Path, opts storeOpts) {
	if !localEntry || !e.isDirectory() {
		return
	}
	sub := res.getDir()
	if sub == nil {
		return
	}
	if opts.resolvedFname != "" {
		fname = opts.resolvedFname
	}
	if opts.isProbe && keep {
		if !sub.isAbsentOnDisk() {
			return
		}
		p := trimTrailingSlash(string(fname))
		if !isSyntheticRootPrefix(p) {
			if lfi, lerr := os.Lstat(osPathFromSlashPrefix(p)); lerr != nil || !lfi.IsDir() {
				return
			}
		}
	}
	if sub.recordPresent() {
		opts.notifyPresent(fname)
	}
}

type storeRaceError struct {
	fname     path.Path
	prevEntry *entry
	entry     *entry
	curEntry  any // *entry
	exists    bool
}

func (e storeRaceError) Error() string {
	return fmt.Sprintf("store race %s: %p -> %p -> %p %t", e.fname, e.prevEntry, e.entry, e.curEntry, e.exists)
}

// shouldKeep checks whether the existing entry ee can be kept
// when a new entry e is stored. It also inherits cmdhash/action
// from ee when appropriate and logs changes.
// Returns (entry to use, keep). If keep is true, the returned entry
// is used as-is without swapping; unchanged entries return a clone
// of ee with updated timestamps and keep == false.
func shouldKeep(ctx context.Context, origFname path.Path, ee, e *entry, opts storeOpts) (*entry, bool) {
	if e == ee {
		// if storing entry `e` is the same as stored entry `ee`, no need to update.
		return e, true
	}
	if opts.isProbe {
		// no need to keep negative probe if e is positive.
		if ee.getErr() != nil && ee.diskProbe && e.getErr() == nil {
			return e, false
		}
		return ee, true
	}
	eed := ee.digest()
	// local file replaces non-local entry (e.g. disk probe),
	// so its digest is calculated locally, not by ABFS.
	if e.mode.IsRegular() && e.local && !ee.local {
		return e, false
	}
	// Clone before mutating because storeEntry retries its CAS loop reusing e.
	cloned := false
	cloneOnce := func() {
		if !cloned {
			e = e.clone()
			cloned = true
		}
	}
	hadNoCmdHash := len(e.cmdhash) == 0
	// old entry has cmdhash, but new entry has no cmdhash&action (not by Update*).
	if len(ee.cmdhash) > 0 && hadNoCmdHash && e.action.IsZero() {
		// keep cmdhash and action
		cloneOnce()
		e.cmdhash = ee.cmdhash
		e.edgehash = ee.edgehash
		e.action = ee.action
		e.local = ee.local
	}
	cmdchanged := !bytes.Equal(ee.cmdhash, e.cmdhash)
	edgechanged := !bytes.Equal(ee.edgehash, e.edgehash)
	actionchanged := ee.action != e.action
	eeErr, eErr := ee.getErr(), e.getErr()
	sameErr := (eeErr == nil && eErr == nil) || (!ee.diskProbe && errors.Is(eeErr, fs.ErrNotExist) && errors.Is(eErr, fs.ErrNotExist))
	eeAbsentOnDisk := ee.isAbsentOnDisk()
	if e.isSymlink() && ee.target != e.target {
		if log.V(1) {
			// lv is to reduce the number of memory allocations when variables are escaping to heap.
			lv := struct {
				origFname         path.Path
				cmdchanged        bool
				edgechanged       bool
				eetarget, etarget string
			}{origFname, cmdchanged, edgechanged, ee.target, e.target}
			clog.Infof(ctx, "store %s: cmdchange:%t edgechanged:%t s:%q to %q", lv.origFname, lv.cmdchanged, lv.edgechanged, lv.eetarget, lv.etarget)
		}
	} else if !e.d.IsZero() && eed != e.d && eed.SizeBytes != 0 && e.d.SizeBytes != 0 {
		if log.V(1) {
			// don't log nil to digest of empty file (size=0)
			// lv is to reduce the number of memory allocations when variables are escaping to heap.
			lv := struct {
				origFname   path.Path
				cmdchanged  bool
				edgechanged bool
				eed, ed     digest.Digest
			}{origFname, cmdchanged, edgechanged, eed, e.d}
			clog.Infof(ctx, "store %s: cmdchange:%t edgechanged:%t d:%v to %v", lv.origFname, lv.cmdchanged, lv.edgechanged, lv.eed, lv.ed)
		}
	} else if cmdchanged || edgechanged || actionchanged {
		if log.V(1) {
			// lv is to reduce the number of memory allocations when variables are escaping to heap.
			lv := struct {
				origFname     path.Path
				cmdchanged    bool
				edgechanged   bool
				actionchanged bool
			}{origFname, cmdchanged, edgechanged, actionchanged}
			clog.Infof(ctx, "store %s: cmdchange:%t edgechanged:%t actionchange:%t", lv.origFname, lv.cmdchanged, lv.edgechanged, lv.actionchanged)
		}
	} else if !eeAbsentOnDisk && ee.target == e.target && ee.size == e.size &&
		((ee.mode == e.mode && ee.local == e.local) || (opts.isMkdir && ee.getDir() != nil && e.getDir() != nil && (len(ee.cmdhash) == 0 || !hadNoCmdHash))) &&
		(e.d.IsZero() || eed == e.d) && sameErr && (ee.isLocalReady() || !e.isLocalReady()) {
		ne := ee.clone()
		if (ne.err == nil && eErr == nil) || (!ne.diskProbe && errors.Is(ne.err, fs.ErrNotExist) && errors.Is(eErr, fs.ErrNotExist)) {
			ne.mtimeUpdated = !ne.mtime.Equal(e.mtime)
			ne.mtime = e.mtime
			if ne.updatedTime.Before(e.updatedTime) {
				ne.updatedTime = e.updatedTime
			}
			ne.isChanged = e.isChanged
			ne.diskProbe = false
			if log.V(1) {
				// lv is to reduce the number of memory allocations when variables are escaping to heap.
				lv := struct {
					origFname   path.Path
					mtime       time.Time
					updatedTime time.Time
				}{origFname, ne.mtime, ne.updatedTime}
				clog.Infof(ctx, "store %s: mtime updated %v %v", lv.origFname, lv.mtime, lv.updatedTime)
			}
			return ne, false
		}
	} else if ee.getDir() != nil && e.getDir() != nil {
		if !eeAbsentOnDisk && opts.isMkdir && len(ee.cmdhash) > 0 && hadNoCmdHash {
			return ee, true
		}
	}
	// Keep ee's directory node anchored for intermediate or absent anchored
	// directories, or same-action directory replacements (e.g. mode changes).
	if ee.getDir() != nil && e.getDir() != nil && (len(ee.cmdhash) == 0 || eeAbsentOnDisk || (!cmdchanged && !edgechanged && !actionchanged)) {
		if e.directory != ee.getDir() {
			cloneOnce()
			e.directory = ee.getDir()
		}
	}
	return e, false
}

func sameEntryIdentityBase(prev, cur *entry) bool {
	prevErr, curErr := prev.getErr(), cur.getErr()
	return prev.lready != nil &&
		prev.lready == cur.lready &&
		prev.target == cur.target &&
		prev.size == cur.size &&
		(prev.src == nil) == (cur.src == nil) &&
		bytes.Equal(prev.cmdhash, cur.cmdhash) &&
		bytes.Equal(prev.edgehash, cur.edgehash) &&
		prev.action == cur.action &&
		((prevErr == nil && curErr == nil) || (errors.Is(prevErr, fs.ErrNotExist) && errors.Is(curErr, fs.ErrNotExist)))
}

func sameEntryIdentity(prev, cur *entry) bool {
	return prev.local == cur.local && sameEntryIdentityBase(prev, cur)
}

func isExecUpgrade(prev, cur *entry) bool {
	return prev.mode.IsRegular() &&
		prev.mode&0111 == 0 &&
		cur.mode == prev.mode|0111 &&
		sameEntryIdentity(prev, cur)
}

func isPersistUpgrade(prev, cur *entry) bool {
	return prev.mode.IsRegular() &&
		(cur.mode == prev.mode || (prev.mode&0111 == 0 && cur.mode == prev.mode|0111)) &&
		len(prev.buf) > 0 &&
		prev.local &&
		!cur.local &&
		sameEntryIdentityBase(prev, cur)
}

func isUnchangedClone(prev, cur *entry) bool {
	return prev.mode == cur.mode && sameEntryIdentity(prev, cur)
}

func canRetryDirRace(cur, e *entry) bool {
	if cur.getDir() == nil || e.getDir() == nil {
		return false
	}
	if len(cur.cmdhash) == 0 && len(cur.edgehash) == 0 && cur.action.IsZero() {
		return true
	}
	if len(e.cmdhash) == 0 && e.action.IsZero() && len(cur.cmdhash) > 0 {
		return true
	}
	return bytes.Equal(cur.cmdhash, e.cmdhash) && bytes.Equal(cur.edgehash, e.edgehash) && cur.action == e.action
}

func markAncestorsDirty(ancestors []*directory, stored *entry) {
	if len(ancestors) == 0 || !entryMayBePrunable(stored) {
		return
	}
	for _, anc := range ancestors {
		anc.markAbsentDirty()
	}
}

func (d *directory) storeEntry(ctx context.Context, fname path.Path, e *entry, opts storeOpts) (*entry, path.Path, error) {
	// Store a directory target named with a trailing slash ("gen/") under
	// the bare name, the same key lookupEntry resolves it to.
	fname = normalizeTreePath(path.Path(strings.TrimRight(string(fname), "/")))
	fromRoot := d.isRoot
	pe := pathElements{
		origFname: fname,
	}
	if log.V(8) {
		clog.Infof(ctx, "store %s %v", pe.origFname, e)
	}
	entryErr := e.getErr()
	notExist := errors.Is(entryErr, fs.ErrNotExist)
	localEntry := entryErr == nil && e.isLocalReady()
	full := string(fname)
	if full != "" && fromRoot && (isSyntheticRootPrefix(full) || isFilesystemRoot(full)) {
		if opts.isProbe || entryErr != nil {
			if entryErr != nil || e.getDir() == nil {
				return e, "", nil
			}
		} else if e.getDir() == nil {
			return nil, "", fmt.Errorf("cannot store non-directory at root %q", pe.origFname)
		}
	}
	var ancestorBuf [16]*directory
	ancestors := ancestorBuf[:0]
	s := full
	for s != "" {
		s = strings.TrimPrefix(s, "/")
		elem, rest, ok := strings.Cut(s, "/")
		if !ok {
			if d.isDetached() {
				return nil, "", errDirEvicted
			}
			if opts.isProbe && localEntry && !d.isRoot && !d.bumpGenIfPresent() {
				if d.isDetached() {
					return nil, "", errDirEvicted
				}
				return nil, "", fs.ErrNotExist
			}
			if sub := e.getDir(); sub != nil {
				if sub.isDetached() {
					e = e.clone()
					e.directory = &directory{absent: d.absent}
				} else if sub.absent == nil && d.absent != nil {
					sub.absent = d.absent
				}
			}
			for {
				ee, loaded, evicted := d.tryLoadOrStoreChild(s, e)
				if evicted {
					return nil, "", errDirEvicted
				}
				if !loaded {
					if opts.isProbe && localEntry && !d.isRoot && d.isAbsentOnDisk() {
						d.deleteChildIf(s, e)
						return nil, "", fs.ErrNotExist
					}
					markAncestorsDirty(ancestors, e)
					markStoredDirPresent(localEntry, false, e, e, pe.origFname, opts)
					if log.V(8) {
						// lv is to reduce the number of memory allocations when variables are escaping to heap.
						lv := struct {
							origFname path.Path
							d         *directory
							fname     string
						}{pe.origFname, d, s}
						clog.Infof(ctx, "store %s -> %p %s", lv.origFname, lv.d, lv.fname)
					}
					return e, "", nil
				}
				result, keep := shouldKeep(ctx, pe.origFname, ee, e, opts)
				if keep {
					markStoredDirPresent(localEntry, true, e, result, pe.origFname, opts)
					if cur, ok := d.child(s); !ok || cur != ee {
						continue
					}
					if d.isDetached() {
						return nil, "", errDirEvicted
					}
					if resDir := result.getDir(); resDir != nil && resDir.isDetached() {
						continue
					}
					return result, "", nil
				}
				if sub := result.getDir(); sub != nil {
					if sub.isDetached() {
						continue
					}
					if sub.absent == nil && d.absent != nil {
						sub.absent = d.absent
					}
				}

				// result should be new value for fname.
				swapped, evicted := d.trySwapChild(s, ee, result)
				if evicted {
					return nil, "", errDirEvicted
				}
				if swapped {
					if opts.isProbe && localEntry && !d.isRoot && d.isAbsentOnDisk() {
						d.deleteChildIf(s, result)
						return nil, "", fs.ErrNotExist
					}
					markAncestorsDirty(ancestors, result)
					markStoredDirPresent(localEntry, false, e, result, pe.origFname, opts)
					return result, "", nil
				}
				if opts.isProbe {
					continue
				}
				cur, exists := d.child(s)
				if !exists {
					// ee was concurrently removed while we were replacing it; retry.
					continue
				}
				if isUnchangedClone(ee, cur) || (result.getDir() != nil && canRetryDirRace(cur, e)) || cur.diskProbe || isExecUpgrade(ee, cur) || isPersistUpgrade(ee, cur) {
					continue
				}
				return nil, "", storeRaceError{
					fname:     path.Path(s),
					prevEntry: ee,
					entry:     result,
					curEntry:  cur,
					exists:    exists,
				}
			}
		}
		pe.prefix = full[:len(full)-len(rest)-1]
		if runtime.GOOS == "windows" && elem == "" && pe.prefix == "/" && isUNCRootPrefix(full) {
			pe.prefix = "//"
		}
		s = rest
		r := storeNextDir(ctx, d, pe, elem, notExist, localEntry, opts)
		if r.createdDent != nil {
			markAncestorsDirty(ancestors, r.createdDent)
		}
		if r.evicted {
			return nil, "", errDirEvicted
		}
		if r.target != "" {
			resolved := resolveSymlinkClean(pe.prefix, r.target, s)
			if log.V(1) {
				clog.Infof(ctx, "resolve symlink -> %s", resolved)
			}
			return nil, resolved, nil
		}
		if r.dir == nil {
			if r.missing {
				return missingEntry, "", nil
			}
			if opts.isProbe && localEntry {
				return nil, "", fs.ErrNotExist
			}
			return nil, "", notDirResolveError(fmt.Sprintf("store resolve next dir %s failed: %s", elem, pe.origFname))
		}
		if !d.isRoot {
			ancestors = append(ancestors, d)
		}
		d = r.dir
	}
	return nil, "", fmt.Errorf("bad fname? %q", pe.origFname)
}

type notDirResolveError string

func (e notDirResolveError) Error() string { return string(e) }

type nextDirResult struct {
	dir         *directory
	target      string
	createdDent *entry
	missing     bool
	evicted     bool
}

// resolveNextDir resolves a dir named `elem` by calling `next`.
func resolveNextDir(ctx context.Context, d *directory, next func(context.Context, *directory, pathElements, string) nextDirResult, pe pathElements, elem, rest string) nextDirResult {
	r := next(ctx, d, pe, elem)
	if r.evicted {
		return r
	}
	if r.target != "" {
		resolved := string(resolveSymlinkClean(pe.prefix, r.target, rest))
		if log.V(1) {
			clog.Infof(ctx, "resolve symlink -> %s", resolved)
		}
		return nextDirResult{target: resolved, createdDent: r.createdDent}
	}
	if r.dir != nil || r.missing {
		return r
	}
	if log.V(1) {
		clog.Warningf(ctx, "resolve next %q not recorded yet for %q", elem, pe.origFname)
	}
	return nextDirResult{}
}

// next for lookup case.
func lookupNextDir(ctx context.Context, d *directory, pe pathElements, elem string) nextDirResult {
	dent, ok := d.child(elem)
	if !ok || dent == nil {
		return nextDirResult{}
	}
	err := dent.getErr()
	if errors.Is(err, fs.ErrNotExist) {
		return nextDirResult{missing: true}
	}
	if err != nil {
		return nextDirResult{}
	}
	return nextDirResult{dir: dent.getDir(), target: dent.target}
}

func verifyAndRecordPresent(subdir *directory, prefix string, opts storeOpts) bool {
	if subdir.bumpGenIfPresent() {
		return true
	}
	if !isSyntheticRootPrefix(prefix) {
		lfi, lerr := os.Lstat(osPathFromSlashPrefix(prefix))
		if lerr != nil || !lfi.IsDir() {
			return !opts.isProbe
		}
	}
	if subdir.recordPresent() {
		opts.notifyPresent(path.New(prefix))
	}
	return true
}

// next for store case.
// storeNextDir will create next dir entry if needed.
// storeNextDir will not create next dir if notExistEntry is true and entry has ErrNotExist.
func storeNextDir(ctx context.Context, d *directory, pe pathElements, elem string, notExistEntry, localEntry bool, opts storeOpts) nextDirResult {
	if d.isDetached() {
		return nextDirResult{evicted: true}
	}
	if dent, ok := d.child(elem); ok {
		var err error
		if dent != nil {
			err = dent.getErr()
		}
		if notExistEntry && dent != nil && errors.Is(err, fs.ErrNotExist) {
			if d.isDetached() {
				return nextDirResult{evicted: true}
			}
			return nextDirResult{missing: true}
		}
		if dent != nil && err == nil {
			target := dent.target
			subdir := dent.getDir()
			if log.V(9) {
				// lv is to reduce the number of memory allocations when variables are escaping to heap.
				lv := struct {
					origFname path.Path
					elem      string
					d         *directory
					dent      *entry
				}{pe.origFname, elem, d, dent}
				clog.Infof(ctx, "store %s subdir0 %s -> %s (%v)", lv.origFname, lv.elem, lv.d, lv.dent)
			}
			if subdir == nil && target == "" {
				if d.isDetached() {
					return nextDirResult{evicted: true}
				}
				if log.V(9) {
					clog.Infof(ctx, "store %s no dir, no symlink", pe.origFname)
				}
				return nextDirResult{}
			}
			if subdir != nil {
				if subdir.isDetached() || d.isDetached() {
					return nextDirResult{evicted: true}
				}
				if localEntry && !verifyAndRecordPresent(subdir, pe.prefix, opts) {
					if subdir.isDetached() {
						return nextDirResult{evicted: true}
					}
					return nextDirResult{}
				}
				if subdir.isDetached() {
					return nextDirResult{evicted: true}
				}
			} else if d.isDetached() {
				return nextDirResult{evicted: true}
			}
			return nextDirResult{dir: subdir, target: target}
		}
		if opts.isProbe && dent != nil && errors.Is(err, fs.ErrNotExist) && !dent.diskProbe {
			if d.isDetached() {
				return nextDirResult{evicted: true}
			}
			return nextDirResult{missing: true}
		}
		deleted := d.deleteChildIf(elem, dent)
		if d.isDetached() {
			return nextDirResult{evicted: true}
		}
		if log.V(9) {
			// lv is to reduce the number of memory allocations when variables are escaping to heap.
			lv := struct {
				origFname path.Path
				elem      string
				deleted   bool
			}{pe.origFname, elem, deleted}
			clog.Infof(ctx, "store %s delete missing %s to create dir deleted: %t", lv.origFname, lv.elem, lv.deleted)
		}
	}
	// create intermediate dir of elem.
	return storeNewIntermediateDir(ctx, d, pe, elem, notExistEntry, localEntry, opts,
		isSyntheticRootPrefix(pe.prefix), isFilesystemRoot(pe.prefix), osPathFromSlashPrefix)
}

func storeNewIntermediateDir(ctx context.Context, d *directory, pe pathElements, elem string, notExistEntry, localEntry bool, opts storeOpts, isSynthetic, isRootPrefix bool, toOSPath func(string) string) nextDirResult {
	mtime := time.Now()
	var fullname string
	var dfi fs.FileInfo
	var err error
	onDisk := false
	if !isSynthetic {
		fullname = toOSPath(pe.prefix)
		dfi, err = os.Lstat(fullname)
	}
	if dfi != nil && err == nil {
		mtime = dfi.ModTime()
		switch {
		case dfi.IsDir():
			onDisk = true
		case dfi.Mode().Type() == fs.ModeSymlink:
			target, err := os.Readlink(fullname)
			if err != nil {
				clog.Warningf(ctx, "readlink %s: %v", fullname, err)
				return nextDirResult{}
			}
			newDent := &entry{
				mode:   0644 | fs.ModeSymlink,
				mtime:  mtime,
				target: target,
			}
			newDent.initLocalReady(true)
			newDent.publishMetaState()
			dent, _, evicted := d.tryLoadOrStoreChild(elem, newDent)
			if evicted {
				return nextDirResult{evicted: true}
			}
			if dent.mode != newDent.mode || dent.target != newDent.target {
				clog.Warningf(ctx, "store %s symlink dir: race? store %s %s / loaded %s %s", pe.origFname, newDent.mode, newDent.target, dent.mode, dent.target)
			}
			return nextDirResult{target: target, createdDent: dent}
		default:
			clog.Warningf(ctx, "unexpected mode %s: %s", fullname, dfi.Mode().Type())
			return nextDirResult{}
		}
	}
	if notExistEntry && isRootPrefix && !isSynthetic && err != nil {
		return nextDirResult{missing: true}
	}
	if !notExistEntry {
		err = nil
	}
	newDent := &entry{
		err:       err,
		mode:      0o644 | fs.ModeDir,
		mtime:     mtime,
		diskProbe: err != nil,
	}
	newDent.initLocalReady(true)
	initAbsent := false
	if newDent.err == nil {
		// don't set directory.mtime for intermediate dir.
		// mtime will be updated by updateDir
		// when all dirents have been loaded.
		newDent.directory = &directory{absent: d.absent}
		if !onDisk && !localEntry && !isRootPrefix {
			initAbsent = true
			if d.absent != nil {
				d.absent.dirs.Add(1)
			}
			newDent.directory.presentGen.Store(dirAbsentBit | dirPrunedCleanBit)
		}
		newDent.metaState.Store(metaReadyDir)
	}
	// TODO: store newDent.err=fs.ErrNotExist when notExistEntry and err=fs.ErrNotExist?
	var dent *entry
	var won, evicted, missing bool
	for {
		var loaded bool
		dent, loaded, evicted = d.tryLoadOrStoreChild(elem, newDent)
		if evicted {
			break
		}
		if !loaded {
			won = true
			break
		}
		if dent == nil {
			break
		}
		dentErr := dent.getErr()
		if dentErr != nil && newDent.err == nil {
			if opts.isProbe && errors.Is(dentErr, fs.ErrNotExist) && !dent.diskProbe {
				missing = true
				break
			}
			// A concurrent lstat may have cached an ErrNotExist
			// here (e.g. one filegroup evaluates a missing
			// 'sysroot', while another concurrently evaluates
			// 'sysroot/usr/lib'). We need to upgrade it to a
			// virtual directory to hold nested entries.
			var swapped bool
			swapped, evicted = d.trySwapChild(elem, dent, newDent)
			if evicted {
				break
			}
			if swapped {
				dent = newDent
				won = true
				break
			}
			continue
		}
		break
	}
	if !won && initAbsent && d.absent != nil {
		d.absent.dirs.Add(-1)
	}
	if evicted {
		return nextDirResult{evicted: true}
	}
	if missing {
		return nextDirResult{missing: true}
	}
	var target string
	if dent != nil {
		target = dent.target
	}
	subdir := dent.getDir()
	if subdir != nil {
		if subdir.isDetached() {
			return nextDirResult{evicted: true}
		}
		if localEntry && !verifyAndRecordPresent(subdir, pe.prefix, opts) {
			if subdir.isDetached() {
				return nextDirResult{evicted: true}
			}
			return nextDirResult{}
		}
		if subdir.isDetached() {
			return nextDirResult{evicted: true}
		}
	} else if d.isDetached() {
		return nextDirResult{evicted: true}
	}
	if log.V(9) {
		// lv is to reduce the number of memory allocations when variables are escaping to heap.
		lv := struct {
			origFname path.Path
			elem      string
			subdir    *directory
			dent      *entry
		}{pe.origFname, elem, subdir, dent}
		clog.Infof(ctx, "store %s subdir1 %s -> %s (%v)", lv.origFname, lv.elem, lv.subdir, lv.dent)
	}
	d = subdir
	if d == nil && target == "" {
		if notExistEntry && errors.Is(err, fs.ErrNotExist) {
			return nextDirResult{missing: true, createdDent: dent}
		}
		clog.Warningf(ctx, "store %s no dir, no symlink", pe.origFname)
		return nextDirResult{}
	}
	return nextDirResult{dir: d, target: target, createdDent: dent}
}

// deleteNotGeneratedEntry prunes a missing path at fname. A directory entry (generated
// or not) is always recursed into - keeping the directory node anchored and pruning
// only its non-generated leaves - so a missing generated output dir's stale
// non-generated children are still removed. Only a non-generated leaf is removed.
// The generated check applies to leaves, not directories. Keeping the directory
// node anchored avoids orphaning a concurrent store that has published a directory
// node but not yet stored its child entry.
func (d *directory) deleteNotGeneratedEntry(ctx context.Context, hfs *HashFS, e *entry, dir *directory, fname path.Path) {
	sub := e.getDir()
	if sub == nil {
		if !e.isGenerated() && dir != nil {
			clog.Infof(ctx, "forget missing %s", fname)
			dir.deleteChildIf(string(fname.Base()), e)
		}
		return
	}
	trimmed := trimTrailingSlash(string(fname))
	if isFilesystemRoot(trimmed) {
		return
	}
	hfs.absent.checkers.Add(1)
	defer hfs.absent.checkers.Add(-1)
	rootGen := sub.presentGen.Load()
	if rootGen&dirDetachedBit != 0 {
		return
	}
	if rootGen&dirAbsentBit == 0 {
		if !isMissingDirOnDisk(hfs.OS.Lstat(ctx, osPathFromSlashPrefix(trimmed))) {
			return
		}
		if e.isLocalDir() {
			if _, ok := sub.markAbsentIfGen(rootGen); !ok {
				return
			}
			rootGen = (rootGen & dirGenMask) | dirAbsentBit
		}
	} else {
		rootGen &^= dirPrunedCleanBit
	}
	hfs.pruneAbsentChildren("", sub, 0, sub, rootGen, false, true, nil)
}

// delete forgets the cache entry at fname from its parent directory, but never
// evicts a directory node - empty or populated. Evicting one would orphan its
// children, which may be entries owned by other (possibly concurrent) steps - e.g.
// a racing remote-won is_local=false output, or a sibling being published right now
// in the window where storeNextDir has created the dir node but the child has not
// been stored under it yet - and surface as a spurious "missing outputs"/"failed to
// get depfile". (An emptiness check is inherently racy against that publish-then-
// store window, so we don't even try; we just never touch directory nodes.) This is
// the right default for cache invalidation: clearing a parent's negative cache,
// forgetting inputs. Real directory removal goes through deleteForce (a path whose
// own on-disk state is stale - removed, or type-changed to a file) or RemoveAll.
func (d *directory) delete(ctx context.Context, fname path.Path) {
	_, _, dir, ok := d.lookup(ctx, fname)
	if !ok || dir == nil {
		// Path isn't cached - nothing to do.
		return
	}
	name := string(fname.Base())
	e, ok := dir.child(name)
	if !ok {
		return
	}
	if e.getDir() != nil {
		return // never evict a directory node; deleteForce/RemoveAll do that.
	}
	// Non-directory (negative cache / file / symlink): CompareAndDelete so a
	// concurrent upgrade of a negative entry into a directory, or a re-store
	// (storeNextDir), is never clobbered.
	dir.deleteChildIf(name, e)
}

// deleteForce removes the entry at fname unconditionally, including a directory
// node that still has children. It is for invalidating a path whose own on-disk
// state is stale - in particular one whose type changed from a directory to a
// regular file - where the cached directory subtree must go so the path can be
// re-recorded as the file. Using the child-preserving delete there would leave
// the stale directory entry behind (ReadFile then fails with "no src" and the
// new file is still treated as a directory).
func (d *directory) deleteForce(ctx context.Context, fname path.Path) {
	_, _, dir, ok := d.lookup(ctx, fname)
	if !ok || dir == nil {
		// Path isn't cached - nothing to do.
		return
	}
	dir.deleteChild(string(fname.Base()))
}
