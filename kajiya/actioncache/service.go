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
	"strconv"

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

	// vp, if not nil, holds the clients' views of the CAS; see
	// ServiceOptions.Presence.
	vp *blobstore.VirtualPresence

	// hideHits makes GetActionResult report every action as a cache miss
	// and ListActions every lookup key; see ServiceOptions.HideCacheHits.
	hideHits bool
}

// ServiceOptions holds the optional settings of the action cache service. Its
// zero value selects the defaults.
type ServiceOptions struct {
	// Presence, if not nil, marks cache-hit blobs present in the client's view
	// and filters ListActions to it, while writes still check the full CAS.
	Presence *blobstore.VirtualPresence

	// HideCacheHits makes GetActionResult and ListActions always return
	// NotFound without affecting Execute's cache lookups.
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

	// Mark the blobs that the result references as present in the client's
	// view: to a client that sees an empty CAS, a cache hit is what
	// produces them. A result whose blobs can't be listed marks nothing.
	if s.vp != nil {
		if blobs, err := ReferencedBlobs(s.cas, fn, actionResult); err == nil {
			s.vp.MarkPresent(server.InvocationID(ctx), request.InstanceName, fn, blobs...)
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

// AddActionLookup associates a custom lookup key with an action digest so
// that the action can later be discovered via ListActions. It fails with
// FAILED_PRECONDITION if the Action blob is missing from the CAS, with
// INVALID_ARGUMENT if the blob isn't a valid Action message, and with
// INTERNAL if reading it fails.
func (s *Service) AddActionLookup(ctx context.Context, request *repb.AddActionLookupRequest) (resp *repb.AddActionLookupResponse, err error) {
	defer func() {
		if err != nil {
			slog.Error("AddActionLookup", "lookup_key", request.LookupKey, "action", request.ActionDigest, "error", err)
		} else {
			slog.Info("AddActionLookup", "lookup_key", request.LookupKey, "action", request.ActionDigest)
		}
	}()

	// Check that the lookup key and the action digest are valid.
	if request.LookupKey == "" {
		return nil, status.Error(codes.InvalidArgument, "lookup_key must not be empty")
	}
	fn, actionDigest, err := s.config.ResolveDigest(request.DigestFunction, request.ActionDigest)
	if err != nil {
		return nil, err
	}

	// Check that the blob is a valid Action in our CAS, so that ListActions
	// can return it as a full message later.
	if _, err := s.cas.Action(fn, actionDigest); err != nil {
		if _, ok := errors.AsType[*blobstore.MissingBlobsError](err); ok {
			return nil, status.Errorf(codes.FailedPrecondition, "action digest %s not found in CAS", actionDigest)
		}
		if _, ok := errors.AsType[*blobstore.MalformedBlobError](err); ok {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		return nil, status.Error(codes.Internal, err.Error())
	}

	// Add the action to the key's index. The instance name is ignored, like
	// in the rest of our storage keys.
	if err := s.ac.AddLookup(fn, request.LookupKey, actionDigest); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	return &repb.AddActionLookupResponse{}, nil
}

// ListActions returns the cached Action messages for a lookup key, newest
// first, omitting missing or hidden entries and returning NotFound if empty.
func (s *Service) ListActions(ctx context.Context, request *repb.ListActionsRequest) (resp *repb.ListActionsResponse, err error) {
	defer func() {
		if err != nil {
			if status.Code(err) == codes.NotFound {
				slog.Warn("ListActions", "lookup_key", request.LookupKey, "result", "lookup miss")
			} else {
				slog.Error("ListActions", "lookup_key", request.LookupKey, "error", err)
			}
		} else {
			slog.Info("ListActions", "lookup_key", request.LookupKey, "actions", len(resp.Actions))
		}
	}()

	// Check the request.
	if request.LookupKey == "" {
		return nil, status.Error(codes.InvalidArgument, "lookup_key must not be empty")
	}
	if request.PageSize < 0 {
		return nil, status.Error(codes.InvalidArgument, "page_size must not be negative")
	}

	// Resolve the digest function for the key's index, falling back to the
	// first advertised function that allows omitting digest_function.
	fn, err := s.config.ResolveFunction(request.DigestFunction)
	if err != nil {
		return nil, err
	}
	if fn.IsZero() {
		advertised := s.config.AdvertisedDigestFunctions()
		i := slices.IndexFunc(advertised, digest.Function.OmitsSegment)
		if i < 0 {
			return nil, status.Error(codes.InvalidArgument, "digest_function must be set: every advertised digest function requires it")
		}
		fn = advertised[i]
	}

	// Present the lookup as a miss if cache hits are hidden: the follow-up
	// GetActionResult would miss anyway.
	if s.hideHits {
		return nil, status.Errorf(codes.NotFound, "lookup key %q not found in cache", request.LookupKey)
	}

	// Read the key's entries.
	entries, err := s.ac.Lookup(fn, request.LookupKey)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, status.Errorf(codes.NotFound, "lookup key %q not found in cache", request.LookupKey)
		}
		return nil, status.Error(codes.Internal, err.Error())
	}

	// Parse page_token as a decimal offset into entries (concurrent updates may
	// shift offsets, causing a duplicate or skipped candidate).
	offset := 0
	if request.PageToken != "" {
		o, perr := strconv.Atoi(request.PageToken)
		if perr != nil || o < 0 || o >= len(entries) {
			return nil, status.Errorf(codes.InvalidArgument, "invalid page_token %q", request.PageToken)
		}
		offset = o
	}

	// Collect up to a page of cached Actions present in the CAS and client view.
	var invID string
	if s.vp != nil {
		invID = server.InvocationID(ctx)
	}
	actions := make([]*repb.Action, 0, len(entries)-offset)
	nextPageToken := ""
	for i, d := range entries[offset:] {
		if !s.ac.Has(fn, d) {
			continue
		}
		if s.vp != nil && !s.vp.Has(invID, request.InstanceName, fn, d) {
			continue
		}
		action, aerr := s.cas.Action(fn, d)
		if aerr != nil {
			// Skip an entry whose Action blob can't be read or decoded.
			continue
		}
		actions = append(actions, action)
		if request.PageSize > 0 && len(actions) == int(request.PageSize) {
			if next := offset + i + 1; next < len(entries) {
				nextPageToken = strconv.Itoa(next)
			}
			break
		}
	}

	// A first page without actions is a miss. Later pages may legitimately
	// come up empty when the remaining entries were skipped.
	if request.PageToken == "" && len(actions) == 0 {
		return nil, status.Errorf(codes.NotFound, "lookup key %q not found in cache", request.LookupKey)
	}

	return &repb.ListActionsResponse{Actions: actions, NextPageToken: nextPageToken}, nil
}
