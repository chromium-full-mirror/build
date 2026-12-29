// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package hashfs provides a filesystem with digest hash.
package hashfs

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	stdpath "path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/hashfs/osfs"
	pb "go.chromium.org/build/siso/hashfs/proto"
	"go.chromium.org/build/siso/o11y/trace"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/fetch"
	"go.chromium.org/build/siso/reapi/merkletree"
	"go.chromium.org/build/siso/resource"
	"go.chromium.org/build/siso/sync/readmap"
	"go.chromium.org/build/siso/sync/semaphore"
	"go.chromium.org/build/siso/toolsupport/abfsutil"
	"go.chromium.org/build/siso/toolsupport/cartfsutil"
)

// Linux imposes a limit of at most 40 symlinks in any one path lookup.
// see: https://lwn.net/Articles/650786/
const maxSymlinks = 40

// ForgetMissingsSemaphore is a semaphore to control concurrent ForgetMissings.
// os.Lstat in ForgetMissings would create lots of thread. b/325565625
var ForgetMissingsSemaphore = semaphore.New("fs-forget", runtime.GOMAXPROCS(0)*2)

// FlushSemaphore is the static gate on concurrent flushes, prioritized by
// step weight via WithFlushPriority. It is the default unless the
// adaptive-flush experiment installs an adaptive Option.FlushGate
// (see ActiveFlushGate).
var FlushSemaphore = semaphore.NewPrioritized("fs-flush", max(runtime.GOMAXPROCS(0)*8, 200))

type flushPriorityKey struct{}

// WithFlushPriority returns a context carrying a flush priority weight for
// FlushSemaphore (higher runs first when flush concurrency is saturated).
func WithFlushPriority(ctx context.Context, weight int) context.Context {
	if weight == 0 && flushPriority(ctx) == 0 {
		return ctx
	}
	return context.WithValue(ctx, flushPriorityKey{}, weight)
}

func flushPriority(ctx context.Context) int {
	if w, ok := ctx.Value(flushPriorityKey{}).(int); ok {
		return w
	}
	return 0
}

// FlushGater is the read-only behaviour shared by the static
// FlushSemaphore and the adaptive resource.Network gate, used by the
// progress display and the resource-usage stats table.
type FlushGater interface {
	trace.Semaphore
	Stat() semaphore.Stat
}

// DigestSemaphores returns the semaphores that limit this HashFS's concurrent
// file digests. On ABFS, there is one for ABFS digest calls and one for files
// hashed locally.
func (hfs *HashFS) DigestSemaphores() []*semaphore.Semaphore {
	if hfs.digester.abfs == nil {
		return []*semaphore.Semaphore{hfs.digester.sema}
	}
	return []*semaphore.Semaphore{hfs.digester.sema, localDigestSemaphore}
}

// ActiveFlushGate reports the flush admission mechanism in use: the
// adaptive Gradient2 gate when the adaptive-flush experiment set
// opt.FlushGate, otherwise the static FlushSemaphore.
func (hfs *HashFS) ActiveFlushGate() FlushGater {
	if hfs.opt.FlushGate != nil {
		return hfs.opt.FlushGate
	}
	return FlushSemaphore
}

// acquireFlush admits one flush through the active gate: the adaptive
// resource.Network when installed, otherwise the static FlushSemaphore.
// Both expose the same release(error) callback.
func acquireFlush(ctx context.Context, gate *resource.Network) (context.Context, func(error), error) {
	return acquireFlushWith(ctx, gate, FlushSemaphore)
}

func acquireFlushWith(ctx context.Context, gate *resource.Network, sema *semaphore.Prioritized) (context.Context, func(error), error) {
	if ctx.Err() != nil {
		return ctx, func(error) {}, context.Cause(ctx)
	}
	if gate != nil {
		return gate.Acquire(ctx)
	}
	return sema.WaitAcquire(ctx, flushPriority(ctx))
}

func isExecutable(fi fs.FileInfo, fname string, m map[path.Path]bool) bool {
	if fi.Mode()&0111 != 0 {
		return true
	}
	return m[path.Path(fname)]
}

// NotifyFunc is the type of the function to notify the filesystem changes.
type NotifyFunc func(context.Context, *FileInfo)

// HashFS is a filesystem for digest hash.
type HashFS struct {
	opt       Option
	directory *directory

	notifies []NotifyFunc

	// OS wraps of OS I/O operations in the HashFS.
	OS           *osfs.OSFS
	singleflight singleflight.Group

	digester digester

	// loadErr keeps load error.
	loadErr error

	// clean if loaded state is matched with local disk's state.
	clean atomic.Bool

	// buildTargets is build targets stored in state file.
	// nil vs []string{} differs.
	// nil is not set (last build failed).
	// []string{} is set (last build succeeded without explicit target requested).
	buildTargets []string

	// loaded if state is loaded.
	loaded atomic.Bool

	// holds generated files (full path) in previous builds.
	previouslyGeneratedFiles []path.Path

	// holds tainted files
	taintedFiles []string

	executables atomic.Pointer[map[path.Path]bool]

	// writer for updated entries journal.
	journal journalWriter

	// tmpDirs tracks directories that received temp files for crash recovery.
	tmpDirs *tmpDirLog

	// setStateMu guards stateLoad and stateLoading, and coordinates
	// SetExecutables with SetState/WaitReady.
	setStateMu   sync.Mutex
	stateLoad    *stateLoad
	stateLoading bool

	// records missing outputs to make hashfs non-clean when missing
	// outputs exists, so trigger rebuilds b/374179435
	missingOutputs sync.Map

	// dirInputCache memoizes expandDirInputs results within a build, keyed by
	// the directory's full path -> []path.Path of its files, or a
	// *dirInputWalk while a walk of the directory runs.
	dirInputCache sync.Map
	// dirInputCached gates invalidation so builds with no directory inputs pay
	// only an atomic load.
	dirInputCached atomic.Bool

	// absent tracks anchored directories with absentOnDisk set and in-flight
	// absent checks so ancestor clearing stays a single atomic check when idle.
	absent absentTracker

	// ledgerMu protects the build label tracking ledger (buildLabelDictionary and fileBuildLabels)
	// from concurrent read/writes during VFS evictions and state flushes.
	ledgerMu             sync.RWMutex
	buildLabelDictionary map[uint32]*pb.BuildLabelMetadata
	fileBuildLabels      map[string]uint64

	// dirs caches directories that dirLookup reached without crossing symlinks.
	// Entries are invalidated individually via directory.isDetached (deleted on
	// detached hits) and globally on Refresh via refreshGen and dirs.Clear.
	// Because readmap allocates items from immutable 64-item slabs, detached
	// *directory pointers in a slab remain reachable until Refresh calls Clear
	// or the process exits; HashFS lives for a single build unless refreshed.
	dirs       readmap.ShardedMap[dirKey, cachedDir]
	refreshGen atomic.Uint64
}

// New creates a HashFS.
func New(ctx context.Context, opt Option) (*HashFS, error) {
	defer trace.Begin(ctx, "hashfs.New").End()
	if opt.OutputLocal == nil {
		opt.OutputLocal = func(context.Context, string, bool) bool { return false }
	}
	if opt.Ignore == nil {
		opt.Ignore = func(context.Context, string) bool { return false }
	}
	if opt.DataSource == nil {
		opt.DataSource = noDataSource{}
	}
	if opt.DigestFunction.IsZero() {
		opt.DigestFunction = digest.SHA256
	}
	var tmpDirs *tmpDirLog
	if opt.TempDirsFile != "" {
		tmpDirs = newTmpDirLog(ctx, opt.TempDirsFile)
		opt.OSFSOption.BeforeTempFile = tmpDirs.record
	}
	opt.OSFSOption.OnCog = opt.CogFS != nil
	opt.OSFSOption.CartFS = opt.CartFS
	opt.OSFSOption.ABFS = opt.ABFS
	opt.OSFSOption.DigestFunction = opt.DigestFunction
	digestSema := localDigestSemaphore
	if opt.ABFS != nil {
		digestSema = abfsDigestSemaphore
	}
	fsys := &HashFS{
		opt:       opt,
		directory: &directory{isRoot: true},
		OS:        osfs.New(ctx, "fs", opt.OSFSOption),
		tmpDirs:   tmpDirs,

		digester: digester{
			fn:        opt.DigestFunction,
			abfs:      opt.ABFS,
			quitEarly: opt.DeferDigest,
			sema:      digestSema,
			q:         make(chan digestReq, 1000),
			wake:      make(chan struct{}, 1),
			quit:      make(chan struct{}),
			done:      make(chan struct{}),
		},
		buildLabelDictionary: make(map[uint32]*pb.BuildLabelMetadata),
		fileBuildLabels:      make(map[string]uint64),
	}
	fsys.directory.absent = &fsys.absent
	if opt.StateFile != "" {
		start := time.Now()
		journalFile := opt.StateFile + ".journal"

		fstate, err := Load(ctx, opt)
		if errors.Is(err, fs.ErrNotExist) {
			slog.InfoContext(ctx, "missing fs state, new build?", "err", err)
			// missing .siso_fs_state is not considered as load error.
			fstate = &pb.State{}
		} else if err != nil {
			slog.WarnContext(ctx, "failed to load fs state", "path", opt.StateFile, "err", err)
			fsys.loadErr = err
			fstate = &pb.State{}
		} else {
			slog.InfoContext(ctx, "loaded fs state", "path", opt.StateFile, "elapsed", time.Since(start))
		}

		// If the build switched -reapi_digest_function since this out
		// dir was last built, discarding the state forces a cold
		// rehash/rebuild instead of trusting stale hashes (or fast
		// no-ops) under the new function.
		var discarded bool
		fstate, discarded = discardOnFunctionMismatch(ctx, opt.DigestFunction, fstate)

		// Recover last build updates from the journal if the previous
		// build didn't finish properly (journal file not removed).
		// Skip the journal when state was corrupted or discarded, since
		// we don't have a valid base state to apply it to.
		var reconciled bool
		if fsys.loadErr == nil && !discarded {
			reconciled = loadJournal(ctx, opt.DigestFunction, journalFile, fstate)
		}
		if err := fsys.SetState(ctx, fstate); err != nil {
			return nil, err
		}
		if reconciled {
			// Save fstate to make it base state for next journaling.
			err := Save(ctx, fstate, opt)
			if err != nil {
				slog.ErrorContext(ctx, "failed to save reconciled fs state", "path", opt.StateFile, "err", err)
			}
		}
		err = os.Remove(journalFile)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.WarnContext(ctx, "failed to remove journal", "err", err)
		}

		f, err := osfs.Create(journalFile)
		if err != nil {
			slog.WarnContext(ctx, "failed to create fs state journal", "err", err)
		} else if err := writeJournalHeader(f, opt.DigestFunction); err != nil {
			// Without the header a future load can't tell which digest
			// function produced the entries, so don't journal at all.
			slog.WarnContext(ctx, "failed to write fs state journal header", "err", err)
			f.Close()
		} else {
			fsys.journal.w = f
		}
	}
	go fsys.digester.start(ctx)
	return fsys, nil
}

// DigestFunction returns the content digest function used by this filesystem.
func (hfs *HashFS) DigestFunction() digest.Function {
	return hfs.opt.DigestFunction
}

// LoadErr returns load error.
func (hfs *HashFS) LoadErr() error {
	return hfs.loadErr
}

type stateLoad struct {
	done chan struct{}
	err  error
}

// WaitReady waits fs state is updated in memory.
func (hfs *HashFS) WaitReady(ctx context.Context) error {
	hfs.setStateMu.Lock()
	sl := hfs.stateLoad
	hfs.setStateMu.Unlock()
	if sl == nil {
		return nil
	}
	defer trace.Begin(ctx, "hashfs.WaitReady").End()
	started := time.Now()
	select {
	case <-ctx.Done():
		slog.WarnContext(ctx, "hashfs did not become ready", "elapsed", time.Since(started), "err", context.Cause(ctx))
		return context.Cause(ctx)

	case <-sl.done:
		if sl.err != nil {
			slog.ErrorContext(ctx, "hashfs does not become ready", "elapsed", time.Since(started), "err", sl.err)
			return sl.err
		}
		hfs.setStateMu.Lock()
		if hfs.stateLoad == sl {
			hfs.stateLoad = nil
		}
		hfs.setStateMu.Unlock()
		slog.InfoContext(ctx, "hashfs becomes ready", "elapsed", time.Since(started))
	}
	return nil
}

// Notify causes the hashfs to relay filesystem motification to f.
func (hfs *HashFS) Notify(f NotifyFunc) {
	hfs.notifies = append(hfs.notifies, f)
}

// entryBaseName extracts the final path component used as the child key in a
// parent directory, ignoring any trailing slash.
func entryBaseName(p path.Path) string {
	trimmed := strings.TrimRight(string(p), "/")
	return trimmed[strings.LastIndexByte(trimmed, '/')+1:]
}

func (hfs *HashFS) getExecutables() map[path.Path]bool {
	if p := hfs.executables.Load(); p != nil {
		return *p
	}
	return nil
}

// SetExecutables sets a map of full paths for files to be
// considered as executable, even if it is not executable on local disk.
func (hfs *HashFS) SetExecutables(ctx context.Context, m map[path.Path]bool) {
	cloned := maps.Clone(m)
	hfs.setStateMu.Lock()
	hfs.executables.Store(&cloned)
	loading := hfs.stateLoading
	hfs.setStateMu.Unlock()
	if loading {
		return
	}
	hfs.applyExecutables(ctx, cloned)
}

func (hfs *HashFS) applyExecutables(ctx context.Context, execs map[path.Path]bool) {
	for fname, exec := range execs {
		if !exec {
			continue
		}
		for {
			e, resolved, dir, ok := hfs.directory.lookup(ctx, fname)
			if !ok || dir == nil || e.getErr() != nil || !e.mode.IsRegular() || e.mode&0111 != 0 {
				break
			}
			ne := e.clone()
			if ne.err != nil {
				break
			}
			ne.mode |= 0111
			ne.publishMetaState()
			if dir.swapChild(entryBaseName(resolved), e, ne) {
				slog.InfoContext(ctx, "set executable bit", "path", string(fname))
				if ne.src != nil && ne.digest().IsZero() {
					hfs.digester.lazyCompute(context.WithoutCancel(ctx), string(resolved), ne)
				}
				break
			}
		}
	}
}

// SetBuildTargets sets build targets.
func (hfs *HashFS) SetBuildTargets(ctx context.Context, buildTargets []string, success bool) {
	if !success {
		hfs.buildTargets = nil
		slog.InfoContext(ctx, "set no build targets")
		return
	}
	hfs.buildTargets = make([]string, len(buildTargets))
	copy(hfs.buildTargets, buildTargets)
	slog.InfoContext(ctx, "set build targets", "targets", hfs.buildTargets)
}

// shouldSkipSave reports whether the current state should not be
// persisted to disk. Each condition is a reason the in-memory state
// is unreliable or unchanged.
func (hfs *HashFS) shouldSkipSave() bool {
	// is .siso_fs_state doesn't exist, need to save.
	_, err := os.Stat(hfs.opt.StateFile)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	// State matches disk, nothing to write.
	if hfs.clean.Load() {
		return true
	}
	// State was never fully loaded, saving would lose data.
	if !hfs.loaded.Load() {
		return true
	}
	// Deferred-digest mode with no journal updates means no changes.
	if hfs.opt.DeferDigest && hfs.journal.n == 0 {
		return true
	}
	// Tainted files present: state may be corrupted.
	if len(hfs.taintedFiles) > 0 {
		return true
	}
	return false
}

// Close closes the HashFS.
// Persists current state in opt.StateFile.
func (hfs *HashFS) Close(ctx context.Context) error {
	slog.InfoContext(ctx, "fs close")
	hfs.digester.stop(ctx)
	hfs.tmpDirs.close(ctx)
	if hfs.opt.CartFS != nil {
		cerr := hfs.opt.CartFS.Close()
		if cerr != nil {
			slog.ErrorContext(ctx, "close cartfs", "err", cerr)
		}
	}
	if hfs.opt.ABFS != nil {
		cerr := hfs.opt.ABFS.Close()
		if cerr != nil {
			slog.ErrorContext(ctx, "close abfs", "err", cerr)
		}
	}
	if hfs.opt.StateFile == "" {
		return nil
	}
	err := hfs.journal.Close()
	if err != nil {
		slog.WarnContext(ctx, "failed to close journal", "err", err)
	}
	slog.InfoContext(ctx, "close journal")
	if hfs.shouldSkipSave() {
		slog.WarnContext(ctx, "not saving state",
			"clean", hfs.clean.Load(),
			"loaded", hfs.loaded.Load(),
			"journal", hfs.journal.n,
			"tainted", len(hfs.taintedFiles))
		return nil
	}
	err = Save(ctx, hfs.State(ctx), hfs.opt)
	if err != nil {
		slog.ErrorContext(ctx, "failed to save fs state", "path", hfs.opt.StateFile, "err", err)
		if rerr := os.Remove(hfs.opt.StateFile); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			slog.ErrorContext(ctx, "failed to remove stale fs state", "path", hfs.opt.StateFile, "err", rerr)
		}
		return err
	}
	slog.InfoContext(ctx, "saved fs state", "path", hfs.opt.StateFile)
	return nil
}

// IsClean returns whether hashfs is clean for buildTargets (i.e. sync with local disk).
func (hfs *HashFS) IsClean(buildTargets []string) bool {
	if !hfs.clean.Load() {
		return false
	}
	// we distinguish nil vs []string{}.
	if hfs.buildTargets == nil {
		return false
	}
	return slices.Equal(hfs.buildTargets, buildTargets)
}

// PreviouslyGeneratedFiles returns a list of generated files
// (i.e. has cmdhash) in the previous builds, omitting members owned by a
// generated ancestor directory (same cmdhash) so directory outputs are
// tracked as a unit while nested outputs from other steps stay visible.
// It will reset internal data, so next call will return nil.
func (hfs *HashFS) PreviouslyGeneratedFiles() []path.Path {
	p := hfs.previouslyGeneratedFiles
	hfs.previouslyGeneratedFiles = nil
	return p
}

// TaintedFiles returns a list of manually modified generated files.
func (hfs *HashFS) TaintedFiles() []string {
	return hfs.taintedFiles
}

// AddMissingOutput adds a missing output.
func (hfs *HashFS) AddMissingOutput(ctx context.Context, root string, fname path.Path) {
	hfs.missingOutputs.Store(string(path.JoinRoot(root, fname)), true)
}

// FileSystem returns FileSystem interface at dir.
func (hfs *HashFS) FileSystem(ctx context.Context, dir string) FileSystem {
	return FileSystem{
		hashFS: hfs,
		ctx:    ctx,
		dir:    dir,
	}
}

// DataSource returns DataSource of the HashFS.
func (hfs *HashFS) DataSource() DataSource {
	return hfs.opt.DataSource
}

// OnCog returns whether it is on Cog or not.
func (hfs *HashFS) OnCog() bool {
	return hfs.opt.CogFS != nil
}

// OnCartFS returns whether it is on CartFS or not.
func (hfs *HashFS) OnCartFS() bool {
	return hfs.opt.CartFS != nil
}

func needPathClean(name string) bool {
	// even on windows, we use /-path in hashfs.
	if strings.Contains(name, `\`) {
		return true
	}
	if strings.Contains(name, "//") {
		return true
	}
	return hasDotElement(name)
}

// hasDotElement reports whether name contains a "." or ".." path element.
func hasDotElement(name string) bool {
	for pos := 0; pos < len(name); {
		i := strings.IndexByte(name[pos:], '.')
		if i < 0 {
			return false
		}
		i += pos
		if i == 0 || name[i-1] == '/' {
			rest := name[i+1:]
			if rest == "" || rest[0] == '/' {
				return true
			}
			if rest[0] == '.' && (len(rest) == 1 || rest[1] == '/') {
				return true
			}
		}
		pos = i + 1
	}
	return false
}

func makeFullpath(root string, fname path.Path) path.Path {
	return path.JoinRoot(root, fname)
}

// MakeFullpath returns the absolute, slash-cleaned path NeedFlush hands the
// OutputLocal predicate, so callers that pre-compute predicate keys (the graph
// classifier) use the same form.
func MakeFullpath(root, fname string) string {
	return string(makeFullpath(root, path.New(fname)))
}

func (hfs *HashFS) dirLookup(ctx context.Context, root string, fname path.Path) (*entry, path.Path, *directory, bool) {
	if fname.IsAbs() {
		return hfs.directory.lookup(ctx, fname)
	}
	if needPathClean(root) || needPathClean(string(fname)) {
		return hfs.directory.lookup(ctx, path.JoinRoot(root, fname))
	}
	gen := hfs.refreshGen.Load()
	key, base := dirKeyOf(root, fname)
	if base != "" {
		if cd, ok := hfs.dirs.Load(key); ok && cd.gen == gen {
			if !cd.dir.isDetached() {
				e, ok := cd.dir.child(base)
				if !cd.dir.isDetached() {
					if !ok {
						return nil, fname, nil, false
					}
					return e, fname, cd.dir, true
				}
			}
			hfs.dirs.Delete(key)
		}
	}
	e, resolvedRoot, _, ok := hfs.directory.lookup(ctx, path.Path(root))
	if !ok {
		if resolvedRoot != path.Path(root) {
			return nil, path.JoinRoot(string(resolvedRoot), fname), nil, false
		}
		return nil, fname, nil, false
	}
	if !e.isDirectory() {
		if e.isSymlink() {
			return hfs.directory.lookup(ctx, path.JoinRoot(string(resolvedRoot), fname))
		}
		if resolvedRoot != path.Path(root) {
			return nil, path.JoinRoot(string(resolvedRoot), fname), nil, false
		}
		return nil, fname, nil, false
	}
	if resolvedRoot != path.Path(root) {
		return hfs.directory.lookup(ctx, path.JoinRoot(string(resolvedRoot), fname))
	}
	e, dir, symlinkTarget, ok := e.directory.lookupEntry(ctx, fname, false)
	// dirLookup already returned early above if root crossed a symlink, and
	// lookupEntry returns no dir if it followed a symlink. A symlink may
	// change its target without replacing a directory, so dirLookup caches
	// no dir found through one.
	if dir != nil && base != "" && !dir.isDetached() {
		hfs.dirs.Store(key.clone(), cachedDir{gen: gen, dir: dir})
	}
	if ok {
		return e, fname, dir, true
	}
	if symlinkTarget != "" {
		base := string(resolvedRoot)
		if base == "" || strings.HasSuffix(base, "/") {
			return hfs.directory.lookup(ctx, path.Path(base+string(fname)))
		}
		return hfs.directory.lookup(ctx, path.Path(base+"/"+string(fname)))
	}
	return nil, fname, nil, false
}

func (hfs *HashFS) hasAbsentTracking() bool {
	return hfs.absent.checkers.Load() != 0 || hfs.absent.dirs.Load() != 0
}

func (hfs *HashFS) invalidateDirInputCachePair(a, b path.Path) {
	if b != "" && b != a {
		if a == "" {
			hfs.invalidateDirInputCache(string(b))
			return
		}
		hfs.invalidateDirInputCache(string(a), string(b))
		return
	}
	if a != "" {
		hfs.invalidateDirInputCache(string(a))
	}
}

func (hfs *HashFS) storeProbeEntry(ctx context.Context, dir *directory, origFname, storeFname, resolvedFname path.Path, e *entry) (*entry, path.Path, error) {
	if dir != nil && dir.isDetached() {
		return nil, storeFname, errDirEvicted
	}
	opts := storeOpts{isProbe: true}
	if e.err == nil {
		hfs.clearAbsentAncestorsResolved(resolvedFname, origFname)
		opts.hfs = hfs
		opts.origFname = origFname
		if dir != nil {
			opts.resolvedFname = resolvedFname
		}
	}
	if dir != nil && (e.err == nil || !hfs.hasAbsentTracking()) && !isSyntheticRootPrefix(string(storeFname)) && !isFilesystemRoot(string(storeFname)) {
		ee, _, err := dir.storeWith(ctx, storeFname.Base(), e, opts)
		return ee, storeFname, err
	}
	return hfs.directory.storeWith(ctx, storeFname, e, opts)
}

// commitEntry persists a mutation: stores the entry in the directory
// tree, triggers digest computation, notifies observers, and journals.
func (hfs *HashFS) commitEntry(ctx context.Context, fname path.Path, e *entry) error {
	origFname := fname
	opts := storeOpts{hfs: hfs, origFname: origFname}
	ee, resolvedFname, err := hfs.directory.storeWith(ctx, fname, e, opts)
	if err != nil {
		return err
	}
	hfs.postStoreEntry(ctx, origFname, resolvedFname, ee)
	return nil
}

// postStoreEntry runs post-publication work (digest scheduling, observer
// notifications, and journaling) for an entry already installed in the
// directory tree at resolvedFname.
func (hfs *HashFS) postStoreEntry(ctx context.Context, origFname, resolvedFname path.Path, e *entry) {
	hfs.digester.lazyCompute(ctx, string(resolvedFname), e)
	for _, f := range hfs.notifies {
		f(ctx, &FileInfo{fname: origFname, e: e})
	}
	if e.isMemOnly() {
		return
	}
	hfs.journalEntry(ctx, string(resolvedFname), e)
}

// getOrCreateEntry looks up fname in the directory tree, creating and
// storing a new local entry from disk if not found.
// Returns the entry and the resolved fname (symlinks in intermediate
// path components followed).
func (hfs *HashFS) getOrCreateEntry(ctx context.Context, fname path.Path) (*entry, path.Path, error) {
	origFname := fname
	e, fname, _, ok := hfs.directory.lookup(ctx, fname)
	if ok {
		if err := e.getErr(); err != nil {
			return nil, fname, err
		}
		return e, fname, nil
	}
	e = newLocalEntry()
	e.init(ctx, string(fname), hfs.getExecutables(), hfs.OS)
	if errors.Is(e.err, context.Canceled) {
		return nil, fname, e.err
	}
	e, fname, err := hfs.storeProbeEntry(ctx, nil, origFname, fname, fname, e)
	if errors.Is(err, errDirEvicted) {
		if cerr := ctx.Err(); cerr != nil {
			return nil, fname, cerr
		}
		return hfs.getOrCreateEntry(ctx, origFname)
	}
	if err != nil {
		slog.WarnContext(ctx, "failed to store probe", "path", string(fname), "entry", e, "err", err)
		return nil, fname, err
	}
	if err := e.getErr(); err != nil {
		return nil, fname, err
	}
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.LogAttrs(ctx, slog.LevelDebug, "stat new entry",
			slog.String("path", string(fname)),
			slog.Any("entry", e))
	}
	return e, fname, nil
}

// statOpts controls optional behaviors of HashFS.stat.
type statOpts struct {
	needCompute         bool // queue a digest compute for a new entry
	skipDirMtimeRefresh bool // skip dir cache-hit mtime-refresh Lstat (StatIfExists)
	inReaddir           bool // called from updateDir; don't mark entry as referenced
	preserveGenerated   bool // preserve generated leaves when pruning an absent dir
	origRoot            string
	origFname           path.Path
}

// Stat returns a FileInfo at root/fname.
func (hfs *HashFS) Stat(ctx context.Context, root string, fname path.Path) (FileInfo, error) {
	return hfs.stat(ctx, root, fname, statOpts{needCompute: true})
}

// StatIfExists is like Stat but skips the dir cache-hit mtime-refresh Lstat.
// Use when only existence/type is needed, not a fresh mtime/size.
func (hfs *HashFS) StatIfExists(ctx context.Context, root string, fname path.Path) (FileInfo, error) {
	return hfs.stat(ctx, root, fname, statOpts{needCompute: true, skipDirMtimeRefresh: true})
}

// StatMtime is like Stat but does not queue a digest for new entries.
// Use when only mtime, size, cmdhash, or isChanged is needed: a queued
// digest would race a later Update that replaces the entry, forcing a
// second read on the replacement.
// In -fs_defer_digest mode it queues the digest anyway, since reload repairs missing digests only in non-defer mode and a digestless input disables fast-nop.
func (hfs *HashFS) StatMtime(ctx context.Context, root string, fname path.Path) (FileInfo, error) {
	return hfs.stat(ctx, root, fname, statOpts{needCompute: hfs.opt.DeferDigest})
}

// stat looks up or creates the hashfs entry for root/fname.
// See statOpts for the optional directory-Lstat short-circuits.
func (hfs *HashFS) stat(ctx context.Context, root string, fname path.Path, opts statOpts) (FileInfo, error) {
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "stat",
			slog.String("root", root),
			slog.String("path", string(fname)))
	}
	origFname := fname
	initOrigFname := opts.origFname
retry:
	// fast path
	e, fname, _, ok := hfs.dirLookup(ctx, root, fname)
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "stat resolved",
			slog.String("root", root),
			slog.String("path", string(fname)))
	}
	if origFname != fname {
		opts.origFname = origFname
	}
	if ok {
		e, err := hfs.statHit(ctx, root, fname, e, opts)
		if err != nil {
			return FileInfo{}, err
		}
		return FileInfo{root: root, fname: fname, e: e}, nil
	}
	// slow path
	fullname := makeFullpath(root, fname)
	for {
		ev, err, _ := hfs.singleflight.Do(string(fullname), func() (any, error) {
			return hfs.statNewEntry(ctx, root, fname, fullname, opts)
		})
		if errors.Is(err, errDirEvicted) {
			if cerr := ctx.Err(); cerr != nil {
				return FileInfo{}, cerr
			}
			slog.WarnContext(ctx, "retry statNewEntry", "path", string(fullname), "err", err)
			fname = origFname
			opts.origFname = initOrigFname
			goto retry
		}
		if ctx.Err() == nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			// if singleflight one was canceled, but current ctx is still active, retry.
			slog.WarnContext(ctx, "retry statNewEntry", "path", string(fullname), "err", err)
			continue
		}
		if err != nil {
			return FileInfo{}, err
		}
		e = ev.(*entry)
		break
	}
	hfs.markReferenced(ctx, root, fname, e, opts)
	return FileInfo{root: root, fname: fname, e: e}, nil
}

// markReferenced records a non-ReadDir access on a file entry and queues
// lazyCompute when an unreferenced entry is promoted via Stat.
// It reads e.src without e.mu, like getErr, because src doesn't change after
// e is stored.
func (hfs *HashFS) markReferenced(ctx context.Context, root string, fname path.Path, e *entry, opts statOpts) {
	if opts.inReaddir || e.src == nil || !e.isUnreferenced() || ctx.Err() != nil {
		return
	}
	if !e.markReferenced() {
		return
	}
	if opts.needCompute {
		// unreferenced is already cleared; don't let cancellation drop the digest.
		hfs.digester.lazyCompute(context.WithoutCancel(ctx), string(makeFullpath(root, fname)), e)
	}
}

func (hfs *HashFS) origStatPath(root string, fname, fullname path.Path, opts statOpts) path.Path {
	origRoot := opts.origRoot
	if origRoot == "" {
		origRoot = root
	}
	origFname := opts.origFname
	if origFname == "" {
		origFname = fname
	}
	if origRoot != root || origFname != fname {
		return makeFullpath(origRoot, origFname)
	}
	return fullname
}

func (hfs *HashFS) invalidateStatDirCache(root string, fname, fullname path.Path, opts statOpts) {
	hfs.invalidateDirInputCachePair(fullname, hfs.origStatPath(root, fname, fullname, opts))
}

func (hfs *HashFS) clearAbsentAncestorsForStat(root string, fname, fullname path.Path, opts statOpts) {
	if !hfs.hasAbsentTracking() {
		return
	}
	origFullname := hfs.origStatPath(root, fname, fullname, opts)
	hfs.clearAbsentAncestorsResolved(fullname, origFullname)
}

func (hfs *HashFS) statHit(ctx context.Context, root string, fname path.Path, e *entry, opts statOpts) (*entry, error) {
	if err := e.getErr(); err != nil {
		return nil, err
	}
	hfs.markReferenced(ctx, root, fname, e, opts)
	if e.isDirectory() {
		if opts.skipDirMtimeRefresh {
			if e.isAbsentDir() {
				return e, fs.ErrNotExist
			}
			// Skip the refresh Lstat: existence-only caller (StatIfExists).
			return e, nil
		}
		// directory's mtime has been updated locally
		// where hashfs doesn't know. e.g. add new file
		// in the directory by local run.
		fullname := makeFullpath(root, fname)
		lfi, err := hfs.OS.Lstat(ctx, osPathFromSlashPrefix(trimTrailingSlash(string(fullname))))
		switch {
		case isNotExistOrNotDir(err):
			// A build-without-bytes directory output (recorded from an action,
			// not local) lives in CAS, not on disk, so report it present. A
			// directory with no action digest stays reported missing.
			if e.isBuildWithoutBytes() {
				return e, nil
			}
			if e.isLocalReady() {
				if hfs.markDirAbsent(ctx, fullname, e.directory, opts.preserveGenerated) {
					hfs.invalidateStatDirCache(root, fname, fullname, opts)
				}
			}
			// virtually created dir in hashfs, so no need to update mtime.
			if slog.Default().Enabled(ctx, slog.LevelDebug) {
				slog.LogAttrs(ctx, slog.LevelDebug, "stat hashfs dir missing on local disk",
					slog.String("path", string(fullname)))
			}
			return e, err
		case errors.Is(err, context.Canceled):
			// Context canceled is normal during shutdown
			// or when a racing goroutine loses; not
			// unexpected.
			return e, err
		case err != nil:
			slog.WarnContext(ctx, "unexpected dir stat fail", "path", string(fullname), "err", err)
			return e, err
		case !lfi.IsDir():
			if e.isBuildWithoutBytes() {
				return e, nil
			}
			if e.isLocalDir() {
				if hfs.markDirAbsent(ctx, fullname, e.directory, opts.preserveGenerated) {
					hfs.invalidateStatDirCache(root, fname, fullname, opts)
				}
			}
			return e, fs.ErrNotExist
		default:
			if e.directory.recordPresent() {
				hfs.invalidateStatDirCache(root, fname, fullname, opts)
			}
			hfs.clearAbsentAncestorsForStat(root, fname, fullname, opts)
			mtime := lfi.ModTime()
			// adjust for clock stepback by NTP
			err = waitUntilModTime(ctx, string(fullname), mtime)
			if err != nil {
				return e, err
			}
			e.mu.Lock()
			e.mtime = mtime
			if e.updatedTime.Before(mtime) {
				// if no cmdhash, it may not be generated by any step, so keep updated_time with mtime silently.
				if len(e.cmdhash) > 0 {
					slog.WarnContext(ctx, "unexpected update dir mtime",
						"path", string(fullname),
						"mtime", mtime,
						"updated_time", e.updatedTime)
				}
				e.updatedTime = mtime
			}
			e.mu.Unlock()
		}
	}
	return e, nil
}

func (hfs *HashFS) statNewEntry(ctx context.Context, root string, fname, fullname path.Path, opts statOpts) (*entry, error) {
	// check again for racing singlefight statNewEntry.
	origFname := fname
	e, fname, dir, ok := hfs.dirLookup(ctx, root, fname)
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "stat resolved",
			slog.String("root", root),
			slog.String("path", string(fname)))
	}
	if origFname != fname && opts.origFname == "" {
		opts.origFname = origFname
	}
	if ok {
		return hfs.statHit(ctx, root, fname, e, opts)
	}
	resolvedFull := fullname
	if origFname != fname {
		resolvedFull = makeFullpath(root, fname)
	}
	e = newLocalEntry()
	if opts.inReaddir {
		e.setUnreferenced()
	}
	e.init(ctx, string(resolvedFull), hfs.getExecutables(), hfs.OS)
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "stat new entry",
			slog.String("path", string(resolvedFull)),
			slog.Any("entry", e))
	}
	if errors.Is(e.err, context.Canceled) {
		return e, e.err
	}
	probeErr := e.err
	var origFullname path.Path
	if probeErr == nil {
		origFullname = hfs.origStatPath(root, fname, resolvedFull, opts)
	}
	var err error
	e, resolvedFull, err = hfs.storeProbeEntry(ctx, dir, origFullname, resolvedFull, resolvedFull, e)
	if err != nil {
		var ndErr notDirResolveError
		if isNotExistOrNotDir(probeErr) && errors.As(err, &ndErr) {
			return e, probeErr
		}
		if !errors.Is(err, errDirEvicted) {
			slog.WarnContext(ctx, "failed to store entry", "path", string(resolvedFull), "entry", e, "dir", dir, "err", err)
		}
		return e, err
	}
	if err := e.getErr(); err != nil {
		return e, err
	}
	if e.isAbsentDir() {
		if isNotExistOrNotDir(probeErr) {
			return e, probeErr
		}
		return e, fs.ErrNotExist
	}
	if !opts.skipDirMtimeRefresh && e.isAbsentOnDisk() {
		if probeErr != nil {
			return e, probeErr
		}
		return e, fs.ErrNotExist
	}
	if opts.needCompute {
		hfs.digester.lazyCompute(ctx, string(resolvedFull), e)
	}
	return e, nil
}

// SymlinkError is an error when reading symlink file.
type SymlinkError struct {
	Path   string
	Target string
}

func (e SymlinkError) Error() string {
	return fmt.Sprintf("reading symlink %q: target=%q", e.Path, e.Target)
}

// ReadDir returns directory entries of root/name.
func (hfs *HashFS) ReadDir(ctx context.Context, root string, name path.Path) ([]DirEntry, error) {
	return hfs.readDir(ctx, root, name, false)
}

func (hfs *HashFS) readDir(ctx context.Context, root string, name path.Path, preserveGenerated bool) (dents []DirEntry, err error) {
	ctx, span := trace.NewSpan(ctx, "read-dir")
	defer span.Close(nil)
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "readdir",
			slog.String("root", root),
			slog.String("name", string(name)))
		defer func() {
			slog.LogAttrs(ctx, slog.LevelDebug, "readdir done",
				slog.String("root", root),
				slog.String("name", string(name)),
				slog.Int("entries", len(dents)),
				slog.Any("err", err))
		}()
	}
	origDname := makeFullpath(root, name)
	e, dname, err := hfs.getOrCreateEntry(ctx, origDname)
	if err != nil {
		return nil, fmt.Errorf("read dir %s: %w", dname, err)
	}
	if e.isSymlink() {
		relDname, err := filepath.Rel(root, string(dname))
		if err != nil || !filepath.IsLocal(relDname) {
			slog.WarnContext(ctx, "read dir symlink rel root failed", "path", string(dname), "err", err)
			return nil, SymlinkError{Path: string(dname), Target: e.target}
		}
		return nil, SymlinkError{Path: relDname, Target: e.target}
	}
	if !e.isDirectory() {
		return nil, fmt.Errorf("read dir %s: not dir: %w", dname, os.ErrPermission)
	}
	// TODO(ukai): fix race in updateDir -> store.
	names := e.updateDir(ctx, hfs, string(dname), string(origDname), preserveGenerated)
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "update-dir",
			slog.String("dir", string(dname)),
			slog.Int("entries", len(names)))
	}
	if e.isAbsentDir() {
		return nil, fmt.Errorf("read dir %s: %w", dname, fs.ErrNotExist)
	}
	var ents []DirEntry
	for _, c := range e.directory.children() {
		if c.e.getErr() != nil || c.e.isAbsentDir() {
			continue
		}
		ents = append(ents, DirEntry{
			fi: FileInfo{
				root:  root,
				fname: dname.Join(c.name),
				e:     c.e,
			},
		})
	}
	return ents, nil
}

// probeAtEOF reports whether rd is exhausted: a one-byte read returns 0 bytes at io.EOF (a byte with io.EOF means data remains).
func probeAtEOF(rd io.Reader) bool {
	var b [1]byte
	n, err := rd.Read(b[:])
	return n == 0 && err == io.EOF
}

const maxPooledReadFileBuf = 4 << 20

var readFileBufPool = sync.Pool{
	New: func() any {
		var b []byte
		return &b
	},
}

func noopRelease() {}

// ReadFile reads a contents of root/fname.
func (hfs *HashFS) ReadFile(ctx context.Context, root string, fname path.Path) ([]byte, error) {
	buf, _, err := hfs.readFile(ctx, root, fname, false)
	return buf, err
}

// ReadFilePooled reads root/fname, using a pooled buffer when reading from
// local disk up to 4 MiB. Callers must not retain buf past release().
func (hfs *HashFS) ReadFilePooled(ctx context.Context, root string, fname path.Path) (buf []byte, release func(), err error) {
	return hfs.readFile(ctx, root, fname, true)
}

func (hfs *HashFS) readFile(ctx context.Context, root string, fname path.Path, pooled bool) ([]byte, func(), error) {
	ctx, span := trace.NewSpan(ctx, "read-file")
	defer span.Close(nil)
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "readfile",
			slog.String("root", root),
			slog.String("path", string(fname)))
	}
	origFullname := makeFullpath(root, fname)
	span.SetAttr("fname", string(origFullname))
	e, fullname, err := hfs.getOrCreateEntry(ctx, origFullname)
	if err != nil {
		return nil, noopRelease, fmt.Errorf("read file %s: %w", fullname, err)
	}
	if e.isAbsentDir() {
		return nil, noopRelease, fmt.Errorf("read file %s: %w", fullname, fs.ErrNotExist)
	}
	if len(e.buf) > 0 {
		return e.buf, noopRelease, nil
	}
	ed := e.digest()
	// If digest is known and the file is not flushed to disk, read from CAS.
	// Otherwise, read from local disk, which will also compute the digest if unknown.
	if !ed.IsZero() {
		// digest is known.
		lfi, err := hfs.OS.Lstat(ctx, string(fullname))
		// check it is already flushed to disk or not.
		if err != nil || !e.getMtime().Equal(lfi.ModTime()) || ed.SizeBytes != lfi.Size() {
			// not yet flushed, read from CAS
			buf, err := blob.DataToBytes(ctx, blob.NewData(e.src, ed))
			if debug {
				slog.LogAttrs(ctx, slog.LevelDebug, "readfile from cas",
					slog.Any("digest", ed),
					slog.String("path", string(fullname)),
					slog.Any("err", err))
			}
			return buf, noopRelease, err
		}
		// already flushed. reading from local disk is faster.
	}
	if e.isSymlink() {
		relFname, err := filepath.Rel(root, string(fullname))
		if err != nil || !filepath.IsLocal(relFname) {
			slog.WarnContext(ctx, "readfile: symlink rel root", "path", string(fullname), "err", err)
			return nil, noopRelease, SymlinkError{Path: string(fullname), Target: e.target}
		}
		return nil, noopRelease, SymlinkError{Path: relFname, Target: e.target}
	}
	if e.src == nil {
		return nil, noopRelease, fmt.Errorf("readfile %s: no src", fullname)
	}
	src := hfs.OS.FileSource(string(fullname), -1)
	rd, err := src.Open(ctx)
	if err != nil {
		return nil, noopRelease, fmt.Errorf("readfile %s: %w", fullname, err)
	}
	defer rd.Close()
	hfs.clearAbsentAncestorsResolved(fullname, origFullname)
	size := max(e.size, 0)
	var bp *[]byte
	var buf []byte
	if pooled && size <= maxPooledReadFileBuf {
		bp = readFileBufPool.Get().(*[]byte)
		if int64(cap(*bp)) < size {
			*bp = make([]byte, size)
		} else {
			*bp = (*bp)[:size]
		}
		buf = *bp
	} else {
		buf = make([]byte, size)
	}
	_, err = io.ReadFull(rd, buf)
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "readfile from disk",
			slog.String("path", string(fullname)),
			slog.Any("err", err))
	}
	if err != nil {
		hfs.digester.lazyCompute(ctx, string(fullname), e)
		if bp != nil {
			*bp = (*bp)[:0]
			readFileBufPool.Put(bp)
			return nil, noopRelease, err
		}
		return buf, noopRelease, err
	}
	release := noopRelease
	if bp != nil {
		release = func() {
			if bp == nil {
				return
			}
			p := bp
			bp = nil
			*p = (*p)[:0]
			readFileBufPool.Put(p)
		}
	}
	// If buf is the whole file (probeAtEOF), digest it now to save the async
	// reopen+reread; a stale e.size leaves more on disk, so defer to lazyCompute.
	// noLazyForTests is honored here too, matching lazyCompute.
	if (noLazyForTests == nil || !noLazyForTests[string(fullname)]) && probeAtEOF(rd) {
		if ctx.Err() == nil {
			e.markReferenced()
		}
		if e.digest().IsZero() {
			d := hfs.opt.DigestFunction.FromBytes(buf)
			e.mu.Lock()
			if e.err == nil && e.d.IsZero() {
				e.d = d
				e.publishFileReadyLocked()
			}
			e.mu.Unlock()
		}
		return buf, release, nil
	}
	hfs.digester.lazyCompute(ctx, string(fullname), e)
	return buf, release, nil
}

type inMemorySource struct {
	blob.Data
	hfs    *HashFS
	fname  path.Path
	lready chan bool
}

// ReadAll implements blob's allBytesReader optimization so DataToBytes avoids
// Open/ReadFull overhead when batch-uploading in-memory blobs.
func (s inMemorySource) ReadAll(ctx context.Context) ([]byte, error) {
	return blob.DataToBytes(ctx, s.Data)
}

// Persist marks the live entry as persisted in remote CAS (no longer local-only
// or memory-only) by swapping in an updated clone so published entry metadata
// stays immutable, and journals the persisted entry.
func (s inMemorySource) Persist(ctx context.Context) {
	for {
		cur, resolved, parentDir, ok := s.hfs.directory.lookup(ctx, s.fname)
		if !ok || parentDir == nil || cur.lready != s.lready || !cur.local {
			return
		}
		ne := cur.clone()
		ne.local = false
		ne.src = s.Data
		swapped, evicted := parentDir.trySwapChild(entryBaseName(resolved), cur, ne)
		if evicted {
			return
		}
		if swapped {
			s.hfs.journalEntry(ctx, string(resolved), ne)
			return
		}
	}
}

// WriteFile writes a contents in root/fname with mtime and cmdhash, edgehash.
func (hfs *HashFS) WriteFile(ctx context.Context, root string, fname path.Path, b []byte, isExecutable bool, mtime time.Time, cmdhash, edgehash []byte) error {
	return hfs.writeFile(ctx, root, fname, b, isExecutable, mtime, cmdhash, edgehash, false)
}

// WriteFileInPlace is like WriteFile, but when the file is flushed and
// doesn't exist on disk yet, it is created in place instead of via a
// temp file and rename. A reader may see the file partially written,
// and a crash may leave it partially written, so use it only for files
// that no other process reads while siso flushes them and that siso
// rewrites when needed, such as response files.
func (hfs *HashFS) WriteFileInPlace(ctx context.Context, root string, fname path.Path, b []byte, isExecutable bool, mtime time.Time, cmdhash, edgehash []byte) error {
	return hfs.writeFile(ctx, root, fname, b, isExecutable, mtime, cmdhash, edgehash, true)
}

func (hfs *HashFS) writeFile(ctx context.Context, root string, fname path.Path, b []byte, isExecutable bool, mtime time.Time, cmdhash, edgehash []byte, inPlace bool) error {
	ctx, span := trace.NewSpan(ctx, "write-file")
	defer span.Close(nil)
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "writefile",
			slog.String("root", root),
			slog.String("path", string(fname)),
			slog.Bool("executable", isExecutable),
			slog.Time("mtime", mtime))
	}
	hfs.clean.Store(false)
	data := blob.FromBytes(hfs.opt.DigestFunction, string(fname), b)
	fullname := makeFullpath(root, fname)
	span.SetAttr("fname", string(fullname))
	lready := make(chan bool, 1)
	lready <- true
	mode := fs.FileMode(0644)
	if isExecutable {
		mode |= 0111
	}
	local := len(b) > 0
	e := &entry{
		lready:      lready,
		size:        data.Digest().SizeBytes,
		mtime:       mtime,
		mode:        mode,
		src:         data,
		d:           data.Digest(),
		buf:         b,
		inPlace:     inPlace,
		cmdhash:     cmdhash,
		edgehash:    edgehash,
		updatedTime: time.Now(),
		local:       local,
		isChanged:   true,
	}
	if local && len(cmdhash) > 0 {
		e.src = inMemorySource{
			Data:   data,
			hfs:    hfs,
			fname:  fullname,
			lready: lready,
		}
	}
	e.publishMetaState()
	err := hfs.commitEntry(ctx, fullname, e)
	if err == nil {
		hfs.invalidateDirInputCache(string(fullname))
	}
	if err != nil {
		slog.InfoContext(ctx, "writefile",
			"path", string(fullname),
			"executable", isExecutable,
			"mtime", mtime,
			"err", err)
	} else if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "writefile",
			slog.String("path", string(fullname)),
			slog.Bool("executable", isExecutable),
			slog.Time("mtime", mtime))
	}
	return err
}

// Symlink creates a symlink to target at root/linkpath with mtime and cmdhash, edgehash.
func (hfs *HashFS) Symlink(ctx context.Context, root, target string, linkpath path.Path, mtime time.Time, cmdhash, edgehash []byte) error {
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "symlink",
			slog.String("root", root),
			slog.String("linkpath", string(linkpath)),
			slog.String("target", target))
	}
	hfs.clean.Store(false)
	linkfname := makeFullpath(root, linkpath)
	lready := make(chan bool, 1)
	lready <- true
	e := &entry{
		lready:      lready,
		mtime:       mtime,
		mode:        0644 | fs.ModeSymlink,
		cmdhash:     cmdhash,
		edgehash:    edgehash,
		target:      target,
		updatedTime: time.Now(),
		isChanged:   true,
	}
	e.publishMetaState()
	err := hfs.commitEntry(ctx, linkfname, e)
	if err == nil {
		hfs.invalidateDirInputCache(string(linkfname))
	}
	if err != nil {
		slog.InfoContext(ctx, "symlink",
			"root", root,
			"linkpath", string(linkpath),
			"target", target,
			"err", err)
	} else if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "symlink",
			slog.String("root", root),
			slog.String("linkpath", string(linkpath)),
			slog.String("target", target))
	}
	return err
}

// Copy copies a file from root/src to root/dst with mtime and cmdhash, edgehash.
// if src is dir, returns error.
func (hfs *HashFS) Copy(ctx context.Context, root string, src, dst path.Path, mtime time.Time, cmdhash, edgehash []byte) error {
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "copy",
			slog.String("root", root),
			slog.String("src", string(src)),
			slog.String("dst", string(dst)))
	}
	hfs.clean.Store(false)
	srcfname := makeFullpath(root, src)
	dstfname := makeFullpath(root, dst)
	e, resolvedSrc, err := hfs.getOrCreateEntry(ctx, srcfname)
	if err != nil {
		return err
	}
	if e.isAbsentDir() {
		return fmt.Errorf("copy %s: %w", srcfname, fs.ErrNotExist)
	}
	subdir := e.getDir()
	if subdir != nil {
		return fmt.Errorf("is a directory: %s", srcfname)
	}
	if lsrc, ok := e.src.(osfs.FileSource); ok {
		_, err := hfs.OS.Lstat(ctx, lsrc.Fname)
		if err != nil {
			// src file uses local file, but not available
			return fmt.Errorf("copy src: %w", err)
		}
		if hfs.hasAbsentTracking() {
			lsrcPath := path.New(lsrc.Fname)
			var orig path.Path
			if lsrcPath == resolvedSrc {
				orig = srcfname
			}
			hfs.clearAbsentAncestorsResolved(lsrcPath, orig)
		}
	}
	if !e.isSymlink() {
		hfs.digester.compute(ctx, string(resolvedSrc), e)
	}
	if ctx.Err() != nil {
		return fmt.Errorf("copy %s: %w", srcfname, context.Cause(ctx))
	}
	local := len(e.buf) > 0 && e.local
	srcData := e.src
	if ims, ok := srcData.(inMemorySource); ok {
		srcData = ims.Data
	}
	lready := make(chan bool, 1)
	lready <- true
	newEnt := &entry{
		lready:   lready,
		size:     e.size,
		mtime:    mtime,
		mode:     e.mode,
		cmdhash:  cmdhash,
		edgehash: edgehash,
		target:   e.target,
		// use the same data source as src if any.
		src:         srcData,
		d:           e.digest(),
		buf:         e.buf,
		updatedTime: time.Now(),
		isChanged:   true,
		local:       local,
	}
	if local && len(cmdhash) > 0 {
		baseData, ok := srcData.(blob.Data)
		if !ok {
			baseData = blob.NewData(srcData, newEnt.d)
		}
		newEnt.src = inMemorySource{
			Data:   baseData,
			hfs:    hfs,
			fname:  dstfname,
			lready: lready,
		}
	}
	newEnt.publishMetaState()
	err = hfs.commitEntry(ctx, dstfname, newEnt)
	if err == nil {
		hfs.invalidateDirInputCache(string(dstfname))
	}
	if err != nil {
		slog.InfoContext(ctx, "copy", "src", string(srcfname), "dst", string(dstfname), "err", err)
	} else if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "copy",
			slog.String("src", string(srcfname)),
			slog.String("dst", string(dstfname)))
	}
	return err
}

// Mkdir makes a directory at root/dirname.
func (hfs *HashFS) Mkdir(ctx context.Context, root string, dirname path.Path, cmdhash, edgehash []byte) error {
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "mkdir",
			slog.String("root", root),
			slog.String("dir", string(dirname)))
	}
	hfs.clean.Store(false)
	dirname = makeFullpath(root, dirname)
	fi, err := hfs.OS.Lstat(ctx, string(dirname))
	mtime := time.Now()
	if err == nil && fi.IsDir() {
		err := hfs.OS.Chtimes(ctx, string(dirname), time.Time{}, mtime)
		if err != nil {
			slog.WarnContext(ctx, "failed to set dir mtime", "dir", string(dirname), "mtime", mtime, "err", err)
		} else if lfi, lerr := hfs.OS.Lstat(ctx, string(dirname)); lerr == nil {
			mtime = lfi.ModTime()
		}
	} else {
		err := hfs.OS.MkdirAll(ctx, string(dirname), 0755)
		if err != nil {
			return err
		}
		fi, err := hfs.OS.Lstat(ctx, string(dirname))
		if err != nil {
			return err
		}
		if mtime.Before(fi.ModTime()) {
			mtime = fi.ModTime()
		}
	}
	hfs.clearAbsentAncestorsPair(dirname, "")

	e := &entry{
		mtime:       mtime,
		mode:        0644 | fs.ModeDir,
		cmdhash:     cmdhash,
		edgehash:    edgehash,
		directory:   &directory{},
		updatedTime: time.Now(),
		isChanged:   true,
	}
	e.initLocalReady(true)
	e.publishMetaState()
	origDirname := dirname
	ee, dirname, err := hfs.directory.storeWith(ctx, dirname, e, storeOpts{
		isMkdir:   true,
		hfs:       hfs,
		origFname: origDirname,
	})
	if err == nil {
		hfs.digester.lazyCompute(ctx, string(dirname), ee)
		for _, f := range hfs.notifies {
			f(ctx, &FileInfo{fname: origDirname, e: ee})
		}
	}
	if serr, ok := errors.AsType[storeRaceError](err); ok {
		curEntry, ok := serr.curEntry.(*entry)
		if ok {
			// Mkdir succeeds if cur entry is the directory and has the same cmdhash, or cur cmdhash exists but trying to add no cmdhash.
			if curEntry != nil && curEntry.getDir() != nil && (bytes.Equal(cmdhash, curEntry.cmdhash) || (len(curEntry.cmdhash) > 0 && len(cmdhash) == 0)) {
				curEntry.getDir().recordPresent()
				err = nil
				ee = curEntry
			}
		}
	}
	if err != nil {
		slog.InfoContext(ctx, "mkdir", "dir", string(dirname), "mtime", mtime, "err", err)
		return err
	}
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "mkdir",
			slog.String("dir", string(dirname)),
			slog.Time("mtime", mtime))
	}
	if dirname != origDirname {
		hfs.clearAbsentAncestorsPair(dirname, "")
	}
	hfs.invalidateDirInputCachePair(origDirname, dirname)
	if len(cmdhash) > 0 {
		if ee == nil {
			ee = e
		}
		hfs.journalEntry(ctx, string(dirname), ee)
	}
	return nil
}

// Remove removes a file at root/fname.
func (hfs *HashFS) Remove(ctx context.Context, root string, fname path.Path) error {
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "remove",
			slog.String("root", root),
			slog.String("path", string(fname)))
	}
	hfs.clean.Store(false)
	fname = makeFullpath(root, fname)
	fnameStr := string(fname)
	hfs.WithBuildLabelTrackingLockDo(func() {
		delete(hfs.fileBuildLabels, fnameStr)
	})
	lready := make(chan bool, 1)
	lready <- true
	e := &entry{
		lready: lready,
		err:    fs.ErrNotExist,
	}
	_, _, err := hfs.directory.store(ctx, fname, e)
	hfs.invalidateDirInputCache(string(fname))
	if err != nil {
		slog.InfoContext(ctx, "remove", "path", string(fname), "err", err)
	} else if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "remove", slog.String("path", string(fname)))
	}
	return err
}

// WithBuildLabelTrackingLockDo grabs the ledgerMu and executes callback
// if and only if a build label was requested for this invocation.
func (hfs *HashFS) WithBuildLabelTrackingLockDo(f func()) {
	if hfs.opt.BuildLabel == "" {
		return
	}
	hfs.ledgerMu.Lock()
	defer hfs.ledgerMu.Unlock()
	f()
}

// RemoveAll removes all files under root/name.
// Also removes from the disk at the same time.
func (hfs *HashFS) RemoveAll(ctx context.Context, root string, name path.Path) error {
	return hfs.removeAll(ctx, root, name, false)
}

// removeAll removes root/name from disk and reconciles the records.
// forget drops the record on success instead of recording the path absent: a
// not-exist entry is authoritative and would shadow a recreated tree.
func (hfs *HashFS) removeAll(ctx context.Context, root string, name path.Path, forget bool) error {
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "removeAll",
			slog.String("root", root),
			slog.String("path", string(name)))
	}
	hfs.clean.Store(false)
	name = makeFullpath(root, name)
	nameStr := string(name)
	prefix := nameStr + "/"
	hfs.WithBuildLabelTrackingLockDo(func() {
		for k := range hfs.fileBuildLabels {
			if k == nameStr || strings.HasPrefix(k, prefix) {
				delete(hfs.fileBuildLabels, k)
			}
		}
	})
	// Route through OSFS.RemoveAll for its metrics and slow-operation logging.
	if err := hfs.OS.RemoveAll(ctx, string(name)); err != nil {
		// A failed RemoveAll always leaves the root on disk, so keep the
		// recorded entry: dropping it would drop the path from saved state,
		// and clean-dead would never retry. Children RemoveAll did delete
		// must go: a stale entry would satisfy Stat for a missing path.
		hfs.dropRemovedChildren(ctx, name)
		hfs.invalidateDirInputCache(string(name))
		slog.WarnContext(ctx, "removeAll failed", "path", string(name), "err", err)
		return err
	}
	if forget {
		hfs.directory.deleteForce(ctx, name)
		hfs.invalidateDirInputCache(string(name))
		if debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "removeAll forget", slog.String("path", string(name)))
		}
		return nil
	}
	lready := make(chan bool, 1)
	lready <- true
	e := &entry{
		lready: lready,
		err:    fs.ErrNotExist,
	}
	_, _, storeErr := hfs.directory.store(ctx, name, e)
	hfs.invalidateDirInputCache(string(name))
	if storeErr != nil {
		slog.InfoContext(ctx, "removeAll", "path", string(name), "err", storeErr)
	} else if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "removeAll", slog.String("path", string(name)))
	}
	return storeErr
}

// dropRemovedChildren drops recorded entries under name whose on-disk path a
// partially failed RemoveAll already deleted. Only a path proven absent by
// Lstat is dropped (with its whole subtree); anything still on disk, or that
// cannot be checked, stays recorded.
func (hfs *HashFS) dropRemovedChildren(ctx context.Context, name path.Path) {
	e, _, _, ok := hfs.directory.lookup(ctx, name)
	if !ok || e == nil {
		return
	}
	hfs.dropRemovedChildrenIn(ctx, name, e.getDir())
}

func (hfs *HashFS) dropRemovedChildrenIn(ctx context.Context, dirname path.Path, d *directory) {
	if d == nil {
		return
	}
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	for _, c := range d.children() {
		base, child := c.name, c.e
		fname := dirname.Join(base)
		_, err := hfs.OS.Lstat(ctx, string(fname))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			// Use CompareAndDelete so a concurrent re-store is never clobbered.
			d.deleteChildIf(base, child)
			if debug {
				slog.LogAttrs(ctx, slog.LevelDebug, "removeAll drop removed child", slog.String("path", string(fname)))
			}
		case err == nil:
			hfs.dropRemovedChildrenIn(ctx, fname, child.getDir())
		}
	}
}

// ResetDirOutput removes a directory output (disk tree and recorded subtree)
// before its step runs, so a rerun with fewer files leaves no stale members.
// Only the parent is ensured; contents are re-recorded from disk after the
// step runs. Reconciliation is removeAll's, so a wipe cannot drift from a
// clean-dead one.
func (hfs *HashFS) ResetDirOutput(ctx context.Context, root, name string) error {
	target := path.New(name)
	if err := hfs.removeAll(ctx, root, target, true); err != nil {
		return err
	}
	fullpath := makeFullpath(root, target)
	parentDir := filepath.Dir(string(fullpath))
	if err := hfs.OS.MkdirAll(ctx, parentDir, 0755); err != nil {
		return err
	}
	if hfs.hasAbsentTracking() {
		resolvedFull := fullpath
		if evalParent, err := filepath.EvalSymlinks(parentDir); err == nil {
			if root != "" {
				if evalRoot, rerr := filepath.EvalSymlinks(root); rerr == nil {
					if rel, rerr := filepath.Rel(evalRoot, evalParent); rerr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
						evalParent = filepath.Join(root, rel)
					}
				}
			}
			resolvedFull = path.Path(filepath.ToSlash(evalParent)).Join(string(fullpath.Base()))
		}
		hfs.clearAbsentAncestorsPair(fullpath, resolvedFull)
	}
	return nil
}

// RemoveStaleDirMembers removes on-disk entries under the directory output dir
// that hashfs does not record as members of it. The remote/cache path records a
// fresh tree (ForgetOutputs + Update) and flushes it, but a flush only adds
// files; it never removes members the new tree dropped. So a directory output
// that shrank across builds, materialized locally, would keep the prior build's
// extra files on disk. Local execution avoids this with ResetDirOutput's pre-run
// wipe; this is its remote/cache counterpart.
//
// A member is recorded with dir's own cmdhash, stamped on the directory, each
// subdirectory and each file. Ownership rather than mere presence is the test
// because a ReadDir walk picks up still-on-disk files into hashfs (updateDir)
// as unowned records, without a cmdhash, so a stale member that a walk
// already picked up is still pruned.
// Nesting a produced output under a directory output is a graph-load error
// (validateDirOutputs), so nothing else can legitimately live under dir.
//
// A stale member may still carry an unowned hashfs record, so each
// removal goes through removeAll, which drops the records of whatever it
// deleted, even on a partial failure, and invalidates the affected
// directory-input expansions. Prunes only stale entries (no wholesale wipe +
// re-flush), so an unchanged tree pays one walk.
//
// Deletion failures are logged and ignored; traversal errors other than
// missing paths are returned to the caller. Deletion is best-effort like
// cleandead: a member that can't be removed (e.g. held open on Windows) is left
// behind rather than failing the step. A traversal error means part of the tree
// could not be checked at all, so the prune cannot vouch for the directory and
// fails instead, as ResetDirOutput's wipe would on the local exec path.
func (hfs *HashFS) RemoveStaleDirMembers(ctx context.Context, root, dir string) error {
	dirFull := makeFullpath(root, path.New(dir))
	de, _, _, ok := hfs.directory.lookup(ctx, dirFull)
	if !ok || de == nil || len(de.cmdhash) == 0 {
		// Not a recorded directory output: nothing authoritative to prune against.
		return nil
	}
	cmdhash := de.cmdhash
	return filepath.WalkDir(string(dirFull), func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) {
				return nil // not materialized yet: nothing to prune
			}
			return walkErr
		}
		fname := path.New(p)
		if fname == dirFull || hfs.ownedBy(ctx, fname, cmdhash) {
			return nil // the directory root, or a member of the new tree
		}
		// A stale entry: remove it. removeAll covers a file, a symlink (the link,
		// not its target), or a whole stale subtree; skip descending a removed dir.
		// forget drops the record rather than recording the path absent, as
		// ResetDirOutput does: a later build may recreate it.
		if rmErr := hfs.removeAll(ctx, root, fname, true); rmErr != nil {
			slog.WarnContext(ctx, "prune stale dir member failed", "path", p, "err", rmErr)
		}
		if d.IsDir() {
			return fs.SkipDir
		}
		return nil
	})
}

// ownedBy reports whether hashfs records fname as produced by cmdhash.
func (hfs *HashFS) ownedBy(ctx context.Context, fname path.Path, cmdhash []byte) bool {
	e, _, _, ok := hfs.directory.lookup(ctx, fname)
	if !ok || e == nil || e.getErr() != nil || e.isAbsentDir() {
		return false
	}
	return bytes.Equal(e.cmdhash, cmdhash)
}

// ClearStaleFileForDirOutput removes name (and its hashfs subtree) when a
// previous build left a non-directory where a directory output is now
// declared, so the action can create its directory there.
//
// The reverse (a directory where a file output is now declared) is NOT handled:
// a directory-valued output produced without the trailing-slash convention is
// also recorded as a directory, so a directory entry under a non-slash target
// is ambiguous; clearing it is the producing rule's responsibility.
func (hfs *HashFS) ClearStaleFileForDirOutput(ctx context.Context, root, name string) error {
	fullpath := makeFullpath(root, path.New(name))
	stale := false
	if e, _, _, ok := hfs.directory.lookup(ctx, fullpath); ok {
		e.mu.Lock()
		recorded := e.err == nil
		isDir := recorded && e.isDirectory()
		e.mu.Unlock()
		if isDir && e.isAbsentOnDisk() {
			recorded = false
			isDir = false
		}
		switch {
		case isDir:
			return nil
		case recorded:
			stale = true
		}
	}
	if !stale {
		// No usable in-memory record (reset state, version bump, or a file
		// produced outside siso): a non-directory on disk is still stale and
		// would make MkdirAll fail ENOTDIR.
		if fi, err := hfs.OS.Lstat(ctx, string(fullpath)); err == nil && !fi.IsDir() {
			stale = true
		}
	}
	if !stale {
		return nil
	}
	slog.WarnContext(ctx, "directory output was a file in a previous build, removing stale file", "path", name)
	return hfs.RemoveAll(ctx, root, path.New(name))
}

// Forget forgets cached entry for inputs under root.
func (hfs *HashFS) Forget(ctx context.Context, root string, inputs []path.Path) {
	hfs.WithBuildLabelTrackingLockDo(func() {
		for _, fname := range inputs {
			fullname := makeFullpath(root, fname)
			fullnameStr := string(fullname)
			delete(hfs.fileBuildLabels, fullnameStr)
		}
	})

	for _, fname := range inputs {
		fullname := makeFullpath(root, fname)
		e, resolved, dir, ok := hfs.directory.lookup(ctx, fullname)
		if ok && e != nil {
			if e.getDir() != nil {
				if e.isLocalDir() {
					if e.directory.isAbsentOnDisk() {
						if lfi, lerr := hfs.OS.Lstat(ctx, osPathFromSlashPrefix(trimTrailingSlash(string(resolved)))); lerr == nil && lfi.IsDir() {
							e.directory.recordPresent()
							hfs.clearAbsentAncestorsResolved(resolved, fullname)
							hfs.invalidateDirInputCachePair(fullname, resolved)
							continue
						}
					}
					hfs.markDirAbsentIfStillMissing(ctx, resolved, e.directory)
				}
			} else if dir != nil {
				dir.deleteChildIf(string(resolved.Base()), e)
			}
		}
		hfs.invalidateDirInputCachePair(fullname, resolved)
	}
}

func isMissingDirOnDisk(lfi fs.FileInfo, lerr error) bool {
	return isNotExistOrNotDir(lerr) || (lerr == nil && !lfi.IsDir())
}

func (hfs *HashFS) markDirAbsentIfStillMissing(ctx context.Context, resolved path.Path, d *directory) bool {
	return hfs.markDirAbsent(ctx, resolved, d, false)
}

func (hfs *HashFS) markDirAbsent(ctx context.Context, resolved path.Path, d *directory, preserveGenerated bool) bool {
	p := trimTrailingSlash(string(resolved))
	if isFilesystemRoot(p) {
		return false
	}
	if d.isAbsentOnDisk() && !d.hasPrunableLocalEntries(preserveGenerated) {
		return false
	}
	hfs.absent.checkers.Add(1)
	defer hfs.absent.checkers.Add(-1)
	gen := d.presentGen.Load()
	if gen&dirDetachedBit != 0 {
		return false
	}
	if !isMissingDirOnDisk(hfs.OS.Lstat(ctx, osPathFromSlashPrefix(p))) {
		return false
	}
	return hfs.pruneMarkedAbsentDir(resolved, d, gen, nil, nil, preserveGenerated, nil)
}

func (hfs *HashFS) pruneMarkedAbsentDir(resolved path.Path, d *directory, gen uint64, parent *directory, ent *entry, preserveGenerated bool, onPrune func(path.Path)) bool {
	if d.isAbsentOnDisk() && !d.hasPrunableLocalEntries(preserveGenerated) {
		return false
	}
	if parent != nil {
		if cur, loaded := parent.child(string(resolved.Base())); !loaded || cur != ent {
			return false
		}
	}
	marked, ok := d.markAbsentIfGen(gen)
	if !ok {
		return false
	}
	absentGen := (gen & dirGenMask) | dirAbsentBit
	pruned := hfs.pruneAbsentChildren(resolved, d, absentGen, d, absentGen, true, preserveGenerated, onPrune)
	if !preserveGenerated {
		d.markPrunedCleanIfGen(absentGen)
	}
	return pruned || marked
}

// ForgetAbsentFromLocal forgets cached local-ready entries under root that are
// absent on local disk.
func (hfs *HashFS) ForgetAbsentFromLocal(ctx context.Context, root string, fnames []path.Path) {
	if len(fnames) == 0 {
		return
	}
	var invalidatePaths, labelKeys, evictedDirs []string
	verifiedDirs := make(map[string]struct{})
	for _, fname := range fnames {
		if ctx.Err() != nil {
			break
		}
		fullname := normalizeTreePath(makeFullpath(root, fname))
		res := hfs.invalidateStaleSymlinkAncestors(ctx, root, fullname, verifiedDirs)
		if recordAncestorInvalidation(res, fullname, &invalidatePaths, &labelKeys, &evictedDirs) {
			clear(verifiedDirs)
		}
		if !res.ok {
			continue
		}
		e, resolved, dir, ok := hfs.directory.lookup(ctx, res.resolved)
		if ok && hfs.dropLocalReadyAbsent(ctx, e, resolved, dir, &invalidatePaths, &labelKeys, &evictedDirs) {
			if e.isDirectory() {
				clear(verifiedDirs)
			}
			if resolved != fullname {
				invalidatePaths = append(invalidatePaths, string(fullname))
				labelKeys = append(labelKeys, string(fullname))
			}
		}
	}
	hfs.flushInvalidations(invalidatePaths, labelKeys, evictedDirs)
}

func recordAncestorInvalidation(res ancestorResolution, fullname path.Path, invalidatePaths, labelKeys, evictedDirs *[]string) bool {
	if len(res.presentDirs) > 0 {
		*invalidatePaths = append(*invalidatePaths, res.presentDirs...)
	}
	if len(res.dropped) > 0 {
		*invalidatePaths = append(*invalidatePaths, res.dropped...)
		*labelKeys = append(*labelKeys, res.dropped...)
		*evictedDirs = append(*evictedDirs, res.droppedDirs...)
		if res.resolved != fullname {
			*labelKeys = append(*labelKeys, string(fullname))
		}
	}
	if (len(res.dropped) > 0 || len(res.presentDirs) > 0) && res.resolved != fullname {
		*invalidatePaths = append(*invalidatePaths, string(fullname))
	}
	return len(res.dropped) > 0
}

func (hfs *HashFS) flushInvalidations(invalidatePaths, labelKeys, evictedDirs []string) {
	if len(labelKeys) > 0 || len(evictedDirs) > 0 {
		hfs.WithBuildLabelTrackingLockDo(func() {
			for _, k := range labelKeys {
				delete(hfs.fileBuildLabels, k)
			}
			if len(evictedDirs) > 0 && len(hfs.fileBuildLabels) > 0 {
				for k := range hfs.fileBuildLabels {
					kp := path.Path(k)
					for _, dir := range evictedDirs {
						if kp.HasPrefix(path.Path(dir)) {
							delete(hfs.fileBuildLabels, k)
							break
						}
					}
				}
			}
		})
	}
	if len(invalidatePaths) > 0 {
		hfs.invalidateDirInputCache(invalidatePaths...)
	}
}

func (hfs *HashFS) dropLocalReadyAbsent(ctx context.Context, ent *entry, resolved path.Path, dir *directory, invalidatePaths, labelKeys, evictedDirs *[]string) bool {
	if ent == nil || ent.isProtectedOutput() {
		return false
	}
	// Skip the synthetic missingEntry sentinel (dir == nil).
	if ent.getErr() != nil && dir == nil {
		return false
	}
	record := func(p path.Path) {
		s := string(p)
		*invalidatePaths = append(*invalidatePaths, s)
		if labelKeys != nil {
			*labelKeys = append(*labelKeys, s)
		}
	}
	if ent.isDirectory() {
		p := trimTrailingSlash(string(resolved))
		if isFilesystemRoot(p) {
			return false
		}
		hfs.absent.checkers.Add(1)
		defer hfs.absent.checkers.Add(-1)
		gen := ent.directory.presentGen.Load()
		if gen&dirDetachedBit != 0 {
			return false
		}
		lfi, lerr := hfs.OS.Lstat(ctx, osPathFromSlashPrefix(p))
		if lerr == nil && !lfi.IsDir() {
			if dir != nil {
				switch dir.evictDirIfUnprotected(string(resolved.Base()), ent, gen) {
				case evictDone:
					record(resolved)
					if evictedDirs != nil {
						*evictedDirs = append(*evictedDirs, string(resolved))
					}
					return true
				case evictMismatch:
					return false
				}
			}
			if !hfs.pruneMarkedAbsentDir(resolved, ent.directory, gen, dir, ent, false, record) {
				return false
			}
			record(resolved)
			return true
		}
		if !isNotExistOrNotDir(lerr) {
			return false
		}
		if !hfs.pruneMarkedAbsentDir(resolved, ent.directory, gen, dir, ent, false, record) {
			return false
		}
		record(resolved)
		return true
	}
	if _, lerr := hfs.OS.Lstat(ctx, osPathFromSlashPrefix(string(resolved))); !isNotExistOrNotDir(lerr) {
		return false
	}
	if dir != nil && dir.deleteChildIf(string(resolved.Base()), ent) {
		record(resolved)
		return true
	}
	return false
}

func (hfs *HashFS) pruneAbsentChildren(resolved path.Path, d *directory, dGen uint64, guardDir *directory, guardGen uint64, skipProtected, preserveGenerated bool, onPrune func(path.Path)) bool {
	guardOK := func() bool {
		return (guardDir == nil || guardDir.presentGen.Load()&^dirPrunedCleanBit == guardGen) &&
			(dGen == 0 || d.presentGen.Load()&^dirPrunedCleanBit == dGen)
	}
	changed := false
	for _, c := range d.children() {
		if !guardOK() {
			return changed
		}
		if skipProtected && c.e.isProtectedOutput() {
			continue
		}
		var childPath path.Path
		if onPrune != nil {
			childPath = resolved.Join(c.name)
		}
		if sub := c.e.getDir(); sub != nil {
			if skipProtected {
				if cur, loaded := d.child(c.name); !loaded || cur != c.e || (sub.isAbsentOnDisk() && !sub.hasPrunableLocalEntries(preserveGenerated)) {
					continue
				}
			}
			var nextGen uint64
			subMarked := false
			if c.e.isLocalDir() {
				detached := false
				for {
					subGen := sub.presentGen.Load()
					if !guardOK() {
						return changed
					}
					if subGen&dirDetachedBit != 0 {
						detached = true
						break
					}
					if subGen&dirAbsentBit != 0 {
						if skipProtected {
							nextGen = subGen &^ dirPrunedCleanBit
						}
						break
					}
					marked, ok := sub.markAbsentIfGen(subGen)
					if ok {
						subMarked = marked
						if skipProtected {
							nextGen = (subGen & dirGenMask) | dirAbsentBit
						}
						break
					}
				}
				if detached {
					continue
				}
			}
			subChanged := hfs.pruneAbsentChildren(childPath, sub, nextGen, guardDir, guardGen, skipProtected, preserveGenerated, onPrune) || subMarked
			if subChanged {
				changed = true
				if onPrune != nil {
					onPrune(childPath)
				}
			}
		} else if !preserveGenerated || !c.e.isGenerated() {
			if guardOK() && d.deleteChildIf(c.name, c.e) {
				if c.e.getErr() == nil {
					changed = true
				}
				if onPrune != nil {
					onPrune(childPath)
				}
			}
		}
	}
	return changed
}

type ancestorAction int

const (
	ancestorContinue ancestorAction = iota
	ancestorRestart
	ancestorDone
	ancestorAbort
)

type ancestorStep struct {
	nextDir                                             *directory
	target                                              string
	dropped, droppedDir, markedPresent, preserveMissing bool
	act                                                 ancestorAction
}

type ancestorResolution struct {
	resolved                          path.Path
	dropped, droppedDirs, presentDirs []string
	preserveMissing, ok               bool
}

func (hfs *HashFS) checkAncestor(ctx context.Context, d *directory, elem string, dent *entry, prefix, rest, cleanRoot string, verifiedDirs map[string]struct{}) ancestorStep {
	isDir := dent != nil && dent.getDir() != nil
	if verifiedDirs != nil && (dent == nil || (isDir && !dent.isAbsentOnDisk())) {
		if _, ok := verifiedDirs[prefix]; ok {
			return ancestorStep{nextDir: dent.getDir(), act: ancestorContinue}
		}
	}
	dropNonDir := func(act ancestorAction, target string) ancestorStep {
		if !d.deleteChildIf(elem, dent) {
			return ancestorStep{act: ancestorRestart}
		}
		return ancestorStep{target: target, dropped: true, act: act}
	}
	var gen uint64
	if isDir {
		hfs.absent.checkers.Add(1)
		defer hfs.absent.checkers.Add(-1)
		gen = dent.directory.presentGen.Load()
		if gen&dirDetachedBit != 0 {
			return ancestorStep{act: ancestorRestart}
		}
	}
	curPath := osPathFromSlashPrefix(prefix)
	fi, lerr := hfs.OS.Lstat(ctx, curPath)
	if lerr != nil {
		if isNotExistOrNotDir(lerr) {
			if isDir {
				if hasDotDotSegment(rest) {
					return ancestorStep{act: ancestorAbort}
				}
				if dent.isAbsentDir() {
					return ancestorStep{act: ancestorDone}
				}
				return ancestorStep{nextDir: dent.getDir(), act: ancestorContinue}
			}
			if dent != nil {
				return dropNonDir(ancestorDone, "")
			}
			return ancestorStep{act: ancestorDone}
		}
		if ctx.Err() == nil && dent == nil && isAtOrAbove(prefix, cleanRoot) && !hasDotDotSegment(rest) {
			return ancestorStep{act: ancestorContinue}
		}
		return ancestorStep{act: ancestorAbort}
	}
	switch {
	case fi.IsDir():
		if dent != nil && !isDir {
			return dropNonDir(ancestorContinue, "")
		}
		var markedPresent bool
		if isDir && dent.isLocalDir() {
			markedPresent = dent.directory.recordPresent()
		}
		if verifiedDirs != nil {
			verifiedDirs[prefix] = struct{}{}
		}
		return ancestorStep{nextDir: dent.getDir(), markedPresent: markedPresent, act: ancestorContinue}
	case fi.Mode().Type() == fs.ModeSymlink:
		diskTarget, rerr := hfs.OS.Readlink(ctx, curPath)
		if rerr != nil {
			return ancestorStep{act: ancestorAbort}
		}
		if dent != nil && dent.isSymlink() && diskTarget == dent.target {
			return ancestorStep{target: dent.target, act: ancestorRestart}
		}
		if isDir {
			switch d.evictDirIfUnprotected(elem, dent, gen) {
			case evictDone:
				return ancestorStep{target: diskTarget, dropped: true, droppedDir: true, act: ancestorRestart}
			case evictProtected:
				return ancestorStep{act: ancestorAbort}
			default:
				return ancestorStep{act: ancestorRestart}
			}
		}
		if dent != nil {
			return dropNonDir(ancestorRestart, diskTarget)
		}
		return ancestorStep{target: diskTarget, preserveMissing: cleanRoot == "" || !isAtOrAbove(prefix, cleanRoot), act: ancestorRestart}
	default:
		if isDir {
			hasDotDot := hasDotDotSegment(rest)
			switch d.evictDirIfUnprotected(elem, dent, gen) {
			case evictDone:
				if hasDotDot {
					return ancestorStep{dropped: true, droppedDir: true, act: ancestorAbort}
				}
				return ancestorStep{dropped: true, droppedDir: true, act: ancestorDone}
			case evictProtected:
				if hasDotDot || dent.isAbsentDir() {
					return ancestorStep{act: ancestorAbort}
				}
				return ancestorStep{nextDir: dent.getDir(), preserveMissing: true, act: ancestorContinue}
			default:
				return ancestorStep{act: ancestorRestart}
			}
		}
		if dent != nil && (dent.isSymlink() || dent.getErr() != nil || dent.mode.Type() != fi.Mode().Type()) {
			return dropNonDir(ancestorDone, "")
		}
		return ancestorStep{act: ancestorDone}
	}
}

func (hfs *HashFS) invalidateStaleSymlinkAncestors(ctx context.Context, root string, fullname path.Path, verifiedDirs map[string]struct{}) ancestorResolution {
	return hfs.invalidateStaleSymlinkAncestorsWith(ctx, root, fullname, verifiedDirs, false)
}

func (hfs *HashFS) invalidateStaleSymlinkAncestorsWith(ctx context.Context, root string, fullname path.Path, verifiedDirs map[string]struct{}, clearPendingNegative bool) ancestorResolution {
	norm := normalizeTreePath(fullname)
	fname := path.Path(trimTrailingSlash(string(norm)))
	if fname == "" {
		return ancestorResolution{resolved: norm, ok: true}
	}
	cleanRoot := string(normalizeTreePath(path.New(root)))
	if cleanRoot == "." {
		cleanRoot = ""
	}
	expandPrefix := func(prefix, target, rest string) {
		fname = path.Path(resolveSymlinkPrefix(prefix, target, rest))
		cleanRoot = rewriteRootForSymlink(cleanRoot, prefix, target)
	}
	var res ancestorResolution
	finish := func(ok bool) ancestorResolution {
		res.resolved = fname
		res.ok = ok
		return res
	}
	symlinksFollowed := 0
	casRetries := 0
	const maxCASRetries = 64
	for {
		if ctx.Err() != nil {
			return finish(false)
		}
		d := hfs.directory
		full := string(fname)
		if runtime.GOOS == "windows" && isUNCRootPrefix(full) {
			if rootEnt, loaded := d.child(""); loaded && rootEnt != nil {
				d = rootEnt.getDir()
			} else {
				d = nil
			}
		}
		s := full
		restarted := false
		for s != "" {
			s = strings.TrimLeft(s, "/")
			elem, rest, ok := strings.Cut(s, "/")
			if !ok {
				return finish(true)
			}
			prefix := full[:len(full)-len(rest)-1]
			if elem == "." || elem == ".." {
				next := path.Path(resolveSymlinkPrefix(prefix, elem, rest))
				if next != fname {
					fname = next
					cleanRoot = rewriteRootForSymlink(cleanRoot, prefix, elem)
					restarted = true
					break
				}
				d = nil
				s = rest
				continue
			}
			var dent *entry
			if d != nil {
				if loadedDent, loaded := d.child(elem); loaded {
					if loadedDent == nil {
						return finish(false)
					}
					dent = loadedDent
					switch {
					case dent.getErr() != nil:
						if !dent.isLocalReady() && !clearPendingNegative {
							return finish(true)
						}
					case dent.isSymlink():
						if dent.isProtectedOutput() {
							res.preserveMissing = true
							symlinksFollowed++
							if symlinksFollowed > maxSymlinks {
								return finish(false)
							}
							expandPrefix(prefix, dent.target, rest)
							restarted = true
							break
						}
					case dent.getDir() != nil:
						if isFilesystemRoot(prefix) {
							d = dent.getDir()
							s = rest
							continue
						}
						if !dent.isAbsentOnDisk() && isAtOrAbove(prefix, cleanRoot) {
							if hasDotDotSegment(rest) {
								if fi, lerr := hfs.OS.Lstat(ctx, osPathFromSlashPrefix(prefix)); lerr != nil || !fi.IsDir() {
									return finish(false)
								}
							}
							d = dent.getDir()
							s = rest
							continue
						}
					default:
						if dent.isProtectedOutput() {
							return finish(true)
						}
					}
					if restarted {
						break
					}
				}
			}
			if dent == nil && isFilesystemRoot(prefix) {
				d = nil
				s = rest
				continue
			}
			step := hfs.checkAncestor(ctx, d, elem, dent, prefix, rest, cleanRoot, verifiedDirs)
			if step.dropped {
				res.dropped = append(res.dropped, prefix)
			}
			if step.droppedDir {
				res.droppedDirs = append(res.droppedDirs, prefix)
			}
			if step.markedPresent {
				res.presentDirs = append(res.presentDirs, prefix)
			}
			if step.preserveMissing || step.dropped {
				res.preserveMissing = true
			}
			if step.target != "" {
				symlinksFollowed++
				if symlinksFollowed > maxSymlinks {
					return finish(false)
				}
				expandPrefix(prefix, step.target, rest)
			} else if step.act == ancestorRestart {
				casRetries++
				if casRetries > maxCASRetries {
					return finish(false)
				}
			}
			switch step.act {
			case ancestorContinue:
				d = step.nextDir
				s = rest
			case ancestorRestart:
				restarted = true
			case ancestorDone:
				return finish(true)
			default:
				return finish(false)
			}
			if restarted {
				break
			}
		}
		if !restarted {
			return finish(true)
		}
	}
}

// ForgetOutputs forgets cached entries for exact outputs under root.
// Unlike Forget, it drops directory subtrees because output directories are
// owned by the step being invalidated.
func (hfs *HashFS) ForgetOutputs(ctx context.Context, root string, outputs []path.Path) {
	if len(outputs) == 0 {
		return
	}

	// Build a lookup map of normalized output paths.
	outputMap := make(map[string]bool, len(outputs))
	for _, fname := range outputs {
		fullname := makeFullpath(root, fname)
		fullnameStr := string(fullname)
		outputMap[fullnameStr] = true
	}

	hfs.WithBuildLabelTrackingLockDo(func() {
		// Scan fileBuildLabels exactly once for all outputs.
		for k := range hfs.fileBuildLabels {
			p := k
			for {
				if outputMap[p] {
					delete(hfs.fileBuildLabels, k)
					break
				}
				dir := stdpath.Dir(p)
				if dir == p || dir == "." || dir == "/" {
					break
				}
				p = dir
			}
		}
	})

	for _, fname := range outputs {
		fullname := makeFullpath(root, fname)
		hfs.directory.deleteForce(ctx, fullname)
	}
}

// ForgetMissingsInDir forgets cached entry under root/dir if it isn't
// generated files/dirs by any steps and doesn't exist on local disk.
// It is used for a step that removes files under a dir. b/350662100
func (hfs *HashFS) ForgetMissingsInDir(ctx context.Context, root string, dir path.Path) {
	hfs.invalidateDirInputCache(string(makeFullpath(root, dir)))
	inputs := []path.Path{dir}
	var needCheck []path.Path
	for len(inputs) > 0 {
		fname := inputs[0]
		copy(inputs, inputs[1:])
		inputs = inputs[:len(inputs)-1]
		fi, err := hfs.stat(ctx, root, fname, statOpts{needCompute: true, preserveGenerated: true})
		if isNotExistOrNotDir(err) {
			// Stat reports the path gone on local disk. If it is a cached
			// directory, Stat does not drop children, so prune any stale
			// non-generated leaves while keeping directory nodes anchored for
			// concurrent child stores.
			fullname := makeFullpath(root, fname)
			if e, resolved, dir, ok := hfs.directory.lookup(ctx, fullname); ok && e != nil {
				hfs.directory.deleteNotGeneratedEntry(ctx, hfs, e, dir, resolved)
				hfs.invalidateDirInputCachePair(fullname, resolved)
			}
			continue
		}
		if err == nil {
			if fi.IsDir() {
				// Descend even into generated directories: a generated output dir
				// (cmdhash-stamped) can still hold children the step removed on
				// disk, which this reconcile must prune (b/350662100).
				dents, err := hfs.readDir(ctx, root, fname, true)
				if err != nil {
					slog.WarnContext(ctx, "readdir failed", "path", string(fname), "err", err)
					needCheck = append(needCheck, fname)
					continue
				}
				for _, dent := range dents {
					inputs = append(inputs, fname.Join(dent.Name()))
				}
			}
			if fi.e.isGenerated() {
				// The entry itself is generated (owned by a step); keep it (don't
				// add to the prune list). Its non-generated removed children were
				// still queued above.
				continue
			}
		}
		needCheck = append(needCheck, fname)
	}
	err := ForgetMissingsSemaphore.Do(ctx, func(ctx context.Context) error {
		debug := slog.Default().Enabled(ctx, slog.LevelDebug)
		for _, fname := range needCheck {
			fullname := makeFullpath(root, fname)
			e, resolved, dir, ok := hfs.directory.lookup(ctx, fullname)
			if !ok || e == nil {
				continue
			}
			_, err := hfs.OS.Lstat(ctx, osPathFromSlashPrefix(trimTrailingSlash(string(resolved))))
			if isNotExistOrNotDir(err) {
				if debug {
					slog.LogAttrs(ctx, slog.LevelDebug, "forget missing", slog.String("path", string(resolved)))
				}
				// Proven gone on disk: prune stale non-generated entries,
				// keeping directory nodes anchored for concurrent child stores.
				hfs.directory.deleteNotGeneratedEntry(ctx, hfs, e, dir, resolved)
				hfs.invalidateDirInputCachePair(fullname, resolved)
				continue
			}
		}
		return nil
	})
	if err != nil {
		slog.WarnContext(ctx, "forget missings in dir failed", "err", err)
	}
}

// ForgetMissings forgets cached entry for input under root
// if it doesn't exist on local disk, and returns valid inputs.
// It is currently used for deps=msvc only to workaround clang-cl issue.
// https://github.com/llvm/llvm-project/issues/58726
func (hfs *HashFS) ForgetMissings(ctx context.Context, root string, inputs []path.Path) []path.Path {
	availables := make([]path.Path, 0, len(inputs))
	needCheck := make([]path.Path, 0, len(inputs))
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	for _, fname := range inputs {
		fi, err := hfs.Stat(ctx, root, fname)
		if errors.Is(err, fs.ErrNotExist) {
			// If it doesn't exist in hashfs,
			// no need to check with os.Lstat.
			if debug {
				slog.LogAttrs(ctx, slog.LevelDebug, "remove from inputs",
					slog.String("path", string(fname)),
					slog.Any("err", err))
			}
			continue
		}
		if err == nil && (fi.IsChanged() || fi.IsMissingChecked()) {
			// it is explicit generated file.
			// no need to check on disk.
			availables = append(availables, fname)
			continue
		}
		needCheck = append(needCheck, fname)
	}

	err := ForgetMissingsSemaphore.Do(ctx, func(ctx context.Context) error {
		for _, fname := range needCheck {
			fullname := makeFullpath(root, fname)
			_, err := hfs.OS.Lstat(ctx, string(fullname))
			if errors.Is(err, fs.ErrNotExist) {
				if debug {
					slog.LogAttrs(ctx, slog.LevelDebug, "forget missing", slog.String("path", string(fullname)))
				}
				// Proven gone on disk (Lstat ErrNotExist): drop the whole stale
				// subtree. The child-preserving delete never evicts a directory
				// node, so it would leave a removed populated dir's children
				// reachable.
				hfs.directory.deleteForce(ctx, fullname)
				hfs.invalidateDirInputCache(string(fullname))
				continue
			}
			fi, err := hfs.Stat(ctx, root, fname)
			if err == nil {
				fi.e.mu.Lock()
				fi.e.isMissingChecked = true
				fi.e.mu.Unlock()
			}
			availables = append(availables, fname)
		}
		return nil
	})
	if err != nil {
		slog.WarnContext(ctx, "forget missings failed", "err", err)
	}
	return availables
}

// Availables returns valid inputs (i.e. exist in hashfs).
func (hfs *HashFS) Availables(ctx context.Context, root string, inputs []path.Path) []path.Path {
	availables := make([]path.Path, 0, len(inputs))
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	for _, fname := range inputs {
		if ctx.Err() != nil {
			// Context canceled; return what we have so far
			// rather than logging warnings for every
			// remaining input.
			return availables
		}
		_, err := hfs.Stat(ctx, root, fname)
		if errors.Is(err, fs.ErrNotExist) {
			// If it doesn't exist in hashfs,
			// no need to check with os.Lstat.
			if debug {
				slog.LogAttrs(ctx, slog.LevelDebug, "remove from inputs",
					slog.String("path", string(fname)),
					slog.Any("err", err))
			}
			continue
		}
		availables = append(availables, fname)
	}
	return availables
}

// escapesRoot reports whether path lies outside the workspace rooted
// at root.
func escapesRoot(root, path string) bool {
	return !strings.HasPrefix(path, root+"/")
}

// resolveEscapingSymlink follows a symlink chain that escapes the
// workspace root, e.g. into ../.cipd/pkgs/.., to its end and returns me
// updated with the data found there. The caller must verify that e is a
// symlink whose target, resolved from the input name, escapes the root.
// name is where e is stored, with intermediate symlinks resolved.
func (hfs *HashFS) resolveEscapingSymlink(ctx context.Context, name path.Path, e *entry, me merkletree.Entry) (merkletree.Entry, bool, error) {
	v1 := slog.Default().Enabled(ctx, slog.LevelDebug)
	v2 := v1 && slog.Default().Enabled(ctx, slog.LevelDebug-1)
	elink := e
	for symlinks := 0; symlinks < maxSymlinks; {
		prevLink, prevName := elink, name
		tname := makeFullpath(filepath.Dir(string(name)), path.Path(elink.target))
		if v1 {
			slog.LogAttrs(ctx, slog.LevelDebug, "follow escaping symlink",
				slog.String("from", string(name)),
				slog.String("to", string(tname)))
		}
		origName := tname
		var ok bool
		elink, name, _, ok = hfs.directory.lookup(ctx, origName)
		if ok {
			if v2 {
				slog.LogAttrs(ctx, slog.LevelDebug-1, "tree cache hit",
					slog.String("path", string(name)))
			}
		} else {
			elink = newLocalEntry()
			elink.init(ctx, string(name), hfs.getExecutables(), hfs.OS)
			if v1 {
				slog.LogAttrs(ctx, slog.LevelDebug, "tree new entry",
					slog.String("path", string(name)))
			}
			var err error
			elink, name, err = hfs.storeProbeEntry(ctx, nil, origName, name, name, elink)
			if errors.Is(err, errDirEvicted) {
				if cerr := ctx.Err(); cerr != nil {
					return merkletree.Entry{}, false, cerr
				}
				elink, name = prevLink, prevName
				continue
			}
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return merkletree.Entry{}, false, nil
				}
				return merkletree.Entry{}, false, err
			}
			hfs.digester.lazyCompute(ctx, string(name), elink)
		}
		symlinks++
		if elink.getErr() != nil || !elink.isSymlink() {
			break
		}
	}
	if elink.isAbsentDir() {
		return merkletree.Entry{}, false, nil
	}
	if v1 {
		slog.LogAttrs(ctx, slog.LevelDebug, "resolve symlink",
			slog.String("from", string(me.Name)),
			slog.String("to", string(name)))
	}
	hfs.digester.compute(ctx, string(name), elink)
	d := elink.digest()
	me.Data = blob.NewData(elink.src, d)
	me.IsExecutable = elink.mode&0111 != 0
	me.Target = elink.target
	return me, true, nil
}

// Entries gets merkletree entries for inputs at root.
// it won't return entries symlink escaped from root.
// root can be an empty string "" when inputs are absolute paths.
func (hfs *HashFS) Entries(ctx context.Context, root string, inputs []path.Path) ([]merkletree.Entry, error) {
	return hfs.AppendEntries(ctx, nil, root, inputs)
}

// AppendEntries is like Entries, but appends the entries to dst, so that
// callers can choose the buffer the entries are built in.
func (hfs *HashFS) AppendEntries(ctx context.Context, dst []merkletree.Entry, root string, inputs []path.Path) ([]merkletree.Entry, error) {
	ctx, span := trace.NewSpan(ctx, "fs-entries")
	defer span.Close(nil)
	return hfs.entries(ctx, dst, root, inputs, true)
}

// RawEntries gets merkletree entries for inputs at root.
// it will return symlink entries as is, even if it escaped from root.
// root can be an empty string "" when inputs are absolute paths.
func (hfs *HashFS) RawEntries(ctx context.Context, root string, inputs []path.Path) ([]merkletree.Entry, error) {
	ctx, span := trace.NewSpan(ctx, "fs-raw-entries")
	defer span.Close(nil)
	return hfs.entries(ctx, nil, root, inputs, false)
}

func (hfs *HashFS) entries(ctx context.Context, dst []merkletree.Entry, root string, inputs []path.Path, resolveEscapedSymlinks bool) ([]merkletree.Entry, error) {
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.LogAttrs(ctx, slog.LevelDebug, "entries",
			slog.Bool("resolve_escaped_symlinks", resolveEscapedSymlinks))
	}
	inputs, err := hfs.expandDirInputs(ctx, root, inputs)
	if err != nil {
		return nil, err
	}
	ents, names, err := hfs.resolveInputEntries(ctx, root, inputs)
	if err != nil {
		return nil, err
	}
	return hfs.buildMerkletreeEntries(ctx, dst, root, inputs, names, ents, resolveEscapedSymlinks)
}

// expandDirInputs replaces each trailing-slash directory-target input with the
// files it contains, recursively, because REAPI input trees are built from
// files. Inputs without a trailing slash are returned unchanged. It returns an
// error if a directory-target root itself is a symlink.
func (hfs *HashFS) expandDirInputs(ctx context.Context, root string, inputs []path.Path) ([]path.Path, error) {
	hasDir := false
	for _, in := range inputs {
		if strings.HasSuffix(string(in), "/") {
			hasDir = true
			break
		}
	}
	if !hasDir {
		return inputs, nil
	}
	fsys := hfs.FileSystem(ctx, root)
	expanded := make([]path.Path, 0, len(inputs))
	for _, input := range inputs {
		if !strings.HasSuffix(string(input), "/") {
			expanded = append(expanded, input)
			continue
		}
		dir := strings.TrimSuffix(string(input), "/")
		cacheKey := string(makeFullpath(root, path.New(dir)))
		// Check the cache with Load first so hits avoid allocating a walk mark
		// and taking the sync.Map LoadOrStore miss path.
		if v, ok := hfs.dirInputCache.Load(cacheKey); ok {
			if files, ok := v.([]path.Path); ok {
				expanded = append(expanded, files...)
				continue
			}
		}
		// Mark cacheKey before walking so an invalidation during the walk
		// deletes the mark and keeps the stale result out of the cache.
		walk := new(dirInputWalk)
		hfs.dirInputCached.Store(true)
		if v, loaded := hfs.dirInputCache.LoadOrStore(cacheKey, walk); loaded {
			if files, ok := v.([]path.Path); ok {
				expanded = append(expanded, files...)
				continue
			}
			walk = nil
		}
		if fi, lerr := hfs.StatIfExists(ctx, root, path.New(dir)); lerr == nil && fi.Mode()&fs.ModeSymlink != 0 {
			if walk != nil {
				hfs.dirInputCache.CompareAndDelete(cacheKey, walk)
			}
			return nil, fmt.Errorf("directory input %q is a symlink; directory targets must be real directories", input)
		}
		var files []path.Path
		var subdirs []string
		expandDirInputsWalks.Add(1)
		err := fs.WalkDir(fsys, dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if p != dir {
					subdirs = append(subdirs, p)
				}
				return nil
			}
			files = append(files, path.Path(p))
			return nil
		})
		if err != nil {
			if walk != nil {
				hfs.dirInputCache.CompareAndDelete(cacheKey, walk)
			}
			// Fall back to the directory path so resolveInputEntries surfaces
			// the missing/erroring entry.
			slog.WarnContext(ctx, "expand dir input failed", "path", string(input), "err", err)
			expanded = append(expanded, path.Path(dir))
			continue
		}
		if len(files) == 0 {
			if walk != nil {
				hfs.dirInputCache.CompareAndDelete(cacheKey, walk)
			}
			// Keep the bare dir so an empty directory input is still
			// represented in the input tree. Not cached: re-walking is cheap.
			expanded = append(expanded, path.Path(dir))
			continue
		}
		// Also represent empty subdirectories (those with no file beneath
		// them) so a remote action's input tree matches local disk; the output
		// side preserves empty dirs too (see dirOutputTree). Mark every
		// directory that holds a file, then keep the rest.
		if len(subdirs) > 0 {
			withFile := make(map[string]bool, len(files))
			for _, f := range files {
				for pd := stdpath.Dir(string(f)); len(pd) > len(dir); pd = stdpath.Dir(pd) {
					if withFile[pd] {
						break
					}
					withFile[pd] = true
				}
			}
			for _, sd := range subdirs {
				if !withFile[sd] {
					files = append(files, path.Path(sd))
				}
			}
		}
		if walk != nil {
			// files is built fresh per walk and never mutated, so it is safe to
			// share from the cache.
			hfs.dirInputCache.CompareAndSwap(cacheKey, walk, files)
		}
		expanded = append(expanded, files...)
	}
	return expanded, nil
}

// dirInputWalk marks a directory in dirInputCache while expandDirInputs walks
// it. It isn't empty because pointers to zero-size values may be equal.
type dirInputWalk struct{ _ byte }

// expandDirInputsWalks counts directory-input tree walks done by
// expandDirInputs; it backs the tests that verify the once-per-build walk.
var expandDirInputsWalks atomic.Int64

// invalidateDirInputCache drops cached directory-input expansions whose
// directory overlaps any of the mutated full paths.
func (hfs *HashFS) invalidateDirInputCache(fullpaths ...string) {
	if !hfs.dirInputCached.Load() || len(fullpaths) == 0 {
		return
	}
	hfs.dirInputCache.Range(func(k, _ any) bool {
		dir := k.(string)
		d := path.Path(dir)
		for _, p := range fullpaths {
			tp := path.Path(trimTrailingSlash(p))
			if tp.HasPrefix(d) || d.HasPrefix(tp) {
				hfs.dirInputCache.Delete(dir)
				break
			}
		}
		return true
	})
}

// resolveInputEntries looks up or creates entries for each input,
// kicks off concurrent digest computation for regular files that
// need it, and waits for all digests to finish before returning.
// It also returns where each entry is stored, with intermediate
// symlinks resolved, relative to root unless absolute.
func (hfs *HashFS) resolveInputEntries(ctx context.Context, root string, inputs []path.Path) ([]*entry, []path.Path, error) {
	v1 := slog.Default().Enabled(ctx, slog.LevelDebug)
	v2 := v1 && slog.Default().Enabled(ctx, slog.LevelDebug-1)
	ents := make([]*entry, 0, len(inputs))
	names := make([]path.Path, 0, len(inputs))
	batch := hfs.batchDigester()
	for i := 0; i < len(inputs); i++ {
		input := inputs[i]
		e, name, _, ok := hfs.dirLookup(ctx, root, input)
		if ok {
			if v2 {
				slog.LogAttrs(ctx, slog.LevelDebug-1, "tree cache hit",
					slog.String("path", string(makeFullpath(root, input))))
			}
			ents = append(ents, e)
			names = append(names, name)
			if e.mode.IsRegular() {
				if e.src != nil && e.isUnreferenced() && ctx.Err() == nil {
					e.markReferenced()
				}
				if e.digest().IsZero() {
					batch.start(ctx, string(makeFullpath(root, name)), e)
				}
			}
			continue
		}
		origFname := makeFullpath(root, input)
		resolvedName := makeFullpath(root, name)
		e = newLocalEntry()
		e.init(ctx, string(resolvedName), hfs.getExecutables(), hfs.OS)
		if errors.Is(e.err, context.Canceled) {
			return nil, nil, e.err
		}
		if v1 {
			slog.LogAttrs(ctx, slog.LevelDebug, "tree new entry",
				slog.String("path", string(resolvedName)))
		}
		ee, fname, err := hfs.storeProbeEntry(ctx, nil, origFname, resolvedName, resolvedName, e)
		if errors.Is(err, errDirEvicted) {
			if cerr := ctx.Err(); cerr != nil {
				return nil, nil, cerr
			}
			i--
			continue
		}
		if err != nil {
			// store may fail for missing dir. b/468142748
			slog.WarnContext(ctx, "failed to store entry", "path", string(fname), "entry_err", e.err, "err", err)
			if e.err == nil {
				e = &entry{err: err}
			}
			ents = append(ents, e)
			names = append(names, fname)
			continue
		}
		if ee != e && ee.mode.IsRegular() && ctx.Err() == nil && ee.src != nil {
			ee.markReferenced()
		}
		ents = append(ents, ee)
		names = append(names, fname)
		batch.start(ctx, string(fname), ee)
	}
	_, wspan := trace.NewSpan(ctx, "fs-entries-wait")
	nwait := batch.wait(ctx)
	wspan.SetAttr("waits", nwait)
	wspan.Close(nil)
	return ents, names, nil
}

// buildMerkletreeEntries converts resolved entries to merkletree format,
// filtering entries with errors and resolving symlinks that escape root
// if resolveEscapedSymlinks is true.
// inputs are the original relative paths (used for merkletree entry names).
// names are where ents are stored, with intermediate symlinks resolved,
// relative to root unless absolute.
// Entries are appended to dst if it is not nil.
func (hfs *HashFS) buildMerkletreeEntries(ctx context.Context, dst []merkletree.Entry, root string, inputs, names []path.Path, ents []*entry, resolveEscapedSymlinks bool) ([]merkletree.Entry, error) {
	entries := dst
	if entries == nil {
		entries = make([]merkletree.Entry, 0, len(inputs))
	}
	for i, e := range ents {
		fname := inputs[i]
		d, err := e.digestAndErr()
		if err != nil || e.isAbsentDir() || (d.IsZero() && !e.isSymlink() && !e.isDirectory()) {
			// TODO(b/435555841): hard fail instead
			if e.entryErrLogged.CompareAndSwap(false, true) {
				slog.WarnContext(ctx, "missing input entry",
					"path", string(fname),
					"digest", d,
					"target", e.target,
					"err", err)
			}
			continue
		}
		me := merkletree.Entry{
			Name:         fname,
			Data:         blob.NewData(e.src, d),
			IsExecutable: e.mode&0111 != 0,
			Target:       e.target,
		}
		if resolveEscapedSymlinks && e.isSymlink() {
			// A remote worker resolves the target from the input name.
			name := path.JoinRoot(root, fname)
			tname := makeFullpath(filepath.Dir(string(name)), path.Path(e.target))
			if escapesRoot(root, string(tname)) {
				var ok bool
				var err error
				me, ok, err = hfs.resolveEscapingSymlink(ctx, makeFullpath(root, names[i]), e, me)
				if err != nil {
					return nil, err
				}
				if !ok {
					continue
				}
			}
		}
		entries = append(entries, me)
	}
	return entries, nil
}

// UpdateEntry is an entry for Update.
type UpdateEntry struct {
	Name path.Path

	// if Entry is nil, use local disk (from RetrieveUpdateEntriesFromLocal), so need to calculate digest from file.
	// If Entry is not nil, use digest in Entry, rather than calculating digest from file.
	Entry *merkletree.Entry

	Size        int64
	Mode        fs.FileMode
	ModTime     time.Time
	CmdHash     []byte
	EdgeHash    []byte
	Action      digest.Digest
	UpdatedTime time.Time
	IsChanged   bool

	// IsLocal=true uses Entry, but assumes file exists on local,
	// to avoid unnecessary flush operation.
	IsLocal bool
}

func (e UpdateEntry) String() string {
	var buf strings.Builder
	fmt.Fprintf(&buf, "%q ", e.Name)
	if e.Entry != nil {
		switch {
		case !e.Entry.Data.IsZero():
			fmt.Fprintf(&buf, "file=%s ", e.Entry.Data.Digest())
		case e.Entry.Target != "":
			fmt.Fprintf(&buf, "symlink=%s ", e.Entry.Target)
		default:
			fmt.Fprintf(&buf, "dir ")
		}
	} else {
		fmt.Fprintf(&buf, "local ")
	}
	fmt.Fprintf(&buf, "mode=%s ", e.Mode)
	fmt.Fprintf(&buf, "mtime=%s ", e.ModTime.Format(time.RFC3339Nano))
	fmt.Fprintf(&buf, "cmdhash=%s ", base64.StdEncoding.EncodeToString(e.CmdHash))
	fmt.Fprintf(&buf, "edgehash=%s ", base64.StdEncoding.EncodeToString(e.EdgeHash))
	fmt.Fprintf(&buf, "action=%s ", e.Action)
	if !e.ModTime.Equal(e.UpdatedTime) {
		fmt.Fprintf(&buf, "updated_time=%s ", e.UpdatedTime.Format(time.RFC3339Nano))
	}
	fmt.Fprintf(&buf, "changed=%t is_local=%t", e.IsChanged, e.IsLocal)
	return buf.String()
}

// newEntryFromUpdate creates an entry from an UpdateEntry that has
// a non-nil Entry (from remote execution, or a local entry with a
// precomputed digest for restat_content).
func newEntryFromUpdate(ent UpdateEntry) *entry {
	e := &entry{
		mtime:       ent.ModTime,
		mode:        ent.Mode,
		cmdhash:     ent.CmdHash,
		edgehash:    ent.EdgeHash,
		action:      ent.Action,
		local:       ent.IsLocal,
		updatedTime: ent.UpdatedTime,
		isChanged:   ent.IsChanged,
	}
	e.initLocalReady(ent.IsLocal)
	switch {
	case !ent.Entry.Data.IsZero():
		if ent.Entry.IsExecutable {
			e.mode |= 0111
		}
		e.size = ent.Entry.Data.Digest().SizeBytes
		e.src = ent.Entry.Data
		e.d = ent.Entry.Data.Digest()
	case ent.Entry.Target != "":
		e.mode |= fs.ModeSymlink
		e.target = ent.Entry.Target
	default: // directory
		e.mode |= fs.ModeDir
		e.directory = &directory{}
	}
	e.publishMetaState()
	return e
}

// Update updates cache information for entries under workspaceRoot.
func (hfs *HashFS) Update(ctx context.Context, workspaceRoot string, entries []UpdateEntry) error {
	ctx, span := trace.NewSpan(ctx, "fs-update")
	defer span.Close(nil)
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	default:
	}
	hfs.clean.Store(false)

	// sort inputs, so update dir containing files first. b/300385880
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name < entries[j].Name
	})

	// Track which entries already exist on local disk before CartFS/ABFS
	// registration marks remote entries as local too.
	fromLocal := make([]bool, len(entries))
	for i, ent := range entries {
		fromLocal[i] = ent.IsLocal
	}

	if hfs.opt.CartFS != nil {
		hfs.cartfsRegister(ctx, workspaceRoot, entries, cartfsutil.UrgencyOnAccess)
	}
	if hfs.opt.ABFS != nil {
		hfs.abfsRegister(ctx, workspaceRoot, entries)
	}

	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	committed := make([]string, 0, len(entries))
	for i, ent := range entries {
		if debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "update",
				slog.Any("entry", ent))
		}
		fname := path.JoinRoot(workspaceRoot, ent.Name)
		e, resolvedFname, restoreMtime, published, err := hfs.resolveUpdateEntry(ctx, workspaceRoot, fname, ent, fromLocal[i])
		if e == nil {
			if err != nil {
				return err
			}
			continue // warning already logged
		}
		if published {
			if ent.IsLocal {
				if sub := e.getDir(); sub != nil && sub.recordPresent() {
					hfs.invalidateDirInputCachePair(fname, resolvedFname)
				}
				hfs.clearAbsentAncestors(resolvedFname, "", fname, entryMayBePrunable(e), false)
			} else if entryMayBePrunable(e) {
				hfs.clearAbsentAncestors(resolvedFname, "", fname, true, true)
			}
			hfs.postStoreEntry(ctx, fname, resolvedFname, e)
		} else if err = hfs.commitEntry(ctx, fname, e); err != nil {
			return err
		}
		if err := hfs.updateMtimeIfNeeded(ctx, string(fname), e, ent, restoreMtime); err != nil {
			return err
		}
		committed = append(committed, string(fname))
	}
	// A committed output can add a file under a cached directory input; drop
	// the stale expansions. Batched over all committed paths so a many-output
	// action does not rescan the cache per file.
	hfs.invalidateDirInputCache(committed...)
	return nil
}

// cartfsRegister registers file entries into Cartfs.
// marking successfully inserted entries as local.
func (hfs *HashFS) cartfsRegister(ctx context.Context, workspaceRoot string, entries []UpdateEntry, urgency cartfsutil.Urgency) {
	start := time.Now()
	var numUpdates int
	defer func() {
		slog.InfoContext(ctx, "cartfsRegister",
			"elapsed", time.Since(start),
			"entries", len(entries),
			"registered", numUpdates,
			"urgency", urgency)
	}()

	// TODO: pass UpdateEntry so artfs can set mtime?
	var updates []*cartfsutil.Registration
	var updateIdx []int
	var nFromLocals, nNonFiles int
	for i, ent := range entries {
		if ent.Entry == nil || ent.IsLocal {
			// UpdateEntry was captured from local disk
			// so file already exists on local disk.
			nFromLocals++
			continue
		}
		if ent.Entry.Data.IsZero() {
			// symlink or dir. handled in usual way.
			nNonFiles++
			continue
		}
		updateIdx = append(updateIdx, i)
		updates = append(updates, &cartfsutil.Registration{
			Entry:   *ent.Entry,
			Urgency: urgency,
		})
	}
	if len(updates) > 0 {
		numUpdates = len(updates)
		err := hfs.opt.CartFS.RegisterFiles(ctx, workspaceRoot, updates)
		if err != nil {
			slog.WarnContext(ctx, "cartfs register failed", "count", len(updates), "root", workspaceRoot, "err", err)
		} else {
			slog.InfoContext(ctx, "cartfs register", "count", len(updates), "root", workspaceRoot)
			// cartfsfs registered the update, so we can assume
			// these files exist locally.
			for ui, ei := range updateIdx {
				if updates[ui].Err != nil {
					slog.WarnContext(ctx, "cartfs register entry failed", "name", string(updates[ui].Entry.Name), "err", updates[ui].Err)
					continue
				}
				entries[ei].IsLocal = true
			}
		}
	} else {
		slog.WarnContext(ctx, "cartfs register empty", "from_local", nFromLocals, "not_file", nNonFiles)
	}
}

// abfsRegister registers file entries into ABFS.
// making successfully inserted entries as local.
func (hfs *HashFS) abfsRegister(ctx context.Context, workspaceRoot string, entries []UpdateEntry) {
	start := time.Now()
	var numUpdates int
	defer func() {
		slog.InfoContext(ctx, "abfsRegister",
			"elapsed", time.Since(start),
			"entries", len(entries),
			"registered", numUpdates)
	}()

	var updates []*abfsutil.Registration
	var updateIdx []int
	var nFromLocals, nNonFiles int
	for i, ent := range entries {
		if ent.Entry == nil || ent.IsLocal {
			// UpdateEntry was captured from local disk
			// so file already exists on local disk.
			nFromLocals++
			continue
		}
		if ent.Entry.Data.IsZero() {
			// symlink or dir. handled in usual way.
			nNonFiles++
			continue
		}
		updateIdx = append(updateIdx, i)
		updates = append(updates, &abfsutil.Registration{
			Entry: *ent.Entry,
		})
	}
	if len(updates) > 0 {
		numUpdates = len(updates)
		err := hfs.opt.ABFS.RegisterFiles(ctx, workspaceRoot, updates)
		if err != nil {
			slog.WarnContext(ctx, "abfs register failed", "count", len(updates), "root", workspaceRoot, "err", err)
		} else {
			slog.InfoContext(ctx, "abfs register", "count", len(updates), "root", workspaceRoot)
			// abfs registered the update, so we can assume
			// these files exist locally.
			for ui, ei := range updateIdx {
				if updates[ui].Err != nil {
					slog.WarnContext(ctx, "abfs register entry failed", "name", string(updates[ui].Entry.Name), "err", updates[ui].Err)
					continue
				}
				entries[ei].IsLocal = true
			}
		}
	} else {
		slog.WarnContext(ctx, "abfs register empty", "from_local", nFromLocals, "not_file", nNonFiles)
	}
}

// resolveUpdateEntry prepares or publishes the entry for an UpdateEntry.
// When published is true, the entry is already live in the directory tree at
// resolvedFname and the caller must run postStoreEntry rather than commitEntry.
// restoreMtime reports whether disk mtime must be restored via Chtimes (when a
// local !IsChanged update rolls ModTime back to an earlier timestamp).
// Returns (nil, "", false, false, nil) if the entry was not found (warning logged).
// Returns (nil, "", false, false, err) on fatal errors like context cancellation.
func (hfs *HashFS) resolveUpdateEntry(ctx context.Context, workspaceRoot string, fname path.Path, ent UpdateEntry, fromLocal bool) (*entry, path.Path, bool, bool, error) {
	if ent.Entry != nil {
		e := newEntryFromUpdate(ent)
		restoreMtime := fromLocal && !ent.IsChanged
		if fromLocal && !ent.Entry.Data.IsZero() {
			// Preserve osfs.FileSource from the existing local entry (from
			// RetrieveUpdateEntriesFromLocal, digested for restat_content)
			// instead of wrapping it in blob.Data, without mutating prev in place.
			if prev, _, _, ok := hfs.dirLookup(ctx, workspaceRoot, ent.Name); ok &&
				prev.isLocalReady() &&
				prev.isSourceFile(hfs.OS, string(fname)) &&
				prev.getErr() == nil &&
				prev.digest() == ent.Entry.Data.Digest() {
				e.src = prev.src
				restoreMtime = !ent.IsChanged && !prev.getMtime().Equal(ent.ModTime)
			}
		}
		return e, "", restoreMtime, false, nil
	}
	// Entry was captured by RetrieveUpdateEntriesFromLocal,
	// so look up the existing entry via the root directory to obtain the full
	// symlink-resolved path and parent directory.
	for {
		cur, resolved, parentDir, ok := hfs.directory.lookup(ctx, fname)
		if !ok {
			slog.WarnContext(ctx, "failed to update: no entry", "path", string(ent.Name))
			return nil, "", false, false, nil
		}
		if parentDir != nil {
			canCloneLocal := cur.directory != nil || !ent.IsLocal || (cur.isLocalReady() && len(cur.buf) == 0 && (cur.isSymlink() || cur.isSourceFile(hfs.OS, string(resolved)) || cur.isSourceFile(hfs.OS, string(fname))))
			if canCloneLocal && cur.mode.Type() == ent.Mode.Type() && cur.getErr() == nil && (cur.getMtime().Equal(ent.ModTime) || cur.directory != nil) {
				clone := cur.clone()
				if clone.err == nil && (clone.mtime.Equal(ent.ModTime) || clone.directory != nil) {
					if clone.isDirectory() && ent.IsLocal && !clone.isLocalReady() {
						clone.initLocalReady(true)
					}
					clone.applyUpdateMetadata(ent)
					clone.mode = ent.Mode
					clone.publishMetaState()
					if !parentDir.swapChild(entryBaseName(resolved), cur, clone) {
						continue
					}
					return clone, resolved, false, true, nil
				}
			}
		}
		// Mtime changed on a non-directory, type mismatch, negative/error entry,
		// non-local-ready file, or nil parentDir (missingEntry): re-init from disk.
		restoreMtime := fromLocal && !ent.IsChanged
		e := newLocalEntry()
		e.init(ctx, string(fname), hfs.getExecutables(), hfs.OS)
		e.applyUpdateMetadata(ent)
		if err := e.getErr(); errors.Is(err, context.Canceled) {
			return nil, "", false, false, err
		}
		return e, "", restoreMtime, false, nil
	}
}

// updateMtimeIfNeeded updates the mtime on disk after storing an entry.
// Directories always get mtime updated. Regular local files get mtime updated
// when changed or when restoreMtime is true (e.g. local restat_content
// restored an older mtime on a rewritten file). Symlinks are skipped since
// os.Chtimes would update the target's mtime, invalidating it in .siso_fs_state.
func (hfs *HashFS) updateMtimeIfNeeded(ctx context.Context, fname string, e *entry, ent UpdateEntry, restoreMtime bool) error {
	if e.isDirectory() {
		err := hfs.OS.Chtimes(ctx, fname, time.Time{}, ent.ModTime)
		if err != nil {
			slog.WarnContext(ctx, "failed to update dir mtime", "path", fname, "err", err)
		}
		return nil
	}
	if !ent.IsLocal || (!ent.IsChanged && !restoreMtime) || e.isSymlink() {
		return nil
	}
	err := hfs.OS.Chtimes(ctx, fname, time.Time{}, e.getMtime())
	if errors.Is(err, fs.ErrNotExist) {
		slog.WarnContext(ctx, "failed to update mtime", "path", fname, "err", err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to update mtime of %s: %w", fname, err)
	}
	return nil
}

// RetrieveUpdateEntries gets UpdateEntry for fnames at root.
//
// It skips only fnames that are absent from BOTH the hashFS cache and local
// disk. Such a name contributes nothing to the snapshot anyway (Entries drops
// entries whose stat errored), and statting+storing it here would install a
// negative (ErrNotExist) entry in the shared hashFS. In racing mode that races
// a concurrent local racer producing the same output and poisons its entry — in
// particular the depfile, which carries no cmdhash and so is unprotected in
// shouldKeep — surfacing as a spurious "failed to get depfile". A name hashFS
// already has an entry for (e.g. a remote output left in hashFS/CAS but not
// materialized locally) is kept, so its cached digest stays in the snapshot that
// RecordPreOutputs feeds to restat_content (used by the racing remote winner in
// runRacing, which records outputs after the race is decided).
func (hfs *HashFS) RetrieveUpdateEntries(ctx context.Context, root string, fnames []path.Path) []UpdateEntry {
	ctx, span := trace.NewSpan(ctx, "fs-update-entries")
	defer span.Close(nil)
	existing := make([]path.Path, 0, len(fnames))
	for _, fname := range fnames {
		fullname := makeFullpath(root, fname)
		if _, _, _, ok := hfs.directory.lookup(ctx, fullname); ok {
			// cached in hashFS (maybe a remote output not on local disk).
			existing = append(existing, fname)
			continue
		}
		if _, err := hfs.OS.Lstat(ctx, string(fullname)); err == nil {
			existing = append(existing, fname)
		}
	}
	ents, err := hfs.Entries(ctx, root, existing)
	if err != nil {
		slog.WarnContext(ctx, "failed to get entries", "err", err)
	}
	entries := make([]UpdateEntry, 0, len(ents))
	for _, ent := range ents {
		fi, err := hfs.Stat(ctx, root, ent.Name)
		if err != nil {
			slog.WarnContext(ctx, "failed to stat", "path", string(ent.Name), "err", err)
			continue
		}
		entries = append(entries, UpdateEntry{
			Name:        ent.Name,
			Entry:       &ent,
			Size:        fi.Size(),
			Mode:        fi.Mode(),
			ModTime:     fi.ModTime(),
			CmdHash:     fi.CmdHash(),
			EdgeHash:    fi.EdgeHash(),
			Action:      fi.Action(),
			UpdatedTime: fi.UpdatedTime(),
			IsChanged:   fi.IsChanged(),
			IsLocal:     fi.e.isLocalReady(),
		})
	}
	return entries
}

// RetrieveUpdateEntriesFromLocal gets UpdateEntry for fnames at root from local disk.
// It is intended to be used for local execution outputs in cmd.RecordOutputsFromLocal.
// It won't wait for digest calculation for entries, so UpdateEntry's Entry
// will be nil.
// It will forget recorded enties when err (doesn't exist or so).
func (hfs *HashFS) RetrieveUpdateEntriesFromLocal(ctx context.Context, root string, fnames []path.Path) []UpdateEntry {
	ctx, span := trace.NewSpan(ctx, "fs-update-entries-from-local")
	defer span.Close(nil)

	ents := make([]UpdateEntry, 0, len(fnames))
	verifiedDirs := make(map[string]struct{})
	var invalidatePaths, clearLabels, clearDirs []string
	defer func() {
		hfs.flushInvalidations(invalidatePaths, clearLabels, clearDirs)
	}()
	for _, fname := range fnames {
		if ctx.Err() != nil {
			return ents
		}
		fullname := path.Path(trimTrailingSlash(string(normalizeTreePath(makeFullpath(root, fname)))))
		lfi, err := hfs.OS.Lstat(ctx, osPathFromSlashPrefix(string(fullname)))
		missing := isNotExistOrNotDir(err)
		if err != nil && !missing {
			slog.WarnContext(ctx, "failed to access local", "path", string(fname), "err", err)
			continue
		}
		res := hfs.invalidateStaleSymlinkAncestorsWith(ctx, root, fullname, verifiedDirs, !missing)
		if recordAncestorInvalidation(res, fullname, &invalidatePaths, &clearLabels, &clearDirs) {
			clear(verifiedDirs)
		}
		if res.ok && !isFilesystemRoot(string(res.resolved)) {
			if e, resolved, dir, ok := hfs.directory.lookup(ctx, res.resolved); ok && e != nil && dir != nil && resolved == res.resolved {
				switch {
				case missing && res.preserveMissing:
					hfs.dropLocalReadyAbsent(ctx, e, resolved, dir, &invalidatePaths, &clearLabels, &clearDirs)
				case missing || !lfi.IsDir() || e.getDir() == nil:
					if dir.deleteChildIf(entryBaseName(resolved), e) {
						if e.getDir() != nil {
							clearDirs = append(clearDirs, string(resolved))
						} else {
							clearLabels = append(clearLabels, string(resolved))
						}
					}
				}
			}
		}
		invalidatePaths = append(invalidatePaths, string(res.resolved), string(fullname))
		if missing {
			slog.WarnContext(ctx, "missing local", "path", string(fname), "err", err)
			continue
		}
		hfs.clearAbsentAncestorsPair(fullname, res.resolved)
		ents = append(ents, UpdateEntry{
			Name:    fname,
			Size:    lfi.Size(),
			Mode:    lfi.Mode(),
			ModTime: lfi.ModTime(),
			IsLocal: true,
		})
	}
	// capture hashfs for all fnames after all missing entries, parents
	// are invalidated in the above loop.
	//
	// needCompute=false: only cmdhash/edgehash/action/updatedTime/
	// isChanged are read below, none needing a digest. The following
	// Update replaces this entry, so digesting it here would just be a
	// duplicate open+read of a file Update digests again.
	for i, ent := range ents {
		if ctx.Err() != nil {
			return ents[:i]
		}
		fi, err := hfs.stat(ctx, root, ent.Name, statOpts{needCompute: false})
		if err != nil {
			slog.WarnContext(ctx, "failed to stat after invalidate", "path", string(ent.Name), "err", err)
		} else {
			ent.CmdHash = fi.CmdHash()
			ent.EdgeHash = fi.EdgeHash()
			ent.Action = fi.Action()
			ent.UpdatedTime = fi.UpdatedTime()
			ent.IsChanged = fi.IsChanged()
			ents[i] = ent
		}
	}
	return ents
}

type noSource struct {
	filename string
}

func (ns noSource) Open(ctx context.Context) (io.ReadCloser, error) {
	return nil, fmt.Errorf("no source for %s", ns.filename)
}

func (ns noSource) String() string {
	return fmt.Sprintf("noSource:%s", ns.filename)
}

type noDataSource struct{}

func (noDataSource) Source(_ context.Context, d digest.Digest, fname string) blob.Source {
	return noSource{fname}
}

// NeedFlush returns whether fname needs to be flushed based on OutputLocal option.
// isDir reports whether fname is a directory output.
func (hfs *HashFS) NeedFlush(ctx context.Context, workspaceRoot string, fname path.Path, isDir bool) bool {
	return hfs.opt.OutputLocal(ctx, MakeFullpath(workspaceRoot, string(fname)), isDir)
}

// expandFlushDirs expands each declared directory artifact (a path with a
// trailing slash) into the directory plus all its descendants, so flushing a
// directory artifact materializes its whole tree to disk (flushDir alone only
// creates the directory node).
//
// Only trailing-slash paths are expanded. A path that resolves to a directory
// but was declared as a plain file output (e.g. a legacy "copy" of a directory
// tree) is flushed as-is: its descendants stay in hashfs and are not written to
// local disk, preserving build-without-the-bytes for those outputs.
func (hfs *HashFS) expandFlushDirs(ctx context.Context, workspaceRoot string, files []string) []string {
	if !slices.ContainsFunc(files, isDirArtifact) {
		// the same files as below, without a map.
		expanded := slices.Clone(files)
		slices.Sort(expanded)
		return slices.Compact(expanded)
	}
	var expanded []string
	// Dedup: a duplicate path would block the Flush loop on an already-drained
	// e.lready channel (and can trigger a redundant second flush).
	seen := make(map[string]bool)
	add := func(p string) {
		if seen[p] {
			return
		}
		seen[p] = true
		expanded = append(expanded, p)
	}
	// Walk the in-memory hashfs tree, not fs.WalkDir over FileSystem: the
	// directory being flushed may not exist on local disk yet, so WalkDir's
	// initial stat would fail to recognize it and never descend.
	var walk func(rel string)
	walk = func(rel string) {
		if seen[rel] {
			// Guards against unbounded recursion if the in-memory tree ever
			// presents a cycle, and skips redundant re-walks.
			return
		}
		add(rel)
		dents, err := hfs.ReadDir(ctx, workspaceRoot, path.New(rel))
		if err != nil {
			slog.WarnContext(ctx, "expand flush dir failed", "dir", rel, "err", err)
			return
		}
		for _, de := range dents {
			child := filepath.ToSlash(filepath.Join(rel, de.Name()))
			if de.IsDir() {
				walk(child)
			} else {
				add(child)
			}
		}
	}
	for _, file := range files {
		if !isDirArtifact(file) {
			// Not a declared directory artifact. Flush as-is, even if it happens
			// to resolve to a directory on disk.
			add(file)
			continue
		}
		dir := strings.TrimSuffix(file, "/")
		fname := makeFullpath(workspaceRoot, path.New(dir))
		e, _, _, ok := hfs.directory.lookup(ctx, fname)
		if !ok || !e.isDirectory() {
			add(dir)
			continue
		}
		if e.isAbsentDir() {
			continue
		}
		walk(dir)
	}
	// Sort so an ancestor directory always precedes its members: Flush
	// materializes directories in slice order, before launching member flushes.
	// Returning expanded (not files) also dedups a caller's duplicate paths.
	slices.Sort(expanded)
	return expanded
}

// isDirArtifact reports whether file is a declared directory artifact.
func isDirArtifact(file string) bool {
	return strings.HasSuffix(file, "/")
}

// flushLocalReady restores the mtime of the entry e of root/fname, which
// needs no download, if the entry changed it. It reports whether e is a
// generated directory.
func (hfs *HashFS) flushLocalReady(ctx context.Context, root string, fname path.Path, e *entry, debug bool) (generatedDir bool, err error) {
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "flush local ready", slog.String("path", string(makeFullpath(root, fname))))
	}
	absentDir := e.isAbsentOnDisk()
	e.mu.Lock()
	// TODO: support for abfs too if abfs provides trigger downloading.
	// flush will be called when it will be used
	// for local action.
	// better for performance to trigger downloading
	// when flush (in batch), rather than let them
	// download on access (serially).
	// it didn't work well with gitws. b/558938598

	if !absentDir && e.mtimeUpdated && !e.isSymlink() {
		// mtime was updated after entry sets mtime from the local disk.
		// Don't update mtime for symlink,
		// since os.Chtimes updates the mtime of target
		// and it makes the target invalidated
		// in .siso_fs_state since mtime doesn't match.
		fullname := makeFullpath(root, fname)
		err := hfs.OS.Chtimes(ctx, string(fullname), time.Time{}, e.mtime)
		if errors.Is(err, fs.ErrNotExist) {
			e.mu.Unlock()
			return false, fmt.Errorf("flush %s local-ready: %w", fullname, err)
		}
		if err != nil {
			slog.InfoContext(ctx, "flush local ready mtime update", "path", string(fullname), "err", err)
		} else {
			if debug {
				slog.LogAttrs(ctx, slog.LevelDebug, "flush local ready mtime update", slog.String("path", string(fullname)))
			}
			e.mtimeUpdated = false
		}
	}
	err = e.err
	generatedDir = e.isDirectory() && len(e.cmdhash) > 0 && !absentDir
	e.markReferenced()
	e.mu.Unlock()
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errNotRegular) {
		slog.WarnContext(ctx, "flush local-ready skipped", "path", string(makeFullpath(root, fname)), "err", err)
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("flush %s local-ready: %w", makeFullpath(root, fname), err)
	}
	return generatedDir, nil
}

// flushedDirEntry pairs a materialized directory with its entry so Flush can
// restore the directory's mtime after all of its members are written.
type flushedDirEntry struct {
	fname string
	e     *entry
}

func (hfs *HashFS) tmpFileSuffix() string {
	if hfs.tmpDirs != nil {
		return hfs.tmpDirs.suffix
	}
	return tmpFileSuffix
}

// Flush flushes cached information for files under workspaceRoot to local disk.
func (hfs *HashFS) Flush(ctx context.Context, workspaceRoot string, files []path.Path) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ctx, span := trace.NewSpan(ctx, "flush")
	defer span.Close(nil)
	files = path.Paths(hfs.expandFlushDirs(ctx, workspaceRoot, path.Strings(files)))
	// errgroup.WithContext cancels its derived ctx once eg.Wait returns; keep
	// the pre-errgroup ctx for the post-flush directory mtime restore below.
	flushCtx := ctx
	eg, ctx := errgroup.WithContext(ctx)
	var flushedDirs []flushedDirEntry
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	for _, file := range files {
		e, resolved, _, ok := hfs.dirLookup(ctx, workspaceRoot, file)
		if !ok {
			// If it doesn't exist in memory, just use local disk as is.
			continue
		}
		select {
		case need := <-e.lready:
			if !need {
				// need=false means file is already downloaded,
				// or entry was constructed from local disk.
				if e.isAbsentOnDisk() && e.directory.hasPendingEntries() {
					fname := makeFullpath(workspaceRoot, file)
					resolvedFull := makeFullpath(workspaceRoot, resolved)
					if err := ensureDirForFlush(ctx, osPathFromSlashPrefix(trimTrailingSlash(string(resolvedFull))), hfs.OS); err != nil {
						cancel()
						if werr := eg.Wait(); werr != nil {
							slog.WarnContext(ctx, "flush: drained pending flushes", "err", werr)
						}
						return fmt.Errorf("flush dir %s: %w", fname, err)
					}
					if e.directory.recordPresent() {
						hfs.invalidateDirInputCachePair(fname, resolvedFull)
					}
					hfs.clearAbsentAncestorsPair(fname, resolvedFull)
				}
				generatedDir, err := hfs.flushLocalReady(ctx, workspaceRoot, file, e, debug)
				if err != nil {
					return err
				}
				if generatedDir {
					// Members flushed below may still be written into this
					// local-ready generated directory, re-bumping its on-disk
					// mtime; record it for the mtime restore after eg.Wait. A
					// source directory (no cmdhash) is left alone: rewriting
					// its mtime would hide a user's mid-build change from
					// updateDir.
					flushedDirs = append(flushedDirs, flushedDirEntry{fname: string(makeFullpath(workspaceRoot, file)), e: e})
				}
				continue
			}
		case <-ctx.Done():
			return fmt.Errorf("flush wait local-ready %s: %w", makeFullpath(workspaceRoot, file), context.Cause(ctx))
		}
		fname := makeFullpath(workspaceRoot, file)
		resolved = makeFullpath(workspaceRoot, resolved)
		hfs.digester.compute(ctx, string(fname), e)
		ctx, done, err := acquireFlush(ctx, hfs.opt.FlushGate)
		if err != nil {
			// flush failed, so may need to flush again.
			select {
			case e.lready <- true:
			default:
			}
			return fmt.Errorf("flush admission %s: %w", fname, err)
		}
		if e.isDirectory() {
			// Materialize a directory synchronously: a member's flush MkdirAll's
			// its parent, so any stale file/symlink at the directory's path must
			// be cleared before member flushes launch.
			onFlushed := func() {
				hfs.invalidateDirInputCachePair(fname, resolved)
				hfs.clearAbsentAncestorsPair(fname, resolved)
			}
			err = e.flush(ctx, string(fname), hfs.OS, hfs.tmpFileSuffix(), max(fetch.Timeout(e.digest()), hfs.opt.MinFlushTimeout), onFlushed)
			done(err)
			if err != nil {
				// Cancel and drain member flushes already launched, so no
				// goroutine keeps mutating outputs after Flush reports failure.
				cancel()
				if werr := eg.Wait(); werr != nil {
					slog.WarnContext(ctx, "flush: drained pending flushes", "err", werr)
				}
				return fmt.Errorf("flush dir %s: %w", fname, err)
			}
			// flushDir set this directory's mtime, but writing members into
			// it afterward re-bumps it on disk; record it for the restore below.
			flushedDirs = append(flushedDirs, flushedDirEntry{fname: string(fname), e: e})
			continue
		}
		eg.Go(func() (err error) {
			defer func() { done(err) }()
			wasMemOnly := len(e.buf) > 0 && e.local
			var onFlushed func()
			if e.getErr() == nil {
				onFlushed = func() {
					hfs.clearAbsentAncestorsPair(fname, resolved)
					if wasMemOnly {
						if cur, curResolved, _, ok := hfs.directory.lookup(ctx, resolved); ok && cur.lready == e.lready {
							hfs.journalEntry(ctx, string(curResolved), cur)
						}
					}
				}
			}
			err = e.flush(ctx, string(fname), hfs.OS, hfs.tmpFileSuffix(), max(fetch.Timeout(e.digest()), hfs.opt.MinFlushTimeout), onFlushed)
			// flush should not fail with cas not found error.
			// but if it failed, current recorded digest should
			// be wrong, so should delete from the hashfs.
			if code := status.Code(err); code == codes.NotFound {
				slog.WarnContext(ctx, "flush failed, deleting from hashfs", "path", string(fname), "err", err)
				hfs.directory.delete(ctx, fname)
			}
			return err
		})
	}
	if err := eg.Wait(); err != nil {
		return err
	}
	// flushDir sets each directory's mtime to its recorded value, but writing
	// members into a directory re-bumps it on disk afterward. Restore every
	// flushed directory's mtime now that all members are written, so it stays
	// consistent with .siso_fs_state and isn't invalidated on reload. This
	// mirrors the file mtime handling in flushRegularFile.
	for _, d := range flushedDirs {
		mtime := d.e.getMtime()
		if err := hfs.OS.Chtimes(flushCtx, d.fname, time.Time{}, mtime); err != nil {
			slog.WarnContext(flushCtx, "flush restore dir mtime failed", "dir", d.fname, "err", err)
		}
	}
	return nil
}

func (hfs *HashFS) clearAbsentAncestorsResolved(resolved, alias path.Path) {
	hfs.clearAbsentAncestors(resolved, "", alias, false, false)
}

func (hfs *HashFS) clearAbsentAncestorsPair(orig, resolved path.Path) {
	hfs.clearAbsentAncestors(orig, resolved, "", false, false)
}

func (hfs *HashFS) clearAbsentAncestors(walkA, walkB, alias path.Path, dirtyAbsent, onlyDirty bool) {
	if !hfs.hasAbsentTracking() {
		return
	}
	var invalidate []string
	changed := walkA != "" && hfs.clearAbsentAncestorsWalk(walkA, nil, 0, &invalidate, dirtyAbsent, onlyDirty)
	if walkB != "" && walkB != walkA && hfs.clearAbsentAncestorsWalk(walkB, nil, 0, &invalidate, dirtyAbsent, onlyDirty) {
		changed = true
	}
	if !changed {
		return
	}
	for _, p := range [...]path.Path{walkA, walkB, alias} {
		if p != "" {
			invalidate = append(invalidate, string(p))
		}
	}
	hfs.invalidateDirInputCache(invalidate...)
}

func (hfs *HashFS) clearAbsentAncestorsWalk(fname path.Path, visited map[path.Path]struct{}, depth int, invalidate *[]string, dirtyAbsent, onlyDirty bool) bool {
	if !hfs.hasAbsentTracking() || depth >= maxSymlinks {
		return false
	}
	fname = normalizeTreePath(path.Path(strings.TrimRight(string(fname), "/")))
	if fname == "" {
		return false
	}
	if visited != nil {
		if _, seen := visited[fname]; seen {
			return false
		}
		visited[fname] = struct{}{}
	}
	changed := false
	diskMissing := onlyDirty
	full := string(fname)
	d := hfs.directory
	s := full
	for s != "" {
		s = strings.TrimPrefix(s, "/")
		elem, rest, ok := strings.Cut(s, "/")
		if !ok {
			break
		}
		prefix := full[:len(full)-len(rest)-1]
		if runtime.GOOS == "windows" && elem == "" && prefix == "/" && isUNCRootPrefix(full) {
			prefix = "//"
		}
		e, loaded := d.child(elem)
		if !loaded || e == nil {
			break
		}
		if e.isSymlink() {
			next := resolveSymlinkClean(prefix, e.target, rest)
			if next != fname {
				if visited == nil {
					visited = make(map[path.Path]struct{}, 4)
					visited[fname] = struct{}{}
				}
				if hfs.clearAbsentAncestorsWalk(next, visited, depth+1, invalidate, dirtyAbsent, onlyDirty) {
					changed = true
					*invalidate = append(*invalidate, prefix)
				}
			}
			break
		}
		sub := e.getDir()
		if sub == nil {
			break
		}
		if diskMissing {
			sub.markAbsentDirty()
		} else if !sub.bumpGenIfPresent() {
			if !isSyntheticRootPrefix(prefix) {
				lfi, lerr := os.Lstat(osPathFromSlashPrefix(prefix))
				if lerr != nil || !lfi.IsDir() {
					if !dirtyAbsent {
						break
					}
					diskMissing = true
					sub.markAbsentDirty()
					d = sub
					s = rest
					continue
				}
			}
			if sub.recordPresent() {
				changed = true
				*invalidate = append(*invalidate, string(path.New(prefix)))
			}
		}
		d = sub
		s = rest
	}
	return changed
}

// Refresh refreshes cached file entries.
func (hfs *HashFS) Refresh(ctx context.Context) error {
	defer trace.Begin(ctx, "hashfs.Refresh").End()
	// TODO: optimize?
	state := hfs.State(ctx)
	// reset loaded as it reset entry data.
	hfs.loaded.Store(false)
	hfs.absent.dirs.Store(0)
	hfs.directory = &directory{isRoot: true, absent: &hfs.absent}
	hfs.refreshGen.Add(1)
	hfs.dirs.Clear()
	// The tree is rebuilt from state, so any memoized directory-input
	// expansion is detached from it; drop the cache and its gate.
	hfs.dirInputCache.Clear()
	hfs.dirInputCached.Store(false)
	err := hfs.SetState(ctx, state)
	werr := hfs.WaitReady(ctx)
	if err != nil {
		return err
	}
	return werr
}

// FileInfo implements https://pkg.go.dev/io/fs#FileInfo.
type FileInfo struct {
	root  string
	fname path.Path
	e     *entry
	fis   []FileInfo
}

func (fi FileInfo) Path() path.Path {
	return path.JoinRoot(fi.root, fi.fname)
}

// Name is a base name of the file.
func (fi FileInfo) Name() string {
	return filepath.Base(string(fi.fname))
}

// Size is a size of the file.
func (fi FileInfo) Size() int64 {
	return fi.e.size
}

// Mode is a file mode of the file.
func (fi FileInfo) Mode() fs.FileMode {
	return fi.e.mode
}

// ModTime is a modification time of the file.
func (fi FileInfo) ModTime() time.Time {
	return fi.e.getMtime()
}

// UpdatedTime is a update time of the file.
// Usually it is the same with ModTime, but may differ for restat=1.
func (fi FileInfo) UpdatedTime() time.Time {
	return fi.e.getUpdatedTime()
}

// IsChanged returns true if file has been changed in the session.
func (fi FileInfo) IsChanged() bool {
	return fi.e.isChanged
}

// IsMissingChecked returns true if file has been checked existence
// for ForgetMissings.
func (fi FileInfo) IsMissingChecked() bool {
	fi.e.mu.RLock()
	defer fi.e.mu.RUnlock()
	return fi.e.isMissingChecked
}

// IsDir returns true if it is the directory.
func (fi FileInfo) IsDir() bool {
	return fi.e.mode.IsDir()
}

// Sys returns merkletree Entry of the file.
// For local file, digest may not be calculated yet.
// Use Entries to get correct merkletree.Entry.
func (fi FileInfo) Sys() any {
	d := fi.e.digest()
	return merkletree.Entry{
		Name:         fi.Path(),
		Data:         blob.NewData(fi.e.src, d),
		IsExecutable: fi.e.mode&0111 != 0,
		Target:       fi.e.target,
	}
}

// HasDigest reports whether the digest of the file is known, so that
// Entries returns the file without computing its digest.
func (fi FileInfo) HasDigest() bool {
	return !fi.e.digest().IsZero()
}

// CmdHash returns a cmdhash that created the file.
func (fi FileInfo) CmdHash() []byte {
	return fi.e.cmdhash
}

// EdgeHash returns a edgehash that created the file.
func (fi FileInfo) EdgeHash() []byte {
	return fi.e.edgehash
}

// Action returns a digest of action that created the file.
func (fi FileInfo) Action() digest.Digest {
	return fi.e.action
}

// Target returns a symlink target of the file, or empty if it is not symlink.
func (fi FileInfo) Target() string {
	return fi.e.target
}

// IsProtectedOutput reports whether the entry is a protected output.
func (fi FileInfo) IsProtectedOutput() bool {
	return fi.e != nil && fi.e.isProtectedOutput()
}

// IsLocalReady reports whether the entry is materialized on local disk.
func (fi FileInfo) IsLocalReady() bool {
	return fi.e != nil && fi.e.isLocalReady()
}

// Symlinks returns a symlink's FileInfo to resolve the file.
func (fi FileInfo) Symlinks() []FileInfo {
	return fi.fis
}

// DirEntry implements https://pkg.go.dev/io/fs#DirEntry.
type DirEntry struct {
	fi FileInfo
}

// Name is a base name in the directory.
func (de DirEntry) Name() string {
	return de.fi.Name()
}

// IsDir returns true if it is a directory.
func (de DirEntry) IsDir() bool {
	return de.fi.IsDir()
}

// Type returns a file type.
func (de DirEntry) Type() fs.FileMode {
	return de.fi.Mode().Type()
}

// Info returns a FileInfo.
func (de DirEntry) Info() (fs.FileInfo, error) {
	if de.fi.e != nil && de.fi.e.src != nil {
		de.fi.e.markReferenced()
	}
	return de.fi, nil
}

// waitUntilModTime ensures mtime is past timestamp
// for clock stepback by NTP.
func waitUntilModTime(ctx context.Context, fullname string, mtime time.Time) error {
	now := time.Now()
	if !mtime.After(now) {
		return nil
	}
	if mtime.Sub(now) > 5*time.Second {
		return fmt.Errorf("future mtime on %s: mtime=%s now=%s", fullname, mtime, now)
	}
	// report error as it implies that broken time synchronization
	// so unreliable build.
	slog.ErrorContext(ctx, "waiting for future mtime", "path", fullname, "mtime", mtime, "now", now)
	started := now
	for time.Since(started) < 5*time.Second {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(min(5*time.Second, mtime.Sub(now))):
		}
		now = time.Now()
		if !mtime.After(now) {
			slog.WarnContext(ctx, "future mtime corrected", "path", fullname, "elapsed", time.Since(started))
			return nil
		}
	}
	return fmt.Errorf("future mtime on %s: mtime=%s now=%s %s", fullname, mtime, started, now)
}
