// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjautil

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"

	"go.chromium.org/build/siso/mmapfile"
	"go.chromium.org/build/siso/scandeps"
	"go.chromium.org/build/siso/sync/semaphore"
)

var (
	// The default pool is used when no other pool is specified. It has no limit on the number of concurrent actions.
	defaultPool = newPool("", 0)
	// The console pool allows tasks access to stdin/stdout/stderr, thus is limited to one concurrent action.
	consolePool = newPool("console", 1)
	// The phony rule is used to "alias" targets to another name. We implement this as a "rule" that just takes
	// the specified targets as inputs, produces no outputs, runs no command.
	phonyRule = &rule{name: "phony"}
)

// ErrInvalidResources indicates a malformed or out-of-range ninja `resources`
// specification.
var ErrInvalidResources = errors.New("invalid resources")

// Resources holds parsed resource capacities or requirements (memory in bytes,
// CPU threads) from a ninja `resources` variable.
type Resources struct {
	MemoryBytes int64
	CPU         int64
}

// String formats r in ninja `resources` syntax (implements fmt.Stringer).
func (r Resources) String() string {
	var dims []string
	if r.MemoryBytes > 0 {
		dims = append(dims, "memory:"+semaphore.FormatMemoryBytes(r.MemoryBytes))
	}
	if r.CPU > 0 {
		dims = append(dims, fmt.Sprintf("cpu:%d", r.CPU))
	}
	return strings.Join(dims, ",")
}

// ParseMemoryBytes parses a positive byte quantity with an optional unit suffix
// (B, KiB, MiB, GiB, TiB, KB, MB, GB, TB). A bare integer is interpreted as
// bytes.
func ParseMemoryBytes(s string) (int64, error) {
	if s == "" {
		return 0, fmt.Errorf("%w: empty memory value", ErrInvalidResources)
	}
	type suffixUnit struct {
		suffix string
		mult   int64
	}
	units := []suffixUnit{
		{"TiB", 1 << 40},
		{"GiB", 1 << 30},
		{"MiB", 1 << 20},
		{"KiB", 1 << 10},
		{"TB", 1000 * 1000 * 1000 * 1000},
		{"GB", 1000 * 1000 * 1000},
		{"MB", 1000 * 1000},
		{"KB", 1000},
		{"B", 1},
	}
	numStr := s
	mult := int64(1)
	for _, u := range units {
		if trimmed, ok := strings.CutSuffix(s, u.suffix); ok {
			numStr = trimmed
			mult = u.mult
			break
		}
	}
	uval, err := strconv.ParseUint(numStr, 10, 63)
	if err != nil {
		return 0, fmt.Errorf("%w: invalid memory value %q: %w", ErrInvalidResources, s, err)
	}
	if uval == 0 {
		return 0, fmt.Errorf("%w: memory must be > 0, got %q", ErrInvalidResources, s)
	}
	val := int64(uval)
	if val > math.MaxInt64/mult {
		return 0, fmt.Errorf("%w: memory value %q overflows int64", ErrInvalidResources, s)
	}
	return val * mult, nil
}

// ParseResources parses a comma-separated `<dim>:<value>` resource
// specification with no whitespace. Known dimensions are "memory" (bytes, with
// optional B/KiB/MiB/GiB/TiB/KB/MB/GB/TB suffix; bare integer = bytes) and
// "cpu" (positive integer threads). Unknown dimensions with non-negative
// integer values and an optional ASCII letter unit suffix are ignored with a
// debug log.
func ParseResources(ctx context.Context, s string) (Resources, error) {
	if s == "" {
		return Resources{}, fmt.Errorf("%w: empty resources", ErrInvalidResources)
	}
	if strings.ContainsAny(s, " \t\r\n") {
		return Resources{}, fmt.Errorf("%w: whitespace not allowed in %q", ErrInvalidResources, s)
	}
	var res Resources
	var seenMemory, seenCPU bool
	for part := range strings.SplitSeq(s, ",") {
		key, valStr, ok := strings.Cut(part, ":")
		if !ok || key == "" || valStr == "" {
			return Resources{}, fmt.Errorf("%w: invalid entry %q in %q", ErrInvalidResources, part, s)
		}
		switch key {
		case "memory":
			if seenMemory {
				return Resources{}, fmt.Errorf("%w: duplicate dimension %q in %q", ErrInvalidResources, key, s)
			}
			memBytes, err := ParseMemoryBytes(valStr)
			if err != nil {
				return Resources{}, fmt.Errorf("resource %q in %q: %w", key, s, err)
			}
			res.MemoryBytes = memBytes
			seenMemory = true
		case "cpu":
			if seenCPU {
				return Resources{}, fmt.Errorf("%w: duplicate dimension %q in %q", ErrInvalidResources, key, s)
			}
			uval, err := strconv.ParseUint(valStr, 10, 63)
			if err != nil {
				return Resources{}, fmt.Errorf("%w: invalid integer value for %q in %q: %w", ErrInvalidResources, key, s, err)
			}
			if uval == 0 {
				return Resources{}, fmt.Errorf("%w: resource %q must be > 0, got %d in %q", ErrInvalidResources, key, uval, s)
			}
			res.CPU = int64(uval)
			seenCPU = true
		default:
			numEnd := 0
			for numEnd < len(valStr) && valStr[numEnd] >= '0' && valStr[numEnd] <= '9' {
				numEnd++
			}
			if _, err := strconv.ParseUint(valStr[:numEnd], 10, 63); err != nil {
				return Resources{}, fmt.Errorf("%w: invalid value for %q in %q: %w", ErrInvalidResources, key, s, err)
			}
			for i := numEnd; i < len(valStr); i++ {
				c := valStr[i]
				if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') {
					return Resources{}, fmt.Errorf("%w: invalid unit suffix for %q in %q", ErrInvalidResources, key, s)
				}
			}
			if slog.Default().Enabled(ctx, slog.LevelDebug) {
				slog.LogAttrs(ctx, slog.LevelDebug, "ignoring unknown resource dimension",
					slog.String("key", key),
					slog.String("value", valStr))
			}
		}
	}
	return res, nil
}

// A Pool limits the number of concurrently running actions.
type Pool struct {
	// Name identifies how this pool is referred to from rules or build statements.
	name string
	// Depth is the maximum number of actions allowed to run concurrently.
	depth int
	// resources holds weighted resource capacities if declared via `resources = ...`.
	resources    Resources
	hasResources bool
}

// Name returns the pool name.
func (p *Pool) Name() string {
	return p.name
}

// Depth returns the depth of the pool.
func (p *Pool) Depth() int {
	return p.depth
}

// Resources returns the weighted resource capacities of the pool.
func (p *Pool) Resources() Resources {
	return p.resources
}

// HasResources reports whether the pool declared a `resources` specification.
func (p *Pool) HasResources() bool {
	return p.hasResources
}

func newPool(name string, depth int) *Pool {
	return &Pool{name: name, depth: depth}
}

// State contains all information in a scope about Ninja primitives relevant during execution time,
// such as pools, edges (= actions) and variable bindings.
type State struct {
	// Pools map from pool name to *Pool.
	pools sync.Map // string:poolName -> *Pool

	// Paths map from target name (or pathname used in build's inputs/outputs) to *Node.
	// nodeMap is used during parse and lookup by path, and freeze it in nodes.
	nodeMap *nodeMap
	nodes   []*Node
	// dirOutputs are output nodes whose path ends in "/", collected during
	// freeze so callers need not rescan.
	dirOutputs []*Node

	scope *fileScope

	mu sync.Mutex // protects edges, defaults, filenames

	// Edges is a list of all actions defined in the Ninja file.
	edges []*Edge
	// Defaults is a list of default targets, i.e. those built if the user does not specify targets to build.
	defaults []*Node
	// Filenames parsed by the parser (e.g. build.ninja and its subninja etc.)
	filenames []string

	// mmaps pins file-backed byte slices alive for the lifetime of State,
	// because Edge.env.buf and binding evalStrings hold sub-slices into them.
	mmaps [][]byte
	// allocs holds buffers from mmapfile.Alloc, which Close frees.
	allocs [][]byte

	// zstdBufs pools off-heap buffers for compressed Ninja files up to
	// zstdBufPoolMax, keyed by allocation size, and is cleared by Close.
	zstdBufMu sync.Mutex
	zstdBufs  map[int][][]byte

	// streamBufs and streamStatements are reused across frames and cleared
	// by Close.
	streamMu         sync.Mutex
	streamBufs       [][]byte
	streamStatements [][]statement

	zstdDecMu sync.Mutex
	zstdDec   *zstd.Decoder

	outEdgesOnce sync.Once
	outEdgeIdx   []int
	outEdges     []*Edge
}

// addMmap registers a mmap'd buffer for release on Close.
func (s *State) addMmap(buf []byte) {
	if len(buf) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mmaps = append(s.mmaps, buf)
}

// addAlloc registers a buffer from mmapfile.Alloc for release on Close.
func (s *State) addAlloc(buf []byte) {
	if len(buf) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.allocs = append(s.allocs, buf)
}

// zstdBufMinSize is the smallest pooled off-heap buffer for compressed Ninja
// files (64 KiB, matching Windows's VirtualAlloc granularity).
const zstdBufMinSize = 64 << 10

// zstdBufPoolMax is the largest compressed Ninja file size whose off-heap
// buffer is pooled and reused across files. Larger files get a dedicated
// mmapfile.Alloc that putZstdBuf frees as soon as parseFile finishes so they
// do not stay resident through Load and nodeMap.freeze.
var zstdBufPoolMax = 2 << 20

// zstdBuf holds an off-heap buffer for reading a compressed Ninja file.
// Callers must pass it back to State.putZstdBuf once parsing finishes.
type zstdBuf struct {
	data    []byte
	backing []byte // exact slice from mmapfile.Alloc; nil for empty or heap fallback
	pooled  bool   // true when backing is tracked in State.allocs and reusable
}

// zstdBufAllocSize rounds n up to a power-of-two size class for pooled
// compressed Ninja buffers, at least zstdBufMinSize (clamped to zstdBufPoolMax).
func zstdBufAllocSize(n int) int {
	size := 1 << bits.Len(uint(n-1))
	if minSize := min(zstdBufMinSize, zstdBufPoolMax); size < minSize {
		size = minSize
	}
	if size > zstdBufPoolMax {
		size = zstdBufPoolMax
	}
	return size
}

// getZstdBuf returns a buffer of n bytes outside the Go heap for a compressed
// Ninja file. Buffers up to zstdBufPoolMax are pooled by size class, reused
// across files, and freed by Close; larger files get a dedicated mapping that
// putZstdBuf frees immediately when parseFile returns.
func (s *State) getZstdBuf(ctx context.Context, n int) zstdBuf {
	if n <= 0 {
		return zstdBuf{}
	}
	if n > zstdBufPoolMax {
		buf, err := mmapfile.Alloc(n)
		if err != nil {
			slog.WarnContext(ctx, "failed to allocate off-heap zstd buffer, using heap", "bytes", n, "err", err)
			return zstdBuf{data: make([]byte, n)}
		}
		return zstdBuf{data: buf, backing: buf}
	}
	allocSize := zstdBufAllocSize(n)
	s.zstdBufMu.Lock()
	if stack := s.zstdBufs[allocSize]; len(stack) > 0 {
		backing := stack[len(stack)-1]
		s.zstdBufs[allocSize] = stack[:len(stack)-1]
		s.zstdBufMu.Unlock()
		return zstdBuf{data: backing[:n:n], backing: backing, pooled: true}
	}
	s.zstdBufMu.Unlock()
	backing, err := mmapfile.Alloc(allocSize)
	if err != nil {
		slog.WarnContext(ctx, "failed to allocate off-heap zstd buffer, using heap", "bytes", allocSize, "err", err)
		return zstdBuf{data: make([]byte, n)}
	}
	s.addAlloc(backing)
	return zstdBuf{data: backing[:n:n], backing: backing, pooled: true}
}

// putZstdBuf releases a buffer returned by getZstdBuf. Pooled buffers return
// to the pool for reuse; dedicated large buffers are freed back to the OS
// immediately.
func (s *State) putZstdBuf(ctx context.Context, zb zstdBuf) {
	if len(zb.backing) == 0 {
		return
	}
	if !zb.pooled {
		if err := mmapfile.Free(zb.backing); err != nil {
			slog.WarnContext(ctx, "failed to free zstd buffer", "bytes", len(zb.backing), "err", err)
		}
		return
	}
	s.zstdBufMu.Lock()
	if s.zstdBufs == nil {
		s.zstdBufs = make(map[int][][]byte)
	}
	s.zstdBufs[len(zb.backing)] = append(s.zstdBufs[len(zb.backing)], zb.backing)
	s.zstdBufMu.Unlock()
}

// Close releases any mmap'd manifest buffers still registered on the state.
// Load and LoadSingle release them automatically, so Close is normally a
// no-op. Close is idempotent.
func (s *State) Close() error {
	s.zstdDecMu.Lock()
	if s.zstdDec != nil {
		s.zstdDec.Close()
		s.zstdDec = nil
	}
	s.zstdDecMu.Unlock()
	s.streamMu.Lock()
	s.streamBufs = nil
	s.streamStatements = nil
	s.streamMu.Unlock()
	s.zstdBufMu.Lock()
	s.zstdBufs = nil
	s.zstdBufMu.Unlock()
	s.mu.Lock()
	mmaps, allocs := s.mmaps, s.allocs
	s.mmaps, s.allocs = nil, nil
	s.mu.Unlock()
	var errs []error
	for _, buf := range mmaps {
		if err := mmapfile.Unmap(buf); err != nil {
			errs = append(errs, err)
		}
	}
	for _, buf := range allocs {
		if err := mmapfile.Free(buf); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// NewState creates new state.
func NewState() *State {
	s := &State{
		nodeMap: newNodeMap(),
		scope:   newFileScope(),
	}
	s.pools.Store("", defaultPool)
	s.pools.Store("console", consolePool)
	return s
}

func (s *State) addPool(pool *Pool) {
	s.pools.Store(pool.name, pool)
}

// edgePool returns the pool that the edge's bindings name, or the default
// pool if they name none.
func (s *State) edgePool(edge *Edge) (*Pool, bool) {
	val, ok := edge.env.lookupVar([]byte("pool"))
	pool, _, found := s.resolvePool(val.v, ok, edge.rule, edge.scope, edge.pos)
	return pool, found
}

// resolvePool resolves an edge's pool from an optional build-level pool
// binding, falling back to rule and file scope bindings. When ok is false,
// name holds the unresolved pool name.
func (s *State) resolvePool(poolName []byte, hasBuildPool bool, rule *rule, scope *fileScope, pos int) (pool *Pool, name []byte, ok bool) {
	if !hasBuildPool {
		poolKey := []byte("pool")
		if val, found := rule.lookupVar(-1, poolKey); found {
			poolName, hasBuildPool = val.v, true
		} else if scope != nil {
			if val, found := scope.lookupVar(pos, poolKey); found {
				poolName, hasBuildPool = val.v, true
			}
		}
	}
	if !hasBuildPool || len(poolName) == 0 {
		return defaultPool, nil, true
	}
	pool, ok = s.lookupPool(poolName)
	return pool, poolName, ok
}

func (s *State) lookupPool(poolName []byte) (*Pool, bool) {
	p, ok := s.pools.Load(string(poolName))
	if !ok {
		return nil, false
	}
	return p.(*Pool), ok
}

// Pools returns a map of pools
func (s *State) Pools() map[string]*Pool {
	m := make(map[string]*Pool)
	s.pools.Range(func(key, value any) bool {
		poolName := key.(string)
		pool := value.(*Pool)
		m[poolName] = pool
		return true
	})
	return m
}

// NumNodes returns a number of nodes.
func (s *State) NumNodes() int {
	return len(s.nodes)
}

// LookupNode returns a node.
func (s *State) LookupNode(id int) (*Node, bool) {
	if id <= 0 || id >= len(s.nodes) {
		return nil, false
	}
	return s.nodes[id], true
}

// LookupNodeByPath returns a node.
func (s *State) LookupNodeByPath(path string) (*Node, bool) {
	n, ok := s.nodeMap.lookup(path)
	return n, ok
}

// DirOutputs returns the directory-output nodes (path ends in "/"), collected
// during parse. Empty for builds with none, so callers can skip a node scan.
func (s *State) DirOutputs() []*Node {
	return s.dirOutputs
}

// AllNodes returns all nodes.
func (s *State) AllNodes() []*Node {
	var nodes []*Node
	for _, node := range s.nodes {
		if node == nil {
			continue
		}
		nodes = append(nodes, node)
	}
	return nodes
}

// OutEdges returns out-edges of the node.
// Reverse edges are computed lazily on the first call for a node with out-edges.
func (s *State) OutEdges(n *Node) []*Edge {
	if n == nil || !n.HasOut() || len(s.nodes) == 0 {
		return nil
	}
	s.outEdgesOnce.Do(s.buildOutEdges)
	id := int(n.id)
	if id <= 0 || id >= len(s.outEdgeIdx) || s.nodes[id] != n {
		return nil
	}
	start := s.outEdgeIdx[id-1]
	end := s.outEdgeIdx[id]
	if start == end {
		return nil
	}
	return s.outEdges[start:end:end]
}

func (s *State) buildOutEdges() {
	idx := make([]int, len(s.nodes))
	for _, edge := range s.edges {
		for _, in := range edge.Inputs() {
			idx[in.id]++
		}
	}
	total := 0
	for i, count := range idx {
		idx[i] = total
		total += count
	}
	outEdges := make([]*Edge, total)
	for _, edge := range s.edges {
		for _, in := range edge.Inputs() {
			pos := idx[in.id]
			outEdges[pos] = edge
			idx[in.id] = pos + 1
		}
	}
	s.outEdgeIdx = idx
	s.outEdges = outEdges
}

// RootNodes returns root nodes, that are nodes without output actions.
// (Hence can be considered final artifacts, i.e. other nodes will not use root nodes as inputs.)
func (s *State) RootNodes() ([]*Node, error) {
	var roots []*Node
	for _, e := range s.edges {
		for _, out := range e.Outputs() {
			if !out.HasOut() {
				roots = append(roots, out)
			}
		}
	}
	if len(s.edges) != 0 && len(roots) == 0 {
		return nil, fmt.Errorf("could not determine root nodes of build graph")
	}
	return roots, nil
}

// DefaultNodes returns default nodes.
func (s *State) DefaultNodes() ([]*Node, error) {
	ns := s.defaults
	if len(ns) > 0 {
		return ns, nil
	}
	return s.RootNodes()
}

// Targets returns target nodes for given args.
// If args is empty, returns default nodes.
// If arg has ^-suffix, it is treated as source of target.
// e.g. "foo.cc^" will be "foo.o", which is generated from foo.cc
func (s *State) Targets(args []string) ([]*Node, error) {
	if len(args) == 0 {
		return s.DefaultNodes()
	}
	var errs []error
	nodes := make([]*Node, 0, len(args))
	resolvedSeen := make(map[*Node]struct{})
	for _, t := range args {
		t := filepath.ToSlash(filepath.Clean(t))
		if strings.HasSuffix(t, "^") {
			seen := make(map[string]bool)
			n, ok := s.hatTarget(t, seen)
			if !ok {
				errs = append(errs, UnknownTargetError{t})
				continue
			}
			outs := s.OutEdges(n)
			if len(outs) == 0 {
				// TODO(b/289309062): deps log first reverse deps node?
				errs = append(errs, fmt.Errorf("no outs for %q", t))
				continue
			}
			// incompatible with ninja
			// - https://ninja-build.org/manual.html#_running_ninja
			//   ninja just uses the first output of some rule
			//   containing the source
			// siso uses all outputs.
			// b/396522989
			for _, edge := range outs {
				outputs := edge.Outputs()
				if len(outputs) == 0 {
					return nil, fmt.Errorf("out edge of %q has no output", t)
				}
				resolved := s.resolvePhony(outputs[0], resolvedSeen)
				nodes = append(nodes, resolved...)
			}
			continue
		}
		n, ok := s.LookupNodeByPath(t)
		if !ok {
			errs = append(errs, UnknownTargetError{t})
			continue
		}
		nodes = append(nodes, n)
	}
	return nodes, errors.Join(errs...)
}

func (s *State) resolvePhony(n *Node, seen map[*Node]struct{}) []*Node {
	if _, ok := seen[n]; ok {
		return nil
	}
	seen[n] = struct{}{}

	inEdge, ok := n.InEdge()
	if !ok || !inEdge.IsPhony() {
		return []*Node{n}
	}

	var realNodes []*Node
	for _, outEdge := range s.OutEdges(n) {
		for _, outNode := range outEdge.Outputs() {
			realNodes = append(realNodes, s.resolvePhony(outNode, seen)...)
		}
	}
	return realNodes
}

// Special syntax: "foo.cc^" means "the first output of foo.cc".
// for header file, try to find one of the source file which has
// a direct #include for the header.
// i.e. "foo.h^" will be equivalent with "foo.cc^"
func (s *State) hatTarget(t string, seen map[string]bool) (*Node, bool) {
	ctx := context.Background() // TODO: take from caller.
	if seen[t] {
		return nil, false
	}
	seen[t] = true
	t = strings.TrimSuffix(t, "^")
	n, ok := s.LookupNodeByPath(t)
	if ok {
		return n, true
	}
	switch filepath.Ext(t) {
	case ".h", ".hxx", ".hpp", ".inc":
	default:
		return nil, false
	}
	// special handling for header file.
	_, err := os.Stat(t)
	if err != nil {
		// file not exist
		return nil, false
	}
	incname := filepath.Base(t)
	dirname := filepath.Dir(t)
	// check the file include the header file.
	// TODO: use hashfs here?
	dirents, err := os.ReadDir(dirname)
	if err != nil {
		return nil, false
	}
	files := make(map[string]bool)
	for _, dirent := range dirents {
		files[dirent.Name()] = true
	}
	tbase := strings.TrimSuffix(t, filepath.Ext(t))

	checkNode := func(fname string) (*Node, bool) {
		buf, err := os.ReadFile(fname)
		if err != nil {
			return nil, false
		}
		includes, _, err := scandeps.CPPScan(ctx, fname, buf)
		if err != nil {
			return nil, false
		}
		for _, inc := range includes {
			// inc should be `"foo.h"` or `<foo.h>`
			switch inc[len(inc)-1] {
			case '"', '>':
				inc = inc[1 : len(inc)-1]
			default:
				continue
			}
			if filepath.Base(inc) == incname {
				n, ok := s.LookupNodeByPath(fname)
				if ok {
					return n, true
				}
				switch filepath.Ext(fname) {
				case ".h", ".hxx", ".hpp", ".inc":
					n, ok := s.hatTarget(fname, seen)
					if ok {
						return n, true
					}
				}
			}
		}
		return nil, false
	}
	// prefer same stem, test or unittest.
	sourceExts := []string{".cc", "_test.cc", "_unittest.cc", ".c", ".cxx", ".cpp", ".m", ".mm", ".S"}
	for _, ext := range sourceExts {
		tt := tbase + ext
		delete(files, filepath.Base(tt))
		n, ok := checkNode(tt)
		if ok {
			return n, true
		}
	}
	var filenames []string
	for fname := range files {
		filenames = append(filenames, fname)
	}
	sort.Strings(filenames)
	for _, fname := range filenames {
		n, ok := checkNode(filepath.ToSlash(filepath.Join(dirname, fname)))
		if ok {
			return n, true
		}
	}
	return nil, false
}

// SpellcheckTarget returns the most similar target from given target.
func (s *State) SpellcheckTarget(t string) (string, error) {
	const maxEditDistance = 3
	var wg sync.WaitGroup
	type similarTarget struct {
		mu       sync.Mutex
		distance int
		path     string
	}
	similar := similarTarget{distance: maxEditDistance + 1}
	for _, n := range s.nodes {
		if n == nil {
			continue
		}
		wg.Go(func() {
			d := editDistance(t, n.Path(), maxEditDistance)
			similar.mu.Lock()
			defer similar.mu.Unlock()
			if d >= similar.distance {
				return
			}
			similar.distance = d
			similar.path = n.Path()
		})
	}
	wg.Wait()
	if similar.path != "" {
		return similar.path, nil
	}
	return "", fmt.Errorf("no target similar to %q in edit distance %d, or contains %q as substring", t, maxEditDistance, t)
}

func (s *State) mergeFileState(fstate *fileState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.edges = append(s.edges, fstate.edges...)
	for _, d := range fstate.defaults {
		s.defaults = append(s.defaults, d.nodes...)
	}
	s.filenames = append(s.filenames, fstate.filenames...)
}

// PhonyNodes returns phony's output nodes.
func (s *State) PhonyNodes() []*Node {
	var phony []*Node
	for _, e := range s.edges {
		if e.IsPhony() {
			phony = append(phony, e.Outputs()...)
		}
	}
	return phony
}

// Binding returns top level binding.
func (s *State) Binding(name string) string {
	val, ok := s.scope.lookupVar(-1, []byte(name))
	if !ok {
		return ""
	}
	var buf bytes.Buffer
	value, err := evaluate(s.scope, &buf, val)
	if err != nil {
		return ""
	}
	return string(value)
}

// Filenames returns files parsed by the parser (e.g. build.ninja and its subninja etc.)
func (s *State) Filenames() []string {
	return s.filenames
}

// Edges returns all edges in the state.
func (s *State) Edges() []*Edge {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.edges)
}
