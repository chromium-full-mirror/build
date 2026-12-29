// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package execute

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	stdpath "path"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/cpu"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

// DirTreeInput is a prebuilt persistent Merkle directory tree for a shared
// phony input set (such as a toolchain or header phony).
type DirTreeInput struct {
	Key  any                 // comparable key for verification accounting
	Name string              // phony target name for diagnostics
	Node *merkletree.DirNode // immutable workspace-rooted source tree
}

// DirTreeMode identifies whether a DirTree digest is computed for a two-phase
// cache lookup key or a remote action cache lookup.
type DirTreeMode int

const (
	DirTreeKey DirTreeMode = iota
	DirTreeAction
)

func (m DirTreeMode) label() string {
	if m == DirTreeAction {
		return "action digest"
	}
	return "lookup key"
}

const verifyDirTreeEvery = 1024 // sample 1 in N digests when verifyAll is false

type dirTreeVerifyFlight struct {
	done chan struct{}
	ok   atomic.Bool
}

// dirTreeVerifiedOK replaces a completed, matching *dirTreeVerifyFlight in
// verifyFlights so warm-path lookups skip the pointer dereference and release
// the flight's channel for GC.
var dirTreeVerifiedOK = &dirTreeVerifyFlight{}

type dirTreeModeCounters struct {
	used, fallbacks, verified, mismatches, samples atomic.Int64
	_                                              cpu.CacheLinePad
	verifyFlights                                  sync.Map // DirTreeInput.Key -> *dirTreeVerifyFlight
	_                                              cpu.CacheLinePad
}

// DirTreeModeStats holds counters for one DirTreeMode.
type DirTreeModeStats struct {
	Used, Fallbacks, Verified, Mismatches int64
}

func (s *dirTreeModeCounters) snapshot() DirTreeModeStats {
	return DirTreeModeStats{
		Used:       s.used.Load(),
		Fallbacks:  s.fallbacks.Load(),
		Verified:   s.verified.Load(),
		Mismatches: s.mismatches.Load(),
	}
}

// DirTreeStats holds the counters of a DirTreeState.
type DirTreeStats struct {
	Key, Action                 DirTreeModeStats
	ActionSteps, ActionExpanded int64
	CachedTrees, CachedEntries  int64
}

// DirTreeState holds build-wide state, verification tracking, and stats for
// persistent DirTree input-root hashing. Cached DirNodes themselves live on
// ninjabuild's phony memo entries.
type DirTreeState struct {
	excludeDir                                              path.Path
	verifyAll                                               bool
	dirIndex                                                *DirTreeIndex
	broken                                                  atomic.Bool
	_                                                       cpu.CacheLinePad
	modes                                                   [2]dirTreeModeCounters
	actionSteps, actionExpanded, cachedTrees, cachedEntries atomic.Int64
}

// NewDirTreeState returns a DirTreeState whose cached phony DirNodes exclude
// paths at, under, or above excludeDir. When verifyAll is true, BeginVerify
// verifies every DirTree digest against the flat digest instead of sampling 1
// in verifyDirTreeEvery.
func NewDirTreeState(excludeDir path.Path, verifyAll bool) *DirTreeState {
	return &DirTreeState{excludeDir: excludeDir, verifyAll: verifyAll}
}

// EnableDirIndex enables the build-scoped phase 2 directory index with digest
// function fn and cleans excludeDir via path.New. When verifyAll is true,
// ShouldVerify returns true for every walk instead of sampling 1 in
// verifyDirTreeEvery. Returns an error if fn is zero or excludeDir cleans to
// "." (in-tree builds); an empty excludeDir is for output directories outside
// the workspace.
func (s *DirTreeState) EnableDirIndex(fn digest.Function, verifyAll bool) error {
	if fn.IsZero() {
		return errors.New("dirtree phase 2 requires a non-zero digest function")
	}
	excludeDir := path.New(string(s.excludeDir))
	if excludeDir == "." {
		return errors.New("dirtree phase 2 cannot be enabled for in-tree builds")
	}
	s.excludeDir = excludeDir
	s.dirIndex = &DirTreeIndex{
		excludeDir: excludeDir,
		verifyAll:  verifyAll,
		digestFn:   fn,
		broken:     &s.broken,
		maxEntries: maxDirTreeIndexEntries,
		seenRoots:  make(map[digest.Digest]struct{}),
		trieNodes:  1,
	}
	return nil
}

// ExcludeDir returns the build output directory excluded from cached phony
// DirNodes, or "" if unknown.
func (s *DirTreeState) ExcludeDir() path.Path { return s.excludeDir }

// Broken reports whether a digest mismatch has disabled DirTree for the rest
// of the build.
func (s *DirTreeState) Broken() bool { return s.broken.Load() }

// DirIndex returns the phase 2 directory index, or nil if disabled.
func (s *DirTreeState) DirIndex() *DirTreeIndex { return s.dirIndex }

// BeginVerify coordinates first-use and sampled verification for trees in mode.
// When any tree key is unverified, one caller claims it and receives
// verify=true while concurrent callers wait (respecting ctx) until the claim
// completes. Callers that claim at least one key never wait on other in-flight
// keys, avoiding wait cycles on multi-tree steps. When verify is true, the
// caller must invoke finish before returning; Verified increments only when
// completed is true, and incomplete claims are released so a subsequent caller
// verifies. When phase 2 indexing is enabled, newly claimed trees are indexed
// on finish(true, true) before waiters wake.
func (s *DirTreeState) BeginVerify(ctx context.Context, mode DirTreeMode, trees []DirTreeInput) (finish func(completed, matched bool), verify bool, err error) {
	if s.Broken() {
		return nil, false, nil
	}
	m := &s.modes[mode]
	sample := s.verifyAll || m.samples.Add(1)%verifyDirTreeEvery == 0
	for {
		var claimedKeys []any
		var claimedFlights []*dirTreeVerifyFlight
		var claimedNodes []*merkletree.DirNode
		var pending *dirTreeVerifyFlight
		for _, t := range trees {
			if t.Key == nil {
				continue
			}
			if v, ok := m.verifyFlights.Load(t.Key); ok {
				if f := v.(*dirTreeVerifyFlight); f != dirTreeVerifiedOK && !f.ok.Load() && pending == nil {
					pending = f
				}
				continue
			}
			f := &dirTreeVerifyFlight{done: make(chan struct{})}
			if v, loaded := m.verifyFlights.LoadOrStore(t.Key, f); !loaded {
				claimedKeys = append(claimedKeys, t.Key)
				claimedFlights = append(claimedFlights, f)
				if s.dirIndex != nil {
					claimedNodes = append(claimedNodes, t.Node)
				}
			} else if ef := v.(*dirTreeVerifyFlight); ef != dirTreeVerifiedOK && !ef.ok.Load() && pending == nil {
				pending = ef
			}
		}
		if len(claimedKeys) > 0 || sample {
			var once sync.Once
			return func(completed, matched bool) {
				once.Do(func() {
					if completed {
						m.verified.Add(1)
					}
					if completed && matched && !s.Broken() {
						for _, n := range claimedNodes {
							s.dirIndex.register(n)
						}
					}
					for i, f := range claimedFlights {
						if completed && matched {
							f.ok.Store(true)
							m.verifyFlights.CompareAndSwap(claimedKeys[i], f, dirTreeVerifiedOK)
						} else {
							m.verifyFlights.CompareAndDelete(claimedKeys[i], f)
						}
						close(f.done)
					}
				})
			}, true, nil
		}
		if pending == nil {
			return nil, false, nil
		}
		select {
		case <-pending.done:
			if s.Broken() {
				return nil, false, nil
			}
		case <-ctx.Done():
			return nil, false, context.Cause(ctx)
		}
	}
}

// CountActionStep records a remote-cache-eligible step prepared with DirTrees.
func (s *DirTreeState) CountActionStep() { s.actionSteps.Add(1) }

// CountActionExpanded records a DirTree-prepared step that later expanded flat.
func (s *DirTreeState) CountActionExpanded() { s.actionExpanded.Add(1) }

// CountCachedTree records a newly cached phony DirNode and its direct source
// leaf count.
func (s *DirTreeState) CountCachedTree(directEntries int) {
	s.cachedTrees.Add(1)
	s.cachedEntries.Add(int64(directEntries))
}

// ReportMismatch records a digest mismatch in mode and disables DirTree for
// the rest of the build.
func (s *DirTreeState) ReportMismatch(ctx context.Context, mode DirTreeMode, step string, trees []DirTreeInput, got, want digest.Digest) {
	s.modes[mode].mismatches.Add(1)
	s.broken.Store(true)
	names := make([]string, len(trees))
	for i, t := range trees {
		names[i] = t.Name
	}
	slog.ErrorContext(ctx, "dirtree: mismatch; dirtree is off for the rest of the build",
		"mode", mode.label(),
		"step", step,
		"trees", names,
		"got", got.String(),
		"want", want.String())
}

// Stats returns a snapshot of the counters recorded on s.
func (s *DirTreeState) Stats() DirTreeStats {
	return DirTreeStats{
		Key:            s.modes[DirTreeKey].snapshot(),
		Action:         s.modes[DirTreeAction].snapshot(),
		ActionSteps:    s.actionSteps.Load(),
		ActionExpanded: s.actionExpanded.Load(),
		CachedTrees:    s.cachedTrees.Load(),
		CachedEntries:  s.cachedEntries.Load(),
	}
}

// LogStats logs a build summary (and phase 2 summary if enabled) when active.
func (s *DirTreeState) LogStats(ctx context.Context) {
	if s.dirIndex != nil {
		defer s.dirIndex.logStats(ctx)
	}
	st := s.Stats()
	keys, actions := st.Key.Used+st.Key.Fallbacks, st.Action.Used+st.Action.Fallbacks
	if keys == 0 && actions == 0 && st.CachedTrees == 0 {
		return
	}
	level := slog.LevelInfo
	if st.Key.Mismatches > 0 || st.Action.Mismatches > 0 {
		level = slog.LevelError
	}
	if slog.Default().Enabled(ctx, level) {
		slog.LogAttrs(ctx, level, "dirtree stats",
			slog.Int64("keys", keys),
			slog.Int64("keys_used", st.Key.Used),
			slog.Int64("keys_fb", st.Key.Fallbacks),
			slog.Int64("keys_ver", st.Key.Verified),
			slog.Int64("keys_mis", st.Key.Mismatches),
			slog.Int64("actions", actions),
			slog.Int64("actions_used", st.Action.Used),
			slog.Int64("actions_fb", st.Action.Fallbacks),
			slog.Int64("actions_ver", st.Action.Verified),
			slog.Int64("actions_mis", st.Action.Mismatches),
			slog.Int64("steps", st.ActionSteps),
			slog.Int64("exp", st.ActionExpanded),
			slog.Int64("cached", st.CachedTrees),
			slog.Int64("cached_entries", st.CachedEntries),
			slog.Bool("off", s.Broken()))
	}
}

// DigestWithDirTrees computes c's action digest by merging own inputs with
// prebuilt DirTrees without mutating c.Inputs. Clears c.actionDigest on entry
// and sets it only on success; returns (zero, 0, false, nil) on fallback, or
// the distinct merged input count alongside the digest on success.
func (c *Cmd) DigestWithDirTrees(ctx context.Context, own []path.Path, trees []DirTreeInput, dtc *DirTreeState, mode DirTreeMode) (digest.Digest, int, bool, error) {
	c.actionDigest = digest.Digest{}
	if err := c.checkDigest(); err != nil {
		return digest.Digest{}, 0, false, err
	}
	if err := ctx.Err(); err != nil {
		return digest.Digest{}, 0, false, err
	}
	var stats *dirTreeModeCounters
	if dtc != nil {
		stats = &dtc.modes[mode]
	}
	info := slog.Default().Enabled(ctx, slog.LevelInfo)
	var started time.Time
	if info {
		started = time.Now()
	}
	inputRootDigest, numInputs, ok, err := c.inputRootDigestWithDirTrees(ctx, own, trees, dtc, stats)
	if err != nil {
		return digest.Digest{}, 0, false, err
	}
	if err := ctx.Err(); err != nil {
		return digest.Digest{}, 0, false, err
	}
	if !ok {
		return digest.Digest{}, 0, false, nil
	}
	if dtc != nil && dtc.Broken() {
		stats.fallbacks.Add(1)
		return digest.Digest{}, 0, false, nil
	}
	var treeDuration time.Duration
	if info {
		treeDuration = time.Since(started)
	}
	actionDigest, commandDigest, err := c.actionDigestWithInputRoot(ctx, inputRootDigest, nil)
	if err != nil {
		return digest.Digest{}, 0, false, err
	}
	if dtc != nil && dtc.Broken() {
		c.actionDigest = digest.Digest{}
		stats.fallbacks.Add(1)
		return digest.Digest{}, 0, false, nil
	}
	if stats != nil {
		stats.used.Add(1)
	}
	if info {
		slog.LogAttrs(ctx, slog.LevelInfo, "action dirtree",
			slog.String("action", actionDigest.String()),
			slog.String("command", commandDigest.String()),
			slog.String("input_root", inputRootDigest.String()),
			slog.Int("trees", len(trees)),
			slog.Duration("tree_elapsed", treeDuration))
	}
	return actionDigest, numInputs, true, nil
}

func (c *Cmd) inputRootDigestWithDirTrees(ctx context.Context, own []path.Path, trees []DirTreeInput, dtc *DirTreeState, stats *dirTreeModeCounters) (digest.Digest, int, bool, error) {
	fallback := func() (digest.Digest, int, bool, error) {
		if stats != nil {
			stats.fallbacks.Add(1)
		}
		return digest.Digest{}, 0, false, nil
	}
	if len(trees) == 0 {
		return digest.Digest{}, 0, false, nil
	}
	if (dtc != nil && (dtc.Broken() || (dtc.dirIndex != nil && c.HashFS.DigestFunction() != dtc.dirIndex.digestFn))) ||
		len(c.TreeInputs) > 0 || c.RemoteChroot() || len(c.RemoteInputs) > 0 || c.UseSystemInput {
		return fallback()
	}

	buf := getEntriesBuf(2 + len(own))
	defer putEntriesBuf(buf)
	ents := append(*buf, merkletree.Entry{Name: c.WorkDir})
	var err error
	if len(own) > 0 {
		if ents, err = c.HashFS.AppendEntries(ctx, ents, c.WorkspaceRoot, own); err != nil {
			return digest.Digest{}, 0, false, fmt.Errorf("failed to get entries for inputs in %s: %w", c.WorkspaceRoot, err)
		}
	}
	if c.RSPFile != "" {
		if ents, err = c.HashFS.AppendEntries(ctx, ents, c.WorkspaceRoot, []path.Path{c.RSPFile}); err != nil {
			return digest.Digest{}, 0, false, fmt.Errorf("failed to get entries for rspfile %s: %w", c.RSPFile, err)
		}
	}
	*buf = ents
	if err := ctx.Err(); err != nil {
		return digest.Digest{}, 0, false, err
	}

	anySymlink := slices.ContainsFunc(trees, func(t DirTreeInput) bool { return t.Node.HasSymlink() })
	hasUncleanOwn, hasOwnSymlink := false, false
	for i := range ents {
		if i > 0 && ents[i].IsSymlink() {
			hasOwnSymlink, anySymlink = true, true
		}
		if n := string(ents[i].Name); n != "" && n != "." && stdpath.Clean(n) != n {
			hasUncleanOwn = true
		}
	}
	if hasUncleanOwn && anySymlink {
		return fallback()
	}
	if wd := c.WorkDir; wd != "" && wd != "." && anySymlink {
		if slices.ContainsFunc(trees, func(t DirTreeInput) bool { return t.Node.HasSymlinkAtOrAbove(wd) }) ||
			(hasOwnSymlink && slices.ContainsFunc(ents[1:], func(e merkletree.Entry) bool { return e.IsSymlink() && wd.HasPrefix(e.Name) })) {
			return fallback()
		}
	}

	var cdir path.Path
	if c.CanonicalizeDir {
		if cdir = c.canonicalDir(); cdir == c.WorkDir {
			cdir = ""
		}
	}
	if cdir != "" {
		ws, cs := string(c.WorkDir), string(cdir)
		if stdpath.Clean(ws) != ws || !filepath.IsLocal(ws) || stdpath.Clean(cs) != cs || !filepath.IsLocal(cs) {
			return fallback()
		}
		// Cached source trees exclude the build output dir; fall back if any
		// tree touches WorkDir, or if cdir/ancestors interact with symlinks
		// because flat canonicalizeEntries rewrites names without re-sorting.
		if slices.ContainsFunc(trees, func(t DirTreeInput) bool {
			return t.Node.HasPath(c.WorkDir) ||
				(anySymlink && (t.Node.HasPath(cdir) || t.Node.HasSymlinkAtOrAbove(cdir)))
		}) || (anySymlink && slices.ContainsFunc(ents[1:], func(e merkletree.Entry) bool {
			return e.Name.HasPrefix(cdir) || (e.IsSymlink() && cdir.HasPrefix(e.Name))
		})) {
			return fallback()
		}
		ents = c.canonicalizeEntries(cdir, ents)
		*buf = ents
	}

	var nodeBuf [16]*merkletree.DirNode
	nodes := nodeBuf[:0]
	for _, t := range trees {
		if !t.Node.IsEmpty() {
			nodes = append(nodes, t.Node)
		}
	}
	ownNode, err := merkletree.BuildEphemeralDirNode(ents)
	if err != nil {
		return fallback()
	}
	if !ownNode.IsEmpty() {
		nodes = append(nodes, ownNode)
	}

	merged, err := merkletree.MergeEphemeralDirNodes(nodes...)
	if err != nil {
		return fallback()
	}
	if merged, err = merkletree.ResolveSymlinkDirs(merged); err != nil {
		return fallback()
	}
	d, err := merged.Digest(c.HashFS.DigestFunction())
	if err != nil {
		return fallback()
	}
	return d, merged.LeafCount(), true, nil
}
