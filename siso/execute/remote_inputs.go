// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package execute

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi/merkletree"
)

var errDirRemoteInput = errors.New("directory values are not supported")

// SubstituteRemoteInputs replaces the entries in ents, named relative to
// dir, that remote maps to other files under root. A remote input that
// ents doesn't have stays out of them.
func SubstituteRemoteInputs(ctx context.Context, hfs *hashfs.HashFS, root string, dir path.Path, ents []merkletree.Entry, remote map[path.Path]path.Path) error {
	indexes := make(map[path.Path][]int, len(remote))
	locals := make([]path.Path, 0, len(remote))
	for i, e := range ents {
		local, ok := remote[e.Name]
		if !ok {
			continue
		}
		if strings.HasSuffix(string(local), "/") {
			return fmt.Errorf("remote_inputs value %q for %q is a directory: %w", local, dir.JoinPath(e.Name), errDirRemoteInput)
		}
		if len(indexes[local]) == 0 {
			locals = append(locals, local)
		}
		indexes[local] = append(indexes[local], i)
	}
	if len(locals) == 0 {
		return nil
	}
	slices.Sort(locals)
	rents, err := hfs.Entries(ctx, root, locals)
	if err != nil {
		return fmt.Errorf("failed to get entries for remote inputs in %s: %w", root, err)
	}
	for _, re := range rents {
		for _, i := range indexes[re.Name] {
			e := re
			e.Name = ents[i].Name
			ents[i] = e
		}
		delete(indexes, re.Name)
	}
	for _, local := range locals {
		if is, ok := indexes[local]; ok {
			return fmt.Errorf("remote_inputs value %q for %q: %w; add it to the checkout or remove it from remote_inputs", local, dir.JoinPath(ents[is[0]].Name), fs.ErrNotExist)
		}
	}
	return nil
}
