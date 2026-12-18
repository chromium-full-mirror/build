// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/reapi/reapitest"
)

// TestDataSource_Source checks that DataSource.Source delegates to the REAPI
// CacheStore when configured (avoiding duplicate LocalCache lookups), falls
// back to a local-only cache when no REAPI client exists, and returns an error
// when neither is configured.
func TestDataSource_Source(t *testing.T) {
	ctx := t.Context()

	// Remote client with LocalCache: a miss should not probe LocalCache twice
	// or record a LocalCache read error before streaming from CAS.
	t.Run("RemoteWithLocalCache", func(t *testing.T) {
		lc, err := reapi.NewLocalCache(t.TempDir())
		if err != nil {
			t.Fatalf("NewLocalCache: %v", err)
		}
		fake := &reapitest.Fake{}
		client := reapitest.NewWithOption(ctx, t, fake, reapi.Option{
			LocalCache: lc,
		})
		want := []byte("remote output content")
		d, err := fake.Put(ctx, want)
		if err != nil {
			t.Fatalf("fake.Put: %v", err)
		}
		ds := NewDataSource(ctx, lc, client)

		rc, err := ds.Source(ctx, digest.FromProto(d), "out/foo").Open(ctx)
		if err != nil {
			t.Fatalf("Source.Open: %v", err)
		}
		got, err := io.ReadAll(rc)
		if cerr := rc.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
		if errs := lc.IOMetrics().Stats().RErrs; errs != 0 {
			t.Errorf("LocalCache RErrs = %d, want 0", errs)
		}
		if !lc.HasContent(ctx, digest.FromProto(d)) {
			t.Errorf("LocalCache missing content after stream write-through")
		}
	})

	// Local-only cache without a REAPI client.
	t.Run("LocalCacheOnly", func(t *testing.T) {
		lc, err := reapi.NewLocalCache(t.TempDir())
		if err != nil {
			t.Fatalf("NewLocalCache: %v", err)
		}
		want := []byte("local only content")
		d := digest.SHA256.FromBytes(want)
		if err := lc.SetContent(ctx, d, "out/local", want); err != nil {
			t.Fatalf("SetContent: %v", err)
		}
		ds := NewDataSource(ctx, lc, nil)

		got, err := blob.DataToBytes(ctx, ds.DigestData(ctx, d, "out/local"))
		if err != nil {
			t.Fatalf("DataToBytes: %v", err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	// Zero-value DataSource returns an error, or context cause if canceled.
	t.Run("Empty", func(t *testing.T) {
		var ds DataSource
		d := digest.SHA256.FromBytes([]byte("x"))
		if _, err := ds.Source(ctx, d, "out/none").Open(ctx); err == nil {
			t.Errorf("Open on empty DataSource = nil, want error")
		}
		cctx, cancel := context.WithCancelCause(ctx)
		cause := errors.New("stopped")
		cancel(cause)
		if _, err := ds.Source(cctx, d, "out/none").Open(cctx); !errors.Is(err, cause) {
			t.Errorf("Open with canceled ctx = %v, want %v", err, cause)
		}
	})
}
