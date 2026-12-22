// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package osfs

import (
	"context"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/reapi/firstbyte"
)

// rpcSource simulates a ByteStream read that delivers messages chunks of
// wire bytes spaced by gap, then returns EOF or hangs if hang is true.
type rpcSource struct {
	wire     int
	gap      time.Duration
	messages int
	hang     bool
}

func (s rpcSource) Open(ctx context.Context) (io.ReadCloser, error) {
	rpcCtx := firstbyte.Handler.TagRPC(ctx, &stats.RPCTagInfo{FullMethodName: "/google.bytestream.ByteStream/Read"})
	return &rpcReader{src: s, ctx: rpcCtx}, nil
}

func (rpcSource) String() string { return "rpc-source" }

type rpcReader struct {
	src      rpcSource
	ctx      context.Context
	received int
	end      sync.Once
}

func (r *rpcReader) Read(buf []byte) (int, error) {
	if r.received == r.src.messages {
		if !r.src.hang {
			return 0, io.EOF
		}
		<-r.ctx.Done()
		return 0, r.ctx.Err()
	}
	select {
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	case <-time.After(r.src.gap):
	}
	r.received++
	firstbyte.Handler.HandleRPC(r.ctx, &stats.InPayload{Length: r.src.wire, WireLength: r.src.wire})
	buf[0] = 'x'
	return 1, nil
}

func (r *rpcReader) Close() error {
	r.end.Do(func() { firstbyte.Handler.HandleRPC(r.ctx, &stats.End{}) })
	return nil
}

// download is one WriteDigestDataTemp call of a test.
type download struct {
	src       blob.Source
	size      int64
	firstByte time.Duration
	err       error
	took      time.Duration
}

const noProgress = 30 * time.Second

// run starts every download at once, waits for them and records each
// one's error and duration.
func run(ctx context.Context, t *testing.T, ofs *OSFS, downloads ...*download) {
	t.Helper()
	dir := t.TempDir()
	var wg sync.WaitGroup
	for _, d := range downloads {
		wg.Go(func() {
			ctx := ctx
			if d.firstByte > 0 {
				ctx = ofs.WithFirstByteTimeout(ctx, d.firstByte)
			}
			start := time.Now()
			_, d.err = ofs.WriteDigestDataTemp(ctx, dir, ".siso_tmp", d.src, d.size, 0o600, noProgress)
			d.took = time.Since(start)
		})
	}
	wg.Wait()
}

func aborted(err error) bool {
	return status.Code(unwrap(err)) == codes.Aborted
}

// busy returns n downloads that receive 64 KiB every 100 ms for a minute.
func busy(n int) []*download {
	var ds []*download
	for range n {
		ds = append(ds, &download{src: rpcSource{wire: 64 << 10, gap: 100 * time.Millisecond, messages: 600}, size: 600 * 64 << 10})
	}
	return ds
}

func TestWatchdog_SlowPickAmongBusyReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ofs := New(t.Context(), "test", Option{})
		slow := &download{src: rpcSource{hang: true}, size: 200 << 10, firstByte: 5 * time.Second}
		run(t.Context(), t, ofs, append(busy(4), slow)...)
		if slow.err == nil || !strings.Contains(slow.err.Error(), "no first byte in 5s") || !aborted(slow.err) {
			t.Errorf("err = %v, want Aborted with no first byte in 5s", slow.err)
		}
		if slow.took != 5*time.Second {
			t.Errorf("cancelled after %s, want 5s", slow.took)
		}
	})
}

func TestWatchdog_HungReadAmongBusyReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ofs := New(t.Context(), "test", Option{})
		hung := &download{src: rpcSource{wire: 16 << 10, gap: time.Second, messages: 1, hang: true}, size: 200 << 10, firstByte: 5 * time.Second}
		ds := append(busy(4), hung)
		run(t.Context(), t, ofs, ds...)
		if hung.err == nil || !strings.Contains(hung.err.Error(), "no ops in 30s") || !aborted(hung.err) {
			t.Errorf("err = %v, want Aborted with no ops in 30s", hung.err)
		}
		// The watchdog looks every 30 s; the read was silent from 1 s on.
		if hung.took != 2*noProgress {
			t.Errorf("cancelled after %s, want %s", hung.took, 2*noProgress)
		}
		for _, d := range ds[:4] {
			if d.err != nil {
				t.Errorf("busy read: %v", d.err)
			}
		}
	})
}

// trickle returns a download that receives 4 KiB every 10 s for 80 s, so
// that the link is never silent and no other read is the only one.
func trickle() *download {
	return &download{src: rpcSource{wire: 4 << 10, gap: 10 * time.Second, messages: 8}, size: 8 * 4 << 10}
}

func TestWatchdog_ReadsOnFullLinkFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ofs := New(t.Context(), "test", Option{})
		var ds []*download
		for range 3 {
			ds = append(ds, &download{src: rpcSource{wire: 60 << 10, gap: 70 * time.Second, messages: 1}, size: 200 << 10, firstByte: 5 * time.Second})
		}
		run(t.Context(), t, ofs, append(ds, trickle())...)
		for _, d := range ds {
			if d.err != nil {
				t.Errorf("err = %v, want none", d.err)
			}
			if d.took != 70*time.Second {
				t.Errorf("took %s, want 70s", d.took)
			}
		}
	})
}

func TestWatchdog_AwaitsMessageAsLargeAsAnySeen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ofs := New(t.Context(), "test", Option{})
		large := &download{src: rpcSource{wire: 256 << 10, gap: time.Second, messages: 1}, size: 1 << 20}
		steady := &download{src: rpcSource{wire: 64 << 10, gap: time.Second, messages: 100}, size: 100 * 64 << 10}
		// Its share is 1.3 MiB after 40 s, less than 6 x 256 KiB.
		waiting := &download{src: rpcSource{wire: 300 << 10, gap: 40 * time.Second, messages: 1}, size: 1 << 20, firstByte: 5 * time.Second}
		run(t.Context(), t, ofs, large, steady, waiting)
		if waiting.err != nil || waiting.took != 40*time.Second {
			t.Errorf("err = %v after %s, want none after 40s", waiting.err, waiting.took)
		}
	})
}

func TestWaitStuck_WakesOnFirstMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g firstbyte.Group
		ctx, sig := g.WithSignal(t.Context())
		otherCtx, _ := g.WithSignal(t.Context())
		rpc := firstbyte.Handler.TagRPC(ctx, &stats.RPCTagInfo{})
		firstbyte.Handler.TagRPC(otherCtx, &stats.RPCTagInfo{})
		time.AfterFunc(time.Second, func() {
			firstbyte.Handler.HandleRPC(rpc, &stats.InPayload{Length: 1, WireLength: 1})
		})
		fired := func() bool {
			select {
			case <-sig.Fired():
				return true
			default:
				return false
			}
		}
		start := time.Now()
		if waitStuck(ctx, sig, 1<<20, 5*time.Second, 0, fired, sig.Fired()) {
			t.Fatal("waitStuck = true, want false")
		}
		if took := time.Since(start); took != time.Second {
			t.Errorf("waitStuck returned after %s, want 1s", took)
		}
	})
}

func TestWatchdog_OnlyReadIsCancelledAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ofs := New(t.Context(), "test", Option{})
		first := &download{src: rpcSource{hang: true}, size: 200 << 10, firstByte: 5 * time.Second}
		run(t.Context(), t, ofs, first)
		if !aborted(first.err) || first.took != 5*time.Second {
			t.Errorf("no first message: err = %v after %s, want Aborted after 5s", first.err, first.took)
		}
		later := &download{src: rpcSource{hang: true}, size: 200 << 10}
		run(t.Context(), t, ofs, later)
		if !aborted(later.err) || later.took != noProgress {
			t.Errorf("no progress: err = %v after %s, want Aborted after %s", later.err, later.took, noProgress)
		}
	})
}

func TestWatchdog_TotalStallGivesUpOneReadPerInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ofs := New(t.Context(), "test", Option{})
		gaveUp := errors.New("caller gave up")
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		time.AfterFunc(2*noProgress+time.Second, func() { cancel(gaveUp) })
		var ds []*download
		for range 1536 {
			ds = append(ds, &download{src: rpcSource{hang: true}, size: 200 << 10, firstByte: 5 * time.Second})
		}
		run(ctx, t, ofs, ds...)
		var took []time.Duration
		for _, d := range ds {
			switch {
			case aborted(d.err):
				took = append(took, d.took)
			case !errors.Is(d.err, gaveUp):
				t.Errorf("err = %v after %s, want Aborted or the caller's cancel", d.err, d.took)
			}
		}
		slices.Sort(took)
		if want := []time.Duration{noProgress, 2 * noProgress}; !slices.Equal(took, want) {
			t.Errorf("reads given up after %s, want %s", took, want)
		}
	})
}

// flakySource hangs when it is opened for the first time and delivers
// its one message on every later Open.
type flakySource struct {
	opened *bool
}

func (s flakySource) Open(ctx context.Context) (io.ReadCloser, error) {
	src := rpcSource{wire: 10 << 10, gap: 100 * time.Millisecond, messages: 1}
	if !*s.opened {
		*s.opened = true
		src = rpcSource{hang: true}
	}
	return src.Open(ctx)
}

func (flakySource) String() string { return "flaky-source" }

func TestWatchdog_HungReadsAloneAreRetriedOnePerInterval(t *testing.T) {
	for _, n := range []int{2, 5} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ofs := New(t.Context(), "test", Option{})
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
				defer cancel()
				dir := t.TempDir()
				start := time.Now()
				var mu sync.Mutex
				var aborts []time.Duration
				var wg sync.WaitGroup
				for i := range n {
					wg.Go(func() {
						src := flakySource{opened: new(bool)}
						for {
							_, err := ofs.WriteDigestDataTemp(ctx, dir, ".siso_tmp", src, 200<<10, 0o600, noProgress)
							if err == nil {
								return
							}
							if !aborted(err) {
								t.Errorf("read %d: %v", i, err)
								return
							}
							mu.Lock()
							aborts = append(aborts, time.Since(start))
							mu.Unlock()
						}
					})
				}
				wg.Wait()
				if len(aborts) != n {
					t.Fatalf("%d reads given up, want %d: %s", len(aborts), n, aborts)
				}
				slices.Sort(aborts)
				for i, at := range aborts[:n-1] {
					lo := time.Duration(i+1) * noProgress
					if at < lo || at > lo+time.Second {
						t.Errorf("read %d given up after %s, want within a second after %s", i, at, lo)
					}
				}
				// The last one is the only read in flight as soon as the
				// one before it is given up.
				if last, hi := aborts[n-1], time.Duration(n)*noProgress+time.Second; last > hi {
					t.Errorf("last read given up after %s, want within %s", last, hi)
				}
			})
		})
	}
}

func TestWatchdog_ProgressOfOneReadIsNotSilence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ofs := New(t.Context(), "test", Option{})
		// 64 KiB every 20 s until 120 s: a share of 128 KiB for each of
		// the others, less than 6 x 64 KiB.
		trickle := &download{src: rpcSource{wire: 64 << 10, gap: 20 * time.Second, messages: 6}, size: 6 * 64 << 10}
		hung := []*download{
			{src: rpcSource{hang: true}, size: 200 << 10},
			{src: rpcSource{hang: true}, size: 200 << 10},
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		run(ctx, t, ofs, trickle, hung[0], hung[1])
		if trickle.err != nil {
			t.Errorf("trickling read: %v", trickle.err)
		}
		took := []time.Duration{hung[0].took, hung[1].took}
		slices.Sort(took)
		for _, d := range hung {
			if !aborted(d.err) {
				t.Errorf("hung read: err = %v, want Aborted", d.err)
			}
		}
		// The second one is the only read in flight once the first is
		// given up, which it notices then or at its next check.
		if took[0] != 150*time.Second || took[1] > 180*time.Second {
			t.Errorf("hung reads given up after %s, want 2m30s and at most 3m0s", took)
		}
	})
}

func TestWatchdog_SourceWithoutRPCIsCancelledAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ofs := New(t.Context(), "test", Option{})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		local := &download{src: stallingSource{}, size: 200 << 10, firstByte: 5 * time.Second}
		var wg sync.WaitGroup
		wg.Go(func() {
			run(ctx, t, ofs, &download{src: rpcSource{hang: true}, size: 200 << 10}, &download{src: rpcSource{hang: true}, size: 200 << 10})
		})
		run(ctx, t, ofs, local)
		cancel()
		wg.Wait()
		if !aborted(local.err) || local.took != 5*time.Second {
			t.Errorf("err = %v after %s, want Aborted after 5s", local.err, local.took)
		}
	})
}

func TestWatchdog_ShareCountsFromTheReadsOwnStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ofs := New(t.Context(), "test", Option{})
		gaveUp := errors.New("caller gave up")
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		time.AfterFunc(40*time.Second, func() { cancel(gaveUp) })
		var wg sync.WaitGroup
		wg.Go(func() {
			// 100 messages of 1 MiB in the first 10 s, then silence.
			run(ctx, t, ofs,
				&download{src: rpcSource{wire: 1 << 20, gap: 100 * time.Millisecond, messages: 100, hang: true}, size: 1 << 30},
				&download{src: rpcSource{wire: 1 << 20, gap: 100 * time.Millisecond, messages: 100, hang: true}, size: 1 << 30})
		})
		time.Sleep(20 * time.Second)
		late := &download{src: rpcSource{hang: true}, size: 200 << 10, firstByte: 5 * time.Second}
		run(ctx, t, ofs, late)
		wg.Wait()
		if !errors.Is(late.err, gaveUp) {
			t.Errorf("err = %v after %s, want the caller's cancel", late.err, late.took)
		}
	})
}

func TestWatchdog_CancelsSoonAfterShareIsReached(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ofs := New(t.Context(), "test", Option{})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		// Two reads in flight and 10 KiB every second: each read's share
		// grows by 5 KiB/s, and a 10 KiB read is stuck above 60 KiB, at 13 s.
		steady := &download{src: rpcSource{wire: 10 << 10, gap: time.Second, messages: 10000}, size: 1 << 30}
		hung := &download{src: rpcSource{hang: true}, size: 10 << 10, firstByte: 5 * time.Second}
		var wg sync.WaitGroup
		wg.Go(func() { run(ctx, t, ofs, steady) })
		run(ctx, t, ofs, hung)
		cancel()
		wg.Wait()
		if !aborted(hung.err) {
			t.Fatalf("err = %v, want Aborted", hung.err)
		}
		if hung.took < 13*time.Second || hung.took > 13*time.Second+5*minRecheck {
			t.Errorf("cancelled after %s, want shortly after 13s", hung.took)
		}
	})
}

func TestStuckShare(t *testing.T) {
	for _, tc := range []struct{ size, largestMessage, want int64 }{
		{1, 256 << 10, 6},
		{4 << 10, 256 << 10, 24 << 10},
		{1 << 20, 256 << 10, 6 * 256 << 10},
		{1 << 30, 2 << 20, 12 << 20},
		{200 << 10, 1 << 10, 6 << 10},
		{200 << 10, 0, 0},
		{-1, 256 << 10, 0},
	} {
		if got := stuckShare(tc.size, tc.largestMessage); got != tc.want {
			t.Errorf("stuckShare(%d, %d) = %d, want %d", tc.size, tc.largestMessage, got, tc.want)
		}
	}
}

func TestRecheckAfter(t *testing.T) {
	const interval = 30 * time.Second
	for _, tc := range []struct {
		name         string
		share, limit int64
		waited, want time.Duration
	}{
		{"nothing received", 0, 600, interval, interval},
		{"half way", 300, 600, interval, interval},
		{"nearly there", 500, 600, interval, 6 * time.Second},
		{"about to be reached", 599, 600, interval, minRecheck},
		{"slow share", 1, 600, interval, interval},
		{"slow share after a long wait", 1, 6 << 20, 30 * time.Minute, interval},
	} {
		if got := recheckAfter(tc.share, tc.limit, tc.waited, interval); got != tc.want {
			t.Errorf("%s: recheckAfter(%d, %d, %s) = %s, want %s", tc.name, tc.share, tc.limit, tc.waited, got, tc.want)
		}
	}
	if got := recheckAfter(0, 600, 0, 0); got != minRecheck {
		t.Errorf("zero interval: recheckAfter = %s, want %s", got, minRecheck)
	}
}
