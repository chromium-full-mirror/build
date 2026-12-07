// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Kajiya is an RBE-compatible REAPI backend implementation used as a testing
// server during development of Chromium's new build tooling. It is not meant
// for production use, but can be very useful for local testing of any remote
// execution related code.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"runtime/trace"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/term"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/reflection"

	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/actioncache"
	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/capabilities"
	"go.chromium.org/build/kajiya/execution"
	"go.chromium.org/build/kajiya/execution/localexec"
	"go.chromium.org/build/kajiya/execution/routingexec"
	"go.chromium.org/build/kajiya/execution/upstreamexec"
	"go.chromium.org/build/kajiya/fileio"
	"go.chromium.org/build/kajiya/log"
	"go.chromium.org/build/kajiya/server"

	_ "net/http/pprof" // import to let pprof register its HTTP handlers
)

// defaultGoMaxProcsCap caps the GOMAXPROCS that Kajiya starts with, to reduce
// the runtime's competition with the actions for the CPUs. -gomaxprocs or the
// GOMAXPROCS environment variable overrides it. The cap changes nothing where
// GOMAXPROCS starts at 64 or less.
const defaultGoMaxProcsCap = 64

var (
	dataDir                = flag.String("dir", getDefaultDataDir(), "the directory to store our data in")
	listen                 = flag.String("listen", "localhost:50051", "the address to listen on (e.g. localhost:50051 or unix:///tmp/kajiya.sock)")
	enableCache            = flag.Bool("cache", true, "whether to enable the action cache service")
	enableExecution        = flag.Bool("execution", true, "whether to enable the execution service")
	pprofAddr              = flag.String("pprof_addr", "", `listen address for "go tool pprof". e.g. "localhost:6060"`)
	goMaxProcs             = flag.Int("gomaxprocs", 0, "set Kajiya's GOMAXPROCS without changing default action concurrency (0 caps the startup value at 64 unless GOMAXPROCS is set in the environment)")
	cpuprofile             = flag.String("cpuprofile", "", "write cpu profile to file")
	memprofile             = flag.String("memprofile", "", "write memory profile to this file")
	memprofileInterval     = flag.Duration("memprofile_interval", 0, `if non-zero, dump heap profiles at this interval to rolling files derived from -memprofile (e.g. "kajiya-memory.0001.pprof"); the bare -memprofile path is not written.`)
	memprofileGC           = flag.Bool("memprofile_gc", true, "run runtime.GC() before each heap profile dump for a cleaner inuse view")
	mutexprofile           = flag.String("mutexprofile", "", "write mutex profile to this file")
	blockprofile           = flag.String("blockprofile", "", "write block profile to this file")
	blockprofRate          = flag.Int("blockprof_rate", 0, "block profile rate")
	mutexprofFrac          = flag.Int("mutexprof_frac", 0, "mutex profile fraction")
	traceFile              = flag.String("trace", "", `go trace output for "go tool trace"`)
	tlsCertFile            = flag.String("tls_cert_file", "", "TLS certificate file")
	tlsKeyFile             = flag.String("tls_key_file", "", "TLS key file")
	sandboxStrategy        = flag.String("sandbox", defaultSandboxStrategy(), "sandbox strategy to use (one of: files, overlayfs, nested-overlayfs, fuse)")
	quiet                  = flag.Bool("quiet", false, "if true, print only warnings and errors in log output")
	maxRecvMsgSize         = flag.Int("max_recv_msg_size", 0, "maximum size of a single gRPC message that can be received")
	maxBatchTotalSizeBytes = flag.Int64("max_batch_total_size_bytes", 10*1024*1024, "maximum combined uncompressed size of blobs in batch requests (0 means unlimited)")
	digestFunctions        = flag.String("digest_functions", "sha256", "comma-separated list of digest functions to advertise and accept (e.g. sha256,blake3); md5 and murmur3 cannot be enabled together")

	enableChunkedBlobs = flag.Bool("enable_chunked_blobs", false, "enable chunked blob. e.g. SpliceBlob and SplitBlob")

	// https://github.com/bazelbuild/remote-apis/blob/v2.12.0/build/bazel/remote/execution/v2/remote_execution.proto#L2383
	fastCDC2020AvgChunkSizeBytes = flag.Uint64("fast_cdc_2020_avg_chunk_size_bytes", 512*1024, "average (expected) chunk size for the FastCDC chunking altorithm")
	fastCDC2020Seed              = flag.Uint64("fast_cdc_2020_seed", 0, "seed for the FastCDC mask generation")

	// https://github.com/bazelbuild/remote-apis/blob/v2.12.0/build/bazel/remote/execution/v2/remote_execution.proto#L2414
	repMaxCDCMinChunkSizeBytes = flag.Uint64("rep_max_cdc_min_chunk_size_bytes", 256*1024, "minimum chunk size for the RepMaxCDC chunking algorithm")
	repMaxCDCHorizonSizeBytes  = flag.Uint64("rep_max_cdc_horizon_size_bytes", 8*256*1024, "lookahead window for the finding optimal cutting points for RepMaxCDC chunking algorithm")

	skipCASValidation         = flag.Bool("skip_cas_validation", false, "skip CAS integrity validation on startup (faster startup, but won't detect corrupted blobs)")
	allowHostFS               = flag.Bool("allow_host_fs", false, "allow actions without a container image to run with access to the host filesystem")
	allowNetwork              = flag.Bool("allow_network", false, "run actions in the host's network namespace instead of a new one, which gives them network access and saves creating a namespace per action (Linux only)")
	traceInputs               = flag.Bool("trace_inputs", false, "trace which input files each action opens and report as auxiliary metadata (FuseFS sandbox only)")
	upstreamProxy             = flag.Bool("upstream_proxy", false, "if true, proxy Execute requests to an upstream REAPI backend instead of running them locally")
	upstreamREAPI             = flag.String("upstream_reapi", "remotebuildexecution.googleapis.com:443", "upstream REAPI endpoint to proxy Execute requests to (used when --upstream_proxy is set)")
	upstreamInstance          = flag.String("upstream_instance", "projects/rbe-chromium-untrusted/instances/default_instance", "upstream REAPI instance name (used when --upstream_proxy is set)")
	upstreamInsecure          = flag.Bool("upstream_insecure", false, "skip OAuth2/TLS and dial the upstream over plain gRPC, for an upstream on a trusted network")
	localMnemonics            = flag.String("local_mnemonics", "", `comma-separated list of action mnemonics (e.g. "CppLink") to execute in the local sandbox instead of forwarding upstream (requires -upstream_proxy)`)
	localPlatformProperties   = flag.String("local_platform_properties", "", "comma-separated list of name=value platform properties; actions whose platform contains any of them run in the local sandbox instead of forwarding upstream (requires -upstream_proxy)")
	actionNUMAScheduling      = flag.Bool("action_numa_scheduling", runtime.GOOS == "linux", "pin each local action process tree to one NUMA node (Linux only)")
	localJobs                 = flag.Int("local_jobs", 0, "maximum concurrent local executions, including locally routed actions in -upstream_proxy mode (0 defaults to min(physical cores, startup GOMAXPROCS))")
	defaultActionTimeout      = flag.Duration("default_action_timeout", 15*time.Minute, "wall-clock timeout applied to actions that don't set Action.timeout (local execution only)")
	simulateEmptyCAS          = flag.Bool("simulate_empty_cas", false, "benchmark mode: show each client invocation (tool_invocation_id) an empty CAS until it uploads or receives each blob")
	simulateIsolatedCAS       = flag.Bool("simulate_isolated_cas", false, "benchmark mode: with -simulate_empty_cas, isolate each REAPI instance name of a client invocation into its own CAS view")
	simulateActionCacheMisses = flag.Bool("simulate_action_cache_misses", false, "benchmark mode: make GetActionResult and ListActions report every lookup as a cache miss while Execute still uses the action cache")
	simulateExecutionTime     = flag.Bool("simulate_execution_time", false, "benchmark mode: delay Execute cache hits by the cached worker duration while holding a slot and report them as uncached (pair with -simulate_action_cache_misses for GetActionResult clients)")
	strictClientDedupe        = flag.Bool("strict_client_dedupe", false, "diagnostic: log an error when a client invocation repeats a blob lookup or upload without affecting responses")

	sb localexec.SandboxStrategy

	// localMnemonicsList and localProps select the actions that proxy mode
	// runs locally. run parses them from the flags before createServer reads
	// them, as it does sb.
	localMnemonicsList []string
	localProps         []routingexec.PlatformProperty

	// localRouting reports whether proxy mode runs the actions that
	// localMnemonicsList or localProps select in the local sandbox.
	localRouting bool
)

func getDefaultDataDir() string {
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(cacheDir, "kajiya")
}

// defaultSandboxStrategy returns the best available sandbox strategy for the
// current platform. On Linux it defaults to overlayfs rather than fuse, which
// is affected by a FUSE kernel bug.
func defaultSandboxStrategy() string {
	if runtime.GOOS != "linux" {
		return "files"
	}

	return "overlayfs"
}

func main() {
	os.Exit(run(context.Background()))
}

func run(ctx context.Context) int {
	flag.Parse()

	level := slog.LevelInfo
	if *quiet {
		level = slog.LevelWarn
	}
	slog.SetDefault(slog.New(log.NewPrettyHandler(os.Stderr, &slog.HandlerOptions{
		Level: level,
	})))

	// Let child processes, such as nsjail and the actions, open as many files
	// as the hard limit allows.
	raiseOpenFileLimit()

	// Check -gomaxprocs, which run applies once the server exists.
	if err := checkGoMaxProcsFlag(*goMaxProcs); err != nil {
		slog.Error("invalid flag", "error", err)
		return 2
	}

	// Parse the local-routing flags, which only proxy mode uses.
	localMnemonicsList = splitList(*localMnemonics)
	props, err := parsePlatformProperties(*localPlatformProperties)
	if err != nil {
		slog.Error("invalid flag", "error", err)
		return 2
	}
	localProps = props
	hasSelectors := len(localMnemonicsList) > 0 || len(localProps) > 0
	localRouting = *upstreamProxy && hasSelectors
	if !*upstreamProxy && hasSelectors {
		slog.Warn("ignoring -local_mnemonics/-local_platform_properties without -upstream_proxy")
	}

	// Validate -local_jobs.
	if err := checkLocalJobsFlag(*localJobs); err != nil {
		slog.Error("invalid flag", "error", err)
		return 2
	}

	// Validate -max_batch_total_size_bytes.
	if err := checkMaxBatchTotalSizeBytesFlag(*maxBatchTotalSizeBytes); err != nil {
		slog.Error("invalid flag", "error", err)
		return 2
	}

	// Validate the sandbox strategy flag wherever actions run locally: in
	// local mode, and in proxy mode with local routing.
	if !*upstreamProxy || localRouting {
		if *sandboxStrategy == "files" {
			sb = localexec.Files
		} else if *sandboxStrategy == "overlayfs" && runtime.GOOS == "linux" {
			sb = localexec.OverlayFS
		} else if *sandboxStrategy == "nested-overlayfs" && runtime.GOOS == "linux" {
			sb = localexec.NestedOverlayFS
		} else if *sandboxStrategy == "fuse" && runtime.GOOS == "linux" {
			sb = localexec.FuseFS
		} else {
			slog.Error("invalid sandbox strategy", "name", *sandboxStrategy)
			flag.Usage()
			return 2
		}
	}

	if *upstreamProxy {
		// Warn about the local-execution flags, which proxy mode ignores
		// unless it runs some actions locally.
		if !localRouting {
			var ignored []string
			for _, name := range []string{"local_jobs", "sandbox", "allow_host_fs", "allow_network", "trace_inputs", "action_numa_scheduling", "default_action_timeout"} {
				if isFlagSet(name) {
					ignored = append(ignored, "-"+name)
				}
			}
			if len(ignored) > 0 {
				slog.Warn("ignoring local-execution flags in upstream proxy mode without -local_mnemonics or -local_platform_properties",
					"flags", ignored,
					"upstream_reapi", *upstreamREAPI)
			}
		}
		if *upstreamREAPI == "" {
			slog.Error("--upstream_proxy is set but --upstream_reapi is empty")
			return 2
		}
	}

	// Reset the umask to a known value, so we know which permissions newly
	// created files and directories will have.
	fileio.ResetUmask()

	if *blockprofile != "" && *blockprofRate == 0 {
		*blockprofRate = 1
	}
	if *mutexprofile != "" && *mutexprofFrac == 0 {
		*mutexprofFrac = 1
	}
	if *blockprofRate > 0 {
		runtime.SetBlockProfileRate(*blockprofRate)
	}
	if *mutexprofFrac > 0 {
		runtime.SetMutexProfileFraction(*mutexprofFrac)
	}

	// Enable CPU profiling if requested.
	if *cpuprofile != "" {
		slog.Info("CPU profile logging to file", "path", *cpuprofile)
		f, err := os.Create(*cpuprofile)
		if err != nil {
			slog.Error("failed to create file for CPU profile", "error", err)
			return 1
		}
		err = pprof.StartCPUProfile(f)
		if err != nil {
			_ = f.Close()
			slog.Error("failed to start CPU profiler", "error", err)
			return 1
		}
		defer func() {
			pprof.StopCPUProfile()
			if err := f.Close(); err != nil {
				slog.Error("failed to close CPU profile file", "error", err)
			}
		}()
	}

	// Save a heap profile to disk on exit, or periodically to rolling files.
	if *memprofile != "" {
		if *memprofileInterval > 0 {
			stop := startPeriodicMemprofile(*memprofile, *memprofileInterval, *memprofileGC)
			defer stop()
		} else {
			f, err := os.Create(*memprofile)
			if err != nil {
				slog.Error("failed to create memprofile file", "error", err)
				return 1
			}
			defer func() {
				if *memprofileGC {
					runtime.GC()
				}
				if err := pprof.WriteHeapProfile(f); err != nil {
					slog.Error("failed to write heap profile", "error", err)
				}
				if err := f.Close(); err != nil {
					slog.Error("failed to close memprofile file", "error", err)
				}
			}()
		}
	}

	// Save a mutex profile to disk on exit.
	if *mutexprofile != "" {
		f, err := os.Create(*mutexprofile)
		if err != nil {
			slog.Error("failed to create mutexprofile file", "error", err)
			return 1
		}
		defer func() {
			if err := pprof.Lookup("mutex").WriteTo(f, 0); err != nil {
				slog.Error("failed to write mutex profile", "error", err)
			}
			if err := f.Close(); err != nil {
				slog.Error("failed to close mutexprofile file", "error", err)
			}
		}()
	}

	// Save a block profile to disk on exit.
	if *blockprofile != "" {
		f, err := os.Create(*blockprofile)
		if err != nil {
			slog.Error("failed to create blockprofile file", "error", err)
			return 1
		}
		defer func() {
			if err := pprof.Lookup("block").WriteTo(f, 0); err != nil {
				slog.Error("failed to write block profile", "error", err)
			}
			if err := f.Close(); err != nil {
				slog.Error("failed to close blockprofile file", "error", err)
			}
		}()
	}

	// Save a go trace to disk during execution.
	if *traceFile != "" {
		slog.Info("enabling go trace", "path", *traceFile)
		f, err := os.Create(*traceFile)
		if err != nil {
			slog.Error("failed to create go trace output file", "error", err)
			return 1
		}
		defer func() {
			slog.Info("go trace written", "command", fmt.Sprintf("go tool trace %s", *traceFile))
			if err := f.Close(); err != nil {
				slog.Error("failed to close go trace output file", "error", err)
			}
		}()
		if err := trace.Start(f); err != nil {
			slog.Error("failed to start go trace", "error", err)
			return 1
		}
		defer trace.Stop()
	}

	// Start an HTTP server that can be used to profile Kajiya during runtime if requested.
	if *pprofAddr != "" {
		// https://pkg.go.dev/net/http/pprof
		slog.Info("pprof is enabled", "url", fmt.Sprintf("http://%s/debug/pprof/", *pprofAddr))
		go func() {
			if err := http.ListenAndServe(*pprofAddr, nil); !errors.Is(err, http.ErrServerClosed) {
				slog.Error("pprof server failed", "error", err)
			}
		}()
		defer func() {
			if !keepPprofAfterShutdown(os.Stdin) {
				return
			}
			slog.Info("pprof is still listening", "url", fmt.Sprintf("http://%s/debug/pprof/", *pprofAddr))
			slog.Info("press Ctrl-C to terminate the process")
			sigch := make(chan os.Signal, 1)
			signal.Notify(sigch, os.Interrupt, syscall.SIGTERM)
			<-sigch
		}()
	}

	// Ensure our data directory exists.
	if *dataDir == "" {
		slog.Error("no data directory specified")
		flag.Usage()
		return 2
	}
	slog.Info("using data directory", "dir", *dataDir)
	if err := os.MkdirAll(*dataDir, 0755); err != nil {
		slog.Error("failed to create data directory", "error", err)
		return 1
	}

	// Listen on the specified address.
	network, addr := parseAddress(*listen)
	listener, err := net.Listen(network, addr)
	if err != nil {
		slog.Error("failed to listen", "error", err)
		return 1
	}
	slog.Info("gRPC listening", "address", listener.Addr())

	// Create the gRPC server and register the services. Canceling ctx makes
	// the execution service fail the queued operations.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	grpcServer, cleanupServer, err := createServer(ctx, *dataDir)
	if err != nil {
		slog.Error("failed to create server", "error", err)
		return 1
	}

	// Limit the Go runtime's parallelism for Kajiya's own goroutines. This
	// comes after createServer, because the executors size their default
	// action concurrency from GOMAXPROCS, and the actions run in processes
	// of their own that the cap shouldn't limit.
	previousGoMaxProcs := configureGoMaxProcs(*goMaxProcs)
	slog.Info("Go runtime parallelism configured",
		"gomaxprocs", runtime.GOMAXPROCS(0),
		"previous", previousGoMaxProcs,
		"flag", *goMaxProcs)

	// Serve until interrupted or Serve fails, draining RPCs before cleanup.
	if err := serveAndShutdown(grpcServer, listener, cancel, cleanupServer, HandleInterrupt); err != nil {
		slog.Error("gRPC failed to serve", "error", err)
		return 1
	}

	return 0
}

// checkGoMaxProcsFlag returns an error if n, the value of -gomaxprocs, is
// negative.
func checkGoMaxProcsFlag(n int) error {
	if n < 0 {
		return fmt.Errorf("-gomaxprocs must be non-negative, got %d", n)
	}
	return nil
}

// configureGoMaxProcs sets GOMAXPROCS to n if positive, or caps it at
// defaultGoMaxProcsCap unless GOMAXPROCS is set in the environment, returning
// the previous value without calling runtime.GOMAXPROCS unnecessarily.
func configureGoMaxProcs(n int) (previous int) {
	previous = runtime.GOMAXPROCS(0)
	switch {
	case n > 0:
		runtime.GOMAXPROCS(n)
	case previous > defaultGoMaxProcsCap && !goMaxProcsFromEnv():
		runtime.GOMAXPROCS(defaultGoMaxProcsCap)
	}
	return previous
}

// goMaxProcsFromEnv reports whether the GOMAXPROCS environment variable sets
// the startup GOMAXPROCS. Like the runtime, it accepts only a positive
// decimal integer that fits in 32 bits.
func goMaxProcsFromEnv() bool {
	n, err := strconv.ParseInt(os.Getenv("GOMAXPROCS"), 10, 32)
	return err == nil && n > 0
}

// keepPprofAfterShutdown reports whether stdin is a terminal, in which case
// run keeps pprof alive after shutdown until a second SIGINT or SIGTERM.
func keepPprofAfterShutdown(stdin *os.File) bool {
	return term.IsTerminal(int(stdin.Fd()))
}

// keepaliveEnforcementPolicy allows client keepalive pings every 10s, even
// without an active stream, so long idle connections don't hit GOAWAY.
var keepaliveEnforcementPolicy = keepalive.EnforcementPolicy{
	MinTime:             10 * time.Second,
	PermitWithoutStream: true,
}

// parseAddress parses the listen address from the command line flag.
// The address can be a TCP address (e.g. localhost:50051) or a Unix domain socket (e.g. unix:///tmp/kajiya.sock).
func parseAddress(addr string) (string, string) {
	network := "tcp"
	if strings.HasPrefix(addr, "unix://") {
		network = "unix"
		addr = addr[len("unix://"):]
	}
	return network, addr
}

// createServer creates a new gRPC server and registers the services.
// The returned cleanup function releases resources after waiting for the
// execution service's operations, so it should be called on shutdown once the
// server has stopped and ctx is canceled.
func createServer(ctx context.Context, dataDir string) (*grpc.Server, func(), error) {
	cleanup := func() {}
	addCleanup := func(fn func()) {
		prev := cleanup
		cleanup = func() {
			fn()
			prev()
		}
	}
	ok := false
	defer func() {
		if !ok {
			cleanup()
		}
	}()

	// If either the cert or key file is specified, both must be.
	if (*tlsCertFile == "") != (*tlsKeyFile == "") {
		return nil, nil, fmt.Errorf("both --tls_cert_file and --tls_key_file must be specified")
	}

	fns, err := server.ParseDigestFunctions(*digestFunctions)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid -digest_functions: %w", err)
	}

	cfg := server.Config{
		MaxBatchTotalSizeBytes: *maxBatchTotalSizeBytes,
		MaxRecvMsgSize:         *maxRecvMsgSize,
		DigestFunctions:        fns,
	}
	if cfg.MaxRecvMsgSize == 0 {
		cfg.MaxRecvMsgSize = cfg.RecommendedMaxRecvMsgSize()
		slog.Info("using gRPC max receive message size", "size", cfg.MaxRecvMsgSize)
	} else if cfg.MaxRecvMsgSize < cfg.RecommendedMaxRecvMsgSize() {
		slog.Warn("gRPC max receive message size is too small, consider increasing your -max_recv_msg_size",
			"got", cfg.MaxRecvMsgSize, "want", cfg.RecommendedMaxRecvMsgSize())
	}
	if *enableChunkedBlobs {
		cfg.EnableChunkedBlobs = true
		cfg.FastCDC_2020Params = &repb.FastCdc2020Params{
			AvgChunkSizeBytes: *fastCDC2020AvgChunkSizeBytes,
			Seed:              uint32(*fastCDC2020Seed),
		}
		cfg.RepMaxCDCParams = &repb.RepMaxCdcParams{
			MinChunkSizeBytes: *repMaxCDCMinChunkSizeBytes,
			HorizonSizeBytes:  *repMaxCDCHorizonSizeBytes,
		}
	}

	// Create tls based credential.
	var opts []grpc.ServerOption
	if *tlsCertFile != "" {
		slog.Info("using TLS", "cert", filepath.Base(*tlsCertFile), "key", filepath.Base(*tlsKeyFile))
		creds, err := credentials.NewServerTLSFromFile(*tlsCertFile, *tlsKeyFile)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to load TLS certificate and key: %v", err)
		}
		opts = append(opts, grpc.Creds(creds))
	}
	opts = append(opts, grpc.MaxRecvMsgSize(cfg.MaxRecvMsgSize))

	// Allow keepalive pings at intervals of at least 10 seconds, also without
	// active RPCs.
	opts = append(opts, grpc.KeepaliveEnforcementPolicy(keepaliveEnforcementPolicy))

	s := grpc.NewServer(opts...)

	// Create a CAS backed by a local filesystem.
	casDir := filepath.Join(dataDir, "cas")
	cas, err := blobstore.NewWithOpts(ctx, casDir, blobstore.Options{
		Sharded:         true,
		SkipValidation:  *skipCASValidation,
		DigestFunctions: cfg.AdvertisedDigestFunctions(),
	})
	if err != nil {
		return nil, nil, err
	}

	// Share one view of the CAS per client invocation, or per invocation and
	// instance name, among the services if asked to simulate an empty CAS.
	var vp *blobstore.VirtualPresence
	if *simulateEmptyCAS {
		vp = blobstore.NewVirtualPresence(ctx, *simulateIsolatedCAS)
		slog.Warn("-simulate_empty_cas: each client invocation sees an empty CAS", "isolate_instances", *simulateIsolatedCAS)
	} else if *simulateIsolatedCAS {
		slog.Warn("ignoring -simulate_isolated_cas without -simulate_empty_cas")
	}

	// Record the blobs that each client invocation looks up and uploads if
	// asked to log repeats.
	var dc *blobstore.DedupeChecker
	if *strictClientDedupe {
		dc = blobstore.NewDedupeChecker(ctx)
		slog.Warn("-strict_client_dedupe: repeated blob lookups and uploads of a client invocation are logged as errors")
	}

	// CAS service.
	blobstore.Register(s, cas, cfg, blobstore.ServiceOptions{Presence: vp, Dedupe: dc})
	slog.Info("content-addressable storage service registered")

	// Action cache service.
	var ac *actioncache.ActionCache
	if *enableCache {
		acDir := filepath.Join(dataDir, "ac")
		ac, err = actioncache.NewWithOpts(ctx, acDir, cas, actioncache.Options{
			Sharded:         true,
			DigestFunctions: cfg.AdvertisedDigestFunctions(),
		})
		if err != nil {
			return nil, nil, err
		}

		err = actioncache.Register(s, ac, cas, cfg, actioncache.ServiceOptions{
			Presence:      vp,
			HideCacheHits: *simulateActionCacheMisses,
		})
		if err != nil {
			return nil, nil, err
		}
		if *simulateActionCacheMisses {
			slog.Warn("-simulate_action_cache_misses: GetActionResult reports every action as a cache miss, and ListActions every lookup key")
		}
		slog.Info("action cache service registered")
	} else {
		slog.Warn("action cache service disabled")
	}

	// Execution service.
	if *enableExecution {
		var executor execution.ExecutorInterface
		if *upstreamProxy {
			conn, err := upstreamexec.Dial(*upstreamREAPI, *upstreamInsecure)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to dial upstream REAPI: %w", err)
			}
			addCleanup(func() {
				if err := conn.Close(); err != nil {
					slog.Error("failed to close upstream connection", "error", err)
				}
			})
			ue, err := upstreamexec.New(ctx, conn, cas, *upstreamInstance, cfg.AdvertisedDigestFunctions())
			if err != nil {
				return nil, nil, fmt.Errorf("failed to create upstream executor: %w", err)
			}
			executor = ue
			slog.Info("execution proxied upstream",
				"endpoint", *upstreamREAPI,
				"instance", *upstreamInstance,
				"insecure", *upstreamInsecure,
				"upstream_digest_functions", ue.DigestFunctions())

			// Run the selected actions in the local sandbox and forward the
			// rest upstream.
			if localRouting {
				if err := fileio.CheckClones(dataDir); err != nil {
					return nil, nil, fmt.Errorf("local execution needs file clones: %w", err)
				}
				execDir := filepath.Join(dataDir, "exec")
				le, err := localexec.New(execDir, cas, sb, *allowHostFS, *allowNetwork, *traceInputs, *defaultActionTimeout, *localJobs)
				if err != nil {
					return nil, nil, fmt.Errorf("failed to create local executor: %w", err)
				}
				addCleanup(func() {
					if err := le.Close(); err != nil {
						slog.Error("failed to close local executor", "error", err)
					}
				})
				numaEnabled, err := setActionNUMAScheduling(le, *actionNUMAScheduling, isFlagSet("action_numa_scheduling"))
				if err != nil {
					return nil, nil, fmt.Errorf("configure -action_numa_scheduling: %w", err)
				}
				re, err := routingexec.New(ctx, le, ue, localMnemonicsList, localProps)
				if err != nil {
					return nil, nil, fmt.Errorf("failed to create routing executor: %w", err)
				}
				executor = re
				slog.Info("hybrid execution enabled: selected actions run locally",
					"local_mnemonics", localMnemonicsList,
					"local_platform_properties", localProps,
					"local_jobs", le.MaxParallelism(),
					"action_numa_scheduling", numaEnabled,
					"sandbox", *sandboxStrategy)
			}
		} else {
			if err := fileio.CheckClones(dataDir); err != nil {
				return nil, nil, fmt.Errorf("local execution needs file clones: %w", err)
			}
			execDir := filepath.Join(dataDir, "exec")
			le, err := localexec.New(execDir, cas, sb, *allowHostFS, *allowNetwork, *traceInputs, *defaultActionTimeout, *localJobs)
			if err != nil {
				return nil, nil, err
			}
			addCleanup(func() {
				if err := le.Close(); err != nil {
					slog.Error("failed to close executor", "error", err)
				}
			})
			if _, err := setActionNUMAScheduling(le, *actionNUMAScheduling, isFlagSet("action_numa_scheduling")); err != nil {
				return nil, nil, fmt.Errorf("configure -action_numa_scheduling: %w", err)
			}
			executor = le
		}

		svc, err := execution.NewService(ctx, executor, ac, cas, cfg, execution.ServiceOptions{
			Presence:              vp,
			SimulateExecutionTime: *simulateExecutionTime,
		})
		if err != nil {
			return nil, nil, err
		}
		svc.Register(s)
		// Let the operations finish before closing the executor that runs them.
		addCleanup(svc.Wait)
		if *simulateExecutionTime {
			slog.Warn("-simulate_execution_time: Execute cache hits take as long as the cached executions")
		}
		slog.Info("execution service registered")
	} else {
		slog.Warn("execution service disabled")
	}

	// Register the capabilities service.
	capabilities.Register(s, cfg, capabilities.ServiceOptions{
		ActionCache: *enableCache,
		Execution:   *enableExecution,
	})
	slog.Info("capabilities service registered")

	// Register the reflection service provided by gRPC.
	reflection.Register(s)
	slog.Info("gRPC reflection service registered")

	ok = true
	return s, cleanup, nil
}

// startPeriodicMemprofile launches a goroutine that writes a heap profile to a
// rolling file every interval. The base path's extension (if any) is preserved
// after a 4-digit sequence number, so "/tmp/m.pprof" becomes
// "/tmp/m.0001.pprof", "/tmp/m.0002.pprof", and so on. The returned function
// stops the goroutine and writes one final dump.
func startPeriodicMemprofile(base string, interval time.Duration, gc bool) func() {
	dir, file := filepath.Split(base)
	ext := filepath.Ext(file)
	stem := strings.TrimSuffix(file, ext)
	var seq atomic.Uint64
	dump := func() {
		n := seq.Add(1)
		path := filepath.Join(dir, fmt.Sprintf("%s.%04d%s", stem, n, ext))
		f, err := os.Create(path)
		if err != nil {
			slog.Error("failed to create memprofile file", "path", path, "error", err)
			return
		}
		defer func() {
			if err := f.Close(); err != nil {
				slog.Error("failed to close memprofile file", "path", path, "error", err)
			}
		}()
		if gc {
			runtime.GC()
		}
		if err := pprof.WriteHeapProfile(f); err != nil {
			slog.Error("failed to write heap profile", "path", path, "error", err)
		}
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-t.C:
				dump()
			}
		}
	}()
	return func() {
		close(stopCh)
		<-doneCh
		dump()
	}
}

// splitList splits a comma-separated flag value into trimmed, non-empty items.
func splitList(s string) []string {
	var out []string
	for p := range strings.SplitSeq(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parsePlatformProperties parses a comma-separated list of name=value platform
// properties, as -local_platform_properties takes them. Each item splits at its
// first "="; the value may be empty, but the name may not.
func parsePlatformProperties(s string) ([]routingexec.PlatformProperty, error) {
	var out []routingexec.PlatformProperty
	for _, item := range splitList(s) {
		name, value, ok := strings.Cut(item, "=")
		if !ok || name == "" {
			return nil, fmt.Errorf("invalid -local_platform_properties entry %q: want name=value", item)
		}
		out = append(out, routingexec.PlatformProperty{Name: name, Value: value})
	}
	return out, nil
}

// setActionNUMAScheduling configures NUMA scheduling on le and reports whether
// it is active. Topology errors fail only when -action_numa_scheduling was set
// explicitly; otherwise it logs a warning and disables scheduling.
func setActionNUMAScheduling(le interface{ SetActionNUMAScheduling(bool) (bool, error) }, enabled, explicit bool) (bool, error) {
	active, err := le.SetActionNUMAScheduling(enabled)
	if err == nil {
		return active, nil
	}
	if explicit {
		return false, err
	}
	slog.Warn("running local actions without NUMA scheduling", "error", err)
	_, err = le.SetActionNUMAScheduling(false)
	return false, err
}

// checkLocalJobsFlag returns an error if n, the value of -local_jobs, is
// negative.
func checkLocalJobsFlag(n int) error {
	if n < 0 {
		return fmt.Errorf("-local_jobs must be non-negative, got %d", n)
	}
	return nil
}

// checkMaxBatchTotalSizeBytesFlag returns an error if n is negative.
func checkMaxBatchTotalSizeBytesFlag(n int64) error {
	if n < 0 {
		return fmt.Errorf("-max_batch_total_size_bytes must be non-negative, got %d", n)
	}
	return nil
}

// isFlagSet reports whether the flag with the given name was set on the
// command line.
func isFlagSet(name string) bool {
	found := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}

// HandleInterrupt calls 'fn' in a separate goroutine on SIGTERM or Ctrl+C.
//
// When SIGTERM or Ctrl+C comes for a second time, logs to stderr and kills
// the process immediately via os.Exit(1).
//
// Returns a callback that can be used to remove the installed signal handlers.
func HandleInterrupt(fn func()) (stopper func()) {
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	go func() {
		handled := false
		for range ch {
			if handled {
				slog.Error("received second interrupt signal, exiting now")
				os.Exit(1)
			}
			slog.Warn("received signal, attempting graceful shutdown")
			handled = true
			go fn()
		}
	}()
	return func() {
		signal.Stop(ch)
		close(ch)
	}
}

// grpcServable is the subset of *grpc.Server used by serveAndShutdown.
type grpcServable interface {
	Serve(net.Listener) error
	GracefulStop()
	Stop()
}

// serveAndShutdown serves on listener until Serve returns or an interrupt
// triggers GracefulStop, then cancels ctx and runs cleanupServer after all RPCs
// finish draining.
func serveAndShutdown(
	srv grpcServable,
	listener net.Listener,
	cancel context.CancelFunc,
	cleanupServer func(),
	registerInterrupt func(func()) func(),
) error {
	const (
		stateRunning int32 = iota
		stateGraceful
		stateStopped
	)
	var state atomic.Int32
	gracefulDone := make(chan struct{})

	// On an interrupt, fail queued operations and drain in-flight RPCs.
	stopInterrupt := registerInterrupt(func() {
		if !state.CompareAndSwap(stateRunning, stateGraceful) {
			return
		}
		defer close(gracefulDone)
		cancel()
		srv.GracefulStop()
	})
	defer stopInterrupt()

	// Wait for GracefulStop if interrupted, or force-stop otherwise, before cleanup.
	defer func() {
		if state.CompareAndSwap(stateRunning, stateStopped) {
			srv.Stop()
		} else {
			<-gracefulDone
		}
		cancel()
		cleanupServer()
	}()

	// Start serving.
	err := srv.Serve(listener)
	if state.Load() == stateGraceful && errors.Is(err, grpc.ErrServerStopped) {
		return nil
	}
	return err
}
