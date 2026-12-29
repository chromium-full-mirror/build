// Copyright 2024 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjautil

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"math"
	"runtime"
	"runtime/trace"
	"slices"
	"strconv"
	"sync"
	"time"
)

var evalStringsPool = sync.Pool{
	New: func() any {
		slice := make([]evalString, 0, 6000)
		return &slice
	},
}

func getEvalStrings() *[]evalString {
	return evalStringsPool.Get().(*[]evalString)
}

func putEvalStrings(ptr *[]evalString) {
	// Make it available for reuse.
	clear((*ptr)[:cap(*ptr)])
	*ptr = (*ptr)[:0]
	evalStringsPool.Put(ptr)
}

// chunk is a chunk in a file.
// a statement and its bindings won't across chunk boundary.
type chunk struct {
	buf        []byte // buffer for whole file.
	start, end int    // this chunk sees buf[start:end]

	statements []statement

	// frame is set when buf is text of a zstd frame (see streamParser),
	// and lineBase is the number of lines that the frame has before buf.
	// The chunk then defers a build statement whose rule or pool isn't
	// known yet to deferred, because a later frame may define it.
	frame    *frameParser
	lineBase int
	deferred *deferredStatements
	// replay is set when the chunk parses the statements that another
	// chunk deferred.
	replay *deferredStatements

	state  *State
	scope  *fileScope
	values *valueTable

	pathsBuf []evalString

	nodemap *localNodeMap

	ruleArena    arena[rule]
	edgeArena    arena[Edge]
	poolArena    arena[Pool]
	bindingArena arena[binding]
	edgePathSlab slab[*Node]

	buildBytesArena  bumpArena[byte]
	freezeStmtsArena bumpArena[buildStmt]

	// env evaluates the paths of the statement that is being parsed.
	env pathEnv

	// scratchBuf is a scratch buffer used during parsing.
	scratchBuf bytes.Buffer

	// nlines is the number of lines that parseChunk saw.
	nlines int

	stmtCounts
}

// stmtCounts counts the statements of a chunk by type.
type stmtCounts struct {
	nvar              int
	nrule, nrulevar   int
	nbuild, nbuildvar int
	npool, npoolvar   int
	ndefault          int
	nsubninja         int
	ncomment          int
}

// splitIntoChunks splits buf into chunks.
func splitIntoChunks(ctx context.Context, buf []byte) []chunk {
	return splitIntoNChunks(ctx, buf, runtime.GOMAXPROCS(0))
}

// splitIntoNChunks splits buf into at most maxChunks chunks of at least 1 MiB.
func splitIntoNChunks(ctx context.Context, buf []byte, maxChunks int) []chunk {
	if len(buf) == 0 {
		return nil
	}
	if maxChunks <= 1 {
		return []chunk{newChunk(buf, 0, len(buf))}
	}
	defer trace.StartRegion(ctx, "ninja.split").End()
	chunkSize := max(1024*1024, len(buf)/maxChunks+1)

	// Most subninja files fit in one chunk. Avoid reserving one slot per CPU
	// for every file.
	chunks := make([]chunk, 0, (len(buf)-1)/chunkSize+1)
	v3 := slog.Default().Enabled(ctx, slog.LevelDebug-2)
	start := 0
	for start < len(buf) {
		next := min(start+chunkSize, len(buf))
		if next < len(buf) {
			next = nextChunk(buf, next)
		}
		if v3 {
			slog.LogAttrs(ctx, slog.LevelDebug-2, "ninja chunk",
				slog.Int("start", start),
				slog.Int("end", next))
		}
		chunks = append(chunks, newChunk(buf, start, next))
		start = next
	}
	return chunks
}

// newChunk returns a chunk that sees buf[start:end].
func newChunk(buf []byte, start, end int) chunk {
	return chunk{
		buf:              buf,
		start:            start,
		end:              end,
		buildBytesArena:  bumpArena[byte]{initialBlock: byteArenaInitialBlock, maxBlock: buildByteArenaMaxBlock},
		freezeStmtsArena: bumpArena[buildStmt]{initialBlock: statementArenaInitialBlock, maxBlock: statementArenaMaxBlock},
	}
}

// isChunkBoundary reports whether a chunk may start at buf[i], i.e.
// whether buf[i] starts a top-level statement. It accepts the same
// boundaries as nextChunk.
func isChunkBoundary(buf []byte, i int) bool {
	if i <= 0 || i >= len(buf) || buf[i-1] != '\n' {
		return false
	}
	if i >= 2 && buf[i-2] == '$' {
		return false
	}
	if i >= 3 && buf[i-3] == '$' && buf[i-2] == '\r' {
		return false
	}
	switch buf[i] {
	case ' ', '\t', '#', '\r', '\n':
		return false
	}
	return true
}

// nextChunk finds next chunk boundary in buf[i:].
func nextChunk(buf []byte, i int) int {
	for {
		n := bytes.IndexByte(buf[i:], '\n')
		if n < 0 { // EOF
			return len(buf)
		}
		i = i + n + 1 // step over \n
		if i >= 2 && buf[i-2] == '$' {
			// escaped $\n
			continue
		}
		if i >= 3 && buf[i-3] == '$' && buf[i-2] == '\r' {
			// escaped $\r\n
			continue
		}
		if i >= len(buf) { // EOF
			return len(buf)
		}
		switch ch := buf[i]; ch {
		case ' ', '\t', '#', '\r', '\n':
			// bindings, comment or empty line.
			continue
		}
		return i
	}
}

// parseChunk parses chunk into statements and counts for allocations.
func (ch *chunk) parseChunk(ctx context.Context) error {
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	var t time.Time
	if debug {
		t = time.Now()
	}
	buf := ch.buf
	var lastStatement statementType
	if ch.statements == nil {
		ch.statements = make([]statement, 0, bytes.Count(buf[ch.start:ch.end], []byte{'\n'}))
	}
	ch.statements = ch.statements[:0]
	ch.nlines = 0
loop:
	for i := ch.start; i < len(buf) && i < ch.end; {
		switch buf[i] {
		case '\n':
			// empty line
			ch.nlines++
			i++
			continue
		case '\r':
			i++
			continue
		case '#':
			// comment line
			ch.ncomment++
			j := bytes.IndexByte(buf[i+1:], '\n')
			if j < 0 { // each EOF
				break loop
			}
			i = i + j + 1
			continue

		case '\t':
			return fmt.Errorf("line:%d: tabs are not allowed, use spaces", ch.lineno(i))

		case ' ':
			e := ch.nextLine(i)
			var st statementType
			switch lastStatement {
			case statementBuild:
				st = statementBuildVar
			case statementPool:
				st = statementPoolVar
			case statementRule:
				st = statementRuleVar
			default:
				return fmt.Errorf("line:%d: unexpected indent: %q", ch.lineno(i), buf[i:e])
			}
			v := bytes.IndexByte(buf[i:e], '=')
			if v < 0 {
				j := skipSpaces(buf[i:e], 0, whitespaceChar)
				if j == len(buf[i:e]) || buf[i+j] == '#' {
					// ignore empty line or comment line.
					i = e
					continue
				}
				return fmt.Errorf("line:%d: wrong var binding? %q", ch.lineno(i), buf[i:e])
			}
			switch st {
			case statementBuildVar:
				ch.nbuildvar++
			case statementPoolVar:
				ch.npoolvar++
			case statementRuleVar:
				ch.nrulevar++
			}
			ch.statements = append(ch.statements, statement{
				t: st,
				s: i,
				v: i + v,
				e: e,
			})
			i = e
			continue

		case 'b':
			v, ok := isStatement(buf, i, []byte("build"))
			if ok {
				e := ch.nextLine(i)
				ch.statements = append(ch.statements, statement{
					t: statementBuild,
					s: i,
					v: v,
					e: e,
				})
				i = e
				lastStatement = statementBuild
				ch.nbuild++
				continue
			}
		case 'd':
			v, ok := isStatement(buf, i, []byte("default"))
			if ok {
				e := ch.nextLine(i)
				ch.statements = append(ch.statements, statement{
					t: statementDefault,
					s: i,
					v: v,
					e: e,
				})
				i = e
				lastStatement = statementDefault
				ch.ndefault++
				continue
			}
		case 'i':
			if _, ok := isStatement(buf, i, []byte("include")); ok {
				return fmt.Errorf("line:%d: include is not supported; use subninja", ch.lineno(i))
			}
		case 'p':
			v, ok := isStatement(buf, i, []byte("pool"))
			if ok {
				e := ch.nextLine(i)
				ch.statements = append(ch.statements, statement{
					t: statementPool,
					s: i,
					v: v,
					e: e,
				})
				i = e
				lastStatement = statementPool
				ch.npool++
				continue
			}
		case 'r':
			v, ok := isStatement(buf, i, []byte("rule"))
			if ok {
				e := ch.nextLine(i)
				ch.statements = append(ch.statements, statement{
					t: statementRule,
					s: i,
					v: v,
					e: e,
				})
				i = e
				lastStatement = statementRule
				ch.nrule++
				continue
			}
		case 's':
			v, ok := isStatement(buf, i, []byte("subninja"))
			if ok {
				e := ch.nextLine(i)
				ch.statements = append(ch.statements, statement{
					t: statementSubninja,
					s: i,
					v: v,
					e: e,
				})
				i = e
				lastStatement = statementSubninja
				ch.nsubninja++
				continue
			}
		}
		// var decl
		e := ch.nextLine(i)
		v := bytes.IndexByte(buf[i:], '=')
		if v < 0 {
			return fmt.Errorf("line:%d: wrong var decl? %q", ch.lineno(i), buf[i:e])
		}
		ch.statements = append(ch.statements, statement{
			t: statementVarDecl,
			s: i,
			v: i + v,
			e: e,
		})
		i = e
		lastStatement = statementVarDecl
		ch.nvar++
	}

	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "scan chunk",
			slog.Int("var", ch.nvar),
			slog.Int("rule", ch.nrule),
			slog.Int("rulevar", ch.nrulevar),
			slog.Int("build", ch.nbuild),
			slog.Int("buildvar", ch.nbuildvar),
			slog.Int("pool", ch.npool),
			slog.Int("poolvar", ch.npoolvar),
			slog.Int("default", ch.ndefault),
			slog.Int("subninja", ch.nsubninja),
			slog.Int("comment", ch.ncomment),
			slog.Duration("elapsed", time.Since(t)))
	}
	return nil
}

// nextLine returns the offset of the logical line after the one at
// buf[i], and counts the lines up to it.
func (ch *chunk) nextLine(i int) int {
	e, n := findNextLine(ch.buf, i)
	ch.nlines += n
	return e
}

// skipStatement skips statement same as t from i.
func (ch *chunk) skipStatement(i int, t statementType) int {
	for ; i < len(ch.statements); i++ {
		ist := ch.statements[i]
		if ist.t != t {
			break
		}
	}
	return i
}

// countStatements counts number of statements that are same as t from i.
func (ch *chunk) countStatement(i int, t statementType) int {
	n := 0
	for ; i < len(ch.statements); i++ {
		ist := ch.statements[i]
		if ist.t != t {
			return n
		}
		n++
	}
	return n
}

// setupInChunk processes var declarations and rules.
// Pool statements are evaluated later in setupPoolsInChunk once all chunks
// have populated variable declarations into ch.scope.
func (ch *chunk) setupInChunk(ctx context.Context) error {
	var err error
	for i := 0; i < len(ch.statements); {
		st := ch.statements[i]
		switch st.t {
		case statementVarDecl:
			err = ch.parseVarBinding(i, ch.scope)
			if err != nil {
				return err
			}
			if ch.frame != nil && string(bytes.TrimSpace(ch.buf[st.s:st.v])) == "pool" {
				// Edges of later frames may have looked for it already.
				ch.frame.sp.resolveAgain.Store(true)
			}
			i++
			continue

		case statementPool:
			i = ch.skipStatement(i+1, statementPoolVar)
			continue

		case statementRule:
			i, err = ch.parseRule(ctx, i, ch.ruleArena.new())
			if err != nil {
				return err
			}
			continue

		case statementBuild:
			// parse build later concurrently
			i = ch.skipStatement(i+1, statementBuildVar)
			continue

		case statementDefault:
			i++
			continue
		case statementSubninja:
			i++
			continue
		default:
			return fmt.Errorf("line:%d bad statement? %s %q", ch.lineno(st.s), st.t, ch.buf[st.s:st.e])
		}
	}
	return nil
}

// setupPoolsInChunk parses pool statements after all chunks have finished
// setupInChunk, so pool variable bindings can reference top-level variables
// declared in earlier chunks.
func (ch *chunk) setupPoolsInChunk(ctx context.Context) error {
	var err error
	for i := 0; i < len(ch.statements); {
		st := ch.statements[i]
		switch st.t {
		case statementPool:
			i, err = ch.parsePool(ctx, i, ch.poolArena.new())
			if err != nil {
				return err
			}
		case statementRule:
			i = ch.skipStatement(i+1, statementRuleVar)
		case statementBuild:
			i = ch.skipStatement(i+1, statementBuildVar)
		default:
			i++
		}
	}
	return nil
}

// buildGraphInChunk parses build / default / subninja statements,
// which requires path (evalString) evaluation.
func (ch *chunk) buildGraphInChunk(ctx context.Context, fileState *fileState) error {
	if slog.Default().Enabled(ctx, slog.LevelDebug-1) {
		slog.LogAttrs(ctx, slog.LevelDebug-1, "buildGraphInChunk",
			slog.Int("statements", len(ch.statements)))
	}
	ch.scratchBuf.Grow(4096)
	if ch.nbuild > 0 {
		pathsPtr := getEvalStrings()
		ch.pathsBuf = *pathsPtr
		defer func() {
			*pathsPtr = ch.pathsBuf[:0]
			ch.pathsBuf = nil
			putEvalStrings(pathsPtr)
		}()
	}
	var err error
	nbuild := 0
	for i := 0; i < len(ch.statements); {
		st := ch.statements[i]
		switch st.t {
		case statementVarDecl:
			i++
			continue
		case statementPool:
			i = ch.skipStatement(i+1, statementPoolVar)
			continue

		case statementRule:
			i = ch.skipStatement(i+1, statementRuleVar)
			continue

		case statementBuild:
			var edge *Edge
			if ch.replay != nil {
				edge = ch.replay.edges[nbuild]
				nbuild++
			} else {
				edge = ch.edgeArena.new()
			}
			i, err = ch.parseBuild(i, edge)
			if err != nil {
				return fmt.Errorf("line:%d failed to parse edge: %q: %w", ch.lineno(st.s), ch.buf[st.s:st.e], err)
			}
			continue

		case statementDefault:
			// TODO: after build graph and fail if target not found?
			nodes, err := ch.parseDefault(i)
			if err != nil {
				return err
			}
			fileState.addDefaults(st.pos, nodes)
			i++
			continue
		case statementSubninja:
			subninja, err := ch.parseSubninja(i)
			if err != nil {
				return err
			}
			fileState.addSubninja(subninja, st.pos)
			i++
			continue
		default:
			return fmt.Errorf("line:%d bad statement? %s %q", ch.lineno(st.s), st.t, ch.buf[st.s:st.e])
		}
	}
	return nil
}

// parseName parses name for variable etc in buf[s:e].
func (ch *chunk) parseName(s, e int) ([]byte, error) {
	name := ch.buf[s:e]
	name = bytes.TrimSpace(name)
	// need to validate?
	if len(name) == 0 {
		return nil, fmt.Errorf("missing name")
	}
	if bytes.ContainsAny(name, " \t:$") {
		// name may start/end with escape newlines.
		name = bytes.ReplaceAll(name, []byte("$\n"), []byte(" "))
		name = bytes.ReplaceAll(name, []byte("$\r\n"), []byte(" "))
		name = bytes.TrimSpace(name)
		// name should not include space,
		// and not expand variable for name?
		if bytes.ContainsAny(name, " \t:$") {
			return nil, fmt.Errorf("invalid name %q", name)
		}
	}
	return name, nil
}

// parseBuild parses build statement at statements[i] into edge.
func (ch *chunk) parseBuild(i int, edge *Edge) (int, error) {
	st := ch.statements[i]
	n := ch.countStatement(i+1, statementBuildVar)
	next := i + 1 + n

	paths := ch.pathsBuf[:0]
	pp := newPathParser(ch.buf[st.v:st.e])
	paths, _ = pp.pathList(paths)
	implicitOuts := 0
	if pp.pipe() {
		paths, implicitOuts = pp.pathList(paths)
	}
	nouts := len(paths)
	if nouts == 0 {
		return 0, fmt.Errorf("expected output path")
	}

	if !pp.colon() {
		return 0, fmt.Errorf("expected ':'")
	}
	ruleName, err := pp.ident()
	if err != nil {
		return 0, fmt.Errorf("expect rule: %w", err)
	}

	paths, _ = pp.pathList(paths)
	implicit := 0
	if pp.pipe() {
		paths, implicit = pp.pathList(paths)
	}
	orderOnly := 0
	if pp.pipe2() {
		paths, orderOnly = pp.pathList(paths)
	}
	nins := len(paths) - nouts

	if pp.pipeAt() {
		paths, _ = pp.pathList(paths)
	}
	ch.pathsBuf = paths[:0]
	outs := paths[:nouts]
	ins := paths[nouts : nouts+nins]
	validations := paths[nouts+nins:]

	rule, ok := ch.scope.lookupRule(ruleName)
	if !ok {
		if ch.frame != nil {
			// A later frame may define the rule.
			ch.frame.deferBuild(ch, i, 1+n, edge)
			return next, nil
		}
		return 0, fmt.Errorf("unknown build rule %q", ruleName)
	}
	pos := ch.statements[next-1].pos + 1
	pool, poolName, ok := ch.buildPool(ch.statements[i+1:next], rule, pos)
	if !ok {
		if ch.frame != nil {
			// A later frame may define the pool.
			ch.frame.deferBuild(ch, i, 1+n, edge)
			return next, nil
		}
		return 0, fmt.Errorf("unknown pool name %q", poolName)
	}
	edgeBuf, edgeStmts, err := ch.compactBuildStatements(ch.buf, ch.statements[i+1:next])
	if err != nil {
		return 0, err
	}
	edge.scope = ch.scope
	edge.rule = rule
	edge.env.set(edgeBuf, edgeStmts)
	edge.pos = pos
	edge.pool = pool

	edge.nodes = ch.edgePathSlab.slice(len(outs) + len(ins) + len(validations))[:0]
	ch.env = pathEnv{edge: edge, scope: ch.scope, pos: st.pos}
	for _, out := range outs {
		n, err := ch.targetNode(&ch.env, &ch.scratchBuf, out)
		if err != nil {
			return 0, err
		}
		if !n.setInEdge(edge) {
			return 0, multipleRulesError{target: n.path}
		}
		edge.nodes = append(edge.nodes, n)
	}
	edge.nouts = uint32(len(outs))
	edge.implicitOuts = uint32(implicitOuts)
	for _, in := range ins {
		n, err := ch.targetNode(&ch.env, &ch.scratchBuf, in)
		if err != nil {
			return 0, err
		}
		edge.nodes = append(edge.nodes, n)
		if !n.hasOut.Load() {
			n.hasOut.Store(true)
		}
	}
	edge.nins = uint32(len(ins))
	edge.implicitDeps = uint32(implicit)
	edge.orderOnlyDeps = uint32(orderOnly)

	for _, validation := range validations {
		n, err := ch.targetNode(&ch.env, &ch.scratchBuf, validation)
		if err != nil {
			return 0, err
		}
		edge.nodes = append(edge.nodes, n)
	}
	ch.env = pathEnv{}
	return next, nil
}

// buildPool resolves the pool for a build statement from its raw statements,
// rule, and scope before copying bindings into the chunk's arenas. When ok is
// false, poolName holds the unresolved pool name.
func (ch *chunk) buildPool(stmts []statement, rule *rule, pos int) (pool *Pool, poolName []byte, ok bool) {
	poolKey := []byte("pool")
	var hasPool bool
	for _, st := range slices.Backward(stmts) {
		if bytes.Equal(bytes.TrimSpace(ch.buf[st.s:st.v]), poolKey) {
			poolName = bytes.TrimSpace(ch.buf[st.v+1 : st.e])
			hasPool = true
			break
		}
	}
	return ch.state.resolvePool(poolName, hasPool, rule, ch.scope, pos)
}

// targetPath returns a normalized path for target.
func (ch *chunk) targetPath(env evalEnv, buf *bytes.Buffer, target evalString) ([]byte, error) {
	t, err := evaluate(env, buf, target)
	if err != nil {
		return nil, fmt.Errorf("evaluate %q: %w", target.v, err)
	}
	if len(t) == 0 {
		return nil, fmt.Errorf("empty path %q", target.v)
	}
	t = bytes.TrimPrefix(t, []byte("./"))
	return t, nil
}

// targetNode returns a node identified by target.
func (ch *chunk) targetNode(env evalEnv, buf *bytes.Buffer, target evalString) (*Node, error) {
	t, err := ch.targetPath(env, buf, target)
	if err != nil {
		return nil, err
	}
	return ch.nodemap.node(t), nil
}

// parseVarBinding parses a binding statements[i] and sets it in env.
func (ch *chunk) parseVarBinding(i int, env evalSetEnv) error {
	st := ch.statements[i]
	name, err := ch.parseName(st.s, st.v)
	if err != nil {
		return fmt.Errorf("line:%d invalid var name: %q: %w", ch.lineno(st.s), ch.buf[st.s:st.e], err)
	}
	val, err := parseEvalString(ch.buf[st.v+1 : st.e])
	if err != nil {
		return fmt.Errorf("line:%d invalid var value: %q: %w", ch.lineno(st.s), val.v, err)
	}
	val.pos = st.pos
	val.v = ch.values.intern(val.v)
	env.setVar(ch.values.intern(name), val)
	return nil
}

// compactBuildStatements copies the byte range covering stmts into the
// chunk's byte arena and rewrites the statement offsets relative to the
// new buffer.
func (ch *chunk) compactBuildStatements(buf []byte, stmts []statement) ([]byte, []buildStmt, error) {
	if len(stmts) == 0 {
		return nil, nil, nil
	}
	start := stmts[0].s
	end := stmts[len(stmts)-1].e
	if uint64(end-start) > math.MaxUint32 {
		return nil, nil, fmt.Errorf("build bindings too large: %d bytes", end-start)
	}
	out := freezeBytes(&ch.buildBytesArena, buf[start:end])
	adj := ch.freezeStmtsArena.alloc(len(stmts))
	rebaseBuildStatements(adj, stmts, start)
	return out, adj, nil
}

func rebaseBuildStatements(dst []buildStmt, stmts []statement, start int) {
	for i, st := range stmts {
		dst[i] = buildStmt{
			s: uint32(st.s - start),
			v: uint32(st.v - start),
			e: uint32(st.e - start),
		}
	}
}

// bumpArena holds a chain of []T blocks. The first block is initialBlock
// elements; each new block doubles up to maxBlock. A request larger than
// the next planned block gets an exact-size block.
type bumpArena[T any] struct {
	blocks       [][]T
	initialBlock int
	maxBlock     int
}

// alloc returns a sub-slice of n elements that the caller may fill.
func (a *bumpArena[T]) alloc(n int) []T {
	if n == 0 {
		return nil
	}
	if k := len(a.blocks); k > 0 {
		head := &a.blocks[k-1]
		if cap(*head)-len(*head) >= n {
			off := len(*head)
			*head = (*head)[:off+n]
			return (*head)[off : off+n : off+n]
		}
	}
	var next int
	if k := len(a.blocks); k > 0 {
		next = min(2*cap(a.blocks[k-1]), a.maxBlock)
	} else {
		next = a.initialBlock
	}
	size := max(n, next)
	blk := make([]T, n, size)
	a.blocks = append(a.blocks, blk)
	return a.blocks[len(a.blocks)-1][:n:n]
}

const (
	byteArenaInitialBlock      = 256
	buildByteArenaMaxBlock     = 16 * 1024
	statementArenaInitialBlock = 16
	statementArenaMaxBlock     = 256
)

// freezeBytes copies src into a so the result lives independently of src.
// Free function because Go generics can't add a method only to bumpArena[byte].
func freezeBytes(a *bumpArena[byte], src []byte) []byte {
	dst := a.alloc(len(src))
	copy(dst, src)
	return dst
}

// parsePool parses pool statement at statements[i].
func (ch *chunk) parsePool(ctx context.Context, i int, pool *Pool) (int, error) {
	st := ch.statements[i]
	name, err := ch.parseName(st.v, st.e)
	if err != nil {
		return 0, fmt.Errorf("line:%d invalid pool name %q: %w", ch.lineno(st.s), ch.buf[st.v:st.e], err)
	}
	poolScope := &buildScope{}
	i++
	n := ch.countStatement(i, statementPoolVar)
	if n > 0 {
		pstmts := ch.statements[i : i+n]
		start := pstmts[0].s
		end := pstmts[n-1].e
		if uint64(end-start) > math.MaxUint32 {
			return 0, fmt.Errorf("line:%d pool bindings too large: %d bytes", lineno(ch.buf, st.s), end-start)
		}
		adj := make([]buildStmt, n)
		rebaseBuildStatements(adj, pstmts, start)
		poolScope.set(ch.buf[start:end], adj)
	}
	i += n
	env := pathEnv{scope: ch.scope, pos: st.pos}

	var depth int
	var hasDepth bool
	if v, ok := poolScope.lookupVar([]byte("depth")); ok {
		v.pos = -1
		value, err := evaluate(&env, &ch.scratchBuf, v)
		if err != nil {
			return 0, fmt.Errorf("line:%d invalid pool depth %q: %w", ch.lineno(st.s), v.v, err)
		}
		depth, err = strconv.Atoi(string(value))
		if err != nil || depth < 0 {
			return 0, fmt.Errorf("line:%d invalid pool depth %q: %w", ch.lineno(st.s), value, err)
		}
		hasDepth = true
	}

	var res Resources
	var hasResources bool
	if rv, ok := poolScope.lookupVar([]byte("resources")); ok {
		rv.pos = -1
		rval, err := evaluate(&env, &ch.scratchBuf, rv)
		if err != nil {
			return 0, fmt.Errorf("line:%d invalid pool resources %q: %w", ch.lineno(st.s), rv.v, err)
		}
		res, err = ParseResources(ctx, string(rval))
		if err != nil {
			return 0, fmt.Errorf("line:%d invalid pool resources %q: %w", ch.lineno(st.s), rval, err)
		}
		hasResources = true
	}

	if !hasDepth && !hasResources {
		return 0, fmt.Errorf("line:%d expect 'depth=' line", ch.lineno(st.s))
	}
	pool.name = string(name)
	pool.depth = depth
	pool.resources = res
	pool.hasResources = hasResources
	ch.state.addPool(pool)
	return i, nil
}

// parseRule parses rules from statements[i:].
func (ch *chunk) parseRule(ctx context.Context, i int, rule *rule) (int, error) {
	st := ch.statements[i]
	s, err := ch.parseName(st.v, st.e)
	if err != nil {
		return 0, fmt.Errorf("line:%d invalid rule name %q: %w", ch.lineno(st.s), ch.buf[st.v:st.e], err)
	}
	name := string(s)
	if slog.Default().Enabled(ctx, slog.LevelDebug-2) {
		slog.LogAttrs(ctx, slog.LevelDebug-2, "parse rule", slog.String("name", name))
	}
	rule.name = name
	rule.bindings = ch.bindingArena.slice(ch.countStatement(i+1, statementRuleVar))[:0]
	i, err = ch.parseRuleBindings(i+1, rule)
	if err != nil {
		return 0, err
	}
	// Other chunks may use the rule as soon as it's set.
	err = ch.scope.setRule(rule)
	if err != nil {
		return 0, fmt.Errorf("line:%d failed to set rule %q: %w", ch.lineno(st.s), name, err)
	}
	if ch.frame != nil {
		if _, ok := ch.scope.lookupOuterRule(s); ok {
			// Edges of earlier frames may have used the outer rule.
			ch.frame.sp.resolveAgain.Store(true)
		}
	}
	return i, nil
}

// parseRuleBindings parses binding vars from statements[i:] and sets them in env.
func (ch *chunk) parseRuleBindings(i int, rule *rule) (int, error) {
	for ; i < len(ch.statements); i++ {
		st := ch.statements[i]
		if st.t != statementRuleVar {
			break
		}
		err := ch.parseVarBinding(i, rule)
		if err != nil {
			return i, err
		}
	}
	return i, nil
}

// parseDefault parses default statement at statements[i].
func (ch *chunk) parseDefault(i int) ([]*Node, error) {
	st := ch.statements[i]
	pp := newPathParser(ch.buf[st.v:st.e])
	paths, _ := pp.pathList(nil)
	var nodes []*Node
	ch.env = pathEnv{scope: ch.scope, pos: st.pos}
	for i := range paths {
		n, err := ch.targetNode(&ch.env, &ch.scratchBuf, paths[i])
		if err != nil {
			return nil, fmt.Errorf("line:%d bad default evaluate %q: %w", ch.lineno(st.s), paths[i].v, err)
		}
		nodes = append(nodes, n)
	}
	return nodes, nil
}

// parseSubninja parses subninja statement at statements[i].
func (ch *chunk) parseSubninja(i int) (string, error) {
	st := ch.statements[i]
	pp := newPathParser(ch.buf[st.v:st.e])
	paths, _ := pp.pathList(nil)
	if len(paths) != 1 {
		return "", fmt.Errorf("line:%d bad subninja paths=%d", ch.lineno(st.s), len(paths))
	}
	ch.env = pathEnv{scope: ch.scope, pos: st.pos}
	subninja, err := ch.targetPath(&ch.env, &ch.scratchBuf, paths[0])
	if err != nil {
		return "", fmt.Errorf("line:%d bad subninja %q: %w", ch.lineno(st.s), paths[0].v, err)
	}
	return string(subninja), nil
}

// lineno returns the line number in the file of ch.buf[i].
func (ch *chunk) lineno(i int) int {
	switch {
	case ch.frame != nil:
		return ch.frame.lineno(ch, i)
	case ch.replay != nil:
		return ch.replay.lineno(i)
	}
	return lineno(ch.buf, i)
}

func lineno(buf []byte, i int) int {
	n := bytes.Count(buf[:i], []byte{'\n'})
	return n + 1
}
