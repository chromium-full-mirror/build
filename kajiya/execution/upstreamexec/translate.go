// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package upstreamexec

import (
	"fmt"
	"sync"

	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/kajiya/execution/model"
)

// dirTranslationLimit caps how many translated directories one generation of
// a dirTranslationMemo remembers. The two generations together hold up to
// about 128K directories, which take about 32 MiB.
const dirTranslationLimit = 64 * 1024

// dirTranslationKey identifies the translation of the Directory with digest d
// under from to the function to. The result depends only on the key, because
// the Directory's content does.
type dirTranslationKey struct {
	from, to digest.Function
	d        digest.Digest
}

// dirTranslationMemo is a concurrency-safe two-generation cache mapping a
// dirTranslationKey to its translated Directory digest, promoting prev hits
// back into cur to keep hot directories across rotations.
type dirTranslationMemo struct {
	mu        sync.Mutex
	cur, prev map[dirTranslationKey]digest.Digest
}

// load returns the translation that m remembers for k, if any.
func (m *dirTranslationMemo) load(k dirTranslationKey) (digest.Digest, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d, ok := m.cur[k]; ok {
		return d, true
	}
	d, ok := m.prev[k]
	if ok {
		m.storeLocked(k, d)
	}
	return d, ok
}

// store remembers that the translation for k has digest d.
func (m *dirTranslationMemo) store(k dirTranslationKey, d digest.Digest) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.storeLocked(k, d)
}

// storeLocked is store for a caller that holds m.mu.
func (m *dirTranslationMemo) storeLocked(k dirTranslationKey, d digest.Digest) {
	if m.cur == nil {
		m.cur = make(map[dirTranslationKey]digest.Digest)
	}
	m.cur[k] = d
	if len(m.cur) >= dirTranslationLimit {
		m.prev, m.cur = m.cur, nil
	}
}

// translateDirectory translates the Directory tree rooted at (fromFn, d) to
// toFn, storing rewritten Directory blobs in the local CAS and memoizing
// results in e.dirTranslations.
func (e *Executor) translateDirectory(fromFn digest.Function, d digest.Digest, toFn digest.Function) (digest.Digest, error) {
	return e.translateDirectoryVisited(fromFn, d, toFn, nil)
}

// translateDirectoryVisited translates a Directory tree while tracking active
// ancestors in visiting to reject cyclic directory graphs.
func (e *Executor) translateDirectoryVisited(fromFn digest.Function, d digest.Digest, toFn digest.Function, visiting map[digest.Digest]bool) (digest.Digest, error) {
	// Handle the cases that need no blob.
	if fromFn == toFn {
		return d, nil
	}
	if d == fromFn.Empty() {
		return toFn.Empty(), nil
	}

	// Reuse an earlier translation. CAS presence is monotonic while Kajiya
	// runs, so a memoized translation remains present in the local CAS.
	key := dirTranslationKey{fromFn, toFn, d}
	if td, ok := e.dirTranslations.load(key); ok {
		return td, nil
	}

	// Reject cyclic directory graphs before recursing on children.
	if visiting[d] {
		return digest.Digest{}, fmt.Errorf("directory cycle at %s", d)
	}
	if visiting == nil {
		visiting = make(map[digest.Digest]bool)
	}
	visiting[d] = true
	defer delete(visiting, d)

	// Translate the digests of the directory's files.
	dir, err := e.cas.Directory(fromFn, d)
	if err != nil {
		return digest.Digest{}, fmt.Errorf("read directory %s: %w", d, err)
	}
	for _, f := range dir.Files {
		fd, err := fromFn.FromProto(f.Digest)
		if err != nil {
			return digest.Digest{}, fmt.Errorf("file %q: %w", f.Name, err)
		}
		td, err := e.cas.TranslateDigest(fromFn, fd, toFn)
		if err != nil {
			return digest.Digest{}, fmt.Errorf("file %q: %w", f.Name, err)
		}
		f.Digest = td.Proto()
	}

	// Translate its subdirectories.
	for _, sub := range dir.Directories {
		sd, err := fromFn.FromProto(sub.Digest)
		if err != nil {
			return digest.Digest{}, fmt.Errorf("subdir %q: %w", sub.Name, err)
		}
		td, err := e.translateDirectoryVisited(fromFn, sd, toFn, visiting)
		if err != nil {
			return digest.Digest{}, err
		}
		sub.Digest = td.Proto()
	}

	// Store the translated directory and remember it.
	b, err := proto.Marshal(dir)
	if err != nil {
		return digest.Digest{}, fmt.Errorf("marshal directory: %w", err)
	}
	td, err := e.cas.Put(toFn, b)
	if err != nil {
		return digest.Digest{}, fmt.Errorf("put translated directory: %w", err)
	}
	e.dirTranslations.store(key, td)
	return td, nil
}

// collectTranslatedInputDigests returns, under fwd.Fn, the digests of fwd's
// Action and Command and of every Directory and file of action's input tree,
// each once. It leaves out the empty digest. fwd is the copy of action
// translated to fwd.Fn, and it has no input trie of its own.
//
// Once prepareUpstreamAction has translated the input root, translateDirectory
// reads no Directory blobs while its memo has them. TranslateDigest still
// reads every input file, to hash it under toFn.
func (e *Executor) collectTranslatedInputDigests(action, fwd *model.Action) ([]digest.Digest, error) {
	// Collect each digest once.
	toFn := fwd.Fn
	seen := make(map[digest.Digest]struct{}, 64)
	out := make([]digest.Digest, 0, 64)
	add := func(d digest.Digest) {
		if d == toFn.Empty() {
			return
		}
		if _, ok := seen[d]; ok {
			return
		}
		seen[d] = struct{}{}
		out = append(out, d)
	}
	add(fwd.ActionDigest)
	add(fwd.CommandDigest)

	// Translate every directory of the input tree, and its files.
	it := action.InputTrie.Root().Iterator()
	for {
		_, kd, ok := it.Next()
		if !ok {
			break
		}
		td, err := e.translateDirectory(action.Fn, kd.Digest, toFn)
		if err != nil {
			return nil, fmt.Errorf("translate input directory %s: %w", kd.Digest, err)
		}
		add(td)
		for _, f := range kd.Files {
			tf, err := e.cas.TranslateDigest(action.Fn, f.Digest, toFn)
			if err != nil {
				return nil, fmt.Errorf("translate input file %q: %w", f.Name, err)
			}
			add(tf)
		}
	}
	return out, nil
}
