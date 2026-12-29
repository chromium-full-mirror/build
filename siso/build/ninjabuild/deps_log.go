// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjabuild

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/build"
	pb "go.chromium.org/build/siso/build/ninjabuild/proto"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/toolsupport/ninjautil"
)

// DepsLogState is a state of a deps log entry.
type DepsLogState int

const (
	DepsLogUnknown DepsLogState = iota
	DepsLogStale
	DepsLogValid
	DepsLogValidDigest
)

func (s DepsLogState) String() string {
	switch s {
	case DepsLogUnknown:
		return "UNKNOWN"
	case DepsLogStale:
		return "STALE"
	case DepsLogValid, DepsLogValidDigest:
		return "VALID"
	}
	return fmt.Sprintf("DepsLogState[%d]", int(s))
}

func (s DepsLogState) MarshalJSON() ([]byte, error) {
	return json.Marshal(s.String())
}

// DepsLogKey is a key to lookup a deps log entry.
type DepsLogKey struct {
	Target string
	Mtime  time.Time
	Digest digest.Digest
}

// checkDepsLogState checks deps log state by its output file.
// TODO(b/374196367): use digest for validity of output.
func checkDepsLogState(ctx context.Context, hashFS *hashfs.HashFS, bpath *build.Path, key DepsLogKey) (DepsLogState, error) {
	fname := bpath.MaybeFromRelative(ctx, key.Target)
	fi, err := hashFS.Stat(ctx, bpath.WorkspaceRoot, path.New(fname))
	if err != nil {
		return DepsLogStale, fmt.Errorf("not found deps output %q: %v", key.Target, err)
	}
	if fi.ModTime().Equal(key.Mtime) {
		return DepsLogValid, nil
	}
	if !key.Digest.IsZero() {
		ents, err := hashFS.Entries(ctx, bpath.WorkspaceRoot, []path.Path{path.Path(fname)})
		if err != nil || len(ents) == 0 {
			return DepsLogStale, fmt.Errorf("output %q entry error %v: ents=%d %v", key.Target, key.Digest, len(ents), err)
		}
		if key.Digest != ents[0].Data.Digest() {
			return DepsLogStale, fmt.Errorf("output %s digest mismatch fs=%v depslog=%v", key.Target, ents[0].Data.Digest(), key.Digest)
		}
		return DepsLogValidDigest, nil
	}
	if fi.ModTime().After(key.Mtime) {
		return DepsLogStale, fmt.Errorf("output mtime %q newer than log: fs=%v depslog=%v", key.Target, fi.ModTime(), key.Mtime)
	} else if fi.ModTime().Before(key.Mtime) {
		return DepsLogStale, fmt.Errorf("output mtime %q older than log: fs=%v depslog=%v", key.Target, fi.ModTime(), key.Mtime)
	}
	return DepsLogStale, fmt.Errorf("output unexpected mtime %q: fs=%v depslog=%v", key.Target, fi.ModTime(), key.Mtime)
}

// DepsLog is an in-memory representation of siso's depslog.
// It supports creating new depslog files and reading existing depslog files,
// as well as adding new records to open depslog files.
type DepsLog struct {
	fname string

	// either is active, non-nil. other is nil.
	legacy  *ninjautil.DepsLog
	depsLog *depsLog
}

// NewDepsLog reads or creates a new deps log.
// If there are read errors, returns a truncated deps log.
func NewDepsLog(ctx context.Context, fname string) (*DepsLog, error) {
	started := time.Now()
	d, err := newDepsLog(ctx, fname)
	if errors.Is(err, errBrokenDepsLog) {
		createNewDepsLogFile(ctx, fname)
		d, err = newDepsLog(ctx, fname)
	}
	if err == nil {
		err = d.recompactIfNeeded(ctx)
		if err != nil {
			slog.WarnContext(ctx, "failed to recompact deps log", "err", err)
			return nil, err
		}
		slog.InfoContext(ctx, "use new deps_log", "file", fname, "elapsed", time.Since(started))
		return &DepsLog{
			fname:   fname,
			depsLog: d,
		}, nil
	}
	slog.InfoContext(ctx, "fallback to legacy deps_log", "err", err)
	// TODO: use new deps log if it doesn't exist.

	// fallback to ninja compat deps log.
	legacy, err := ninjautil.NewDepsLog(ctx, fname)
	if err != nil {
		return nil, err
	}
	if legacy.NeedsRecompact() {
		err = legacy.Recompact(ctx)
		if err != nil {
			slog.WarnContext(ctx, "failed to recompact deps log", "err", err)
			return nil, err
		}
	}
	slog.InfoContext(ctx, "use legacy deps_log", "file", fname, "elapsed", time.Since(started))
	return &DepsLog{
		fname:  fname,
		legacy: legacy,
	}, nil
}

// Reset resets deps log, so recorded entries is available for RetrievePaths/IDs.
func (d *DepsLog) Reset() {
	switch {
	case d.depsLog != nil:
		d.depsLog.Reset()
	case d.legacy != nil:
		d.legacy.Reset()
	}
}

// Close closes the deps log.
func (d *DepsLog) Close() error {
	switch {
	case d.depsLog != nil:
		return d.depsLog.Close()
	case d.legacy != nil:
		return d.legacy.Close()
	}
	return nil
}

// RetrievePaths returns deps log for the output, converting from id to path.
func (d *DepsLog) RetrievePaths(ctx context.Context, output string) ([]string, DepsLogKey, error) {
	switch {
	case d.depsLog != nil:
		return d.depsLog.RetrievePaths(ctx, output)
	case d.legacy != nil:
		deps, mtime, err := d.legacy.RetrievePaths(ctx, output)
		key := DepsLogKey{
			Target: output,
			Mtime:  mtime,
		}
		return deps, key, err
	}
	return nil, DepsLogKey{}, errors.New("no deps log")
}

// RetrieveIDs returns deps log for the output.
func (d *DepsLog) RetrieveIDs(ctx context.Context, out string) ([]int32, DepsLogKey, error) {
	switch {
	case d.depsLog != nil:
		return d.depsLog.RetrieveIDs(ctx, out)
	case d.legacy != nil:
		deps, mtime, err := d.legacy.RetrieveIDs(ctx, out)
		key := DepsLogKey{
			Target: out,
			Mtime:  mtime,
		}
		return deps, key, err
	}
	return nil, DepsLogKey{}, errors.New("no deps log")
}

// CheckKey checks DepsLogKey is valid with hashFS.
func (d *DepsLog) CheckKey(ctx context.Context, hashFS *hashfs.HashFS, bpath *build.Path, key DepsLogKey) (DepsLogState, error) {
	switch {
	case d.depsLog != nil:
		if key.Digest.IsZero() {
			return DepsLogStale, fmt.Errorf("deps key %q digest is zero", key.Target)
		}
		return checkDepsLogState(ctx, hashFS, bpath, key)
	case d.legacy != nil:
		if !key.Digest.IsZero() {
			slog.WarnContext(ctx, "deps key digest should be zero", "target", key.Target, "digest", key.Digest)
		}
		key.Digest = digest.Digest{}
		return checkDepsLogState(ctx, hashFS, bpath, key)
	}
	return DepsLogStale, errors.New("no deps log")
}

// NumPaths returns number of paths read at startup time.
func (d *DepsLog) NumPaths() int {
	switch {
	case d.depsLog != nil:
		return d.depsLog.NumPaths()
	case d.legacy != nil:
		return d.legacy.NumPaths()
	}
	return 0
}

// Path returns pathname for path id.
func (d *DepsLog) Path(id int) (string, error) {
	switch {
	case d.depsLog != nil:
		return d.depsLog.Path(id)
	case d.legacy != nil:
		return d.legacy.Path(id)
	}
	return "", errors.New("no deps log")
}

// Record records deps log for the output. This will write to disk.
// Returns whether any deps were updated.
// TODO(b/374196367): record digest of output.
func (d *DepsLog) Record(ctx context.Context, key DepsLogKey, deps []string) (bool, error) {
	switch {
	case d.depsLog != nil:
		return d.depsLog.Record(ctx, key, deps)
	case d.legacy != nil:
		return d.legacy.Record(ctx, key.Target, key.Mtime, deps)
	}
	return false, nil
}

// RecordedTargets returns a list of targets that have deps log.
func (d *DepsLog) RecordedTargets() []string {
	switch {
	case d.depsLog != nil:
		return d.depsLog.RecordedTargets()
	case d.legacy != nil:
		return d.legacy.RecordedTargets()
	}
	return nil
}

const depsLogFileSignature = "# siso_deps\n"
const depsLogCurrentVersion = 1

// File format
//
//  0000: | <signature 12bytes> | <version 4 bytes> |
//  0010: | <len 4 bytes> | <serialized proto 4 bytes align ...>|
//
//  version/len in little endian int32.
//
// https://protobuf.dev/programming-guides/techniques/#streaming

type depsLog struct {
	fname string

	// read-only data for Get.
	rPaths   []string
	rPathIdx map[string]int
	rDeps    []*depsRecord

	mu      sync.Mutex
	paths   []string
	pathIdx map[string]int
	deps    []*depsRecord

	w *os.File

	needsRecompact bool
}

type depsRecord struct {
	mtime  int64
	digest digest.Digest
	inputs []int32 // index of depsLog.rPaths/paths.
}

var errUnexpectedSignature = errors.New("unexpected signature")
var errBrokenDepsLog = errors.New("broken deps log")

func newDepsLog(ctx context.Context, fname string) (*depsLog, error) {
	if fname == "" {
		return nil, errors.New("no siso_deps")
	}
	d := &depsLog{
		fname:    fname,
		rPathIdx: make(map[string]int),
		pathIdx:  make(map[string]int),
	}
	err := d.readDepsLog(ctx)
	if err != nil {
		return nil, err
	}
	return d, nil
}

func (d *depsLog) readDepsLog(ctx context.Context) error {
	f, err := os.Open(d.fname)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := d.verifySignature(ctx, f); err != nil {
		return fmt.Errorf("%w: %v", errUnexpectedSignature, err)
	}
	if err := d.verifyVersion(ctx, f); err != nil {
		return fmt.Errorf("%w: %v", errBrokenDepsLog, err)
	}
	headerOffset, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return fmt.Errorf("%w: %v", errBrokenDepsLog, err)
	}
	fbuf, err := io.ReadAll(f)
	if err != nil {
		return fmt.Errorf("%w: %v", errBrokenDepsLog, err)
	}
	rd := bytes.NewReader(fbuf)
	const maxRecordSize = 4 * 1024 * 1024
	buf := make([]byte, maxRecordSize+1)
	m := &pb.DepsLogRecord{}
	var offset int64
	totalRecords := 0
	uniqueRecords := 0
	broken := false
	v3 := slog.Default().Enabled(ctx, slog.LevelDebug-2)
readLoop:
	for {
		offset, err = rd.Seek(0, io.SeekCurrent)
		if v3 {
			slog.LogAttrs(ctx, slog.LevelDebug-2, "deps_log seek", slog.Int64("offset", headerOffset+offset), slog.Any("err", err))
		}
		if err != nil {
			slog.WarnContext(ctx, "failed to get offset", "err", err)
			broken = true
			break readLoop
		}
		n, err := d.readDepsRecord(ctx, rd, buf, v3)
		if v3 {
			slog.LogAttrs(ctx, slog.LevelDebug-2, "read deps record", slog.Int64("offset", headerOffset+offset), slog.Int("size", n), slog.Any("err", err))
		}
		if errors.Is(err, io.EOF) {
			break readLoop
		}
		if err != nil {
			slog.WarnContext(ctx, "failed to read record", "offset", headerOffset+offset, "err", err)
			broken = true
			break readLoop
		}
		m.Reset()
		err = proto.Unmarshal(buf[:n], m)
		if err != nil {
			slog.WarnContext(ctx, "failed to unmarshal record", "offset", headerOffset+offset, "err", err)
			broken = true
			break readLoop
		}
		for _, path := range m.Paths {
			if path.Id != int64(len(d.paths)) {
				slog.WarnContext(ctx, "unexpected path id", "id", path.Id, "want", len(d.paths))
				broken = true
				break readLoop
			}
			d.pathIdx[path.Pathname] = len(d.paths)
			d.paths = append(d.paths, path.Pathname)
		}
	depsRecordLoop:
		for _, deps := range m.Deps {
			if deps.OutId < 0 || deps.OutId >= int64(len(d.paths)) {
				slog.WarnContext(ctx, "bad path id", "id", deps.OutId, "paths", len(d.paths))
				broken = true
				continue
			}
			inputs := make([]int32, len(deps.InputIds))
			for i, input := range deps.InputIds {
				if input < 0 || input >= int64(len(d.paths)) || input > math.MaxInt32 {
					slog.WarnContext(ctx, "bad path id", "id", input, "paths", len(d.paths))
					broken = true
					continue depsRecordLoop
				}
				inputs[i] = int32(input)
			}
			rec := &depsRecord{
				mtime: deps.OutMtime,
				digest: digest.Digest{
					Hash:      deps.OutHash,
					SizeBytes: deps.OutSizeBytes,
				},
				inputs: inputs,
			}
			totalRecords++
			if !d.update(ctx, deps.OutId, rec, v3) {
				uniqueRecords++
			}
		}
		if broken {
			break readLoop
		}
	}

	// need recompact the log if there are too many dead records.
	// https://github.com/ninja-build/ninja/blob/36843d387cb0621c1a288179af223d4f1410be73/src/deps_log.cc#L280
	const minCompactionEntryCount = 1000
	const compactionRatio = 3
	d.needsRecompact = broken || (totalRecords > minCompactionEntryCount && totalRecords > uniqueRecords*compactionRatio) || totalRecords == 0

	slog.InfoContext(ctx, "siso deps loaded",
		"file", d.fname,
		"paths", len(d.paths),
		"deps", len(d.deps),
		"total", totalRecords,
		"unique", uniqueRecords,
		"recompact", d.needsRecompact,
		"broken", broken)
	d.rPaths = d.paths
	maps.Copy(d.rPathIdx, d.pathIdx)
	d.rDeps = slices.Clone(d.deps)
	return nil
}

func (*depsLog) verifySignature(ctx context.Context, f io.Reader) error {
	buf := make([]byte, len(depsLogFileSignature))
	n, err := f.Read(buf)
	if slog.Default().Enabled(ctx, slog.LevelDebug-2) {
		slog.LogAttrs(ctx, slog.LevelDebug-2, "deps_log signature", slog.String("signature", string(buf)), slog.Int("n", n), slog.Any("err", err))
	}
	if err != nil || n != len(buf) {
		return fmt.Errorf("failed to read file signature=%d: %w", n, err)
	}
	if !bytes.Equal(buf, []byte(depsLogFileSignature)) {
		return fmt.Errorf("wrong signature %q!=%q", buf, depsLogFileSignature)
	}
	return nil
}

func (*depsLog) verifyVersion(ctx context.Context, f io.Reader) error {
	var ver int32
	err := binary.Read(f, binary.LittleEndian, &ver)
	if slog.Default().Enabled(ctx, slog.LevelDebug-2) {
		slog.LogAttrs(ctx, slog.LevelDebug-2, "deps_log version", slog.Int64("version", int64(ver)), slog.Any("err", err))
	}
	if err != nil {
		return fmt.Errorf("failed to read version: %w", err)
	}
	if ver != depsLogCurrentVersion {
		return fmt.Errorf("wrong version %d", ver)
	}
	return nil
}

func (*depsLog) readDepsRecord(ctx context.Context, f io.Reader, buf []byte, v3 bool) (int, error) {
	var size int32
	err := binary.Read(f, binary.LittleEndian, &size)
	if v3 {
		slog.LogAttrs(ctx, slog.LevelDebug-2, "deps_log record size", slog.Int64("size", int64(size)), slog.Any("err", err))
	}
	if err != nil {
		return 0, fmt.Errorf("failed to read record size: %w", err)
	}
	padding := depsRecordPadding(size)
	recSize := int(size) + padding
	if recSize > len(buf) {
		return 0, fmt.Errorf("too large record %d", size)
	}
	_, err = f.Read(buf[:recSize])
	if err != nil {
		return 0, fmt.Errorf("failed to read record %d: %w", recSize, err)
	}
	return int(size), nil
}

func (d *depsLog) Close() error {
	if d == nil || d.w == nil {
		return nil
	}
	err := d.w.Close()
	d.w = nil
	return err
}

func (d *depsLog) Reset() {
	d.mu.Lock()
	d.rPaths = d.paths
	maps.Copy(d.rPathIdx, d.pathIdx)
	d.rDeps = slices.Clone(d.deps)
	d.mu.Unlock()
}

func (d *depsLog) recompactIfNeeded(ctx context.Context) error {
	if !d.needsRecompact {
		return nil
	}
	slog.InfoContext(ctx, ".siso_deps recompact")
	err := d.Close()
	if err != nil {
		return fmt.Errorf("failed to close before recompact: %w", err)
	}
	tempPath := d.fname + ".recompact"
	createNewDepsLogFile(ctx, tempPath)
	nd := &depsLog{
		fname:    tempPath,
		rPathIdx: make(map[string]int),
		pathIdx:  make(map[string]int),
	}
	err = nd.openForWrite()
	if err != nil {
		return err
	}

	// write out all deps again.
	for i := range len(d.rDeps) {
		deps := d.rDeps[i]
		if deps == nil {
			continue
		}
		key := DepsLogKey{
			Target: d.rPaths[i],
			Mtime:  time.Unix(0, deps.mtime),
			Digest: deps.digest,
		}
		inputs := make([]string, len(deps.inputs))
		for i, in := range deps.inputs {
			inputs[i] = d.rPaths[in]
		}
		_, err = nd.Record(ctx, key, inputs)
		if err != nil {
			nd.Close()
			return fmt.Errorf("record in recompaction: %w", err)
		}
	}
	err = nd.Close()
	if err != nil {
		return fmt.Errorf("close recompacted deps log: %w", err)
	}
	err = os.Rename(nd.fname, d.fname)
	if err != nil {
		return fmt.Errorf("rename compacted deps log: %w", err)
	}

	d.mu.Lock()
	d.rPaths = nd.paths
	clear(d.rPathIdx)
	maps.Copy(d.rPathIdx, nd.pathIdx)
	d.rDeps = slices.Clone(nd.deps)

	d.paths = nd.paths
	d.pathIdx = nd.pathIdx
	d.deps = nd.deps
	d.mu.Unlock()

	d.needsRecompact = false
	return nil
}

func createNewDepsLogFile(ctx context.Context, fname string) {
	os.Remove(fname)
	f, err := os.Create(fname)
	if err != nil {
		slog.WarnContext(ctx, "failed to create new deps log", "file", fname, "err", err)
		return
	}
	_, err = f.Write([]byte(depsLogFileSignature))
	if err != nil {
		slog.WarnContext(ctx, "failed to set file signature", "file", fname, "err", err)
	}
	err = binary.Write(f, binary.LittleEndian, int32(depsLogCurrentVersion))
	if err != nil {
		slog.WarnContext(ctx, "failed to set version", "file", fname, "err", err)
	}
	err = f.Close()
	if err != nil {
		slog.WarnContext(ctx, "failed to close deps log", "file", fname, "err", err)
	}
	slog.InfoContext(ctx, "created new deps log file", "file", fname)
}

func (d *depsLog) openForWrite() error {
	var err error
	d.w, err = os.OpenFile(d.fname, os.O_APPEND|os.O_WRONLY, 0644)
	return err
}

func (d *depsLog) update(ctx context.Context, outID int64, rec *depsRecord, v3 bool) bool {
	existed := int(outID) < len(d.deps)
	if !existed {
		newLen := int(outID) + 1
		d.deps = slices.Grow(d.deps, newLen-len(d.deps))[:newLen]
	}
	if v3 {
		slog.LogAttrs(ctx, slog.LevelDebug-2, "update deps", slog.Int64("out", outID), slog.Any("deps", rec))
	}
	d.deps[outID] = rec
	return existed
}

var ErrNoDepsLog = errors.New("deps not found")

// RetrievePaths returns deps log for the output, converting from id to path.
func (d *depsLog) RetrievePaths(ctx context.Context, output string) ([]string, DepsLogKey, error) {
	ids, key, err := d.RetrieveIDs(ctx, output)
	if err != nil {
		return nil, key, err
	}
	deps := make([]string, len(ids))
	for i, id := range ids {
		path, err := d.Path(int(id))
		if err != nil {
			return nil, key, fmt.Errorf("inputs[%d]=%d: %w", i, id, err)
		}
		deps[i] = path
	}
	return deps, key, err
}

// RetrieveIDs returns deps log for the output.
func (d *depsLog) RetrieveIDs(ctx context.Context, output string) ([]int32, DepsLogKey, error) {
	var key DepsLogKey
	if d == nil {
		return nil, key, errors.New("no deps log")
	}
	output = filepath.ToSlash(output)
	i, found := d.rPathIdx[output]
	if !found {
		return nil, key, ErrNoDepsLog
	}
	if i < 0 || i >= len(d.rPaths) {
		return nil, key, fmt.Errorf("no path entry for %s %d: %w", output, i, ErrNoDepsLog)
	}
	if d.rPaths[i] != output {
		slog.ErrorContext(ctx, "inconsistent paths in deps log", "output", output, "index", i, "path", d.rPaths[i])
		return nil, key, errors.New("inconsistent path in deps log")
	}
	if i >= len(d.rDeps) {
		return nil, key, fmt.Errorf("no deps log entry: %w", ErrNoDepsLog)
	}
	deps := d.rDeps[i]
	if deps == nil {
		return nil, key, fmt.Errorf("no deps log entry: %w", ErrNoDepsLog)
	}
	key.Target = output
	key.Mtime = time.Unix(0, deps.mtime)
	key.Digest = deps.digest
	return deps.inputs, key, nil
}

// NumPaths returns number of paths read at startup time.
func (d *depsLog) NumPaths() int {
	return len(d.rPaths)
}

// Path returns pathname for path id.
func (d *depsLog) Path(id int) (string, error) {
	if id < 0 {
		return "", fmt.Errorf("index=%d (< 0)", id)
	}
	if id < len(d.rPaths) {
		return d.rPaths[id], nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if id < len(d.paths) {
		return d.paths[id], nil
	}
	return "", fmt.Errorf("index=%d (> %d)", id, len(d.paths))
}

func (d *depsLog) lookupDepRecord(i int) (*depsRecord, error) {
	if i >= len(d.deps) {
		return nil, fmt.Errorf("index=%d (> %d)", i, len(d.deps))
	}
	deps := d.deps[i]
	if deps == nil {
		return nil, fmt.Errorf("index=%d nil entry", i)
	}
	return deps, nil
}

func depsRecordPadding(sz int32) int {
	padding := 0
	if n := sz % 4; n > 0 {
		padding = 4 - int(n)
	}
	return padding
}

// Record records deps log for the output. This will write to disk.
// Returns whether any deps were updated.
func (d *depsLog) Record(ctx context.Context, key DepsLogKey, deps []string) (bool, error) {
	if d == nil {
		return false, nil
	}
	output := filepath.ToSlash(key.Target)
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.w == nil {
		err := d.openForWrite()
		if err != nil {
			return false, err
		}
	}

	var rec *pb.DepsLogRecord
	i, added := d.uniquePathIdx(output)
	if i > math.MaxInt32 {
		return false, fmt.Errorf("too many paths in deps log: %d", i)
	}
	if added {
		rec = &pb.DepsLogRecord{}
		rec.Paths = append(rec.Paths, &pb.PathRecord{
			Id:       int64(i),
			Pathname: output,
		})
	}
	inputs := make([]int64, 0, len(deps))
	depIDs := make([]int32, 0, len(deps))
	for i, dep := range deps {
		dep = filepath.ToSlash(dep)
		di, added := d.uniquePathIdx(dep)
		if di > math.MaxInt32 {
			return false, fmt.Errorf("too many paths in deps log: %d", di)
		}
		deps[i] = d.paths[di]
		if added {
			if rec == nil {
				rec = &pb.DepsLogRecord{}
			}
			rec.Paths = append(rec.Paths, &pb.PathRecord{
				Id:       int64(di),
				Pathname: dep,
			})
		}
		inputs = append(inputs, int64(di))
		depIDs = append(depIDs, int32(di))
	}
	if rec == nil {
		dr, err := d.lookupDepRecord(i)
		if err != nil {
			rec = &pb.DepsLogRecord{}
		} else {
			// Verify the stored record.
			if len(depIDs) != len(dr.inputs) {
				rec = &pb.DepsLogRecord{}
			} else if key.Mtime.UnixNano() != dr.mtime {
				rec = &pb.DepsLogRecord{}
			} else if key.Digest != dr.digest {
				rec = &pb.DepsLogRecord{}
			} else {
				for i, di := range dr.inputs {
					if di != depIDs[i] {
						rec = &pb.DepsLogRecord{}
					}
				}
			}
		}
	}
	if rec == nil {
		return false, nil
	}
	rec.Deps = append(rec.Deps, &pb.DepsRecord{
		OutId:        int64(i),
		OutMtime:     key.Mtime.UnixNano(),
		OutHash:      key.Digest.Hash,
		OutSizeBytes: key.Digest.SizeBytes,
		InputIds:     inputs,
	})
	v3 := slog.Default().Enabled(ctx, slog.LevelDebug-2)
	d.update(ctx, int64(i), &depsRecord{
		mtime:  key.Mtime.UnixNano(),
		digest: key.Digest,
		inputs: depIDs,
	}, v3)
	sz := proto.Size(rec)
	padding := depsRecordPadding(int32(sz))
	buf := make([]byte, 4, 4+sz+padding)
	buf, err := proto.MarshalOptions{}.MarshalAppend(buf, rec)
	if err != nil {
		return false, err
	}
	sz = len(buf) - 4
	_, err = binary.Encode(buf, binary.LittleEndian, int32(sz))
	if err != nil {
		return false, err
	}
	if padding > 0 {
		buf = append(buf, make([]byte, padding)...)
	}
	if len(buf)%4 != 0 {
		return false, fmt.Errorf("record size is not 4 byte aligned? size=%d len(buf)=%d", sz, len(buf))
	}
	n, err := d.w.Write(buf)
	if v3 {
		slog.LogAttrs(ctx, slog.LevelDebug-2, "write deps record", slog.Int("size", sz), slog.Int("buf_len", len(buf)), slog.Int("written", n), slog.Any("err", err))
	}
	if err != nil {
		return false, err
	}
	if n != len(buf) {
		return false, fmt.Errorf("partial write? n=%d record=%d", n, len(buf))
	}
	return true, nil
}

func (d *depsLog) uniquePathIdx(path string) (int, bool) {
	i, found := d.pathIdx[path]
	if found {
		return i, false
	}
	d.paths = append(d.paths, path)
	i = len(d.paths) - 1
	d.pathIdx[path] = i
	return i, true
}

// RecordedTargets returns a list of targets that have deps log.
func (d *depsLog) RecordedTargets() []string {
	var targets []string
	for i, target := range d.rPaths {
		if i >= len(d.rDeps) {
			break
		}
		if d.rDeps[i] == nil {
			continue
		}
		targets = append(targets, target)
	}
	return targets
}
