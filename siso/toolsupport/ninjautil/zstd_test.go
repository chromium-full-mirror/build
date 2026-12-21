// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjautil

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/klauspost/compress/zstd"
)

// decompressZstd decompresses the zstd frames in src.
func decompressZstd(ctx context.Context, dec *zstd.Decoder, src []byte) ([]byte, error) {
	frames, err := splitZstdFrames(src)
	if err != nil {
		return nil, err
	}
	return decompressZstdFrames(ctx, dec, frames)
}

// zstdEncodeAll compresses data as one frame that declares its size.
func zstdEncodeAll(t *testing.T, data []byte, opts ...zstd.EOption) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	return enc.EncodeAll(data, nil)
}

// zstdEncodeStream compresses data as one frame without a declared size.
func zstdEncodeStream(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enc.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// zstdRawFrame returns a frame holding data in one raw block, which
// declares contentSize as its size.
func zstdRawFrame(data []byte, contentSize uint64) []byte {
	frame := binary.LittleEndian.AppendUint32(nil, zstdFrameMagic)
	frame = append(frame, 0xe0) // single segment, 8-byte content size
	frame = binary.LittleEndian.AppendUint64(frame, contentSize)
	bh := uint32(len(data))<<3 | 1 // raw, last
	frame = append(frame, byte(bh), byte(bh>>8), byte(bh>>16))
	return append(frame, data...)
}

// zstdSkippable returns a skippable frame holding data.
func zstdSkippable(id byte, data []byte) []byte {
	frame := binary.LittleEndian.AppendUint32(nil, zstdSkippableMagic|uint32(id))
	frame = binary.LittleEndian.AppendUint32(frame, uint32(len(data)))
	return append(frame, data...)
}

func TestIsZstd(t *testing.T) {
	for _, tc := range []struct {
		name string
		buf  []byte
		want bool
	}{
		{name: "empty"},
		{name: "ninja", buf: []byte("rule cc\n  command = cc\n")},
		{name: "short", buf: []byte{0x28, 0xb5, 0x2f}},
		{name: "frame", buf: zstdEncodeAll(t, []byte("rule cc\n")), want: true},
		{name: "skippable", buf: zstdSkippable(0xf, nil), want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isZstd(tc.buf); got != tc.want {
				t.Errorf("isZstd(%q)=%t; want=%t", tc.buf, got, tc.want)
			}
		})
	}
}

func TestDecompressZstd(t *testing.T) {
	var sb strings.Builder
	for i := range 20000 {
		fmt.Fprintf(&sb, "build obj/foo%d.o: cc ../../foo%d.cc\n", i, i)
	}
	part1 := []byte(sb.String())
	part2 := []byte("build all: phony obj/foo0.o\n")
	whole := append(append([]byte{}, part1...), part2...)

	for _, tc := range []struct {
		name string
		src  []byte
		want []byte
	}{
		{
			name: "one_frame",
			src:  zstdEncodeAll(t, whole),
			want: whole,
		},
		{
			name: "one_frame_with_checksum",
			src:  zstdEncodeAll(t, whole, zstd.WithEncoderCRC(true)),
			want: whole,
		},
		{
			name: "uncompressed_blocks",
			src:  zstdEncodeAll(t, whole, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithNoEntropyCompression(true)),
			want: whole,
		},
		{
			name: "frames_and_skippable_frames",
			src: bytes.Join([][]byte{
				zstdSkippable(0, []byte("index")),
				zstdEncodeAll(t, part1),
				zstdSkippable(3, nil),
				zstdEncodeAll(t, part2),
			}, nil),
			want: whole,
		},
		{
			name: "only_skippable_frame",
			src:  zstdSkippable(1, []byte("x")),
		},
		{
			name: "frames_with_and_without_size",
			src: bytes.Join([][]byte{
				zstdEncodeStream(t, part1[:1000]),
				zstdEncodeAll(t, part1[1000:]),
				zstdEncodeAll(t, nil),
				zstdEncodeAll(t, part2), // too small to declare its size
			}, nil),
			want: whole,
		},
		{
			name: "raw_frame",
			src:  zstdRawFrame(whole[:1000], 1000),
			want: whole[:1000],
		},
		{
			name: "one_frame_without_size",
			src:  zstdEncodeStream(t, whole),
			want: whole,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decompressZstd(t.Context(), testZstdDecoder(t), tc.src)
			if err != nil {
				t.Fatalf("decompressZstd: %v", err)
			}
			if !bytes.Equal(got, tc.want) {
				t.Errorf("decompressZstd: got %d bytes, want %d bytes", len(got), len(tc.want))
			}
		})
	}
}

func TestDecompressZstd_Errors(t *testing.T) {
	data := bytes.Repeat([]byte("build foo: phony bar\n"), 1000)
	frame := zstdEncodeAll(t, data, zstd.WithEncoderCRC(true))
	corrupt := bytes.Clone(frame)
	corrupt[len(corrupt)-1] ^= 0xff // checksum

	for _, tc := range []struct {
		name string
		src  []byte
	}{
		{name: "truncated_header", src: frame[:5]},
		{name: "truncated_block", src: frame[:len(frame)-10]},
		{name: "truncated_checksum", src: frame[:len(frame)-2]},
		{name: "truncated_skippable", src: zstdSkippable(0, []byte("abc"))[:9]},
		{name: "bad_checksum", src: corrupt},
		{name: "content_size_max", src: zstdRawFrame([]byte("x"), math.MaxInt64)},
		{name: "content_size_overflow", src: zstdRawFrame([]byte("x"), math.MaxUint64)},
		{name: "content_size_too_large", src: zstdRawFrame([]byte("x"), 2)},
		{name: "content_size_too_small", src: zstdRawFrame([]byte("xy"), 1)},
		{name: "trailing_garbage", src: append(bytes.Clone(frame), "build"...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decompressZstd(t.Context(), testZstdDecoder(t), tc.src)
			if err == nil {
				t.Errorf("decompressZstd: got %d bytes; want error", len(got))
			}
		})
	}
}

func TestParser_Zstd(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	for name, content := range map[string]string{
		"build.ninja": `
rule cc
  command = cc -c $in -o $out
rule link
  command = ld $in -o $out
subninja sub.ninja
build all: phony foo.o bar.o
`,
		"sub.ninja": `
build foo.o: cc foo.cc
build bar.o: cc bar.cc
build app: link foo.o bar.o
`,
	} {
		err := os.WriteFile(filepath.Join(dir, name), zstdEncodeAll(t, []byte(content)), 0644)
		if err != nil {
			t.Fatal(err)
		}
	}

	state := NewState()
	p := NewManifestParser(state)
	p.SetWd(dir)
	if err := p.Load(ctx, "build.ninja"); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if state.zstdDec != nil || len(state.mmaps) != 0 {
		t.Errorf("after Load, decoder=%v mappings=%d; want both released", state.zstdDec, len(state.mmaps))
	}
	node, ok := state.LookupNodeByPath("app")
	if !ok {
		t.Fatal("missing app")
	}
	edge, ok := node.InEdge()
	if !ok {
		t.Fatal("no inEdge for app")
	}
	if got, want := edge.Binding("command"), "ld foo.o bar.o -o app"; got != want {
		t.Errorf("app command=%q; want=%q", got, want)
	}
	if _, ok := state.LookupNodeByPath("foo.cc"); !ok {
		t.Error("missing foo.cc")
	}
}

func TestParser_ZstdError(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	frame := zstdEncodeAll(t, []byte("build all: phony\n"))
	err := os.WriteFile(filepath.Join(dir, "build.ninja"), frame[:len(frame)-1], 0644)
	if err != nil {
		t.Fatal(err)
	}

	state := NewState()
	p := NewManifestParser(state)
	p.SetWd(dir)
	err = p.Load(ctx, "build.ninja")
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("Load: %v; want %v", err, io.ErrUnexpectedEOF)
	}
}

// zstdFrames compresses data as independent frames of frameSize bytes,
// regardless of statement boundaries.
func zstdFrames(t *testing.T, data []byte, frameSize int) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	var out []byte
	for len(data) > 0 {
		n := min(frameSize, len(data))
		out = enc.EncodeAll(data[:n], out)
		data = data[n:]
	}
	return out
}

// zstdAlignedFrames compresses data as independent frames of about
// frameSize bytes, cut only where a top-level statement starts.
func zstdAlignedFrames(t *testing.T, data []byte, frameSize int) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	var out []byte
	for start := 0; start < len(data); {
		end := min(start+frameSize, len(data))
		if end < len(data) {
			end = nextChunk(data, end)
		}
		out = enc.EncodeAll(data[start:end], out)
		start = end
	}
	return out
}

// dumpState returns a stable textual form of the parsed graph.
func dumpState(state *State) string {
	var sb strings.Builder
	for _, e := range state.Edges() {
		fmt.Fprintf(&sb, "build")
		for _, n := range e.Outputs() {
			fmt.Fprintf(&sb, " %s", n.Path())
		}
		fmt.Fprintf(&sb, ": %s", e.RuleName())
		for _, n := range e.Inputs() {
			fmt.Fprintf(&sb, " %s", n.Path())
		}
		fmt.Fprintf(&sb, "\n  command = %s\n", e.Binding("command"))
	}
	defaults, _ := state.DefaultNodes()
	for _, n := range defaults {
		fmt.Fprintf(&sb, "default %s\n", n.Path())
	}
	return sb.String()
}

func loadDump(t *testing.T, dir string) string {
	t.Helper()
	state := NewState()
	p := NewManifestParser(state)
	p.SetWd(dir)
	if err := p.Load(t.Context(), "build.ninja"); err != nil {
		t.Fatalf("Load: %v", err)
	}
	return dumpState(state)
}

// TestParser_ZstdFrameLayouts loads the same manifests in different zstd
// frame layouts, with and without plain files mixed in through subninja,
// and checks that the graph matches the plain one.
func TestParser_ZstdFrameLayouts(t *testing.T) {
	files := map[string]string{
		"build.ninja": `
cflags = -O2
rule cc
  command = cc $cflags -c $in -o $out
# comment between rules
rule link
  command = ld $
      -o $out $in
rule stamp
  command = touch $out
build out/rules.stamp: stamp
build out/a.o: cc a.cc
build out/b.o: cc b.cc
  # comment inside bindings
  cflags = -O0

build out/b2.o: cc b2.cc
# comment before bindings
  cflags = -O1
subninja sub.ninja
build out/prog: link out/a.o out/b.o out/b2.o out/c.o
default out/prog
# comment at EOF without newline`,
		"sub.ninja": `
cflags = -g
build out/c.o: cc c.cc
build out/sub.stamp: stamp out/c.o
`,
	}
	plainDir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(plainDir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	want := loadDump(t, plainDir)
	if !strings.Contains(want, "out/c.o") {
		t.Fatalf("plain manifest didn't load its subninja:\n%s", want)
	}

	for _, tc := range []struct {
		name     string
		compress func(t *testing.T, data []byte) []byte
	}{
		{
			name: "one_frame",
			compress: func(t *testing.T, data []byte) []byte {
				return zstdEncodeAll(t, data)
			},
		},
		{
			// Frame boundaries fall inside statements and `$\n` escapes.
			name: "tiny_frames",
			compress: func(t *testing.T, data []byte) []byte {
				return zstdFrames(t, data, 7)
			},
		},
		{
			// Frames cut at statement boundaries.
			name: "aligned_frames",
			compress: func(t *testing.T, data []byte) []byte {
				return zstdAlignedFrames(t, data, 1)
			},
		},
		{
			name: "skippable_frames",
			compress: func(t *testing.T, data []byte) []byte {
				return bytes.Join([][]byte{
					zstdSkippable(0, []byte("leading")),
					zstdFrames(t, data, 32),
					zstdSkippable(14, []byte("seek table")),
				}, nil)
			},
		},
		{
			name: "without_size",
			compress: func(t *testing.T, data []byte) []byte {
				return zstdEncodeStream(t, data)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, compressed := range []string{"build.ninja", "sub.ninja", "all"} {
				t.Run(compressed, func(t *testing.T) {
					dir := t.TempDir()
					for name, content := range files {
						data := []byte(content)
						if compressed == "all" || compressed == name {
							data = tc.compress(t, data)
						}
						if err := os.WriteFile(filepath.Join(dir, name), data, 0644); err != nil {
							t.Fatal(err)
						}
					}
					if diff := cmp.Diff(want, loadDump(t, dir)); diff != "" {
						t.Errorf("graph diff -want +got:\n%s", diff)
					}
				})
			}
		})
	}
}

// TestParser_ZstdAlignedErrorLine checks that errors in frames cut at
// statement boundaries report the line in the whole file.
func TestParser_ZstdAlignedErrorLine(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("rule cc\n  command = cc\n")
	for i := range 500 {
		fmt.Fprintf(&sb, "build out/f%d.o: cc f%d.cc\n", i, i)
	}
	sb.WriteString("build out/bad.o: nosuchrule bad.cc\n")
	src := []byte(sb.String())

	loadErr := func(data []byte) string {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "build.ninja"), data, 0644); err != nil {
			t.Fatal(err)
		}
		p := NewManifestParser(NewState())
		p.SetWd(dir)
		err := p.Load(t.Context(), "build.ninja")
		if err == nil {
			t.Fatal("Load succeeded; want error")
		}
		return strings.ReplaceAll(err.Error(), dir, "DIR")
	}
	want := loadErr(src)
	if !strings.Contains(want, "line:503") {
		t.Fatalf("plain error %q doesn't have the expected line", want)
	}
	if got := loadErr(zstdAlignedFrames(t, src, 256)); got != want {
		t.Errorf("error %q; want %q", got, want)
	}
}

// TestParser_ZstdFrameEdgeCases loads manifests whose frames each hold a
// fragment that can't be parsed on its own, and checks that the graph
// matches the plain one.
func TestParser_ZstdFrameEdgeCases(t *testing.T) {
	for _, tc := range []struct {
		name   string
		frames []string
	}{
		{
			// The first frame ends in the middle of a statement.
			name:   "keyword_split",
			frames: []string{"build", " all: phony\n"},
		},
		{
			// The first frame has no statements.
			name:   "comment_frame",
			frames: []string{"# generated file\n", "subninja rules.ninja\nbuild all: phony\n"},
		},
		{
			name:   "blank_frame",
			frames: []string{"\n\n", "subninja rules.ninja\nbuild all: phony\n"},
		},
		{
			// The comment in the first frame continues into the second.
			name:   "comment_split",
			frames: []string{"# comment", "build ghost: phony\nbuild actual: phony\n"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plainDir := t.TempDir()
			dir := t.TempDir()
			var compressed []byte
			for _, f := range tc.frames {
				compressed = append(compressed, zstdEncodeAll(t, []byte(f))...)
			}
			for d, content := range map[string][]byte{
				plainDir: []byte(strings.Join(tc.frames, "")),
				dir:      compressed,
			} {
				if err := os.WriteFile(filepath.Join(d, "build.ninja"), content, 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(d, "rules.ninja"), nil, 0644); err != nil {
					t.Fatal(err)
				}
			}
			want := loadDump(t, plainDir)
			if diff := cmp.Diff(want, loadDump(t, dir)); diff != "" {
				t.Errorf("graph diff -want +got:\n%s", diff)
			}
		})
	}
}

func testZstdDecoder(t *testing.T) *zstd.Decoder {
	t.Helper()
	dec, err := newZstdDecoder()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dec.Close)
	return dec
}

func TestState_ZstdDecoder(t *testing.T) {
	s := NewState()
	a, err := s.zstdDecoder()
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.zstdDecoder()
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Error("zstdDecoder returned two decoders before Close; want one")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	c, err := s.zstdDecoder()
	if err != nil {
		t.Fatal(err)
	}
	if c == a {
		t.Error("zstdDecoder returned the closed decoder after Close")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}
