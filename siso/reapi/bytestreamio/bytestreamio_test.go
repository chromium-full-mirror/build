// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package bytestreamio

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"path"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/google/go-cmp/cmp"
	pb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/experimental"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

type stubByteStreamReadClient struct {
	pb.ByteStreamClient
	resourceName string
	data         []byte
	chunksize    int
	readLimit    int64
	callOpts     []grpc.CallOption
}

func (c *stubByteStreamReadClient) Read(ctx context.Context, req *pb.ReadRequest, opts ...grpc.CallOption) (pb.ByteStream_ReadClient, error) {
	if req.ResourceName != c.resourceName {
		return nil, fmt.Errorf("bad resource name: %q; want %q", req.ResourceName, c.resourceName)
	}
	if req.ReadOffset != 0 {
		return nil, fmt.Errorf("bad read offset=%d; want=%d", req.ReadOffset, 0)
	}
	if req.ReadLimit != c.readLimit {
		return nil, fmt.Errorf("bad read limit=%d; want=%d", req.ReadLimit, c.readLimit)
	}
	c.callOpts = opts
	return &stubReadClient{
		c: c,
	}, nil
}

func hasStaticMethod(opts []grpc.CallOption) bool {
	for _, opt := range opts {
		if _, ok := opt.(grpc.StaticMethodCallOption); ok {
			return true
		}
	}
	return false
}

type stubReadClient struct {
	pb.ByteStream_ReadClient
	c      *stubByteStreamReadClient
	offset int
}

// RecvMsg hands the next response to m in wire format, as gRPC does.
func (r *stubReadClient) RecvMsg(m any) error {
	resp, err := r.Recv()
	if err != nil {
		return err
	}
	b, err := proto.Marshal(resp)
	if err != nil {
		return err
	}
	return readCodec{}.Unmarshal(mem.BufferSlice{mem.SliceBuffer(b)}, m)
}

func (r *stubReadClient) Recv() (*pb.ReadResponse, error) {
	if r.offset >= len(r.c.data) {
		return nil, io.EOF
	}
	data := r.c.data[r.offset:]
	if len(data) > r.c.chunksize {
		data = data[:r.c.chunksize]
	}
	r.offset += len(data)
	return &pb.ReadResponse{
		Data: data,
	}, nil
}

func TestReader(t *testing.T) {
	t.Parallel()
	const chunksize = 8192
	const bufsize = 1024
	data := make([]byte, 4*1024*1024)
	_, err := rand.Read(data)
	if err != nil {
		t.Fatal(err)
	}

	resourceName := fmt.Sprintf("resource-name/%d", len(data))
	c := &stubByteStreamReadClient{
		resourceName: resourceName,
		data:         data,
		chunksize:    chunksize,
	}
	ctx := t.Context()

	r, err := Open(ctx, c, resourceName)
	if err != nil {
		t.Fatal(err)
	}
	if !hasStaticMethod(c.callOpts) {
		t.Error("Open did not pass grpc.StaticMethod()")
	}
	var out bytes.Buffer
	if bytes.Equal(out.Bytes(), data) {
		t.Fatal("data setup failed")
	}

	buf := make([]byte, bufsize)
	_, err = io.CopyBuffer(&out, r, buf)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), data) {
		t.Errorf("read doesn't match: (-want +got)\n%s", cmp.Diff(data, out.Bytes()))
	}
}

func TestExists(t *testing.T) {
	t.Parallel()
	c := &stubByteStreamReadClient{
		resourceName: "resource-name/1",
		data:         []byte{0},
		chunksize:    1,
		readLimit:    1,
	}
	if err := Exists(t.Context(), c, c.resourceName); err != nil {
		t.Fatal(err)
	}
	if !hasStaticMethod(c.callOpts) {
		t.Error("Exists did not pass grpc.StaticMethod()")
	}
}

type stubByteStreamWriteClient struct {
	pb.ByteStreamClient
	resourceName  string
	buf           bytes.Buffer
	chunksize     int
	alreadyExists bool
	finished      bool
	committedSize *int64
	callOpts      []grpc.CallOption
}

func (c *stubByteStreamWriteClient) Write(ctx context.Context, opts ...grpc.CallOption) (pb.ByteStream_WriteClient, error) {
	c.callOpts = opts
	return &stubWriteClient{
		c: c,
	}, nil
}

type stubWriteClient struct {
	pb.ByteStream_WriteClient
	c *stubByteStreamWriteClient
}

func (*stubWriteClient) Context() context.Context {
	return context.Background()
}

func (w *stubWriteClient) Send(req *pb.WriteRequest) error {
	if req.ResourceName != w.c.resourceName {
		return fmt.Errorf("bad resource name: %q; want %q", req.ResourceName, w.c.resourceName)
	}
	if w.c.finished {
		return errors.New("bad write to finished client")
	}
	if req.WriteOffset != int64(w.c.buf.Len()) {
		return fmt.Errorf("bad write offset=%d; want=%d", req.WriteOffset, w.c.buf.Len())
	}
	if req.FinishWrite {
		w.c.finished = true
	}
	if len(req.Data) > w.c.chunksize {
		return fmt.Errorf("too large data=%d. chunksize=%d", len(req.Data), w.c.chunksize)
	}
	w.c.buf.Write(req.Data) // err is always nil.
	if w.c.alreadyExists {
		return io.EOF
	}
	return nil
}

func (w *stubWriteClient) CloseAndRecv() (*pb.WriteResponse, error) {
	if w.c.committedSize != nil {
		return &pb.WriteResponse{
			CommittedSize: *w.c.committedSize,
		}, nil
	}

	sizeStr := path.Base(w.c.resourceName)
	size, err := strconv.ParseInt(sizeStr, 10, 64)
	if err != nil {
		return nil, err
	}
	return &pb.WriteResponse{
		CommittedSize: size,
	}, nil
}

// to hide WriteTo.
type bytesReader struct {
	r *bytes.Reader
}

func (r bytesReader) Read(buf []byte) (int, error) {
	return r.r.Read(buf)
}

func TestWriter(t *testing.T) {
	t.Parallel()
	const chunksize = 8192
	const bufsize = 1024

	data := make([]byte, 4*1024*1024)
	_, err := rand.Read(data)
	if err != nil {
		t.Fatal(err)
	}

	resourceName := fmt.Sprintf("resource-name/%d", len(data))
	c := &stubByteStreamWriteClient{
		resourceName: resourceName,
		chunksize:    chunksize,
	}
	if bytes.Equal(c.buf.Bytes(), data) {
		t.Fatalf("data setup failed")
	}
	ctx := t.Context()

	w, err := Create(ctx, c, resourceName, "testdata")
	if err != nil {
		t.Fatal(err)
	}
	if !hasStaticMethod(c.callOpts) {
		t.Error("Create did not pass grpc.StaticMethod()")
	}
	buf := make([]byte, bufsize)
	_, err = io.CopyBuffer(w, bytesReader{bytes.NewReader(data)}, buf)
	if err != nil {
		w.Close()
		t.Fatal(err)
	}
	err = w.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !c.finished {
		t.Errorf("write not finished")
	}
	if c.buf.Len() != len(data) {
		t.Errorf("write len=%d; want=%d", c.buf.Len(), len(data))
	}
	if !bytes.Equal(c.buf.Bytes(), data) {
		t.Errorf("write doesn't match: (-want +got)\n%s", cmp.Diff(data, c.buf.Bytes()))
	}
}

func TestWriterAlreadyExists(t *testing.T) {
	t.Parallel()
	const chunksize = 8192
	const bufsize = 1024

	data := make([]byte, 4*1024*1024)
	_, err := rand.Read(data)
	if err != nil {
		t.Fatal(err)
	}

	resourceName := fmt.Sprintf("resource-name/%d", len(data))
	c := &stubByteStreamWriteClient{
		resourceName:  resourceName,
		chunksize:     chunksize,
		alreadyExists: true,
	}
	if bytes.Equal(c.buf.Bytes(), data) {
		t.Fatalf("data setup failed")
	}
	ctx := t.Context()

	w, err := Create(ctx, c, resourceName, "testdata")
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, bufsize)
	_, err = io.CopyBuffer(w, bytesReader{bytes.NewReader(data)}, buf)
	if err != nil {
		w.Close()
		t.Fatal(err)
	}
	err = w.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !w.ok {
		t.Errorf("writer.ok=%t; want=true", w.ok)
	}
	if c.buf.Len() == len(data) {
		t.Errorf("write len=%d << %d", c.buf.Len(), len(data))
	}
	if bytes.Equal(c.buf.Bytes(), data) {
		t.Errorf("write match? should not match for already exists resource")
	}
}

func TestWriterCompressed(t *testing.T) {
	t.Parallel()
	const chunksize = 8192
	const bufsize = 1024

	data := make([]byte, 4*1024*1024)
	_, err := rand.Read(data)
	if err != nil {
		t.Fatal(err)
	}

	compressedData := data[:len(data)/2]
	committedSize := int64(len(data))

	resourceName := fmt.Sprintf("resource-name/%d", len(data))
	c := &stubByteStreamWriteClient{
		resourceName:  resourceName,
		chunksize:     chunksize,
		committedSize: &committedSize,
	}
	if bytes.Equal(c.buf.Bytes(), compressedData) {
		t.Fatalf("data setup failed")
	}
	ctx := t.Context()

	w, err := Create(ctx, c, resourceName, "testdata")
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, bufsize)
	_, err = io.CopyBuffer(w, bytesReader{bytes.NewReader(compressedData)}, buf)
	if err != nil {
		w.Close()
		t.Fatal(err)
	}
	err = w.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !c.finished {
		t.Errorf("write not finished")
	}
	if c.buf.Len() != len(compressedData) {
		t.Errorf("write len=%d; want=%d", c.buf.Len(), len(data))
	}
	if !bytes.Equal(c.buf.Bytes(), compressedData) {
		t.Errorf("write doesn't match: (-want +got)\n%s", cmp.Diff(data, c.buf.Bytes()))
	}
}

func TestWriterAlreadyExistsCompressed(t *testing.T) {
	t.Parallel()
	const chunksize = 8192
	const bufsize = 10

	data := make([]byte, 4*1024*1024)
	_, err := rand.Read(data)
	if err != nil {
		t.Fatal(err)
	}

	compressedData := data[:len(data)/2]
	committedSize := int64(-1)

	resourceName := fmt.Sprintf("resource-name/compressed-blobs/%d", len(data))
	c := &stubByteStreamWriteClient{
		resourceName:  resourceName,
		chunksize:     chunksize,
		alreadyExists: true,
		committedSize: &committedSize,
	}
	if bytes.Equal(c.buf.Bytes(), compressedData) {
		t.Fatalf("data setup failed")
	}
	ctx := t.Context()

	w, err := Create(ctx, c, resourceName, "testdata")
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, bufsize)
	_, err = io.CopyBuffer(w, bytesReader{bytes.NewReader(compressedData)}, buf)
	if err != nil {
		w.Close()
		t.Fatal(err)
	}
	err = w.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !w.ok {
		t.Errorf("writer.ok=%t; want=true", w.ok)
	}
	if c.buf.Len() == len(compressedData) {
		t.Errorf("write len=%d << %d", c.buf.Len(), len(compressedData))
	}
	if bytes.Equal(c.buf.Bytes(), compressedData) {
		t.Errorf("write match? should not match for already exists resource")
	}
}

// TestWriterAlreadyExistsCompressedOffset checks that a compressed upload
// that the server ended early doesn't take the bytes sent until then as
// committed_size.
func TestWriterAlreadyExistsCompressedOffset(t *testing.T) {
	t.Parallel()
	resourceName := "resource-name/compressed-blobs/100"
	committedSize := int64(0)
	c := &stubByteStreamWriteClient{
		resourceName:  resourceName,
		chunksize:     8192,
		alreadyExists: true,
		committedSize: &committedSize,
	}
	w, err := Create(t.Context(), c, resourceName, "testdata")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(make([]byte, 50)); err != nil {
		t.Fatal(err)
	}
	if !w.ok || w.offset != committedSize {
		t.Fatalf("writer.ok=%t offset=%d; want true, %d", w.ok, w.offset, committedSize)
	}
	var serr BadCommittedSizeError
	if err := w.Close(); !errors.As(err, &serr) {
		t.Errorf("Close()=%v; want BadCommittedSizeError", err)
	}
}

// countingPool counts returned buffers and poisons them to catch reads after Free.
type countingPool struct {
	puts atomic.Int32
}

func (p *countingPool) Get(n int) *[]byte {
	b := make([]byte, n)
	return &b
}

func (p *countingPool) Put(b *[]byte) {
	for i := range *b {
		(*b)[i] = 0xff
	}
	p.puts.Add(1)
}

// splitMsg returns msg in buffers of size bytes from pool, as gRPC
// receives a message in frames, and how many of them go back to pool
// when freed: mem doesn't pool buffers of at most 1 KiB.
func splitMsg(msg []byte, size int, pool mem.BufferPool) (mem.BufferSlice, int) {
	var bufs mem.BufferSlice
	pooled := 0
	for len(msg) > 0 {
		n := min(size, len(msg))
		b := pool.Get(n)
		copy(*b, msg[:n])
		bufs = append(bufs, mem.NewBuffer(b, pool))
		if !mem.IsBelowBufferPoolingThreshold(n) {
			pooled++
		}
		msg = msg[n:]
	}
	return bufs, pooled
}

func TestReadResponseUnmarshal(t *testing.T) {
	t.Parallel()
	payload := make([]byte, 300_000)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	marshal := func(data []byte) []byte {
		b, err := proto.Marshal(&pb.ReadResponse{Data: data})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	const pooledSize = 20 << 10
	unknownField := protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 7)
	for _, tc := range []struct {
		name    string
		msg     []byte
		want    []byte
		wantErr bool
	}{
		{name: "empty", msg: nil, want: nil},
		{name: "one_byte", msg: marshal(payload[:1]), want: payload[:1]},
		{name: "1-byte_length", msg: marshal(payload[:127]), want: payload[:127]},
		{name: "2-byte_length", msg: marshal(payload[:128]), want: payload[:128]},
		{name: "large", msg: marshal(payload), want: payload},
		{name: "unknown_field_first", msg: append(unknownField, marshal(payload[:pooledSize])...), want: payload[:pooledSize]},
		{name: "unknown_field_last", msg: append(marshal(payload[:pooledSize]), unknownField...), want: payload[:pooledSize]},
		{name: "data_twice", msg: append(marshal(payload[:10]), marshal(payload[10:pooledSize])...), want: payload[10:pooledSize]},
		{name: "truncated", msg: marshal(payload[:pooledSize])[:pooledSize-1], wantErr: true},
	} {
		for _, size := range []int{1, 3, 16 << 10, 1 << 20} {
			pool := &countingPool{}
			msg, pooled := splitMsg(tc.msg, size, pool)
			var resp readResponse
			err := readCodec{}.Unmarshal(msg, &resp)
			// gRPC frees its references when Unmarshal returns.
			msg.Free()
			if tc.wantErr {
				if err == nil {
					t.Errorf("%s in %d-byte buffers: Unmarshal succeeded; want an error", tc.name, size)
				}
				if n := int(pool.puts.Load()); n != pooled {
					t.Errorf("%s in %d-byte buffers: %d of %d buffers given back after error", tc.name, size, n, pooled)
				}
				continue
			}
			if err != nil {
				t.Errorf("%s in %d-byte buffers: Unmarshal: %v", tc.name, size, err)
				continue
			}
			got, err := io.ReadAll(&resp.data)
			if err != nil || !bytes.Equal(got, tc.want) {
				t.Errorf("%s in %d-byte buffers: data = %d bytes, %v; want %d bytes", tc.name, size, len(got), err, len(tc.want))
			}
			if n := int(pool.puts.Load()); n != pooled {
				t.Errorf("%s in %d-byte buffers: %d of %d buffers given back after reading the data", tc.name, size, n, pooled)
			}
		}
	}
}

// byteStreamServer sends the data of the resource it is asked for in
// the chunks given, and rejects requests without content-type
// "application/grpc" as RBE does.
type byteStreamServer struct {
	pb.UnimplementedByteStreamServer
	resourceName string
	chunks       [][]byte
}

func (s *byteStreamServer) Read(req *pb.ReadRequest, stream pb.ByteStream_ReadServer) error {
	md, _ := metadata.FromIncomingContext(stream.Context())
	if ct := md.Get("content-type"); !slices.Equal(ct, []string{"application/grpc"}) {
		return status.Errorf(codes.Unimplemented, "unexpected content-type %q", ct)
	}
	if req.ResourceName != s.resourceName {
		return status.Errorf(codes.NotFound, "resource %q; want %q", req.ResourceName, s.resourceName)
	}
	for _, chunk := range s.chunks {
		if err := stream.Send(&pb.ReadResponse{Data: chunk}); err != nil {
			return err
		}
	}
	return nil
}

// dialByteStream serves srv over an in-memory connection and returns a
// client of it.
func dialByteStream(t *testing.T, srv pb.ByteStreamServer, opts ...grpc.DialOption) pb.ByteStreamClient {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	s := grpc.NewServer()
	pb.RegisterByteStreamServer(s, srv)
	go s.Serve(lis)
	t.Cleanup(s.Stop)
	dialOpts := append([]grpc.DialOption{
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	}, opts...)
	conn, err := grpc.NewClient("passthrough:///bufnet", dialOpts...)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return pb.NewByteStreamClient(conn)
}

func TestReaderClose(t *testing.T) {
	t.Parallel()
	raw, err := proto.Marshal(&pb.ReadResponse{Data: make([]byte, 20<<10)})
	if err != nil {
		t.Fatal(err)
	}
	pool := &countingPool{}
	msg, pooled := splitMsg(raw, 16<<10, pool)
	var r Reader
	if err := (readCodec{}).Unmarshal(msg, &r.resp); err != nil {
		t.Fatal(err)
	}
	msg.Free()
	if n := int(pool.puts.Load()); n != 0 {
		t.Fatalf("%d buffers given back before Close; want 0", n)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if n := int(pool.puts.Load()); n != pooled {
		t.Errorf("%d of %d buffers given back after Close", n, pooled)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestReaderOverGRPC(t *testing.T) {
	t.Parallel()
	data := make([]byte, 5<<20)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	srv := &byteStreamServer{
		resourceName: "instance/blobs/hash/5242880",
		// An empty chunk, chunks of a few frames and one of many.
		chunks: [][]byte{data[:100], {}, data[100 : 64<<10], data[64<<10 : 3<<20], data[3<<20:]},
	}
	pool := &countingPool{}
	c := dialByteStream(t, srv, experimental.WithBufferPool(pool))

	r, err := Open(t.Context(), c, srv.resourceName)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer r.Close()
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Errorf("read %d bytes that don't match the %d bytes sent", len(got), len(data))
	}
	if r.Size() != int64(len(data)) {
		t.Errorf("Size() = %d; want %d", r.Size(), len(data))
	}
	if pool.puts.Load() == 0 {
		t.Error("buffer pool received 0 puts; expected gRPC receive buffers to be pooled and returned")
	}
}
