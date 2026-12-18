// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package reapitest

import (
	"context"
	"io"
	"slices"
	"testing"
	"testing/synctest"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"
)

func TestCalls_BufconnAndInterceptors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		const (
			getActionResult = rpb.ActionCache_GetActionResult_FullMethodName
			byteStreamRead  = "/google.bytestream.ByteStream/Read"
		)
		calls := &Calls{
			Answer: func(_ context.Context, method string, n int) error {
				if method == getActionResult && n == 1 {
					return status.Error(codes.InvalidArgument, "bad digest")
				}
				if method == byteStreamRead {
					return status.Error(codes.DataLoss, "damaged")
				}
				return nil
			},
		}
		fake := &Fake{
			Bufconn:       true,
			ServerOptions: calls.ServerOptions(),
		}
		client := New(ctx, t, fake)
		t.Cleanup(func() { _ = client.Close() })

		if _, err := client.GetActionResult(ctx, digest.SHA256.Empty()); status.Code(err) != codes.InvalidArgument {
			t.Errorf("first GetActionResult = %v, want InvalidArgument", err)
		}
		if _, err := client.GetActionResult(ctx, digest.SHA256.Empty()); status.Code(err) != codes.NotFound {
			t.Errorf("second GetActionResult = %v, want NotFound from fake server", err)
		}

		d, err := fake.Put(ctx, []byte("payload"))
		if err != nil {
			t.Fatalf("fake.Put: %v", err)
		}
		rc, err := client.CacheStore().Source(ctx, digest.FromProto(d), "out").Open(ctx)
		if err == nil {
			_, err = io.ReadAll(rc)
			_ = rc.Close()
		}
		if status.Code(err) != codes.DataLoss {
			t.Errorf("ByteStream.Read = %v, want DataLoss", err)
		}

		if got := calls.Count(getActionResult); got != 2 {
			t.Errorf("Count(GetActionResult) = %d, want 2", got)
		}
		if got := calls.Count(byteStreamRead); got != 1 {
			t.Errorf("Count(ByteStream.Read) = %d, want 1", got)
		}
		wantMethods := []string{getActionResult, byteStreamRead}
		if got := calls.Methods(); !slices.Equal(got, wantMethods) {
			t.Errorf("Methods() = %v, want %v", got, wantMethods)
		}
	})
}
