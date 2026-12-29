// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package reapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.chromium.org/build/siso/reapi/retry"
)

// lookupTimeout is how long a lookup waits for an answer, all attempts
// included. It is the default of Bazel's --remote_timeout.
const lookupTimeout = 60 * time.Second

// lookupAttemptTimeout is the per-attempt timeout for a lookup.
const lookupAttemptTimeout = 10 * time.Second

type lookupPriorityKey struct{}

// WithLookupPriority returns a context carrying a priority weight for
// concurrent lookup RPCs on Client (higher weight runs first when
// LookupSemaphore is saturated).
func WithLookupPriority(ctx context.Context, weight int) context.Context {
	if weight == 0 && LookupPriority(ctx) == 0 {
		return ctx
	}
	return context.WithValue(ctx, lookupPriorityKey{}, weight)
}

// LookupPriority returns the lookup priority weight attached to ctx, or 0.
func LookupPriority(ctx context.Context) int {
	if w, ok := ctx.Value(lookupPriorityKey{}).(int); ok {
		return w
	}
	return 0
}

// defaultLookupLimit derives the concurrent lookup RPC cap from casConn's
// ClientConn pool size and whether casConn is shared with Execute/WaitExecution
// (sharedExec) or ByteStream transfers (sharedData). Typical HTTP/2 backends
// allow 100 streams per connection, so the per-connection share leaves headroom
// for other RPCs sharing the pool.
func defaultLookupLimit(connPool int, sharedExec, sharedData bool) int {
	pool := max(connPool, 1)
	perConn := 80
	switch {
	case sharedExec && sharedData:
		perConn = 32
	case sharedData:
		perConn = 48
	case sharedExec:
		perConn = 64
	}
	return pool * perConn
}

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
	priority := LookupPriority(ctx)
	acquire := func(wctx context.Context) (context.Context, func(error), error) {
		if wctx.Err() != nil {
			return wctx, nil, context.Cause(wctx)
		}
		if c.lookupSema == nil {
			return wctx, func(error) {}, nil
		}
		sctx, done, err := c.lookupSema.WaitAcquire(wctx, priority)
		if err != nil {
			return wctx, nil, err
		}
		if wctx.Err() != nil {
			done(context.Cause(wctx))
			return wctx, nil, context.Cause(wctx)
		}
		return sctx, done, nil
	}
	// Acquire a slot before starting lookupTimeout / lookupAttemptTimeout /
	// GetActionResultTimeout so queueing behind other lookups does not burn
	// the RPC deadlines, and release the slot during retry backoff sleeps.
	sctx, done, err := acquire(ctx)
	if err != nil {
		return err
	}
	start := time.Now()
	lctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	backoff := retry.ExponentialBackoff{RetryDeadlineExceeded: true}
	for n := 1; ; n++ {
		if n > 1 {
			sctx, done, err = acquire(lctx)
			if err != nil {
				if ctx.Err() != nil {
					return context.Cause(ctx)
				}
				lerr := LookupError{
					Service:  service,
					Address:  c.casAddress(),
					Attempts: n - 1,
					Elapsed:  time.Since(start),
					Err:      err,
				}
				slog.WarnContext(ctx, "lookup failed", "err", lerr)
				return lerr
			}
		}
		err = func() (retErr error) {
			defer func() { done(retErr) }()
			actx, acancel := context.WithTimeout(sctx, lookupAttemptTimeout)
			defer acancel()
			return attempt(actx, n)
		}()
		if err == nil || ctx.Err() != nil {
			return err
		}
		delay, berr := backoff.Next(lctx, err)
		if delay == 0 && !errors.Is(berr, retry.ErrTooManyRetries) {
			return err
		}
		slog.InfoContext(ctx, "lookup attempt failed", "service", service, "attempt", n, "err", err)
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
		slog.WarnContext(ctx, "lookup failed", "err", lerr)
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
