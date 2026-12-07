// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.chromium.org/build/hashigo/digest"
	repb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/kajiya/blobstore"
	"go.chromium.org/build/kajiya/execution/model"
)

// newFilesSandboxForTest returns a Sandbox that uses the Files strategy, with
// an empty CAS and sandbox directory in temporary directories. That is all
// that UploadOutputs needs for this strategy.
func newFilesSandboxForTest(t *testing.T) *Sandbox {
	t.Helper()
	cas, err := blobstore.New(t.Context(), filepath.Join(t.TempDir(), "cas"))
	if err != nil {
		t.Fatalf("blobstore.New: %v", err)
	}
	return &Sandbox{
		cas:        cas,
		digestFn:   digest.SHA256,
		sandboxDir: t.TempDir(),
		strategy:   Files,
	}
}

// actionWithOutputs returns a model.Action that declares outputs, in that
// order, in its input root. Its working directory is the input root, so each
// output's path relative to the working directory is its name.
func actionWithOutputs(outputs []model.KajiyaOutput) *model.Action {
	return &model.Action{
		WorkingDir: ".",
		InputTrie:  makeTrie(map[string]*model.KajiyaDirectory{"": {}}),
		Outputs:    map[string][]model.KajiyaOutput{"": outputs},
	}
}

// asViolationError returns the *model.OutputShapeViolationError in err's
// chain. It fails the test if there is none.
func asViolationError(t *testing.T, err error) *model.OutputShapeViolationError {
	t.Helper()
	verr, ok := errors.AsType[*model.OutputShapeViolationError](err)
	if !ok {
		t.Fatalf("UploadOutputs: got %T (%v), want *model.OutputShapeViolationError", err, err)
	}
	return verr
}

// shapeViolationCase declares one output, sets up an on-disk shape that
// contradicts the declaration, and describes the violation that
// UploadOutputs reports for it.
type shapeViolationCase struct {
	name        string
	decl        model.FileType
	outputName  string
	setup       func(t *testing.T, fullPath string)
	wantSubstr  string
	wantSubject string
}

// runShapeViolationCases runs each case as a subtest against a fresh
// Files-strategy sandbox and checks that it produces exactly the expected
// violation.
func runShapeViolationCases(t *testing.T, tests []shapeViolationCase) {
	t.Helper()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Create the output with the wrong shape.
			sb := newFilesSandboxForTest(t)
			action := actionWithOutputs([]model.KajiyaOutput{{Name: tc.outputName, Type: tc.decl}})
			tc.setup(t, filepath.Join(sb.sandboxDir, tc.outputName))

			// Upload the outputs and check the violation.
			verr := asViolationError(t, sb.UploadOutputs(action, &repb.ActionResult{}))
			if got, want := len(verr.Violations), 1; got != want {
				t.Fatalf("got %d violations, want %d (%v)", got, want, verr.Violations)
			}
			v := verr.Violations[0]
			if got, want := v.Type, "INVALID_ARGUMENT"; got != want {
				t.Errorf("Type = %q, want %q", got, want)
			}
			if got, want := v.Subject, tc.wantSubject; got != want {
				t.Errorf("Subject = %q, want %q", got, want)
			}
			if got, want := v.Description, tc.wantSubstr; !strings.Contains(got, want) {
				t.Errorf("Description = %q, want substring %q", got, want)
			}
		})
	}
}

// TestUploadOutputsShapeViolations checks each case in which UploadOutputs
// reports a violation for a regular file, directory or symlink output. The
// special-file cases need a FIFO and are in the unix-only test.
func TestUploadOutputsShapeViolations(t *testing.T) {
	runShapeViolationCases(t, []shapeViolationCase{
		{
			name:       "file_declared_as_directory",
			decl:       model.Directory,
			outputName: "out",
			setup: func(t *testing.T, fullPath string) {
				if err := os.WriteFile(fullPath, []byte("hi"), 0o644); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
			},
			wantSubstr:  "is a file, but was expected to be a directory",
			wantSubject: "out",
		},
		{
			name:       "directory_declared_as_file",
			decl:       model.File,
			outputName: "out",
			setup: func(t *testing.T, fullPath string) {
				if err := os.Mkdir(fullPath, 0o755); err != nil {
					t.Fatalf("Mkdir: %v", err)
				}
			},
			wantSubstr:  "is a directory, but was expected to be a file",
			wantSubject: "out",
		},
		{
			name:       "absolute_symlink_declared_as_file",
			decl:       model.File,
			outputName: "out",
			setup: func(t *testing.T, fullPath string) {
				target := filepath.Join(filepath.Dir(fullPath), "target_file")
				if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
					t.Fatalf("WriteFile target: %v", err)
				}
				if err := os.Symlink(target, fullPath); err != nil {
					t.Fatalf("Symlink: %v", err)
				}
			},
			wantSubstr:  "is a symlink to the absolute path",
			wantSubject: "out",
		},
		{
			name:       "absolute_symlink_in_output_paths",
			decl:       model.Unknown,
			outputName: "out",
			setup: func(t *testing.T, fullPath string) {
				target := filepath.Join(filepath.Dir(fullPath), "target_dir")
				if err := os.Mkdir(target, 0o755); err != nil {
					t.Fatalf("Mkdir target: %v", err)
				}
				if err := os.Symlink(target, fullPath); err != nil {
					t.Fatalf("Symlink: %v", err)
				}
			},
			wantSubstr:  "is a symlink to the absolute path",
			wantSubject: "out",
		},
		{
			name:       "dangling_absolute_symlink",
			decl:       model.File,
			outputName: "out",
			setup: func(t *testing.T, fullPath string) {
				if err := os.Symlink(filepath.Join(filepath.Dir(fullPath), "missing"), fullPath); err != nil {
					t.Fatalf("Symlink: %v", err)
				}
			},
			wantSubstr:  "is a symlink to the absolute path",
			wantSubject: "out",
		},
		{
			// A rooted target, which Windows doesn't consider absolute.
			name:       "rooted_symlink",
			decl:       model.File,
			outputName: "out",
			setup: func(t *testing.T, fullPath string) {
				if err := os.Symlink("/missing", fullPath); err != nil {
					t.Fatalf("Symlink: %v", err)
				}
			},
			wantSubstr:  "is a symlink to the absolute path",
			wantSubject: "out",
		},
		{
			name:       "absolute_symlink_in_output_directory",
			decl:       model.Directory,
			outputName: "out",
			setup: func(t *testing.T, fullPath string) {
				if err := os.MkdirAll(filepath.Join(fullPath, "sub"), 0o755); err != nil {
					t.Fatalf("MkdirAll: %v", err)
				}
				if err := os.Symlink(filepath.Dir(fullPath), filepath.Join(fullPath, "sub", "link")); err != nil {
					t.Fatalf("Symlink: %v", err)
				}
			},
			wantSubstr:  "is a symlink to the absolute path",
			wantSubject: "out/sub/link",
		},
	})
}

// TestUploadOutputsDirectoryViolations checks that UploadOutputs reports
// every entry of an output directory that a Directory can't carry, leaves the
// directory out of the ActionResult, and still uploads the other outputs.
func TestUploadOutputsDirectoryViolations(t *testing.T) {
	// Declare an output directory and an output file.
	sb := newFilesSandboxForTest(t)
	action := actionWithOutputs([]model.KajiyaOutput{
		{Name: "out", Type: model.Directory},
		{Name: "good.txt", Type: model.File},
	})

	// Make the action produce an output directory with two absolute
	// symlinks, one of them in a subdirectory, next to a regular file.
	outDir := filepath.Join(sb.sandboxDir, "out")
	if err := os.MkdirAll(filepath.Join(outDir, "sub"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	for _, path := range []string{"good.txt", "out/b.txt"} {
		if err := os.WriteFile(filepath.Join(sb.sandboxDir, path), []byte("ok"), 0o644); err != nil {
			t.Fatalf("WriteFile %s: %v", path, err)
		}
	}
	for _, path := range []string{"out/a", "out/sub/c"} {
		if err := os.Symlink(sb.sandboxDir, filepath.Join(sb.sandboxDir, path)); err != nil {
			t.Fatalf("Symlink %s: %v", path, err)
		}
	}

	// Upload the outputs and check the violations.
	ar := &repb.ActionResult{}
	verr := asViolationError(t, sb.UploadOutputs(action, ar))
	var subjects []string
	for _, v := range verr.Violations {
		subjects = append(subjects, v.Subject)
	}
	if got, want := subjects, []string{"out/a", "out/sub/c"}; !slices.Equal(got, want) {
		t.Errorf("violation subjects = %q, want %q", got, want)
	}

	// Check that the result leaves out the directory but has the file.
	if got, want := len(ar.OutputDirectories), 0; got != want {
		t.Errorf("got %d output directories, want %d (%v)", got, want, ar.OutputDirectories)
	}
	if got, want := len(ar.OutputFiles), 1; got != want {
		t.Fatalf("got %d output files, want %d", got, want)
	}
	if got, want := ar.OutputFiles[0].Path, "good.txt"; got != want {
		t.Errorf("output file Path = %q, want %q", got, want)
	}
}

// TestUploadOutputsMixedBatch checks that a shape violation doesn't stop
// UploadOutputs from uploading the outputs after it: the good output ends up
// in the ActionResult, and the returned error reports the bad one. The
// FailedPrecondition status relies on this to list every bad output, not
// only the first.
func TestUploadOutputsMixedBatch(t *testing.T) {
	// Declare the bad output before the good one. UploadOutputs visits a
	// directory's outputs in their order in Action.Outputs.
	sb := newFilesSandboxForTest(t)
	action := actionWithOutputs([]model.KajiyaOutput{
		{Name: "wrong_kind", Type: model.Directory},
		{Name: "good.txt", Type: model.File},
	})

	// Make the action produce a regular file for both outputs, which
	// contradicts the declaration of wrong_kind.
	if err := os.WriteFile(filepath.Join(sb.sandboxDir, "wrong_kind"), []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile wrong_kind: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sb.sandboxDir, "good.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatalf("WriteFile good.txt: %v", err)
	}

	// Upload the outputs and check the violation.
	ar := &repb.ActionResult{}
	verr := asViolationError(t, sb.UploadOutputs(action, ar))
	if got, want := len(verr.Violations), 1; got != want {
		t.Fatalf("got %d violations, want %d (%v)", got, want, verr.Violations)
	}
	if got, want := verr.Violations[0].Subject, "wrong_kind"; got != want {
		t.Errorf("violation Subject = %q, want %q", got, want)
	}

	// Check that the good output was still uploaded.
	if got, want := len(ar.OutputFiles), 1; got != want {
		t.Fatalf("got %d output files, want %d", got, want)
	}
	if got, want := ar.OutputFiles[0].Path, "good.txt"; got != want {
		t.Errorf("output file Path = %q, want %q", got, want)
	}
}

// TestUploadOutputsOrder checks that UploadOutputs lists outputs by directory,
// in sorted order of the trie keys, and within a directory in declaration
// order, so that runs of the same action list them in the same order.
func TestUploadOutputsOrder(t *testing.T) {
	// Declare two outputs, out of sorted order, in each of six directories.
	// Fill the map in reverse order: a range over a small map starts at a
	// random entry but otherwise tends to follow insertion order, so it then
	// hardly ever visits the directories in sorted order.
	sb := newFilesSandboxForTest(t)
	keys := []string{"", "a/", "b/", "c/", "d/", "e/"}
	trieDirs := make(map[string]*model.KajiyaDirectory)
	outputs := make(map[string][]model.KajiyaOutput)
	for _, k := range slices.Backward(keys) {
		trieDirs[k] = &model.KajiyaDirectory{}
		outputs[k] = []model.KajiyaOutput{
			{Name: "z.out", Type: model.File},
			{Name: "y.out", Type: model.File},
		}
	}
	action := &model.Action{
		WorkingDir: ".",
		InputTrie:  makeTrie(trieDirs),
		Outputs:    outputs,
	}

	// Make the action produce every output, and compute the expected order.
	var want []string
	for _, k := range keys {
		for _, o := range outputs[k] {
			p := filepath.Join(k, o.Name)
			if err := os.MkdirAll(filepath.Join(sb.sandboxDir, k), 0o755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			if err := os.WriteFile(filepath.Join(sb.sandboxDir, p), []byte(p), 0o644); err != nil {
				t.Fatalf("WriteFile %s: %v", p, err)
			}
			want = append(want, filepath.ToSlash(p))
		}
	}

	// Upload the outputs and check their order.
	ar := &repb.ActionResult{}
	if err := sb.UploadOutputs(action, ar); err != nil {
		t.Fatalf("UploadOutputs: %v", err)
	}
	var got []string
	for _, f := range ar.OutputFiles {
		got = append(got, f.Path)
	}
	if !slices.Equal(got, want) {
		t.Errorf("output file paths = %v, want %v", got, want)
	}
}
