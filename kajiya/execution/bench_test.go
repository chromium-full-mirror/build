// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package execution

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution/localexec"
	"go.chromium.org/build/kajiya/server"
)

const benchBufSize = 4 * 1024 * 1024

// BenchmarkExecuteE2E benchmarks the full gRPC Execute path with synthetic
// actions running in parallel (GOMAXPROCS goroutines). Use -cpuprofile to
// find bottlenecks:
//
//	go test -bench=BenchmarkExecuteE2E -cpuprofile=cpu.prof -benchtime=100x ./execution/
//	go tool pprof cpu.prof
func BenchmarkExecuteE2E(b *testing.B) {
	nsjailPath, err := exec.LookPath("nsjail")
	if err != nil {
		b.Skip("nsjail not found in PATH")
	}
	if output, err := exec.Command(nsjailPath, "--quiet", "--chroot", "/", "--cwd", "/", "--disable_rlimits", "--", "/bin/true").CombinedOutput(); err != nil {
		b.Skipf("nsjail unavailable for sandboxed execution: %v: %s", err, bytes.TrimSpace(output))
	}

	// Suppress INFO/WARN logs that interfere with benchmark output.
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})))

	for _, strategy := range []struct {
		name string
		s    localexec.SandboxStrategy
	}{
		{"overlay", localexec.OverlayFS},
		{"fuse", localexec.FuseFS},
	} {
		b.Run(strategy.name, func(b *testing.B) {
			if strategy.s == localexec.FuseFS {
				skipIfFuseUnavailable(b)
			}

			for _, numFiles := range []int{100, 1000, 5000} {
				b.Run(fmt.Sprintf("files=%d", numFiles), func(b *testing.B) {
					ctx := b.Context()
					baseDir := b.TempDir()

					// Create CAS.
					cas, err := blobstore.New(ctx, filepath.Join(baseDir, "cas"))
					if err != nil {
						b.Fatal(err)
					}

					// Create executor.
					executor, err := localexec.New(filepath.Join(baseDir, "exec"), cas, strategy.s, true, false, false, 15*time.Minute, 0)
					if err != nil {
						b.Fatal(err)
					}
					b.Cleanup(func() { executor.Close() })

					// Start in-memory gRPC server with Execution service (no action cache).
					lis := bufconn.Listen(benchBufSize)
					srv := grpc.NewServer()
					svc, err := NewService(ctx, executor, nil, cas, server.Config{}, ServiceOptions{})
					if err != nil {
						b.Fatal(err)
					}
					svc.Register(srv)
					go func() { _ = srv.Serve(lis) }()
					b.Cleanup(func() { srv.Stop(); lis.Close() })

					// Create gRPC client.
					conn, err := grpc.NewClient("passthrough://bufnet",
						grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
							return lis.Dial()
						}),
						grpc.WithTransportCredentials(insecure.NewCredentials()),
					)
					if err != nil {
						b.Fatal(err)
					}
					b.Cleanup(func() { conn.Close() })
					client := repb.NewExecutionClient(conn)

					// Upload action protos to CAS: 3 nesting levels, 4 outputs of 100KB.
					actionDigest := putBenchProtos(b, cas, numFiles, 3, 4, 100<<10)

					b.ReportAllocs()
					b.ResetTimer()

					// Run GOMAXPROCS goroutines, each sending Execute RPCs in a loop.
					b.RunParallel(func(pb *testing.PB) {
						for pb.Next() {
							executeOne(b, ctx, cas, client, actionDigest)
						}
					})
				})
			}
		})
	}
}

func skipIfFuseUnavailable(b *testing.B) {
	b.Helper()

	if runtime.GOOS != "linux" {
		b.Skip("FuseFS is only supported on Linux")
	}

	fuse, err := os.OpenFile("/dev/fuse", os.O_WRONLY, 0)
	if err != nil {
		b.Skipf("FUSE device is not writable: %v", err)
	}
	_ = fuse.Close()
}

// executeOne sends a single Execute RPC and drains the response stream. It
// fails b if the RPC fails or the action exits with a non-zero code.
func executeOne(b *testing.B, ctx context.Context, cas *blobstore.ContentAddressableStorage, client repb.ExecutionClient, actionDigest digest.Digest) {
	b.Helper()
	if err := executeAction(ctx, cas, client, actionDigest); err != nil {
		b.Fatal(err)
	}
}

// executeAction sends a single Execute RPC and drains the response stream. It
// returns an error if the RPC fails or the action exits with a non-zero code,
// with the action's stderr if it has any.
func executeAction(ctx context.Context, cas *blobstore.ContentAddressableStorage, client repb.ExecutionClient, actionDigest digest.Digest) error {
	stream, err := client.Execute(ctx, &repb.ExecuteRequest{
		ActionDigest:    actionDigest.Proto(),
		SkipCacheLookup: true,
	})
	if err != nil {
		return err
	}
	for {
		op, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return errors.New("stream ended without a done operation")
		}
		if err != nil {
			return err
		}
		if !op.Done {
			continue
		}
		resp := &repb.ExecuteResponse{}
		if err := op.GetResponse().UnmarshalTo(resp); err != nil {
			return err
		}
		if err := status.FromProto(resp.GetStatus()).Err(); err != nil {
			return err
		}
		if resp.Result.ExitCode != 0 {
			stderr := resp.Result.StderrRaw
			if len(stderr) == 0 && resp.Result.StderrDigest != nil {
				d, err := digest.SHA256.FromProto(resp.Result.StderrDigest)
				if err != nil {
					return fmt.Errorf("action exited with code %d; stderr digest invalid: %w", resp.Result.ExitCode, err)
				}
				blob, err := cas.Get(digest.SHA256, d)
				if err != nil {
					return fmt.Errorf("action exited with code %d; fetching stderr from CAS failed: %w", resp.Result.ExitCode, err)
				}
				stderr = blob
			}
			if len(stderr) != 0 {
				return fmt.Errorf("action exited with code %d, stderr: %s", resp.Result.ExitCode, bytes.TrimSpace(stderr))
			}
			return fmt.Errorf("action exited with code %d (no stderr)", resp.Result.ExitCode)
		}
		return nil
	}
}

// putBenchProtos uploads a complete REAPI action proto tree into the CAS and
// returns the action digest. The input tree has numInputFiles spread across
// directories nested to dirDepth levels. The command creates numOutputs files
// of outputSize bytes each.
func putBenchProtos(tb testing.TB, cas *blobstore.ContentAddressableStorage,
	numInputFiles, dirDepth, numOutputs, outputSize int) digest.Digest {
	tb.Helper()

	// Single 1KB source file reused for all inputs.
	content := bytes.Repeat([]byte("x"), 1024)
	fileDigest, err := cas.Put(digest.SHA256, content)
	if err != nil {
		tb.Fatal(err)
	}

	// putDir marshals a Directory proto, stores it in CAS, returns its digest.
	putDir := func(dir *repb.Directory) *repb.Digest {
		tb.Helper()
		b, err := proto.Marshal(dir)
		if err != nil {
			tb.Fatal(err)
		}
		d, err := cas.Put(digest.SHA256, b)
		if err != nil {
			tb.Fatal(err)
		}
		return d.Proto()
	}

	// Build leaf directories with files (20 per dir).
	const filesPerDir = 20
	numDirs := max((numInputFiles+filesPerDir-1)/filesPerDir, 1)

	leafDirNodes := make([]*repb.DirectoryNode, numDirs)
	fileIdx := 0
	for d := range numDirs {
		dir := &repb.Directory{}
		n := min(filesPerDir, numInputFiles-fileIdx)
		for range n {
			dir.Files = append(dir.Files, &repb.FileNode{
				Name:   fmt.Sprintf("f%06d.h", fileIdx),
				Digest: fileDigest.Proto(),
			})
			fileIdx++
		}
		leafDirNodes[d] = &repb.DirectoryNode{
			Name:   fmt.Sprintf("d%04d", d),
			Digest: putDir(dir),
		}
	}

	// Build nesting levels bottom-up.
	childNodes := leafDirNodes
	for level := dirDepth - 1; level >= 0; level-- {
		dir := &repb.Directory{Directories: childNodes}
		childNodes = []*repb.DirectoryNode{{
			Name:   fmt.Sprintf("n%d", level),
			Digest: putDir(dir),
		}}
	}

	// src/ directory containing the nesting tree (or leaf dirs if depth=0).
	srcDigest := putDir(&repb.Directory{Directories: childNodes})

	// out/ directory (empty; outputs declared via Command.OutputPaths).
	outDigest := putDir(&repb.Directory{})

	// Root directory.
	rootDigest := putDir(&repb.Directory{
		Directories: []*repb.DirectoryNode{
			{Name: "out", Digest: outDigest},
			{Name: "src", Digest: srcDigest},
		},
	})

	// Command proto.
	//
	// The command reads every input file (simulating a compiler reading headers)
	// and then creates output files. "cat src/**/* > /dev/null" forces reads
	// through the FUSE layer for every input, then dd creates outputs.
	outputPaths := make([]string, numOutputs)
	var cmdParts []string
	cmdParts = append(cmdParts, "find src -type f -exec cat {} + > /dev/null")
	for i := range numOutputs {
		outputPaths[i] = fmt.Sprintf("out/output%d.o", i)
		cmdParts = append(cmdParts, fmt.Sprintf(
			"dd if=/dev/zero of=out/output%d.o bs=%d count=1 2>/dev/null", i, outputSize))
	}
	cmd := &repb.Command{
		Arguments:   []string{"/bin/sh", "-c", strings.Join(cmdParts, " && ")},
		OutputPaths: outputPaths,
	}
	cmdBytes, err := proto.Marshal(cmd)
	if err != nil {
		tb.Fatal(err)
	}
	cmdDigest, err := cas.Put(digest.SHA256, cmdBytes)
	if err != nil {
		tb.Fatal(err)
	}

	// Action proto.
	action := &repb.Action{
		CommandDigest:   cmdDigest.Proto(),
		InputRootDigest: rootDigest,
		DoNotCache:      true,
	}
	actionBytes, err := proto.Marshal(action)
	if err != nil {
		tb.Fatal(err)
	}
	actionDigest, err := cas.Put(digest.SHA256, actionBytes)
	if err != nil {
		tb.Fatal(err)
	}

	return actionDigest
}

// BenchmarkExecuteNetNS measures how nsjail's network namespace (CLONE_NEWNET)
// affects action throughput across increasing worker-pool parallelism.
func BenchmarkExecuteNetNS(b *testing.B) {
	// Skip unless nsjail can run a sandboxed command on this host.
	nsjailPath, err := exec.LookPath("nsjail")
	if err != nil {
		b.Skip("nsjail not found in PATH")
	}
	if output, err := exec.Command(nsjailPath, "--quiet", "--chroot", "/", "--cwd", "/", "--disable_rlimits", "--", "/bin/true").CombinedOutput(); err != nil {
		b.Skipf("nsjail unavailable for sandboxed execution: %v: %s", err, bytes.TrimSpace(output))
	}

	// Suppress INFO/WARN logs that interfere with benchmark output.
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})))
	b.Cleanup(func() { slog.SetDefault(prevLogger) })

	for _, netns := range []struct {
		name         string
		allowNetwork bool
	}{
		{name: "on", allowNetwork: false},
		{name: "off", allowNetwork: true},
	} {
		b.Run("netns="+netns.name, func(b *testing.B) {
			// Start an executor and an in-memory Execution service.
			ctx := b.Context()
			baseDir := b.TempDir()
			cas, err := blobstore.New(ctx, filepath.Join(baseDir, "cas"))
			if err != nil {
				b.Fatal(err)
			}
			executor, err := localexec.New(filepath.Join(baseDir, "exec"), cas, localexec.OverlayFS, true, netns.allowNetwork, false, 15*time.Minute, 0)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { executor.Close() })
			lis := bufconn.Listen(benchBufSize)
			srv := grpc.NewServer()
			svc, err := NewService(ctx, executor, nil, cas, server.Config{}, ServiceOptions{})
			if err != nil {
				b.Fatal(err)
			}
			svc.Register(srv)
			go func() { _ = srv.Serve(lis) }()
			b.Cleanup(func() { srv.Stop(); lis.Close() })

			// Connect a client to the service.
			conn, err := grpc.NewClient("passthrough://bufnet",
				grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
					return lis.Dial()
				}),
				grpc.WithTransportCredentials(insecure.NewCredentials()),
			)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { conn.Close() })
			client := repb.NewExecutionClient(conn)

			// Upload an action without inputs and outputs, so that sandbox
			// setup rather than the action itself dominates its cost.
			actionDigest := putBenchProtos(b, cas, 0, 0, 0, 0)

			for _, p := range parallelismLevels(runtime.NumCPU()) {
				b.Run(fmt.Sprintf("p=%d", p), func(b *testing.B) {
					benchmarkParallel(b, p, func() error {
						return executeAction(ctx, cas, client, actionDigest)
					})
				})
			}
		})
	}
}

// benchmarkParallel calls run in p goroutines, keeping p calls in flight, and
// counts one iteration of b per finished call. It fails b if any call fails.
func benchmarkParallel(b *testing.B, p int, run func() error) {
	// Start p workers that each make one call per job and report its error.
	jobs := make(chan struct{})
	errs := make(chan error)
	var wg sync.WaitGroup
	for range p {
		wg.Go(func() {
			for range jobs {
				errs <- run()
			}
		})
	}

	// Stop the workers when done or failed, once their calls have finished,
	// and fail b if any of those calls fails.
	inflight := 0
	defer func() {
		close(jobs)
		for range inflight {
			if err := <-errs; err != nil {
				b.Error(err)
			}
		}
		wg.Wait()
	}()

	// Keep p calls in flight and wait for one to finish per iteration.
	for b.Loop() {
		for ; inflight < p; inflight++ {
			jobs <- struct{}{}
		}
		err := <-errs
		inflight--
		if err != nil {
			b.Fatal(err)
		}
	}
}

// parallelismLevels returns the powers of two below maxN followed by maxN, so
// that a sweep always ends at exactly maxN. A maxN below 1 counts as 1.
func parallelismLevels(maxN int) []int {
	maxN = max(maxN, 1)
	var levels []int
	for p := 1; p < maxN; p *= 2 {
		levels = append(levels, p)
	}
	return append(levels, maxN)
}
