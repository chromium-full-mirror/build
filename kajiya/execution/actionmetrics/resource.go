// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package actionmetrics defines Kajiya-specific action execution metadata.
package actionmetrics

import (
	"fmt"
	"strconv"

	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/structpb"
)

// resourceUsageKind is the value of the "kind" field that identifies the
// google.protobuf.Struct holding a ResourceUsage among the AuxiliaryMetadata
// of an ExecutedActionMetadata.
const resourceUsageKind = "go.chromium.org/build/kajiya/action_resource_usage/v1"

// ResourceUsage is the operating system's accounting for an executed process
// and the descendants it waited for. The standard REAPI timestamps provide
// wall time; these counters help distinguish CPU work, page faults, I/O, and
// scheduling delay.
type ResourceUsage struct {
	UserTimeNanos   int64 `json:"user_time_nanos"`
	SystemTimeNanos int64 `json:"system_time_nanos"`

	// MaxRSSBytes is the largest resident set size of any single process,
	// not the sum over all of them.
	MaxRSSBytes int64 `json:"max_rss_bytes"`

	MinorPageFaults int64 `json:"minor_page_faults"`
	MajorPageFaults int64 `json:"major_page_faults"`

	// InputBlocks and OutputBlocks count filesystem reads and writes in the
	// 512-byte units that Linux uses for them.
	InputBlocks  int64 `json:"input_blocks"`
	OutputBlocks int64 `json:"output_blocks"`

	VoluntaryContextSwitches   int64 `json:"voluntary_context_switches"`
	InvoluntaryContextSwitches int64 `json:"involuntary_context_switches"`
}

// fields returns the name under which each counter of usage is encoded,
// with a pointer to the counter.
func (usage *ResourceUsage) fields() []struct {
	name  string
	value *int64
} {
	return []struct {
		name  string
		value *int64
	}{
		{"user_time_nanos", &usage.UserTimeNanos},
		{"system_time_nanos", &usage.SystemTimeNanos},
		{"max_rss_bytes", &usage.MaxRSSBytes},
		{"minor_page_faults", &usage.MinorPageFaults},
		{"major_page_faults", &usage.MajorPageFaults},
		{"input_blocks", &usage.InputBlocks},
		{"output_blocks", &usage.OutputBlocks},
		{"voluntary_context_switches", &usage.VoluntaryContextSwitches},
		{"involuntary_context_switches", &usage.InvoluntaryContextSwitches},
	}
}

// NewAuxiliaryMetadata encodes usage as a google.protobuf.Struct for
// ExecutedActionMetadata.auxiliary_metadata, which FromAuxiliaryMetadata
// decodes.
func NewAuxiliaryMetadata(usage ResourceUsage) (*anypb.Any, error) {
	// Encode the counters as decimal strings: a Struct holds numbers as
	// float64, which loses precision above 2^53.
	fields := map[string]any{"kind": resourceUsageKind}
	for _, field := range usage.fields() {
		fields[field.name] = strconv.FormatInt(*field.value, 10)
	}
	message, err := structpb.NewStruct(fields)
	if err != nil {
		return nil, fmt.Errorf("encode resource usage: %w", err)
	}

	// Pack the Struct.
	metadata, err := anypb.New(message)
	if err != nil {
		return nil, fmt.Errorf("pack resource usage: %w", err)
	}
	return metadata, nil
}

// FromAuxiliaryMetadata decodes the first resource usage in metadata that
// NewAuxiliaryMetadata encoded, and reports whether it found one. It skips
// entries of other types and kinds. It returns an error if an entry claims
// to be a Struct but can't be unpacked, or if the resource usage lacks a
// counter or has one that is not a decimal integer.
func FromAuxiliaryMetadata(metadata []*anypb.Any) (ResourceUsage, bool, error) {
	for _, item := range metadata {
		// Find the Struct of the resource usage.
		if item == nil || !item.MessageIs(&structpb.Struct{}) {
			continue
		}
		message := &structpb.Struct{}
		if err := item.UnmarshalTo(message); err != nil {
			return ResourceUsage{}, false, fmt.Errorf("unpack resource usage: %w", err)
		}
		if message.GetFields()["kind"].GetStringValue() != resourceUsageKind {
			continue
		}

		// Decode its counters.
		var usage ResourceUsage
		for _, field := range usage.fields() {
			value, ok := message.GetFields()[field.name]
			if !ok {
				return ResourceUsage{}, false, fmt.Errorf("resource usage is missing %q", field.name)
			}
			parsed, err := strconv.ParseInt(value.GetStringValue(), 10, 64)
			if err != nil {
				return ResourceUsage{}, false, fmt.Errorf("parse resource usage %q: %w", field.name, err)
			}
			*field.value = parsed
		}
		return usage, true, nil
	}
	return ResourceUsage{}, false, nil
}
