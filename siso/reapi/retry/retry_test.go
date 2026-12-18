// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package retry_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.chromium.org/build/siso/reapi/retry"
)

func TestDo_NoRetry(t *testing.T) {
	ctx := t.Context()
	called := 0
	err := retry.Do(ctx, func() error {
		called++
		return nil
	})
	if err != nil {
		t.Errorf("retry.Do=%v; want nil", err)
	}
	if called != 1 {
		t.Errorf("called=%d; want 1", called)
	}
}

func TestDo_NonRetriableError(t *testing.T) {
	ctx := t.Context()
	called := 0
	testErr := fmt.Errorf("error")
	err := retry.Do(ctx, func() error {
		called++
		return testErr
	})
	if !errors.Is(err, testErr) {
		t.Errorf("retry.Do=%v; want testErr", err)
	}
	if called != 1 {
		t.Errorf("called=%d; want 1", called)
	}
}

func TestDo_RetriableError(t *testing.T) {
	ctx := t.Context()
	called := 0
	err := retry.Do(ctx, func() error {
		called++
		if called == 1 {
			return status.Error(codes.Internal, "retriable error")
		}
		return nil
	})
	if err != nil {
		t.Errorf("retry.Do=%v; want nil", err)
	}
	if called != 2 {
		t.Errorf("called=%d; want 2", called)
	}
}

func TestDo_AuthError(t *testing.T) {
	ctx := t.Context()
	called := 0
	err := retry.Do(ctx, func() error {
		called++
		if called > 2 {
			return context.DeadlineExceeded
		}
		return status.Error(codes.PermissionDenied, "permission denied")
	})
	if code := status.Code(err); code != codes.PermissionDenied {
		t.Errorf("retry.Do=%v; want %v", err, codes.PermissionDenied)
	}
	if called != 2 {
		t.Errorf("called=%d; want 2", called)
	}
}

func TestDo_ResourceExhausted(t *testing.T) {
	ctx := t.Context()
	called := 0
	err := retry.Do(ctx, func() error {
		called++
		if called == 1 {
			return status.Error(codes.ResourceExhausted, "resource exhausted")
		}
		return nil
	})
	if err != nil {
		t.Errorf("retry.Do=%v; want nil", err)
	}
	if called != 2 {
		t.Errorf("called=%d; want 2", called)
	}
}

func TestExponentialBackoff_Do_CustomRetriableError(t *testing.T) {
	ctx := t.Context()
	called := 0
	backoff := retry.ExponentialBackoff{
		MaxRetries: 3,
		RetriableError: func(err error) bool {
			return status.Code(err) == codes.DeadlineExceeded
		},
	}
	err := backoff.Do(ctx, func() error {
		called++
		if called == 1 {
			return status.Error(codes.DeadlineExceeded, "timeout")
		}
		return nil
	})
	if err != nil {
		t.Errorf("backoff.Do=%v; want nil", err)
	}
	if called != 2 {
		t.Errorf("called=%d; want 2", called)
	}
}

func TestExponentialBackoff_Do_CustomRetriableError_NonMatching(t *testing.T) {
	ctx := t.Context()
	called := 0
	backoff := retry.ExponentialBackoff{
		MaxRetries: 3,
		RetriableError: func(err error) bool {
			return status.Code(err) == codes.DeadlineExceeded
		},
	}
	err := backoff.Do(ctx, func() error {
		called++
		return status.Error(codes.Unavailable, "unavailable")
	})
	if code := status.Code(err); code != codes.Unavailable {
		t.Errorf("backoff.Do=%v; want %v", err, codes.Unavailable)
	}
	if called != 1 {
		t.Errorf("called=%d; want 1", called)
	}
}

func TestExponentialBackoff_Do_MaxRetries(t *testing.T) {
	ctx := t.Context()
	called := 0
	backoff := retry.ExponentialBackoff{
		MaxRetries: 2,
		RetriableError: func(err error) bool {
			return status.Code(err) == codes.DeadlineExceeded
		},
	}
	err := backoff.Do(ctx, func() error {
		called++
		return status.Error(codes.DeadlineExceeded, "timeout")
	})
	if code := status.Code(err); code != codes.DeadlineExceeded {
		t.Errorf("backoff.Do=%v; want %v", err, codes.DeadlineExceeded)
	}
	if called != 3 {
		t.Errorf("called=%d; want 3 (1 initial + 2 retries)", called)
	}
}

func TestExponentialBackoff_Do_Reuse(t *testing.T) {
	ctx := t.Context()
	backoff := retry.ExponentialBackoff{
		MaxRetries: 1,
		RetriableError: func(err error) bool {
			return status.Code(err) == codes.DeadlineExceeded
		},
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			called := 0
			err := backoff.Do(ctx, func() error {
				called++
				if called == 1 {
					return status.Error(codes.DeadlineExceeded, "timeout")
				}
				return nil
			})
			if err != nil {
				t.Errorf("backoff.Do=%v; want nil", err)
			}
			if called != 2 {
				t.Errorf("called=%d; want 2", called)
			}
		})
	}
	wg.Wait()
}

func TestRetriableCode(t *testing.T) {
	for _, tc := range []struct {
		code codes.Code
		want bool
	}{
		{codes.OK, false},
		{codes.Canceled, false},
		{codes.Unknown, true},
		{codes.InvalidArgument, false},
		{codes.DeadlineExceeded, false},
		{codes.NotFound, false},
		{codes.PermissionDenied, false},
		{codes.ResourceExhausted, true},
		{codes.FailedPrecondition, false},
		{codes.Aborted, true},
		{codes.Internal, true},
		{codes.Unavailable, true},
		{codes.Unauthenticated, false},
	} {
		if got := retry.RetriableCode(tc.code); got != tc.want {
			t.Errorf("RetriableCode(%v) = %v, want %v", tc.code, got, tc.want)
		}
	}
}

func TestExponentialBackoff_DeadlineExceeded(t *testing.T) {
	ctx := t.Context()
	err := status.Error(codes.DeadlineExceeded, "deadline exceeded")

	var b retry.ExponentialBackoff
	if delay, _ := b.Next(ctx, err); delay != 0 {
		t.Errorf("Next(DeadlineExceeded) = %s; want 0", delay)
	}
	b = retry.ExponentialBackoff{RetryDeadlineExceeded: true}
	if delay, _ := b.Next(ctx, err); delay == 0 {
		t.Errorf("Next(DeadlineExceeded) with RetryDeadlineExceeded = 0; want a delay")
	}
}

func TestExponentialBackoff_TooManyRetries(t *testing.T) {
	ctx := t.Context()
	err := status.Error(codes.Unavailable, "unavailable")

	b := retry.ExponentialBackoff{MaxRetries: 1}
	if delay, _ := b.Next(ctx, err); delay == 0 {
		t.Fatalf("first Next = 0; want a delay")
	}
	delay, nerr := b.Next(ctx, err)
	if delay != 0 || !errors.Is(nerr, retry.ErrTooManyRetries) || status.Code(nerr) != codes.Unavailable {
		t.Errorf("second Next = %s, %v; want 0 and ErrTooManyRetries that wraps the error", delay, nerr)
	}
	if _, nerr := b.Next(ctx, context.Canceled); errors.Is(nerr, retry.ErrTooManyRetries) {
		t.Errorf("Next(Canceled) = %v; want the error itself", nerr)
	}
}
