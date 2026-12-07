// Copyright 2025 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"

	errpb "google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution/model"
)

// SandboxStrategy is an enum that defines the different sandbox strategies that can be used.
type SandboxStrategy int

const (
	// Files creates a sandbox directory for the input root. Each input file is copied into the
	// sandbox with fileio.Clone, so that actions can modify their inputs without changing the
	// CAS. This strategy requires O(n+m) time with
	// n = number of input directories, m = number of input files.
	Files SandboxStrategy = iota

	// OverlayFS is similar to Files, but Kajiya will mount an overlayfs filesystem over the
	// sandbox to redirect any writes into a separate "upper" directory. This ensures that the
	// action cannot modify any files in the CAS.
	OverlayFS

	// NestedOverlayFS is an experimental strategy that materializes each directory of the input
	// root only once (even across actions) inside a tree repository and reuses them across
	// actions. It then mounts each input directory from the repository into the location inside
	// the sandbox as a separate overlayfs. This reduces the time needed for building the
	// sandbox to amortized O(n), with n = number of input directories, under the assumption
	// that most actions share the majority of their input dirs.
	NestedOverlayFS

	// FuseFS mounts a FUSE filesystem for the lifetime of the Kajiya process that serves
	// CAS files on demand as a virtual directory tree. For each action, the input tree is
	// registered as a dynamic subtree in the FUSE mount (no file materialization at all).
	// Overlayfs is mounted on top for write redirection, same as the OverlayFS strategy.
	FuseFS
)

// Sandbox manages the sandbox environment for an action.
type Sandbox struct {
	// The CAS to use.
	cas   *blobstore.ContentAddressableStorage
	trees *TreeRepository

	// The digest function used by the action, applied to all output digests.
	digestFn digest.Function

	// The directory of the sandbox.
	sandboxDir string

	// Whether to use overlayfs for the sandbox.
	strategy        SandboxStrategy
	overlayLowerDir string
	overlayUpperDir string
	overlayWorkDir  string
	nsjailMounts    []string

	// imageLayerDir holds the mount points that the action's container
	// image lacks, for an overlay over the image, or is empty if the action
	// has no image or the image has every mount point.
	imageLayerDir string

	// FuseFS-specific machinery. Nil for non-FUSE strategies.
	fuse          *fuseBackend
	fuseSandboxID string

	// Input tracing recorder. When non-nil, file opens through the FUSE
	// layer are recorded for reporting as auxiliary metadata.
	recorder *AccessRecorder
}

// Id returns a unique identifier for the mount point of a directory. This is used to construct
// mount paths in the overlay filesystem. We use the address of the directory as the identifier,
// because it's unique, cheap to compute, deterministic, and short enough to be used as a filename.
// It is not visible to the action itself, and the sandbox is deleted after each action, so it
// doesn't matter that these IDs aren't stable across Kajiya invocations.
func mountID(dir *model.KajiyaDirectory) string {
	// Drop the "0x". It's cleaner.
	return fmt.Sprintf("%p", dir)[2:]
}

// Prepare creates the directories and files in the sandbox for the given DirectoryTrie.
func (sb *Sandbox) Prepare(action *model.Action) (err error) {
	switch sb.strategy {
	case NestedOverlayFS:
		// Ensure that we have all directories required to build our sandbox.
		if err = sb.trees.EnsureDirectory(sb.digestFn, action.InputTrie); err != nil {
			return err
		}
		fallthrough
	case OverlayFS:
		// Create the lower, upper, work directories required by overlayfs.
		sb.overlayLowerDir = filepath.Join(sb.sandboxDir, "lower")
		if err = os.Mkdir(sb.overlayLowerDir, 0755); err != nil {
			return fmt.Errorf("failed to create overlay lower directory: %w", err)
		}
		sb.overlayUpperDir = filepath.Join(sb.sandboxDir, "upper")
		if err = os.Mkdir(sb.overlayUpperDir, 0755); err != nil {
			return fmt.Errorf("failed to create overlay upper directory: %w", err)
		}
		sb.overlayWorkDir = filepath.Join(sb.sandboxDir, "work")
		if err = os.Mkdir(sb.overlayWorkDir, 0755); err != nil {
			return fmt.Errorf("failed to create overlay work directory: %w", err)
		}
	case FuseFS:
		// Create upper and work directories for overlayfs. The lower directory
		// is served by the FUSE filesystem, so no materialization is needed.
		sb.overlayUpperDir = filepath.Join(sb.sandboxDir, "upper")
		if err = os.Mkdir(sb.overlayUpperDir, 0755); err != nil {
			return fmt.Errorf("failed to create overlay upper directory: %w", err)
		}
		sb.overlayWorkDir = filepath.Join(sb.sandboxDir, "work")
		if err = os.Mkdir(sb.overlayWorkDir, 0755); err != nil {
			return fmt.Errorf("failed to create overlay work directory: %w", err)
		}

		// Register the input tree with the FUSE filesystem. This creates the
		// entire directory tree as virtual inodes backed by CAS -- no files
		// are materialized on disk.
		sb.fuseSandboxID = filepath.Base(sb.sandboxDir)
		sb.overlayLowerDir, err = sb.fuse.RegisterSandbox(
			sb.fuseSandboxID, action.InputTrie, sb.digestFn, sb.cas, sb.recorder)
		if err != nil {
			return fmt.Errorf("failed to register sandbox with FUSE: %w", err)
		}

		// Create output parent directories in the overlayfs upper layer.
		// The FUSE lower layer only serves immutable CAS content; output
		// directory structure is per-action and belongs in the upper layer.
		action.InputTrie.Root().Walk(func(k []byte, dir *model.KajiyaDirectory) bool {
			if len(dir.Outputs) == 0 {
				return false
			}
			dirPath := filepath.Join(sb.overlayUpperDir, string(k))
			if err = os.MkdirAll(dirPath, 0755); err != nil {
				err = fmt.Errorf("failed to create output parent in upper layer: %w", err)
				return true
			}
			if err = CreateOutputDirectories(dirPath, dir); err != nil {
				return true
			}
			return false
		})
		if err != nil {
			return err
		}

	}

	// Mount the input tree at the path where the action expects its input
	// root. The executor rejects a path that the sandbox can't mount before
	// it runs nsjail.
	inputRootMount := action.EffectiveInputRootAbsolutePath()

	// FuseFS handles the entire input tree via FUSE inodes, so we skip
	// the materialization walk.
	if sb.strategy != FuseFS {
		action.InputTrie.Root().Walk(func(k []byte, dir *model.KajiyaDirectory) bool {
			// Create the directory in the sandbox.
			switch sb.strategy {
			case Files:
				dirPath := filepath.Join(sb.sandboxDir, string(k))
				if err = copyDirectory(sb.cas, sb.digestFn, dirPath, dir, true); err != nil {
					return true
				}
			case OverlayFS:
				dirPath := filepath.Join(sb.overlayLowerDir, string(k))
				if err = MaterializeDirectory(sb.cas, sb.digestFn, dirPath, dir, true); err != nil {
					return true
				}
			case NestedOverlayFS:
				mntTarget := path.Join(inputRootMount, string(k))
				mntLowerDir := sb.trees.Path(sb.digestFn, dir.Digest)
				mntUpperDir := filepath.Join(sb.overlayUpperDir, mountID(dir))
				if err = os.Mkdir(mntUpperDir, 0755); err != nil {
					return true
				}
				mntWorkDir := filepath.Join(sb.overlayWorkDir, mountID(dir))
				if err = os.Mkdir(mntWorkDir, 0755); err != nil {
					return true
				}

				// Create the parent directories of the declared outputs in
				// this directory's upper layer. The lower layer is a shared
				// tree that actions must not change.
				if err = CreateOutputDirectories(mntUpperDir, dir); err != nil {
					return true
				}

				sb.nsjailMounts = append(
					sb.nsjailMounts,
					fmt.Sprintf(`mount { src: "overlay" dst: %q fstype: "overlay" options: %q rw: true }`,
						mntTarget,
						fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s,userxattr,index=off,xino=off,volatile",
							mntLowerDir,
							mntUpperDir,
							mntWorkDir,
						),
					),
				)
			}

			return false
		})

		if err != nil {
			return err
		}
	}

	switch sb.strategy {
	case Files:
		sb.nsjailMounts = append(
			sb.nsjailMounts,
			fmt.Sprintf(`mount { src: %q dst: %q is_bind: true rw: true }`, sb.sandboxDir, inputRootMount),
		)
	case OverlayFS, FuseFS:
		sb.nsjailMounts = append(
			sb.nsjailMounts,
			fmt.Sprintf(`mount { src: "overlay" dst: %q fstype: "overlay" options: %q rw: true }`,
				inputRootMount,
				fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s,userxattr,index=off,xino=off,volatile",
					sb.overlayLowerDir,
					sb.overlayUpperDir,
					sb.overlayWorkDir,
				),
			),
		)
	}

	return nil
}

// buildMerkleTree ingests files under path into the CAS and returns the root
// Directory and its distinct descendants topologically sorted. Unsupported
// entries are reported together in a *model.OutputShapeViolationError.
func (sb *Sandbox) buildMerkleTree(path, pathFromWorkDir string) (*repb.Directory, []*repb.Directory, error) {
	// Collect the Directories in post-order and reverse it. A parent-first
	// walk that skips repeated Directories would put a Directory with two
	// parents before the second one.
	root, children, err := sb.walkMerkleTree(path, pathFromWorkDir, make(map[digest.Digest]bool))
	if err != nil {
		return nil, nil, err
	}
	slices.Reverse(children)
	return root, children, nil
}

// walkMerkleTree does the work of buildMerkleTree, but returns the
// Directories below path in post-order, each after those it contains. It
// skips the Directories in seen and adds the others to it.
func (sb *Sandbox) walkMerkleTree(path, pathFromWorkDir string, seen map[digest.Digest]bool) (*repb.Directory, []*repb.Directory, error) {
	dir := &repb.Directory{}
	var descendants []*repb.Directory
	var violations []*errpb.PreconditionFailure_Violation

	// List the directory. os.ReadDir sorts the entries by name, so the nodes
	// of dir need no further sorting.
	dirEntries, err := os.ReadDir(path)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read directory: %w", err)
	}

	// Add each entry to dir.
	for _, dirEntry := range dirEntries {
		subject := filepath.ToSlash(filepath.Join(pathFromWorkDir, dirEntry.Name()))
		switch {
		case dirEntry.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(filepath.Join(path, dirEntry.Name()))
			if err != nil {
				return nil, nil, fmt.Errorf("failed to read symlink: %w", err)
			}
			// Report an absolute target, as collectOutputSymlink does.
			if model.IsAbsSymlinkTarget(target) {
				violations = append(violations, shapeViolation(subject, "output %q is a symlink to the absolute path %q, which is not allowed", subject, target))
				continue
			}
			dir.Symlinks = append(dir.Symlinks, &repb.SymlinkNode{
				Name:   dirEntry.Name(),
				Target: filepath.ToSlash(target),
			})
		case dirEntry.IsDir():
			subRoot, subDescendants, err := sb.walkMerkleTree(filepath.Join(path, dirEntry.Name()), subject, seen)
			if verr, ok := errors.AsType[*model.OutputShapeViolationError](err); ok {
				// Collect the subtree's violations, and go on looking for
				// more in the rest of the tree.
				violations = append(violations, verr.Violations...)
				continue
			}
			if err != nil {
				return nil, nil, fmt.Errorf("failed to build merkle tree: %w", err)
			}
			d, err := sb.digestFn.FromMessage(subRoot)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to get digest: %w", err)
			}
			dir.Directories = append(dir.Directories, &repb.DirectoryNode{
				Name:   dirEntry.Name(),
				Digest: d.Proto(),
			})
			descendants = append(descendants, subDescendants...)
			if !seen[d] {
				seen[d] = true
				descendants = append(descendants, subRoot)
			}
		case !dirEntry.Type().IsRegular():
			// In overlay sandboxes, deleting a lower-layer entry leaves a
			// 0/0 char-device whiteout in upperdir; skip it as absent.
			if sb.strategy != Files && dirEntry.Type()&fs.ModeCharDevice != 0 {
				fi, err := dirEntry.Info()
				if err != nil {
					return nil, nil, fmt.Errorf("failed to get file info: %w", err)
				}
				if isOverlayWhiteout(fi) {
					continue
				}
			}
			// Don't hash a special file: reading a FIFO blocks until a
			// writer opens it.
			violations = append(violations, shapeViolation(subject, "output %q is a special file (mode: %q), which is not supported", subject, dirEntry.Type().String()))
		default:
			// Read the file mode before ingesting: IngestFile renames the file
			// into the CAS, after which dirEntry.Info() would fail.
			fi, err := dirEntry.Info()
			if err != nil {
				return nil, nil, fmt.Errorf("failed to get file info: %w", err)
			}
			m, err := sb.cas.IngestFile(filepath.Join(path, dirEntry.Name()))
			if err != nil {
				return nil, nil, fmt.Errorf("failed to move file into CAS: %w", err)
			}
			fileDigest, ok := m[sb.digestFn]
			if !ok {
				return nil, nil, fmt.Errorf("ingested file %q has no %s digest", subject, sb.digestFn)
			}
			fileNode := &repb.FileNode{
				Name:         dirEntry.Name(),
				Digest:       fileDigest.Proto(),
				IsExecutable: fi.Mode()&0111 != 0,
			}
			dir.Files = append(dir.Files, fileNode)
		}
	}

	// Report the entries that dir can't carry instead of storing dir
	// without them.
	if len(violations) > 0 {
		return nil, nil, &model.OutputShapeViolationError{Violations: violations}
	}

	// Store dir in the CAS.
	dirBytes, err := proto.Marshal(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal directory: %w", err)
	}
	if _, err = sb.cas.Put(sb.digestFn, dirBytes); err != nil {
		return nil, nil, err
	}

	return dir, descendants, nil
}

// outputFullPath returns the on-disk location of the output name in the
// directory k of the input root. Each sandbox strategy keeps writable files
// in a different place: Files in the sandbox directory, OverlayFS and FuseFS
// in the shared overlay upper directory, and NestedOverlayFS in the upper
// directory of the overlay mounted for dir.
func (sb *Sandbox) outputFullPath(k []byte, dir *model.KajiyaDirectory, name string) string {
	switch sb.strategy {
	case Files:
		return filepath.Join(sb.sandboxDir, string(k), name)
	case OverlayFS, FuseFS:
		return filepath.Join(sb.overlayUpperDir, string(k), name)
	case NestedOverlayFS:
		return filepath.Join(sb.overlayUpperDir, mountID(dir), name)
	}
	return ""
}

// shapeViolation returns a PreconditionFailure violation for the output
// subject, which the result can't carry: its type contradicts its
// declaration, it is a special file, or it is a symlink with an absolute
// target. The description is formatted from format and args.
func shapeViolation(subject, format string, args ...any) *errpb.PreconditionFailure_Violation {
	return &errpb.PreconditionFailure_Violation{
		Type:        "INVALID_ARGUMENT",
		Subject:     subject,
		Description: fmt.Sprintf(format, args...),
	}
}

// UploadOutputs moves declared outputs into the CAS and populates actionResult,
// skipping missing outputs. Outputs with unsupported shapes or types are omitted
// and reported together in a *model.OutputShapeViolationError.
func (sb *Sandbox) UploadOutputs(action *model.Action, actionResult *repb.ActionResult) (err error) {
	// Upload each declared output, collecting shape violations.
	var violations []*errpb.PreconditionFailure_Violation
	action.InputTrie.Root().Walk(func(k []byte, dir *model.KajiyaDirectory) bool {
		for _, outputPath := range dir.Outputs {
			// Locate the output on disk and relative to the working
			// directory.
			fullPath := sb.outputFullPath(k, dir, outputPath.Name)
			var pathFromWorkDir string
			pathFromWorkDir, err = filepath.Rel(action.WorkingDir, filepath.Join(string(k), outputPath.Name))
			if err != nil {
				slog.Error("failed to get relative path", "error", err)
				return true
			}
			pathFromWorkDir = filepath.ToSlash(pathFromWorkDir)

			// Skip outputs that the action didn't create.
			var lfi os.FileInfo
			lfi, err = os.Lstat(fullPath)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					// Suppress the log for clang-crashreports, which is
					// almost never present.
					if filepath.Base(outputPath.Name) != "clang-crashreports" {
						slog.Warn("ignoring missing output", "path", fullPath)
					}
					err = nil
					continue
				}
				return true
			}

			// Upload or record the output according to its type on disk.
			var v *errpb.PreconditionFailure_Violation
			switch {
			case lfi.Mode()&os.ModeSymlink != 0:
				v, err = sb.collectOutputSymlink(fullPath, pathFromWorkDir, outputPath.Type, actionResult)
			case lfi.IsDir():
				v, err = sb.collectOutputDirectory(fullPath, pathFromWorkDir, outputPath.Type, action.OutputDirectoryFormat, actionResult)
			case lfi.Mode().IsRegular():
				v, err = sb.collectOutputFile(fullPath, pathFromWorkDir, lfi, outputPath.Type, actionResult)
			case sb.strategy != Files && isOverlayWhiteout(lfi):
				// Deleting a lower-layer input in an overlay sandbox leaves a
				// 0/0 char-device whiteout in upperdir; skip it as missing.
				if filepath.Base(outputPath.Name) != "clang-crashreports" {
					slog.Warn("ignoring missing output", "path", fullPath)
				}
				continue
			default:
				v = shapeViolation(pathFromWorkDir, "output %q is a special file (mode: %q), which is not supported", pathFromWorkDir, lfi.Mode().String())
			}
			if verr, ok := errors.AsType[*model.OutputShapeViolationError](err); ok {
				// An output directory reports the violations of its entries
				// this way. Collect them, and go on with the next output.
				violations = append(violations, verr.Violations...)
				err = nil
			}
			if err != nil {
				return true
			}
			if v != nil {
				violations = append(violations, v)
			}
		}
		return false
	})

	// Report a hard error in preference to the violations, which are
	// incomplete because the error stopped the walk.
	if err != nil {
		return err
	}
	if len(violations) > 0 {
		return &model.OutputShapeViolationError{Violations: violations}
	}
	return nil
}

// collectOutputFile moves the regular file output at fullPath, whose
// os.Lstat result is lfi, into the CAS and adds it to ar.OutputFiles. If the
// output was declared as a directory, it returns a violation instead.
func (sb *Sandbox) collectOutputFile(fullPath, pathFromWorkDir string, lfi os.FileInfo, decl model.FileType, ar *repb.ActionResult) (*errpb.PreconditionFailure_Violation, error) {
	// Check the declared type.
	if decl == model.Directory {
		return shapeViolation(pathFromWorkDir, "output %q is a file, but was expected to be a directory", pathFromWorkDir), nil
	}

	// Move the file into the CAS.
	m, err := sb.cas.IngestFile(fullPath)
	if err != nil {
		return nil, err
	}
	fileDigest, ok := m[sb.digestFn]
	if !ok {
		return nil, fmt.Errorf("ingested output %q has no %s digest", pathFromWorkDir, sb.digestFn)
	}

	// Record it in the result.
	ar.OutputFiles = append(ar.OutputFiles, &repb.OutputFile{
		Path:         pathFromWorkDir,
		Digest:       fileDigest.Proto(),
		IsExecutable: lfi.Mode()&0111 != 0,
	})
	return nil, nil
}

// collectOutputDirectory moves the directory output at fullPath into the CAS
// in the given format and adds it to ar.OutputDirectories. If the output was
// declared as a file, it returns a violation instead. If entries of the
// directory can't be stored, it returns uploadOutputDirectory's
// *model.OutputShapeViolationError and leaves the directory out of ar.
func (sb *Sandbox) collectOutputDirectory(fullPath, pathFromWorkDir string, decl model.FileType, format repb.Command_OutputDirectoryFormat, ar *repb.ActionResult) (*errpb.PreconditionFailure_Violation, error) {
	// Check the declared type.
	if decl == model.File {
		return shapeViolation(pathFromWorkDir, "output %q is a directory, but was expected to be a file", pathFromWorkDir), nil
	}

	// Upload the directory and record it in the result.
	od, err := sb.uploadOutputDirectory(fullPath, pathFromWorkDir, format)
	if err != nil {
		return nil, err
	}
	ar.OutputDirectories = append(ar.OutputDirectories, od)
	return nil, nil
}

// collectOutputSymlink adds the symlink output at fullPath to the symlink
// field of ar that matches decl, the Command field that requested it,
// whatever the link's target is. It returns a violation for a link with an
// absolute target.
func (sb *Sandbox) collectOutputSymlink(fullPath, pathFromWorkDir string, decl model.FileType, ar *repb.ActionResult) (*errpb.PreconditionFailure_Violation, error) {
	// Read the target stored in the link, with the / separators that REAPI
	// uses on every platform.
	target, err := os.Readlink(fullPath)
	if err != nil {
		return nil, err
	}
	link := &repb.OutputSymlink{Path: pathFromWorkDir, Target: filepath.ToSlash(target)}

	// Reject an absolute target: Kajiya advertises SymlinkAbsolutePathStrategy
	// DISALLOWED.
	if model.IsAbsSymlinkTarget(target) {
		return shapeViolation(pathFromWorkDir, "output %q is a symlink to the absolute path %q, which is not allowed", pathFromWorkDir, target), nil
	}

	// Report the link with the type expected by the action, without resolving
	// it, because a link to an input dangles in an overlay sandbox's upper
	// layer. This deviates from REAPI 2.0, which uses the target's type.
	switch decl {
	case model.File:
		ar.OutputFileSymlinks = append(ar.OutputFileSymlinks, link) //nolint:staticcheck // Pre-v2.1 clients read file symlinks here.
	case model.Directory:
		ar.OutputDirectorySymlinks = append(ar.OutputDirectorySymlinks, link) //nolint:staticcheck // Pre-v2.1 clients read directory symlinks here.
	case model.Unknown:
		ar.OutputSymlinks = append(ar.OutputSymlinks, link)
	}
	return nil, nil
}

// uploadOutputDirectory moves the output directory at fullPath into the CAS
// and returns its OutputDirectory for pathFromWorkDir in the given format.
// Every format stores a Directory blob for each directory in the tree. A Tree
// blob is topologically sorted, and the result says so. If the tree holds
// special files or symlinks with an absolute target, it returns
// buildMerkleTree's *model.OutputShapeViolationError.
func (sb *Sandbox) uploadOutputDirectory(fullPath, pathFromWorkDir string, format repb.Command_OutputDirectoryFormat) (*repb.OutputDirectory, error) {
	// Move the files into the CAS and store a Directory blob for each
	// directory.
	root, children, err := sb.buildMerkleTree(fullPath, pathFromWorkDir)
	if err != nil {
		return nil, err
	}
	od := &repb.OutputDirectory{Path: pathFromWorkDir}

	// Refer to the root's Directory blob unless the client wants only a
	// Tree.
	if format != repb.Command_TREE_ONLY {
		rootDigest, err := sb.digestFn.FromMessage(root)
		if err != nil {
			return nil, fmt.Errorf("failed to get digest: %w", err)
		}
		od.RootDirectoryDigest = rootDigest.Proto()
	}

	// Store a Tree blob and refer to it unless the client wants only
	// Directory blobs.
	if format != repb.Command_DIRECTORY_ONLY {
		treeBytes, err := proto.Marshal(&repb.Tree{Root: root, Children: children})
		if err != nil {
			return nil, fmt.Errorf("failed to marshal tree: %w", err)
		}
		d, err := sb.cas.Put(sb.digestFn, treeBytes)
		if err != nil {
			return nil, err
		}
		od.TreeDigest = d.Proto()
		od.IsTopologicallySorted = true
	}

	return od, nil
}
