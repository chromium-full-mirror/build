// Copyright 2024 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package cogutil

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
)

// Client is cogfs client.
type Client struct {
}

// New creates new cog fs client at dir.
func New(ctx context.Context, dir string) (*Client, error) {
	if !strings.HasPrefix(dir, "/google/cog/") {
		return nil, errors.ErrUnsupported
	}

	buf, err := os.ReadFile("/google/cog/status/version")
	if err != nil {
		return nil, err
	}
	slog.InfoContext(ctx, "cog version", "version", strings.TrimSpace(string(buf)))
	// cog api endpoint is fmt.Sprintf("unix:///google/cog/status/uds/%d", os.Getuid())
	// TODO? use cog API?
	return &Client{}, nil
}

// Info returns cog supported status.
func (c *Client) Info() string {
	if c == nil {
		return "cog disabled"
	}
	return "cog enabled"
}

// Close closes connection to cogfs server.
func (c *Client) Close() error {
	return nil
}
