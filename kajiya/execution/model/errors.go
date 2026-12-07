// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package model

import (
	"strings"

	errpb "google.golang.org/genproto/googleapis/rpc/errdetails"
)

// OutputShapeViolationError reports action outputs that an ActionResult cannot
// represent (type mismatches, special files, absolute symlinks) as Violations.
type OutputShapeViolationError struct {
	Violations []*errpb.PreconditionFailure_Violation
}

// Error returns the descriptions of the violations, which name the outputs.
func (e *OutputShapeViolationError) Error() string {
	descs := make([]string, len(e.Violations))
	for i, v := range e.Violations {
		descs[i] = v.GetDescription()
	}
	return "output shape violations: " + strings.Join(descs, "; ")
}
