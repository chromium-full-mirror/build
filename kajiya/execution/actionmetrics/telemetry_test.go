// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package actionmetrics

import (
	"testing"

	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// TestTelemetryAuxiliaryMetadataRoundTrip checks that
// TelemetryFromAuxiliaryMetadata decodes exactly what
// NewTelemetryAuxiliaryMetadata encoded, including integers above float64's
// integer precision, and skips the entries of other types and kinds before
// it.
func TestTelemetryAuxiliaryMetadataRoundTrip(t *testing.T) {
	// Encode telemetry in which every field is set.
	want := Telemetry{
		CgroupID:                    1<<63 + 1,
		WallTimeNanos:               1<<53 + 1,
		CPUUsageNanos:               300_000_000,
		CPUUserNanos:                200_000_000,
		CPUSystemNanos:              100_000_000,
		CPUThrottledNanos:           7_000_000,
		MemoryPeakBytes:             64 << 20,
		PIDsPeak:                    17,
		PIDsPeakCumulative:          true,
		IOReadBytes:                 32 << 20,
		IOReadOperations:            8192,
		IOWriteBytes:                4 << 20,
		IOWriteOperations:           1024,
		IODiscardBytes:              4096,
		IODiscardOperations:         1,
		IOPressureSomeNanos:         900_000_000,
		IOPressureFullNanos:         800_000_000,
		CPUPressureSomeNanos:        4_000_000,
		CPUPressureFullNanos:        3_000_000,
		MemoryPressureSomeNanos:     2_000_000,
		MemoryPressureFullNanos:     1_000_000,
		ProcessesRemainingAfterWait: true,
	}
	metadata, err := NewTelemetryAuxiliaryMetadata(want)
	if err != nil {
		t.Fatalf("NewTelemetryAuxiliaryMetadata: %v", err)
	}

	// Decode it from behind unrelated entries, the resource usage among
	// them.
	usage, err := NewAuxiliaryMetadata(ResourceUsage{UserTimeNanos: 1})
	if err != nil {
		t.Fatalf("NewAuxiliaryMetadata: %v", err)
	}
	got, found, err := TelemetryFromAuxiliaryMetadata([]*anypb.Any{
		mustAny(t, wrapperspb.String("unrelated")),
		usage,
		metadata,
	})
	if err != nil {
		t.Fatalf("TelemetryFromAuxiliaryMetadata: %v", err)
	}
	if !found {
		t.Fatal("TelemetryFromAuxiliaryMetadata found no telemetry")
	}
	if got != want {
		t.Errorf("TelemetryFromAuxiliaryMetadata = %+v, want %+v", got, want)
	}
}

// TestTelemetryFromAuxiliaryMetadataNotFound checks that
// TelemetryFromAuxiliaryMetadata finds no telemetry in metadata without one,
// and reports a malformed one as an error.
func TestTelemetryFromAuxiliaryMetadataNotFound(t *testing.T) {
	// validFields returns the fields of encoded zero telemetry.
	validFields := func() map[string]any {
		fields := map[string]any{"kind": telemetryKind, "cgroup_id": "0"}
		for _, field := range (&Telemetry{}).counters() {
			fields[field.name] = "0"
		}
		for _, field := range (&Telemetry{}).flags() {
			fields[field.name] = false
		}
		return fields
	}
	for _, tc := range []struct {
		name string

		// change modifies the fields of encoded zero telemetry, or is nil
		// for no telemetry at all.
		change  func(fields map[string]any)
		wantErr bool
	}{
		{name: "no_metadata"},
		{name: "other_kind", change: func(fields map[string]any) { fields["kind"] = "other" }},
		{name: "missing_cgroup_id", change: func(fields map[string]any) { delete(fields, "cgroup_id") }, wantErr: true},
		{name: "negative_cgroup_id", change: func(fields map[string]any) { fields["cgroup_id"] = "-1" }, wantErr: true},
		{name: "missing_counter", change: func(fields map[string]any) { delete(fields, "io_read_bytes") }, wantErr: true},
		{name: "non_integer_counter", change: func(fields map[string]any) { fields["io_read_bytes"] = 1.5 }, wantErr: true},
		{name: "missing_flag", change: func(fields map[string]any) { delete(fields, "pids_peak_cumulative") }, wantErr: true},
		{name: "non_boolean_flag", change: func(fields map[string]any) { fields["pids_peak_cumulative"] = "true" }, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var metadata []*anypb.Any
			if tc.change != nil {
				fields := validFields()
				tc.change(fields)
				metadata = append(metadata, mustAny(t, mustStruct(t, fields)))
			}
			_, found, err := TelemetryFromAuxiliaryMetadata(metadata)
			if got, want := err != nil, tc.wantErr; got != want {
				t.Errorf("TelemetryFromAuxiliaryMetadata error = %v, want error: %t", err, want)
			}
			if found {
				t.Error("TelemetryFromAuxiliaryMetadata found telemetry, want none")
			}
		})
	}
}
