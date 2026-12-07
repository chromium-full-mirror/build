// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blobstore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"

	"github.com/klauspost/compress/zstd"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/server"
)

// FindMissingBlobs implements the ContentAddressableStorage.FindMissingBlobs RPC.
func (s *Service) FindMissingBlobs(ctx context.Context, request *repb.FindMissingBlobsRequest) (resp *repb.FindMissingBlobsResponse, err error) {
	// Log the outcome on return. Take the request size first, because the
	// filtering below shrinks request.BlobDigests to the missing blobs.
	numBlobs := len(request.BlobDigests)
	defer func() {
		if err != nil {
			slog.Error("FindMissingBlobs", "blobs", numBlobs, "error", err)
		} else {
			slog.Info("FindMissingBlobs", "blobs", numBlobs, "missing", len(resp.MissingBlobDigests))
		}
	}()

	// Resolve the request-level digest function once; per-digest inference
	// from the hash length only remains for UNKNOWN.
	reqFn, err := s.config.ResolveFunction(request.DigestFunction)
	if err != nil {
		return nil, err
	}

	// Filter the list in place so that only the missing blobs remain. With
	// virtual presence or the dedupe checker, validate all digests first and
	// process the batch under a single lock acquisition.
	if s.vp != nil || s.dc != nil {
		invID := server.InvocationID(ctx)
		keys := make([]blobKey, len(request.BlobDigests))
		for i, d := range request.BlobDigests {
			fn, dg, err := s.config.ResolveWith(reqFn, d)
			if err != nil {
				return nil, err
			}
			keys[i] = blobKey{fn, dg}
		}
		if s.dc != nil {
			for _, dg := range s.dc.noteKeys(invID, keys, false) {
				slog.Error("strict dedupe: FindMissingBlobs queried same blob twice", "digest", dg, "tool_invocation_id", invID)
			}
		}
		n := 0
		if s.vp != nil {
			present := s.vp.hasKeys(invID, request.InstanceName, keys)
			for i, ok := range present {
				if !ok {
					request.BlobDigests[n] = request.BlobDigests[i]
					n++
				}
			}
		} else {
			for i, k := range keys {
				if !s.cas.Has(k.fn, k.d) {
					request.BlobDigests[n] = request.BlobDigests[i]
					n++
				}
			}
		}
		request.BlobDigests = request.BlobDigests[:n]
	} else {
		n := 0
		for _, d := range request.BlobDigests {
			fn, dg, err := s.config.ResolveWith(reqFn, d)
			if err != nil {
				return nil, err
			}
			if !s.cas.Has(fn, dg) {
				request.BlobDigests[n] = d
				n++
			}
		}
		request.BlobDigests = request.BlobDigests[:n]
	}

	// Return the list of missing blobs to the client.
	return &repb.FindMissingBlobsResponse{
		MissingBlobDigests: request.BlobDigests,
	}, nil
}

// BatchUpdateBlobs implements the ContentAddressableStorage.BatchUpdateBlobs RPC.
func (s *Service) BatchUpdateBlobs(ctx context.Context, request *repb.BatchUpdateBlobsRequest) (resp *repb.BatchUpdateBlobsResponse, err error) {
	defer func() {
		if err != nil {
			slog.Error("BatchUpdateBlobs", "blobs", len(request.Requests), "error", err)
		} else {
			slog.Info("BatchUpdateBlobs", "blobs", len(request.Requests))
		}
	}()

	// Resolve the request-level digest function once. It may be UNKNOWN even
	// for a spec-compliant SHA-1 request; the function is then inferred per
	// digest from the hash length.
	reqFn, err := s.config.ResolveFunction(request.DigestFunction)
	if err != nil {
		return nil, err
	}

	// Enforce the max batch total size limit. Ignore negative sizes, which
	// per-blob validation rejects below, so they can't cancel out large
	// positive sizes, and guard against int64 overflow.
	if s.config.MaxBatchTotalSizeBytes > 0 {
		var totalSize int64
		for _, blob := range request.Requests {
			if sz := blob.GetDigest().GetSizeBytes(); sz > 0 {
				if sz > s.config.MaxBatchTotalSizeBytes-totalSize {
					return nil, status.Errorf(codes.InvalidArgument, "total batch size exceeds the maximum allowed %d bytes", s.config.MaxBatchTotalSizeBytes)
				}
				totalSize += sz
			}
		}
	}

	// Prepare a response that we can fill in.
	response := &repb.BatchUpdateBlobsResponse{
		Responses: make([]*repb.BatchUpdateBlobsResponse_Response, 0, len(request.Requests)),
	}

	// Store each blob and report its outcome in its own response. With
	// virtual presence, each stored blob becomes present in the client's
	// view, and with the dedupe checker, each stored blob that the
	// invocation uploaded before is logged.
	var invID string
	if s.vp != nil || s.dc != nil {
		invID = server.InvocationID(ctx)
	}
	var uploaded []blobKey
	for _, blob := range request.Requests {
		// Add the blob's response. Each outcome below sets its status.
		r := &repb.BatchUpdateBlobsResponse_Response{Digest: blob.Digest}
		response.Responses = append(response.Responses, r)

		// Parse the digest with the request's function.
		fn, expectedDigest, err := s.config.ResolveWith(reqFn, blob.Digest)
		if err != nil {
			r.Status = status.Convert(err).Proto()
			continue
		}

		// Decompress the data.
		var data []byte
		switch blob.Compressor {
		case repb.Compressor_IDENTITY:
			data = blob.Data
		case repb.Compressor_ZSTD:
			decoded, err := s.decodeBatchBlob(blob.Data, expectedDigest.SizeBytes)
			if err != nil {
				r.Status = status.Newf(codes.InvalidArgument, "failed to decompress blob: %v", err).Proto()
				continue
			}
			data = decoded
		default:
			r.Status = status.New(codes.InvalidArgument, "unsupported compression algorithm").Proto()
			continue
		}

		// Check the claimed digest before the Put, so that the CAS never
		// stores a rejected blob.
		if actualDigest := fn.FromBytes(data); actualDigest != expectedDigest {
			r.Status = status.Newf(codes.InvalidArgument, "digest does not match data (expected %s, actual %s)", expectedDigest, actualDigest).Proto()
			continue
		}

		// Store the blob without hashing it a second time. putVerified
		// doesn't write a blob that the CAS already has.
		if err := s.cas.putVerified(fn, expectedDigest, data); err != nil {
			// Log the failure, which the client sees only in this blob's
			// status.
			slog.Error("failed to store blob", "digest", expectedDigest, "error", err)
			r.Status = status.Newf(codes.Internal, "could not store blob in CAS: %v", err).Proto()
			continue
		}
		if s.vp != nil || s.dc != nil {
			uploaded = append(uploaded, blobKey{fn, expectedDigest})
		}

		r.Status = status.New(codes.OK, "").Proto()
	}
	if len(uploaded) > 0 {
		if s.vp != nil {
			s.vp.markPresentKeys(invID, request.InstanceName, uploaded)
		}
		if s.dc != nil {
			for _, dg := range s.dc.noteKeys(invID, uploaded, true) {
				slog.Error("strict dedupe: BatchUpdateBlobs uploaded same blob twice", "digest", dg, "tool_invocation_id", invID)
			}
		}
	}

	// Return the response to the client.
	return response, nil
}

// maxZstdRatio bounds how far zstd data expands: a 4-byte RLE block
// decompresses to at most 128 KiB.
const maxZstdRatio = 128 * 1024 / 4

// decodeBatchBlob decompresses data, the zstd stream of a blob of the given
// size, and fails once it decompresses to more.
func (s *Service) decodeBatchBlob(data []byte, size int64) ([]byte, error) {
	// Reject a size that data can't reach before allocating it.
	if size > int64(len(data))*maxZstdRatio {
		return nil, fmt.Errorf("%d bytes of zstd data can't decompress to %d bytes", len(data), size)
	}

	// The decoders' cap limit stops DecodeAll at the buffer's capacity.
	decoder, pooled := s.acquireDecoder(size)
	defer s.releaseDecoder(decoder, pooled)
	decoded, err := decoder.DecodeAll(data, make([]byte, 0, size))
	if errors.Is(err, zstd.ErrDecoderSizeExceeded) {
		return nil, fmt.Errorf("data decompresses to more than %d bytes", size)
	}
	return decoded, err
}

// minBatchReadCompressSize is the smallest blob that BatchReadBlobs
// compresses, as on RBE.
const minBatchReadCompressSize = 7 * 1024

// BatchReadBlobs implements the ContentAddressableStorage.BatchReadBlobs RPC.
func (s *Service) BatchReadBlobs(ctx context.Context, request *repb.BatchReadBlobsRequest) (resp *repb.BatchReadBlobsResponse, err error) {
	defer func() {
		if err != nil {
			slog.Error("BatchReadBlobs", "blobs", len(request.Digests), "error", err)
		} else {
			slog.Info("BatchReadBlobs", "blobs", len(request.Digests))
		}
	}()

	// Resolve the request-level digest function once; per-digest inference
	// from the hash length only remains for UNKNOWN.
	reqFn, err := s.config.ResolveFunction(request.DigestFunction)
	if err != nil {
		return nil, err
	}

	// Enforce the max batch total size limit. Ignore negative sizes, which
	// per-blob validation rejects below, so they can't cancel out large
	// positive sizes, and guard against int64 overflow.
	if s.config.MaxBatchTotalSizeBytes > 0 {
		var totalSize int64
		for _, d := range request.Digests {
			if sz := d.GetSizeBytes(); sz > 0 {
				if sz > s.config.MaxBatchTotalSizeBytes-totalSize {
					return nil, status.Errorf(codes.InvalidArgument, "total batch size exceeds the maximum allowed %d bytes", s.config.MaxBatchTotalSizeBytes)
				}
				totalSize += sz
			}
		}
	}

	shouldCompress := slices.Contains(request.AcceptableCompressors, repb.Compressor_ZSTD)

	// Prepare a response that we can fill in.
	response := &repb.BatchReadBlobsResponse{
		Responses: make([]*repb.BatchReadBlobsResponse_Response, 0, len(request.Digests)),
	}

	// With virtual presence, resolve all digests and check presence in one
	// batch before reading from the CAS.
	var vpKeys []blobKey
	var vpPresent []bool
	if s.vp != nil {
		invID := server.InvocationID(ctx)
		vpKeys = make([]blobKey, len(request.Digests))
		for i, d := range request.Digests {
			fn, dg, err := s.config.ResolveWith(reqFn, d)
			if err != nil {
				return nil, err
			}
			vpKeys[i] = blobKey{fn, dg}
		}
		vpPresent = s.vp.hasKeys(invID, request.InstanceName, vpKeys)
	}

	// For each blob in the list, check if it exists in the CAS. If yes, read it from the CAS.
	for i, d := range request.Digests {
		// Parse the digest with the request's function.
		var fn digest.Function
		var dg digest.Digest
		if s.vp != nil {
			fn, dg = vpKeys[i].fn, vpKeys[i].d
		} else {
			var err error
			fn, dg, err = s.config.ResolveWith(reqFn, d)
			if err != nil {
				return nil, err
			}
		}

		// Prepare the response proto for this blob.
		r := &repb.BatchReadBlobsResponse_Response{
			Digest: d,
		}

		// Report a blob that isn't present in the client's view as missing,
		// even if the CAS has it.
		if s.vp != nil && !vpPresent[i] {
			r.Status = status.New(codes.NotFound, "").Proto()
			response.Responses = append(response.Responses, r)
			continue
		}

		// Read the blob from the CAS.
		data, err := s.cas.Get(fn, dg)
		if err != nil {
			if mbe := (&MissingBlobsError{}); errors.As(err, &mbe) {
				r.Status = status.New(codes.NotFound, "").Proto()
			} else {
				slog.Warn("failed to read blob", "digest", dg, "error", err)
				r.Status = status.New(codes.Internal, err.Error()).Proto()
			}
		} else {
			r.Status = status.New(codes.OK, "").Proto()
			if shouldCompress && len(data) >= minBatchReadCompressSize {
				r.Compressor = repb.Compressor_ZSTD
				encoder := s.encoderPool.Get().(*zstd.Encoder)
				r.Data = encoder.EncodeAll(data, nil)
				s.encoderPool.Put(encoder)
			} else {
				r.Compressor = repb.Compressor_IDENTITY
				r.Data = data
			}
		}

		response.Responses = append(response.Responses, r)
	}

	// Return the response to the client.
	return response, nil
}

// getTreeMaxResponseBytes bounds the encoded size of the directories in one
// GetTreeResponse. It stays below the 4 MiB that gRPC clients accept by
// default, leaving room for the rest of the response.
const getTreeMaxResponseBytes = 3 * 1024 * 1024

// GetTree implements ContentAddressableStorage.GetTree, streaming the root
// Directory and its descendants breadth-first in size-bounded pages with
// page_token resumption and strict missing/malformed directory validation.
func (s *Service) GetTree(request *repb.GetTreeRequest, treeServer repb.ContentAddressableStorage_GetTreeServer) (err error) {
	defer func() {
		if err != nil {
			slog.Error("GetTree", "digest", request.RootDigest, "error", err)
		} else {
			slog.Info("GetTree", "digest", request.RootDigest)
		}
	}()

	// Resolve the digest function and parse the digest.
	fn, d, err := s.config.ResolveDigest(request.DigestFunction, request.RootDigest)
	if err != nil {
		return err
	}

	if request.PageSize < 0 {
		return status.Errorf(codes.InvalidArgument, "page_size %d must not be negative", request.PageSize)
	}

	// Parse the page_token: the index of the next Directory in the
	// breadth-first list of the tree. The list of a complete tree depends
	// only on the root digest, so it is the same in every request that
	// gets past the check for missing directories.
	start := 0
	if request.PageToken != "" {
		start, err = strconv.Atoi(request.PageToken)
		if err != nil || start < 0 {
			return status.Errorf(codes.InvalidArgument, "invalid page_token %q", request.PageToken)
		}
	}

	// Flatten the directory tree, and fail if any of it is missing. With
	// virtual presence, a Directory that isn't present in the client's view
	// counts as missing, even if the CAS has it.
	var present func(digest.Digest) bool
	if s.vp != nil {
		invID := server.InvocationID(treeServer.Context())
		present = func(dir digest.Digest) bool { return s.vp.Has(invID, request.InstanceName, fn, dir) }
	}
	_, dirs, err := s.cas.flattenDirectory(fn, d, present)
	if mbe, ok := errors.AsType[*MissingBlobsError](err); ok {
		if len(dirs) == 0 {
			return status.Errorf(codes.NotFound, "root directory not found: %v", err)
		}
		return mbe.Status().Err()
	}
	if err != nil {
		if _, ok := errors.AsType[*MalformedBlobError](err); ok {
			return status.Error(codes.InvalidArgument, err.Error())
		}
		return status.Errorf(codes.Internal, "failed to read the tree: %v", err)
	}

	// Check that the page_token points into the tree.
	if start >= len(dirs) {
		return status.Errorf(codes.InvalidArgument, "page_token %q is past the end of the tree (%d directories)", request.PageToken, len(dirs))
	}

	// Stream the tree from the requested index, one page per response.
	for start < len(dirs) {
		end := start + getTreePageLen(dirs[start:], int(request.PageSize))
		resp := &repb.GetTreeResponse{Directories: dirs[start:end]}
		if end < len(dirs) {
			resp.NextPageToken = strconv.Itoa(end)
		}
		if err := treeServer.Send(resp); err != nil {
			return err
		}
		start = end
	}
	return nil
}

// getTreePageLen returns how many directories from the front of dirs the next
// GetTreeResponse holds: as many as fit in getTreeMaxResponseBytes, and at most
// pageSize if it is positive. It returns at least one if dirs is not empty, so
// that a Directory larger than the budget still goes out on its own.
func getTreePageLen(dirs []*repb.Directory, pageSize int) int {
	n, size := 0, 0
	for _, dir := range dirs {
		if pageSize > 0 && n == pageSize {
			break
		}
		// Count the field tag and length prefix that dir gets in a response.
		dirSize := proto.Size(&repb.GetTreeResponse{Directories: []*repb.Directory{dir}})
		if n > 0 && size+dirSize > getTreeMaxResponseBytes {
			break
		}
		n++
		size += dirSize
	}
	return n
}

// SplitBlob implements the ContentAddressableStorage.SplitBlob RPC. With
// virtual presence, a blob or chunk that isn't present in the client's view
// counts as missing.
func (s *Service) SplitBlob(ctx context.Context, request *repb.SplitBlobRequest) (resp *repb.SplitBlobResponse, err error) {
	defer func() {
		if err != nil {
			slog.Error("SplitBlob", "digest", request.BlobDigest, "error", err)
		} else {
			slog.Info("SplitBlob", "digest", request.BlobDigest, "chunks", len(resp.ChunkDigests))
		}
	}()

	// Resolve the digest function and parse the digest.
	fn, d, err := s.config.ResolveDigest(request.DigestFunction, request.BlobDigest)
	if err != nil {
		return nil, err
	}

	// Hide a blob that isn't present in the client's view, even if the CAS
	// has it.
	var invID string
	if s.vp != nil {
		invID = server.InvocationID(ctx)
		if !s.vp.Has(invID, request.InstanceName, fn, d) {
			return nil, status.Errorf(codes.NotFound, "blob not found: %s", d)
		}
	}

	// Read the split, and check that its chunks are in the CAS.
	resp, err = s.cas.Split(fn, d)
	if err != nil {
		if _, ok := errors.AsType[*MissingSplitError](err); ok {
			return nil, status.Errorf(codes.NotFound, "split not found: %v", err)
		}
		if _, ok := errors.AsType[*MissingBlobsError](err); ok {
			return nil, status.Errorf(codes.NotFound, "split chunks not found: %v", err)
		}
		return nil, status.Errorf(codes.Internal, "failed to read split mapping: %v", err)
	}

	// With virtual presence, also report the chunks that aren't present in
	// the client's view as missing.
	if s.vp != nil {
		chunks := make([]digest.Digest, len(resp.ChunkDigests))
		for i, chunk := range resp.ChunkDigests {
			cd, err := fn.FromProto(chunk)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "invalid chunk digest in split mapping: %v", err)
			}
			chunks[i] = cd
		}
		if missing := s.vp.FilterMissing(invID, request.InstanceName, fn, chunks); len(missing) > 0 {
			return nil, status.Errorf(codes.NotFound, "split chunks not found: %v", &MissingBlobsError{Fn: fn, Blobs: missing})
		}
	}

	return resp, nil
}

// SpliceBlob implements the ContentAddressableStorage.SpliceBlob RPC. With
// virtual presence, a chunk that isn't present in the client's view counts as
// missing, and the spliced blob becomes present in that view.
func (s *Service) SpliceBlob(ctx context.Context, request *repb.SpliceBlobRequest) (resp *repb.SpliceBlobResponse, err error) {
	defer func() {
		if err != nil {
			slog.Error("SpliceBlob", "blob_digest", request.BlobDigest, "chunks", len(request.ChunkDigests), "error", err)
		} else {
			slog.Info("SpliceBlob", "blob_digest", request.BlobDigest, "chunks", len(request.ChunkDigests))
		}
	}()

	// Parse the blob's digest with the request's function.
	reqFn, err := s.config.ResolveFunction(request.DigestFunction)
	if err != nil {
		return nil, err
	}
	fn, blobDigest, err := s.config.ResolveWith(reqFn, request.BlobDigest)
	if err != nil {
		return nil, err
	}

	// Parse the chunks' digests, which must use the blob's function.
	var chunkDigests []digest.Digest
	for _, d := range request.ChunkDigests {
		cfn, cd, err := s.config.ResolveWith(reqFn, d)
		if err != nil {
			return nil, err
		}
		if cfn != fn {
			return nil, status.Errorf(codes.InvalidArgument, "chunk digest function %s does not match blob digest function %s", cfn, fn)
		}
		chunkDigests = append(chunkDigests, cd)
	}

	// With virtual presence, report the chunks that aren't present in the
	// client's view as missing, even if the CAS has them.
	var invID string
	if s.vp != nil {
		invID = server.InvocationID(ctx)
		if missing := s.vp.FilterMissing(invID, request.InstanceName, fn, chunkDigests); len(missing) > 0 {
			return nil, status.Errorf(codes.NotFound, "missing chunks: %v", &MissingBlobsError{Fn: fn, Blobs: missing})
		}
	}

	// Splice the blob, and with virtual presence make it present in the
	// client's view.
	err = s.cas.Splice(fn, blobDigest, chunkDigests, request.ChunkingFunction)
	if err != nil {
		if _, ok := errors.AsType[*MissingBlobsError](err); ok {
			return nil, status.Errorf(codes.NotFound, "missing chunks: %v", err)
		}
		if _, ok := errors.AsType[*DigestMismatchError](err); ok {
			return nil, status.Errorf(codes.InvalidArgument, "spliced blob digest mismatch: %v", err)
		}
		return nil, status.Errorf(codes.Internal, "failed to splice blob: %v", err)
	}
	if s.vp != nil {
		s.vp.MarkPresent(invID, request.InstanceName, fn, blobDigest)
	}

	return &repb.SpliceBlobResponse{
		BlobDigest: request.BlobDigest,
	}, nil
}
