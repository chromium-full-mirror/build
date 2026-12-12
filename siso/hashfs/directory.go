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
	"path/filepath"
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

// directory is per-directory entry map to reduce mutex contention.
// TODO: use generics as DirMap<K,V>?
type directory struct {
	// updateMu serializes updateDir scans and guards mtime.
	updateMu sync.Mutex
	// mtime on the local disk when it reads the dir.
	mtime time.Time
	// inline, mid and large map the basename of a file in the directory
	// to its *entry. mu serializes their changes; reads take no lock.
	// See dirchildren.go.
	mu     sync.Mutex
	inline [inlineChildren]dirSlot
	mid    atomic.Pointer[[midChildren]dirSlot]
	large  atomic.Pointer[dirTable]

	// isRoot is true if its' the root directory of the hashfs.
	isRoot bool
}

func (d *directory) String() string {
	if d == nil {
		return "<nil>"
	}
	// better to dump all entries?
	return fmt.Sprintf("&directory{%p}", d)
}

// path elements of filepath.
// defer allocation for lookup, but pass elems for store.
type pathElements struct {
	origFname path.Path

	// number of elements processed.
	n int

	// elements processed. maybe empty for lookup
	elems []string
}

// lookup fname in directory and returns an entry of the fname,
// real file name and directory entry that contains the entry,
// and bool indicates file exists or not.
func (d *directory) lookup(ctx context.Context, fname path.Path) (*entry, path.Path, *directory, bool) {
	// expect d.isRoot == true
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
	fname = path.Path(strings.TrimRight(string(fname), "/"))
	pe := pathElements{
		origFname: fname,
	}
	s := string(fname)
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
		s = rest
		pe.n++
		subdir, target, missing := resolveNextDir(ctx, d, lookupNextDir, pe, elem, s)
		if subdir == nil {
			if missing {
				return missingEntry, nil, "", true
			}
			return nil, nil, path.Path(target), false
		}
		d = subdir
	}
	if log.V(1) {
		clog.Infof(ctx, "lookup %s fname empty", pe.origFname)
	}
	return nil, nil, "", false
}

type storeOpts struct {
	isProbe bool
	isMkdir bool
}

func (d *directory) store(ctx context.Context, fname path.Path, e *entry) (*entry, path.Path, error) {
	return d.storeWith(ctx, fname, e, storeOpts{})
}

func (d *directory) storeMkdir(ctx context.Context, fname path.Path, e *entry) (*entry, path.Path, error) {
	return d.storeWith(ctx, fname, e, storeOpts{isMkdir: true})
}

// storeProbe stores an entry populated by a read-only local-disk probe after
// a lookup miss. Unlike store, it never evicts or mutates an entry already
// populated by a concurrent mutation or probe, except that a positive probe
// may replace an earlier negative disk probe.
func (d *directory) storeProbe(ctx context.Context, fname path.Path, e *entry) (*entry, path.Path, error) {
	e.diskProbe = true
	return d.storeWith(ctx, fname, e, storeOpts{isProbe: true})
}

func (d *directory) storeWith(ctx context.Context, fname path.Path, e *entry, opts storeOpts) (*entry, path.Path, error) {
	for range maxSymlinks {
		ent, resolved, err := d.storeEntry(ctx, fname, e, opts)
		if resolved != "" {
			fname = resolved
			continue
		}
		return ent, fname, err
	}
	return nil, fname, fmt.Errorf("store %s: %w", fname, syscall.ELOOP)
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
	} else if ee.target == e.target && ee.size == e.size &&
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
		if opts.isMkdir && len(ee.cmdhash) > 0 && hadNoCmdHash {
			return ee, true
		}
	}
	// Keep ee's directory node anchored for intermediate directories or
	// same-action directory replacements (e.g. mode changes).
	if ee.getDir() != nil && e.getDir() != nil && (len(ee.cmdhash) == 0 || (!cmdchanged && !edgechanged && !actionchanged)) {
		if e.directory != ee.getDir() {
			cloneOnce()
			e.directory = ee.getDir()
		}
	}
	return e, false
}

func sameEntryIdentity(prev, cur *entry) bool {
	prevErr, curErr := prev.getErr(), cur.getErr()
	return prev.lready != nil &&
		prev.lready == cur.lready &&
		prev.target == cur.target &&
		prev.size == cur.size &&
		prev.local == cur.local &&
		(prev.src == nil) == (cur.src == nil) &&
		bytes.Equal(prev.cmdhash, cur.cmdhash) &&
		bytes.Equal(prev.edgehash, cur.edgehash) &&
		prev.action == cur.action &&
		((prevErr == nil && curErr == nil) || (errors.Is(prevErr, fs.ErrNotExist) && errors.Is(curErr, fs.ErrNotExist)))
}

func isExecUpgrade(prev, cur *entry) bool {
	return prev.mode.IsRegular() &&
		prev.mode&0111 == 0 &&
		cur.mode == prev.mode|0111 &&
		sameEntryIdentity(prev, cur)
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

func (d *directory) storeEntry(ctx context.Context, fname path.Path, e *entry, opts storeOpts) (*entry, path.Path, error) {
	// Store a directory target named with a trailing slash ("gen/") under
	// the bare name, the same key lookupEntry resolves it to.
	fname = path.Path(strings.TrimRight(string(fname), "/"))
	pe := pathElements{
		origFname: fname,
		elems:     make([]string, 0, strings.Count(string(fname), "/")+1),
	}
	if log.V(8) {
		clog.Infof(ctx, "store %s %v", pe.origFname, e)
	}
	if strings.HasPrefix(string(fname), "/") {
		// Slash-rooted only: a drive-absolute path keeps its drive as
		// elems[0], which the Windows branch below suffixes.
		pe.elems = append(pe.elems, "/")
	}
	notExist := errors.Is(e.getErr(), fs.ErrNotExist)
	nextDir := func(ctx context.Context, d *directory, pe pathElements, elem string) (*directory, string, bool) {
		return storeNextDir(ctx, d, pe, elem, notExist, opts.isProbe)
	}
	s := string(fname)
	for s != "" {
		s = strings.TrimPrefix(s, "/")
		elem, rest, ok := strings.Cut(s, "/")
		if !ok {
			for {
				ee, loaded := d.loadOrStoreChild(s, e)
				if !loaded {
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
					return result, "", nil
				}

				// result should be new value for fname.
				if d.swapChild(s, ee, result) {
					return result, "", nil
				}
				if opts.isProbe {
					continue
				}
				cur, exists := d.child(s)
				if exists && (isUnchangedClone(ee, cur) || (result.getDir() != nil && canRetryDirRace(cur, e)) || cur.diskProbe || isExecUpgrade(ee, cur)) {
					continue
				}
				var curEntry any
				if exists {
					curEntry = cur
				}
				return nil, "", storeRaceError{
					fname:     path.Path(s),
					prevEntry: ee,
					entry:     result,
					curEntry:  curEntry,
					exists:    exists,
				}
			}
		}
		pe.n++
		pe.elems = append(pe.elems, elem)
		s = rest
		subdir, resolved, missing := resolveNextDir(ctx, d, nextDir, pe, elem, s)
		if subdir == nil {
			if missing {
				return missingEntry, "", nil
			}
			if resolved != "" {
				return nil, path.Path(resolved), nil
			}
			return nil, "", fmt.Errorf("store resolve next dir %s failed: %s", elem, pe.origFname)
		}
		d = subdir
	}
	return nil, "", fmt.Errorf("bad fname? %q", pe.origFname)
}

// resolveNextDir resolves a dir named `elem` by calling `next`.
// `next` will return *directory if `elem` entry is directory.
// `next` will return string if `elem` entry is symlink.
// `next` will return (nil, "", true) if `elem` is recorded as not found.
// `next` will return (nil, "", false) if `elem` is not recorded.
// resolveNextDir returns directory if resolved `elem` is directory.
// resolveNextDir returns resolved path name as string if resolved `elem` is symlink.
// resolveNextDir returns true if the next dir entry is recorded as not found.
// resolveNextDir returns (nil, "", false) if `elem` is not recorded.
func resolveNextDir(ctx context.Context, d *directory, next func(context.Context, *directory, pathElements, string) (*directory, string, bool), pe pathElements, elem, rest string) (*directory, string, bool) {
	nextDir, target, missing := next(ctx, d, pe, elem)
	if target != "" {
		if len(pe.elems) != pe.n {
			// reconstruct elems for lookup
			pe.elems = make([]string, 0, pe.n+1)
			origStr := string(pe.origFname)
			if strings.HasPrefix(origStr, "/") {
				// Slash-rooted only (see storeEntry).
				pe.elems = append(pe.elems, "/")
			}
			s := origStr
			for range pe.n - 1 {
				s = strings.TrimPrefix(s, "/")
				elem, rest, _ := strings.Cut(s, "/")
				pe.elems = append(pe.elems, elem)
				s = rest
			}
			if runtime.GOOS == "windows" && !strings.HasSuffix(pe.elems[0], `\`) {
				// elems[0] is drive letter. e.g. "C:"
				pe.elems[0] += `\`
			}
			pe.elems = append(pe.elems, elem)
		}
		if filepath.IsAbs(target) {
			resolved := filepath.ToSlash(filepath.Join(target, rest))
			if log.V(1) {
				clog.Infof(ctx, "resolve symlink -> %s", resolved)
			}
			return nil, resolved, false
		}
		pe.elems[len(pe.elems)-1] = target
		pe.elems = append(pe.elems, rest)
		resolved := filepath.ToSlash(filepath.Join(pe.elems...))
		if log.V(1) {
			clog.Infof(ctx, "resolve symlink -> %s", resolved)
		}
		return nil, resolved, false
	}
	if nextDir != nil {
		return nextDir, "", false
	}
	if nextDir == nil && target == "" && missing {
		return nil, "", true
	}
	if log.V(1) {
		clog.Warningf(ctx, "resolve next %q not recorded yet for %q", elem, pe.origFname)
	}
	return nil, "", false
}

// next for lookup case.
func lookupNextDir(ctx context.Context, d *directory, pe pathElements, elem string) (*directory, string, bool) {
	dent, ok := d.child(elem)
	if !ok {
		return nil, "", false
	}
	if dent != nil {
		err := dent.getErr()
		if errors.Is(err, fs.ErrNotExist) {
			return nil, "", true
		}
		if err != nil {
			return nil, "", false
		}
		target := dent.target
		subdir := dent.getDir()
		if subdir == nil && target == "" {
			return nil, "", false
		}
		return subdir, target, false
	}
	return nil, "", false
}

// next for store case.
// storeNextDir will create next dir entry if needed.
// storeNextDir will not create next dir if notExistEntry is true and entry has ErrNotExist.
func storeNextDir(ctx context.Context, d *directory, pe pathElements, elem string, notExistEntry, isProbe bool) (*directory, string, bool) {
	if dent, ok := d.child(elem); ok {
		var err error
		if dent != nil {
			err = dent.getErr()
		}
		if notExistEntry && dent != nil && errors.Is(err, fs.ErrNotExist) {
			return nil, "", true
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
				if log.V(9) {
					clog.Infof(ctx, "store %s no dir, no symlink", pe.origFname)
				}
				return nil, "", false
			}
			return subdir, target, false
		}
		if isProbe && dent != nil && errors.Is(err, fs.ErrNotExist) && !dent.diskProbe {
			return nil, "", true
		}
		deleted := d.deleteChildIf(elem, dent)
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
	mtime := time.Now()
	if runtime.GOOS == "windows" && !strings.HasSuffix(pe.elems[0], `\`) {
		// elems[0] is drive letter. e.g "c:"
		pe.elems[0] += `\`
	}
	fullname := filepath.Join(pe.elems...)
	dfi, err := os.Lstat(fullname)
	onDisk := false
	if err == nil {
		mtime = dfi.ModTime()
		switch {
		case dfi.IsDir():
			onDisk = true
		case dfi.Mode().Type() == fs.ModeSymlink:
			target, err := os.Readlink(fullname)
			if err != nil {
				clog.Warningf(ctx, "readlink %s: %v", fullname, err)
				return nil, "", false
			}
			newDent := &entry{
				mode:   0644 | fs.ModeSymlink,
				mtime:  mtime,
				target: target,
			}
			newDent.initLocalReady(true)
			dent, _ := d.loadOrStoreChild(elem, newDent)
			if dent.mode != newDent.mode || dent.target != newDent.target {
				clog.Warningf(ctx, "store %s symlink dir: race? store %s %s / loaded %s %s", pe.origFname, newDent.mode, newDent.target, dent.mode, dent.target)
			}
			return nil, target, false
		default:
			clog.Warningf(ctx, "unexpected mode %s: %s", fullname, dfi.Mode().Type())
			return nil, "", false
		}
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
	newDent.initLocalReady(err != nil || onDisk)
	if newDent.err == nil {
		// don't set directory.mtime for intermediate dir.
		// mtime will be updated by updateDir
		// when all dirents have been loaded.
		newDent.directory = &directory{}
		newDent.metaState.Store(metaReadyDir)
	}
	// TODO: store newDent.err=fs.ErrNotExist when notExistEntry and err=fs.ErrNotExist?
	var dent *entry
	for {
		var loaded bool
		dent, loaded = d.loadOrStoreChild(elem, newDent)
		if !loaded {
			break
		}
		if dent == nil {
			break
		}
		dentErr := dent.getErr()
		if dentErr != nil && newDent.err == nil {
			if isProbe && errors.Is(dentErr, fs.ErrNotExist) && !dent.diskProbe {
				return nil, "", true
			}
			// A concurrent lstat may have cached an ErrNotExist
			// here (e.g. one filegroup evaluates a missing
			// 'sysroot', while another concurrently evaluates
			// 'sysroot/usr/lib'). We need to upgrade it to a
			// virtual directory to hold nested entries.
			if d.swapChild(elem, dent, newDent) {
				dent = newDent
				break
			}
			continue
		}
		break
	}
	var target string
	if dent != nil {
		target = dent.target
	}
	subdir := dent.getDir()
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
			return nil, "", true
		}
		clog.Warningf(ctx, "store %s no dir, no symlink", pe.origFname)
		return nil, "", false
	}
	return d, target, false
}

// deleteNotGenerated prunes a missing path at fname. A directory entry (generated
// or not) is always recursed into - keeping the directory node anchored and pruning
// only its non-generated leaves - so a missing generated output dir's stale
// non-generated children are still removed. Only a non-generated leaf is removed.
// The generated check applies to leaves, not directories. Keeping the directory
// node anchored avoids orphaning a concurrent store that has published a directory
// node but not yet stored its child entry.
func (d *directory) deleteNotGenerated(ctx context.Context, fname path.Path) {
	e, _, dir, ok := d.lookup(ctx, fname)
	if !ok || e == nil {
		return
	}
	if sub := e.getDir(); sub != nil {
		sub.deleteNotGeneratedLeaves(ctx, fname)
		return
	}
	if e.isGenerated() {
		return
	}
	if dir != nil {
		dir.deleteChildIf(string(fname.Base()), e)
	}
}

func (d *directory) deleteNotGeneratedLeaves(ctx context.Context, dirname path.Path) {
	for _, c := range d.children() {
		name, e := c.name, c.e
		fname := dirname.Join(name)
		// Recurse into any directory (generated or not) before the generated
		// check, so stale non-generated descendants under a generated subdir are
		// still pruned while the directory node stays anchored.
		if sub := e.getDir(); sub != nil {
			sub.deleteNotGeneratedLeaves(ctx, fname)
			continue
		}
		if e.isGenerated() {
			continue
		}
		clog.Infof(ctx, "forget missing %s", fname)
		d.deleteChildIf(name, e)
	}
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
