// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build unix

package build

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
)

// The model test runs random build steps against a real HashFS through the
// same calls a build makes (RecordPreOutputs, ResetDirOutput,
// RecordOutputsFromLocal, RecordOutputs, RemoveStaleDirMembers,
// tapCanonicalizeCmd, Flush, State and NewFromState). After each operation it
// compares what HashFS reports with a model: the disk, overlaid with the
// outputs that only HashFS has (recorded from remote, not flushed yet).
//
// Environment variables:
//
//	HASHFS_MODEL_SEEDS  number of runs (default 10, or 2 with -short)
//	HASHFS_MODEL_STEPS  operations per run (default 40)
//	HASHFS_MODEL_SEED   first seed (default 1)
//	HASHFS_MODEL_TRACE  also log the operations of passing runs

type modelStep struct {
	name       string
	cmdhash    []byte
	files      []string
	links      []string
	dir        string
	dirMembers []string
	inputs     []string
	restat     bool
	// hardlinks maps an output to the input that the step sometimes
	// hard-links it to.
	hardlinks map[string]string
}

func (s *modelStep) outputs() []string {
	out := append(slices.Clone(s.files), s.links...)
	if s.dir != "" {
		out = append(out, s.dir)
	}
	return out
}

type modelDataSource struct {
	mu sync.Mutex
	m  map[digest.Digest][]byte
}

func (ds *modelDataSource) put(d digest.Digest, b []byte) {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	ds.m[d] = b
}

func (ds *modelDataSource) Source(_ context.Context, d digest.Digest, name string) blob.Source {
	return modelSource{ds: ds, d: d, name: name}
}

type modelSource struct {
	ds   *modelDataSource
	d    digest.Digest
	name string
}

func (s modelSource) Open(context.Context) (io.ReadCloser, error) {
	s.ds.mu.Lock()
	defer s.ds.mu.Unlock()
	b, ok := s.ds.m[s.d]
	if !ok {
		return nil, fmt.Errorf("no data for %s %s", s.name, s.d)
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (s modelSource) String() string { return "model:" + s.name }

type hashfsModel struct {
	t     *testing.T
	rng   *rand.Rand
	ws    string
	opt   hashfs.Option
	hfs   *hashfs.HashFS
	b     *Builder
	ds    *modelDataSource
	steps []*modelStep
	// pending holds declared outputs that only HashFS has.
	pending map[string]modelNode
	// record holds the cmdhash HashFS must report for a declared output.
	record map[string][]byte
	// fileBytes holds the latest bytes produced for each file output, so a
	// remote restat step can return unchanged content.
	fileBytes    map[string][]byte
	seq          int
	clockMu      sync.Mutex
	lastTime     time.Time
	universeList []string
	trace        []string
}

var (
	modelDirs       = []string{"out", "out/a", "out/a/sub", "out/b", "out/t"}
	modelDynDirs    = []string{"out/d", "out/d/sub"}
	modelMaybeDirs  = []string{"out/d", "out/d/sub", "out/t/d"}
	modelDirMembers = []string{"out/d/m0", "out/d/m1", "out/d/sub/m2"}
	modelScratch    = []string{"out/t/x", "out/t/y", "out/t/d", "out/t/d/z", "out/t/d/u", "out/t/link", "out/a/u"}
	modelAliases    = []string{"out/t/d/f0", "out/t/d/f1", "out/t/d/sub", "out/t/d/sub/g1", "out/t/link/z", "out/t/link/u", "out/b/l3/f0"}
)

func newHashfsModel(t *testing.T, ws string, seed int64, steps int) *hashfsModel {
	t.Helper()
	ctx := t.Context()
	m := &hashfsModel{
		t:         t,
		rng:       rand.New(rand.NewPCG(uint64(seed), 0)),
		ws:        ws,
		ds:        &modelDataSource{m: make(map[digest.Digest][]byte)},
		pending:   make(map[string]modelNode),
		record:    make(map[string][]byte),
		fileBytes: make(map[string][]byte),
		lastTime:  time.Now().Add(-time.Duration(max(86400, steps*10)) * time.Second).Truncate(time.Second),
	}
	m.steps = []*modelStep{
		{name: "s0", files: []string{"out/a/f0"}},
		{name: "s1", files: []string{"out/a/f1", "out/a/sub/g1"}, inputs: []string{"out/a/f0"}},
		{
			name:      "s2",
			files:     []string{"out/b/f2"},
			inputs:    []string{"out/a/f1", "out/a/sub/g1"},
			hardlinks: map[string]string{"out/b/f2": "out/a/f1"},
		},
		{name: "s3", links: []string{"out/b/l3"}, inputs: []string{"out/b/f2"}},
		{
			name:   "s4",
			files:  []string{"out/a/r4"},
			inputs: []string{"out/a/f0"},
			restat: true,
		},
		{
			name:       "s5",
			dir:        "out/d",
			dirMembers: modelDirMembers,
			inputs:     []string{"out/a/f0"},
		},
	}
	for _, s := range m.steps {
		s.cmdhash = []byte("cmdhash-" + s.name)
	}
	// The scheduler creates the parent directories of all outputs.
	for _, dir := range modelDirs {
		if err := os.MkdirAll(filepath.Join(ws, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	m.opt = hashfs.Option{
		DataSource: m.ds,
		// Build without bytes: no output has to be on disk.
		OutputLocal: func(context.Context, string, bool) bool { return false },
	}
	hfs, err := hashfs.New(ctx, m.opt)
	if err != nil {
		t.Fatal(err)
	}
	m.hfs = hfs
	t.Cleanup(m.close)
	if err := hfs.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	m.b = &Builder{hashFS: hfs, path: NewPath(ws, "out")}
	m.universeList = m.buildUniverse()
	return m
}

func (m *hashfsModel) close() {
	if m.hfs == nil {
		return
	}
	hfs := m.hfs
	m.hfs = nil
	if err := hfs.Close(context.WithoutCancel(m.t.Context())); err != nil {
		m.t.Errorf("hfs.Close: %v", err)
	}
}

func (m *hashfsModel) must(err error) {
	m.t.Helper()
	if err != nil {
		m.t.Fatal(err)
	}
}

func (m *hashfsModel) mustWriteFile(rel string, data []byte) {
	m.t.Helper()
	p := m.abs(rel)
	m.must(os.WriteFile(p, data, 0o644))
	mt := m.nextTime()
	m.must(os.Chtimes(p, mt, mt))
}

func (m *hashfsModel) mustRemoveIfExist(rel string) bool {
	m.t.Helper()
	err := os.Remove(m.abs(rel))
	if err == nil {
		return true
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	m.must(err)
	return false
}

func (m *hashfsModel) setSymlinkMtime(rel string, mt time.Time) {
	m.t.Helper()
	ts := unix.NsecToTimespec(mt.UnixNano())
	m.must(unix.UtimesNanoAt(unix.AT_FDCWD, m.abs(rel), []unix.Timespec{ts, ts}, unix.AT_SYMLINK_NOFOLLOW))
}

func (m *hashfsModel) mustSymlink(target, rel string) {
	m.t.Helper()
	m.must(os.Symlink(target, m.abs(rel)))
	m.setSymlinkMtime(rel, m.nextTime())
}

func (m *hashfsModel) abs(rel string) string { return filepath.Join(m.ws, rel) }

func (m *hashfsModel) logf(format string, args ...any) {
	m.trace = append(m.trace, fmt.Sprintf(format, args...))
}

func (m *hashfsModel) digestOf(b []byte) digest.Digest {
	return blob.FromBytes(m.hfs.DigestFunction(), "", b).Digest()
}

func (m *hashfsModel) nextTime() time.Time {
	m.clockMu.Lock()
	defer m.clockMu.Unlock()
	m.lastTime = m.lastTime.Add(time.Second)
	return m.lastTime
}

func (m *hashfsModel) newContent(rel string) []byte {
	m.seq++
	return []byte(fmt.Sprintf("%s#%d%s", rel, m.seq, strings.Repeat(".", m.rng.IntN(6))))
}

func (m *hashfsModel) newLinkTarget() string {
	return []string{"f2", "../a/f0", "../a"}[m.rng.IntN(3)]
}

func (m *hashfsModel) newCmd(s *modelStep) *execute.Cmd {
	var outs, outDirs []path.Path
	for _, out := range s.files {
		outs = append(outs, path.New(out))
	}
	for _, out := range s.links {
		outs = append(outs, path.New(out))
	}
	if s.dir != "" {
		outDirs = []path.Path{path.New(s.dir)}
	}
	cmd := &execute.Cmd{
		ID:            s.name,
		WorkspaceRoot: m.ws,
		WorkDir:       "out",
		Outputs:       outs,
		OutputDirs:    outDirs,
		HashFS:        m.hfs,
		CmdHash:       s.cmdhash,
		Restat:        s.restat,
		RestatContent: s.restat,
	}
	cmd.InitOutputs()
	return cmd
}

// flush writes the given outputs to disk, like a local step does for its
// inputs, and checks that the disk then has what was pending.
func (m *hashfsModel) flush(op string, rels []string) error {
	var paths []path.Path
	var dirPrefixes []string
	for _, rel := range rels {
		trimmed := strings.TrimSuffix(rel, "/")
		if _, ok := m.record[trimmed]; ok || slices.Contains(modelDirs, trimmed) {
			if strings.HasSuffix(rel, "/") {
				paths = append(paths, path.New(trimmed)+"/")
				dirPrefixes = append(dirPrefixes, trimmed)
			} else {
				paths = append(paths, path.New(rel))
			}
		}
	}
	if len(paths) == 0 {
		return nil
	}
	m.logf("flush %v", paths)
	mtimes := make(map[string]time.Time)
	for _, dir := range modelDirs {
		fi, err := os.Lstat(m.abs(dir))
		m.must(err)
		mtimes[dir] = fi.ModTime()
	}
	if err := m.hfs.Flush(m.t.Context(), m.ws, paths); err != nil {
		return fmt.Errorf("%s: flush: %w", op, err)
	}
	// No step created these directories, so Flush must not set their
	// mtime back. A listing would then miss later changes.
	for _, dir := range modelDirs {
		fi, err := os.Lstat(m.abs(dir))
		m.must(err)
		if fi.ModTime().Before(mtimes[dir]) {
			return fmt.Errorf("%s: flush set directory mtime back on %s (%s -> %s)", op, dir, mtimes[dir].Format(time.RFC3339Nano), fi.ModTime().Format(time.RFC3339Nano))
		}
	}
	var flushed []string
	for _, p := range paths {
		rel := strings.TrimSuffix(string(p), "/")
		if _, ok := m.pending[rel]; ok {
			flushed = append(flushed, rel)
		}
	}
	for _, dir := range dirPrefixes {
		prefix := dir + "/"
		for rel := range m.pending {
			if strings.HasPrefix(rel, prefix) {
				flushed = append(flushed, rel)
			}
		}
	}
	slices.Sort(flushed)
	flushed = slices.Compact(flushed)
	for _, rel := range flushed {
		n := m.pending[rel]
		if d := m.disk(rel); d != n {
			return fmt.Errorf("%s: flush wrote %s for pending %s at %s", op, d, n, rel)
		}
		if n.kind == 'l' {
			// Flush creates symlinks with wall-clock time because os.Chtimes follows
			// symlinks; align the flushed symlink mtime with the model's logical clock.
			fi, err := m.hfs.Stat(m.t.Context(), m.ws, path.New(rel))
			if err != nil {
				return fmt.Errorf("%s: stat flushed symlink %s: %w", op, rel, err)
			}
			m.setSymlinkMtime(rel, fi.ModTime())
		}
		delete(m.pending, rel)
	}
	return nil
}

const (
	opWrite uint8 = 1 << iota
	opDelete
)

// mutateScratch changes undeclared paths the way a step with a file trace
// can. ops records bitmask flags (opWrite, opDelete) for each path, matching
// the TapResult proto's separate Writes and Deletes fields.
func (m *hashfsModel) mutateScratch(ops map[string]uint8) {
	toggle := func(rel string) {
		if m.disk(rel).kind != 0 {
			m.mustRemoveIfExist(rel)
			ops[rel] |= opDelete
			m.logf("  rm %s", rel)
			return
		}
		m.mustWriteFile(rel, m.newContent(rel))
		ops[rel] |= opWrite
		m.logf("  write %s", rel)
	}
	switch m.rng.IntN(6) {
	case 0:
		toggle([]string{"out/t/x", "out/t/y"}[m.rng.IntN(2)])
	case 1:
		const d = "out/t/d"
		old := m.disk(d)
		_, wroteThroughLink := ops["out/t/link/u"]
		if !wroteThroughLink {
			_, wroteThroughLink = ops["out/t/link/z"]
		}
		if (ops[d+"/u"] != 0 || wroteThroughLink) && old.kind == 'l' {
			// The step wrote through the symlink. If it removes the
			// symlink too, the trace has no name left for the real path.
			return
		}
		if old.kind == 'd' && m.disk(d+"/z").kind != 0 {
			ops[d+"/z"] |= opDelete
		}
		m.must(os.RemoveAll(m.abs(d)))
		if old.kind != 0 {
			ops[d] |= opDelete
		}
		switch m.rng.IntN(4) {
		case 0:
			m.logf("  rm %s", d)
		case 1:
			m.mustWriteFile(d, m.newContent(d))
			ops[d] |= opWrite
			m.logf("  file %s", d)
		case 2:
			m.must(os.Mkdir(m.abs(d), 0o755))
			m.mustWriteFile(d+"/z", m.newContent(d+"/z"))
			ops[d+"/z"] |= opWrite
			if m.rng.IntN(2) == 0 {
				delete(ops, d)
				m.logf("  dir %s with z (only z reported)", d)
			} else {
				ops[d] |= opWrite
				m.logf("  dir %s with z", d)
			}
		case 3:
			m.mustSymlink("../a", d)
			ops[d] |= opWrite
			m.logf("  symlink %s -> ../a", d)
		}
	case 2:
		switch m.disk("out/t/d").kind {
		case 'd':
			toggle("out/t/d/z")
		case 'l':
			// An undeclared file in a directory of declared outputs,
			// written through the symlink.
			toggle("out/t/d/u")
		}
	case 3:
		toggle("out/a/u")
	case 4:
		const link = "out/t/link"
		if ops[link+"/u"] != 0 || ops[link+"/z"] != 0 {
			return
		}
		if m.disk(link).kind != 0 {
			m.mustRemoveIfExist(link)
			ops[link] |= opDelete
			m.logf("  rm %s", link)
			return
		}
		m.mustSymlink("d", link)
		ops[link] |= opWrite
		m.logf("  symlink %s -> d", link)
	case 5:
		if m.disk("out/t/link").kind == 'l' {
			switch m.disk("out/t/d").kind {
			case 'd':
				toggle("out/t/link/z")
			case 'l':
				toggle("out/t/link/u")
			}
		}
	}
}

// modelRun is one run of a step that has changed the disk, or has a remote
// result, and has not reported to HashFS yet.
type modelRun struct {
	s                *modelStep
	op               string
	cmd              *execute.Cmd
	remote           bool
	tap              bool
	missing          map[string]bool
	reads            []string
	writes           []string
	deletes          []string
	writtenBytes     map[string][]byte
	restatPreMtime   map[string]time.Time
	restatUnchanged  map[string]bool
	dirProduced      map[string]bool
	dirExistedOnDisk bool
	// nodes holds the new pending outputs of a remote run.
	nodes map[string]modelNode
}

func (m *hashfsModel) recordPreRestat(r *modelRun) error {
	if !r.s.restat {
		return nil
	}
	r.cmd.RecordPreOutputs(m.t.Context())
	for _, rel := range r.s.files {
		if _, ok := m.record[rel]; !ok {
			continue
		}
		fi, err := m.hfs.Stat(m.t.Context(), m.ws, path.New(rel))
		if err != nil {
			return fmt.Errorf("%s %s: restat pre-stat %s: %w", r.op, r.s.name, rel, err)
		}
		r.restatPreMtime[rel] = fi.ModTime()
	}
	return nil
}

// prepareLocal changes the disk like a local run of step s. With tap, the
// step also changes undeclared paths, and a file trace reports all writes
// and deletes. A reported delete of an untouched path prefers noiseFrom.
func (m *hashfsModel) prepareLocal(s *modelStep, tap bool, noiseFrom []string) (*modelRun, error) {
	op := "local"
	if tap {
		op = "local+trace"
	}
	if err := m.flush(op, s.inputs); err != nil {
		return nil, err
	}
	m.logf("%s %s", op, s.name)
	r := &modelRun{
		s:               s,
		op:              op,
		cmd:             m.newCmd(s),
		missing:         make(map[string]bool),
		writtenBytes:    make(map[string][]byte),
		restatPreMtime:  make(map[string]time.Time),
		restatUnchanged: make(map[string]bool),
		dirProduced:     make(map[string]bool),
	}
	if err := m.recordPreRestat(r); err != nil {
		return nil, err
	}
	ops := make(map[string]uint8)
	for _, rel := range s.files {
		_, isPending := m.pending[rel]
		if s.restat && !isPending && m.disk(rel).kind == 'f' && m.record[rel] != nil && m.rng.IntN(2) == 0 {
			r.restatUnchanged[rel] = true
			if b, ok := m.fileBytes[rel]; ok && m.rng.IntN(2) == 0 {
				if hasMultipleLinks(m.abs(rel)) && m.mustRemoveIfExist(rel) {
					ops[rel] |= opDelete
				}
				m.mustWriteFile(rel, b)
				ops[rel] |= opWrite
				m.logf("  %s rewritten unchanged (restat_content)", rel)
			} else {
				r.reads = append(r.reads, m.abs(rel))
				m.logf("  %s unchanged (restat)", rel)
			}
			continue
		}
		if m.rng.IntN(10) == 0 {
			// The step removes its old output and does not write a new one.
			if m.mustRemoveIfExist(rel) {
				ops[rel] |= opDelete
			}
			r.missing[rel] = true
			m.logf("  %s not produced", rel)
			continue
		}
		if hasMultipleLinks(m.abs(rel)) || m.rng.IntN(2) == 0 {
			if m.mustRemoveIfExist(rel) {
				ops[rel] |= opDelete
			}
		}
		if src := s.hardlinks[rel]; src != "" && m.rng.IntN(3) == 0 && m.disk(src).kind == 'f' {
			// The step creates its output as a hard link to an input.
			if m.mustRemoveIfExist(rel) {
				ops[rel] |= opDelete
			}
			m.must(os.Link(m.abs(src), m.abs(rel)))
			b, err := os.ReadFile(m.abs(rel))
			m.must(err)
			r.writtenBytes[rel] = b
			m.logf("  %s is a hard link to %s", rel, src)
		} else {
			b := m.newContent(rel)
			m.mustWriteFile(rel, b)
			r.writtenBytes[rel] = b
		}
		ops[rel] |= opWrite
	}
	for _, rel := range s.links {
		if m.mustRemoveIfExist(rel) {
			ops[rel] |= opDelete
		}
		m.mustSymlink(m.newLinkTarget(), rel)
		ops[rel] |= opWrite
	}
	if s.dir != "" {
		if err := m.hfs.ResetDirOutput(m.t.Context(), m.ws, s.dir); err != nil {
			return nil, fmt.Errorf("%s: reset dir output: %w", op, err)
		}
		m.must(os.MkdirAll(m.abs(s.dir), 0o755))
		ops[s.dir] |= opWrite
		r.dirProduced[s.dir] = true
		var made []string
		if m.rng.IntN(5) != 0 {
			for _, rel := range s.dirMembers {
				if m.rng.IntN(2) == 0 {
					continue
				}
				parent := filepath.ToSlash(filepath.Dir(rel))
				if parent != s.dir {
					m.must(os.MkdirAll(m.abs(parent), 0o755))
					ops[parent] |= opWrite
					r.dirProduced[parent] = true
				}
				b := m.newContent(rel)
				m.mustWriteFile(rel, b)
				ops[rel] |= opWrite
				r.dirProduced[rel] = true
				r.writtenBytes[rel] = b
				made = append(made, strings.TrimPrefix(rel, s.dir+"/"))
			}
		}
		m.logf("  dir %s -> %v", s.dir, made)
	}
	if len(r.missing) > 0 {
		// The build fails this step after the record, because an output
		// is missing. It does not use the file trace of a failed step.
		tap = false
	}
	r.tap = tap
	if tap {
		for range m.rng.IntN(3) {
			m.mutateScratch(ops)
		}
		// An unlink that failed, or an unlink of a path that was never
		// there, is reported as a delete.
		if m.rng.IntN(3) == 0 || len(noiseFrom) > 0 {
			u := m.universeList
			if len(noiseFrom) > 0 && m.rng.IntN(4) != 0 {
				u = noiseFrom
			}
			rel := u[m.rng.IntN(len(u))]
			if _, ok := ops[rel]; !ok && !slices.Contains(modelDirs, rel) && m.disk(rel).kind != 'd' {
				ops[rel] |= opDelete
				m.logf("  delete reported for untouched %s", rel)
			}
		}
	}
	for _, in := range s.inputs {
		if m.disk(in).kind != 0 {
			r.reads = append(r.reads, m.abs(in))
		}
	}
	for rel, op := range ops {
		if op&opWrite != 0 {
			r.writes = append(r.writes, m.abs(rel))
		}
		if op&opDelete != 0 {
			r.deletes = append(r.deletes, m.abs(rel))
		}
	}
	slices.Sort(r.writes)
	slices.Sort(r.deletes)
	return r, nil
}

// hasMultipleLinks reports whether p has more than one link on disk.
// A step that writes a new version must replace such a file instead of
// overwriting it in place, which would also change the other link.
func hasMultipleLinks(p string) bool {
	fi, err := os.Lstat(p)
	if err != nil {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Nlink > 1
}

// prepareRemote makes an action result with new outputs of step s. Nothing
// is written to disk.
func (m *hashfsModel) prepareRemote(s *modelStep) (*modelRun, error) {
	m.logf("remote %s", s.name)
	res := &rpb.ActionResult{}
	r := &modelRun{
		s:               s,
		op:              "remote",
		cmd:             m.newCmd(s),
		remote:          true,
		writtenBytes:    make(map[string][]byte),
		restatPreMtime:  make(map[string]time.Time),
		restatUnchanged: make(map[string]bool),
		nodes:           make(map[string]modelNode),
	}
	if err := m.recordPreRestat(r); err != nil {
		return nil, err
	}
	for _, rel := range s.files {
		var b []byte
		if s.restat && m.record[rel] != nil && m.fileBytes[rel] != nil && m.rng.IntN(2) == 0 {
			b = m.fileBytes[rel]
			r.restatUnchanged[rel] = true
			m.logf("  %s unchanged content (restat)", rel)
		} else {
			b = m.newContent(rel)
		}
		d := m.digestOf(b)
		m.ds.put(d, b)
		res.OutputFiles = append(res.OutputFiles, &rpb.OutputFile{
			Path:   strings.TrimPrefix(rel, "out/"),
			Digest: d.Proto(),
		})
		r.nodes[rel] = modelNode{kind: 'f', data: d.String()}
		r.writtenBytes[rel] = b
	}
	for _, rel := range s.links {
		target := m.newLinkTarget()
		res.OutputSymlinks = append(res.OutputSymlinks, &rpb.OutputSymlink{
			Path:   strings.TrimPrefix(rel, "out/"),
			Target: target,
		})
		r.nodes[rel] = modelNode{kind: 'l', data: target}
	}
	if s.dir != "" {
		r.dirExistedOnDisk = m.disk(s.dir).kind != 0
		rootDir := &rpb.Directory{}
		var subFiles []*rpb.FileNode
		var made []string
		r.nodes[s.dir] = modelNode{kind: 'd'}
		if m.rng.IntN(5) != 0 {
			for _, rel := range s.dirMembers {
				if m.rng.IntN(2) == 0 {
					continue
				}
				b := m.newContent(rel)
				d := m.digestOf(b)
				m.ds.put(d, b)
				r.nodes[rel] = modelNode{kind: 'f', data: d.String()}
				r.writtenBytes[rel] = b
				sub := strings.TrimPrefix(rel, s.dir+"/")
				made = append(made, sub)
				if strings.Contains(sub, "/") {
					subFiles = append(subFiles, &rpb.FileNode{
						Name:   filepath.Base(sub),
						Digest: d.Proto(),
					})
				} else {
					rootDir.Files = append(rootDir.Files, &rpb.FileNode{
						Name:   sub,
						Digest: d.Proto(),
					})
				}
			}
		}
		var children []*rpb.Directory
		if len(subFiles) > 0 {
			subDir := &rpb.Directory{Files: subFiles}
			subBytes, err := proto.Marshal(subDir)
			m.must(err)
			subDg := m.digestOf(subBytes)
			rootDir.Directories = append(rootDir.Directories, &rpb.DirectoryNode{
				Name:   "sub",
				Digest: subDg.Proto(),
			})
			children = append(children, subDir)
			r.nodes[s.dir+"/sub"] = modelNode{kind: 'd'}
		}
		tree := &rpb.Tree{Root: rootDir, Children: children}
		treeBytes, err := proto.Marshal(tree)
		m.must(err)
		treeDg := m.digestOf(treeBytes)
		m.ds.put(treeDg, treeBytes)
		res.OutputDirectories = append(res.OutputDirectories, &rpb.OutputDirectory{
			Path:       strings.TrimPrefix(s.dir, "out/"),
			TreeDigest: treeDg.Proto(),
		})
		m.logf("  dir %s -> %v (existed=%v)", s.dir, made, r.dirExistedOnDisk)
	}
	r.cmd.SetActionDigest(m.digestOf([]byte("action-" + s.name)))
	r.cmd.SetActionResult(res, false)
	return r, nil
}

// report tells HashFS about a run. It does not touch the model, so two
// reports can run at the same time.
func (m *hashfsModel) report(r *modelRun) error {
	ctx := m.t.Context()
	if r.remote {
		if err := r.cmd.RecordOutputs(ctx, m.ds, m.nextTime()); err != nil {
			return fmt.Errorf("%s: record: %w", r.op, err)
		}
		if r.s.dir != "" {
			if err := m.hfs.RemoveStaleDirMembers(ctx, m.ws, r.s.dir); err != nil {
				return fmt.Errorf("%s: prune dir output: %w", r.op, err)
			}
			if r.dirExistedOnDisk {
				if err := m.hfs.Flush(ctx, m.ws, []path.Path{path.New(r.s.dir) + "/"}); err != nil {
					return fmt.Errorf("%s: flush dir output: %w", r.op, err)
				}
			}
		}
		return nil
	}
	if err := r.cmd.RecordOutputsFromLocal(ctx, m.nextTime()); err != nil {
		return fmt.Errorf("%s: record: %w", r.op, err)
	}
	if !r.tap || (len(r.reads) == 0 && len(r.writes) == 0 && len(r.deletes) == 0) {
		return nil
	}
	if err := setTapResult(r.cmd, r.reads, r.writes, r.deletes); err != nil {
		return fmt.Errorf("%s: trace: %w", r.op, err)
	}
	if err := m.b.tapCanonicalizeCmd(ctx, r.cmd); err != nil {
		return fmt.Errorf("%s: trace: %w", r.op, err)
	}
	return nil
}

func deletePrefix[V any](m map[string]V, dir string) {
	prefix := dir + "/"
	for p := range m {
		if p == dir || strings.HasPrefix(p, prefix) {
			delete(m, p)
		}
	}
}

// commit updates the model after a report.
func (m *hashfsModel) commit(r *modelRun) {
	inDir := func(p string) bool {
		return r.s.dir != "" && (p == r.s.dir || strings.HasPrefix(p, r.s.dir+"/"))
	}
	if r.s.dir != "" {
		deletePrefix(m.pending, r.s.dir)
		deletePrefix(m.record, r.s.dir)
		deletePrefix(m.fileBytes, r.s.dir)
		if r.remote {
			for p, n := range r.nodes {
				if !inDir(p) {
					continue
				}
				m.record[p] = r.s.cmdhash
				if !r.dirExistedOnDisk {
					m.pending[p] = n
				}
			}
		} else {
			for p := range r.dirProduced {
				m.record[p] = r.s.cmdhash
			}
		}
	}
	for _, rel := range r.s.files {
		delete(m.pending, rel)
		m.record[rel] = r.s.cmdhash
		if r.missing[rel] {
			delete(m.record, rel)
			delete(m.fileBytes, rel)
		}
	}
	for _, rel := range r.s.links {
		delete(m.pending, rel)
		m.record[rel] = r.s.cmdhash
	}
	maps.Copy(m.fileBytes, r.writtenBytes)
	for p, n := range r.nodes {
		if !inDir(p) {
			m.pending[p] = n
		}
	}
}

func (m *hashfsModel) local(s *modelStep, tap bool) error {
	r, err := m.prepareLocal(s, tap, nil)
	if err != nil {
		return err
	}
	if err := m.report(r); err != nil {
		return err
	}
	m.commit(r)
	return m.checkRestat(r.op, r)
}

func (m *hashfsModel) remote(s *modelStep) error {
	r, err := m.prepareRemote(s)
	if err != nil {
		return err
	}
	if err := m.report(r); err != nil {
		return err
	}
	m.commit(r)
	return m.checkRestat(r.op, r)
}

// independent reports whether no output of a step is an input of the
// other. Only such steps can run at the same time in a build.
func independent(a, b *modelStep) bool {
	for _, out := range a.outputs() {
		if slices.Contains(b.inputs, out) {
			return false
		}
	}
	for _, out := range b.outputs() {
		if slices.Contains(a.inputs, out) {
			return false
		}
	}
	return a != b
}

// concurrent runs two independent steps and reports both at the same time,
// optionally racing a concurrent Stat, ReadDir, or Mkdir.
// The second step has a file trace, and it often reports a delete of an
// output of the first step that it did not touch.
func (m *hashfsModel) concurrent() error {
	ctx := m.t.Context()
	var a, b *modelStep
	for {
		a = m.steps[m.rng.IntN(len(m.steps))]
		b = m.steps[m.rng.IntN(len(m.steps))]
		if independent(a, b) {
			break
		}
	}
	m.logf("concurrent:")
	rb, err := m.prepareLocal(b, true, append(a.outputs(), a.dirMembers...))
	if err != nil {
		return err
	}
	var ra *modelRun
	if m.rng.IntN(2) == 0 {
		ra, err = m.prepareRemote(a)
	} else {
		ra, err = m.prepareLocal(a, false, nil)
	}
	if err != nil {
		return err
	}
	var extra func()
	var fa, fb, fe error
	hasDirOut := a.dir == "out/d" || b.dir == "out/d"
	switch m.rng.IntN(4) {
	case 0:
		probes := []string{"out/t/d", "out/t", "out/a", "out/b"}
		if !hasDirOut {
			probes = append(probes, "out/d", "out/d/sub")
		}
		probe := probes[m.rng.IntN(len(probes))]
		m.logf("  concurrent stat %s", probe)
		extra = func() {
			_, err := m.hfs.Stat(ctx, m.ws, path.New(probe))
			if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) &&
				!strings.HasPrefix(err.Error(), "store resolve next dir ") {
				fe = fmt.Errorf("concurrent: stat %s: %w", probe, err)
			}
		}
	case 1:
		probes := []string{"out/t", "out/t/d", "out/a", "out/b"}
		if !hasDirOut {
			probes = append(probes, "out/d")
		}
		probe := probes[m.rng.IntN(len(probes))]
		m.logf("  concurrent readdir %s", probe)
		extra = func() {
			_, err := m.hfs.ReadDir(ctx, m.ws, path.New(probe))
			if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) &&
				!errors.Is(err, os.ErrPermission) && !errors.As(err, new(hashfs.SymlinkError)) {
				fe = fmt.Errorf("concurrent: readdir %s: %w", probe, err)
			}
		}
	case 2:
		if k := m.disk("out/t/d").kind; k == 0 || k == 'd' {
			m.logf("  concurrent mkdir out/t/d")
			extra = func() {
				if err := m.hfs.Mkdir(ctx, m.ws, "out/t/d", nil, nil); err != nil {
					fe = fmt.Errorf("concurrent: mkdir: %w", err)
				}
			}
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() { fa = m.report(ra) })
	wg.Go(func() { fb = m.report(rb) })
	if extra != nil {
		wg.Go(extra)
	}
	wg.Wait()
	if fa == nil {
		m.commit(ra)
	}
	if fb == nil {
		m.commit(rb)
	}
	if err := errors.Join(fa, fb, fe); err != nil {
		return err
	}
	if err := m.checkRestat("concurrent", ra); err != nil {
		return err
	}
	return m.checkRestat("concurrent", rb)
}

// reload saves the state and loads it into a new HashFS, like the next
// build does. Every recorded output must keep its entry: an output on disk
// is unchanged, and no output has to be on disk in this test.
func (m *hashfsModel) reload() error {
	ctx := m.t.Context()
	m.logf("reload")
	st := m.hfs.State(ctx)
	m.close()
	hfs, err := hashfs.NewFromState(ctx, st, m.opt)
	if err != nil {
		return fmt.Errorf("reload: NewFromState: %w", err)
	}
	m.hfs = hfs
	m.b.hashFS = hfs
	if err := hfs.WaitReady(ctx); err != nil {
		return fmt.Errorf("reload: WaitReady: %w", err)
	}
	for _, rel := range slices.Sorted(maps.Keys(m.record)) {
		got, cmdhash, _ := m.got(rel)
		want, _ := m.want(rel)
		if got.kind != 'e' && got == want && bytes.Equal(cmdhash, m.record[rel]) {
			continue
		}
		m.logf("  %s lost its entry (got=%s want=%s disk=%s cmdhash=%q want_cmdhash=%q)", rel, got, want, m.disk(rel), cmdhash, m.record[rel])
		return fmt.Errorf("reload: %s lost its entry (got=%s want=%s disk=%s cmdhash=%q want_cmdhash=%q)", rel, got, want, m.disk(rel), cmdhash, m.record[rel])
	}
	return nil
}

func (m *hashfsModel) step() error {
	var err error
	op := ""
	s := m.steps[m.rng.IntN(len(m.steps))]
	switch r := m.rng.IntN(100); {
	case r < 20:
		op = "local"
		err = m.local(s, false)
	case r < 42:
		op = "local+trace"
		err = m.local(s, true)
	case r < 66:
		op = "remote"
		err = m.remote(s)
	case r < 78:
		op = "flush"
		var rels []string
		rels = append(rels, s.files...)
		rels = append(rels, s.links...)
		if s.dir != "" {
			rels = append(rels, s.dir+"/")
		}
		if len(rels) > 0 && m.rng.IntN(3) == 0 {
			// A directory can be an input of a local step.
			rels = append(rels, filepath.ToSlash(filepath.Dir(strings.TrimSuffix(rels[0], "/"))))
		}
		err = m.flush(op, rels)
	case r < 85:
		op = "reload"
		err = m.reload()
	case r < 90 && (m.disk("out/t/d").kind == 0 || m.disk("out/t/d").kind == 'd'):
		op = "mkdir"
		m.logf("mkdir out/t/d")
		if merr := m.hfs.Mkdir(m.t.Context(), m.ws, "out/t/d", nil, nil); merr != nil {
			err = fmt.Errorf("mkdir: %w", merr)
		}
	default:
		op = "concurrent"
		err = m.concurrent()
	}
	if err == nil {
		err = m.check(op, false)
	}
	return err
}

type modelConfig struct {
	firstSeed int64
	seeds     int
	steps     int
	traceAll  bool
}

func loadModelConfig(t *testing.T, short bool) modelConfig {
	t.Helper()
	defaultSeeds := 10
	if short {
		defaultSeeds = 2
	}
	cfg := modelConfig{
		firstSeed: modelEnvInt64(t, "HASHFS_MODEL_SEED", 1),
		seeds:     modelEnvInt(t, "HASHFS_MODEL_SEEDS", defaultSeeds),
		steps:     modelEnvInt(t, "HASHFS_MODEL_STEPS", 40),
		traceAll:  os.Getenv("HASHFS_MODEL_TRACE") != "",
	}
	if cfg.seeds <= 0 {
		t.Fatalf("HASHFS_MODEL_SEEDS=%d must be > 0", cfg.seeds)
	}
	if cfg.steps < 0 {
		t.Fatalf("HASHFS_MODEL_STEPS=%d must be >= 0", cfg.steps)
	}
	return cfg
}

func modelEnvInt(t *testing.T, name string, def int) int {
	t.Helper()
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		t.Fatalf("%s=%q: %v", name, raw, err)
	}
	return v
}

func modelEnvInt64(t *testing.T, name string, def int64) int64 {
	t.Helper()
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		t.Fatalf("%s=%q: %v", name, raw, err)
	}
	return v
}

func TestHashFSModel(t *testing.T) {
	cfg := loadModelConfig(t, testing.Short())

	endSeed := cfg.firstSeed + int64(cfg.seeds)
	for seed := cfg.firstSeed; seed < endSeed; seed++ {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			// Reuse setupDirForTapTest so each seed gets an isolated workspace
			// outside a symlinked TMPDIR that is cleaned up when the subtest ends.
			dir, _ := setupDirForTapTest(t)
			ws := filepath.Join(dir, fmt.Sprintf("ws%d", seed))
			m := newHashfsModel(t, ws, seed, cfg.steps)
			defer func() {
				p := recover()
				if p != nil || t.Failed() || cfg.traceAll {
					t.Logf("seed %d trace:\n%s", seed, strings.Join(m.trace, "\n"))
				}
				if p != nil {
					panic(p)
				}
			}()
			var err error
			for n := 1; n <= cfg.steps && err == nil; n++ {
				err = m.step()
			}
			if err == nil {
				err = m.check("end", true)
			}
			if err != nil {
				t.Errorf("seed %d: FAIL %v", seed, err)
			}
		})
	}
}
