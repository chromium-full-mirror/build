// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package sisolog provides Siso's log/slog-native logging backend with an
// async buffered local log sink (siso.INFO and stderr), context-propagated
// step metadata, and optional Cloud Logging or OTLP remote export.
package sisolog

import (
	"flag"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"sync/atomic"

	"cloud.google.com/go/logging"
)

// Standard log severity levels aligned with log/slog.
const (
	LevelDebug = slog.LevelDebug
	LevelInfo  = slog.LevelInfo
	LevelWarn  = slog.LevelWarn
	LevelError = slog.LevelError
	LevelFatal = slog.Level(12)
	LevelExit  = slog.Level(16)
)

// maxVerbosity is the largest V-level whose slog.Level fits in int32.
const maxVerbosity = int(int64(LevelDebug)-math.MinInt32) + 1

// Process-wide atomic logging filter and stderr routing configuration.
var (
	minLevel        atomic.Int32
	stderrThreshold atomic.Int32
	logToStderr     atomic.Bool
	alsoLogToStderr atomic.Bool
	logDir          atomic.Pointer[string]
)

func init() {
	minLevel.Store(int32(LevelInfo))
	stderrThreshold.Store(int32(LevelFatal))
	RegisterFlags(flag.CommandLine)
	InstallDefault()
	DefaultGRPCLogger()
}

// RegisterFlags registers sisolog's command-line flags on fs, skipping any
// flag name that is already registered.
func RegisterFlags(fs *flag.FlagSet) {
	register := func(name string, v flag.Value, usage string) {
		if fs.Lookup(name) == nil {
			fs.Var(v, name, usage)
		}
	}
	register("log_dir", &stringAtomicFlag{v: &logDir}, "if non-empty, write log files in this directory")
	register("log_level", &levelFlag{v: &minLevel, lower: true}, "minimum log severity level: debug, info, warn, error, fatal")
	register("v", &verbosityFlag{v: &minLevel}, "log level for verbose V logs (setting >= 1 enables debug level)")
	register("logtostderr", &boolAtomicFlag{v: &logToStderr}, "log to standard error instead of files")
	register("alsologtostderr", &boolAtomicFlag{v: &alsoLogToStderr}, "log to standard error as well as files")
	register("stderrthreshold", &levelFlag{v: &stderrThreshold}, "logs at or above this threshold go to stderr: debug, info, warn, error, fatal")
}

// Enabled reports whether records at level will be logged.
func Enabled(level slog.Level) bool {
	return level >= slog.Level(minLevel.Load())
}

// V reports whether verbose logging at level is enabled.
func V(level int) bool {
	return Enabled(levelV(level))
}

// SetLogToStderr controls whether local logs are sent to stderr instead of
// the local log file.
func SetLogToStderr(v bool) {
	logToStderr.Store(v)
}

// LogToStderr reports whether local logs go to stderr instead of a file.
func LogToStderr() bool {
	return logToStderr.Load()
}

// SetLogDir sets the configured top-level log directory.
func SetLogDir(dir string) {
	if dir == "" {
		logDir.Store(nil)
		return
	}
	logDir.Store(&dir)
}

// LogDir returns the configured top-level -log_dir directory, if any.
func LogDir() string {
	if p := logDir.Load(); p != nil {
		return *p
	}
	return ""
}

// levelV maps a numeric verbosity level n to a slog.Level. Non-positive values
// map to LevelInfo; n >= 1 maps monotonically below LevelDebug and saturates at
// math.MinInt32 so extreme values cannot overflow int32.
func levelV(n int) slog.Level {
	if n <= 0 {
		return LevelInfo
	}
	if n >= maxVerbosity {
		return slog.Level(math.MinInt32)
	}
	return LevelDebug - slog.Level(n-1)
}

// clampLevelInt32 clamps level to the int32 range stored in atomic.Int32.
func clampLevelInt32(level slog.Level) int32 {
	return int32(min(max(level, math.MinInt32), math.MaxInt32))
}

// SyncGlogFlags copies explicitly set glog flags from flag.CommandLine into
// sisolog when github.com/golang/glog registered those flags first.
// This temporary bridge is removed once github.com/golang/glog is dropped.
func SyncGlogFlags() {
	syncGlogFlagsFrom(flag.CommandLine)
}

// syncGlogFlagsFrom copies explicitly set non-sisolog logging flags from fs
// into sisolog's global configuration.
func syncGlogFlagsFrom(fs *flag.FlagSet) {
	// Check whether -log_level or -stderrthreshold was explicitly set.
	logLevelSet := false
	stderrThresholdSet := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "log_level":
			logLevelSet = true
		case "stderrthreshold":
			stderrThresholdSet = true
		}
	})

	// Mirror only explicitly provided glog-owned flags so glog's defaults
	// (such as -stderrthreshold=ERROR) do not override sisolog's defaults.
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "log_dir":
			if _, ok := f.Value.(*stringAtomicFlag); ok {
				return
			}
			// Clear glog's -log_dir after copying so remaining glog callers
			// cannot unlink and symlink over sisolog's siso.INFO file.
			if dir := f.Value.String(); dir != "" {
				SetLogDir(dir)
				_ = f.Value.Set("")
			}
		case "v":
			if _, ok := f.Value.(*verbosityFlag); ok || logLevelSet {
				return
			}
			if n, err := strconv.Atoi(f.Value.String()); err == nil {
				setVerbosity(n)
			}
		case "logtostderr":
			if _, ok := f.Value.(*boolAtomicFlag); ok {
				return
			}
			if b, err := strconv.ParseBool(f.Value.String()); err == nil {
				SetLogToStderr(b)
			}
		case "alsologtostderr":
			if _, ok := f.Value.(*boolAtomicFlag); ok {
				return
			}
			if b, err := strconv.ParseBool(f.Value.String()); err == nil {
				alsoLogToStderr.Store(b)
			}
		case "stderrthreshold":
			if _, ok := f.Value.(*levelFlag); ok {
				return
			}
			if lvl, err := parseLevel(f.Value.String()); err == nil {
				stderrThreshold.Store(clampLevelInt32(lvl))
			}
		}
	})

	// Keep glog's own stderrthreshold at FATAL when unset so remaining glog.Errorf
	// callers do not print to stderr before glog is removed.
	if !stderrThresholdSet {
		if f := fs.Lookup("stderrthreshold"); f != nil {
			if _, ok := f.Value.(*levelFlag); !ok {
				_ = f.Value.Set("FATAL")
			}
		}
	}
}

// parseLevel parses a case-insensitive log level string or glog numeric
// severity index ("0"=INFO through "3"=FATAL).
func parseLevel(s string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return LevelDebug, nil
	case "info", "0":
		return LevelInfo, nil
	case "warn", "warning", "1":
		return LevelWarn, nil
	case "error", "2":
		return LevelError, nil
	case "fatal", "critical", "emergency", "3":
		return LevelFatal, nil
	default:
		return LevelInfo, fmt.Errorf("unknown log level %q (want debug, info, warn, error, or fatal)", s)
	}
}

// setVerbosity sets the global V(level) verbosity threshold via minLevel.
// Values >= 1 set minLevel to levelV(level); values <= 0 reset debug/verbose
// levels back to LevelInfo while preserving stricter thresholds like LevelWarn.
func setVerbosity(level int) {
	setVerbosityOn(&minLevel, level)
}

// setVerbosityOn applies setVerbosity semantics to the atomic level dst.
func setVerbosityOn(dst *atomic.Int32, level int) {
	if level >= 1 {
		dst.Store(clampLevelInt32(levelV(level)))
		return
	}
	for {
		cur := dst.Load()
		if slog.Level(cur) >= LevelInfo || dst.CompareAndSwap(cur, int32(LevelInfo)) {
			return
		}
	}
}

// verbosity returns the current V-level verbosity derived from minLevel.
func verbosity() int {
	return verbosityFrom(slog.Level(minLevel.Load()))
}

// verbosityFrom converts a minimum slog.Level into its numeric V-level.
func verbosityFrom(cur slog.Level) int {
	if cur > LevelDebug {
		return 0
	}
	return int(LevelDebug-cur) + 1
}

// formatLevelName returns the uppercase severity label for l.
// Its first byte also serves as the single-character glog prefix (D/I/W/E/F).
func formatLevelName(l slog.Level) string {
	switch {
	case l >= LevelFatal:
		return "FATAL"
	case l >= LevelError:
		return "ERROR"
	case l >= LevelWarn:
		return "WARN"
	case l >= LevelInfo:
		return "INFO"
	default:
		return "DEBUG"
	}
}

// slogLevelToSeverity maps a slog.Level to a Cloud Logging Severity.
func slogLevelToSeverity(l slog.Level) logging.Severity {
	switch {
	case l >= LevelExit:
		return logging.Emergency
	case l >= LevelFatal:
		return logging.Critical
	case l >= LevelError:
		return logging.Error
	case l >= LevelWarn:
		return logging.Warning
	case l >= LevelInfo:
		return logging.Info
	default:
		return logging.Debug
	}
}

// levelFlag implements flag.Value for -log_level and -stderrthreshold. Holding
// a pointer to the backing atomic ensures flag.PrintDefaults displays non-zero
// defaults such as "(default info)" and "(default FATAL)".
type levelFlag struct {
	v     *atomic.Int32
	lower bool
}

// String returns the current level name, or "" on a zero-value levelFlag.
func (f *levelFlag) String() string {
	if f == nil || f.v == nil {
		return ""
	}
	s := formatLevelName(slog.Level(f.v.Load()))
	if f.lower {
		return strings.ToLower(s)
	}
	return s
}

// Set parses s and stores the resulting severity level atomically.
func (f *levelFlag) Set(s string) error {
	lvl, err := parseLevel(s)
	if err != nil {
		return err
	}
	f.v.Store(clampLevelInt32(lvl))
	return nil
}

// verbosityFlag implements flag.Value for -v. Holding a pointer to the backing
// atomic keeps flag.isZeroValue accurate after -v or -log_level is parsed.
type verbosityFlag struct {
	v *atomic.Int32
}

// String returns the current verbosity level as a decimal string, or "0" on a
// zero-value verbosityFlag.
func (f *verbosityFlag) String() string {
	if f == nil || f.v == nil {
		return "0"
	}
	return strconv.Itoa(verbosityFrom(slog.Level(f.v.Load())))
}

// Set parses s as an integer verbosity level and updates the backing level.
func (f *verbosityFlag) Set(s string) error {
	n, err := strconv.Atoi(s)
	if err != nil {
		return err
	}
	setVerbosityOn(f.v, n)
	return nil
}

// boolAtomicFlag implements flag.Value for boolean flags backed by atomic.Bool.
type boolAtomicFlag struct {
	v *atomic.Bool
}

// IsBoolFlag marks boolAtomicFlag as accepting bare -flag syntax.
func (*boolAtomicFlag) IsBoolFlag() bool { return true }

// String returns the current boolean value formatted as "true" or "false".
func (f *boolAtomicFlag) String() string {
	if f == nil || f.v == nil {
		return "false"
	}
	return strconv.FormatBool(f.v.Load())
}

// Set parses s as a boolean and stores it atomically.
func (f *boolAtomicFlag) Set(s string) error {
	b, err := strconv.ParseBool(s)
	if err != nil {
		return err
	}
	f.v.Store(b)
	return nil
}

// stringAtomicFlag implements flag.Value for string flags backed by an atomic pointer.
type stringAtomicFlag struct {
	v *atomic.Pointer[string]
}

// String returns the current flag value, or "" when unset.
func (f *stringAtomicFlag) String() string {
	if f == nil || f.v == nil {
		return ""
	}
	if p := f.v.Load(); p != nil {
		return *p
	}
	return ""
}

// Set stores s atomically.
func (f *stringAtomicFlag) Set(s string) error {
	if s == "" {
		f.v.Store(nil)
		return nil
	}
	f.v.Store(&s)
	return nil
}
