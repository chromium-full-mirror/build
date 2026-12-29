// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/o11y/sisolog"
)

// testDigestStr123 is the digest string for []byte{1, 2, 3}.
const testDigestStr123 = "039058c6f2c0cb492c533b0a4d14ef77cc0f78abccced5287d84a1a2011cfb81/3"

func TestData(t *testing.T) {
	ctx := t.Context()

	name := "123"
	b := []byte{1, 2, 3}
	d := FromBytes(digest.SHA256, name, b)
	if d.IsZero() {
		t.Errorf("FromBytes(..., []byte{1, 2, 3}).IsZero() = true, want false")
	}
	bFromData, err := DataToBytes(ctx, d)
	if err != nil {
		t.Fatalf("FromBytes(..., []byte{1, 2, 3}).Bytes(ctx) = _, %v, want nil error", err)
	}
	if !bytes.Equal(bFromData, b) {
		t.Errorf("FromBytes(..., []byte{1, 2, 3}).Bytes(ctx) = %v, _, want %v", bFromData, b)
	}
	gotStr := d.String()
	wantStr := fmt.Sprintf("%s 123", testDigestStr123)
	if gotStr != wantStr {
		t.Errorf("FromBytes(%q, []byte{1, 2, 3}).Bytes(ctx) = %v, _, want %v", name, gotStr, wantStr)
	}

	zd := NewData(nil, digest.Digest{})
	if !zd.IsZero() {
		t.Errorf("NewData(nil, digest.Digest{}).IsZero() = false, want true")
	}

	// TODO(b/267409605): Add test for FromProtoMessage.
}

func TestByteSource(t *testing.T) {
	ctx := t.Context()

	name := "123"
	b := []byte{1, 2, 3}
	bs := byteSource{name, b}
	gotStr := bs.String()
	wantStr := "123"
	if gotStr != wantStr {
		t.Errorf("byteSource{%q, ...}.String() = %v, want %v", name, gotStr, wantStr)
	}
	rc, err := bs.Open(ctx)
	if err != nil {
		t.Fatalf("byteSource{...}.Open() = _, %v, want nil error", err)
	}
	defer rc.Close()

	gotBytes, _ := io.ReadAll(rc)
	if !bytes.Equal(gotBytes, b) {
		t.Errorf("rc.Read(gotBytes) sets %v to gotBytes, want %v", gotBytes, b)
	}
}

type localFileSource struct {
	name string
}

func (localFileSource) IsLocal() {}
func (l localFileSource) Open(context.Context) (io.ReadCloser, error) {
	f, err := os.Open(l.name)
	return f, err
}
func (l localFileSource) String() string {
	return fmt.Sprintf("file://%s", l.name)
}

func TestLocalFileSource(t *testing.T) {
	ctx := t.Context()

	dir := t.TempDir()
	fname := filepath.Join(dir, "123")
	b := []byte{1, 2, 3}
	err := os.WriteFile(fname, b, 0644)
	if err != nil {
		t.Fatalf("failed to write file %q. %v", fname, err)
	}

	d, err := FromLocalFile(ctx, digest.SHA256, localFileSource{fname})
	if err != nil {
		t.Fatalf("FromLocalFile(...) = _, %v, want nil error", err)
	}
	gotBytes, err := DataToBytes(ctx, d)
	if err != nil {
		t.Fatalf("d.Bytes(...) = _, %v, want nil error", err)
	}
	if !bytes.Equal(gotBytes, b) {
		t.Errorf("d.Bytes(...) = %v, _, want %v", gotBytes, b)
	}

	gotStr := d.String()
	wantStr := fmt.Sprintf("%s file://%s", testDigestStr123, fname)
	if gotStr != wantStr {
		t.Errorf("d.String() = %q, want %q", gotStr, wantStr)
	}
}

type localFileDigesterSource struct {
	localFileSource
	fsDigest digest.Digest
	fsErr    error
}

func (s localFileDigesterSource) FileDigestFromFS(context.Context) (digest.Digest, error) {
	return s.fsDigest, s.fsErr
}

func TestFromLocalFile_FileDigester(t *testing.T) {
	dir := t.TempDir()
	fname := filepath.Join(dir, "123")
	b := []byte{1, 2, 3}
	if err := os.WriteFile(fname, b, 0644); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", fname, err)
	}

	fsDigest := digest.SHA256.FromBytes([]byte{4, 5, 6})
	fileDigest := digest.SHA256.FromBytes(b)
	tests := []struct {
		name         string
		fsDigest     digest.Digest
		fsErr        error
		wantDigest   digest.Digest
		wantLogParts []string
	}{
		{
			name:       "digest_from_fs",
			fsDigest:   fsDigest,
			wantDigest: fsDigest,
		},
		{
			name:       "unsupported_falls_back_silently",
			fsErr:      errors.ErrUnsupported,
			wantDigest: fileDigest,
		},
		{
			name:       "wrapped_unsupported_falls_back_silently",
			fsErr:      fmt.Errorf("no xattr: %w", errors.ErrUnsupported),
			wantDigest: fileDigest,
		},
		{
			name:       "unexpected_error_logs_warning_and_falls_back",
			fsErr:      errors.New("io failure"),
			wantDigest: fileDigest,
			wantLogParts: []string{
				"failed to get digest from FS src=",
				filepath.Base(fname),
				`err="io failure"`,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var logBuf bytes.Buffer
			ctx := sisolog.WithWriter(t.Context(), &logBuf)
			src := localFileDigesterSource{
				name:     fname,
				fsDigest: tc.fsDigest,
				fsErr:    tc.fsErr,
			}

			got, err := FromLocalFile(ctx, digest.SHA256, src)
			if err != nil {
				t.Fatalf("FromLocalFile(ctx, SHA256, %q) failed: %v", src, err)
			}
			if got.Digest() != tc.wantDigest {
				t.Errorf("FromLocalFile(ctx, SHA256, %q).Digest() = %v, want %v", src, got.Digest(), tc.wantDigest)
			}
			gotLog := logBuf.String()
			if len(tc.wantLogParts) == 0 {
				if gotLog != "" {
					t.Errorf("FromLocalFile(ctx, SHA256, %q) log = %q, want empty", src, gotLog)
				}
				return
			}
			for _, part := range tc.wantLogParts {
				if !strings.Contains(gotLog, part) {
					t.Errorf("FromLocalFile(ctx, SHA256, %q) log = %q, missing %q", src, gotLog, part)
				}
			}
		})
	}
}

func TestDigestProtoMessage(t *testing.T) {
	cases := []struct {
		name string
		msg  proto.Message
	}{
		{"large", wrapperspb.Bytes(bytes.Repeat([]byte("L"), 16*1024))},
		{"small", wrapperspb.String("command payload for digest test")},
		{"empty", wrapperspb.Bytes(nil)},
		{"oversize", wrapperspb.Bytes(bytes.Repeat([]byte("O"), maxPooledProtoBuf+1024))},
		{"small_after_oversize", wrapperspb.String("after oversize")},
	}
	for _, tc := range cases {
		want, err := FromProtoMessage(digest.SHA256, tc.msg)
		if err != nil {
			t.Fatalf("%s: FromProtoMessage: %v", tc.name, err)
		}
		got, err := DigestProtoMessage(digest.SHA256, tc.msg)
		if err != nil {
			t.Fatalf("%s: DigestProtoMessage: %v", tc.name, err)
		}
		if got != want.Digest() {
			t.Errorf("%s: DigestProtoMessage = %v, want %v", tc.name, got, want.Digest())
		}
	}

	// Marshal error (invalid UTF-8 in proto3 string) must return error and not poison the pool.
	if _, err := DigestProtoMessage(digest.SHA256, wrapperspb.String("\xff")); err == nil {
		t.Errorf("DigestProtoMessage(invalid utf8) = nil, want error")
	}
	followUp := wrapperspb.String("after error")
	wantFollowUp, err := FromProtoMessage(digest.SHA256, followUp)
	if err != nil {
		t.Fatalf("FromProtoMessage(followUp): %v", err)
	}
	gotFollowUp, err := DigestProtoMessage(digest.SHA256, followUp)
	if err != nil {
		t.Fatalf("DigestProtoMessage(followUp): %v", err)
	}
	if gotFollowUp != wantFollowUp.Digest() {
		t.Errorf("DigestProtoMessage(followUp) = %v, want %v", gotFollowUp, wantFollowUp.Digest())
	}

	// Concurrent callers sharing protoMarshalPool.
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Go(func() {
			for iter := range 64 {
				msg := wrapperspb.String(fmt.Sprintf("goroutine-%d-iter-%d", g, iter))
				want, err := FromProtoMessage(digest.SHA256, msg)
				if err != nil {
					t.Errorf("g=%d iter=%d: FromProtoMessage: %v", g, iter, err)
					return
				}
				got, err := DigestProtoMessage(digest.SHA256, msg)
				if err != nil {
					t.Errorf("g=%d iter=%d: DigestProtoMessage: %v", g, iter, err)
					return
				}
				if got != want.Digest() {
					t.Errorf("g=%d iter=%d: DigestProtoMessage = %v, want %v", g, iter, got, want.Digest())
					return
				}
			}
		})
	}
	wg.Wait()
}

func BenchmarkDigestProtoMessage(b *testing.B) {
	msg := wrapperspb.Bytes(bytes.Repeat([]byte("a"), 8192))
	b.Run("FromProtoMessage", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			data, err := FromProtoMessage(digest.SHA256, msg)
			if err != nil {
				b.Fatal(err)
			}
			_ = data.Digest()
		}
	})
	b.Run("DigestProtoMessage", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := DigestProtoMessage(digest.SHA256, msg); err != nil {
				b.Fatal(err)
			}
		}
	})
}
