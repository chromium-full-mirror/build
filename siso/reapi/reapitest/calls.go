// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package reapitest

import (
	"context"
	"maps"
	"slices"
	"sync"

	"google.golang.org/grpc"
)

// Calls counts the RPCs that a fake server gets, by full method name,
// and lets a test answer RPCs itself. Pass its ServerOptions in
// Fake.ServerOptions.
type Calls struct {
	// Answer, if set, is called before every RPC handler with the
	// 1-based request count n for that method. A non-nil error is
	// returned directly; nil delegates to the fake server. Block until
	// ctx is done to simulate a hanging service.
	Answer func(ctx context.Context, method string, n int) error

	mu sync.Mutex
	n  map[string]int
}

// answer counts a request of method and returns the test's answer to it,
// or nil when the fake server answers.
func (c *Calls) answer(ctx context.Context, method string) error {
	c.mu.Lock()
	if c.n == nil {
		c.n = make(map[string]int)
	}
	c.n[method]++
	n := c.n[method]
	c.mu.Unlock()
	if c.Answer == nil {
		return nil
	}
	return c.Answer(ctx, method, n)
}

// Count returns the number of requests of method.
func (c *Calls) Count(method string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[method]
}

// Methods returns the methods that got a request, sorted.
func (c *Calls) Methods() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Sorted(maps.Keys(c.n))
}

// ServerOptions returns the interceptors that count and answer RPCs.
func (c *Calls) ServerOptions() []grpc.ServerOption {
	return []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			if err := c.answer(ctx, info.FullMethod); err != nil {
				return nil, err
			}
			return handler(ctx, req)
		}),
		grpc.ChainStreamInterceptor(func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
			if err := c.answer(ss.Context(), info.FullMethod); err != nil {
				return err
			}
			return handler(srv, ss)
		}),
	}
}
