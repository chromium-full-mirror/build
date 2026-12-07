// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution/actionmetrics"
	"go.chromium.org/build/kajiya/execution/localexec"
	"go.chromium.org/build/kajiya/execution/model"
)

// TestExecuteKillsLongRunningAction checks that the executor's default
// timeout kills an action that sets no timeout of its own.
func TestExecuteKillsLongRunningAction(t *testing.T) {
	localexec.SkipUnlessNsjailWorks(t)

	// Run an action that sleeps for 10 minutes and sets no timeout, under a
	// 200ms default timeout.
	cas := newTestCAS(t)
	executor := newTestExecutor(t, cas, 200*time.Millisecond)
	action := loadAction(t, cas, putSleepAction(t, cas, 600, nil))
	start := time.Now()
	ar, err := executor.Execute(action)
	elapsed := time.Since(start)

	// Check that the default timeout killed it.
	if ar != nil {
		t.Errorf("Execute returned ActionResult %v, want nil", ar)
	}
	toErr, ok := errors.AsType[*model.TimeoutError](err)
	if !ok {
		t.Fatalf("Execute: err = %v, want a *model.TimeoutError", err)
	}
	if toErr.Result == nil {
		t.Error("TimeoutError.Result is nil, want the partial result")
	}
	if got, want := toErr.Timeout, 200*time.Millisecond; got != want {
		t.Errorf("TimeoutError.Timeout = %v, want %v", got, want)
	}

	// Sandbox setup on a slow machine adds up to a few seconds; a run anywhere
	// near the 10 minutes of sleep means the kill didn't work.
	if elapsed > 30*time.Second {
		t.Errorf("Execute took %v, want the timeout to kill the action sooner", elapsed)
	}
}

// TestExecuteHonorsActionTimeout checks that an Action.timeout shorter than
// the executor's default timeout takes precedence.
func TestExecuteHonorsActionTimeout(t *testing.T) {
	localexec.SkipUnlessNsjailWorks(t)

	// Run an action that sleeps for 10 minutes with a 200ms timeout, under a
	// 1h default timeout.
	cas := newTestCAS(t)
	executor := newTestExecutor(t, cas, time.Hour)
	action := loadAction(t, cas, putSleepAction(t, cas, 600, durationpb.New(200*time.Millisecond)))
	start := time.Now()
	_, err := executor.Execute(action)
	elapsed := time.Since(start)

	// Check that the action's timeout killed it.
	toErr, ok := errors.AsType[*model.TimeoutError](err)
	if !ok {
		t.Fatalf("Execute: err = %v, want a *model.TimeoutError", err)
	}
	if got, want := toErr.Timeout, 200*time.Millisecond; got != want {
		t.Errorf("TimeoutError.Timeout = %v, want %v", got, want)
	}
	if elapsed > 30*time.Second {
		t.Errorf("Execute took %v, want Action.timeout to kill the action sooner", elapsed)
	}
}

// TestExecuteTimeoutSavesOutput checks that the partial result of a timed-out
// action refers to its stdout and stderr in the CAS.
func TestExecuteTimeoutSavesOutput(t *testing.T) {
	localexec.SkipUnlessNsjailWorks(t)

	// Run an action that writes to stdout and stderr and then sleeps for 10
	// minutes, under a timeout that leaves it ample time to write.
	cas := newTestCAS(t)
	executor := newTestExecutor(t, cas, time.Hour)
	args := []string{"/bin/sh", "-c", "echo out; echo err >&2; exec /bin/sleep 600"}
	action := loadAction(t, cas, putCommandAction(t, cas, args, durationpb.New(time.Second)))
	_, err := executor.Execute(action)
	toErr, ok := errors.AsType[*model.TimeoutError](err)
	if !ok {
		t.Fatalf("Execute: err = %v, want a *model.TimeoutError", err)
	}

	// Check that stdout and stderr are in the CAS.
	for _, tc := range []struct {
		name   string
		digest *repb.Digest
		raw    []byte
		want   string
	}{
		{name: "stdout", digest: toErr.Result.GetStdoutDigest(), raw: toErr.Result.GetStdoutRaw(), want: "out\n"},
		{name: "stderr", digest: toErr.Result.GetStderrDigest(), raw: toErr.Result.GetStderrRaw(), want: "err\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.raw != nil {
				t.Errorf("raw = %q, want nil", tc.raw)
			}
			d, err := digest.SHA256.FromProto(tc.digest)
			if err != nil {
				t.Fatalf("digest %v: %v", tc.digest, err)
			}
			b, err := cas.Get(digest.SHA256, d)
			if err != nil {
				t.Fatalf("cas.Get: %v", err)
			}
			if got := string(b); got != tc.want {
				t.Errorf("content = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestExecuteRecordsTimingMetadata checks that the result of an action, and
// the partial result of one that timed out, name the worker, carry the queued
// time that the caller passed, and time every phase in order.
func TestExecuteRecordsTimingMetadata(t *testing.T) {
	// Create an executor whose default timeout no test action reaches.
	localexec.SkipUnlessNsjailWorks(t)
	cas := newTestCAS(t)
	executor := newTestExecutor(t, cas, time.Hour)

	// Check the metadata of a completed and of a timed-out action.
	for _, tc := range []struct {
		name     string
		args     []string
		timeout  *durationpb.Duration
		timedOut bool
		// minDuration is the least virtual execution duration.
		minDuration time.Duration
	}{
		{name: "completed", args: []string{"/bin/sleep", "0.1"}, minDuration: 100 * time.Millisecond},
		{name: "timed_out", args: []string{"/bin/sleep", "600"}, timeout: durationpb.New(200 * time.Millisecond), timedOut: true, minDuration: 200 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Run the action, and take the partial result if it timed out.
			action := loadAction(t, cas, putCommandAction(t, cas, tc.args, tc.timeout))
			queuedAt := time.Now()
			action.QueuedTimestamp = queuedAt
			ar, err := executor.Execute(action)
			if tc.timedOut {
				toErr, ok := errors.AsType[*model.TimeoutError](err)
				if !ok {
					t.Fatalf("Execute: err = %v, want a *model.TimeoutError", err)
				}
				ar = toErr.Result
			} else if err != nil {
				t.Fatalf("Execute: %v", err)
			}

			// Check that the metadata names the worker and carries the queued
			// time.
			md := ar.GetExecutionMetadata()
			if md == nil {
				t.Fatal("ExecutionMetadata is nil")
			}
			if md.GetWorker() == "" {
				t.Error("Worker is empty, want the worker's name")
			}
			if got, want := md.GetQueuedTimestamp().AsTime(), queuedAt; !got.Equal(want) {
				t.Errorf("QueuedTimestamp = %v, want %v", got, want)
			}

			// Check that every phase is timed, in order.
			stamps := []struct {
				name string
				ts   *timestamppb.Timestamp
			}{
				{"queued", md.GetQueuedTimestamp()},
				{"worker_start", md.GetWorkerStartTimestamp()},
				{"input_fetch_start", md.GetInputFetchStartTimestamp()},
				{"input_fetch_completed", md.GetInputFetchCompletedTimestamp()},
				{"execution_start", md.GetExecutionStartTimestamp()},
				{"execution_completed", md.GetExecutionCompletedTimestamp()},
				{"output_upload_start", md.GetOutputUploadStartTimestamp()},
				{"output_upload_completed", md.GetOutputUploadCompletedTimestamp()},
				{"worker_completed", md.GetWorkerCompletedTimestamp()},
			}
			for i, s := range stamps {
				if s.ts == nil {
					t.Fatalf("%s timestamp is unset", s.name)
				}
				if i == 0 {
					continue
				}
				if prev := stamps[i-1]; s.ts.AsTime().Before(prev.ts.AsTime()) {
					t.Errorf("%s = %v, before %s = %v", s.name, s.ts.AsTime(), prev.name, prev.ts.AsTime())
				}
			}

			// Check that the virtual execution duration fits the command.
			if md.GetVirtualExecutionDuration() == nil {
				t.Fatal("VirtualExecutionDuration is unset")
			}
			got := md.GetVirtualExecutionDuration().AsDuration()
			if got < tc.minDuration {
				t.Errorf("VirtualExecutionDuration = %v, want at least %v", got, tc.minDuration)
			}
			if phase := md.GetExecutionCompletedTimestamp().AsTime().Sub(md.GetExecutionStartTimestamp().AsTime()); got > phase {
				t.Errorf("VirtualExecutionDuration = %v, longer than the execution phase of %v", got, phase)
			}
		})
	}
}

// TestExecuteRecordsResourceUsage checks that the result of an action, and
// the partial result of one that timed out, carry the resource usage of the
// action's processes.
func TestExecuteRecordsResourceUsage(t *testing.T) {
	localexec.SkipUnlessNsjailWorks(t)
	cas := newTestCAS(t)
	executor := newTestExecutor(t, cas, time.Hour)

	for _, tc := range []struct {
		name     string
		args     []string
		timeout  *durationpb.Duration
		timedOut bool
	}{
		{name: "completed", args: []string{"/bin/true"}},
		{name: "timed_out", args: []string{"/bin/sleep", "600"}, timeout: durationpb.New(200 * time.Millisecond), timedOut: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Run the action, and take the partial result if it timed out.
			action := loadAction(t, cas, putCommandAction(t, cas, tc.args, tc.timeout))
			ar, err := executor.Execute(action)
			if tc.timedOut {
				toErr, ok := errors.AsType[*model.TimeoutError](err)
				if !ok {
					t.Fatalf("Execute: err = %v, want a *model.TimeoutError", err)
				}
				ar = toErr.Result
			} else if err != nil {
				t.Fatalf("Execute: %v", err)
			}

			// Check that the result carries plausible resource usage. Any
			// process has a resident set, but a short one may use no
			// measurable CPU time.
			usage, found, err := actionmetrics.FromAuxiliaryMetadata(ar.GetExecutionMetadata().GetAuxiliaryMetadata())
			if err != nil {
				t.Fatalf("FromAuxiliaryMetadata: %v", err)
			}
			if !found {
				t.Fatal("FromAuxiliaryMetadata found no resource usage")
			}
			if usage.UserTimeNanos < 0 || usage.SystemTimeNanos < 0 {
				t.Errorf("CPU time = %d ns user, %d ns system, want >= 0", usage.UserTimeNanos, usage.SystemTimeNanos)
			}
			if got := usage.MaxRSSBytes; got <= 0 {
				t.Errorf("MaxRSSBytes = %d, want > 0", got)
			}
		})
	}
}

// TestExecuteRecordsCgroupTelemetry checks that, if the executor runs actions
// in cgroups of their own, the result of an action, and the partial result of
// one that timed out, carry the telemetry of the action's cgroup.
func TestExecuteRecordsCgroupTelemetry(t *testing.T) {
	localexec.SkipUnlessNsjailWorks(t)
	cas := newTestCAS(t)
	executor := newTestExecutor(t, cas, time.Hour)
	if !executor.ActionCgroupTelemetryEnabled() {
		t.Skip("action cgroups need a delegated cgroup v2 subtree, which the test process lacks")
	}

	for _, tc := range []struct {
		name     string
		args     []string
		timeout  *durationpb.Duration
		timedOut bool
	}{
		{name: "completed", args: []string{"/bin/true"}},
		{name: "timed_out", args: []string{"/bin/sleep", "600"}, timeout: durationpb.New(200 * time.Millisecond), timedOut: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Run the action, and take the partial result if it timed out.
			action := loadAction(t, cas, putCommandAction(t, cas, tc.args, tc.timeout))
			ar, err := executor.Execute(action)
			if tc.timedOut {
				toErr, ok := errors.AsType[*model.TimeoutError](err)
				if !ok {
					t.Fatalf("Execute: err = %v, want a *model.TimeoutError", err)
				}
				ar = toErr.Result
			} else if err != nil {
				t.Fatalf("Execute: %v", err)
			}

			// Check that the result carries plausible telemetry. nsjail
			// itself runs in the action's cgroup, so even /bin/true uses
			// CPU time and memory.
			telemetry, found, err := actionmetrics.TelemetryFromAuxiliaryMetadata(ar.GetExecutionMetadata().GetAuxiliaryMetadata())
			if err != nil {
				t.Fatalf("TelemetryFromAuxiliaryMetadata: %v", err)
			}
			if !found {
				t.Fatal("TelemetryFromAuxiliaryMetadata found no telemetry")
			}
			if telemetry.CgroupID == 0 || telemetry.WallTimeNanos <= 0 || telemetry.CPUUsageNanos <= 0 || telemetry.MemoryPeakBytes <= 0 || telemetry.PIDsPeak <= 0 {
				t.Errorf("incomplete telemetry: %+v", telemetry)
			}
			// nsjail waits for the processes in its PID namespace unless it
			// is killed, which leaves them to die asynchronously.
			if !tc.timedOut && telemetry.ProcessesRemainingAfterWait {
				t.Error("ProcessesRemainingAfterWait = true, want false")
			}
		})
	}
}

// TestExecuteDropsInheritedCapabilities checks that an action runs with empty
// inheritable, permitted, effective, and ambient capability sets and no_new_privs.
func TestExecuteDropsInheritedCapabilities(t *testing.T) {
	localexec.SkipUnlessNsjailWorks(t)

	// Run an action that prints its process status.
	cas := newTestCAS(t)
	executor := newTestExecutor(t, cas, time.Hour)
	action := loadAction(t, cas, putCommandAction(t, cas, []string{"/bin/cat", "/proc/self/status"}, nil))
	ar, err := executor.Execute(action)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	d, err := digest.SHA256.FromProto(ar.GetStdoutDigest())
	if err != nil {
		t.Fatalf("stdout digest %v: %v", ar.GetStdoutDigest(), err)
	}
	status, err := cas.Get(digest.SHA256, d)
	if err != nil {
		t.Fatalf("cas.Get: %v", err)
	}

	// Check its capability sets and no_new_privs.
	// CapBnd is omitted: older nsjail builds only clear compile-time bounding bits,
	// and NoNewPrivs=1 with empty Inh/Prm/Eff/Amb prevents gaining capabilities.
	want := map[string]string{
		"CapInh":     "0000000000000000",
		"CapPrm":     "0000000000000000",
		"CapEff":     "0000000000000000",
		"CapAmb":     "0000000000000000",
		"NoNewPrivs": "1",
	}
	got := make(map[string]string)
	for line := range strings.Lines(string(status)) {
		if name, value, ok := strings.Cut(line, ":"); ok {
			if _, ok := want[name]; ok {
				got[name] = strings.TrimSpace(value)
			}
		}
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("action's /proc/self/status mismatch (-want +got):\n%s", diff)
	}
}

// TestExecutePassesEnvironmentOnlyToAction checks that only the action sees its env vars
// and neither sees Kajiya's (LD_DEBUG_OUTPUT misses statically linked/non-glibc nsjail).
func TestExecutePassesEnvironmentOnlyToAction(t *testing.T) {
	localexec.SkipUnlessNsjailWorks(t)

	// The value has an "=", a word that nsjail would take for an option if
	// the value were split, and bytes that protobuf text format must escape.
	const value = "a=b -c \"d\" \\e\nf\x01\x7f \u00e9 \U0001f600"

	tests := []struct {
		name string
		// actionEnv says whether the test variables go into the action's
		// variables rather than Kajiya's environment.
		actionEnv bool
	}{
		{name: "action_variables", actionEnv: true},
		{name: "kajiya_environment", actionEnv: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Create the executor before setting any variables, so that the
			// helpers it runs at startup, such as fusermount3, don't log.
			cas := newTestCAS(t)
			executor := newTestExecutor(t, cas, time.Hour)

			// Point glibc LD_DEBUG_OUTPUT at a host dir the sandbox cannot write to.
			ldDir := t.TempDir()
			vars := []*repb.Command_EnvironmentVariable{
				{Name: "KAJIYA_TEST_VAR", Value: value},
				{Name: "LD_DEBUG", Value: "files"},
				{Name: "LD_DEBUG_OUTPUT", Value: filepath.Join(ldDir, "ld")},
			}

			// The action's loader logs to stdout when it can't create
			// LD_DEBUG_OUTPUT, so the action reports on stderr.
			cmd := &repb.Command{Arguments: []string{"/bin/sh", "-c", `printf %s "$KAJIYA_TEST_VAR" >&2`}}
			if tc.actionEnv {
				cmd.EnvironmentVariables = vars
			} else {
				for _, v := range vars {
					t.Setenv(v.Name, v.Value)
				}
			}

			// Run the action.
			ar, err := executor.Execute(loadAction(t, cas, putAction(t, cas, cmd, nil)))
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if got, want := ar.GetExitCode(), int32(0); got != want {
				t.Errorf("exit code = %d, want %d", got, want)
			}

			// Check that only the action saw its variables.
			want := value
			if !tc.actionEnv {
				want = ""
			}
			d, err := digest.SHA256.FromProto(ar.GetStderrDigest())
			if err != nil {
				t.Fatalf("stderr digest %v: %v", ar.GetStderrDigest(), err)
			}
			stderr, err := cas.Get(digest.SHA256, d)
			if err != nil {
				t.Fatalf("cas.Get: %v", err)
			}
			if got := string(stderr); got != want {
				t.Errorf("stderr = %q, want %q", got, want)
			}
			entries, err := os.ReadDir(ldDir)
			if err != nil {
				t.Fatalf("os.ReadDir: %v", err)
			}
			for _, e := range entries {
				t.Errorf("a host loader saw the variables and wrote %s", e.Name())
			}
		})
	}
}

// TestExecuteInputRootAbsolutePath checks that an action runs with its input
// root at its InputRootAbsolutePath, or at DefaultInputRootAbsolutePath if
// that is empty.
func TestExecuteInputRootAbsolutePath(t *testing.T) {
	localexec.SkipUnlessNsjailWorks(t)
	localexec.ForEachSandboxStrategy(t, func(t *testing.T, strategy localexec.SandboxStrategy) {
		cas := newTestCAS(t)
		executor := newStrategyTestExecutor(t, cas, strategy, time.Hour)

		for _, tc := range []struct {
			name string
			root string
			want string
		}{
			{name: "default", want: model.DefaultInputRootAbsolutePath},
			// This executor runs actions in the host's root file system,
			// where the path must exist, so use a directory that every
			// Linux host has.
			{name: "explicit", root: "/var", want: "/var"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Run an action that writes its working directory, which is
				// the input root, to an output. The output proves that the
				// input root is mounted there, because a directory of the
				// host at the same path would print the same.
				action := loadAction(t, cas, putAction(t, cas, &repb.Command{
					Arguments:   []string{"/bin/sh", "-c", "pwd > pwd.txt"},
					OutputPaths: []string{"pwd.txt"},
				}, nil))
				action.InputRootAbsolutePath = tc.root
				ar, err := executor.Execute(action)
				if err != nil {
					t.Fatalf("Execute: %v", err)
				}
				if got, want := ar.GetExitCode(), int32(0); got != want {
					t.Fatalf("exit code = %d, want %d", got, want)
				}

				// Check that it wrote the expected path.
				if got, want := len(ar.GetOutputFiles()), 1; got != want {
					t.Fatalf("got %d output files, want %d", got, want)
				}
				d, err := digest.SHA256.FromProto(ar.GetOutputFiles()[0].GetDigest())
				if err != nil {
					t.Fatalf("output digest %v: %v", ar.GetOutputFiles()[0].GetDigest(), err)
				}
				out, err := cas.Get(digest.SHA256, d)
				if err != nil {
					t.Fatalf("cas.Get: %v", err)
				}
				if got, want := string(out), tc.want+"\n"; got != want {
					t.Errorf("working directory = %q, want %q", got, want)
				}
			})
		}
	})
}

// TestExecuteRejectsUnusableInputRootAbsolutePath checks that Execute
// rejects an action whose input root the sandbox can't mount at its
// InputRootAbsolutePath as invalid, instead of running it.
func TestExecuteRejectsUnusableInputRootAbsolutePath(t *testing.T) {
	localexec.SkipUnlessNsjailWorks(t)

	// Run an action whose input root a later tmpfs mount would hide.
	cas := newTestCAS(t)
	executor := newTestExecutor(t, cas, time.Hour)
	action := loadAction(t, cas, putCommandAction(t, cas, []string{"/bin/true"}, nil))
	action.InputRootAbsolutePath = "/tmp/input"
	_, err := executor.Execute(action)

	// Check that Execute rejected it as invalid.
	if _, ok := errors.AsType[*model.InvalidActionError](err); !ok {
		t.Errorf("Execute: err = %v, want an *InvalidActionError", err)
	}
}

// TestNewRejectsNonPositiveDefaultTimeout checks that New rejects a default
// timeout <= 0, which would kill every action right away.
func TestNewRejectsNonPositiveDefaultTimeout(t *testing.T) {
	cas := newTestCAS(t)
	for _, tc := range []struct {
		name    string
		timeout time.Duration
	}{
		{name: "zero", timeout: 0},
		{name: "negative", timeout: -time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// New fails for other reasons too, for example without nsjail, so
			// check that the error is about defaultTimeout.
			_, err := localexec.New(filepath.Join(t.TempDir(), "exec"), cas, localexec.OverlayFS, true, false, false, tc.timeout, 0)
			if err == nil {
				t.Fatalf("New(defaultTimeout=%v) succeeded, want an error", tc.timeout)
			}
			if got, want := err.Error(), "defaultTimeout"; !strings.Contains(got, want) {
				t.Errorf("New(defaultTimeout=%v): err = %q, want it to name %q", tc.timeout, got, want)
			}
		})
	}
}

// TestMaxParallelism checks that MaxParallelism returns the maxConcurrency
// passed to New if it is positive, also above GOMAXPROCS, and the default
// for the host's CPUs otherwise.
func TestMaxParallelism(t *testing.T) {
	localexec.SkipUnlessNsjailWorks(t)
	cas := newTestCAS(t)
	procs := runtime.GOMAXPROCS(0)
	defaultParallelism := localexec.DefaultMaxParallelismForTest()
	for _, tc := range []struct {
		name           string
		maxConcurrency int
		want           int
	}{
		{name: "zero", maxConcurrency: 0, want: defaultParallelism},
		{name: "negative", maxConcurrency: -1, want: defaultParallelism},
		{name: "one", maxConcurrency: 1, want: 1},
		{name: "above_gomaxprocs", maxConcurrency: 4 * procs, want: 4 * procs},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor, err := localexec.New(filepath.Join(t.TempDir(), "exec"), cas, localexec.OverlayFS, true, false, false, time.Minute, tc.maxConcurrency)
			if err != nil {
				t.Fatalf("localexec.New: %v", err)
			}
			t.Cleanup(func() { _ = executor.Close() })
			if got, want := executor.MaxParallelism(), tc.want; got != want {
				t.Errorf("MaxParallelism() = %d, want %d", got, want)
			}
		})
	}
}

// newTestCAS returns an empty CAS in a temporary directory.
func newTestCAS(t *testing.T) *blobstore.ContentAddressableStorage {
	t.Helper()
	cas, err := blobstore.New(t.Context(), filepath.Join(t.TempDir(), "cas"))
	if err != nil {
		t.Fatalf("blobstore.New: %v", err)
	}
	return cas
}

// newTestExecutor is like newStrategyTestExecutor with the OverlayFS
// sandbox strategy.
func newTestExecutor(t *testing.T, cas *blobstore.ContentAddressableStorage, defaultTimeout time.Duration) *localexec.Executor {
	t.Helper()
	return newStrategyTestExecutor(t, cas, localexec.OverlayFS, defaultTimeout)
}

// newStrategyTestExecutor returns a host-FS executor for strategy and cas with
// defaultTimeout, and closes it when the test ends.
func newStrategyTestExecutor(t *testing.T, cas *blobstore.ContentAddressableStorage, strategy localexec.SandboxStrategy, defaultTimeout time.Duration) *localexec.Executor {
	t.Helper()
	executor, err := localexec.New(filepath.Join(t.TempDir(), "exec"), cas, strategy, true, false, false, defaultTimeout, 0)
	if err != nil {
		t.Fatalf("localexec.New: %v", err)
	}
	t.Cleanup(func() { _ = executor.Close() })
	return executor
}

// loadAction loads the action with digest d from cas.
func loadAction(t *testing.T, cas *blobstore.ContentAddressableStorage, d digest.Digest) *model.Action {
	t.Helper()
	action, err := model.LoadAction(digest.SHA256, d, cas)
	if err != nil {
		t.Fatalf("model.LoadAction: %v", err)
	}
	return action
}

// putCommandAction stores an Action that runs args with an empty input root
// and the given Action.timeout, which may be nil, and returns its digest.
func putCommandAction(t *testing.T, cas *blobstore.ContentAddressableStorage, args []string, timeout *durationpb.Duration) digest.Digest {
	t.Helper()
	return putAction(t, cas, &repb.Command{Arguments: args}, timeout)
}

// putAction stores an Action that runs cmd with an empty input root and the
// given Action.timeout, which may be nil, and returns its digest.
func putAction(t *testing.T, cas *blobstore.ContentAddressableStorage, cmd *repb.Command, timeout *durationpb.Duration) digest.Digest {
	t.Helper()
	put := func(m proto.Message) *repb.Digest {
		t.Helper()
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatalf("proto.Marshal: %v", err)
		}
		d, err := cas.Put(digest.SHA256, b)
		if err != nil {
			t.Fatalf("cas.Put: %v", err)
		}
		return d.Proto()
	}

	rootDigest := put(&repb.Directory{})
	cmdDigest := put(cmd)
	d, err := digest.SHA256.FromProto(put(&repb.Action{
		CommandDigest:   cmdDigest,
		InputRootDigest: rootDigest,
		Timeout:         timeout,
	}))
	if err != nil {
		t.Fatalf("action digest: %v", err)
	}
	return d
}

// putSleepAction stores an Action that runs "/bin/sleep <sleepSeconds>" with
// the given Action.timeout, which may be nil, and returns its digest.
func putSleepAction(t *testing.T, cas *blobstore.ContentAddressableStorage, sleepSeconds int, timeout *durationpb.Duration) digest.Digest {
	t.Helper()
	return putCommandAction(t, cas, []string{"/bin/sleep", strconv.Itoa(sleepSeconds)}, timeout)
}
