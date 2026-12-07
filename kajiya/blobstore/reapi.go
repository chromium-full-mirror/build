// Copyright 2024 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package blobstore

import (
	"errors"
	"fmt"
	"slices"

	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"
)

// proto reads a proto message with the given digest from the CAS and unmarshals it into m.
// It fails with a *MalformedBlobError if the blob doesn't parse as m.
func (c *ContentAddressableStorage) proto(fn digest.Function, d digest.Digest, m proto.Message) error {
	msgBytes, err := c.Get(fn, d)
	if err != nil {
		return fmt.Errorf("failed to get protobuf from CAS: %w", err)
	}
	if err := proto.Unmarshal(msgBytes, m); err != nil {
		return &MalformedBlobError{Digest: d, Message: string(m.ProtoReflect().Descriptor().Name()), Err: err}
	}
	return nil
}

// Action reads an Action message with the given digest from the CAS.
func (c *ContentAddressableStorage) Action(fn digest.Function, actionDigest digest.Digest) (*repb.Action, error) {
	action := &repb.Action{}
	if err := c.proto(fn, actionDigest, action); err != nil {
		return nil, fmt.Errorf("failed to get Action message from CAS: %w", err)
	}
	return action, nil
}

// Command reads a Command message with the given digest from the CAS.
func (c *ContentAddressableStorage) Command(fn digest.Function, cmdDigest digest.Digest) (*repb.Command, error) {
	cmd := &repb.Command{}
	if err := c.proto(fn, cmdDigest, cmd); err != nil {
		return nil, fmt.Errorf("failed to get Command message from CAS: %w", err)
	}
	return cmd, nil
}

// MalformedBlobError reports a blob that isn't a valid REAPI message of the
// type that it is read as. Either the blob doesn't parse, or a digest in it
// is missing or malformed. For example, a DirectoryNode may name a blob that
// holds a file.
type MalformedBlobError struct {
	// Digest is the blob's digest.
	Digest digest.Digest
	// Message is the name of the message type, such as "Directory".
	Message string
	// Err is the error from parsing the blob, or one that names the node
	// whose digest is invalid.
	Err error
}

// Error names the blob and the message type.
func (e *MalformedBlobError) Error() string {
	return fmt.Sprintf("blob %s is not a valid %s message: %v", e.Digest, e.Message, e.Err)
}

// Unwrap returns Err.
func (e *MalformedBlobError) Unwrap() error {
	return e.Err
}

// NoDigestError reports a node, such as a FileNode, a DirectoryNode or an
// OutputFile, that has no digest.
type NoDigestError struct {
	// Node is the kind of node, such as "FileNode".
	Node string
	// Name is the node's name or path.
	Name string
}

// Error names the node.
func (e *NoDigestError) Error() string {
	return fmt.Sprintf("%s %q has no digest", e.Node, e.Name)
}

// Directory reads a Directory message from the CAS and checks its node digests,
// returning *MalformedBlobError (wrapping *NoDigestError if absent) on error.
func (c *ContentAddressableStorage) Directory(fn digest.Function, dirDigest digest.Digest) (*repb.Directory, error) {
	// Read the Directory message.
	dir := &repb.Directory{}
	if err := c.proto(fn, dirDigest, dir); err != nil {
		return nil, fmt.Errorf("failed to get Directory message from CAS: %w", err)
	}

	// Check the digests of its nodes.
	if err := checkNodeDigests(fn, dir); err != nil {
		return nil, &MalformedBlobError{Digest: dirDigest, Message: "Directory", Err: err}
	}
	return dir, nil
}

// Tree reads a Tree message from the CAS and checks node digests in all of its
// directories, returning *MalformedBlobError (wrapping *NoDigestError if absent).
func (c *ContentAddressableStorage) Tree(fn digest.Function, treeDigest digest.Digest) (*repb.Tree, error) {
	// Read the Tree message.
	tree := &repb.Tree{}
	if err := c.proto(fn, treeDigest, tree); err != nil {
		return nil, fmt.Errorf("failed to get Tree message from CAS: %w", err)
	}

	// Check the digests of the nodes in its directories.
	if err := checkNodeDigests(fn, tree.GetRoot()); err != nil {
		return nil, &MalformedBlobError{Digest: treeDigest, Message: "Tree", Err: fmt.Errorf("root: %w", err)}
	}
	for i, child := range tree.GetChildren() {
		if err := checkNodeDigests(fn, child); err != nil {
			return nil, &MalformedBlobError{Digest: treeDigest, Message: "Tree", Err: fmt.Errorf("child %d: %w", i, err)}
		}
	}
	return tree, nil
}

// checkNodeDigests returns an error that names the first FileNode or
// DirectoryNode in dir whose digest isn't a valid digest under fn. The error
// is a *NoDigestError if the node has no digest.
func checkNodeDigests(fn digest.Function, dir *repb.Directory) error {
	// check returns the error for the node of the given kind and name with
	// digest d, or nil if d is valid.
	check := func(kind, name string, d *repb.Digest) error {
		if d == nil {
			return &NoDigestError{Node: kind, Name: name}
		}
		if _, err := fn.FromProto(d); err != nil {
			return fmt.Errorf("%s %q has an invalid digest: %w", kind, name, err)
		}
		return nil
	}

	// Check the files, then the subdirectories.
	for _, f := range dir.GetFiles() {
		if err := check("FileNode", f.GetName(), f.GetDigest()); err != nil {
			return err
		}
	}
	for _, d := range dir.GetDirectories() {
		if err := check("DirectoryNode", d.GetName(), d.GetDigest()); err != nil {
			return err
		}
	}
	return nil
}

// FlattenDirectory reads a Directory message with the given digest from the CAS and returns flat
// lists with the digests as well as the messages of the root directory and all subdirectories,
// in breadth-first order. Subdirectories use the same digest function as the root. If directories
// are missing, it returns the rest of the tree along with a *MissingBlobsError that lists them.
func (c *ContentAddressableStorage) FlattenDirectory(fn digest.Function, rootDigest digest.Digest) (dirDigests []digest.Digest, dirs []*repb.Directory, err error) {
	return c.flattenDirectory(fn, rootDigest, nil)
}

// flattenDirectory implements FlattenDirectory. If present is not nil, a directory for which
// present returns false counts as missing even if the CAS has it.
func (c *ContentAddressableStorage) flattenDirectory(fn digest.Function, rootDigest digest.Digest, present func(digest.Digest) bool) (dirDigests []digest.Digest, dirs []*repb.Directory, err error) {
	// Create a queue of directories to process and add the root directory.
	queue := []digest.Digest{rootDigest}
	var missing []digest.Digest

	// Iteratively process the directories.
	for i := 0; i < len(queue); i++ {
		// Get the blob for the directory message from the CAS. A directory
		// that present rejects counts as missing. A missing directory's own
		// subdirectories never enter the queue, so its whole subtree is left
		// out.
		if present != nil && !present(queue[i]) {
			if !slices.Contains(missing, queue[i]) {
				missing = append(missing, queue[i])
			}
			continue
		}
		directory, err := c.Directory(fn, queue[i])
		if _, ok := errors.AsType[*MissingBlobsError](err); ok {
			if !slices.Contains(missing, queue[i]) {
				missing = append(missing, queue[i])
			}
			continue
		}
		if err != nil {
			return nil, nil, err
		}

		// Add the directory to the response.
		dirDigests = append(dirDigests, queue[i])
		dirs = append(dirs, directory)

		// Add all subdirectory nodes to the queue.
		for _, subDirNode := range directory.Directories {
			// Parse the digest.
			subDigest, err := fn.FromProto(subDirNode.Digest)
			if err != nil {
				return nil, nil, fmt.Errorf("invalid digest: %v", err)
			}
			queue = append(queue, subDigest)
		}
	}

	// Report the missing directories along with the rest of the tree.
	if len(missing) > 0 {
		return dirDigests, dirs, &MissingBlobsError{Fn: fn, Blobs: missing}
	}
	return dirDigests, dirs, nil
}
