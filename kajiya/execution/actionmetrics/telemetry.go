// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package actionmetrics

import (
	"fmt"
	"strconv"

	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/structpb"
)

// telemetryKind is the value of the "kind" field that identifies the
// google.protobuf.Struct holding a Telemetry among the AuxiliaryMetadata of
// an ExecutedActionMetadata.
const telemetryKind = "go.chromium.org/build/kajiya/action_telemetry/v1"

// Telemetry holds the counters of the cgroup v2 subgroup that one action's
// process tree ran in. Unlike ResourceUsage, it covers every process of the
// action, also those that nobody waited for, and it tells how long the
// processes stalled. Times are nanoseconds.
type Telemetry struct {
	// CgroupID is the inode number of the subgroup's directory. Actions that
	// ran in the same reused subgroup have the same ID.
	CgroupID uint64 `json:"cgroup_id"`

	// WallTimeNanos is the time from right before the executor started the
	// action's process until it had waited for it.
	WallTimeNanos int64 `json:"wall_time_nanos"`

	// CPUUsageNanos, CPUUserNanos, CPUSystemNanos, and CPUThrottledNanos
	// are the usage_usec, user_usec, system_usec, and throttled_usec of
	// cpu.stat.
	CPUUsageNanos     int64 `json:"cpu_usage_nanos"`
	CPUUserNanos      int64 `json:"cpu_user_nanos"`
	CPUSystemNanos    int64 `json:"cpu_system_nanos"`
	CPUThrottledNanos int64 `json:"cpu_throttled_nanos"`

	// MemoryPeakBytes is the subgroup's largest memory usage during the
	// action. For a reused subgroup, it is at least the usage when the
	// action started, which includes page cache that earlier actions left
	// charged to the subgroup.
	MemoryPeakBytes int64 `json:"memory_peak_bytes"`

	// PIDsPeak is the largest number of tasks (processes and threads) in
	// the subgroup. The kernel can't reset it, so for a reused subgroup,
	// PIDsPeakCumulative is set and PIDsPeak covers the earlier actions too.
	PIDsPeak           int64 `json:"pids_peak"`
	PIDsPeakCumulative bool  `json:"pids_peak_cumulative"`

	// IOReadBytes through IODiscardOperations sum block-layer io.stat counters
	// across devices; cached reads are excluded and buffered writes count only
	// on writeback (which may fall under an earlier or later action's lease).
	IOReadBytes         int64 `json:"io_read_bytes"`
	IOReadOperations    int64 `json:"io_read_operations"`
	IOWriteBytes        int64 `json:"io_write_bytes"`
	IOWriteOperations   int64 `json:"io_write_operations"`
	IODiscardBytes      int64 `json:"io_discard_bytes"`
	IODiscardOperations int64 `json:"io_discard_operations"`

	// The pressure fields are the "some" and "full" stall times of
	// io.pressure, cpu.pressure, and memory.pressure: the time in which at
	// least one, or all, of the subgroup's non-idle tasks stalled on the
	// resource.
	IOPressureSomeNanos     int64 `json:"io_pressure_some_nanos"`
	IOPressureFullNanos     int64 `json:"io_pressure_full_nanos"`
	CPUPressureSomeNanos    int64 `json:"cpu_pressure_some_nanos"`
	CPUPressureFullNanos    int64 `json:"cpu_pressure_full_nanos"`
	MemoryPressureSomeNanos int64 `json:"memory_pressure_some_nanos"`
	MemoryPressureFullNanos int64 `json:"memory_pressure_full_nanos"`

	// ProcessesRemainingAfterWait reports whether processes of the action
	// were still running after the executor had waited for its process.
	ProcessesRemainingAfterWait bool `json:"processes_remaining_after_wait"`
}

// counters returns the name under which each integer field of telemetry
// other than CgroupID is encoded, with a pointer to the field.
func (telemetry *Telemetry) counters() []struct {
	name  string
	value *int64
} {
	return []struct {
		name  string
		value *int64
	}{
		{"wall_time_nanos", &telemetry.WallTimeNanos},
		{"cpu_usage_nanos", &telemetry.CPUUsageNanos},
		{"cpu_user_nanos", &telemetry.CPUUserNanos},
		{"cpu_system_nanos", &telemetry.CPUSystemNanos},
		{"cpu_throttled_nanos", &telemetry.CPUThrottledNanos},
		{"memory_peak_bytes", &telemetry.MemoryPeakBytes},
		{"pids_peak", &telemetry.PIDsPeak},
		{"io_read_bytes", &telemetry.IOReadBytes},
		{"io_read_operations", &telemetry.IOReadOperations},
		{"io_write_bytes", &telemetry.IOWriteBytes},
		{"io_write_operations", &telemetry.IOWriteOperations},
		{"io_discard_bytes", &telemetry.IODiscardBytes},
		{"io_discard_operations", &telemetry.IODiscardOperations},
		{"io_pressure_some_nanos", &telemetry.IOPressureSomeNanos},
		{"io_pressure_full_nanos", &telemetry.IOPressureFullNanos},
		{"cpu_pressure_some_nanos", &telemetry.CPUPressureSomeNanos},
		{"cpu_pressure_full_nanos", &telemetry.CPUPressureFullNanos},
		{"memory_pressure_some_nanos", &telemetry.MemoryPressureSomeNanos},
		{"memory_pressure_full_nanos", &telemetry.MemoryPressureFullNanos},
	}
}

// flags returns the name under which each boolean field of telemetry is
// encoded, with a pointer to the field.
func (telemetry *Telemetry) flags() []struct {
	name  string
	value *bool
} {
	return []struct {
		name  string
		value *bool
	}{
		{"pids_peak_cumulative", &telemetry.PIDsPeakCumulative},
		{"processes_remaining_after_wait", &telemetry.ProcessesRemainingAfterWait},
	}
}

// NewTelemetryAuxiliaryMetadata encodes telemetry as a google.protobuf.Struct
// for ExecutedActionMetadata.auxiliary_metadata, which
// TelemetryFromAuxiliaryMetadata decodes.
func NewTelemetryAuxiliaryMetadata(telemetry Telemetry) (*anypb.Any, error) {
	// Encode the integers as decimal strings: a Struct holds numbers as
	// float64, which loses precision above 2^53.
	fields := map[string]any{
		"kind":      telemetryKind,
		"cgroup_id": strconv.FormatUint(telemetry.CgroupID, 10),
	}
	for _, field := range telemetry.counters() {
		fields[field.name] = strconv.FormatInt(*field.value, 10)
	}
	for _, field := range telemetry.flags() {
		fields[field.name] = *field.value
	}
	message, err := structpb.NewStruct(fields)
	if err != nil {
		return nil, fmt.Errorf("encode action telemetry: %w", err)
	}

	// Pack the Struct.
	metadata, err := anypb.New(message)
	if err != nil {
		return nil, fmt.Errorf("pack action telemetry: %w", err)
	}
	return metadata, nil
}

// TelemetryFromAuxiliaryMetadata decodes the first Telemetry Struct in
// metadata, ignoring other entries and returning an error on malformed fields.
func TelemetryFromAuxiliaryMetadata(metadata []*anypb.Any) (Telemetry, bool, error) {
	for _, item := range metadata {
		// Find the Struct of the telemetry.
		if item == nil || !item.MessageIs(&structpb.Struct{}) {
			continue
		}
		message := &structpb.Struct{}
		if err := item.UnmarshalTo(message); err != nil {
			return Telemetry{}, false, fmt.Errorf("unpack action telemetry: %w", err)
		}
		fields := message.GetFields()
		if fields["kind"].GetStringValue() != telemetryKind {
			continue
		}

		// Decode the cgroup ID, the counters, and the flags.
		var telemetry Telemetry
		value, ok := fields["cgroup_id"]
		if !ok {
			return Telemetry{}, false, fmt.Errorf("action telemetry is missing %q", "cgroup_id")
		}
		cgroupID, err := strconv.ParseUint(value.GetStringValue(), 10, 64)
		if err != nil {
			return Telemetry{}, false, fmt.Errorf("parse action telemetry %q: %w", "cgroup_id", err)
		}
		telemetry.CgroupID = cgroupID
		for _, field := range telemetry.counters() {
			value, ok := fields[field.name]
			if !ok {
				return Telemetry{}, false, fmt.Errorf("action telemetry is missing %q", field.name)
			}
			parsed, err := strconv.ParseInt(value.GetStringValue(), 10, 64)
			if err != nil {
				return Telemetry{}, false, fmt.Errorf("parse action telemetry %q: %w", field.name, err)
			}
			*field.value = parsed
		}
		for _, field := range telemetry.flags() {
			value, ok := fields[field.name].GetKind().(*structpb.Value_BoolValue)
			if !ok {
				return Telemetry{}, false, fmt.Errorf("action telemetry has no boolean %q", field.name)
			}
			*field.value = value.BoolValue
		}
		return telemetry, true, nil
	}
	return Telemetry{}, false, nil
}
