// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package log

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// ansiEscape matches the ANSI color escape sequences that PrettyHandler
// writes.
var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// stripANSI returns s without ANSI color escape sequences.
func stripANSI(s string) string {
	return ansiEscape.ReplaceAllString(s, "")
}

// recordTime is the fixed timestamp used by logged records in tests
// (formatted as "15:41" by PrettyHandler).
var recordTime = time.Date(2026, 1, 2, 15, 41, 5, 0, time.UTC)

// handle passes a record with recordTime, level, msg and attrs to h.
func handle(t *testing.T, h slog.Handler, level slog.Level, msg string, attrs ...slog.Attr) {
	t.Helper()
	r := slog.NewRecord(recordTime, level, msg, 0)
	r.AddAttrs(attrs...)
	if err := h.Handle(t.Context(), r); err != nil {
		t.Fatalf("Handle: %v", err)
	}
}

// TestPrettyHandler_Enabled checks that a handler is enabled at its minimum
// level and above, and that the minimum level defaults to Info.
func TestPrettyHandler_Enabled(t *testing.T) {
	for _, tc := range []struct {
		name  string
		opts  *slog.HandlerOptions
		level slog.Level
		want  bool
	}{
		{name: "default_at_debug", level: slog.LevelDebug, want: false},
		{name: "default_at_info", level: slog.LevelInfo, want: true},
		{name: "debug_at_debug", opts: &slog.HandlerOptions{Level: slog.LevelDebug}, level: slog.LevelDebug, want: true},
		{name: "error_at_warn", opts: &slog.HandlerOptions{Level: slog.LevelError}, level: slog.LevelWarn, want: false},
		{name: "error_at_error", opts: &slog.HandlerOptions{Level: slog.LevelError}, level: slog.LevelError, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := NewPrettyHandler(io.Discard, tc.opts)
			if got, want := h.Enabled(t.Context(), tc.level), tc.want; got != want {
				t.Errorf("Enabled(%v) = %t, want %t", tc.level, got, want)
			}
		})
	}
}

// TestPrettyHandler_FormatsLevels checks that a record's line shows the time,
// the level as a colored three-letter token, and the message.
func TestPrettyHandler_FormatsLevels(t *testing.T) {
	for _, tc := range []struct {
		name  string
		level slog.Level
		token string
		color string
	}{
		{name: "debug", level: slog.LevelDebug, token: "DBG", color: white},
		{name: "info", level: slog.LevelInfo, token: "INF", color: green},
		{name: "warn", level: slog.LevelWarn, token: "WRN", color: yellow},
		{name: "error", level: slog.LevelError, token: "ERR", color: red},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			handle(t, NewPrettyHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}), tc.level, "hi")
			if got, want := buf.String(), tc.color+tc.token+reset; !strings.Contains(got, want) {
				t.Errorf("output = %q, want it to contain %q", got, want)
			}
			if got, want := stripANSI(buf.String()), "15:41 "+tc.token+" hi\n"; got != want {
				t.Errorf("plain output = %q, want %q", got, want)
			}
		})
	}
}

// TestPrettyHandler_FormatsAttrs checks that a record's attributes follow the
// message as key=value pairs.
func TestPrettyHandler_FormatsAttrs(t *testing.T) {
	var buf bytes.Buffer
	handle(t, NewPrettyHandler(&buf, nil), slog.LevelInfo, "ready", slog.String("listen", ":8080"), slog.Int("pid", 37556))
	if got, want := stripANSI(buf.String()), "15:41 INF ready listen=:8080 pid=37556\n"; got != want {
		t.Errorf("plain output = %q, want %q", got, want)
	}
}

// TestPrettyHandler_ErrorAttrColored checks that the value of an attribute
// named "error" is red, so that it stands out.
func TestPrettyHandler_ErrorAttrColored(t *testing.T) {
	var buf bytes.Buffer
	handle(t, NewPrettyHandler(&buf, nil), slog.LevelInfo, "boom", slog.String("error", "kaboom"))
	if got, want := buf.String(), "="+red+"kaboom"+reset; !strings.Contains(got, want) {
		t.Errorf("output = %q, want it to contain %q", got, want)
	}
}

// TestPrettyHandler_WithAttrs checks that the attributes of WithAttrs appear
// in every record of the returned handler, and not in those of the original
// handler.
func TestPrettyHandler_WithAttrs(t *testing.T) {
	// Log two records with the derived handler.
	var buf bytes.Buffer
	base := NewPrettyHandler(&buf, nil)
	withAttrs := base.WithAttrs([]slog.Attr{slog.String("svc", "kajiya")})
	handle(t, withAttrs, slog.LevelInfo, "first")
	handle(t, withAttrs, slog.LevelInfo, "second")
	if got, want := stripANSI(buf.String()), "15:41 INF first svc=kajiya\n15:41 INF second svc=kajiya\n"; got != want {
		t.Errorf("derived handler's plain output = %q, want %q", got, want)
	}

	// Log a record with the original handler.
	buf.Reset()
	handle(t, base, slog.LevelInfo, "from base")
	if got, want := stripANSI(buf.String()), "15:41 INF from base\n"; got != want {
		t.Errorf("original handler's plain output = %q, want %q", got, want)
	}
}

// TestPrettyHandler_WithGroup_PrefixesKeys checks that WithGroup prefixes the
// keys of the returned handler's attributes with the group name.
func TestPrettyHandler_WithGroup_PrefixesKeys(t *testing.T) {
	var buf bytes.Buffer
	handle(t, NewPrettyHandler(&buf, nil).WithGroup("db"), slog.LevelInfo, "query ran", slog.String("query", "SELECT 1"))
	if got, want := stripANSI(buf.String()), "15:41 INF query ran db.query=SELECT 1\n"; got != want {
		t.Errorf("plain output = %q, want %q", got, want)
	}
}

// TestPrettyHandler_WithGroup_EmptyNameIsNoop checks that WithGroup with an
// empty name returns the handler itself, as slog.Handler requires.
func TestPrettyHandler_WithGroup_EmptyNameIsNoop(t *testing.T) {
	base := NewPrettyHandler(io.Discard, nil)
	if got, want := base.WithGroup(""), slog.Handler(base); got != want {
		t.Errorf("WithGroup(\"\") = %p, want %p", got, want)
	}
}

// TestPrettyHandler_ConcurrentWritesNotInterleaved checks that the lines of
// records that goroutines log concurrently come out whole.
func TestPrettyHandler_ConcurrentWritesNotInterleaved(t *testing.T) {
	// Log uniquely tagged records from several goroutines.
	var buf bytes.Buffer
	h := NewPrettyHandler(&buf, nil)
	const goroutines = 16
	const perGoroutine = 32
	var want []string
	var wg sync.WaitGroup
	for g := range goroutines {
		for i := range perGoroutine {
			want = append(want, fmt.Sprintf("15:41 INF g=%d i=%d g=%d i=%d", g, i, g, i))
		}
		wg.Go(func() {
			for i := range perGoroutine {
				r := slog.NewRecord(recordTime, slog.LevelInfo, fmt.Sprintf("g=%d i=%d", g, i), 0)
				r.AddAttrs(slog.Int("g", g), slog.Int("i", i))
				if err := h.Handle(t.Context(), r); err != nil {
					t.Errorf("Handle: %v", err)
					return
				}
			}
		})
	}
	wg.Wait()

	// Check that every record's line is whole, in any order.
	got := strings.Split(strings.TrimSuffix(stripANSI(buf.String()), "\n"), "\n")
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("plain output lines = %q, want %q", got, want)
	}
}
