// Copyright 2024 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package osfs provides OS Filesystem access.
package osfs

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/pkg/xattr"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/o11y/iometrics"
	"go.chromium.org/build/siso/o11y/monitoring"
	"go.chromium.org/build/siso/reapi/firstbyte"
	"go.chromium.org/build/siso/sync/semaphore"
	"go.chromium.org/build/siso/toolsupport/abfsutil"
	"go.chromium.org/build/siso/toolsupport/cartfsutil"
)

// CallSemaphore is a semaphore to control concurrent file system calls,
// because each blocked call holds a thread. b/365856347
var CallSemaphore = semaphore.New("osfs-call", runtime.GOMAXPROCS(0)*4)

// writeSem bounds concurrent buffered WriteFile syscalls in WriteDigestDataTemp on
// Windows (b/506228368). On 64-128 vCPU Windows 11 hosts, hundreds of
// concurrent buffered writers spin at DISPATCH_LEVEL in nt!CcPostDeferredWrites
// and starve MiMappedPageWriter. A plain channel avoids semaphore.Semaphore's
// per-chunk trace and mutex overhead across 96 KiB flushes.
var writeSem chan struct{}

func init() {
	if runtime.GOOS == "windows" {
		writeSem = make(chan struct{}, min(max(runtime.GOMAXPROCS(0)/2, 4), 16))
	}
}

const writeBufSize = 96 * 1024

var bufWriterPool = sync.Pool{
	New: func() any {
		return bufio.NewWriterSize(nil, writeBufSize)
	},
}

// defaultDigestXattr is default xattr for digest. http://shortn/_8GHggPD2vw
const defaultDigestXattr = "google.digest.sha256"

// OSFS provides OS Filesystem access.
// It counts metrics by iometrics.
// It would be an interface to communicate local filesystem server,
// in addition to local filesystem.
type OSFS struct {
	*iometrics.IOMetrics

	digestFn        digest.Function
	digestXattrName string
	onCog           bool
	cartFS          *cartfsutil.Client
	abfs            *abfsutil.Client
	beforeTempFile  func(ctx context.Context, dir string)

	// reads tracks in-flight WriteDigestDataTemp downloads for the stall watchdogs.
	reads firstbyte.Group
}

// Option is an option for osfs.
type Option struct {
	// DigestXattrName is xattr name for digest. If empty, defaults
	// to google.digest.sha256 on Cog/CartFS
	// and stays empty elsewhere;
	// set explicitly to opt in on other filesystems that publish it.
	DigestXattrName string

	// DigestFunction is the content digest function. The zero value means
	// SHA-256.
	DigestFunction digest.Function

	// OnCog indicates the exec root is on the Cog filesystem.
	// Enables a stat-before-utimes workaround for b/356987531.
	OnCog bool
	// CartFS is client of CartFS.
	// TODO(b/513044090): decide xattr or GetDigest API.
	CartFS *cartfsutil.Client
	// ABFS is client of ABFS.
	ABFS *abfsutil.Client

	// BeforeTempFile, if non-nil, is called with the target directory
	// immediately before WriteTempFile or WriteDigestDataTemp creates a
	// temporary file in it (after validating inputs and opening src). It
	// runs without holding CallSemaphore.
	BeforeTempFile func(ctx context.Context, dir string)
}

func (o *Option) RegisterFlags(flagSet *flag.FlagSet) {
	flagSet.StringVar(&o.DigestXattrName, "fs_digest_xattr", "", "xattr for sha256 digest; empty enables the default on Cog/CartFS only")
}

// New creates new OSFS.
func New(ctx context.Context, name string, opt Option) *OSFS {
	digestXattrName := opt.DigestXattrName
	// b/549654852: cartfs will drop xattr support
	if digestXattrName == "" && xattr.XATTR_SUPPORTED && opt.OnCog {
		digestXattrName = defaultDigestXattr
	}
	if !xattr.XATTR_SUPPORTED {
		digestXattrName = ""
	}
	if digestXattrName != "" {
		slog.InfoContext(ctx, "use xattr for file digest", "xattr", digestXattrName)
	}
	fn := opt.DigestFunction
	if fn.IsZero() {
		fn = digest.SHA256
	}
	return &OSFS{
		IOMetrics:       iometrics.New(name),
		digestFn:        fn,
		digestXattrName: digestXattrName,
		onCog:           opt.OnCog,
		cartFS:          opt.CartFS,
		abfs:            opt.ABFS,
		beforeTempFile:  opt.BeforeTempFile,
	}
}

func logSlow(ctx context.Context, name string, dur time.Duration, err error, attrs ...any) {
	buf := make([]byte, 4*1024)
	n := runtime.Stack(buf, false)
	var sb strings.Builder
	fmt.Fprintf(&sb, "slow osfs op name=%q elapsed=%s err=%v", name, dur, err)
	for i := 0; i+1 < len(attrs); i += 2 {
		fmt.Fprintf(&sb, " %v=%v", attrs[i], attrs[i+1])
	}
	sb.WriteByte('\n')
	sb.Write(buf[:n])
	slog.WarnContext(ctx, sb.String())
}

// Chmod changes the mode of the named file to mode.
func (ofs *OSFS) Chmod(ctx context.Context, name string, mode fs.FileMode) error {
	started := time.Now()
	var err error
	CallSemaphore.Run(func() { err = os.Chmod(name, mode) })
	ofs.OpsDone(err)
	if dur := time.Since(started); dur > 1*time.Minute {
		logSlow(ctx, name, dur, err)
	}
	return err
}

// Chtimes changes the access and modification times of the named file.
func (ofs *OSFS) Chtimes(ctx context.Context, name string, atime, mtime time.Time) error {
	started := time.Now()
	var err error
	CallSemaphore.Run(func() {
		if ofs.onCog {
			// workaround for cog utimes bug. b/356987531
			_, _ = os.Stat(name)
		}
		err = os.Chtimes(name, atime, mtime)
	})
	ofs.OpsDone(err)
	if dur := time.Since(started); dur > 1*time.Minute {
		logSlow(ctx, name, dur, err)
	}
	return err
}

// AsFileSource asserts blob.Source value holds FileSource type,
// and return bool whether it holds or not.
func (*OSFS) AsFileSource(ds blob.Source) (FileSource, bool) {
	s, ok := ds.(FileSource)
	return s, ok
}

// FileSource creates new FileSource for name.
// For FileDigestFromFS, if size is non-negative, it will be used.
// If size is negative, it will check file info.
func (ofs *OSFS) FileSource(name string, size int64) FileSource {
	return FileSource{Fname: name, size: size, fs: ofs}
}

// Lstat returns a FileInfo describing the named file.
func (ofs *OSFS) Lstat(ctx context.Context, fname string) (fs.FileInfo, error) {
	started := time.Now()
	var fi fs.FileInfo
	err := CallSemaphore.Do(ctx, func(ctx context.Context) error {
		var err error
		fi, err = os.Lstat(fname)
		return err
	})
	ofs.OpsDone(err)
	if dur := time.Since(started); dur > 1*time.Minute {
		logSlow(ctx, fname, dur, err)
	}
	return fi, err
}

// MkdirAll creates a directory named path, along with any necessary parents.
func (ofs *OSFS) MkdirAll(ctx context.Context, dirname string, perm fs.FileMode) error {
	started := time.Now()
	var err error
	CallSemaphore.Run(func() { err = os.MkdirAll(dirname, perm) })
	ofs.OpsDone(err)
	if dur := time.Since(started); dur > 1*time.Minute {
		logSlow(ctx, dirname, dur, err)
	}
	return err
}

// Readlink returns the destination of the named symbolic link.
func (ofs *OSFS) Readlink(ctx context.Context, name string) (string, error) {
	started := time.Now()
	var target string
	var err error
	CallSemaphore.Run(func() { target, err = os.Readlink(name) })
	ofs.OpsDone(err)
	if dur := time.Since(started); dur > 1*time.Minute {
		logSlow(ctx, name, dur, err)
	}
	return target, err
}

// Remove removes the named file or directory.
func (ofs *OSFS) Remove(ctx context.Context, name string) error {
	started := time.Now()
	var err error
	CallSemaphore.Run(func() { err = os.Remove(name) })
	ofs.OpsDone(err)
	if dur := time.Since(started); dur > 1*time.Minute {
		logSlow(ctx, name, dur, err)
	}
	return err
}

// RemoveAll removes name and any children it contains.
func (ofs *OSFS) RemoveAll(ctx context.Context, name string) error {
	started := time.Now()
	var err error
	CallSemaphore.Run(func() { err = os.RemoveAll(name) })
	ofs.OpsDone(err)
	if dur := time.Since(started); dur > 1*time.Minute {
		logSlow(ctx, name, dur, err)
	}
	return err
}

// Rename renames oldpath to newpath.
func (ofs *OSFS) Rename(ctx context.Context, oldpath, newpath string) error {
	started := time.Now()
	var err error
	CallSemaphore.Run(func() { err = rename(oldpath, newpath) })
	ofs.OpsDone(err)
	if dur := time.Since(started); dur > 1*time.Minute {
		logSlow(ctx, newpath, dur, err)
	}
	return err
}

// Symlink creates newname as a symbolic link to oldname.
func (ofs *OSFS) Symlink(ctx context.Context, oldname, newname string) error {
	started := time.Now()
	var err error
	CallSemaphore.Run(func() { err = os.Symlink(oldname, newname) })
	ofs.OpsDone(err)
	if dur := time.Since(started); dur > 1*time.Minute {
		logSlow(ctx, newname, dur, err)
	}
	return err
}

// WriteFile writes data to the named file, creating it if necessary.
//
// Executables are written directly, even though the write-mode fd briefly
// makes them un-execable on Linux: ETXTBSY at exec time is handled by
// retry in localexec (see localexec.run), which also covers writers
// outside siso's control. https://github.com/golang/go/issues/22315
func (ofs *OSFS) WriteFile(ctx context.Context, name string, data []byte, perm fs.FileMode) error {
	started := time.Now()
	var err error
	CallSemaphore.Run(func() { err = os.WriteFile(name, data, perm) })
	ofs.WriteDone(len(data), err)
	if dur := time.Since(started); dur > 1*time.Minute {
		logSlow(ctx, name, dur, err)
	}
	return err
}

// CreateFile creates a new file name with data. Unlike WriteFile, it
// fails with fs.ErrExist if name already exists, so it never truncates
// or writes through an existing file or hardlink. If writing fails, the
// partially written file is removed.
func (ofs *OSFS) CreateFile(ctx context.Context, name string, data []byte, perm fs.FileMode) error {
	started := time.Now()
	var err error
	CallSemaphore.Run(func() { err = createFile(name, data, perm) })
	ofs.WriteDone(len(data), err)
	if dur := time.Since(started); dur > 1*time.Minute {
		logSlow(ctx, name, dur, err)
	}
	return err
}

func createFile(name string, data []byte, perm fs.FileMode) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	return writeAndClose(f, data)
}

func writeAndClose(f *os.File, data []byte) error {
	_, err := f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

const (
	tempRandHexLen = 16
	maxTempRetries = 10000
)

var errTempSuffixHasSeparator = errors.New("temp file suffix contains path separator")

func hasPathSeparator(s string) bool {
	for i := range len(s) {
		if os.IsPathSeparator(s[i]) {
			return true
		}
	}
	return false
}

// IsTempRandHex reports whether s is a lowercase hex token of the length
// generated for temporary filenames by WriteTempFile and WriteDigestDataTemp.
func IsTempRandHex(s string) bool {
	if len(s) != tempRandHexLen {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// IsTempFileName reports whether name matches the basename produced by
// WriteTempFile and WriteDigestDataTemp for suffix: ".<rand><suffix>".
func IsTempFileName(name, suffix string) bool {
	stem, ok := strings.CutSuffix(name, suffix)
	return ok && len(stem) == tempRandHexLen+1 && stem[0] == '.' && IsTempRandHex(stem[1:])
}

// prepareTempFile validates suffix and runs beforeTempFile outside
// CallSemaphore so callbacks do not pin slots behind a lock or re-enter OSFS.
func (ofs *OSFS) prepareTempFile(ctx context.Context, dir, suffix string) error {
	if hasPathSeparator(suffix) {
		return &os.PathError{Op: "createtemp", Path: suffix, Err: errTempSuffixHasSeparator}
	}
	if ofs.beforeTempFile != nil {
		ofs.beforeTempFile(ctx, dir)
	}
	return nil
}

func (ofs *OSFS) createTempFile(ctx context.Context, dir, suffix string, perm fs.FileMode) (*os.File, error) {
	if err := ofs.prepareTempFile(ctx, dir, suffix); err != nil {
		return nil, err
	}
	var f *os.File
	var err error
	CallSemaphore.Run(func() { f, err = createTempFileWithRand(dir, suffix, perm, rand.Uint64) })
	return f, err
}

func createTempFileWithRand(dir, suffix string, perm fs.FileMode, nextRand func() uint64) (*os.File, error) {
	if hasPathSeparator(suffix) {
		return nil, &os.PathError{Op: "createtemp", Path: suffix, Err: errTempSuffixHasSeparator}
	}
	var rbuf [8]byte
	var hexBuf [tempRandHexLen]byte
	for range maxTempRetries {
		binary.BigEndian.PutUint64(rbuf[:], nextRand())
		hex.Encode(hexBuf[:], rbuf[:])
		name := filepath.Join(dir, "."+string(hexBuf[:])+suffix)
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		return f, err
	}
	return nil, &os.PathError{Op: "createtemp", Path: filepath.Join(dir, ".*"+suffix), Err: fs.ErrExist}
}

// WriteTempFile creates a new hidden temporary file in dir named
// ".<rand><suffix>" (16 lowercase hex chars) using O_CREATE|O_EXCL with perm
// (subject to umask), writes data, and returns the created file's path. On
// write or close failure, the partially written file is removed.
func (ofs *OSFS) WriteTempFile(ctx context.Context, dir, suffix string, data []byte, perm fs.FileMode) (string, error) {
	started := time.Now()
	name, err := ofs.writeTempFile(ctx, dir, suffix, data, perm)
	ofs.WriteDone(len(data), err)
	if dur := time.Since(started); dur > 1*time.Minute {
		logName := name
		if logName == "" {
			logName = dir
		}
		logSlow(ctx, logName, dur, err)
	}
	return name, err
}

func (ofs *OSFS) writeTempFile(ctx context.Context, dir, suffix string, data []byte, perm fs.FileMode) (string, error) {
	if err := ofs.prepareTempFile(ctx, dir, suffix); err != nil {
		return "", err
	}
	var name string
	var err error
	// Hold one CallSemaphore slot across open, write, close, and error cleanup
	// to match WriteFile and CreateFile.
	CallSemaphore.Run(func() {
		f, ferr := createTempFileWithRand(dir, suffix, perm, rand.Uint64)
		if ferr != nil {
			err = ferr
			return
		}
		if werr := writeAndClose(f, data); werr != nil {
			err = werr
			return
		}
		name = f.Name()
	})
	return name, err
}

type measuringReader struct {
	r io.Reader

	mu    sync.Mutex
	ops   int64
	bytes int64
	dur   time.Duration
}

func (r *measuringReader) Read(buf []byte) (int, error) {
	start := time.Now()
	n, err := r.r.Read(buf)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ops++
	r.bytes += int64(n)
	r.dur += time.Since(start)
	return n, err
}

func (r *measuringReader) opsPerSec() float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dur == 0 {
		return 0
	}
	return float64(r.ops) / r.dur.Seconds()
}

func (r *measuringReader) bytesPerSec() float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dur == 0 {
		return 0
	}
	return float64(r.bytes) / r.dur.Seconds()
}

func (r *measuringReader) stats() (int64, int64, time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ops, r.bytes, r.dur
}

type measuringWriter struct {
	ctx     context.Context
	w       io.Writer
	ops     int64
	bytes   int64
	dur     time.Duration
	waitDur time.Duration
}

func (w *measuringWriter) Write(buf []byte) (int, error) {
	if sem := writeSem; sem != nil && len(buf) > 0 {
		if err := w.ctx.Err(); err != nil {
			return 0, context.Cause(w.ctx)
		}
		select {
		case sem <- struct{}{}:
		default:
			waitStart := time.Now()
			defer firstbyte.PauseWatchdog(w.ctx)()
			select {
			case sem <- struct{}{}:
				w.waitDur += time.Since(waitStart)
			case <-w.ctx.Done():
				w.waitDur += time.Since(waitStart)
				return 0, context.Cause(w.ctx)
			}
		}
		defer func() { <-sem }()
	}
	var n int
	var err error
	var dur time.Duration
	CallSemaphore.Run(func() {
		start := time.Now()
		n, err = w.w.Write(buf)
		dur = time.Since(start)
	})
	w.ops++
	w.bytes += int64(n)
	w.dur += dur
	return n, err
}

func (w *measuringWriter) opsPerSec() float64 {
	if w.dur == 0 {
		return 0
	}
	return float64(w.ops) / w.dur.Seconds()
}

func (w *measuringWriter) bytesPerSec() float64 {
	if w.dur == 0 {
		return 0
	}
	return float64(w.bytes) / w.dur.Seconds()
}

type firstByteTimeoutCtxKey struct{}

// WithFirstByteTimeout opts a single WriteDigestDataTemp call into the
// pre-first-byte watchdog with the given duration. Without this on
// ctx, no watchdog runs.
func (*OSFS) WithFirstByteTimeout(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, firstByteTimeoutCtxKey{}, d)
}

func firstByteTimeoutFromCtx(ctx context.Context) (time.Duration, bool) {
	d, ok := ctx.Value(firstByteTimeoutCtxKey{}).(time.Duration)
	return d, ok
}

// WriteDigestDataTemp is like WriteTempFile, but streams src of size bytes into
// the file, removing any created file on error or cancellation. It aborts a
// stalled download unless peer downloads show it is sharing a full link.
func (ofs *OSFS) WriteDigestDataTemp(ctx context.Context, dir, suffix string, src blob.Source, size int64, perm fs.FileMode, timeout time.Duration) (string, error) {
	started := time.Now()
	var n int64
	var createdName string
	var rd measuringReader
	var wr measuringWriter
	// fbSig.Fired() closes on the gRPC InPayload event (true
	// wire-level first byte), so reads done inside Open() -- e.g.
	// newDecoder's zstd probe -- don't affect the watchdog. Non-gRPC
	// sources (local file, in-memory bytes) never fire but also never
	// stall long enough to matter.
	ctx, fbSig := ofs.reads.WithSignal(ctx)
	// cancel() below cancels the derived ctx, not callerCtx, so
	// callerCtx.Err() != nil means the caller canceled, not a watchdog.
	callerCtx := ctx
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(context.Canceled)
	// Both watchdogs can find the read stuck at the same moment.
	var abortOnce sync.Once
	abort := func(reason string, err error) {
		abortOnce.Do(func() {
			monitoring.RecordCancellation(ctx, "bytestream-read", reason)
			cancel(err)
		})
	}

	// Pre-first-byte watchdog only fires if the caller opted in via
	// WithFirstByteTimeout. Default is no watchdog.
	if fbt, ok := firstByteTimeoutFromCtx(ctx); ok && fbt > 0 {
		go func() {
			select {
			case <-fbSig.Fired():
				return
			case <-ctx.Done():
				return
			case <-time.After(fbt):
			}
			fired := func() bool {
				select {
				case <-fbSig.Fired():
					return true
				default:
					return false
				}
			}
			if waitStuck(ctx, fbSig, size, fbt, 0, fired, fbSig.Fired()) {
				abort("pre_first_byte", status.Errorf(codes.Aborted, "no first byte in %s: %s", fbt, time.Since(started)))
				return
			}
			if ctx.Err() == nil {
				slog.InfoContext(ctx, "slow first byte, kept on shared link", "src", src, "elapsed", time.Since(started))
			}
		}()
	}

	go func() {
		// Watchdog for reader: if no operations in timeout, abort.
		// Local waits (such as reapi's stream decoder semaphore) pause
		// this watchdog via firstbyte.PauseWatchdog so queue time
		// neither aborts the download nor consumes retries.
		var prevOps, prevBytes int64
		wait := timeout
		for {
			gen, canceled := fbSig.WaitWhilePaused(ctx)
			if canceled {
				return
			}
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
			// If a local pause ran during or is active at the end of this
			// interval, give the reader a full timeout measured from
			// resumedAt rather than charging queue time to no_ops.
			curGen, paused, resumedAt := fbSig.PauseState()
			if paused {
				prevOps, prevBytes, _ = rd.stats()
				wait = timeout
				continue
			}
			progressed := func() bool {
				ops, bytes, _ := rd.stats()
				return prevOps != ops && prevBytes != bytes
			}
			if progressed() {
				prevOps, prevBytes, _ = rd.stats()
				wait = timeout
				continue
			}
			if curGen != gen && !resumedAt.IsZero() {
				if rem := timeout - time.Since(resumedAt); rem > 0 {
					wait = rem
					continue
				}
			}
			stopWait := func() bool {
				if progressed() {
					return true
				}
				newGen, paused, _ := fbSig.PauseState()
				return paused || newGen != curGen
			}
			if waitStuck(ctx, fbSig, size, timeout, timeout, stopWait, nil) {
				ops, bytes, dur := rd.stats()
				abort("no_ops", status.Errorf(codes.Aborted, "no ops in %s: ops=%d bytes=%d dur=%s %s", timeout, ops, bytes, dur, time.Since(started)))
				return
			}
			if ctx.Err() != nil {
				return
			}
			if newGen, paused, resumedAt := fbSig.PauseState(); paused || newGen != curGen {
				prevOps, prevBytes, _ = rd.stats()
				wait = timeout
				if !paused && !resumedAt.IsZero() {
					wait = max(timeout-time.Since(resumedAt), 0)
				}
				continue
			}
			slog.InfoContext(ctx, "slow progress, kept on shared link", "src", src, "timeout", timeout)
			prevOps, prevBytes, _ = rd.stats()
			wait = timeout
		}
	}()
	err := func() error {
		r, err := src.Open(ctx)
		if err != nil {
			return err
		}
		defer r.Close()
		rd.r = r
		w, err := ofs.createTempFile(callerCtx, dir, suffix, perm)
		if err != nil {
			return err
		}
		createdName = w.Name()
		wr.ctx = callerCtx
		wr.w = w
		// for standard-pd, Write IOPS per GiB is 1.5 and Throughput
		// per GiB (MiBps) is 0.12.
		// If it uses max IOPS, we can write at most 0.12*1024/1.5 =
		// 81.3KB per IOPS.
		// Use 96KB buffer to reduce IOPS.
		bufw := bufWriterPool.Get().(*bufio.Writer)
		bufw.Reset(&wr)
		n, err = io.Copy(bufw, &rd)
		if err != nil {
			err = fmt.Errorf("failed to call io.Copy, read %d bytes in %s: %w", n, time.Since(started), err)
		} else {
			err = bufw.Flush()
		}
		bufw.Reset(nil)
		bufWriterPool.Put(bufw)
		var cerr error
		CallSemaphore.Run(func() { cerr = w.Close() })
		if err == nil {
			err = cerr
		}
		return err
	}()
	// Caller cancellation must surface even on a successful copy, else
	// flushWrite renames/Chtimes after the caller gave up. A watchdog that
	// fired while the copy still completed is a success, not Aborted; only
	// surface its cause when io.Copy actually failed.
	switch {
	case callerCtx.Err() != nil:
		err = context.Cause(callerCtx)
	case err != nil && ctx.Err() != nil:
		err = context.Cause(ctx)
	}
	ofs.WriteDone(int(n), err)
	if dur := time.Since(started); dur > 1*time.Minute {
		name := createdName
		if name == "" {
			name = dir
		}
		args := []any{
			"read_ops_per_sec", rd.opsPerSec(),
			"read_bytes_per_sec", rd.bytesPerSec(),
			"write_ops_per_sec", wr.opsPerSec(),
			"write_bytes_per_sec", wr.bytesPerSec(),
		}
		if wr.waitDur > 0 {
			args = append(args, "write_wait", wr.waitDur)
		}
		logSlow(ctx, name, dur, err, args...)
	}
	if err != nil {
		if createdName != "" {
			CallSemaphore.Run(func() { _ = os.Remove(createdName) })
		}
		return "", err
	}
	return createdName, nil
}

// DigestFunction returns the content digest function used by this filesystem.
func (ofs *OSFS) DigestFunction() digest.Function {
	return ofs.digestFn
}

var xattrLGet = xattr.LGet

// FileDigestFromFS returns file's digest via xattr or cartfs GetDigest if possible.
func (ofs *OSFS) FileDigestFromFS(ctx context.Context, name string, size int64) (digest.Digest, error) {
	// The xattr caches a sha256 digest, so it is only valid when sha256 is the
	// active digest function. For any other function, recompute.
	if ofs.digestFn != digest.SHA256 {
		return digest.Digest{}, errors.ErrUnsupported
	}
	if ofs.digestXattrName != "" {
		d, err := xattrLGet(name, ofs.digestXattrName)
		ofs.OpsDone(err)
		if err == nil {
			if size < 0 {
				fi, err := os.Lstat(name)
				ofs.OpsDone(err)
				if err != nil {
					return digest.Digest{}, err
				}
				size = fi.Size()
			}
			return digest.Digest{
				Hash:      string(d),
				SizeBytes: size,
			}, nil
		}
	}
	if ofs.cartFS != nil {
		return ofs.cartFS.Digest(ctx, name)
	}
	if ofs.abfs != nil {
		return ofs.abfs.Digest(ctx, name)
	}
	return digest.Digest{}, errors.ErrUnsupported
}

// FileSource is a file source.
type FileSource struct {
	Fname string
	size  int64
	fs    *OSFS
}

// IsLocal indicates FileSource is local file source.
func (FileSource) IsLocal() {}

// Open opens the named file for reading.
func (fsc FileSource) Open(ctx context.Context) (io.ReadCloser, error) {
	r, err := openRead(fsc.Fname)
	return &file{ctx: ctx, file: r, started: time.Now(), fs: fsc.fs}, err
}

func (fsc FileSource) String() string {
	return fmt.Sprintf("file://%s", fsc.Fname)
}

// Size returns the file's content size, stat-ing the file if it is not already
// known. Used by git-framing digest functions, which need the size up front.
func (fsc FileSource) Size() (int64, error) {
	if fsc.size >= 0 {
		return fsc.size, nil
	}
	// Stat (not Lstat) so the reported size matches the bytes Open reads: for a
	// symlink to a file, Open follows the link and reads the target, and
	// git-framing digests enforce that the framed size equals the bytes read.
	fi, err := os.Stat(fsc.Fname)
	fsc.fs.OpsDone(err)
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// FileDigestFromFS returns file's digest via xattr or cartfs GetDigest if possible.
func (fsc FileSource) FileDigestFromFS(ctx context.Context) (digest.Digest, error) {
	return fsc.fs.FileDigestFromFS(ctx, fsc.Fname, fsc.size)
}

type file struct {
	ctx     context.Context
	file    *os.File
	started time.Time
	fs      *OSFS
	n       int
}

func (f *file) Read(buf []byte) (int, error) {
	n, err := f.file.Read(buf)
	f.n += n
	return n, err
}

func (f *file) Close() error {
	name := f.file.Name()
	err := f.file.Close()
	f.fs.ReadDone(f.n, err)
	if dur := time.Since(f.started); dur > 1*time.Minute {
		logSlow(f.ctx, name, dur, err)
	}
	return err
}
