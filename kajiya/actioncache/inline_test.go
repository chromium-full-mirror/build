// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package actioncache

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
)

// newTestCAS returns an empty CAS in a temporary directory.
func newTestCAS(t *testing.T) *blobstore.ContentAddressableStorage {
	t.Helper()
	cas, err := blobstore.New(t.Context(), t.TempDir())
	if err != nil {
		t.Fatalf("blobstore.New: %v", err)
	}
	return cas
}

// putBytes stores b in cas and returns its SHA-256 digest.
func putBytes(t *testing.T, cas *blobstore.ContentAddressableStorage, b []byte) *repb.Digest {
	t.Helper()
	d, err := cas.Put(digest.SHA256, b)
	if err != nil {
		t.Fatalf("cas.Put: %v", err)
	}
	return d.Proto()
}

// TestInlineOutputs_PopulatesRequested checks that InlineOutputs inlines
// stdout, stderr and the requested output files, keeps their digests, leaves
// other output files digest-only, and doesn't modify its input.
func TestInlineOutputs_PopulatesRequested(t *testing.T) {
	// Inline stdout, stderr and one of two output files of a digest-only
	// result.
	cas := newTestCAS(t)
	ar := &repb.ActionResult{
		StdoutDigest: putBytes(t, cas, []byte("stdout-content")),
		StderrDigest: putBytes(t, cas, []byte("stderr-content")),
		OutputFiles: []*repb.OutputFile{
			{Path: "out/a.txt", Digest: putBytes(t, cas, []byte("file-a-content"))},
			{Path: "out/b.txt", Digest: putBytes(t, cas, []byte("file-b-content"))},
		},
	}
	out := InlineOutputs(cas, digest.SHA256, ar, InlineHints{
		Stdout:      true,
		Stderr:      true,
		OutputFiles: []string{"out/a.txt"},
	})

	// Check the inlined content and the digests next to it.
	if got, want := string(out.StdoutRaw), "stdout-content"; got != want {
		t.Errorf("StdoutRaw = %q, want %q", got, want)
	}
	if got, want := string(out.StderrRaw), "stderr-content"; got != want {
		t.Errorf("StderrRaw = %q, want %q", got, want)
	}
	if got, want := string(out.OutputFiles[0].Contents), "file-a-content"; got != want {
		t.Errorf("OutputFiles[0].Contents = %q, want %q", got, want)
	}
	if out.OutputFiles[1].Contents != nil {
		t.Errorf("OutputFiles[1].Contents = %q, want nil", out.OutputFiles[1].Contents)
	}
	if out.StdoutDigest == nil || out.StderrDigest == nil || out.OutputFiles[0].Digest == nil {
		t.Error("digests are unset, want them next to the inlined content")
	}

	// Check that the input is still digest-only.
	if ar.StdoutRaw != nil || ar.StderrRaw != nil || ar.OutputFiles[0].Contents != nil {
		t.Error("InlineOutputs modified its input ActionResult")
	}
}

// TestInlineOutputs_AggregateBudget checks that stdout and output files share
// one budget, filled in order of priority, and that content that no longer
// fits stays digest-only.
func TestInlineOutputs_AggregateBudget(t *testing.T) {
	// Ask to inline 1 MiB of stdout and four 1 MiB output files.
	cas := newTestCAS(t)
	const mib = 1024 * 1024
	ar := &repb.ActionResult{StdoutDigest: putBytes(t, cas, bytes.Repeat([]byte{'s'}, mib))}
	var paths []string
	for i := range 4 {
		path := fmt.Sprintf("out/f%d.bin", i)
		paths = append(paths, path)
		ar.OutputFiles = append(ar.OutputFiles, &repb.OutputFile{
			Path:   path,
			Digest: putBytes(t, cas, bytes.Repeat([]byte{byte('a' + i)}, mib)),
		})
	}
	out := InlineOutputs(cas, digest.SHA256, ar, InlineHints{Stdout: true, OutputFiles: paths})

	// Check that stdout, which has priority, and the first file fill the
	// 3 MiB budget along with the metadata and framing, and that the other
	// files stay digest-only.
	if got, want := len(out.StdoutRaw), mib; got != want {
		t.Errorf("len(StdoutRaw) = %d, want %d", got, want)
	}
	for i, wantInlined := range []bool{true, false, false, false} {
		if gotInlined := len(out.OutputFiles[i].Contents) > 0; gotInlined != wantInlined {
			t.Errorf("OutputFiles[%d] inlined = %t, want %t", i, gotInlined, wantInlined)
		}
		if out.OutputFiles[i].Digest == nil {
			t.Errorf("OutputFiles[%d].Digest is unset", i)
		}
	}
	if got, limit := proto.Size(out), inlineBudget; got > limit {
		t.Errorf("serialized result = %d bytes, want at most %d", got, limit)
	}
}

// TestInlineOutputs_StripsStoredRawBytes checks that InlineOutputs drops any
// raw bytes carried by a result when the client didn't ask for them.
func TestInlineOutputs_StripsStoredRawBytes(t *testing.T) {
	// Ask to inline nothing from a result that carries raw bytes.
	cas := newTestCAS(t)
	ar := &repb.ActionResult{
		StdoutRaw: []byte("stored-stdout"),
		StderrRaw: []byte("stored-stderr"),
		OutputFiles: []*repb.OutputFile{
			{Path: "out/a.txt", Digest: putBytes(t, cas, []byte("stored-file")), Contents: []byte("stored-file")},
		},
	}
	out := InlineOutputs(cas, digest.SHA256, ar, InlineHints{})

	// Check that the copy carries none of them.
	if out.StdoutRaw != nil {
		t.Errorf("StdoutRaw = %q, want nil", out.StdoutRaw)
	}
	if out.StderrRaw != nil {
		t.Errorf("StderrRaw = %q, want nil", out.StderrRaw)
	}
	if out.OutputFiles[0].Contents != nil {
		t.Errorf("OutputFiles[0].Contents = %q, want nil", out.OutputFiles[0].Contents)
	}
}

// TestInlineOutputs_MissingBlobLeavesDigest checks that InlineOutputs skips
// content that is missing from the CAS and leaves its digest.
func TestInlineOutputs_MissingBlobLeavesDigest(t *testing.T) {
	// Ask to inline stdout that is not in the CAS.
	cas := newTestCAS(t)
	missing := digest.SHA256.FromBytes([]byte("never-uploaded"))
	ar := &repb.ActionResult{StdoutDigest: missing.Proto()}
	out := InlineOutputs(cas, digest.SHA256, ar, InlineHints{Stdout: true})

	// Check that stdout stays digest-only.
	if out.StdoutRaw != nil {
		t.Errorf("StdoutRaw = %q, want nil", out.StdoutRaw)
	}
	if out.StdoutDigest == nil {
		t.Error("StdoutDigest is unset")
	}
}

// TestInlineOutputs_NilResult checks that InlineOutputs passes on the missing
// partial result of a timeout that an upstream server reported without one.
func TestInlineOutputs_NilResult(t *testing.T) {
	if got, want := InlineOutputs(newTestCAS(t), digest.SHA256, nil, InlineHints{Stdout: true}), (*repb.ActionResult)(nil); got != want {
		t.Errorf("InlineOutputs(nil) = %v, want %v", got, want)
	}
}

// TestStoreInlineOutputs_NilResult checks that StoreInlineOutputs returns nil
// without error for a nil result, matching InlineOutputs.
func TestStoreInlineOutputs_NilResult(t *testing.T) {
	got, err := StoreInlineOutputs(newTestCAS(t), digest.SHA256, nil)
	if err != nil {
		t.Fatalf("StoreInlineOutputs(nil): unexpected error: %v", err)
	}
	if got != nil {
		t.Errorf("StoreInlineOutputs(nil) = %v, want nil", got)
	}
}

// TestStoreInlineOutputs_NoPartialWritesOnMismatch verifies that a digest
// mismatch on a later inline field leaves zero earlier inline blobs in the CAS.
func TestStoreInlineOutputs_NoPartialWritesOnMismatch(t *testing.T) {
	other := digest.SHA256.FromBytes([]byte("other")).Proto()
	for _, tc := range []struct {
		name         string
		ar           *repb.ActionResult
		earlierBlobs []string
	}{
		{
			name: "stderr_mismatch_after_stdout",
			ar: &repb.ActionResult{
				StdoutRaw:    []byte("stdout-only"),
				StderrRaw:    []byte("stderr-bad"),
				StderrDigest: other,
			},
			earlierBlobs: []string{"stdout-only"},
		},
		{
			name: "file_mismatch_after_stdout_and_stderr",
			ar: &repb.ActionResult{
				StdoutRaw:   []byte("stdout-ok"),
				StderrRaw:   []byte("stderr-ok"),
				OutputFiles: []*repb.OutputFile{{Path: "out/a.txt", Digest: other, Contents: []byte("file-bad")}},
			},
			earlierBlobs: []string{"stdout-ok", "stderr-ok"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Run StoreInlineOutputs and expect an *InvalidInlineError.
			cas := newTestCAS(t)
			_, err := StoreInlineOutputs(cas, digest.SHA256, tc.ar)
			if _, ok := errors.AsType[*InvalidInlineError](err); !ok {
				t.Fatalf("StoreInlineOutputs: err = %T (%v), want *InvalidInlineError", err, err)
			}

			// Verify none of the earlier inline payloads were written to CAS.
			for _, content := range tc.earlierBlobs {
				if cas.Has(digest.SHA256, digest.SHA256.FromBytes([]byte(content))) {
					t.Errorf("CAS unexpectedly contains earlier inline blob %q", content)
				}
			}
		})
	}
}
