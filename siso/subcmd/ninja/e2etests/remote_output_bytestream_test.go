// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package e2etests

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"google.golang.org/grpc"

	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/build/ninjabuild"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/reapi/reapitest"
)

// TestBuild_RemoteOutput_ByteStream checks that the output of a step that
// ran remotely in this build is downloaded with ByteStream.Read, like the
// output of a cache hit, and not with BatchReadBlobs.
func TestBuild_RemoteOutput_ByteStream(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	ctx := t.Context()
	dir := tempDir(t)
	setupFiles(t, dir, "TestBuild_CartfsRegistration", nil)

	const outContent = "foo.out content"
	var outDigest *rpb.Digest
	fakere := &reapitest.Fake{
		ExecuteFunc: func(fakere *reapitest.Fake, action *rpb.Action) (*rpb.ActionResult, error) {
			var err error
			outDigest, err = fakere.Put(ctx, []byte(outContent))
			if err != nil {
				return nil, err
			}
			return &rpb.ActionResult{
				OutputFiles: []*rpb.OutputFile{
					{
						Path:   "gen/foo.out",
						Digest: outDigest,
					},
				},
			}, nil
		},
	}

	var mu sync.Mutex
	var byteStreamReads int
	var batchReads []*rpb.Digest
	record := []grpc.DialOption{
		grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			if r, ok := req.(*rpb.BatchReadBlobsRequest); ok {
				mu.Lock()
				batchReads = append(batchReads, r.GetDigests()...)
				mu.Unlock()
			}
			return invoker(ctx, method, req, reply, cc, opts...)
		}),
		grpc.WithStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
			if method == "/google.bytestream.ByteStream/Read" {
				mu.Lock()
				byteStreamReads++
				mu.Unlock()
			}
			return streamer(ctx, desc, cc, method, opts...)
		}),
	}

	var ds build.DataSource
	defer func() {
		err := ds.Close(ctx)
		if err != nil {
			t.Error(err)
		}
	}()
	ds.Client = reapitest.NewWithOption(ctx, t, fakere, reapi.Option{
		// Match the flag default; zero disables BatchReadBlobs and
		// would hide regressions.
		ByteStreamReadThreshold: 1024 * 1024,
	}, record...)
	opt, graph, cleanup := setupBuild(ctx, t, dir, hashfs.Option{
		StateFile:   ".siso_fs_state",
		DataSource:  ds,
		OutputLocal: func(context.Context, string, bool) bool { return true },
	})
	defer cleanup()
	opt.REExecEnable = true
	opt.StrictRemote = true
	opt.REAPIClient = ds.Client
	stats, err := ninjabuild.Run(ctx, graph, opt, nil, ninjabuild.RunNinjaOpts{})
	if err != nil {
		t.Fatalf("ninja: %v", err)
	}
	if stats.Remote != 1 || stats.Done != stats.Total {
		t.Errorf("remote=%d done=%d total=%d; want remote=1 done=total", stats.Remote, stats.Done, stats.Total)
	}
	got, err := os.ReadFile(filepath.Join(dir, "out/siso/gen/foo.out"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != outContent {
		t.Errorf("gen/foo.out = %q, want %q", got, outContent)
	}

	mu.Lock()
	defer mu.Unlock()
	if byteStreamReads != 1 {
		t.Errorf("ByteStream.Read calls = %d, want 1", byteStreamReads)
	}
	for _, d := range batchReads {
		if d.GetHash() == outDigest.GetHash() {
			t.Errorf("gen/foo.out %s was read with BatchReadBlobs", d.GetHash())
		}
	}
}
