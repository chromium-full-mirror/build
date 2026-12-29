// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjabuild

import (
	"context"
	"errors"
	"log/slog"
	stdpath "path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
	"go.chromium.org/build/siso/toolsupport/ninjautil"
)

var (
	// minDirTreeUses is the minimum references in one mode before caching a
	// phony DirNode.
	minDirTreeUses int32 = 2
	// minDirTreeLeaves is the minimum source leaves for a standalone leaf phony.
	minDirTreeLeaves = 32
)

const (
	// maxDirTreeOwnEntries bounds total entries (direct source leaves plus
	// wrapper metadata) retained across cached phony DirNodes in a build;
	// pointer-shared sub-phony source leaves are not double-counted.
	maxDirTreeOwnEntries = 8 << 20
	// maxDirTreeDynamicLeaves caps non-source leaves and empty phonies attached
	// to a cached wrapper.
	maxDirTreeDynamicLeaves = 256
)

// phonyDirTree is the cached persistent Merkle tree for a non-empty phony edge.
// Only source leaves (no InEdge, outside excludeDir and Ninja directory outputs,
// clean local non-phony non-label paths) enter node; generated, build-dir, or
// special leaves stay in dynamicLeaves and are merged per step so cached nodes
// never go stale. Assumes source trees do not contain symlinks pointing into
// the build output directory and that build-writable paths outside excludeDir
// are declared as Ninja outputs or directory outputs.
type phonyDirTree struct {
	excludeDir         path.Path
	node               *merkletree.DirNode
	directSourceLeaves []path.Path
	subs               []*phonyDirTree
	dynamicLeaves      []path.Path
	emptyPhonies       []phonySub
	inputDepsPaths     []path.Path
	subTargets         []path.Path
	excluded           sync.Map // excludeKey -> bool
}

var (
	dirTreeUnusable  = &phonyDirTree{}
	dirTreeTooSmall  = &phonyDirTree{}
	emptyDirTreeNode = &merkletree.DirNode{}
)

type dirTreeWaiter struct {
	done chan struct{}
}

func (dt *phonyDirTree) usableFor(excludeDir path.Path) bool {
	return dt != nil && dt.node != nil && dt.excludeDir == excludeDir
}

func (dt *phonyDirTree) matchesExclude(key string, matchers []func(string) bool) bool {
	if v, ok := dt.excluded.Load(key); ok {
		return v.(bool)
	}
	matched := slices.ContainsFunc(dt.directSourceLeaves, func(p path.Path) bool {
		s := string(p)
		return slices.ContainsFunc(matchers, func(m func(string) bool) bool { return m(s) })
	}) || slices.ContainsFunc(dt.subs, func(sub *phonyDirTree) bool {
		return sub.matchesExclude(key, matchers)
	})
	dt.excluded.Store(key, matched)
	return matched
}

type dirTreeCollector struct {
	dtc           *execute.DirTreeState
	actionMode    bool
	excludeKey    string
	matchers      []func(string) bool
	ruleInputsSet map[path.Path]bool
	trees         []execute.DirTreeInput
}

// tryUse attempts to satisfy e from a cached phonyDirTree. On a hit it returns
// done=true; on dirTreeTooSmall it returns nextCol=nil so mergePhonyEntry
// expands flat without probing descendants; otherwise it returns nextCol=c so
// mergePhonyEntry descends to hit cached sub-phonies.
func (c *dirTreeCollector) tryUse(ctx context.Context, g *globals, visited map[*ninjautil.Edge]bool, seen map[path.Path]bool, e *phonyMemoEntry, inputs []path.Path) (out []path.Path, nextCol *dirTreeCollector, done bool) {
	dt := e.dirTree.Load()
	if dt == nil {
		uses := &e.dirTreeKeyUses
		if c.actionMode {
			uses = &e.dirTreeActionUses
		}
		if uses.Add(1) >= minDirTreeUses {
			dt = g.getOrBuildPhonyDirTree(ctx, c.dtc, e, nil)
		}
	}
	if dt.usableFor(c.dtc.ExcludeDir()) {
		canUse := !c.actionMode ||
			((len(c.ruleInputsSet) == 0 || !slices.ContainsFunc(dt.subTargets, func(p path.Path) bool { return c.ruleInputsSet[p] })) &&
				(c.excludeKey == "" || !dt.matchesExclude(c.excludeKey, c.matchers)))
		if canUse {
			g.markDirTreeVisited(visited, e)
			c.trees = append(c.trees, execute.DirTreeInput{
				Key:  e.edge,
				Name: string(g.targetPath(e.edge.Outputs()[0])),
				Node: dt.node,
			})
			inputs = appendUnseen(inputs, seen, dt.dynamicLeaves)
			for _, ep := range dt.emptyPhonies {
				seen[ep.target] = true
				inputs = replacePhony(ctx, g, visited, seen, ep.target, ep.edge, false, inputs)
			}
			if c.actionMode {
				inputs = appendUnseen(inputs, seen, dt.inputDepsPaths)
				for _, p := range dt.subTargets {
					seen[p] = true
				}
			}
			return inputs, c, true
		}
	}
	if dt == dirTreeTooSmall {
		return inputs, nil, false
	}
	return inputs, c, false
}

func (g *globals) markDirTreeVisited(visited map[*ninjautil.Edge]bool, e *phonyMemoEntry) {
	if e == nil || visited[e.edge] {
		return
	}
	visited[e.edge] = true
	for _, sub := range g.phonyExpansionOf(e).subs {
		if sub.entry != nil {
			g.markDirTreeVisited(visited, sub.entry)
		}
	}
}

func (g *globals) getOrBuildPhonyDirTree(ctx context.Context, dtc *execute.DirTreeState, e *phonyMemoEntry, visiting map[*ninjautil.Edge]bool) *phonyDirTree {
	if visiting[e.edge] {
		return dirTreeUnusable
	}
	if dt := e.dirTree.Load(); dt != nil || ctx.Err() != nil {
		return dt
	}
	w := &dirTreeWaiter{done: make(chan struct{})}
	if e.dirTreeFlight.CompareAndSwap(nil, w) {
		var dt *phonyDirTree
		defer func() {
			if dt != nil {
				e.dirTree.Store(dt)
			}
			close(w.done)
			e.dirTreeFlight.CompareAndSwap(w, nil)
		}()
		if dt = e.dirTree.Load(); dt != nil {
			return dt
		}
		dt = g.buildPhonyDirTree(ctx, dtc, e, visiting)
		return dt
	}
	if existing := e.dirTreeFlight.Load(); existing != nil {
		select {
		case <-existing.done:
		case <-ctx.Done():
			return nil
		}
	}
	return e.dirTree.Load()
}

func takeDirTreeBudget(counter *atomic.Int64, n int64) bool {
	for {
		cur := counter.Load()
		if cur+n > maxDirTreeOwnEntries {
			return false
		}
		if counter.CompareAndSwap(cur, cur+n) {
			return true
		}
	}
}

type dirOutputKind uint8

const (
	dirOutputExact dirOutputKind = 1 << iota
	dirOutputAncestor
)

func (g *globals) dirOutputIdx() map[path.Path]dirOutputKind {
	if g.nstate == nil || len(g.nstate.DirOutputs()) == 0 {
		return nil
	}
	g.dirOutputIdxOnce.Do(func() {
		dirNodes := g.nstate.DirOutputs()
		idx := make(map[path.Path]dirOutputKind, len(dirNodes)*2)
		for _, dn := range dirNodes {
			raw := string(g.targetPathOf(dn.Path()))
			if raw == "." || raw == "./" {
				idx["."] |= dirOutputExact
				continue
			}
			p := strings.TrimSuffix(raw, "/")
			if p == "" || !filepath.IsLocal(p) {
				continue
			}
			idx[path.Path(p)] |= dirOutputExact
			for i := strings.LastIndexByte(p, '/'); i > 0; i = strings.LastIndexByte(p[:i], '/') {
				anc := path.Path(p[:i])
				prev := idx[anc]
				if prev&dirOutputAncestor != 0 {
					break
				}
				idx[anc] = prev | dirOutputAncestor
			}
		}
		g.dirOutputIndex = idx
	})
	return g.dirOutputIndex
}

// overlapsDirOutput reports whether clean local path p is equal to, under, or
// an ancestor of any Ninja directory output. It walks p top-down so paths
// outside every directory-output root stop after one map lookup.
func (g *globals) overlapsDirOutput(p path.Path) bool {
	idx := g.dirOutputIdx()
	if len(idx) == 0 {
		return false
	}
	if idx["."]&dirOutputExact != 0 {
		return true
	}
	s := string(p)
	for i := 0; ; {
		j := strings.IndexByte(s[i:], '/')
		prefix := p
		if j >= 0 {
			prefix = path.Path(s[:i+j])
		}
		kind := idx[prefix]
		if kind == 0 {
			return false
		}
		if kind&dirOutputExact != 0 || j < 0 {
			return true
		}
		i += j + 1
	}
}

func (g *globals) isCacheableSourceLeaf(in *ninjautil.Node, p, excludeDir path.Path) bool {
	if _, hasInEdge := in.InEdge(); hasInEdge {
		return false
	}
	if excludeDir != "" && excludeDir != "." && (p.HasPrefix(excludeDir) || excludeDir.HasPrefix(p)) {
		return false
	}
	s := string(p)
	if s == "" || s == "." || strings.HasSuffix(s, "/") || strings.Contains(s, ":") ||
		g.phony[s] || stdpath.Clean(s) != s || !filepath.IsLocal(s) {
		return false
	}
	return !g.overlapsDirOutput(p)
}

type pathSet struct {
	seen  map[path.Path]bool
	items []path.Path
}

func (s *pathSet) add(ps ...path.Path) {
	if len(ps) == 0 {
		return
	}
	if s.seen == nil {
		s.seen = make(map[path.Path]bool, len(ps))
	}
	for _, p := range ps {
		if !s.seen[p] {
			s.seen[p] = true
			s.items = append(s.items, p)
		}
	}
}

type dirTreeBuildState struct {
	excludeDir                             path.Path
	source, dynamic, inputDeps, subTargets pathSet
	emptySeen                              map[*ninjautil.Edge]bool
	empty                                  []phonySub
}

func (st *dirTreeBuildState) addDynamic(ps ...path.Path) bool {
	for _, p := range ps {
		if st.dynamic.seen[p] {
			continue
		}
		if len(st.dynamic.items) >= maxDirTreeDynamicLeaves {
			return false
		}
		st.dynamic.add(p)
	}
	return true
}

func (st *dirTreeBuildState) addEmpty(subs ...phonySub) bool {
	for _, sub := range subs {
		if st.emptySeen[sub.edge] {
			continue
		}
		if len(st.empty) >= maxDirTreeDynamicLeaves {
			return false
		}
		if st.emptySeen == nil {
			st.emptySeen = make(map[*ninjautil.Edge]bool)
		}
		st.emptySeen[sub.edge] = true
		st.empty = append(st.empty, sub)
	}
	return true
}

func (g *globals) classifyInput(in *ninjautil.Node, st *dirTreeBuildState) (subEdge *ninjautil.Edge, ok bool) {
	p := g.targetPath(in)
	if g.sharesTargetPath(p) {
		return nil, false
	}
	if inEdge, has := in.InEdge(); has && inEdge.IsPhony() {
		st.subTargets.add(p)
		if len(inEdge.TriggerInputs()) == 0 {
			if len(inEdge.Outputs()) != 1 {
				return nil, false
			}
			return nil, st.addEmpty(phonySub{target: p, edge: inEdge})
		}
		return inEdge, true
	}
	if g.isCacheableSourceLeaf(in, p, st.excludeDir) {
		st.source.add(p)
		if g.stepConfig != nil && len(g.stepConfig.InputDeps) > 0 {
			if _, ok := g.stepConfig.InputDeps[toConfigPath(g.path, p)]; ok {
				st.inputDeps.add(p)
			}
		}
		return nil, true
	}
	return nil, st.addDynamic(p)
}

func (g *globals) absorbSmallPhony(e *phonyMemoEntry, visiting, absorbed map[*ninjautil.Edge]bool, st *dirTreeBuildState) bool {
	if visiting[e.edge] {
		return false
	}
	if absorbed[e.edge] {
		return true
	}
	visiting[e.edge] = true
	defer delete(visiting, e.edge)
	for _, in := range e.edge.TriggerInputs() {
		subEdge, ok := g.classifyInput(in, st)
		if !ok || (subEdge != nil && !g.absorbSmallPhony(g.phonyMemoEntry(subEdge), visiting, absorbed, st)) {
			return false
		}
	}
	absorbed[e.edge] = true
	return true
}

func (g *globals) buildPhonyDirTree(ctx context.Context, dtc *execute.DirTreeState, e *phonyMemoEntry, visiting map[*ninjautil.Edge]bool) *phonyDirTree {
	if g.hashFS == nil || g.path == nil {
		return dirTreeUnusable
	}
	if visiting == nil {
		visiting = make(map[*ninjautil.Edge]bool)
	}
	visiting[e.edge] = true
	defer delete(visiting, e.edge)

	st := dirTreeBuildState{excludeDir: dtc.ExcludeDir()}
	var subs []*phonyDirTree
	var childNodes []*merkletree.DirNode
	seenSubs := make(map[*phonyDirTree]bool)
	var absorbed map[*ninjautil.Edge]bool

	for _, in := range e.edge.TriggerInputs() {
		if ctx.Err() != nil {
			return nil
		}
		inEdge, ok := g.classifyInput(in, &st)
		if !ok {
			return dirTreeUnusable
		}
		if inEdge == nil {
			continue
		}
		subEntry := g.phonyMemoEntry(inEdge)
		subDT := g.getOrBuildPhonyDirTree(ctx, dtc, subEntry, visiting)
		switch subDT {
		case nil:
			return nil
		case dirTreeUnusable:
			return dirTreeUnusable
		case dirTreeTooSmall:
			if absorbed == nil {
				absorbed = make(map[*ninjautil.Edge]bool)
			}
			if !g.absorbSmallPhony(subEntry, visiting, absorbed, &st) {
				return dirTreeUnusable
			}
			continue
		}
		if !subDT.usableFor(st.excludeDir) {
			return dirTreeUnusable
		}
		if seenSubs[subDT] {
			continue
		}
		seenSubs[subDT] = true
		subs = append(subs, subDT)
		if !subDT.node.IsEmpty() {
			childNodes = append(childNodes, subDT.node)
		}
		if !st.addDynamic(subDT.dynamicLeaves...) || !st.addEmpty(subDT.emptyPhonies...) {
			return dirTreeUnusable
		}
		st.inputDeps.add(subDT.inputDepsPaths...)
		st.subTargets.add(subDT.subTargets...)
	}

	if len(subs) == 0 && len(st.source.items) < minDirTreeLeaves {
		if len(st.source.items)+len(st.dynamic.items)+len(st.empty) < minDirTreeLeaves {
			return dirTreeTooSmall
		}
		return dirTreeUnusable
	}

	ownCount := len(st.source.items)
	budget := int64(max(ownCount, 1) + len(st.dynamic.items) + len(st.empty) + len(st.inputDeps.items) + len(st.subTargets.items))
	if g.dirTreeEntries.Load()+budget > maxDirTreeOwnEntries {
		return dirTreeUnusable
	}
	target := g.targetPath(e.edge.Outputs()[0])
	if ownCount > 0 {
		ents, err := g.hashFS.Entries(ctx, g.path.WorkspaceRoot, st.source.items)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil
			}
			slog.WarnContext(ctx, "dirtree: entries for phony failed", "target", target, "err", err)
			return dirTreeUnusable
		}
		if ctx.Err() != nil {
			return nil
		}
		// Entries may return a cached directory removed on disk while
		// ExpandedInputs drops it via Stat.
		for i := range ents {
			if ents[i].IsDir() {
				if _, err := g.hashFS.Stat(ctx, g.path.WorkspaceRoot, ents[i].Name); err != nil {
					if ctx.Err() != nil {
						return nil
					}
					return dirTreeUnusable
				}
			}
		}
		directNode, err := merkletree.BuildDirNode(ents)
		if err != nil {
			slog.WarnContext(ctx, "dirtree: build node for phony failed", "target", target, "err", err)
			return dirTreeUnusable
		}
		if !directNode.IsEmpty() {
			childNodes = append(childNodes, directNode)
		}
	}

	node := emptyDirTreeNode
	if len(childNodes) == 1 {
		node = childNodes[0]
	} else if len(childNodes) > 1 {
		var err error
		if node, err = merkletree.MergeDirNodes(childNodes...); err != nil {
			slog.WarnContext(ctx, "dirtree: merge nodes for phony failed", "target", target, "err", err)
			return dirTreeUnusable
		}
	}

	if !takeDirTreeBudget(&g.dirTreeEntries, budget) {
		return dirTreeUnusable
	}
	dtc.CountCachedTree(ownCount)
	return &phonyDirTree{
		excludeDir:         st.excludeDir,
		node:               node,
		directSourceLeaves: slices.Clip(st.source.items),
		subs:               slices.Clip(subs),
		dynamicLeaves:      slices.Clip(st.dynamic.items),
		emptyPhonies:       slices.Clip(st.empty),
		inputDepsPaths:     slices.Clip(st.inputDeps.items),
		subTargets:         slices.Clip(st.subTargets.items),
	}
}
