// Copyright 2025 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninja

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/compute/metadata"
	"cloud.google.com/go/logging"
	"cloud.google.com/go/profiler"
	cloudmetric "github.com/GoogleCloudPlatform/opentelemetry-operations-go/exporter/metric" //nolint:staticcheck // SA1019: deprecated in v0.62.0; migrate to OTLP exporter
	"github.com/klauspost/cpuid/v2"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	smetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	mrpb "google.golang.org/genproto/googleapis/api/monitoredres"
	rspb "google.golang.org/genproto/googleapis/devtools/resultstore/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/timestamppb"

	"go.chromium.org/build/siso/auth/cred"
	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/build/metadata/host"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/o11y/monitoring"
	"go.chromium.org/build/siso/o11y/resultstore"
	"go.chromium.org/build/siso/o11y/sisolog"
	"go.chromium.org/build/siso/o11y/trace"
	sisopath "go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/reapi/merkletree"
	"go.chromium.org/build/siso/ui"
	"go.chromium.org/build/siso/version"
)

func (c *Command) initTracer(ctx context.Context) (*trace.Tracer, error) {
	if c.traceJSON != "" {
		if !filepath.IsAbs(c.traceJSON) {
			c.traceJSON = filepath.Join(c.logDir, c.traceJSON)
		}
		rotateFiles(ctx, c.traceJSON)
	}
	return trace.NewTracer(ctx, c.traceJSON)
}

// initCloudLogging initializes cloud logging.
// It returns a new context with a remote logger, the logger's URL, a function to close the logger, and any error that occurred.
func (c *Command) initCloudLogging(ctx context.Context, projectID, namespace string, credential cred.Cred) (context.Context, string, func(), error) {
	slog.InfoContext(ctx, "enable cloud logging", "project", projectID, "id", c.buildID)

	// log_id: "siso.log" and "siso.step"
	// use generic_task resource
	// https://cloud.google.com/logging/docs/api/v2/resource-list
	// https://cloud.google.com/monitoring/api/resources#tag_generic_task
	// Share the process-wide SwitchableGRPCLogger installed at init time so
	// grpclog.SetLoggerV2 is never called concurrently at runtime.
	slogger := sisolog.DefaultGRPCLogger()
	res := &mrpb.MonitoredResource{
		Type: "generic_task",
		// should set labels for generic_task.
		// see https://cloud.google.com/logging/docs/api/v2/resource-list
		Labels: map[string]string{
			"project_id": projectID,
			"job":        c.jobID,
			"task_id":    c.buildID,
			// TODO: Set location appropriately.
			// GCE VMs/Cloudtops -> GCP region
			// Developer workstations/laptops -> "global" or a location group. e.g. "US", "EMEA", "APAC"
			"location":  "global",
			"namespace": namespace,
		},
	}

	// Prefer the OTLP collector when configured and only dial Cloud Logging lazily on fallback.
	var rl *sisolog.RemoteLogger
	if c.collectorAddress != "" {
		var err error
		rl, err = sisolog.NewRemote(ctx, nil, "siso.log", "siso.step", res, c.collectorAddress)
		if err != nil {
			slog.WarnContext(ctx, "OTEL collector init failed, falling back to direct cloud logging", "err", err)
		}
	}
	if rl == nil {
		client, err := logging.NewClient(ctx, projectID, credential.ClientOptions()...)
		if err != nil {
			return ctx, "", func() {}, err
		}
		rl, err = sisolog.NewRemote(ctx, client, "siso.log", "siso.step", res, "")
		if err != nil {
			return ctx, "", func() {}, err
		}
	}

	rl.SetMetricsLabels(c.metricsLabels)
	ctx = sisolog.WithRemote(ctx, rl)
	slogger.SetRemote(rl)
	return ctx, rl.URL(), func() {
		slogger.SetRemote(nil)
		errch := make(chan error, 1)
		closeStart := time.Now()
		go func() {
			errch <- rl.Close()
		}()
		timeout := 1 * time.Second
		if !c.fastExit {
			timeout = 10 * time.Second
		}
		// Log locally without ctx's RemoteLogger while closing the remote sink.
		select {
		case <-time.After(timeout):
			slog.Warn("cloud logging close timed out", "timeout", timeout)
		case err := <-errch:
			if err != nil {
				slog.Warn("failed to close Cloud logger", "err", err)
			} else {
				slog.Info("cloud logging shutdown", "duration", time.Since(closeStart))
			}
		}
	}, nil
}

func (c *Command) initCloudProfiler(ctx context.Context, projectID string, credential cred.Cred) {
	slog.InfoContext(ctx, "enable cloud profiler", "service", c.cloudProfilerServiceName, "project", projectID)
	config := profiler.Config{
		Service:        c.cloudProfilerServiceName,
		ServiceVersion: fmt.Sprintf("%s/%s", c.version, runtime.GOOS),
		MutexProfiling: true,
		ProjectID:      projectID,
	}
	if metadata.OnGCE() {
		// need to set zone,instance if it seems to run on GCE
		// but metadata failed to reply them. b/376372151
		var err error
		config.Zone, err = metadata.ZoneWithContext(ctx)
		if err != nil {
			slog.WarnContext(ctx, "failed to get zone from metadata", "err", err)
			config.Zone = "us-central1-a"
		}
		config.Instance, err = metadata.InstanceNameWithContext(ctx)
		if err != nil {
			slog.WarnContext(ctx, "failed to get instance from metadata", "err", err)
			config.Instance = "non-gce-instance"
		}
	}
	err := profiler.Start(config, credential.ClientOptions()...)
	if err != nil {
		slog.ErrorContext(ctx, "failed to start cloud profiler", "err", err)
	}
}

func (c *Command) initCloudTrace(ctx context.Context, projectID string, credential cred.Cred) *trace.Exporter {
	slog.InfoContext(ctx, "enable trace", "project", projectID, "threshold", c.traceThreshold)
	traceExporter, err := trace.NewExporter(ctx, trace.Options{
		ProjectID:     projectID,
		ServiceName:   fmt.Sprintf("siso/%s/%s", c.version, runtime.GOOS),
		StepThreshold: c.traceThreshold,
		SpanThreshold: c.traceSpanThreshold,
		ClientOptions: slices.Clone(credential.ClientOptions()),
	})
	if err != nil {
		slog.ErrorContext(ctx, "failed to start trace exporter", "err", err)
	}
	return traceExporter
}

// initCloudMonitoring initializes cloud monitoring.
// It returns a meter provider and any error that occurred.
func (c *Command) initCloudMonitoring(ctx context.Context, credential cred.Cred, metricsProject, rbeProjectID string, labels map[string]string) (*smetric.MeterProvider, error) {
	slog.InfoContext(ctx, "enable cloud monitoring", "project", metricsProject)
	metricConfig, err := monitoring.Setup(ctx, c.version, labels)
	if err != nil {
		return nil, err
	}
	var exporter smetric.Exporter
	if c.collectorAddress != "" {
		exporter, err = newOTELMetricsExporter(ctx, c.collectorAddress)
		if err != nil {
			slog.WarnContext(ctx, "failed to create OTEL metrics exporter, falling back to Cloud Monitoring", "err", err)
		}
	}
	if exporter == nil {
		//nolint:staticcheck // SA1019: cloudmetric deprecated in v0.62.0; migrate to OTLP exporter.
		exporter, err = cloudmetric.New(
			cloudmetric.WithProjectID(metricsProject),
			cloudmetric.WithMonitoringClientOptions(credential.ClientOptions()...),
			cloudmetric.WithMetricDescriptorTypeFormatter(func(metrics metricdata.Metrics) string {
				return fmt.Sprintf("workload.googleapis.com/siso/%s", metrics.Name)
			}),
		)
		if err != nil {
			return nil, err
		}
	}
	mp, err := monitoring.NewMetricProvider(ctx, metricsProject, rbeProjectID, exporter, metricConfig)
	if err != nil {
		return nil, err
	}
	otel.SetMeterProvider(mp)
	slog.InfoContext(ctx, "OpenTelemetry exporter started", "metrics_project", metricsProject, "rbe_project", rbeProjectID)
	return mp, nil
}

func newOTELMetricsExporter(ctx context.Context, collectorAddr string) (smetric.Exporter, error) {
	conn, err := grpc.NewClient(collectorAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("create connection to OTLP collector: %w", err)
	}

	exporter, err := otlpmetricgrpc.New(ctx, otlpmetricgrpc.WithGRPCConn(conn))
	if err != nil {
		return nil, errors.Join(fmt.Errorf("create OTLP metric exporter: %w", err), conn.Close())
	}
	slog.InfoContext(ctx, "OTEL metrics exporter configured", "addr", collectorAddr)
	return exporter, nil
}

// buildProperties builds properties for the invocation that will be uploaded to ResultStore.
// It returns the properties.
func (c *Command) buildProperties(ctx context.Context, buildPath *build.Path) resultstore.Properties {
	properties := resultstore.Properties{}
	properties.Add("dir", buildPath.BaseDir)
	info := cpuinfo(ctx)
	properties.Add("cpu", info)
	info = gcinfo()
	properties.Add("memgc", info)

	ver, err := version.Current()
	if err != nil {
		slog.WarnContext(ctx, "failed to get current version", "err", err)
	} else if ver.IsProdCIPD() {
		properties.Add("cipd_package_name", ver.CIPD.PackageName)
		properties.Add("cipd_instance_id", ver.CIPD.InstanceID)
	} else if ver.Build != nil {
		properties.Add("go_version", ver.Build.GoVersion)
		properties.Add("go_module_path", ver.Build.Main.Path)
		properties.Add("go_module_version", ver.Build.Main.Version)
		properties.Add("go_module_sum", ver.Build.Main.Sum)
		bs := ver.BuildSettings()
		for _, k := range slices.Sorted(maps.Keys(bs)) {
			v := bs[k]
			properties.Add(k, v)
		}
	}
	properties.Add("job_id", c.jobID)

	return properties
}

// setupResultStore sets up ResultStore for uploading build results.
// It returns the ResultStore uploader, a cleanup function that should be called at the end of the build, and any error that occurred.
func (c *Command) setupResultStore(ctx context.Context, projectID string, buildPath *build.Path, properties resultstore.Properties, credential cred.Cred, hashFS *hashfs.HashFS, reapiClient *reapi.Client) (*resultstore.Uploader, func(error), error) {
	resultstoreUploader, err := resultstore.New(ctx, resultstore.Options{
		InvocationID:  c.buildID,
		Invocation:    c.invocation(ctx, c.buildID, projectID, buildPath.WorkspaceRoot, properties),
		ClientOptions: credential.ClientOptions(),
		HashFS:        hashFS,
		REAPIClient:   reapiClient,
	})
	if err != nil {
		return nil, nil, err
	}
	ui.Default.Infof("https://btx.cloud.google.com/invocations/%s\n", c.buildID)

	cleanup := func(err error) {
		var ents []merkletree.Entry
		var files []string
		if c.metricsJSON != "" {
			files = append(files, c.metricsJSON)
		}
		// TODO(b/329564182): add other files? e.g. siso_output, siso_trace.json etc.
		if len(files) > 0 {
			var entsErr error
			ents, entsErr = hashFS.Entries(ctx, buildPath.AbsBase(), sisopath.Paths(files))
			if entsErr != nil {
				slog.WarnContext(ctx, "failed to get entries for resultstore", "files", files, "err", entsErr)
			}
		}
		if resultstoreUploader != nil {
			ents = append(ents, merkletree.Entry{
				Name: "build.log",
				Data: resultstoreUploader.BuildLogData(),
			})
		}

		spin := ui.Default.NewSpinner()
		spin.Start("uploading to resultstore")
		uerr := resultstoreUploader.UploadFiles(ctx, ents)
		if uerr != nil {
			slog.WarnContext(ctx, "failed to upload results", "err", uerr)
		}
		spin.Stop(uerr)

		spin.Start("finishing upload to resultstore")
		exitCode := 0
		if err != nil {
			exitCode = 1
		}
		cerr := resultstoreUploader.Close(ctx, exitCode)
		if cerr != nil {
			slog.WarnContext(ctx, "failed to close resultstore", "err", cerr)
		}
		spin.Stop(cerr)
	}

	return resultstoreUploader, cleanup, nil
}

// cpuinfo returns a string containing CPU information.
func cpuinfo(ctx context.Context) string {
	physicalCores, logicalCores, err := host.CPUCores()
	if err != nil {
		slog.WarnContext(ctx, "failed to get cpu cores", "err", err)
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "cpu family=%d model=%d stepping=%d ", cpuid.CPU.Family, cpuid.CPU.Model, cpuid.CPU.Stepping)
	fmt.Fprintf(&sb, "brand=%q vendor=%q ", cpuid.CPU.BrandName, cpuid.CPU.VendorString)
	// TODO: update host.CPUCores to also return threads per core?
	fmt.Fprintf(&sb, "physicalCores=%d threadsPerCore=%d logicalCores=%d ", physicalCores, cpuid.CPU.ThreadsPerCore, logicalCores)
	fmt.Fprintf(&sb, "vm=%t features=%s", cpuid.CPU.VM(), cpuid.CPU.FeatureSet())
	return sb.String()
}

// gcinfo returns a string containing Go garbage collector information.
func gcinfo() string {
	var sb strings.Builder
	memoryLimit := debug.SetMemoryLimit(-1) // not adjust the limit, but retrieve current limit
	if memoryLimit == math.MaxInt64 {
		// initial settings
		fmt.Fprintf(&sb, "memory_limit=unlimited ")
	} else {
		fmt.Fprintf(&sb, "memory_limit=%d (GOMEMLIMIT=%s) ", memoryLimit, os.Getenv("GOMEMLIMIT"))
	}

	gcPercent := debug.SetGCPercent(100) // 100 is default
	if gcPercent < 0 {
		ui.Default.PrintLines(ui.SGR(ui.BackgroundRed, fmt.Sprintf("Garbage collection is disabled. GOGC=%s\n", os.Getenv("GOGC"))))
		fmt.Fprintf(&sb, "gc=off")
	} else {
		fmt.Fprintf(&sb, "gc=%d", gcPercent)
	}
	debug.SetGCPercent(gcPercent) // restore original setting
	if v := os.Getenv("GOGC"); v != "" {
		fmt.Fprintf(&sb, " (GOGC=%s)", v)
	}
	return sb.String()
}

// invocation creates the ResultStore invocation proto.
// It returns the invocation.
func (c *Command) invocation(ctx context.Context, buildID, projectID, workspaceRoot string, properties resultstore.Properties) *rspb.Invocation {
	var username string
	currentUser, err := user.Current()
	if err != nil {
		slog.WarnContext(ctx, "failed to get current user", "err", err)
		username = "unknownuser"
	} else {
		username = currentUser.Username
	}
	hostname, err := os.Hostname()
	if err != nil {
		slog.WarnContext(ctx, "failed to get hostname", "err", err)
		hostname = "unknownhost"
	}

	return &rspb.Invocation{
		Timing: &rspb.Timing{
			StartTime: timestamppb.New(c.started),
		},
		InvocationAttributes: &rspb.InvocationAttributes{
			ProjectId:   projectID,
			Users:       []string{username},
			Labels:      []string{"siso", "build"},
			Description: fmt.Sprintf("Invocation ID %s", buildID),
		},
		WorkspaceInfo: &rspb.WorkspaceInfo{
			Hostname:         hostname,
			WorkingDirectory: workspaceRoot,
			ToolTag:          "siso",
			CommandLines:     c.commandLines(),
		},
		Properties: properties,
	}
}

// commandLines returns the command lines of the invocation for ResultStore.
func (c *Command) commandLines() []*rspb.CommandLine {
	var cmdlines []*rspb.CommandLine
	cmdlines = append(cmdlines, &rspb.CommandLine{
		Label:   "original",
		Tool:    os.Args[0],
		Args:    os.Args[1:],
		Command: "ninja",
	})
	cmdline := &rspb.CommandLine{
		Label:   "canonical",
		Tool:    os.Args[0],
		Args:    []string{"ninja"},
		Command: "ninja",
	}
	c.Flags.VisitAll(func(f *flag.Flag) {
		cmdline.Args = append(cmdline.Args, fmt.Sprintf("-%s=%s", f.Name, f.Value.String()))
	})
	cmdline.Args = append(cmdline.Args, c.Flags.Args()...)
	cmdlines = append(cmdlines, cmdline)
	return cmdlines
}
