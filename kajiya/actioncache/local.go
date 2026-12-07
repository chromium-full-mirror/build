// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package actioncache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/fileio"
)

// ActionCache is a simple action cache implementation that stores ActionResults on the local disk.
type ActionCache struct {
	dataDir string                               // directory where the action results are stored
	sharded bool                                 // whether action results are placed under {00, 01, ..., ff} subdirs
	fns     []digest.Function                    // configured digest functions
	roots   map[digest.Function]string           // precomputed per-function root directories
	syncer  singleflight.Group                   // synchronization mechanism to prevent concurrent puts of the same action
	cas     *blobstore.ContentAddressableStorage // CAS for validating referenced blobs

	// lookupRoots holds the precomputed per-function root directories of the
	// lookup-key index under acmap/; see lookup.go.
	lookupRoots map[digest.Function]string

	// lookupLocks synchronize lookup entry file reads and read-modify-write
	// cycles, striped by a hash of the entry file's path.
	lookupLocks [64]sync.RWMutex
}

// Options configures a local ActionCache.
type Options struct {
	// Sharded enables a two-level on-disk layout where action results are
	// placed under subdirectories named by the first byte of their hash
	// ({00, 01, ..., ff}). Recommended for production where the cache may
	// hold many results; the zero value (no sharding) avoids 256 mkdir
	// calls and is cheaper for short-lived caches (e.g. in tests).
	Sharded bool

	// DigestFunctions is the set of digest functions to provision storage
	// roots for and validate on startup, typically the server's advertised
	// set. Data under other functions' roots is left untouched and ignored.
	// Empty means SHA-256 only, matching the server's default.
	DigestFunctions []digest.Function
}

// New creates a new local ActionCache with default options. The data directory is created if it does not exist.
func New(ctx context.Context, dataDir string, cas *blobstore.ContentAddressableStorage) (*ActionCache, error) {
	return NewWithOpts(ctx, dataDir, cas, Options{})
}

// NewWithOpts creates a new local ActionCache. The data directory is created if it does not exist.
func NewWithOpts(ctx context.Context, dataDir string, cas *blobstore.ContentAddressableStorage, opts Options) (*ActionCache, error) {
	if dataDir == "" {
		return nil, fmt.Errorf("data directory must be specified")
	}
	if cas == nil {
		return nil, errors.New("cas must not be nil")
	}

	if err := os.Mkdir(dataDir, 0755); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}

	// Ensure that each configured digest function's root (<function>/ under
	// the data dir) has the correct layout.
	fns := opts.DigestFunctions
	if len(fns) == 0 {
		fns = []digest.Function{digest.SHA256}
	}
	roots, err := blobstore.EnsureFunctionRoots(dataDir, fns, opts.Sharded)
	if err != nil {
		return nil, fmt.Errorf("provisioning action cache storage roots: %w", err)
	}

	// The lookup-key index (see lookup.go) lives under its own acmap/ subdir
	// with the same per-function layout as the action results.
	acmapDir := filepath.Join(dataDir, "acmap")
	if err := os.Mkdir(acmapDir, 0755); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	lookupRoots, err := blobstore.EnsureFunctionRoots(acmapDir, fns, opts.Sharded)
	if err != nil {
		return nil, fmt.Errorf("provisioning action lookup storage roots: %w", err)
	}

	ac := &ActionCache{
		dataDir:     dataDir,
		sharded:     opts.Sharded,
		fns:         fns,
		roots:       roots,
		lookupRoots: lookupRoots,
		cas:         cas,
	}

	now := time.Now()
	count, blobs, err := ac.validate(ctx)
	dur := time.Since(now)
	slog.Info("validated results in action cache",
		"count", count,
		"referenced_blobs", len(blobs),
		"duration", dur)

	return ac, err
}

// validate checks that all actions in the cache are valid. Each configured
// digest function's results live under their own <function>/ root; other
// roots are ignored.
func (c *ActionCache) validate(ctx context.Context) (count int, blobs []digest.Digest, err error) {
	var blobsMu sync.Mutex

	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(runtime.GOMAXPROCS(0))

	for _, fn := range c.fns {
		n, verr := c.validateRoot(ctx, g, &blobsMu, &blobs, c.roots[fn], fn)
		count += n
		if verr != nil {
			if werr := g.Wait(); werr != nil {
				return 0, nil, werr
			}
			return 0, nil, verr
		}
		if cerr := cleanLookupRoot(ctx, c.lookupRoots[fn], fn.HexLen()); cerr != nil {
			if werr := g.Wait(); werr != nil {
				return 0, nil, werr
			}
			return 0, nil, cerr
		}
	}

	// Wait for all goroutines to complete
	if err = g.Wait(); err != nil {
		return 0, nil, err
	}

	// Dedupe the list of blobs.
	slices.SortFunc(blobs, func(a, b digest.Digest) int { return strings.Compare(a.Hash, b.Hash) })
	blobs = slices.Compact(blobs)

	return count, blobs, nil
}

// validateRoot walks one digest function's root directory, scheduling action
// validations on g.
func (c *ActionCache) validateRoot(ctx context.Context, g *errgroup.Group, blobsMu *sync.Mutex, blobs *[]digest.Digest, root string, fn digest.Function) (count int, err error) {
	hexLen := fn.HexLen()

	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		// Verify that there are no unexpected directories.
		if d.IsDir() {
			relPath, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			if relPath == "." {
				return nil
			}
			if c.sharded && blobstore.LooksLikeShardDir(relPath) {
				return nil
			}
			return fmt.Errorf("unexpected subdirectory %s", path)
		}

		// Exit early if context is cancelled.
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		// Skip files whose name is not a valid digest of the expected length;
		// delete leftover temporary files from a crashed write.
		if stray, err := blobstore.SkipStrayFile(path, d.Name(), hexLen); err != nil || stray {
			return err
		}

		// Keep stats about the found action results.
		fi, err := d.Info()
		if err != nil {
			return err
		}
		count++

		// Validate file digests in parallel.
		g.Go(func() error {
			actionDigest, err := fn.Validate(d.Name(), fi.Size())
			if err != nil {
				return err
			}
			b, err := c.validateAction(fn, actionDigest)
			blobsMu.Lock()
			*blobs = append(*blobs, b...)
			blobsMu.Unlock()
			return err
		})

		return nil
	})
	return count, err
}

// validateAction checks that the action cache holds a valid ActionResult
// under d's hash and that every blob the result references exists in the
// CAS, and returns the digests of those blobs.
func (c *ActionCache) validateAction(fn digest.Function, d digest.Digest) ([]digest.Digest, error) {
	// Get the ActionResult from the cache. d's size is the result file's,
	// not the Action's, so Get would miss.
	actionResult, err := c.load(fn, d)
	if err != nil {
		return nil, err
	}

	// Check the blobs that it references.
	blobs, err := ReferencedBlobs(c.cas, fn, actionResult)
	if err != nil {
		return nil, fmt.Errorf("action %s: %w", d, err)
	}
	return blobs, nil
}

// ReferencedBlobs verifies that every non-empty blob referenced by ar exists
// in cas under fn and returns their digests. It returns typed blobstore errors
// for missing blobs or missing/malformed digests.
func ReferencedBlobs(cas *blobstore.ContentAddressableStorage, fn digest.Function, ar *repb.ActionResult) ([]digest.Digest, error) {
	return referencedBlobs(cas, fn, ar, nil)
}

// referencedBlobs implements ReferencedBlobs. Non-nil inlineDigests names leaf
// blobs that UpdateActionResult is about to write to cas; structural directory
// blobs (Tree, RootDirectory, and nested Directories) must already exist in
// cas so their contents can be decoded and validated before caching ar.
func referencedBlobs(cas *blobstore.ContentAddressableStorage, fn digest.Function, ar *repb.ActionResult, inlineDigests map[digest.Digest]struct{}) ([]digest.Digest, error) {
	// Referenced blobs use the same digest function as the action.
	empty := fn.Empty()

	// Helper functions to avoid duplicating error handling code below.
	// addMissing records a missing blob once. addBlob appends the digest of
	// every blob that it checks to blobs, or records it as missing if the CAS
	// lacks it (and, for leaf blobs, inlineDigests does not supply it), and
	// reports whether it is present.
	blobs := make([]digest.Digest, 0, len(ar.OutputFiles)+2)
	var missing []digest.Digest
	seenMissing := map[digest.Digest]bool{}
	addMissing := func(d digest.Digest) {
		if !seenMissing[d] {
			seenMissing[d] = true
			missing = append(missing, d)
		}
	}
	addBlob := func(h *repb.Digest, allowInline bool) (bool, error) {
		// Empty digests are guaranteed to be present in the CAS and just waste memory.
		if h == nil || (h.SizeBytes == 0 && h.Hash == empty.Hash) {
			return true, nil
		}

		// Parse the digest.
		d, err := fn.FromProto(h)
		if err != nil {
			return false, err
		}

		// Check that all referenced blobs exist in the CAS, or are supplied
		// inline for leaf blobs that UpdateActionResult is about to store.
		if !cas.Has(fn, d) {
			if _, inlined := inlineDigests[d]; !allowInline || !inlined {
				addMissing(d)
				return false, nil
			}
		}

		blobs = append(blobs, d)

		return true, nil
	}

	// Collect all referenced blobs. An output file needs a digest even if
	// it is empty, while a nil stdout or stderr digest means there is none.
	for _, file := range ar.OutputFiles {
		if file.Digest == nil {
			return nil, &blobstore.NoDigestError{Node: "OutputFile", Name: file.Path}
		}
		if _, err := addBlob(file.Digest, true); err != nil {
			return nil, err
		}
	}
	if _, err := addBlob(ar.StdoutDigest, true); err != nil {
		return nil, err
	}
	if _, err := addBlob(ar.StderrDigest, true); err != nil {
		return nil, err
	}
	for _, dir := range ar.OutputDirectories {
		// Check the TreeDigest, the RootDirectoryDigest, or both, whichever is
		// set. A Tree carries its Directory messages inline, so the Tree blob
		// and the files it lists must exist. A RootDirectoryDigest is walked,
		// so every nested Directory and File blob must exist.
		if dir.TreeDigest == nil && dir.RootDirectoryDigest == nil {
			return nil, errors.New("output directory has neither TreeDigest nor RootDirectoryDigest")
		}
		if dir.TreeDigest != nil {
			present, err := addBlob(dir.TreeDigest, false)
			if err != nil {
				return nil, err
			}
			if present {
				treeDigest, err := fn.FromProto(dir.TreeDigest)
				if err != nil {
					return nil, fmt.Errorf("invalid tree digest: %w", err)
				}
				tree, err := cas.Tree(fn, treeDigest)
				if err != nil {
					return nil, err
				}
				for _, treeDir := range append([]*repb.Directory{tree.Root}, tree.Children...) {
					for _, file := range treeDir.GetFiles() {
						if _, err := addBlob(file.Digest, true); err != nil {
							return nil, err
						}
					}
				}
			}
		}
		if dir.RootDirectoryDigest != nil {
			rootDigest, err := fn.FromProto(dir.RootDirectoryDigest)
			if err != nil {
				return nil, fmt.Errorf("invalid root directory digest: %w", err)
			}

			// Collect the present Directory blobs and record the missing ones.
			dirDigests, present, err := cas.FlattenDirectory(fn, rootDigest)
			if mbe, ok := errors.AsType[*blobstore.MissingBlobsError](err); ok {
				for _, d := range mbe.Blobs {
					addMissing(d)
				}
			} else if err != nil {
				return nil, err
			}
			blobs = append(blobs, dirDigests...)

			// Check the files of the present directories.
			for _, d := range present {
				for _, file := range d.Files {
					if _, err := addBlob(file.Digest, true); err != nil {
						return nil, err
					}
				}
			}
		}
	}

	// Report the missing blobs.
	if len(missing) > 0 {
		return nil, &blobstore.MissingBlobsError{Fn: fn, Blobs: missing}
	}
	return blobs, nil
}

// path returns the path to the file with digest d in the action cache. Each
// digest function's results live under their own <function>/ root. The
// configured functions' roots are precomputed; a non-configured function
// falls back to joining the path on the fly.
func (c *ActionCache) path(fn digest.Function, d digest.Digest) string {
	dir, ok := c.roots[fn]
	if !ok {
		dir = filepath.Join(c.dataDir, fn.String())
	}
	if c.sharded {
		return filepath.Join(dir, d.Hash[:2], d.Hash)
	}
	return filepath.Join(dir, d.Hash)
}

// Get returns the cached ActionResult for the given digest. If there is none,
// the error wraps fs.ErrNotExist.
func (c *ActionCache) Get(fn digest.Function, actionDigest digest.Digest) (*repb.ActionResult, error) {
	// Report a miss for a digest with the wrong size. Results are stored by
	// hash alone, but every cached result's Action is in the CAS, whose
	// lookup checks the size.
	if !c.cas.Has(fn, actionDigest) {
		return nil, fmt.Errorf("action %s: %w", actionDigest, fs.ErrNotExist)
	}
	return c.load(fn, actionDigest)
}

// load reads the cached ActionResult stored under actionDigest's hash.
func (c *ActionCache) load(fn digest.Function, actionDigest digest.Digest) (*repb.ActionResult, error) {
	p := c.path(fn, actionDigest)

	// Read the action result for the requested action into a byte slice.
	buf, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}

	// Unmarshal it into an ActionResult message and return it to the client.
	actionResult := &repb.ActionResult{}
	if err := proto.Unmarshal(buf, actionResult); err != nil {
		return nil, err
	}

	return actionResult, nil
}

// Has reports whether the cache holds a result for the action with digest
// actionDigest.
func (c *ActionCache) Has(fn digest.Function, actionDigest digest.Digest) bool {
	_, err := os.Stat(c.path(fn, actionDigest))
	return err == nil && c.cas.Has(fn, actionDigest)
}

// Put stores the given ActionResult for the given digest. The Action with that
// digest must be in the CAS, or Get reports a miss.
func (c *ActionCache) Put(fn digest.Function, actionDigest digest.Digest, ar *repb.ActionResult) error {
	_, err, _ := c.syncer.Do(blobstore.DigestKey(fn, actionDigest), func() (any, error) {
		// Marshal the action result. We use deterministic marshalling to ensure
		// that the below comparison works correctly.
		actionResultRaw, err := proto.MarshalOptions{Deterministic: true}.Marshal(ar)
		if err != nil {
			return nil, err
		}

		// Check if the action result is already in the cache. If yes
		// and it is the same as the one we want to store, we can skip
		// writing it to disk.
		buf, err := os.ReadFile(c.path(fn, actionDigest))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if err == nil && bytes.Equal(buf, actionResultRaw) {
			// Already cached and the same result, nothing to do.
			return nil, nil
		}

		// Store the action result in our action cache.
		err = fileio.WriteFile(c.path(fn, actionDigest), actionResultRaw, 0o600)
		return nil, err
	})
	return err
}

// Remove deletes the cached ActionResult for the given digest.
func (c *ActionCache) Remove(fn digest.Function, d digest.Digest) error {
	return fmt.Errorf("not implemented yet")
}
