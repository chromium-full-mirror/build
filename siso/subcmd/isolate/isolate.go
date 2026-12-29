// Copyright 2024 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package isolate uploads and computes tree digest for each targets.
package isolate

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"uuid"

	"cloud.google.com/go/logging"
	"github.com/google/subcommands"
	"golang.org/x/sync/errgroup"
	mrpb "google.golang.org/genproto/googleapis/api/monitoredres"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/auth/cred"
	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/build/ninjabuild"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/o11y/sisolog"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/reapi/merkletree"
	"go.chromium.org/build/siso/signals"
	"go.chromium.org/build/siso/ui"
)

const usage = `isolate uploads and computes tree digest for each targets.

 $ siso isolate [-project <project>] [-src_cas_instance <instance>] \
    -C <dir> \
    -dst_cas_instance projects/<cas project>/instances/<instance> \
    -dump_json <output json path> \
    <target> ...

`

// Cmd returns the Command for the `isolate` subcommand.
func Cmd(authOpts func() cred.Options) *Command {
	return &Command{
		authOpts: authOpts,
	}
}

func (*Command) Name() string {
	return "isolate"
}

func (*Command) Synopsis() string {
	return "isolate uploads and computes tree digests"
}

func (*Command) Usage() string {
	return usage
}

// Command implements isolate subcommand.
type Command struct {
	Flags     *flag.FlagSet
	authOpts  func() cred.Options
	projectID string
	srcreopt  *reapi.Option
	dstreopt  *reapi.Option

	outDir ninjabuild.DirFlag

	fsopt *hashfs.Option

	dumpJSON string

	jobID              string
	namespace          string
	enableCloudLogging bool
}

func (c *Command) SetFlags(flagSet *flag.FlagSet) {
	flagSet.StringVar(&c.projectID, "project", os.Getenv("SISO_PROJECT"), "cloud project ID. can be set by $SISO_PROJECT")
	c.srcreopt = new(reapi.Option)
	c.srcreopt.Prefix = "src_cas"
	c.srcreopt.RegisterFlags(flagSet, reapi.Envs("SRC_CAS"))

	c.dstreopt = new(reapi.Option)
	c.dstreopt.Prefix = "dst_cas"
	c.dstreopt.RegisterFlags(flagSet, reapi.Envs("DST_CAS"))
	flagSet.StringVar(&c.dstreopt.Instance, "cas_instance", "", "alias of -dst_cas_instance for backward compatibility")

	c.outDir.RegisterFlags(flagSet)

	c.fsopt = new(hashfs.Option)
	c.fsopt.StateFile = ".siso_fs_state"
	c.fsopt.RegisterFlags(flagSet)

	flagSet.StringVar(&c.dumpJSON, "dump_json", "", "dump in json file")

	flagSet.StringVar(&c.jobID, "job_id", uuid.New().String(), "ID for a grouping of related builds such as a Buildbucket job. ")
	flagSet.StringVar(&c.namespace, "namespace", "", "namespace for cloud logging's resource label")
	flagSet.BoolVar(&c.enableCloudLogging, "enable_cloud_logging", true, "enable cloud logging")
}

func (c *Command) Execute(ctx context.Context, flagSet *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	c.Flags = flagSet
	err := c.run(ctx)
	if err != nil {
		switch {
		case errors.Is(err, flag.ErrHelp):
			fmt.Fprintf(os.Stderr, "%s\n", usage)
			return subcommands.ExitUsageError
		default:
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return subcommands.ExitFailure
		}
	}
	return subcommands.ExitSuccess
}

type errInterrupted struct{}

func (errInterrupted) Error() string        { return "interrupt by signal" }
func (errInterrupted) Is(target error) bool { return target == context.Canceled }

func (c *Command) run(ctx context.Context) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer signals.HandleInterrupt(ctx, func() {
		cancel(errInterrupted{})
	})()
	started := time.Now()
	// Resolve any relative top-level -log_dir before initWorkdirs chdirs into -C.
	topLogDir := sisolog.LogDir()
	if topLogDir != "" && !filepath.IsAbs(topLogDir) {
		if abs, err := filepath.Abs(topLogDir); err == nil {
			topLogDir = abs
		}
	}

	var closeLocalLog func() error
	var closeCloudLog func()
	var localLogPath string
	defer func() {
		if r := recover(); r != nil {
			if closeCloudLog != nil || (!sisolog.LogToStderr() && closeLocalLog != nil) {
				const size = 64 << 10
				buf := make([]byte, size)
				buf = buf[:runtime.Stack(buf, false)]
				sisolog.LogPanicContext(ctx, fmt.Sprintf("isolate panic: %v\n%s", r, buf))
			}
			if closeCloudLog != nil {
				closeCloudLog()
			}
			if closeLocalLog != nil {
				_ = closeLocalLog()
			}
			panic(r)
		}
		if closeCloudLog != nil {
			closeCloudLog()
		}
		if closeLocalLog != nil {
			if cerr := closeLocalLog(); cerr != nil {
				fmt.Fprintf(os.Stderr, "failed to close local log: %v\n", cerr)
			}
		}
	}()
	if topLogDir != "" {
		if logPath, closeLog, lerr := initLocalLog(topLogDir); lerr != nil {
			fmt.Fprintf(os.Stderr, "failed to open local log: %v\n", lerr)
		} else {
			localLogPath = logPath
			closeLocalLog = closeLog
		}
	}

	workspaceRoot, outDir, err := c.initWorkdirs(ctx)
	if err != nil {
		return err
	}
	if len(c.jobID) > 1024 {
		return fmt.Errorf("-job_id length %d must be less than 1024", len(c.jobID))
	}
	projectID := c.srcreopt.UpdateProjectID(c.projectID)
	err = c.srcreopt.CheckValid()
	if err != nil {
		return fmt.Errorf("reapi option for src cas is invalid: %w", err)
	}
	spin := ui.Default.NewSpinner()
	var credential cred.Cred
	if c.srcreopt.NeedCred() || c.enableCloudLogging {
		spin.Start("init credentials")
		credential, err = cred.New(ctx, c.srcreopt.ServiceURI(), c.authOpts())
		if err != nil {
			spin.Stop(errors.New(""))
			return err
		}
		spin.Stop(nil)
	}
	if c.enableCloudLogging {
		logCtx, loggerURL, done, err := c.initCloudLogging(ctx, projectID, c.namespace, credential, closeLocalLog != nil)
		if err != nil {
			// b/335295396 Compile step hitting write requests quota
			// rather than build fails, fallback to local log.
			fmt.Fprintf(os.Stderr, "cloud logging: %v\n", err)
			if closeLocalLog == nil {
				logPath, closeLog, lerr := initFallbackLocalLog(topLogDir)
				if lerr != nil {
					fmt.Fprintf(os.Stderr, "failed to open local log: %v\n", lerr)
				} else {
					localLogPath = logPath
					closeLocalLog = closeLog
				}
			}
			if localLogPath != "" {
				fmt.Fprintf(os.Stderr, "fallback to local log: %s\n", localLogPath)
			} else {
				fmt.Fprintln(os.Stderr, "fallback to local log")
			}
			c.enableCloudLogging = false
		} else {
			fmt.Fprintln(os.Stderr, loggerURL)
			closeCloudLog = done
			ctx = logCtx
		}
	} else if closeLocalLog == nil {
		if _, closeLog, lerr := initFallbackLocalLog(topLogDir); lerr != nil {
			fmt.Fprintf(os.Stderr, "failed to open local log: %v\n", lerr)
		} else {
			closeLocalLog = closeLog
		}
	}

	// The hashfs digests are computed once and uploaded to the dst backend, so
	// both sides must use the same content digest function.
	srcFn, err := reapi.ParseDigestFunction(c.srcreopt.DigestFunction)
	if err != nil {
		return fmt.Errorf("invalid -src_cas_digest_function: %w", err)
	}
	dstFn, err := reapi.ParseDigestFunction(c.dstreopt.DigestFunction)
	if err != nil {
		return fmt.Errorf("invalid -dst_cas_digest_function: %w", err)
	}
	if srcFn != dstFn {
		return fmt.Errorf("content digest function mismatch: -src_cas_digest_function=%s -dst_cas_digest_function=%s: one isolate run supports a single content-hash function", srcFn, dstFn)
	}
	// Deliberately flag-driven: the digest function recorded in the persisted
	// state is ignored. If it differs from -src_cas_digest_function, SetState
	// discards the stale entries and isolate rehashes — slow but correct.
	c.fsopt.DigestFunction = srcFn

	ui.Default.Printf("use %s\n", c.srcreopt)
	ctx = reapi.NewContext(ctx, nil)
	client, err := reapi.New(ctx, credential, *c.srcreopt)
	if err == nil {
		err = client.Init(ctx)
	}
	if err != nil {
		return fmt.Errorf("failed to initialize reapi client for src cas: %w", err)
	}
	defer func() {
		err := client.Close()
		if err != nil {
			slog.ErrorContext(ctx, "close reapi client for src cas", "err", err)
		}
	}()
	artifactStore := client.CacheStore()

	ui.Default.PrintLines(fmt.Sprintf("target cas instance: %s\n", c.dstreopt.Instance))

	ccred, err := c.dstCASCred(ctx)
	if err != nil {
		return fmt.Errorf("failed to get credential for dst cas: %w", err)
	}
	// isolate uploads a handful of targets concurrently and each target's
	// upload set is large; enable per-UploadAll parallel batch/stream RPCs.
	dstreopt := *c.dstreopt
	dstreopt.UploadConcurrency = max(32, runtime.GOMAXPROCS(0)*4)
	casClient, err := reapi.New(ctx, ccred, dstreopt)
	if err == nil {
		err = casClient.Init(ctx)
	}
	if err != nil {
		return fmt.Errorf("failed to initialize reapi client for dst cas: %w", err)
	}
	defer func() {
		err := casClient.Close()
		if err != nil {
			slog.ErrorContext(ctx, "close reapi client dst cas", "err", err)
		}
	}()

	st, err := hashfs.Load(ctx, *c.fsopt)
	if err != nil {
		return fmt.Errorf("failed to load %s: %w", c.fsopt.StateFile, err)
	}
	c.fsopt.StateFile = ""
	c.fsopt.DataSource = artifactStore
	c.fsopt.OutputLocal = func(context.Context, string, bool) bool {
		return false
	}
	hashFS, err := hashfs.New(ctx, *c.fsopt)
	if err != nil {
		return err
	}
	err = hashFS.SetState(ctx, st)
	if err != nil {
		return err
	}
	err = hashFS.WaitReady(ctx)
	if err != nil {
		return err
	}
	var (
		mu     sync.Mutex
		result = make(map[string]string)
	)
	eg, ectx := errgroup.WithContext(ctx)
	for _, target := range c.Flags.Args() {
		eg.Go(func() error {
			targetStarted := time.Now()
			d, err := upload(ectx, workspaceRoot, outDir, hashFS, casClient, target)
			duration := time.Since(targetStarted)
			if err != nil {
				return fmt.Errorf("failed for %s in %s: %w", target, duration, err)
			}
			mu.Lock()
			result[target] = d.String()
			mu.Unlock()
			slog.InfoContext(ectx, "uploaded digest", "target", target, "digest", d, "duration", duration)
			ui.Default.PrintLines(fmt.Sprintf("uploaded digest for %s: %s in %s\n", target, d, duration))
			return nil
		})
	}
	err = eg.Wait()
	if err != nil {
		return err
	}
	if c.dumpJSON != "" {
		buf, err := json.MarshalIndent(result, "", " ")
		if err != nil {
			return err
		}
		err = os.WriteFile(c.dumpJSON, buf, 0644)
		if err != nil {
			return err
		}
	}
	ui.Default.PrintLines(fmt.Sprintf("done %s\n", time.Since(started)))
	return nil
}

func (c *Command) initWorkdirs(ctx context.Context) (string, string, error) {
	_, workspaceRoot, outDir, err := ninjabuild.InitDir(ctx, c.outDir)
	if err != nil {
		return "", "", err
	}
	slog.InfoContext(ctx, "workspace root", "dir", workspaceRoot)
	slog.InfoContext(ctx, "output directory in workspace", "dir", outDir)
	return workspaceRoot, outDir, err
}

func (c *Command) dstCASCred(ctx context.Context) (cred.Cred, error) {
	if c.dstreopt.Instance == "default_instance" || c.dstreopt.Instance == "" {
		return cred.Cred{}, fmt.Errorf("-dst_cas_instance must be set")
	}
	if !strings.HasPrefix(c.dstreopt.Instance, "projects/") {
		return cred.Cred{}, fmt.Errorf(
			"-dst_cas_instance must be in projects/<project>/instances/<instance> format. got %q", c.dstreopt.Instance)
	}
	project := strings.Split(c.dstreopt.Instance, "/")[1]
	// Use Swarming specific authentication mechanism.
	authOpts := cred.AuthOpts("luci-auth",
		"context",
		"--act-as-service-account",
		fmt.Sprintf("cas-read-write@%s.iam.gserviceaccount.com", project),
		"--act-via-realm",
		fmt.Sprintf("@internal:%s/cas-read-write", project),
	)
	return cred.New(ctx, c.dstreopt.ServiceURI(), authOpts)
}

func upload(ctx context.Context, workspaceRoot, outDir string, hashFS *hashfs.HashFS, casClient *reapi.Client, target string) (digest.Digest, error) {
	isolateName := fmt.Sprintf("%s.isolate", target)
	buf, err := os.ReadFile(isolateName)
	if err != nil {
		return digest.Digest{}, err
	}
	v := make(map[string]any)
	err = json.Unmarshal(buf, &v)
	if err != nil {
		return digest.Digest{}, fmt.Errorf("failed to unmarshal %s: %w", isolateName, err)
	}
	variables, ok := v["variables"].(map[string]any)
	if !ok {
		return digest.Digest{}, fmt.Errorf(`no "variables" in %s`, isolateName)
	}
	filesArray, ok := variables["files"].([]any)
	if !ok {
		return digest.Digest{}, fmt.Errorf(`no "variables.files" in %s`, isolateName)
	}
	// Construct a CAS tree, traversing directories after expanding directory entries.
	// Some files are ignored by isolate command by default. e.g. *.pyc, .git/ dir.
	// See also https://crrev.com/9ec59f1bc4603981e8ebb9c8fccfd16a311fd7fa/client/isolate/isolate.go#93
	fnames := make([]string, 0, len(filesArray))
	for i, f := range filesArray {
		fname, ok := f.(string)
		if !ok {
			return digest.Digest{}, fmt.Errorf(`not string in "variables.files[%d]" %v (%T)`, i, f, f)
		}
		// Expand directory entries.
		pathname := filepath.ToSlash(filepath.Join(outDir, fname))
		fi, err := hashFS.Stat(ctx, workspaceRoot, path.Path(pathname))
		if err != nil {
			return digest.Digest{}, err
		}
		if !fi.IsDir() {
			fnames = append(fnames, fname)
			continue
		}
		slog.InfoContext(ctx, "expand dir", "path", pathname)
		fsys := hashFS.FileSystem(ctx, filepath.Join(workspaceRoot, pathname))
		err = fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && d.Name() == ".git" {
				return fs.SkipDir
			}
			fnames = append(fnames, filepath.ToSlash(filepath.Join(fname, path)))
			return nil
		})
		if err != nil {
			return digest.Digest{}, err
		}
	}
	ds := blob.NewStore()
	tree := merkletree.New(hashFS.DigestFunction(), ds)
	for _, fname := range fnames {
		pathname := filepath.ToSlash(filepath.Join(outDir, fname))
		// To match with the implementation of `isolate` command,
		// exclude only *.pyc file, while keeping an empty __pycache__/ dir.
		if strings.HasSuffix(pathname, ".pyc") {
			continue
		}
		ents, err := hashFS.Entries(ctx, workspaceRoot, []path.Path{path.Path(pathname)})
		if err != nil {
			return digest.Digest{}, err
		}
		if len(ents) == 0 {
			return digest.Digest{}, fmt.Errorf("no digest for %s", pathname)
		}
		ent := ents[0]
		// To match with the implementation of `isolate` command,
		// trim '/' suffix from symlink targets.
		// See also https://github.com/bazelbuild/remote-apis-sdks/blob/f4821a2a072c44f9af83002cf7a272fff8223fa3/go/pkg/cas/upload.go#L790C11-L790C25
		if ent.Target != "" {
			ent.Target = filepath.Clean(ent.Target)
		}
		err = tree.Set(ent)
		if err != nil {
			return digest.Digest{}, err
		}
	}
	d, err := tree.Build(ctx)
	if err != nil {
		return digest.Digest{}, err
	}
	slog.InfoContext(ctx, "upload", "digest", d, "target", target)
	started := time.Now()
	n, err := casClient.UploadAll(ctx, ds)
	if err != nil {
		return digest.Digest{}, err
	}
	slog.InfoContext(ctx, "uploaded", "count", n, "target", target, "duration", time.Since(started))
	return d, nil
}

// initLocalLog opens a unique local log file in logDir (or os.TempDir() when
// logDir is empty) and drains buffered startup logs into it. When -logtostderr
// is enabled, it returns an empty path and a no-op closer without creating a file.
func initLocalLog(logDir string) (string, func() error, error) {
	if sisolog.LogToStderr() {
		return "", func() error { return nil }, nil
	}
	dir := cmp.Or(logDir, os.TempDir())
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", nil, err
	}
	return sisolog.CreateLocalLogFile(dir, "siso_isolate.*.INFO")
}

// initFallbackLocalLog opens a local log file in os.TempDir() after an empty or
// failed top-level -log_dir attempt. If topLogDir already cleaned to
// os.TempDir(), it skips retrying the same failing directory.
func initFallbackLocalLog(topLogDir string) (string, func() error, error) {
	if topLogDir != "" && filepath.Clean(topLogDir) == filepath.Clean(os.TempDir()) {
		return "", nil, nil
	}
	return initLocalLog("")
}

func (c *Command) initCloudLogging(ctx context.Context, projectID, namespace string, credential cred.Cred, hasLocalLog bool) (context.Context, string, func(), error) {
	taskID := uuid.New().String()
	slog.InfoContext(ctx, "enable cloud logging", "project", projectID, "id", taskID)

	// log_id: "siso.log" and "siso.step"
	// use generic_task resource
	// https://cloud.google.com/logging/docs/api/v2/resource-list
	// https://cloud.google.com/monitoring/api/resources#tag_generic_task
	// Share the process-wide SwitchableGRPCLogger installed at init time so
	// grpclog.SetLoggerV2 is never called concurrently at runtime.
	slogger := sisolog.DefaultGRPCLogger()
	client, err := logging.NewClient(ctx, projectID, credential.ClientOptions()...)
	if err != nil {
		return ctx, "", func() {}, err
	}
	rl, err := sisolog.NewRemote(ctx, client, "siso.log", "siso.step", &mrpb.MonitoredResource{
		Type: "generic_task",
		// should set labels for generic_task.
		// see https://cloud.google.com/logging/docs/api/v2/resource-list
		Labels: map[string]string{
			"project_id": projectID,
			"job":        c.jobID,
			"task_id":    taskID,
			// TODO: Set location appropriately.
			// GCE VMs/Cloudtops -> GCP region
			// Developer workstations/laptops -> "global" or a location group. e.g. "US", "EMEA", "APAC"
			"location":  "global",
			"namespace": namespace,
		},
	}, "")
	if err != nil {
		return ctx, "", func() {}, err
	}
	ctx = sisolog.WithRemote(ctx, rl)
	slogger.SetRemote(rl)
	return ctx, rl.URL(), func() {
		slogger.SetRemote(nil)
		errch := make(chan error, 1)
		go func() {
			errch <- rl.Close()
		}()
		timeout := 10 * time.Second
		// Log locally without ctx's RemoteLogger while closing the remote sink.
		select {
		case <-time.After(timeout):
			slog.Warn("cloud logging close timed out", "timeout", timeout)
			if !hasLocalLog && !sisolog.LogToStderr() {
				fmt.Fprintf(os.Stderr, "cloud logging close timed out after %v\n", timeout)
			}
		case err := <-errch:
			if err != nil {
				slog.Warn("failed to close Cloud logger", "err", err)
				if !hasLocalLog && !sisolog.LogToStderr() {
					fmt.Fprintf(os.Stderr, "failed to close Cloud logger: %v\n", err)
				}
			}
		}
	}, nil
}
