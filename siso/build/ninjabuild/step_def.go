// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjabuild

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"iter"
	"log/slog"
	"maps"
	stdpath "path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/o11y/trace"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/toolsupport/cmdutil"
	"go.chromium.org/build/siso/toolsupport/makeutil"
	"go.chromium.org/build/siso/toolsupport/ninjautil"
	"go.chromium.org/build/siso/toolsupport/shutil"
)

// StepDef is a ninja build step definition.
type StepDef struct {
	id   string
	edge *ninjautil.Edge
	next build.StepDef

	shellOnce sync.Once
	needShell bool

	// command caches the evaluated command binding while the step
	// runs, between HoldCommand and ReleaseCommand. nil otherwise, so
	// the command isn't kept for finished steps.
	command atomic.Pointer[commandCache]

	ruleReady bool
	rule      StepRule
	pure      bool

	// from depfile/depslog, parsed once under depsOnce so concurrent
	// callers (inputMtime, step.Inputs) share a single depfile read.
	depsOnce sync.Once
	deps     iter.Seq[path.Path] // workspace relative
	deperr   error

	envfile string // for ninja -t msvc -e <envfile> --

	globals *globals
}

// commandCache is the evaluated command binding of a step and, lazily,
// its split args.
type commandCache struct {
	cmdOnce sync.Once
	cmdline string

	splitOnce sync.Once
	args      []string
	splitErr  error
}

// HoldCommand makes the step evaluate its command binding at most once
// until ReleaseCommand is called. Without it, every Binding("command")
// re-evaluates the binding and Args and usesShell split it again.
func (s *StepDef) HoldCommand() {
	s.command.CompareAndSwap(nil, &commandCache{})
}

// ReleaseCommand drops the command cached since HoldCommand.
func (s *StepDef) ReleaseCommand() {
	s.command.Store(nil)
}

// ReleaseBindings drops the underlying ninja edge's per-build bindings once
// the step has completed and its rule metadata has been cached on edgeRule.
func (s *StepDef) ReleaseBindings() {
	if s.edge == nil || s.edge.IsPhony() {
		return
	}
	if s.globals != nil {
		s.globals.bindingsReleased.Store(true)
	}
	s.edge.ReleaseBindings()
}

// cmdline returns the command binding of the step.
func (s *StepDef) cmdline() string {
	c := s.command.Load()
	if c == nil {
		return s.edge.Binding("command")
	}
	return c.cmdlineOf(s)
}

// cmdlineOf returns the command binding of s, evaluated once for c.
func (c *commandCache) cmdlineOf(s *StepDef) string {
	c.cmdOnce.Do(func() {
		c.cmdline = s.edge.Binding("command")
	})
	return c.cmdline
}

// splitCmdline returns the command line split by shutil.Split. The
// returned args must not be modified.
func (s *StepDef) splitCmdline() ([]string, string, error) {
	c := s.command.Load()
	if c == nil {
		cmdline := s.edge.Binding("command")
		args, err := shutil.Split(cmdline)
		return args, cmdline, err
	}
	cmdline := c.cmdlineOf(s)
	c.splitOnce.Do(func() {
		c.args, c.splitErr = shutil.Split(cmdline)
	})
	return c.args, cmdline, c.splitErr
}

type edgeRuleHolder struct {
	mu       sync.Mutex
	edgeRule *edgeRule
}

func (h *edgeRuleHolder) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.edgeRule = nil
}

func (h *edgeRuleHolder) set(er *edgeRule) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.edgeRule = er
}

func (h *edgeRuleHolder) get() *edgeRule {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.edgeRule
}

type edgeRule struct {
	edge *ninjautil.Edge

	mu          sync.Mutex
	ruleChecked bool
	// replace, accumulate, solibs are valid once ruleChecked.
	// replace and accumulate are StepConfig's Replace and Accumulate;
	// solibs caches edge.Binding("solibs") so downstream steps do not read
	// edge bindings after the upstream step releases them.
	replace, accumulate bool
	solibs              string
}

// ensure ensures edgeRule checks pure/replace/accumulate of siso rule for the edge.
// siso rule might not be checked for the edge when it was skipped.
func (er *edgeRule) ensure(ctx context.Context, globals *globals) (gotRule bool, rule StepRule, pure bool) {
	er.mu.Lock()
	defer er.mu.Unlock()
	if er.ruleChecked {
		return false, StepRule{}, false
	}
	er.ruleChecked = true
	rule, pure = globals.stepConfig.Lookup(ctx, globals.path, er.edge)
	solibs := er.edge.Binding("solibs")
	if !pure && solibs == "" {
		// remove edgeRule for all outputs of the edge from edgeRules
		// for non-pure and no solibs step.
		for _, output := range er.edge.Outputs() {
			globals.edgeRules[output.ID()].reset()
		}
		return true, rule, false
	}
	er.replace = rule.Replace
	er.accumulate = rule.Accumulate
	er.solibs = solibs
	return true, rule, true
}

func (g *Graph) newStepDef(ctx context.Context, edge *ninjautil.Edge, next build.StepDef) *StepDef {
	id := uuid.New().String()
	stepDef := &StepDef{
		id:      id,
		edge:    edge,
		next:    next,
		globals: g.globals,
	}
	if !edge.IsPhony() {
		// always sets edgeRule.
		// it will check siso_rule later.
		er := &edgeRule{
			edge: edge,
		}
		globals := g.globals
		v1 := slog.Default().Enabled(ctx, slog.LevelDebug)
		for _, out := range edge.Outputs() {
			globals.edgeRules[out.ID()].set(er)
			if v1 {
				outPath := globals.targetPath(out)
				slog.LogAttrs(ctx, slog.LevelDebug, "add edgeRule", slog.String("out", string(outPath)), slog.String("from", "newStepDef"))
			}
		}
	}
	return stepDef
}

// EnsureRule ensures siso rule for StepDef when it needs to run.
// It may not be called when skipped.
func (s *StepDef) EnsureRule(ctx context.Context) {
	if s.ruleReady {
		return
	}
	s.ruleReady = true
	if s.edge.IsPhony() {
		return
	}
	outputs := s.edge.Outputs()
	if len(outputs) == 0 {
		return
	}
	// *edgeRule is stored in newStepDef for all outputs of the edge.
	er := s.globals.edgeRules[outputs[0].ID()].get()
	if er == nil {
		// *edgeRule was removed by er.ensure by other output of the edge?
		outPath := s.globals.targetPath(outputs[0])
		slog.WarnContext(ctx, "edgeRule not found", "out", outPath, "pure", s.pure)
		return
	}
	var gotRule bool
	gotRule, s.rule, s.pure = er.ensure(ctx, s.globals)
	if !gotRule {
		s.rule, s.pure = s.globals.stepConfig.Lookup(ctx, s.globals.path, s.edge)
		if slog.Default().Enabled(ctx, slog.LevelDebug) {
			slog.LogAttrs(ctx, slog.LevelDebug, "ensure rule", slog.Bool("pure", s.pure))
		}
	}
}

// String returns step id.
func (s *StepDef) String() string {
	if s == nil {
		return ""
	}
	return s.id
}

// Next returns next step def.
func (s *StepDef) Next() build.StepDef {
	if s == nil {
		return nil
	}
	if s.next == nil {
		return nil
	}
	return s.next
}

// RuleName returns rule name of the step.
func (s *StepDef) RuleName() string {
	return s.rule.Name
}

// ActionName returns action name of the step.
func (s *StepDef) ActionName() string {
	return s.edge.RuleName()
}

// Returns if we need to use the hermetic global shell because
// the command line is too complicated to exec directly.
func (s *StepDef) usesShell() bool {
	s.shellOnce.Do(func() {
		if s.edge == nil {
			return
		}
		if runtime.GOOS == "windows" {
			// hermetic shells are not supported on windows currently.
			s.needShell = false
		} else {
			_, _, err := s.splitCmdline()
			s.needShell = err != nil
		}
	})
	return s.needShell
}

// Adds the inputs for the global shell to inputs and returns the modified slice.
// Seen is optional, if provided, it will be used to deduplicate paths. Otherwise,
// an n^2 deduplication will be used.
func (s *StepDef) addShellInputs(inputs []path.Path, seen map[path.Path]bool) []path.Path {
	if s.usesShell() {
		for _, in := range s.globals.shellInputs {
			if seen != nil {
				if !seen[in] {
					seen[in] = true
					inputs = append(inputs, in)
				}
			} else if !slices.Contains(inputs, in) {
				inputs = append(inputs, in)
			}
		}
	}
	return inputs
}

// Args returns command line arguments of the step.
func (s *StepDef) Args(ctx context.Context) []string {
	args := s.stepArgs()
	if len(args) > 3 && args[0] == "ninja" && args[1] == "-t" && args[2] == "msvc" {
		flagSet := flag.NewFlagSet("ninja-msvc", flag.ContinueOnError)
		tool := "msvc"
		flagSet.StringVar(&tool, "t", tool, "ninja tool name")
		flagSet.StringVar(&s.envfile, "e", s.envfile, "load environment block from ENVFILE as environment")
		// -o FILE and -p PREFIX is not used?
		err := flagSet.Parse(args[1:])
		if err != nil {
			slog.WarnContext(ctx, "failed to parse ninja flags", "step", s, "args", args, "err", err)
			return args
		}
		if tool != "msvc" {
			return args
		}
		if slog.Default().Enabled(ctx, slog.LevelDebug) {
			slog.LogAttrs(ctx, slog.LevelDebug, "ninja msvc envfile", slog.String("step", s.String()), slog.String("envfile", s.envfile))
		}
		return flagSet.Args()
	}
	return args
}

func (s *StepDef) stepArgs() []string {
	if s.edge == nil {
		return nil
	}
	if runtime.GOOS == "windows" {
		cmdline := s.cmdline()
		args, err := cmdutil.Split(cmdline) //nolint:staticcheck // SA4023: cmdutil.Split can return nil on windows.
		if err != nil {                     //nolint:staticcheck // SA4023: cmdutil.Split can return nil on windows.
			return []string{"cmd.exe", "/C", cmdline}
		}
		return args
	}
	args, cmdline, err := s.splitCmdline()
	if err != nil {
		shell := "/bin/sh"
		if s.globals.shellCmd != "" {
			shell = s.globals.shellCmd
		}
		res := make([]string, 0, len(s.globals.shellArgs)+3)
		res = append(res, shell)
		res = append(res, s.globals.shellArgs...)
		res = append(res, "-c", cmdline)
		return res
	}
	// args may be cached. callers may modify the returned args.
	return slices.Clone(args)
}

// IsPhony returns whether the step if phony or not.
func (s *StepDef) IsPhony() bool {
	return s.edge.IsPhony()
}

// CmdHash returns command hash of the step.
func (s *StepDef) CmdHash() []byte {
	var shellArgs []string
	if s.usesShell() {
		shellArgs = s.globals.shellArgs
	}
	return s.edge.CmdHash(shellArgs)
}

// Binding returns a binding of the step.
//
// Ninja bindings are explained in https://ninja-build.org/manual.html#ref_rule:~:text=bindings
// StepDef may overwrites Ninja bindings. e.g. deps, restat.
// StepDef also has custom bindings. e.g. remote_wrapper, remote_command.
func (s *StepDef) Binding(name string) string {
	switch name {
	case "command":
		return s.cmdline()
	case "deps":
		if s.rule.Deps == "none" {
			return ""
		}
		if s.rule.Deps == "depfile" && s.edge.Binding("depfile") == "" {
			return ""
		}
		if s.rule.Deps != "" {
			return s.rule.Deps
		}
		return s.edge.Binding(name)
	case "remote_wrapper":
		return s.rule.RemoteWrapper
	case "remote_command":
		return s.rule.RemoteCommand
	case "canonicalize_dir":
		if s.rule.CanonicalizeDir == nil {
			return ""
		}
		if *s.rule.CanonicalizeDir {
			return "true"
		}
		return "false"
	case "envfile":
		return s.envfile
	case "gn_target":
		return s.globals.gnTargets[s.edge].String()

	case "strict_remote":
		if s.rule.StrictRemote {
			return "true"
		}
		return ""
	case "use_remote_exec_wrapper":
		if s.rule.UseRemoteExecWrapper {
			return "true"
		}
		return ""
	case "use_system_input":
		if s.rule.UseSystemInput {
			return "true"
		}
		return ""
	case "ignore_extra_input_pattern":
		return s.rule.IgnoreExtraInputPattern
	case "ignore_extra_output_pattern":
		return s.rule.IgnoreExtraOutputPattern
	case "restat":
		if s.rule.Restat {
			return "true"
		}
		return s.edge.Binding(name)
	case "restat_content":
		if s.rule.RestatContent != nil {
			if *s.rule.RestatContent {
				return "true"
			}
			return "false"
		}
		switch s.edge.Binding(name) {
		case "":
			return ""
		case "false", "0":
			return "false"
		default:
			return "true"
		}
	case "impure":
		if s.rule.Impure {
			return "true"
		}
		return ""
	case "sandbox_disabled":
		if s.rule.SandboxDisabled {
			return "true"
		}
		return s.edge.Binding(name)
	case "cache_disabled":
		if s.rule.CacheDisabled {
			return "true"
		}
		return s.edge.Binding(name)
	case "timeout":
		return s.rule.Timeout
	case "exec_timeout":
		return s.rule.ExecTimeout
	case "pool":
		pool := s.edge.Pool()
		return pool.Name()

	case "debug":
		if s.rule.Debug {
			return "true"
		}
		return ""
	}
	return s.edge.Binding(name)
}

// Depfile returns workspace relative depfile path or empty if not set.
func (s *StepDef) Depfile(ctx context.Context) path.Path {
	depfile := s.edge.UnescapedBinding("depfile")
	if depfile == "" {
		return ""
	}
	return path.New(s.globals.path.MaybeFromRelative(ctx, depfile))
}

// Rspfile returns workspace relative rspfile path or empty if not set.
func (s *StepDef) Rspfile(ctx context.Context) path.Path {
	rspfile := s.edge.UnescapedBinding("rspfile")
	if rspfile == "" {
		return ""
	}
	return path.New(s.globals.path.MaybeFromRelative(ctx, rspfile))
}

func edgeSolibs(edge *ninjautil.Edge) iter.Seq[string] {
	return splitSolibs(edge.Binding("solibs"))
}

func splitSolibs(solibsStr string) iter.Seq[string] {
	return func(yield func(string) bool) {
		if solibsStr == "" {
			return
		}
		for in := range strings.SplitSeq(solibsStr, " ") {
			in = strings.TrimSpace(in)
			if in == "" {
				continue
			}
			if !yield(in) {
				return
			}
		}
	}
}

// Inputs returns inputs of the step.
func (s *StepDef) Inputs(ctx context.Context) []path.Path {
	ctx, span := trace.NewSpan(ctx, "stepdef-inputs")
	defer span.Close(nil)

	seen := make(map[path.Path]bool)
	var targets []path.Path
	globals := s.globals
	for _, in := range s.edge.Inputs() {
		p := globals.targetPath(in)
		if seen[p] {
			continue
		}
		seen[p] = true
		targets = append(targets, p)
	}
	for p := range edgeSolibs(s.edge) {
		if s.rule.Debug {
			slog.InfoContext(ctx, "solib", "path", p)
		}
		pp := path.New(globals.path.MaybeFromRelative(ctx, p))
		if seen[pp] {
			continue
		}
		seen[pp] = true
		targets = append(targets, pp)
	}
	targets = fixInputs(ctx, s, targets, s.rule.ExcludeInputPatterns)
	targets = append(targets, s.ToolInputs(ctx)...)
	targets = s.addShellInputs(targets, seen)
	if s.rule.Debug {
		slog.InfoContext(ctx, "step inputs", "targets", targets)
	}
	return uniqueFiles(targets)
}

// TriggerInputs returns inputs of the step that would trigger the step's action.
func (s *StepDef) TriggerInputs(ctx context.Context) []path.Path {
	globals := s.globals
	inputs := s.edge.TriggerInputs()
	inIDs := uniqueNodes(inputs)
	targets := make([]path.Path, 0, len(inIDs)+len(globals.shellInputs))
	for _, i := range inIDs {
		in := inputs[i.idx]
		p := globals.targetPath(in)
		targets = append(targets, p)
	}
	targets = s.addShellInputs(targets, nil)
	return targets
}

// idxid is the index and the ID of a node in a node list.
type idxid struct {
	idx, id int
}

// uniqueNodes returns the index and ID of the first occurrence of each
// node in nodes, in order.
func uniqueNodes(nodes []*ninjautil.Node) []idxid {
	// map dedup is not fast enough here.
	// dedup by sort+compact.
	inIDs := make([]idxid, 0, len(nodes))
	for i, in := range nodes {
		inIDs = append(inIDs, idxid{idx: i, id: in.ID()})
	}
	slices.SortStableFunc(inIDs, func(a, b idxid) int {
		return cmp.Compare(a.id, b.id)
	})
	inIDs = slices.CompactFunc(inIDs, func(a, b idxid) bool {
		return a.id == b.id
	})
	// sort by idx to preserve original order.
	slices.SortFunc(inIDs, func(a, b idxid) int {
		return cmp.Compare(a.idx, b.idx)
	})
	return inIDs
}

// ExpandedTriggerInputs returns trigger inputs of the step with phony targets
// expanded recursively to their underlying trigger inputs.
func (s *StepDef) ExpandedTriggerInputs(ctx context.Context) []path.Path {
	targets, _ := s.expandTriggerInputs(ctx, nil)
	return targets
}

// ExpandedTriggerDirTrees is like ExpandedTriggerInputs, returning reusable
// phony expansions of source files as persistent DirTreeInputs. The paths of
// own and trees together equal ExpandedTriggerInputs (modulo missing files);
// own may overlap trees. Returns ExpandedTriggerInputs with nil trees when
// dtc is nil, Broken, or Debug is set.
func (s *StepDef) ExpandedTriggerDirTrees(ctx context.Context, dtc *execute.DirTreeState) (own []path.Path, trees []execute.DirTreeInput) {
	if dtc == nil || dtc.Broken() || s.rule.Debug {
		return s.ExpandedTriggerInputs(ctx), nil
	}
	return s.expandTriggerInputs(ctx, dtc)
}

func (s *StepDef) expandTriggerInputs(ctx context.Context, dtc *execute.DirTreeState) ([]path.Path, []execute.DirTreeInput) {
	globals := s.globals
	inputs := s.edge.TriggerInputs()
	inIDs := uniqueNodes(inputs)
	targets := make([]path.Path, 0, len(inIDs)+len(globals.shellInputs))
	var phonyEdges []*ninjautil.Edge
	for _, i := range inIDs {
		in := inputs[i.idx]
		if inEdge, ok := in.InEdge(); ok && inEdge.IsPhony() {
			phonyEdges = append(phonyEdges, inEdge)
			continue
		}
		targets = append(targets, globals.targetPath(in))
	}
	var trees []execute.DirTreeInput
	if len(phonyEdges) > 0 {
		seen := getSeenSet()
		defer putSeenSet(seen)
		for _, p := range targets {
			seen[p] = true
		}
		visited := make(map[*ninjautil.Edge]bool)
		var col *dirTreeCollector
		if dtc != nil {
			col = &dirTreeCollector{dtc: dtc}
		}
		for _, inEdge := range phonyEdges {
			p := globals.targetPath(inEdge.Outputs()[0])
			targets = expandPhony(ctx, globals, visited, seen, p, inEdge, s.rule.Debug, col, targets)
		}
		if col != nil {
			trees = col.trees
		}
	}
	return s.addShellInputs(targets, nil), trees
}

// sharesTargetPath reports whether another node may have the target path
// p. Only one manifest path of a target path is canonical (see
// canonicalNodePath), so the target paths of the nodes whose path is not
// canonical are collected once per build.
func (g *globals) sharesTargetPath(p path.Path) bool {
	g.uncleanTargetsOnce.Do(func() {
		var base []string
		if b := stdpath.Clean(filepath.ToSlash(g.path.BaseDir)); b != "." {
			base = strings.Split(b, "/")
		}
		numNodes := g.nstate.NumNodes()
		scan := func(start, end int) (unclean []string) {
			for id := start; id < end; id++ {
				if n, ok := g.nstate.LookupNode(id); ok && !canonicalNodePath(base, n.Path()) {
					unclean = append(unclean, n.Path())
				}
			}
			return unclean
		}
		workers := 1
		if numNodes >= 65536 {
			workers = min(runtime.GOMAXPROCS(0), 16)
		}
		results := make([][]string, workers)
		if workers == 1 {
			results[0] = scan(0, numNodes)
		} else {
			var wg sync.WaitGroup
			chunk := (numNodes + workers - 1) / workers
			for w := range workers {
				start := w * chunk
				if start >= numNodes {
					break
				}
				end := min(start+chunk, numNodes)
				wg.Go(func() { results[w] = scan(start, end) })
			}
			wg.Wait()
		}
		for _, raws := range results {
			for _, raw := range raws {
				if g.uncleanTargets == nil {
					g.uncleanTargets = make(map[path.Path]bool)
				}
				// not g.targetPath, which caches it and may race with steps.
				g.uncleanTargets[g.targetPathOf(raw)] = true
			}
		}
	})
	return g.uncleanTargets[p]
}

// canonicalNodePath reports whether raw is the canonical manifest path of
// its target path, relative to the build dir whose elements are base: an
// absolute path, or a clean relative path that doesn't leave the build dir
// and come back into it, e.g. not "../Default/x" in out/Default. Two nodes
// with different canonical paths have different target paths.
func canonicalNodePath(base []string, raw string) bool {
	if filepath.IsAbs(raw) {
		return true
	}
	if raw == "" || raw[0] == '/' || strings.Contains(raw, `\`) || filepath.VolumeName(raw) != "" {
		return false
	}
	p := strings.TrimSuffix(raw, "/")
	if p == "." {
		return true
	}
	up, i := 0, 0
	for strings.HasPrefix(p[i:], "../") {
		up++
		i += 3
	}
	if p[i:] == ".." {
		return true
	}
	firstStart, firstEnd, segStart := i, -1, i
	for ; i < len(p); i++ {
		if p[i] == '/' {
			seg := p[segStart:i]
			if seg == "" || seg == "." || seg == ".." {
				return false
			}
			if firstEnd < 0 {
				firstEnd = i
			}
			segStart = i + 1
		}
	}
	if tail := p[segStart:]; tail == "" || tail == "." || tail == ".." {
		return false
	}
	if up == 0 || up > len(base) {
		return true
	}
	if firstEnd < 0 {
		firstEnd = len(p)
	}
	return p[firstStart:firstEnd] != base[len(base)-up]
}

// phonyExpansion holds the direct inputs of a non-empty phony edge in
// replacePhony order: leaves are its non-phony inputs, and subs its phony
// inputs, each of which comes before leaves[at].
type phonyExpansion struct {
	leaves []path.Path
	subs   []phonySub
}

// phonySub is a phony input of a phonyExpansion.
type phonySub struct {
	at     int32
	target path.Path
	edge   *ninjautil.Edge
	// entry is the memo entry of edge, or nil if edge is an empty phony
	// edge.
	entry *phonyMemoEntry
}

// phonyMemoEntry is a value of globals.phonyMemo.
type phonyMemoEntry struct {
	once sync.Once
	edge *ninjautil.Edge
	exp  *phonyExpansion

	dirTreeKeyUses    atomic.Int32
	dirTreeActionUses atomic.Int32
	dirTree           atomic.Pointer[phonyDirTree]
	dirTreeFlight     atomic.Pointer[dirTreeWaiter]
}

// mergePhonyEntry is replacePhony on the memoized expansion of e.edge.
// When col is non-nil, reusable source subtrees are collected into col.trees.
// Keep in sync with replacePhony.
func (g *globals) mergePhonyEntry(ctx context.Context, visited map[*ninjautil.Edge]bool, seen map[path.Path]bool, e *phonyMemoEntry, col *dirTreeCollector, inputs []path.Path) []path.Path {
	if col != nil {
		var done bool
		inputs, col, done = col.tryUse(ctx, g, visited, seen, e, inputs)
		if done {
			return inputs
		}
	}
	exp := g.phonyExpansionOf(e)
	visited[e.edge] = true
	li := 0
	for _, sub := range exp.subs {
		inputs = appendUnseen(inputs, seen, exp.leaves[li:sub.at])
		li = int(sub.at)
		if seen[sub.target] {
			continue
		}
		seen[sub.target] = true
		if sub.entry == nil {
			inputs = replacePhony(ctx, g, visited, seen, sub.target, sub.edge, false, inputs)
			continue
		}
		if visited[sub.edge] {
			continue
		}
		inputs = g.mergePhonyEntry(ctx, visited, seen, sub.entry, col, inputs)
	}
	return appendUnseen(inputs, seen, exp.leaves[li:])
}

// appendUnseen appends the paths not in seen to inputs and adds them to seen.
func appendUnseen(inputs []path.Path, seen map[path.Path]bool, paths []path.Path) []path.Path {
	for _, p := range paths {
		if seen[p] {
			continue
		}
		seen[p] = true
		inputs = append(inputs, p)
	}
	return inputs
}

// phonyMemoEntry returns the memo entry of the non-empty phony edge,
// creating it if needed.
func (g *globals) phonyMemoEntry(edge *ninjautil.Edge) *phonyMemoEntry {
	v, ok := g.phonyMemo.Load(edge)
	if !ok {
		v, _ = g.phonyMemo.LoadOrStore(edge, &phonyMemoEntry{edge: edge})
	}
	return v.(*phonyMemoEntry)
}

// phonyExpansionOf returns the expansion of e, computing it on first use.
func (g *globals) phonyExpansionOf(e *phonyMemoEntry) *phonyExpansion {
	e.once.Do(func() {
		e.exp = collectPhony(g, e.edge)
	})
	return e.exp
}

// DepInputs returns inputs stored in depfile / depslog. The parse runs
// once per StepDef; concurrent callers share the result via depsOnce.
func (s *StepDef) DepInputs(ctx context.Context) (iter.Seq[path.Path], error) {
	ctx, span := trace.NewSpan(ctx, "stepdef-dep-inputs")
	defer span.Close(nil)
	s.depsOnce.Do(func() {
		s.deps, s.deperr = depInputs(ctx, s)
	})
	return s.deps, s.deperr
}

type depsPath struct {
	path      string
	canonpath path.Path
}

// depInputs returns deps inputs of the step.
func depInputs(ctx context.Context, s *StepDef) (iter.Seq[path.Path], error) {
	var deps []string
	var err error
	switch s.edge.Binding("deps") {
	case "gcc", "msvc":
		// deps info is stored in deps log.
		outputs := s.edge.Outputs()
		if len(outputs) == 0 {
			return nil, fmt.Errorf("%w: no outputs", build.ErrMissingDeps)
		}
		out := outputs[0].Path()
		var key DepsLogKey
		var depIDs []int32
		depIDs, key, err = s.globals.depsLog.RetrieveIDs(ctx, out)
		if err != nil {
			return nil, fmt.Errorf("%w: failed to lookup deps log %s: %w", build.ErrMissingDeps, out, err)
		}
		state, err := s.globals.depsLog.CheckKey(ctx, s.globals.hashFS, s.globals.path, key)
		if slog.Default().Enabled(ctx, slog.LevelDebug) {
			slog.LogAttrs(ctx, slog.LevelDebug, "depslog",
				slog.String("out", out),
				slog.String("state", state.String()),
				slog.Int("deps", len(depIDs)))
		}
		switch state {
		case DepsLogStale:
			return nil, fmt.Errorf("%w: %v", build.ErrStaleDeps, err)
		case DepsLogValid, DepsLogValidDigest:
			// ok
		default:
			return nil, fmt.Errorf("wrong deps log state for %q: state=%s %v", out, state, err)
		}
		return func(yield func(path.Path) bool) {
			for _, id := range depIDs {
				depID := int(id)
				if depID < 0 || depID >= len(s.globals.depsPaths) {
					in, err := s.globals.depsLog.Path(depID)
					if err != nil {
						slog.WarnContext(ctx, "unexpected dep id", "dep_id", depID, "out", out, "err", err)
						continue
					}
					if !yield(s.globals.path.FromRelativePath(ctx, in)) {
						return
					}
					continue
				}
				dp := s.globals.depsPaths[depID].Load()
				if dp == nil {
					in, err := s.globals.depsLog.Path(depID)
					if err != nil {
						slog.WarnContext(ctx, "unexpected dep id", "dep_id", depID, "out", out, "err", err)
						continue
					}
					dp = &depsPath{
						path:      in,
						canonpath: s.globals.path.FromRelativePath(ctx, in),
					}
					// dp should be the same for depID, so
					// no need to use compareAndSwap.
					s.globals.depsPaths[depID].Store(dp)
				}
				if !yield(dp.canonpath) {
					return
				}
			}
		}, nil

	case "":
		// deps info is in depfile
		depfile := s.edge.UnescapedBinding("depfile")
		if depfile == "" {
			return func(yield func(path.Path) bool) {}, nil
		}
		df := path.New(s.globals.path.MaybeFromRelative(ctx, depfile))
		if s.edge.Binding("generator") != "" {
			// e.g. rule gn.
			// generator runs locally, so believe a local file
			// rather than a file in hashfs.
			s.globals.hashFS.Forget(ctx, s.globals.path.WorkspaceRoot, []path.Path{df})
		}
		_, err := s.globals.hashFS.Stat(ctx, s.globals.path.WorkspaceRoot, df)
		if err != nil {
			return nil, fmt.Errorf("%w: no depfile %s: %w", build.ErrMissingDeps, depfile, err)
		}
		fsys := s.globals.hashFS.FileSystem(ctx, s.globals.path.WorkspaceRoot)
		deps, err = makeutil.ParseDepsFile(ctx, fsys, string(df))
		if err != nil {
			return nil, fmt.Errorf("%w: failed to load depfile %s: %w", build.ErrMissingDeps, df, err)
		}
		if slog.Default().Enabled(ctx, slog.LevelDebug) {
			slog.LogAttrs(ctx, slog.LevelDebug, "depfile", slog.String("depfile", depfile), slog.Int("deps", len(deps)))
		}
		return func(yield func(path.Path) bool) {
			for _, in := range deps {
				if !yield(s.globals.path.FromRelativePath(ctx, in)) {
					return
				}
			}
		}, nil
	}
	return func(yield func(path.Path) bool) {}, nil
}

// DepsBaseInputs returns inputs of the step.
// If includeOrderOnly is false, it will be combined with scandeps results.
// If includeOrderOnly is true, it will be trimmed down by scandeps results, or depfile.
func (s *StepDef) DepsBaseInputs(ctx context.Context, toolInputs []path.Path, includeOrderOnly bool) []path.Path {
	// always use toolInputs.
	if s.rule.Debug {
		slog.InfoContext(ctx, "deps base tool inputs", "tool_inputs", toolInputs, "order_only", includeOrderOnly)
	}
	// TODO: per rule?
	filter := s.globals.stepConfig.Scandeps.stepInputsFilter
	var stepInputs []path.Path
	var nodes []*ninjautil.Node
	// need to expand phony targets here
	if includeOrderOnly {
		stepInputs = s.Inputs(ctx)
		nodes = s.edge.Inputs()
	} else {
		stepInputs = s.TriggerInputs(ctx)
		nodes = s.edge.TriggerInputs()
	}
	seen := getSeenSet()
	defer putSeenSet(seen)
	visited := make(map[*ninjautil.Edge]bool)
	for _, in := range nodes {
		p := s.globals.targetPath(in)
		if inEdge, ok := in.InEdge(); ok && inEdge.IsPhony() {
			stepInputs = expandPhony(ctx, s.globals, visited, seen, p, inEdge, s.rule.Debug, nil, stepInputs)
			if s.rule.Debug {
				slog.InfoContext(ctx, "deps base input: expand phony", "input", in)
			}
		} else {
			if s.rule.Debug {
				if !ok {
					slog.InfoContext(ctx, "deps base inputs: ignore no inEdge", "input", in)
				} else {
					slog.InfoContext(ctx, "deps base inputs: not phony", "input", in)
				}
			}
		}
	}
	dedup := getDedupSet(len(stepInputs))
	defer putDedupSet(dedup, len(stepInputs))
	inputs := make([]path.Path, 0, len(toolInputs)+len(stepInputs))
	inputs = append(inputs, toolInputs...)
	for _, in := range stepInputs {
		if dedup[in] {
			continue
		}
		dedup[in] = true
		if !filter(ctx, string(in), s.rule.Debug) {
			if s.rule.Debug {
				slog.InfoContext(ctx, "deps base inputs ignored", "input", in)
			}
			continue
		}
		if s.rule.Debug {
			slog.InfoContext(ctx, "deps base inputs preserve", "input", in)
		}
		inputs = append(inputs, in)
	}
	return inputs
}

// ToolInputs returns tool inputs of the step.
func (s *StepDef) ToolInputs(ctx context.Context) []path.Path {
	ctx, span := trace.NewSpan(ctx, "stepdef-tool-inputs")
	defer span.Close(nil)

	inputs := make([]path.Path, 0, len(s.rule.Inputs)+len(s.globals.shellInputs))
	for _, in := range s.rule.Inputs {
		inputs = append(inputs, fromConfigPath(ctx, s.globals.path, in))
	}
	inputs = s.globals.expandInputs(ctx, inputs)
	inputs = s.addShellInputs(inputs, nil)
	return inputs
}

func fixInputs(ctx context.Context, stepDef *StepDef, inputs []path.Path, excludes []string) []path.Path {
	if stepDef.rule.Debug {
		slog.InfoContext(ctx, "fix inputs", "inputs", len(inputs), "excludes", len(excludes))
	}
	v1 := slog.Default().Enabled(ctx, slog.LevelDebug)
	newInputs := make([]path.Path, 0, len(inputs))
	for _, in := range inputs {
		if stepDef.globals.phony[string(in)] {
			_, err := stepDef.globals.hashFS.Stat(ctx, stepDef.globals.path.WorkspaceRoot, in)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					if v1 {
						slog.LogAttrs(ctx, slog.LevelDebug, "input is phony", slog.String("input", string(in)))
					}
					continue
				}
				slog.WarnContext(ctx, "input is phony", "input", in, "err", err)
				continue
			}
			slog.InfoContext(ctx, "input is phony, but exists", "input", in)
		}
		newInputs = append(newInputs, in)
	}
	inputs = newInputs
	if len(excludes) == 0 {
		return inputs
	}
	rm := make(map[path.Path]bool)
	for i, m := range excludeMatchers(excludes) {
		for _, in := range inputs {
			if m(string(in)) {
				rm[in] = true
				if stepDef.rule.Debug {
					slog.InfoContext(ctx, "fix exclude", "input", in, "exclude", excludes[i])
				}
			}
		}
	}
	if len(rm) == 0 {
		return inputs
	}
	r := make([]path.Path, 0, len(inputs)-len(rm))
	for _, in := range inputs {
		if rm[in] {
			continue
		}
		r = append(r, in)
	}
	if stepDef.rule.Debug {
		slog.InfoContext(ctx, "fixed inputs", "inputs", len(inputs), "excludes", len(excludes), "result", len(r))
	}
	return r
}

// excludeMatchers returns the matchers of the exclude_input_patterns
// excludes, in the same order.
func excludeMatchers(excludes []string) []func(in string) bool {
	ms := make([]func(in string) bool, 0, len(excludes))
	for _, e := range excludes {
		var m func(in string) bool
		if !strings.Contains(e, "/") {
			// Most exclude_input_patterns are "*.stamp" or so.
			// Just use strings.HasSuffix for such special case.
			if suffix, ok := strings.CutPrefix(e, "*"); ok {
				if !strings.ContainsAny(suffix, `*?[\`) {
					// special case just suffix match.
					m = func(in string) bool {
						return strings.HasSuffix(in, suffix)
					}
				}
			}
			if m == nil {
				// no "/", but has meta character of file name pattern, so use filepath.Match for basename.
				m = func(in string) bool {
					ok, _ := filepath.Match(e, filepath.Base(in))
					return ok
				}
			}
		} else {
			// pattern includes "/". full path match
			m = func(in string) bool {
				ok, _ := filepath.Match(e, in)
				return ok
			}
		}
		ms = append(ms, m)
	}
	return ms
}

// HasCaseSensitives reports whether ExpandedCaseSensitives may expand inputs
// with case-sensitive variants.
func (s *StepDef) HasCaseSensitives() bool {
	return s.globals != nil && len(s.globals.caseSensitives) > 0 && s.Platform()["OSFamily"] != "Windows"
}

// ExpandedCaseSensitives returns expanded filenames if platform is case-sensitive.
func (s *StepDef) ExpandedCaseSensitives(ctx context.Context, inputs []path.Path) []path.Path {
	if s.Platform()["OSFamily"] == "Windows" {
		// Nothing to do on case-insensitive platform.
		return inputs
	}
	ctx, span := trace.NewSpan(ctx, "stepdef-expand-case-sensitives")
	defer span.Close(nil)
	if len(s.globals.caseSensitives) == 0 {
		return inputs
	}
	oldLen := len(inputs)
	m := make(map[path.Path]bool)
	var expanded []path.Path
	for _, f := range inputs {
		if m[f] {
			continue
		}
		expanded = append(expanded, f)
		m[f] = true
		csf, ok := s.globals.caseSensitives[strings.ToLower(string(f))]
		if !ok {
			continue
		}
		for _, cf := range csf {
			if m[cf] {
				continue
			}
			expanded = append(expanded, cf)
			m[cf] = true
		}
	}
	newLen := len(expanded)
	if oldLen != newLen && slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.LogAttrs(ctx, slog.LevelDebug, "expand case-sensitive",
			slog.Int("before", oldLen),
			slog.Int("after", newLen))
	}
	return expanded
}

// expandLabels expands labels in given inputs.
func (s *StepDef) expandLabels(ctx context.Context, inputs []path.Path) []path.Path {
	ctx, span := trace.NewSpan(ctx, "stepdef-expand-labels")
	defer span.Close(nil)

	if s.rule.Debug {
		slog.InfoContext(ctx, "expands labels")
	}
	var hasLabel bool
	for _, input := range inputs {
		if strings.Contains(string(input), ":") {
			hasLabel = true
			break
		}
	}
	if !hasLabel {
		return uniqueFiles(inputs)
	}
	p := s.globals.path
	seen := make(map[path.Path]bool)
	var expanded []path.Path
	for i := 0; i < len(inputs); i++ {
		pp := inputs[i]
		if seen[pp] {
			continue
		}
		seen[pp] = true
		if !strings.Contains(string(pp), ":") {
			expanded = append(expanded, pp)
			continue
		}
		cpath := toConfigPath(p, pp)
		deps, ok := s.globals.stepConfig.InputDeps[cpath]
		if !ok {
			// TODO(b/266759797): make it hard error?
			slog.WarnContext(ctx, "unknown label", "label", cpath)
			continue
		}
		if s.rule.Debug {
			slog.InfoContext(ctx, "expand label", "label", cpath)
		}
		for _, dep := range deps {
			inputs = append(inputs, fromConfigPath(ctx, p, dep))
		}
	}
	return expanded
}

// seenSetPool pools the seen maps of ExpandedInputs,
// ExpandedTriggerInputs and DepsBaseInputs, whatever their size.
// Get maps with getSeenSet and return them with putSeenSet.
var seenSetPool = sync.Pool{
	New: func() any { return make(map[path.Path]bool, 1024) },
}

func getSeenSet() map[path.Path]bool {
	return seenSetPool.Get().(map[path.Path]bool)
}

func putSeenSet(seen map[path.Path]bool) {
	clear(seen)
	seenSetPool.Put(seen)
}

// nodeSet is a set of node IDs, as a bitmap from nodeSetPool. Its zero
// value is empty, and init makes it ready to add IDs.
type nodeSet struct {
	words  []uint64
	pooled *[]uint64
	// touched records word indices with non-zero bits when at most
	// len(touched) words were written, so release can zero only those
	// words instead of clearing the full bitmap on large graphs.
	touched  [64]uint32
	ntouched int
}

var nodeSetPool sync.Pool // *[]uint64, all zero

// init makes the set hold the IDs of numNodes nodes, if it doesn't yet.
func (s *nodeSet) init(numNodes int) {
	if s.words != nil {
		return
	}
	n := (numNodes + 63) / 64
	if w, ok := nodeSetPool.Get().(*[]uint64); ok && len(*w) >= n {
		s.pooled = w
		s.words = *w
		return
	}
	words := make([]uint64, n)
	s.pooled = &words
	s.words = words
}

// add adds id to the set and reports whether it wasn't in the set.
func (s *nodeSet) add(id int) bool {
	wi := id / 64
	bit := uint64(1) << (id % 64)
	w := &s.words[wi]
	prev := *w
	if prev&bit != 0 {
		return false
	}
	if prev == 0 {
		if s.ntouched < len(s.touched) {
			s.touched[s.ntouched] = uint32(wi)
		}
		s.ntouched++
	}
	*w = prev | bit
	return true
}

// release empties the set and returns its memory to nodeSetPool.
func (s *nodeSet) release() {
	if s.words == nil {
		return
	}
	if s.ntouched <= len(s.touched) {
		for _, wi := range s.touched[:s.ntouched] {
			s.words[wi] = 0
		}
	} else {
		clear(s.words)
	}
	nodeSetPool.Put(s.pooled)
	s.words = nil
	s.pooled = nil
	s.ntouched = 0
}

// addSeenNode adds the target path of n to seen and returns it, unless
// seen has it already. inSeen are the nodes whose target path is in
// seen.
func (g *globals) addSeenNode(seen map[path.Path]bool, inSeen *nodeSet, n *ninjautil.Node) (path.Path, bool) {
	if inSeen.words == nil {
		inSeen.init(g.nstate.NumNodes())
	}
	if !inSeen.add(n.ID()) {
		return "", false
	}
	p := g.targetPath(n)
	if seen[p] {
		return "", false
	}
	seen[p] = true
	return p, true
}

// dedupSetPool and bigDedupSetPool pool the dedup maps of
// DepsBaseInputs, whose size is known when they are taken. Get maps with
// getDedupSet and return them with putDedupSet.
var (
	dedupSetPool = sync.Pool{
		New: func() any { return make(map[path.Path]bool, 1024) },
	}
	bigDedupSetPool sync.Pool
)

// maxSmallDedupSet is the size of the largest map in dedupSetPool.
// Bigger maps go to bigDedupSetPool.
const maxSmallDedupSet = 1 << 14

// getDedupSet returns an empty map for at least n entries, from
// bigDedupSetPool if n is above maxSmallDedupSet.
func getDedupSet(n int) map[path.Path]bool {
	if n <= maxSmallDedupSet {
		return dedupSetPool.Get().(map[path.Path]bool)
	}
	if dedup, ok := bigDedupSetPool.Get().(map[path.Path]bool); ok {
		return dedup
	}
	return make(map[path.Path]bool, n)
}

// putDedupSet clears dedup, got by getDedupSet(n), and returns it to
// dedupSetPool, or to bigDedupSetPool if n or len(dedup) is above
// maxSmallDedupSet.
func putDedupSet(dedup map[path.Path]bool, n int) {
	pool := &dedupSetPool
	if n > maxSmallDedupSet || len(dedup) > maxSmallDedupSet {
		pool = &bigDedupSetPool
	}
	clear(dedup)
	pool.Put(dedup)
}

// ExpandedInputs returns expanded inputs
//   - Include indirect inputs.
//   - Add solibs for input (to execute the executable).
//   - Add the inputs from accumulate steps.
//   - Replace the inputs from replace steps.
//   - Exclude by ExcludeInputPatterns.
//     etc
func (s *StepDef) ExpandedInputs(ctx context.Context) []path.Path {
	ctx, span := trace.NewSpan(ctx, "stepdef-expanded-inputs")
	defer span.Close(nil)
	inputs, _ := s.expandedInputs(ctx, nil)
	return inputs
}

// ExpandedDirTrees is like ExpandedInputs, returning reusable phony expansions
// of source files as persistent DirTreeInputs. The paths of own and trees
// together equal ExpandedInputs (modulo missing files); own may overlap trees.
// Returns ExpandedInputs with nil trees when dtc is nil, Broken, or Debug is
// set.
func (s *StepDef) ExpandedDirTrees(ctx context.Context, dtc *execute.DirTreeState) (own []path.Path, trees []execute.DirTreeInput) {
	if dtc == nil || dtc.Broken() || s.rule.Debug {
		return s.ExpandedInputs(ctx), nil
	}
	ctx, span := trace.NewSpan(ctx, "stepdef-expanded-dirtrees")
	defer span.Close(nil)
	return s.expandedInputs(ctx, dtc)
}

// expandedInputs implements ExpandedInputs and ExpandedDirTrees.
func (s *StepDef) expandedInputs(ctx context.Context, dtc *execute.DirTreeState) ([]path.Path, []execute.DirTreeInput) {
	if s.rule.Debug {
		slog.InfoContext(ctx, "expanded inputs")
	}
	// it takes too much memory in later build stages.
	// keep Inputs as is, and expand them when calculating digest ?
	seen := getSeenSet()
	defer putSeenSet(seen)
	var phonyEdges []*ninjautil.Edge
	inputs := make([]path.Path, 0, 2*len(s.edge.Inputs()))
	globals := s.globals
	for _, in := range s.edge.Inputs() {
		p := globals.targetPath(in)
		if seen[p] {
			continue
		}
		seen[p] = true
		if inEdge, ok := in.InEdge(); ok && inEdge.IsPhony() {
			// replace later after indirect_inputs
			if s.rule.Debug {
				slog.InfoContext(ctx, "input from ninja (phony deferred)", "path", p)
			}
			phonyEdges = append(phonyEdges, inEdge)
			continue
		}
		if s.rule.Debug {
			slog.InfoContext(ctx, "input from ninja", "path", p)
		}
		inputs = append(inputs, p)
	}
	for sp := range edgeSolibs(s.edge) {
		p := path.New(globals.path.MaybeFromRelative(ctx, sp))
		if seen[p] {
			continue
		}
		if s.rule.Debug {
			slog.InfoContext(ctx, "input from ninja solibs", "path", p)
		}
		inputs = append(inputs, p)
	}
	var ruleInputsSet map[path.Path]bool
	for _, rp := range s.rule.Inputs {
		p := path.Path(rp)
		if dtc != nil && len(phonyEdges) > 0 {
			if ruleInputsSet == nil {
				ruleInputsSet = make(map[path.Path]bool, len(s.rule.Inputs))
			}
			ruleInputsSet[p] = true
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		if s.rule.Debug {
			slog.InfoContext(ctx, "input from rule", "path", p)
		}
		inputs = append(inputs, p)
	}
	if s.rule.IndirectInputs.enabled() {
		if s.rule.Debug {
			slog.InfoContext(ctx, "indirect inputs")
		}
		// need to use different seen, so that replaces/accumulates
		// works even if indirect inputs see/ignore the inputs.
		iseen := getSeenSet()
		defer putSeenSet(iseen)
		maps.Copy(iseen, seen)
		var inISeen nodeSet
		defer inISeen.release()
		filter := s.rule.IndirectInputs.Filter(ctx, "indirect_inputs")
		for _, in := range s.edge.Inputs() {
			edge, ok := in.InEdge()
			if !ok {
				continue
			}
			inputs = s.appendIndirectInputs(ctx, filter, edge, inputs, iseen, &inISeen)
		}
		// and need to expand inputs for toolchain input etc.
	}
	var trees []execute.DirTreeInput
	if len(phonyEdges) > 0 {
		visited := make(map[*ninjautil.Edge]bool)
		var col *dirTreeCollector
		if dtc != nil {
			col = &dirTreeCollector{dtc: dtc, actionMode: true, ruleInputsSet: ruleInputsSet}
			if len(s.rule.ExcludeInputPatterns) > 0 {
				col.excludeKey = strings.Join(s.rule.ExcludeInputPatterns, "\x00")
				col.matchers = excludeMatchers(s.rule.ExcludeInputPatterns)
			}
		}
		for _, inEdge := range phonyEdges {
			// replace phony inputs here before ExpandInput,
			// since ExpandInputs removes non-exist inputs.
			p := globals.targetPath(inEdge.Outputs()[0])
			inputs = expandPhony(ctx, globals, visited, seen, p, inEdge, s.rule.Debug, col, inputs)
		}
		if col != nil {
			trees = col.trees
		}
	}

	inputs = globals.expandInputs(ctx, inputs)
	var newInputs []path.Path
	changed := false
	// inSeen are nodes whose target path is in seen.
	var inSeen nodeSet
	defer inSeen.release()
	// unmarked are edges whose inputs are not in seen yet, which only
	// matters when seen is read again.
	var unmarked []*ninjautil.Edge
	for i := 0; i < len(inputs); i++ {
		inpath := globals.path.MaybeToRelative(ctx, string(inputs[i]))
		innode, ok := globals.nstate.LookupNodeByPath(inpath)
		if !ok {
			newInputs = append(newInputs, inputs[i])
			continue
		}
		er := globals.edgeRules[innode.ID()].get()
		if er == nil {
			newInputs = append(newInputs, inputs[i])
			continue
		}
		// check siso rule if it was not checked when input's step was skipped
		er.ensure(ctx, globals)
		if s.rule.Debug {
			solibs := 0
			for range splitSolibs(er.solibs) {
				solibs += 1
			}
			slog.InfoContext(ctx, "check edgeRule",
				"input", inputs[i],
				"inputs", len(er.edge.Inputs()),
				"solibs", solibs,
				"replace", er.replace,
				"accumulate", er.accumulate)
		}
		if !er.replace && !er.accumulate && er.solibs == "" {
			newInputs = append(newInputs, inputs[i])
			unmarked = append(unmarked, er.edge)
			continue
		}
		for _, e := range unmarked {
			for _, in := range e.Inputs() {
				globals.addSeenNode(seen, &inSeen, in)
			}
		}
		unmarked = unmarked[:0]
		var ins []path.Path
		for _, in := range er.edge.Inputs() {
			if p, ok := globals.addSeenNode(seen, &inSeen, in); ok {
				ins = append(ins, p)
			}
		}
		if er.replace {
			if s.rule.Debug {
				slog.InfoContext(ctx, "replace input", "input", inputs[i], "expanded", ins)
			}
			// some step may want to expand inputs by deps recursively.
			// inputs=*.stamp
			// *.stamp's inputs includes some binary
			// some binary has solibs.
			inputs = append(inputs, ins...)
			changed = true
			continue
		}
		newInputs = append(newInputs, inputs[i])
		var solibsIns []path.Path
		for in := range splitSolibs(er.solibs) {
			p := path.New(globals.path.MaybeFromRelative(ctx, in))
			if seen[p] {
				continue
			}
			seen[p] = true
			solibsIns = append(solibsIns, p)
		}
		if len(solibsIns) > 0 {
			// solibsIns need to check recursively.
			inputs = append(inputs, solibsIns...)
			if s.rule.Debug {
				slog.InfoContext(ctx, "solibs input", "input", inputs[i], "solibs", solibsIns)
			}
			changed = true
		}
		if !er.accumulate {
			continue
		}
		// when accumulate expands inputs/outputs.
		edgeOuts := er.edge.Outputs()
		if inputs[i] == globals.targetPath(edgeOuts[0]) {
			// associates additional outputs to main output.
			// so step depends on the main output of this step can access
			// additional outputs of this step (in local run).
			for _, out := range edgeOuts[1:] {
				if o, ok := globals.addSeenNode(seen, &inSeen, out); ok {
					ins = append(ins, o)
				}
			}
		}
		inputs = append(inputs, ins...)
		if s.rule.Debug {
			slog.InfoContext(ctx, "accumulate input", "input", inputs[i], "expanded", ins)
		}
		if !changed && len(ins) > 0 {
			changed = true
		}
	}
	newInputsPaths := fixInputs(ctx, s, newInputs, s.rule.ExcludeInputPatterns)
	newInputsPaths = s.addShellInputs(newInputsPaths, nil)
	if changed {
		result := make([]path.Path, len(newInputsPaths))
		copy(result, newInputsPaths)
		return result, trees
	}
	if s.rule.Debug {
		slog.InfoContext(ctx, "expanded inputs done", "count", len(newInputsPaths))
	}
	return newInputsPaths, trees
}

// expandPhony appends the inputs of the phony edge to inputs like
// replacePhony, using the phony expansion memo (and optional DirTree collector)
// unless debug is set or the edge is empty.
func expandPhony(ctx context.Context, globals *globals, visited map[*ninjautil.Edge]bool, seen map[path.Path]bool, target path.Path, edge *ninjautil.Edge, debug bool, col *dirTreeCollector, inputs []path.Path) []path.Path {
	if debug || len(edge.TriggerInputs()) == 0 {
		return replacePhony(ctx, globals, visited, seen, target, edge, debug, inputs)
	}
	if visited[edge] {
		return inputs
	}
	return globals.mergePhonyEntry(ctx, visited, seen, globals.phonyMemoEntry(edge), col, inputs)
}

// replacePhony appends the leaf inputs of the phony edge to inputs,
// skipping those in seen and phony edges in visited.
// Keep in sync with collectPhony and mergePhonyEntry.
func replacePhony(ctx context.Context, globals *globals, visited map[*ninjautil.Edge]bool, seen map[path.Path]bool, target path.Path, edge *ninjautil.Edge, debug bool, inputs []path.Path) []path.Path {
	if visited[edge] {
		return inputs
	}
	visited[edge] = true
	edgeInputs := edge.TriggerInputs()
	if len(edgeInputs) == 0 {
		// empty phony target.
		// https://ninja-build.org/manual.html#_the_literal_phony_literal_rule
		// phony can also be used to create dummy targets for files
		// which may not exist at build time.
		// If a phony build statement is written without any
		// dependencies, the target will be considered out of date
		// if it does not exist.
		// so, phony target may exist as file, or may not.
		_, err := globals.hashFS.Stat(ctx, globals.path.WorkspaceRoot, target)
		if err == nil {
			inputs = append(inputs, target)
		}
		return inputs
	}
	for _, in := range edgeInputs {
		p := globals.targetPath(in)
		if seen[p] {
			continue
		}
		seen[p] = true
		if debug {
			slog.InfoContext(ctx, "input from ninja (phony)", "target", target, "path", p)
		}
		if inEdge, ok := in.InEdge(); ok && inEdge.IsPhony() {
			inputs = replacePhony(ctx, globals, visited, seen, p, inEdge, debug, inputs)
			continue
		}
		inputs = append(inputs, p)
	}
	return inputs
}

// collectPhony reads the direct inputs of the non-empty phony edge for its
// memo entry. It doesn't expand nested phony edges, which have their own
// entries. Keep in sync with replacePhony.
func collectPhony(g *globals, edge *ninjautil.Edge) *phonyExpansion {
	exp := &phonyExpansion{}
	for _, in := range edge.TriggerInputs() {
		p := g.targetPath(in)
		if inEdge, ok := in.InEdge(); ok && inEdge.IsPhony() {
			sub := phonySub{at: int32(len(exp.leaves)), target: p, edge: inEdge}
			if len(inEdge.TriggerInputs()) > 0 {
				sub.entry = g.phonyMemoEntry(inEdge)
			}
			exp.subs = append(exp.subs, sub)
			continue
		}
		exp.leaves = append(exp.leaves, p)
	}
	exp.leaves = slices.Clip(exp.leaves)
	exp.subs = slices.Clip(exp.subs)
	return exp
}

// NewestIndirectInput returns the newest of the inputs that the rule's
// indirect_inputs adds to the step, and one of them that changed in this
// build, as reported by state. It skips inputs that don't exist, as
// ExpandedInputs does. memo keeps the result per input edge for the build,
// because steps share most of their indirect inputs.
func (s *StepDef) NewestIndirectInput(ctx context.Context, memo *sync.Map, state func(path.Path) (build.InputState, error)) (build.InputState, error) {
	s.EnsureRule(ctx)
	var newest build.InputState
	if !s.rule.IndirectInputs.enabled() {
		return newest, nil
	}
	w := indirectWalk{
		s:      s,
		memo:   memo,
		state:  state,
		filter: s.rule.IndirectInputs.Filter(ctx, "indirect_inputs"),
	}
	for _, in := range s.edge.Inputs() {
		edge, ok := in.InEdge()
		if !ok {
			continue
		}
		st, err := w.edge(ctx, edge)
		if err != nil {
			return newest, err
		}
		newest = newest.Merge(st)
	}
	return newest, nil
}

type indirectWalk struct {
	s      *StepDef
	memo   *sync.Map
	state  func(path.Path) (build.InputState, error)
	filter func(context.Context, string, bool) bool
}

type indirectKey struct {
	filter *PathFilter
	edge   *ninjautil.Edge
}

type indirectResult struct {
	state build.InputState
	err   error
}

// edge returns the newest of the inputs that appendIndirectInputs adds for
// edge.
func (w indirectWalk) edge(ctx context.Context, edge *ninjautil.Edge) (build.InputState, error) {
	key := indirectKey{filter: w.s.rule.IndirectInputs, edge: edge}
	if v, ok := w.memo.Load(key); ok {
		r := v.(indirectResult)
		return r.state, r.err
	}
	st, err := w.walk(ctx, edge)
	w.memo.Store(key, indirectResult{state: st, err: err})
	return st, err
}

func (w indirectWalk) walk(ctx context.Context, edge *ninjautil.Edge) (build.InputState, error) {
	var newest build.InputState
	add := func(p path.Path) error {
		if !w.filter(ctx, string(p), w.s.rule.Debug) {
			return nil
		}
		st, err := w.state(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("indirect input %s: %w", p, err)
		}
		newest = newest.Merge(st)
		return nil
	}
	if !edge.IsPhony() {
		for _, out := range edge.Outputs() {
			if err := add(w.s.globals.targetPath(out)); err != nil {
				return newest, err
			}
		}
	}
	for _, in := range edge.Inputs() {
		if err := add(w.s.globals.targetPath(in)); err != nil {
			return newest, err
		}
		inEdge, ok := in.InEdge()
		if !ok {
			continue
		}
		st, err := w.edge(ctx, inEdge)
		if err != nil {
			return newest, err
		}
		newest = newest.Merge(st)
	}
	return newest, nil
}

// appendIndirectInputs appends indirect inputs edge into inputs that matches with filter function, and updates seen.
// inSeen are the nodes whose target path is in seen.
func (s *StepDef) appendIndirectInputs(ctx context.Context, filter func(context.Context, string, bool) bool, edge *ninjautil.Edge, inputs []path.Path, seen map[path.Path]bool, inSeen *nodeSet) []path.Path {
	edgeName := edge.RuleName()
	globals := s.globals
	if !edge.IsPhony() {
		// allow to use outputs of the edge.
		for _, out := range edge.Outputs() {
			p, ok := globals.addSeenNode(seen, inSeen, out)
			if !ok {
				continue
			}
			if !filter(ctx, string(p), s.rule.Debug) {
				if s.rule.Debug {
					slog.InfoContext(ctx, "input from ninja indirect output ignored", "edge", edgeName, "path", p)
				}
				continue
			}
			if s.rule.Debug {
				slog.InfoContext(ctx, "input from ninja indirect output", "edge", edgeName, "path", p)
			}
			inputs = append(inputs, p)
		}
	}
	var nextEdges []*ninjautil.Edge
	for _, in := range edge.Inputs() {
		p, ok := globals.addSeenNode(seen, inSeen, in)
		if !ok {
			continue
		}
		edge, ok := in.InEdge()
		if ok {
			nextEdges = append(nextEdges, edge)
		}
		if !filter(ctx, string(p), s.rule.Debug) {
			if s.rule.Debug {
				slog.InfoContext(ctx, "input from ninja indirect input ignored", "edge", edgeName, "path", p)
			}
			continue
		}
		if s.rule.Debug {
			slog.InfoContext(ctx, "input from ninja indirect input", "edge", edgeName, "path", p)
		}
		inputs = append(inputs, p)
	}
	for _, edge := range nextEdges {
		inputs = s.appendIndirectInputs(ctx, filter, edge, inputs, seen, inSeen)
	}
	return inputs
}

// RemoteInputs returns remote input mappings.
func (s *StepDef) RemoteInputs() map[path.Path]path.Path {
	if len(s.rule.RemoteInputs) == 0 {
		return nil
	}
	m := make(map[path.Path]path.Path, len(s.rule.RemoteInputs))
	for k, v := range s.rule.RemoteInputs {
		m[path.FromClean(k)] = path.FromClean(v)
	}
	return m
}

// Handle runs a handler for the cmd.
func (s *StepDef) Handle(ctx context.Context, cmd *execute.Cmd) error {
	handler := s.rule.Handler
	if handler == "" {
		return nil
	}
	err := s.globals.buildConfig.Handle(ctx, handler, s.globals.path, cmd, func() []string {
		// expand here if handler calls cmd.expand_inputs().
		// if handler is not set, expand later by depsExpandInput in build/builder.go
		inputs := s.ExpandedInputs(ctx)
		if slog.Default().Enabled(ctx, slog.LevelDebug) {
			slog.LogAttrs(ctx, slog.LevelDebug, "cmd.expandedInputs", slog.Int("count", len(inputs)))
		}
		return path.Strings(inputs)
	})
	if err != nil {
		return err
	}
	// handler may use labels in inputs, so expand here.
	// TODO(ukai): always need to expand labels here?
	cmd.Inputs = s.expandLabels(ctx, cmd.Inputs)
	return nil
}

// Outputs returns outputs of the step.
func (s *StepDef) Outputs(ctx context.Context) []path.Path {
	seen := make(map[path.Path]bool)
	var targets []path.Path
	globals := s.globals
	for _, out := range s.edge.Outputs() {
		p := globals.targetPath(out)
		if seen[p] {
			continue
		}
		seen[p] = true
		targets = append(targets, p)
	}
	targets = append(targets, path.Paths(s.rule.Outputs)...)
	return uniqueFiles(targets)
}

// PrimaryOutput returns the primary (first) output of the step.
func (s *StepDef) PrimaryOutput(ctx context.Context) path.Path {
	return s.globals.targetPath(s.edge.Outputs()[0])
}

// LocalOutputs returns outputs of the step that should be written to local disk.
func (s *StepDef) LocalOutputs(ctx context.Context) []path.Path {
	if s.rule.OutputLocal {
		return s.Outputs(ctx)
	}
	return nil
}

// Pure checks if the step is pure or not.
func (s *StepDef) Pure() bool {
	return s.pure
}

// Platform returns platform properties for remote execution.
func (s *StepDef) Platform() map[string]string {
	return s.rule.Platform
}

// IsRemoteRule reports whether the step is declared remote-executable
// in the siso stepconfig.
func (s *StepDef) IsRemoteRule() bool {
	return s.rule.Remote
}

// Sandbox returns properties for action sandboxing.
func (s *StepDef) Sandbox() map[string]string {
	// disable sandbox for impure step, inputs/outputs are not fully specified.
	if s.rule.Impure {
		return nil
	}
	// disable sandbox for console step for stdout/stderr handling.
	// TODO: support sandbox for pool=console
	if s.edge.Pool().Name() == "console" {
		return nil
	}
	// disable sandbox if "sandbox_disabled" is set in the ninja file
	// or in the siso config rule.
	if s.Binding("sandbox_disabled") == "true" {
		return nil
	}
	return s.globals.stepConfig.Sandbox
}

// RecordDeps records deps of the step.
func (s *StepDef) RecordDeps(ctx context.Context, output string, mtime time.Time, dg digest.Digest, deps []string) (bool, error) {
	if s.edge.Binding("deps") == "" {
		// no need to record deps
		return false, nil
	}
	key := DepsLogKey{
		Target: output,
		Mtime:  mtime,
		Digest: dg,
	}
	return s.globals.depsLog.Record(ctx, key, deps)
}

// RuleFix shows suggested fix for the rule.
func (s *StepDef) RuleFix(ctx context.Context, inadds, outadds []string) []byte {
	rule := s.rule
	rule.ActionName = s.ActionName()
	actionOut := toConfigPath(s.globals.path, s.PrimaryOutput(ctx))
	rule.ActionOuts = nil
	rule.CommandPrefix = strings.Join(s.Args(ctx), " ")
	if rule.OutputsMap == nil {
		rule.OutputsMap = make(map[string]StepDeps)
	}
	rule.Inputs = nil
	deps := rule.OutputsMap[actionOut]
	for _, in := range inadds {
		deps.Inputs = append(deps.Inputs, toConfigPath(s.globals.path, path.FromClean(in)))
	}
	deps.Inputs = uniqueFileStrings(deps.Inputs)
	sort.Strings(deps.Inputs)
	for _, out := range outadds {
		deps.Outputs = append(deps.Outputs, toConfigPath(s.globals.path, path.FromClean(out)))
	}
	deps.Outputs = uniqueFileStrings(deps.Outputs)
	sort.Strings(deps.Outputs)
	rule.OutputsMap = map[string]StepDeps{
		actionOut: deps,
	}
	ruleBuf, err := json.MarshalIndent(rule, "", " ")
	if err != nil {
		ruleBuf = []byte(err.Error())
	}
	return ruleBuf
}

func uniqueFiles(files []path.Path) []path.Path {
	seen := make(map[path.Path]bool)
	ret := files[:0] // reuse the same backing store.
	for _, f := range files {
		if seen[f] {
			continue
		}
		seen[f] = true
		ret = append(ret, f)
	}
	return ret
}

func uniqueFileStrings(files []string) []string {
	seen := make(map[string]bool)
	ret := files[:0] // reuse the same backing store.
	for _, f := range files {
		if seen[f] {
			continue
		}
		seen[f] = true
		ret = append(ret, f)
	}
	return ret
}

// AuxiliaryLogOutputFiles returns output files that siso explicitly logs digest of.
func (s *StepDef) AuxiliaryLogOutputFiles(ctx context.Context) []path.Path {
	return path.Paths(s.rule.AuxiliaryLogOutputFiles)
}

// AuxiliaryLogOutputDirs returns output directories that siso explicitly logs digest of.
func (s *StepDef) AuxiliaryLogOutputDirs(ctx context.Context) []path.Path {
	return path.Paths(s.rule.AuxiliaryLogOutputDirs)
}
