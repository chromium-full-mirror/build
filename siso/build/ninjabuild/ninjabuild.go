// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package ninjabuild provides build steps by ninja.
package ninjabuild

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/build/buildconfig"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/o11y/trace"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/sync/semaphore"
	"go.chromium.org/build/siso/toolsupport/ninjautil"
)

var (
	errShellPathNotCleanOrLocal = errors.New("shell path must be clean and local")
	errInvalidShellBasename     = errors.New("shell basename must be 'sh' or 'bash'")
	errShellNotExecutable       = errors.New("shell must be marked executable")

	// ErrMultipleResourcePools indicates that more than one resource-aware pool
	// was declared in the ninja manifest.
	ErrMultipleResourcePools = errors.New("multiple resource-aware pools are not supported")

	// ErrMissingResourceMemory indicates that a step assigned to a
	// memory-constrained resource pool omitted a positive memory requirement.
	ErrMissingResourceMemory = errors.New("step in resource pool requires resources with memory>0")
)

// Graph holds build graph, i.e. all step defs described in build.ninja.
type Graph struct {
	fname string

	// visited records the ninja edges that Edge returned a build.Edge
	// for, to detect duplicate steps. ReleaseEdges sets the values to
	// nil when scheduling is done, so the key set stays.
	visited map[*ninjautil.Edge]*build.Edge

	globals *globals
}

type globals struct {
	nstate *ninjautil.State

	// bindingsReleased reports whether edge bindings were dropped for
	// this build, so Reset must reload the manifest instead of reusing
	// the in-memory ninja state.
	bindingsReleased atomic.Bool

	path    *build.Path
	hashFS  *hashfs.HashFS
	depsLog *DepsLog

	// buildDirPrefix is dirPrefix of path.BaseDir.
	buildDirPrefix string

	buildConfig *buildconfig.Config
	stepConfig  *StepConfig

	shellCmd    string
	shellArgs   []string
	shellInputs []path.Path

	// node id -> path.Path. The paths of a step's inputs are set before
	// the step runs, so concurrent steps only read them.
	targetPaths []path.Path

	// deps path id -> *depsPath
	depsPaths []atomic.Pointer[depsPath]

	// node id -> edgeRuleHolder that produces the output
	edgeRules []edgeRuleHolder

	phony map[string]bool

	// phonyMemo memoizes phony edge expansions (ExpandedTriggerInputs,
	// ExpandedInputs, DepsBaseInputs) and cached DirTree state:
	// *ninjautil.Edge -> *phonyMemoEntry.
	phonyMemo sync.Map

	// inputDepsMemo memoizes input_deps expansions for expandInputs:
	// config path -> *inputDepsEntry.
	inputDepsMemo sync.Map

	closures closureCache

	// uncleanTargets are the target paths of the nodes whose path is
	// not canonical in the manifest (see sharesTargetPath).
	uncleanTargetsOnce sync.Once
	uncleanTargets     map[path.Path]bool

	// dirOutputIndex maps each cleaned local directory-output path (without
	// trailing "/") and its strict ancestors to dirOutputKind, lazily built
	// from nstate.DirOutputs().
	dirOutputIdxOnce sync.Once
	dirOutputIndex   map[path.Path]dirOutputKind

	// dirTreeEntries bounds total entries retained across cached phony DirNodes.
	dirTreeEntries atomic.Int64

	// caseSensitives lists all case sensitive input filenames.
	caseSensitives map[string][]path.Path

	// edge will be associated with the gn target.
	gnTargets map[*ninjautil.Edge]gnTarget

	// executables are files that need to set executable bit on Linux worker.
	// This field is used to upload Linux executables from Windows host.
	executables map[string]bool
}

type gnTarget struct {
	target string
	rule   string
	pref   int
}

var gnTargetsRulePrefs = []string{"phony", "stamp", "solink", "alink", "link"}

// rulePref returns preference for gn targets of the rule.
// 0 is most preferred. the bigger, the less preferred.
// rule may have target arch prefix, so just use the last term separated by _.
// e.g. "clang_newlib_x64_solink" -> pref of "solink".
func rulePref(rule string) int {
	r := strings.Split(rule, "_")
	rule = r[len(r)-1]
	for i, p := range gnTargetsRulePrefs {
		if p == rule {
			return i
		}
	}
	return len(gnTargetsRulePrefs)
}

func (g gnTarget) String() string {
	return g.target
}

// NewStepConfig creates new *StepConfig and stores it in .siso_config
// and .siso_filegroups.
func NewStepConfig(ctx context.Context, fn digest.Function, config *buildconfig.Config, p *build.Path, fname, stateDir string) (*StepConfig, error) {
	defer trace.Begin(ctx, "ninjabuild.NewStepConfig").End()
	// Use a temporary HashFS for config initialization and updating filegroups.
	// Config initialization is mostly CPU-bound (loading Starlark scripts, parsing config),
	// while HashFS initialization is Disk-bound (scanning directory state, computing digests).
	// Isolating config parsing avoids blocking the CPU execution phase on the long
	// background disk scan of the main HashFS, allowing them to run concurrently.
	tempHashFS, err := hashfs.New(ctx, hashfs.Option{DigestFunction: fn})
	if err != nil {
		return nil, err
	}
	defer tempHashFS.Close(ctx)
	s, strict, err := config.Init(ctx, tempHashFS, p)
	if err != nil {
		return nil, err
	}
	stepConfig := &StepConfig{}
	dec := json.NewDecoder(strings.NewReader(s))
	if strict {
		dec.DisallowUnknownFields()
	}
	err = dec.Decode(stepConfig)
	if err != nil {
		slog.ErrorContext(ctx, "failed to parse init output", "output", s, "err", err)
		return nil, fmt.Errorf("failed to parse init output: %w", err)
	}

	slog.InfoContext(ctx, "loaded step config",
		"platforms", len(stepConfig.Platforms),
		"input_deps", len(stepConfig.InputDeps),
		"rules", len(stepConfig.Rules))
	stepConfig.StateDir = stateDir
	err = stepConfig.Init(ctx)
	if err != nil {
		return nil, err
	}
	buf, err := json.MarshalIndent(stepConfig, "", " ")
	if err != nil {
		return nil, fmt.Errorf("failed to marshal config: %w", err)
	}
	configFilename := filepath.Join(stateDir, ".siso_config")
	err = os.WriteFile(configFilename, buf, 0644)
	if err != nil {
		return nil, err
	}
	slog.InfoContext(ctx, "saved step config", "file", configFilename)
	err = updateFilegroups(ctx, config, p, tempHashFS, fname, stepConfig)
	if err != nil {
		return nil, err
	}
	return stepConfig, nil
}

// updateFilegroups updates filegroups in *StepConfig and stores it in .siso_filegroups.
func updateFilegroups(ctx context.Context, config *buildconfig.Config, buildPath *build.Path, hashFS *hashfs.HashFS, fname string, sc *StepConfig) error {
	var fnameTime, fgTime time.Time
	fi, err := os.Stat(fname)
	if err != nil {
		return err
	}
	fnameTime = fi.ModTime()
	filegroupsFilename := filepath.Join(sc.StateDir, ".siso_filegroups")
	fi, err = os.Stat(filegroupsFilename)
	if err == nil {
		fgTime = fi.ModTime()
	}
	var fg buildconfig.Filegroups
	// initializes fg with valid cached result.
	if fnameTime.Before(fgTime) {
		buf, err := os.ReadFile(filegroupsFilename)
		if err != nil {
			slog.WarnContext(ctx, "failed to load filegroups", "file", filegroupsFilename, "err", err)
		} else {
			err = json.Unmarshal(buf, &fg)
			if err != nil {
				slog.WarnContext(ctx, "failed to unmarshal filegroups", "err", err)
			} else {
				slog.InfoContext(ctx, "loaded filegroups", "count", len(fg.Filegroups))
			}
		}
	}
	started := time.Now()
	defer func() {
		slog.InfoContext(ctx, "update filegroups", "elapsed", time.Since(started))
	}()
	fg, err = config.UpdateFilegroups(ctx, hashFS, buildPath, fg)
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "updated filegroups", "count", len(fg.Filegroups))
	buf, err := json.MarshalIndent(fg, "", " ")
	if err != nil {
		return fmt.Errorf("failed to marshal filegroups: %w", err)
	}
	err = os.WriteFile(filegroupsFilename, buf, 0644)
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "saved filegroups", "file", filegroupsFilename)
	return sc.UpdateFilegroups(ctx, fg.Filegroups)
}

// Load loads build.ninja file specified by fname and returns parsed states.
func Load(ctx context.Context, fname string) (*ninjautil.State, error) {
	defer trace.Begin(ctx, "ninjabuild.Load").End()
	started := time.Now()
	state := ninjautil.NewState()
	p := ninjautil.NewManifestParser(state)
	err := p.Load(ctx, fname)
	if err != nil {
		return nil, fmt.Errorf("failed to load %s: %w", fname, err)
	}
	if err := validateDirOutputs(state); err != nil {
		return nil, err
	}
	if err := validatePoolResources(ctx, state); err != nil {
		return nil, err
	}
	slog.InfoContext(ctx, "loaded manifest", "file", fname, "elapsed", time.Since(started))
	return state, nil
}

// hasActiveResources reports whether p declares a positive limit on at least
// one known resource dimension (memory or CPU).
func hasActiveResources(p *ninjautil.Pool) bool {
	if p == nil || !p.HasResources() {
		return false
	}
	res := p.Resources()
	return res.MemoryBytes > 0 || res.CPU > 0
}

// validatePoolResources enforces that at most one resource-aware pool exists
// and verifies that every non-phony step in that pool specifies valid resources
// (memory>0 when the pool constrains memory, positive cpu when given).
func validatePoolResources(ctx context.Context, state *ninjautil.State) error {
	var resPools []*ninjautil.Pool
	for _, p := range state.Pools() {
		if hasActiveResources(p) {
			resPools = append(resPools, p)
		}
	}
	if len(resPools) == 0 {
		return nil
	}
	if len(resPools) > 1 {
		names := make([]string, len(resPools))
		for i, p := range resPools {
			names[i] = p.Name()
		}
		slices.Sort(names)
		return fmt.Errorf("%w: %s", ErrMultipleResourcePools, strings.Join(names, ", "))
	}
	resPool := resPools[0]
	poolRes := resPool.Resources()
	edges := state.Edges()

	validateSlice := func(ctx context.Context, chunk []*ninjautil.Edge) error {
		for i, edge := range chunk {
			if i%1024 == 0 && ctx.Err() != nil {
				return ctx.Err()
			}
			if edge.Pool() != resPool || edge.IsPhony() {
				continue
			}
			resStr := edge.Binding("resources")
			if poolRes.MemoryBytes > 0 {
				if resStr == "" {
					return fmt.Errorf("step %s in resource pool %q: %w", edge.Outputs()[0].Path(), resPool.Name(), ErrMissingResourceMemory)
				}
				res, err := ninjautil.ParseResources(ctx, resStr)
				if err != nil {
					return fmt.Errorf("step %s in resource pool %q has invalid resources %q: %w", edge.Outputs()[0].Path(), resPool.Name(), resStr, err)
				}
				if res.MemoryBytes <= 0 {
					return fmt.Errorf("step %s in resource pool %q (got %q): %w", edge.Outputs()[0].Path(), resPool.Name(), resStr, ErrMissingResourceMemory)
				}
			} else if resStr != "" {
				if _, err := ninjautil.ParseResources(ctx, resStr); err != nil {
					return fmt.Errorf("step %s in resource pool %q has invalid resources %q: %w", edge.Outputs()[0].Path(), resPool.Name(), resStr, err)
				}
			}
		}
		return nil
	}

	const minChunkSize = 4096
	numWorkers := min(runtime.GOMAXPROCS(0), (len(edges)+minChunkSize-1)/minChunkSize)
	if numWorkers <= 1 {
		return validateSlice(ctx, edges)
	}
	eg, gctx := errgroup.WithContext(ctx)
	chunkSize := (len(edges) + numWorkers - 1) / numWorkers
	for start := 0; start < len(edges); start += chunkSize {
		chunk := edges[start:min(start+chunkSize, len(edges))]
		eg.Go(func() error {
			return validateSlice(gctx, chunk)
		})
	}
	return eg.Wait()
}

// validateDirOutputs rejects a graph where any output is nested under a
// directory output, even from the same step: a directory output owns its whole
// tree, so its members must not be declared as separate outputs.
func validateDirOutputs(state *ninjautil.State) error {
	// No directory outputs: nothing to check, and no node scan.
	dirNodes := state.DirOutputs()
	if len(dirNodes) == 0 {
		return nil
	}
	// Index the directory-output paths in a byte-trie so each node is matched
	// against all of them in one prefix walk.
	root := &dirTrieNode{}
	for _, d := range dirNodes {
		root.insert(d.Path())
	}
	numNodes := state.NumNodes()
	for id := range numNodes {
		n, ok := state.LookupNode(id)
		if !ok {
			continue
		}
		// Only an output (a node with a producing edge) can overlap a dir
		// output; a source under one is left alone.
		if _, ok := n.InEdge(); !ok {
			continue
		}
		if dirPath := root.containingDir(n.Path()); dirPath != "" {
			return fmt.Errorf("output %q is declared under directory output %q; a directory output owns its whole tree, so its members must not be declared as separate outputs", n.Path(), dirPath)
		}
	}
	return nil
}

// dirTrieNode is a byte-trie over directory-output paths (each ending in "/").
type dirTrieNode struct {
	b        byte
	children []*dirTrieNode
	isDir    bool // a directory output ends at this node
}

func (t *dirTrieNode) child(b byte) *dirTrieNode {
	for _, c := range t.children {
		if c.b == b {
			return c
		}
	}
	return nil
}

func (t *dirTrieNode) insert(path string) {
	cur := t
	for i := range len(path) {
		next := cur.child(path[i])
		if next == nil {
			next = &dirTrieNode{b: path[i]}
			cur.children = append(cur.children, next)
		}
		cur = next
	}
	cur.isDir = true
}

// containingDir returns a directory output (path ends in "/") that strictly
// contains p, or "" if none.
func (t *dirTrieNode) containingDir(p string) string {
	cur := t
	for i := range len(p) {
		next := cur.child(p[i])
		if next == nil {
			return ""
		}
		cur = next
		if cur.isDir && i+1 < len(p) {
			// p[:i+1] reached a dir-output terminal, so it strictly contains p.
			return p[:i+1]
		}
	}
	return ""
}

// NewGraph creates new Graph from fname (usually "build.ninja") with stepConfig.
func NewGraph(ctx context.Context, fname string, nstate *ninjautil.State, config *buildconfig.Config, p *build.Path, hashFS *hashfs.HashFS, stepConfig *StepConfig, depsLog *DepsLog) (*Graph, error) {
	defer trace.Begin(ctx, "ninjabuild.NewGraph").End()
	graph := &Graph{
		fname: fname,

		visited: make(map[*ninjautil.Edge]*build.Edge),

		globals: &globals{
			nstate:         nstate,
			path:           p,
			buildDirPrefix: dirPrefix(p.BaseDir),
			hashFS:         hashFS,
			depsLog:        depsLog,
			buildConfig:    config,
			stepConfig:     stepConfig,
			targetPaths:    make([]path.Path, nstate.NumNodes()),
			depsPaths:      make([]atomic.Pointer[depsPath], depsLog.NumPaths()),
			edgeRules:      make([]edgeRuleHolder, nstate.NumNodes()),
			phony:          make(map[string]bool),
			caseSensitives: make(map[string][]path.Path),
			gnTargets:      make(map[*ninjautil.Edge]gnTarget),
			executables:    make(map[string]bool),
		},
	}
	err := graph.initGlobals(ctx)
	if err != nil {
		return nil, err
	}
	return graph, nil
}

// StateDir returns state dir.
func (g *Graph) StateDir() string {
	return g.globals.stepConfig.StateDir
}

// Shell returns the hermetic shell binary path, or empty if not set.
func (g *Graph) Shell() string {
	return g.globals.stepConfig.Shell
}

// ShellArgs returns the default shell arguments, or nil if not set.
func (g *Graph) ShellArgs() []string {
	return g.globals.stepConfig.ShellArgs
}

func (g *Graph) setShell(ctx context.Context) error {
	if runtime.GOOS == "windows" && len(g.globals.stepConfig.ShellArgs) > 0 {
		return fmt.Errorf("shell_args cannot be specified on windows, got %q: %w", g.globals.stepConfig.ShellArgs, errors.ErrUnsupported)
	}
	g.globals.shellArgs = slices.Clone(g.globals.stepConfig.ShellArgs)
	shell := g.globals.stepConfig.Shell
	if shell == "" {
		g.globals.shellCmd = ""
		g.globals.shellInputs = nil
		return nil
	}
	shellCmd, shellInput, err := resolveShellPath(ctx, g.globals.hashFS, g.globals.path, shell)
	if err != nil {
		return err
	}
	g.globals.shellCmd = shellCmd
	shellInputs := []path.Path{shellInput}
	shellInputs = g.globals.expandInputs(ctx, shellInputs)
	if !slices.Contains(shellInputs, shellInput) {
		shellInputs = append([]path.Path{shellInput}, shellInputs...)
	}
	g.globals.shellInputs = shellInputs
	return nil
}

func resolveShellPath(ctx context.Context, hashFS *hashfs.HashFS, p *build.Path, shell string) (string, path.Path, error) {
	if shell == "" {
		return "", "", nil
	}
	if runtime.GOOS == "windows" {
		return "", "", fmt.Errorf("shell cannot be specified on windows, got %q: %w", shell, errors.ErrUnsupported)
	}
	if shell != filepath.Clean(shell) || !filepath.IsLocal(shell) {
		return "", "", fmt.Errorf("%w, got: %q", errShellPathNotCleanOrLocal, shell)
	}
	// Enforce that the shell's basename is either "sh" or "bash" to match the
	// hardcoded names in normalizeArgs().
	// TODO: b/432599730 - remove the workaround
	if base := filepath.Base(shell); base != "sh" && base != "bash" {
		return "", "", fmt.Errorf("%w, got: %q", errInvalidShellBasename, base)
	}

	shellPath := path.New(shell)

	if info, err := hashFS.Stat(ctx, p.WorkspaceRoot, shellPath); err != nil {
		return "", "", fmt.Errorf("could not stat shell %q: %w", shell, err)
	} else if info.Mode()&0o111 == 0 {
		return "", "", fmt.Errorf("shell %q: %w (mode: %O)", shell, errShellNotExecutable, info.Mode())
	}

	shellCmd := p.MaybeToRelative(ctx, shell)

	// Need a / in the path so that execve doesn't do $PATH lookup
	if !strings.Contains(shellCmd, "/") {
		shellCmd = "./" + shellCmd
	}

	return shellCmd, shellPath, nil
}

// Reload reloads hashfs, filegroups and build.ninja.
func (g *Graph) Reload(ctx context.Context) error {
	stateDir := g.globals.stepConfig.StateDir
	var newState *ninjautil.State
	eg, ctx := errgroup.WithContext(ctx)
	eg.Go(func() error {
		// need to refresh cached entries as `gn gen` updated files
		// but ninja manifest doesn't know what files are updated.
		return g.globals.hashFS.Refresh(ctx)
	})
	eg.Go(func() error {
		var err error
		g.globals.stepConfig, err = NewStepConfig(ctx, g.globals.hashFS.DigestFunction(), g.globals.buildConfig, g.globals.path, g.fname, stateDir)
		return err
	})
	eg.Go(func() error {
		var err error
		newState, err = Load(ctx, g.fname)
		return err
	})
	err := eg.Wait()
	if err != nil {
		return err
	}
	g.globals.nstate = newState
	return g.reset(ctx)
}

// Reset resets graph status and hashfs.
func (g *Graph) Reset(ctx context.Context) error {
	if g.globals.bindingsReleased.Load() {
		return g.Reload(ctx)
	}
	// need to refresh hashfs to clear dirty state.
	err := g.globals.hashFS.Refresh(ctx)
	if err != nil {
		return err
	}
	return g.reset(ctx)
}

func (g *Graph) reset(ctx context.Context) error {
	g.visited = make(map[*ninjautil.Edge]*build.Edge)
	g.globals.bindingsReleased.Store(false)
	g.globals.depsLog.Reset()
	g.globals.targetPaths = make([]path.Path, g.globals.nstate.NumNodes())
	g.globals.depsPaths = make([]atomic.Pointer[depsPath], g.globals.depsLog.NumPaths())
	g.globals.edgeRules = make([]edgeRuleHolder, g.globals.nstate.NumNodes())
	g.globals.phony = make(map[string]bool)
	g.globals.caseSensitives = make(map[string][]path.Path)
	g.globals.gnTargets = make(map[*ninjautil.Edge]gnTarget)
	g.globals.executables = make(map[string]bool)
	// phony expansions and input closures refer to the old graph's edges.
	g.globals.phonyMemo.Clear()
	g.globals.closures.reset()
	// input_deps and the files they list may have changed.
	g.globals.inputDepsMemo.Clear()
	g.globals.uncleanTargetsOnce = sync.Once{}
	g.globals.uncleanTargets = nil
	g.globals.dirOutputIdxOnce = sync.Once{}
	g.globals.dirOutputIndex = nil
	g.globals.dirTreeEntries.Store(0)
	return g.initGlobals(ctx)
}

func (g *Graph) initGlobals(ctx context.Context) error {
	// initialize caseSensitives.
	for _, f := range g.globals.stepConfig.CaseSensitiveInputs {
		cif := strings.ToLower(f)
		g.globals.caseSensitives[cif] = append(g.globals.caseSensitives[cif], path.FromClean(f))
	}
	// initialize :inputs label
	inputsLabels := make(map[string]bool)
	for _, v := range g.globals.stepConfig.InputDeps {
		for _, s := range v {
			if !strings.HasSuffix(s, ":inputs") {
				continue
			}
			inputsLabels[s] = true
		}
	}
	for _, label := range slices.Sorted(maps.Keys(inputsLabels)) {
		if _, ok := g.globals.stepConfig.InputDeps[label]; ok {
			// already registered
			slog.WarnContext(ctx, "label already in input_deps", "label", label)
			continue
		}
		target := g.globals.path.MaybeToRelative(ctx, strings.TrimSuffix(label, ":inputs"))
		n, ok := g.globals.nstate.LookupNodeByPath(target)
		if !ok {
			slog.WarnContext(ctx, "no target for input_deps label", "label", label, "target", target)
			continue
		}
		edge, ok := n.InEdge()
		if !ok {
			slog.WarnContext(ctx, "no inputs for input_deps label", "label", label, "target", target)
			continue
		}
		visited := make(map[*ninjautil.Edge]bool)
		seen := make(map[path.Path]bool)
		stepInputs := replacePhony(ctx, g.globals, visited, seen, g.globals.targetPath(n), edge, false, nil)
		inputs := make([]string, 0, len(stepInputs))
		for _, n := range stepInputs {
			inputs = append(inputs, string(n))
		}
		slog.InfoContext(ctx, "add label in input_deps", "label", label, "target", target, "inputs", len(inputs))
		g.globals.stepConfig.InputDeps[label] = inputs
	}
	// initialize executables.
	hfsExecutables := make(map[path.Path]bool)
	for _, f := range g.globals.stepConfig.Executables {
		g.globals.executables[f] = true
		var absPath path.Path
		if filepath.IsAbs(f) {
			absPath = path.New(f)
		} else {
			absPath = path.JoinRoot(g.globals.path.WorkspaceRoot, path.New(f))
		}
		hfsExecutables[absPath] = true
		slog.InfoContext(ctx, "set executable", "file", f, "path", absPath)
	}
	g.globals.hashFS.SetExecutables(ctx, hfsExecutables)

	err := g.setShell(ctx)
	if err != nil {
		return err
	}

	// TODO: find a better way to distinguish between gn build.ninja and other generator's one.
	if _, ok := g.globals.nstate.LookupNodeByPath(g.fname); !ok {
		// no node for g.fname (e.g. "build.ninja").
		// so probably not build.ninja generated by gn.
		slog.InfoContext(ctx, "no manifest target, not gn?", "file", g.fname)
		return nil
	}

	// infer gn target.
	// gn target will be node that is phony target and contains ":"
	// in its name.
	// e.g.
	//
	//   build base$:base: phony obj/base/libbase.a
	//
	//   build obj/base/libbase.a: alink obj/base/base/allocator_check.o ...
	//   build obj/base/base/allocator_check.o: cxx ../../base/allocator/allocator_check.cc
	//
	// A edge generating the `target` (e.g. alink for `obj/base/libbase.a`)
	// will have gn target `base:base`.
	// Also explicit inputs of the edge also have the gn target.
	// e.g. cxx for `obj/base/base/allocator_check.o` have `base:base`.
	//
	// If there are several paths from gn targets, choose based on
	// rule's preference.
	//
	// e.g.
	//   build v8/tools/wasm$:wami: phony ./wami
	//
	//   build ./wami: link obj/v8/tools/wasm/wami/module-inspector.o ..
	//       ... obj/v8/v8_compiler/access-builder.o ..
	//
	//   build v8$:v8_compiler: phony obj/v8/v8_compiler.stamp
	//   build obj/v8/v8_compiler.stamp: stamp obj/v8/v8_compiler/access-builder.o o ..
	//
	// link for ./wami:        gn target v8/tools/wasm:wami
	// cxx for obj/v8/tools/wasm/wami/module-inspector.o:
	//                         gn target v8/tools/wasm:wami
	// stamp for obj/v8/v8_compiler.stamp:
	//                         gn target v8:v8_compiler
	// cxx for obj/v8/v8_compiler/access-builder.o:
	//                         gn target v8:v8_compiler
	//                         (prefer stamp over link)
	started := time.Now()
	nGNTargets := 0
	for _, p := range g.globals.nstate.PhonyNodes() {
		target := p.Path()
		if !strings.Contains(target, ":") {
			continue
		}
		e, ok := p.InEdge()
		if !ok {
			continue
		}
		nGNTargets++
		// gnTarget's phony inputs will use the gn target.
		for _, n := range e.Ins() {
			ne, ok := n.InEdge()
			if !ok {
				continue
			}
			g.globals.gnTargets[ne] = gnTarget{
				target: target,
				rule:   "phony",
				pref:   0,
			}

			rule := ne.RuleName()
			pref := rulePref(rule)
			for _, cn := range ne.Ins() {
				ce, ok := cn.InEdge()
				if !ok {
					continue
				}
				gt, ok := g.globals.gnTargets[ce]
				if ok && gt.pref <= pref {
					continue
				}
				g.globals.gnTargets[ce] = gnTarget{
					target: target,
					rule:   rule,
					pref:   pref,
				}
			}
		}
	}
	slog.InfoContext(ctx, "inferred gn targets", "gn_targets", nGNTargets, "edges", len(g.globals.gnTargets), "elapsed", time.Since(started))
	return nil
}

// Filename returns filename of build manifest (e.g. build.ninja).
func (g *Graph) Filename() string {
	return g.fname
}

// Binding returns top level binding.
func (g *Graph) Binding(name string) string {
	return g.globals.nstate.Binding(name)
}

// Filenames returns filenames of build manifest (all files loaded by build.ninja).
func (g *Graph) Filenames() []string {
	return g.globals.nstate.Filenames()
}

// ConfigProperties returns configuration properties.
func (g *Graph) ConfigProperties() map[string]string {
	return g.globals.stepConfig.Properties
}

func (g *Graph) NumTargets() int {
	return g.globals.nstate.NumNodes()
}

// Targets returns targets for ninja args.
// If args is not given, returns default build targets.
// It may return known targets even if some target is unknown.
func (g *Graph) Targets(ctx context.Context, args ...string) ([]build.Target, error) {
	nodes, err := g.globals.nstate.Targets(args)
	targets := make([]build.Target, 0, len(nodes))
	names := make([]string, 0, len(nodes))
	for _, n := range nodes {
		targets = append(targets, build.Target(n.ID()))
		names = append(names, n.Path())
	}
	slog.InfoContext(ctx, "resolved targets", "args", args, "targets", names, "err", err)
	return targets, err
}

// LookupTarget returns the target ID for a build-dir-relative target path.
func (g *Graph) LookupTarget(target string) (build.Target, bool) {
	n, ok := g.globals.nstate.LookupNodeByPath(target)
	if !ok {
		return 0, false
	}
	return build.Target(n.ID()), true
}

// IsDirOutput reports whether workspace-relative path p (without a trailing
// slash) is a declared directory output in the graph.
func (g *Graph) IsDirOutput(p path.Path) bool {
	return g.globals.dirOutputIdx()[p]&dirOutputExact != 0
}

// SpellcheckTarget finds closest target name from t.
func (g *Graph) SpellcheckTarget(t string) (string, error) {
	return g.globals.nstate.SpellcheckTarget(t)
}

// TargetPath returns workspace relative path of the target.
func (g *Graph) TargetPath(ctx context.Context, target build.Target) (string, error) {
	node, ok := g.globals.nstate.LookupNode(int(target))
	if !ok {
		return "", fmt.Errorf("invalid target %v", target)
	}
	return string(g.globals.targetPath(node)), nil
}

func (g *globals) targetPath(node *ninjautil.Node) path.Path {
	p := g.targetPaths[node.ID()]
	if p != "" {
		return p
	}
	p = g.targetPathOf(node.Path())
	g.targetPaths[node.ID()] = p
	return p
}

// targetPathOf returns the target path of a node whose path in the
// manifest is raw, without caching it.
func (g *globals) targetPathOf(raw string) path.Path {
	var p path.Path
	switch {
	case filepath.IsAbs(raw):
		p = path.Path(raw)
	case raw != "" && runtime.GOOS != "windows" && (g.path.BaseDir == "." || g.path.BaseDir == ""):
		// Avoid filepath.Join(".", raw), which always copies clean paths.
		p = path.New(raw)
	default:
		p = path.Path(filepath.ToSlash(filepath.Join(g.path.BaseDir, raw)))
	}
	// Cleaning strips a directory artifact's trailing slash; re-append it.
	if strings.HasSuffix(raw, "/") && !strings.HasSuffix(string(p), "/") {
		p += "/"
	}
	return p
}

// lookupNodeByTargetPath returns the node whose targetPath is p (workspace
// relative). It doesn't find a node whose path is not clean in build.ninja
// (e.g. "gen/./x.h").
func (g *globals) lookupNodeByTargetPath(ctx context.Context, p path.Path) (*ninjautil.Node, bool) {
	if g.buildDirPrefix != "" {
		if rel, ok := strings.CutPrefix(string(p), g.buildDirPrefix); ok {
			return g.nstate.LookupNodeByPath(rel)
		}
	}
	return g.nstate.LookupNodeByPath(g.path.MaybeToRelative(ctx, string(p)))
}

// dirPrefix returns dir followed by a slash if dir is a clean path other
// than ".", and "" otherwise. A clean path that starts with it is relative
// to dir after the prefix, as filepath.Rel would compute.
func dirPrefix(dir string) string {
	if dir == "" || dir == "." || string(path.New(dir)) != dir {
		return ""
	}
	return dir + "/"
}

// Edge returns a new Edge to build target (workspace relative), needed for next.
// top-level target will use nil for next.
func (g *Graph) Edge(ctx context.Context, target build.Target, next build.StepDef) (*build.Edge, error) {
	n, ok := g.globals.nstate.LookupNode(int(target))
	if !ok {
		return nil, build.ErrNoTarget
	}
	edge, ok := n.InEdge()
	if !ok {
		return nil, build.ErrTargetIsSource
	}
	v, seen := g.visited[edge]
	if v != nil {
		return v, build.ErrDuplicateStep
	}
	if edge.IsPhony() {
		for _, out := range edge.Outputs() {
			g.globals.phony[string(g.globals.targetPath(out))] = true
		}
	}
	stepDef := g.newStepDef(ctx, edge, next)
	edgeInputs := edge.TriggerInputs()
	inputs := make([]build.Target, 0, len(edgeInputs))
	for _, in := range edgeInputs {
		inputs = append(inputs, build.Target(in.ID()))
	}
	edgeOrderOnly := edge.Inputs()[len(edgeInputs):]
	orderOnly := make([]build.Target, 0, len(edgeOrderOnly))
	for _, in := range edgeOrderOnly {
		orderOnly = append(orderOnly, build.Target(in.ID()))
	}
	edgeOutputs := edge.Outputs()
	outputs := make([]build.Target, 0, len(edgeOutputs))
	for _, out := range edgeOutputs {
		outputs = append(outputs, build.Target(out.ID()))
	}
	edgeValidations := edge.Validations()
	validations := make([]build.Target, 0, len(edgeValidations))
	for _, v := range edgeValidations {
		validations = append(validations, build.Target(v.ID()))
	}
	edgeStepDef := &build.Edge{
		StepDef:     stepDef,
		Inputs:      inputs,
		OrderOnly:   orderOnly,
		Outputs:     outputs,
		Validations: validations,
	}
	g.visited[edge] = edgeStepDef
	if seen {
		// An earlier build visited the edge. A later visit of an
		// ignored target in this build needs the Edge.
		return edgeStepDef, build.ErrDuplicateStep
	}
	return edgeStepDef, nil
}

// ReleaseEdges releases the build.Edges (and their StepDefs) that Edge
// returned, while keeping which ninja edges were visited. The scheduler
// calls it when it has finished scheduling, so the StepDefs of finished
// steps can be collected during the build.
func (g *Graph) ReleaseEdges() {
	for e := range g.visited {
		g.visited[e] = nil
	}
}

// ReleaseUnscheduledEdgeBindings drops per-build variable bindings on every
// ninja edge that was not visited during scheduling.
func (g *Graph) ReleaseUnscheduledEdgeBindings() {
	g.globals.bindingsReleased.Store(true)
	for _, e := range g.globals.nstate.Edges() {
		if _, ok := g.visited[e]; !ok {
			e.ReleaseBindings()
		}
	}
}

// InputDeps returns input deps.
func (g *Graph) InputDeps(ctx context.Context) map[string][]string {
	return g.globals.stepConfig.InputDeps
}

// InputsRequiringClangScandeps returns inputs that requires clang scandeps.
func (g *Graph) InputsRequiringClangScandeps(ctx context.Context) []string {
	if g.globals.stepConfig.Scandeps == nil {
		return nil
	}
	return g.globals.stepConfig.Scandeps.InputsRequiringClang
}

// ClangScandeps returns clang scandeps mode.
func (g *Graph) ClangScandeps(ctx context.Context) string {
	if g.globals.stepConfig.Scandeps == nil {
		return ""
	}
	return g.globals.stepConfig.Scandeps.UseClang
}

// EnvConfig returns environment configuration for build steps.
func (g *Graph) EnvConfig(ctx context.Context) *build.EnvConfig {
	return g.globals.stepConfig.Env
}

// SandboxConfig returns sandbox configuration for build steps.
func (g *Graph) SandboxConfig(ctx context.Context) map[string]string {
	return g.globals.stepConfig.Sandbox
}

// StepLimits returns a map of maximum number of concurrent steps by pool name
// for legacy depth-only pools.
func (g *Graph) StepLimits(ctx context.Context) map[string]int {
	m := make(map[string]int)
	for k, v := range g.globals.nstate.Pools() {
		if v == nil || v.Depth() == 0 || hasActiveResources(v) {
			continue
		}
		m[k] = v.Depth()
	}
	return m
}

// ResourceLimits returns a map of weighted resource limits by pool name.
func (g *Graph) ResourceLimits(ctx context.Context) map[string]semaphore.Resources {
	m := make(map[string]semaphore.Resources)
	for k, v := range g.globals.nstate.Pools() {
		if !hasActiveResources(v) {
			continue
		}
		res := v.Resources()
		m[k] = semaphore.Resources{MemoryBytes: res.MemoryBytes, CPU: res.CPU}
	}
	return m
}

// CleanDead cleans dead generated files, and
// returns number of removed files and number of last generated files.
func (g *Graph) CleanDead(ctx context.Context) (int, int, error) {
	started := time.Now()
	var deads []path.Path
	dir := path.New(g.globals.path.AbsBase())
	genFiles := g.globals.hashFS.PreviouslyGeneratedFiles()

	// Normalize generated files to workspace-relative slash paths, dropping
	// any that escape the out dir (e.g. through a symlinked directory;
	// b/336667052).
	rels := make([]path.Path, 0, len(genFiles))
	for _, genFile := range genFiles {
		rel, err := genFile.Rel(dir)
		if err != nil {
			return len(deads), len(genFiles), err
		}
		if !filepath.IsLocal(string(rel)) {
			slog.WarnContext(ctx, "skip generated file not in out dir", "file", genFile)
			continue
		}
		rels = append(rels, rel)
	}

	// Sort so parents precede descendants (and deduplicate defensively).
	// HashFS.PreviouslyGeneratedFiles already omits same-cmdhash members of a
	// generated directory, so remaining nested entries come from different
	// steps and are judged on their own unless a dead ancestor was already
	// removed.
	slices.Sort(rels)
	rels = slices.Compact(rels)
	var deadRoots map[path.Path]struct{}
	for _, rel := range rels {
		if len(deadRoots) > 0 && hasDeadAncestor(rel, deadRoots) {
			continue
		}
		if !g.isDead(string(rel)) {
			continue
		}
		// RemoveAll so a dead dir output goes with its contents; a plain
		// Remove would fail on a non-empty directory.
		err := g.globals.hashFS.RemoveAll(ctx, string(dir), rel)
		if err != nil {
			// Best-effort: a dead output that can't be removed (e.g. held
			// open by another process on Windows) is left behind rather
			// than failing the build.
			slog.WarnContext(ctx, "cleandead: leave file", "file", rel, "err", err)
			continue
		}
		deads = append(deads, rel)
		if deadRoots == nil {
			deadRoots = make(map[path.Path]struct{})
		}
		deadRoots[rel] = struct{}{}
		slog.InfoContext(ctx, "deadfile", "file", rel)
	}
	var err error
	if len(deads) > 0 {
		err = g.globals.hashFS.Flush(ctx, string(dir), deads)
	}
	if err != nil {
		slog.WarnContext(ctx, "cleandead", "removed", len(deads), "total", len(genFiles), "elapsed", time.Since(started), "err", err)
	} else {
		slog.InfoContext(ctx, "cleandead", "removed", len(deads), "total", len(genFiles), "elapsed", time.Since(started))
	}
	return len(deads), len(genFiles), err
}

func hasDeadAncestor(rel path.Path, deadRoots map[path.Path]struct{}) bool {
	for d, prev := rel.Dir(), rel; d != "" && d != "." && d != "/" && d != prev; d, prev = d.Dir(), d {
		if _, ok := deadRoots[d]; ok {
			return true
		}
	}
	return false
}

// isDead reports fname is dead generated file or not.
// i.e. it is considered as dead if one of the following conditions is met.
//   - it is not used in current ninja build graph.
//   - if it is not generated by any step and not used by any steps.
//
// https://github.com/ninja-build/ninja/blob/a524bf3f6bacd1b4ad85d719eed2737d8562f27a/src/clean.cc#L141
func (g *Graph) isDead(fname string) bool {
	n, ok := g.globals.nstate.LookupNodeByPath(fname)
	if !ok {
		// Directory-output nodes are keyed with a trailing slash ("gen/")
		// but reach here slash-stripped ("gen"). Retry the slash form so a
		// referenced dir node is not reported dead and RemoveAll'd.
		n, ok = g.globals.nstate.LookupNodeByPath(fname + "/")
		if !ok {
			return true
		}
	}
	_, ok = n.InEdge()
	return !ok && !n.HasOut()
}
