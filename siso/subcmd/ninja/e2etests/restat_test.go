// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package e2etests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/build/ninjabuild"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/reapitest"
)

// Test restat=1 behavior.
// It will skip following steps if mtime is not updated.
// https://ninja-build.org/manual.html#:~:text=appears%20in%20commands.-,restat,-if%20present%2C%20causes
//
// restat
//
//	if present, causes Ninja to re-stat the command’s outputs after
//	execution of the command. Each output whose modification time the
//	command did not change will be treated as though it had never
//	needed to be built. This may cause the output’s reverse
//	dependencies to be removed from the list of pending build
//	actions.
func TestBuild_Restat(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	ctx := t.Context()
	dir := tempDir(t)

	exists := func(fname string) error {
		_, err := os.Stat(filepath.Join(dir, "out/siso", fname))
		return err
	}

	hashfsOpts := hashfs.Option{
		StateFile: ".siso_fs_state",
	}

	func() {
		t.Logf("first build")
		setupFiles(t, dir, t.Name(), nil)
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfsOpts)
		defer cleanup()

		_, err := ninjabuild.Run(ctx, graph, opt, []string{"all"}, ninjabuild.RunNinjaOpts{})
		if err != nil {
			t.Fatal(err)
		}
		if err := exists("foo.out"); err != nil {
			t.Errorf("foo.out doesn't exist: %v", err)
		}
		if err := exists("bar.out"); err != nil {
			t.Errorf("bar.out doesn't exist: %v", err)
		}
	}()

	func() {
		t.Logf("second build. touch base/foo.in, expect only foo.out is built")
		touchFile(t, dir, "base/foo.in")
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfsOpts)
		defer cleanup()
		var metricsBuffer syncBuffer
		opt.MetricsJSONWriter = &metricsBuffer

		stat, err := ninjabuild.Run(ctx, graph, opt, []string{"all"}, ninjabuild.RunNinjaOpts{})
		if err != nil {
			t.Fatal(err)
		}
		if stat.Skipped != 2 { // all(phony) and bar.out
			t.Errorf("Skipped=%d; want 2", stat.Skipped)
		}
		dec := json.NewDecoder(bytes.NewReader(metricsBuffer.buf.Bytes()))
		for dec.More() {
			var m build.StepMetric
			err := dec.Decode(&m)
			if err != nil {
				t.Errorf("decode %v", err)
			}
			if m.StepID == "" {
				continue
			}
			switch filepath.Base(m.Output()) {
			case "foo.out":
				if m.Err {
					t.Errorf("%s err=%t; want false", m.Output(), m.Err)
				}
			default:
				t.Errorf("unexpected output %q: %#v", m.Output(), m)
			}
		}
	}()

	func() {
		t.Logf("third build, update base/foo.in")
		modifyFile(t, dir, "base/foo.in", func(buf []byte) []byte {
			return append(buf, []byte(" modified")...)
		})
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfsOpts)
		defer cleanup()
		var metricsBuffer syncBuffer
		opt.MetricsJSONWriter = &metricsBuffer

		stat, err := ninjabuild.Run(ctx, graph, opt, []string{"all"}, ninjabuild.RunNinjaOpts{})
		if err != nil {
			t.Fatal(err)
		}
		if stat.Skipped != 1 { // all(phony)
			t.Errorf("Skipped=%d; want 1", stat.Skipped)
			for _, fname := range []string{
				"base/foo.in",
				"base/bar.in",
				"out/siso/foo.out",
				"out/siso/bar.out",
			} {
				fi, err := opt.HashFS.Stat(ctx, dir, path.New(fname))
				if err != nil {
					t.Logf("%s: err=%v", fname, err)
				} else {
					t.Logf("%s: %s", fname, fi.ModTime())
				}
			}
		}
		dec := json.NewDecoder(bytes.NewReader(metricsBuffer.buf.Bytes()))
		for dec.More() {
			var m build.StepMetric
			err := dec.Decode(&m)
			if err != nil {
				t.Errorf("decode %v", err)
			}
			if m.StepID == "" {
				continue
			}
			switch filepath.Base(m.Output()) {
			case "foo.out", "bar.out":
				if m.Err {
					t.Errorf("%s err=%t; want false", m.Output(), m.Err)
				}
			default:
				t.Errorf("unexpected output %q", m.Output())
			}
		}
	}()
}

func TestBuild_Restat_Nsjail(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	skipUnlessNsjailUsable(t)
	ctx := t.Context()
	dir := tempDir(t)

	// allow python3 on luci builder.
	if _, err := os.Stat("/b/s/w/ir"); err == nil {
		// /b/s/w/ir/cipd_bin_packages/cpython3/bin/python3
		t.Setenv("SISO_NSJAIL_PUBLIC_DIRS", "/b/s/w/ir")
	}

	exists := func(fname string) error {
		_, err := os.Stat(filepath.Join(dir, "out/siso", fname))
		return err
	}

	hashfsOpts := hashfs.Option{
		StateFile: ".siso_fs_state",
	}

	func() {
		t.Logf("first build")
		setupFiles(t, dir, t.Name(), nil)
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfsOpts)
		defer cleanup()

		_, err := ninjabuild.Run(ctx, graph, opt, []string{"all"}, ninjabuild.RunNinjaOpts{})
		if err != nil {
			t.Fatal(err)
		}
		if err := exists("foo.out"); err != nil {
			t.Errorf("foo.out doesn't exist: %v", err)
		}
		if err := exists("bar.out"); err != nil {
			t.Errorf("bar.out doesn't exist: %v", err)
		}
	}()

	func() {
		t.Logf("second build. touch base/foo.in, expect only foo.out is built")
		touchFile(t, dir, "base/foo.in")
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfsOpts)
		defer cleanup()
		var metricsBuffer syncBuffer
		opt.MetricsJSONWriter = &metricsBuffer

		stat, err := ninjabuild.Run(ctx, graph, opt, []string{"all"}, ninjabuild.RunNinjaOpts{})
		if err != nil {
			t.Fatal(err)
		}
		if stat.Skipped != 2 { // all(phony) and bar.out
			t.Errorf("Skipped=%d; want 2", stat.Skipped)
		}
		dec := json.NewDecoder(bytes.NewReader(metricsBuffer.buf.Bytes()))
		for dec.More() {
			var m build.StepMetric
			err := dec.Decode(&m)
			if err != nil {
				t.Errorf("decode %v", err)
			}
			if m.StepID == "" {
				continue
			}
			switch filepath.Base(m.Output()) {
			case "foo.out":
				if m.Err {
					t.Errorf("%s err=%t; want false", m.Output(), m.Err)
				}
			default:
				t.Errorf("unexpected output %q: %#v", m.Output(), m)
			}
		}
	}()

	func() {
		t.Logf("third build, update base/foo.in")
		modifyFile(t, dir, "base/foo.in", func(buf []byte) []byte {
			return append(buf, []byte(" modified")...)
		})
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfsOpts)
		defer cleanup()
		var metricsBuffer syncBuffer
		opt.MetricsJSONWriter = &metricsBuffer

		stat, err := ninjabuild.Run(ctx, graph, opt, []string{"all"}, ninjabuild.RunNinjaOpts{})
		if err != nil {
			t.Fatal(err)
		}
		if stat.Skipped != 1 { // all(phony)
			t.Errorf("Skipped=%d; want 1", stat.Skipped)
			for _, fname := range []string{
				"base/foo.in",
				"base/bar.in",
				"out/siso/foo.out",
				"out/siso/bar.out",
			} {
				fi, err := opt.HashFS.Stat(ctx, dir, path.New(fname))
				if err != nil {
					t.Logf("%s: err=%v", fname, err)
				} else {
					t.Logf("%s: %s", fname, fi.ModTime())
				}
			}
		}
		dec := json.NewDecoder(bytes.NewReader(metricsBuffer.buf.Bytes()))
		for dec.More() {
			var m build.StepMetric
			err := dec.Decode(&m)
			if err != nil {
				t.Errorf("decode %v", err)
			}
			if m.StepID == "" {
				continue
			}
			switch filepath.Base(m.Output()) {
			case "foo.out", "bar.out":
				if m.Err {
					t.Errorf("%s err=%t; want false", m.Output(), m.Err)
				}
			default:
				t.Errorf("unexpected output %q", m.Output())
			}
		}
	}()
}

func TestBuild_Restat_NsjailRecreateFile(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	skipUnlessNsjailUsable(t)
	ctx := t.Context()
	dir := tempDir(t)

	// allow python3 on luci builder.
	if _, err := os.Stat("/b/s/w/ir"); err == nil {
		// /b/s/w/ir/cipd_bin_packages/cpython3/bin/python3
		t.Setenv("SISO_NSJAIL_PUBLIC_DIRS", "/b/s/w/ir")
	}

	exists := func(fname string) error {
		_, err := os.Stat(filepath.Join(dir, "out/siso", fname))
		return err
	}

	hashfsOpts := hashfs.Option{
		StateFile: ".siso_fs_state",
	}

	func() {
		t.Logf("first build")
		setupFiles(t, dir, t.Name(), nil)
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfsOpts)
		defer cleanup()

		_, err := ninjabuild.Run(ctx, graph, opt, []string{"all"}, ninjabuild.RunNinjaOpts{})
		if err != nil {
			t.Fatal(err)
		}
		if err := exists("foo.out"); err != nil {
			t.Errorf("foo.out doesn't exist: %v", err)
		}
		if err := exists("bar.out"); err != nil {
			t.Errorf("bar.out doesn't exist: %v", err)
		}
	}()

	func() {
		t.Logf("second build. touch base/foo.in, expect only foo.out is built")
		touchFile(t, dir, "base/foo.in")
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfsOpts)
		defer cleanup()
		var metricsBuffer syncBuffer
		opt.MetricsJSONWriter = &metricsBuffer

		stat, err := ninjabuild.Run(ctx, graph, opt, []string{"all"}, ninjabuild.RunNinjaOpts{})
		if err != nil {
			t.Fatal(err)
		}
		if stat.Skipped != 2 { // all(phony) and bar.out
			t.Errorf("Skipped=%d; want 2", stat.Skipped)
		}
		dec := json.NewDecoder(bytes.NewReader(metricsBuffer.buf.Bytes()))
		for dec.More() {
			var m build.StepMetric
			err := dec.Decode(&m)
			if err != nil {
				t.Errorf("decode %v", err)
			}
			if m.StepID == "" {
				continue
			}
			switch filepath.Base(m.Output()) {
			case "foo.out":
				if m.Err {
					t.Errorf("%s err=%t; want false", m.Output(), m.Err)
				}
			default:
				t.Errorf("unexpected output %q: %#v", m.Output(), m)
			}
		}
	}()

	func() {
		t.Logf("third build, update base/foo.in")
		modifyFile(t, dir, "base/foo.in", func(buf []byte) []byte {
			return append(buf, []byte(" modified")...)
		})
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfsOpts)
		defer cleanup()
		var metricsBuffer syncBuffer
		opt.MetricsJSONWriter = &metricsBuffer

		stat, err := ninjabuild.Run(ctx, graph, opt, []string{"all"}, ninjabuild.RunNinjaOpts{})
		if err != nil {
			t.Fatal(err)
		}
		if stat.Skipped != 1 { // all(phony)
			t.Errorf("Skipped=%d; want 1", stat.Skipped)
			for _, fname := range []string{
				"base/foo.in",
				"base/bar.in",
				"out/siso/foo.out",
				"out/siso/bar.out",
			} {
				fi, err := opt.HashFS.Stat(ctx, dir, path.New(fname))
				if err != nil {
					t.Logf("%s: err=%v", fname, err)
				} else {
					t.Logf("%s: %s", fname, fi.ModTime())
				}
			}
		}
		dec := json.NewDecoder(bytes.NewReader(metricsBuffer.buf.Bytes()))
		for dec.More() {
			var m build.StepMetric
			err := dec.Decode(&m)
			if err != nil {
				t.Errorf("decode %v", err)
			}
			if m.StepID == "" {
				continue
			}
			switch filepath.Base(m.Output()) {
			case "foo.out", "bar.out":
				if m.Err {
					t.Errorf("%s err=%t; want false", m.Output(), m.Err)
				}
			default:
				t.Errorf("unexpected output %q", m.Output())
			}
		}
	}()
}

// Test restat=1 behavior when restat_content=true is set
func TestBuild_Restat_RestatContent(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	ctx := t.Context()
	dir := tempDir(t)

	exists := func(fname string) error {
		_, err := os.Stat(filepath.Join(dir, "out/siso", fname))
		return err
	}

	hashfsOpts := hashfs.Option{
		StateFile: ".siso_fs_state",
	}

	func() {
		t.Logf("first build")
		setupFiles(t, dir, t.Name(), nil)
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfsOpts)
		defer cleanup()

		_, err := ninjabuild.Run(ctx, graph, opt, []string{"all"}, ninjabuild.RunNinjaOpts{})
		if err != nil {
			t.Fatal(err)
		}
		if err := exists("foo.out"); err != nil {
			t.Errorf("foo.out doesn't exist: %v", err)
		}
		if err := exists("bar.out"); err != nil {
			t.Errorf("bar.out doesn't exist: %v", err)
		}
	}()

	func() {
		t.Logf("second build. touch base/foo.in, expect only foo.out is built")
		touchFile(t, dir, "base/foo.in")
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfsOpts)
		defer cleanup()
		var metricsBuffer syncBuffer
		opt.MetricsJSONWriter = &metricsBuffer

		stat, err := ninjabuild.Run(ctx, graph, opt, []string{"all"}, ninjabuild.RunNinjaOpts{})
		if err != nil {
			t.Fatal(err)
		}
		if stat.Skipped != 2 { // all(phony) and bar.out
			t.Errorf("Skipped=%d; want 2", stat.Skipped)
		}
		dec := json.NewDecoder(bytes.NewReader(metricsBuffer.buf.Bytes()))
		for dec.More() {
			var m build.StepMetric
			err := dec.Decode(&m)
			if err != nil {
				t.Errorf("decode %v", err)
			}
			if m.StepID == "" {
				continue
			}
			switch filepath.Base(m.Output()) {
			case "foo.out":
				if m.Err {
					t.Errorf("%s err=%t; want false", m.Output(), m.Err)
				}
			default:
				t.Errorf("unexpected output %q: %#v", m.Output(), m)
			}
		}
	}()

	func() {
		t.Logf("third build, update base/foo.in")
		modifyFile(t, dir, "base/foo.in", func(buf []byte) []byte {
			return append(buf, []byte(" modified")...)
		})
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfsOpts)
		defer cleanup()
		var metricsBuffer syncBuffer
		opt.MetricsJSONWriter = &metricsBuffer

		stat, err := ninjabuild.Run(ctx, graph, opt, []string{"all"}, ninjabuild.RunNinjaOpts{})
		if err != nil {
			t.Fatal(err)
		}
		if stat.Skipped != 1 { // all(phony)
			t.Errorf("Skipped=%d; want 1", stat.Skipped)
			for _, fname := range []string{
				"base/foo.in",
				"base/bar.in",
				"out/siso/foo.out",
				"out/siso/bar.out",
			} {
				fi, err := opt.HashFS.Stat(ctx, dir, path.New(fname))
				if err != nil {
					t.Logf("%s: err=%v", fname, err)
				} else {
					t.Logf("%s: mod=%s updated=%s", fname, fi.ModTime(), fi.UpdatedTime())
				}
			}
		}
		dec := json.NewDecoder(bytes.NewReader(metricsBuffer.buf.Bytes()))
		for dec.More() {
			var m build.StepMetric
			err := dec.Decode(&m)
			if err != nil {
				t.Errorf("decode %v", err)
			}
			if m.StepID == "" {
				continue
			}
			switch filepath.Base(m.Output()) {
			case "foo.out", "bar.out":
				if m.Err {
					t.Errorf("%s err=%t; want false", m.Output(), m.Err)
				}
			default:
				t.Errorf("unexpected output %q", m.Output())
			}
		}
	}()
}

// Test restat and restat_content without Ninja restat=1: unchanged local
// outputs keep their old ModTime to skip dependents, while UpdatedTime keeps
// subsequent confirm no-op builds clean (crbug.com/596748762).
func TestBuild_Restat_NoNinjaRestat(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	ctx := t.Context()
	testDataName := t.Name()

	build.SetExperimentForTest("")
	t.Cleanup(func() { build.SetExperimentForTest("") })

	for _, target := range []string{
		"starlark_restat_content",
		"ninja_restat_content",
		"starlark_restat",
	} {
		t.Run(target, func(t *testing.T) {
			dir := tempDir(t)
			fooOut := target + "_foo.out"
			barOut := target + "_bar.out"

			hashfsOpts := hashfs.Option{
				StateFile: ".siso_fs_state",
			}
			runNinja := func(t *testing.T) (build.Stats, []string) {
				t.Helper()
				opt, graph, cleanup := setupBuild(ctx, t, dir, hashfsOpts)
				defer cleanup()
				var metricsBuffer syncBuffer
				opt.MetricsJSONWriter = &metricsBuffer

				stat, err := ninjabuild.Run(ctx, graph, opt, []string{target}, ninjabuild.RunNinjaOpts{})
				if err != nil {
					t.Fatal(err)
				}
				var outs []string
				dec := json.NewDecoder(bytes.NewReader(metricsBuffer.buf.Bytes()))
				for dec.More() {
					var m build.StepMetric
					if err := dec.Decode(&m); err != nil {
						t.Errorf("decode %v", err)
					}
					if m.StepID == "" {
						continue
					}
					if m.Err {
						t.Errorf("%s err=%t; want false", m.Output(), m.Err)
					}
					outs = append(outs, filepath.Base(m.Output()))
				}
				sort.Strings(outs)
				return stat, outs
			}

			setupFiles(t, dir, testDataName, nil)

			t.Logf("first build")
			_, outs := runNinja(t)
			if want := []string{barOut, fooOut}; !slices.Equal(outs, want) {
				t.Fatalf("first build ran %q; want %q", outs, want)
			}

			t.Logf("second build: touch base/foo.in, expect only %s to run", fooOut)
			touchFile(t, dir, "base/foo.in")
			stat, outs := runNinja(t)
			if stat.Skipped != 2 { // phony target and barOut
				t.Errorf("second build Skipped=%d; want 2", stat.Skipped)
			}
			if want := []string{fooOut}; !slices.Equal(outs, want) {
				t.Errorf("second build ran %q; want %q", outs, want)
			}

			t.Logf("third build: confirm no-op after unchanged output")
			stat, outs = runNinja(t)
			if stat.Skipped != 3 { // phony target, fooOut, and barOut
				t.Errorf("no-op build Skipped=%d; want 3", stat.Skipped)
			}
			if len(outs) != 0 {
				t.Errorf("no-op build ran %q; want none", outs)
			}

			t.Logf("fourth build: modify base/foo.in, expect both %s and %s to run", fooOut, barOut)
			modifyFile(t, dir, "base/foo.in", func(buf []byte) []byte {
				return append(buf, []byte(" modified")...)
			})
			stat, outs = runNinja(t)
			if stat.Skipped != 1 { // phony target
				t.Errorf("fourth build Skipped=%d; want 1", stat.Skipped)
			}
			if want := []string{barOut, fooOut}; !slices.Equal(outs, want) {
				t.Errorf("fourth build ran %q; want %q", outs, want)
			}

			t.Logf("fifth build: confirm no-op after modified output")
			stat, outs = runNinja(t)
			if stat.Skipped != 3 {
				t.Errorf("fifth build Skipped=%d; want 3", stat.Skipped)
			}
			if len(outs) != 0 {
				t.Errorf("fifth build ran %q; want none", outs)
			}
		})
	}
}

// Test the auto-restat-content experiment: restat=1 is treated as
// restat_content for both remote and local outputs, unless
// restat_content=false is set explicitly.
func TestBuild_Restat_AutoRestatContent(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	ctx := t.Context()
	dir := tempDir(t)

	// fakere emulates tools/action.py: writes the concatenated inputs
	// to --output.
	fakere := &reapitest.Fake{
		ExecuteFunc: func(fakere *reapitest.Fake, action *rpb.Action) (*rpb.ActionResult, error) {
			cmd := &rpb.Command{}
			err := fakere.FetchProto(ctx, action.CommandDigest, cmd)
			if err != nil {
				return nil, err
			}
			tree := reapitest.InputTree{CAS: fakere.CAS, Root: action.InputRootDigest}
			var output string
			var data []byte
			for _, arg := range cmd.Arguments[2:] {
				if out, ok := strings.CutPrefix(arg, "--output="); ok {
					output = out
					continue
				}
				fn, err := tree.LookupFileNode(ctx, filepath.ToSlash(filepath.Join(cmd.WorkingDirectory, arg)))
				if err != nil {
					return nil, err
				}
				if fn.Digest.SizeBytes == 0 {
					continue
				}
				buf, err := fakere.Fetch(ctx, fn.Digest)
				if err != nil {
					return nil, err
				}
				data = append(data, buf...)
			}
			d, err := fakere.Put(ctx, data)
			if err != nil {
				return nil, err
			}
			return &rpb.ActionResult{
				OutputFiles: []*rpb.OutputFile{
					{
						Path:   output,
						Digest: d,
					},
				},
			}, nil
		},
	}

	var ds build.DataSource
	defer func() {
		err := ds.Close(ctx)
		if err != nil {
			t.Error(err)
		}
	}()
	ds.Client = reapitest.New(ctx, t, fakere)
	ds.Cache = ds.Client.CacheStore()

	runNinja := func(t *testing.T) (build.Stats, []string) {
		t.Helper()
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfs.Option{
			StateFile:   ".siso_fs_state",
			DataSource:  ds,
			OutputLocal: func(context.Context, string) bool { return true },
		})
		defer cleanup()
		opt.REAPIClient = ds.Client
		var metricsBuffer syncBuffer
		opt.MetricsJSONWriter = &metricsBuffer

		stats, err := ninjabuild.Run(ctx, graph, opt, []string{"all"}, ninjabuild.RunNinjaOpts{})
		if err != nil {
			t.Fatal(err)
		}
		var outs []string
		dec := json.NewDecoder(bytes.NewReader(metricsBuffer.buf.Bytes()))
		for dec.More() {
			var m build.StepMetric
			err := dec.Decode(&m)
			if err != nil {
				t.Errorf("decode %v", err)
			}
			if m.StepID == "" {
				continue
			}
			if m.Err {
				t.Errorf("%s err=%t; want false", m.Output(), m.Err)
			}
			outs = append(outs, filepath.Base(m.Output()))
		}
		sort.Strings(outs)
		return stats, outs
	}

	t.Cleanup(func() { build.SetExperimentForTest("") })

	setupFiles(t, dir, t.Name(), nil)
	t.Logf("-- first build")
	stats, outs := runNinja(t)
	if want := []string{"bar.out", "baz.out", "foo.out", "qux.out"}; !slices.Equal(outs, want) {
		t.Errorf("first build ran %q; want %q", outs, want)
	}
	if stats.Remote+stats.CacheHit != 4 {
		t.Errorf("remote=%d cache_hit=%d; want 4 remote steps", stats.Remote, stats.CacheHit)
	}

	t.Logf("-- experiment off: touch base/foo.in and base/baz.in, expect all steps to run")
	touchFile(t, dir, "base/foo.in")
	touchFile(t, dir, "base/baz.in")
	_, outs = runNinja(t)
	if want := []string{"bar.out", "baz.out", "foo.out", "qux.out"}; !slices.Equal(outs, want) {
		t.Errorf("experiment off: ran %q; want %q", outs, want)
	}

	build.SetExperimentForTest("auto-restat-content")
	t.Logf("-- experiment on: touch base/foo.in and base/baz.in, expect bar.out to be skipped")
	touchFile(t, dir, "base/foo.in")
	touchFile(t, dir, "base/baz.in")
	stats, outs = runNinja(t)
	// baz.out sets restat_content = false, so qux.out still runs.
	if want := []string{"baz.out", "foo.out", "qux.out"}; !slices.Equal(outs, want) {
		t.Errorf("experiment on: ran %q; want %q", outs, want)
	}
	if stats.Skipped != 2 { // all(phony) and bar.out
		t.Errorf("Skipped=%d; want 2", stats.Skipped)
	}

	t.Logf("-- experiment on: modify base/foo.in, expect foo.out and bar.out to run")
	modifyFile(t, dir, "base/foo.in", func(buf []byte) []byte {
		return append(buf, []byte(" modified")...)
	})
	_, outs = runNinja(t)
	if want := []string{"bar.out", "foo.out"}; !slices.Equal(outs, want) {
		t.Errorf("experiment on, modified: ran %q; want %q", outs, want)
	}
}

// TestBuild_Restat_LocalRestatContent_BwoB verifies that when a previous BwoB
// remote build left outputs absent from local disk, a subsequent local run
// (such as a winning local racer or local fallback) that rewrites identical
// content with a fresh mtime still skips downstream steps under
// auto-restat-content, restores disk mtime, and keeps the next build a no-op.
func TestBuild_Restat_LocalRestatContent_BwoB(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	ctx := t.Context()
	dir := tempDir(t)

	fakere := &reapitest.Fake{
		ExecuteFunc: func(fakere *reapitest.Fake, action *rpb.Action) (*rpb.ActionResult, error) {
			cmd := &rpb.Command{}
			if err := fakere.FetchProto(ctx, action.CommandDigest, cmd); err != nil {
				return nil, err
			}
			tree := reapitest.InputTree{CAS: fakere.CAS, Root: action.InputRootDigest}
			var output string
			var data []byte
			for _, arg := range cmd.Arguments[2:] {
				if out, ok := strings.CutPrefix(arg, "--output="); ok {
					output = out
					continue
				}
				fn, err := tree.LookupFileNode(ctx, filepath.ToSlash(filepath.Join(cmd.WorkingDirectory, arg)))
				if err != nil {
					return nil, err
				}
				if fn.Digest.SizeBytes == 0 {
					continue
				}
				buf, err := fakere.Fetch(ctx, fn.Digest)
				if err != nil {
					return nil, err
				}
				data = append(data, buf...)
			}
			d, err := fakere.Put(ctx, data)
			if err != nil {
				return nil, err
			}
			return &rpb.ActionResult{
				OutputFiles: []*rpb.OutputFile{{Path: output, Digest: d}},
			}, nil
		},
	}

	var ds build.DataSource
	defer func() {
		if err := ds.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	ds.Client = reapitest.New(ctx, t, fakere)
	ds.Cache = ds.Client.CacheStore()

	runNinja := func(t *testing.T, reExec bool) (build.Stats, []string) {
		t.Helper()
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfs.Option{
			StateFile:   ".siso_fs_state",
			DataSource:  ds,
			OutputLocal: func(context.Context, string) bool { return false },
		})
		defer cleanup()
		if reExec {
			opt.REAPIClient = ds.Client
		}
		var metricsBuffer syncBuffer
		opt.MetricsJSONWriter = &metricsBuffer

		stats, err := ninjabuild.Run(ctx, graph, opt, []string{"all"}, ninjabuild.RunNinjaOpts{})
		if err != nil {
			t.Fatal(err)
		}
		var outs []string
		dec := json.NewDecoder(bytes.NewReader(metricsBuffer.buf.Bytes()))
		for dec.More() {
			var m build.StepMetric
			if err := dec.Decode(&m); err != nil {
				t.Errorf("decode %v", err)
			}
			if m.StepID == "" {
				continue
			}
			if m.Err {
				t.Errorf("%s err=%t; want false", m.Output(), m.Err)
			}
			outs = append(outs, filepath.Base(m.Output()))
		}
		sort.Strings(outs)
		return stats, outs
	}

	t.Cleanup(func() { build.SetExperimentForTest("") })
	build.SetExperimentForTest("auto-restat-content")

	setupFiles(t, dir, "TestBuild_Restat_AutoRestatContent", nil)
	t.Logf("-- first build: remote BwoB (outputs absent from local disk)")
	stats, outs := runNinja(t, true)
	if want := []string{"bar.out", "baz.out", "foo.out", "qux.out"}; !slices.Equal(outs, want) {
		t.Fatalf("first build ran %q; want %q", outs, want)
	}
	if stats.Remote+stats.CacheHit != 4 {
		t.Fatalf("remote=%d cache_hit=%d; want 4 remote steps", stats.Remote, stats.CacheHit)
	}
	if _, err := os.Stat(filepath.Join(dir, "out/siso/foo.out")); !os.IsNotExist(err) {
		t.Fatalf("foo.out exists on disk after BwoB build; err=%v", err)
	}

	st, err := hashfs.Load(ctx, hashfs.Option{StateFile: filepath.Join(dir, "out/siso/.siso_fs_state")})
	if err != nil {
		t.Fatal(err)
	}
	fooPath := filepath.ToSlash(filepath.Join(dir, "out/siso/foo.out"))
	build1FooMtime := hashfs.StateMap(digest.SHA256, st)[fooPath].GetId().GetModTime()

	t.Logf("-- second build: local execution rewrites absent foo.out and baz.out with same content")
	touchFile(t, dir, "base/foo.in")
	touchFile(t, dir, "base/baz.in")
	stats, outs = runNinja(t, false)
	// foo.out matches pre-output content -> bar.out is skipped.
	// baz.out opts out with restat_content = false -> qux.out runs.
	if want := []string{"baz.out", "foo.out", "qux.out"}; !slices.Equal(outs, want) {
		t.Errorf("second build ran %q; want %q", outs, want)
	}
	if stats.Local != 3 {
		t.Errorf("second build local=%d; want 3", stats.Local)
	}
	lfi, err := os.Lstat(filepath.Join(dir, "out/siso/foo.out"))
	if err != nil {
		t.Fatal(err)
	}
	if got := lfi.ModTime().UnixNano(); got != build1FooMtime {
		t.Errorf("foo.out disk mtime=%d; want %d (restored to build 1 mtime)", got, build1FooMtime)
	}

	t.Logf("-- third build: confirm no-op after state reload")
	stats, outs = runNinja(t, false)
	if len(outs) != 0 || stats.Local != 0 || stats.Remote != 0 {
		t.Errorf("third build ran %q (local=%d remote=%d); want 0 steps", outs, stats.Local, stats.Remote)
	}
}

// Test the cutoff-content experiment: dependents of a step (with or without
// restat) whose remote outputs didn't change are not rerun, unless the step
// sets restat_content = false or all its outputs are empty.
func TestBuild_CutoffContent(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	ctx := t.Context()
	dir := tempDir(t)

	fakere := newConcatFake(ctx)

	var ds build.DataSource
	defer func() {
		err := ds.Close(ctx)
		if err != nil {
			t.Error(err)
		}
	}()
	ds.Client = reapitest.New(ctx, t, fakere)
	ds.Cache = ds.Client.CacheStore()

	runNinja := func(t *testing.T) []string {
		t.Helper()
		return runRemoteBuild(ctx, t, dir, ds)
	}

	t.Cleanup(func() { build.SetExperimentForTest("") })

	setupFiles(t, dir, t.Name(), nil)
	t.Logf("-- first build")
	outs := runNinja(t)
	if want := []string{"bar.out", "baz.out", "foo.out", "qux.out", "stamp.out", "stamped.out"}; !slices.Equal(outs, want) {
		t.Errorf("first build ran %q; want %q", outs, want)
	}

	t.Logf("-- experiment off: touch base/foo.in and base/baz.in, expect all their dependents to run")
	touchFile(t, dir, "base/foo.in")
	touchFile(t, dir, "base/baz.in")
	outs = runNinja(t)
	if want := []string{"bar.out", "baz.out", "foo.out", "qux.out", "stamped.out"}; !slices.Equal(outs, want) {
		t.Errorf("experiment off: ran %q; want %q", outs, want)
	}

	build.SetExperimentForTest("cutoff-content")
	t.Logf("-- experiment on: touch base/foo.in and base/baz.in, expect bar.out to be skipped")
	touchFile(t, dir, "base/foo.in")
	touchFile(t, dir, "base/baz.in")
	outs = runNinja(t)
	// baz.out sets restat_content = false, so qux.out still runs.
	if want := []string{"baz.out", "foo.out", "qux.out", "stamped.out"}; !slices.Equal(outs, want) {
		t.Errorf("experiment on: ran %q; want %q", outs, want)
	}

	t.Logf("-- experiment on: no-op build")
	outs = runNinja(t)
	if len(outs) > 0 {
		t.Errorf("experiment on, no-op: ran %q; want nothing", outs)
	}

	t.Logf("-- experiment on: touch base/stamp.in, expect the empty stamp.out not to be cut off")
	touchFile(t, dir, "base/stamp.in")
	outs = runNinja(t)
	if want := []string{"stamp.out", "stamped.out"}; !slices.Equal(outs, want) {
		t.Errorf("experiment on, stamp: ran %q; want %q", outs, want)
	}

	t.Logf("-- experiment on: modify base/foo.in, expect foo.out and its dependents to run")
	modifyFile(t, dir, "base/foo.in", func(buf []byte) []byte {
		return append(buf, []byte(" modified")...)
	})
	outs = runNinja(t)
	if want := []string{"bar.out", "foo.out", "stamped.out"}; !slices.Equal(outs, want) {
		t.Errorf("experiment on, modified: ran %q; want %q", outs, want)
	}
}

// newConcatFake returns a fake remote executor that emulates
// tools/action.py: it writes the concatenated inputs to --output.
func newConcatFake(ctx context.Context) *reapitest.Fake {
	return &reapitest.Fake{
		ExecuteFunc: func(fakere *reapitest.Fake, action *rpb.Action) (*rpb.ActionResult, error) {
			cmd := &rpb.Command{}
			err := fakere.FetchProto(ctx, action.CommandDigest, cmd)
			if err != nil {
				return nil, err
			}
			tree := reapitest.InputTree{CAS: fakere.CAS, Root: action.InputRootDigest}
			var output string
			var data []byte
			for _, arg := range cmd.Arguments[2:] {
				if out, ok := strings.CutPrefix(arg, "--output="); ok {
					output = out
					continue
				}
				fn, err := tree.LookupFileNode(ctx, filepath.ToSlash(filepath.Join(cmd.WorkingDirectory, arg)))
				if err != nil {
					return nil, err
				}
				if fn.Digest.SizeBytes == 0 {
					continue
				}
				buf, err := fakere.Fetch(ctx, fn.Digest)
				if err != nil {
					return nil, err
				}
				data = append(data, buf...)
			}
			d, err := fakere.Put(ctx, data)
			if err != nil {
				return nil, err
			}
			return &rpb.ActionResult{
				OutputFiles: []*rpb.OutputFile{
					{
						Path:   output,
						Digest: d,
					},
				},
			}, nil
		},
	}
}

// runRemoteBuild builds "all" in dir and returns the base names of the
// outputs of the steps that ran, sorted. Every step must run remotely.
func runRemoteBuild(ctx context.Context, t *testing.T, dir string, ds build.DataSource) []string {
	t.Helper()
	opt, graph, cleanup := setupBuild(ctx, t, dir, hashfs.Option{
		StateFile:   ".siso_fs_state",
		DataSource:  ds,
		OutputLocal: func(context.Context, string) bool { return true },
	})
	defer cleanup()
	opt.REAPIClient = ds.Client
	var metricsBuffer syncBuffer
	opt.MetricsJSONWriter = &metricsBuffer

	_, err := ninjabuild.Run(ctx, graph, opt, []string{"all"}, ninjabuild.RunNinjaOpts{})
	if err != nil {
		t.Fatal(err)
	}
	var outs []string
	dec := json.NewDecoder(bytes.NewReader(metricsBuffer.buf.Bytes()))
	for dec.More() {
		var m build.StepMetric
		err := dec.Decode(&m)
		if err != nil {
			t.Errorf("decode %v", err)
		}
		if m.StepID == "" {
			continue
		}
		if m.Err {
			t.Errorf("%s err=%t; want false", m.Output(), m.Err)
		}
		if m.IsLocal {
			t.Errorf("%s ran locally; want remote", m.Output())
		}
		outs = append(outs, filepath.Base(m.Output()))
	}
	sort.Strings(outs)
	return outs
}

// TestBuild_CutoffContent_Depfile checks a step whose depfile changes but
// whose output doesn't: its dependents are cut off, and its new deps count.
func TestBuild_CutoffContent_Depfile(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	ctx := t.Context()
	dir := tempDir(t)

	// fakere emulates tools/cc.py and tools/action.py.
	fakere := &reapitest.Fake{
		ExecuteFunc: func(fakere *reapitest.Fake, action *rpb.Action) (*rpb.ActionResult, error) {
			cmd := &rpb.Command{}
			err := fakere.FetchProto(ctx, action.CommandDigest, cmd)
			if err != nil {
				return nil, err
			}
			tree := reapitest.InputTree{CAS: fakere.CAS, Root: action.InputRootDigest}
			readInput := func(name string) ([]byte, error) {
				fn, err := tree.LookupFileNode(ctx, filepath.ToSlash(filepath.Join(cmd.WorkingDirectory, name)))
				if err != nil {
					return nil, err
				}
				if fn.Digest.SizeBytes == 0 {
					return nil, nil
				}
				return fakere.Fetch(ctx, fn.Digest)
			}
			result := &rpb.ActionResult{}
			addOutput := func(name string, data []byte) error {
				d, err := fakere.Put(ctx, data)
				if err != nil {
					return err
				}
				result.OutputFiles = append(result.OutputFiles, &rpb.OutputFile{Path: name, Digest: d})
				return nil
			}
			args := cmd.Arguments
			switch args[1] {
			case "../../tools/cc.py":
				// python3 ../../tools/cc.py -o OUT -MF DEPFILE -c SRC
				out, depfile, src := args[3], args[5], args[7]
				buf, err := readInput(src)
				if err != nil {
					return nil, err
				}
				var obj []byte
				deps := []string{src}
				for _, line := range strings.SplitAfter(string(buf), "\n") {
					if header, ok := strings.CutPrefix(line, `#include "`); ok {
						deps = append(deps, "../../base/"+strings.TrimSuffix(strings.TrimSpace(header), `"`))
						continue
					}
					obj = append(obj, line...)
				}
				err = errors.Join(
					addOutput(out, obj),
					addOutput(depfile, fmt.Appendf(nil, "%s: %s\n", out, strings.Join(deps, " "))))
				return result, err
			case "../../tools/action.py":
				var output string
				var data []byte
				for _, arg := range args[2:] {
					if out, ok := strings.CutPrefix(arg, "--output="); ok {
						output = out
						continue
					}
					buf, err := readInput(arg)
					if err != nil {
						return nil, err
					}
					data = append(data, buf...)
				}
				return result, addOutput(output, data)
			}
			return nil, fmt.Errorf("unknown command line: %q", args)
		},
	}

	var ds build.DataSource
	defer func() {
		err := ds.Close(ctx)
		if err != nil {
			t.Error(err)
		}
	}()
	ds.Client = reapitest.New(ctx, t, fakere)
	ds.Cache = ds.Client.CacheStore()

	checkDeps := func(t *testing.T, want []string) {
		t.Helper()
		depsLog, err := ninjabuild.NewDepsLog(ctx, filepath.Join(dir, "out/siso/.siso_deps"))
		if err != nil {
			t.Fatal(err)
		}
		defer depsLog.Close()
		got, _, err := depsLog.RetrievePaths(ctx, "foo.o")
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("deps of foo.o = %q, %v; want %q", got, err, want)
		}
	}

	build.SetExperimentForTest("cutoff-content")
	t.Cleanup(func() { build.SetExperimentForTest("") })

	setupFiles(t, dir, t.Name(), nil)
	t.Logf("-- first build")
	outs := runRemoteBuild(ctx, t, dir, ds)
	if want := []string{"foo.o", "foo.out"}; !slices.Equal(outs, want) {
		t.Errorf("first build ran %q; want %q", outs, want)
	}
	checkDeps(t, []string{"../../base/foo.c", "../../base/a.h"})

	t.Logf("-- include b.h in base/foo.c, expect foo.o to run and foo.out to be cut off")
	modifyFile(t, dir, "base/foo.c", func(buf []byte) []byte {
		return append([]byte(`#include "b.h"`+"\n"), buf...)
	})
	outs = runRemoteBuild(ctx, t, dir, ds)
	if want := []string{"foo.o"}; !slices.Equal(outs, want) {
		t.Errorf("include b.h: ran %q; want %q", outs, want)
	}
	checkDeps(t, []string{"../../base/foo.c", "../../base/b.h", "../../base/a.h"})

	t.Logf("-- modify base/b.h, expect foo.o to run")
	modifyFile(t, dir, "base/b.h", func(buf []byte) []byte {
		return append(buf, []byte("// modified\n")...)
	})
	outs = runRemoteBuild(ctx, t, dir, ds)
	if want := []string{"foo.o"}; !slices.Equal(outs, want) {
		t.Errorf("modify b.h: ran %q; want %q", outs, want)
	}

	t.Logf("-- no-op build")
	outs = runRemoteBuild(ctx, t, dir, ds)
	if len(outs) > 0 {
		t.Errorf("no-op: ran %q; want nothing", outs)
	}
}

// TestBuild_CutoffContent_IndirectInputs checks that a step reruns when one
// of its indirect inputs changed, even if a step between them was cut off:
// a.out reads c.out through indirect_inputs, and b.out depends on c.out
// without changing with it.
func TestBuild_CutoffContent_IndirectInputs(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	ctx := t.Context()
	dir := tempDir(t)

	var ds build.DataSource
	defer func() {
		err := ds.Close(ctx)
		if err != nil {
			t.Error(err)
		}
	}()
	ds.Client = reapitest.New(ctx, t, newConcatFake(ctx))
	ds.Cache = ds.Client.CacheStore()

	runNinja := func(t *testing.T) []string {
		t.Helper()
		return runRemoteBuild(ctx, t, dir, ds)
	}

	t.Cleanup(func() { build.SetExperimentForTest("") })
	build.SetExperimentForTest("cutoff-content")

	setupFiles(t, dir, t.Name(), nil)
	t.Logf("-- first build")
	outs := runNinja(t)
	if want := []string{"a.out", "b.out", "c.out", "d.out"}; !slices.Equal(outs, want) {
		t.Errorf("first build ran %q; want %q", outs, want)
	}

	t.Logf("-- modify base/d.in, expect b.out to be cut off and a.out to run")
	modifyFile(t, dir, "base/d.in", func(buf []byte) []byte {
		return append(buf, []byte(" modified")...)
	})
	outs = runNinja(t)
	if want := []string{"a.out", "b.out", "c.out", "d.out"}; !slices.Equal(outs, want) {
		t.Errorf("modified: ran %q; want %q", outs, want)
	}

	t.Logf("-- no-op build")
	outs = runNinja(t)
	if len(outs) > 0 {
		t.Errorf("no-op: ran %q; want nothing", outs)
	}

	t.Logf("-- touch base/d.in, expect d.out to be cut off")
	touchFile(t, dir, "base/d.in")
	outs = runNinja(t)
	if want := []string{"d.out"}; !slices.Equal(outs, want) {
		t.Errorf("touched: ran %q; want %q", outs, want)
	}
}

// Test restat=1 behavior for multiple output.
// some output may keep mtime, but some output was updated.
func TestBuild_RestatMultiout(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	ctx := t.Context()
	dir := tempDir(t)

	exists := func(fname string) error {
		_, err := os.Stat(filepath.Join(dir, "out/siso", fname))
		return err
	}

	hashfsOpts := hashfs.Option{
		StateFile: ".siso_fs_state",
	}

	func() {
		t.Logf("first build")
		setupFiles(t, dir, t.Name(), nil)
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfsOpts)
		defer cleanup()

		_, err := ninjabuild.Run(ctx, graph, opt, []string{"all"}, ninjabuild.RunNinjaOpts{})
		if err != nil {
			t.Fatal(err)
		}
		if err := exists("foo.out"); err != nil {
			t.Errorf("foo.out doesn't exist: %v", err)
		}
		if err := exists("foo.out2"); err != nil {
			t.Errorf("foo.out2 doesn't exist: %v", err)
		}
		if err := exists("bar.out"); err != nil {
			t.Errorf("bar.out doesn't exist: %v", err)
		}
	}()

	st, err := hashfs.Load(ctx, hashfs.Option{StateFile: filepath.Join(dir, "out/siso/.siso_fs_state")})
	if err != nil {
		t.Fatal(err)
	}
	stmap := hashfs.StateMap(digest.SHA256, st)

	touchFile(t, dir, "base/foo.in")

	func() {
		t.Logf("second build. touch base/foo.in, expect only foo.out2 is updated and bar.out is updated")
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfsOpts)
		defer cleanup()
		stat, err := ninjabuild.Run(ctx, graph, opt, []string{"all"}, ninjabuild.RunNinjaOpts{})
		if err != nil {
			t.Fatal(err)
		}
		if stat.Skipped != 1 { // all(phony)
			t.Errorf("Skipped=%d; want 1", stat.Skipped)
		}
	}()

	nst, err := hashfs.Load(ctx, hashfs.Option{StateFile: filepath.Join(dir, "out/siso/.siso_fs_state")})
	if err != nil {
		t.Fatal(err)
	}
	nstmap := hashfs.StateMap(digest.SHA256, nst)

	fname := filepath.ToSlash(filepath.Join(dir, "out/siso/foo.out"))
	first := stmap[fname]
	second := nstmap[fname]
	if x, y := first.GetId().GetModTime(), second.GetId().GetModTime(); x == y {
		t.Errorf("foo.out mtime %d; want not %d", x, y)
	}
	if x, y := first.GetUpdatedTime(), second.GetUpdatedTime(); x >= y {
		t.Errorf("foo.out updated time %d; want < %d", x, y)
	}
	fname = filepath.ToSlash(filepath.Join(dir, "out/siso/foo.out2"))
	first = stmap[fname]
	second = nstmap[fname]
	if x, y := first.GetId().GetModTime(), second.GetId().GetModTime(); x >= y {
		t.Errorf("foo.out2 mtime %d; want < %d", x, y)
	}
	if x, y := first.GetUpdatedTime(), second.GetUpdatedTime(); x >= y {
		t.Errorf("foo.out2 updated time %d; want < %d", x, y)
	}
	fname = filepath.ToSlash(filepath.Join(dir, "out/siso/bar.out"))
	first = stmap[fname]
	second = nstmap[fname]
	if x, y := first.GetId().GetModTime(), second.GetId().GetModTime(); x >= y {
		t.Errorf("bar.out mtime %d; want < %d", x, y)
	}
	if x, y := first.GetUpdatedTime(), second.GetUpdatedTime(); x >= y {
		t.Errorf("bar.out updated time %d; want < %d", x, y)
	}
}
