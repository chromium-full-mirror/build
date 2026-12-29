// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjautil

import (
	"bytes"
	"context"
	"encoding/binary"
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
)

// DepsLog is an in-memory representation of ninja's depslog.
// It supports creating new depslog files and reading existing depslog files,
// as well as adding new records to open depslog files.
// Format:
// https://github.com/ninja-build/ninja/blob/87111bff382655075f2577c591745a335f0103c7/src/deps_log.h
type DepsLog struct {
	fname string

	// read-only data for Get.
	rPaths   []string
	rPathIdx map[string]int
	rDeps    []*depsRecord

	mu               sync.Mutex
	paths            []string
	pathIdx          map[string]int
	deps             []*depsRecord
	depIDsBuf        []int32
	keepInputs       bool
	hasDroppedInputs bool

	w *os.File

	needsRecompact bool
}

const fileSignature = "# ninjadeps\n"
const currentVersion = 4
const maxRecordSize = 1<<19 - 1

// record length.
// high bit indicates record type.
//
//	unset - path record
//	set   - deps record
//
// max record sizes are capped at 512kB
type recordHeader int32

func (h recordHeader) IsDepsRecord() bool {
	return (h >> 31) != 0
}

func (h recordHeader) RecordSize() int {
	return int(h) & 0x7FFFFFF
}

type depsRecord struct {
	mtime      int64
	inputs     []int32 // index of depsLog.rPaths; nil when dropped is true
	inputsHash uint64  // FNV-1a hash of little-endian input IDs when dropped is true
	ninputs    int32
	dropped    bool
}

func verifySignature(ctx context.Context, f io.Reader) error {
	buf := make([]byte, len(fileSignature))
	n, err := f.Read(buf)
	if slog.Default().Enabled(ctx, slog.LevelDebug-2) {
		slog.LogAttrs(ctx, slog.LevelDebug-2, "deps log signature",
			slog.String("signature", string(buf)),
			slog.Int("bytes", n),
			slog.Any("err", err))
	}
	if err != nil || n != len(buf) {
		return fmt.Errorf("failed to read file signature=%d: %w", n, err)
	}
	if !bytes.Equal(buf, []byte(fileSignature)) {
		return fmt.Errorf("wrong signature %q", buf)
	}
	return nil
}

func verifyVersion(ctx context.Context, f io.Reader) error {
	var ver int32
	err := binary.Read(f, binary.LittleEndian, &ver)
	if slog.Default().Enabled(ctx, slog.LevelDebug-2) {
		slog.LogAttrs(ctx, slog.LevelDebug-2, "deps log version",
			slog.Int("version", int(ver)),
			slog.Any("err", err))
	}
	if err != nil {
		return fmt.Errorf("failed to read version: %w", err)
	}
	if ver != currentVersion {
		return fmt.Errorf("wrong version %d", ver)
	}
	return nil
}

func readDepsRecord(ctx context.Context, buf []byte, depsLogPaths []string, v3 bool) (int32, *depsRecord, error) {
	// dependency record
	// array of 4-byte integers
	//   output path id
	//   output path mtime_lo
	//   output path mtime_hi
	//   input path id, ...
	size := len(buf)
	if size < 12 {
		return -1, nil, fmt.Errorf("bad deps record size %d", size)
	}
	word := func(i int) uint32 { return binary.LittleEndian.Uint32(buf[4*i:]) }
	if v3 {
		slog.LogAttrs(ctx, slog.LevelDebug-2, "deps record", slog.Int("size", size))
	}
	outID := int32(word(0))
	mtime := int64(word(2))<<32 | int64(word(1))
	n := size/4 - 3
	deps := &depsRecord{mtime: mtime, inputs: make([]int32, n)}
	for i := range n {
		id := int(word(3 + i))
		if id >= len(depsLogPaths) {
			slog.WarnContext(ctx, "bad path id in deps record", "id", id, "paths", len(depsLogPaths))
			return -1, nil, nil
		}
		deps.inputs[i] = int32(id)
	}

	return outID, deps, nil
}

func readPathRecord(ctx context.Context, buf []byte, numDepsLogPaths int, v3 bool) (string, error) {
	// path record
	//  string name of the path
	//  up to 3 padding bytes to align on 4 byte boundaries
	//  one's complement of the expected index of the record
	//  checksum (4 bytes)
	size := len(buf)
	pathSize := size - 4
	for range 3 {
		if pathSize-1 < 0 || pathSize-1 >= len(buf) {
			return "", fmt.Errorf("path size is corrupted? size=%d buf_size=%d", size, len(buf))
		}
		if buf[pathSize-1] == 0 {
			pathSize--
		}
	}
	pathname := string(buf[:pathSize])
	if v3 {
		slog.LogAttrs(ctx, slog.LevelDebug-2, "path record",
			slog.String("path", pathname),
			slog.Int("index", numDepsLogPaths))
	}

	checksum := int32(binary.LittleEndian.Uint32(buf[size-4:]))
	if v3 {
		slog.LogAttrs(ctx, slog.LevelDebug-2, "path record checksum",
			slog.String("checksum", fmt.Sprintf("0x%08x", uint32(checksum))))
	}
	expectedID := ^checksum
	if numDepsLogPaths != int(expectedID) {
		return "", fmt.Errorf("failed to match checksum %x -> %d != %d", checksum, expectedID, numDepsLogPaths)
	}
	return pathname, nil
}

// countPathRecords returns the number of path records in records, up to
// the first malformed record.
func countPathRecords(records []byte) int {
	n := 0
	for len(records) >= 4 {
		header := recordHeader(binary.LittleEndian.Uint32(records))
		size := header.RecordSize()
		if size > maxRecordSize || len(records)-4 < size {
			break
		}
		if !header.IsDepsRecord() {
			n++
		}
		records = records[4+size:]
	}
	return n
}

// NewDepsLog reads or creates a new deps log.
// If there are read errors, returns a truncated deps log.
func NewDepsLog(ctx context.Context, fname string) (*DepsLog, error) {
	if fname == "" {
		return nil, errors.New("no ninja_deps")
	}
	depsLog := &DepsLog{
		fname:    fname,
		rPathIdx: make(map[string]int),
		pathIdx:  make(map[string]int),
	}
	fbuf, err := os.ReadFile(fname)
	if os.IsNotExist(err) {
		slog.InfoContext(ctx, "ninja_deps does not exist", "path", fname, "err", err)
		createNewDepsLogFile(ctx, fname)
		return depsLog, nil
	}
	if err != nil {
		return nil, err
	}
	f := bytes.NewReader(fbuf)
	if err = verifySignature(ctx, f); err != nil {
		slog.WarnContext(ctx, "ninja_deps signature error", "path", fname, "err", err)
		createNewDepsLogFile(ctx, fname)
		return depsLog, nil
	}
	if err = verifyVersion(ctx, f); err != nil {
		slog.WarnContext(ctx, "ninja_deps version error", "path", fname, "err", err)
		createNewDepsLogFile(ctx, fname)
		return depsLog, nil
	}
	// Perform read loop. Truncates with current state of deps log if error
	// encountered while parsing (i.e. broken input should never cause error)
	totalRecords := 0
	uniqueRecords := 0
	broken := false
	rest := fbuf[len(fbuf)-f.Len():]
	// Output ids are path ids, so the number of path records bounds both.
	numPaths := countPathRecords(rest)
	depsLog.paths = make([]string, 0, numPaths)
	depsLog.pathIdx = make(map[string]int, numPaths)
	depsLog.deps = make([]*depsRecord, 0, numPaths)
	v3 := slog.Default().Enabled(ctx, slog.LevelDebug-2)
readLoop:
	for len(rest) > 0 {
		offset := len(fbuf) - len(rest)
		if v3 {
			slog.LogAttrs(ctx, slog.LevelDebug-2, "deps log offset", slog.Int("offset", offset))
		}
		if len(rest) < 4 {
			slog.ErrorContext(ctx, "failed to read deps log header", "offset", offset, "err", io.ErrUnexpectedEOF)
			broken = true
			break readLoop
		}
		header := recordHeader(binary.LittleEndian.Uint32(rest))
		if v3 {
			slog.LogAttrs(ctx, slog.LevelDebug-2, "deps log header",
				slog.String("header", fmt.Sprintf("0x%08x", uint32(header))))
		}
		size := header.RecordSize()
		if size > maxRecordSize {
			slog.ErrorContext(ctx, "too large deps log record", "size", size, "offset", offset)
			broken = true
			break readLoop
		}
		if len(rest)-4 < size {
			slog.ErrorContext(ctx, "failed to read deps log record", "size", size, "offset", offset, "available", len(rest)-4)
			broken = true
			break readLoop
		}
		rec := rest[4 : 4+size]
		rest = rest[4+size:]
		if header.IsDepsRecord() {
			outID, deps, err := readDepsRecord(ctx, rec, depsLog.paths, v3)
			if err != nil {
				slog.ErrorContext(ctx, "failed to parse deps record", "offset", offset, "err", err)
				broken = true
				break readLoop
			}
			// don't update if deps record is invalid, but allow continuation
			if outID != -1 {
				totalRecords++
				if !depsLog.updateLog(ctx, outID, deps, v3) {
					uniqueRecords++
				}
			}
		} else {
			pathname, err := readPathRecord(ctx, rec, len(depsLog.paths), v3)
			if err != nil {
				slog.ErrorContext(ctx, "failed to parse path record", "offset", offset, "err", err)
				broken = true
				break readLoop
			}
			depsLog.pathIdx[pathname] = len(depsLog.paths)
			depsLog.paths = append(depsLog.paths, pathname)
		}
	}
	// need recompact the log if there are too many dead records.
	// https://github.com/ninja-build/ninja/blob/36843d387cb0621c1a288179af223d4f1410be73/src/deps_log.cc#L280
	const minCompactionEntryCount = 1000
	const compactionRatio = 3
	depsLog.needsRecompact = broken || (totalRecords > minCompactionEntryCount && totalRecords > uniqueRecords*compactionRatio) || totalRecords == 0

	slog.InfoContext(ctx, "loaded ninja deps",
		"path", depsLog.fname,
		"paths", len(depsLog.paths),
		"deps", len(depsLog.deps),
		"total", totalRecords,
		"unique", uniqueRecords,
		"recompact", depsLog.needsRecompact,
		"broken", broken)
	depsLog.rPaths = depsLog.paths
	depsLog.rPathIdx = maps.Clone(depsLog.pathIdx)
	depsLog.rDeps = slices.Clone(depsLog.deps)

	return depsLog, nil
}

// Reset resets deps log, so recorded entries is available for RetrievePaths/IDs.
func (d *DepsLog) Reset() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.hasDroppedInputs {
		d.rPaths = d.paths
		maps.Copy(d.rPathIdx, d.pathIdx)
		d.rDeps = slices.Clone(d.deps)
		return
	}
	// d.w stays open for append while d.fname is reloaded here; this is safe
	// because d.w writes unbuffered directly to the OS file and nothing replaces
	// d.fname underneath (Recompact closes d.w first). If buffered writes are
	// ever added to DepsLog, flush d.w before reloading.
	nd, err := NewDepsLog(context.Background(), d.fname)
	if err != nil {
		slog.ErrorContext(context.Background(), "failed to reload deps log on Reset", "path", d.fname, "err", err)
		return
	}
	d.rPaths = nd.rPaths
	d.rPathIdx = nd.rPathIdx
	d.rDeps = nd.rDeps
	d.paths = nd.paths
	d.pathIdx = nd.pathIdx
	d.deps = nd.deps
	d.needsRecompact = nd.needsRecompact
	d.hasDroppedInputs = false
}

// NeedsRecompact reports whether it needs recompact or not.
func (d *DepsLog) NeedsRecompact() bool {
	return d.needsRecompact
}

// Recompact recompacts deps log file, i.e.
// rewrites the known log entries, throwing away old data.
func (d *DepsLog) Recompact(ctx context.Context) error {
	slog.InfoContext(ctx, ".siso_deps recompact")
	err := d.Close()
	if err != nil {
		return fmt.Errorf("failed to close before recompact: %w", err)
	}

	tempPath := d.fname + ".recompact"
	// openForWrite() opens for append.  Make sure it's not appending to a
	// left-over file from a previous recompaction attempt that crashed somehow.
	os.Remove(tempPath)
	createNewDepsLogFile(ctx, tempPath)
	nd := &DepsLog{
		fname:      tempPath,
		rPathIdx:   make(map[string]int),
		pathIdx:    make(map[string]int),
		keepInputs: true,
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
		// TODO: ignore if entry has deps= for now?
		out := d.rPaths[i]
		mtime := time.Unix(0, deps.mtime)
		inputs := make([]string, len(deps.inputs))
		for i, in := range deps.inputs {
			inputs[i] = d.rPaths[in]
		}
		_, err = nd.Record(ctx, out, mtime, inputs)
		if err != nil {
			nd.Close()
			return fmt.Errorf("record in recompaction: %w", err)
		}
	}
	err = nd.Close()
	if err != nil {
		return fmt.Errorf("close recompacted deps log: %w", err)
	}

	err = os.Remove(d.fname)
	if err != nil {
		return fmt.Errorf("remove old deps log: %w", err)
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
	d.hasDroppedInputs = false
	d.mu.Unlock()

	d.needsRecompact = false
	return nil
}

// Close closes the deps log.
func (d *DepsLog) Close() error {
	if d == nil || d.w == nil {
		return nil
	}
	err := d.w.Close()
	d.w = nil
	return err
}

// update updates deps records of output identified by outID
// and returns true if updated, false if added.
func (d *DepsLog) update(ctx context.Context, outID int32, deps *depsRecord) bool {
	return d.updateLog(ctx, outID, deps, slog.Default().Enabled(ctx, slog.LevelDebug-2))
}

// updateLog implements update using a precomputed v3 flag for callers in loops.
func (d *DepsLog) updateLog(ctx context.Context, outID int32, deps *depsRecord, v3 bool) bool {
	existed := int(outID) < len(d.deps)
	if !existed {
		newLen := int(outID) + 1
		d.deps = slices.Grow(d.deps, newLen-len(d.deps))[:newLen]
	}
	if v3 {
		slog.LogAttrs(ctx, slog.LevelDebug-2, "update deps",
			slog.Int("out_id", int(outID)),
			slog.Any("deps", deps))
	}
	d.deps[outID] = deps
	return existed
}

var ErrNoDepsLog = errors.New("deps not found")

// RetrievePaths returns deps log for the output, converting from id to path.
func (d *DepsLog) RetrievePaths(ctx context.Context, output string) ([]string, time.Time, error) {
	ids, mtime, err := d.RetrieveIDs(ctx, output)
	if err != nil {
		return nil, mtime, err
	}
	deps := make([]string, len(ids))
	for i, id := range ids {
		path, err := d.Path(int(id))
		if err != nil {
			return nil, mtime, fmt.Errorf("inputs[%d]=%d: %w", i, id, err)
		}
		deps[i] = path
	}
	return deps, mtime, err
}

// RetrieveIDs returns deps log for the output.
func (d *DepsLog) RetrieveIDs(ctx context.Context, output string) ([]int32, time.Time, error) {
	var mtime time.Time
	if d == nil {
		return nil, mtime, errors.New("no deps log")
	}
	output = filepath.ToSlash(output)
	i, found := d.rPathIdx[output]
	if !found {
		return nil, mtime, ErrNoDepsLog
	}
	if i < 0 || i >= len(d.rPaths) {
		return nil, mtime, fmt.Errorf("no path entry for %s %d: %w", output, i, ErrNoDepsLog)
	}
	if d.rPaths[i] != output {
		slog.ErrorContext(ctx, "inconsistent paths in deps log", "output", output, "index", i, "stored", d.rPaths[i])
		return nil, mtime, errors.New("inconsistent path in deps log")
	}
	if i >= len(d.rDeps) {
		return nil, mtime, fmt.Errorf("no deps log entry: %w", ErrNoDepsLog)
	}
	deps := d.rDeps[i]
	if deps == nil {
		return nil, mtime, fmt.Errorf("no deps log entry: %w", ErrNoDepsLog)
	}
	return deps.inputs, time.Unix(0, deps.mtime), nil
}

// NumPaths returns number of paths read at startup time.
func (d *DepsLog) NumPaths() int {
	return len(d.rPaths)
}

// Path returns pathname for path id.
func (d *DepsLog) Path(id int) (string, error) {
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

func (d *DepsLog) lookupDepRecord(i int) (*depsRecord, error) {
	if i >= len(d.deps) {
		return nil, fmt.Errorf("index=%d (> %d)", i, len(d.deps))
	}
	deps := d.deps[i]
	if deps == nil {
		return nil, fmt.Errorf("index=%d nil entry", i)
	}
	return deps, nil
}

func (d *DepsLog) openForWrite() error {
	var err error
	d.w, err = os.OpenFile(d.fname, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	return err
}

func hashDepIDs(ids []int32) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for _, id := range ids {
		u := uint32(id)
		h ^= uint64(byte(u))
		h *= prime64
		h ^= uint64(byte(u >> 8))
		h *= prime64
		h ^= uint64(byte(u >> 16))
		h *= prime64
		h ^= uint64(byte(u >> 24))
		h *= prime64
	}
	return h
}

// Record records deps log for the output. This will write to disk.
// Returns whether any deps were updated.
func (d *DepsLog) Record(ctx context.Context, output string, mtime time.Time, deps []string) (bool, error) {
	if d == nil {
		return false, nil
	}
	output = filepath.ToSlash(output)
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.w == nil {
		err := d.openForWrite()
		if err != nil {
			return false, err
		}
	}

	willUpdateDeps := false
	i, added := d.uniquePathIdx(output)
	if i > math.MaxInt32 {
		return false, fmt.Errorf("too many paths in deps log: %d", i)
	}
	if added {
		willUpdateDeps = true
		err := d.recordPath(i, output)
		if err != nil {
			return false, fmt.Errorf("failed to record for output %s: %w", output, err)
		}
	}
	depIDs := d.depIDsBuf[:0]
	defer func() {
		if cap(depIDs) <= 1<<18 {
			d.depIDsBuf = depIDs[:0]
		} else {
			d.depIDsBuf = nil
		}
	}()
	for j, dep := range deps {
		dep = filepath.ToSlash(dep)
		di, added := d.uniquePathIdx(dep)
		if di > math.MaxInt32 {
			return false, fmt.Errorf("too many paths in deps log: %d", di)
		}
		deps[j] = d.paths[di]
		if added {
			willUpdateDeps = true
			err := d.recordPath(di, dep)
			if err != nil {
				return false, fmt.Errorf("failed to record for dep %s: %w", dep, err)
			}
		}
		depIDs = append(depIDs, int32(di))
	}
	var sum uint64
	var hasSum bool
	if !willUpdateDeps {
		dr, err := d.lookupDepRecord(i)
		if err != nil {
			willUpdateDeps = true
		} else if dr.dropped {
			if len(depIDs) != int(dr.ninputs) || mtime.UnixNano() != dr.mtime {
				willUpdateDeps = true
			} else {
				sum = hashDepIDs(depIDs)
				hasSum = true
				if sum != dr.inputsHash {
					willUpdateDeps = true
				}
			}
		} else if len(depIDs) != len(dr.inputs) || mtime.UnixNano() != dr.mtime || !slices.Equal(dr.inputs, depIDs) {
			willUpdateDeps = true
		}
	}
	if !willUpdateDeps {
		return false, nil
	}
	if err := d.recordDeps(i, mtime, depIDs); err != nil {
		return false, err
	}
	if d.keepInputs {
		d.update(ctx, int32(i), &depsRecord{mtime: mtime.UnixNano(), inputs: slices.Clone(depIDs)})
	} else {
		if !hasSum {
			sum = hashDepIDs(depIDs)
		}
		d.update(ctx, int32(i), &depsRecord{
			mtime:      mtime.UnixNano(),
			ninputs:    int32(len(depIDs)),
			dropped:    true,
			inputsHash: sum,
		})
		d.hasDroppedInputs = true
	}
	return true, nil
}

func (d *DepsLog) uniquePathIdx(path string) (int, bool) {
	i, found := d.pathIdx[path]
	if found {
		return i, false
	}
	d.paths = append(d.paths, path)
	i = len(d.paths) - 1
	d.pathIdx[path] = i
	return i, true
}

func createNewDepsLogFile(ctx context.Context, fname string) {
	f, err := os.Create(fname)
	if err != nil {
		slog.WarnContext(ctx, "failed to create new deps log", "path", fname, "err", err)
		return
	}
	_, err = f.Write([]byte(fileSignature))
	if err != nil {
		slog.WarnContext(ctx, "failed to set file signature", "path", fname, "err", err)
	}
	err = binary.Write(f, binary.LittleEndian, int32(currentVersion))
	if err != nil {
		slog.WarnContext(ctx, "failed to set version", "path", fname, "err", err)
	}
	err = f.Close()
	if err != nil {
		slog.WarnContext(ctx, "failed to close deps log", "path", fname, "err", err)
	}
	slog.InfoContext(ctx, "created new deps log file", "path", fname)
}

func (d *DepsLog) recordPath(i int, path string) error {
	pathSize := len(path)
	padding := (4 - pathSize%4) % 4 // Pad path to 4 byte boundary.
	size := pathSize + padding + 4
	if size > maxRecordSize {
		return fmt.Errorf("too large record %d for %s", size, path)
	}
	// header: size
	// path record
	//  string name of the path
	//  up to 3 padding bytes to align on 4 byte boundaries
	//  one's complement of the expected index of the record
	var buf bytes.Buffer
	binary.Write(&buf, binary.LittleEndian, int32(size))
	buf.WriteString(path)
	buf.Write(make([]byte, padding))
	checksum := ^i
	binary.Write(&buf, binary.LittleEndian, int32(checksum))
	_, err := d.w.Write(buf.Bytes())
	return err
}

func (d *DepsLog) recordDeps(i int, mtime time.Time, inputs []int32) error {
	size := 4 + 4 + 4 + 4*len(inputs)
	if size > maxRecordSize {
		return fmt.Errorf("too large record %d for %s", size, d.paths[i])
	}
	// header: size, high bit set.
	// array of 4-byte integers
	//   output path id
	//   output path mtime_lo
	//   output path mtime_hi
	//   input path id
	header := uint32(size) | (1 << 31)
	var buf bytes.Buffer
	binary.Write(&buf, binary.LittleEndian, int32(header))
	binary.Write(&buf, binary.LittleEndian, int32(i))
	t := mtime.UnixNano()
	mtimeLo := int32(t & 0xffffffff)
	binary.Write(&buf, binary.LittleEndian, mtimeLo)
	mtimeHi := int32(t >> 32)
	binary.Write(&buf, binary.LittleEndian, mtimeHi)
	for _, id := range inputs {
		binary.Write(&buf, binary.LittleEndian, id)
	}
	_, err := d.w.Write(buf.Bytes())
	return err
}

// RecordedTargets returns a list of targets that have deps log.
func (d *DepsLog) RecordedTargets() []string {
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
