// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package scandeps

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go.chromium.org/build/siso/o11y/trace"
)

// CPPScan scans C preprocessor directives for #include/#define in buf.
func CPPScan(ctx context.Context, fname string, buf []byte) ([]string, map[string][]string, error) {
	ctx, span := trace.NewSpan(ctx, "cppScan")
	defer span.Close(nil)

	started := time.Now()
	v1 := slog.Default().Enabled(ctx, slog.LevelDebug)
	v2 := v1 && slog.Default().Enabled(ctx, slog.LevelDebug-1)
	v3 := v2 && slog.Default().Enabled(ctx, slog.LevelDebug-2)

	var includes []string
	defines := make(map[string][]string)
	for len(buf) > 0 {
		// start of line
		buf = bytes.TrimSpace(buf)
		if len(buf) == 0 {
			break
		}
		var line []byte
		i := bytes.IndexByte(buf, '\n')
		if i < 0 {
			line = buf
			buf = nil
		} else {
			line = buf[:i]
			buf = buf[i+1:]
		}
		lineStart := line
		if len(line) == 0 {
			continue
		}
		if line[0] != '#' {
			// not directive line
			if v3 {
				slog.LogAttrs(ctx, slog.LevelDebug-2, "skip non-directive line",
					slog.String("line", string(line)))
			}
			continue
		}
		// skip #
		line = line[1:]
		line = bytes.TrimSpace(line)

		switch {
		case bytes.HasPrefix(line, []byte("include")):
			line = bytes.TrimPrefix(line, []byte("include"))
			if len(line) == 0 {
				if v2 {
					slog.LogAttrs(ctx, slog.LevelDebug-1, "skip directive",
						slog.String("line", string(lineStart)))
				}
				continue
			}
			// for #include_next
			line = bytes.TrimPrefix(line, []byte("_next"))
			if len(line) == 0 {
				if v2 {
					slog.LogAttrs(ctx, slog.LevelDebug-1, "skip directive",
						slog.String("line", string(lineStart)))
				}
				continue
			}
			switch line[0] {
			case ' ', '\t', '"', '<':
			default:
				if v2 {
					slog.LogAttrs(ctx, slog.LevelDebug-1, "skip directive",
						slog.String("line", string(lineStart)))
				}
				continue
			}

		case bytes.HasPrefix(line, []byte("import")):
			line = bytes.TrimPrefix(line, []byte("import"))
			if len(line) == 0 {
				if v2 {
					slog.LogAttrs(ctx, slog.LevelDebug-1, "skip directive",
						slog.String("line", string(lineStart)))
				}
				continue
			}
			switch line[0] {
			case ' ', '\t', '"', '<':
			default:
				if v2 {
					slog.LogAttrs(ctx, slog.LevelDebug-1, "skip directive",
						slog.String("line", string(lineStart)))
				}
				continue
			}

		case bytes.HasPrefix(line, []byte("define")):
			line = bytes.TrimPrefix(line, []byte("define"))
			if len(line) == 0 {
				if v2 {
					slog.LogAttrs(ctx, slog.LevelDebug-1, "skip directive",
						slog.String("line", string(lineStart)))
				}
				continue
			}
			switch line[0] {
			case ' ', '\t':
			default:
				// not '#define '
				if v2 {
					slog.LogAttrs(ctx, slog.LevelDebug-1, "skip directive",
						slog.String("line", string(lineStart)))
				}
				continue
			}
			line = bytes.TrimSpace(line)
			addDefineWithDebug(ctx, defines, line, v1, v2)
			continue
		default:
			// ignore other directives
			if v3 {
				slog.LogAttrs(ctx, slog.LevelDebug-2, "skip directive",
					slog.String("line", string(lineStart)))
			}
			continue
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			// no path for #include?
			if v2 {
				slog.LogAttrs(ctx, slog.LevelDebug-1, "skip directive",
					slog.String("line", string(lineStart)))
			}
			continue
		}
		includes = addIncludeWithDebug(ctx, includes, line, v1)
	}
	dur := time.Since(started)
	if dur > time.Second {
		slog.InfoContext(ctx, "slow cppScan", "path", fname, "elapsed", dur)
	}
	return includes, defines, nil
}

// errUnsupportedMacro is error when it detects unsupported macro, such as func macro.
var errUnsupportedMacro = errors.New("unsupported macro")

func cppExpandMacros(ctx context.Context, paths []string, incname string, macros map[string][]string) ([]string, error) {
	return cppExpandMacrosWithDebug(ctx, paths, incname, macros, slog.Default().Enabled(ctx, slog.LevelDebug))
}

// cppExpandMacrosWithDebug expands incname using macros, reusing a prechecked
// debug flag to avoid per-include slog.Enabled checks in hot scan loops.
func cppExpandMacrosWithDebug(ctx context.Context, paths []string, incname string, macros map[string][]string, debug bool) ([]string, error) {
	if incname == "" {
		return nil, nil
	}
	if strings.Contains(incname, "(") {
		return nil, fmt.Errorf("func macro %q: %w", incname, errUnsupportedMacro)
	}
	if !isMacro(incname) {
		// literal includes
		return append(paths, incname), nil
	}
	values, ok := macros[incname]
	if !ok {
		if debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "missing macro", slog.String("macro", incname))
		}
		return paths, nil
	}
	// TODO: it would be ok to fail to expand some variant,
	// e.g. TestScanDeps_SelfIncludeInCommentAndMacroInclude
	// but error if it fail to expand all variants.
	var retErr error
	for _, v := range values {
		var err error
		paths, err = cppExpandMacrosWithDebug(ctx, paths, v, macros, debug)
		if err != nil {
			retErr = err
		}
	}
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "expand macro",
			slog.String("macro", incname),
			slog.Any("paths", paths))
	}
	return paths, retErr
}

func addInclude(ctx context.Context, paths []string, incpath []byte) []string {
	return addIncludeWithDebug(ctx, paths, incpath, slog.Default().Enabled(ctx, slog.LevelDebug))
}

// addIncludeWithDebug parses an include directive argument using a prechecked
// debug flag to avoid per-line slog.Enabled calls during CPPScan.
func addIncludeWithDebug(ctx context.Context, paths []string, incpath []byte, debug bool) []string {
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "addInclude", slog.String("incpath", string(incpath)))
	}
	delim := string(incpath[0])
	switch delim {
	case `"`:
	case `<`:
		delim = ">"
	default:
		delim = " \t"
	}
	i := bytes.IndexAny(incpath[1:], delim)
	if i < 0 {
		if delim == ">" || delim == `"` {
			// unclosed path?
			if debug {
				slog.LogAttrs(ctx, slog.LevelDebug, "unclosed include path", slog.String("incpath", string(incpath)))
			}
			return paths
		}
		// otherwise, use rest of line as token.
	} else if delim == `"` || delim == ">" {
		incpath = incpath[:i+2] // include delim both side.
	} else {
		incpath = incpath[:i+1]
	}
	if incpath[0] != '"' && incpath[0] != '<' && (incpath[0] < 'A' || incpath[0] > 'Z') {
		// not <>, "", nor upper macros?
		return paths
	}
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "include", slog.String("incpath", string(incpath)))
	}
	return append(paths, strings.Clone(string(incpath)))
}

func addDefine(ctx context.Context, defines map[string][]string, line []byte) {
	v1 := slog.Default().Enabled(ctx, slog.LevelDebug)
	v2 := v1 && slog.Default().Enabled(ctx, slog.LevelDebug-1)
	addDefineWithDebug(ctx, defines, line, v1, v2)
}

// addDefineWithDebug parses a #define directive line using prechecked debug
// flags to avoid per-line slog.Enabled calls during CPPScan.
func addDefineWithDebug(ctx context.Context, defines map[string][]string, line []byte, v1, v2 bool) {
	// line
	//  MACRO "path.h"
	//  MACRO <path.h>
	i := bytes.IndexAny(line, " \t")
	if i < 0 {
		// no macro name
		if v1 {
			slog.LogAttrs(ctx, slog.LevelDebug, "no macro name", slog.String("line", string(line)))
		}
		return
	}
	macro := strings.Clone(string(line[:i]))
	if strings.Contains(macro, "(") {
		if v1 {
			slog.LogAttrs(ctx, slog.LevelDebug, "ignore func macro", slog.String("macro", macro))
		}
		return
	}
	line = bytes.TrimSpace(line[i+1:])
	if len(line) == 0 {
		if v1 {
			slog.LogAttrs(ctx, slog.LevelDebug, "no macro value", slog.String("macro", macro))
		}
		return
	}
	switch line[0] {
	case '<', '"':
		delim := line[0]
		if delim == '<' {
			delim = '>'
		}
		i = bytes.IndexByte(line[1:], delim)
		if i < 0 {
			// unclosed path?
			if v1 {
				slog.LogAttrs(ctx, slog.LevelDebug, "unclosed path for macro",
					slog.String("macro", macro),
					slog.String("line", string(line)))
			}
			return
		}
		value := strings.Clone(string(line[:i+2])) // include delim at both side
		defines[macro] = append(defines[macro], value)
	default:
		// not "path.h" or <path.h>
		// support only one token
		// e.g.
		//  #define FT_DRIVER_H <freetype/ftdriver.h>
		//  #define FT_AUTHHINTER_H FT_DRIVER_H
		//
		// support only capital letter token.
		value := line
		i = bytes.IndexAny(value, " \t")
		if i >= 0 {
			// TODO: if "FOO (x)", it would be func macro.
			value = value[:i]
		}
		if len(value) == 0 {
			if v2 {
				slog.LogAttrs(ctx, slog.LevelDebug-1, "define macro without value", slog.String("macro", macro))
			}
			return
		}
		if bytes.IndexByte(value, '(') >= 0 {
			if v1 {
				slog.LogAttrs(ctx, slog.LevelDebug, "ignore func macro value",
					slog.String("macro", macro),
					slog.String("value", string(value)))
			}
			// TODO: record func macro for
			//  #define FOO BAR(x, foo.h)
			//  #define BAR(x, y) ...
			//  #include FOO
			return
		}
		if value[0] >= 'A' && value[0] <= 'Z' {
			defines[macro] = append(defines[macro], strings.Clone(string(value)))
		} else if v1 {
			slog.LogAttrs(ctx, slog.LevelDebug, "ignore macro",
				slog.String("macro", macro),
				slog.String("line", string(line)))
		}
	}
}

func isMacro(s string) bool {
	if s == "" {
		return false
	}
	switch s[0] {
	case '<', '"':
		return false
	}
	return true
}
