// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
)

type stats struct {
	mu sync.Mutex
	s  Stats
}

func newStats(total int) *stats {
	return &stats{
		s: Stats{
			Total: total,
		},
	}
}

func (s *stats) update(ctx context.Context, m *StepMetric, pure bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.s.Done++
	// done step should be one of the followings.
	// note: metrics may have Cached+IsRemote, if
	// remote exec called and got cache, rather than
	// just get cache by GetActionResult.
	switch {
	case m.skip:
		s.s.Skipped++
	case m.NoExec:
		s.s.NoExec++
	case m.Cached:
		s.s.CacheHit++
		if m.TwoPhaseCacheHit {
			s.s.TwoPhaseCacheHit++
		} else if m.RacingWinner == "remote" {
			s.s.CacheHitLate++
		} else {
			s.s.CacheHitEarly++
		}
	case m.IsRemote:
		s.s.Remote++
		if m.CacheDisabled {
			s.s.CacheDisabled++
			s.s.RemoteCacheDisabled++
		}
	case m.IsLocal:
		s.s.Local++
		if m.CacheDisabled {
			s.s.CacheDisabled++
			s.s.LocalCacheDisabled++
		}
	case m.Err: // maybe canceled?
	default:
		slog.WarnContext(ctx, "unexpected step metrics", "metrics", fmt.Sprintf("%+v", m))
	}

	if m.Fallback {
		s.s.LocalFallback++
	}
	if m.CacheWrite {
		s.s.CacheWrite++
	}
	if m.CacheWriteErr {
		s.s.CacheWriteErr++
	}
	if m.Err {
		s.s.Fail++
	}
	s.s.RemoteRetry += m.RemoteRetry

	if m.Racing {
		switch m.RacingWinner {
		case "local":
			s.s.RacingLocal++
		case "remote":
			s.s.RacingRemote++
		}
	}

	if m.ScandepsErr {
		s.s.ScanDepsFailed++
	}
	if m.ClangScandeps {
		s.s.ClangScanDeps++
	}
	if pure {
		s.s.Pure++
	}
}

// Stats keeps statistics about the build, such as the number of total, skipped or remote actions.
type Stats struct {
	Done                int // completed actions, including skipped, failed
	Fail                int // failed actions
	Pure                int // pure actions
	Skipped             int // skipped actions, because they were still up-to-date
	NoExec              int // actions that was completed by handler without execute cmds e.g. stamp, copy
	ScanDepsFailed      int // actions that scandeps failed
	ClangScanDeps       int // actions that use clang for scandeps.
	CacheHit            int // actions for which we got a cache hit
	CacheHitEarly       int // actions for which we got a cache hit during execRemoteCache
	CacheHitLate        int // actions for which we got a cache hit during execRemoteExecute
	TwoPhaseCacheHit    int // actions for which we got a cache hit during two phase lookup
	Local               int // locally executed actions
	Remote              int // remote executed actions
	LocalFallback       int // actions for which remote execution failed, and we did a local fallback
	CacheWrite          int // locally executed actions whose trusted results were uploaded directly to RE
	CacheWriteErr       int // locally executed actions that failed uploading results directly to RE
	CacheDisabled       int // executed actions with cache_disabled
	LocalCacheDisabled  int // locally executed actions with cache_disabled
	RemoteCacheDisabled int // remote executed actions with cache_disabled
	RemoteRetry         int // accumulated remote retry counts
	RacingLocal         int // racing steps where local won
	RacingRemote        int // racing steps where remote won (including CacheHitLate)
	Total               int // total actions that ran during this build
}

// LogValue formats Stats as a structured slog group so log entries keep field names.
func (s Stats) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Int("done", s.Done),
		slog.Int("fail", s.Fail),
		slog.Int("pure", s.Pure),
		slog.Int("skipped", s.Skipped),
		slog.Int("no_exec", s.NoExec),
		slog.Int("scandeps_failed", s.ScanDepsFailed),
		slog.Int("clang_scandeps", s.ClangScanDeps),
		slog.Int("cache_hit", s.CacheHit),
		slog.Int("cache_hit_early", s.CacheHitEarly),
		slog.Int("cache_hit_late", s.CacheHitLate),
		slog.Int("two_phase_cache_hit", s.TwoPhaseCacheHit),
		slog.Int("local", s.Local),
		slog.Int("remote", s.Remote),
		slog.Int("local_fallback", s.LocalFallback),
		slog.Int("cache_write", s.CacheWrite),
		slog.Int("cache_write_err", s.CacheWriteErr),
		slog.Int("cache_disabled", s.CacheDisabled),
		slog.Int("local_cache_disabled", s.LocalCacheDisabled),
		slog.Int("remote_cache_disabled", s.RemoteCacheDisabled),
		slog.Int("remote_retry", s.RemoteRetry),
		slog.Int("racing_local", s.RacingLocal),
		slog.Int("racing_remote", s.RacingRemote),
		slog.Int("total", s.Total),
	)
}

func (s *stats) stats() Stats {
	if s == nil {
		return Stats{}
	}
	s.mu.Lock()
	stats := s.s
	s.mu.Unlock()
	return stats
}
