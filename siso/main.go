// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Siso is a Ninja-compatible build system optimized for remote execution.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"runtime/trace"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/subcommands"

	"go.chromium.org/build/siso/auth/cred"
	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/o11y/sisolog"
	"go.chromium.org/build/siso/subcmd/auth"
	"go.chromium.org/build/siso/subcmd/checkstuck"
	"go.chromium.org/build/siso/subcmd/collector"
	"go.chromium.org/build/siso/subcmd/fetch"
	"go.chromium.org/build/siso/subcmd/fscmd"
	"go.chromium.org/build/siso/subcmd/isolate"
	"go.chromium.org/build/siso/subcmd/metricscmd"
	"go.chromium.org/build/siso/subcmd/ninja"
	"go.chromium.org/build/siso/subcmd/ninjafrontend"
	"go.chromium.org/build/siso/subcmd/ps"
	"go.chromium.org/build/siso/subcmd/query"
	"go.chromium.org/build/siso/subcmd/recall"
	"go.chromium.org/build/siso/subcmd/report"
	"go.chromium.org/build/siso/subcmd/sandbox"
	"go.chromium.org/build/siso/subcmd/scandeps"
	"go.chromium.org/build/siso/subcmd/spawnhelper"
	"go.chromium.org/build/siso/subcmd/version"
	"go.chromium.org/build/siso/subcmd/webui"
	"go.chromium.org/build/siso/ui"

	_ "net/http/pprof" // import to let pprof register its HTTP handlers
)

var (
	pprofAddr          string
	cpuprofile         string
	memprofile         string
	memprofileInterval time.Duration
	memprofileGC       bool
	mutexprofile       string
	blockprofile       string
	blockprofRate      int
	mutexprofFrac      int
	traceFile          string
)

const versionID = "v1.6.16"
const versionStr = "siso " + versionID

func main() {
	// Wraps sisoMain() because os.Exit() doesn't wait defers.
	os.Exit(sisoMain())
}

func sisoMain() int {
	flag.CommandLine.Usage = func() {
		w := flag.CommandLine.Output()
		fmt.Fprint(w, `
Usage: siso [flags] [command] [arguments]

e.g.
 $ siso ninja -C out/Default

`)
		fmt.Fprintf(w, "important flags of %s:\n", os.Args[0])

		f := flag.Lookup("credential_helper")
		fmt.Fprintf(w, `  -credential_helper path
    %s
    (default %q)
`, f.Usage, f.DefValue)
		f = flag.Lookup("version")
		fmt.Fprintf(w, `  -version
   %s
`, f.Usage)
		fmt.Fprintf(flag.CommandLine.Output(), `
Use "siso help" to display commands.
Use "siso help [command]" for more information about a command.
Use "siso flags" to display all flags.
`)
	}

	flag.StringVar(&pprofAddr, "pprof_addr", "", `listen address for "go tool pprof". e.g. "localhost:6060"`)
	flag.StringVar(&cpuprofile, "cpuprofile", "", "write cpu profile to this file")
	flag.StringVar(&memprofile, "memprofile", "", "write memory profile to this file")
	flag.DurationVar(&memprofileInterval, "memprofile_interval", 0, `if non-zero, dump heap profiles at this interval to rolling files derived from -memprofile (e.g. "siso-memory.0001.pprof"); the bare -memprofile path is not written.`)
	flag.BoolVar(&memprofileGC, "memprofile_gc", true, "run runtime.GC() before each heap profile dump for a cleaner inuse view")
	flag.StringVar(&mutexprofile, "mutexprofile", "", "write mutex profile to this file")
	flag.StringVar(&blockprofile, "blockprofile", "", "write block profile to this file")
	flag.IntVar(&blockprofRate, "blockprof_rate", 0, "block profile rate")
	flag.IntVar(&mutexprofFrac, "mutexprof_frac", 0, "mutex profile fraction")
	flag.StringVar(&traceFile, "trace", "", `go trace output for "go tool trace"`)

	credHelperFlag := "__default__"
	flag.StringVar(&credHelperFlag, "credential_helper", credHelperFlag, `path to a credential helper.
    see https://github.com/EngFlow/credential-helper-spec/blob/main/spec.md
    "luci-auth" uses luci-auth.
    "gcloud" uses gcloud.
    "google-application-default" or "" uses Google Application Default Credentials.
    "mTLS" disables per RPC credentials.
    environment variable SISO_CREDENTIAL_HELPER sets default value.`)

	var printVersion bool
	flag.BoolVar(&printVersion, "version", false, "print version")

	sisolog.RegisterFlags(flag.CommandLine)
	flag.Parse()
	sisolog.SyncGlogFlags()
	sisolog.InstallDefault()

	ctx := context.Background()
	// Flush and close the local log on exit to not lose any messages.
	defer func() { _ = sisolog.Close() }()

	// Print a stack trace when a panic occurs.
	defer func() {
		if r := recover(); r != nil {
			sisolog.FatalContext(ctx, "panic", "panic", r)
		}
	}()

	// authOpts is a function because creating it has overhead that
	// we don't want to incur on subcmds that don't require it.
	authOpts := sync.OnceValue(func() cred.Options {
		credHelper := credHelperFlag
		if credHelperFlag == "__default__" {
			credHelper = cred.DefaultCredentialHelper()
		}
		return cred.AuthOpts(credHelper)
	})
	if printVersion {
		return int(version.Cmd(versionStr, authOpts).Execute(ctx, flag.CommandLine))
	}
	initTopLevelLogDir(flag.Arg(0))
	if blockprofile != "" && blockprofRate == 0 {
		blockprofRate = 1
	}
	if mutexprofile != "" && mutexprofFrac == 0 {
		mutexprofFrac = 1
	}
	if blockprofRate > 0 {
		runtime.SetBlockProfileRate(blockprofRate)
	}
	if mutexprofFrac > 0 {
		runtime.SetMutexProfileFraction(mutexprofFrac)
	}

	// Start an HTTP server that can be used to profile Siso during runtime.
	if pprofAddr != "" {
		// https://pkg.go.dev/net/http/pprof
		fmt.Fprintf(os.Stderr, "pprof is enabled, listening at http://%s/debug/pprof/\n", pprofAddr)
		go func() {
			slog.InfoContext(ctx, "pprof http listener", "err", http.ListenAndServe(pprofAddr, nil))
		}()
		defer func() {
			fmt.Fprintf(os.Stderr, "pprof is still listening at http://%s/debug/pprof/\n", pprofAddr)
			fmt.Fprintln(os.Stderr, "Press Ctrl-C to terminate the process")
			sigch := make(chan os.Signal, 1)
			signal.Notify(sigch, os.Interrupt, syscall.SIGTERM)
			<-sigch
		}()
	}

	// Save a CPU profile to disk on exit.
	if cpuprofile != "" {
		f, err := os.Create(cpuprofile)
		if err != nil {
			sisolog.FatalContext(ctx, "failed to create cpuprofile file", "err", err)
		}
		defer func() {
			if err := f.Close(); err != nil {
				slog.ErrorContext(ctx, "failed to close cpuprofile file", "err", err)
			}
		}()
		err = pprof.StartCPUProfile(f)
		if err != nil {
			sisolog.FatalContext(ctx, "failed to start CPU profiler", "err", err)
		}
		defer pprof.StopCPUProfile()
	}

	// Save a heap profile to disk on exit, or periodically to rolling files.
	if memprofile != "" {
		if memprofileInterval > 0 {
			stop := startPeriodicMemprofile(memprofile, memprofileInterval, memprofileGC)
			defer stop()
		} else {
			f, err := os.Create(memprofile)
			if err != nil {
				sisolog.FatalContext(ctx, "failed to create memprofile file", "err", err)
			}
			defer func() {
				if memprofileGC {
					runtime.GC()
				}
				if err := pprof.WriteHeapProfile(f); err != nil {
					slog.ErrorContext(ctx, "failed to write heap profile", "err", err)
				}
				if err := f.Close(); err != nil {
					slog.ErrorContext(ctx, "failed to close memprofile file", "err", err)
				}
			}()
		}
	}

	// Save a mutex profile to disk on exit.
	if mutexprofile != "" {
		f, err := os.Create(mutexprofile)
		if err != nil {
			sisolog.FatalContext(ctx, "failed to create mutexprofile file", "err", err)
		}
		defer func() {
			if err := pprof.Lookup("mutex").WriteTo(f, 0); err != nil {
				slog.ErrorContext(ctx, "failed to write mutex profile", "err", err)
			}
			if err := f.Close(); err != nil {
				slog.ErrorContext(ctx, "failed to close mutexprofile file", "err", err)
			}
		}()
	}

	// Save a block profile to disk on exit.
	if blockprofile != "" {
		f, err := os.Create(blockprofile)
		if err != nil {
			sisolog.FatalContext(ctx, "failed to create blockprofile file", "err", err)
		}
		defer func() {
			if err := pprof.Lookup("block").WriteTo(f, 0); err != nil {
				slog.ErrorContext(ctx, "failed to write block profile", "err", err)
			}
			if err := f.Close(); err != nil {
				slog.ErrorContext(ctx, "failed to close blockprofile file", "err", err)
			}
		}()
	}

	// Save a go trace to disk during execution.
	if traceFile != "" {
		fmt.Fprintf(os.Stderr, "enable go trace in %q\n", traceFile)
		f, err := os.Create(traceFile)
		if err != nil {
			sisolog.FatalContext(ctx, "Failed to create go trace output file", "err", err)
		}
		defer func() {
			fmt.Fprintf(os.Stderr, "go trace: go tool trace %s\n", traceFile)
			if err := f.Close(); err != nil {
				slog.ErrorContext(ctx, "Failed to close go trace output file", "err", err)
			}
		}()
		if err := trace.Start(f); err != nil {
			sisolog.FatalContext(ctx, "Failed to start go trace", "err", err)
		}
		defer trace.Stop()
	}

	// Initialize the UI and ensure we restore the state of the terminal upon exit.
	// Skip for check-stuck so an out-of-process exit observer does not race with
	// its parent on Windows console mode.
	if flag.Arg(0) != "check-stuck" {
		ui.Init()
		defer ui.Restore()
	}

	for _, entry := range subcommandsList(authOpts) {
		subcommands.Register(entry.cmd, entry.group)
	}

	return int(subcommands.Execute(ctx))
}

// initTopLevelLogDir normalizes a relative top-level -log_dir against the
// startup working directory before any subcommand chdirs, and opens a local
// log file in that directory for non-ninja, non-isolate subcommands unless
// -logtostderr is set.
func initTopLevelLogDir(subcmd string) {
	dir := sisolog.LogDir()
	if dir == "" {
		return
	}
	if !filepath.IsAbs(dir) {
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
			sisolog.SetLogDir(dir)
		}
	}
	if sisolog.LogToStderr() {
		return
	}
	switch subcmd {
	case "", "ninja", "isolate", "version", "help", "flags", "commands", "check-stuck", "spawn-helper", "landlock":
		return
	}
	known := false
	for _, entry := range subcommandsList(nil) {
		if entry.cmd.Name() == subcmd {
			known = true
			break
		}
	}
	if !known {
		return
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		fmt.Fprintf(os.Stderr, "failed to create log_dir %q: %v\n", dir, err)
		return
	}
	if _, _, err := sisolog.CreateLocalLogFile(dir, fmt.Sprintf("siso_%s.*.INFO", subcmd)); err != nil {
		fmt.Fprintf(os.Stderr, "failed to open log file in %q: %v\n", dir, err)
	}
}

type subcommandEntry struct {
	cmd   subcommands.Command
	group string
}

func subcommandsList(authOpts func() cred.Options) []subcommandEntry {
	return []subcommandEntry{
		{cmd: ninja.Cmd(authOpts, versionID), group: ""},

		{cmd: recall.Cmd(authOpts), group: "reapi"},
		{cmd: fetch.Cmd(authOpts), group: "reapi"},
		{cmd: isolate.Cmd(authOpts), group: "reapi"},

		{cmd: fscmd.Cmd(authOpts), group: "investigation"},
		{cmd: metricscmd.Cmd(), group: "investigation"},
		{cmd: ps.Cmd(), group: "investigation"},
		{cmd: query.Cmd(), group: "investigation"},
		{cmd: report.Cmd(), group: "investigation"},
		{cmd: webui.Cmd(versionID), group: "investigation"},

		{cmd: auth.CheckCmd(authOpts), group: "auth"},
		{cmd: auth.LoginCmd(authOpts), group: "auth"},
		{cmd: auth.LogoutCmd(authOpts), group: "auth"},

		{cmd: ninjafrontend.Cmd(), group: "debugging"},
		{cmd: sandbox.Cmd(), group: "debugging"},
		{cmd: scandeps.Cmd(), group: "debugging"},

		{cmd: checkstuck.Cmd(), group: "internal-helper"},
		{cmd: collector.Cmd(authOpts, versionID), group: "internal-helper"},
		{cmd: spawnhelper.Cmd(), group: "internal-helper"},
		{cmd: build.LandlockCmd(), group: "internal-helper"},

		{cmd: subcommands.FlagsCommand(), group: "command-help"},
		{cmd: subcommands.HelpCommand(), group: "command-help"},
		{cmd: version.Cmd(versionStr, authOpts), group: "command-help"},
	}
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
			slog.Error("failed to create memprofile file", "path", path, "err", err)
			return
		}
		defer func() {
			if err := f.Close(); err != nil {
				slog.Error("failed to close memprofile file", "path", path, "err", err)
			}
		}()
		if gc {
			runtime.GC()
		}
		if err := pprof.WriteHeapProfile(f); err != nil {
			slog.Error("failed to write heap profile", "path", path, "err", err)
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
