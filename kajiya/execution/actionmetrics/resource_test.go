// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package actionmetrics

import (
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// TestResourceUsageAuxiliaryMetadataRoundTrip checks that
// FromAuxiliaryMetadata decodes exactly what NewAuxiliaryMetadata encoded,
// including counters above float64's integer precision, and skips the
// entries of other types and kinds before it.
func TestResourceUsageAuxiliaryMetadataRoundTrip(t *testing.T) {
	// Encode a resource usage.
	want := ResourceUsage{
		UserTimeNanos:              1<<53 + 1,
		SystemTimeNanos:            12,
		MaxRSSBytes:                13,
		MinorPageFaults:            14,
		MajorPageFaults:            15,
		InputBlocks:                16,
		OutputBlocks:               17,
		VoluntaryContextSwitches:   18,
		InvoluntaryContextSwitches: 19,
	}
	metadata, err := NewAuxiliaryMetadata(want)
	if err != nil {
		t.Fatalf("NewAuxiliaryMetadata: %v", err)
	}

	// Decode it from behind unrelated entries.
	got, found, err := FromAuxiliaryMetadata([]*anypb.Any{
		mustAny(t, wrapperspb.String("unrelated")),
		mustAny(t, mustStruct(t, map[string]any{"observed_inputs": []any{"a"}})),
		metadata,
	})
	if err != nil {
		t.Fatalf("FromAuxiliaryMetadata: %v", err)
	}
	if !found {
		t.Fatal("FromAuxiliaryMetadata found no resource usage")
	}
	if got != want {
		t.Errorf("FromAuxiliaryMetadata = %+v, want %+v", got, want)
	}
}

// TestFromAuxiliaryMetadataNotFound checks that FromAuxiliaryMetadata finds
// no resource usage in metadata without one, and reports a malformed one as
// an error.
func TestFromAuxiliaryMetadataNotFound(t *testing.T) {
	for _, tc := range []struct {
		name     string
		metadata []*anypb.Any
		wantErr  bool
	}{
		{
			name: "no_metadata",
		},
		{
			name:     "other_kind",
			metadata: []*anypb.Any{mustAny(t, mustStruct(t, map[string]any{"kind": "other"}))},
		},
		{
			name:     "missing_counter",
			metadata: []*anypb.Any{mustAny(t, mustStruct(t, map[string]any{"kind": resourceUsageKind}))},
			wantErr:  true,
		},
		{
			name: "non_integer_counter",
			metadata: func() []*anypb.Any {
				fields := map[string]any{"kind": resourceUsageKind}
				for _, field := range (&ResourceUsage{}).fields() {
					fields[field.name] = "0"
				}
				fields["major_page_faults"] = 1.5
				return []*anypb.Any{mustAny(t, mustStruct(t, fields))}
			}(),
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, found, err := FromAuxiliaryMetadata(tc.metadata)
			if got, want := err != nil, tc.wantErr; got != want {
				t.Errorf("FromAuxiliaryMetadata error = %v, want error: %t", err, want)
			}
			if found {
				t.Error("FromAuxiliaryMetadata found a resource usage, want none")
			}
		})
	}
}

// mustStruct returns fields as a Struct.
func mustStruct(t *testing.T, fields map[string]any) *structpb.Struct {
	t.Helper()
	s, err := structpb.NewStruct(fields)
	if err != nil {
		t.Fatalf("structpb.NewStruct: %v", err)
	}
	return s
}

// mustAny returns message packed into an Any.
func mustAny(t *testing.T, message proto.Message) *anypb.Any {
	t.Helper()
	a, err := anypb.New(message)
	if err != nil {
		t.Fatalf("anypb.New: %v", err)
	}
	return a
}
