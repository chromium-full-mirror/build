// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package server

import (
	"context"
	"fmt"

	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"

	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"
)

// RequestMetadataKey is the gRPC binary header in which REAPI clients send a
// RequestMetadata with each RPC.
const RequestMetadataKey = "build.bazel.remote.execution.v2.requestmetadata-bin"

// RequestMetadata returns the RequestMetadata that the client sent with the
// incoming RPC of ctx. It returns nil and no error if the client sent none.
// It returns an error if the client sent the header more than once or the
// header doesn't unmarshal.
func RequestMetadata(ctx context.Context) (*repb.RequestMetadata, error) {
	// Find the header.
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return nil, nil
	}
	vals, ok := md[RequestMetadataKey]
	if !ok {
		return nil, nil
	}
	if len(vals) != 1 {
		return nil, fmt.Errorf("expected exactly one %q metadata entry, got %d", RequestMetadataKey, len(vals))
	}

	// Unmarshal the RequestMetadata in it.
	rmd := &repb.RequestMetadata{}
	if err := proto.Unmarshal([]byte(vals[0]), rmd); err != nil {
		return nil, fmt.Errorf("failed to unmarshal request metadata: %w", err)
	}
	return rmd, nil
}

// InvocationID returns the tool_invocation_id of the RequestMetadata that the
// client sent with the incoming RPC of ctx. It returns "" if the client sent
// no RequestMetadata or a malformed one, so that callers that only group
// requests by invocation don't fail RPCs over it.
func InvocationID(ctx context.Context) string {
	rmd, err := RequestMetadata(ctx)
	if err != nil {
		return ""
	}
	return rmd.GetToolInvocationId()
}
