// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjautil

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"runtime/trace"
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/sync/errgroup"

	"go.chromium.org/build/siso/mmapfile"
)

const (
	// streamMaxFrameSize is the largest frame that streamParser parses.
	// Every frame that is being parsed has a buffer of its size, which
	// stays allocated until Load returns, so a file with larger frames
	// is decompressed as a whole.
	streamMaxFrameSize = 32 << 20

	// streamPosShift is the number of bits that a statement's position
	// has for the statements of a frame.
	// The bits above them hold the frame's index.
	streamPosShift  = 40
	streamMaxFrames = 1 << 20
)

// canStream reports whether streamParser can parse frames starting at scope
// position base without overflowing signed statement positions.
func canStream(frames []zstdFrame, base int) bool {
	if len(frames) == 0 || len(frames) > streamMaxFrames || strconv.IntSize < 64 {
		return false
	}
	if base < 0 || base > math.MaxInt-len(frames)<<streamPosShift {
		return false
	}
	for i := range frames {
		n := frames[i].bufSize()
		if n < 0 || n > streamMaxFrameSize {
			return false
		}
	}
	return true
}

// streamParser parses a compressed file frame by frame. Each frame is
// decompressed into a buffer that a later frame reuses once the frame's
// statements are in the graph, so the file is never in memory as a whole
// and the buffers' pages are written again and again instead of once.
//
// Frames are parsed concurrently, each one like a small file. A frame
// first sets up its variables, rules and pools. It adds its build
// statements to the graph once all earlier frames are set up, because
// its paths can use their variables. Rules and pools can also come from
// later frames, so a frame defers a build statement whose rule or pool
// isn't known yet until all frames are parsed.
type streamParser struct {
	p      *fileParser
	dec    *zstd.Decoder
	frames []frameParser

	failed atomic.Bool
	// resolveAgain is set when a frame defines a rule that an outer scope
	// also has, or the variable pool, because edges of other frames may
	// have got their rule or pool without it.
	resolveAgain atomic.Bool

	mu   sync.Mutex
	cond sync.Cond
	// nsetup is the number of leading frames that are set up.
	nsetup int
}

// frameParser parses one frame of a compressed file.
type frameParser struct {
	sp    *streamParser
	idx   int
	frame *zstdFrame

	// carry is the end of the frame from its last statement on, which the
	// next frame parses, because the statement may continue there. With
	// the earlier frames' carries, if no statement starts in the frame.
	carry      []byte
	carryReady chan struct{}
	carryOnce  sync.Once

	// fp parses the frame's text.
	fp fileParser

	// setup and lines, the number of lines in the frame's text, are
	// guarded by sp.mu.
	setup bool
	lines int

	err error
}

// deferredStatements are the build statements of a chunk of a frame's
// text whose rule or pool the file may define in a later frame.
type deferredStatements struct {
	frame      *frameParser
	buf        []byte
	statements []statement
	// lineOff is an offset into the chunk's buf, and lineNo the number of
	// lines before it in the frame.
	lineOff, lineNo int
	// edges are the edges of the build statements, in order.
	edges []*Edge
	// starts locates each deferred statement in buf and in the frame.
	starts []deferredStart
}

type deferredStart struct {
	s    int // offset in deferredStatements.buf
	line int // lines before the statement in the frame
}

// parseFrames parses the file's frames and adds its edges to the state.
func (p *fileParser) parseFrames(ctx context.Context) error {
	defer trace.StartRegion(ctx, "ninja.parseFrames").End()
	total := 0
	for i := range p.frames {
		total += p.frames[i].bufSize()
	}
	// The numbers of rules and variables aren't known in advance.
	// Cap just below powers of two so newRuleMap/newShardBindings don't
	// double an extra time (at most 1 MiB for rules, 512 KiB for vars).
	p.scope.rules = newRuleMap(min(total/2048, (1<<20)-1))
	p.scope.bindings = newShardBindings(min(total/16384, (256<<10)-1))
	p.scope.end = p.scope.base + len(p.frames)<<streamPosShift
	dec, err := p.state.zstdDecoder()
	if err != nil {
		return err
	}
	// Share one valueTable across frames even for direct fileParser callers.
	if p.values == nil {
		p.values = newValueTable()
	}
	sp := &streamParser{
		p:      p,
		dec:    dec,
		frames: make([]frameParser, len(p.frames)),
	}
	sp.cond.L = &sp.mu
	var wg sync.WaitGroup
	for i := range sp.frames {
		fr := &sp.frames[i]
		fr.sp = sp
		fr.idx = i
		fr.frame = &p.frames[i]
		fr.carryReady = make(chan struct{})
		// A frame waits for earlier frames only, which all hold a
		// permit already, so frames can't block each other.
		p.sema <- struct{}{}
		wg.Go(func() {
			defer func() { <-p.sema }()
			if !sp.failed.Load() {
				fr.err = fr.run(ctx)
				if fr.err != nil {
					sp.failed.Store(true)
				}
			}
			fr.publishCarry(nil)
			fr.setupDone(0)
		})
	}
	wg.Wait()
	for i := range sp.frames {
		if err := sp.frames[i].err; err != nil {
			return err
		}
	}
	if err := sp.parseDeferred(ctx); err != nil {
		return err
	}
	return sp.finalize()
}

// publishCarry hands carry to the next frame.
func (fr *frameParser) publishCarry(carry []byte) {
	fr.carryOnce.Do(func() {
		fr.carry = carry
		close(fr.carryReady)
	})
}

// setupDone marks the frame as set up, with lines lines in its text. It
// reports whether all earlier frames are set up too.
func (fr *frameParser) setupDone(lines int) bool {
	sp := fr.sp
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if !fr.setup {
		fr.setup = true
		fr.lines = lines
		for sp.nsetup < len(sp.frames) && sp.frames[sp.nsetup].setup {
			sp.nsetup++
		}
		sp.cond.Broadcast()
	}
	return sp.nsetup >= fr.idx
}

// waitEarlier waits until all earlier frames are set up. From then on,
// the scope has every variable that the file defines before this frame.
func (fr *frameParser) waitEarlier() {
	sp := fr.sp
	sp.mu.Lock()
	defer sp.mu.Unlock()
	for sp.nsetup < fr.idx {
		sp.cond.Wait()
	}
}

// linesBefore returns the number of lines in the earlier frames' texts.
func (fr *frameParser) linesBefore() int {
	fr.waitEarlier()
	sp := fr.sp
	sp.mu.Lock()
	defer sp.mu.Unlock()
	n := 0
	for i := range fr.idx {
		n += sp.frames[i].lines
	}
	return n
}

// lineno returns the line number in the file of ch.buf[i], for a chunk
// of the frame.
func (fr *frameParser) lineno(ch *chunk, i int) int {
	return fr.linesBefore() + ch.lineBase + lineno(ch.buf, i)
}

// lastChunkBoundary returns the offset of the last statement in d that
// is known to start a chunk whatever precedes d, or -1 if there is none.
func lastChunkBoundary(d []byte) int {
	// isChunkBoundary looks at up to 3 bytes before the statement.
	for end := len(d) - 1; end > 2; {
		nl := bytes.LastIndexByte(d[:end], '\n')
		if nl < 2 {
			break
		}
		if isChunkBoundary(d, nl+1) {
			return nl + 1
		}
		end = nl
	}
	return -1
}

// startsStatement reports whether out starts a top-level statement when
// it follows carry in the file.
func startsStatement(carry, out []byte) bool {
	if len(carry) == 0 || len(out) == 0 {
		return false
	}
	// isChunkBoundary looks at up to 3 bytes before the statement.
	seam := append(slices.Clip(carry[max(0, len(carry)-3):]), out[0])
	return isChunkBoundary(seam, len(seam)-1)
}

// run decompresses the frame and parses its text: the previous frame's
// carry and the frame up to its own carry.
func (fr *frameParser) run(ctx context.Context) error {
	sp := fr.sp
	state := sp.p.state
	buf := state.getStreamBuf(fr.frame.bufSize())
	defer state.putStreamBuf(buf)
	out, err := sp.dec.DecodeAll(fr.frame.src, buf[:0])
	if err != nil {
		return fmt.Errorf("decompress: %w", err)
	}
	if fr.frame.size >= 0 && len(out) != fr.frame.size {
		return fmt.Errorf("decompress: zstd frame decoded to %d bytes, header declares %d", len(out), fr.frame.size)
	}
	end := len(out)
	if fr.idx < len(sp.frames)-1 {
		end = lastChunkBoundary(out)
		if end >= 0 {
			fr.publishCarry(bytes.Clone(out[end:]))
		}
	}
	var carry []byte
	if fr.idx > 0 {
		prev := &sp.frames[fr.idx-1]
		<-prev.carryReady
		carry = prev.carry
		prev.carry = nil
	}
	if sp.failed.Load() {
		return nil
	}
	// seam is the carry with the rest of its last statement, and text
	// the frame from there to its own carry.
	seam := carry
	var text []byte
	switch {
	case len(carry) == 0 || startsStatement(carry, out):
		if end < 0 {
			// The frame is one statement.
			fr.publishCarry(bytes.Clone(out))
		} else {
			text = out[:end]
		}
	case end < 0:
		// No statement starts in the frame.
		fr.publishCarry(slices.Concat(carry, out))
		return nil
	default:
		// nextChunk looks at up to 3 bytes before a statement.
		first := nextChunk(out, min(2, len(out)))
		seam = slices.Concat(carry, out[:first])
		text = out[first:end]
	}
	if len(seam) == 0 && len(text) == 0 {
		return nil
	}
	return fr.parse(ctx, seam, text)
}

// parse adds the statements of seam and text, which follows it in the
// file, to the graph.
func (fr *frameParser) parse(ctx context.Context, seam, text []byte) error {
	sp := fr.sp
	p := sp.p
	fp := &fr.fp
	*fp = fileParser{
		state:   p.state,
		scope:   p.scope,
		values:  p.values,
		sema:    p.sema,
		wd:      p.wd,
		fname:   p.fname,
		frame:   fr,
		posBase: fr.idx << streamPosShift,
	}
	maxChunks := (loaderConcurrency + len(sp.frames) - 1) / len(sp.frames)
	fp.chunks = splitIntoNChunks(ctx, seam, maxChunks)
	nseam := len(fp.chunks)
	fp.chunks = append(fp.chunks, splitIntoNChunks(ctx, text, maxChunks)...)
	seamLines := bytes.Count(seam, []byte{'\n'})
	for i := range fp.chunks {
		ch := &fp.chunks[i]
		ch.frame = fr
		if i >= nseam {
			ch.lineBase = seamLines
		}
		ch.statements = p.state.getStatements()
	}
	defer func() {
		for i := range fp.chunks {
			ch := &fp.chunks[i]
			p.state.putStatements(ch.statements)
			ch.statements = nil
		}
	}()
	if err := fp.parseChunks(ctx); err != nil {
		return err
	}
	lines := 0
	for i := range fp.chunks {
		lines += fp.chunks[i].nlines
	}
	// fileParser.setup needs a statement in every chunk.
	fp.chunks = slices.DeleteFunc(fp.chunks, func(ch chunk) bool {
		if len(ch.statements) > 0 {
			return false
		}
		p.state.putStatements(ch.statements)
		return true
	})
	fp.alloc(ctx)
	// Without this, each page of the edges takes two page faults: a nil
	// check, a write barrier or the garbage collector reads it before
	// buildGraph writes to it.
	for i := range fp.edgeArena.allocs {
		fp.edgeArena.allocs[i].pos = 0
	}
	if err := fp.setup(ctx); err != nil {
		return err
	}
	if !fr.setupDone(lines) {
		fr.waitEarlier()
		if sp.failed.Load() {
			return nil
		}
	}
	if fp.full.npool > 0 {
		if err := fp.setupPools(ctx); err != nil {
			return err
		}
	}
	return fp.buildGraph(ctx)
}

// forEach calls fn for every i in [0, n). The frame's goroutine holds a
// permit, so it calls fn itself. Whenever it takes an i and a permit is
// free, it starts a goroutine that helps it, so a frame uses the CPUs
// that the other frames and files leave idle.
func (fr *frameParser) forEach(n int, fn func(i int) error) error {
	if n == 1 {
		for i := range n {
			if err := fn(i); err != nil {
				return err
			}
		}
		return nil
	}
	sema := fr.sp.p.sema
	errs := make([]error, n)
	var next atomic.Int64
	var wg sync.WaitGroup
	var work func()
	work = func() {
		for {
			i := int(next.Add(1)) - 1
			if i >= n {
				return
			}
			if i < n-1 {
				select {
				case sema <- struct{}{}:
					wg.Go(func() {
						defer func() { <-sema }()
						work()
					})
				default:
				}
			}
			errs[i] = fn(i)
		}
	}
	work()
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// deferBuild copies the frame's build statement ch.statements[i:i+n],
// which parseDeferred adds to the graph as edge when all frames are
// parsed.
func (fr *frameParser) deferBuild(ch *chunk, i, n int, edge *Edge) {
	if ch.deferred == nil {
		ch.deferred = &deferredStatements{frame: fr, lineNo: ch.lineBase}
	}
	d := ch.deferred
	stmts := ch.statements[i : i+n]
	start := stmts[0].s
	d.lineNo += bytes.Count(ch.buf[d.lineOff:start], []byte{'\n'})
	d.lineOff = start
	off := len(d.buf)
	d.starts = append(d.starts, deferredStart{s: off, line: d.lineNo})
	d.buf = append(d.buf, ch.buf[start:stmts[n-1].e]...)
	for _, st := range stmts {
		st.s += off - start
		st.v += off - start
		st.e += off - start
		d.statements = append(d.statements, st)
	}
	d.edges = append(d.edges, edge)
}

// lineno returns the line number in the file of d.buf[i].
func (d *deferredStatements) lineno(i int) int {
	j := sort.Search(len(d.starts), func(j int) bool { return d.starts[j].s > i }) - 1
	start := d.starts[j]
	return d.frame.linesBefore() + start.line + lineno(d.buf[start.s:], i-start.s)
}

// parseDeferred adds the deferred build statements to the graph, now that
// the file's rules and pools are known.
func (sp *streamParser) parseDeferred(ctx context.Context) error {
	p := sp.p
	var eg errgroup.Group
	for i := range sp.frames {
		for j := range sp.frames[i].fp.chunks {
			fch := &sp.frames[i].fp.chunks[j]
			if d := fch.deferred; d != nil {
				ch := &chunk{}
				*ch = newChunk(d.buf, 0, len(d.buf))
				ch.statements = d.statements
				ch.replay = d
				ch.state = p.state
				ch.scope = p.scope
				ch.nodemap = p.state.nodeMap.localNodeMap(len(d.edges))
				ch.edgePathSlab = newSlab[*Node](len(d.edges) * 4)
				eg.Go(func() error {
					p.sema <- struct{}{}
					defer func() { <-p.sema }()
					return ch.buildGraphInChunk(ctx, &p.fileState)
				})
			}
		}
	}
	return eg.Wait()
}

// finalize adds the file's edges and default targets to the state, in
// file order.
func (sp *streamParser) finalize() error {
	p := sp.p
	n := 0
	for i := range sp.frames {
		n += sp.frames[i].fp.edgeArena.len()
	}
	edges := make([]*Edge, 0, n)
	for i := range sp.frames {
		a := &sp.frames[i].fp.edgeArena
		for j := range a.used() {
			if edge := a.at(j); edge.rule != nil {
				edges = append(edges, edge)
			}
		}
	}
	if sp.resolveAgain.Load() {
		for _, edge := range edges {
			edge.rule, _ = p.scope.lookupRule([]byte(edge.rule.name))
			pool, ok := p.state.edgePool(edge)
			if !ok {
				return fmt.Errorf("unknown pool name for %q", edge.Outputs()[0].Path())
			}
			edge.pool = pool
		}
	}
	var nrule, nvar int
	for i := range sp.frames {
		nrule += sp.frames[i].fp.full.nrule
		nvar += sp.frames[i].fp.full.nvar
	}
	if nrule == 0 {
		p.scope.rules = nil
	}
	if nvar == 0 {
		p.scope.bindings = nil
	}
	p.fileState.edges = edges
	p.fileState.sortDefaults()
	p.state.mergeFileState(&p.fileState)
	return nil
}

// getStreamBuf returns a buffer with room for n bytes for a frame. Frames share
// a few buffers outside the Go heap, which Close frees. Small frames share a
// 256 KiB size class (4 KiB pages) so many tiny subninja files don't fault a
// 2 MiB huge page each; larger frames round up to 2 MiB huge pages.
func (s *State) getStreamBuf(n int) []byte {
	if n == 0 {
		return nil
	}
	s.streamMu.Lock()
	best := -1
	for i, buf := range slices.Backward(s.streamBufs) {
		if cap(buf) >= n && (best < 0 || cap(buf) < cap(s.streamBufs[best])) {
			best = i
			if cap(buf) == n {
				break
			}
		}
	}
	if best >= 0 {
		buf := s.streamBufs[best]
		s.streamBufs = slices.Delete(s.streamBufs, best, best+1)
		s.streamMu.Unlock()
		return buf[:n]
	}
	s.streamMu.Unlock()
	const (
		smallBuf = 256 << 10
		hugePage = 2 << 20
	)
	var allocSize int
	if n <= smallBuf {
		allocSize = smallBuf
	} else {
		allocSize = (n + hugePage - 1) &^ (hugePage - 1)
	}
	buf, err := mmapfile.Alloc(allocSize)
	if err != nil {
		return make([]byte, n)
	}
	s.addAlloc(buf)
	return buf[:n]
}

// getStatements returns an empty statement slice for a chunk of a frame.
func (s *State) getStatements() []statement {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	n := len(s.streamStatements)
	if n == 0 {
		return make([]statement, 0, 1024)
	}
	stmts := s.streamStatements[n-1]
	s.streamStatements = s.streamStatements[:n-1]
	return stmts
}

// putStatements makes stmts available to getStatements.
func (s *State) putStatements(stmts []statement) {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	s.streamStatements = append(s.streamStatements, stmts[:0])
}

// putStreamBuf makes buf available to getStreamBuf.
func (s *State) putStreamBuf(buf []byte) {
	if cap(buf) == 0 {
		return
	}
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	s.streamBufs = append(s.streamBufs, buf)
}
