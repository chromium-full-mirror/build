// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	stdpath "path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/hashfs/osfs"
	pb "go.chromium.org/build/siso/hashfs/proto"
	"go.chromium.org/build/siso/mmapfile"
	"go.chromium.org/build/siso/o11y/sisolog"
	"go.chromium.org/build/siso/o11y/trace"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/resource"
	"go.chromium.org/build/siso/toolsupport/abfsutil"
	"go.chromium.org/build/siso/toolsupport/cartfsutil"
	"go.chromium.org/build/siso/toolsupport/cogutil"
)

const defaultStateFile = ".siso_fs_state"

// defaultCompressThreads is the default number of threads to use for data
// compression. Each thread compresses an independent chunk via zstd EncodeAll,
// so parallelism scales well up to the number of available cores. We limit
// the max parallelism to 32 due to benchmarks showing that more isn't useful
// considering the typical file size of hashfs state files, with decreasing
// gains and increased memory consumption.
var defaultCompressThreads = min(32, runtime.GOMAXPROCS(0))

// OutputLocalFunc returns true if given fname needs to be on local disk.
// fname is the canonical slash-cleaned path without a trailing slash; isDir
// reports whether fname is a directory entry or directory output so strategies
// do not infer directory-ness from path suffixes or extensions.
type OutputLocalFunc func(ctx context.Context, fname string, isDir bool) bool

// IgnoreFunc returns true if given fname should be ignored in hashfs.
type IgnoreFunc func(context.Context, string) bool

// Option is an option for HashFS.
type Option struct {
	BuildLabel string // The active build label being built (if any).

	// DigestFunction is the content digest function. The zero value means
	// SHA-256.
	DigestFunction digest.Function

	StateFile string // filename that HashFS saves its state to
	// TempDirsFile, when non-empty, tracks directories where flush creates
	// temporary files so a subsequent New can sweep leftover temp files after
	// an unclean exit (e.g. SIGKILL or OOM). Created lazily on the first
	// temp-file flush and removed on Close. Callers must hold exclusive
	// ownership of this file (e.g. via .siso_lock).
	TempDirsFile    string
	CompressLevel   int  // compression level (0 = uncompressed, 1 = fastest, 10 = best)
	CompressThreads int  // number of threads to use for data compression
	UseMmap         bool // use mmap for reading/writing state files

	KeepTainted bool // keep manually modified generated file

	DeferDigest bool // defer digest calculation to speed up nop build.

	MinFlushTimeout time.Duration // minimum timeout to flush operation (>= 10s)

	// FlushGate, when non-nil, is the adaptive flush admission gate
	// used instead of the static FlushSemaphore. Set by subcmd/ninja
	// only when the adaptive-flush experiment is enabled; nil keeps
	// the static semaphore.
	FlushGate *resource.Network

	OSFSOption osfs.Option

	FSMonitor FSMonitor

	DataSource  DataSource
	OutputLocal OutputLocalFunc
	Ignore      IgnoreFunc
	CogFS       *cogutil.Client
	CartFS      *cartfsutil.Client
	ABFS        *abfsutil.Client

	SetStateLogger io.Writer // capture SetState log for test
}

// RegisterFlags registers flags for the option.
func (o *Option) RegisterFlags(flagSet *flag.FlagSet) {
	flagSet.StringVar(&o.BuildLabel, "build_label", "", "The active build label being built")
	flagSet.StringVar(&o.StateFile, "fs_state", defaultStateFile, "fs state filename")
	flagSet.IntVar(&o.CompressLevel, "fs_state_compression_level", 1, "fs state compression level (1 = fastest, 10 = best)")
	flagSet.IntVar(&o.CompressThreads, "fs_state_compression_threads", defaultCompressThreads, "number of threads to use for data compression")
	flagSet.BoolVar(&o.UseMmap, "fs_state_mmap", true, "use memory-mapped I/O for state file reads/writes")
	flagSet.BoolVar(&o.KeepTainted, "fs_keep_tainted", false, "keep manually modified generated file")
	flagSet.BoolVar(&o.DeferDigest, "fs_defer_digest", false, "defer digest calculation")
	flagSet.DurationVar(&o.MinFlushTimeout, "fs_min_flush_timeout", 30*time.Second, "minimum timeout for flush. ignored if it is shorter than 10s")
	o.OSFSOption.RegisterFlags(flagSet)
}

// DataSource is an interface to get digest source for digest and its name.
type DataSource interface {
	Source(context.Context, digest.Digest, string) blob.Source
}

const (
	// gzipMagic is the 2-byte, little endian magic number at the start of every gzip-compressed data.
	gzipMagic = 0x8B1F

	// zstdMagic is the 4-byte, little endian magic number at the start of every zstd frame.
	zstdMagic = 0xFD2FB528

	// zstdSkippableMagic is the 4-byte, little endian magic number used to identify our indexed, zstd-compressed file
	// format. It falls within the range of 0x184D2A50 to 0x184D2A5F, which are recognized by zstd as skippable frames,
	// ensuring that zstd decoders automatically ignore our index metadata. This makes our indexed file format backwards
	// and forwards compatible with Siso versions that attempt to decompress it as plain zstd-compressed data.
	zstdSkippableMagic = 0x184D2A50

	// zstdIndexVersion is the 4-byte, little endian magic number used to identify our current index format version.
	zstdIndexVersion = 0x51500001
)

// zstdEmptyFrame is a zstd frame that decompresses to zero bytes. It is
// written at the very start of the file so that older Siso versions (which
// only check the first four bytes for zstdMagic 0xFD2FB528) correctly
// identify the file as zstd-compressed. Standard decoders simply produce
// zero bytes for this frame and then continue with the skippable index
// frame and the data frames that follow.
//
//	28b52ffd 20 00 01 0000
//	│        │  │  └─── empty block (last block flag set, raw block type, size 0)
//	│        │  └────── frame content size (0 bytes)
//	│        └───────── frame header descriptor (no dict, no content checksum, single segment = true)
//	└────────┴───────── zstd magic number (0xFD2FB528, little endian)
var zstdEmptyFrame = []byte{0x28, 0xb5, 0x2f, 0xfd, 0x20, 0x00, 0x01, 0x00, 0x00}

func isGzip(b []byte) bool {
	return len(b) >= 2 && binary.LittleEndian.Uint16(b) == gzipMagic
}

func isZstd(b []byte) bool {
	return len(b) >= 4 && binary.LittleEndian.Uint32(b) == zstdMagic
}

func isZstdSkippable(b []byte) bool {
	// Zstd skippable frames use magic 0x184D2A50 through 0x184D2A5F.
	return len(b) >= 4 && binary.LittleEndian.Uint32(b)&0xFFFFFFF0 == zstdSkippableMagic
}

// loadZstdParallel decompresses a multi-frame zstd file using the
// embedded frame index for parallel decoding. The file format is:
//
//	[skippable frame: Magic_Number(4) + Frame_Size(4) +
//	  Index_Version(4) + N * (Compressed_Size(4) + Uncompressed_Size(4))]
//	[zstd frame 0]
//	[zstd frame 1]
//	...
func loadZstdParallel(ctx context.Context, buf []byte, threads int) ([]byte, error) {
	// Parse header and index data.
	if len(buf) < 12 {
		return nil, fmt.Errorf("buffer too short (%d bytes)", len(buf))
	}
	i := 0

	if magicNumber := binary.LittleEndian.Uint32(buf[i : i+4]); magicNumber != zstdSkippableMagic {
		return nil, fmt.Errorf("wrong zstd magic %x", magicNumber)
	}
	i += 4

	frameSize := int(binary.LittleEndian.Uint32(buf[i : i+4]))
	if frameSize < 4 || (frameSize-4)%8 != 0 {
		return nil, fmt.Errorf("invalid frame size %d", frameSize)
	}
	if len(buf) < 8+frameSize {
		return nil, fmt.Errorf("buffer too short for frame (%d bytes, need %d)", len(buf), 8+frameSize)
	}
	i += 4

	if indexVersion := binary.LittleEndian.Uint32(buf[i : i+4]); indexVersion != zstdIndexVersion {
		return nil, fmt.Errorf("wrong index version %x", indexVersion)
	}
	i += 4

	framesMetadata := buf[i : i+frameSize-4]
	numFrames := len(framesMetadata) / 8
	i += len(framesMetadata)

	framesData := buf[i:]

	// Build frame slices and output offsets.
	type frameInfo struct {
		data   []byte
		offset int
		size   int
	}
	frames := make([]frameInfo, numFrames)
	compOffset := 0
	outOffset := 0
	for frameIdx := range numFrames {
		compSize := int(binary.LittleEndian.Uint32(framesMetadata[frameIdx*8 : frameIdx*8+4]))
		outSize := int(binary.LittleEndian.Uint32(framesMetadata[frameIdx*8+4 : frameIdx*8+8]))
		if compOffset+compSize > len(framesData) {
			return nil, fmt.Errorf("frame %d extends beyond data (offset %d + size %d > %d)", frameIdx, compOffset, compSize, len(framesData))
		}
		frames[frameIdx] = frameInfo{
			data:   framesData[compOffset : compOffset+compSize],
			offset: outOffset,
			size:   outSize,
		}
		compOffset += compSize
		outOffset += outSize
	}
	totalUncompressed := outOffset

	slog.InfoContext(ctx, "parallel zstd decode", "frames", numFrames, "bytes", totalUncompressed, "threads", threads)

	// Pre-allocate the output buffer.
	out := make([]byte, totalUncompressed)

	// DecodeAll is concurrency-safe: the decoder manages an internal pool
	// of block decoders sized by WithDecoderConcurrency.
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(threads))
	if err != nil {
		return nil, err
	}
	defer dec.Close()

	// Decode each frame in parallel, directly into its slice of out.
	var eg errgroup.Group
	eg.SetLimit(threads)
	for _, f := range frames {
		eg.Go(func() error {
			dst := out[f.offset : f.offset : f.offset+f.size]
			result, err := dec.DecodeAll(f.data, dst)
			if err != nil {
				return err
			}
			if len(result) != f.size {
				return fmt.Errorf("frame decoded %d bytes, expected %d", len(result), f.size)
			}
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, err
	}

	return out, nil
}

func loadFile(ctx context.Context, opts Option) ([]byte, error) {
	var compressed []byte
	if opts.UseMmap {
		// Use mmap to read the compressed file. The data is backed by the
		// OS page cache rather than the Go heap, avoiding a large allocation.
		data, err := mmapfile.Read(opts.StateFile)
		if err != nil {
			return nil, err
		}
		if len(data) == 0 {
			return nil, fmt.Errorf("file %s is empty", opts.StateFile)
		}
		defer mmapfile.Unmap(data)
		compressed = data
	} else {
		data, err := os.ReadFile(opts.StateFile)
		if err != nil {
			return nil, err
		}
		compressed = data
	}

	if len(compressed) < 4 {
		return nil, errors.New("state file too short to determine compression format")
	}

	compressThreads := opts.CompressThreads
	if compressThreads == 0 {
		compressThreads = defaultCompressThreads
	}

	// Detect format by magic bytes.
	if isZstd(compressed) || isZstdSkippable(compressed) {
		// Our indexed chunked format prepends an empty zstd frame so that
		// older Siso versions that only check the first four bytes for
		// zstdMagic (0xFD2FB528) correctly identify the file as zstd and
		// decompress it using the standard sequential decoder.
		slog.InfoContext(ctx, "fs_state is zstd compressed", "bytes", len(compressed))
		compressed = bytes.TrimPrefix(compressed, zstdEmptyFrame)

		// If we find a zstd skippable frame next, we attempt to decode it
		// using our parallel decoding method. In case that fails (e.g.
		// incompatible future index format), we fall back to sequential
		// decoding - the file is still valid multi-frame zstd.
		if isZstdSkippable(compressed) {
			result, err := loadZstdParallel(ctx, compressed, compressThreads)
			if err == nil {
				return result, nil
			}
			slog.WarnContext(ctx, "parallel zstd decode failed, falling back to sequential", "err", err)
		}

		// Standard sequential zstd decoding is always supported.
		dec, err := zstd.NewReader(nil)
		if err != nil {
			return nil, err
		}
		defer dec.Close()
		return dec.DecodeAll(compressed, nil)
	}
	if isGzip(compressed) {
		// Backward compatibility: decompress old gzip/bgzf state files.
		// Go's gzip.Reader handles both plain gzip and bgzf (concatenated gzip members).
		slog.InfoContext(ctx, "fs_state is gzip compressed (legacy format)", "bytes", len(compressed))
		r, err := gzip.NewReader(bytes.NewReader(compressed))
		if err != nil {
			return nil, err
		}
		defer r.Close()
		return io.ReadAll(r)
	}

	return nil, errors.New("unknown compression format, neither gzip nor zstd")
}

// Load loads a HashFS's state.
func Load(ctx context.Context, opts Option) (*pb.State, error) {
	defer trace.Begin(ctx, "hashfs.Load").End()
	start := time.Now()
	b, err := loadFile(ctx, opts)
	if err != nil {
		return nil, err
	}
	durUncompress := time.Since(start)

	start = time.Now()
	// A large state is slow to decode on one goroutine, so decode the entries in parallel.
	state, err := unmarshalState(b)
	if err != nil {
		return nil, err
	}
	durUnmarshal := time.Since(start)
	slog.InfoContext(ctx, "load fs state",
		"path", opts.StateFile,
		"uncompress", durUncompress,
		"unmarshal", durUnmarshal,
		"total", durUncompress+durUnmarshal)

	return state, nil
}

type entryStateType int

const (
	entryNoLocal entryStateType = iota
	entryBeforeLocal
	entryEqLocal
	entryAfterLocal
)

func (et entryStateType) String() string {
	switch et {
	case entryNoLocal:
		return "no-local"
	case entryBeforeLocal:
		return "entry-before-local"
	case entryEqLocal:
		return "entry-eq-local"
	case entryAfterLocal:
		return "entry-after-local"
	default:
		return fmt.Sprintf("entryStateType=%d", int(et))
	}
}

func toDigest(d *pb.Digest) digest.Digest {
	if d == nil {
		return digest.Digest{}
	}
	return digest.Digest{
		Hash:      d.Hash,
		SizeBytes: d.SizeBytes,
	}
}

func fromDigest(d digest.Digest) *pb.Digest {
	if d.IsZero() {
		return nil
	}
	return &pb.Digest{
		Hash:      d.Hash,
		SizeBytes: d.SizeBytes,
	}
}

// EntryKind returns the kind of a persisted entry.
// Older siso didn't record the kind, so it is inferred from the other
// fields: a digest means file, a symlink target means symlink, and neither
// means directory.
func EntryKind(ent *pb.Entry) pb.Entry_Kind {
	switch k := ent.GetKind(); k {
	case pb.Entry_KIND_FILE, pb.Entry_KIND_DIR, pb.Entry_KIND_SYMLINK:
		return k
	}
	switch {
	case ent.GetDigest().GetHash() != "":
		return pb.Entry_KIND_FILE
	case ent.GetTarget() != "":
		return pb.Entry_KIND_SYMLINK
	}
	return pb.Entry_KIND_DIR
}

// EntrySize returns the size of a persisted file entry.
func EntrySize(ent *pb.Entry) int64 {
	if d := ent.GetDigest(); d.GetHash() != "" {
		return d.GetSizeBytes()
	}
	return ent.GetSize()
}

// kind returns the kind to persist for the entry.
func (e *entry) kind() pb.Entry_Kind {
	switch {
	case e.isDirectory():
		return pb.Entry_KIND_DIR
	case e.isSymlink():
		return pb.Entry_KIND_SYMLINK
	}
	return pb.Entry_KIND_FILE
}

// entryState is used to convert *pb.Entry,local disk to *entry.
type entryState struct {
	ent *pb.Entry      // file entry state at the last build.
	et  entryStateType // indicate mtime difference from local disk

	ftype string // valid if "dir","symlink" or "file"
	e     entry  // file entry data

	kind          uint8 // pb.Entry_Kind (0..3)
	mtimeOnly     bool  // if file has no digest (e.g. statted, but not read).
	prevGenerated bool  // if file is generated output of build step.
	tainted       bool  // if file is generated, but modified locally.
	replaceStale  bool  // canReplaceStaleLocal already checked outputLocal == false.
	deferRemove   bool  // stale on-disk dir removal deferred until children are removed.
}

type dirByDepth struct {
	depth int
	idx   int
}

// initialEntryStates initializes file entries from *pb.State and local disk.
type initialEntryStates struct {
	alloc               []entryState
	dirsByDepth         []dirByDepth
	hasBlockedDirs      atomic.Bool
	blockedDirsMu       sync.RWMutex
	blockedDirs         map[string]struct{}
	maxBlockedDirLen    int
	hasDeferredRemovals atomic.Bool

	missingDigests []string // missing digests in *pb.State
	missingOutputs []string // missing outputs in *pb.State

	// interfaces to be used during initialization
	fsm         FileInfoer
	ignore      IgnoreFunc
	outputLocal OutputLocalFunc
	dataSource  DataSource
	osfs        *osfs.OSFS

	keepTainted bool
	debug       bool

	// counters
	neq         atomic.Int64
	nnew        atomic.Int64
	nnotexist   atomic.Int64
	nfail       atomic.Int64
	ninvalidate atomic.Int64

	dirty atomic.Bool
}

func isDriveLetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func needsCleanStateName(name, goos string) bool {
	n := len(name)
	if n == 0 {
		return false
	}
	rest := name
	if goos == "windows" {
		if strings.HasPrefix(name, "//") {
			if n == 2 || name[2] == '/' || name[2] == '?' || name[2] == '.' {
				return true
			}
			rest = name[2:]
		} else if n >= 3 && isDriveLetter(name[0]) && name[1] == ':' && name[2] == '.' {
			return true
		}
	}
	if len(rest) > 1 && rest[len(rest)-1] == '/' {
		if goos != "windows" || n != 3 || name[1] != ':' || !isDriveLetter(name[0]) {
			return true
		}
	}
	if name[0] == '.' && (n == 1 || name[1] == '/' || (name[1] == '.' && (n == 2 || name[2] == '/'))) {
		return true
	}
	if goos == "windows" && strings.IndexByte(rest, '\\') >= 0 {
		return true
	}
	if strings.Contains(rest, "//") {
		return true
	}
	for s := rest; ; {
		i := strings.Index(s, "/.")
		if i < 0 {
			return false
		}
		after := s[i+2:]
		if after == "" || after[0] == '/' || (after[0] == '.' && (len(after) == 1 || after[1] == '/')) {
			return true
		}
		s = after
	}
}

func cleanStateNameForOS(name, goos string) string {
	if !needsCleanStateName(name, goos) {
		return name
	}
	if goos == "windows" {
		if !strings.HasPrefix(name, `\\`) {
			name = strings.TrimPrefix(name, `\`)
		}
		if strings.IndexByte(name, '\\') >= 0 {
			name = strings.ReplaceAll(name, `\`, "/")
		}
	} else {
		name = filepath.ToSlash(name)
	}
	if name == "" {
		return ""
	}
	if goos != "windows" {
		return stdpath.Clean(name)
	}
	if root, rest, isAbs := splitSlashRootForOS(name, goos); isAbs {
		if rest == "" {
			return root
		}
		cleaned := stdpath.Clean("/" + rest)
		if cleaned == "/" {
			return root
		}
		if strings.HasSuffix(root, "/") {
			return root + cleaned[1:]
		}
		return root + cleaned
	}
	return stdpath.Clean(name)
}

func parentStateDir(name, goos string) (string, bool) {
	if goos == "windows" {
		if root, rest, isAbs := splitSlashRootForOS(name, goos); isAbs && root != "/" {
			if rest == "" {
				return "", false
			}
			i := strings.LastIndexByte(name, '/')
			if i <= len(root) {
				return root, true
			}
			return name[:i], true
		}
	}
	i := strings.LastIndexByte(name, '/')
	if i < 0 {
		return "", false
	}
	if i == 0 {
		if name == "/" {
			return "", false
		}
		return "/", true
	}
	return name[:i], true
}

func pathDepth(name string) int {
	return strings.Count(strings.TrimSuffix(name, "/"), "/")
}

func isDirNotEmptyErr(err error) bool {
	if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
		return true
	}
	if runtime.GOOS == "windows" {
		const errorDirNotEmpty = syscall.Errno(145)
		return errors.Is(err, errorDirNotEmpty)
	}
	return false
}

func blockedDirKey(name, goos string) string {
	if goos == "windows" {
		return strings.ToUpper(name)
	}
	return name
}

func (ies *initialEntryStates) blockDir(name string) {
	ies.blockDirForOS(name, runtime.GOOS)
}

func (ies *initialEntryStates) blockDirForOS(name, goos string) {
	key := blockedDirKey(name, goos)
	ies.blockedDirsMu.Lock()
	if ies.blockedDirs == nil {
		ies.blockedDirs = make(map[string]struct{})
	}
	ies.blockedDirs[key] = struct{}{}
	if len(key) > ies.maxBlockedDirLen {
		ies.maxBlockedDirLen = len(key)
	}
	ies.blockedDirsMu.Unlock()
	ies.hasBlockedDirs.Store(true)
}

func hasBlockedAncestorInMap(blocked map[string]struct{}, maxLen int, name, goos string) bool {
	if len(blocked) == 0 || maxLen == 0 {
		return false
	}
	key := blockedDirKey(name, goos)
	limit := min(len(key), maxLen+1)
	for i := strings.LastIndexByte(key[:limit], '/'); i >= 0; i = strings.LastIndexByte(key[:i], '/') {
		var prefix string
		switch {
		case i == 0:
			prefix = "/"
		case goos == "windows" && i == 2 && key[1] == ':' && isDriveLetter(key[0]):
			prefix = key[:3]
		default:
			prefix = key[:i]
		}
		if prefix != key {
			if _, ok := blocked[prefix]; ok {
				return true
			}
		}
		if i == 0 {
			break
		}
	}
	return false
}

func (ies *initialEntryStates) hasBlockedAncestor(name string) bool {
	if !ies.hasBlockedDirs.Load() {
		return false
	}
	ies.blockedDirsMu.RLock()
	defer ies.blockedDirsMu.RUnlock()
	return hasBlockedAncestorInMap(ies.blockedDirs, ies.maxBlockedDirLen, name, runtime.GOOS)
}

// prepare prepares alloc/missingDigests/missingOutputs from state.
func (ies *initialEntryStates) prepare(ctx context.Context, state *pb.State) {
	ies.prepareForOS(ctx, state, runtime.GOOS)
}

func advanceNonDirStack(stack *[]string, name string, onBlock func(string)) {
	st := *stack
	for len(st) > 0 {
		p := st[len(st)-1]
		if p == "/" {
			if len(name) > 1 && name[0] == '/' {
				onBlock(p)
				st = st[:len(st)-1]
				continue
			}
			if name == "/" {
				break
			}
			st = st[:len(st)-1]
			continue
		}
		if len(name) > len(p) && strings.HasPrefix(name, p) {
			c := name[len(p)]
			if c == '/' {
				onBlock(p)
				st = st[:len(st)-1]
				continue
			}
			if c < '/' {
				break
			}
		} else if name == p {
			break
		}
		st = st[:len(st)-1]
	}
	*stack = st
}

type prepareChunkResult struct {
	dirsByDepth  []dirByDepth
	blocked      []string
	tailStack    []string
	firstName    string
	lastName     string
	firstRawName string
	lastRawName  string
	ndirs        int
	sorted       bool
	rawSorted    bool
}

func (ies *initialEntryStates) prepareRange(ctx context.Context, entries []*pb.Entry, lo, hi int, goos string) prepareChunkResult {
	res := prepareChunkResult{sorted: true, rawSorted: true}
	useSortedStack := goos != "windows"
	var prevName, prevRawName string
	for i := lo; i < hi; i++ {
		ent := entries[i]
		s := &ies.alloc[i]
		rawName := ent.Name
		name := cleanStateNameForOS(rawName, goos)
		ent.Name = name
		kind := EntryKind(ent)
		s.ent = ent
		s.kind = uint8(kind)
		s.mtimeOnly = kind == pb.Entry_KIND_FILE && ent.GetDigest().GetHash() == ""
		if kind == pb.Entry_KIND_DIR {
			res.dirsByDepth = append(res.dirsByDepth, dirByDepth{
				depth: pathDepth(name),
				idx:   i,
			})
		}
		if i == lo {
			res.firstName = name
			res.firstRawName = rawName
		} else {
			if name < prevName {
				res.sorted = false
				useSortedStack = false
				if name == rawName && prevName == prevRawName {
					res.rawSorted = false
				}
			}
			if res.rawSorted && (name != rawName || prevName != prevRawName) && rawName < prevRawName {
				res.rawSorted = false
			}
		}
		prevName = name
		prevRawName = rawName
		if useSortedStack {
			advanceNonDirStack(&res.tailStack, name, func(p string) {
				res.blocked = append(res.blocked, p)
			})
			if kind != pb.Entry_KIND_DIR && name != "" && (len(res.tailStack) == 0 || res.tailStack[len(res.tailStack)-1] != name) {
				res.tailStack = append(res.tailStack, name)
			}
		}
		if ies.ignore(ctx, name) {
			slog.InfoContext(ctx, "ignore state entry", "path", name)
			continue
		}
		if kind == pb.Entry_KIND_DIR {
			res.ndirs++
		}
	}
	res.lastName = prevName
	res.lastRawName = prevRawName
	return res
}

func (ies *initialEntryStates) prepareForOS(ctx context.Context, state *pb.State, goos string) {
	started := time.Now()
	ies.missingDigests = state.MissingDigests
	ies.missingOutputs = state.MissingOutputs
	n := len(state.Entries)
	ies.alloc = make([]entryState, n)

	const minParallelEntries = 16384
	nworkers := 1
	if n >= minParallelEntries*2 {
		nworkers = min(runtime.GOMAXPROCS(0), n/minParallelEntries)
	}
	results := make([]prepareChunkResult, nworkers)
	if nworkers == 1 {
		results[0] = ies.prepareRange(ctx, state.Entries, 0, n, goos)
	} else {
		chunkSize := (n + nworkers - 1) / nworkers
		var wg sync.WaitGroup
		for w := range nworkers {
			lo := w * chunkSize
			hi := min(lo+chunkSize, n)
			if lo >= hi {
				results[w].sorted = true
				results[w].rawSorted = true
				continue
			}
			wg.Add(1)
			go func(w, lo, hi int) {
				defer wg.Done()
				results[w] = ies.prepareRange(ctx, state.Entries, lo, hi, goos)
			}(w, lo, hi)
		}
		wg.Wait()
	}

	ndirs := 0
	sorted := true
	rawSorted := true
	var carryStack []string
	var prevLast, prevRawLast string
	hasPrev := false
	chunkSize := (n + nworkers - 1) / nworkers
	for w := range results {
		r := &results[w]
		ndirs += r.ndirs
		ies.dirsByDepth = append(ies.dirsByDepth, r.dirsByDepth...)
		if !r.sorted {
			sorted = false
		}
		if !r.rawSorted {
			rawSorted = false
		}
		lo := w * chunkSize
		hi := min(lo+chunkSize, n)
		if lo >= hi {
			continue
		}
		if hasPrev {
			if r.firstName < prevLast {
				sorted = false
			}
			if r.firstRawName < prevRawLast {
				rawSorted = false
			}
		}
		prevLast = r.lastName
		prevRawLast = r.lastRawName
		hasPrev = true
		if sorted && goos != "windows" {
			for i := lo; i < hi && len(carryStack) > 0; i++ {
				advanceNonDirStack(&carryStack, ies.alloc[i].ent.Name, func(p string) {
					ies.blockDirForOS(p, goos)
				})
			}
			for _, p := range r.blocked {
				ies.blockDirForOS(p, goos)
			}
			carryStack = append(carryStack, r.tailStack...)
		}
	}
	if (sorted && goos == "windows") || (rawSorted && !sorted) {
		ancestors := make(map[string]struct{})
		var lastParent string
		for i := range ies.alloc {
			name := ies.alloc[i].ent.Name
			if parent, ok := parentStateDir(name, goos); ok && parent != lastParent {
				lastParent = parent
				parentKey := blockedDirKey(parent, goos)
				for p, ok := parentKey, true; ok; p, ok = parentStateDir(p, goos) {
					if _, seen := ancestors[p]; seen {
						break
					}
					ancestors[p] = struct{}{}
				}
			}
		}
		for i := range ies.alloc {
			es := &ies.alloc[i]
			if es.kind != uint8(pb.Entry_KIND_DIR) {
				if _, ok := ancestors[blockedDirKey(es.ent.Name, goos)]; ok {
					ies.blockDirForOS(es.ent.Name, goos)
				}
			}
		}
	}
	slices.SortFunc(ies.dirsByDepth, func(a, b dirByDepth) int {
		if c := cmp.Compare(a.depth, b.depth); c != 0 {
			return c
		}
		return cmp.Compare(a.idx, b.idx)
	})
	slog.InfoContext(ctx, "initial entryState init", "entries", n, "dirs", ndirs, "elapsed", time.Since(started))
}

// updateFromDisk updates file entries from *pb.State and local disk
// and returns previouslyGeneratedFiles and taintedFiles.
func (ies *initialEntryStates) updateFromDisk(ctx context.Context) ([]path.Path, []string, error) {
	started := time.Now()
	nworkers := runtime.GOMAXPROCS(0)
	runBatch := func(n int, fn func(gctx context.Context, i int) error) error {
		switch n {
		case 0:
			return nil
		case 1:
			if err := ctx.Err(); err != nil {
				return context.Cause(ctx)
			}
			return fn(ctx, 0)
		}
		eg, gctx := errgroup.WithContext(ctx)
		chunkSize := max(1, (n+nworkers-1)/nworkers)
		for start := 0; start < n; start += chunkSize {
			end := min(start+chunkSize, n)
			eg.Go(func() error {
				for i := start; i < end; i++ {
					if (i-start)%1000 == 0 {
						if err := gctx.Err(); err != nil {
							return context.Cause(gctx)
						}
					}
					if err := fn(gctx, i); err != nil {
						return err
					}
				}
				return nil
			})
		}
		return eg.Wait()
	}
	for start := 0; start < len(ies.dirsByDepth); {
		depth := ies.dirsByDepth[start].depth
		end := start + 1
		for end < len(ies.dirsByDepth) && ies.dirsByDepth[end].depth == depth {
			end++
		}
		run := ies.dirsByDepth[start:end]
		if err := runBatch(len(run), func(gctx context.Context, i int) error {
			return ies.updateEntryFromDisk(gctx, &ies.alloc[run[i].idx])
		}); err != nil {
			return nil, nil, err
		}
		start = end
	}
	if err := runBatch(len(ies.alloc), func(gctx context.Context, i int) error {
		if ies.alloc[i].kind == uint8(pb.Entry_KIND_DIR) {
			return nil
		}
		return ies.updateEntryFromDisk(gctx, &ies.alloc[i])
	}); err != nil {
		return nil, nil, err
	}
	if ies.hasDeferredRemovals.Load() {
		checked := 0
		for _, d := range slices.Backward(ies.dirsByDepth) {
			es := &ies.alloc[d.idx]
			if !es.deferRemove {
				continue
			}
			if checked%1000 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, nil, context.Cause(ctx)
				}
			}
			checked++
			if err := os.Remove(es.ent.Name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				slog.WarnContext(ctx, "failed to remove stale old local dir", "path", es.ent.Name, "err", err)
				es.ftype = ""
				ies.ninvalidate.Add(1)
			}
		}
	}
	var dirCmdHash map[string][]byte
	for _, d := range ies.dirsByDepth {
		es := &ies.alloc[d.idx]
		if es.prevGenerated && len(es.ent.CmdHash) > 0 {
			if dirCmdHash == nil {
				dirCmdHash = make(map[string][]byte)
			}
			dirCmdHash[blockedDirKey(es.ent.Name, runtime.GOOS)] = es.ent.CmdHash
		}
	}
	var previouslyGeneratedFiles []path.Path
	var taintedFiles []string
	for i := range ies.alloc {
		es := &ies.alloc[i]
		if es.prevGenerated {
			if len(dirCmdHash) == 0 || !ownedByGeneratedDir(es.ent.Name, es.ent.CmdHash, dirCmdHash, runtime.GOOS) {
				previouslyGeneratedFiles = append(previouslyGeneratedFiles, path.Path(es.ent.Name))
			}
		}
		if es.tainted {
			taintedFiles = append(taintedFiles, es.ent.Name)
		}
	}
	slog.InfoContext(ctx, "update from disk", "elapsed", time.Since(started))
	return previouslyGeneratedFiles, taintedFiles, nil
}

// ownedByGeneratedDir reports whether name has a generated ancestor directory
// carrying the same cmdhash, meaning name is a member of that directory output
// rather than an independently owned nested output.
func ownedByGeneratedDir(name string, cmdhash []byte, dirCmdHash map[string][]byte, goos string) bool {
	if len(cmdhash) == 0 {
		return false
	}
	name = blockedDirKey(name, goos)
	for d, ok := parentStateDir(name, goos); ok; d, ok = parentStateDir(d, goos) {
		if h, ok := dirCmdHash[d]; ok && bytes.Equal(h, cmdhash) {
			return true
		}
	}
	return false
}

// updateEntryFromDisk updates entry in es from *pb.Entry and local disk.
func (ies *initialEntryStates) updateEntryFromDisk(ctx context.Context, es *entryState) error {
	if ies.hasBlockedAncestor(es.ent.Name) {
		es.ftype = ""
		ies.ninvalidate.Add(1)
		ies.dirty.Store(true)
		slog.WarnContext(ctx, "invalidate: blocked by non-dir ancestor", "path", es.ent.Name)
		return nil
	}
	fi, err := ies.fsm.FileInfo(ctx, es.ent)
	if errors.Is(err, fs.ErrNotExist) {
		ies.initNotExist(ctx, es)
		return nil
	}
	if err != nil {
		ies.initErr(ctx, es, err)
		return nil
	}
	err = waitUntilModTime(ctx, es.ent.Name, fi.ModTime())
	if err != nil {
		return err
	}
	ies.initStateEntry(ctx, es, fi.ModTime())

	switch es.ftype {
	case "dir":
		if !ies.initDir(ctx, es, fi) {
			return nil
		}
	case "symlink":
		if !ies.initSymlink(ctx, es) {
			return nil
		}
	case "file":
		if !ies.initFile(ctx, es, fi) {
			return nil
		}
	}
	return ies.handleModTime(ctx, es, fi)
}

// initNotExist initializes an entry for file that doesn't exist on local disk.
func (ies *initialEntryStates) initNotExist(ctx context.Context, es *entryState) {
	if ies.debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "not exist", slog.String("path", es.ent.Name))
	}
	if len(es.ent.CmdHash) == 0 {
		es.e.err = fs.ErrNotExist
		ies.nnotexist.Add(1)
		ies.dirty.Store(true)
		slog.InfoContext(ctx, "not exist with no cmd hash", "path", es.ent.Name)
		return
	}
	if es.mtimeOnly {
		// without digest, the file can't be fetched from remote.
		es.e.err = fs.ErrNotExist
		ies.nnotexist.Add(1)
		ies.dirty.Store(true)
		slog.WarnContext(ctx, "not exist output without digest", "path", es.ent.Name)
		return
	}
	// recorded as output file, but missing on disk.
	if es.ent.Local || ies.isOutputLocal(ctx, es) {
		// command output file that is needed on the disk doesn't exist on the disk.
		// need to forget to trigger steps for the output. b/298523549
		es.e.err = fs.ErrNotExist
		ies.nnotexist.Add(1)
		ies.dirty.Store(true)
		slog.WarnContext(ctx, "not exist output-needed file", "path", es.ent.Name)
		return
	}
	// remote generated file, build without bytes.
	ies.initStateEntry(ctx, es, time.Time{})
}

// initErr initializes an entry for file with err.
func (ies *initialEntryStates) initErr(ctx context.Context, es *entryState, err error) {
	es.e.err = err
	slog.WarnContext(ctx, "failed to stat", "path", es.ent.Name, "err", err)
	ies.nfail.Add(1)
	ies.dirty.Store(true)
}

// initStateEntry initializes es.{et,ftype,e} with ftime.
// if ftime is zero, it doesn't exist on local disk.
func (ies *initialEntryStates) initStateEntry(ctx context.Context, es *entryState, ftime time.Time) {
	var localReady bool
	entTime := time.Unix(0, es.ent.Id.ModTime)
	switch {
	case ftime.IsZero():
		// local doesn't exist
		es.et = entryNoLocal
	case entTime.Before(ftime):
		es.et = entryBeforeLocal
		localReady = true
	case entTime.Equal(ftime):
		es.et = entryEqLocal
		localReady = true
	case entTime.After(ftime):
		es.et = entryAfterLocal
	}
	mode := fs.FileMode(0644)
	if es.ent.IsExecutable {
		mode |= 0111
	}
	var dir *directory
	var src blob.Source
	entDigest := toDigest(es.ent.Digest)
	switch pb.Entry_Kind(es.kind) {
	case pb.Entry_KIND_FILE:
		es.ftype = "file"
		switch {
		case es.mtimeOnly:
			// digest is calculated from the local file when
			// needed.
			if es.et == entryEqLocal {
				src = ies.osfs.FileSource(es.ent.Name, es.ent.Size)
			}
		case es.et == entryEqLocal:
			src = ies.osfs.FileSource(es.ent.Name, entDigest.SizeBytes)
		default:
			// not the same as local, but digest is in state.
			// probably, eixsts in RBE side, or local cache.
			src = ies.dataSource.Source(ctx, entDigest, es.ent.Name)
		}
	case pb.Entry_KIND_SYMLINK:
		es.ftype = "symlink"
		mode |= fs.ModeSymlink
	default:
		es.ftype = "dir"
		// Only dir entries need a child map.
		dir = &directory{}
		mode |= fs.ModeDir
	}
	updatedTime := time.Unix(0, es.ent.UpdatedTime)
	if updatedTime.Before(entTime) {
		updatedTime = entTime
	}
	es.e.initLocalReady(localReady)
	es.e.size = EntrySize(es.ent)
	es.e.mtime = entTime
	es.e.mode = mode
	es.e.updatedTime = updatedTime
	es.e.target = es.ent.Target
	es.e.src = src
	es.e.d = entDigest
	es.e.directory = dir

	es.e.cmdhash = es.ent.CmdHash
	es.e.edgehash = es.ent.EdgeHash
	es.e.action = toDigest(es.ent.Action)
	es.e.local = es.ent.Local

	es.prevGenerated = len(es.e.cmdhash) > 0
}

func (ies *initialEntryStates) isOutputLocal(ctx context.Context, es *entryState) bool {
	return ies.outputLocal(ctx, es.ent.Name, es.kind == uint8(pb.Entry_KIND_DIR))
}

func (ies *initialEntryStates) canReplaceStaleLocal(ctx context.Context, es *entryState) bool {
	if es.et != entryAfterLocal || !es.prevGenerated || es.ent.Local || ies.isOutputLocal(ctx, es) {
		return false
	}
	es.replaceStale = true
	return true
}

// initDir initializes es as dir.
func (ies *initialEntryStates) initDir(ctx context.Context, es *entryState, fi fs.FileInfo) bool {
	if fi.Mode().Type() != fs.ModeDir {
		if ies.canReplaceStaleLocal(ctx, es) {
			// let handleAfterLocal remove the stale local entry
			return true
		}
		ies.blockDir(es.ent.Name)
		es.prevGenerated = false
		es.ftype = ""
		slog.WarnContext(ctx, "entry is dir, but local is not dir", "path", es.ent.Name, "mode", fi.Mode())
		ies.nfail.Add(1)
		ies.dirty.Store(true)
		return false
	}
	if !es.prevGenerated { // len(es.e.cmdhash) == 0
		es.ftype = ""
		slog.InfoContext(ctx, "ignore dir with no cmd hash", "path", es.ent.Name)
		return false
	}
	return true
}

// initSymlink initializes es as symlink.
func (ies *initialEntryStates) initSymlink(ctx context.Context, es *entryState) bool {
	t, err := os.Readlink(es.ent.Name)
	if err != nil {
		if ies.canReplaceStaleLocal(ctx, es) {
			// let handleAfterLocal remove the stale local entry
			return true
		}
		es.ftype = ""
		slog.WarnContext(ctx, "failed to readlink", "path", es.ent.Name, "err", err)
		ies.nfail.Add(1)
		ies.dirty.Store(true)
		return false
	}
	if t != es.e.target {
		if ies.canReplaceStaleLocal(ctx, es) {
			// let handleAfterLocal remove the stale local entry
			return true
		}
		es.ftype = ""
		slog.WarnContext(ctx, "invalidate symlink", "path", es.ent.Name, "old_target", es.e.target, "new_target", t)
		ies.ninvalidate.Add(1)
		ies.dirty.Store(true)
		return false
	}
	// symlink matches, make entry equals local
	if es.et != entryEqLocal {
		if ies.debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "symlink target match",
				slog.String("path", es.ent.Name),
				slog.String("old_state", es.et.String()),
				slog.String("new_state", entryEqLocal.String()))
		}
		if es.et == entryAfterLocal {
			es.e.initLocalReady(true)
		}
		es.et = entryEqLocal
	}
	return true
}

// initFile initializes as a file.
func (ies *initialEntryStates) initFile(ctx context.Context, es *entryState, fi fs.FileInfo) bool {
	if es.mtimeOnly {
		// Without digest, only mtime, file type and size can tell
		// whether the file was modified. mtime is checked in
		// handleModTime as for other files.
		var reason string
		switch {
		case !fi.Mode().IsRegular():
			reason = fmt.Sprintf("mode=%s", fi.Mode())
		case es.et == entryEqLocal && fi.Size() != es.e.size:
			reason = fmt.Sprintf("size:%d->%d", es.e.size, fi.Size())
		case es.prevGenerated && es.et != entryEqLocal:
			// no digest to reconcile mtime with, or to fetch from remote.
			reason = fmt.Sprintf("generated: state:%s disk:%s", es.e.mtime, fi.ModTime())
		}
		if reason != "" {
			es.ftype = ""
			slog.WarnContext(ctx, "invalidate file without digest", "path", es.ent.Name, "reason", reason)
			ies.ninvalidate.Add(1)
			ies.dirty.Store(true)
			return false
		}
	}
	if es.prevGenerated && es.et != entryEqLocal && fi.Mode().IsRegular() && fi.Size() == es.e.size && !es.e.d.IsZero() {
		// mtime differ for generated file?
		// check digest is the same and fix mtime if it matches.
		// don't reconcile for source (non-generated file),
		// as user may want to trigger build by touch.
		src := ies.osfs.FileSource(es.ent.Name, fi.Size())
		data, err := localDigest(ctx, ies.osfs.DigestFunction(), src, es.ent.Name)
		if err == nil && data.Digest() == es.e.d {
			if es.et == entryAfterLocal {
				// initStateEntry queued true to lready for entryAfterLocal (meaning
				// local file is not ready and needs flush). Since the local file
				// digest matches state, drain and close lready to mark it ready on
				// disk like entryEqLocal.
				es.e.initLocalReady(true)
			}
			es.et = entryEqLocal
			es.e.src = src
			if isHardlink(fi) {
				// Don't roll back a hard-linked inode's shared mtime: another
				// output linked to the same inode may rely on the newer mtime.
				slog.InfoContext(ctx, "reconcile hardlink digest match",
					"path", es.ent.Name,
					"state_mtime", es.e.mtime,
					"disk_mtime", fi.ModTime())
			} else {
				err = ies.osfs.Chtimes(ctx, es.ent.Name, time.Now(), es.e.mtime)
				slog.InfoContext(ctx, "reconcile mtime",
					"path", es.ent.Name,
					"disk_mtime", fi.ModTime(),
					"state_mtime", es.e.mtime,
					"err", err)
			}
		} else {
			slog.WarnContext(ctx, "failed to reconcile mtime",
				"path", es.ent.Name,
				"state_digest", es.e.d,
				"local_digest", data.Digest(),
				"err", err)
		}
	}
	return true
}

// handleModTime handles modtime difference between *pb.Entry and fi (local disk).
func (ies *initialEntryStates) handleModTime(ctx context.Context, es *entryState, fi fs.FileInfo) error {
	switch es.et {
	case entryNoLocal:
		// it should not happen since we already checked it.
		return ies.handleNoLocal(ctx, es)

	case entryBeforeLocal:
		return ies.handleBeforeLocal(ctx, es, fi)
	case entryEqLocal:
		return ies.handleEqLocal(ctx, es)
	case entryAfterLocal:
		return ies.handleAfterLocal(ctx, es, fi)
	}
	return fmt.Errorf("invalid entryStateType: %s", es.et)
}

// handleNoLocal handles for entryNoLocal.
func (ies *initialEntryStates) handleNoLocal(ctx context.Context, es *entryState) error {
	ies.initNotExist(ctx, es)
	return nil
}

// handleBeforeLocal handles for entryBeforeLocal.
// i.e. *pb.Entry is older than local disk. local disk may be modified since last build.
func (ies *initialEntryStates) handleBeforeLocal(ctx context.Context, es *entryState, fi fs.FileInfo) error {
	ies.ninvalidate.Add(1)
	ies.dirty.Store(true)
	if !es.prevGenerated || !ies.keepTainted {
		slog.WarnContext(ctx, "invalidate entry",
			"type", es.ftype,
			"path", es.ent.Name,
			"state_mtime", es.e.mtime,
			"disk_mtime", fi.ModTime(),
			"prev_generated", es.prevGenerated,
			"keep_tainted", ies.keepTainted)
		es.ftype = ""
		return nil
	}
	if es.ftype == "file" {
		src := ies.osfs.FileSource(es.ent.Name, fi.Size())
		data, err := localDigest(ctx, ies.osfs.DigestFunction(), src, es.ent.Name)
		if err != nil {
			slog.WarnContext(ctx, "failed to calculate digest for tainted", "path", es.ent.Name, "err", err)
			es.ftype = ""
			return nil
		}
		es.e.size = fi.Size()
		es.e.src = src
		es.e.d = data.Digest()
	}
	es.tainted = true
	slog.WarnContext(ctx, "keep tainted entry",
		"type", es.ftype,
		"path", es.ent.Name,
		"state_mtime", es.e.mtime,
		"disk_mtime", fi.ModTime())
	// keep this entry to preserve cmdhash
	// but use mtime of actual file.
	es.e.mtime = fi.ModTime()
	if es.e.updatedTime.Before(es.e.mtime) {
		es.e.updatedTime = es.e.mtime
	}
	return nil
}

// handleEqLocal handles for entryEqLocal.
// i.e. *pb.Entry matches with local disk. no modification since last build.
func (ies *initialEntryStates) handleEqLocal(ctx context.Context, es *entryState) error {
	ies.neq.Add(1)
	if ies.debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "equal local",
			slog.String("type", es.ftype),
			slog.String("path", es.ent.Name),
			slog.Time("mtime", es.e.mtime))
	}
	return nil
}

// handleAfterLocal handles for entryAfterLocal.
// i.e. *pb.Entry is newer than local disk.
func (ies *initialEntryStates) handleAfterLocal(ctx context.Context, es *entryState, fi fs.FileInfo) error {
	ies.nnew.Add(1)
	ies.dirty.Store(true)
	if !es.prevGenerated {
		slog.WarnContext(ctx, "old local source",
			"type", es.ftype,
			"path", es.ent.Name,
			"state_mtime", es.e.mtime,
			"disk_mtime", fi.ModTime())
		es.ftype = ""
		return nil
	}
	isOutputLocal := !es.replaceStale && ies.isOutputLocal(ctx, es)
	slog.InfoContext(ctx, "old local",
		"type", es.ftype,
		"path", es.ent.Name,
		"state_mtime", es.e.mtime,
		"disk_mtime", fi.ModTime(),
		"cmdhash", base64.StdEncoding.EncodeToString(es.e.cmdhash),
		"local", es.ent.Local,
		"output_local", isOutputLocal)
	if es.ent.Local || isOutputLocal {
		// output file that was produced locally or is needed on the disk is stale.
		// need to forget to trigger steps for the output. b/418221857
		es.ftype = ""
		ies.ninvalidate.Add(1)
		return nil
	}
	// local file would be stale.
	// TODO: flush instead of removing local?
	err := os.Remove(es.ent.Name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		if es.kind == uint8(pb.Entry_KIND_DIR) {
			diskIsDir := fi.Mode().Type() == fs.ModeDir
			if diskIsDir && isDirNotEmptyErr(err) {
				// Retry bottom-up after stale children are removed.
				es.deferRemove = true
				ies.hasDeferredRemovals.Store(true)
				return nil
			}
			if !diskIsDir {
				ies.blockDir(es.ent.Name)
				es.prevGenerated = false
			}
		}
		slog.WarnContext(ctx, "failed to remove stale old local file", "path", es.ent.Name, "err", err)
		es.ftype = ""
		ies.ninvalidate.Add(1)
		return nil
	}
	// keep remote entry
	return nil
}

// clean reports whether state is clean or not.
func (ies *initialEntryStates) clean() bool {
	// missing outputs just makes dirty, but no need to set it in hfs.missingOutputs b/374179435
	return ies.nnew.Load() == 0 && ies.nnotexist.Load() == 0 && ies.nfail.Load() == 0 && ies.ninvalidate.Load() == 0 && len(ies.missingOutputs) == 0 && len(ies.missingDigests) == 0
}

// storeEntries stores every entry for which keep(ftype) is true, splitting
// ies.alloc into one chunk per worker.
func (ies *initialEntryStates) storeEntries(ctx context.Context, hfs *HashFS, keep func(ftype string) bool) error {
	eg, ctx := errgroup.WithContext(ctx)
	n := len(ies.alloc)
	nworkers := min(runtime.GOMAXPROCS(0), n)
	if nworkers < 1 {
		return nil
	}
	chunk := (n + nworkers - 1) / nworkers
	for start := 0; start < n; start += chunk {
		end := min(start+chunk, n)
		eg.Go(func() error {
			for i := start; i < end; i++ {
				es := &ies.alloc[i]
				if !keep(es.ftype) {
					continue
				}
				es.e.publishMetaState()
				if _, _, err := hfs.directory.store(ctx, path.Path(es.ent.Name), &es.e); err != nil {
					return fmt.Errorf("failed to store %s %q: %w", es.ftype, es.ent.Name, err)
				}
			}
			return nil
		})
	}
	return eg.Wait()
}

// storeDirs stores dir entries in hfs.
func (ies *initialEntryStates) storeDirs(ctx context.Context, hfs *HashFS) error {
	return ies.storeEntries(ctx, hfs, func(ftype string) bool { return ftype == "dir" })
}

// storeNonDirs stores non-dir entries (files, symlinks) in hfs.
func (ies *initialEntryStates) storeNonDirs(ctx context.Context, hfs *HashFS) error {
	return ies.storeEntries(ctx, hfs, func(ftype string) bool {
		return ftype == "symlink" || ftype == "file"
	})
}

// triggerDigestCalculation triggers digest calculation for missing digest files.
func (ies *initialEntryStates) triggerDigestCalculation(ctx context.Context, hfs *HashFS) {
	start := time.Now()
	for _, fname := range ies.missingDigests {
		hfs.Stat(ctx, "", path.Path(fname)) // access and trigger lazy digest calculation
	}
	slog.InfoContext(ctx, "triggered digest calculation", "missing_digests", len(ies.missingDigests), "elapsed", time.Since(start))
}

// info returns info of the entryStates initialization.
func (ies *initialEntryStates) info() string {
	return fmt.Sprintf("eq:%d new:%d not-exist:%d fail:%d invalidate:%d missingOutputs:%d missingDigests:%d",
		ies.neq.Load(),
		ies.nnew.Load(),
		ies.nnotexist.Load(),
		ies.nfail.Load(),
		ies.ninvalidate.Load(),
		len(ies.missingOutputs),
		len(ies.missingDigests))
}

// discardOnFunctionMismatch returns state if its digest function matches fn,
// otherwise an empty state with discarded=true. The persisted digests
// are only valid for the function that computed them, so trusting them under a
// different -reapi_digest_function would yield wrong cache keys or stale no-ops.
// An empty state carries no digests, so it is never a mismatch: a fresh build
// under any function starts from an empty state without a spurious discard.
func discardOnFunctionMismatch(ctx context.Context, fn digest.Function, state *pb.State) (*pb.State, bool) {
	if len(state.GetEntries()) == 0 {
		return state, false
	}
	if fn.Matches(rpb.DigestFunction_Value(state.GetDigestFunction())) {
		return state, false
	}
	slog.WarnContext(ctx, "digest function changed, discarding persisted fs state",
		"state_fn", state.GetDigestFunction(),
		"current_fn", int32(fn.Value()))
	return &pb.State{}, true
}

// SetState sets states to the HashFS.
func (hfs *HashFS) SetState(ctx context.Context, state *pb.State) error {
	defer trace.Begin(ctx, "hashfs.SetState").End()
	start := time.Now()

	state, _ = discardOnFunctionMismatch(ctx, hfs.opt.DigestFunction, state)

	octx := ctx // preserve original ctx
	logw := hfs.opt.SetStateLogger
	if logw != nil {
		// not show this for `siso fs state`, but for e2etest
		if logw != os.Stdout {
			fmt.Fprintf(logw, "hashfs.SetState\n")
			defer fmt.Fprintf(logw, "hashfs.SetState done\n")
		}
		ctx = sisolog.WithWriter(ctx, logw)
	}

	if state.BuildTargets != nil {
		hfs.buildTargets = make([]string, len(state.BuildTargets.Targets))
		copy(hfs.buildTargets, state.BuildTargets.Targets)
		slog.InfoContext(ctx, "build targets", "targets", hfs.buildTargets)
	} else {
		hfs.buildTargets = nil
		slog.InfoContext(ctx, "no build targets")
	}
	var fsm FileInfoer = osfsInfoer{}
	if hfs.opt.FSMonitor != nil && state.LastChecked != "" {
		f, err := hfs.opt.FSMonitor.Scan(ctx, state.LastChecked)
		if err != nil {
			slog.WarnContext(ctx, "failed to fsmonitor scan", "token", state.LastChecked, "err", err)
		} else {
			slog.InfoContext(ctx, "use fsmonitor scan", "token", state.LastChecked)
			if logw != nil {
				fmt.Fprintf(logw, "use fsmonitor scan %q\n", state.LastChecked)
			}
			fsm = f
		}
	}
	initial := new(initialEntryStates)
	initial.fsm = fsm
	initial.ignore = hfs.opt.Ignore
	initial.outputLocal = hfs.opt.OutputLocal
	initial.dataSource = hfs.opt.DataSource
	initial.osfs = hfs.OS
	initial.keepTainted = hfs.opt.KeepTainted
	initial.debug = slog.Default().Enabled(ctx, slog.LevelDebug)

	initial.prepare(ctx, state)

	var err error
	hfs.previouslyGeneratedFiles, hfs.taintedFiles, err = initial.updateFromDisk(ctx)
	if err != nil {
		slog.WarnContext(ctx, "failed in SetState updateFromDisk", "err", err)
		return err
	}

	sl := &stateLoad{done: make(chan struct{})}
	hfs.setStateMu.Lock()
	hfs.stateLoad = sl
	hfs.stateLoading = true
	hfs.setStateMu.Unlock()

	hfs.loadBuildLabels(ctx, state, initial)

	clean := initial.clean()
	hfs.clean.Store(clean)
	// store in background.
	go func() {
		ctx := octx // use ctx without logw.
		ctx = trace.NewThread(ctx, "hashfs.SetState.store")
		defer trace.Begin(ctx, "hashfs.SetState.store").End()
		defer func() {
			hfs.setStateMu.Lock()
			if hfs.stateLoad == sl {
				hfs.stateLoading = false
			}
			hfs.setStateMu.Unlock()
			close(sl.done)
		}()
		// name is sorted in state.Entries.

		// store dir early.
		// otherwise, flaky confirm no-op failure
		// for step that outputs dir and dir/file.
		// i.e. if dir/file is stored before dir,
		// dir/file's cmdhash etc will be lost.
		err := initial.storeDirs(ctx, hfs)
		if err != nil {
			hfs.clean.Store(false)
			sl.err = err
			return
		}
		err = initial.storeNonDirs(ctx, hfs)
		if err != nil {
			hfs.clean.Store(false)
			sl.err = err
			return
		}
		hfs.loaded.Store(true)
		slog.InfoContext(ctx, "set state done", "clean", hfs.clean.Load(), "loaded", true, "elapsed", time.Since(start))
		if hfs.opt.DeferDigest {
			slog.InfoContext(ctx, "deferred stat", "missing_digests", len(state.MissingDigests))
		} else {
			initial.triggerDigestCalculation(ctx, hfs)
		}
		var appliedExecs *map[path.Path]bool
		for {
			hfs.setStateMu.Lock()
			execs := hfs.executables.Load()
			if execs == appliedExecs {
				if hfs.stateLoad == sl {
					hfs.stateLoading = false
				}
				hfs.setStateMu.Unlock()
				break
			}
			hfs.setStateMu.Unlock()
			hfs.applyExecutables(ctx, *execs)
			appliedExecs = execs
		}
	}()
	slog.InfoContext(ctx, "load state done",
		"summary", initial.info(),
		"tainted", len(hfs.taintedFiles),
		"prev_generated", len(hfs.previouslyGeneratedFiles),
		"elapsed", time.Since(start))
	return nil
}

// zstdCompressor handles parallel zstd compression of data into multiple
// independent frames. It pre-computes the worst-case output size so the
// caller can allocate the output buffer (e.g. via mmap) before compressing.
type zstdCompressor struct {
	enc       *zstd.Encoder
	threads   int
	dataLen   int
	chunkSize int
	numFrames int
}

// newZstdCompressor creates a compressor for the given data length.
// Call Close when done.
func newZstdCompressor(dataLen int, level zstd.EncoderLevel, threads int) (*zstdCompressor, error) {
	enc, err := zstd.NewWriter(nil,
		zstd.WithEncoderLevel(level),
		zstd.WithEncoderConcurrency(threads),
		zstd.WithEncoderCRC(true),
	)
	if err != nil {
		return nil, err
	}
	chunkSize := max(1, (dataLen+threads-1)/threads)
	numFrames := (dataLen + chunkSize - 1) / chunkSize
	return &zstdCompressor{
		enc:       enc,
		threads:   threads,
		dataLen:   dataLen,
		chunkSize: chunkSize,
		numFrames: numFrames,
	}, nil
}

func (c *zstdCompressor) Close() error { return c.enc.Close() }

// MaxCompressedSize returns the worst-case total output size (empty frame +
// skippable index frame + all data frames). Use this to size the output buffer.
func (c *zstdCompressor) MaxCompressedSize() int {
	indexPayload := 4 + c.numFrames*8
	total := len(zstdEmptyFrame) + 8 + indexPayload
	for i := range c.numFrames {
		start := i * c.chunkSize
		end := min(start+c.chunkSize, c.dataLen)
		total += c.enc.MaxEncodedSize(end - start)
	}
	return total
}

// Compress compresses data into out and returns the number of bytes
// written. out must be at least MaxCompressedSize() bytes.
//
// The output file format is:
//
//	[zstd empty frame (9 bytes)]
//	[skippable frame: Magic_Number(4) + Frame_Size(4) +
//	  Index_Version(4) + N * (Compressed_Size(4) + Uncompressed_Size(4))]
//	[zstd frame 0]
//	[zstd frame 1]
//	...
//
// The leading empty zstd frame ensures older Siso versions that only
// check for zstdMagic (0xFD2FB528) in the first four bytes correctly
// identify the file as zstd-compressed and fall back to sequential
// decoding.
func (c *zstdCompressor) Compress(out, data []byte) (int, error) {
	// Assign worst-case offsets within out for each frame.
	indexPayload := 4 + c.numFrames*8
	headerSize := len(zstdEmptyFrame) + 8 + indexPayload
	type frameSlot struct {
		dataStart  int    // offset in out where compressed data begins
		maxSize    int    // worst-case compressed size for this frame
		result     []byte // compressed data (may be backed by out[dataStart:] or reallocated)
		uncompSize int    // uncompressed size of the input chunk
	}
	slots := make([]frameSlot, c.numFrames)
	offset := headerSize
	var eg errgroup.Group
	eg.SetLimit(c.threads)
	for i := range c.numFrames {
		start := i * c.chunkSize
		end := min(start+c.chunkSize, len(data))
		uncompSize := end - start
		maxSize := c.enc.MaxEncodedSize(uncompSize)
		slots[i] = frameSlot{
			dataStart:  offset,
			maxSize:    maxSize,
			uncompSize: uncompSize,
		}
		chunk := data[start:end]
		slot := &slots[i]
		eg.Go(func() error {
			dst := out[slot.dataStart : slot.dataStart : slot.dataStart+slot.maxSize]
			slot.result = c.enc.EncodeAll(chunk, dst)
			return nil
		})
		offset += maxSize
	}
	if err := eg.Wait(); err != nil {
		return 0, err
	}

	// Compact: move each frame's actual data to be contiguous (removing
	// the gaps from worst-case over-estimation, or copying from a
	// reallocated buffer if EncodeAll grew past dst's capacity).
	writePos := headerSize
	for i := range slots {
		s := &slots[i]
		if len(s.result) > 0 && &s.result[0] != &out[writePos] {
			copy(out[writePos:], s.result)
		}
		writePos += len(s.result)
	}

	// Write the empty frame + skippable frame header + index at the beginning.
	pos := copy(out, zstdEmptyFrame)
	binary.LittleEndian.PutUint32(out[pos:], zstdSkippableMagic)
	pos += 4
	binary.LittleEndian.PutUint32(out[pos:], uint32(indexPayload))
	pos += 4
	binary.LittleEndian.PutUint32(out[pos:], zstdIndexVersion)
	pos += 4
	for _, s := range slots {
		binary.LittleEndian.PutUint32(out[pos:], uint32(len(s.result)))
		pos += 4
		binary.LittleEndian.PutUint32(out[pos:], uint32(s.uncompSize))
		pos += 4
	}

	return writePos, nil
}

func saveFile(ctx context.Context, data []byte, opts Option) (retErr error) {
	compressThreads := opts.CompressThreads
	if compressThreads == 0 {
		compressThreads = defaultCompressThreads
	}

	level := zstd.EncoderLevelFromZstd(opts.CompressLevel)
	slog.InfoContext(ctx, "compressing fs_state with zstd",
		"level", opts.CompressLevel,
		"threads", compressThreads,
		"bytes", len(data))

	comp, err := newZstdCompressor(len(data), level, compressThreads)
	if err != nil {
		return err
	}
	defer func() {
		if err := comp.Close(); err != nil && retErr == nil {
			retErr = err
		}
	}()

	f, err := os.CreateTemp(filepath.Dir(opts.StateFile), filepath.Base(opts.StateFile)+".*")
	if err != nil {
		return err
	}
	defer func() {
		if retErr != nil {
			_ = os.Remove(f.Name())
		}
	}()

	if opts.UseMmap {
		// Mmap the temp file at worst-case size and compress directly
		// into the mmap'd region, avoiding a heap-allocated output buffer.
		out, closer, err := mmapfile.Write(f, comp.MaxCompressedSize())
		if err != nil {
			_ = os.Remove(f.Name())
			return err
		}

		actualSize, err := comp.Compress(out, data)
		if err != nil {
			closer()
			return err
		}
		slog.InfoContext(ctx, "compressed fs_state",
			"raw_bytes", len(data),
			"compressed_bytes", actualSize,
			"ratio", float64(len(data))/float64(actualSize))

		if err := closer(); err != nil {
			return err
		}

		// Truncate from worst-case to actual compressed size.
		if err := os.Truncate(f.Name(), int64(actualSize)); err != nil {
			return err
		}
	} else {
		out := make([]byte, comp.MaxCompressedSize())
		actualSize, err := comp.Compress(out, data)
		if err != nil {
			return err
		}
		slog.InfoContext(ctx, "compressed fs_state",
			"raw_bytes", len(data),
			"compressed_bytes", actualSize,
			"ratio", float64(len(data))/float64(actualSize))

		if _, err := f.Write(out[:actualSize]); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	}

	// save old state in *.0
	ofname := opts.StateFile + ".0"
	if err := os.Remove(ofname); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Rename(opts.StateFile, ofname); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	err = os.Rename(f.Name(), opts.StateFile)
	slog.InfoContext(ctx, "replace fs_state", "path", opts.StateFile, "err", err)
	return err
}

// Save persists state in fname.
func Save(ctx context.Context, state *pb.State, opts Option) error {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		// state is broken?? panic in proto.Marshal b/323265794
		// Log without ctx so entries go to the local log only, not
		// cloud logging, because siso terminates before remote entries
		// are uploaded.
		slog.Error("broken fs state during marshal", "entries", len(state.Entries))
		for i, ent := range state.Entries {
			err := func(ent *pb.Entry) (err error) {
				defer func() {
					r := recover()
					if r != nil {
						err = fmt.Errorf("panic in marshal: %v", r)
					}
				}()
				_, err = proto.Marshal(ent)
				return err
			}(ent)
			if err != nil {
				slog.Error("state entry marshal check", "index", i, "entry", ent, "err", err)
			} else {
				slog.Info("state entry marshal check", "index", i, "entry", ent)
			}
		}
		sisolog.Flush()
		panic(r)
	}()
	start := time.Now()
	b, err := proto.Marshal(state)
	if err != nil {
		return err
	}
	durMarshal := time.Since(start)

	start = time.Now()
	err = saveFile(ctx, b, opts)
	if err != nil {
		return err
	}
	durSave := time.Since(start)

	slog.InfoContext(ctx, "save fs state",
		"path", opts.StateFile,
		"marshal", durMarshal,
		"save", durSave,
		"total", durMarshal+durSave)

	// Journal data are already included in state.
	// Remove journal file as it is not needed to reconcile in next build.
	err = os.Remove(opts.StateFile + ".journal")
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// State returns a State of the HashFS.
func (hfs *HashFS) State(ctx context.Context) *pb.State {
	started := time.Now()
	state := &pb.State{}
	type d struct {
		name string
		dir  *directory
	}
	var dirs []d
	dirs = append(dirs, d{name: "/", dir: hfs.directory})
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	for len(dirs) > 0 {
		dir := dirs[0]
		dirs = dirs[1:]
		var names []string
		if debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "state dir",
				slog.String("dir", dir.name),
				slog.Int("dirs", len(dirs)))
		}
		// TODO(b/254182269): need mutex here?
		for _, c := range dir.dir.children() {
			name := filepath.ToSlash(filepath.Join(dir.name, c.name))
			names = append(names, name)
		}
		sort.Strings(names)
		if debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "state dir entries",
				slog.String("dir", dir.name),
				slog.Any("names", names))
		}
		for _, name := range names {
			e, ok := dir.dir.child(filepath.Base(name))
			if !ok {
				if dir.name == "/" && name == "/" {
					continue
				}
				slog.ErrorContext(ctx, "missing child in state dir", "dir", dir.name, "name", name, "entries", dir.dir)
				continue
			}
			if err := e.getErr(); err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					slog.InfoContext(ctx, "ignore entry with error", "path", name, "err", err)
				} else if debug {
					slog.LogAttrs(ctx, slog.LevelDebug, "ignore missing entry",
						slog.String("path", name),
						slog.Any("err", err))
				}
				continue
			}
			if e.isMemOnly() {
				if debug {
					slog.LogAttrs(ctx, slog.LevelDebug, "ignore memOnly",
						slog.String("path", name))
				}
				continue
			}
			if runtime.GOOS == "windows" {
				name = strings.TrimPrefix(name, "/")
				if len(name) == 2 && name[1] == ':' {
					name += `/`
				}
			}
			if e.isDirectory() {
				if e.isAbsentOnDisk() {
					if e.directory.hasLiveEntries() {
						dirs = append(dirs, d{name: name, dir: e.directory})
					}
					continue
				}
				// TODO(b/253541407): record mtime for other directory?
				dirs = append(dirs, d{name: name, dir: e.directory})
			}
			e.mu.RLock()
			mtime := e.mtime
			updatedTime := e.updatedTime
			ed := e.d
			e.mu.RUnlock()
			if mtime.IsZero() {
				if len(e.cmdhash) > 0 {
					slog.WarnContext(ctx, "wrong entry: zero mtime with cmdhash", "path", name, "cmdhash", base64.StdEncoding.EncodeToString(e.cmdhash))
				} else if debug {
					slog.LogAttrs(ctx, slog.LevelDebug, "ignore entry with no mtime", slog.String("path", name))
				}
				continue
			}
			// need to record the entry for incremental build
			mtimeOnly := false
			if !e.isDirectory() && !e.isSymlink() && ed.IsZero() {
				// digest is not calculated yet?
				if e.src == nil {
					slog.WarnContext(ctx, "wrong entry with no source", "path", name)
					state.MissingDigests = append(state.MissingDigests, name)
				} else if len(e.cmdhash) > 0 {
					slog.WarnContext(ctx, "need to calculate digest", "path", name, "cmdhash", base64.StdEncoding.EncodeToString(e.cmdhash))
					err := hfs.digester.computeEntry(ctx, name, e)
					if err != nil {
						slog.WarnContext(ctx, "failed to calculate digest", "path", name, "err", err)
						state.MissingDigests = append(state.MissingDigests, name)
					} else {
						ed = e.digest()
						if ed.IsZero() {
							// e.compute failed to calculate digest?
							slog.WarnContext(ctx, "compute returned nil error but digest is zero", "path", name)
							state.MissingDigests = append(state.MissingDigests, name)
						}
					}
				} else if !e.isUnreferenced() {
					// statted, but not read. record it without
					// digest. it is checked by mtime, type and size
					// on load.
					if debug {
						slog.LogAttrs(ctx, slog.LevelDebug, "digest is unknown", slog.String("path", name))
					}
					mtimeOnly = true
				} else {
					if debug {
						slog.LogAttrs(ctx, slog.LevelDebug, "ignore unreferenced entry", slog.String("path", name))
					}
					continue
				}
			}
			if !ed.IsZero() || e.isSymlink() || (!e.isDirectory() && len(e.cmdhash) > 0) || mtimeOnly {
				ent := &pb.Entry{
					Id: &pb.FileID{
						ModTime: mtime.UnixNano(),
					},
					Name:         name,
					Digest:       fromDigest(ed),
					IsExecutable: e.mode&0111 != 0,
					Target:       e.target,
					CmdHash:      e.cmdhash,
					EdgeHash:     e.edgehash,
					Action:       fromDigest(e.action),
					Local:        e.local,
					UpdatedTime:  updatedTime.UnixNano(),
					Kind:         e.kind(),
				}
				if ent.Kind == pb.Entry_KIND_FILE && ed.IsZero() {
					ent.Size = e.size
				}
				state.Entries = append(state.Entries, ent)
			} else if e.isDirectory() && len(e.cmdhash) > 0 {
				// preserve dir for cmdhash
				state.Entries = append(state.Entries, &pb.Entry{
					Id: &pb.FileID{
						ModTime: mtime.UnixNano(),
					},
					Name:        name,
					CmdHash:     e.cmdhash,
					EdgeHash:    e.edgehash,
					Action:      fromDigest(e.action),
					Local:       e.local,
					UpdatedTime: updatedTime.UnixNano(),
					Kind:        pb.Entry_KIND_DIR,
				})
			} else if len(e.cmdhash) > 0 {
				slog.WarnContext(ctx, "wrong entry: cmdhash set without digest", "path", name)
			}
		}
	}
	state.DigestFunction = int32(hfs.opt.DigestFunction.Value())
	if hfs.opt.FSMonitor != nil {
		token, err := hfs.opt.FSMonitor.ClockToken(ctx)
		if err != nil {
			slog.WarnContext(ctx, "failed to get fsmonitor token", "err", err)
		} else {
			slog.InfoContext(ctx, "fsmonitor last checked", "token", token)
			state.LastChecked = token
		}
	}
	if hfs.buildTargets != nil {
		state.BuildTargets = &pb.BuildTargets{
			Targets: hfs.buildTargets,
		}
	}
	hfs.missingOutputs.Range(func(key, value any) bool {
		if fname, ok := key.(string); ok {
			state.MissingOutputs = append(state.MissingOutputs, fname)
		}
		return true
	})

	hfs.saveBuildLabels(state)

	slog.InfoContext(ctx, "state summary",
		"entries", len(state.Entries),
		"token", state.LastChecked,
		"build_targets", state.BuildTargets,
		"missing_outputs", len(state.MissingOutputs),
		"missing_digests", len(state.MissingDigests),
		"elapsed", time.Since(started))
	return state
}

func StateMap(fn digest.Function, s *pb.State) map[string]*pb.Entry {
	s, _ = discardOnFunctionMismatch(context.Background(), fn, s)
	m := make(map[string]*pb.Entry)
	for _, e := range s.Entries {
		m[e.Name] = e
	}
	return m
}

// StateDigestFunction returns the digest function that computed the state's
// digests, for read-only consumers that must interpret the state as recorded
// rather than under the currently configured function. An unset function
// (legacy state) means SHA-256.
func StateDigestFunction(s *pb.State) (digest.Function, error) {
	return digest.Lookup(rpb.DigestFunction_Value(s.GetDigestFunction()))
}

// NewFromState creates a HashFS for the digest function recorded in st
// (overriding opt.DigestFunction) and ingests st into it, so that read-only
// consumers interpret the persisted digests under the function they were
// computed with.
func NewFromState(ctx context.Context, st *pb.State, opt Option) (*HashFS, error) {
	fn, err := StateDigestFunction(st)
	if err != nil {
		return nil, err
	}
	opt.DigestFunction = fn
	hfs, err := New(ctx, opt)
	if err != nil {
		return nil, err
	}
	if err := hfs.SetState(ctx, st); err != nil {
		hfs.Close(ctx)
		return nil, err
	}
	return hfs, nil
}

func loadJournal(ctx context.Context, fn digest.Function, fname string, state *pb.State) bool {
	started := time.Now()
	b, err := os.ReadFile(fname)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			slog.InfoContext(ctx, "no fs state journal", "err", err)
		} else {
			slog.WarnContext(ctx, "failed to load journal", "err", err)
		}
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	if !dec.More() {
		return false
	}
	// The first record may be a header naming the digest function that
	// produced the journal. A journal without a header was written by an
	// older siso, which only supported sha256. The journal's digests are
	// only valid for the function that computed them, so a mismatched
	// journal is discarded as if it were absent; BLAKE3 and SHA-256 are
	// both 64 hex chars, so nothing downstream would catch the mixup.
	jfn := digest.SHA256
	var hdr string
	if err := dec.Decode(&hdr); err == nil {
		name, ok := strings.CutPrefix(hdr, journalHeaderPrefix)
		if !ok {
			slog.WarnContext(ctx, "unrecognized journal header, discarding journal", "header", hdr)
			return false
		}
		jfn, err = digest.ParseFunction(name)
		if err != nil {
			slog.WarnContext(ctx, "unrecognized journal digest function, discarding journal", "err", err)
			return false
		}
	} else {
		// Not a header, so a legacy journal whose first record is an
		// entry: restart decoding from the beginning.
		dec = json.NewDecoder(bytes.NewReader(b))
	}
	if jfn != fn {
		slog.WarnContext(ctx, "journal digest function mismatch, discarding journal", "journal_fn", jfn, "current_fn", fn)
		return false
	}
	var cnt int
	var broken bool
	var m map[string]*pb.Entry
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	for dec.More() {
		ent := &pb.Entry{}
		err := dec.Decode(&ent)
		if err != nil {
			slog.WarnContext(ctx, "failed to decode journal", "err", err)
			broken = true
			break
		}
		if m == nil {
			// Mapping a large state is slow, so do it only if there's an entry to merge.
			m = StateMap(fn, state)
		}
		m[ent.Name] = ent
		if debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "from journal", slog.String("path", ent.Name))
		}
		cnt++
	}
	if cnt == 0 {
		return false
	}
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	// prepareForOS relies on journal-merged states being name-sorted.
	sort.Strings(keys)
	state.Entries = make([]*pb.Entry, 0, len(keys))
	for _, k := range keys {
		state.Entries = append(state.Entries, m[k])
	}
	// All merged digests are under fn (both the base state and the journal
	// were verified against it). Record it, so a base state that predates
	// the reconciliation (e.g. an empty fresh-build state) doesn't leave
	// the merged state mistagged as sha256.
	state.DigestFunction = int32(fn.Value())
	slog.InfoContext(ctx, "reconcile from journal", "entries", cnt, "broken", broken, "elapsed", time.Since(started))
	return true
}

func (hfs *HashFS) journalEntry(ctx context.Context, fname string, e *entry) {
	// If there are any tainted files, don't journal the entry.
	// This is because trainted files may have been modified by the user,
	// i.e. not by generated by the build from the source,
	// and we don't want to overwrite their changes with the state from
	// the journal.
	if len(hfs.taintedFiles) > 0 {
		return
	}
	if e.digest().IsZero() {
		hfs.digester.compute(ctx, fname, e)
	}
	e.mu.Lock()
	ent := &pb.Entry{
		Id: &pb.FileID{
			ModTime: e.mtime.UnixNano(),
		},
		Name:         fname,
		Digest:       fromDigest(e.d),
		IsExecutable: e.mode&0111 != 0,
		Target:       e.target,
		CmdHash:      e.cmdhash,
		EdgeHash:     e.edgehash,
		Action:       fromDigest(e.action),
		Local:        e.local,
		UpdatedTime:  e.updatedTime.UnixNano(),
		Kind:         e.kind(),
	}
	if ent.Kind == pb.Entry_KIND_FILE && e.d.IsZero() {
		ent.Size = e.size
	}
	e.mu.Unlock()
	err := JournalEntry(&hfs.journal, ent)
	if err != nil {
		slog.WarnContext(ctx, "failed to write journal entry", "path", fname, "err", err)
	}
}

type journalWriter struct {
	mu sync.Mutex
	w  io.WriteCloser
	n  int
}

func (w *journalWriter) Write(buf []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.w == nil {
		return len(buf), nil
	}
	w.n++
	return w.w.Write(buf)
}

func (w *journalWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.w == nil {
		return nil
	}
	err := w.w.Close()
	w.w = nil
	return err
}

// journalHeaderPrefix prefixes the journal header, a JSON string naming the
// digest function of the entries that follow, e.g. "digest_function=blake3".
// Entries are JSON objects, so the string type alone identifies the header;
// an older siso fails to decode it as an entry and ignores the whole journal,
// which is safe.
const journalHeaderPrefix = "digest_function="

// writeJournalHeader writes the journal header record for fn to w.
func writeJournalHeader(w io.Writer, fn digest.Function) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	err := enc.Encode(journalHeaderPrefix + fn.String())
	if err != nil {
		return err
	}
	_, err = w.Write(buf.Bytes())
	return err
}

// JournalEntry writes ent in to journal writer w.
func JournalEntry(w io.Writer, ent *pb.Entry) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	err := enc.Encode(ent)
	if err != nil {
		return err
	}
	_, err = w.Write(buf.Bytes())
	return err
}

// getActiveFilesMap compiles a fast-lookup map of normalized paths for all active state entries.
func getActiveFilesMap(state *pb.State) map[string]bool {
	activeFiles := make(map[string]bool)
	for _, e := range state.Entries {
		activeFiles[e.Name] = true
	}
	return activeFiles
}

// loadBuildLabels validates and loads build label tracking data from the state file.
func (hfs *HashFS) loadBuildLabels(ctx context.Context, state *pb.State, initial *initialEntryStates) {
	hfs.ledgerMu.Lock()
	defer hfs.ledgerMu.Unlock()

	hfs.buildLabelDictionary = make(map[uint32]*pb.BuildLabelMetadata)
	corrupted := false
	if state.BuildLabelDictionary != nil {
		for _, entry := range state.BuildLabelDictionary {
			if entry == nil || entry.Id >= 64 || entry.Metadata == nil || entry.Metadata.BuildLabel == "" {
				corrupted = true
				break
			}
			hfs.buildLabelDictionary[entry.Id] = entry.Metadata
		}
	}
	if corrupted {
		slog.WarnContext(ctx, "corrupted LabelDictionary detected in state file, resetting build label masks")
		hfs.buildLabelDictionary = make(map[uint32]*pb.BuildLabelMetadata)
	}

	hfs.fileBuildLabels = make(map[string]uint64)
	if !corrupted && state.FileBuildLabels != nil {
		// Load validation: Ensure we don't hold onto labels for files that were
		// deleted outside of Siso (e.g. by `rm`) between builds.
		activeFiles := make(map[string]bool)
		for i := range initial.alloc {
			es := &initial.alloc[i]
			if es.ftype != "" && es.e.err == nil {
				activeFiles[es.ent.Name] = true
			}
		}
		for _, entry := range state.FileBuildLabels {
			if activeFiles[entry.Path] {
				hfs.fileBuildLabels[entry.Path] = entry.Mask
			}
		}
	}
}

// saveBuildLabels serializes the in-memory build label tracking data into the state file.
func (hfs *HashFS) saveBuildLabels(state *pb.State) {
	hfs.ledgerMu.RLock()
	defer hfs.ledgerMu.RUnlock()
	if len(hfs.buildLabelDictionary) > 0 {
		state.BuildLabelDictionary = make([]*pb.BuildLabelDictionaryEntry, 0, len(hfs.buildLabelDictionary))
		for id, v := range hfs.buildLabelDictionary {
			state.BuildLabelDictionary = append(state.BuildLabelDictionary, &pb.BuildLabelDictionaryEntry{
				Id: id,
				Metadata: &pb.BuildLabelMetadata{
					BuildLabel:         v.BuildLabel,
					LastBuildTimestamp: v.LastBuildTimestamp,
				},
			})
		}
	}
	if len(hfs.fileBuildLabels) > 0 {
		// Save validation: Double-check that we only serialize labels for files
		// that are explicitly active in the final exported state tree.
		activeFiles := getActiveFilesMap(state)

		state.FileBuildLabels = make([]*pb.FileBuildLabel, 0, len(hfs.fileBuildLabels))
		for name, mask := range hfs.fileBuildLabels {
			if activeFiles[name] {
				state.FileBuildLabels = append(state.FileBuildLabels, &pb.FileBuildLabel{
					Path: name,
					Mask: mask,
				})
			}
		}
	}
}
