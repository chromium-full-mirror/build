// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	log "github.com/golang/glog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/o11y/clog"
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

	err = b.twoPhaseCachingSema.Do(ctx, func(ctx context.Context) error {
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
	switch status.Code(err) {
	case codes.PermissionDenied, codes.Unimplemented:
		return true, fmt.Errorf("two phase cache unsupported: %w", err)
	}
	clog.Warningf(ctx, "two phase cache: %v", err)
	return false, err
}

type actionCacheMap interface {
	Add(context.Context, string, digest.Digest) error
	List(context.Context, string, int) iter.Seq2[*rpb.Action, error]
}

// inputGroupsStepDef is a StepDef that can return large phony expansions
// as input groups (see execute.InputGroup).
type inputGroupsStepDef interface {
	ExpandedTriggerInputGroups(context.Context) ([]path.Path, []execute.InputGroup)
}

// disableInputGroups (SISO_DISABLE_INPUT_GROUPS) turns off input groups
// for the two-phase cache lookup key.
var disableInputGroups = os.Getenv("SISO_DISABLE_INPUT_GROUPS") != ""

func cloneForLookupKey(cmd *execute.Cmd) *execute.Cmd {
	pcmd := cmd.Clone()
	pcmd.TreeInputs = nil // preprocCmd populates TreeInputs in place
	pcmd.Pure = true      // not pure, but to make calculate digest.
	return pcmd
}

// lookupKeyWithGroups returns the lookup key of step computed with pcmd's
// input groups. If gc.ShouldVerifyKey says so, it also computes the key
// from ExpandedTriggerInputs; on a mismatch it reports it, which turns
// input groups off, and returns that key.
func lookupKeyWithGroups(ctx context.Context, gc *execute.InputGroupCache, step *Step, pcmd *execute.Cmd) (string, error) {
	d, err := pcmd.Digest(ctx, nil)
	if err != nil {
		return "", err
	}
	// HashFS may leave out entries whose digests a canceled ctx stopped.
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !gc.ShouldVerifyKey(pcmd.SplicedInputGroups()) {
		return d.String(), nil
	}
	fcmd := cloneForLookupKey(step.cmd)
	fcmd.Inputs = step.def.ExpandedTriggerInputs(ctx)
	fd, err := fcmd.Digest(ctx, nil)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if d != fd {
		gc.ReportMismatch(ctx, step.String(), pcmd.InputGroups, d.String(), fd.String())
		return fd.String(), nil
	}
	return d.String(), nil
}

type reapiTwoPhaseCaching struct {
	b              *Builder
	actionCacheMap actionCacheMap
}

func (rt reapiTwoPhaseCaching) ComputeLookupKey(ctx context.Context, step *Step) (string, error) {
	pcmd := cloneForLookupKey(step.cmd)
	if experiments.Enabled("expand-phony-trigger-inputs", "") {
		gd, ok := step.def.(inputGroupsStepDef)
		var gc *execute.InputGroupCache
		if rt.b != nil {
			gc = rt.b.inputGroups
		}
		if ok && gc != nil && !gc.Broken() {
			own, groups := gd.ExpandedTriggerInputGroups(ctx)
			switch {
			case len(groups) == 0:
				pcmd.Inputs = own
			case gc.SkipUnusable(groups):
				pcmd.Inputs = step.def.ExpandedTriggerInputs(ctx)
			default:
				pcmd.Inputs, pcmd.InputGroups, pcmd.InputGroupCache = own, groups, gc
				return lookupKeyWithGroups(ctx, gc, step, pcmd)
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
	if log.V(1) {
		clog.Infof(ctx, "two phase cache: lookup=%s", lookupKey)
	}
	ocmd := step.cmd
	started := time.Now()
	step.metrics.CacheStartTime = IntervalMetric(started.Sub(rt.b.start))
	defer func() {
		step.metrics.CacheTime = IntervalMetric(time.Since(started))
	}()

	commandDigest, err := step.cmd.CommandDigest(ctx, nil)
	if err != nil {
		clog.Warningf(ctx, "failed to compute command digest: %v", err)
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
			clog.Warningf(ctx, "too many candidates in %q: %d", lookupKey, nactions)
			return fmt.Errorf("cache not found. too many candidates %d for %s", nactions, lookupKey)
		}
		collectInputs := bool(log.V(2))
		inputs, nInputs, outputs, err := rt.matchActionInputs(ctx, step, action, commandDigest, collectInputs)
		if err != nil {
			clog.Infof(ctx, "mismatch action %s: %v", action, err)
			continue
		}
		step.cmd = ocmd.Clone()
		actionMsg, err := blob.FromProtoMessage(rt.b.hashFS.DigestFunction(), action)
		if log.V(1) {
			clog.Infof(ctx, "match action %s => %s: %v", action, actionMsg, err)
		}
		if err != nil {
			clog.Warningf(ctx, "failed to marshal matched action: %v", err)
			step.cmd = ocmd
			continue
		}
		step.cmd.SetActionDigest(actionMsg.Digest())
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
		if log.V(2) {
			clog.Infof(ctx, "inputs %q", step.cmd.Inputs)
			clog.Infof(ctx, "outputs %q", step.cmd.Outputs)
		}
		step.cmd.Pure = true
		err = rt.b.execRemoteCache(ctx, step)
		if err != nil {
			// cache miss
			clog.Warningf(ctx, "cache miss: %v", err)
			step.cmd = ocmd
			step.matchedInputs = 0
			step.hasMatchedInputs = false
			continue
		}
		// cache hit
		if log.V(1) {
			clog.Infof(ctx, "cache hit in two phase caching")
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

		var cmdFiles, cmdDirs []string
		for _, output := range cmd.GetOutputFiles() { //nolint:staticcheck // existing deprecation
			cmdFiles = append(cmdFiles, rt.b.path.MaybeFromRelative(ctx, output))
		}
		for _, output := range cmd.GetOutputDirectories() { //nolint:staticcheck // existing deprecation
			cmdDirs = append(cmdDirs, rt.b.path.MaybeFromRelative(ctx, output))
		}
		// output_paths doesn't tell files from directories.
		for _, output := range cmd.GetOutputPaths() {
			cmdFiles = append(cmdFiles, rt.b.path.MaybeFromRelative(ctx, output))
		}
		outputs, err = matchOutputs(step.cmd, cmdFiles, cmdDirs)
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
	pathIdx int32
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

// matchOutputs returns the files and directories of cmd, in their order,
// each followed by the cached Command's other outputs of that kind. An
// output in cmdFiles that cmd declares as a directory stays a directory.
// It compares cleaned paths, and fails if the cached Command lacks an
// output or the depfile of cmd.
func matchOutputs(cmd *execute.Cmd, cmdFiles, cmdDirs []string) (*matchedOutputs, error) {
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
	appendNew := func(outputs []path.Path, cmdOutputs []string) []path.Path {
		for _, out := range cmdOutputs {
			p := path.New(out)
			if !seen[p] {
				seen[p] = true
				outputs = append(outputs, p)
			}
		}
		return outputs
	}
	m := &matchedOutputs{}
	for _, out := range cmd.Outputs {
		m.files = append(m.files, path.New(string(out)))
	}
	for _, out := range cmd.OutputDirs {
		m.dirs = append(m.dirs, path.New(string(out)))
	}
	m.files = appendNew(m.files, cmdFiles)
	m.dirs = appendNew(m.dirs, cmdDirs)
	return m, nil
}

func (rt reapiTwoPhaseCaching) matchInputRootWalk(ctx context.Context, inputRootDigest digest.Digest, collectInputs bool) ([]path.Path, int, error) {
	ctx, span := trace.NewSpan(ctx, "twophasecaching-match-input-root")
	defer span.Close(nil)

	rootFull := string(path.JoinRoot(rt.b.path.WorkspaceRoot, ""))
	rootCur, _ := rt.b.hashFS.LookupDirCursor(ctx, rootFull)

	nodesPtr := matchPathNodesPool.Get().(*[]matchPathNode)
	nodes := (*nodesPtr)[:0]
	defer func() {
		if cap(nodes) <= maxPooledMatchPathNodes {
			clear(nodes[:cap(nodes)])
			*nodesPtr = nodes[:0]
			matchPathNodesPool.Put(nodesPtr)
		}
	}()

	var loose, emptyDirs []path.Path
	var nInputs int

	err := reapi.WalkTree(ctx, rt.b.reapiclient, inputRootDigest, matchDirState{cur: rootCur, pathIdx: -1}, func(state matchDirState, _ digest.Digest, dir *reapi.Dir, childStates []matchDirState) error {
		if log.V(2) {
			clog.Infof(ctx, "walkdir dir %q: %v", buildDirPath(nodes, state.pathIdx), dir)
		}
		if dir.IsEmpty() {
			// An empty directory is an input by itself. WalkTree visits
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
		nfiles := dir.NumFiles()
		ndirs := dir.NumDirectories()
		savedNodes := len(nodes)
		fastOK := state.cur.Valid() && dir.NumSymlinks() == 0
		if fastOK {
			var prevFile string
			for i := range nfiles {
				name, h, dg, isExec := dir.FileWithHash(i)
				if i > 0 && name <= prevFile {
					fastOK = false
					break
				}
				prevFile = name
				if !state.cur.MatchFile(name, h, dg, isExec) {
					fastOK = false
					break
				}
			}
		}
		if fastOK {
			var prevDir string
			for i := range ndirs {
				name, h, _ := dir.DirectoryWithHash(i)
				if i > 0 && name <= prevDir {
					fastOK = false
					break
				}
				prevDir = name
				childCur, ok := state.cur.ChildDir(name, h)
				if !ok {
					fastOK = false
					break
				}
				idx := int32(len(nodes))
				nodes = append(nodes, matchPathNode{parent: state.pathIdx, name: name})
				childStates[i] = matchDirState{cur: childCur, pathIdx: idx}
			}
		}
		if fastOK {
			if collectInputs {
				if nfiles > 0 {
					dname := buildDirPath(nodes, state.pathIdx)
					for i := range nfiles {
						name, _, _ := dir.File(i)
						loose = append(loose, path.Path(joinCleanRel(dname, name)))
					}
				}
			} else {
				nInputs += nfiles
			}
			if log.V(2) {
				clog.Infof(ctx, "walkdir dir %q: match", buildDirPath(nodes, state.pathIdx))
			}
			return nil
		}

		// Fallback to HashFS.Entries for cold entries, pending digests, symlinks,
		// symlink-to-directory nodes, or genuine mismatches.
		nodes = nodes[:savedNodes]
		dname := buildDirPath(nodes, state.pathIdx)
		matched, err := rt.matchDirEntries(ctx, dname, dir, collectInputs, &loose)
		if err != nil {
			return err
		}
		if !collectInputs {
			nInputs += matched
		}
		if ndirs > 0 {
			cur := state.cur
			if !cur.Valid() {
				fulldir := string(path.JoinRoot(rt.b.path.WorkspaceRoot, path.Path(dname)))
				cur, _ = rt.b.hashFS.LookupDirCursor(ctx, fulldir)
			}
			for i := range ndirs {
				name, h, _ := dir.DirectoryWithHash(i)
				var childCur hashfs.DirCursor
				if cur.Valid() {
					childCur, _ = cur.ChildDir(name, h)
				}
				idx := int32(len(nodes))
				nodes = append(nodes, matchPathNode{parent: state.pathIdx, name: name})
				childStates[i] = matchDirState{cur: childCur, pathIdx: idx}
			}
		}
		if log.V(2) {
			clog.Infof(ctx, "walkdir dir %q: match", dname)
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	if !collectInputs {
		return nil, nInputs, nil
	}
	slices.Sort(emptyDirs)
	inputs := append(loose, slices.Compact(emptyDirs)...)
	return inputs, len(inputs), nil
}

func (rt reapiTwoPhaseCaching) matchDirEntries(ctx context.Context, dname string, dir *reapi.Dir, collectInputs bool, loose *[]path.Path) (int, error) {
	nfiles, ndirs, nsymlinks := dir.NumFiles(), dir.NumDirectories(), dir.NumSymlinks()
	total := nfiles + ndirs + nsymlinks
	names := make([]path.Path, 0, total)
	m := make(map[path.Path]merkletree.Entry, total)
	for j := range nfiles {
		name, dg, isExecutable := dir.File(j)
		if !isValidNodeName(name) {
			return 0, fmt.Errorf("invalid file name %q in %q", name, dname)
		}
		p := path.Path(joinCleanRel(dname, name))
		if _, dup := m[p]; dup {
			return 0, fmt.Errorf("duplicate entry %q in %q", name, dname)
		}
		names = append(names, p)
		m[p] = merkletree.Entry{
			Name:         p,
			Data:         blob.NewData(nil, dg),
			IsExecutable: isExecutable,
		}
	}
	for j := range ndirs {
		name, _ := dir.Directory(j)
		if !isValidNodeName(name) {
			return 0, fmt.Errorf("invalid directory name %q in %q", name, dname)
		}
		p := path.Path(joinCleanRel(dname, name))
		if _, dup := m[p]; dup {
			return 0, fmt.Errorf("duplicate entry %q in %q", name, dname)
		}
		names = append(names, p)
		m[p] = merkletree.Entry{
			Name: p,
		}
	}
	for j := range nsymlinks {
		name, target := dir.Symlink(j)
		if !isValidNodeName(name) {
			return 0, fmt.Errorf("invalid symlink name %q in %q", name, dname)
		}
		p := path.Path(joinCleanRel(dname, name))
		if _, dup := m[p]; dup {
			return 0, fmt.Errorf("duplicate entry %q in %q", name, dname)
		}
		names = append(names, p)
		m[p] = merkletree.Entry{
			Name:   p,
			Target: target,
		}
	}
	if log.V(2) {
		clog.Infof(ctx, "walkdir check %q", names)
	}
	// entries from workspace root to get symlink correctly.
	ents, err := rt.b.hashFS.Entries(ctx, rt.b.path.WorkspaceRoot, names)
	if err != nil {
		return 0, fmt.Errorf("entries: %w", err)
	}
	if log.V(2) {
		clog.Infof(ctx, "walkdir entries %v", len(ents))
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
	clog.Infof(ctx, "two phase cache: add lookup=%s action=%s", lookupKey, step.cmd.ActionDigest())
	return rt.actionCacheMap.Add(ctx, lookupKey, step.cmd.ActionDigest())
}
