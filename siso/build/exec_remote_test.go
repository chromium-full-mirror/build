// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"fmt"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestIsCacheMiss(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "not_found",
			err:  status.Error(codes.NotFound, "no action result"),
			want: true,
		},
		{
			name: "wrapped_not_found",
			err:  fmt.Errorf("get action result: %w", status.Error(codes.NotFound, "no action result")),
			want: true,
		},
		{
			name: "lookup_timed_out",
			err:  status.Error(codes.DeadlineExceeded, "context deadline exceeded"),
			want: false,
		},
		{
			name: "cache_unavailable",
			err:  status.Error(codes.Unavailable, "backend unavailable"),
			want: false,
		},
		{
			name: "build_canceled",
			err:  context.Canceled,
			want: false,
		},
		{
			name: "outputs_of_a_cache_hit_not_flushed",
			err:  fmt.Errorf("%w: disk full", errFlushOutput),
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isCacheMiss(tc.err); got != tc.want {
				t.Errorf("isCacheMiss(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
