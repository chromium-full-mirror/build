// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package reapi

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/encoding"
	grpcproto "google.golang.org/grpc/encoding/proto"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/sync/clockcache"
)

// loadWalkdir returns the directory d from walkdirCache or LocalCache.
func (c *Client) loadWalkdir(ctx context.Context, d digest.Digest) (*Dir, bool) {
	dir, _, ok := c.loadWalkdirHandle(ctx, d)
	return dir, ok
}

func (c *Client) loadWalkdirHandle(ctx context.Context, d digest.Digest) (*Dir, *clockcache.Handle[Dir], bool) {
	dir, h, ok := c.walkdirCache.LoadHandle(d)
	if ok {
		return dir, h, true
	}
	if c.opt.LocalCache == nil {
		return nil, nil, false
	}
	b, err := c.opt.LocalCache.GetContent(ctx, d, d.String())
	if err != nil {
		return nil, nil, false
	}
	dir, err = ParseDir(b)
	if err != nil {
		return nil, nil, false
	}
	// d may point into the Dir of a parent; don't let the cache key
	// keep that alive.
	d.Hash = strings.Clone(d.Hash)
	dir, h = c.walkdirCache.LoadOrStoreHandle(d, dir)
	return dir, h, true
}

// storeWalkdirHandle stores dir, whose wire bytes are raw, as directory d in
// walkdirCache and LocalCache, and returns the cached directory and handle.
func (c *Client) storeWalkdirHandle(ctx context.Context, d digest.Digest, dir *Dir, raw []byte) (*Dir, *clockcache.Handle[Dir]) {
	dir, h := c.walkdirCache.LoadOrStoreHandle(d, dir)
	if c.opt.LocalCache != nil {
		_ = c.opt.LocalCache.SetContent(ctx, d, d.String(), raw)
	}
	return dir, h
}

type walkDirStats struct {
	apiDur, cbDur time.Duration
	nrecvs, ndirs int
	ncached       int
	nhit          int
}

func (s *walkDirStats) String() string {
	var avgAPIDur time.Duration
	if s.nrecvs > 0 {
		avgAPIDur = s.apiDur / time.Duration(s.nrecvs)
	}
	var avgCBDur time.Duration
	if s.ndirs > 0 {
		avgCBDur = s.cbDur / time.Duration(s.ndirs)
	}
	return fmt.Sprintf("api %d %s avg:%s dir %d cb %s avg:%s cached %d hit %d",
		s.nrecvs, s.apiDur, avgAPIDur, s.ndirs, s.cbDur, avgCBDur, s.ncached, s.nhit)
}

// rawTreeResponse is a GetTreeResponse whose directories are kept as
// their wire bytes. dirs alias buf and are valid until free.
type rawTreeResponse struct {
	buf           mem.Buffer
	dirs          [][]byte
	nextPageToken string
}

const maxRetainedRawTreeDirs = 4096

var rawTreeRespPool = sync.Pool{
	New: func() any {
		return &rawTreeResponse{}
	},
}

// free returns buf to grpc's pool and resets r for reuse, keeping the
// dirs backing array up to maxRetainedRawTreeDirs.
// It is safe to call on nil and more than once.
func (r *rawTreeResponse) free() {
	if r == nil {
		return
	}
	if r.buf != nil {
		r.buf.Free()
		r.buf = nil
	}
	clear(r.dirs)
	if cap(r.dirs) > maxRetainedRawTreeDirs {
		r.dirs = nil
	} else {
		r.dirs = r.dirs[:0]
	}
	r.nextPageToken = ""
}

// rawMessage receives a message's wire bytes through rawTreeCodec.
type rawMessage struct {
	buf mem.Buffer
}

// rawTreeCodec is the proto codec, except that it hands a received
// message to a *rawMessage as grpc's buffer instead of decoding it.
// Decoding a GetTreeResponse into a placeholder message would
// copy every directory into unknown fields.
type rawTreeCodec struct{}

// Marshal encodes v with the proto codec.
func (rawTreeCodec) Marshal(v any) (mem.BufferSlice, error) {
	return encoding.GetCodecV2(grpcproto.Name).Marshal(v)
}

// Unmarshal keeps a reference to data in v if v is a *rawMessage, and
// decodes data into v with the proto codec otherwise.
func (rawTreeCodec) Unmarshal(data mem.BufferSlice, v any) error {
	m, ok := v.(*rawMessage)
	if !ok {
		return encoding.GetCodecV2(grpcproto.Name).Unmarshal(data, v)
	}
	// MaterializeToBuffer takes its own reference; grpc frees data
	// after Unmarshal returns.
	m.buf = data.MaterializeToBuffer(mem.DefaultBufferPool())
	return nil
}

// Name is empty so that the call keeps the default content-type
// "application/grpc": grpc.ForceCodecV2 derives the content-subtype
// from it, and RBE rejects "application/grpc+proto".
func (rawTreeCodec) Name() string {
	return ""
}

// recvRawTree receives the next GetTreeResponse into resp without decoding
// its directories. The stream must use rawTreeCodec. The caller must free
// resp when done.
func recvRawTree(stream grpc.ClientStream, resp *rawTreeResponse) error {
	resp.free()
	var m rawMessage
	if err := stream.RecvMsg(&m); err != nil {
		return err
	}
	resp.buf = m.buf
	if err := resp.parse(m.buf.ReadOnlyData()); err != nil {
		resp.free()
		// Internal, as grpc reports a message it cannot decode, so
		// that WalkTree retries.
		return status.Error(codes.Internal, err.Error())
	}
	return nil
}

// parse sets r.dirs to the wire bytes of each directory in b, an
// encoded GetTreeResponse, and r.nextPageToken to its next_page_token.
// r.dirs alias b.
func (r *rawTreeResponse) parse(b []byte) error {
	clear(r.dirs)
	r.dirs = r.dirs[:0]
	r.nextPageToken = ""
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return fmt.Errorf("bad GetTreeResponse: %w", protowire.ParseError(n))
		}
		b = b[n:]
		switch {
		case num == 1 && typ == protowire.BytesType: // directories
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return fmt.Errorf("bad GetTreeResponse: %w", protowire.ParseError(n))
			}
			r.dirs = append(r.dirs, v)
			b = b[n:]
		case num == 2 && typ == protowire.BytesType: // next_page_token
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return fmt.Errorf("bad GetTreeResponse: %w", protowire.ParseError(n))
			}
			r.nextPageToken = string(v)
			b = b[n:]
		default:
			n := protowire.ConsumeFieldValue(num, typ, b)
			if n < 0 {
				return fmt.Errorf("bad GetTreeResponse: %w", protowire.ParseError(n))
			}
			b = b[n:]
		}
	}
	return nil
}
