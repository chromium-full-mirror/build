// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package server

import (
	"testing"

	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"

	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"
)

// TestRequestMetadataDecodesHeader checks that RequestMetadata decodes the
// RequestMetadata in the incoming header.
func TestRequestMetadataDecodesHeader(t *testing.T) {
	// Send a RequestMetadata in the header.
	want := &repb.RequestMetadata{
		ToolInvocationId: "inv-xyz",
		ActionMnemonic:   "CppCompile",
		TargetId:         "//foo:bar",
	}
	bin, err := proto.Marshal(want)
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs(RequestMetadataKey, string(bin)))

	// Check that RequestMetadata returns it.
	got, err := RequestMetadata(ctx)
	if err != nil {
		t.Fatalf("RequestMetadata: %v", err)
	}
	if !proto.Equal(got, want) {
		t.Errorf("RequestMetadata() = %v, want %v", got, want)
	}
}

// TestRequestMetadataNoHeaderReturnsNil checks that a missing
// RequestMetadata header returns nil without error.
func TestRequestMetadataNoHeaderReturnsNil(t *testing.T) {
	for _, tc := range []struct {
		name string
		md   metadata.MD // Incoming metadata, or nil for none.
	}{
		{name: "no_incoming_metadata"},
		{name: "other_headers", md: metadata.Pairs("user-agent", "grpc-go")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Build the request's context.
			ctx := t.Context()
			if tc.md != nil {
				ctx = metadata.NewIncomingContext(ctx, tc.md)
			}

			// Check that RequestMetadata returns no RequestMetadata and no
			// error.
			got, err := RequestMetadata(ctx)
			if err != nil {
				t.Fatalf("RequestMetadata: %v", err)
			}
			if got != nil {
				t.Errorf("RequestMetadata() = %v, want nil", got)
			}
		})
	}
}

// TestRequestMetadataMultipleHeadersErrors checks that RequestMetadata
// rejects a request that sends the header more than once.
func TestRequestMetadataMultipleHeadersErrors(t *testing.T) {
	// Send two valid headers, so that only the repetition can fail.
	bin, err := proto.Marshal(&repb.RequestMetadata{ToolInvocationId: "inv-xyz"})
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs(
		RequestMetadataKey, string(bin),
		RequestMetadataKey, string(bin),
	))
	if _, err := RequestMetadata(ctx); err == nil {
		t.Fatal("RequestMetadata succeeded; want an error for multiple headers")
	}
}

// TestRequestMetadataMalformedProtoErrors checks that RequestMetadata rejects
// a header whose bytes are not a valid protobuf message.
func TestRequestMetadataMalformedProtoErrors(t *testing.T) {
	ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs(RequestMetadataKey, "\xff\xff\xff"))
	if _, err := RequestMetadata(ctx); err == nil {
		t.Fatal("RequestMetadata succeeded; want an error for malformed protobuf")
	}
}

// TestInvocationID checks that InvocationID returns the tool_invocation_id
// of the incoming RequestMetadata, and "" if there is none or it is
// malformed.
func TestInvocationID(t *testing.T) {
	bin, err := proto.Marshal(&repb.RequestMetadata{ToolInvocationId: "inv-123"})
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	for _, tc := range []struct {
		name string
		md   metadata.MD
		want string
	}{
		{name: "no_metadata", md: nil, want: ""},
		{name: "valid", md: metadata.Pairs(RequestMetadataKey, string(bin)), want: "inv-123"},
		{name: "malformed", md: metadata.Pairs(RequestMetadataKey, "\xff"), want: ""},
		{name: "repeated", md: metadata.Pairs(RequestMetadataKey, string(bin), RequestMetadataKey, string(bin)), want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.md != nil {
				ctx = metadata.NewIncomingContext(ctx, tc.md)
			}
			if got, want := InvocationID(ctx), tc.want; got != want {
				t.Errorf("InvocationID() = %q, want %q", got, want)
			}
		})
	}
}
