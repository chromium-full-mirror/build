// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninja

import (
	"context"
	"fmt"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/reapi"
)

func TestIsInfraError(t *testing.T) {
	stepsFailed := func(cause error) error {
		return fmt.Errorf("1 steps failed: %w", build.StepError{Target: "obj/foo.o", Cause: cause})
	}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "compile_error",
			err:  stepsFailed(execute.ExitError{ExitCode: 1}),
			want: false,
		},
		{
			name: "permission_denied",
			err:  stepsFailed(status.Error(codes.PermissionDenied, "no permission")),
			want: true,
		},
		{
			name: "action_cache_without_answer",
			err:  stepsFailed(reapi.LookupError{Service: "action cache", Err: context.DeadlineExceeded}),
			want: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isInfraError(tc.err); got != tc.want {
				t.Errorf("isInfraError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
