// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package bytestreamio provides io interfaces on bytestream service.
package bytestreamio

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"strconv"
	"strings"

	pb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/encoding"
	grpcproto "google.golang.org/grpc/encoding/proto"
	"google.golang.org/grpc/mem"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// Exists checks for the existence of a resource by its resourceName.
func Exists(ctx context.Context, c pb.ByteStreamClient, resourceName string) error {
	rd, err := c.Read(ctx, &pb.ReadRequest{
		ResourceName: resourceName,
		ReadLimit:    1,
	}, grpc.StaticMethod())
	if err != nil {
		return err
	}
	_, err = rd.Recv()
	return err
}

// Open opens a reader on the bytestream for the resourceName.
// ctx will be used until the reader is closed.
func Open(ctx context.Context, c pb.ByteStreamClient, resourceName string) (*Reader, error) {
	rd, err := c.Read(ctx, &pb.ReadRequest{
		ResourceName: resourceName,
	}, grpc.StaticMethod(), grpc.ForceCodecV2(readCodec{}))
	if err != nil {
		return nil, err
	}
	return &Reader{
		rd: rd,
	}, nil
}

// Reader is a reader on bytestream and implements io.ReadCloser.
type Reader struct {
	rd   pb.ByteStream_ReadClient
	resp readResponse
	// size of data already read from the bytestream.
	size int64
}

// Read reads data from bytestream.
// The maximum data chunk size would be determined by server side.
func (r *Reader) Read(buf []byte) (int, error) {
	if r.rd == nil {
		return 0, errors.New("failed to read: bad Reader")
	}
	if r.resp.data.Remaining() == 0 {
		if err := r.rd.RecvMsg(&r.resp); err != nil {
			return 0, err
		}
	}
	// The data of a response may be empty, and then Read reads nothing.
	n, _ := r.resp.data.Read(buf)
	r.size += int64(n)
	return n, nil
}

// Close releases any unread gRPC receive buffers held by the reader.
func (r *Reader) Close() error {
	return r.resp.data.Close()
}

// readResponse is a ReadResponse whose data stays in the buffers that
// gRPC received it in, until Read copies it out.
type readResponse struct {
	data mem.Reader
}

// dataKey is the key that a ReadResponse's data field starts with.
var dataKey = protowire.EncodeTag(
	(&pb.ReadResponse{}).ProtoReflect().Descriptor().Fields().ByName("data").Number(),
	protowire.BytesType)

// unmarshal takes a reference to the data in msg, a ReadResponse in
// wire format.
func (r *readResponse) unmarshal(msg mem.BufferSlice) error {
	r.data.Reset(msg)
	if r.data.Remaining() == 0 {
		return nil
	}
	key, err := binary.ReadUvarint(&r.data)
	if err == nil && key == dataKey {
		var n uint64
		n, err = binary.ReadUvarint(&r.data)
		if err == nil && n == uint64(r.data.Remaining()) {
			return nil
		}
	}
	// Not just a data field: unmarshal it as proto does.
	var resp pb.ReadResponse
	if err := proto.Unmarshal(msg.Materialize(), &resp); err != nil {
		r.data.Close()
		return err
	}
	r.data.Reset(mem.BufferSlice{mem.SliceBuffer(resp.Data)})
	return nil
}

// readCodec marshals requests as the proto codec does, and unmarshals
// a readResponse without copying its data.
type readCodec struct{}

func (readCodec) Marshal(v any) (mem.BufferSlice, error) {
	return encoding.GetCodecV2(grpcproto.Name).Marshal(v)
}

func (readCodec) Unmarshal(msg mem.BufferSlice, v any) error {
	r, ok := v.(*readResponse)
	if !ok {
		return fmt.Errorf("bytestreamio: can't unmarshal into %T", v)
	}
	return r.unmarshal(msg)
}

// Name returns no name so requests keep the content type
// "application/grpc"; RBE rejects "application/grpc+proto".
func (readCodec) Name() string {
	return ""
}

// Size reports read size by Read.
func (r *Reader) Size() int64 {
	return r.size
}

// Create creates a writer on the bytestream for resourceName.
// ctx will be used until the writer is closed.
func Create(ctx context.Context, c pb.ByteStreamClient, resourceName, name string) (*Writer, error) {
	sizeStr := path.Base(resourceName)
	size, err := strconv.ParseInt(sizeStr, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("bad size in resource name %q: %v", resourceName, err)
	}
	wr, err := c.Write(ctx, grpc.StaticMethod())
	if err != nil {
		return nil, err
	}
	return &Writer{
		name:    name,
		resname: resourceName,
		size:    size,
		wr:      wr,
	}, nil
}

// Writer is a writer on bytestream, and implemnets io.Writer.
type Writer struct {
	name    string // data source name
	resname string // resource name for upload destination
	size    int64
	wr      pb.ByteStream_WriteClient
	offset  int64

	// bytestream server will accept blobs by partial upload if
	// the same blobs are already uploaded by io.EOF of Send.
	// then, ok becomes true and we don't need to Send the rest of
	// data, so Write just returns success.  Close issues
	// CloseAndRecv and doesn't check offset.
	ok bool
}

// ErrBadCommittedSize is an error when committed size doesn't match.
type BadCommittedSizeError struct {
	CommittedSize int64
	Offset        int64
	Size          int64
	Name          string
}

func (e BadCommittedSizeError) Error() string {
	return fmt.Sprintf("unexpected committed_size=%d offset=%d size=%d for %s", e.CommittedSize, e.Offset, e.Size, e.Name)
}

// Write writes data to bytestream.
// The maximum data chunk size would be determined by server side,
// so don't pass larger chunk than maximum data chunk size.
func (w *Writer) Write(buf []byte) (int, error) {
	if w.wr == nil {
		return 0, errors.New("failed to write: bad Writer")
	}
	if w.ok {
		return len(buf), nil
	}
	n := len(buf)
	p := 0
	const streamBufSize = 2 * 1024 * 1024 // 2MB, since grpc default max recv size is 4MB.
	for p < n {
		bufsize := min(len(buf[p:]), streamBufSize)
		err := w.wr.Send(&pb.WriteRequest{
			ResourceName: w.resname,
			WriteOffset:  w.offset,
			Data:         buf[p : p+bufsize],
		})
		if errors.Is(err, io.EOF) {
			// the blob already stored in CAS.
			w.ok = true
			slog.InfoContext(w.wr.Context(), "bytestream write got EOF", "resource", w.resname, "name", w.name, "offset", w.offset, "err", err)
			return n, nil
		}
		if err != nil {
			return p, fmt.Errorf("failed to send for %s: %w", w.name, err)
		}
		w.offset += int64(bufsize)
		p += bufsize
	}
	return n, nil
}

// Close closes the writer.
func (w *Writer) Close() error {
	if w.wr == nil {
		return errors.New("bad Writer")
	}
	if !w.ok {
		// The service will not view the resource as 'complete'
		// until the client has sent a 'WriteRequest' with 'FinishWrite'
		// set to 'true'.
		err := w.wr.Send(&pb.WriteRequest{
			ResourceName: w.resname,
			WriteOffset:  w.offset,
			FinishWrite:  true,
			// The client may leave 'data' empty.
		})
		if errors.Is(err, io.EOF) {
			// The server ended the stream, for example because another
			// upload of the blob completed. CloseAndRecv gets its response.
			slog.InfoContext(w.wr.Context(), "bytestream write got EOF at finish", "resource", w.resname, "name", w.name, "err", err)
		} else if err != nil {
			return fmt.Errorf("failed to finish for %s: %w", w.name, err)
		}
	}
	res, err := w.wr.CloseAndRecv()
	if err != nil {
		// TODO(yannic): Handle `ALREADY_EXISTS`.
		return fmt.Errorf("failed to close for %s: %w", w.name, err)
	}

	// Verify the committed size from the server is what we expect.
	//
	// For uncompressed blobs, `committed_size` is expected to always be `size`,
	// even if we end up not uploading all chunks because there was a concurrent
	// upload (possibly from another machine) that "won" uploading and the
	// server deduplicated the request. `res.CommittedSize == w.size` always
	// holds.
	//
	// For compressed uploads, the server may report:
	//
	//   - `w.size`: the size of the blob once decompressed, as RBE does.
	//
	//   - `w.offset`: the compressed bytes it consumed, as most other
	//     servers do, if it didn't end the upload early.
	//
	//   - -1: another upload of the blob completed, so the server ended this
	//     one early, as the spec asks. Buildfarm reports -1 for every
	//     compressed upload.
	//
	// See https://github.com/bazelbuild/remote-apis/blob/e94a7ece2a1e8da1dcf278a0baf2edfe7baafb94/build/bazel/remote/execution/v2/remote_execution.proto#L277-L284

	compressed := strings.Contains(w.resname, "compressed-blobs")
	switch {
	case res.CommittedSize == w.size:
		return nil

	case compressed && res.CommittedSize == -1:
		return nil

	case compressed && !w.ok && res.CommittedSize == w.offset:
		return nil

	default:
		return BadCommittedSizeError{
			CommittedSize: res.CommittedSize,
			Offset:        w.offset,
			Size:          w.size,
			Name:          w.name,
		}
	}
}
