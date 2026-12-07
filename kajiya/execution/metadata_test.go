// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package execution

import (
	"bytes"
	"log"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"

	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/server"
)

// lockedBuffer is a concurrency-safe bytes.Buffer for capturing slog output in
// tests.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write appends p to b under b.mu.
func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns the buffered bytes as a string under b.mu.
func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestMetadataAttrs checks that metadataAttrs returns the non-empty
// identifying fields of a RequestMetadata in a fixed order.
func TestMetadataAttrs(t *testing.T) {
	for _, tc := range []struct {
		name string
		md   *repb.RequestMetadata
		want []any
	}{
		{name: "nil", md: nil, want: nil},
		{name: "empty", md: &repb.RequestMetadata{}, want: nil},
		{
			name: "all_fields",
			md: &repb.RequestMetadata{
				ToolDetails:             &repb.ToolDetails{ToolName: "siso", ToolVersion: "1.2.3"},
				ToolInvocationId:        "inv-123",
				ActionMnemonic:          "CppCompile",
				TargetId:                "//foo:bar",
				ConfigurationId:         "cfg-abc",
				CorrelatedInvocationsId: "patch-42",
			},
			want: []any{
				"tool_invocation_id", "inv-123",
				"action_mnemonic", "CppCompile",
				"target_id", "//foo:bar",
				"configuration_id", "cfg-abc",
				"correlated_invocations_id", "patch-42",
				"tool_name", "siso",
				"tool_version", "1.2.3",
			},
		},
		{
			name: "some_fields",
			md: &repb.RequestMetadata{
				ToolDetails:    &repb.ToolDetails{ToolVersion: "1.2.3"},
				ActionMnemonic: "GoLink",
				TargetId:       "//svc:server",
			},
			want: []any{
				"action_mnemonic", "GoLink",
				"target_id", "//svc:server",
				"tool_version", "1.2.3",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, want := metadataAttrs(tc.md), tc.want; !slices.Equal(got, want) {
				t.Errorf("metadataAttrs() = %v, want %v", got, want)
			}
		})
	}
}

// TestExecuteLogsRequestMetadata checks that the execution service's log
// lines for an operation carry the RequestMetadata that its Execute request
// sent.
func TestExecuteLogsRequestMetadata(t *testing.T) {
	// Capture the default logger's output. Restoring slog's default logger
	// doesn't restore the log package's output and flags, which SetDefault
	// redirects to the capturing handler.
	oldLogger, oldWriter, oldFlags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(oldLogger)
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})
	var buf lockedBuffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))

	// Execute an action with RequestMetadata in the request's header. Execute
	// returns once the operation has finished, and the worker logs the outcome
	// before it finishes the operation.
	bin, err := proto.Marshal(&repb.RequestMetadata{
		ToolInvocationId: "inv-123",
		ActionMnemonic:   "CppCompile",
	})
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	cas := newTestCAS(t)
	svc := newTestService(t, &recordingExecutor{}, nil, cas)
	ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs(server.RequestMetadataKey, string(bin)))
	if err := svc.Execute(&repb.ExecuteRequest{ActionDigest: putTrivialAction(t, cas).Proto()}, newFakeOpStream(ctx)); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	// Check that the log carries the metadata.
	for _, attr := range []string{"tool_invocation_id=inv-123", "action_mnemonic=CppCompile"} {
		if got := buf.String(); !strings.Contains(got, attr) {
			t.Errorf("log %q lacks %q", got, attr)
		}
	}
}
