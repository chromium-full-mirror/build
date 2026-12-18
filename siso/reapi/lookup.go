// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package reapi

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/reapi/retry"
)

// lookupTimeout is how long a lookup waits for an answer, all attempts
// included. It is the default of Bazel's --remote_timeout.
const lookupTimeout = 60 * time.Second

// lookupAttemptTimeout is the per-attempt timeout for a lookup.
const lookupAttemptTimeout = 10 * time.Second

// LookupError reports that an action cache or CAS lookup received no
// response. Because it doesn't reflect what the service stores, callers
// must not treat it as a cache miss or missing blob.
//
// It intentionally does not unwrap to Err so outer retry loops won't
// mistake it for a transient single-request error.
type LookupError struct {
	// Service is "action cache" or "CAS".
	Service string
	Address string
	// Attempts is the number of requests sent.
	Attempts int
	Elapsed  time.Duration
	// Err is the error of the last attempt.
	Err error
}

func (e LookupError) Error() string {
	return fmt.Sprintf("the %s at %s did not answer in %.0fs (%d attempts, last error: %v); check the network connection and the service's status, then try again", e.Service, e.Address, e.Elapsed.Seconds(), e.Attempts, e.Err)
}

// lookup retries attempt until the service returns a definitive response
// (including non-transient errors such as NotFound).
//
// Transient errors and per-attempt deadlines are retried with
// retry.ExponentialBackoff, returning a LookupError once retries or
// lookupTimeout are exhausted. Methods using lookup have no retry policy
// in service_config.json, so each attempt sends a single RPC.
func (c *Client) lookup(ctx context.Context, service string, attempt func(ctx context.Context, n int) error) error {
	start := time.Now()
	lctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	backoff := retry.ExponentialBackoff{RetryDeadlineExceeded: true}
	for n := 1; ; n++ {
		actx, acancel := context.WithTimeout(lctx, lookupAttemptTimeout)
		err := attempt(actx, n)
		acancel()
		if err == nil || ctx.Err() != nil {
			return err
		}
		delay, berr := backoff.Next(lctx, err)
		if delay == 0 && !errors.Is(berr, retry.ErrTooManyRetries) {
			return err
		}
		clog.Infof(ctx, "%s lookup: attempt %d failed: %v", service, n, err)
		if delay > 0 && sleep(lctx, delay) {
			continue
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		lerr := LookupError{
			Service:  service,
			Address:  c.casAddress(),
			Attempts: n,
			Elapsed:  time.Since(start),
			Err:      err,
		}
		clog.Warningf(ctx, "%v", lerr)
		return lerr
	}
}

// sleep waits for d, returning false if ctx is canceled first.
func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-time.After(d):
		return true
	case <-ctx.Done():
		return false
	}
}

func (c *Client) casAddress() string {
	if c.opt.CASAddress != "" {
		return c.opt.CASAddress
	}
	return c.opt.Address
}
