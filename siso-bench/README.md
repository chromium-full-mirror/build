# siso-bench

siso-bench is a **prototype** tool for comparing the performance of different
Siso binaries building the same project.

It builds Siso at each given commit, then runs `siso ninja` with each of them
on the same project source, interleaving the runs to reduce the effect of drift
(thermal throttling, caches, background load, ...), and reports
wall/user/system time and peak memory of each run.

Unlike [bench](../bench), which benchmarks Chromium builds across Chromium
commits, siso-bench keeps the project fixed and compares Siso versions.

## Usage

```
go run . --siso_source=/path/to/build --siso_commits=A,B \
  --project_source=/path/to/chromium/src --runs=6 --warmup_runs=1 \
  -- -C out/Default base
```

The first commit is used as the baseline. Run `go run . --help` for all flags.

Note: By default, Siso output is redirected to log files instead of a TTY.
Siso enables `-fast_nop`, `-fast_local`, `-fast_last_failure`, and `-fast_exit`
by default only when stdout is a TTY, so passing `--show_output` vs redirecting
to log files can change Siso's default behavior. Pass those flags (or `-batch`)
explicitly after `--` if you want to control them regardless of output mode.
