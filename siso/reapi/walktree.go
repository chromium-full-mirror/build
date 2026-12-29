// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package reapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/o11y/trace"
	"go.chromium.org/build/siso/reapi/retry"
	"go.chromium.org/build/siso/sync/clockcache"
)

// WalkTree walks the directory tree rooted at d, visiting each parent
// directory before its children and passing parent-derived state of type S to
// each directory visit.
//
// visit is called once per occurrence of a directory in the tree with its
// state, digest dd, directory contents dir, and a zero-initialized slice
// childStates of length dir.NumDirectories() that visit may populate with the
// state for each child directory. If visit returns a non-nil error, WalkTree
// stops and returns that error.
//
// Cached subtrees are traversed directly via cached child links without
// allocating path strings, wait maps, or issuing CAS RPCs. When the
// root or any child directory is missing from walkdirCache, WalkTree fetches
// only the missing subtrees from CAS while resolving cached subtrees inline.
func WalkTree[S any](ctx context.Context, c *Client, d digest.Digest, rootState S, visit func(state S, dd digest.Digest, dir *Dir, childStates []S) error) error {
	return WalkTreeSkip(ctx, c, d, rootState, nil, visit)
}

// WalkTreeSkip is like WalkTree, except children whose state satisfies
// shouldSkip are not visited, looked up via child links, or queued for
// fetching. shouldSkip may be nil, is never called on rootState, and runs
// before the directory-loop check. In cached walks and with WalkDirStream
// false, skipped subtrees avoid walkdirCache lookup and CAS fetch. With
// WalkDirStream true, skipping narrows the GetTree root for a single missing
// child and stops the stream once non-skipped entries resolve, but GetTree
// still streams, hashes, and caches skipped subtrees delivered while other
// children are pending (re-marshaling them on a walkdirCache miss).
func WalkTreeSkip[S any](ctx context.Context, c *Client, d digest.Digest, rootState S, shouldSkip func(S) bool, visit func(state S, dd digest.Digest, dir *Dir, childStates []S) error) error {
	if c == nil {
		return fmt.Errorf("reapi is not configured")
	}
	ctx, span := trace.NewSpan(ctx, "reapi-walkdir")
	defer span.Close(nil)

	var stats walkDirStats
	var err error
	v1 := slog.Default().Enabled(ctx, slog.LevelDebug)
	if rootDir, ok := c.loadWalkdir(ctx, d); ok {
		if v1 {
			stats.nhit++
		}
		var ancBuf [64]digest.Digest
		var stackBuf [64]S
		stateStack := stackBuf[:0]
		var walkCached func(dd digest.Digest, dir *Dir, state S, anc []digest.Digest) error
		walkCached = func(dd digest.Digest, dir *Dir, state S, anc []digest.Digest) error {
			ndirs := dir.NumDirectories()
			base := len(stateStack)
			var childStates []S
			if ndirs > 0 {
				stateStack = slices.Grow(stateStack, ndirs)
				stateStack = stateStack[:base+ndirs]
				childStates = stateStack[base : base+ndirs : base+ndirs]
			}
			var started time.Time
			if v1 {
				started = time.Now()
			}
			err := visit(state, dd, dir, childStates)
			if v1 {
				stats.cbDur += time.Since(started)
				stats.ndirs++
			}
			if err != nil {
				clear(stateStack[base:])
				stateStack = stateStack[:base]
				return err
			}
			if ndirs == 0 {
				return nil
			}
			childAnc := append(anc, dd)
			var missing []walkSeed[S]
			for i := range ndirs {
				if shouldSkip != nil && shouldSkip(stateStack[base+i]) {
					continue
				}
				_, sd := dir.Directory(i)
				if slices.Contains(childAnc, sd) {
					clear(stateStack[base:])
					stateStack = stateStack[:base]
					return fmt.Errorf("directory loop %s", sd)
				}
				childDir := dir.loadChildDir(i)
				if childDir == nil {
					if cd, h, ok := c.loadWalkdirHandle(ctx, sd); ok {
						childDir = cd
						if v1 {
							stats.nhit++
						}
						dir.storeChildDir(i, h)
					}
				} else if v1 {
					stats.nhit++
				}
				if childDir != nil {
					if err := walkCached(sd, childDir, stateStack[base+i], childAnc); err != nil {
						clear(stateStack[base:])
						stateStack = stateStack[:base]
						return err
					}
					continue
				}
				missing = append(missing, walkSeed[S]{
					digest: sd,
					item: walkWaitItem[S]{
						state:    stateStack[base+i],
						anc:      slices.Clip(childAnc),
						parent:   dir,
						childIdx: i,
					},
				})
			}
			if len(missing) > 0 {
				if err := walkTreeStream(ctx, c, dd, missing, &stats, shouldSkip, visit); err != nil {
					clear(stateStack[base:])
					stateStack = stateStack[:base]
					return err
				}
			}
			clear(stateStack[base:])
			stateStack = stateStack[:base]
			return nil
		}
		err = walkCached(d, rootDir, rootState, ancBuf[:0])
	} else {
		seeds := []walkSeed[S]{{digest: d, item: walkWaitItem[S]{state: rootState}}}
		err = walkTreeStream(ctx, c, d, seeds, &stats, shouldSkip, visit)
	}
	if v1 {
		slog.LogAttrs(ctx, slog.LevelDebug, "walkdir",
			slog.Any("digest", d),
			slog.String("stats", stats.String()))
	}
	return err
}

type walkSeed[S any] struct {
	digest digest.Digest
	item   walkWaitItem[S]
}

type walkWaitItem[S any] struct {
	state    S
	anc      []digest.Digest
	parent   *Dir
	childIdx int
}

type cachedDir struct {
	dir    *Dir
	handle *clockcache.Handle[Dir]
}

// visitError shields an error returned by WalkTree's visit callback from
// retry.Do once waitingOne has already been drained. It omits Unwrap so
// status.FromError and status.FromContextError do not inspect err.
type visitError struct {
	err error
}

func (e visitError) Error() string { return e.err.Error() }

const maxPooledWalkKnown = 4096

var walkKnownPool = sync.Pool{
	New: func() any {
		return make(map[digest.Digest]cachedDir)
	},
}

// walkTreeStream fetches the uncached subtrees listed in seeds via GetTree
// rooted at streamRoot (narrowed to the sole digest when only one distinct
// digest is seeded) when WalkDirStream is set, or via BatchReadBlobs, visiting
// each parent before its children and traversing cached subtrees inline.
func walkTreeStream[S any](
	ctx context.Context,
	c *Client,
	streamRoot digest.Digest,
	seeds []walkSeed[S],
	stats *walkDirStats,
	shouldSkip func(S) bool,
	visit func(state S, dd digest.Digest, dir *Dir, childStates []S) error,
) error {
	waitingOne := make(map[digest.Digest]walkWaitItem[S], len(seeds))
	var waitingExtra map[digest.Digest][]walkWaitItem[S]
	addWaiting := func(sd digest.Digest, item walkWaitItem[S]) {
		if _, exists := waitingOne[sd]; !exists {
			waitingOne[sd] = item
			return
		}
		if waitingExtra == nil {
			waitingExtra = make(map[digest.Digest][]walkWaitItem[S])
		}
		waitingExtra[sd] = append(waitingExtra[sd], item)
	}
	for _, seed := range seeds {
		addWaiting(seed.digest, seed.item)
	}
	known := walkKnownPool.Get().(map[digest.Digest]cachedDir)
	defer func() {
		if len(known) <= maxPooledWalkKnown {
			clear(known)
			walkKnownPool.Put(known)
		}
	}()
	var stackBuf [64]S
	stateStack := stackBuf[:0]
	var ancBuf [64]digest.Digest
	ancStack := ancBuf[:0]
	v1 := slog.Default().Enabled(ctx, slog.LevelDebug)

	var handleOne func(dd digest.Digest, dir *Dir, state S) error
	handleOne = func(dd digest.Digest, dir *Dir, state S) error {
		ndirs := dir.NumDirectories()
		base := len(stateStack)
		var childStates []S
		if ndirs > 0 {
			stateStack = slices.Grow(stateStack, ndirs)
			stateStack = stateStack[:base+ndirs]
			childStates = stateStack[base : base+ndirs : base+ndirs]
		}
		var started time.Time
		if v1 {
			started = time.Now()
		}
		err := visit(state, dd, dir, childStates)
		if v1 {
			stats.cbDur += time.Since(started)
			stats.ndirs++
		}
		if err != nil {
			clear(stateStack[base:])
			stateStack = stateStack[:base]
			return visitError{err: err}
		}
		if ndirs == 0 {
			return nil
		}
		ancBase := len(ancStack)
		ancStack = append(ancStack, dd)
		for i := range ndirs {
			if shouldSkip != nil && shouldSkip(stateStack[base+i]) {
				continue
			}
			_, sd := dir.Directory(i)
			if slices.Contains(ancStack, sd) {
				clear(ancStack[ancBase:])
				ancStack = ancStack[:ancBase]
				clear(stateStack[base:])
				stateStack = stateStack[:base]
				return fmt.Errorf("directory loop %s", sd)
			}
			childDir := dir.loadChildDir(i)
			var childHandle *clockcache.Handle[Dir]
			if childDir == nil {
				if cd, ok := known[sd]; ok {
					childDir, childHandle = cd.dir, cd.handle
				}
			}
			if childDir == nil {
				if cd, h, ok := c.loadWalkdirHandle(ctx, sd); ok {
					childDir, childHandle = cd, h
					if v1 {
						stats.nhit++
					}
				}
			} else if v1 {
				stats.nhit++
			}
			if childDir != nil {
				dir.storeChildDir(i, childHandle)
				if err := handleOne(sd, childDir, stateStack[base+i]); err != nil {
					clear(ancStack[ancBase:])
					ancStack = ancStack[:ancBase]
					clear(stateStack[base:])
					stateStack = stateStack[:base]
					return err
				}
				continue
			}
			addWaiting(sd, walkWaitItem[S]{
				state:    stateStack[base+i],
				anc:      slices.Clone(ancStack),
				parent:   dir,
				childIdx: i,
			})
		}
		clear(ancStack[ancBase:])
		ancStack = ancStack[:ancBase]
		clear(stateStack[base:])
		stateStack = stateStack[:base]
		return nil
	}

	resolveWaiting := func(dd digest.Digest, cd cachedDir) error {
		first, ok := waitingOne[dd]
		if !ok {
			return nil
		}
		delete(waitingOne, dd)
		var extra []walkWaitItem[S]
		if waitingExtra != nil {
			extra = waitingExtra[dd]
			if len(extra) > 0 {
				delete(waitingExtra, dd)
			}
		}
		if first.parent != nil {
			first.parent.storeChildDir(first.childIdx, cd.handle)
		}
		clear(ancStack)
		ancStack = append(ancStack[:0], first.anc...)
		if err := handleOne(dd, cd.dir, first.state); err != nil {
			return err
		}
		for _, item := range extra {
			if item.parent != nil {
				item.parent.storeChildDir(item.childIdx, cd.handle)
			}
			clear(ancStack)
			ancStack = append(ancStack[:0], item.anc...)
			if err := handleOne(dd, cd.dir, item.state); err != nil {
				return err
			}
		}
		return nil
	}

	drainCached := func() error {
		for len(waitingOne) > 0 {
			var cachedHits []digest.Digest
			for sd := range waitingOne {
				if dir, h, ok := c.loadWalkdirHandle(ctx, sd); ok {
					if v1 {
						stats.nhit++
					}
					known[sd] = cachedDir{dir: dir, handle: h}
					cachedHits = append(cachedHits, sd)
				}
			}
			if len(cachedHits) == 0 {
				return nil
			}
			for _, sd := range cachedHits {
				if err := resolveWaiting(sd, known[sd]); err != nil {
					return err
				}
			}
		}
		return nil
	}

	if err := drainCached(); err != nil {
		if verr, ok := errors.AsType[visitError](err); ok {
			return verr.err
		}
		return err
	}
	if len(waitingOne) == 0 {
		return nil
	}
	if len(waitingOne) == 1 {
		for sd := range waitingOne {
			streamRoot = sd
		}
	}

	casClient := rpb.NewContentAddressableStorageClient(c.casConn)
	var pageToken string
	attempt := 0
	err := retry.Do(ctx, func() error {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		isRetry := attempt > 0
		attempt++
		if c.opt.WalkDirStream {
			if isRetry {
				if err := drainCached(); err != nil {
					return err
				}
				if len(waitingOne) == 0 {
					return nil
				}
			}
			return walkTreeGetTree(ctx, c, casClient, streamRoot, &pageToken, waitingOne, known, stats, resolveWaiting)
		}
		return walkTreeBatchRead(ctx, c, casClient, waitingOne, known, stats, resolveWaiting)
	})
	if verr, ok := errors.AsType[visitError](err); ok {
		return verr.err
	}
	return err
}

func walkTreeGetTree[S any](
	ctx context.Context,
	c *Client,
	casClient rpb.ContentAddressableStorageClient,
	rootDigest digest.Digest,
	pageToken *string,
	waitingOne map[digest.Digest]walkWaitItem[S],
	known map[digest.Digest]cachedDir,
	stats *walkDirStats,
	resolveWaiting func(dd digest.Digest, cd cachedDir) error,
) error {
	stream, err := casClient.GetTree(ctx, &rpb.GetTreeRequest{
		InstanceName:   c.opt.Instance,
		RootDigest:     rootDigest.Proto(),
		PageToken:      *pageToken,
		DigestFunction: c.digestFn.Value(),
	}, grpc.ForceCodecV2(rawTreeCodec{}))
	if err != nil {
		return err
	}
	resp := rawTreeRespPool.Get().(*rawTreeResponse)
	defer func() {
		resp.free()
		rawTreeRespPool.Put(resp)
	}()
	v1 := slog.Default().Enabled(ctx, slog.LevelDebug)
	for len(waitingOne) > 0 {
		var started time.Time
		if v1 {
			started = time.Now()
		}
		err = recvRawTree(stream, resp)
		if v1 {
			stats.apiDur += time.Since(started)
			stats.nrecvs++
			slog.LogAttrs(ctx, slog.LevelDebug, "getTree recv",
				slog.Int("dirs", len(resp.dirs)),
				slog.Any("err", err))
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		for _, raw := range resp.dirs {
			if len(waitingOne) == 0 {
				break
			}
			dd := c.digestFn.FromBytes(raw)
			if _, ok := known[dd]; ok {
				continue
			}
			_, listed := waitingOne[dd]
			var cd cachedDir
			if listed {
				if cached, h, ok := c.walkdirCache.LoadHandle(dd); ok {
					cd = cachedDir{dir: cached, handle: h}
				}
			} else if cached, h, ok := c.walkdirCache.LoadHandle(dd); ok {
				// Already cached (e.g. a shared subtree walked inline via
				// loadChildDir/loadWalkdir). Skip decoding its wire bytes.
				known[dd] = cachedDir{dir: cached, handle: h}
				continue
			}
			if cd.dir == nil {
				data := raw
				if !listed {
					pdir := &rpb.Directory{}
					if err := proto.Unmarshal(raw, pdir); err != nil {
						return status.Errorf(codes.Internal, "bad directory in GetTreeResponse: %v", err)
					}
					data, err = proto.Marshal(pdir)
					if err != nil {
						return err
					}
					dd = c.digestFn.FromBytes(data)
					if _, ok := known[dd]; ok {
						continue
					}
					if cached, h, ok := c.walkdirCache.LoadHandle(dd); ok {
						cd = cachedDir{dir: cached, handle: h}
					}
				}
				if cd.dir == nil {
					dir, err := ParseDir(data)
					if err != nil {
						return status.Errorf(codes.Internal, "bad directory in GetTreeResponse: %v", err)
					}
					dir, h := c.storeWalkdirHandle(ctx, dd, dir, data)
					cd = cachedDir{dir: dir, handle: h}
					stats.ncached++
				}
			}
			known[dd] = cd
			if err := resolveWaiting(dd, cd); err != nil {
				return err
			}
		}
		*pageToken = resp.nextPageToken
		resp.free()
	}
	for sd := range waitingOne {
		return fmt.Errorf("server did not return directory %s", sd)
	}
	return nil
}

func walkTreeBatchRead[S any](
	ctx context.Context,
	c *Client,
	casClient rpb.ContentAddressableStorageClient,
	waitingOne map[digest.Digest]walkWaitItem[S],
	known map[digest.Digest]cachedDir,
	stats *walkDirStats,
	resolveWaiting func(dd digest.Digest, cd cachedDir) error,
) error {
	v1 := slog.Default().Enabled(ctx, slog.LevelDebug)
	for len(waitingOne) > 0 {
		req := &rpb.BatchReadBlobsRequest{
			InstanceName:   c.opt.Instance,
			DigestFunction: c.digestFn.Value(),
		}
		var cachedHits []digest.Digest
		for sd := range waitingOne {
			if dir, h, ok := c.loadWalkdirHandle(ctx, sd); ok {
				if v1 {
					stats.nhit++
				}
				known[sd] = cachedDir{dir: dir, handle: h}
				cachedHits = append(cachedHits, sd)
				continue
			}
			req.Digests = append(req.Digests, sd.Proto())
		}
		for _, sd := range cachedHits {
			if err := resolveWaiting(sd, known[sd]); err != nil {
				return err
			}
		}
		if len(req.Digests) == 0 {
			continue
		}
		var started time.Time
		if v1 {
			started = time.Now()
		}
		resp, err := casClient.BatchReadBlobs(ctx, req)
		if v1 {
			stats.apiDur += time.Since(started)
			stats.nrecvs++
		}
		if err != nil {
			return err
		}
		for _, rd := range resp.GetResponses() {
			dd := digest.FromProto(rd.Digest)
			if rd.Status.GetCode() != 0 {
				return fmt.Errorf("blob %s resp: %w", dd, status.FromProto(rd.Status).Err())
			}
			data, err := c.decodeForBatchRead(ctx, dd, rd.Data, rd.Compressor)
			if err != nil {
				return fmt.Errorf("blob %s decode: %w", dd, err)
			}
			if got := c.digestFn.FromBytes(data); got != dd {
				return fmt.Errorf("blob %s digest mismatch: got %s", dd, got)
			}
			dir, err := ParseDir(data)
			if err != nil {
				return fmt.Errorf("blob %s unmarshal: %w", dd, err)
			}
			stats.ncached++
			dir, h := c.storeWalkdirHandle(ctx, dd, dir, data)
			cd := cachedDir{dir: dir, handle: h}
			known[dd] = cd
			if err := resolveWaiting(dd, cd); err != nil {
				return err
			}
		}
		for _, dpb := range req.Digests {
			sd := digest.FromProto(dpb)
			if _, stillWaiting := waitingOne[sd]; stillWaiting {
				return fmt.Errorf("server did not return directory %s", sd)
			}
		}
	}
	return nil
}
