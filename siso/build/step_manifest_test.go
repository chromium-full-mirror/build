// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"bytes"
	"context"
	"crypto/sha256"
	"strings"
	"testing"
	"time"

	"go.chromium.org/build/siso/execute/remoteexec"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
)

// sandboxStepDef wraps fakeStepDef to count EnsureRule calls and run a hook.
type sandboxStepDef struct {
	fakeStepDef
	phony       bool
	ensureCalls int
	onEnsure    func(*sandboxStepDef)
}

func (s *sandboxStepDef) EnsureRule(context.Context) {
	s.ensureCalls++
	if s.onEnsure != nil {
		s.onEnsure(s)
	}
}

func (s *sandboxStepDef) IsPhony() bool { return s.phony }

// sandboxGraph wraps fakeGraph with a configurable SandboxConfig for build.New tests.
type sandboxGraph struct {
	fakeGraph
	sandbox map[string]string
}

func (g sandboxGraph) SandboxConfig(context.Context) map[string]string { return g.sandbox }

// newSandboxBuilder returns a Builder with precomputed sandbox state for tests.
func newSandboxBuilder(sandbox map[string]string, nsjailPublicDirs string) *Builder {
	return &Builder{
		sandboxHash:           calculateSandboxHash(sandbox, nsjailPublicDirs),
		sandboxEnforceDepfile: enforceDepfileOnlyPromotes(sandbox["backend"], sandbox),
	}
}

func TestNewStepManifest_SandboxCmdHash(t *testing.T) {
	ctx := t.Context()

	manifestFor := func(sandbox map[string]string) *stepManifest {
		t.Helper()
		return newSandboxBuilder(sandbox, "").newStepManifest(ctx, fakeStepDef{
			sandbox: sandbox,
		})
	}
	cmdHashFor := func(sandbox map[string]string) []byte {
		t.Helper()
		return manifestFor(sandbox).cmdHash
	}

	baseManifest := manifestFor(nil)
	base := baseManifest.cmdHash
	nsjail := cmdHashFor(map[string]string{
		"backend": "nsjail",
	})
	landlock := cmdHashFor(map[string]string{
		"backend": "landlock",
	})
	nsjailWithDirs := cmdHashFor(map[string]string{
		"backend":               "nsjail",
		"default_readable_dirs": "/bin:/usr/bin",
	})
	nsjailWithOtherDirs := cmdHashFor(map[string]string{
		"backend":               "nsjail",
		"default_readable_dirs": "/bin:/usr/bin:/lib",
	})
	nsjailWithFiles := cmdHashFor(map[string]string{
		"backend":                "nsjail",
		"default_readable_files": "/etc/passwd",
	})
	nsjailWithOtherFiles := cmdHashFor(map[string]string{
		"backend":                "nsjail",
		"default_readable_files": "/etc/passwd:/etc/group",
	})
	nsjailWithWritable := cmdHashFor(map[string]string{
		"backend":               "nsjail",
		"default_writable_dirs": "/dev",
	})
	nsjailWithOtherWritable := cmdHashFor(map[string]string{
		"backend":               "nsjail",
		"default_writable_dirs": "/dev:/proc",
	})
	nsjailSplitAB := cmdHashFor(map[string]string{
		"backend":                "nsjail",
		"default_readable_dirs":  "/a",
		"default_readable_files": "/b",
	})
	nsjailJoinedAB := cmdHashFor(map[string]string{
		"backend":                "nsjail",
		"default_readable_dirs":  "/a/b",
		"default_readable_files": "",
	})
	nsjailWithUnrelated := cmdHashFor(map[string]string{
		"backend":        "nsjail",
		"nsjail_workdir": "/tmp/other",
	})
	nsjailWithOutDir := cmdHashFor(map[string]string{
		"backend":       "nsjail",
		"nsjail_outdir": "out",
	})
	nsjailWithOtherOutDir := cmdHashFor(map[string]string{
		"backend":       "nsjail",
		"nsjail_outdir": "out/siso",
	})
	landlockWithDirs := cmdHashFor(map[string]string{
		"backend":               "landlock",
		"default_readable_dirs": "/bin:/usr/bin",
	})
	landlockWithOtherDirs := cmdHashFor(map[string]string{
		"backend":               "landlock",
		"default_readable_dirs": "/bin:/usr/bin:/lib",
	})
	landlockWithFiles := cmdHashFor(map[string]string{
		"backend":                "landlock",
		"default_readable_files": "/etc/passwd",
	})
	landlockWithWritable := cmdHashFor(map[string]string{
		"backend":               "landlock",
		"default_writable_dirs": "/dev",
	})
	landlockWithOutDir := cmdHashFor(map[string]string{
		"backend":       "landlock",
		"nsjail_outdir": "out/siso",
	})
	trace := cmdHashFor(map[string]string{
		"backend": "file-access-trace",
	})
	traceWithPaths := cmdHashFor(map[string]string{
		"backend":                "file-access-trace",
		"default_readable_dirs":  "/bin",
		"default_readable_files": "/etc/passwd",
		"default_writable_dirs":  "/dev",
		"nsjail_outdir":          "out/siso",
	})
	noBackend := manifestFor(map[string]string{
		"default_readable_dirs":  "/bin",
		"default_readable_files": "/etc/passwd",
		"default_writable_dirs":  "/dev",
		"nsjail_outdir":          "out/siso",
	})

	if bytes.Equal(base, nsjail) {
		t.Errorf("cmdHash did not change when enabling nsjail sandbox")
	}
	if bytes.Equal(nsjail, landlock) {
		t.Errorf("cmdHash did not change when switching backend from nsjail to landlock")
	}
	if bytes.Equal(nsjail, nsjailWithDirs) {
		t.Errorf("cmdHash did not change when setting default_readable_dirs")
	}
	if bytes.Equal(nsjailWithDirs, nsjailWithOtherDirs) {
		t.Errorf("cmdHash did not change when changing default_readable_dirs")
	}
	if bytes.Equal(nsjail, nsjailWithFiles) {
		t.Errorf("cmdHash did not change when setting default_readable_files")
	}
	if bytes.Equal(nsjailWithFiles, nsjailWithOtherFiles) {
		t.Errorf("cmdHash did not change when changing default_readable_files")
	}
	if bytes.Equal(nsjail, nsjailWithWritable) {
		t.Errorf("cmdHash did not change when setting default_writable_dirs")
	}
	if bytes.Equal(nsjailWithWritable, nsjailWithOtherWritable) {
		t.Errorf("cmdHash did not change when changing default_writable_dirs")
	}
	if bytes.Equal(nsjailSplitAB, nsjailJoinedAB) {
		t.Errorf("cmdHash collided between (dirs=%q, files=%q) and (dirs=%q, files=%q)", "/a", "/b", "/a/b", "")
	}
	if !bytes.Equal(nsjail, nsjailWithUnrelated) {
		t.Errorf("cmdHash changed when unrelated sandbox option changed")
	}
	if bytes.Equal(nsjail, nsjailWithOutDir) || bytes.Equal(nsjailWithOutDir, nsjailWithOtherOutDir) {
		t.Errorf("nsjail cmdHash did not track nsjail_outdir")
	}
	if bytes.Equal(landlock, landlockWithDirs) || bytes.Equal(landlockWithDirs, landlockWithOtherDirs) {
		t.Errorf("landlock cmdHash did not track default_readable_dirs")
	}
	if bytes.Equal(landlock, landlockWithFiles) {
		t.Errorf("landlock cmdHash did not track default_readable_files")
	}
	if bytes.Equal(landlock, landlockWithWritable) {
		t.Errorf("landlock cmdHash did not track default_writable_dirs")
	}
	if !bytes.Equal(landlock, landlockWithOutDir) {
		t.Errorf("nsjail_outdir affected non-nsjail backend")
	}
	if bytes.Equal(base, trace) {
		t.Errorf("cmdHash did not change when enabling file-access-trace sandbox")
	}
	if !bytes.Equal(trace, traceWithPaths) {
		t.Errorf("unused path options affected file-access-trace backend")
	}
	if !bytes.Equal(base, noBackend.cmdHash) || !bytes.Equal(baseManifest.edgeHash, noBackend.edgeHash) {
		t.Errorf("manifest changed when sandbox backend is empty")
	}

	// SISO_NSJAIL_PUBLIC_DIRS affects only nsjail, not landlock, file-access-trace, or empty backend.
	cmdHashForPublicDirs := func(sandbox map[string]string, publicDirs string) []byte {
		t.Helper()
		return newSandboxBuilder(sandbox, publicDirs).newStepManifest(ctx, fakeStepDef{
			sandbox: sandbox,
		}).cmdHash
	}
	nsjailCfg := map[string]string{"backend": "nsjail"}
	landlockCfg := map[string]string{"backend": "landlock"}
	traceCfg := map[string]string{"backend": "file-access-trace"}
	nsjailPub := cmdHashForPublicDirs(nsjailCfg, "/opt/a")
	nsjailPubOther := cmdHashForPublicDirs(nsjailCfg, "/opt/b")
	landlockPub := cmdHashForPublicDirs(landlockCfg, "/opt/a")
	tracePub := cmdHashForPublicDirs(traceCfg, "/opt/a")
	noBackendPub := cmdHashForPublicDirs(nil, "/opt/a")
	if bytes.Equal(nsjail, nsjailPub) || bytes.Equal(nsjailPub, nsjailPubOther) {
		t.Errorf("nsjail cmdHash did not track SISO_NSJAIL_PUBLIC_DIRS")
	}
	if !bytes.Equal(landlock, landlockPub) || !bytes.Equal(trace, tracePub) || !bytes.Equal(base, noBackendPub) {
		t.Errorf("SISO_NSJAIL_PUBLIC_DIRS affected non-nsjail backend")
	}
}

func TestNewStepManifest_SandboxScoping(t *testing.T) {
	ctx := t.Context()
	nsjail := map[string]string{"backend": "nsjail", "default_readable_dirs": "/bin"}
	nsjailNoEnforce := map[string]string{"backend": "nsjail", "default_readable_dirs": "/bin", "enforce_depfile_only_promotes": "false"}
	nsjailEnforceTrue := map[string]string{"backend": "nsjail", "default_readable_dirs": "/bin", "enforce_depfile_only_promotes": "true"}
	landlock := map[string]string{"backend": "landlock", "default_readable_dirs": "/usr/bin"}
	trace := map[string]string{"backend": "file-access-trace"}
	traceEnforce := map[string]string{"backend": "file-access-trace", "enforce_depfile_only_promotes": "true"}
	envHash := sha256.Sum256([]byte("env"))

	// Remote-eligible steps still include sandboxHash in cmdHash (they can run
	// locally via racing, fast-local, start-local, or cache-only builds), stay
	// invariant across online/offline mode, and still exclude local envHash even
	// when pure/platform are populated lazily in EnsureRule.
	remoteManifest := func(sandbox map[string]string, depfile path.Path, eh []byte) *stepManifest {
		b := newSandboxBuilder(sandbox, "/opt/a")
		b.remoteExec = &remoteexec.RemoteExec{}
		b.envHash = eh
		return b.newStepManifest(ctx, &sandboxStepDef{
			sandbox: sandbox,
			depfile: depfile,
			onEnsure: func(s *sandboxStepDef) {
				s.pure = true
				s.platform = map[string]string{"container-image": "docker://img"}
			},
		})
	}
	rBase, rNsjail, rLandlock := remoteManifest(nil, "", nil), remoteManifest(nsjail, "", nil), remoteManifest(landlock, "", nil)
	if bytes.Equal(rBase.cmdHash, rNsjail.cmdHash) || bytes.Equal(rNsjail.cmdHash, rLandlock.cmdHash) {
		t.Errorf("remote cmdHash did not track sandbox config")
	}
	if bytes.Equal(rBase.edgeHash, rNsjail.edgeHash) || !bytes.Equal(rNsjail.edgeHash, rLandlock.edgeHash) {
		t.Errorf("remote edgeHash should change only when toggling sandbox on/off")
	}
	localNsjail := newSandboxBuilder(nsjail, "/opt/a").newStepManifest(ctx, fakeStepDef{sandbox: nsjail})
	if !bytes.Equal(rNsjail.cmdHash, localNsjail.cmdHash) {
		t.Errorf("remote and local cmdHash differed for same sandbox config")
	}
	rNsjailWithEnv := remoteManifest(nsjail, "", envHash[:])
	if !bytes.Equal(rNsjail.cmdHash, rNsjailWithEnv.cmdHash) {
		t.Errorf("remote cmdHash changed with local envHash when sandbox is enabled")
	}

	// enforce_depfile_only_promotes affects edgeHash on both local and remote steps
	// when a depfile or deps=msvc is set, using each backend's effective boolean default.
	dep := path.New("out/siso/foo.d")
	localWithDep := func(sandbox map[string]string) *stepManifest {
		return newSandboxBuilder(sandbox, "").newStepManifest(ctx, fakeStepDef{sandbox: sandbox, depfile: dep})
	}
	localWithMSVC := func(sandbox map[string]string) *stepManifest {
		return newSandboxBuilder(sandbox, "").newStepManifest(ctx, fakeStepDef{
			sandbox:  sandbox,
			bindings: map[string]string{"deps": "msvc"},
		})
	}
	if !bytes.Equal(localWithDep(nsjail).edgeHash, localWithDep(nsjailEnforceTrue).edgeHash) {
		t.Errorf("omitted and explicit true enforce_depfile_only_promotes differed for nsjail")
	}
	if bytes.Equal(localWithDep(nsjail).edgeHash, localWithDep(nsjailNoEnforce).edgeHash) {
		t.Errorf("local edgeHash did not change when disabling enforce_depfile_only_promotes")
	}
	if bytes.Equal(localWithMSVC(nsjail).edgeHash, localWithMSVC(nsjailNoEnforce).edgeHash) {
		t.Errorf("deps=msvc edgeHash did not change when disabling enforce_depfile_only_promotes")
	}
	if bytes.Equal(remoteManifest(nsjail, dep, nil).edgeHash, remoteManifest(nsjailNoEnforce, dep, nil).edgeHash) {
		t.Errorf("remote edgeHash did not change when disabling enforce_depfile_only_promotes")
	}
	if !bytes.Equal(remoteManifest(nsjail, "", nil).edgeHash, remoteManifest(nsjailNoEnforce, "", nil).edgeHash) {
		t.Errorf("edgeHash changed for enforce_depfile_only_promotes without a depfile")
	}
	if bytes.Equal(localWithDep(trace).edgeHash, localWithDep(traceEnforce).edgeHash) {
		t.Errorf("edgeHash did not change when enabling enforce_depfile_only_promotes for file-access-trace")
	}

	// Phony steps and builds without env or sandbox skip EnsureRule.
	nsjailBuilder := newSandboxBuilder(nsjail, "")
	phony := &sandboxStepDef{sandbox: nsjail, phony: true}
	wantPhonyEdge := calculateEdgeHash(nil, nil, nil)
	if got := nsjailBuilder.newStepManifest(ctx, phony); !bytes.Equal(got.cmdHash, phony.CmdHash()) || !bytes.Equal(got.edgeHash, wantPhonyEdge) || phony.ensureCalls != 0 {
		t.Errorf("phony step hashed sandbox or called EnsureRule (ensureCalls=%d)", phony.ensureCalls)
	}
	plain := &sandboxStepDef{}
	(&Builder{}).newStepManifest(ctx, plain)
	if plain.ensureCalls != 0 {
		t.Errorf("plain build called EnsureRule %d times; want 0", plain.ensureCalls)
	}

	// Rules that disable sandboxing in EnsureRule match eager EnsureRule and exclude sandbox
	// (including enforce_depfile_only_promotes on steps with a depfile).
	for _, eh := range [][]byte{nil, envHash[:]} {
		b := newSandboxBuilder(nsjail, "")
		b.envHash = eh
		newDisabled := func() *sandboxStepDef {
			return &sandboxStepDef{
				sandbox:  nsjail,
				depfile:  dep,
				onEnsure: func(s *sandboxStepDef) { s.sandbox = nil },
			}
		}
		lazy := b.newStepManifest(ctx, newDisabled())
		eagerStep := newDisabled()
		eagerStep.EnsureRule(ctx)
		eager := b.newStepManifest(ctx, eagerStep)
		want := (&Builder{envHash: eh}).newStepManifest(ctx, fakeStepDef{depfile: dep})
		if !bytes.Equal(lazy.cmdHash, want.cmdHash) || !bytes.Equal(eager.cmdHash, want.cmdHash) {
			t.Errorf("rule-disabled cmdHash mismatch (env=%t)", eh != nil)
		}
		if !bytes.Equal(lazy.edgeHash, want.edgeHash) || !bytes.Equal(eager.edgeHash, want.edgeHash) {
			t.Errorf("rule-disabled edgeHash mismatch (env=%t)", eh != nil)
		}
	}

	// Uniform length-prefixing separates raw, env-only, sandbox-only, and env+sandbox.
	raw := fakeStepDef{}.CmdHash()
	sameHash := nsjailBuilder.sandboxHash
	gotEnv := (&Builder{envHash: sameHash}).newStepManifest(ctx, fakeStepDef{}).cmdHash
	gotSandbox := nsjailBuilder.newStepManifest(ctx, fakeStepDef{sandbox: nsjail}).cmdHash
	bothBuilder := newSandboxBuilder(nsjail, "")
	bothBuilder.envHash = sameHash
	gotBoth := bothBuilder.newStepManifest(ctx, fakeStepDef{sandbox: nsjail}).cmdHash
	if bytes.Equal(gotEnv, raw) || bytes.Equal(gotEnv, gotSandbox) || bytes.Equal(gotBoth, gotEnv) || bytes.Equal(gotBoth, gotSandbox) {
		t.Errorf("cmdHash collided across env/sandbox combinations")
	}
}

func TestNew_SandboxConfig(t *testing.T) {
	ctx := t.Context()
	cleanupCtx := context.WithoutCancel(ctx)
	t.Setenv("SISO_NSJAIL_PUBLIC_DIRS", "/opt/pub")

	newBuilder := func(sandbox map[string]string) *Builder {
		t.Helper()
		hfs, err := hashfs.New(ctx, hashfs.Option{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = hfs.Close(cleanupCtx) })

		b, err := New(ctx, sandboxGraph{sandbox: sandbox}, Options{
			Path:   NewPath(t.TempDir(), "out/siso"),
			HashFS: hfs,
			Limits: UnitTestLimits(ctx),
		})
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}
		t.Cleanup(func() { _ = b.Close() })
		return b
	}

	nsjail := map[string]string{
		"backend":               "nsjail",
		"default_readable_dirs": "/bin",
		"nsjail_outdir":         "out/siso",
	}
	b := newBuilder(nsjail)
	wantHash := calculateSandboxHash(nsjail, "/opt/pub")
	if !bytes.Equal(b.sandboxHash, wantHash) {
		t.Errorf("New sandboxHash = %x; want %x", b.sandboxHash, wantHash)
	}
	if !b.sandboxEnforceDepfile {
		t.Errorf("New sandboxEnforceDepfile = false; want true")
	}

	noBackend := newBuilder(map[string]string{"default_readable_dirs": "/bin"})
	if noBackend.sandboxHash != nil {
		t.Errorf("New empty-backend sandboxHash = %x; want nil", noBackend.sandboxHash)
	}
	if noBackend.sandboxEnforceDepfile {
		t.Errorf("New empty-backend sandboxEnforceDepfile = true; want false")
	}
}

func TestCheckUpToDate_ToggleSandboxExplain(t *testing.T) {
	nsjail := map[string]string{"backend": "nsjail", "default_readable_dirs": "/bin"}
	nsjailNoEnforce := map[string]string{"backend": "nsjail", "default_readable_dirs": "/bin", "enforce_depfile_only_promotes": "false"}
	emptyBackend := map[string]string{"default_readable_dirs": "/bin"}
	outPath := path.New("out/siso/foo")
	depPath := path.New("out/siso/foo.d")

	for _, tc := range []struct {
		name        string
		prev, next  map[string]string
		depfile     path.Path
		generator   bool
		disableRule bool
		wantExplain string
	}{
		{name: "enforce_depfile_changed", prev: nsjail, next: nsjailNoEnforce, depfile: depPath, wantExplain: "edge changed for foo"},
		{name: "generator_toggle_on", next: nsjail, depfile: depPath, generator: true, wantExplain: "toggle sandbox on for foo"},
		{name: "generator_toggle_off", prev: nsjail, depfile: depPath, generator: true, wantExplain: "toggle sandbox off for foo"},
		{name: "generator_toggle_off_empty_backend", prev: nsjail, next: emptyBackend, depfile: depPath, generator: true, wantExplain: "toggle sandbox off for foo"},
		{name: "generator_rule_disables", prev: nsjail, next: nsjail, disableRule: true, generator: true, wantExplain: "toggle sandbox off for foo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cleanupCtx := context.WithoutCancel(ctx)
			dir := t.TempDir()
			hfs, err := hashfs.New(ctx, hashfs.Option{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := hfs.Close(cleanupCtx); err != nil {
					t.Errorf("hfs.Close: %v", err)
				}
			})

			var bindings map[string]string
			if tc.generator {
				bindings = map[string]string{"generator": "1"}
			}

			prevB := newSandboxBuilder(tc.prev, "")
			prevM := prevB.newStepManifest(ctx, &sandboxStepDef{
				outputs:  []path.Path{outPath},
				depfile:  tc.depfile,
				sandbox:  tc.prev,
				bindings: bindings,
			})
			if err := hfs.WriteFile(ctx, dir, outPath, []byte("ok"), false, time.Now().Add(-time.Minute), prevM.cmdHash, prevM.edgeHash); err != nil {
				t.Fatal(err)
			}

			var explain bytes.Buffer
			nextB := newSandboxBuilder(tc.next, "")
			nextB.path = NewPath(dir, "out/siso")
			nextB.hashFS = hfs
			nextB.explainWriter = &explain
			nextStep := &sandboxStepDef{
				outputs:  []path.Path{outPath},
				depfile:  tc.depfile,
				sandbox:  tc.next,
				bindings: bindings,
			}
			if tc.disableRule {
				nextStep.onEnsure = func(s *sandboxStepDef) { s.sandbox = nil }
			}
			if nextB.checkUpToDate(ctx, nextStep, nextB.newStepManifest(ctx, nextStep)) {
				t.Fatal("checkUpToDate = true; want false")
			}
			if got := strings.TrimSpace(explain.String()); got != tc.wantExplain {
				t.Errorf("explain = %q; want %q", got, tc.wantExplain)
			}
		})
	}
}
