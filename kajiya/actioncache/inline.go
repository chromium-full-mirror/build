// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package actioncache

import (
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
)

// InlineHints says which content of an ActionResult a client asked to receive
// inline, as the inline_* fields of ExecuteRequest and GetActionResultRequest
// do.
type InlineHints struct {
	Stdout      bool
	Stderr      bool
	OutputFiles []string // Paths of the output files to inline.
}

// inlineBudget is the serialized size of the ActionResult, its digest-only
// metadata included, up to which InlineOutputs inlines content. 3 MiB leaves
// room for the ExecuteResponse and Operation around it below the default
// 4 MiB gRPC message size limit.
const inlineBudget = 3 * 1024 * 1024

// inlineFieldOverhead is an upper bound on the proto framing (field tag and
// length varint) that each inlined blob adds to the serialized result.
const inlineFieldOverhead = 16

// InlineOutputs returns a copy of ar without raw bytes, except for the
// stdout, stderr, and output file contents that hints ask for, which it reads
// from cas. It inlines them in that order of priority while the serialized
// result fits inlineBudget, and leaves content that doesn't fit or is missing
// from cas for the client to fetch by digest. It returns nil for a nil ar.
func InlineOutputs(cas *blobstore.ContentAddressableStorage, fn digest.Function, ar *repb.ActionResult, hints InlineHints) *repb.ActionResult {
	// An upstream server may report a timeout without a partial result.
	if ar == nil {
		return nil
	}

	// Start from a digest-only copy of ar before populating requested hints.
	out := proto.Clone(ar).(*repb.ActionResult)
	out.StdoutRaw = nil
	out.StderrRaw = nil
	for _, of := range out.OutputFiles {
		of.Contents = nil
	}

	// read returns the content of the blob with digest pd and charges it to
	// the budget, or returns nil if it doesn't fit or can't be read.
	budget := int64(inlineBudget) - int64(proto.Size(out))
	read := func(pd *repb.Digest) []byte {
		if pd == nil || pd.SizeBytes <= 0 || pd.SizeBytes > budget-inlineFieldOverhead {
			return nil
		}
		d, err := fn.FromProto(pd)
		if err != nil {
			return nil
		}
		data, err := cas.Get(fn, d)
		if err != nil {
			return nil
		}
		budget -= int64(len(data)) + inlineFieldOverhead
		return data
	}

	// Fill in the requested content in order of priority.
	if hints.Stdout {
		out.StdoutRaw = read(out.StdoutDigest)
	}
	if hints.Stderr {
		out.StderrRaw = read(out.StderrDigest)
	}
	if len(hints.OutputFiles) > 0 {
		want := make(map[string]struct{}, len(hints.OutputFiles))
		for _, p := range hints.OutputFiles {
			want[p] = struct{}{}
		}
		for _, of := range out.OutputFiles {
			if _, ok := want[of.Path]; ok {
				of.Contents = read(of.Digest)
			}
		}
	}
	return out
}
