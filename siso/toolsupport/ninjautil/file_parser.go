// Copyright 2024 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjautil

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime/trace"
	"slices"
	"sync"
	"time"

	log "github.com/golang/glog"
	"golang.org/x/sync/errgroup"

	"go.chromium.org/build/siso/mmapfile"
	"go.chromium.org/build/siso/o11y/clog"
)

// fileState stores per-file states.
type fileState struct {
	mu        sync.Mutex
	edges     []*Edge
	defaults  []posNodes
	filenames []string
	subninjas []subninja
}

// subninja is the file that the subninja statement at pos loads.
type subninja struct {
	fname string
	pos   int
}

// posNodes are the nodes of the statement at pos.
type posNodes struct {
	pos   int
	nodes []*Node
}

// addDefaults adds nodes for default target of the statement at pos.
func (fs *fileState) addDefaults(pos int, nodes []*Node) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.defaults = append(fs.defaults, posNodes{pos: pos, nodes: nodes})
}

// sortDefaults puts the default targets in the order of their statements.
// Chunks add them concurrently.
func (fs *fileState) sortDefaults() {
	slices.SortStableFunc(fs.defaults, func(a, b posNodes) int { return cmp.Compare(a.pos, b.pos) })
}

// addSubninja adds the file that the subninja statement at pos loads.
func (fs *fileState) addSubninja(fname string, pos int) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.subninjas = append(fs.subninjas, subninja{fname: fname, pos: pos})
}

// fileParser is a parser of a ninja manifest file.
type fileParser struct {
	state  *State
	scope  *fileScope
	values *valueTable

	sema chan struct{}

	wd     string // working directory for resolving relative paths
	fname  string
	buf    []byte
	full   chunk // for accumulated numbers from chunks
	chunks []chunk
	// frames and zstdBuf are set when readFile left a compressed file to
	// parseFrames; parseFile releases zstdBuf when it returns.
	frames  []zstdFrame
	zstdBuf zstdBuf
	// frame is set when the parser parses the text of a zstd frame, for
	// the fileParser of the frame's file (see streamParser).
	frame *frameParser
	// posBase is the position of the first statement in the file's scope.
	posBase int

	fileState fileState

	// allocations
	ruleArena    arena[rule]
	edgeArena    arena[Edge]
	poolArena    arena[Pool]
	bindingArena arena[binding]
}

// parseFile parses a file of fname.
func (p *fileParser) parseFile(ctx context.Context, fname string) error {
	if !filepath.IsAbs(fname) {
		fname = filepath.Join(p.wd, fname)
	}

	ctx, task := trace.NewTask(ctx, "ninja:"+fname)
	defer task.End()

	p.fname = fname
	p.fileState.filenames = append(p.fileState.filenames, fname)
	defer func() {
		p.frames = nil
		p.state.putZstdBuf(ctx, p.zstdBuf)
		p.zstdBuf = zstdBuf{}
	}()

	t := time.Now()
	var err error
	p.buf, err = p.readFile(ctx, fname)
	if log.V(1) {
		clog.Infof(ctx, "read %s %v: %s", fname, err, time.Since(t))
	}
	if err != nil {
		return err
	}

	t = time.Now()
	err = p.parseContent(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", fname, err)
	}
	if log.V(1) {
		clog.Infof(ctx, "parseContent %s %v: %s", p.fname, err, time.Since(t))
	}

	return nil
}

// readFile maps a plain file into memory, or reads a zstd file into an
// off-heap buffer from State.getZstdBuf and either hands it off via
// p.frames/p.zstdBuf for parseFrames (released when parseFile returns) or
// decompresses it onto the Go heap and releases the compressed buffer right
// away. Mapped slices are released by State.Close when Load returns, so
// sub-slices of them must not outlive Load.
func (p *fileParser) readFile(ctx context.Context, fname string) ([]byte, error) {
	defer trace.StartRegion(ctx, "ninja.read").End()
	f, err := os.Open(fname)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var magic [4]byte
	n, err := f.ReadAt(magic[:], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if !isZstd(magic[:n]) {
		buf, err := mmapfile.Map(f)
		if err != nil {
			return nil, err
		}
		p.state.addMmap(buf)
		return buf, nil
	}
	// Compressed files are read into pooled or dedicated off-heap buffers
	// rather than mapped: unmapping thousands of small subninja files would
	// serialize the loaders.
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := fi.Size()
	if size < 0 || size > math.MaxInt {
		return nil, fmt.Errorf("read %s: file too large (%d bytes)", fname, size)
	}
	zb := p.state.getZstdBuf(ctx, int(size))
	defer func() {
		p.state.putZstdBuf(ctx, zb)
	}()
	src := zb.data
	if _, err := io.ReadFull(f, src); err != nil {
		return nil, fmt.Errorf("read %s: %w", fname, err)
	}
	dec, err := p.state.zstdDecoder()
	if err != nil {
		return nil, err
	}
	t := time.Now()
	frames, err := splitZstdFrames(src)
	if err != nil {
		return nil, fmt.Errorf("decompress %s: %w", fname, err)
	}
	if canStream(frames, p.scope.base) {
		p.frames = frames
		p.zstdBuf = zb
		zb = zstdBuf{}
		return nil, nil
	}
	data, err := decompressZstdFrames(ctx, dec, frames)
	if err != nil {
		return nil, fmt.Errorf("decompress %s: %w", fname, err)
	}
	if log.V(1) {
		clog.Infof(ctx, "decompress %s %d -> %d: %s", fname, len(src), len(data), time.Since(t))
	}
	return data, nil
}

// parseContent parses ninja file.
func (p *fileParser) parseContent(ctx context.Context) error {
	defer trace.StartRegion(ctx, "ninja.parse").End()
	if p.frames != nil {
		return p.parseFrames(ctx)
	}
	t := time.Now()
	p.chunks = splitIntoChunks(ctx, p.buf)
	if log.V(1) {
		clog.Infof(ctx, "split %s %d: %s", p.fname, len(p.chunks), time.Since(t))
	}

	t = time.Now()
	err := p.parseChunks(ctx)
	if log.V(1) {
		clog.Infof(ctx, "parse chunks %s %v: %s", p.fname, err, time.Since(t))
	}
	if err != nil {
		return err
	}

	t = time.Now()
	p.alloc(ctx)
	if log.V(1) {
		clog.Infof(ctx, "alloc %s: %s", p.fname, time.Since(t))
	}

	t = time.Now()
	err = p.setup(ctx)
	if log.V(1) {
		clog.Infof(ctx, "setup %s %v: %s", p.fname, err, time.Since(t))
	}
	if err != nil {
		return err
	}

	if p.full.npool > 0 {
		t = time.Now()
		err = p.setupPools(ctx)
		if log.V(1) {
			clog.Infof(ctx, "setup pools %s %v: %s", p.fname, err, time.Since(t))
		}
		if err != nil {
			return err
		}
	}

	t = time.Now()
	err = p.buildGraph(ctx)
	if log.V(1) {
		clog.Infof(ctx, "build graph %s %v: %s", p.fname, err, time.Since(t))
	}
	if err != nil {
		return err
	}

	t = time.Now()
	err = p.finalize(ctx)
	if log.V(1) {
		clog.Infof(ctx, "finalize %s %v: %s", p.fname, err, time.Since(t))
	}
	if err != nil {
		return err
	}
	return nil
}

// forEach calls fn for every i in [0, n) concurrently.
func (p *fileParser) forEach(n int, fn func(i int) error) error {
	if p.frame != nil {
		return p.frame.forEach(n, fn)
	}
	var eg errgroup.Group
	for i := range n {
		eg.Go(func() error {
			p.sema <- struct{}{}
			defer func() { <-p.sema }()

			return fn(i)
		})
	}
	return eg.Wait()
}

// parseChunks parses chunks into statements and counts for allocs concurrently.
func (p *fileParser) parseChunks(ctx context.Context) error {
	defer trace.StartRegion(ctx, "ninja.parseChunks").End()
	return p.forEach(len(p.chunks), func(i int) error {
		return p.chunks[i].parseChunk(ctx)
	})
}

// alloc allocates arenas.
func (p *fileParser) alloc(ctx context.Context) {
	defer trace.StartRegion(ctx, "ninja.alloc").End()
	p.full.start = 0
	p.full.end = len(p.buf)
	pos := p.scope.base + p.posBase
	for i := range p.chunks {
		ch := &p.chunks[i]
		p.full.nvar += ch.nvar
		p.full.nrule += ch.nrule
		p.full.nrulevar += ch.nrulevar
		p.full.nbuild += ch.nbuild
		p.full.nbuildvar += ch.nbuildvar
		p.full.npool += ch.npool
		p.full.npoolvar += ch.npoolvar
		p.full.ndefault += ch.ndefault
		p.full.nsubninja += ch.nsubninja
		p.full.ncomment += ch.ncomment
		for j := range ch.statements {
			ch.statements[j].pos = pos
			pos++
		}
	}
	// The frames of a compressed file share its scope, so parseFrames sets
	// the file's end.
	if p.frame == nil {
		p.scope.end = pos
	}

	p.ruleArena.reserve(p.full.nrule)
	p.edgeArena.reserve(p.full.nbuild)
	p.poolArena.reserve(p.full.npool)
	p.bindingArena.reserve(p.full.nrulevar)

	// The frames of a file share the scope that streamParser made.
	if p.frame == nil {
		p.scope.rules = newRuleMap(p.full.nrule)
		p.scope.bindings = newShardBindings(p.full.nvar)
	}

	if log.V(1) {
		clog.Infof(ctx, "alloc rule=%d edge=%d pool=%d var=%d binding=%d", p.full.nrule, p.full.nbuild, p.full.npool, p.full.nvar, p.full.nrulevar)
	}

	if p.values == nil {
		p.values = newValueTable()
	}

	for i := range p.chunks {
		ch := &p.chunks[i]
		ch.state = p.state
		ch.scope = p.scope
		ch.values = p.values
		ch.nodemap = p.state.nodeMap.localNodeMap(ch.nbuild) // estimates # of nodes

		ch.ruleArena = p.ruleArena.chunk(ch.nrule)
		ch.edgeArena = p.edgeArena.chunk(ch.nbuild)
		ch.poolArena = p.poolArena.chunk(ch.npool)
		ch.bindingArena = p.bindingArena.chunk(ch.nrulevar)
		ch.edgePathSlab = newSlab[*Node](ch.nbuild * 4)

		if log.V(2) {
			clog.Infof(ctx, "chunk#%d edge:%d", i, ch.edgeArena.len())
		}
	}
}

// setup prepares binding scopes (var, rule).
func (p *fileParser) setup(ctx context.Context) error {
	defer trace.StartRegion(ctx, "ninja.setup").End()
	return p.forEach(len(p.chunks), func(i int) error {
		return p.chunks[i].setupInChunk(ctx)
	})
}

// setupPools evaluates pool statements after setup has populated all variable
// bindings across chunks into p.scope, before buildGraph looks up pools.
func (p *fileParser) setupPools(ctx context.Context) error {
	defer trace.StartRegion(ctx, "ninja.setupPools").End()
	for i := range p.chunks {
		ch := &p.chunks[i]
		if ch.npool == 0 {
			continue
		}
		if err := ch.setupPoolsInChunk(ctx); err != nil {
			return err
		}
	}
	return nil
}

// buildGraph parses build statements and rule bindings concurrently.
func (p *fileParser) buildGraph(ctx context.Context) error {
	defer trace.StartRegion(ctx, "ninja.buildGraph").End()
	fileState := &p.fileState
	if p.frame != nil {
		fileState = &p.frame.sp.p.fileState
	}
	return p.forEach(len(p.chunks), func(i int) error {
		return p.chunks[i].buildGraphInChunk(ctx, fileState)
	})
}

// finalize finalizes a file parsing.
func (p *fileParser) finalize(ctx context.Context) error {
	defer trace.StartRegion(ctx, "ninja.finalize").End()
	p.fileState.edges = make([]*Edge, 0, p.edgeArena.len())
	for i := range p.edgeArena.used() {
		edge := p.edgeArena.at(i)
		if edge.rule != nil {
			p.fileState.edges = append(p.fileState.edges, edge)
		}
	}
	p.fileState.sortDefaults()
	p.state.mergeFileState(&p.fileState)
	p.chunks = nil
	return nil
}
