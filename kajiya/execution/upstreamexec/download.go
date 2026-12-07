// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package upstreamexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"uuid"

	bspb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
)

// digestMemo maps the digest of a blob under the function that the upstream
// executed the action under to its digest under every configured function. If
// the local CAS has several digest functions, downloadOutputs fills it while
// it stores blobs downloaded in batches, so that translating the result
// doesn't read and hash those blobs again. It needs no locking. With one
// function, downloadOutputs records nothing, because AllDigests returns the
// known digest without reading the blob.
type digestMemo map[digest.Digest]map[digest.Function]digest.Digest

// downloadOutputs walks the ActionResult and pulls every referenced blob
// into the local CAS. It also normalizes inline stdout/stderr into digest
// references and populates both output-directory digest forms (TreeDigest
// and RootDirectoryDigest) on each OutputDirectory, whichever the upstream
// sent.
//
// The digests in ar are under execFn, the function that the upstream
// executed the action under. downloadOutputs then translates them to
// clientFn, the function of the client's action (see finalizeOutputs).
//
// On return, every digest referenced by ar can be served by the local CAS.
func (e *Executor) downloadOutputs(ctx context.Context, execFn, clientFn digest.Function, ar *repb.ActionResult) error {
	// Collect the digests of the downloaded blobs for finalizeOutputs.
	memo := make(digestMemo)

	// Normalize inline stdout/stderr into digest references so the downstream
	// code only has to consider digest fields.
	if len(ar.StdoutRaw) > 0 {
		d, digests, err := e.cas.PutAll(execFn, ar.StdoutRaw)
		if err != nil {
			return fmt.Errorf("put inline stdout: %w", err)
		}
		if digests != nil {
			memo[d] = digests
		}
		ar.StdoutDigest = d.Proto()
		ar.StdoutRaw = nil
	}
	if len(ar.StderrRaw) > 0 {
		d, digests, err := e.cas.PutAll(execFn, ar.StderrRaw)
		if err != nil {
			return fmt.Errorf("put inline stderr: %w", err)
		}
		if digests != nil {
			memo[d] = digests
		}
		ar.StderrDigest = d.Proto()
		ar.StderrRaw = nil
	}

	// Collect the blobs to fetch from upstream: output files, stdout, and
	// stderr.
	toFetch := make([]digest.Digest, 0, len(ar.OutputFiles)+2)
	addDigest := func(pd *repb.Digest) error {
		if pd == nil {
			return nil
		}
		d, err := execFn.FromProto(pd)
		if err != nil {
			return err
		}
		if d == execFn.Empty() {
			return nil
		}
		if e.cas.Has(execFn, d) {
			return nil
		}
		toFetch = append(toFetch, d)
		return nil
	}
	for _, f := range ar.OutputFiles {
		if err := addDigest(f.Digest); err != nil {
			return fmt.Errorf("output file %q: %w", f.Path, err)
		}
	}
	if err := addDigest(ar.StdoutDigest); err != nil {
		return fmt.Errorf("stdout digest: %w", err)
	}
	if err := addDigest(ar.StderrDigest); err != nil {
		return fmt.Errorf("stderr digest: %w", err)
	}

	// Queue the Tree blob of each output directory that has a TreeDigest for
	// the same batch download. A directory with only a RootDirectoryDigest
	// needs recursive handling and is processed below.
	for _, od := range ar.OutputDirectories {
		if od.TreeDigest == nil {
			continue
		}
		td, err := execFn.FromProto(od.TreeDigest)
		if err != nil {
			return fmt.Errorf("output dir %q tree digest: %w", od.Path, err)
		}
		if !e.cas.Has(execFn, td) {
			toFetch = append(toFetch, td)
		}
	}
	if err := e.downloadBlobs(ctx, execFn, toFetch, memo); err != nil {
		return err
	}

	// Fill in both forms of each output directory, TreeDigest and
	// RootDirectoryDigest, whichever the upstream sent, so that a client can
	// read either. Action cache validation accepts either form. Store every
	// blob that either form references in the local CAS.
	for _, od := range ar.OutputDirectories {
		switch {
		case od.TreeDigest != nil:
			td, err := execFn.FromProto(od.TreeDigest)
			if err != nil {
				return fmt.Errorf("output dir %q tree digest: %w", od.Path, err)
			}
			rootDigest, fileDigests, err := e.storeDirsFromTree(execFn, td)
			if err != nil {
				return fmt.Errorf("output dir %q: %w", od.Path, err)
			}
			od.RootDirectoryDigest = rootDigest.Proto()
			if err := e.fetchMissingFiles(ctx, execFn, fileDigests, memo); err != nil {
				return fmt.Errorf("output dir %q: download files: %w", od.Path, err)
			}
		case od.RootDirectoryDigest != nil:
			// Fetch the root and every nested Directory recursively, then
			// download every referenced file. Rebuild a Tree blob and populate
			// TreeDigest so REAPI clients (e.g. Bazel) reading the cached
			// result can still walk it the standard way.
			rootDigest, err := execFn.FromProto(od.RootDirectoryDigest)
			if err != nil {
				return fmt.Errorf("output dir %q root digest: %w", od.Path, err)
			}
			dirs, fileDigests, err := e.fetchDirectoryRecursive(ctx, execFn, rootDigest, memo)
			if err != nil {
				return fmt.Errorf("output dir %q: %w", od.Path, err)
			}
			treeDigest, err := e.storeTreeFromDirs(execFn, dirs)
			if err != nil {
				return fmt.Errorf("output dir %q: build Tree blob: %w", od.Path, err)
			}
			od.TreeDigest = treeDigest.Proto()
			if err := e.fetchMissingFiles(ctx, execFn, fileDigests, memo); err != nil {
				return fmt.Errorf("output dir %q: download files: %w", od.Path, err)
			}
		default:
			return fmt.Errorf("output dir %q has neither TreeDigest nor RootDirectoryDigest", od.Path)
		}
	}

	// Translate the result to the client's function.
	if err := e.finalizeOutputs(execFn, clientFn, ar, memo); err != nil {
		return fmt.Errorf("finalize outputs: %w", err)
	}
	return nil
}

// treeBuilder collects the rewritten directories of one output directory
// while finalizeOutputDirectory walks it.
type treeBuilder struct {
	// fromFn is the function of the digests in the tree that the upstream
	// returned, and toFn the function of the rewritten tree.
	fromFn, toFn digest.Function

	// memo has the digests of blobs that downloadOutputs stored, and
	// collects those that rewriteDirectory computes. Its keys are under
	// fromFn.
	memo digestMemo

	// rewritten maps the digest of each directory rewritten so far to the
	// digest of its rewritten version, so that a directory that occurs
	// several times in the tree is rewritten once.
	rewritten map[digest.Digest]digest.Digest

	// visiting tracks directories on the active recursion stack to reject cycles.
	visiting map[digest.Digest]bool

	// order lists the digests of the distinct rewritten directories, each
	// after the directories below it, and byDigest maps them to the
	// directories.
	order    []digest.Digest
	byDigest map[digest.Digest]*repb.Directory
}

// allDigestsMemoized returns the digest under every configured function of
// the blob whose digest under fn is d. It takes them from memo if it has
// them, and otherwise hashes the blob in the local CAS and adds the result to
// memo.
func (e *Executor) allDigestsMemoized(fn digest.Function, memo digestMemo, d digest.Digest) (map[digest.Function]digest.Digest, error) {
	if m, ok := memo[d]; ok {
		return m, nil
	}
	m, err := e.cas.AllDigests(fn, d)
	if err != nil {
		return nil, err
	}
	memo[d] = m
	return m, nil
}

// finalizeOutputs translates every digest in ar from execFn to clientFn and
// stores any rewritten output-directory blobs in the local CAS. It is a
// no-op when execFn == clientFn.
func (e *Executor) finalizeOutputs(execFn, clientFn digest.Function, ar *repb.ActionResult, memo digestMemo) error {
	// Leave the result as the upstream sent it if it needs no change.
	if execFn == clientFn {
		return nil
	}

	// Rewrite the top-level output files.
	for _, f := range ar.OutputFiles {
		d, err := execFn.FromProto(f.Digest)
		if err != nil {
			return fmt.Errorf("output file %q: %w", f.Path, err)
		}
		m, err := e.allDigestsMemoized(execFn, memo, d)
		if err != nil {
			return fmt.Errorf("output file %q: %w", f.Path, err)
		}
		td, ok := m[clientFn]
		if !ok {
			return fmt.Errorf("output file %q: no %s digest for blob %s", f.Path, clientFn, d)
		}
		f.Digest = td.Proto()
	}

	// Translate the digests of stdout and stderr.
	if err := e.translateResultDigest(execFn, clientFn, memo, &ar.StdoutDigest); err != nil {
		return fmt.Errorf("stdout digest: %w", err)
	}
	if err := e.translateResultDigest(execFn, clientFn, memo, &ar.StderrDigest); err != nil {
		return fmt.Errorf("stderr digest: %w", err)
	}

	// Rewrite the output directories.
	for _, od := range ar.OutputDirectories {
		if err := e.finalizeOutputDirectory(execFn, clientFn, od, memo); err != nil {
			return fmt.Errorf("output dir %q: %w", od.Path, err)
		}
	}
	return nil
}

// translateResultDigest replaces *pd, a digest under execFn, with the digest
// of the same blob under clientFn. It leaves a nil *pd alone.
func (e *Executor) translateResultDigest(execFn, clientFn digest.Function, memo digestMemo, pd **repb.Digest) error {
	if *pd == nil {
		return nil
	}
	d, err := execFn.FromProto(*pd)
	if err != nil {
		return err
	}
	m, err := e.allDigestsMemoized(execFn, memo, d)
	if err != nil {
		return err
	}
	td, ok := m[clientFn]
	if !ok {
		return fmt.Errorf("no %s digest for blob %s", clientFn, d)
	}
	*pd = td.Proto()
	return nil
}

// finalizeOutputDirectory rewrites od's Directory tree from execFn to
// clientFn, stores the rewritten Directory and Tree blobs in the local CAS,
// and updates od's RootDirectoryDigest and TreeDigest.
func (e *Executor) finalizeOutputDirectory(execFn, clientFn digest.Function, od *repb.OutputDirectory, memo digestMemo) error {
	// Rewrite the directories, starting at the root.
	rootDigest, err := execFn.FromProto(od.RootDirectoryDigest)
	if err != nil {
		return fmt.Errorf("root digest: %w", err)
	}
	tb := &treeBuilder{
		fromFn:    execFn,
		toFn:      clientFn,
		memo:      memo,
		rewritten: make(map[digest.Digest]digest.Digest),
		visiting:  make(map[digest.Digest]bool),
		byDigest:  make(map[digest.Digest]*repb.Directory),
	}
	newRoot, err := e.rewriteDirectory(rootDigest, tb)
	if err != nil {
		return err
	}
	od.RootDirectoryDigest = newRoot.Proto()

	// Store a Tree of the rewritten directories in topological order: each
	// distinct directory once, the root first, and every directory before
	// the directories below it. tb.order has the reverse of that order.
	dirs := make([]*repb.Directory, 0, len(tb.order))
	for _, nd := range slices.Backward(tb.order) {
		dirs = append(dirs, tb.byDigest[nd])
	}
	td, err := e.storeTreeFromDirs(clientFn, dirs)
	if err != nil {
		return fmt.Errorf("put Tree blob: %w", err)
	}
	od.TreeDigest = td.Proto()
	od.IsTopologicallySorted = true
	return nil
}

// rewriteDirectory rewrites the Directory with digest d under tb.fromFn, which
// must be in the local CAS, and the directories below it, so that every
// digest in them is under tb.toFn. It stores the rewritten Directory blob
// under tb.toFn and returns its digest. It appends each distinct rewritten
// directory to tb.order after the directories below it.
func (e *Executor) rewriteDirectory(d digest.Digest, tb *treeBuilder) (digest.Digest, error) {
	// Reuse the result for a directory that occurs more than once.
	if nd, ok := tb.rewritten[d]; ok {
		return nd, nil
	}

	// Reject cyclic directory graphs before recursing on children.
	if tb.visiting[d] {
		return digest.Digest{}, fmt.Errorf("directory cycle at %s", d)
	}
	if tb.visiting == nil {
		tb.visiting = make(map[digest.Digest]bool)
	}
	tb.visiting[d] = true
	defer delete(tb.visiting, d)

	// Rewrite the directory's files.
	dir, err := e.cas.Directory(tb.fromFn, d)
	if err != nil {
		return digest.Digest{}, fmt.Errorf("read directory %s: %w", d, err)
	}
	for _, f := range dir.Files {
		fd, err := tb.fromFn.FromProto(f.Digest)
		if err != nil {
			return digest.Digest{}, fmt.Errorf("file %q: %w", f.Name, err)
		}
		m, err := e.allDigestsMemoized(tb.fromFn, tb.memo, fd)
		if err != nil {
			return digest.Digest{}, fmt.Errorf("file %q: %w", f.Name, err)
		}
		td, ok := m[tb.toFn]
		if !ok {
			return digest.Digest{}, fmt.Errorf("file %q: no %s digest for blob %s", f.Name, tb.toFn, fd)
		}
		f.Digest = td.Proto()
	}

	// Rewrite the subdirectories, which appends them to tb.order before
	// this directory.
	for _, sub := range dir.Directories {
		sd, err := tb.fromFn.FromProto(sub.Digest)
		if err != nil {
			return digest.Digest{}, fmt.Errorf("subdir %q: %w", sub.Name, err)
		}
		nsd, err := e.rewriteDirectory(sd, tb)
		if err != nil {
			return digest.Digest{}, err
		}
		sub.Digest = nsd.Proto()
	}

	// Store the rewritten directory.
	b, err := proto.Marshal(dir)
	if err != nil {
		return digest.Digest{}, fmt.Errorf("marshal directory: %w", err)
	}
	nd, err := e.cas.Put(tb.toFn, b)
	if err != nil {
		return digest.Digest{}, fmt.Errorf("put directory: %w", err)
	}

	// Record it. Directories that differ can be identical once rewritten,
	// and the Tree lists each distinct directory once.
	tb.rewritten[d] = nd
	if _, dup := tb.byDigest[nd]; !dup {
		tb.byDigest[nd] = dir
		tb.order = append(tb.order, nd)
	}
	return nd, nil
}

// fetchMissingFiles downloads any digests not already present in the local CAS,
// recording the downloaded blobs' digests in memo. digests is allowed to
// contain duplicates and fn.Empty() entries.
func (e *Executor) fetchMissingFiles(ctx context.Context, fn digest.Function, digests []digest.Digest, memo digestMemo) error {
	var missing []digest.Digest
	seen := make(map[digest.Digest]struct{}, len(digests))
	for _, d := range digests {
		if d == fn.Empty() {
			continue
		}
		if _, dup := seen[d]; dup {
			continue
		}
		seen[d] = struct{}{}
		if !e.cas.Has(fn, d) {
			missing = append(missing, d)
		}
	}
	return e.downloadBlobs(ctx, fn, missing, memo)
}

// fetchDirectoryRecursive downloads the Directory blob at root and every
// Directory transitively reachable from it, then returns:
//   - dirs: a flat slice of every Directory proto, with dirs[0] being the
//     root. Each is also stored individually in the local CAS.
//   - files: every file digest referenced anywhere in the subtree.
func (e *Executor) fetchDirectoryRecursive(ctx context.Context, fn digest.Function, root digest.Digest, memo digestMemo) (dirs []*repb.Directory, files []digest.Digest, err error) {
	// Walk the tree breadth-first so missing directories at the same depth
	// can share download requests.
	queue := []digest.Digest{root}
	seen := map[digest.Digest]struct{}{root: {}}

	for len(queue) > 0 {
		// Fetch any directory blobs at this level that aren't local yet.
		var toFetch []digest.Digest
		for _, d := range queue {
			if !e.cas.Has(fn, d) {
				toFetch = append(toFetch, d)
			}
		}
		if err := e.downloadBlobs(ctx, fn, toFetch, memo); err != nil {
			return nil, nil, fmt.Errorf("fetch directory blobs: %w", err)
		}

		// Parse each directory at this level and queue its subdirectories for
		// the next level.
		var nextQueue []digest.Digest
		for _, d := range queue {
			data, err := e.cas.Get(fn, d)
			if err != nil {
				return nil, nil, fmt.Errorf("read directory blob %s: %w", d, err)
			}
			var dir repb.Directory
			if err := proto.Unmarshal(data, &dir); err != nil {
				return nil, nil, fmt.Errorf("unmarshal directory blob %s: %w", d, err)
			}
			dirs = append(dirs, &dir)
			for _, f := range dir.Files {
				fd, err := fn.FromProto(f.Digest)
				if err != nil {
					return nil, nil, fmt.Errorf("file %q in dir %s: %w", f.Name, d, err)
				}
				files = append(files, fd)
			}
			for _, sub := range dir.Directories {
				sd, err := fn.FromProto(sub.Digest)
				if err != nil {
					return nil, nil, fmt.Errorf("subdir %q in dir %s: %w", sub.Name, d, err)
				}
				if _, ok := seen[sd]; ok {
					continue
				}
				seen[sd] = struct{}{}
				nextQueue = append(nextQueue, sd)
			}
		}
		queue = nextQueue
	}
	return dirs, files, nil
}

// storeTreeFromDirs builds a repb.Tree from dirs (with dirs[0] as the root)
// and stores it in the local CAS. It returns the resulting Tree blob digest so
// callers can populate OutputDirectory.TreeDigest.
func (e *Executor) storeTreeFromDirs(fn digest.Function, dirs []*repb.Directory) (digest.Digest, error) {
	if len(dirs) == 0 {
		return fn.Empty(), errors.New("storeTreeFromDirs: no directories")
	}
	tree := &repb.Tree{
		Root:     dirs[0],
		Children: dirs[1:],
	}
	b, err := proto.Marshal(tree)
	if err != nil {
		return fn.Empty(), err
	}
	return e.cas.Put(fn, b)
}

// storeDirsFromTree reads the Tree blob at treeDigest from the local CAS,
// stores Tree.Root and each Tree.Children entry as individual Directory
// blobs in the local CAS, and returns the digest of the root directory plus
// every file digest referenced anywhere in the tree.
//
// The per-Directory blobs back the RootDirectoryDigest form that
// downloadOutputs populates: action cache validation and clients resolve
// that form by fetching each Directory individually.
func (e *Executor) storeDirsFromTree(fn digest.Function, treeDigest digest.Digest) (rootDigest digest.Digest, fileDigests []digest.Digest, err error) {
	// Read and decode the Tree blob, which must have a root.
	treeBytes, err := e.cas.Get(fn, treeDigest)
	if err != nil {
		return fn.Empty(), nil, fmt.Errorf("get tree blob %s: %w", treeDigest, err)
	}
	var tree repb.Tree
	if err := proto.Unmarshal(treeBytes, &tree); err != nil {
		return fn.Empty(), nil, fmt.Errorf("unmarshal tree blob %s: %w", treeDigest, err)
	}
	if tree.Root == nil {
		return fn.Empty(), nil, fmt.Errorf("tree blob %s has no root", treeDigest)
	}

	// collectFiles appends the file digests of a single Directory to
	// fileDigests.
	collectFiles := func(d *repb.Directory) error {
		for _, f := range d.Files {
			fd, err := fn.FromProto(f.Digest)
			if err != nil {
				return fmt.Errorf("file %q: %w", f.Name, err)
			}
			fileDigests = append(fileDigests, fd)
		}
		return nil
	}

	// storeDir marshals a Directory, stores it in the local CAS, and returns
	// its digest. cas.Put computes the digest from the marshaled bytes. This
	// assumes that they match the digests referenced by the parent
	// directories.
	storeDir := func(d *repb.Directory) (digest.Digest, error) {
		b, err := proto.Marshal(d)
		if err != nil {
			return fn.Empty(), fmt.Errorf("marshal directory: %w", err)
		}
		dd, err := e.cas.Put(fn, b)
		if err != nil {
			return fn.Empty(), fmt.Errorf("put directory blob: %w", err)
		}
		return dd, nil
	}

	// Store the root and every child Directory, collecting their file
	// digests.
	rootDigest, err = storeDir(tree.Root)
	if err != nil {
		return fn.Empty(), nil, err
	}
	if err := collectFiles(tree.Root); err != nil {
		return fn.Empty(), nil, err
	}
	for _, child := range tree.Children {
		if _, err := storeDir(child); err != nil {
			return fn.Empty(), nil, err
		}
		if err := collectFiles(child); err != nil {
			return fn.Empty(), nil, err
		}
	}
	return rootDigest, fileDigests, nil
}

// downloadBlobs fetches every blob in digests from upstream into the local
// CAS, in the requests that forEachBatch picks, and records the digests of
// those it fetches in batches under every configured function in memo.
// Already-present blobs in digests are still fetched (the caller is
// expected to have filtered via cas.Has).
//
// shortcut: a blob fetched through ByteStream gets no memo entry, so
// translating the result reads and hashes it again; record its digests
// while it streams if large outputs make that show up in profiles.
func (e *Executor) downloadBlobs(ctx context.Context, fn digest.Function, digests []digest.Digest, memo digestMemo) error {
	return e.forEachBatch(digests,
		func(batch []digest.Digest) error { return e.downloadBatch(ctx, fn, batch, memo) },
		func(d digest.Digest) error { return e.downloadByteStream(ctx, fn, d) })
}

// downloadBatch fetches batch via a single BatchReadBlobs request, stores
// the returned bytes in the local CAS, and records their digests under every
// configured function in memo. It fails if a blob is missing from the
// response, reported as failed, or doesn't match its digest.
func (e *Executor) downloadBatch(ctx context.Context, fn digest.Function, batch []digest.Digest, memo digestMemo) error {
	// Request the blobs.
	resp, err := e.casClient.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{
		InstanceName:   e.instanceName,
		Digests:        toProtoDigests(batch),
		DigestFunction: fn.Value(),
	})
	if err != nil {
		return fmt.Errorf("BatchReadBlobs: %w", err)
	}

	// Store each returned blob. cas.PutAll hashes the bytes it stores, so
	// comparing its digest with the requested one catches corrupted data.
	got := make(map[digest.Digest]bool, len(batch))
	for _, r := range resp.Responses {
		if r.Status != nil && codes.Code(r.Status.Code) != codes.OK {
			return fmt.Errorf("BatchReadBlobs blob %s/%d: %s",
				r.Digest.GetHash(), r.Digest.GetSizeBytes(), r.Status.Message)
		}
		want, err := fn.FromProto(r.Digest)
		if err != nil {
			return fmt.Errorf("BatchReadBlobs returned invalid digest: %w", err)
		}
		actual, digests, err := e.cas.PutAll(fn, r.Data)
		if err != nil {
			return fmt.Errorf("put blob %s into local CAS: %w", want, err)
		}
		if actual != want {
			return fmt.Errorf("BatchReadBlobs returned wrong bytes for %s: got digest %s", want, actual)
		}
		if digests != nil {
			memo[want] = digests
		}
		got[want] = true
	}

	// Check that the response covered the whole batch.
	for _, d := range batch {
		if !got[d] {
			return fmt.Errorf("BatchReadBlobs did not return blob %s", d)
		}
	}
	return nil
}

// downloadByteStream fetches a single blob via ByteStream.Read and stores it
// in the local CAS. It fails if the upstream returns more or fewer bytes than
// the digest's size or bytes that don't match the digest, and then leaves
// nothing behind in the local CAS. A concurrent download of the same blob
// may store it first, which counts as success.
func (e *Executor) downloadByteStream(ctx context.Context, fn digest.Function, d digest.Digest) error {
	// Open the download stream. Its context is canceled on return, which
	// releases the stream if an error leaves it open. path.Join drops an
	// empty instance name and digest function segment.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	resourceName := path.Join(e.instanceName, "blobs", fn.ResourceNameSegment(), d.Hash, strconv.FormatInt(d.SizeBytes, 10))
	stream, err := e.bsClient.Read(ctx, &bspb.ReadRequest{ResourceName: resourceName})
	if err != nil {
		return fmt.Errorf("ByteStream.Read open %s: %w", d, err)
	}

	// Stage the blob in the local CAS, which checks its size and digest.
	// Discard removes the staging file unless Close moved it into the CAS.
	w, err := e.cas.NewUploadWriter(fn, d, uuid.New())
	if errors.Is(err, blobstore.ErrBlobExists) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stage blob %s: %w", d, err)
	}
	defer w.Discard()

	// Copy the stream into it.
	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("ByteStream.Read recv %s: %w", d, err)
		}
		if _, err := w.Write(resp.Data); errors.Is(err, blobstore.ErrBlobExists) {
			return nil
		} else if err != nil {
			return fmt.Errorf("ByteStream.Read %s: %w", d, err)
		}
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("ByteStream.Read %s: %w", d, err)
	}
	return nil
}
