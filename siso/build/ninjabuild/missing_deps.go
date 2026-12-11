// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjabuild

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/kelindar/bitmap"

	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/toolsupport/ninjautil"
)

// CheckMissingDeps checks if depInputs can be found in direct/indirect inputs.
// It returns whether any missing dependency is a known issue, and an error describing
// any missing dependencies found.
func (s *StepDef) CheckMissingDeps(ctx context.Context, depInputs []path.Path) (known bool, err error) {
	missing := s.missingDeps(ctx, depInputs)
	if len(missing) == 0 {
		return false, nil
	}
	outputPath, reason, known := s.knownMissingDeps(ctx)
	if !known {
		reason = "unknown"
	}
	desc := fmt.Sprintf("deps inputs have no dependencies from %q to %q - %s", outputPath, missing, reason)
	return known, errors.New(desc)
}

// knownMissingDeps returns the config path of the step's first output and
// whether the step config lists that output's missing dependencies as known.
func (s *StepDef) knownMissingDeps(ctx context.Context) (outputPath, reason string, known bool) {
	bpath := s.globals.path
	if len(s.edge.Outputs()) > 0 {
		out := path.New(bpath.MaybeFromRelative(ctx, s.edge.Outputs()[0].Path()))
		outputPath = toConfigPath(bpath, out)
	}
	reason, known = s.globals.stepConfig.MissingDeps[outputPath]
	return outputPath, reason, known
}

// UnreachableGeneratedFunc returns a per-step predicate that reports
// whether a path is produced by a non-phony edge in the build graph that
// no input of the step leads to. It returns false for every path on a step
// whose missing dependencies the step config lists as known.
func (s *StepDef) UnreachableGeneratedFunc(ctx context.Context) func(path.Path) bool {
	var reach inputReachability
	loaded, known := false, false
	return func(p path.Path) bool {
		node, ok := s.globals.lookupNodeByTargetPath(ctx, p)
		if !ok {
			return false
		}
		if edge, ok := node.InEdge(); !ok || edge.IsPhony() {
			return false
		}
		if !loaded {
			if len(s.globals.stepConfig.MissingDeps) > 0 {
				_, _, known = s.knownMissingDeps(ctx)
			}
			if !known {
				reach = s.inputReachability()
			}
			loaded = true
		}
		return !known && !reach.contains(uint32(node.ID()))
	}
}

// inputReachability holds the generated nodes reachable from a step's
// direct and indirect inputs. Leaf producer edges (whose inputs are all
// source files) record their output ids directly instead of occupying
// slots in closureCache.
type inputReachability struct {
	directSlice []uint32
	directSet   map[uint32]struct{}
	closures    []bitmap.Bitmap
}

// addDirect records a directly reachable node id, switching from a small
// slice to a map once the count grows past linear-scan size.
func (r *inputReachability) addDirect(id uint32) {
	if r.directSet != nil {
		r.directSet[id] = struct{}{}
		return
	}
	if slices.Contains(r.directSlice, id) {
		return
	}
	if len(r.directSlice) < 8 {
		r.directSlice = append(r.directSlice, id)
		return
	}
	r.directSet = make(map[uint32]struct{}, len(r.directSlice)+1)
	for _, prev := range r.directSlice {
		r.directSet[prev] = struct{}{}
	}
	r.directSlice = nil
	r.directSet[id] = struct{}{}
}

// contains reports whether id is in the step's reachable generated nodes.
func (r *inputReachability) contains(id uint32) bool {
	if r.directSet != nil {
		if _, ok := r.directSet[id]; ok {
			return true
		}
	} else if slices.Contains(r.directSlice, id) {
		return true
	}
	for _, c := range r.closures {
		if c.Contains(id) {
			return true
		}
	}
	return false
}

// inputReachability collects the direct leaf outputs and transitive
// closures of the edges that produce the step's inputs.
func (s *StepDef) inputReachability() inputReachability {
	var reach inputReachability
	var seenSlice []*ninjautil.Edge
	var seenSet map[*ninjautil.Edge]struct{}
	markSeen := func(e *ninjautil.Edge) bool {
		if seenSet != nil {
			if _, ok := seenSet[e]; ok {
				return false
			}
			seenSet[e] = struct{}{}
			return true
		}
		if slices.Contains(seenSlice, e) {
			return false
		}
		if len(seenSlice) < 8 {
			seenSlice = append(seenSlice, e)
			return true
		}
		seenSet = make(map[*ninjautil.Edge]struct{}, len(seenSlice)+1)
		for _, prev := range seenSlice {
			seenSet[prev] = struct{}{}
		}
		seenSlice = nil
		seenSet[e] = struct{}{}
		return true
	}

	for _, in := range s.edge.Inputs() {
		producer, ok := in.InEdge()
		if !ok || !markSeen(producer) {
			continue
		}
		if !hasGeneratedInput(producer) {
			for _, out := range producer.Outputs() {
				reach.addDirect(uint32(out.ID()))
			}
			continue
		}
		reach.closures = append(reach.closures, s.globals.closures.of(producer))
	}
	return reach
}

// hasGeneratedInput reports whether any input of edge is itself produced
// by an edge in the build graph.
func hasGeneratedInput(edge *ninjautil.Edge) bool {
	for _, in := range edge.Inputs() {
		if _, ok := in.InEdge(); ok {
			return true
		}
	}
	return false
}

// closureCache keeps the closures of up to maxClosures edges that produce
// an input of a step that UnreachableGeneratedFunc checked, and drops the
// least recently used one to make room. The closure of an edge is its
// outputs and its transitive inputs.
type closureCache struct {
	mu    sync.Mutex
	m     map[*ninjautil.Edge]*closure
	clock uint64
}

// closure is the closure of an edge. nodes is set before ready is closed.
type closure struct {
	ready    chan struct{}
	nodes    bitmap.Bitmap
	lastUsed uint64
}

const maxClosures = 256

// of returns the closure of edge. If another goroutine is walking from
// edge, of waits for its walk. A walk takes the closures that the cache
// keeps for the edges it reaches, instead of walking their inputs again.
func (c *closureCache) of(edge *ninjautil.Edge) bitmap.Bitmap {
	c.mu.Lock()
	c.clock++
	if cl, ok := c.m[edge]; ok {
		cl.lastUsed = c.clock
		c.mu.Unlock()
		<-cl.ready
		return cl.nodes
	}
	if c.m == nil {
		c.m = make(map[*ninjautil.Edge]*closure)
	}
	if len(c.m) >= maxClosures {
		c.evictLocked()
	}
	cl := &closure{ready: make(chan struct{}), lastUsed: c.clock}
	c.m[edge] = cl
	w := getInputWalker()
	defer putInputWalker(w)
	for e, known := range c.m {
		if known.nodes != nil {
			w.addKnown(e, known.nodes)
		}
	}
	c.mu.Unlock()

	w.walkFrom(edge)
	nodes := slices.Clone(w.reached)

	c.mu.Lock()
	cl.nodes = nodes
	c.clock++
	for _, e := range w.reused {
		if known, ok := c.m[e]; ok {
			known.lastUsed = c.clock
		}
	}
	c.mu.Unlock()
	close(cl.ready)
	return nodes
}

// evictLocked drops the least recently used closure.
func (c *closureCache) evictLocked() {
	var oldest *ninjautil.Edge
	var oldestUsed uint64
	for e, cl := range c.m {
		if oldest == nil || cl.lastUsed < oldestUsed {
			oldest, oldestUsed = e, cl.lastUsed
		}
	}
	delete(c.m, oldest)
}

// reset drops all cached closures. Called when the Ninja graph is
// reloaded so entries from the old graph are not retained.
func (c *closureCache) reset() {
	c.mu.Lock()
	clear(c.m)
	c.clock = 0
	c.mu.Unlock()
}

// missingDeps returns the deps in depInputs that are not direct/indirect
// inputs of the step, relative to the build dir, sorted.
func (s *StepDef) missingDeps(ctx context.Context, depInputs []path.Path) []string {
	g := s.globals
	w := getInputWalker()
	defer putInputWalker(w)
	var missing []string
	for _, dep := range depInputs {
		if node, ok := g.lookupNodeByTargetPath(ctx, dep); ok {
			w.markWanted(node)
		} else {
			// A dep that is not a node in build.ninja can't be an input.
			missing = append(missing, g.path.MaybeToRelative(ctx, string(dep)))
		}
	}
	if !w.walk(s.edge) {
		for _, dep := range depInputs {
			if node, ok := g.lookupNodeByTargetPath(ctx, dep); ok && !w.hasReached(node) {
				missing = append(missing, g.path.MaybeToRelative(ctx, string(dep)))
			}
		}
	}
	slices.Sort(missing)
	return slices.Compact(missing)
}

// inputWalker walks the transitive inputs of a step until it has reached
// all the wanted nodes. It is pooled so that its bitmaps keep their
// capacity across walks.
//
// wanted and reached are bitmap.Bitmap rather than maps because node ids
// are dense (ninjautil numbers the nodes 1..N when it loads build.ninja):
// a set of ids takes one bit per node, and a lookup indexes a word
// instead of hashing a key. A walk can reach tens of thousands of nodes
// and the check walks once per step, so the path-keyed maps it used
// before, built per walk, allocated ~190 GB in a Chromium build and added
// ~240 s of GC mark time (crbug.com/578308343). Set grows the bitmap on
// demand, and Clear zeroes only the words in use and keeps the capacity,
// so a pooled walker stops allocating after its first walks.
type inputWalker struct {
	wanted    bitmap.Bitmap // ids of the wanted nodes
	remaining int           // number of wanted nodes not reached yet
	reached   bitmap.Bitmap // ids of nodes reached
	queue     []*ninjautil.Edge

	// known are the closures that walkFrom takes as they are, and
	// knownOutputs the ids of their edges' first outputs.
	known        map[*ninjautil.Edge]bitmap.Bitmap
	knownOutputs bitmap.Bitmap
	// reused are the edges of the known closures that walkFrom took.
	reused []*ninjautil.Edge
}

var inputWalkerPool = sync.Pool{
	New: func() any { return &inputWalker{} },
}

func getInputWalker() *inputWalker {
	return inputWalkerPool.Get().(*inputWalker)
}

func putInputWalker(w *inputWalker) {
	// Clear zeroes a bitmap and keeps its capacity.
	w.wanted.Clear()
	w.remaining = 0
	w.reached.Clear()
	clear(w.queue)
	w.queue = w.queue[:0]
	clear(w.known)
	w.knownOutputs.Clear()
	clear(w.reused)
	w.reused = w.reused[:0]
	inputWalkerPool.Put(w)
}

// markWanted adds node to the nodes that walk looks for.
func (w *inputWalker) markWanted(node *ninjautil.Node) {
	if id := uint32(node.ID()); !w.wanted.Contains(id) {
		w.wanted.Set(id)
		w.remaining++
	}
}

// walk reaches the inputs of edge, and the inputs and outputs of the edges
// that produce them, transitively and breadth first, until no wanted node
// remains. It doesn't reach the outputs of edge itself. It reports whether
// it reached all the wanted nodes.
func (w *inputWalker) walk(edge *ninjautil.Edge) bool {
	w.reachInputs(edge)
	for i := 0; w.remaining > 0 && i < len(w.queue); i++ {
		w.reachInputs(w.queue[i])
	}
	return w.remaining == 0
}

// addKnown lets walkFrom take nodes as the closure of edge.
func (w *inputWalker) addKnown(edge *ninjautil.Edge, nodes bitmap.Bitmap) {
	if w.known == nil {
		w.known = make(map[*ninjautil.Edge]bitmap.Bitmap)
	}
	w.known[edge] = nodes
	w.knownOutputs.Set(uint32(edge.Outputs()[0].ID()))
}

// walkFrom reaches the outputs and all the transitive inputs of edge.
func (w *inputWalker) walkFrom(edge *ninjautil.Edge) {
	w.enqueue(edge)
	for i := 0; i < len(w.queue); i++ { //nolint:intrange // reachAllInputs grows the queue
		w.reachAllInputs(w.queue[i])
	}
}

// reachAllInputs reaches the inputs of edge and the closures of the edges
// that produce them: a known closure at once, any other by enqueuing its
// edge.
func (w *inputWalker) reachAllInputs(edge *ninjautil.Edge) {
	for _, in := range edge.Inputs() {
		if !w.markReached(in) {
			continue
		}
		producer, ok := in.InEdge()
		if !ok {
			continue
		}
		if nodes, ok := w.knownClosure(producer); ok {
			w.reached.Or(nodes)
			continue
		}
		w.enqueue(producer)
	}
}

// knownClosure returns the known closure of edge.
func (w *inputWalker) knownClosure(edge *ninjautil.Edge) (bitmap.Bitmap, bool) {
	if !w.knownOutputs.Contains(uint32(edge.Outputs()[0].ID())) {
		return nil, false
	}
	nodes, ok := w.known[edge]
	if ok {
		w.reused = append(w.reused, edge)
	}
	return nodes, ok
}

// hasReached reports whether walk reached node.
func (w *inputWalker) hasReached(node *ninjautil.Node) bool {
	return w.reached.Contains(uint32(node.ID()))
}

// reachInputs reaches the inputs of edge and enqueues the edges that
// produce them.
func (w *inputWalker) reachInputs(edge *ninjautil.Edge) {
	for _, in := range edge.Inputs() {
		if w.remaining == 0 {
			return
		}
		if !w.markReached(in) {
			continue
		}
		if producer, ok := in.InEdge(); ok {
			w.enqueue(producer)
		}
	}
}

// enqueue reaches the outputs of edge and queues edge to reach its inputs
// later. Since all its outputs are reached here, edge is queued only once.
func (w *inputWalker) enqueue(edge *ninjautil.Edge) {
	for _, out := range edge.Outputs() {
		w.markReached(out)
	}
	w.queue = append(w.queue, edge)
}

// markReached marks node reached, and reports whether it was not reached
// before.
func (w *inputWalker) markReached(node *ninjautil.Node) bool {
	id := uint32(node.ID())
	if w.reached.Contains(id) {
		return false
	}
	w.reached.Set(id)
	if w.wanted.Contains(id) {
		w.remaining--
	}
	return true
}
