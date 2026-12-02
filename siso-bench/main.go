// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Binary siso-bench compares the performance of different siso versions
// building the same project.
//
// Usage:
//
//	siso-bench --siso_source=/path/to/build --siso_commits=A,B \
//	  --project_source=/path/to/chromium/src --runs=6 --warmup_runs=1 \
//	  -- -C out/Default base
//
// Every commit in --siso_commits is built from --siso_source, then
// `siso ninja <args after -->` is run in --project_source for each of
// them. Runs of different units are interleaved to reduce the effect of
// drift (thermal throttling, caches, background load, ...) on the
// comparison. The first commit is used as the baseline.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"go.chromium.org/build/siso-bench/internal/git"
)

var (
	sisoSource    = flag.String("siso_source", "", "Path to the Siso source checkout. Either the root of the build repository or its siso/ subdirectory.")
	sisoCommits   = flag.String("siso_commits", "", "Comma-separated list of Siso git revisions to compare. The first one is the baseline.")
	projectSource = flag.String("project_source", "", "Path to the project source tree to build, e.g. /path/to/chromium/src.")
	runs          = flag.Int("runs", 6, "Number of measured runs per unit.")
	warmupRuns    = flag.Int("warmup_runs", 1, "Number of unmeasured warmup runs per unit.")
	sisoSubcmd    = flag.String("siso_subcmd", "ninja", "Siso subcommand to run. Arguments after -- are passed to it.")
	prepareCmd    = flag.String("prepare", "", "Shell command to run in --project_source before every run (not measured), e.g. 'gn clean out/Default'.")
	showOutput    = flag.Bool("show_output", false, "Show the output of Siso instead of writing it to log files. Note: Siso enables -fast_nop, -fast_local, -fast_last_failure, and -fast_exit by default only when stdout is a TTY, so this flag can affect Siso's default behavior.")
)

// sample is the measurement of a single run.
type sample struct {
	wall, user, sys time.Duration
	maxRSS          int64 // in bytes.
	hasMaxRSS       bool
}

// unit is a configuration to benchmark.
type unit struct {
	sisoCommit    string
	sisoBinary    string
	projectCommit string
	projectSource string
	samples       []sample
}

func main() {
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "Usage: %s [flags] -- [siso args]\n", filepath.Base(os.Args[0]))
		flag.PrintDefaults()
	}
	flag.Parse()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	if err := run(ctx, flag.Args()); err != nil {
		fmt.Fprintf(os.Stderr, "siso-bench: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, sisoArgs []string) error {
	if *sisoSource == "" || *sisoCommits == "" || *projectSource == "" {
		flag.Usage()
		return errors.New("--siso_source, --siso_commits and --project_source are required")
	}
	if *runs < 1 {
		return errors.New("--runs must be >= 1")
	}
	if *warmupRuns < 0 {
		return errors.New("--warmup_runs must be >= 0")
	}

	project, err := filepath.Abs(*projectSource)
	if err != nil {
		return err
	}
	// Check this before spending time on building Siso.
	fi, err := os.Stat(project)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("--project_source %s is not a directory", project)
	}
	binDir, err := os.MkdirTemp("", "siso-bench-bin-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(binDir)
	builder, err := newSisoBuilder(ctx, *sisoSource, binDir)
	if err != nil {
		return err
	}

	// Resolve the Siso commits.
	var commits []git.Commit
	for rev := range strings.SplitSeq(*sisoCommits, ",") {
		rev = strings.TrimSpace(rev)
		if rev == "" {
			continue
		}
		c, err := builder.repo.ResolveCommit(ctx, rev)
		if err != nil {
			return err
		}
		commits = append(commits, c)
	}
	if len(commits) == 0 {
		return errors.New("no commits in --siso_commits")
	}
	for _, c := range commits[1:] {
		ok, err := builder.repo.IsAncestor(ctx, commits[0], c)
		if err != nil {
			return err
		}
		if !ok {
			fmt.Fprintf(os.Stderr, "warning: baseline %.12s is not an ancestor of %.12s; is --siso_commits in the intended order?\n", commits[0], c)
		}
	}

	// The project doesn't have to be a git checkout.
	projectCommit, err := headCommit(ctx, project)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: failed to get project commit: %v\n", err)
		projectCommit = "unknown"
	}

	// Build Siso binaries.
	built := make(map[git.Commit]string)
	var units []*unit
	for _, c := range commits {
		bin, ok := built[c]
		if !ok {
			var err error
			bin, err = builder.build(ctx, c)
			if err != nil {
				return err
			}
			built[c] = bin
		}
		units = append(units, &unit{
			sisoCommit:    c.String(),
			sisoBinary:    bin,
			projectCommit: projectCommit,
			projectSource: project,
		})
	}

	var logDir string
	if !*showOutput {
		var err error
		logDir, err = os.MkdirTemp("", "siso-bench-logs-")
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "Writing Siso logs to %s\n", logDir)
	}

	b := &benchmarker{
		args:       append([]string{*sisoSubcmd}, sisoArgs...),
		prepare:    *prepareCmd,
		logDir:     logDir,
		showOutput: *showOutput,
	}
	for i := range *warmupRuns {
		for ui, u := range units {
			name := fmt.Sprintf("unit%d-warmup%d", ui, i)
			s, err := b.runOnce(ctx, u, name)
			if err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "[Unit #%d %.12s] warmup %d/%d: %s\n", ui, u.sisoCommit, i+1, *warmupRuns, s)
		}
	}
	for i := range *runs {
		for ui, u := range units {
			name := fmt.Sprintf("unit%d-run%d", ui, i)
			s, err := b.runOnce(ctx, u, name)
			if err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "[Unit #%d %.12s] run %d/%d: %s\n", ui, u.sisoCommit, i+1, *runs, s)
			u.samples = append(u.samples, s)
		}
	}

	fmt.Println()
	printSamples(os.Stdout, units)
	return nil
}

func headCommit(ctx context.Context, dir string) (string, error) {
	repo, err := git.Open(ctx, dir)
	if err != nil {
		return "", err
	}
	c, err := repo.ResolveCommit(ctx, "HEAD")
	if err != nil {
		return "", err
	}
	return c.String(), nil
}

// printSamples prints all measured samples. units[0] is the baseline.
func printSamples(w io.Writer, units []*unit) {
	fmt.Fprintln(w, "RESULTS:")
	for i, u := range units {
		baseline := ""
		if i == 0 {
			baseline = " (baseline)"
		}
		fmt.Fprintf(w, "[Unit #%d] Siso commit: %s, Project commit: %s, Project source: %s%s\n",
			i, u.sisoCommit, u.projectCommit, u.projectSource, baseline)
		for j, s := range u.samples {
			fmt.Fprintf(w, "  run %d: %s\n", j+1, s)
		}
	}
}

func (s sample) String() string {
	str := fmt.Sprintf("wall=%.3fs user=%.3fs system=%.3fs", s.wall.Seconds(), s.user.Seconds(), s.sys.Seconds())
	if s.hasMaxRSS {
		str += fmt.Sprintf(" memory=%.1fMB", float64(s.maxRSS)/1e6)
	}
	return str
}

type benchmarker struct {
	args       []string
	prepare    string
	logDir     string
	showOutput bool
}

// runOnce runs the prepare command (if any) and then Siso once, and returns
// the measurement.
func (b *benchmarker) runOnce(ctx context.Context, u *unit, name string) (sample, error) {
	var out io.Writer = os.Stderr
	var logPath string
	if !b.showOutput {
		logPath = filepath.Join(b.logDir, name+".log")
		f, err := os.Create(logPath)
		if err != nil {
			return sample{}, err
		}
		defer f.Close()
		out = f
	}

	if b.prepare != "" {
		cmd := shellCommand(ctx, b.prepare)
		cmd.Dir = u.projectSource
		cmd.Stdout = out
		cmd.Stderr = out
		if err := cmd.Run(); err != nil {
			// When showOutput is enabled, output is streamed directly to stderr
			// and no log file is created.
			if b.showOutput {
				return sample{}, fmt.Errorf("%s: prepare command %q failed: %w", name, b.prepare, err)
			}
			return sample{}, fmt.Errorf("%s: prepare command %q failed: %w (see %s)", name, b.prepare, err, logPath)
		}
	}

	cmd := exec.CommandContext(ctx, u.sisoBinary, b.args...)
	cmd.Dir = u.projectSource
	cmd.Stdout = out
	cmd.Stderr = out
	start := time.Now()
	err := cmd.Run()
	wall := time.Since(start)
	if err != nil {
		if b.showOutput {
			return sample{}, fmt.Errorf("%s: %s failed: %w", name, u.sisoBinary, err)
		}
		return sample{}, fmt.Errorf("%s: %s failed: %w (see %s)", name, u.sisoBinary, err, logPath)
	}
	ps := cmd.ProcessState
	// User/System time and max RSS are from wait4(2), so they include
	// the descendant processes reaped by Siso (i.e. local actions), and
	// max RSS is the peak of the largest of these processes.
	s := sample{
		wall: wall,
		user: ps.UserTime(),
		sys:  ps.SystemTime(),
	}
	s.maxRSS, s.hasMaxRSS = peakRSS(ps)
	return s, nil
}
