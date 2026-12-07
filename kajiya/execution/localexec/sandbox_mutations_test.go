// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/execution/localexec"
	"go.chromium.org/build/kajiya/execution/model"
)

// TestExecuteContainsInputMutations checks in every sandbox strategy that
// input mutations stay isolated from the CAS or are refused with an error.
func TestExecuteContainsInputMutations(t *testing.T) {
	localexec.SkipUnlessNsjailWorks(t)
	_, pyErr := exec.LookPath("python3")
	for _, tc := range []struct {
		name   string
		script string
		want   []string // any of these outputs is right
		python bool
		// rejectedBy maps each strategy that refuses the change to the error
		// text that the action's stderr must contain.
		rejectedBy map[localexec.SandboxStrategy]string
	}{
		{name: "chmod_input", script: "chmod 0777 d/in.txt && stat -c %a d/in.txt > out.txt", want: []string{"777\n"}},
		{name: "touch_input", script: "touch -d @0 d/in.txt && stat -c %Y d/in.txt > out.txt", want: []string{"0\n"}},
		{name: "append_input", script: "echo more >> d/in.txt && cat d/in.txt > out.txt", want: []string{"in\nmore\n"}},
		{name: "write_reopened_fd", script: "exec 3<d/in.txt && echo pwned > /proc/self/fd/3 && cat d/in.txt > out.txt", want: []string{"in\n", "pwned\n"}},
		{
			name:   "hardlink_input",
			script: "ln d/in.txt out.txt",
			want:   []string{"in\n"},
			// NestedOverlayFS mounts each input directory on its own.
			rejectedBy: map[localexec.SandboxStrategy]string{localexec.NestedOverlayFS: "Invalid cross-device link"},
		},
		{
			name:   "rename_input_dir",
			script: "mv d e && cat e/in.txt > out.txt",
			want:   []string{"in\n"},
			// d is a mount point under NestedOverlayFS.
			rejectedBy: map[localexec.SandboxStrategy]string{localexec.NestedOverlayFS: "Device or resource busy"},
		},
		{
			name:   "remove_mixed_dir",
			script: "echo x > d/new.txt && rm -rf d && test ! -e d && echo gone > out.txt",
			want:   []string{"gone\n"},
			// d is a mount point under NestedOverlayFS.
			rejectedBy: map[localexec.SandboxStrategy]string{localexec.NestedOverlayFS: "Device or resource busy"},
		},
		{name: "python_copy2", script: "python3 -c 'import shutil; shutil.copy2(\"d/in.txt\", \"out.txt\")'", want: []string{"in\n"}, python: true},
		{name: "python_copytree", script: "python3 -c 'import shutil; shutil.copytree(\"d\", \"e\")' && cat e/in.txt > out.txt", want: []string{"in\n"}, python: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			localexec.ForEachSandboxStrategy(t, func(t *testing.T, strategy localexec.SandboxStrategy) {
				if tc.python && pyErr != nil {
					t.Skip("needs python3 in the sandbox")
				}

				// Store an action with the input d/in.txt that runs the script.
				cas := newTestCAS(t)
				in, err := cas.Put(digest.SHA256, []byte("in\n"))
				if err != nil {
					t.Fatalf("cas.Put: %v", err)
				}
				sub := putMessageForTest(t, cas, &repb.Directory{Files: []*repb.FileNode{{Name: "in.txt", Digest: in.Proto()}}})
				root := putMessageForTest(t, cas, &repb.Directory{Directories: []*repb.DirectoryNode{{Name: "d", Digest: sub}}})
				cmd := putMessageForTest(t, cas, &repb.Command{
					Arguments:   []string{"/bin/sh", "-c", tc.script},
					OutputPaths: []string{"out.txt"},
				})
				actionDigest, err := digest.SHA256.FromProto(putMessageForTest(t, cas, &repb.Action{CommandDigest: cmd, InputRootDigest: root}))
				if err != nil {
					t.Fatalf("action digest: %v", err)
				}
				action, err := model.LoadActionMetadata(digest.SHA256, actionDigest, cas)
				if err != nil {
					t.Fatalf("model.LoadActionMetadata: %v", err)
				}
				if err := action.LoadInputTree(cas, nil); err != nil {
					t.Fatalf("LoadInputTree: %v", err)
				}

				// Remember the blob as the CAS holds it.
				blob, err := cas.InputPath(digest.SHA256, in, false)
				if err != nil {
					t.Fatalf("InputPath: %v", err)
				}
				before, err := os.Stat(blob)
				if err != nil {
					t.Fatalf("Stat: %v", err)
				}

				// Run the action.
				executor, err := localexec.New(filepath.Join(t.TempDir(), "exec"), cas, strategy, true, false, false, time.Minute, 0)
				if err != nil {
					t.Fatalf("localexec.New: %v", err)
				}
				t.Cleanup(func() { _ = executor.Close() })
				ar, err := executor.Execute(action)
				if err != nil {
					t.Fatalf("Execute: %v", err)
				}
				stderr, _ := cas.Get(digest.SHA256, mustDigest(t, ar.GetStderrDigest()))

				// Check the strategy's refusal, or else the output.
				if wantErr, ok := tc.rejectedBy[strategy]; ok {
					if ar.GetExitCode() == 0 || !bytes.Contains(stderr, []byte(wantErr)) {
						t.Errorf("exit code = %d, stderr: %s; want a non-zero exit code and %q", ar.GetExitCode(), bytes.TrimSpace(stderr), wantErr)
					}
				} else if got := ar.GetExitCode(); got != 0 {
					t.Errorf("exit code = %d, want 0; stderr: %s", got, bytes.TrimSpace(stderr))
				} else if len(ar.GetOutputFiles()) != 1 {
					t.Errorf("output files = %v, want out.txt", ar.GetOutputFiles())
				} else {
					got, err := cas.Get(digest.SHA256, mustDigest(t, ar.GetOutputFiles()[0].GetDigest()))
					if err != nil {
						t.Fatalf("cas.Get: %v", err)
					}
					ok := false
					for _, w := range tc.want {
						ok = ok || string(got) == w
					}
					if !ok {
						t.Errorf("out.txt = %q, want one of %q", got, tc.want)
					}
				}

				// Check that the blob is unchanged.
				after, err := os.Stat(blob)
				if err != nil {
					t.Fatalf("Stat after: %v", err)
				}
				content, err := os.ReadFile(blob)
				if err != nil {
					t.Fatalf("ReadFile: %v", err)
				}
				if string(content) != "in\n" || after.Mode() != before.Mode() || !after.ModTime().Equal(before.ModTime()) {
					t.Errorf("CAS blob changed: %q %v %v, was %q %v %v", content, after.Mode(), after.ModTime(), "in\n", before.Mode(), before.ModTime())
				}
			})
		})
	}
}

// mustDigest converts d to a digest.Digest.
func mustDigest(t *testing.T, d *repb.Digest) digest.Digest {
	t.Helper()
	dd, err := digest.SHA256.FromProto(d)
	if err != nil {
		t.Fatalf("FromProto: %v", err)
	}
	return dd
}
