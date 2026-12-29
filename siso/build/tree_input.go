// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/reapi/merkletree"
	"go.chromium.org/build/siso/reapi/retry"
)

// treeInputs resolves subtrees for dirs via fn. Per-dir errors omit that
// dir, except reapi.LookupError, which aborts the whole call because the
// CAS didn't respond.
func treeInputs(ctx context.Context, fn func(context.Context, string) (merkletree.TreeEntry, error), precomputedDirs, dirs []string) ([]merkletree.TreeEntry, error) {
	treeEntries := make([]merkletree.TreeEntry, len(precomputedDirs)+len(dirs))
	errs := make([]error, len(treeEntries))
	var wg sync.WaitGroup
	wg.Add(len(treeEntries))
	for i, dir := range precomputedDirs {
		go func() {
			defer wg.Done()
			ti, err := fn(ctx, dir)
			if err != nil {
				slog.WarnContext(ctx, "treeinput precomputed", "dir", dir, "err", err)
				errs[i] = err
				return
			}
			treeEntries[i] = ti
		}()
	}
	i0 := len(precomputedDirs)
	v1 := slog.Default().Enabled(ctx, slog.LevelDebug)
	for i, dir := range dirs {
		go func() {
			defer wg.Done()
			ti, err := fn(ctx, dir)
			if err != nil {
				if v1 {
					slog.LogAttrs(ctx, slog.LevelDebug, "treeinput dir", slog.String("dir", dir), slog.Any("err", err))
				}
				errs[i0+i] = err
				return
			}
			treeEntries[i0+i] = ti
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if _, ok := errors.AsType[reapi.LookupError](err); ok {
			return nil, err
		}
	}
	treeEntries = slices.DeleteFunc(treeEntries, func(e merkletree.TreeEntry) bool {
		return e.Name == ""
	})
	return treeEntries, nil
}

func (b *Builder) resolveSymlinkForInputDeps(ctx context.Context, dir, labelSuffix string, inputDeps map[string][]string) (string, []string, error) {
	fsys := b.hashFS.FileSystem(ctx, b.path.WorkspaceRoot)
	// Existence + visited-symlink chain only; StatIfExists skips the
	// per-call dir mtime-refresh Lstat (~2.3M/build on chrome).
	fi, err := fsys.StatIfExists(dir)
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.LogAttrs(ctx, slog.LevelDebug, "input deps stat", slog.String("dir", dir), slog.Any("err", err))
	}
	if err != nil {
		return "", nil, fmt.Errorf("not in input_deps: stat err %s: %w", dir, err)
	}
	if files, ok := labelInputDeps(inputDeps, dir, labelSuffix); ok {
		return dir, files, nil
	}
	// visited may be outside of workspace, which won't be returned
	// by VisitedPath, so dir is always workspace relative path.
	for _, v := range fsys.VisitedPaths(fi) {
		if v == dir {
			continue
		}
		if files, ok := labelInputDeps(inputDeps, v, labelSuffix); ok {
			return v, files, nil
		}
	}
	return "", nil, errNotInInputDeps
}

// errNotInInputDeps is the error for a dir that has no input deps. It
// doesn't name the dir, because most dirs have none and callers log
// the dir with the error.
var errNotInInputDeps = errors.New("not in input_deps")

// labelInputDeps returns inputDeps[dir+labelSuffix], without building
// the key in the heap for a short dir.
func labelInputDeps(inputDeps map[string][]string, dir, labelSuffix string) ([]string, bool) {
	var buf [256]byte
	key := append(append(buf[:0], dir...), labelSuffix...)
	files, ok := inputDeps[string(key)]
	return files, ok
}

// treeInput returns the precomputed subtree of dir. A file under dir that
// remoteInputs maps to another local file is that file in the subtree.
func (b *Builder) treeInput(ctx context.Context, dir, labelSuffix string, fixFn func(context.Context, []string) []string, remoteInputs map[path.Path]path.Path) (merkletree.TreeEntry, error) { //nolint:unparam
	if b.reapiclient == nil {
		return merkletree.TreeEntry{}, errors.New("reapi is not configured")
	}
	m := b.graph.InputDeps(ctx)
	if !filepath.IsLocal(dir) {
		// only allowed for dockerChrootPath=. in platform container image
		absdir := filepath.ToSlash(filepath.Join(b.path.WorkspaceRoot, dir))
		if slog.Default().Enabled(ctx, slog.LevelDebug) {
			slog.LogAttrs(ctx, slog.LevelDebug, "tree dir",
				slog.String("workspace_root", b.path.WorkspaceRoot),
				slog.String("dir", dir),
				slog.String("abs_dir", absdir))
		}
		dir = absdir
	}
	dir, files, err := b.resolveSymlinkForInputDeps(ctx, dir, labelSuffix, m)
	if err != nil {
		return merkletree.TreeEntry{}, err
	}
	remote := remoteInputsUnder(path.Path(dir), remoteInputs)
	key := subtreeKey(dir, remote)
	v, loaded := b.trees.Load(key)
	if !loaded {
		st := &subtree{readyToUse: make(chan struct{})}
		v, loaded = b.trees.LoadOrStore(key, st)
	}
	st := v.(*subtree)
	if !loaded {
		b.subtreeUploader.run(ctx, b, key, st, dir, files, fixFn, remote)
	}
	select {
	case <-ctx.Done():
		return merkletree.TreeEntry{}, context.Cause(ctx)
	case <-st.readyToUse:
		err = st.err
	}
	if err != nil {
		slog.WarnContext(ctx, "broken tree", "dir", dir, "digest", st.d, "err", err)
		return merkletree.TreeEntry{}, err
	}
	return merkletree.TreeEntry{
		Name:   path.Path(dir),
		Digest: st.d,
	}, nil
}

type subtreeUploader struct {
	// mu guards ctx, cancel, stopped, and serializes wg.Go against stop's wg.Wait.
	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	stopped bool
	wg      sync.WaitGroup
}

func (s *subtreeUploader) start(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
	s.ctx, s.cancel = context.WithCancel(ctx)
	s.stopped = false
}

func (s *subtreeUploader) run(callerCtx context.Context, b *Builder, key string, st *subtree, dir string, files []string, fixFn func(context.Context, []string) []string, remote map[path.Path]path.Path) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || s.ctx == nil {
		var err error
		if s.ctx != nil {
			err = context.Cause(s.ctx)
		}
		if err == nil {
			err = context.Canceled
		}
		st.err = err
		b.trees.CompareAndDelete(key, st)
		close(st.readyToUse)
		return
	}
	ctx := reapi.PropagateMetadata(s.ctx, callerCtx)
	s.wg.Go(func() {
		st.init(ctx, b, key, dir, files, fixFn, remote)
	})
}

func (s *subtreeUploader) stop() {
	s.mu.Lock()
	s.stopped = true
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
}

// remoteInputsUnder returns the remote inputs under dir, keyed by their
// names relative to dir.
func remoteInputsUnder(dir path.Path, remoteInputs map[path.Path]path.Path) map[path.Path]path.Path {
	var m map[path.Path]path.Path
	for r, l := range remoteInputs {
		if r == dir || !r.HasPrefix(dir) {
			continue
		}
		if m == nil {
			m = make(map[path.Path]path.Path)
		}
		m[r.TrimPrefix(dir)] = l
	}
	return m
}

// subtreeKey returns the key of dir's subtree in Builder.trees, which
// differs for each set of remote inputs under dir.
func subtreeKey(dir string, remote map[path.Path]path.Path) string {
	if len(remote) == 0 {
		return dir
	}
	var sb strings.Builder
	sb.WriteString(dir)
	for _, name := range slices.Sorted(maps.Keys(remote)) {
		fmt.Fprintf(&sb, "\x00%s=%s", name, remote[name])
	}
	return sb.String()
}

type subtree struct {
	readyToUse chan struct{}
	d          digest.Digest

	// err is set before readyToUse.
	err error
}

func (st *subtree) init(ctx context.Context, b *Builder, key string, dir string, files []string, fixFn func(context.Context, []string) []string, remote map[path.Path]path.Path) {
	ready := sync.OnceFunc(func() { close(st.readyToUse) })
	defer ready()
	var evict bool
	defer func() {
		if ctx.Err() != nil || evict {
			// Evict st so subsequent callers get a fresh *subtree.
			// Non-canceled pre-upload errors (config/tree errors) and
			// permanent foreground upload errors remain cached in b.trees.
			if b.trees.CompareAndDelete(key, st) {
				slog.WarnContext(ctx, "evict subtree", "key", key, "dir", dir)
			}
		}
	}()
	if ctx.Err() != nil {
		st.err = context.Cause(ctx)
		return
	}

	files = b.expandInputs(ctx, files)
	if fixFn != nil {
		files = fixFn(ctx, files)
	}
	dirPath := path.Path(dir)
	var inputs []string
	for _, f := range files {
		fp := path.Path(f)
		if !fp.HasPrefix(dirPath) {
			continue
		}
		inputs = append(inputs, string(fp.TrimPrefix(dirPath)))
	}
	sort.Strings(inputs)
	rootDir := dir
	if !filepath.IsAbs(rootDir) {
		rootDir = filepath.Join(b.path.WorkspaceRoot, dir)
	}
	slog.InfoContext(ctx, "tree init root dir", "root_dir", rootDir, "workspace_root", b.path.WorkspaceRoot, "dir", dir)
	ents, err := b.hashFS.Entries(ctx, rootDir, path.Paths(inputs))
	if err == nil && len(remote) > 0 {
		err = execute.SubstituteRemoteInputs(ctx, b.hashFS, b.path.WorkspaceRoot, dirPath, ents, remote)
	}
	if err != nil {
		slog.WarnContext(ctx, "failed to get subtree entries", "dir", dir, "err", err)
		st.err = err
		return
	}
	if ctx.Err() != nil {
		st.err = context.Cause(ctx)
		return
	}
	// keep digest in tree in st.ds
	ds := blob.NewStore()
	mt := merkletree.NewPooled(b.hashFS.DigestFunction(), ds)
	mtRelease := sync.OnceFunc(mt.Release)
	defer mtRelease()
	for _, ent := range ents {
		err := mt.Set(ent)
		if err != nil {
			slog.WarnContext(ctx, "failed to set tree entry", "entry", ent, "err", err)
			st.err = err
			return
		}
	}
	st.d, err = mt.Build(ctx)
	if err != nil {
		slog.WarnContext(ctx, "failed to build subtree", "dir", dir, "err", err)
		st.err = err
		return
	}
	mtRelease()
	// now subtree's digest is ready to use, but
	// file's digests in subtree may not exist in CAS,
	// check subtree's root digest exist in CAS first.
	// If so, we can assume subtree data exist in CAS.
	// Otherwise, we need to upload subtree data to CAS.
	rootDS := blob.NewStore()
	data, ok := ds.Get(st.d)
	if !ok {
		slog.WarnContext(ctx, "no tree root digest in store", "digest", st.d)
		st.err = fmt.Errorf("no tree root digest in store")
		return
	}
	rootDS.Set(data)
	ds.Delete(st.d)
	missings, err := b.reapiclient.Missing(ctx, []digest.Digest{st.d})
	if err != nil {
		if ctx.Err() != nil {
			err = context.Cause(ctx)
			slog.WarnContext(ctx, "subtree check is canceled", "dir", dir, "digest", st.d, "err", err)
		} else {
			slog.WarnContext(ctx, "failed to check subtree data", "dir", dir, "err", err)
		}
		st.err = err
		if !isPermanentUploadError(err) {
			evict = true
		}
		return
	}
	// UploadAll already retries transient RPC errors, so only retry
	// DeadlineExceeded (e.g. timeout in service config) while ctx is alive.
	fullUpload := func(ctx context.Context) error {
		backoff := retry.ExponentialBackoff{
			MaxRetries: 3,
			RetriableError: func(err error) bool {
				if ctx.Err() != nil {
					return false
				}
				return status.Code(err) == codes.DeadlineExceeded || errors.Is(err, context.DeadlineExceeded)
			},
		}
		err := backoff.Do(ctx, func() error {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			started := time.Now()
			// upload non-root digest first
			n, err := b.reapiclient.UploadAll(ctx, ds)
			if err != nil {
				return fmt.Errorf("upload subtree data %s: %w", dir, err)
			}

			// upload root digest last.
			m, err := b.reapiclient.UploadAll(ctx, rootDS)
			if err != nil {
				return fmt.Errorf("upload subtree root %s: %w", dir, err)
			}
			slog.InfoContext(ctx, "upload subtree data", "dir", dir, "non_root", n, "root", m, "elapsed", time.Since(started))
			return nil
		})
		if err != nil && ctx.Err() != nil {
			return context.Cause(ctx)
		}
		return err
	}
	if len(missings) == 0 {
		slog.InfoContext(ctx, "subtree data is ready", "dir", dir, "digest", st.d)
		ready()
		// make sure all data are uploaded in background.
		if err := fullUpload(ctx); err != nil {
			if ctx.Err() != nil {
				slog.WarnContext(ctx, "subtree is canceled", "dir", dir, "digest", st.d, "err", err)
				evict = true
				return
			}
			slog.WarnContext(ctx, "subtree is broken", "dir", dir, "digest", st.d, "err", err)
			// On permanent upload errors, keep st cached (st.err == nil)
			// rather than evicting (which would rebuild and fail repeatedly)
			// or failing st (since the root digest is already in CAS, so the
			// subtree may still be usable).
			if !isPermanentUploadError(err) {
				evict = true
			}
			return
		}
		slog.InfoContext(ctx, "subtree data confirmed", "dir", dir, "digest", st.d)
		return
	}
	slog.InfoContext(ctx, "need to upload subtree data", "dir", dir)
	if err := fullUpload(ctx); err != nil {
		if ctx.Err() != nil {
			slog.WarnContext(ctx, "subtree upload is canceled", "dir", dir, "digest", st.d, "err", err)
		} else {
			slog.WarnContext(ctx, "failed to upload subtree", "dir", dir, "digest", st.d, "err", err)
		}
		st.err = err
		if !isPermanentUploadError(err) {
			evict = true
		}
	}
}

func isPermanentUploadError(err error) bool {
	s, ok := status.FromError(err)
	if !ok {
		return false
	}
	switch s.Code() {
	case codes.InvalidArgument,
		codes.NotFound,
		codes.AlreadyExists,
		codes.PermissionDenied,
		codes.FailedPrecondition,
		codes.OutOfRange,
		codes.Unimplemented,
		codes.Unauthenticated:
		return true
	}
	return false
}
