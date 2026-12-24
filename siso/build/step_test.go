// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/path"
)

type fakeStepDef struct {
	actionName             string
	command                string
	triggerInputs          []path.Path
	outputs                []path.Path
	localOutputs           []path.Path
	pure                   bool
	platform               map[string]string
	sandbox                map[string]string
	depfile                path.Path
	bindings               map[string]string
	expandedInputs         func(context.Context) []path.Path
	expandedCaseSensitives func(context.Context, []path.Path) []path.Path
	checkMissingDeps       func(context.Context, []path.Path) (bool, error)
	unreachableGenerated   func(path.Path) bool
	handle                 func(context.Context, *execute.Cmd) error
}

func (f fakeStepDef) String() string { return fmt.Sprintf("%#v", f) }
func (f fakeStepDef) Next() StepDef  { return nil }

func (f fakeStepDef) EnsureRule(context.Context) {}

func (f fakeStepDef) RuleName() string   { return "" }
func (f fakeStepDef) ActionName() string { return f.actionName }
func (f fakeStepDef) Args(context.Context) []string {
	return strings.Split(f.command, " ")
}
func (fakeStepDef) IsPhony() bool   { return false }
func (fakeStepDef) CmdHash() []byte { return []byte("<cmdhash>") }
func (f fakeStepDef) Binding(b string) string {
	if v, ok := f.bindings[b]; ok {
		return v
	}
	switch b {
	case "command":
		return f.command
	}
	return ""
}

func (f fakeStepDef) Depfile(context.Context) path.Path { return f.depfile }
func (f fakeStepDef) Rspfile(context.Context) path.Path { return "" }

func (fakeStepDef) Inputs(context.Context) []path.Path                { return nil }
func (f fakeStepDef) TriggerInputs(context.Context) []path.Path       { return f.triggerInputs }
func (fakeStepDef) ExpandedTriggerInputs(context.Context) []path.Path { return nil }

func (fakeStepDef) DepInputs(context.Context) (iter.Seq[path.Path], error) {
	return func(yield func(path.Path) bool) {}, nil
}

func (fakeStepDef) DepsBaseInputs(ctx context.Context, inputs []path.Path, includeOrderOnly bool) []path.Path {
	return inputs
}

func (fakeStepDef) ToolInputs(context.Context) []path.Path { return nil }
func (f fakeStepDef) HasCaseSensitives() bool {
	return f.expandedCaseSensitives != nil
}
func (f fakeStepDef) ExpandedCaseSensitives(ctx context.Context, in []path.Path) []path.Path {
	if f.expandedCaseSensitives != nil {
		return f.expandedCaseSensitives(ctx, in)
	}
	return in
}
func (f fakeStepDef) ExpandedInputs(ctx context.Context) []path.Path {
	if f.expandedInputs == nil {
		return nil
	}
	return f.expandedInputs(ctx)
}
func (fakeStepDef) NewestIndirectInput(context.Context, *sync.Map, func(path.Path) (InputState, error)) (InputState, error) {
	return InputState{}, nil
}

func (fakeStepDef) RemoteInputs() map[path.Path]path.Path { return nil }

func (f fakeStepDef) CheckMissingDeps(ctx context.Context, in []path.Path) (bool, error) {
	if f.checkMissingDeps != nil {
		return f.checkMissingDeps(ctx, in)
	}
	return false, nil
}

func (f fakeStepDef) UnreachableGeneratedFunc(context.Context) func(path.Path) bool {
	if f.unreachableGenerated != nil {
		return f.unreachableGenerated
	}
	return func(path.Path) bool { return false }
}

func (f fakeStepDef) Handle(ctx context.Context, cmd *execute.Cmd) error {
	if f.handle != nil {
		return f.handle(ctx, cmd)
	}
	return nil
}

func (f fakeStepDef) Outputs(context.Context) []path.Path {
	return f.outputs
}

func (f fakeStepDef) PrimaryOutput(context.Context) path.Path {
	if len(f.outputs) == 0 {
		return "<output>"
	}
	return f.outputs[0]
}

func (fakeStepDef) AuxiliaryLogOutputFiles(context.Context) []path.Path { return nil }
func (fakeStepDef) AuxiliaryLogOutputDirs(context.Context) []path.Path  { return nil }

func (f fakeStepDef) LocalOutputs(context.Context) []path.Path { return f.localOutputs }
func (f fakeStepDef) Pure() bool                               { return f.pure }
func (f fakeStepDef) Platform() map[string]string              { return f.platform }
func (fakeStepDef) IsRemoteRule() bool                         { return false }
func (f fakeStepDef) Sandbox() map[string]string               { return f.sandbox }
func (fakeStepDef) RecordDeps(context.Context, string, time.Time, digest.Digest, []string) (bool, error) {
	return false, nil
}
func (fakeStepDef) RuleFix(context.Context, []string, []string) []byte { return nil }

func TestStepSpanName(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stepDef fakeStepDef
		want    string
	}{
		{
			name: "cxx",
			stepDef: fakeStepDef{
				actionName: "cxx",
			},
			want: "cxx",
		},
		{
			name: "irt_x64_cxx",
			stepDef: fakeStepDef{
				actionName: "irt_x64_cxx",
			},
			want: "irt_x64_cxx",
		},
		{
			name: "mojo_generate_type_mappings.py",
			stepDef: fakeStepDef{
				actionName: "__content_browser_attribution_reporting_store_source_result_mojom_blink__type_mappings___build_toolchain_win_win_clang_x64__rule",
				command:    "python3 ../../mojo/public/tools/bindings/generate_type_mappings.py --output gen/content/browser/attribution_reporting/store_source_result_mojom_blink__type_mappings",
			},
			want: "../../mojo/public/tools/bindings/generate_type_mappings.py",
		},
		{
			name: "win_mojo_generate_type_mappings.py",
			stepDef: fakeStepDef{
				actionName: "__content_browser_attribution_reporting_store_source_result_mojom_blink__type_mappings___build_toolchain_win_win_clang_x64__rule",
				command:    "C:/b/s/w/ir/cipd_bin_packages/cpython3/bin/python3.exe ../../mojo/public/tools/bindings/generate_type_mappings.py --output gen/content/browser/attribution_reporting/store_source_result_mojom_blink__type_mappings",
			},
			want: "../../mojo/public/tools/bindings/generate_type_mappings.py",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := stepSpanName(tc.stepDef)
			if got != tc.want {
				t.Errorf("stepSpanName(stepDef)=%q; want=%q", got, tc.want)
			}
		})
	}
}

func TestStepRestatContent(t *testing.T) {
	for _, tc := range []struct {
		name          string
		restat        bool
		restatContent string
		want          bool
	}{
		{
			name:   "restat",
			restat: true,
			want:   true,
		},
		{
			name: "without_restat",
			want: false,
		},
		{
			name:          "explicit_restat_content_false",
			restat:        true,
			restatContent: "false",
			want:          false,
		},
		{
			name:          "explicit_restat_content_true",
			restatContent: "true",
			want:          true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bindings := map[string]string{}
			if tc.restat {
				bindings["restat"] = "true"
			}
			if tc.restatContent != "" {
				bindings["restat_content"] = tc.restatContent
			}
			stepDef := fakeStepDef{bindings: bindings}
			if got := stepRestatContent(stepDef); got != tc.want {
				t.Errorf("stepRestatContent()=%t; want %t", got, tc.want)
			}
		})
	}
}

func TestStepCutoffContent(t *testing.T) {
	for _, tc := range []struct {
		name        string
		experiments string
		bindings    map[string]string
		want        bool
	}{
		{
			name: "experiment_off",
			want: false,
		},
		{
			name:        "experiment_on",
			experiments: "cutoff-content",
			want:        true,
		},
		{
			name:        "experiment_on_restat",
			experiments: "cutoff-content",
			bindings:    map[string]string{"restat": "true"},
			want:        false,
		},
		{
			name:        "experiment_on_restat_content_false",
			experiments: "cutoff-content",
			bindings:    map[string]string{"restat": "true", "restat_content": "false"},
			want:        false,
		},
		{
			name:        "experiment_on_restat_content_false_without_restat",
			experiments: "cutoff-content",
			bindings:    map[string]string{"restat_content": "false"},
			want:        false,
		},
		{
			name:        "experiment_on_restat_content_true",
			experiments: "cutoff-content",
			bindings:    map[string]string{"restat": "true", "restat_content": "true"},
			want:        false,
		},
		{
			name:        "experiment_on_generator",
			experiments: "cutoff-content",
			bindings:    map[string]string{"generator": "1"},
			want:        false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetExperimentForTest(tc.experiments)
			t.Cleanup(func() { SetExperimentForTest("") })
			bindings := tc.bindings
			if bindings == nil {
				bindings = map[string]string{}
			}
			stepDef := fakeStepDef{bindings: bindings}
			if got := stepCutoffContent(stepDef); got != tc.want {
				t.Errorf("stepCutoffContent()=%t; want %t", got, tc.want)
			}
		})
	}
}

func TestStepMetrics(t *testing.T) {
	m := StepMetric{
		BuildID: "my-build-id",
		StepID:  "my-step-id",
		Utime:   IntervalMetric(5 * time.Second),
		Stime:   IntervalMetric(2 * time.Second),
		Majflt:  42,
	}

	s := NewStepForTest(1, fakeStepDef{})
	s.SetMetricsForTest(m)

	got := s.Metrics()
	if got.BuildID != m.BuildID || got.StepID != m.StepID || got.Utime != m.Utime || got.Stime != m.Stime || got.Majflt != m.Majflt {
		t.Errorf("s.Metrics()=%+v; want=%+v", got, m)
	}
}

func TestStepReadyToRunRecordsLastTwoInputs(t *testing.T) {
	for _, tc := range []struct {
		name     string
		releases []string // releasing step per wait, in completion order
		wantPrev string
		want2    string
	}{
		{
			name:     "NoInputs",
			releases: nil,
		},
		{
			name:     "SingleInput",
			releases: []string{"a"},
			wantPrev: "a",
		},
		{
			name:     "ThreeInputs",
			releases: []string{"a", "b", "c"},
			wantPrev: "c",
			want2:    "b",
		},
		{
			name:     "SameStepReleasesLastTwoWaits",
			releases: []string{"a", "b", "b"},
			wantPrev: "b",
			want2:    "a",
		},
		{
			// A release forwarded from a skipped root has no step ID; it
			// still counts as an input, so prev2 reports it as unknown.
			name:     "ForwardedRootRelease",
			releases: []string{"a", "", "b"},
			wantPrev: "b",
			want2:    "",
		},
		{
			name:     "ForwardedRootReleaseLast",
			releases: []string{"a", ""},
			wantPrev: "",
			want2:    "a",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewStepForTest(1, fakeStepDef{})
			s.nwaits = len(tc.releases)
			if len(tc.releases) == 0 {
				if !s.ReadyToRun("", Target(0)) {
					t.Fatal("ReadyToRun with no waits = false; want true")
				}
			}
			for i, prev := range tc.releases {
				got := s.ReadyToRun(prev, Target(i+1))
				if want := i == len(tc.releases)-1; got != want {
					t.Fatalf("ReadyToRun(%q) #%d = %t; want %t", prev, i, got, want)
				}
			}
			if s.prevStepIDs != [2]string{tc.wantPrev, tc.want2} {
				t.Errorf("prevStepIDs=%q; want [%q %q]", s.prevStepIDs, tc.wantPrev, tc.want2)
			}
		})
	}
}

func TestNewCmd_EnforceDepfileOnlyPromotesSalt(t *testing.T) {
	ctx := t.Context()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	baseSalt := []byte("base")
	localBaseSalt := []byte("local-base")
	b := &Builder{
		path:            NewPath(t.TempDir(), "out/siso"),
		actionSalt:      baseSalt,
		localActionSalt: localBaseSalt,
	}

	tests := []struct {
		name        string
		sandbox     map[string]string
		depfile     path.Path
		deps        string
		wantEnforce bool
	}{
		{
			name: "no_sandbox_no_depfile",
		},
		{
			name:    "no_sandbox_with_depfile",
			depfile: "out/siso/foo.d",
		},
		{
			name:    "sandboxed_no_depfile",
			sandbox: map[string]string{"backend": "landlock"},
		},
		{
			name:        "sandboxed_with_depfile",
			sandbox:     map[string]string{"backend": "landlock"},
			depfile:     "out/siso/foo.d",
			wantEnforce: true,
		},
		{
			name:        "sandboxed_with_msvc_deps",
			sandbox:     map[string]string{"backend": "landlock"},
			deps:        "msvc",
			wantEnforce: true,
		},
		{
			name: "sandboxed_disabled_with_depfile",
			sandbox: map[string]string{
				"backend":                       "landlock",
				"enforce_depfile_only_promotes": "false",
			},
			depfile: "out/siso/foo.d",
		},
		{
			name: "sandboxed_disabled_with_msvc_deps",
			sandbox: map[string]string{
				"backend":                       "landlock",
				"enforce_depfile_only_promotes": "false",
			},
			deps: "msvc",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var bindings map[string]string
			if tc.deps != "" {
				bindings = map[string]string{"deps": tc.deps}
			}
			stepDef := fakeStepDef{
				sandbox:  tc.sandbox,
				depfile:  tc.depfile,
				bindings: bindings,
			}
			cmd := newCmd(ctx, b, stepDef, &stepManifest{})
			wantSalt := withEnforceDepfileOnlyPromotesSalt(baseSalt, tc.wantEnforce)
			if !bytes.Equal(cmd.ActionSalt, wantSalt) {
				t.Errorf("newCmd cmd.ActionSalt = %q, want %q", cmd.ActionSalt, wantSalt)
			}

			// Pass a canceled context so runLocal updates ActionSalt and exits
			// at the top of execLocal without running a local command.
			step := &Step{def: stepDef, cmd: cmd}
			if err := b.runLocal(canceledCtx, step); !errors.Is(err, context.Canceled) {
				t.Fatalf("runLocal err = %v, want %v", err, context.Canceled)
			}
			wantLocalSalt := withEnforceDepfileOnlyPromotesSalt(localBaseSalt, tc.wantEnforce)
			if !bytes.Equal(cmd.ActionSalt, wantLocalSalt) {
				t.Errorf("runLocal cmd.ActionSalt = %q, want %q", cmd.ActionSalt, wantLocalSalt)
			}
		})
	}
}
