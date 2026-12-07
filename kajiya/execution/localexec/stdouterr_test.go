// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"path/filepath"
	"testing"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
)

// newCASForTest returns an empty CAS in a temporary directory.
func newCASForTest(t *testing.T) *blobstore.ContentAddressableStorage {
	t.Helper()
	cas, err := blobstore.New(t.Context(), filepath.Join(t.TempDir(), "cas"))
	if err != nil {
		t.Fatalf("blobstore.New: %v", err)
	}
	return cas
}

// TestSaveStdOutErr_ReturnsDigestOnly checks that saveStdOutErr stores stdout
// and stderr in the CAS and clears the raw bytes, so that the result refers to
// them by digest only.
func TestSaveStdOutErr_ReturnsDigestOnly(t *testing.T) {
	// Save the raw stdout and stderr of a result.
	cas := newCASForTest(t)
	e := &Executor{cas: cas}
	ar := &repb.ActionResult{StdoutRaw: []byte("hello-stdout"), StderrRaw: []byte("hello-stderr")}
	if err := e.saveStdOutErr(digest.SHA256, ar); err != nil {
		t.Fatalf("saveStdOutErr: %v", err)
	}

	// Check that the result is digest-only.
	if ar.StdoutRaw != nil {
		t.Errorf("StdoutRaw = %q, want nil", ar.StdoutRaw)
	}
	if ar.StderrRaw != nil {
		t.Errorf("StderrRaw = %q, want nil", ar.StderrRaw)
	}

	// Check that the digests refer to the content in the CAS.
	for _, tc := range []struct {
		name   string
		digest *repb.Digest
		want   string
	}{
		{name: "stdout", digest: ar.StdoutDigest, want: "hello-stdout"},
		{name: "stderr", digest: ar.StderrDigest, want: "hello-stderr"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := digest.SHA256.FromProto(tc.digest)
			if err != nil {
				t.Fatalf("FromProto(%v): %v", tc.digest, err)
			}
			data, err := cas.Get(digest.SHA256, d)
			if err != nil {
				t.Fatalf("cas.Get: %v", err)
			}
			if got, want := string(data), tc.want; got != want {
				t.Errorf("CAS content = %q, want %q", got, want)
			}
		})
	}
}
