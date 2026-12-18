// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/reapi/reapitest"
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

func TestIsLookupFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "cache_miss",
			err:  status.Error(codes.NotFound, "no action result"),
			want: false,
		},
		{
			name: "lookup_denied",
			err:  StepError{Cause: cacheLookupError{err: status.Error(codes.PermissionDenied, "no permission")}},
			want: true,
		},
		{
			name: "action_cache_without_answer",
			err:  StepError{Cause: cacheLookupError{err: reapi.LookupError{Service: "action cache"}}},
			want: true,
		},
		{
			name: "CAS_without_answer",
			err:  fmt.Errorf("find missing: %w", reapi.LookupError{Service: "CAS"}),
			want: true,
		},
		{
			name: "outputs_of_a_cache_hit_not_flushed",
			err:  fmt.Errorf("%w: disk full", errFlushOutput),
			want: false,
		},
		{
			name: "remote_execution_unavailable",
			err:  status.Error(codes.Unavailable, "backend unavailable"),
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isLookupFailure(tc.err); got != tc.want {
				t.Errorf("isLookupFailure(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// A lookup without an answer ends the build whatever -k allows, and it
// is the error that the build reports.
func TestFailures_LookupWithoutAnswer(t *testing.T) {
	compileErr := errors.New("compile error")
	lookupErr := StepError{Cause: cacheLookupError{err: reapi.LookupError{Service: "action cache"}}}

	f := failures{allowed: math.MaxInt}
	if f.shouldFail(compileErr) {
		t.Errorf("shouldFail(compile error) = true, want false")
	}
	if f.shouldFail(context.Canceled) {
		t.Errorf("shouldFail(canceled) = true, want false")
	}
	if !f.shouldFail(lookupErr) {
		t.Errorf("shouldFail(lookup without answer) = false, want true")
	}
	if !isLookupFailure(f.firstErr) || f.n != 2 {
		t.Errorf("failures = %d, %v, want 2 and the lookup's error", f.n, f.firstErr)
	}
}

// errTwoPhaseCaching is a twoPhaseCaching whose lookups end with checkErr.
type errTwoPhaseCaching struct {
	checkErr error
}

func (errTwoPhaseCaching) ComputeLookupKey(context.Context, *Step) (string, error) {
	return "key", nil
}

func (f errTwoPhaseCaching) Check(context.Context, string, *Step) error {
	return f.checkErr
}

func (errTwoPhaseCaching) Add(context.Context, string, *Step) error {
	return nil
}

func TestTwoPhaseCachingLookup(t *testing.T) {
	for _, tc := range []struct {
		name     string
		checkErr error
		// wantDone is whether the step ends with the lookup.
		wantDone bool
	}{
		{
			name:     "hit",
			wantDone: true,
		},
		{
			name:     "miss",
			checkErr: errors.New("cache miss 0 for key"),
			wantDone: false,
		},
		{
			name:     "candidate's_lookup_without_answer",
			checkErr: cacheLookupError{err: reapi.LookupError{Service: "action cache"}},
			wantDone: true,
		},
		{
			name:     "candidate's_lookup_denied",
			checkErr: cacheLookupError{err: status.Error(codes.InvalidArgument, "bad digest")},
			wantDone: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newRacingTestEnv(t, &reapitest.Fake{})
			b := env.newBuilder(t, func(opts *Options) { opts.Limits.TwoPhaseCache = 1 })
			b.twoPhaseCaching = errTwoPhaseCaching{checkErr: tc.checkErr}
			step := newRacingTestStep(newShRacingCmd(env, "true"), []string{"out/siso/out.txt"})

			done, err := b.twoPhaseCachingLookup(t.Context(), step)
			if done != tc.wantDone || !errors.Is(err, tc.checkErr) {
				t.Errorf("twoPhaseCachingLookup = %t, %v, want %t, %v", done, err, tc.wantDone, tc.checkErr)
			}
		})
	}
}
