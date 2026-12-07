// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package upstreamexec

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution/model"
)

// prepareInputData is the content of the one input file of the actions that
// putActionPair stores.
var prepareInputData = []byte("input-data")

// prepareInputRoot returns the input root of the actions that putActionPair
// stores, with digests under fn.
func prepareInputRoot(fn digest.Function) *repb.Directory {
	return &repb.Directory{
		Files: []*repb.FileNode{{Name: "in.txt", Digest: fn.FromBytes(prepareInputData).Proto()}},
	}
}

// putActionPair stores under SHA-256 a Command, an input root with one file,
// and an Action that refers to both and sets Timeout, DoNotCache and Salt. It
// returns the loaded action.
func putActionPair(t *testing.T, cas *blobstore.ContentAddressableStorage) *model.Action {
	t.Helper()
	put := func(m proto.Message) digest.Digest {
		t.Helper()
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		d, err := cas.Put(digest.SHA256, b)
		if err != nil {
			t.Fatalf("put: %v", err)
		}
		return d
	}
	if _, err := cas.Put(digest.SHA256, prepareInputData); err != nil {
		t.Fatalf("put input file: %v", err)
	}
	rootDigest := put(prepareInputRoot(digest.SHA256))
	cmdDigest := put(&repb.Command{Arguments: []string{"/bin/true"}})
	actionDigest := put(&repb.Action{
		CommandDigest:   cmdDigest.Proto(),
		InputRootDigest: rootDigest.Proto(),
		Timeout:         durationpb.New(90 * time.Second),
		DoNotCache:      true,
		Salt:            []byte("salty"),
	})
	action, err := model.LoadAction(digest.SHA256, actionDigest, cas)
	if err != nil {
		t.Fatalf("load action: %v", err)
	}
	return action
}

// TestPrepareUpstreamAction checks that prepareUpstreamAction translates the
// action to another digest function, forwards an action that needs no
// translation as it is, and returns the blobs that the forwarded action
// needs.
func TestPrepareUpstreamAction(t *testing.T) {
	for _, tc := range []struct {
		name      string
		translate bool // forward under GITSHA1 instead of SHA-256
	}{
		{name: "no_translation"},
		{name: "translate", translate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Prepare an action.
			cas := newMultiFnCAS(t)
			e := &Executor{cas: cas}
			action := putActionPair(t, cas)
			execFn := action.Fn
			if tc.translate {
				execFn = gitFn(t)
			}
			fwd, inputs, err := e.prepareUpstreamAction(action, execFn)
			if err != nil {
				t.Fatalf("prepareUpstreamAction: %v", err)
			}

			// Check that an action that needs no change is forwarded as it
			// is, with its own inputs.
			if !tc.translate {
				if fwd != action {
					t.Errorf("prepareUpstreamAction returned a copy %+v, want the action itself", fwd)
				}
				if got, want := inputs, collectInputDigests(action); !slices.Equal(got, want) {
					t.Errorf("inputs = %v, want %v", got, want)
				}
				return
			}

			// Check that the forwarded action differs only in its digest
			// function, its Action, its Command and its input root.
			if got, want := fwd.Fn, execFn; got != want {
				t.Errorf("forwarded digest function = %s, want %s", got, want)
			}
			if fwd.ActionDigest == action.ActionDigest {
				t.Errorf("forwarded action digest = original %s, want a rewritten action", fwd.ActionDigest)
			}
			wantRoot, err := execFn.FromMessage(prepareInputRoot(execFn))
			if err != nil {
				t.Fatalf("digest of the input root under %s: %v", execFn, err)
			}
			if got, want := fwd.InputRootDigest, wantRoot; got != want {
				t.Errorf("forwarded input root = %s, want %s", got, want)
			}
			if fwd.InputTrie != nil {
				t.Errorf("forwarded InputTrie = %v, want nil", fwd.InputTrie)
			}

			// Check that the stored Action refers to the stored Command and
			// the input root, and keeps the other fields.
			act, err := cas.Action(execFn, fwd.ActionDigest)
			if err != nil {
				t.Fatalf("read forwarded Action: %v", err)
			}
			if got, want := act.GetCommandDigest().GetHash(), fwd.CommandDigest.Hash; got != want {
				t.Errorf("forwarded Action's command digest = %s, want %s", got, want)
			}
			if got, want := act.GetInputRootDigest().GetHash(), wantRoot.Hash; got != want {
				t.Errorf("forwarded Action's input root = %s, want %s", got, want)
			}
			if got, want := act.GetTimeout().AsDuration(), 90*time.Second; got != want {
				t.Errorf("forwarded Action's timeout = %v, want %v", got, want)
			}
			if got, want := act.GetDoNotCache(), true; got != want {
				t.Errorf("forwarded Action's do_not_cache = %v, want %v", got, want)
			}
			if got, want := act.GetSalt(), []byte("salty"); !bytes.Equal(got, want) {
				t.Errorf("forwarded Action's salt = %q, want %q", got, want)
			}

			// Check that the stored Command keeps its arguments.
			cmd, err := cas.Command(execFn, fwd.CommandDigest)
			if err != nil {
				t.Fatalf("read forwarded Command: %v", err)
			}
			if got, want := cmd.Arguments, []string{"/bin/true"}; !slices.Equal(got, want) {
				t.Errorf("forwarded Command's arguments = %q, want %q", got, want)
			}

			// Check that the inputs are the forwarded Action and Command and
			// the input tree, all under execFn.
			wantInputs := []digest.Digest{fwd.ActionDigest, fwd.CommandDigest, wantRoot, execFn.FromBytes(prepareInputData)}
			if got, want := inputs, wantInputs; !slices.Equal(got, want) {
				t.Errorf("inputs = %v, want %v", got, want)
			}
		})
	}
}
