// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjabuild

import (
	"context"
	"slices"

	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/toolsupport/ninjautil"
)

// nestedGroups is the expansion of a phony edge that is not an input group
// itself, with the phony edges in it that phonyGroup accepts cut out as
// groups, e.g. a phony of a module's generated deps and a toolchain phony.
// Together, the groups and paths (and the empty phony targets that exist)
// are the paths that replacePhony would append for the edge, without
// visited edges and seen paths.
type nestedGroups struct {
	// groups are the outermost phony edges in the expansion that
	// phonyGroup accepts, in replacePhony order.
	groups []phonySub
	// edges are the other non-empty phony edges in the expansion, with
	// the edge itself.
	edges []*ninjautil.Edge
	// targets are the targets of the non-shadowed phony edges in the
	// expansion that are not in groups, and those of groups.
	targets []path.Path
	// empties are the empty phony edges in the expansion, whose targets
	// replacePhony appends if they exist.
	empties []phonySub
	// shadowed are the phony edges in the expansion that are in an
	// earlier group or reached through another of their targets before.
	// replacePhony would only mark their targets seen, unless the step
	// doesn't use the group and a step input stops replacePhony from
	// reaching them in the group: e.g. W: G1 S with G1 -> P -> S, for a
	// step with inputs W and P that can't use G1.
	shadowed []phonySub
	// paths are the leaves of edges in replacePhony order, without
	// duplicates.
	paths []path.Path
}

// nestedGroupsOf returns the nested groups of e.edge, or nil if it has
// none, or if a phony target in its expansion outside the groups may be
// the target path of another node too, which replacePhony may skip or
// expand depending on the order. It is computed once per edge.
func (g *globals) nestedGroupsOf(e *phonyMemoEntry, minGroup int) *nestedGroups {
	e.nestedOnce.Do(func() {
		if g.nestedPaths.Load() >= maxGroupPaths {
			return
		}
		n := &nestedGroups{}
		if !g.collectNested(e, minGroup, make(map[*ninjautil.Edge]bool), make(map[path.Path]bool), n) || len(n.groups) == 0 {
			return
		}
		// bound the memo like the group path lists.
		size := int64(len(n.paths) + len(n.targets) + len(n.edges) + len(n.shadowed))
		if !takeGroupBudget(&g.nestedPaths, size) {
			return
		}
		n.groups = slices.Clip(n.groups)
		n.edges = slices.Clip(n.edges)
		n.targets = slices.Clip(n.targets)
		n.empties = slices.Clip(n.empties)
		n.shadowed = slices.Clip(n.shadowed)
		n.paths = slices.Clip(n.paths)
		e.nested = n
	})
	return e.nested
}

// collectNested adds the expansion of e.edge to n like mergePhonyEntry,
// but adds the phony edges that phonyGroup accepts as groups, and marks
// them visited like markPhonyVisited instead of expanding them. It
// returns false if a phony target outside the groups is the target path
// of another node too, or is an output of an empty phony edge with
// several outputs: replacePhony stats the output through which it first
// reaches the edge, which may be another one with the step's inputs.
func (g *globals) collectNested(e *phonyMemoEntry, minGroup int, visited map[*ninjautil.Edge]bool, seen map[path.Path]bool, n *nestedGroups) bool {
	exp := g.phonyExpansionOf(e)
	visited[e.edge] = true
	n.edges = append(n.edges, e.edge)
	li := 0
	for _, sub := range exp.subs {
		n.paths = appendUnseen(n.paths, seen, exp.leaves[li:sub.at])
		li = int(sub.at)
		// If a leaf has the target path of a phony edge, replacePhony
		// skips the one that comes later, and the target path is
		// one of another node, which sharesTargetPath of the phony
		// target (or phonyGroup, if in a group) checks. Otherwise,
		// paths are only skipped as duplicates.
		if g.sharesTargetPath(sub.target) {
			return false
		}
		if seen[sub.target] {
			continue
		}
		seen[sub.target] = true
		if visited[sub.edge] {
			n.shadowed = append(n.shadowed, sub)
			continue
		}
		n.targets = append(n.targets, sub.target)
		switch {
		case sub.entry == nil:
			if len(sub.edge.Outputs()) > 1 {
				return false
			}
			visited[sub.edge] = true
			n.empties = append(n.empties, sub)
		case g.phonyGroup(sub.entry, minGroup) != nil:
			g.markPhonyVisited(visited, sub.entry)
			n.groups = append(n.groups, sub)
		default:
			if !g.collectNested(sub.entry, minGroup, visited, seen, n) {
				return false
			}
		}
	}
	n.paths = appendUnseen(n.paths, seen, exp.leaves[li:])
	return true
}

// appendNestedGroups appends the expansion n of a phony input of a step
// that is not visited yet: the groups of n not visited yet to groups, and
// the rest (appendNestedRest) to inputs.
func (g *globals) appendNestedGroups(ctx context.Context, n *nestedGroups, visited map[*ninjautil.Edge]bool, seen map[path.Path]bool, inputs []path.Path, groups []execute.InputGroup) ([]path.Path, []execute.InputGroup) {
	for _, sub := range n.groups {
		if visited[sub.edge] {
			continue
		}
		g.markPhonyVisited(visited, sub.entry)
		groups = append(groups, execute.InputGroup{Key: sub.entry.groupKey, Name: string(sub.target), Paths: sub.entry.group, Nested: true})
	}
	return g.appendNestedRest(ctx, n, visited, seen, inputs), groups
}

// appendNestedRest appends the paths of n not in seen and the empty phony
// targets of n that exist and are not visited yet to inputs. It marks the
// edges of n visited and its phony targets seen, as replacePhony would,
// and expands the shadowed edges of n whose targets are not seen yet
// with replacePhony, which only marks them seen if they are visited.
// With its groups, the paths of inputs and groups together are then the
// same set as with replacePhony, since visited edges are already expanded
// or in groups, and seen paths in inputs, or the targets of such edges.
func (g *globals) appendNestedRest(ctx context.Context, n *nestedGroups, visited map[*ninjautil.Edge]bool, seen map[path.Path]bool, inputs []path.Path) []path.Path {
	for _, edge := range n.edges {
		visited[edge] = true
	}
	for _, t := range n.targets {
		seen[t] = true
	}
	inputs = appendUnseen(inputs, seen, n.paths)
	for _, sub := range n.empties {
		inputs = replacePhony(ctx, g, visited, seen, sub.target, sub.edge, false, inputs)
	}
	for _, sub := range n.shadowed {
		if seen[sub.target] {
			continue
		}
		seen[sub.target] = true
		if !visited[sub.edge] {
			inputs = expandPhony(ctx, g, visited, seen, sub.target, sub.edge, false, nil, inputs)
		}
	}
	return inputs
}

// appendNestedExpandedGroups is appendNestedGroups for ExpandedInputGroups,
// with the checks of usableExpandedGroup per group. It expands the groups
// that s can't use with replacePhony, as ExpandedInputs would.
func (s *StepDef) appendNestedExpandedGroups(ctx context.Context, n *nestedGroups, usable func(key any) bool, visited map[*ninjautil.Edge]bool, seen map[path.Path]bool, inputs []path.Path, groups []execute.InputGroup) ([]path.Path, []execute.InputGroup) {
	var flat []phonySub
	for _, sub := range n.groups {
		if visited[sub.edge] {
			continue
		}
		x := s.usableExpandedGroup(ctx, sub.entry, usable)
		if x == nil {
			flat = append(flat, sub)
			continue
		}
		inputs, groups = s.appendExpandedGroup(sub.entry, x, sub.target, true, visited, seen, inputs, groups)
	}
	// Expand rejected groups as replacePhony would. If it doesn't reach
	// a sub-phony in such a group, because a step input is a phony
	// between them, appendNestedRest expands the sub-phony if the
	// wrapper has it too (shadowed).
	for _, sub := range flat {
		inputs = expandPhony(ctx, s.globals, visited, seen, sub.target, sub.edge, false, nil, inputs)
	}
	inputs = s.globals.appendNestedRest(ctx, n, visited, seen, inputs)
	return inputs, groups
}
