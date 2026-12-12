// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package execute

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	stdpath "path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

// InputGroup is a large set of input paths shared by many steps, e.g. the
// expansion of a toolchain phony target. Digest without a blob store uses
// the group's Merkle subtree from the InputGroupCache; the digest is the
// same as with the group's paths in Inputs.
type InputGroup struct {
	// Key identifies the group, e.g. the phony edge. Steps with the same
	// Key must have the same Paths. It must be comparable.
	Key any
	// Name is the group's name for logs, e.g. the phony target.
	Name string
	// Paths are the group's input paths, relative to WorkspaceRoot,
	// without duplicates. They are shared between steps and must not be
	// modified.
	Paths []path.Path
	// Nested is true if the group was found inside another input of
	// the step rather than being an input itself. It is only counted.
	Nested bool
}

// groupSubtree is the Merkle subtree of an InputGroup. It is immutable,
// except for the subdir subtrees it caches.
type groupSubtree struct {
	// dir is the deepest directory that contains all entries of the group.
	dir path.Path
	// digest is the digest of dir with only the group's entries in it.
	digest digest.Digest
	// names are the entry names of the group, relative to the workspace
	// root.
	names map[path.Path]struct{}
	// members are the names, sorted.
	members []path.Path

	// subs caches the subtrees of subdirs of dir (subdirTree): it maps
	// a subdir to its *subdirDigest.
	subs sync.Map
}

// subdirDigest is the subtree of a subdir of a group dir.
type subdirDigest struct {
	// mu serializes the computation; once done is set, digest doesn't
	// change and is read without it.
	mu sync.Mutex
	// done is set once the subdir was examined with a live context.
	done atomic.Bool
	// digest is zero if the subtree can't be used.
	digest digest.Digest
}

// groupTree caches the groupSubtree of an InputGroup.
type groupTree struct {
	// mu serializes the computation; once done is set, st doesn't
	// change and is read without it.
	mu sync.Mutex
	// done is set once the group was examined with a live context.
	done atomic.Bool
	// st is nil if the group can't be used as a subtree.
	st *groupSubtree
}

// maxGroupTreeNames bounds the names held by the group trees of an
// InputGroupCache.
const maxGroupTreeNames = 4 << 20

// maxGroupPairs bounds the memoized relations between pairs of groups of
// an InputGroupCache.
const maxGroupPairs = 1 << 16

// subtreePair is a pair of group subtrees, the key of the memos of
// relations between two groups.
type subtreePair struct {
	outer, inner *groupSubtree
}

const (
	// verifyFirstGroupUses is the number of first spliced lookup keys
	// or action digests that are verified per group and spliceMode.
	verifyFirstGroupUses = 8
	// verifyGroupKeysEvery samples one in this many lookup keys or
	// action digests with groups.
	verifyGroupKeysEvery = 256
)

// verifyInputGroups (SISO_VERIFY_INPUT_GROUPS) verifies every lookup key
// and action digest computed with groups.
var verifyInputGroups = os.Getenv("SISO_VERIFY_INPUT_GROUPS") != ""

// InputGroupCache holds the group subtrees and the verification state of
// input groups for one build. It must be used with one HashFS and
// workspace root.
type InputGroupCache struct {
	// excludeDir is a directory (e.g. the build output dir) in which no
	// group subtree is used.
	excludeDir path.Path

	// trees maps InputGroup.Key to *groupTree.
	trees sync.Map
	// treeNames counts the names held by trees.
	treeNames atomic.Int64

	// subsets memoizes containsGroup: subtreePair -> bool, and merged
	// mergedSubtree: subtreePair -> *groupTree. pairs counts their
	// entries.
	subsets sync.Map
	merged  sync.Map
	pairs   atomic.Int64

	// broken is set on a verification mismatch.
	broken atomic.Bool

	// key are the counters of the two-phase cache lookup keys, and
	// action those of the action digests of remote cache lookups.
	key, action groupStats
}

// spliceMode tells how a digest spliced its groups. Lookup keys and
// action digests are verified per group and mode, so the first digests
// that use a rarer mode are verified too.
type spliceMode uint8

const (
	// splicePartial is set if some groups weren't spliced, or split
	// around own inputs.
	splicePartial spliceMode = 1 << iota
	// spliceCanonicalized is set if CanonicalizeDir moved own entries.
	spliceCanonicalized
	// spliceSymlinkDir is set if the tree merges own entries under an
	// own symlink into its target dir.
	spliceSymlinkDir
	// spliceSubset is set if a group was dropped because another group
	// has all its entries.
	spliceSubset
	// spliceOverlap is set if a group was split around the dir of a
	// group nested in it (mergedSubtree).
	spliceOverlap
)

// groupUse is a group spliced in a mode.
type groupUse struct {
	key  any
	mode spliceMode
}

// groupUses are the verification state of a groupUse.
type groupUses struct {
	// n counts the digests.
	n atomic.Int64
	// confirmed is set once a verification of such a digest passed.
	confirmed atomic.Bool
}

// groupStats are the counters and the verification sampling state of
// one use of input groups.
type groupStats struct {
	// uses maps a groupUse to its *groupUses.
	uses sync.Map
	// digests counts the digests considered for verification.
	digests atomic.Int64

	spliced    atomic.Int64
	partial    atomic.Int64
	fallbacks  atomic.Int64
	verified   atomic.Int64
	mismatches atomic.Int64
	// steps counts the steps whose inputs were prepared with groups,
	// and expanded those of them whose inputs were expanded later.
	steps    atomic.Int64
	expanded atomic.Int64
	// reasons counts, per reason, the digests that didn't use groups
	// (fallbacks), split a group or spliced a nested group: string ->
	// *atomic.Int64.
	reasons sync.Map
}

// countReason counts a digest with reason and returns the count.
func (s *groupStats) countReason(reason string) int64 {
	v, ok := s.reasons.Load(reason)
	if !ok {
		v, _ = s.reasons.LoadOrStore(reason, new(atomic.Int64))
	}
	return v.(*atomic.Int64).Add(1)
}

// reasonCounts returns the reason counts, as "reason=count" sorted by
// count and reason.
func (s *groupStats) reasonCounts() []string {
	type rc struct {
		reason string
		n      int64
	}
	var rcs []rc
	s.reasons.Range(func(k, v any) bool {
		rcs = append(rcs, rc{k.(string), v.(*atomic.Int64).Load()})
		return true
	})
	slices.SortFunc(rcs, func(a, b rc) int {
		return cmp.Or(cmp.Compare(b.n, a.n), cmp.Compare(a.reason, b.reason))
	})
	out := make([]string, 0, len(rcs))
	for _, r := range rcs {
		out = append(out, fmt.Sprintf("%s=%d", r.reason, r.n))
	}
	return out
}

// groupUses returns the verification state of group key in mode.
func (s *groupStats) groupUses(key any, mode spliceMode) *groupUses {
	u := groupUse{key: key, mode: mode}
	v, ok := s.uses.Load(u)
	if !ok {
		v, _ = s.uses.LoadOrStore(u, new(groupUses))
	}
	return v.(*groupUses)
}

// shouldVerify implements ShouldVerifyKey and ShouldVerifyAction.
func (s *groupStats) shouldVerify(spliced []InputGroup, mode spliceMode) bool {
	verify := verifyInputGroups
	if s.digests.Add(1)%verifyGroupKeysEvery == 0 {
		verify = true
	}
	for i, g := range spliced {
		if slices.ContainsFunc(spliced[:i], func(o InputGroup) bool { return o.Key == g.Key }) {
			// groups with the same key count once.
			continue
		}
		u := s.groupUses(g.Key, mode)
		if u.n.Add(1) <= verifyFirstGroupUses || !u.confirmed.Load() {
			verify = true
		}
	}
	if verify {
		s.verified.Add(1)
	}
	return verify
}

// confirm records that a digest that spliced groups in mode was verified
// and equals the flat one.
func (s *groupStats) confirm(groups []InputGroup, mode spliceMode) {
	for _, g := range groups {
		s.groupUses(g.Key, mode).confirmed.Store(true)
	}
}

func (s *groupStats) stats() InputGroupStats {
	return InputGroupStats{
		Spliced:    s.spliced.Load(),
		Partial:    s.partial.Load(),
		Fallbacks:  s.fallbacks.Load(),
		Verified:   s.verified.Load(),
		Mismatches: s.mismatches.Load(),
		Steps:      s.steps.Load(),
		Expanded:   s.expanded.Load(),
	}
}

// NewInputGroupCache returns an empty InputGroupCache that uses no group
// subtree at or under excludeDir (if not empty) or above it.
func NewInputGroupCache(excludeDir path.Path) *InputGroupCache {
	return &InputGroupCache{excludeDir: excludeDir}
}

// ShouldVerifyKey reports whether the caller should verify a lookup key
// computed with groups (after Digest; s is Cmd.GroupSplice) against the
// flat key: always with SISO_VERIFY_INPUT_GROUPS, for the first
// verifyFirstGroupUses keys that spliced each group in each spliceMode,
// while no verification of a key with the same group and mode has
// passed (KeyVerified), so no key is used unverified before one like it
// was verified, and for one in verifyGroupKeysEvery keys with groups.
func (gc *InputGroupCache) ShouldVerifyKey(s GroupSplice) bool {
	return gc.key.shouldVerify(s.Groups, s.mode)
}

// KeyVerified records that a lookup key computed with groups that
// spliced s was verified and equals the flat one.
func (gc *InputGroupCache) KeyVerified(s GroupSplice) {
	gc.key.confirm(s.Groups, s.mode)
}

// GroupSplice tells how Digest or DigestWithInputGroups spliced the
// groups of a Cmd.
type GroupSplice struct {
	// Groups are the spliced groups, including dropped subset groups.
	Groups []InputGroup
	mode   spliceMode
}

// GroupSplice returns how the last Digest or DigestWithInputGroups of c
// spliced its groups.
func (c *Cmd) GroupSplice() GroupSplice {
	return GroupSplice{Groups: c.splicedInputGroups, mode: c.spliceMode}
}

// ShouldVerifyAction is like ShouldVerifyKey, but for an action digest
// computed by DigestWithInputGroups that spliced s, with its own counts
// (ActionVerified).
func (gc *InputGroupCache) ShouldVerifyAction(s GroupSplice) bool {
	return gc.action.shouldVerify(s.Groups, s.mode)
}

// ActionVerified records that an action digest computed by
// DigestWithInputGroups that spliced s was verified and equals the flat
// one.
func (gc *InputGroupCache) ActionVerified(s GroupSplice) {
	gc.action.confirm(s.Groups, s.mode)
}

// Broken reports whether a lookup key or action digest computed with
// groups differed from the flat one. Callers must not use groups then.
func (gc *InputGroupCache) Broken() bool {
	return gc.broken.Load()
}

// SkipUnusable reports whether a group in groups is known to be unusable
// as a subtree. If so, it counts the key as a fallback, and the caller
// computes the key from the flat inputs.
func (gc *InputGroupCache) SkipUnusable(groups []InputGroup) bool {
	for _, g := range groups {
		if gc.Unusable(g.Key) {
			gc.key.fallbacks.Add(1)
			gc.key.countReason("unusable_group")
			return true
		}
	}
	return false
}

// Unusable reports whether the group with key is known to be unusable as
// a subtree.
func (gc *InputGroupCache) Unusable(key any) bool {
	v, ok := gc.trees.Load(key)
	if !ok {
		return false
	}
	gt := v.(*groupTree)
	// st is set before done.
	return gt.done.Load() && gt.st == nil
}

// ReportMismatch records that the lookup key of step computed with groups
// (got) differs from the flat key (want), and turns input groups off.
func (gc *InputGroupCache) ReportMismatch(ctx context.Context, step string, groups []InputGroup, got, want string) {
	gc.reportMismatch(ctx, &gc.key, "lookup key", step, groups, got, want)
}

// ReportActionMismatch records that the action digest of step computed
// with groups (got) differs from the flat one (want), and turns input
// groups off.
func (gc *InputGroupCache) ReportActionMismatch(ctx context.Context, step string, groups []InputGroup, got, want string) {
	gc.reportMismatch(ctx, &gc.action, "action digest", step, groups, got, want)
}

func (gc *InputGroupCache) reportMismatch(ctx context.Context, s *groupStats, what, step string, groups []InputGroup, got, want string) {
	s.mismatches.Add(1)
	gc.broken.Store(true)
	names := make([]string, 0, len(groups))
	for _, g := range groups {
		names = append(names, g.Name)
	}
	clog.Errorf(ctx, "input groups: %s mismatch for %s (groups %q): %s != flat %s; input groups are off for the rest of the build", what, step, names, got, want)
}

// CountActionStep counts a step whose inputs were prepared with groups
// for its action digest.
func (gc *InputGroupCache) CountActionStep() {
	gc.action.steps.Add(1)
}

// CountActionExpanded counts a step counted by CountActionStep whose
// inputs were expanded to the flat paths later, e.g. to run it after a
// cache miss.
func (gc *InputGroupCache) CountActionExpanded() {
	gc.action.expanded.Add(1)
}

// InputGroupStats are the counters of an InputGroupCache.
type InputGroupStats struct {
	// Spliced and Fallbacks count the digests with groups that used
	// the group subtrees, or not. Partial counts the spliced digests
	// that didn't use all of their groups, or split one around own inputs.
	Spliced, Partial, Fallbacks int64
	// Verified and Mismatches count the verified digests, and those
	// that differed from the flat digest.
	Verified, Mismatches int64
	// Steps counts the steps whose inputs were prepared with groups
	// (action digests only), and Expanded those whose inputs were
	// expanded to the flat paths later.
	Steps, Expanded int64
}

// Stats returns the counters of the lookup keys.
func (gc *InputGroupCache) Stats() InputGroupStats {
	return gc.key.stats()
}

// ActionStats returns the counters of the action digests.
func (gc *InputGroupCache) ActionStats() InputGroupStats {
	return gc.action.stats()
}

// LogStats logs one line with the counters of the lookup keys and one
// with those of the action digests (as error if a verification found a
// mismatch), for example
//
//	input groups: keys=97012 spliced=96990 partial=12 fallbacks=22 verified=391 mismatches=0 off=false
//	action input groups: steps=4766 expanded=12 digests=4766 spliced=4766 partial=12 fallbacks=0 verified=30 mismatches=0 off=false reasons: split=12
//
// where keys and digests = spliced + fallbacks, and reasons counts the
// fallbacks and splits by reason, and the spliced digests with a nested
// group (nested). The lookup key line is logged if there
// were keys, the action line if there were steps or digests.
func (gc *InputGroupCache) LogStats(ctx context.Context) {
	logLine := func(st InputGroupStats, s *groupStats, format string, args ...any) {
		msg := fmt.Sprintf(format, args...) + fmt.Sprintf(" spliced=%d partial=%d fallbacks=%d verified=%d mismatches=%d off=%t",
			st.Spliced, st.Partial, st.Fallbacks, st.Verified, st.Mismatches, gc.Broken())
		if rcs := s.reasonCounts(); len(rcs) > 0 {
			msg += " reasons: " + strings.Join(rcs, " ")
		}
		if st.Mismatches > 0 {
			clog.Errorf(ctx, "%s", msg)
			return
		}
		clog.Infof(ctx, "%s", msg)
	}
	if st := gc.Stats(); st.Spliced+st.Fallbacks > 0 {
		logLine(st, &gc.key, "input groups: keys=%d", st.Spliced+st.Fallbacks)
	}
	if st := gc.ActionStats(); st.Steps+st.Spliced+st.Fallbacks > 0 {
		logLine(st, &gc.action, "action input groups: steps=%d expanded=%d digests=%d", st.Steps, st.Expanded, st.Spliced+st.Fallbacks)
	}
}

// subtree returns the subtree of g for c, or nil if g can't be used as a
// subtree. It returns ctx's error if ctx is canceled before g was
// examined.
func (gc *InputGroupCache) subtree(ctx context.Context, c *Cmd, g InputGroup) (*groupSubtree, error) {
	v, ok := gc.trees.Load(g.Key)
	if !ok {
		v, _ = gc.trees.LoadOrStore(g.Key, &groupTree{})
	}
	gt := v.(*groupTree)
	if gt.done.Load() {
		return gt.st, nil
	}
	gt.mu.Lock()
	defer gt.mu.Unlock()
	if gt.done.Load() {
		return gt.st, nil
	}
	st, err := gc.newSubtree(ctx, c, g)
	if err := ctx.Err(); err != nil {
		// entries may be missing. Don't use or cache the result.
		return nil, err
	}
	if err == nil && !addBudget(&gc.treeNames, int64(len(st.names)), maxGroupTreeNames) {
		err = fmt.Errorf("too many cached group names")
	}
	if err != nil {
		gt.done.Store(true)
		clog.Infof(ctx, "input group %s (%d paths): not used as subtree: %v", g.Name, len(g.Paths), err)
		return nil, nil
	}
	gt.st = st
	gt.done.Store(true)
	clog.Infof(ctx, "input group %s: %d paths -> subtree %s %s", g.Name, len(g.Paths), st.dir, st.digest)
	return st, nil
}

// addBudget adds n to counter unless that would exceed limit.
func addBudget(counter *atomic.Int64, n, limit int64) bool {
	for {
		cur := counter.Load()
		if cur+n > limit {
			return false
		}
		if counter.CompareAndSwap(cur, cur+n) {
			return true
		}
	}
}

// loadOrStoreCapped returns the entry for key in m, inserting makeVal()
// if absent unless adding 1 to counter would exceed limit.
func loadOrStoreCapped[K comparable, V any](m *sync.Map, key K, counter *atomic.Int64, limit int64, makeVal func() V) (V, bool) {
	if v, ok := m.Load(key); ok {
		return v.(V), true
	}
	if !addBudget(counter, 1, limit) {
		// unless another caller just added it.
		if v, ok := m.Load(key); ok {
			return v.(V), true
		}
		var zero V
		return zero, false
	}
	v, loaded := m.LoadOrStore(key, makeVal())
	if loaded {
		counter.Add(-1)
	}
	return v.(V), true
}

// GroupDir returns the deepest directory that contains every path strictly
// below it. It returns an error if there is none, or if a path is a
// directory target or not clean; such paths can't be an input group.
func GroupDir(paths []path.Path) (string, error) {
	dir := ""
	for _, p := range paths {
		s := string(p)
		if strings.HasSuffix(s, "/") {
			return "", fmt.Errorf("directory target %q", p)
		}
		if stdpath.Clean(s) != s {
			return "", fmt.Errorf("not clean path %q", p)
		}
		d := stdpath.Dir(s)
		if dir == "" {
			dir = d
		} else {
			dir = CommonDir(dir, d)
		}
		if dir == "." {
			break
		}
	}
	if dir == "." || dir == "/" || dir == "" || filepath.IsAbs(dir) || !filepath.IsLocal(dir) {
		return "", fmt.Errorf("no common directory: %q", dir)
	}
	return dir, nil
}

// symlinkStaysIn reports whether the symlink target, relative to the
// symlink's directory reldir within a tree, never leaves the tree on the
// way and doesn't resolve to the tree root.
func symlinkStaysIn(reldir, target string) bool {
	if filepath.IsAbs(target) || strings.Contains(target, `\`) || filepath.VolumeName(target) != "" {
		return false
	}
	depth := 0
	if reldir != "." && reldir != "" {
		depth = strings.Count(reldir, "/") + 1
	}
	// A target that resolves to the tree root itself would be merged
	// into "." of the subtree, so it must end strictly below it.
	return path.SymlinkStaysBelow(depth, target)
}

// symlinkStack finds a symlink under another symlink in symlinks visited
// in name order. merkletree.MerkleTree.Build moves the entries under a
// symlink into its target dir (resolveSymlinkDir), so symlinkStaysIn
// would check such a symlink in a dir that Build moves it out of. It
// holds the visited symlinks that later names may be under.
type symlinkStack []string

// under returns the symlink that name (a symlink) is under, or "".
// Symlinks must be visited in sorted name order.
func (s *symlinkStack) under(name string) string {
	st := *s
	// The names under top sort from top up to top+"0", and "0" is the
	// byte after "/".
	for len(st) > 0 {
		top := st[len(st)-1]
		if strings.HasPrefix(name, top) && (len(name) == len(top) || name[len(top)] < '0') {
			break
		}
		st = st[:len(st)-1]
	}
	*s = st
	if len(st) > 0 {
		top := st[len(st)-1]
		if len(name) > len(top) && name[len(top)] == '/' {
			return top
		}
		if name == top {
			return ""
		}
	}
	*s = append(st, name)
	return ""
}

func (gc *InputGroupCache) newSubtree(ctx context.Context, c *Cmd, g InputGroup) (*groupSubtree, error) {
	if len(g.Paths) == 0 {
		return nil, fmt.Errorf("no paths")
	}
	dir, err := GroupDir(g.Paths)
	if err != nil {
		return nil, err
	}
	if ex := gc.excludeDir; ex != "" && pathsOverlap(path.Path(dir), ex) {
		return nil, fmt.Errorf("group dir %s overlaps %s", dir, ex)
	}
	if gc.treeNames.Load()+int64(len(g.Paths)) > maxGroupTreeNames {
		return nil, fmt.Errorf("too many cached group names")
	}
	d, members, unusable, err := buildSubtree(ctx, c, path.Path(dir), g.Paths)
	if err != nil {
		return nil, err
	}
	if unusable != nil {
		return nil, unusable
	}
	return newGroupSubtree(path.Path(dir), d, members), nil
}

// newGroupSubtree returns the groupSubtree of dir with digest d and the
// sorted entry names members.
func newGroupSubtree(dir path.Path, d digest.Digest, members []path.Path) *groupSubtree {
	names := make(map[path.Path]struct{}, len(members))
	for _, m := range members {
		names[m] = struct{}{}
	}
	return &groupSubtree{dir: dir, digest: d, names: names, members: members}
}

// buildSubtree returns the digest of the Merkle subtree of dir with the
// entries of paths, and the entry names, sorted and without duplicates.
// It returns why the entries can't be a subtree (unusable) if there is
// none, one isn't clean or under dir, a symlink is under another one
// (symlinkStack) or its target leaves dir (symlinkStaysIn), or a dir
// doesn't exist for Stat (but for Entries), like the flat inputs of an
// action digest. err is an error of HashFS, ctx or the tree.
func buildSubtree(ctx context.Context, c *Cmd, dir path.Path, paths []path.Path) (d digest.Digest, members []path.Path, unusable, err error) {
	ents, err := c.HashFS.Entries(ctx, c.WorkspaceRoot, paths)
	if err != nil {
		return digest.Digest{}, nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		// entries may be missing.
		return digest.Digest{}, nil, nil, err
	}
	if len(ents) == 0 {
		return digest.Digest{}, nil, fmt.Errorf("no entries"), nil
	}
	// Set entries in name order, like the flat computation.
	sortEntriesByName(ents)
	prefix := string(dir) + "/"
	members = make([]path.Path, 0, len(ents))
	var links symlinkStack
	t := merkletree.NewPooled(c.HashFS.DigestFunction(), nil)
	defer t.Release()
	for _, e := range ents {
		name := string(e.Name)
		if stdpath.Clean(name) != name {
			return digest.Digest{}, nil, fmt.Errorf("not clean entry %q", name), nil
		}
		rel, ok := strings.CutPrefix(name, prefix)
		if !ok {
			return digest.Digest{}, nil, fmt.Errorf("entry %q not under %q", name, dir), nil
		}
		if e.IsDir() {
			if _, err := c.HashFS.Stat(ctx, c.WorkspaceRoot, e.Name); err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return digest.Digest{}, nil, nil, ctxErr
				}
				return digest.Digest{}, nil, fmt.Errorf("dir %q: %w", name, err), nil
			}
		}
		if e.IsSymlink() {
			if l := links.under(rel); l != "" {
				return digest.Digest{}, nil, fmt.Errorf("symlink %q under symlink %q", name, prefix+l), nil
			}
			if !symlinkStaysIn(stdpath.Dir(rel), e.Target) {
				return digest.Digest{}, nil, fmt.Errorf("symlink %q -> %q leaves %q", name, e.Target, dir), nil
			}
		}
		// ents are sorted by name, and so are members.
		if len(members) == 0 || members[len(members)-1] != e.Name {
			members = append(members, e.Name)
		}
		e.Name = path.Path(rel)
		if err := t.Set(e); err != nil {
			return digest.Digest{}, nil, nil, fmt.Errorf("set %q: %w", name, err)
		}
	}
	d, err = t.Build(ctx)
	if err != nil {
		return digest.Digest{}, nil, nil, err
	}
	return d, members, nil, nil
}

// pathsOverlap reports whether a and b are equal or one is under the other.
func pathsOverlap(a, b path.Path) bool {
	return a.HasPrefix(b) || b.HasPrefix(a)
}

// CommonDir returns the longest common directory of the slash-separated
// directories a and b, or "." if there is none.
func CommonDir(a, b string) string {
	for a != b {
		if len(a) > len(b) {
			a, b = b, a
		}
		// a is not longer than b.
		if strings.HasPrefix(b, a) && b[len(a)] == '/' {
			return a
		}
		a = stdpath.Dir(a)
		if a == "." || a == "/" {
			return "."
		}
	}
	return a
}

// inputRootDigestWithGroups computes the input root digest of c (without a
// blob store) using the subtrees of c.InputGroups in gc. spliced are the
// groups whose subtrees, or subtrees of whose subdirs (splicePartial), it
// used, or none if a group or the step's own inputs don't allow it, in
// which case the caller computes the digest from the flat inputs. It
// counts the reasons in s. A group whose entries are all entries of
// another group adds nothing to the tree and is dropped
// (dropSubsetGroups).
//
// If a group dir holds an own input that is not a member, the group is
// split (splitGroup): the members in the dirs from the group dir down to
// such inputs become own entries, and the other subdirs are spliced.
//
// A group whose dir is at or under that of one other group, and which has
// entries the other group doesn't have, is merged with the other group's
// entries under its dir into one subtree, and the other group is split
// around that dir (spliceUnits).
func (c *Cmd) inputRootDigestWithGroups(ctx context.Context, gc *InputGroupCache, s *groupStats) (d digest.Digest, spliced []InputGroup, mode spliceMode, err error) {
	if len(c.TreeInputs) > 0 || c.RemoteChroot() || len(c.RemoteInputs) > 0 || c.UseSystemInput {
		c.groupsNotUsed(ctx, s, "unsupported_cmd", "tree inputs, remote chroot, remote inputs or system inputs")
		return digest.Digest{}, nil, 0, nil
	}
	// cdir is the dir to which canonicalizeDir moves the entries under
	// WorkDir, or "" if it doesn't move them. The group dirs must not
	// overlap WorkDir or cdir, so it moves only own entries, and none of
	// them into a group dir.
	var cdir path.Path
	if c.CanonicalizeDir {
		if d := c.canonicalDir(); d != "" && d != c.WorkDir {
			cdir = d
		}
	}
	gts := make([]*groupSubtree, 0, len(c.InputGroups))
	for _, g := range c.InputGroups {
		gt, err := gc.subtree(ctx, c, g)
		if err != nil {
			return digest.Digest{}, nil, 0, err
		}
		if gt == nil {
			c.groupsNotUsed(ctx, s, "unusable_group", "group %s is unusable", g.Name)
			return digest.Digest{}, nil, 0, nil
		}

		if c.WorkDir.HasPrefix(gt.dir) {
			c.groupsNotUsed(ctx, s, "workdir_in_group", "workdir %s in group dir %s", c.WorkDir, gt.dir)
			return digest.Digest{}, nil, 0, nil
		}
		if cdir != "" && (gt.dir.HasPrefix(c.WorkDir) || pathsOverlap(gt.dir, cdir)) {
			c.groupsNotUsed(ctx, s, "canonicalize_dir", "group dir %s overlaps canonicalized workdir %s -> %s", gt.dir, c.WorkDir, cdir)
			return digest.Digest{}, nil, 0, nil
		}
		gts = append(gts, gt)
	}
	// A group whose entries are all in another group adds nothing to
	// the tree, so it is dropped. Groups are the groups used, and gts
	// their subtrees.
	groups, dropped, gts := gc.dropSubsetGroups(c.InputGroups, gts)
	units, overlap, reason, msg, err := gc.spliceUnits(ctx, c, gts, groups)
	if err != nil {
		return digest.Digest{}, nil, 0, err
	}
	if reason != "" {
		c.groupsNotUsed(ctx, s, reason, "%s", msg)
		return digest.Digest{}, nil, 0, nil
	}
	buf, err := c.inputTree(ctx)
	if err != nil {
		return digest.Digest{}, nil, 0, fmt.Errorf("failed to get input tree for %s: %w", c, err)
	}
	defer putEntriesBuf(buf)
	ents := *buf
	// Drop own entries that are entries of a unit, and collect, per
	// unit, the own entries in its dir (outside its holes) that aren't.
	kept := ents[:0]
	nonMembers := make([][]path.Path, len(units))
	for _, e := range ents {
		if n := string(e.Name); stdpath.Clean(n) != n {
			// may reach into a group dir via "..".
			c.groupsNotUsed(ctx, s, "unclean_input", "unclean input %s", e.Name)
			return digest.Digest{}, nil, 0, nil
		}
		if i := unitIndexAt(units, e.Name); i >= 0 {
			if _, ok := units[i].gt.names[e.Name]; ok {
				continue
			}
			nonMembers[i] = append(nonMembers[i], e.Name)
		}
		kept = append(kept, e)
	}
	subtrees, flat, spliced, splitMsg, split, err := gc.splitUnits(ctx, c, units, groups, nonMembers)
	if err != nil {
		return digest.Digest{}, nil, 0, err
	}
	if split {
		mode |= splicePartial
	}
	if len(spliced) == 0 {
		c.groupsNotUsed(ctx, s, "no_subtree", "no subtree left after splitting the groups")
		return digest.Digest{}, nil, 0, nil
	}
	if len(flat) > 0 {
		fents, err := c.HashFS.Entries(ctx, c.WorkspaceRoot, flat)
		if err != nil {
			return digest.Digest{}, nil, 0, fmt.Errorf("failed to get entries of split groups for %s: %w", c, err)
		}
		kept = mergeEntriesByName(kept, fents)
	}
	if cdir != "" {
		kept = c.canonicalizeEntries(cdir, kept)
	}
	if slices.ContainsFunc(kept, merkletree.Entry.IsSymlink) {
		reason, resolved := symlinkConflict(kept, subtrees)
		if reason != "" {
			c.groupsNotUsed(ctx, s, "symlink", "%s", reason)
			return digest.Digest{}, nil, 0, nil
		}
		if resolved {
			mode |= spliceSymlinkDir
		}
	}
	d, err = treeDigest(ctx, c.HashFS.DigestFunction(), subtrees, kept, nil)
	if err != nil {
		return digest.Digest{}, nil, 0, err
	}
	if len(dropped) > 0 {
		// verified per group like the spliced ones.
		spliced = append(spliced, dropped...)
		mode |= spliceSubset
		s.countReason("subset")
	}
	if overlap {
		mode |= spliceOverlap
		s.countReason("overlap_split")
	}
	if cdir != "" {
		mode |= spliceCanonicalized
	}
	if splitMsg != "" {
		c.groupSplit(ctx, s, splitMsg)
	}
	if slices.ContainsFunc(spliced, func(g InputGroup) bool { return g.Nested }) {
		s.countReason("nested")
	}
	return d, spliced, mode, nil
}

// spliceUnit is a subtree that inputRootDigestWithGroups splices, or
// splits around the own inputs in its dir that aren't its entries.
type spliceUnit struct {
	gt *groupSubtree
	// group is the index of the group (or the outer group of a merged
	// unit), and inner is the index of the merged inner group, or -1.
	group int
	inner int
	// holes are dirs strictly under gt.dir whose entries are in other
	// units, which a split skips.
	holes []path.Path
}

// splitUnits turns units into subtrees to splice and flat group paths to
// merge into the own entries, splitting any unit with non-member own
// inputs or holes. spliced are the groups that contributed a subtree, and
// split is true if any unit was split around non-member own inputs.
func (gc *InputGroupCache) splitUnits(ctx context.Context, c *Cmd, units []spliceUnit, groups []InputGroup, nonMembers [][]path.Path) (subtrees []merkletree.TreeEntry, flat []path.Path, spliced []InputGroup, splitMsg string, split bool, err error) {
	subtrees = make([]merkletree.TreeEntry, 0, len(units))
	usedGroup := make([]bool, len(groups))
	use := func(u spliceUnit) {
		usedGroup[u.group] = true
		if u.inner >= 0 {
			usedGroup[u.inner] = true
		}
	}
	for i, u := range units {
		gt := u.gt
		if len(nonMembers[i]) == 0 && len(u.holes) == 0 {
			subtrees = append(subtrees, merkletree.TreeEntry{Name: gt.dir, Digest: gt.digest})
			use(u)
			continue
		}
		subs, fl, err := gc.splitGroup(ctx, c, gt, nonMembers[i], u.holes)
		if err != nil {
			return nil, nil, nil, "", false, err
		}
		if len(nonMembers[i]) > 0 {
			if splitMsg == "" {
				splitMsg = fmt.Sprintf("group %s: input %s in group dir %s: %d subtrees, %d own paths", groups[u.group].Name, nonMembers[i][0], gt.dir, len(subs), len(fl))
			}
			split = true
		}
		flat = append(flat, fl...)
		if len(subs) > 0 {
			subtrees = append(subtrees, subs...)
			use(u)
		}
	}
	for i, used := range usedGroup {
		if used {
			spliced = append(spliced, groups[i])
		}
	}
	return subtrees, flat, spliced, splitMsg, split, nil
}

// spliceUnits returns the units to splice for the groups with subtrees
// gts, none of which has all entries of another (dropSubsetGroups). Each
// group whose dir is not at or under that of another group is a unit. A
// group whose dir is at or under that of one other group (outer) is merged
// with the entries of outer under its dir into one unit (mergedSubtree),
// and its dir is a hole in the unit of outer (or replaces outer if they
// share the same dir). overlap reports whether any pair was merged. If the
// groups can't be used, e.g. a group overlaps two others, it returns the
// reason and a message.
func (gc *InputGroupCache) spliceUnits(ctx context.Context, c *Cmd, gts []*groupSubtree, groups []InputGroup) (units []spliceUnit, overlap bool, reason, msg string, err error) {
	units = make([]spliceUnit, len(gts))
	for i, gt := range gts {
		units[i] = spliceUnit{gt: gt, group: i, inner: -1}
	}
	if len(gts) < 2 {
		return units, false, "", "", nil
	}
	outer := make([]int, len(gts))
	for i := range outer {
		outer[i] = -1
	}
	for i, gt := range gts {
		for j, o := range gts[:i] {
			if !pathsOverlap(o.dir, gt.dir) {
				continue
			}
			out, in := j, i
			if len(gt.dir) < len(o.dir) || (gt.dir == o.dir && len(gt.names) > len(o.names)) {
				out, in = i, j
			}
			// If a group is nested in one and has another nested
			// in it, the last one is nested in both.
			if outer[in] >= 0 {
				return nil, false, "overlapping_groups", fmt.Sprintf("group %s overlaps groups %s and %s", groups[in].Name, groups[outer[in]].Name, groups[out].Name), nil
			}
			outer[in] = out
		}
	}
	sameDir := false
	for in, out := range outer {
		if out < 0 {
			continue
		}
		overlap = true
		m, err := gc.mergedSubtree(ctx, c, gts[out], gts[in])
		if err != nil {
			return nil, false, "", "", err
		}
		if m == nil {
			return nil, false, "overlap_unusable", fmt.Sprintf("group %s can't be merged with group %s at %s", groups[in].Name, groups[out].Name, gts[in].dir), nil
		}
		if m.dir == gts[out].dir {
			units[out] = spliceUnit{gt: m, group: out, inner: in}
			units[in].gt = nil
			sameDir = true
			continue
		}
		units[out].holes = append(units[out].holes, m.dir)
		units[in] = spliceUnit{gt: m, group: out, inner: in}
	}
	if sameDir {
		units = slices.DeleteFunc(units, func(u spliceUnit) bool { return u.gt == nil })
	}
	return units, overlap, "", "", nil
}

// mergedSubtree returns the subtree of the dir of inner, which is at or
// under that of outer, with the entries of both groups under it, computed
// once per pair. It returns nil if it can't be used: outer has an entry at
// the dir, the entries can't be a subtree (buildSubtree), or gc holds too
// many names or pairs.
func (gc *InputGroupCache) mergedSubtree(ctx context.Context, c *Cmd, outer, inner *groupSubtree) (*groupSubtree, error) {
	k := subtreePair{outer: outer, inner: inner}
	mt, ok := loadOrStoreCapped(&gc.merged, k, &gc.pairs, maxGroupPairs, func() *groupTree { return &groupTree{} })
	if !ok {
		return nil, nil
	}
	if mt.done.Load() {
		return mt.st, nil
	}
	mt.mu.Lock()
	defer mt.mu.Unlock()
	if mt.done.Load() {
		return mt.st, nil
	}
	st, err := gc.newMergedSubtree(ctx, c, outer, inner)
	if err != nil {
		return nil, err
	}
	if st != nil && !addBudget(&gc.treeNames, int64(len(st.names)), maxGroupTreeNames) {
		st = nil
	}
	mt.st = st
	mt.done.Store(true)
	return st, nil
}

func (gc *InputGroupCache) newMergedSubtree(ctx context.Context, c *Cmd, outer, inner *groupSubtree) (*groupSubtree, error) {
	dir := inner.dir
	if _, ok := outer.names[dir]; ok {
		return nil, nil
	}
	lo, hi := memberRange(outer.members, dir)
	paths := make([]path.Path, 0, hi-lo+len(inner.members))
	paths = append(paths, outer.members[lo:hi]...)
	paths = append(paths, inner.members...)
	slices.Sort(paths)
	paths = slices.Compact(paths)
	if gc.treeNames.Load()+int64(len(paths)) > maxGroupTreeNames {
		return nil, nil
	}
	// each group has no symlink under another, but one of a group may
	// be under one of the other.
	d, members, unusable, err := buildSubtree(ctx, c, dir, paths)
	if err != nil || unusable != nil {
		return nil, err
	}
	return newGroupSubtree(dir, d, members), nil
}

// dropSubsetGroups splits groups and their subtrees gts into those used
// (live, liveGts) and those dropped because another subtree in gts has
// all their entries, which are in the tree with it. Of subtrees with the
// same entries, the first is used.
func (gc *InputGroupCache) dropSubsetGroups(groups []InputGroup, gts []*groupSubtree) (live, dropped []InputGroup, liveGts []*groupSubtree) {
	if len(gts) < 2 {
		return groups, nil, gts
	}
	for i, gt := range gts {
		drop := false
		for j, o := range gts {
			if i == j || len(o.names) < len(gt.names) || (len(o.names) == len(gt.names) && j > i) {
				continue
			}
			if gc.containsGroup(o, gt) {
				drop = true
				break
			}
		}
		if drop {
			if dropped == nil {
				live = slices.Clone(groups[:i])
				liveGts = slices.Clone(gts[:i])
			}
			dropped = append(dropped, groups[i])
			continue
		}
		if dropped != nil {
			live = append(live, groups[i])
			liveGts = append(liveGts, gt)
		}
	}
	if dropped == nil {
		return groups, nil, gts
	}
	return live, dropped, liveGts
}

// containsGroup reports whether outer has all entries of inner, memoized
// per pair (up to maxGroupPairs pairs).
func (gc *InputGroupCache) containsGroup(outer, inner *groupSubtree) bool {
	if outer == inner {
		// groups with the same key.
		return true
	}
	if len(inner.names) > len(outer.names) || !inner.dir.HasPrefix(outer.dir) {
		return false
	}
	k := subtreePair{outer: outer, inner: inner}
	if v, ok := gc.subsets.Load(k); ok {
		return v.(bool)
	}
	contains := true
	for _, n := range inner.members {
		if _, ok := outer.names[n]; !ok {
			contains = false
			break
		}
	}
	if addBudget(&gc.pairs, 1, maxGroupPairs) {
		if _, loaded := gc.subsets.LoadOrStore(k, contains); loaded {
			gc.pairs.Add(-1)
		}
	}
	return contains
}

// mergeEntriesByName returns the entries of kept, sorted by name, and
// ents, which have other names, in name order. The entries of kept keep
// their order, which decides between entries with the same name.
func mergeEntriesByName(kept, ents []merkletree.Entry) []merkletree.Entry {
	sortEntriesByName(ents)
	merged := make([]merkletree.Entry, 0, len(kept)+len(ents))
	i := 0
	for _, e := range ents {
		for i < len(kept) && kept[i].Name < e.Name {
			merged = append(merged, kept[i])
			i++
		}
		merged = append(merged, e)
	}
	return append(merged, kept[i:]...)
}

// memberRange returns the range of the sorted members that are under dir.
func memberRange(members []path.Path, dir path.Path) (lo, hi int) {
	prefix := string(dir) + "/"
	// "0" is the byte after "/".
	end := string(dir) + "0"
	lo, _ = slices.BinarySearch(members, path.Path(prefix))
	hi, _ = slices.BinarySearch(members[lo:], path.Path(end))
	return lo, lo + hi
}

// splitGroup splits the group of gt for the own entries nonMembers in its
// dir that aren't members, and around holes, dirs under its dir whose
// members are in other subtrees. The dirs from the group dir down to each
// non-member, and they themselves, and the dirs above each hole are
// split: their direct members are returned as own paths (flat), and their
// other subdirs, except holes, as subtrees, each with the members under
// it (subdirTree). No own entry is in such a subdir, so the input root is
// the same as with all group paths outside the holes as own entries. A
// subdir whose subtree can't be used is also returned as own paths.
func (gc *InputGroupCache) splitGroup(ctx context.Context, c *Cmd, gt *groupSubtree, nonMembers, holes []path.Path) (subs []merkletree.TreeEntry, flat []path.Path, err error) {
	split := make(map[path.Path]bool)
	mark := func(p path.Path) {
		for !split[p] {
			split[p] = true
			if p == gt.dir {
				break
			}
			p = p.Dir()
		}
	}
	for _, p := range nonMembers {
		mark(p)
	}
	for _, h := range holes {
		mark(h.Dir())
	}
	for _, d := range slices.Sorted(maps.Keys(split)) {
		lo, hi := memberRange(gt.members, d)
		for i := lo; i < hi; {
			m := gt.members[i]
			name, _, inSubdir := strings.Cut(string(m)[len(d)+1:], "/")
			if !inSubdir {
				flat = append(flat, m)
				i++
				continue
			}
			child := path.Path(string(d) + "/" + name)
			_, chi := memberRange(gt.members[i:hi], child)
			chi += i
			if slices.Contains(holes, child) {
				// in another subtree.
				i = chi
				continue
			}
			if !split[child] {
				dg, ok, err := gc.subdirTree(ctx, c, gt, child)
				if err != nil {
					return nil, nil, err
				}
				if ok {
					subs = append(subs, merkletree.TreeEntry{Name: child, Digest: dg})
				} else {
					flat = append(flat, gt.members[i:chi]...)
				}
			}
			i = chi
		}
	}
	return subs, flat, nil
}

// subdirTree returns the digest of the subtree of dir, a subdir of the
// group dir of gt, with the members under it, computed once per build.
// It returns false if the members can't be a subtree (buildSubtree), or
// gc holds too many names.
func (gc *InputGroupCache) subdirTree(ctx context.Context, c *Cmd, gt *groupSubtree, dir path.Path) (digest.Digest, bool, error) {
	s, ok := loadOrStoreCapped(&gt.subs, dir, &gc.treeNames, maxGroupTreeNames, func() *subdirDigest { return &subdirDigest{} })
	if !ok {
		return digest.Digest{}, false, nil
	}
	if s.done.Load() {
		return s.digest, !s.digest.IsZero(), nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done.Load() {
		return s.digest, !s.digest.IsZero(), nil
	}
	lo, hi := memberRange(gt.members, dir)
	d, _, _, err := buildSubtree(ctx, c, dir, gt.members[lo:hi])
	if err != nil {
		// not cached; with a canceled ctx, entries may be missing.
		return digest.Digest{}, false, err
	}
	s.digest = d
	s.done.Store(true)
	return d, !d.IsZero(), nil
}

// symlinkConflict returns why the own symlink entries in kept can't be
// used with the subtrees, or "" if they can. kept are the own entries,
// also the members of split groups, with the names they have in the tree,
// i.e. after canonicalizeDir. resolved reports whether the tree merges
// the entries under an own symlink into its target dir.
//
// Build merges the entries under a symlink into its target dir
// (resolveSymlinkDir) and visits the dirs in the order they were added to
// the tree, which differs with the subtrees. So no subtree may be at or
// under an own symlink, and no own entry with its name may be other than
// a symlink, such as the working dir: the tree would resolve the symlink
// or drop it, depending on the order of the two entries. Without entries
// under it, the symlink is a node like any other. With entries under it,
// its target dir must not overlap a subtree, and no own symlink may be at
// or above the target dir, which Build may move again, or under the
// target dir or the symlink, which the move would change or which Build
// may resolve before or after the move. Then Build moves only own
// entries, between dirs without symlinks, and the order doesn't matter.
func symlinkConflict(kept []merkletree.Entry, subtrees []merkletree.TreeEntry) (reason string, resolved bool) {
	names := slices.Clone(kept)
	// canonicalizeDir changes the order, and the order of entries with
	// the same name doesn't matter here.
	slices.SortFunc(names, func(a, b merkletree.Entry) int { return cmp.Compare(a.Name, b.Name) })
	var links []merkletree.Entry
	for _, e := range names {
		if e.IsSymlink() {
			links = append(links, e)
		}
	}
	for _, l := range links {
		for _, st := range subtrees {
			if st.Name.HasPrefix(l.Name) {
				return fmt.Sprintf("symlink input %s: subtree %s under it", l.Name, st.Name), false
			}
		}
		// The names with l.Name as prefix sort from l.Name up to
		// l.Name+"0", and "0" is the byte after "/".
		lo, _ := slices.BinarySearchFunc(names, l.Name, func(e merkletree.Entry, n path.Path) int { return cmp.Compare(e.Name, n) })
		end := l.Name + "0"
		var under path.Path
		for _, e := range names[lo:] {
			if e.Name >= end {
				break
			}
			if e.Name == l.Name {
				if !e.IsSymlink() {
					return fmt.Sprintf("symlink input %s: input with its name", l.Name), false
				}
				continue
			}
			if !e.Name.HasPrefix(l.Name) {
				continue
			}
			if e.IsSymlink() {
				return fmt.Sprintf("symlink input %s: symlink %s under it", l.Name, e.Name), false
			}
			under = e.Name
		}
		if under == "" {
			continue
		}
		resolved = true
		dir := l.Name.Dir()
		if !symlinkStaysIn(string(dir), l.Target) {
			return fmt.Sprintf("symlink input %s: input %s under it, target %q leaves the tree or is its root", l.Name, under, l.Target), false
		}
		real := path.Path(stdpath.Join(string(dir), l.Target))
		for _, st := range subtrees {
			if pathsOverlap(st.Name, real) {
				return fmt.Sprintf("symlink input %s: input %s under it, target %s overlaps subtree %s", l.Name, under, real, st.Name), false
			}
		}
		for _, e := range links {
			if pathsOverlap(real, e.Name) {
				return fmt.Sprintf("symlink input %s: input %s under it, target %s overlaps symlink %s", l.Name, under, real, e.Name), false
			}
		}
	}
	return "", resolved
}

// unitIndexAt returns the index of the unit in units whose dir p is at or
// under, and not at or under one of its holes, or -1.
func unitIndexAt(units []spliceUnit, p path.Path) int {
	for i, u := range units {
		if p.HasPrefix(u.gt.dir) && !slices.ContainsFunc(u.holes, p.HasPrefix) {
			return i
		}
	}
	return -1
}

// maxReasonLogs is the number of log lines per reason and use of a
// group cache.
const maxReasonLogs = 10

// groupsNotUsed counts in s why the groups of c are not used, by reason,
// and logs it for the first maxReasonLogs times per reason.
func (c *Cmd) groupsNotUsed(ctx context.Context, s *groupStats, reason, format string, args ...any) {
	if s.countReason(reason) <= maxReasonLogs {
		clog.Infof(ctx, "input groups not used for %s: %s: %s", c, reason, fmt.Sprintf(format, args...))
	}
}

// groupSplit counts in s a digest of c that split groups (msg tells the
// first), and logs it for the first maxReasonLogs times.
func (c *Cmd) groupSplit(ctx context.Context, s *groupStats, msg string) {
	if s.countReason("split") <= maxReasonLogs {
		clog.Infof(ctx, "input groups split for %s: %s", c, msg)
	}
}

// flattenInputGroups returns c's inputs with the group paths appended,
// without duplicates.
func (c *Cmd) flattenInputGroups() []path.Path {
	n := len(c.Inputs)
	for _, g := range c.InputGroups {
		n += len(g.Paths)
	}
	// the paths of the last group are only looked up.
	seen := make(map[path.Path]struct{}, n-len(c.InputGroups[len(c.InputGroups)-1].Paths))
	inputs := make([]path.Path, 0, n)
	add := func(ps []path.Path, last bool) {
		for _, p := range ps {
			if _, ok := seen[p]; ok {
				continue
			}
			if !last {
				seen[p] = struct{}{}
			}
			inputs = append(inputs, p)
		}
	}
	add(c.Inputs, false)
	for i, g := range c.InputGroups {
		add(g.Paths, i == len(c.InputGroups)-1)
	}
	return inputs
}
