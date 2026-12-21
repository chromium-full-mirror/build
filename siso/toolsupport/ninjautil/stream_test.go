// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninjautil

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"weak"

	"github.com/google/go-cmp/cmp"
	"github.com/klauspost/compress/zstd"
)

// dumpGraph returns a textual form of everything the parser derives from
// the manifests in dir, in the order in which it stores it.
func dumpGraph(t *testing.T, dir string) string {
	t.Helper()
	state := NewState()
	p := NewManifestParser(state)
	p.SetWd(dir)
	if err := p.Load(t.Context(), "build.ninja"); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(state.allocs) != 0 || len(state.streamBufs) != 0 {
		t.Errorf("after Load, allocs=%d streamBufs=%d; want all released",
			len(state.allocs), len(state.streamBufs))
	}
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
		//goanalyzer:ignore rawstring it continues the line above
		fmt.Fprintf(&sb, "\n  pool = %s\n  command = %s\n  description = %s\n", e.Pool().Name(), e.Binding("command"), e.Binding("description"))
	}
	defaults, _ := state.DefaultNodes()
	for _, n := range defaults {
		fmt.Fprintf(&sb, "default %s\n", n.Path())
	}
	for _, fname := range state.Filenames() {
		rel, err := filepath.Rel(dir, fname)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&sb, "file %s\n", rel)
	}
	return sb.String()
}

// streamManifest uses everything that a frame of a compressed file can't
// know on its own: variables, rules and pools of other frames, in both
// directions, and a rule that hides one of the parent file.
var streamManifest = map[string]string{
	"build.ninja": `
dir = out
rule cc
  command = cc $cflags -c $in -o $out
  description = CC $out
rule link
  command = outer ld $in -o $out
build $dir/a.o: cc a.cc
pool=var_pool
build literal.o: cc literal.cc
dir = out2
build $dir/b.o: cc b.cc | $
    $dir/gen.h
  cflags = -O0
  pool = late_pool
build $dir/early: late_rule $dir/a.o
default $dir/a.o
incdir = $dir/inc
pool inc_pool
  depth = 3
rule stamp
  command = touch $out
build $incdir/stamp: stamp
build $dir/c.o: cc c.cc || $incdir/order
  pool = inc_pool
sub = sub
subninja $sub.ninja
dir = out3
rule late_rule
  command = late $in > $out
  pool = late_pool
pool late_pool
  depth = 2
pool var_pool
  depth = 4
build $dir/prog: link out/a.o out2/b.o
default $dir/prog
# comment at EOF without newline`,
	"sub.ninja": `
build sub/a: link $dir/a.o
build sub/b: stamp
subdir = sub
build $subdir/d: stamp
rule link
  command = inner ld $in -o $out
  description = LINK $out
build sub/c: link sub/a
default sub/c
`,
}

// frameSizes returns the frame sizes to test a file of n bytes with:
// every small size, which puts a frame's end at any place in a statement,
// and a few larger ones.
func frameSizes(n int) []int {
	var sizes []int
	for size := 1; size <= n; size++ {
		if size > 40 {
			size += 12
		}
		sizes = append(sizes, size)
	}
	return append(sizes, n)
}

// sizedFrames compresses data as frames of frameSize bytes that declare
// their size, however small they are. If aligned is set, a frame ends only
// where a top-level statement starts.
func sizedFrames(data []byte, frameSize int, aligned bool) []byte {
	var out []byte
	for start := 0; start < len(data); {
		end := min(start+frameSize, len(data))
		if aligned && end < len(data) {
			end = nextChunk(data, end)
		}
		out = append(out, zstdRawFrame(data[start:end], uint64(end-start))...)
		start = end
	}
	return out
}

func writeFiles(t *testing.T, files map[string][]byte) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestParser_ZstdFramesMatchPlain loads streamManifest with frames of
// many sizes, and checks that the graph matches the one of the plain
// files.
func TestParser_ZstdFramesMatchPlain(t *testing.T) {
	plain := map[string][]byte{}
	for name, content := range streamManifest {
		plain[name] = []byte(content)
	}
	want := dumpGraph(t, writeFiles(t, plain))
	for _, s := range []string{
		"build out/a.o: cc a.cc\n  pool = \n",
		"build literal.o: cc literal.cc\n  pool = var_pool\n",
		`build out2/b.o: cc b.cc out2/gen.h
  pool = late_pool
  command = cc -O0 -c b.cc -o out2/b.o
`,
		"build out2/early: late_rule out2/a.o\n  pool = late_pool\n",
		"build out2/c.o: cc c.cc out2/inc/order\n  pool = inc_pool\n",
		`build out3/prog: link out/a.o out2/b.o
  pool = var_pool
  command = outer ld`,
		`build sub/a: link out2/a.o
  pool = var_pool
  command = inner ld`,
		"build sub/d: stamp\n",
		`default out2/a.o
default out3/prog
default sub/c
`,
		"file sub.ninja\n",
	} {
		if !strings.Contains(want, s) {
			t.Fatalf("plain graph lacks %q:\n%s", s, want)
		}
	}

	maxLen := 0
	for _, content := range plain {
		maxLen = max(maxLen, len(content))
	}
	for _, frameSize := range frameSizes(maxLen) {
		for _, aligned := range []bool{false, true} {
			files := map[string][]byte{}
			for name, content := range plain {
				files[name] = sizedFrames(content, frameSize, aligned)
				if !canStream(mustSplitZstdFrames(t, files[name]), 0) {
					t.Fatalf("frames of %d bytes, aligned=%t: %s isn't parsed frame by frame", frameSize, aligned, name)
				}
			}
			if diff := cmp.Diff(want, dumpGraph(t, writeFiles(t, files))); diff != "" {
				t.Fatalf("frames of %d bytes, aligned=%t: graph diff -want +got:\n%s", frameSize, aligned, diff)
			}
		}
	}
}

// TestParser_ZstdLargeFrames loads a manifest whose frames are large
// enough to be parsed as several chunks.
func TestParser_ZstdLargeFrames(t *testing.T) {
	var sb strings.Builder
	sb.WriteString(`dir = out
rule cc
  command = cc -c $in -o $out
`)
	for i := range 40000 {
		if i%5000 == 0 {
			fmt.Fprintf(&sb, `dir = out%d
rule cc%d
  command = cc%d $in $out
`, i, i, i)
		}
		// Rules of later frames, and of the same one.
		fmt.Fprintf(&sb, `build $dir/f%d.o: cc%d src/some/long/directory/name/f%d.cc $
    | $dir/gen/f%d.h
  cflags = -O%d
# comment

`, i, (i+5000)/5000*5000%40000, i, i, i%3)
	}
	src := []byte(sb.String())
	if len(src) < 4<<20 {
		t.Fatalf("manifest has %d bytes; want at least 4 MiB", len(src))
	}
	want := dumpGraph(t, writeFiles(t, map[string][]byte{"build.ninja": src}))
	for _, frameSize := range []int{len(src), 3<<20 + 12345, 1 << 20, 100000, 20000} {
		compressed := zstdFrames(t, src, frameSize)
		if !canStream(mustSplitZstdFrames(t, compressed), 0) {
			t.Fatalf("frames of %d bytes: not parsed frame by frame", frameSize)
		}
		got := dumpGraph(t, writeFiles(t, map[string][]byte{"build.ninja": compressed}))
		if got != want {
			t.Errorf("frames of %d bytes: graph differs from the plain one", frameSize)
		}
	}
}

// TestParser_ZstdFramesErrorLine checks that a compressed file reports
// the same errors as the plain one, with the line in the whole file,
// wherever its frames end.
func TestParser_ZstdFramesErrorLine(t *testing.T) {
	loadErr := func(t *testing.T, data []byte) string {
		t.Helper()
		dir := writeFiles(t, map[string][]byte{"build.ninja": data})
		p := NewManifestParser(NewState())
		p.SetWd(dir)
		err := p.Load(t.Context(), "build.ninja")
		if err == nil {
			t.Fatal("Load succeeded; want error")
		}
		return strings.ReplaceAll(err.Error(), dir, "DIR")
	}
	for _, tc := range []struct {
		name string
		bad  string
		line string
	}{
		{name: "scan", bad: "\tcflags = -O2\n", line: "line:27:"},
		{name: "setup", bad: "pool p\n  depth = many\n", line: "line:27 "},
		{name: "build", bad: "build out/bad.o: cc\n  pool = nosuchpool\n", line: "line:27 "},
		{name: "deferred", bad: "build out/bad.o: nosuchrule $\n    bad.cc\n", line: "line:27 "},
		{name: "empty_path", bad: "build out/bad.o: cc $undefined\n", line: "line:27 "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sb strings.Builder
			sb.WriteString("rule cc\n  command = cc\n")
			for i := range 12 {
				fmt.Fprintf(&sb, "build out/f%d.o: cc f%d.cc\n  cflags = -O%d\n", i, i, i)
			}
			sb.WriteString(tc.bad)
			for i := range 12 {
				fmt.Fprintf(&sb, "build out/g%d.o: cc g%d.cc\n", i, i)
			}
			src := []byte(sb.String())
			want := loadErr(t, src)
			if !strings.Contains(want, tc.line) {
				t.Fatalf("plain error %q doesn't have %q", want, tc.line)
			}
			for _, frameSize := range frameSizes(len(src)) {
				if got := loadErr(t, sizedFrames(src, frameSize, false)); got != want {
					t.Fatalf("frames of %d bytes: error %q; want %q", frameSize, got, want)
				}
			}
		})
	}
}

func mustSplitZstdFrames(t *testing.T, src []byte) []zstdFrame {
	t.Helper()
	frames, err := splitZstdFrames(src)
	if err != nil {
		t.Fatal(err)
	}
	return frames
}

func TestLastChunkBoundary(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
	}{
		{in: "", want: -1},
		{in: "build a: r\n", want: -1},
		{in: "a=1\nb", want: 4},
		{in: "a=1\nb=2\nbuild c: r\n  x = y\n", want: 8}, //goanalyzer:ignore rawstring want is an offset
		{in: "a=1\nb=2 $\nc\n", want: 4},                 //goanalyzer:ignore rawstring
		{in: "a=1\nb=2 $\r\nc\n", want: 4},
		{in: "a=1\n# comment\n\n  x = y\n", want: -1}, //goanalyzer:ignore rawstring
		// The bytes before the text decide whether it starts a statement.
		{in: "\nb=2\n", want: -1},
		{in: "$\nb=2\n", want: -1},
		{in: "\r\nb=2\n", want: -1},
		{in: "x\r\nb=2\n", want: 3},
	} {
		if got := lastChunkBoundary([]byte(tc.in)); got != tc.want {
			t.Errorf("lastChunkBoundary(%q)=%d; want %d", tc.in, got, tc.want)
		}
	}
}

func TestParser_ZstdDeferBuildOrder(t *testing.T) {
	var f0 strings.Builder
	f0.WriteString("dir = out\n")
	for i := range 20000 {
		fmt.Fprintf(&f0, "v%d = val%d\n", i, i)
	}
	f1 := "build $dir/a.o: late_rule a.cc\nbuild b.o: late_rule b.cc\n"
	f2 := "rule late_rule\n  command = cc $in -o $out\n"

	plain := f0.String() + f1 + f2
	want := dumpGraph(t, writeFiles(t, map[string][]byte{"build.ninja": []byte(plain)}))

	var compressed []byte
	for _, part := range []string{f0.String(), f1, f2} {
		compressed = append(compressed, zstdEncodeAll(t, []byte(part), zstd.WithSingleSegment(true))...)
	}
	if !canStream(mustSplitZstdFrames(t, compressed), 0) {
		t.Fatal("compressed manifest isn't parsed frame by frame")
	}
	for range 10 {
		got := dumpGraph(t, writeFiles(t, map[string][]byte{"build.ninja": compressed}))
		if diff := cmp.Diff(want, got); diff != "" {
			t.Fatalf("graph diff (-want +got):\n%s", diff)
		}
	}
}

func TestParser_ZstdEmptyScopeMaps(t *testing.T) {
	src := []byte("build a: phony b\n")
	compressed := zstdEncodeAll(t, src, zstd.WithSingleSegment(true))
	if !canStream(mustSplitZstdFrames(t, compressed), 0) {
		t.Fatal("compressed manifest isn't parsed frame by frame")
	}
	dir := writeFiles(t, map[string][]byte{"build.ninja": compressed})
	state := NewState()
	p := NewManifestParser(state)
	p.SetWd(dir)
	if err := p.Load(t.Context(), "build.ninja"); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if state.scope.rules != nil {
		t.Errorf("state.scope.rules = %v; want nil for file with no rules", state.scope.rules)
	}
	if state.scope.bindings != nil {
		t.Errorf("state.scope.bindings = %v; want nil for file with no bindings", state.scope.bindings)
	}
	if _, ok := state.scope.lookupRule([]byte("phony")); !ok {
		t.Error("lookupRule(phony) = false; want true")
	}
	var sb strings.Builder
	state.scope.Print(&sb)
}

// zstdStreamFrame compresses data as one frame that omits FrameContentSize,
// even for small inputs, by flushing before closing the streaming writer.
func zstdStreamFrame(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enc.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := enc.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestCanStream_UnsizedFrames checks that canStream accepts frames without a
// declared content size as long as their block-header upper bound fits within
// streamMaxFrameSize, and rejects frames above the limit.
func TestCanStream_UnsizedFrames(t *testing.T) {
	// Pad a leading frame to >=256 bytes so zstdFrames emits a content size
	// for it, followed by a <256-byte trailing frame that omits the size.
	leading := bytes.Repeat([]byte("# pad\n"), 60)
	trailing := []byte("build out: phony in\n")
	trailingUnsized := zstdFrames(t, append(slices.Clone(leading), trailing...), len(leading))
	frames := mustSplitZstdFrames(t, trailingUnsized)
	if len(frames) != 2 || frames[0].size < 0 || frames[1].size >= 0 {
		t.Fatalf("frames = %+v; want [sized, unsized]", frames)
	}
	if !canStream(frames, 0) {
		t.Errorf("canStream(sized + unsized trailing) = false; want true")
	}

	// Multiple frames that all omit their content size.
	allUnsized := append(zstdStreamFrame(t, leading), zstdStreamFrame(t, trailing)...)
	frames = mustSplitZstdFrames(t, allUnsized)
	if len(frames) != 2 || frames[0].size >= 0 || frames[1].size >= 0 {
		t.Fatalf("allUnsized frames = %+v; want [unsized, unsized]", frames)
	}
	if !canStream(frames, 0) {
		t.Errorf("canStream(all unsized) = false; want true")
	}

	// A small compressible unsized frame (<256 bytes, WindowSize=1024) has
	// maxSize capped by h.WindowSize rather than zstdMaxBlockSize (128 KiB).
	smallCompressed := zstdEncodeAll(t, bytes.Repeat([]byte("build out: phony in\n"), 8))
	frames = mustSplitZstdFrames(t, smallCompressed)
	if len(frames) != 1 || frames[0].size >= 0 {
		t.Fatalf("smallCompressed frames = %+v; want 1 unsized frame", frames)
	}
	if frames[0].maxSize != 1024 {
		t.Errorf("smallCompressed maxSize = %d; want 1024 (compressed block capped by WindowSize)", frames[0].maxSize)
	}

	if canStream([]zstdFrame{{size: -1, maxSize: streamMaxFrameSize + 1}}, 0) {
		t.Errorf("canStream(unsized > max) = true; want false")
	}
	if canStream([]zstdFrame{{size: streamMaxFrameSize + 1, maxSize: streamMaxFrameSize + 1}}, 0) {
		t.Errorf("canStream(sized > max) = true; want false")
	}
	// Reject base positions that would overflow signed int at scope.end.
	if strconv.IntSize >= 64 {
		span := 1
		span <<= streamPosShift
		limit := math.MaxInt - span
		if canStream([]zstdFrame{{size: 16}}, limit+1) {
			t.Errorf("canStream(overflow base) = true; want false")
		}
		if !canStream([]zstdFrame{{size: 16}}, limit) {
			t.Errorf("canStream(max non-overflow base) = false; want true")
		}
	}
}

// TestState_StreamBufSizing checks that small frames allocate 256 KiB buffers
// instead of 2 MiB huge pages and that getStreamBuf reuses the smallest
// fitting pooled buffer.
func TestState_StreamBufSizing(t *testing.T) {
	s := NewState()
	defer s.Close()

	small := s.getStreamBuf(4 << 10)
	if got, want := cap(small), 256<<10; got != want {
		t.Fatalf("cap(small) = %d; want %d", got, want)
	}
	large := s.getStreamBuf(3 << 20)
	if got, want := cap(large), 4<<20; got != want {
		t.Fatalf("cap(large) = %d; want %d", got, want)
	}
	// Put small first and large last so LIFO order would hand out large;
	// best-fit should still pick small for a small request.
	s.putStreamBuf(small)
	s.putStreamBuf(large)

	gotSmall := s.getStreamBuf(8 << 10)
	if got, want := cap(gotSmall), 256<<10; got != want {
		t.Errorf("cap(gotSmall) = %d; want %d (best-fit reuse)", got, want)
	}
	gotLarge := s.getStreamBuf(3 << 20)
	if got, want := cap(gotLarge), 4<<20; got != want {
		t.Errorf("cap(gotLarge) = %d; want %d", got, want)
	}
	if got := len(s.allocs); got != 2 {
		t.Errorf("len(s.allocs) = %d; want 2", got)
	}
}

// TestParser_ZstdUnsizedFrames checks that manifests ending in an unsized
// <256-byte frame or made entirely of unsized frames stream and match plain.
func TestParser_ZstdUnsizedFrames(t *testing.T) {
	plain := map[string][]byte{}
	for name, content := range streamManifest {
		plain[name] = []byte(content)
	}
	want := dumpGraph(t, writeFiles(t, plain))

	// Choose a frame size for build.ninja that leaves a <256-byte remainder
	// so the final frame omits FrameContentSize under default zstd options.
	buildLen := len(plain["build.ninja"])
	if buildLen <= 300 {
		t.Fatalf("build.ninja length = %d; want > 300", buildLen)
	}
	trailingFrameSize := buildLen - 50

	for _, tc := range []struct {
		name     string
		compress func(t *testing.T, data []byte) []byte
	}{
		{
			name: "unsized_trailing_frame",
			compress: func(t *testing.T, data []byte) []byte {
				return zstdFrames(t, data, trailingFrameSize)
			},
		},
		{
			name: "all_unsized_frames",
			compress: func(t *testing.T, data []byte) []byte {
				mid := len(data) / 2
				return append(zstdStreamFrame(t, data[:mid]), zstdStreamFrame(t, data[mid:])...)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string][]byte{}
			for name, content := range plain {
				files[name] = tc.compress(t, content)
				frames := mustSplitZstdFrames(t, files[name])
				if frames[len(frames)-1].size >= 0 {
					t.Fatalf("%s last frame size = %d; want -1 (unsized)", name, frames[len(frames)-1].size)
				}
				if !canStream(frames, 0) {
					t.Fatalf("%s not parsed frame by frame", name)
				}
			}
			if diff := cmp.Diff(want, dumpGraph(t, writeFiles(t, files))); diff != "" {
				t.Fatalf("graph diff -want +got:\n%s", diff)
			}
		})
	}
}

// TestParseBuild_DeferredPoolNoArenaAlloc checks that parseBuild checks the
// build's pool before copying bindings into the chunk's arenas, so deferring
// or failing on an unknown pool leaves no wasted arena allocations.
func TestParseBuild_DeferredPoolNoArenaAlloc(t *testing.T) {
	setupChunk := func(t *testing.T, manifest string, withFrame bool) (*chunk, *Edge) {
		t.Helper()
		state := NewState()
		state.addPool(newPool("known_pool", 1))
		scope := newFileScope()
		fp := &fileParser{
			state: state,
			scope: scope,
			sema:  make(chan struct{}, 1),
			buf:   []byte(manifest),
		}
		fp.chunks = splitIntoNChunks(t.Context(), fp.buf, 1)
		if err := fp.parseChunks(t.Context()); err != nil {
			t.Fatalf("parseChunks: %v", err)
		}
		fp.alloc(t.Context())
		if err := fp.setup(t.Context()); err != nil {
			t.Fatalf("setup: %v", err)
		}
		ch := &fp.chunks[0]
		if withFrame {
			ch.frame = &frameParser{}
		}
		return ch, ch.edgeArena.new()
	}

	buildIdx := func(t *testing.T, ch *chunk) int {
		t.Helper()
		for i, st := range ch.statements {
			if st.t == statementBuild {
				return i
			}
		}
		t.Fatal("no build statement found")
		return -1
	}

	for _, tc := range []struct {
		name     string
		manifest string
	}{
		{
			name: "build_pool",
			manifest: `rule cc
  command = cc $cflags -c $in -o $out
build a.o: cc a.cc
  cflags = -O2
  pool = late_pool
`,
		},
		{
			name: "build_duplicate_pool_last_wins",
			manifest: `rule cc
  command = cc $cflags -c $in -o $out
build a.o: cc a.cc
  pool = known_pool
  cflags = -O2
  pool = late_pool
`,
		},
		{
			name: "rule_pool",
			manifest: `rule cc
  command = cc $cflags -c $in -o $out
  pool = late_pool
build a.o: cc a.cc
  cflags = -O2
`,
		},
		{
			name: "scope_pool",
			manifest: `pool=late_pool
rule cc
  command = cc $cflags -c $in -o $out
build a.o: cc a.cc
  cflags = -O2
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch, edge := setupChunk(t, tc.manifest, true)
			if _, err := ch.parseBuild(buildIdx(t, ch), edge); err != nil {
				t.Fatalf("parseBuild: %v", err)
			}
			if ch.deferred == nil || len(ch.deferred.edges) != 1 {
				t.Fatalf("deferred = %v; want 1 deferred edge", ch.deferred)
			}
			if got := len(ch.buildBytesArena.blocks); got != 0 {
				t.Errorf("buildBytesArena.blocks = %d; want 0", got)
			}
			if got := len(ch.freezeStmtsArena.blocks); got != 0 {
				t.Errorf("freezeStmtsArena.blocks = %d; want 0", got)
			}
			if edge.rule != nil || edge.scope != nil || edge.pool != nil || edge.env.buf != nil || edge.env.statements != nil {
				t.Errorf("deferred edge was partially populated: %+v", edge)
			}
		})
	}

	t.Run("build_empty_pool_overrides_rule_pool", func(t *testing.T) {
		manifest := `rule cc
  command = cc $cflags -c $in -o $out
  pool = late_pool
build a.o: cc a.cc
  cflags = -O2
  pool =
`
		ch, edge := setupChunk(t, manifest, true)
		if _, err := ch.parseBuild(buildIdx(t, ch), edge); err != nil {
			t.Fatalf("parseBuild: %v", err)
		}
		if ch.deferred != nil {
			t.Fatalf("build with empty pool override was deferred")
		}
		if edge.Pool() != defaultPool {
			t.Errorf("edge.Pool() = %v; want defaultPool", edge.Pool())
		}
	})

	t.Run("unknown_pool_error_no_arena_alloc", func(t *testing.T) {
		manifest := `rule cc
  command = cc $cflags -c $in -o $out
build a.o: cc a.cc
  cflags = -O2
  pool = late_pool
`
		ch, edge := setupChunk(t, manifest, false)
		_, err := ch.parseBuild(buildIdx(t, ch), edge)
		if err == nil || !strings.Contains(err.Error(), `unknown pool name "late_pool"`) {
			t.Fatalf("parseBuild err = %v; want unknown pool name \"late_pool\"", err)
		}
		if got := len(ch.buildBytesArena.blocks); got != 0 {
			t.Errorf("buildBytesArena.blocks = %d; want 0", got)
		}
		if got := len(ch.freezeStmtsArena.blocks); got != 0 {
			t.Errorf("freezeStmtsArena.blocks = %d; want 0", got)
		}
	})
}

// weakBindingPtrs returns weak pointers to e's per-build binding byte and
// statement backing blocks without keeping slice references in the caller.
func weakBindingPtrs(e *Edge) (weak.Pointer[byte], weak.Pointer[buildStmt]) {
	return weak.Make(&e.env.buf[0]), weak.Make(&e.env.statements[0])
}

// TestParser_ZstdReleaseBindingsReclaimsBlocks checks that per-build binding
// blocks are not shared across frames or subninja files, so ReleaseBindings on
// one file's edges allows their blocks to be collected while other frames and
// subninja files stay live.
func TestParser_ZstdReleaseBindingsReclaimsBlocks(t *testing.T) {
	// Emit 20 builds per frame with ~24-byte bindings each so both
	// buildBytesArena (256 -> 512 B, leaving 272 B >= 256 B free) and
	// freezeStmtsArena (16 -> 32 entries, leaving 28 >= 16 free) grow past
	// their initial blocks with spare tail capacity. A trailing statement in
	// frame0 keeps the 20 builds parsed in frame0 rather than carried out by
	// lastChunkBoundary.
	var f0 strings.Builder
	f0.WriteString("rule cc\n  command = cc $cflags -c $in -o $out\n")
	for i := range 20 {
		fmt.Fprintf(&f0, "build a%d.o: cc a%d.cc\n  cflags = -DA%02d -DFLAG\n", i, i, i)
	}
	f0.WriteString("build a_tail.o: cc a_tail.cc\n  cflags = -DTAIL\n")

	var f1 strings.Builder
	for i := range 20 {
		fmt.Fprintf(&f1, "build b%d.o: cc b%d.cc\n  cflags = -DB%02d -DFLAG\n", i, i, i)
	}
	f1.WriteString("subninja sub.ninja\n")

	sub := `build c.o: cc c.cc
  cflags = -DC
`
	buildCompressed := append(
		zstdEncodeAll(t, []byte(f0.String()), zstd.WithSingleSegment(true)),
		zstdEncodeAll(t, []byte(f1.String()), zstd.WithSingleSegment(true))...,
	)
	subCompressed := zstdEncodeAll(t, []byte(sub), zstd.WithSingleSegment(true))
	if !canStream(mustSplitZstdFrames(t, buildCompressed), 0) || !canStream(mustSplitZstdFrames(t, subCompressed), 0) {
		t.Fatal("manifests are not parsed frame by frame")
	}

	dir := writeFiles(t, map[string][]byte{
		"build.ninja": buildCompressed,
		"sub.ninja":   subCompressed,
	})
	state := NewState()
	p := NewManifestParser(state)
	p.SetWd(dir)
	if err := p.Load(t.Context(), "build.ninja"); err != nil {
		t.Fatalf("Load: %v", err)
	}

	edgeFor := func(path string) *Edge {
		t.Helper()
		n, ok := state.LookupNodeByPath(path)
		if !ok {
			t.Fatalf("missing node %q", path)
		}
		e, ok := n.InEdge()
		if !ok {
			t.Fatalf("missing inEdge for %q", path)
		}
		return e
	}

	// Verify reclamation in two phases: first release frame0 while frame1 and
	// sub.ninja stay live (catches same-file cross-frame sharing), then
	// release frame1 while sub.ninja stays live (catches cross-file sharing).
	type tracked struct {
		path  string
		wBuf  weak.Pointer[byte]
		wStmt weak.Pointer[buildStmt]
	}
	releaseAndCheck := func(phase string, edges []*Edge) {
		t.Helper()
		var checks []tracked
		for _, e := range edges {
			wBuf, wStmt := weakBindingPtrs(e)
			checks = append(checks, tracked{path: e.Outputs()[0].Path(), wBuf: wBuf, wStmt: wStmt})
			e.ReleaseBindings()
		}
		for range 5 {
			runtime.GC()
			allDead := true
			for _, c := range checks {
				if c.wBuf.Value() != nil || c.wStmt.Value() != nil {
					allDead = false
					break
				}
			}
			if allDead {
				break
			}
		}
		for _, c := range checks {
			if c.wBuf.Value() != nil {
				t.Errorf("%s: %s buildBytesArena block still alive after ReleaseBindings", phase, c.path)
			}
			if c.wStmt.Value() != nil {
				t.Errorf("%s: %s freezeStmtsArena block still alive after ReleaseBindings", phase, c.path)
			}
		}
	}

	var frame0Edges, frame1Edges []*Edge
	for i := range 20 {
		frame0Edges = append(frame0Edges, edgeFor(fmt.Sprintf("a%d.o", i)))
	}
	frame1Edges = append(frame1Edges, edgeFor("a_tail.o"))
	for i := range 20 {
		frame1Edges = append(frame1Edges, edgeFor(fmt.Sprintf("b%d.o", i)))
	}
	edgeC := edgeFor("c.o")

	releaseAndCheck("frame0", frame0Edges)
	if got := frame1Edges[1].Binding("command"); got != "cc -DB00 -DFLAG -c b0.cc -o b0.o" {
		t.Errorf("b0.o command = %q; want %q", got, "cc -DB00 -DFLAG -c b0.cc -o b0.o")
	}
	runtime.KeepAlive(frame1Edges)

	releaseAndCheck("frame1", frame1Edges)
	if got := edgeC.Binding("command"); got != "cc -DC -c c.cc -o c.o" {
		t.Errorf("c.o command = %q; want %q", got, "cc -DC -c c.cc -o c.o")
	}
	runtime.KeepAlive(edgeC)
	runtime.KeepAlive(state)
}

// TestParser_ZstdSharedValues checks that streamed zstd frames and subninja
// files share one interned copy of repeated variable values, both via
// ManifestParser.Load and when calling fileParser.parseFile directly with a
// nil valueTable.
func TestParser_ZstdSharedValues(t *testing.T) {
	// Put a trailing statement at the end of frame 0 so lastChunkBoundary
	// leaves f0_defines in frame 0 instead of carrying it into frame 1.
	f0 := `rule cc
  command = cc ${defines} -c ${in} -o ${out}
f0_defines = -DA=1 -DCOMMON=1
build f0_tail.o: cc f0_tail.cc
`
	f1 := `f1_defines = -DA=1 -DCOMMON=1
subninja a.ninja
subninja b.ninja
subninja c.ninja
`
	buildCompressed := append(
		zstdEncodeAll(t, []byte(f0), zstd.WithSingleSegment(true)),
		zstdEncodeAll(t, []byte(f1), zstd.WithSingleSegment(true))...,
	)
	aCompressed := zstdEncodeAll(t, []byte("defines = -DA=1 -DCOMMON=1\nbuild a.o: cc a.cc\n"), zstd.WithSingleSegment(true))
	bCompressed := zstdEncodeAll(t, []byte("defines = -DA=1 -DCOMMON=1\nbuild b.o: cc b.cc\n"), zstd.WithSingleSegment(true))
	cCompressed := zstdEncodeAll(t, []byte("defines = -DC=1\nbuild c.o: cc c.cc\n"), zstd.WithSingleSegment(true))

	buildFrames := mustSplitZstdFrames(t, buildCompressed)
	if len(buildFrames) != 2 || !canStream(buildFrames, 0) {
		t.Fatalf("build.ninja frames=%d streamable=%t; want 2 streamable frames", len(buildFrames), canStream(buildFrames, 0))
	}
	for name, data := range map[string][]byte{
		"a.ninja": aCompressed,
		"b.ninja": bCompressed,
		"c.ninja": cCompressed,
	} {
		if !canStream(mustSplitZstdFrames(t, data), 0) {
			t.Fatalf("%s is not parsed frame by frame", name)
		}
	}

	// Load the streamed manifests and confirm the intern table is released.
	dir := writeFiles(t, map[string][]byte{
		"build.ninja": buildCompressed,
		"a.ninja":     aCompressed,
		"b.ninja":     bCompressed,
		"c.ninja":     cCompressed,
	})
	state := NewState()
	p := NewManifestParser(state)
	p.SetWd(dir)
	if err := p.Load(t.Context(), "build.ninja"); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if p.values != nil {
		t.Errorf("ManifestParser.values not released after Load")
	}

	// Check backing-slice identity across frames and subninja files.
	lookupVar := func(out, name string) []byte {
		t.Helper()
		node, ok := state.LookupNodeByPath(out)
		if !ok {
			t.Fatalf("missing %s", out)
		}
		edge, ok := node.InEdge()
		if !ok {
			t.Fatalf("no in-edge for %s", out)
		}
		v, ok := edge.scope.lookupVar(-1, []byte(name))
		if !ok {
			t.Fatalf("no %s for %s", name, out)
		}
		return v.v
	}
	v0 := lookupVar("f0_tail.o", "f0_defines")
	v1 := lookupVar("f0_tail.o", "f1_defines")
	va := lookupVar("a.o", "defines")
	vb := lookupVar("b.o", "defines")
	vc := lookupVar("c.o", "defines")
	if &v0[0] != &v1[0] {
		t.Errorf("f0_defines and f1_defines across frames are separate copies; want one shared copy")
	}
	if &v0[0] != &va[0] || &va[0] != &vb[0] {
		t.Errorf("defines across streamed zstd files are separate copies; want one shared copy")
	}
	if string(vc) != "-DC=1" || &vc[0] == &va[0] {
		t.Errorf("defines of c.o = %q (shared=%t); want distinct %q", vc, &vc[0] == &va[0], "-DC=1")
	}

	// Verify direct fileParser.parseFile with a nil valueTable shares across frames.
	directData := append(
		zstdEncodeAll(t, []byte("d0 = -DSHARED=1\nd0_tail = 1\n"), zstd.WithSingleSegment(true)),
		zstdEncodeAll(t, []byte("d1 = -DSHARED=1\n"), zstd.WithSingleSegment(true))...,
	)
	directDir := writeFiles(t, map[string][]byte{"direct.ninja": directData})
	directState := NewState()
	defer directState.Close()
	directScope := newFileScope()
	fp := &fileParser{
		state: directState,
		scope: directScope,
		sema:  make(chan struct{}, 2),
		wd:    directDir,
	}
	if err := fp.parseFile(t.Context(), "direct.ninja"); err != nil {
		t.Fatalf("parseFile: %v", err)
	}
	d0, ok0 := directScope.lookupVar(-1, []byte("d0"))
	d1, ok1 := directScope.lookupVar(-1, []byte("d1"))
	if !ok0 || !ok1 {
		t.Fatalf("direct lookup ok=(%t, %t); want (true, true)", ok0, ok1)
	}
	if &d0.v[0] != &d1.v[0] {
		t.Errorf("direct fileParser d0 and d1 across frames are separate copies; want one shared copy")
	}
}
