// Copyright 2025 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"errors"

	"go.chromium.org/build/siso/reapi"
)

// failures manages number of failures.
type failures struct {
	allowed  int
	n        int
	firstErr error
}

func (f *failures) shouldFail(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	f.n++
	if _, ok := errors.AsType[reapi.LookupError](err); ok {
		// The cache or CAS is unresponsive, so stop the build and
		// surface this error.
		f.firstErr = err
		return true
	}
	if f.firstErr == nil {
		f.firstErr = err
	}
	return f.n >= f.allowed
}
