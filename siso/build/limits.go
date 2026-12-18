// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"fmt"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"go.chromium.org/build/siso/build/metadata/host"
	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/runtimex"
	"go.chromium.org/build/siso/toolsupport/ninjautil"
	"go.chromium.org/build/siso/ui"
)

const (
	// limit # of concurrent steps at most 256 times of effective procs
	// (capped at maxStepLimit) to bound live step memory and preserve
	// priority scheduling without starving high-RTT remote pipelines.
	stepLimitFactor = 256
	maxStepLimit    = 8192

	// limit # of concurrent scandeps steps at most 2 times of num cpus
	// to protect from out of memory, reduce contention
	scanDepsLimitFactor = 2

	// limit # of concurrent steps at most 80 times of num cpus
	// to protect from out of memory, or DDoS to RE API.
	remoteLimitFactor = 80
)

// Limits specifies the resource limits used in siso build process.
// zero limit means default.
type Limits struct {
	// Step bounds the total number of in-flight steps, including remote
	// executions, so default Step caps effective Remote concurrency when
	// Remote > Step. Explicit --remote_jobs or SISO_LIMITS=remote overrides
	// raise Step to at least Remote unless StepExplicit is true.
	Step int
	// StepExplicit reports whether Step was explicitly set via SISO_LIMITS=step.
	StepExplicit bool
	Preproc      int
	ScanDeps     int
	Local        int
	// LocalMemBytes specifies the local execution memory budget in bytes.
	// When LocalMemExplicit is false, it acts as an upper bound on a
	// resource-aware pool's declared memory limit.
	LocalMemBytes int64
	// LocalMemExplicit reports whether LocalMemBytes was explicitly configured
	// (for example via SISO_LIMITS=local_mem=...). When true, LocalMemBytes
	// overrides a resource pool's memory limit in either direction (including
	// raising it above the pool limit) and applies even without a memory-aware
	// pool, unlike Local which always clamps downward to match Ninja pool
	// depth semantics.
	LocalMemExplicit bool
	FastLocal        int
	StartLocal       int
	Remote           int
	REWrap           int
	Cache            int
	TwoPhaseCache    int
	// Upload limits the number of CAS upload requests in flight
	// (reapi.Option.UploadLimit).
	Upload int
	Thread int
}

var (
	limitOnce     sync.Once
	defaultLimits Limits
)

// DefaultLimits returns default semaphore limits.
// It checks SISO_LIMITS environment variable to override limits.
// SISO_LIMITS is comma-separated <key>=<value> pair.
// e.g.
//
//	SISO_LIMITS=step=1024,local=8,remote=80
func DefaultLimits(ctx context.Context) Limits {
	limitOnce.Do(func() {
		defaultLimits = defaultLimitsFor(ctx, runtimex.NumCPU(), runtime.GOMAXPROCS(0))
		overrides := os.Getenv("SISO_LIMITS")
		if overrides != "" {
			applyLimitsOverrides(ctx, &defaultLimits, overrides)
		}
	})
	return defaultLimits
}

// defaultLimitsFor computes default semaphore limits from available host CPUs
// (numCPU) and Go scheduler parallelism (procs).
func defaultLimitsFor(ctx context.Context, numCPU, procs int) Limits {
	stepLimit := limitForStep(min(numCPU, procs))
	return Limits{
		Step:          stepLimit,
		Preproc:       stepLimit,
		ScanDeps:      scanDepsLimitFactor * procs,
		Local:         numCPU,
		LocalMemBytes: limitForLocalMem(ctx),
		FastLocal:     limitForFastLocal(numCPU),
		// TODO(crbug.com/429473708): set reasonable default for StartLocal
		Remote:        limitForRemote(numCPU),
		REWrap:        limitForREWrapper(ctx, numCPU),
		Cache:         stepLimit,
		TwoPhaseCache: stepLimit,
		Upload:        reapi.DefaultUploadLimit(),
	}
}

func applyLimitsOverrides(ctx context.Context, limits *Limits, overrides string) {
	remoteSet := false
	for ov := range strings.SplitSeq(overrides, ",") {
		ov = strings.TrimSpace(ov)
		clog.Infof(ctx, "apply SISO_LIMITS=%s", ov)
		k, v, ok := strings.Cut(ov, "=")
		if !ok {
			clog.Warningf(ctx, "wrong SISO_LIMITS value %q", ov)
			continue
		}
		if k == "local_mem" {
			memBytes, err := ninjautil.ParseMemoryBytes(v)
			if err != nil {
				clog.Warningf(ctx, "wrong limits value for %s: %v", k, v)
				continue
			}
			limits.LocalMemBytes = memBytes
			limits.LocalMemExplicit = true
			ui.Default.PrintLines(ui.SGR(ui.Yellow, fmt.Sprintf("use SISO_LIMITS=%s=%s\n", k, v)))
			continue
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || (n == 0 && k != "fastlocal") {
			clog.Warningf(ctx, "wrong limits value for %s: %v", k, v)
			continue
		}
		switch k {
		case "step":
			limits.Step = n
			limits.StepExplicit = true
		case "preproc":
			limits.Preproc = n
		case "scandeps":
			limits.ScanDeps = n
		case "local":
			limits.Local = n
		case "fastlocal":
			limits.FastLocal = n
		case "startlocal":
			limits.StartLocal = n
		case "remote":
			limits.Remote = n
			remoteSet = true
		case "rewrap":
			limits.REWrap = n
		case "cache":
			limits.Cache = n
		case "two_phase_cache":
			limits.TwoPhaseCache = n
		case "upload":
			limits.Upload = n
		case "thread":
			limits.Thread = n
		default:
			clog.Warningf(ctx, "unknown limits name %q", k)
			continue
		}
		ui.Default.PrintLines(ui.SGR(ui.Yellow, fmt.Sprintf("use SISO_LIMITS=%s=%d\n", k, n)))
	}
	if remoteSet && !limits.StepExplicit && limits.Step < limits.Remote {
		limits.Step = limits.Remote
	}
}

// UnitTestLimits returns limits used in unit tests.
// It sets 2 for all limits.
// Otherwise, builder will start many steps, so hard to
// test !hasReady before b.failuresAllowed in Build func in builder.go
func UnitTestLimits(ctx context.Context) Limits {
	clog.Infof(ctx, "UnitTest mode. limit to 2")
	return Limits{
		Step:          2,
		Preproc:       2,
		ScanDeps:      2,
		Local:         2,
		Remote:        2,
		REWrap:        2,
		Cache:         2,
		TwoPhaseCache: 2,
		Upload:        2,
	}
}

// SetDefaultForTest updates default limits for test.
// Test should restore the original value after the test.
func SetDefaultForTest(limits Limits) {
	defaultLimits = limits
}

func limitForLocalMem(ctx context.Context) int64 {
	mem, err := host.MemoryTotal()
	if err != nil {
		clog.Warningf(ctx, "failed to detect host memory: %v", err)
		return 0
	}
	if mem > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(mem)
}

// limitForStep returns the default concurrent step limit for effectiveProcs,
// capped at maxStepLimit.
func limitForStep(effectiveProcs int) int {
	return min(stepLimitFactor*effectiveProcs, maxStepLimit)
}

func limitForRemote(numCPU int) int {
	limit := remoteLimitFactor * numCPU
	if runtime.GOOS == "darwin" {
		// Intel Mac has bad performance with a large number of remote actions.
		if runtime.GOARCH == "amd64" {
			return min(1000, limit)
		}
		// Apple Silicon has better scalability than Intel.
		limit *= 8
	}
	return limit
}

func limitForFastLocal(numCPU int) int {
	// We want to use local resources on powerful machine (but not so
	// many, as it needs to run local only steps too),
	// but not want to use on cheap machine (*-standard-8 etc) on builder.
	// we'll set 0 in non fast_local mode in ninja.go
	// <32 cpus -> 1
	// 64 cpus -> 2
	// 128 cpus -> 6
	n := max(0, numCPU-32) / 16
	if n == 0 {
		n = 1
	}
	return n
}

func limitForREWrapper(ctx context.Context, numCPU int) int {
	// same logic in depot_tools/autoninja.py
	// https://chromium.googlesource.com/chromium/tools/depot_tools.git/+/54762c22175e17dce4f4eab18c5942c06e82478f/autoninja.py#166
	const defaultCoreMultiplier = remoteLimitFactor
	coreMultiplier := defaultCoreMultiplier
	if v := os.Getenv("NINJA_CORE_MULTIPLIER"); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil {
			clog.Warningf(ctx, "wrong $NINJA_CORE_MULTIPLIER=%q; %v", v, err)
		} else {
			coreMultiplier = p
		}
	}
	if runtime.GOARCH == "amd64" {
		// autoninja half num_cores for platform.machine is 'x86_64' or 'AMD64'.
		numCPU /= 2
		if numCPU == 0 {
			numCPU = 1
		}
	}
	limit := numCPU * coreMultiplier
	if v := os.Getenv("NINJA_CORE_LIMIT"); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil {
			clog.Warningf(ctx, "wrong $NINJA_CORE_LIMIT=%q; %v", v, err)
		} else if limit > p {
			limit = p
		}
	}
	switch runtime.GOOS {
	case "windows":
		// on Windows, higher than 1000 does not improve build
		// performance, but may cause namedpipe timeout
		// b/70640154 b/223211029
		if limit > 1000 {
			limit = 1000
		}
	case "darwin":
		// on macOS, higher than 800 causes 'Too many open files' error
		// (crbug.com/936864).
		if limit > 800 {
			limit = 800
		}
	}
	return limit
}
