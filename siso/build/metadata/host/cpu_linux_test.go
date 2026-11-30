// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build linux

package host

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

func TestCPUCoresFromFS(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		fsys         fstest.MapFS
		wantPhysical int
		wantLogical  int
		wantErr      bool
	}{
		{
			name: "sysfs_multi_socket_smt",
			fsys: func() fstest.MapFS {
				m := fstest.MapFS{
					"sys/devices/system/cpu/online": {Data: []byte("0-7\n")},
				}
				// 4 physical cores, 2 SMT siblings each: (0,4), (1,5), (2,6), (3,7).
				for i := range 4 {
					siblings := fmt.Sprintf("%d,%d\n", i, i+4)
					m[fmt.Sprintf("sys/devices/system/cpu/cpu%d/topology/core_cpus_list", i)] = &fstest.MapFile{Data: []byte(siblings)}
					m[fmt.Sprintf("sys/devices/system/cpu/cpu%d/topology/core_cpus_list", i+4)] = &fstest.MapFile{Data: []byte(siblings)}
				}
				return m
			}(),
			wantPhysical: 4,
			wantLogical:  8,
		},
		{
			name: "sysfs_nosmt_offline_cpus",
			fsys: func() fstest.MapFS {
				m := fstest.MapFS{
					"sys/devices/system/cpu/online": {Data: []byte("0,2,4,6,8,10,12,14\n")},
				}
				// 16 CPU dirs present, even CPUs online with topology and odd CPUs offline.
				for i := 0; i < 16; i += 2 {
					m[fmt.Sprintf("sys/devices/system/cpu/cpu%d/topology/core_cpus_list", i)] = &fstest.MapFile{Data: []byte(fmt.Sprintf("%d\n", i))}
					m[fmt.Sprintf("sys/devices/system/cpu/cpu%d/online", i+1)] = &fstest.MapFile{Data: []byte("0\n")}
				}
				return m
			}(),
			wantPhysical: 8,
			wantLogical:  8,
		},
		{
			name: "sysfs_maxcpus_offline_cpus",
			fsys: func() fstest.MapFS {
				m := fstest.MapFS{
					"sys/devices/system/cpu/online": {Data: []byte("0-3\n")},
				}
				for i := range 4 {
					m[fmt.Sprintf("sys/devices/system/cpu/cpu%d/topology/core_cpus_list", i)] = &fstest.MapFile{Data: []byte(fmt.Sprintf("%d\n", i))}
				}
				for i := 4; i < 16; i++ {
					m[fmt.Sprintf("sys/devices/system/cpu/cpu%d/online", i)] = &fstest.MapFile{Data: []byte("0\n")}
				}
				return m
			}(),
			wantPhysical: 4,
			wantLogical:  4,
		},
		{
			name: "sysfs_multi_cluster_arm_dt",
			fsys: func() fstest.MapFS {
				m := fstest.MapFS{
					"sys/devices/system/cpu/online": {Data: []byte("0-7\n")},
				}
				// 4+4 big.LITTLE where core_id resets per cluster under package 0,
				// but core_cpus_list is unique per physical core.
				for i := range 8 {
					m[fmt.Sprintf("sys/devices/system/cpu/cpu%d/topology/physical_package_id", i)] = &fstest.MapFile{Data: []byte("0\n")}
					m[fmt.Sprintf("sys/devices/system/cpu/cpu%d/topology/core_id", i)] = &fstest.MapFile{Data: []byte(fmt.Sprintf("%d\n", i%4))}
					m[fmt.Sprintf("sys/devices/system/cpu/cpu%d/topology/core_cpus_list", i)] = &fstest.MapFile{Data: []byte(fmt.Sprintf("%d\n", i))}
				}
				return m
			}(),
			wantPhysical: 8,
			wantLogical:  8,
		},
		{
			name: "sysfs_hybrid_pe_cores",
			fsys: fstest.MapFS{
				"sys/devices/system/cpu/online":                       {Data: []byte("0-7\n")},
				"sys/devices/system/cpu/cpu0/topology/core_cpus_list": {Data: []byte("0-1\n")},
				"sys/devices/system/cpu/cpu1/topology/core_cpus_list": {Data: []byte("0-1\n")},
				"sys/devices/system/cpu/cpu2/topology/core_cpus_list": {Data: []byte("2-3\n")},
				"sys/devices/system/cpu/cpu3/topology/core_cpus_list": {Data: []byte("2-3\n")},
				"sys/devices/system/cpu/cpu4/topology/core_cpus_list": {Data: []byte("4\n")},
				"sys/devices/system/cpu/cpu5/topology/core_cpus_list": {Data: []byte("5\n")},
				"sys/devices/system/cpu/cpu6/topology/core_cpus_list": {Data: []byte("6\n")},
				"sys/devices/system/cpu/cpu7/topology/core_cpus_list": {Data: []byte("7\n")},
			},
			wantPhysical: 6,
			wantLogical:  8,
		},
		{
			name: "sysfs_glob_fallback_when_online_missing",
			fsys: fstest.MapFS{
				// cpu0 has no per-CPU online file (typical for non-hotpluggable boot CPU).
				"sys/devices/system/cpu/cpu0/topology/core_cpus_list": {Data: []byte("0\n")},
				"sys/devices/system/cpu/cpu1/online":                  {Data: []byte("1\n")},
				"sys/devices/system/cpu/cpu1/topology/core_cpus_list": {Data: []byte("1\n")},
				// Offline CPUs marked via cpuN/online == "0" should be skipped.
				"sys/devices/system/cpu/cpu2/online":     {Data: []byte("0\n")},
				"sys/devices/system/cpu/cpu3/online":     {Data: []byte("0\n")},
				"sys/devices/system/cpu/cpufreq/policy0": {Data: []byte("")},
			},
			wantPhysical: 2,
			wantLogical:  2,
		},
		{
			name: "cpuinfo_fallback_when_sysfs_topology_unreadable",
			fsys: func() fstest.MapFS {
				m := fstest.MapFS{}
				// 16 CPU directories present with no readable topology files.
				for i := range 16 {
					m[fmt.Sprintf("sys/devices/system/cpu/cpu%d/online", i)] = &fstest.MapFile{Data: []byte("1\n")}
				}
				// /proc/cpuinfo reports 2 physical cores, 4 logical CPUs.
				// Both counts must come from /proc/cpuinfo (not 2p/16l).
				m["proc/cpuinfo"] = &fstest.MapFile{Data: []byte(strings.Join([]string{
					"processor\t: 0",
					"physical id\t: 0",
					"core id\t\t: 0",
					"",
					"processor\t: 1",
					"physical id\t: 0",
					"core id\t\t: 1",
					"",
					"processor\t: 2",
					"physical id\t: 0",
					"core id\t\t: 0",
					"",
					"processor\t: 3",
					"physical id\t: 0",
					"core id\t\t: 1",
					"",
				}, "\n"))}
				return m
			}(),
			wantPhysical: 2,
			wantLogical:  4,
		},
		{
			name: "cpuinfo_fallback_without_trailing_blank_line",
			fsys: fstest.MapFS{
				"proc/cpuinfo": {Data: []byte(strings.Join([]string{
					"processor\t: 0",
					"physical id\t: 0",
					"core id\t\t: 0",
					"",
					"processor\t: 1",
					"physical id\t: 1",
					"core id\t\t: 0",
				}, "\n"))},
			},
			wantPhysical: 2,
			wantLogical:  2,
		},
		{
			name:    "error_when_both_fail",
			fsys:    fstest.MapFS{},
			wantErr: true,
		},
		{
			name: "error_when_cpuinfo_lacks_topology",
			fsys: fstest.MapFS{
				"proc/cpuinfo": {Data: []byte(strings.Join([]string{
					"processor\t: 0",
					"BogoMIPS\t: 48.00",
					"",
					"processor\t: 1",
					"BogoMIPS\t: 48.00",
				}, "\n"))},
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotPhysical, gotLogical, err := cpuCoresFromFS(tc.fsys)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("cpuCoresFromFS() = (%d, %d, nil), want error", gotPhysical, gotLogical)
				}
				return
			}
			if err != nil {
				t.Fatalf("cpuCoresFromFS() unexpected error: %v", err)
			}
			if gotPhysical != tc.wantPhysical || gotLogical != tc.wantLogical {
				t.Errorf("cpuCoresFromFS() = (%d, %d), want (%d, %d)", gotPhysical, gotLogical, tc.wantPhysical, tc.wantLogical)
			}
		})
	}
}

func TestSysfsOnlineCPUIDs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		want    []int
		wantErr bool
	}{
		{
			name:  "single_cpu",
			input: "0",
			want:  []int{0},
		},
		{
			name:  "single_range",
			input: "0-3",
			want:  []int{0, 1, 2, 3},
		},
		{
			name:  "mixed_ranges_and_singles",
			input: "0-2,4,6-7",
			want:  []int{0, 1, 2, 4, 6, 7},
		},
		{
			name:    "empty_string",
			input:   "",
			wantErr: true,
		},
		{
			name:    "reversed_range",
			input:   "3-1",
			wantErr: true,
		},
		{
			name:    "non_numeric",
			input:   "0-a",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := sysfsOnlineCPUIDs(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("sysfsOnlineCPUIDs(%q) = %v, want error", tc.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("sysfsOnlineCPUIDs(%q) unexpected error: %v", tc.input, err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("sysfsOnlineCPUIDs(%q) = %v, want %v", tc.input, got, tc.want)
			}
		})
	}
}
