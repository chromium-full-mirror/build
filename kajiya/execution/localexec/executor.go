// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution/actionmetrics"
	"go.chromium.org/build/kajiya/execution/localexec/actioncgroup"
	"go.chromium.org/build/kajiya/execution/model"
)

// Executor is a local executor that executes actions on the local machine.
// It uses a ContentAddressableStorage to fetch all required inputs for the action
// into a sandbox directory, executes the action in that sandbox directory, and
// then uploads the output files and directories to the CAS after the action has finished.
type Executor struct {
	cas             *blobstore.ContentAddressableStorage
	images          *ImageRepository
	nsjailPath      string
	sandboxBase     string
	sandboxStrategy SandboxStrategy
	trees           *TreeRepository
	allowHostFS     bool
	allowNetwork    bool // run actions in the host's network namespace
	traceInputs     bool

	// defaultTimeout applies to actions without a positive Action.timeout.
	defaultTimeout time.Duration

	// maxParallelism is what MaxParallelism returns. It is positive.
	maxParallelism int

	// workerName is the ExecutedActionMetadata.worker of every result: the
	// hostname, or "kajiya" if the hostname is unknown.
	workerName string

	// FuseFS-specific machinery. Only set when sandboxStrategy == FuseFS.
	// Lifecycle (mount + register/unregister + unmount) is owned entirely
	// by this struct so non-FUSE strategies can leave it nil.
	fuse *fuseBackend

	// actionCPUScheduler assigns each action process tree to one disjoint CPU
	// domain. Nil preserves the kernel's default unrestricted scheduling.
	actionCPUScheduler *actionCPUScheduler

	// actionCgroups provides the cgroup v2 subgroups that actions run in and
	// that their telemetry comes from. It is nil if New couldn't create a
	// session, for example because no cgroup delegates the required
	// controllers; actions then run in Kajiya's cgroup without telemetry.
	actionCgroups *actioncgroup.Session

	// actionCgroupsBlocked is set once starting an action in its cgroup fails
	// with ENOSYS, EPERM, or EACCES (e.g. seccomp blocking clone3 or unwritable
	// common-ancestor cgroup.procs). Later actions run without cgroups, while
	// actionCgroups stays for Close to remove.
	actionCgroupsBlocked atomic.Bool
}

// New creates a new Executor. allowNetwork makes nsjail run actions in the
// host's network namespace instead of a new one, giving them access to the host
// network. maxConcurrency, if positive, is the number of actions that
// MaxParallelism lets run at once. Otherwise New uses the number of physical
// CPU cores that the process may run on, at most GOMAXPROCS, or GOMAXPROCS
// where it can't count the cores, such as on platforms other than Linux.
func New(baseDir string, cas *blobstore.ContentAddressableStorage, sb SandboxStrategy, allowHostFS, allowNetwork, traceInputs bool, defaultTimeout time.Duration, maxConcurrency int) (*Executor, error) {
	if baseDir == "" {
		return nil, fmt.Errorf("baseDir must be set")
	}

	if cas == nil {
		return nil, fmt.Errorf("cas must be set")
	}

	if defaultTimeout <= 0 {
		return nil, fmt.Errorf("defaultTimeout must be positive, got %s", defaultTimeout)
	}

	// Allow actions with larger arguments than the default stack limit
	// permits, such as large links.
	ensureArgvLimit()

	// Create the data directory if it doesn't exist.
	err := os.Mkdir(baseDir, 0755)
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, fmt.Errorf("failed to create directory %q: %w", baseDir, err)
	}

	// Create the image repository.
	images, err := NewImageRepository(filepath.Join(baseDir, "images"))
	if err != nil {
		return nil, fmt.Errorf("failed to create image repository: %w", err)
	}

	// Remove any existing sandboxes that might have been left over from a previous run.
	sandboxBase := filepath.Join(baseDir, "tmp")
	if dirs, err := os.ReadDir(sandboxBase); err == nil || errors.Is(err, fs.ErrNotExist) {
		for _, d := range dirs {
			deleteSandbox(filepath.Join(sandboxBase, d.Name()))
		}
		if len(dirs) > 0 {
			slog.Info("removed leftover sandboxes", "count", len(dirs))
		}
	} else {
		return nil, fmt.Errorf("failed to read sandbox base directory: %w", err)
	}

	// Create the base directory for sandboxes.
	if err := os.Mkdir(sandboxBase, 0755); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, fmt.Errorf("failed to create sandbox base %q: %w", sandboxBase, err)
	}

	// Create the tree repository. It's only used for nested overlay filesystems.
	var trees *TreeRepository
	treeRoot := filepath.Join(baseDir, "trees")
	if sb == NestedOverlayFS {
		trees, err = newTreeRepository(treeRoot, cas)
		if err != nil {
			return nil, fmt.Errorf("failed to create tree repository: %w", err)
		}
	} else {
		if err := os.RemoveAll(treeRoot); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("failed to remove tree repository: %w", err)
		}
	}

	// Try to find nsjail in the PATH.
	nsjailPath := ""
	if runtime.GOOS == "linux" {
		nsjailPath, err = exec.LookPath("nsjail")
		if err != nil {
			return nil, fmt.Errorf("🚨 required tool 'nsjail' not found in PATH")
		}
	}

	// Mount the CAS-backed FUSE filesystem. Only the FuseFS strategy uses
	// it; other strategies clean up any leftover mount/mountpoint from a
	// previous FuseFS run so it doesn't accumulate.
	fuseMountpoint := filepath.Join(baseDir, "fuse")
	var fuseBE *fuseBackend
	if sb == FuseFS {
		fuseBE, err = newFuseBackend(fuseMountpoint)
		if err != nil {
			return nil, err
		}
	} else {
		cleanFuseMountpoint(fuseMountpoint)
	}

	if traceInputs && sb != FuseFS {
		slog.Warn("--trace_inputs is only supported with the FuseFS sandbox strategy; ignoring")
		traceInputs = false
	}

	// Name the worker in ExecutedActionMetadata after the host.
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		hostname = "kajiya"
	}

	// Use the platform's default action concurrency when none is specified.
	maxParallelism := maxConcurrency
	if maxParallelism <= 0 {
		maxParallelism = defaultMaxParallelism()
	}

	// Run the actions in cgroups of their own if the process may create
	// them.
	actionCgroups, err := actioncgroup.NewSession()
	if err != nil {
		slog.Info("action cgroup telemetry disabled", "error", err)
	} else {
		slog.Info("action cgroup telemetry enabled")
	}

	return &Executor{
		cas:             cas,
		images:          images,
		nsjailPath:      nsjailPath,
		sandboxBase:     sandboxBase,
		sandboxStrategy: sb,
		traceInputs:     traceInputs,
		trees:           trees,
		allowHostFS:     allowHostFS,
		allowNetwork:    allowNetwork,
		defaultTimeout:  defaultTimeout,
		maxParallelism:  maxParallelism,
		workerName:      hostname,
		fuse:            fuseBE,
		actionCgroups:   actionCgroups,
	}, nil
}

// Close cleans up resources held by the Executor. Must be called on shutdown.
func (e *Executor) Close() error {
	// Log how long actions waited for a CPU slot. They wait only if the
	// caller runs more than MaxParallelism actions at once.
	if e.actionCPUScheduler != nil {
		stats := e.actionCPUScheduler.stats()
		slog.Info("action CPU scheduler stopped",
			"actions", stats.actions,
			"wait", stats.wait,
			"max_wait", stats.maxWait)
	}
	return errors.Join(e.actionCgroups.Close(), e.fuse.Close())
}

// MaxParallelism returns the number of actions that may run at once, as New
// chose it.
func (e *Executor) MaxParallelism() int {
	return e.maxParallelism
}

// ActionCgroupTelemetryEnabled reports whether actions run in cgroup v2
// subgroups of their own, whose telemetry their ActionResults carry.
func (e *Executor) ActionCgroupTelemetryEnabled() bool {
	return e.actionCgroups != nil && !e.actionCgroupsBlocked.Load()
}

// Execute runs action locally, returning its ActionResult with timing metadata
// or an error wrapping *model.InvalidActionError or *model.TimeoutError.
func (e *Executor) Execute(action *model.Action) (*repb.ActionResult, error) {
	// Start the timing metadata that both complete and timed-out results
	// carry.
	md := &repb.ExecutedActionMetadata{
		Worker:               e.workerName,
		WorkerStartTimestamp: timestamppb.Now(),
	}
	if !action.QueuedTimestamp.IsZero() {
		md.QueuedTimestamp = timestamppb.New(action.QueuedTimestamp)
	}

	// Reject an input root path that the sandbox can't mount.
	if err := e.checkInputRootAbsolutePath(action); err != nil {
		return nil, err
	}

	// Build a sandbox directory for the action.
	sandboxDir, err := os.MkdirTemp(e.sandboxBase, "*")
	if err != nil {
		return nil, fmt.Errorf("failed to create sandbox directory: %w", err)
	}
	defer func() {
		// Deregister the FUSE sandbox before deleting the sandbox directory,
		// so the kernel doesn't try to access inodes that are being removed.
		if e.fuse != nil {
			e.fuse.UnregisterSandbox(filepath.Base(sandboxDir))
		}
		deleteSandbox(sandboxDir)
	}()

	var recorder *AccessRecorder
	if e.traceInputs {
		recorder = NewAccessRecorder()
	}

	sb := &Sandbox{
		cas:        e.cas,
		trees:      e.trees,
		digestFn:   action.Fn,
		sandboxDir: sandboxDir,
		strategy:   e.sandboxStrategy,
		fuse:       e.fuse,
		recorder:   recorder,
	}

	// Stage the input files and directories into the sandbox.
	md.InputFetchStartTimestamp = timestamppb.Now()
	if err := sb.Prepare(action); err != nil {
		return nil, fmt.Errorf("failed to prepare input root: %w", err)
	}
	md.InputFetchCompletedTimestamp = timestamppb.Now()

	// Execute the command.
	md.ExecutionStartTimestamp = timestamppb.Now()
	actionResult, err := e.executeScheduledCommand(sb, action)
	md.ExecutionCompletedTimestamp = timestamppb.Now()
	if err != nil {
		// Store a timed-out action's stdout and stderr in the CAS, so that
		// the client can see what it wrote.
		if toErr, ok := errors.AsType[*model.TimeoutError](err); ok {
			md.OutputUploadStartTimestamp = timestamppb.Now()
			if serr := e.saveStdOutErr(action.Fn, toErr.Result); serr != nil {
				return nil, serr
			}
			md.OutputUploadCompletedTimestamp = timestamppb.Now()
			md.WorkerCompletedTimestamp = timestamppb.Now()
			attachExecutionMetadata(toErr.Result, md)
			return nil, toErr
		}
		return nil, fmt.Errorf("failed to execute command: %w", err)
	}

	// Save stdout and stderr to the CAS and update their digests in the action result.
	md.OutputUploadStartTimestamp = timestamppb.Now()
	if err := e.saveStdOutErr(action.Fn, actionResult); err != nil {
		return nil, err
	}

	// Go through all output files and directories and upload them to the CAS.
	if err := sb.UploadOutputs(action, actionResult); err != nil {
		return nil, fmt.Errorf("failed to upload outputs: %w", err)
	}
	md.OutputUploadCompletedTimestamp = timestamppb.Now()

	// Attach observed input paths to the action result as auxiliary metadata.
	if recorder != nil {
		if err := attachObservedInputs(actionResult, recorder); err != nil {
			return nil, fmt.Errorf("failed to attach observed inputs: %w", err)
		}
	}

	// Finish the timing metadata and attach it to the result.
	md.WorkerCompletedTimestamp = timestamppb.Now()
	attachExecutionMetadata(actionResult, md)
	return actionResult, nil
}

// executeScheduledCommand runs executeCommand on a CPU domain from the
// executor's actionCPUScheduler, waiting for a free slot first, or without
// a domain if NUMA scheduling is disabled.
func (e *Executor) executeScheduledCommand(sb *Sandbox, action *model.Action) (*repb.ActionResult, error) {
	if e.actionCPUScheduler == nil {
		return e.executeCommand(sb, action, nil)
	}
	domain := e.actionCPUScheduler.acquire()
	defer e.actionCPUScheduler.release(domain)
	return e.executeCommand(sb, action, domain)
}

// attachExecutionMetadata sets ar.ExecutionMetadata to md, and moves the
// virtual execution duration and the AuxiliaryMetadata that ar already
// carries, such as the observed inputs, into md.
func attachExecutionMetadata(ar *repb.ActionResult, md *repb.ExecutedActionMetadata) {
	if ar.ExecutionMetadata != nil {
		md.VirtualExecutionDuration = ar.ExecutionMetadata.VirtualExecutionDuration
		md.AuxiliaryMetadata = ar.ExecutionMetadata.AuxiliaryMetadata
	}
	ar.ExecutionMetadata = md
}

// saveStdOutErr stores the raw stdout and stderr of actionResult in the CAS,
// sets its stdout and stderr digests, and clears the raw bytes. The result is
// digest-only, so that it can be cached and shared between merged requests as
// is; the execution service inlines content per request.
func (e *Executor) saveStdOutErr(fn digest.Function, actionResult *repb.ActionResult) error {
	d, err := e.cas.Put(fn, actionResult.StdoutRaw)
	if err != nil {
		return status.Errorf(codes.Internal, "failed to put stdout into CAS: %v", err)
	}
	actionResult.StdoutDigest = d.Proto()

	d, err = e.cas.Put(fn, actionResult.StderrRaw)
	if err != nil {
		return status.Errorf(codes.Internal, "failed to put stderr into CAS: %v", err)
	}
	actionResult.StderrDigest = d.Proto()

	actionResult.StdoutRaw = nil
	actionResult.StderrRaw = nil

	return nil
}

// nsjailArgs returns nsjail's command line up to the action's arguments,
// with the configuration read from configPath. --rw has no field in the
// configuration. It skips nsjail's read-only remount of the root, which can
// fail when inherited mount flags are locked, and leaves the root read-only
// when its mount is.
func (e *Executor) nsjailArgs(configPath string) []string {
	return []string{e.nsjailPath, "--config", configPath, "--rw", "--"}
}

// buildNsjailConfig returns nsjail's configuration for running action in sb,
// one field per line in protobuf text format, with exec_bin program if set.
func (e *Executor) buildNsjailConfig(sb *Sandbox, imageDir string, action *model.Action, program string) []string {
	inputRoot := action.EffectiveInputRootAbsolutePath()

	workDir := path.Join(inputRoot, action.WorkingDir)

	// If we're not using a container image, it means the action should be executed
	// on the host, so we need to set the image path to "/". Otherwise, nsjail will
	// run the command in a completely empty root filesystem, which will fail.
	if imageDir == "" {
		imageDir = "/"
	}

	// Bind-mount the image, or overlay it with the action's own mount points so
	// nsjail never mutates the shared image.
	rootMount := fmt.Sprintf(`mount { src: %q dst: "/" is_bind: true }`, imageDir)
	if sb.imageLayerDir != "" {
		rootMount = fmt.Sprintf(`mount { src: "overlay" dst: "/" fstype: "overlay" options: %q rw: true }`,
			fmt.Sprintf("lowerdir=%s:%s", sb.imageLayerDir, imageDir))
	}

	cfg := []string{
		"log_level: WARNING",
		"mount_proc: true",
		rootMount,
		fmt.Sprintf("cwd: %q", workDir),
		fmt.Sprintf("envar: %q", "HOME="+workDir),
		fmt.Sprintf("envar: %q", "PATH="+strings.Join(defaultSearchPath, ":")),
	}

	// Add any mounts required by the sandbox.
	cfg = append(cfg, sb.nsjailMounts...)

	// Pass the values in the configuration, because nsjail's own loader would
	// act on variables such as LD_PRELOAD in its environment.
	for _, v := range action.EnvVars {
		cfg = append(cfg, fmt.Sprintf("envar: %q", v.Name+"="+v.Value))
	}

	// Provide a minimal /dev environment. We need to explicitly set the mode to 0755,
	// because otherwise nsjail sets the sticky bit on /dev, which causes "Permission denied"
	// errors when shells try to write into /dev/null.
	// See: https://github.com/lucidBrot/kctf-usage?tab=readme-ov-file#mount-devnull
	cfg = append(cfg, `mount { src: "none" dst: "/dev" fstype: "tmpfs" options: "mode=0755" rw: true }`)
	cfg = append(cfg, `mount { src: "/dev/null" dst: "/dev/null" is_bind: true rw: true }`)
	cfg = append(cfg, `mount { src: "/dev/zero" dst: "/dev/zero" is_bind: true }`)

	// Python and other tools use /dev/shm for shared memory, so we need to mount it.
	// Otherwise we get errors like this:
	// _multiprocessing.SemLock(kind, value, maxvalue)
	//   OSError: [Errno 38] Function not implemented
	cfg = append(cfg, `mount { dst: "/dev/shm" fstype: "tmpfs" options: "size=4194304" rw: true is_dir: true }`)

	// Some tools use /tmp for temporary files, so we need to mount it.
	// Otherwise we get errors like this:
	//   clang: error: unable to make temporary file: Read-only file system
	cfg = append(cfg, `mount { src: "none" dst: "/tmp" fstype: "tmpfs" options: "size=2G" rw: true }`)

	// nsjail applies rather strict resource limits by default, which can cause
	// some tools to fail. We disable them here for now, until we figure out
	// a set of limits that works for most tools.
	cfg = append(cfg, "disable_rl: true")

	// Let executeCommand enforce the deadline, so that a timeout isn't
	// reported as exit code 137. Killing nsjail also kills the jailed process
	// through its parent-death signal.
	cfg = append(cfg, "time_limit: 0")

	// Keep actions in the host's network namespace when network access is
	// allowed.
	if e.allowNetwork {
		cfg = append(cfg, "clone_newnet: false")
	}

	// nsjail would run a name without a slash from the working directory.
	if program != "" {
		cfg = append(cfg, fmt.Sprintf("exec_bin { path: %q }", program))
	}

	return cfg
}

// executeCommand runs action in the prepared sandbox sb. A command that
// finishes returns an ActionResult and no error, including for a nonzero exit
// code. A timeout kills the command and returns a *model.TimeoutError with its
// exit code, stdout and stderr. If domain is not nil, the command and every
// process it starts run on the domain's CPUs.
func (e *Executor) executeCommand(sb *Sandbox, action *model.Action, domain *cpuDomain) (*repb.ActionResult, error) {
	if action.ContainerImage == "" && !e.allowHostFS {
		return nil, fmt.Errorf("action has no container image and --allow_host_fs is not set; refusing to expose host filesystem")
	}
	if action.ContainerImage != "" && e.nsjailPath == "" {
		return nil, fmt.Errorf("action requires container image, but nsjail is not available")
	}

	var args []string
	var nsjailConfig *os.File

	// program is what resolveProgram found for the action's first argument.
	var program string

	if e.nsjailPath != "" {
		// Prepare the container image for the action, if one is specified.
		var imageDir string
		if action.ContainerImage != "" {
			var err error
			imageDir, err = e.images.FetchImage(action.ContainerImage)
			if err != nil {
				return nil, fmt.Errorf("failed to fetch container image: %w", err)
			}

			// Create the mount points that the image lacks in a layer of
			// this action's own, next to the sandbox directory, which is
			// the input root itself under the Files strategy.
			layerDir := sb.sandboxDir + ".mounts"
			defer deleteSandbox(layerDir)
			mountPoints := append([]string{action.EffectiveInputRootAbsolutePath()}, systemMountPoints...)
			created, err := createMountPoints(layerDir, imageDir, mountPoints)
			if err != nil {
				return nil, fmt.Errorf("failed to create mount points for container image: %w", err)
			}
			if created {
				sb.imageLayerDir = layerDir
			}
		}

		// Find the program as the action sees its file system.
		root := imageDir
		if root == "" {
			root = "/"
		}
		var err error
		inputRoot := action.EffectiveInputRootAbsolutePath()
		if program, err = resolveProgram(action, root, inputRoot, path.Join(inputRoot, action.WorkingDir)); err != nil {
			return nil, err
		}

		// If nsjail is available, we use it to sandbox the command.
		nsjailConfig, err = newNsjailConfigFile(e.buildNsjailConfig(sb, imageDir, action, program))
		if err != nil {
			return nil, fmt.Errorf("failed to create nsjail config: %w", err)
		}
		defer nsjailConfig.Close()
		args = e.nsjailArgs("/dev/fd/3")
	} else {
		// Without nsjail, find the program on the host, not in Kajiya's PATH.
		workDir, err := filepath.Abs(filepath.Join(sb.sandboxDir, action.WorkingDir))
		if err != nil {
			return nil, fmt.Errorf("failed to resolve working directory: %w", err)
		}
		if runtime.GOOS == "windows" {
			program, err = resolveWindowsProgram(action, workDir)
		} else {
			program, err = resolveProgram(action, "/", "", filepath.ToSlash(workDir))
		}
		if err != nil {
			return nil, err
		}
	}

	args = append(args, action.Args...)

	// Kill the command once it exceeds its timeout. The virtual execution
	// duration counts from the same instant as the timeout.
	effectiveTimeout := action.Timeout
	if effectiveTimeout <= 0 {
		effectiveTimeout = e.defaultTimeout
	}
	timeoutStart := time.Now()
	ctx, cancel := context.WithDeadline(context.Background(), timeoutStart.Add(effectiveTimeout))
	defer cancel()

	// Build the command. A start without a cgroup builds it again, because
	// an exec.Cmd can be started only once.
	var stdout, stderr bytes.Buffer
	newCmd := func() *exec.Cmd {
		// exec.Command would look a name without a slash up in Kajiya's
		// own PATH, so set the path and the arguments directly. Without
		// nsjail, run the program that resolveProgram found.
		c := exec.CommandContext(ctx, "/nonexistent")
		c.Path, c.Args = args[0], args
		if e.nsjailPath == "" && program != "" {
			c.Path = program
		}

		// If we're using nsjail, the working directory doesn't really matter, because nsjail will
		// change to the correct working directory inside the sandbox anyway. However, if we're not
		// using nsjail, we need to set the working directory to the sandbox directory.
		c.Dir = sb.sandboxDir
		if e.nsjailPath == "" {
			c.Dir = filepath.Join(c.Dir, action.WorkingDir)
		}

		if e.nsjailPath != "" {
			c.Env = []string{}
			c.ExtraFiles = []*os.File{nsjailConfig}
			c.WaitDelay = 5 * time.Second
		} else {
			for _, v := range action.EnvVars {
				c.Env = append(c.Env, fmt.Sprintf("%s=%s", v.Name, v.Value))
			}
			configureProcessGroup(c)
		}

		c.Stdout = &stdout
		c.Stderr = &stderr
		return c
	}
	c := newCmd()

	// Lease a cgroup for the action, if the executor has action cgroups.
	// Without one, the action still runs, but without telemetry.
	var actionCgroup *actioncgroup.Action
	releaseCgroup := func() {
		if actionCgroup == nil {
			return
		}
		if err := actionCgroup.Close(); err != nil {
			slog.Warn("failed to release action cgroup", "error", err)
		}
		actionCgroup = nil
	}
	defer releaseCgroup()
	if e.actionCgroups != nil && !e.actionCgroupsBlocked.Load() {
		var err error
		actionCgroup, err = e.actionCgroups.NewAction()
		if err != nil {
			slog.Warn("failed to create action cgroup; executing without cgroup telemetry", "error", err)
		} else {
			actionCgroup.Attach(c)
		}
	}

	// Run the command, starting it on the domain's CPUs if there is a
	// domain. Wait's error doesn't tell the deadline from other signals, so
	// check ctx to recognize the timeout. Check it right away, because
	// reading the telemetry can take long enough to pass the deadline.
	startedAt := time.Now()
	runErr := startWithCPUAffinity(domain, c.Start)

	// Start the command again without its cgroup if starting in a cgroup was
	// blocked (ENOSYS/EPERM from seccomp on clone3, or EACCES on cgroup.procs),
	// and stop using cgroups.
	if actionCgroup != nil && isActionCgroupStartBlocked(runErr) {
		releaseCgroup()
		if e.actionCgroupsBlocked.CompareAndSwap(false, true) {
			slog.Warn("can't start actions in cgroups; executing without cgroup telemetry", "error", runErr)
		}
		c = newCmd()
		startedAt = time.Now()
		runErr = startWithCPUAffinity(domain, c.Start)
	}
	if runErr == nil {
		runErr = c.Wait()
	}
	duration := time.Since(timeoutStart)
	timedOut := runErr != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)

	// Read the counters of the action's cgroup, if it ran in one. A failure
	// loses only diagnostics, so it doesn't fail the action.
	var telemetry *actionmetrics.Telemetry
	if c.ProcessState != nil && actionCgroup != nil {
		value, err := actionCgroup.Metrics(time.Since(startedAt))
		if err != nil {
			slog.Warn("failed to collect action cgroup telemetry", "error", err)
		} else {
			telemetry = &value
		}
	}

	// Report a timeout with the partial result, and errors other than a
	// non-zero exit code as such.
	if timedOut {
		return nil, &model.TimeoutError{
			Result:  commandResult(c.ProcessState, &stdout, &stderr, duration, telemetry),
			Timeout: effectiveTimeout,
		}
	}
	if runErr != nil {
		// ExitError just means that the command returned a non-zero exit code.
		// In that case we just set the ExitCode in the ActionResult to it.
		// However, other errors mean that something went wrong, and we need to
		// return them to the caller.
		if _, ok := errors.AsType[*exec.ExitError](runErr); !ok {
			return nil, runErr
		}
	}

	return commandResult(c.ProcessState, &stdout, &stderr, duration, telemetry), nil
}

// commandResult returns the ActionResult of a command that exited with state,
// or that never started if state is nil, with the raw stdout and stderr it
// wrote, and the duration it ran. The result carries the command's resource
// usage, if the platform reports it, and telemetry unless it is nil, as
// AuxiliaryMetadata that actionmetrics.FromAuxiliaryMetadata and
// actionmetrics.TelemetryFromAuxiliaryMetadata decode.
func commandResult(state *os.ProcessState, stdout, stderr *bytes.Buffer, duration time.Duration, telemetry *actionmetrics.Telemetry) *repb.ActionResult {
	// Record the exit code and output.
	result := &repb.ActionResult{
		ExitCode:  exitCode(state),
		StdoutRaw: stdout.Bytes(),
		StderrRaw: stderr.Bytes(),
		ExecutionMetadata: &repb.ExecutedActionMetadata{
			VirtualExecutionDuration: durationpb.New(duration),
		},
	}

	// Attach the resource usage of the command and the descendants it waited
	// for. A failure to encode it loses only diagnostics, so it doesn't fail
	// the action.
	var auxiliary []*anypb.Any
	if usage, ok := processResourceUsage(state); ok {
		metadata, err := actionmetrics.NewAuxiliaryMetadata(usage)
		if err != nil {
			slog.Warn("failed to encode action resource usage", "error", err)
		} else {
			auxiliary = append(auxiliary, metadata)
		}
	}

	// Attach the telemetry of the action's cgroup, if any. A failure to
	// encode it also loses only diagnostics.
	if telemetry != nil {
		metadata, err := actionmetrics.NewTelemetryAuxiliaryMetadata(*telemetry)
		if err != nil {
			slog.Warn("failed to encode action cgroup telemetry", "error", err)
		} else {
			auxiliary = append(auxiliary, metadata)
		}
	}
	result.ExecutionMetadata.AuxiliaryMetadata = auxiliary
	return result
}

// exitCode returns the exit code of a command that exited with state, or -1
// if state is nil. Like shells, it reports a command that a signal killed as
// 128 plus the signal number.
func exitCode(state *os.ProcessState) int32 {
	if state == nil {
		return -1
	}
	if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int32(ws.Signal())
	}
	return int32(state.ExitCode())
}

func deleteSandbox(dir string) {
	// The "work" directory is a special case, because it is used by the kernel as a temporary
	// scratch space for overlayfs. It will usually be empty or only contain very few
	// directories or marker files without any permission bits set. We need to reset them so
	// that os.RemoveAll() below can successfully delete this dir.
	_ = filepath.WalkDir(filepath.Join(dir, "work"), func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(path, 0700)
		}
		return nil
	})

	// First, try to delete the sandbox via os.RemoveAll. This works in most cases and is the
	// fastest way, using the least amount of CPU and syscalls.
	if err := os.RemoveAll(dir); err == nil {
		return
	}

	// If that didn't work, the action probably created a directory with restrictive
	// permissions, so we need to walk through all directories and give their owner full
	// access. RemoveAll reads a directory to list its entries, and unlinking them needs
	// write and search permission.
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			fi, err := d.Info()
			if err != nil {
				slog.Error("failed to get file info", "path", path, "error", err)
				return nil
			}
			mode := fi.Mode()
			if mode&0700 != 0700 {
				err = os.Chmod(path, mode|0700)
				if err != nil {
					slog.Error("failed to chmod", "path", path, "error", err)
				}
			}
		}
		return nil
	})
	if err := os.RemoveAll(dir); err != nil {
		slog.Error("failed to remove sandbox", "path", dir, "error", err)
	}
}

// isActionCgroupStartBlocked reports whether err indicates starting a process
// inside an action cgroup is blocked (seccomp ENOSYS/EPERM on clone3, or
// EACCES on the common ancestor's cgroup.procs).
func isActionCgroupStartBlocked(err error) bool {
	return errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES)
}
