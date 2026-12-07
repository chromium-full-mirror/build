// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package actioncache implements the REAPI ActionCache service.
package actioncache

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/server"
)

// Service implements the REAPI ActionCache service.
type Service struct {
	repb.UnimplementedActionCacheServer

	// The ActionCache to use for storing ActionResults.
	ac *ActionCache

	// The blobstore.ContentAddressableStorage to use for reading blobs.
	cas *blobstore.ContentAddressableStorage

	config server.Config

	// vp, if not nil, is the view of the CAS that each client invocation
	// sees; see ServiceOptions.Presence.
	vp *blobstore.VirtualPresence

	// hideHits makes GetActionResult report every action as a cache miss;
	// see ServiceOptions.HideCacheHits.
	hideHits bool
}

// ServiceOptions holds the optional settings of the action cache service. Its
// zero value selects the defaults.
type ServiceOptions struct {
	// Presence, if not nil, is the view of the CAS that each client
	// invocation sees. A cache hit makes every blob that the result
	// references present in the view of the client's invocation.
	// UpdateActionResult still checks the action and the result's blobs in
	// the CAS itself, not in the view, so it accepts a result whose blobs
	// the CAS has but the invocation's view lacks.
	Presence *blobstore.VirtualPresence

	// HideCacheHits makes GetActionResult return NotFound for every action,
	// cached or not, so that clients send an Execute request for each one.
	// The action cache itself is unaffected: an Execute request that doesn't
	// set skip_cache_lookup still gets the cached result without running the
	// action.
	HideCacheHits bool
}

// Register creates a Service with the optional settings in opts and registers
// it with s as the ActionCache service.
func Register(s *grpc.Server, ac *ActionCache, cas *blobstore.ContentAddressableStorage, cfg server.Config, opts ServiceOptions) error {
	if ac == nil {
		return fmt.Errorf("ac must be set")
	}

	if cas == nil {
		return fmt.Errorf("cas must be set")
	}

	service := &Service{
		ac:       ac,
		cas:      cas,
		config:   cfg,
		vp:       opts.Presence,
		hideHits: opts.HideCacheHits,
	}
	repb.RegisterActionCacheServer(s, service)
	return nil
}

// GetActionResult returns the ActionResult for a given action digest, with
// the content that the request asks to receive inline, as InlineOutputs fills
// it in.
func (s *Service) GetActionResult(ctx context.Context, request *repb.GetActionResultRequest) (resp *repb.ActionResult, err error) {
	defer func() {
		if err != nil {
			if status.Code(err) == codes.NotFound {
				slog.Warn("GetActionResult", "action", request.ActionDigest, "result", "cache miss")
			} else {
				slog.Error("GetActionResult", "action", request.ActionDigest, "error", err)
			}
		} else {
			slog.Info("GetActionResult", "action", request.ActionDigest, "result", "cache hit")
		}
	}()

	fn, actionDigest, err := s.config.ResolveDigest(request.DigestFunction, request.ActionDigest)
	if err != nil {
		return nil, err
	}

	// Report a miss without a lookup if asked to hide cache hits.
	if s.hideHits {
		return nil, status.Errorf(codes.NotFound, "action digest %s not found in cache", actionDigest)
	}

	actionResult, err := s.ac.Get(fn, actionDigest)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, status.Errorf(codes.NotFound, "action digest %s not found in cache", actionDigest)
		}
		return nil, status.Error(codes.Internal, err.Error())
	}

	// Mark the blobs that the result references as present for the client's
	// invocation: to a client that sees an empty CAS, a cache hit is what
	// produces them. A result whose blobs can't be listed marks nothing.
	if s.vp != nil {
		if blobs, err := ReferencedBlobs(s.cas, fn, actionResult); err == nil {
			s.vp.MarkPresent(server.InvocationID(ctx), fn, blobs...)
		}
	}

	// Return the result with the content that the client asked to receive
	// inline, and no other raw bytes.
	return InlineOutputs(s.cas, fn, actionResult, InlineHints{
		Stdout:      request.InlineStdout,
		Stderr:      request.InlineStderr,
		OutputFiles: request.InlineOutputFiles,
	}), nil
}

// UpdateActionResult stores an ActionResult for a given action digest on disk.
// If the action or blobs that the result references are missing from the
// CAS, it fails with FailedPrecondition and a MISSING violation for each
// missing blob, in the form that REAPI specifies for Execute. It fails with
// InvalidArgument for a malformed request or result.
func (s *Service) UpdateActionResult(ctx context.Context, request *repb.UpdateActionResultRequest) (resp *repb.ActionResult, err error) {
	defer func() {
		if err != nil {
			slog.Error("UpdateActionResult", "action", request.ActionDigest, "error", err)
		} else {
			slog.Info("UpdateActionResult", "action", request.ActionDigest)
		}
	}()

	// Check that the request has an action result to store.
	if request.ActionResult == nil {
		return nil, status.Error(codes.InvalidArgument, "action_result is required")
	}

	// Check that the client didn't send inline stdout, stderr or output file
	// contents. Cache entries are digest-only, and GetActionResult inlines
	// content per request.
	if request.ActionResult.StdoutRaw != nil {
		return nil, status.Error(codes.InvalidArgument, "client should not populate stdout_raw during upload")
	}
	if request.ActionResult.StderrRaw != nil {
		return nil, status.Error(codes.InvalidArgument, "client should not populate stderr_raw during upload")
	}
	for _, of := range request.ActionResult.OutputFiles {
		if of.Contents != nil {
			return nil, status.Errorf(codes.InvalidArgument, "client should not populate contents of output file %q during upload", of.Path)
		}
	}

	// Check that the action digest is valid.
	fn, actionDigest, err := s.config.ResolveDigest(request.DigestFunction, request.ActionDigest)
	if err != nil {
		return nil, err
	}

	// Check that the action and every blob that the result references are in
	// our CAS, so that GetActionResult never hands out digests that the CAS
	// can't serve. Report all missing blobs together in a FailedPrecondition
	// status, with a MISSING violation for each, so that the client can
	// upload them in one batch.
	var missing []digest.Digest
	if !s.cas.Has(fn, actionDigest) {
		missing = append(missing, actionDigest)
	}
	if _, err := ReferencedBlobs(s.cas, fn, request.ActionResult); err != nil {
		mberr, ok := errors.AsType[*blobstore.MissingBlobsError](err)
		if !ok {
			// A file system error is Kajiya's failure to read the CAS, not
			// a malformed result.
			if _, ok := errors.AsType[*fs.PathError](err); ok {
				return nil, status.Error(codes.Internal, err.Error())
			}
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		for _, b := range mberr.Blobs {
			if !slices.Contains(missing, b) {
				missing = append(missing, b)
			}
		}
	}
	if len(missing) > 0 {
		return nil, (&blobstore.MissingBlobsError{Fn: fn, Blobs: missing}).Status().Err()
	}

	// Store the action result.
	if err := s.ac.Put(fn, actionDigest, request.ActionResult); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	// Return the action result.
	return request.ActionResult, nil
}
