// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec_test

import (
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution/localexec"
	"go.chromium.org/build/kajiya/execution/model"
)

// TestExecutePassesEnvironmentOnlyToAction checks that only the action sees its env vars
// and neither sees Kajiya's (LD_DEBUG_OUTPUT misses statically linked/non-glibc nsjail).
func TestExecutePassesEnvironmentOnlyToAction(t *testing.T) {
	localexec.SkipUnlessNsjailWorks(t)

	// The value has an "=", a word that nsjail would take for an option if
	// the value were split, and bytes that protobuf text format must escape.
	const value = "a=b -c \"d\" \\e\nf\x01\x7f \u00e9 \U0001f600"

	tests := []struct {
		name string
		// actionEnv says whether the test variables go into the action's
		// variables rather than Kajiya's environment.
		actionEnv bool
	}{
		{name: "action_variables", actionEnv: true},
		{name: "kajiya_environment", actionEnv: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Create the executor before setting any variables, so that the
			// helpers it runs at startup, such as fusermount3, don't log.
			cas := newTestCAS(t)
			executor := newTestExecutor(t, cas)

			// Point glibc LD_DEBUG_OUTPUT at a host dir the sandbox cannot write to.
			ldDir := t.TempDir()
			vars := []*repb.Command_EnvironmentVariable{
				{Name: "KAJIYA_TEST_VAR", Value: value},
				{Name: "LD_DEBUG", Value: "files"},
				{Name: "LD_DEBUG_OUTPUT", Value: filepath.Join(ldDir, "ld")},
			}

			// The action's loader logs to stdout when it can't create
			// LD_DEBUG_OUTPUT, so the action reports on stderr.
			cmd := &repb.Command{Arguments: []string{"/bin/sh", "-c", `printf %s "$KAJIYA_TEST_VAR" >&2`}}
			if tc.actionEnv {
				cmd.EnvironmentVariables = vars
			} else {
				for _, v := range vars {
					t.Setenv(v.Name, v.Value)
				}
			}

			// Run the action.
			ar, err := executor.Execute(loadAction(t, cas, putAction(t, cas, cmd)))
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if got, want := ar.GetExitCode(), int32(0); got != want {
				t.Errorf("exit code = %d, want %d", got, want)
			}

			// Check that only the action saw its variables.
			want := value
			if !tc.actionEnv {
				want = ""
			}
			d, err := digest.SHA256.FromProto(ar.GetStderrDigest())
			if err != nil {
				t.Fatalf("stderr digest %v: %v", ar.GetStderrDigest(), err)
			}
			stderr, err := cas.Get(digest.SHA256, d)
			if err != nil {
				t.Fatalf("cas.Get: %v", err)
			}
			if got := string(stderr); got != want {
				t.Errorf("stderr = %q, want %q", got, want)
			}
			entries, err := os.ReadDir(ldDir)
			if err != nil {
				t.Fatalf("os.ReadDir: %v", err)
			}
			for _, e := range entries {
				t.Errorf("a host loader saw the variables and wrote %s", e.Name())
			}
		})
	}
}

// newTestCAS returns an empty CAS in a temporary directory.
func newTestCAS(t *testing.T) *blobstore.ContentAddressableStorage {
	t.Helper()
	cas, err := blobstore.New(t.Context(), filepath.Join(t.TempDir(), "cas"))
	if err != nil {
		t.Fatalf("blobstore.New: %v", err)
	}
	return cas
}

// newTestExecutor returns an OverlayFS executor backed by cas that runs
// actions without a container image on the host filesystem. The executor is
// closed when the test ends.
func newTestExecutor(t *testing.T, cas *blobstore.ContentAddressableStorage) *localexec.Executor {
	t.Helper()
	executor, err := localexec.New(filepath.Join(t.TempDir(), "exec"), cas, localexec.OverlayFS, true, false)
	if err != nil {
		t.Fatalf("localexec.New: %v", err)
	}
	t.Cleanup(func() { _ = executor.Close() })
	return executor
}

// loadAction loads the action with digest d from cas.
func loadAction(t *testing.T, cas *blobstore.ContentAddressableStorage, d digest.Digest) *model.Action {
	t.Helper()
	action, err := model.LoadAction(digest.SHA256, d, cas)
	if err != nil {
		t.Fatalf("model.LoadAction: %v", err)
	}
	return action
}

// putAction stores an Action that runs cmd with an empty input root and
// returns its digest.
func putAction(t *testing.T, cas *blobstore.ContentAddressableStorage, cmd *repb.Command) digest.Digest {
	t.Helper()
	put := func(m proto.Message) *repb.Digest {
		t.Helper()
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatalf("proto.Marshal: %v", err)
		}
		d, err := cas.Put(digest.SHA256, b)
		if err != nil {
			t.Fatalf("cas.Put: %v", err)
		}
		return d.Proto()
	}

	rootDigest := put(&repb.Directory{})
	cmdDigest := put(cmd)
	d, err := digest.SHA256.FromProto(put(&repb.Action{
		CommandDigest:   cmdDigest,
		InputRootDigest: rootDigest,
	}))
	if err != nil {
		t.Fatalf("action digest: %v", err)
	}
	return d
}
