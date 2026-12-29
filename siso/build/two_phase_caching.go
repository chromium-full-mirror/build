// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/o11y/trace"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/reapi/merkletree"
)

type twoPhaseCaching interface {
	// ComputeLookupKey computes two phase cache lookup key for the step.
	ComputeLookupKey(ctx context.Context, step *Step) (string, error)

	// Check checks two phase caching for the step using lookupKey.
	// return nil when cache hit and populated outputs.
	// return non-nil error otherwise.
	Check(ctx context.Context, lookupKey string, step *Step) error

	// Add adds two phase caching for the step with lookupKey.
	Add(ctx context.Context, lookupKey string, step *Step) error
}

// twoPhaseCacheExecError wraps a non-NotFound error returned by
// execRemoteCache during a two-phase cache lookup so runRemote can
// distinguish cache lookup or post-hit failures from normal 2PC misses.
type twoPhaseCacheExecError struct {
	err error
}

func (e twoPhaseCacheExecError) Error() string {
	return e.err.Error()
}

func (e twoPhaseCacheExecError) Unwrap() error {
	return e.err
}

// twoPhaseCachingLookup looks up step in the two phase cache. ok
// reports whether the caller should return err instead of running
// step: on a hit (err == nil), when the two phase cache is unsupported,
// or when ctx is done.
func (b *Builder) twoPhaseCachingLookup(ctx context.Context, step *Step) (ok bool, err error) {
	ctx, span := trace.NewSpan(ctx, "twophasecaching-lookup")
	defer span.Close(nil)
	step.setPhase(stepCacheCheck)
	// disable canonicalize dir to match input root with local
	// TODO: canonicalize dir in matchInputRoot.
	step.cmd.CanonicalizeDir = false

	err = b.twoPhaseCachingSema.Do(ctx, step.weight, func(ctx context.Context) error {
		lookupKey, err := b.twoPhaseCaching.ComputeLookupKey(ctx, step)
		if err != nil {
			return err
		}
		step.metrics.TwoPhaseCachingKey = lookupKey
		return b.twoPhaseCaching.Check(ctx, lookupKey, step)
	})
	if err == nil {
		return true, nil
	}
	if ctx.Err() != nil {
		return true, context.Cause(ctx)
	}
	if _, ok := errors.AsType[twoPhaseCacheExecError](err); ok {
		slog.WarnContext(ctx, "two phase cache", "err", err)
		return false, err
	}
	switch status.Code(err) {
	case codes.PermissionDenied, codes.Unimplemented:
		return true, fmt.Errorf("two phase cache unsupported: %w", err)
	}
	slog.WarnContext(ctx, "two phase cache", "err", err)
	if isLookupFailure(err) {
		return true, err
	}
	return false, err
}

type actionCacheMap interface {
	Add(context.Context, string, digest.Digest) error
	List(context.Context, string, int) iter.Seq2[*rpb.Action, error]
}

// dirTreesStepDef is a StepDef that can return reusable phony expansions of
// source files as persistent DirTreeInputs.
type dirTreesStepDef interface {
	ExpandedTriggerDirTrees(context.Context, *execute.DirTreeState) ([]path.Path, []execute.DirTreeInput)
}

func cloneForLookupKey(cmd *execute.Cmd) *execute.Cmd {
	pcmd := cmd.Clone()
	pcmd.TreeInputs = nil // preprocCmd populates TreeInputs in place
	pcmd.Pure = true      // not pure, but to make calculate digest.
	return pcmd
}

// lookupKeyWithDirTrees returns the lookup key of step computed from own inputs
// and persistent DirTrees. If dtc.BeginVerify requests verification, it also
// computes the key from ExpandedTriggerInputs; on a mismatch it reports it
// (turning DirTrees off) and returns the flat key. If another step broke dtc
// while this digest ran or waited, it returns the flat key without reporting
// another mismatch.
func lookupKeyWithDirTrees(ctx context.Context, dtc *execute.DirTreeState, step *Step, pcmd *execute.Cmd, own []path.Path, trees []execute.DirTreeInput) (string, error) {
	d, _, ok, err := pcmd.DigestWithDirTrees(ctx, own, trees, dtc, execute.DirTreeKey)
	if err := cmp.Or(err, ctx.Err()); err != nil {
		return "", err
	}
	var finish func(completed, matched bool)
	verify := false
	if ok && !dtc.Broken() {
		finish, verify, err = dtc.BeginVerify(ctx, execute.DirTreeKey, trees)
		if err != nil {
			return "", err
		}
		if !verify && !dtc.Broken() {
			return d.String(), nil
		}
	}
	completed, matched := false, false
	if finish != nil {
		defer func() { finish(completed, matched) }()
	}
	fcmd := cloneForLookupKey(step.cmd)
	fcmd.Inputs = step.def.ExpandedTriggerInputs(ctx)
	fd, err := fcmd.Digest(ctx, nil)
	if err := cmp.Or(err, ctx.Err()); err != nil {
		return "", err
	}
	if verify {
		completed = true
		matched = d == fd
		if !matched && !dtc.Broken() {
			dtc.ReportMismatch(ctx, execute.DirTreeKey, step.String(), trees, d, fd)
		}
	}
	return fd.String(), nil
}

type reapiTwoPhaseCaching struct {
	b              *Builder
	actionCacheMap actionCacheMap
}

func (rt reapiTwoPhaseCaching) ComputeLookupKey(ctx context.Context, step *Step) (string, error) {
	pcmd := cloneForLookupKey(step.cmd)
	if experiments.Enabled("expand-phony-trigger-inputs", "") {
		var dtc *execute.DirTreeState
		if rt.b != nil {
			dtc = rt.b.dirTrees
		}
		if dd, ok := step.def.(dirTreesStepDef); ok && dtc != nil && !dtc.Broken() {
			own, trees := dd.ExpandedTriggerDirTrees(ctx, dtc)
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if len(trees) == 0 {
				pcmd.Inputs = own
			} else {
				return lookupKeyWithDirTrees(ctx, dtc, step, pcmd, own, trees)
			}
		} else {
			pcmd.Inputs = step.def.ExpandedTriggerInputs(ctx)
		}
	} else {
		pcmd.Inputs = step.def.TriggerInputs(ctx)
	}
	d, err := pcmd.Digest(ctx, nil)
	if err != nil {
		return "", err
	}
	return d.String(), nil
}

func (rt reapiTwoPhaseCaching) Check(ctx context.Context, lookupKey string, step *Step) error {
	v1 := slog.Default().Enabled(ctx, slog.LevelDebug)
	v2 := v1 && slog.Default().Enabled(ctx, slog.LevelDebug-1)
	if v1 {
		slog.LogAttrs(ctx, slog.LevelDebug, "two phase cache lookup", slog.String("lookup", lookupKey))
	}
	ocmd := step.cmd
	started := time.Now()
	step.metrics.CacheStartTime = IntervalMetric(started.Sub(rt.b.start))
	defer func() {
		step.metrics.CacheTime = IntervalMetric(time.Since(started))
	}()

	commandDigest, err := step.cmd.CommandDigest(ctx, nil)
	if err != nil {
		slog.WarnContext(ctx, "failed to compute command digest", "err", err)
	}
	// RBE returns Order: newest / most recently added first.
	// The 2PC proposal (go/2-phase-caching-api-proposal) noted from ABFS
	// metrics that matching candidates are almost always found within
	// the first 10 candidates
	// TODO: adapt number of candidate by action
	// i.e. cheap action should be small, but heavy action could be large.
	const maxCandidates = 10
	nactions := 0
	for action, err := range rt.actionCacheMap.List(ctx, lookupKey, maxCandidates) {
		nactions++
		if err != nil {
			step.cmd = ocmd
			return fmt.Errorf("list actions: %w", err)
		}
		if nactions > maxCandidates {
			slog.WarnContext(ctx, "too many two phase cache candidates", "lookup", lookupKey, "count", nactions)
			return fmt.Errorf("cache not found. too many candidates %d for %s", nactions, lookupKey)
		}
		collectInputs := v2
		inputs, nInputs, outputs, err := rt.matchActionInputs(ctx, step, action, commandDigest, collectInputs)
		if err != nil {
			slog.InfoContext(ctx, "mismatch action", "action", action, "err", err)
			continue
		}
		step.cmd = ocmd.Clone()
		actionDigest, err := blob.DigestProtoMessage(rt.b.hashFS.DigestFunction(), action)
		if v1 {
			slog.LogAttrs(ctx, slog.LevelDebug, "match action",
				slog.Any("action", action),
				slog.Any("digest", actionDigest),
				slog.Any("err", err))
		}
		if err != nil {
			slog.WarnContext(ctx, "failed to marshal matched action", "err", err)
			step.cmd = ocmd
			continue
		}
		step.cmd.SetActionDigest(actionDigest)
		if collectInputs {
			step.cmd.Inputs = inputs
			step.matchedInputs = 0
			step.hasMatchedInputs = false
		} else {
			step.cmd.Inputs = nil
			step.matchedInputs = nInputs
			step.hasMatchedInputs = true
		}
		// if outputs returned matchAction is nil, it means
		// it matches by digest, so no need to modify step.cmd outputs
		if outputs != nil {
			step.cmd.Outputs = outputs.files
			step.cmd.OutputDirs = outputs.dirs
			step.cmd.InitOutputs()
		}
		if v2 {
			slog.LogAttrs(ctx, slog.LevelDebug-1, "two phase cache inputs", slog.Any("inputs", step.cmd.Inputs))
			slog.LogAttrs(ctx, slog.LevelDebug-1, "two phase cache outputs", slog.Any("outputs", step.cmd.Outputs))
		}
		step.cmd.Pure = true
		err = rt.b.execRemoteCache(ctx, step)
		if isLookupFailure(err) {
			step.cmd = ocmd
			return err
		}
		if err != nil {
			step.cmd = ocmd
			step.matchedInputs = 0
			step.hasMatchedInputs = false
			if status.Code(err) != codes.NotFound {
				step.metrics.TwoPhaseCachingActions = nactions
				return twoPhaseCacheExecError{err: err}
			}
			// cache miss
			slog.WarnContext(ctx, "cache miss", "err", err)
			continue
		}
		// cache hit
		if v1 {
			slog.LogAttrs(ctx, slog.LevelDebug, "cache hit in two phase caching")
		}
		step.metrics.TwoPhaseCachingActions = nactions
		step.metrics.TwoPhaseCacheHit = true
		return nil
	}
	step.cmd = ocmd
	step.matchedInputs = 0
	step.hasMatchedInputs = false
	step.metrics.TwoPhaseCachingActions = nactions
	return fmt.Errorf("cache miss %d for %s", nactions, lookupKey)
}

// matchActionInputs checks whether action matches step. When collectInputs is
// false, it verifies the input root and returns only the input count without
// materializing the input path slice.
func (rt reapiTwoPhaseCaching) matchActionInputs(ctx context.Context, step *Step, action *rpb.Action, localDigest digest.Digest, collectInputs bool) (inputs []path.Path, nInputs int, outputs *matchedOutputs, retErr error) {
	ctx, span := trace.NewSpan(ctx, "twophasecaching-match-action")
	defer span.Close(nil)
	if !slices.Equal(action.GetSalt(), step.cmd.ActionSalt) {
		return nil, 0, nil, fmt.Errorf("salt mismatch")
	}
	cmdDigest := digest.FromProto(action.GetCommandDigest())
	if cmdDigest != localDigest {
		cmd := &rpb.Command{}
		err := rt.b.reapiclient.Proto(ctx, cmdDigest, cmd)
		if err != nil {
			return nil, 0, nil, fmt.Errorf("failed to fetch command for %s: %w", cmdDigest, err)
		}
		// The uploaded Command applies RemoteCommand and RemoteWrapper
		// to the local command line, so compare with the step's Command.
		local, err := step.cmd.Command(ctx)
		if err != nil {
			return nil, 0, nil, err
		}
		if !slices.Equal(local.GetArguments(), cmd.GetArguments()) {
			return nil, 0, nil, fmt.Errorf("arguments mismatch with %s", cmdDigest)
		}
		if !path.New(local.GetWorkingDirectory()).Equal(path.New(cmd.GetWorkingDirectory())) {
			return nil, 0, nil, fmt.Errorf("working_dir mismatch %q != %q", local.GetWorkingDirectory(), cmd.GetWorkingDirectory())
		}
		if !slices.EqualFunc(local.GetEnvironmentVariables(), cmd.GetEnvironmentVariables(), func(a, b *rpb.Command_EnvironmentVariable) bool {
			return a.GetName() == b.GetName() && a.GetValue() == b.GetValue()
		}) {
			return nil, 0, nil, fmt.Errorf("environment_variables mismatch with %s", cmdDigest)
		}

		appendResolved := func(dst, rawOutputs []string) ([]string, error) {
			for _, output := range rawOutputs {
				resolved, err := resolveCommandOutput(rt.b.path, output)
				if err != nil {
					return nil, err
				}
				dst = append(dst, resolved)
			}
			return dst, nil
		}
		var cmdFiles, cmdDirs []string
		if cmdFiles, err = appendResolved(cmdFiles, cmd.GetOutputFiles()); err != nil { //nolint:staticcheck // existing deprecation
			return nil, 0, nil, fmt.Errorf("outputs mismatch with %s: %w", cmdDigest, err)
		}
		if cmdDirs, err = appendResolved(cmdDirs, cmd.GetOutputDirectories()); err != nil { //nolint:staticcheck // existing deprecation
			return nil, 0, nil, fmt.Errorf("outputs mismatch with %s: %w", cmdDigest, err)
		}
		// output_paths doesn't tell files from directories.
		if cmdFiles, err = appendResolved(cmdFiles, cmd.GetOutputPaths()); err != nil {
			return nil, 0, nil, fmt.Errorf("outputs mismatch with %s: %w", cmdDigest, err)
		}
		var outDir path.Path
		if rt.b.graph != nil {
			outDir, _ = rt.b.buildOutDir()
		} else if base := path.New(rt.b.path.BaseDir); base != "." {
			outDir = base
		}
		outputs, err = matchOutputs(step.cmd, outDir, cmdFiles, cmdDirs)
		if err != nil {
			return nil, 0, nil, fmt.Errorf("outputs mismatch with %s: %w", cmdDigest, err)
		}
	}

	// check input root
	inputRootDigest := digest.FromProto(action.GetInputRootDigest())
	inputs, nInputs, err := rt.matchInputRootWalk(ctx, inputRootDigest, collectInputs)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("input_root mismatch with %s: %w", inputRootDigest, err)
	}
	return inputs, nInputs, outputs, nil
}

type matchPathNode struct {
	parent int32
	name   string
}

type matchDirState struct {
	cur     hashfs.DirCursor
	idxNode *execute.DirIndexNode
	pathIdx int32
	skip    bool
}

const maxPooledMatchPathNodes = 1 << 12

var matchPathNodesPool = sync.Pool{
	New: func() any {
		s := make([]matchPathNode, 0, 64)
		return &s
	},
}

func isValidNodeName(name string) bool {
	if name == "" || name == "." || name == ".." || strings.IndexByte(name, '/') >= 0 {
		return false
	}
	if os.PathSeparator != '/' && strings.IndexByte(name, os.PathSeparator) >= 0 {
		return false
	}
	return true
}

func joinCleanRel(dname, name string) string {
	if isValidNodeName(name) {
		if dname == "" {
			return name
		}
		if dname != "." && dname[len(dname)-1] != '/' && (os.PathSeparator == '/' || strings.IndexByte(dname, os.PathSeparator) < 0) {
			return dname + "/" + name
		}
	}
	return filepath.ToSlash(filepath.Join(dname, name))
}

func buildDirPath(nodes []matchPathNode, idx int32) string {
	if idx < 0 {
		return ""
	}
	if nodes[idx].parent < 0 {
		return joinCleanRel("", nodes[idx].name)
	}
	var stackBuf [16]string
	parts := stackBuf[:0]
	for i := idx; i >= 0; i = nodes[i].parent {
		parts = append(parts, nodes[i].name)
	}
	slices.Reverse(parts)
	clean := true
	total := len(parts) - 1
	for _, p := range parts {
		if !isValidNodeName(p) {
			clean = false
			break
		}
		total += len(p)
	}
	if clean {
		var b strings.Builder
		b.Grow(total)
		for i, p := range parts {
			if i > 0 {
				b.WriteByte('/')
			}
			b.WriteString(p)
		}
		return b.String()
	}
	cur := ""
	for _, p := range parts {
		cur = joinCleanRel(cur, p)
	}
	return cur
}

// matchedOutputs are the outputs of a step after a two phase cache hit.
type matchedOutputs struct {
	files, dirs []path.Path
}

// resolveCommandOutput resolves a cached Command output path relative to bp's
// BaseDir and ensures it is a relative slash path strictly inside
// WorkspaceRoot (rejecting empty paths, ".", backslashes, NUL bytes, absolute
// paths, and ".." escapes).
func resolveCommandOutput(bp *Path, raw string) (string, error) {
	if raw == "" || strings.ContainsAny(raw, "\\\x00") || strings.HasPrefix(raw, "/") || path.Path(raw).IsAbs() || filepath.IsAbs(raw) {
		return "", fmt.Errorf("invalid output path %q", raw)
	}
	rel, err := bp.FromRelative(raw)
	if err != nil {
		return "", fmt.Errorf("invalid output path %q: %w", raw, err)
	}
	p := path.New(rel)
	if p == "" || p == "." || p.IsAbs() || !filepath.IsLocal(string(p)) {
		return "", fmt.Errorf("output path %q escapes workspace", raw)
	}
	return string(p), nil
}

// matchOutputs returns the files and directories of cmd, in their order,
// each followed by the cached Command's other outputs of that kind. An
// output in cmdFiles that cmd declares as a directory stays a directory.
// It compares cleaned paths, fails if the cached Command lacks an output or
// the depfile of cmd, and rejects extra outputs (not already declared by cmd)
// that are empty, ".", absolute, contain backslashes/NUL, escape the workspace,
// or do not lie strictly inside outDir (an empty or "." outDir disables extra
// outputs, e.g. for in-tree builds with no separate output directory).
func matchOutputs(cmd *execute.Cmd, outDir path.Path, cmdFiles, cmdDirs []string) (*matchedOutputs, error) {
	outDir = path.New(string(outDir))
	if outDir == "." || outDir.IsAbs() || !filepath.IsLocal(string(outDir)) {
		outDir = ""
	}
	inCmd := make(map[path.Path]bool, len(cmdFiles)+len(cmdDirs))
	for _, out := range slices.Concat(cmdFiles, cmdDirs) {
		inCmd[path.New(out)] = true
	}
	seen := make(map[path.Path]bool, len(inCmd))
	for _, out := range slices.Concat(cmd.Outputs, cmd.OutputDirs, []path.Path{cmd.Depfile}) {
		if out == "" {
			continue
		}
		p := path.New(string(out))
		if !inCmd[p] {
			return nil, fmt.Errorf("missing output %q", out)
		}
		seen[p] = true
	}
	appendNew := func(outputs []path.Path, cmdOutputs []string) ([]path.Path, error) {
		for _, out := range cmdOutputs {
			if out == "" || strings.ContainsAny(out, "\\\x00") {
				return nil, fmt.Errorf("invalid output path %q", out)
			}
			p := path.New(out)
			if seen[p] {
				continue
			}
			if p == "" || p == "." || p.IsAbs() || !filepath.IsLocal(string(p)) {
				return nil, fmt.Errorf("output path %q escapes workspace", out)
			}
			if outDir == "" {
				return nil, fmt.Errorf("extra output path %q is not allowed without a separate output dir", out)
			}
			if p == outDir || !p.HasPrefix(outDir) {
				return nil, fmt.Errorf("output path %q is outside output dir %q", out, outDir)
			}
			seen[p] = true
			outputs = append(outputs, p)
		}
		return outputs, nil
	}
	m := &matchedOutputs{}
	for _, out := range cmd.Outputs {
		m.files = append(m.files, path.New(string(out)))
	}
	for _, out := range cmd.OutputDirs {
		m.dirs = append(m.dirs, path.New(string(out)))
	}
	var err error
	m.files, err = appendNew(m.files, cmdFiles)
	if err != nil {
		return nil, err
	}
	m.dirs, err = appendNew(m.dirs, cmdDirs)
	if err != nil {
		return nil, err
	}
	return m, nil
}

type skippedSubtree struct {
	path   string
	digest digest.Digest
	count  int
}

// matchInputRootWalk checks inputRootDigest against HashFS. When collectInputs
// is false (slog.LevelDebug-1 / -v=2 passes true) and DirTreeIndex is active, it skips non-root
// subtrees matching an indexed (path, digest). If a walk skips any subtree and
// DirTreeState breaks mid-walk, it re-walks once without skipping. When
// ShouldVerify selects the root, it verifies only the skipped subtrees against
// live HashFS (avoiding false mismatches from concurrent mutations to
// unskipped outputs) and re-walks the full root if any skipped subtree
// disagrees.
func (rt reapiTwoPhaseCaching) matchInputRootWalk(ctx context.Context, inputRootDigest digest.Digest, collectInputs bool) ([]path.Path, int, error) {
	ctx, span := trace.NewSpan(ctx, "twophasecaching-match-input-root")
	defer span.Close(nil)

	var dirIdx *execute.DirTreeIndex
	if !collectInputs && rt.b.dirTrees != nil && !rt.b.dirTrees.Broken() {
		dirIdx = rt.b.dirTrees.DirIndex()
	}
	verify := dirIdx != nil && dirIdx.ShouldVerify(inputRootDigest)
	inputs, n, skips, skippedInputs, skipped, localErr, err := rt.matchInputRootWalkOnce(ctx, inputRootDigest, "", hashfs.DirCursor{}, collectInputs, dirIdx, verify)
	if dirIdx == nil {
		return inputs, n, err
	}
	if skips > 0 && (err == nil || localErr) {
		if rt.b.dirTrees.Broken() {
			skips, skippedInputs = 0, 0
			inputs, n, _, _, _, _, err = rt.matchInputRootWalkOnce(ctx, inputRootDigest, "", hashfs.DirCursor{}, collectInputs, nil, false)
		} else if verify {
			mismatch, casErr := rt.verifySkippedSubtrees(ctx, inputRootDigest, dirIdx, skipped)
			if casErr != nil {
				inputs, n, err = nil, 0, casErr
			} else if mismatch {
				inputs, n, _, _, _, _, err = rt.matchInputRootWalkOnce(ctx, inputRootDigest, "", hashfs.DirCursor{}, collectInputs, nil, false)
			}
		}
	}
	dirIdx.RecordWalk(skips, skippedInputs)
	return inputs, n, err
}

func (rt reapiTwoPhaseCaching) verifySkippedSubtrees(ctx context.Context, inputRootDigest digest.Digest, dirIdx *execute.DirTreeIndex, skipped []skippedSubtree) (mismatch bool, casErr error) {
	totalWant := 0
	for _, st := range skipped {
		wn, localErr, werr := rt.verifyOneSkippedSubtree(ctx, st)
		if werr != nil && !localErr {
			return false, werr
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if werr != nil || wn != st.count {
			dirIdx.RecordVerify(ctx, inputRootDigest, st.count, nil, wn, werr)
			return true, nil
		}
		totalWant += st.count
	}
	dirIdx.RecordVerify(ctx, inputRootDigest, totalWant, nil, totalWant, nil)
	return false, nil
}

func (rt reapiTwoPhaseCaching) verifyOneSkippedSubtree(ctx context.Context, st skippedSubtree) (int, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	root := rt.b.path.WorkspaceRoot
	fulldir := string(path.JoinRoot(root, path.Path(st.path)))
	cur, ok := rt.b.hashFS.LookupDirCursor(ctx, fulldir)
	if !ok {
		p := path.Path(st.path)
		ents, err := rt.b.hashFS.Entries(ctx, root, []path.Path{p})
		if err != nil {
			return 0, true, fmt.Errorf("entries: %w", err)
		}
		if len(ents) != 1 || ents[0].Name != p {
			return 0, true, fmt.Errorf("missing skipped dir %q locally", st.path)
		}
		ent := ents[0]
		if !ent.Data.IsZero() {
			return 0, true, fmt.Errorf("mismatch skipped dir %q: local digest:%s want:dir", st.path, ent.Data.Digest())
		}
		if ent.Target != "" {
			fsys := rt.b.hashFS.FileSystem(ctx, root)
			fi, err := fsys.StatIfExists(string(ent.Name))
			if err != nil {
				return 0, true, fmt.Errorf("mismatch skipped dir %q: bad symlink %q: %v", st.path, ent.Target, err)
			}
			if !fi.IsDir() {
				return 0, true, fmt.Errorf("mismatch skipped dir %q: local symlink:%q want:dir", st.path, ent.Target)
			}
		} else {
			cur, _ = rt.b.hashFS.LookupDirCursor(ctx, fulldir)
		}
	}
	_, wn, _, _, _, localErr, werr := rt.matchInputRootWalkOnce(ctx, st.digest, st.path, cur, false, nil, false)
	return wn, localErr, werr
}

func (rt reapiTwoPhaseCaching) matchInputRootWalkOnce(ctx context.Context, rootDigest digest.Digest, startPath string, startCur hashfs.DirCursor, collectInputs bool, dirIdx *execute.DirTreeIndex, collectSkipped bool) ([]path.Path, int, int64, int64, []skippedSubtree, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, 0, 0, nil, false, err
	}

	root := rt.b.path.WorkspaceRoot
	if startPath == "" {
		rootFull := string(path.JoinRoot(root, ""))
		startCur, _ = rt.b.hashFS.LookupDirCursor(ctx, rootFull)
	}
	symlinksOK := symlinkRootOK(root)

	nodesPtr := matchPathNodesPool.Get().(*[]matchPathNode)
	nodes := (*nodesPtr)[:0]
	defer func() {
		if cap(nodes) <= maxPooledMatchPathNodes {
			clear(nodes[:cap(nodes)])
			*nodesPtr = nodes[:0]
			matchPathNodesPool.Put(nodesPtr)
		}
	}()

	startIdx := int32(-1)
	if startPath != "" {
		for seg := range strings.SplitSeq(startPath, "/") {
			idx := int32(len(nodes))
			nodes = append(nodes, matchPathNode{parent: startIdx, name: seg})
			startIdx = idx
		}
	}

	var loose, emptyDirs []path.Path
	var nInputs int
	var skips, skippedInputs int64
	var skipped []skippedSubtree
	var localErr bool
	// slow holds the indices of the nodes of a directory that the
	// cursor didn't match. WalkTreeSkip calls the callback for one
	// directory at a time.
	var slow []int
	v2 := slog.Default().Enabled(ctx, slog.LevelDebug-1)

	// wholeDir checks all the nodes of dir, the directory at
	// nodes[pathIdx], which has no DirCursor, with HashFS.Entries.
	wholeDir := func(pathIdx int32, dir *reapi.Dir, childStates []matchDirState, curIdxNode *execute.DirIndexNode) error {
		ndirs := dir.NumDirectories()
		dname := buildDirPath(nodes, pathIdx)
		matched, err := rt.matchDirEntries(ctx, dname, dir, nil, collectInputs, &loose, v2)
		if err != nil {
			localErr = true
			return err
		}
		if !collectInputs {
			nInputs += matched
		}
		if ndirs > 0 {
			// HashFS.Entries may have recorded the directory just now.
			fulldir := string(path.JoinRoot(root, path.Path(dname)))
			cur, _ := rt.b.hashFS.LookupDirCursor(ctx, fulldir)
			for i := range ndirs {
				name, h, sd := dir.DirectoryWithHash(i)
				childIdx := curIdxNode.Child(name)
				if count, ok := childIdx.Match(sd); ok {
					nInputs += count
					skips++
					skippedInputs += int64(count)
					if collectSkipped {
						skipped = append(skipped, skippedSubtree{path: joinCleanRel(dname, name), digest: sd, count: count})
					}
					childStates[i] = matchDirState{skip: true}
					continue
				}
				var childCur hashfs.DirCursor
				if cur.Valid() {
					childCur, _ = cur.ChildDir(name, h)
				}
				idx := int32(len(nodes))
				nodes = append(nodes, matchPathNode{parent: pathIdx, name: name})
				childStates[i] = matchDirState{cur: childCur, idxNode: childIdx, pathIdx: idx}
			}
		}
		if v2 {
			slog.LogAttrs(ctx, slog.LevelDebug-1, "walkdir dir match",
				slog.String("dir", dname))
		}
		return nil
	}

	rootState := matchDirState{cur: startCur, pathIdx: startIdx}
	var shouldSkip func(matchDirState) bool
	if dirIdx != nil {
		rootState.idxNode = dirIdx.Root()
		shouldSkip = func(s matchDirState) bool { return s.skip }
	}
	err := reapi.WalkTreeSkip(ctx, rt.b.reapiclient, rootDigest, rootState, shouldSkip, func(state matchDirState, _ digest.Digest, dir *reapi.Dir, childStates []matchDirState) error {
		if v2 {
			slog.LogAttrs(ctx, slog.LevelDebug-1, "walkdir dir",
				slog.String("dir", buildDirPath(nodes, state.pathIdx)),
				slog.Any("value", dir))
		}
		if dir.IsEmpty() {
			// An empty directory is an input by itself. WalkTreeSkip visits
			// a directory only after its parent's callback succeeded,
			// and that callback verified that it exists locally as a
			// directory. The root has no parent and is not an input.
			if state.pathIdx >= 0 {
				if collectInputs {
					emptyDirs = append(emptyDirs, path.Path(buildDirPath(nodes, state.pathIdx)))
				} else {
					nInputs++
				}
			}
			return nil
		}
		if !state.cur.Valid() {
			return wholeDir(state.pathIdx, dir, childStates, state.idxNode)
		}

		// Check each node with the cursor, and the nodes that it
		// doesn't match (cold entries, pending digests, symlinks to
		// directories, symlinks that may escape the root, or
		// mismatches) with HashFS.Entries. A directory matches if each
		// of its nodes does, so this gives the same result as checking
		// them all with HashFS.Entries, except that it rejects a
		// malformed directory with contradicting nodes of the same
		// name, which is a cache miss. Unsorted or duplicate names of
		// the same kind fall back to wholeDir so duplicate validation
		// sees the full directory.
		nfiles, ndirs, nsymlinks := dir.NumFiles(), dir.NumDirectories(), dir.NumSymlinks()
		savedNodes := len(nodes)
		savedSkipped := len(skipped)
		dname := ""
		haveDname := false
		slow = slow[:0]
		var prevFile string
		for i := range nfiles {
			name, h, dg, isExec := dir.FileWithHash(i)
			if i > 0 && name <= prevFile {
				nodes = nodes[:savedNodes]
				skipped = skipped[:savedSkipped]
				return wholeDir(state.pathIdx, dir, childStates, state.idxNode)
			}
			prevFile = name
			if !state.cur.MatchFile(name, h, dg, isExec) {
				slow = append(slow, i)
			}
		}
		nslowFiles := len(slow)
		var pendingSkips, pendingSkippedInputs int
		var prevDir string
		for i := range ndirs {
			name, h, sd := dir.DirectoryWithHash(i)
			if i > 0 && name <= prevDir {
				nodes = nodes[:savedNodes]
				skipped = skipped[:savedSkipped]
				return wholeDir(state.pathIdx, dir, childStates, state.idxNode)
			}
			prevDir = name
			childIdx := state.idxNode.Child(name)
			if count, ok := childIdx.Match(sd); ok {
				if nsymlinks > 0 || nslowFiles > 0 {
					if _, ok := state.cur.ChildDir(name, h); !ok {
						slow = append(slow, nfiles+i)
					}
				}
				if collectSkipped {
					if !haveDname {
						dname, haveDname = buildDirPath(nodes, state.pathIdx), true
					}
					skipped = append(skipped, skippedSubtree{path: joinCleanRel(dname, name), digest: sd, count: count})
				}
				pendingSkips++
				pendingSkippedInputs += count
				childStates[i] = matchDirState{skip: true}
				continue
			}
			childCur, ok := state.cur.ChildDir(name, h)
			if !ok {
				slow = append(slow, nfiles+i)
			}
			idx := int32(len(nodes))
			nodes = append(nodes, matchPathNode{parent: state.pathIdx, name: name})
			childStates[i] = matchDirState{cur: childCur, idxNode: childIdx, pathIdx: idx}
		}
		nslowDirs := len(slow) - nslowFiles
		if nsymlinks > 0 {
			depth := -1
			if symlinksOK {
				depth = cleanDepth(nodes, state.pathIdx)
			}
			var prevSymlink string
			for i := range nsymlinks {
				name, h, target := dir.SymlinkWithHash(i)
				if i > 0 && name <= prevSymlink {
					nodes = nodes[:savedNodes]
					skipped = skipped[:savedSkipped]
					return wholeDir(state.pathIdx, dir, childStates, state.idxNode)
				}
				prevSymlink = name
				if depth < 0 || !symlinkStaysBelow(depth, target) || !state.cur.MatchSymlink(name, h, target) {
					slow = append(slow, nfiles+ndirs+i)
				}
			}
		}
		if len(slow) > 0 {
			if !haveDname {
				dname, haveDname = buildDirPath(nodes, state.pathIdx), true
			}
			if _, err := rt.matchDirEntries(ctx, dname, dir, slow, false, nil, v2); err != nil {
				skipped = skipped[:savedSkipped]
				localErr = true
				return err
			}
			// HashFS.Entries may have recorded a subdirectory just now.
			for _, j := range slow[nslowFiles : nslowFiles+nslowDirs] {
				i := j - nfiles
				if childStates[i].skip {
					continue
				}
				name, h, _ := dir.DirectoryWithHash(i)
				childStates[i].cur, _ = state.cur.ChildDir(name, h)
			}
		}
		if collectInputs {
			// The files, then the symlinks, as matchDirEntries
			// collects them.
			if nfiles+nsymlinks > 0 {
				if !haveDname {
					dname, haveDname = buildDirPath(nodes, state.pathIdx), true
				}
				for i := range nfiles {
					name, _, _ := dir.File(i)
					loose = append(loose, path.Path(joinCleanRel(dname, name)))
				}
				for i := range nsymlinks {
					name, _ := dir.Symlink(i)
					loose = append(loose, path.Path(joinCleanRel(dname, name)))
				}
			}
		} else {
			nInputs += nfiles + nsymlinks + pendingSkippedInputs
			skips += int64(pendingSkips)
			skippedInputs += int64(pendingSkippedInputs)
		}
		if v2 {
			if !haveDname {
				dname = buildDirPath(nodes, state.pathIdx)
			}
			slog.LogAttrs(ctx, slog.LevelDebug-1, "walkdir dir match",
				slog.String("dir", dname))
		}
		return nil
	})
	if err != nil {
		return nil, 0, skips, skippedInputs, skipped, localErr, err
	}
	if !collectInputs {
		return nil, nInputs, skips, skippedInputs, skipped, false, nil
	}
	slices.Sort(emptyDirs)
	inputs := append(loose, slices.Compact(emptyDirs)...)
	return inputs, len(inputs), 0, 0, nil, false, nil
}

// cleanDepth returns the number of directories from the root to the
// directory at nodes[idx], or -1 if a name on the way is not a clean base
// name, so its path has another depth.
func cleanDepth(nodes []matchPathNode, idx int32) int {
	depth := 0
	for i := idx; i >= 0; i = nodes[i].parent {
		if !isValidNodeName(nodes[i].name) {
			return -1
		}
		depth++
	}
	return depth
}

// symlinkRootOK reports whether symlinkStaysBelow can tell for root
// whether HashFS.Entries resolves a symlink as escaping root: root must
// be a clean absolute slash path.
func symlinkRootOK(root string) bool {
	return runtime.GOOS != "windows" && len(root) > 1 && root[0] == '/' && root[1] != '/' && string(path.New(root)) == root
}

// symlinkStaysBelow reports whether target, the target of a symlink in a
// directory depth levels below the root, is a relative path that stays
// below the root at each step and ends below it. HashFS.Entries returns
// such a symlink as it is, and resolves the others that escape the root.
func symlinkStaysBelow(depth int, target string) bool {
	return !path.Path(target).IsAbs() && path.SymlinkStaysBelow(depth, target)
}

// matchDirEntries checks nodes of dir, the directory at dname, with
// HashFS.Entries: the nodes at the indices in idx (files, then
// directories, then symlinks), or all of them if idx is empty. It returns
// the number of files and symlinks, and appends their paths to *loose if
// collectInputs is true.
func (rt reapiTwoPhaseCaching) matchDirEntries(ctx context.Context, dname string, dir *reapi.Dir, idx []int, collectInputs bool, loose *[]path.Path, v2 bool) (int, error) {
	nfiles, ndirs := dir.NumFiles(), dir.NumDirectories()
	total := len(idx)
	if total == 0 {
		total = nfiles + ndirs + dir.NumSymlinks()
	}
	names := make([]path.Path, 0, total)
	m := make(map[path.Path]merkletree.Entry, total)
	add := func(i int) error {
		var ent merkletree.Entry
		var name, kind string
		switch {
		case i < nfiles:
			var dg digest.Digest
			name, dg, ent.IsExecutable = dir.File(i)
			ent.Data = blob.NewData(nil, dg)
			kind = "file"
		case i < nfiles+ndirs:
			name, _ = dir.Directory(i - nfiles)
			kind = "directory"
		default:
			name, ent.Target = dir.Symlink(i - nfiles - ndirs)
			kind = "symlink"
		}
		if !isValidNodeName(name) {
			return fmt.Errorf("invalid %s name %q in %q", kind, name, dname)
		}
		p := path.Path(joinCleanRel(dname, name))
		if _, dup := m[p]; dup {
			return fmt.Errorf("duplicate entry %q in %q", name, dname)
		}
		ent.Name = p
		names = append(names, p)
		m[p] = ent
		return nil
	}
	if len(idx) == 0 {
		for i := range total {
			if err := add(i); err != nil {
				return 0, err
			}
		}
	} else {
		for _, i := range idx {
			if err := add(i); err != nil {
				return 0, err
			}
		}
	}
	if v2 {
		slog.LogAttrs(ctx, slog.LevelDebug-1, "walkdir check", slog.Any("names", names))
	}
	// entries from workspace root to get symlink correctly.
	ents, err := rt.b.hashFS.Entries(ctx, rt.b.path.WorkspaceRoot, names)
	if err != nil {
		return 0, fmt.Errorf("entries: %w", err)
	}
	if v2 {
		slog.LogAttrs(ctx, slog.LevelDebug-1, "walkdir entries", slog.Int("count", len(ents)))
	}
	if len(ents) != len(names) {
		return 0, fmt.Errorf("missing some entries locally in %q (local:%d, expected:%d)", dname, len(ents), len(names))
	}
	matched := 0
	for _, ent := range ents {
		e, ok := m[ent.Name]
		if !ok {
			return 0, fmt.Errorf("missing %q in %q", ent.Name, dname)
		}
		if !e.Data.IsZero() {
			// want file
			if ent.Data.Digest() != e.Data.Digest() {
				return 0, fmt.Errorf("mismatch %q in %q: digest local:%s != want:%s", ent.Name, dname, ent.Data.Digest(), e.Data.Digest())
			}
			if ent.IsExecutable != e.IsExecutable {
				return 0, fmt.Errorf("mismatch %q in %q: is_executable local:%t != want:%t", ent.Name, dname, ent.IsExecutable, e.IsExecutable)
			}
			if collectInputs {
				*loose = append(*loose, e.Name)
			}
			matched++
			continue
		}
		if e.Target != "" {
			// want symlink
			if ent.Target != e.Target {
				return 0, fmt.Errorf("mismatch %q in %q: target local:%q != want:%q", ent.Name, dname, ent.Target, e.Target)
			}
			if collectInputs {
				*loose = append(*loose, e.Name)
			}
			matched++
			continue
		}
		// want dir
		if !ent.Data.IsZero() {
			return 0, fmt.Errorf("mismatch %q in %q: local digest:%s want:dir", ent.Name, dname, ent.Data.Digest())
		}
		if ent.Target != "" {
			fsys := rt.b.hashFS.FileSystem(ctx, rt.b.path.WorkspaceRoot)
			fi, err := fsys.StatIfExists(string(ent.Name))
			if err != nil {
				return 0, fmt.Errorf("mismatch %q in %q: bad symlink %q: %v", ent.Name, dname, ent.Target, err)
			}
			if !fi.IsDir() {
				return 0, fmt.Errorf("mismatch %q in %q: local symlink:%q want:dir", ent.Name, dname, ent.Target)
			}
			// match if this is symlink to directory.
		}
	}
	return matched, nil
}

func (rt reapiTwoPhaseCaching) Add(ctx context.Context, lookupKey string, step *Step) error {
	ctx, span := trace.NewSpan(ctx, "twophasecaching-add-action-in-cache")
	defer span.Close(nil)
	// associate action to lookupKey.
	slog.InfoContext(ctx, "two phase cache add", "lookup", lookupKey, "action", step.cmd.ActionDigest())
	return rt.actionCacheMap.Add(ctx, lookupKey, step.cmd.ActionDigest())
}
