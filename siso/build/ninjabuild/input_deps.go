// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjabuild

import (
	"context"
	"log/slog"
	stdpath "path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"go.chromium.org/build/siso/path"
)

type depPathPair struct{ dep, path string }

// for log missing input only once per path or depPathPair.
var knownMissingInputs sync.Map // {path or depPathPair} -> true

// inputDepsEntry is a value of globals.inputDepsMemo.
type inputDepsEntry struct {
	once   sync.Once
	stable bool
	// files are the expansion of the entry's input_deps if stable.
	files []path.Path
}

// expandInputs returns the files in paths and the files that their
// input_deps expand to, sorted and without duplicates. It leaves out
// labels and files that don't exist.
func (g *globals) expandInputs(ctx context.Context, paths []path.Path) []path.Path {
	var files []path.Path
	var expansions [][]path.Path
	for _, p := range paths {
		if !strings.Contains(string(p), ":") {
			if _, err := g.hashFS.Stat(ctx, g.path.WorkspaceRoot, p); err != nil {
				if _, loaded := knownMissingInputs.LoadOrStore(p, true); !loaded {
					// TODO(b/271783311): hard error for bad config
					slog.WarnContext(ctx, "missing input", "path", p)
				}
			} else {
				files = append(files, p)
			}
		}
		configPath := toConfigPath(g.path, p)
		if _, ok := g.stepConfig.InputDeps[configPath]; ok {
			expansions = append(expansions, g.inputDepsFiles(ctx, configPath))
		}
	}
	if len(expansions) == 0 {
		slices.Sort(files)
		return slices.Compact(files)
	}
	if len(expansions) == 1 && len(files) == 0 {
		return slices.Clone(expansions[0])
	}
	slices.Sort(files)
	return mergeSorted(append(expansions, slices.Compact(files)))
}

// inputDepsFiles returns the files that the input_deps of configPath
// expand to, sorted. It expands them once per build, unless the expansion
// checks a path that steps may create or remove. Callers must not modify
// the result.
func (g *globals) inputDepsFiles(ctx context.Context, configPath string) []path.Path {
	v, ok := g.inputDepsMemo.Load(configPath)
	if !ok {
		v, _ = g.inputDepsMemo.LoadOrStore(configPath, &inputDepsEntry{})
	}
	e := v.(*inputDepsEntry)
	var firstFiles []path.Path
	first := false
	e.once.Do(func() {
		// A canceled step must not leave a short expansion for others.
		firstFiles, e.stable = g.expandInputDeps(context.WithoutCancel(ctx), configPath)
		if e.stable {
			e.files = firstFiles
		}
		first = true
	})
	if !e.stable {
		if first && ctx.Err() == nil {
			return firstFiles
		}
		files, _ := g.expandInputDeps(ctx, configPath)
		return files
	}
	return e.files
}

// expandInputDeps returns the existing files that the input_deps of
// configPath expand to, sorted, and reports whether all the files it
// checked are source paths.
func (g *globals) expandInputDeps(ctx context.Context, configPath string) ([]path.Path, bool) {
	stable := true
	seen := map[path.Path]bool{fromConfigPath(ctx, g.path, configPath): true}
	var files []path.Path
	queue := []string{configPath}
	v1 := slog.Default().Enabled(ctx, slog.LevelDebug)
	for len(queue) > 0 {
		cpath := queue[0]
		queue = queue[1:]
		deps, ok := g.stepConfig.InputDeps[cpath]
		if !ok {
			continue
		}
		if v1 {
			slog.LogAttrs(ctx, slog.LevelDebug, "input-deps expand", slog.String("path", cpath))
		}
		for _, dep := range deps {
			depPath := fromConfigPath(ctx, g.path, dep)
			if seen[depPath] {
				continue
			}
			if !strings.Contains(string(depPath), ":") {
				stable = stable && g.isSourcePath(ctx, depPath)
				_, err := g.hashFS.Stat(ctx, g.path.WorkspaceRoot, depPath)
				if err != nil {
					if stable && g.hasSymlinkAncestor(ctx, depPath) {
						stable = false
					}
					if _, loaded := knownMissingInputs.LoadOrStore(depPathPair{dep, cpath}, true); !loaded {
						slog.WarnContext(ctx, "missing file in input-dep", "path", depPath, "from", cpath, "err", err)
					}
					continue
				}
				files = append(files, depPath)
			}
			seen[depPath] = true
			queue = append(queue, toConfigPath(g.path, depPath))
		}
	}
	slices.Sort(files)
	return files, stable
}

// isSourcePath reports whether no step creates or removes p: p is a clean
// local path outside the build dir, and no step outputs p or a dir that
// overlaps it.
func (g *globals) isSourcePath(ctx context.Context, p path.Path) bool {
	if g.nstate == nil {
		return false
	}
	s := string(p)
	if s == "" || s == "." || stdpath.Clean(s) != s || filepath.ToSlash(s) != s || !filepath.IsLocal(s) {
		return false
	}
	dir := stdpath.Clean(g.path.BaseDir)
	if dir == "" || dir == "." || !filepath.IsLocal(dir) || s == dir || strings.HasPrefix(s, dir+"/") {
		return false
	}
	if n, ok := g.lookupNodeByTargetPath(ctx, p); ok {
		if _, ok := n.InEdge(); ok {
			return false
		}
	}
	if g.overlapsDirOutput(p) {
		return false
	}
	return !g.sharesTargetPath(p)
}

// hasSymlinkAncestor reports whether any existing ancestor directory of p
// under WorkspaceRoot is a symlink. Missing paths under a symlink ancestor
// could resolve into the build dir once a step creates the target.
func (g *globals) hasSymlinkAncestor(ctx context.Context, p path.Path) bool {
	for d := p.Dir(); d != "" && d != "."; d = d.Dir() {
		if fi, err := g.hashFS.StatMtime(ctx, g.path.WorkspaceRoot, d); err == nil && fi.Target() != "" {
			return true
		}
	}
	return false
}

// mergeSorted merges strictly ascending lists into a new sorted list without
// duplicates. Each input list must be sorted and contain no duplicates.
func mergeSorted(lists [][]path.Path) []path.Path {
	// Drop empty slices and count total elements for pre-sizing.
	active := lists[:0]
	n := 0
	for _, l := range lists {
		if len(l) > 0 {
			active = append(active, l)
			n += len(l)
		}
	}
	if len(active) == 0 {
		return nil
	}
	if len(active) == 1 {
		return slices.Clone(active[0])
	}

	// Order active into a min-heap keyed by each slice's head element.
	for i := len(active)/2 - 1; i >= 0; i-- {
		siftDownSorted(active, i)
	}

	// Pop the smallest head element until a single non-empty slice remains.
	merged := make([]path.Path, 0, n)
	for len(active) > 1 {
		p := active[0][0]
		if len(merged) == 0 || merged[len(merged)-1] != p {
			merged = append(merged, p)
		}
		if len(active[0]) == 1 {
			last := len(active) - 1
			active[0] = active[last]
			active = active[:last]
		} else {
			active[0] = active[0][1:]
		}
		if len(active) > 1 {
			siftDownSorted(active, 0)
		}
	}

	// Append the last remaining slice directly, skipping a boundary duplicate.
	rem := active[0]
	if len(merged) > 0 && merged[len(merged)-1] == rem[0] {
		rem = rem[1:]
	}
	return append(merged, rem...)
}

// siftDownSorted restores the min-heap property of h starting at index i.
func siftDownSorted(h [][]path.Path, i int) {
	for {
		left := 2*i + 1
		if left >= len(h) {
			return
		}
		smallest := left
		if right := left + 1; right < len(h) && h[right][0] < h[left][0] {
			smallest = right
		}
		if h[i][0] <= h[smallest][0] {
			return
		}
		h[i], h[smallest] = h[smallest], h[i]
		i = smallest
	}
}
