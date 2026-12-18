// Copyright 2025 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"errors"
	"fmt"
	"io"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/build/cachestore"
	"go.chromium.org/build/siso/reapi"
)

func NewDataSource(ctx context.Context, localCache *reapi.LocalCache, reapiClient *reapi.Client) DataSource {
	var ds DataSource
	ds.Client = reapiClient
	if localCache != nil {
		localCache.GarbageCollectIfRequired(ctx)
		ds.Cache = localCache
	}
	return ds
}

// DataSource provides access to build data, potentially from a local cache or a remote reapi client.
type DataSource struct {
	Cache  cachestore.CacheStore
	Client *reapi.Client
}

// Close closes the underlying reapi client, if it exists.
func (ds DataSource) Close(ctx context.Context) error {
	if ds.Client == nil {
		return nil
	}
	return ds.Client.Close()
}

// CacheStore returns cachestore for this data store.
func (ds DataSource) CacheStore() cachestore.CacheStore {
	if ds.Client != nil {
		return ds.Client.CacheStore()
	}
	return ds.Cache
}

// DigestData creates a new blob.Data from the given digest and filename,
// using the DataSource to retrieve the actual data.
func (ds DataSource) DigestData(ctx context.Context, d digest.Digest, fname string) blob.Data {
	return blob.NewData(ds.Source(ctx, d, fname), d)
}

// Source returns a blob.Source for the given digest and filename.
func (ds DataSource) Source(ctx context.Context, d digest.Digest, fname string) blob.Source {
	if cs := ds.CacheStore(); cs != nil {
		return cs.Source(ctx, d, fname)
	}
	return noDataSource{fname: fname}
}

// noDataSource returns an error when neither a REAPI client nor a local cache
// is configured.
type noDataSource struct {
	fname string
}

func (s noDataSource) Open(ctx context.Context) (io.ReadCloser, error) {
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	return nil, errors.New("no client or cache in datasource")
}

func (s noDataSource) String() string {
	return fmt.Sprintf("dataSource:%s", s.fname)
}
