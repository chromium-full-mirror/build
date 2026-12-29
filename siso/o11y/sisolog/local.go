// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package sisolog

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

// Tuning constants for the local async writer sink and line buffer pool.
const (
	localBufSize      = 256 * 1024
	localChanCap      = 8192
	ackPoolCap        = 64
	maxPendingRecords = 256
	maxPooledBufCap   = 64 * 1024
)

// Process-wide PID string bytes, pooled line buffers, and default local sink.
var (
	cachedPIDBytes = strconv.AppendInt(nil, int64(os.Getpid()), 10)
	local          = newLocalSink(os.Stderr)

	lineBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, 0, 256)
			return &b
		},
	}
)

// spinAck signals completion of a synchronous localSink command via an atomic
// flag when localSink's pre-allocated ack channel pool is exhausted.
type spinAck struct {
	err  error
	done atomic.Bool
}

// complete records err and marks the command finished.
func (a *spinAck) complete(err error) {
	a.err = err
	a.done.Store(true)
}

// wait yields until complete is called or done closes, and returns the
// recorded error.
func (a *spinAck) wait(done <-chan struct{}) error {
	for !a.done.Load() {
		select {
		case <-done:
			if a.done.Load() {
				return a.err
			}
			return nil
		default:
			runtime.Gosched()
		}
	}
	return a.err
}

// cmdAck signals completion of a synchronous localSink command. It borrows a
// pre-allocated buffered chan error from localSink.ackPool so waiting
// goroutines park cleanly without spinning, and falls back to spinAck only if
// the pool is exhausted. Pre-allocating the pool in newLocalSink keeps the
// channels outside testing/synctest bubbles, so callers inside synctest.Test
// can wait without cross-bubble panics or advancing fake time.
type cmdAck struct {
	ch   chan error
	spin *spinAck
}

// active reports whether a carries a completion signal.
func (a cmdAck) active() bool {
	return a.ch != nil || a.spin != nil
}

// complete delivers err to the waiting caller.
func (a cmdAck) complete(err error) {
	if a.ch != nil {
		a.ch <- err
		return
	}
	a.spin.complete(err)
}

// wait blocks until complete is called or done closes, returns any pooled
// channel to pool when completed, and returns the recorded error.
func (a cmdAck) wait(pool chan chan error, done <-chan struct{}) error {
	if a.ch != nil {
		select {
		case err := <-a.ch:
			pool <- a.ch
			return err
		case <-done:
			select {
			case err := <-a.ch:
				pool <- a.ch
				return err
			default:
				return nil
			}
		}
	}
	return a.spin.wait(done)
}

// release returns an unused pooled ack channel to pool.
func (a cmdAck) release(pool chan chan error) {
	if a.ch != nil {
		pool <- a.ch
	}
}

// writeCmd carries either a hot-path formatted line write (fn == nil) or a
// synchronous control callback executed on localSink's writer goroutine.
// When fn == nil and ack.active(), the writer flushes s.bw and signals ack.
type writeCmd struct {
	buf          *[]byte
	toFile       bool
	toStderr     bool
	errFallback  bool
	openFileOnly bool
	fn           func(*localSink) error
	ack          cmdAck
}

// pendingRecord holds an early startup line buffered before a local log file
// is opened, along with whether it should fall back to stderr on close if no
// file is ever opened.
type pendingRecord struct {
	data        []byte
	errFallback bool
}

// localSink owns the local diagnostic log file (siso.INFO), stderr writer, and
// startup pending buffer from a single background goroutine.
type localSink struct {
	ch       chan writeCmd
	ackPool  chan chan error
	stopping chan struct{}
	done     chan struct{}
	file     *os.File
	bw       *bufio.Writer
	stderr   io.Writer
	pending  []pendingRecord
	hadFile  bool
	dirty    bool
	stopped  bool
	stopOnce sync.Once
	stopErr  error
}

// newLocalSink starts a background writer goroutine writing stderr lines to
// stderr until stopped.
func newLocalSink(stderr io.Writer) *localSink {
	ackPool := make(chan chan error, ackPoolCap)
	for range ackPoolCap {
		ackPool <- make(chan error, 1)
	}
	s := &localSink{
		ch:       make(chan writeCmd, localChanCap),
		ackPool:  ackPool,
		stopping: make(chan struct{}),
		done:     make(chan struct{}),
		stderr:   stderr,
	}
	go s.run()
	return s
}

// acquireAck borrows a pre-allocated buffered channel from s.ackPool, falling
// back to a spinAck if all pooled channels are currently in use.
func (s *localSink) acquireAck() cmdAck {
	select {
	case ch := <-s.ackPool:
		return cmdAck{ch: ch}
	default:
		return cmdAck{spin: &spinAck{}}
	}
}

// run processes commands in strict FIFO order and greedily coalesces queued
// writes before flushing the 256 KiB bufio.Writer during idle gaps.
func (s *localSink) run() {
	defer func() {
		// Signal callers to stop sending first so the drain loop below cannot
		// livelock under sustained concurrent writes, then release queued cmds
		// before closing s.done.
		close(s.stopping)
		for {
			select {
			case cmd := <-s.ch:
				if cmd.buf != nil {
					putLineBuf(cmd.buf)
				}
				if cmd.ack.active() {
					cmd.ack.complete(nil)
				}
			default:
				close(s.done)
				return
			}
		}
	}()

	for cmd := range s.ch {
		s.handleCmd(cmd)
		if s.stopped {
			return
		}

		// Greedily drain already-queued commands so write bursts coalesce
		// into large buffered syscalls before flushing to the OS.
	drain:
		for {
			select {
			case next := <-s.ch:
				s.handleCmd(next)
				if s.stopped {
					return
				}
			default:
				break drain
			}
		}

		if s.dirty && s.bw != nil {
			_ = s.bw.Flush()
			s.dirty = false
		}
	}
}

// handleCmd executes one write or control command on the writer goroutine.
func (s *localSink) handleCmd(cmd writeCmd) {
	if cmd.fn != nil {
		cmd.ack.complete(cmd.fn(s))
		return
	}

	// Route the formatted line to the log file (or startup buffer) and/or stderr.
	data := *cmd.buf
	writeStderr := cmd.toStderr
	if cmd.toFile {
		if s.bw != nil {
			_, _ = s.bw.Write(data)
			s.dirty = true
		} else if !cmd.openFileOnly && !s.hadFile && len(s.pending) < maxPendingRecords {
			// Retain early startup messages until SetLocalLogFile opens siso.INFO.
			s.pending = append(s.pending, pendingRecord{
				data:        bytes.Clone(data),
				errFallback: cmd.errFallback,
			})
		} else if cmd.errFallback {
			// Fall back to stderr for Error+ records logged after the local file closed
			// or after the startup pending buffer fills.
			writeStderr = true
		}
	}
	if writeStderr && s.stderr != nil {
		_, _ = s.stderr.Write(data)
	}
	putLineBuf(cmd.buf)

	if cmd.ack.active() {
		var err error
		if s.bw != nil {
			err = s.bw.Flush()
			s.dirty = false
		}
		cmd.ack.complete(err)
	}
}

// flushPendingErrorsToStderr echoes any buffered startup Error+ records to
// s.stderr and clears s.pending when no local log file was ever opened.
// Must be called on the writer goroutine.
func (s *localSink) flushPendingErrorsToStderr() {
	if s.hadFile || len(s.pending) == 0 {
		return
	}
	if s.stderr != nil {
		for _, p := range s.pending {
			if p.errFallback {
				_, _ = s.stderr.Write(p.data)
			}
		}
	}
	s.pending = nil
}

// flushAndCloseFile flushes and closes s.file (if open) on the writer goroutine.
// If no local log file was ever opened, any buffered Error+ records are echoed
// to s.stderr before discarding the startup buffer.
func (s *localSink) flushAndCloseFile() error {
	if s.file == nil {
		s.flushPendingErrorsToStderr()
		return nil
	}
	var ferr error
	if s.bw != nil {
		ferr = s.bw.Flush()
	}
	cerr := s.file.Close()
	s.file = nil
	s.bw = nil
	s.dirty = false
	return errors.Join(ferr, cerr)
}

// isStopping reports whether the sink has started shutting down.
func (s *localSink) isStopping() bool {
	select {
	case <-s.stopping:
		return true
	default:
		return false
	}
}

// do executes fn synchronously on the writer goroutine in strict FIFO order.
func (s *localSink) do(fn func(*localSink) error) error {
	if s.isStopping() {
		return nil
	}
	ack := s.acquireAck()
	select {
	case s.ch <- writeCmd{fn: fn, ack: ack}:
	case <-s.stopping:
		ack.release(s.ackPool)
		return nil
	}
	return ack.wait(s.ackPool, s.done)
}

// enqueue sends a formatted line buffer to the background writer goroutine.
// When syncFlush is true, it waits until the line is flushed to the OS.
func (s *localSink) enqueue(bp *[]byte, level slog.Level, syncFlush bool) {
	lts := logToStderr.Load()
	toStderr := lts || alsoLogToStderr.Load() || level >= slog.Level(stderrThreshold.Load())
	s.enqueueCmd(writeCmd{
		buf:         bp,
		toFile:      !lts,
		toStderr:    toStderr,
		errFallback: !lts && !toStderr && level >= levelError,
	}, syncFlush)
}

// enqueueOpenFileOnly sends a formatted line buffer solely to an already-open
// local log file, skipping stderr, error fallback, and startup buffering.
func (s *localSink) enqueueOpenFileOnly(bp *[]byte, syncFlush bool) {
	s.enqueueCmd(writeCmd{
		buf:          bp,
		toFile:       true,
		openFileOnly: true,
	}, syncFlush)
}

// enqueueCmd pushes a formatted line command onto s.ch and optionally waits for
// the writer goroutine to flush and acknowledge it.
func (s *localSink) enqueueCmd(cmd writeCmd, syncFlush bool) {
	if s.isStopping() {
		putLineBuf(cmd.buf)
		return
	}
	if syncFlush {
		cmd.ack = s.acquireAck()
	}

	// Fast path: non-blocking send avoids runtime.selectgo locking s.stopping on
	// every log line while s.ch has capacity.
	select {
	case s.ch <- cmd:
	default:
		select {
		case s.ch <- cmd:
		case <-s.stopping:
			putLineBuf(cmd.buf)
			cmd.ack.release(s.ackPool)
			return
		}
	}
	if cmd.ack.active() {
		_ = cmd.ack.wait(s.ackPool, s.done)
	}
}

// setOpenFile installs an already-open file for local logging, drains buffered
// startup lines into it, and returns an idempotent closer for that handle.
// On error, f is closed before returning while preserving s.pending and s.hadFile.
func (s *localSink) setOpenFile(f *os.File) (func() error, error) {
	bw := bufio.NewWriterSize(f, localBufSize)
	installed := false
	if drainErr := s.do(func(s *localSink) error {
		// Flush startup pending lines into bw before committing s.file/s.hadFile
		// so a flush error (e.g. ENOSPC) preserves s.pending for fallback callers.
		if len(s.pending) > 0 {
			for _, p := range s.pending {
				if _, err := bw.Write(p.data); err != nil {
					return err
				}
			}
			if err := bw.Flush(); err != nil {
				return err
			}
		}
		_ = s.flushAndCloseFile()
		s.file, s.bw, s.hadFile = f, bw, true
		s.pending = nil
		installed = true
		return nil
	}); drainErr != nil {
		if !installed {
			_ = f.Close()
		}
		return nil, drainErr
	}
	if !installed {
		_ = f.Close()
		return nil, errors.New("sisolog: local sink stopped")
	}

	var closeOnce sync.Once
	var closeErr error
	return func() error {
		closeOnce.Do(func() {
			closeErr = s.do(func(s *localSink) error {
				if s.file != f {
					return nil
				}
				return s.flushAndCloseFile()
			})
		})
		return closeErr
	}, nil
}

// setFile opens path for local logging, drains buffered startup lines into it,
// and returns an idempotent closer for that specific file handle.
func (s *localSink) setFile(path string) (func() error, error) {
	if s.isStopping() {
		return nil, errors.New("sisolog: local sink stopped")
	}
	// Flush and close the active file first if reopening the same path so
	// os.Create does not truncate a file with unflushed buffered bytes or hold
	// two handles to the same path on Windows.
	if targetInfo, err := os.Stat(path); err == nil {
		_ = s.do(func(s *localSink) error {
			if s.file == nil {
				return nil
			}
			if curInfo, serr := s.file.Stat(); serr == nil && os.SameFile(curInfo, targetInfo) {
				return s.flushAndCloseFile()
			}
			return nil
		})
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	return s.setOpenFile(f)
}

// createTempFile creates a unique log file matching pattern in dir with mode
// 0644 on POSIX and installs the open handle directly without closing and
// reopening the path.
func (s *localSink) createTempFile(dir, pattern string) (string, func() error, error) {
	if s.isStopping() {
		return "", nil, errors.New("sisolog: local sink stopped")
	}
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", nil, err
	}
	logPath := f.Name()
	// os.CreateTemp uses mode 0600; match legacy glog and SetLocalLogFile (0644)
	// so log collectors and shared build log dirs can read the file.
	if runtime.GOOS != "windows" {
		if err := f.Chmod(0644); err != nil {
			_ = f.Close()
			_ = os.Remove(logPath)
			return "", nil, err
		}
	}
	closeLog, err := s.setOpenFile(f)
	if err != nil {
		_ = os.Remove(logPath)
		return "", nil, err
	}
	return logPath, closeLog, nil
}

// flush blocks until all previously enqueued records are written and flushed.
func (s *localSink) flush() {
	_ = s.do(func(s *localSink) error {
		if s.bw == nil {
			return nil
		}
		s.dirty = false
		return s.bw.Flush()
	})
}

// flushForExit flushes all queued records to the open local log file without
// closing it, or echoes buffered startup Error+ records to stderr when no local
// log file was ever opened.
func (s *localSink) flushForExit() {
	_ = s.do(func(s *localSink) error {
		if s.file == nil {
			s.flushPendingErrorsToStderr()
			return nil
		}
		if s.bw == nil {
			return nil
		}
		s.dirty = false
		return s.bw.Flush()
	})
}

// closeFile flushes all queued records and closes the currently open file, if any.
func (s *localSink) closeFile() error {
	return s.do((*localSink).flushAndCloseFile)
}

// setStderr replaces the sink's stderr destination in FIFO order (for tests).
func (s *localSink) setStderr(w io.Writer) {
	_ = s.do(func(s *localSink) error {
		s.stderr = w
		return nil
	})
}

// writeFatalStackSync writes a fatal stack trace once to the active local log
// file (when not in logtostderr mode, flushing immediately) and once to stderr
// in strict FIFO order after prior log lines.
func (s *localSink) writeFatalStackSync(data []byte) {
	if len(data) == 0 {
		return
	}
	toFile := !logToStderr.Load()
	_ = s.do(func(s *localSink) error {
		if toFile && s.bw != nil {
			_, _ = s.bw.Write(data)
			_ = s.bw.Flush()
			s.dirty = false
		}
		if s.stderr != nil {
			_, _ = s.stderr.Write(data)
		}
		return nil
	})
}

// stop flushes, closes any open file, and waits until the background goroutine
// exits. It is safe to call multiple times.
func (s *localSink) stop() error {
	s.stopOnce.Do(func() {
		s.stopErr = s.do(func(s *localSink) error {
			s.stopped = true
			return s.flushAndCloseFile()
		})
		<-s.done
	})
	return s.stopErr
}

// SetLocalLogFile opens path as the local diagnostic log file (e.g. siso.INFO)
// and drains any early startup logs into it. The returned function flushes and
// closes that file.
func SetLocalLogFile(path string) (func() error, error) {
	return local.setFile(path)
}

// CreateLocalLogFile creates a unique local log file matching pattern in dir
// via os.CreateTemp (with mode 0644 on POSIX) and installs the open handle
// directly without closing and reopening the path.
func CreateLocalLogFile(dir, pattern string) (string, func() error, error) {
	return local.createTempFile(dir, pattern)
}

// Flush waits until all queued local log records are flushed to disk and stderr.
func Flush() {
	local.flush()
}

// Close flushes all queued local log records and closes the active local log
// file, if any.
func Close() error {
	return local.closeFile()
}

// getLineBuf borrows a reset byte slice buffer from lineBufPool.
func getLineBuf() *[]byte {
	bp := lineBufPool.Get().(*[]byte)
	*bp = (*bp)[:0]
	return bp
}

// putLineBuf returns bp to lineBufPool unless its capacity exceeds 64 KiB.
func putLineBuf(bp *[]byte) {
	if cap(*bp) <= maxPooledBufCap {
		*bp = (*bp)[:0]
		lineBufPool.Put(bp)
	}
}

// appendHeader appends the compact glog-like line header to buf:
// <L><MMDD> <HH>:<MM>:<SS>.<uuuuuu> <pid> <file>:<line>] [stepID ]
func appendHeader(buf []byte, ts time.Time, level slog.Level, src cachedSource, stepID string) []byte {
	if ts.IsZero() {
		ts = time.Now()
	}

	// Format severity prefix, date/time, PID, and source file:line.
	_, month, day := ts.Date()
	hour, min, sec := ts.Clock()
	usec := ts.Nanosecond() / 1000
	buf = append(buf, formatLevelName(level)[0],
		byte('0'+month/10), byte('0'+month%10),
		byte('0'+day/10), byte('0'+day%10), ' ',
		byte('0'+hour/10), byte('0'+hour%10), ':',
		byte('0'+min/10), byte('0'+min%10), ':',
		byte('0'+sec/10), byte('0'+sec%10), '.',
		byte('0'+usec/100000%10), byte('0'+usec/10000%10),
		byte('0'+usec/1000%10), byte('0'+usec/100%10),
		byte('0'+usec/10%10), byte('0'+usec%10), ' ',
	)
	buf = append(buf, cachedPIDBytes...)
	buf = append(buf, ' ')
	buf = append(buf, cmp.Or(src.short, "?:0")...)
	buf = append(buf, "] "...)

	// Prepend optional step identifier before the message body.
	if stepID != "" {
		buf = append(buf, stepID...)
		buf = append(buf, ' ')
	}
	return buf
}

// trimTrailingNewlines strips trailing CR and LF bytes from s without allocating.
func trimTrailingNewlines(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}

// appendPlainLine formats a plain message and structured attributes without
// timestamp or file prefix for WithWriter outputs.
func appendPlainLine(buf []byte, msg string, preAttrs []slog.Attr, groupPrefix string, r slog.Record) []byte {
	start := len(buf)
	trimmed := trimTrailingNewlines(msg)
	buf = append(buf, trimmed...)
	for _, a := range preAttrs {
		buf = appendAttr(buf, "", a)
	}
	if r.NumAttrs() > 0 {
		r.Attrs(func(a slog.Attr) bool {
			buf = appendAttr(buf, groupPrefix, a)
			return true
		})
	}
	// Avoid a leading space before the first attribute when msg was empty or
	// contained only trailing newlines.
	if len(trimmed) == 0 && len(buf) > start && buf[start] == ' ' {
		copy(buf[start:], buf[start+1:])
		buf = buf[:len(buf)-1]
	}
	return append(buf, '\n')
}

// appendAttr appends a single resolved slog.Attr (or flattened group) in
// key=value format to buf.
func appendAttr(buf []byte, prefix string, a slog.Attr) []byte {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return buf
	}

	// Flatten nested groups into dot-separated keys, omitting empty groups.
	if a.Value.Kind() == slog.KindGroup {
		attrs := a.Value.Group()
		if len(attrs) == 0 {
			return buf
		}
		nextPrefix := prefix
		if a.Key != "" {
			if nextPrefix != "" {
				nextPrefix += "." + a.Key
			} else {
				nextPrefix = a.Key
			}
		}
		for _, ga := range attrs {
			buf = appendAttr(buf, nextPrefix, ga)
		}
		return buf
	}

	// Append " [prefix.]key=value" using fast type-specific formatters.
	buf = append(buf, ' ')
	buf = appendAttrKey(buf, prefix, a.Key)
	buf = append(buf, '=')
	switch a.Value.Kind() {
	case slog.KindString:
		return appendStringValue(buf, a.Value.String())
	case slog.KindInt64:
		return strconv.AppendInt(buf, a.Value.Int64(), 10)
	case slog.KindUint64:
		return strconv.AppendUint(buf, a.Value.Uint64(), 10)
	case slog.KindFloat64:
		return strconv.AppendFloat(buf, a.Value.Float64(), 'g', -1, 64)
	case slog.KindBool:
		return strconv.AppendBool(buf, a.Value.Bool())
	case slog.KindDuration:
		return append(buf, a.Value.Duration().String()...)
	case slog.KindTime:
		return a.Value.Time().AppendFormat(buf, time.RFC3339Nano)
	case slog.KindAny:
		v := a.Value.Any()
		if v == nil {
			return append(buf, "<nil>"...)
		}
		var scratch [64]byte
		return appendBytesValue(buf, fmt.Append(scratch[:0], v))
	default:
		return appendStringValue(buf, a.Value.String())
	}
}

// appendAttrKey appends [prefix.]key to buf, Go-quoting if empty or containing
// characters that require quoting.
func appendAttrKey(buf []byte, prefix, key string) []byte {
	if prefix == "" {
		return appendStringValue(buf, key)
	}
	if needsQuoting(prefix) || needsQuoting(key) {
		return strconv.AppendQuote(buf, prefix+"."+key)
	}
	buf = append(buf, prefix...)
	buf = append(buf, '.')
	return append(buf, key...)
}

// needsQuoting reports whether s requires Go quoting in key=value text output,
// matching Go stdlib slog.TextHandler's ASCII fast path and UTF-8 checks.
func needsQuoting(s string) bool {
	if len(s) == 0 {
		return true
	}
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b <= ' ' || b == '"' || b == '=' || b == 0x7f {
				return true
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError || unicode.IsSpace(r) || !unicode.IsPrint(r) {
			return true
		}
		i += size
	}
	return false
}

// needsQuotingBytes reports whether b requires Go quoting in key=value output.
func needsQuotingBytes(b []byte) bool {
	if len(b) == 0 {
		return true
	}
	for i := 0; i < len(b); {
		c := b[i]
		if c < utf8.RuneSelf {
			if c <= ' ' || c == '"' || c == '=' || c == 0x7f {
				return true
			}
			i++
			continue
		}
		r, size := utf8.DecodeRune(b[i:])
		if r == utf8.RuneError || unicode.IsSpace(r) || !unicode.IsPrint(r) {
			return true
		}
		i += size
	}
	return false
}

// appendStringValue appends s verbatim or Go-quoted if it requires quoting.
func appendStringValue(buf []byte, s string) []byte {
	if needsQuoting(s) {
		return strconv.AppendQuote(buf, s)
	}
	return append(buf, s...)
}

// appendBytesValue appends b verbatim or Go-quoted if it requires quoting.
func appendBytesValue(buf []byte, b []byte) []byte {
	if needsQuotingBytes(b) {
		return strconv.AppendQuote(buf, string(b))
	}
	return append(buf, b...)
}
