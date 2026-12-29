// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package sisolog

import (
	"encoding/json"
	"path"
	"runtime"
	"strconv"
	"sync"

	"cloud.google.com/go/logging/apiv2/loggingpb"
)

// cachedSource stores precomputed caller file, line, function, protobuf, and
// JSON source location representations for a single static program counter.
type cachedSource struct {
	short   string
	file    string
	line    int64
	fn      string
	pbLoc   *loggingpb.LogEntrySourceLocation
	jsonLoc []byte
}

// sourceCache maps call-site program counters (uintptr) to cachedSource so
// runtime.CallersFrames runs at most once per call site over process lifetime.
var sourceCache sync.Map

// unknownSource is returned when no caller PC or source frame is available.
var unknownSource = cachedSource{short: "?:0"}

// lookupSource resolves pc to a cachedSource using the lock-free sourceCache.
func lookupSource(pc uintptr) cachedSource {
	if pc == 0 {
		return unknownSource
	}
	if v, ok := sourceCache.Load(pc); ok {
		return v.(cachedSource)
	}

	// Resolve the symbol once and cache both compact and JSON representations.
	frame, _ := runtime.CallersFrames([]uintptr{pc}).Next()
	cs := unknownSource
	if frame.File != "" {
		base := path.Base(frame.File)
		line := int64(frame.Line)
		pbLoc := &loggingpb.LogEntrySourceLocation{
			File:     base,
			Line:     line,
			Function: frame.Function,
		}
		jsonLoc, _ := json.Marshal(pbLoc)
		cs = cachedSource{
			short:   base + ":" + strconv.Itoa(frame.Line),
			file:    base,
			line:    line,
			fn:      frame.Function,
			pbLoc:   pbLoc,
			jsonLoc: jsonLoc,
		}
	}
	sourceCache.Store(pc, cs)
	return cs
}

// callerPC captures a single program counter skipping skip stack frames.
func callerPC(skip int) uintptr {
	var pcs [1]uintptr
	runtime.Callers(skip, pcs[:])
	return pcs[0]
}
