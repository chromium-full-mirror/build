// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package ninja implements the subcommand `ninja` which parses a `build.ninja` file and builds the requested targets.
package ninja

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/subcommands"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.chromium.org/build/siso/auth/cred"
	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/build/ninjabuild"
	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/execute/localexec"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/o11y/monitoring"
	"go.chromium.org/build/siso/o11y/resultstore"
	"go.chromium.org/build/siso/o11y/sisolog"
	"go.chromium.org/build/siso/o11y/trace"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/procwatch"
	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/resource"
	"go.chromium.org/build/siso/signals"
	"go.chromium.org/build/siso/toolsupport/abfsutil"
	"go.chromium.org/build/siso/toolsupport/cartfsutil"
	"go.chromium.org/build/siso/toolsupport/cogutil"
	"go.chromium.org/build/siso/toolsupport/soongutil"
	"go.chromium.org/build/siso/ui"
)

const ninjaUsage = `build the requested targets as ninja.

 $ siso ninja [-C <dir>] [options] [targets...]

`

// Cmd returns the Command for the `ninja` subcommand provided by this package.
func Cmd(authOpts func() cred.Options, version string) *Command {
	return &Command{
		authOpts: authOpts,
		version:  version,
	}
}

// Command implements ninja subcommand.
type Command struct {
	authOpts func() cred.Options
	version  string
	started  time.Time

	Flags *flag.FlagSet

	NinjaFlags

	outputLocal hashfs.OutputLocalFunc

	sisoInfoLog string // abs or relative to logDir
	infoLogDir  string // optional top-level -log_dir fallback for siso.INFO
	startDir    string

	// exitObserverStart overrides procwatch.StartExitObserver in tests.
	exitObserverStart func(context.Context, procwatch.ExitObserverOptions) error

	// initLogWritersHook, if non-nil, inspects initialized logWriters in tests.
	initLogWritersHook func(logWriters)

	// resultStoreSetup overrides setupResultStore in tests.
	resultStoreSetup func(context.Context, string, *build.Path, resultstore.Properties, cred.Cred, *hashfs.HashFS, *reapi.Client) (*resultstore.Uploader, func(error), error)
}

func (*Command) Name() string {
	return "ninja"
}

func (*Command) Synopsis() string {
	return "build the requests targets as ninja"
}

func (*Command) Usage() string {
	return ninjaUsage
}

func (c *Command) Execute(ctx context.Context, flagSet *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	c.Flags = flagSet
	c.started = time.Now()
	err := parseFlagsFully(flagSet)
	if err != nil {
		ui.Default.Errorf("%v\n", err)
		return subcommands.ExitUsageError
	}
	if c.stateDir == "" {
		c.stateDir = filepath.Dir(c.fname)
	}
	if c.logDir == "" {
		if topLogDir := sisolog.LogDir(); topLogDir != "" {
			if abs, err := filepath.Abs(topLogDir); err == nil {
				c.infoLogDir = abs
			} else {
				c.infoLogDir = topLogDir
			}
		}
		c.logDir = filepath.Dir(c.fname)
	}
	if c.quiet {
		ui.Default = quietUI{
			heartbeatPeriod: c.heartbeatPeriod,
		}
		spin := ui.Default.NewSpinner()
		spin.Start("")
		defer spin.Stop(nil)
	} else if c.frontendFile != "" {
		f := os.Stdout
		if c.frontendFile != "-" {
			f, err = os.OpenFile(c.frontendFile, os.O_WRONLY|os.O_APPEND, 0644)
			if err != nil {
				ui.Default.Errorf("failed to open frontend file: %v\n", err)
				return subcommands.ExitFailure
			}
			defer func() {
				err = f.Close()
				if err != nil {
					ui.Default.Errorf("failed to close frontend file: %v\n", err)
				}
			}()
			// defer digest calculation for fast nop build on android
			c.fsopt.DeferDigest = true
		}
		frontend := soongutil.NewFrontend(ctx, f)
		ui.Default = frontend
		defer frontend.Close()
	}

	// Keep siso.INFO and .siso_lock open across postRun, startExitObserver,
	// and any escaping panic so post-build diagnostics and panics reach
	// siso.INFO before closing and unlocking.
	var finishLogAndLock func()
	defer func() {
		if r := recover(); r != nil {
			if !sisolog.LogToStderr() && c.sisoInfoLog != "" {
				const size = 64 << 10
				buf := make([]byte, size)
				buf = buf[:runtime.Stack(buf, false)]
				sisolog.LogPanicContext(ctx, fmt.Sprintf("ninja panic: %v\n%s", r, buf))
			}
			if finishLogAndLock != nil {
				finishLogAndLock()
			}
			panic(r)
		}
		if finishLogAndLock != nil {
			finishLogAndLock()
		}
	}()

	stats, err := c.run(ctx, &finishLogAndLock)
	ret := c.postRun(ctx, stats, err)
	c.startExitObserver(ctx)
	return ret
}

// parse flags without stopping at non flags.
func parseFlagsFully(flagSet *flag.FlagSet) error {
	var targets []string
	for {
		args := flagSet.Args()
		if len(args) == 0 {
			break
		}
		argsRemaining := len(args)
		for i, arg := range args {
			if !strings.HasPrefix(arg, "-") {
				targets = append(targets, arg)
				argsRemaining--
				continue
			}
			err := flagSet.Parse(args[i:])
			if err != nil {
				return err
			}
			break
		}
		if argsRemaining == 0 {
			break
		}
	}
	// targets are non-flags. set it to Args.
	return flagSet.Parse(targets)
}

func (c *Command) setup(ctx context.Context) (buildPath *build.Path, doneLock func(), closeInfoLog func() error, resetCrashOutput func(), err error) {
	err = c.resolveFlags()
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if c.offline {
		c.enableOfflineMode(ctx)
	}

	buildPath, err = c.changeToWorkdir(ctx)
	if err != nil {
		return nil, nil, nil, nil, err
	}

	if c.stateDir != "." && c.fsopt.StateFile != "" {
		c.fsopt.StateFile = filepath.Join(c.stateDir, c.fsopt.StateFile)
	}
	doneLock, err = initLock(ctx, c.dryRun, c.stateDir)
	if err != nil {
		return nil, nil, nil, nil, err
	}

	closeInfoLog, err = c.initLogDir(ctx)
	if err != nil {
		doneLock()
		return nil, nil, nil, nil, err
	}
	slog.InfoContext(ctx, "siso log", "dir", c.logDir)
	if c.buildPprof != "" && !filepath.IsAbs(c.buildPprof) {
		c.buildPprof = filepath.Join(c.logDir, c.buildPprof)
	}
	c.rotateSisoResult(ctx)
	if slices.Contains(build.EnabledExperiments(), "exit-observer") {
		procwatch.ClearExitHangArtifacts(c.logDir)
	}
	c.cleanupReclientMetrics(ctx)

	resetCrashOutput, err = c.setupCrashOutput(ctx)
	if err != nil {
		_ = closeInfoLog()
		doneLock()
		return nil, nil, nil, nil, err
	}
	return buildPath, doneLock, closeInfoLog, resetCrashOutput, nil
}

func (c *Command) computeLimits(ctx context.Context) build.Limits {
	// compute default limits based on fstype of work dir (e.g. artfs),
	// not of workspace.
	limits := build.DefaultLimits(ctx)
	if c.localJobs > 0 {
		limits.Local = c.localJobs
	}
	if c.remoteJobs > 0 {
		limits.Remote = c.remoteJobs
		limits.REWrap = c.remoteJobs
		if !limits.StepExplicit && limits.Step < limits.Remote {
			limits.Step = limits.Remote
		}
	}
	if !c.fastLocal && (limits.FastLocal != 0 || limits.StartLocal != 0) && (limits.Remote > 0 || limits.REWrap > 0) {
		needWarn := true
		c.Flags.Visit(func(f *flag.Flag) {
			if f.Name == "fast_local" {
				needWarn = false
			}
			if f.Name == "frontend_file" {
				needWarn = false
			}
		})
		if needWarn {
			var changes []string
			if limits.FastLocal != 0 {
				changes = append(changes, fmt.Sprintf("fastlocal=%d->0", limits.FastLocal))
			}
			if limits.StartLocal != 0 {
				changes = append(changes, fmt.Sprintf("startlocal=%d->0", limits.StartLocal))
			}
			ui.Default.Warningf("%s", ui.SGR(ui.Yellow, fmt.Sprintf("disable fast local for non-interactive: %s\n use `--fast_local` to enable fast local with non-interactive mode\n",
				strings.Join(changes, " "))))
		}
		slog.InfoContext(ctx, "disable fastlocal, startlocal")
		limits.FastLocal = 0
		limits.StartLocal = 0
	}
	c.checkResourceLimits(ctx, limits)
	return limits
}

func (c *Command) initCredentials(ctx context.Context) (cred.Cred, error) {
	needsCreds := !c.offline && (c.reopt.NeedCred() || c.enableCloudLogging || c.enableResultstore || c.enableCloudProfiler || c.enableCloudTrace || c.enableCloudMonitoring)
	if !needsCreds {
		return cred.Cred{}, nil
	}

	credential, err := cred.New(ctx, c.reopt.ServiceURI(), c.authOpts())
	if err != nil {
		return cred.Cred{}, fmt.Errorf("failed to initialize credentials: %w", err)
	}
	return credential, nil
}

// enableAdaptiveFlushGate installs the adaptive flush gate and its TTFB
// stats handler. The returned stop func (defer it) closes the gate, logs
// its operating point, and flushes any trace files.
func (c *Command) enableAdaptiveFlushGate(ctx context.Context) func() {
	// Seed at the static cap so it isn't throttled below the default.
	gate := resource.NewNetwork("fs-flush",
		hashfs.FlushSemaphore.Capacity(), // initial
		max(runtime.GOMAXPROCS(0)*2, 16), // floor
		1<<20,                            // ceiling
	)
	c.fsopt.FlushGate = gate
	c.reopt.StatsHandler = resource.NewStatsHandler(gate)

	var traceCSV *os.File
	if slices.Contains(build.EnabledExperiments(), "adaptive-flush-trace") {
		// cwd is already the build output dir (set by c.setup).
		if f, err := os.Create("siso_network_gate.csv"); err == nil {
			fmt.Fprintln(f, "ms,N,in_flight_peak,ttfb_p50_ms,baseline_ms,samples,decision")
			gate.SetTraceWriter(f)
			traceCSV = f
		} else {
			slog.WarnContext(ctx, "network gate trace create failed", "err", err)
		}
	}

	return func() {
		gate.Close() // stop the controller before closing the trace sinks
		slog.InfoContext(ctx, "flush gate stats", "name", gate.Name(), "final_cap", gate.Capacity(), "peak_in_flight", gate.MaxInFlight(), "requests", gate.NumRequests())
		if traceCSV != nil {
			traceCSV.Close()
			dumpFlushGate(ctx, gate)
		}
	}
}

// dumpFlushGate writes the Gradient2 summary to a debug file.
func dumpFlushGate(ctx context.Context, gate *resource.Network) {
	f, err := os.Create("/tmp/siso_flush_gate.txt")
	if err != nil {
		slog.WarnContext(ctx, "dump flush gate stats create failed", "err", err)
		return
	}
	defer f.Close()
	gate.Dump(f)
}

// Exposed for e2e testing. To be reevaluated.
func (c *Command) Run(ctx context.Context) (stats build.Stats, finalErr error) {
	return c.run(ctx, nil)
}

// run executes the ninja build. When holdCleanup is non-nil, closing siso.INFO
// and releasing .siso_lock are deferred to the caller via *holdCleanup so
// Execute can run postRun and startExitObserver while siso.INFO is still open.
func (c *Command) run(ctx context.Context, holdCleanup *func()) (stats build.Stats, finalErr error) {
	// Cleanup functions to run after serial cleanups in parallel.
	// This mostly exists for logger and metrics functions cleanup.
	// Each of these functions take about 1 second on no-op builds to finish,
	// so to speed things up these 2 cleanups run in parallel, reducing 1 second or above from the build times.
	var pCleanups []func()
	var closeInfoLog func() error
	var doneLock func()
	var closeOnce sync.Once
	finishLogAndLock := func() {
		closeOnce.Do(func() {
			if closeInfoLog != nil {
				if cerr := closeInfoLog(); cerr != nil {
					fmt.Fprintf(os.Stderr, "failed to close %s: %v\n", c.sisoInfoLog, cerr)
				}
			}
			// Release .siso_lock only after siso.INFO is closed so a queued build
			// on Windows cannot race to rotate an open siso.exe.INFO handle.
			if doneLock != nil {
				doneLock()
			}
		})
	}

	// Register finishLogAndLock before pCleanups's defer so LIFO unwinding runs
	// pCleanups first and still closes siso.INFO / releases .siso_lock even if
	// pCleanups panics.
	if holdCleanup != nil {
		*holdCleanup = finishLogAndLock
	} else {
		defer finishLogAndLock()
	}

	defer func() {
		var wg sync.WaitGroup
		spin := ui.Default.NewSpinner()
		spin.Start("shutdown cloud logging/monitoring")
		for _, cleanup := range pCleanups {
			wg.Go(cleanup)
		}
		wg.Wait()
		spin.Stop(nil)
	}()

	ctx, cancel := context.WithCancelCause(ctx)
	defer signals.HandleInterrupt(ctx, func() {
		cancel(errInterrupted{})
	})()

	buildPath, unlock, closeLog, resetCrashOutput, err := c.setup(ctx)
	if err != nil {
		return stats, err
	}
	closeInfoLog = closeLog
	doneLock = unlock
	defer resetCrashOutput()

	// Start the spawn helper now, while siso's heap is still small so its launch
	// fork is cheap. Rotate its previous log first (the helper creates a fresh
	// one), keeping it in step with the other siso_* logs. No-op on platforms that
	// don't use the helper.
	spawnHelperLog := filepath.Join(c.logDir, "siso_spawn_helper")
	rotateFiles(ctx, spawnHelperLog)
	if err := localexec.StartSpawnHelper(ctx, c.spawnHelper, spawnHelperLog, c.blockActionNetworkAccess); err != nil {
		return stats, err
	}
	defer localexec.StopSpawnHelper(ctx)

	limits := c.computeLimits(ctx)
	projectID := c.reopt.UpdateProjectID(c.projectID)

	credential, err := c.initCredentials(ctx)
	if err != nil {
		return stats, err
	}
	tracer, err := c.initTracer(ctx)
	if err != nil {
		return stats, err
	}
	defer tracer.Close(ctx)
	ctx = trace.TracerContext(ctx, tracer)

	if c.enableCloudLogging {
		spin := ui.Default.NewSpinner()
		spin.Start("init cloud logging")
		logCtx, loggerURL, done, err := c.initCloudLogging(ctx, projectID, c.namespace, credential)
		spin.Stop(err)
		if err != nil {
			// b/335295396 Compile step hitting write requests quota
			// rather than build fails, fallback to local log.
			ui.Default.Warningf("fallback to local log\n")
			c.enableCloudLogging = false
		} else {
			// use stderr for confirm no-op step. b/288534744
			ui.Default.Infof("%s\n", loggerURL)
			pCleanups = append(pCleanups, done)
			ctx = logCtx
		}
	}
	slog.InfoContext(ctx, "siso version", "version", c.version)
	// logging is ready.
	properties := c.buildProperties(ctx, buildPath)
	// log build properties
	for _, p := range properties {
		slog.InfoContext(ctx, "build property", "key", p.Key, "value", p.Value)
	}
	slog.InfoContext(ctx, "build ids", "job_id", c.jobID, "build_id", c.buildID, "project_id", projectID)
	slog.InfoContext(ctx, "commandline", "args", os.Args)
	slog.InfoContext(ctx, "build mode flags", "is_terminal", ui.IsTerminal(), "fast_nop", c.fastNop, "fast_local", c.fastLocal, "fast_last_failure", c.fastLastFailure, "fast_exit", c.fastExit)

	spin := ui.Default.NewSpinner()
	if c.enableCloudProfiler {
		c.initCloudProfiler(ctx, projectID, credential)
	}
	metricsLabels := make(map[string]string)
	for l := range strings.SplitSeq(c.metricsLabels, ",") {
		kv := strings.Split(l, "=")
		if len(kv) != 2 {
			slog.WarnContext(ctx, "metrics label must be in the form key=value", "label", l)
			continue
		}
		metricsLabels[kv[0]] = kv[1]
	}
	if c.enableCloudMonitoring {
		metricsProject := projectID
		if c.metricsProject != "" {
			metricsProject = c.metricsProject
		}
		e, err := c.initCloudMonitoring(ctx, credential, metricsProject, projectID, metricsLabels)
		if err != nil {
			return stats, err
		}
		c.reopt.MeterProvider = e
		// Export all the metrics before shutting down as we still need the cloud logger to be present.
		defer func() {
			// Report build metrics.
			var cacheHitRatio float64
			if stats.CacheHit+stats.Remote > 0 {
				cacheHitRatio = float64(stats.CacheHit) / float64(stats.CacheHit+stats.Remote)
			}
			isErr := finalErr != nil && !errors.Is(finalErr, errNothingToDo)
			monitoring.ExportBuildMetrics(ctx, time.Since(c.started), cacheHitRatio, isErr)
		}()
		pCleanups = append(pCleanups, func() {
			// Cloud logger is getting shut down in parallel, report locally.
			otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
				slog.Warn("failed to export to OpenTelemetry", "err", err)
			}))
			shutdownStart := time.Now()
			cerr := e.Shutdown(ctx)
			shutdownDuration := time.Since(shutdownStart)
			slog.Info("cloud monitoring shutdown", "duration", shutdownDuration)
			if cerr != nil {
				slog.Warn("failed to close Cloud monitoring exporter", "err", cerr)
			}
		})
	}
	var traceExporter *trace.Exporter
	if c.enableCloudTrace {
		traceExporter = c.initCloudTrace(ctx, projectID, credential)
		if traceExporter != nil {
			defer func() {
				closeStart := time.Now()
				traceExporter.Close(ctx)
				closeDuration := time.Since(closeStart)
				slog.InfoContext(ctx, "cloud trace shutdown", "duration", closeDuration)
			}()
		}
		// reapi (set below) uses this provider to propagate trace context to
		// RBE via grpc-trace-bin. Always sample so every RBE RPC is recorded
		// server-side. It has no exporter on purpose: the spans only carry
		// context to the server, they are not exported as client-side traces.
		tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
		defer func() { _ = tp.Shutdown(ctx) }()
		c.reopt.TracerProvider = tp
	}

	targets := c.Flags.Args()
	config, err := c.initConfig(ctx, buildPath.WorkspaceRoot, targets)
	if err != nil {
		return stats, err
	}
	tracer.SetMetadata(config.Metadata)

	logWriters, done, err := c.initLogWriters(ctx, buildPath)
	if err != nil {
		return stats, err
	}
	if c.initLogWritersHook != nil {
		c.initLogWritersHook(logWriters)
	}
	// It mutates finalErr, hence passing over pointer.
	defer done(&finalErr)

	// Assign c.outputLocal before launching the errgroup below.
	// initBuildOpts (loadNinjaFiles goroutine) and setupHashFS (main
	// goroutine) both read it; previously they raced through
	// c.fsopt.OutputLocal.
	if err = c.setupOutputLocal(ctx); err != nil {
		return stats, err
	}

	var eg, reeg errgroup.Group
	var needHashFSRefresh bool
	var ninjaLogWriter io.Writer // ninjaLogWriter is used to pass the ninja log writer from CheckManifest to the main thread's bopts to avoid truncation.
	octx := ctx

	// Resolve the content digest function once and thread it into every
	// HashFS (including the temporary ones below); the reapi client resolves
	// the same flag in reapi.New. Parsed regardless of whether REAPI is
	// configured: offline/local builds keep hashing and interpreting the
	// persisted fs state under -reapi_digest_function instead of falling
	// back to sha256 and discarding a non-sha256 build's state.
	digestFn, err := reapi.ParseDigestFunction(c.reopt.DigestFunction)
	if err != nil {
		return stats, err
	}
	c.fsopt.DigestFunction = digestFn

	// When check manifest is done including regenerating manifest, it's ready to start loading Ninja files. This channel is used to start ninja loading
	var checkeg errgroup.Group
	checkeg.Go(func() error {
		ctx := trace.NewThread(octx, "checkManifest")
		// use temporary hashfs to check manifest and load manifest
		// files.
		tempHashFS, err := hashfs.New(ctx, hashfs.Option{DigestFunction: digestFn})
		if err != nil {
			return err
		}
		defer tempHashFS.Close(ctx)
		emptyDepsLog := &ninjabuild.DepsLog{}
		tempDS := build.DataSource{}
		bopts := c.initBuildOpts(ctx, projectID, buildPath, config, tempDS, tempHashFS, limits, tracer, nil, logWriters, nil)
		needHashFSRefresh, err = ninjabuild.CheckManifest(ctx, c.fname, buildPath, config, tempHashFS, emptyDepsLog, &bopts)
		ninjaLogWriter = bopts.NinjaLogWriter
		if err != nil {
			return err
		}
		slog.InfoContext(ctx, "check manifest done")
		return nil
	})
	defer func() {
		// check checkManifestDone when early return before initBuildOpts.
		err := checkeg.Wait()
		if err != nil {
			slog.WarnContext(ctx, "checkManifest failed", "err", err)
			if finalErr == nil || errors.Is(finalErr, errNothingToDo) {
				finalErr = err
			}
		}
		if closer, ok := ninjaLogWriter.(io.Closer); ok {
			cerr := closer.Close()
			slog.InfoContext(ctx, "close .ninja_log", "err", cerr)
		}
	}()
	var localDepsLog *ninjabuild.DepsLog
	eg.Go(func() error {
		ctx := trace.NewThread(octx, "initDepsLog")
		depsLog, err := initDepsLog(ctx, c.stateDir, c.depsLogFile)
		if err != nil {
			return err
		}
		localDepsLog = depsLog
		return nil
	})
	defer func() {
		err := eg.Wait()
		if err != nil {
			slog.WarnContext(ctx, "initDepsLog failed", "err", err)
			if finalErr == nil || errors.Is(finalErr, errNothingToDo) {
				finalErr = err
			}
		}
		if localDepsLog != nil {
			cerr := localDepsLog.Close()
			slog.InfoContext(ctx, "close .siso_deps", "err", cerr)
		}
	}()

	var localCache *reapi.LocalCache
	if c.cacheDir != "" && c.localCacheEnable {
		lc, err := reapi.NewLocalCache(c.cacheDir)
		if err != nil {
			return stats, err
		}
		localCache = lc
	}
	c.reopt.LocalCache = localCache

	var reapiClient *reapi.Client
	if err := c.reopt.CheckValid(); err == nil {
		ui.Default.Infof("use %s\n", c.reopt)
		ctx = reapi.NewContext(ctx, nil)
		if slices.Contains(build.EnabledExperiments(), "adaptive-flush") {
			stop := c.enableAdaptiveFlushGate(ctx)
			defer stop()
		}
		c.reopt.UploadLimit = limits.Upload
		reapiClient, err = reapi.New(ctx, credential, *c.reopt)
		if err != nil {
			return stats, err
		}
		reeg.Go(func() error {
			ctx := trace.NewThread(ctx, "reapi init")
			err := func() error {
				defer trace.Begin(ctx, "reapi cred.Wait").End()
				return credential.Wait()
			}()
			if err != nil {
				return fmt.Errorf("failed to initialize credentials: %w", err)
			}
			eg, ctx := errgroup.WithContext(ctx)
			eg.Go(func() error {
				ctx := trace.NewThread(ctx, "reapi.Init")
				return reapiClient.Init(ctx)
			})
			if c.reExecEnable {
				eg.Go(func() error {
					ctx := trace.NewThread(ctx, "reapi.CheckWritable")
					return reapiClient.CheckWritable(ctx)
				})
			}
			return eg.Wait()
		})
	} else if v := os.Getenv("RBE_server_address"); v != "" {
		ui.Default.Infof("use reproxy %s\n", v)
	} else {
		if c.strictRemote {
			return stats, flagError{err: fmt.Errorf("no reapi specified, but remote is requested as --strict_remote: %w", err)}
		}
		if c.remoteJobs > 0 {
			return stats, flagError{err: fmt.Errorf("no reapi specified, but remote is requested as --remote_jobs=%d: %w", c.remoteJobs, err)}
		}
	}

	ds := build.NewDataSource(ctx, localCache, reapiClient)
	defer func() {
		err := ds.Close(ctx)
		if err != nil {
			isCanceled := errors.Is(err, context.Canceled)
			if !isCanceled {
				if st, ok := status.FromError(err); ok && st.Code() == codes.Canceled {
					isCanceled = true
				}
			}
			if isCanceled {
				slog.InfoContext(ctx, "close datasource", "err", err)
			} else {
				slog.WarnContext(ctx, "close datasource", "err", err)
			}
		}
	}()
	hashFS, closeHashFS, err := c.setupHashFS(ctx, buildPath, ds)
	if err != nil {
		return stats, err
	}
	defer func() { c.saveFailedTargetsAndCommand(ctx, finalErr, targets) }()
	defer func() { closeHashFS(targets, finalErr) }()
	hashFSErr := hashFS.LoadErr()
	if hashFSErr != nil {
		ui.Default.Errorf("%s", ui.SGR(ui.BackgroundRed, fmt.Sprintf("unable to do incremental build as fs state is corrupted: %v\n", hashFSErr)))
	}

	lastFailed := hasLastFailedTargets(c.stateDir)
	isClean := hashFS.IsClean(targets)
	slog.InfoContext(ctx, "hashfs status", "load_err", hashFSErr, "clean", isClean, "targets", targets, "last_failed", lastFailed)
	// In prepare mode for ide_query, it won't record .siso_failed_targets
	// and won't match with .siso_fs_state.
	// in this case, don't shortcut noop build, but better to check
	// build graph again.
	if !c.clobber && c.fastNop && !c.dryRun && !c.debugMode.Explain && c.subtool != "cleandead" && !c.prepare && hashFSErr == nil && isClean && !lastFailed {
		// TODO: better to check digest of .siso_fs_state?
		return stats, errNothingToDo
	}

	var resultstoreUploader *resultstore.Uploader
	if c.enableResultstore {
		var cleanup func(error)
		setupRS := c.resultStoreSetup
		if setupRS == nil {
			setupRS = c.setupResultStore
		}
		resultstoreUploader, cleanup, err = setupRS(ctx, projectID, buildPath, properties, credential, hashFS, reapiClient)
		if err != nil {
			return stats, err
		}
		defer func() {
			// Ensure manifest checking and metrics writing have finished
			// before ResultStore reads and hashes siso_metrics.json.
			_ = checkeg.Wait()
			logWriters.closeMetrics(&finalErr)
			cleanup(finalErr)
		}()
	}
	bopts := c.initBuildOpts(ctx, projectID, buildPath, config, ds, hashFS, limits, tracer, traceExporter, logWriters, resultstoreUploader)

	err = checkeg.Wait()
	if err != nil {
		return stats, err
	}
	spin.Start("loading %s...", c.fname)
	nstate, err := ninjabuild.Load(ctx, c.fname)
	if err != nil {
		return stats, err
	}
	err = eg.Wait()
	spin.Stop(err)
	if err != nil {
		return stats, err
	}
	// Reuse the ninja log writer initialized in CheckManifest to avoid overwriting the log.
	bopts.NinjaLogWriter = ninjaLogWriter
	if needHashFSRefresh {
		started := time.Now()
		err := hashFS.WaitReady(ctx)
		if err != nil {
			slog.WarnContext(ctx, "hashfs error", "err", err)
			return stats, err
		}
		// to avoid unexpected reconcile mtime
		hashFS.Forget(ctx, buildPath.WorkspaceRoot, []path.Path{path.Path(buildPath.MaybeFromRelative(ctx, "build.ninja.stamp"))})
		err = hashFS.Refresh(ctx)
		if err != nil {
			slog.WarnContext(ctx, "manifest modified, failed to refresh hashfs", "file", c.fname, "duration", time.Since(started), "err", err)
			return stats, err
		}
		slog.InfoContext(ctx, "manifest modified, refreshed hashfs", "file", c.fname, "duration", time.Since(started))
	}
	// TODO(b/286501388): init concurrently for .siso_config/.siso_filegroups, build.ninja.
	if c.fsopt.KeepTainted {
		tainted := hashFS.TaintedFiles()
		if len(tainted) == 0 {
			ui.Default.Warningf("%s", ui.SGR(ui.Yellow, "no tainted generated files:\n"))
		} else if len(tainted) < 5 {
			ui.Default.Warningf("%s", ui.SGR(ui.Yellow, fmt.Sprintf("keep %d tainted files:\n %s\n", len(tainted), strings.Join(tainted, "\n "))))
		} else {
			ui.Default.Warningf("%s", ui.SGR(ui.Yellow, fmt.Sprintf("keep %d tainted files:\n %s\n ...more\n", len(tainted), strings.Join(tainted, "\n "))))
		}
	}

	spin.Start("load siso config")
	stepConfig, err := ninjabuild.NewStepConfig(ctx, digestFn, config, buildPath, c.fname, c.stateDir)
	if err != nil {
		spin.Stop(err)
		return stats, err
	}
	spin.Stop(nil)
	graph, err := ninjabuild.NewGraph(ctx, c.fname, nstate, config, buildPath, hashFS, stepConfig, localDepsLog)
	if err != nil {
		return stats, err
	}

	// Set last failure targets if necessary, and remove the last failed targets file unconditionally.
	if c.fastLastFailure && !c.clobber {
		lastFailedTargets := loadLastFailedTargets(ctx, c.stateDir, targets)
		if len(lastFailedTargets) > 0 {
			bopts.LastFailureTargets = lastFailedTargets
			ui.Default.PrintLines(fmt.Sprintf(ui.SGR(ui.Yellow, "Prioritizing last failed targets: %s\n"), lastFailedTargets))
		}
	}
	removeLastFailedTargets(ctx, c.stateDir)

	err = c.writeInvocationInfo(ctx, metricsLabels, targets)
	if err != nil {
		return stats, err
	}

	err = reeg.Wait()
	if err != nil {
		return stats, err
	}
	return ninjabuild.Run(ctx, graph, bopts, targets, ninjabuild.RunNinjaOpts{
		Cleandead:     c.cleandead,
		Subtool:       c.subtool,
		EnableStatusz: true,
	})
}

// postRun prints build result messages and returns exit status based on the build stats and the error from Run().
func (c *Command) postRun(ctx context.Context, stats build.Stats, runErr error) subcommands.ExitStatus {
	defer trace.Begin(ctx, "postRun").End()
	var result SisoResult
	defer func() {
		err := c.writeSisoResult(result)
		if err != nil {
			slog.ErrorContext(ctx, "write result error", "err", err)
			return
		}
	}()

	d := time.Since(c.started)
	if c.writeReclientMetricsLogs {
		if err := c.writeReclientMetrics(d, stats); err != nil {
			slog.WarnContext(ctx, "failed to write RBE build metrics", "err", err)
		}
	}
	sps := float64(stats.Done-stats.Skipped) / d.Seconds()
	dur := ui.FormatDuration(d)
	if runErr != nil {
		if errors.Is(runErr, errNothingToDo) {
			msgPrefix := "Everything is up-to-date"
			if ui.IsTerminal() {
				msgPrefix = ui.SGR(ui.Green, msgPrefix)
			}
			fmt.Printf("%s Nothing to do.\n", msgPrefix)
			return subcommands.ExitSuccess
		}
		result.Code = int(subcommands.ExitFailure)
		if _, ok := errors.AsType[flagError](runErr); ok {
			ui.Default.Errorf("%v\n", runErr)
		} else if errBuild, ok := errors.AsType[ninjabuild.BuildError](runErr); ok {
			if errTarget, ok := errors.AsType[build.TargetError](errBuild.Err); ok {
				msgPrefix := "Schedule Failure"
				result.Message = fmt.Sprintf("%s: %v", msgPrefix, errTarget)
				if ui.IsTerminal() {
					dur = ui.SGR(ui.Bold, dur)
					msgPrefix = ui.SGR(ui.BackgroundRed, msgPrefix)
				}
				ui.Default.Errorf("\n%6s %s: %v\n", dur, msgPrefix, errTarget)
				if len(errTarget.Suggests) > 0 {
					var sb strings.Builder
					fmt.Fprintf(&sb, "Did you mean:")
					for _, s := range errTarget.Suggests {
						fmt.Fprintf(&sb, " %q", s)
					}
					fmt.Fprintln(&sb, " ?")
					ui.Default.Warningf("%s\n", sb.String())
				}
				return subcommands.ExitFailure
			}
			if errMissingSource, ok := errors.AsType[build.MissingSourceError](errBuild.Err); ok {
				msgPrefix := "Schedule Failure"
				result.Message = fmt.Sprintf("%s: %v", msgPrefix, errMissingSource)
				if ui.IsTerminal() {
					dur = ui.SGR(ui.Bold, dur)
					msgPrefix = ui.SGR(ui.BackgroundRed, msgPrefix)
				}
				ui.Default.Errorf("\n%6s %s: %v\n", dur, msgPrefix, errMissingSource)
				return subcommands.ExitFailure
			}
			if errTooManyFallback, ok := errors.AsType[build.TooManyFallbackError](errBuild.Err); ok {
				if !isBuildError(errTooManyFallback.Err) {
					msgPrefix := "Infra failure"
					result.InfraFailure = true
					result.Message = fmt.Sprintf("%s: %v", msgPrefix, errTooManyFallback)
					if ui.IsTerminal() {
						dur = ui.SGR(ui.Bold, dur)
						msgPrefix = ui.SGR(ui.BackgroundRed, msgPrefix)
					}
					ui.Default.Errorf("\n%6s %s: %v\n", dur, msgPrefix, errTooManyFallback)
					return subcommands.ExitFailure
				}
				// fallthrough if too many fallback with exit error or deps error.
			}
			if isInfraError(errBuild.Err) {
				msgPrefix := "Infra failure"
				result.InfraFailure = true
				result.Message = fmt.Sprintf("%s: %v", msgPrefix, errBuild.Err)
				if ui.IsTerminal() {
					dur = ui.SGR(ui.Bold, dur)
					msgPrefix = ui.SGR(ui.BackgroundRed, msgPrefix)
				}
				ui.Default.Errorf("\n%6s %s: %v\n", dur, msgPrefix, errBuild.Err)
				return subcommands.ExitFailure
			}
			msgPrefix := "Build Failure"
			result.Message = fmt.Sprintf("%s: %v", msgPrefix, runErr)
			if ui.IsTerminal() {
				dur = ui.SGR(ui.Bold, dur)
				msgPrefix = ui.SGR(ui.BackgroundRed, msgPrefix)
			}
			ui.Default.Errorf("\n%6s %s: %d done, %d failed, %d remaining - %.02f/s\n %v\n", dur, msgPrefix, stats.Done-stats.Skipped, stats.Fail, stats.Total-stats.Done, sps, errBuild.Err)
			suggest := fmt.Sprintf("see %s for full command line and output", c.logFilename(c.outputLogFile, c.startDir))
			if c.sisoInfoLog != "" {
				suggest += fmt.Sprintf("\n or %s", c.logFilename(c.sisoInfoLog, c.startDir))
			}
			failedCommandsFile := c.logFilename(c.failedCommandsFile, "")
			if failedCommandsFile != "" {
				_, err := os.Stat(failedCommandsFile)
				if err == nil {
					suggest += fmt.Sprintf("\nuse %s to re-run failed commands", c.logFilename(c.failedCommandsFile, c.startDir))
				}
			}
			if ui.IsTerminal() {
				suggest = ui.SGR(ui.Bold, suggest)
			}
			ui.Default.Warningf("%s\n", suggest)
		} else {
			msgPrefix := "Error"
			if isInfraError(runErr) {
				msgPrefix = "Infra failure"
				result.InfraFailure = true
			}
			result.Message = fmt.Sprintf("%s: %v", msgPrefix, runErr)
			if ui.IsTerminal() {
				msgPrefix = ui.SGR(ui.BackgroundRed, msgPrefix)
			}
			if reapiErr, ok := errors.AsType[reapi.DialError](runErr); ok && status.Code(reapiErr.Err) == codes.Unavailable {
				ui.Default.Errorf("\n%6s %s: could not connect to backend. If you want to build offline, pass `-o` or `--offline`\n %v\n", ui.FormatDuration(time.Since(c.started)), msgPrefix, runErr)
			} else {
				ui.Default.Errorf("\n%6s %s: %v\n", ui.FormatDuration(time.Since(c.started)), msgPrefix, runErr)
			}
		}
		return subcommands.ExitFailure
	}
	msgPrefix := "Build Succeeded"
	if ui.IsTerminal() {
		dur = ui.SGR(ui.Bold, dur)
		msgPrefix = ui.SGR(ui.Green, msgPrefix)
	}
	ui.Default.Infof("\n%6s %s: %d steps - %.02f/s\n", dur, msgPrefix, stats.Done-stats.Skipped, sps)
	return subcommands.ExitSuccess

}

const exitObserverDelay = 60 * time.Second

func (c *Command) startExitObserver(ctx context.Context) {
	if !slices.Contains(build.EnabledExperiments(), "exit-observer") {
		return
	}
	// Do not kill Siso when -pprof_addr intentionally keeps the process alive
	// waiting for Ctrl-C after postRun.
	if f := flag.Lookup("pprof_addr"); f != nil && f.Value.String() != "" {
		return
	}
	startFn := c.exitObserverStart
	if startFn == nil {
		startFn = procwatch.StartExitObserver
	}
	err := startFn(ctx, procwatch.ExitObserverOptions{
		Delay:    exitObserverDelay,
		LogDir:   c.logDir,
		ExitCode: procwatch.DefaultExitCode,
		Stderr:   os.Stderr,
	})
	if err != nil {
		slog.WarnContext(ctx, "failed to start exit observer", "err", err)
	}
}

func (c *Command) saveFailedTargetsAndCommand(ctx context.Context, err error, targets []string) {
	if c.dryRun {
		return
	}
	if c.subtool != "" {
		// don't modify .siso_failed_targets by subtool
		return
	}
	if c.prepare {
		// don't modify .siso_failed_targets for prepare (ide query).
		return
	}
	if err != nil {
		// Even when batch mode, it records failed targets.
		// It will be read by Chromium recipe.
		errBuild, ok := errors.AsType[ninjabuild.BuildError](err)
		if !ok {
			return
		}
		stepError, ok := errors.AsType[build.StepError](errBuild.Err)
		if !ok {
			if failedCommandsFile := c.logFilename(c.failedCommandsFile, ""); failedCommandsFile != "" {
				rerr := os.Remove(failedCommandsFile)
				if rerr != nil {
					slog.WarnContext(ctx, "failed to remove failed command file", "err", rerr)
				}
			}
			return
		}
		// store failed targets only when build steps failed.
		// i.e., don't store with error like context canceled, etc.
		slog.InfoContext(ctx, "record failed targets", "target", stepError.Target)
		serr := saveLastFailedTargets(c.stateDir, targets, []string{stepError.Target})
		if serr != nil {
			slog.WarnContext(ctx, "failed to save failed targets", "err", serr)
			return
		}
	} else {
		if failedCommandsFile := c.logFilename(c.failedCommandsFile, ""); failedCommandsFile != "" {
			rerr := os.Remove(failedCommandsFile)
			if rerr != nil {
				slog.WarnContext(ctx, "failed to remove failed command file", "err", rerr)
			}
		}
	}
}

func (c *Command) setupHashFS(ctx context.Context, buildPath *build.Path, ds build.DataSource) (*hashfs.HashFS, func([]string, error), error) {
	defer trace.Begin(ctx, "setupHashFS").End()
	c.fsopt.DataSource = ds
	c.fsopt.OutputLocal = c.outputLocal
	if !c.dryRun {
		c.fsopt.TempDirsFile = filepath.Join(c.stateDir, ".siso_tmp_dirs")
	}
	if c.logDir == "." || c.logDir == buildPath.AbsBase() {
		cwd := buildPath.AbsBase()
		// ignore siso files not to be captured by ReadDir
		// (i.g. scandeps for -I.)
		slog.InfoContext(ctx, "ignore siso files", "dir", cwd)
		c.fsopt.Ignore = func(ctx context.Context, fname string) bool {
			dir, base := filepath.Split(fname)
			// allow siso prefix in other dir.
			// e.g. siso.gni exists in build/config/siso.
			if filepath.Clean(dir) != cwd {
				return false
			}
			if strings.HasPrefix(base, ".siso_") {
				return true
			}
			if strings.HasPrefix(base, "siso.") {
				return true
			}
			if strings.HasPrefix(base, "siso_") {
				return true
			}
			if base == ".ninja_log" {
				return true
			}
			return false
		}
	} else {
		// expect logDir is outside of workspace.
		slog.InfoContext(ctx, "ignore .ninja_log")
		ninjaLogFname := buildPath.AbsFromRelative(".ninja_log")
		c.fsopt.Ignore = func(ctx context.Context, fname string) bool {
			return fname == ninjaLogFname
		}
	}
	cogfs, err := cogutil.New(ctx, buildPath.WorkspaceRoot)
	if err != nil && !errors.Is(err, errors.ErrUnsupported) {
		slog.WarnContext(ctx, "unable to use cog", "err", err)
	}
	if cogfs != nil {
		ui.Default.PrintLines(ui.SGR(ui.Yellow, fmt.Sprintf("build in cog: %s\n", cogfs.Info())))
		c.fsopt.CogFS = cogfs
	}
	if c.cartfsEndpoint != "" {
		cartfs, err := cartfsutil.New(ctx, c.cartfsEndpoint)
		if err != nil {
			return nil, nil, err
		}
		ui.Default.PrintLines(ui.SGR(ui.Yellow, "build on cartfs\n"))
		c.fsopt.CartFS = cartfs
	}
	if c.abfsEndpoint != "" {
		abfs, err := abfsutil.New(ctx, c.abfsEndpoint, buildPath.WorkspaceRoot)
		if err != nil {
			return nil, nil, err
		}
		ui.Default.PrintLines(ui.SGR(ui.Yellow, "build on abfs\n"))
		c.fsopt.ABFS = abfs
	}
	c.fsopt.FSMonitor = initFSMonitor(ctx, buildPath.WorkspaceRoot)

	hashFS, err := hashfs.New(ctx, *c.fsopt)
	if err != nil {
		return nil, nil, err
	}
	close := func(targets []string, err error) {
		shouldSetTargets := !c.dryRun && c.subtool == "" && !c.prepare && err == nil
		hashFS.SetBuildTargets(ctx, targets, shouldSetTargets)
		cerr := hashFS.Close(ctx)
		if cerr != nil {
			slog.ErrorContext(ctx, "close hashfs", "err", cerr)
		}
	}
	return hashFS, close, nil
}

func isBuildError(err error) bool {
	if _, ok := errors.AsType[execute.ExitError](err); ok {
		return true
	}
	if _, ok := errors.AsType[build.DepsError](err); ok {
		return true
	}
	return false
}

func isInfraError(err error) bool {
	if _, ok := errors.AsType[cred.AuthError](err); ok {
		return true
	}
	if errors.Is(err, reapi.ErrBadPlatformContainerImage) {
		return true
	}
	if _, ok := errors.AsType[reapi.LookupError](err); ok {
		return true
	}
	switch status.Code(err) {
	case codes.Unauthenticated, codes.PermissionDenied:
		return true
	}
	return false
}
