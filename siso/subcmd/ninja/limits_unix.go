// Copyright 2024 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build unix

package ninja

import (
	"context"
	"fmt"
	"log/slog"

	"golang.org/x/sys/unix"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/ui"
)

func (c *Command) checkResourceLimits(ctx context.Context, limits build.Limits) {
	var lim unix.Rlimit
	err := unix.Getrlimit(unix.RLIMIT_NOFILE, &lim)
	if err != nil {
		slog.WarnContext(ctx, "failed to get rlimit", "err", err)
		return
	}
	nfile := uint64(limits.Local) * 8 // 8 fds per proc?
	switch {
	case c.offline:
	case c.remoteJobs > 0:
		// reproxy grpc client+server, scandeps server client+server
		// TODO: can we reduce multiplier?
		nfile += uint64(c.remoteJobs) * 4
	default:
		nfile += uint64(limits.Remote) * 4
	}
	slog.InfoContext(ctx, "rlimit nofile", "cur", lim.Cur, "max", lim.Max, "required", nfile)
	if lim.Cur < nfile {
		ui.Default.PrintLines(ui.SGR(ui.Yellow, fmt.Sprintf("WARNING: too low file limit=%d. would fail with too many open files\n", lim.Cur)))
	}
}
