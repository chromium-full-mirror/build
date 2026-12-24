// Copyright 2025 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"maps"
	"slices"

	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/path"
)

// stepManifest is a manifest of a step.
// It holds, step's command line, inputs and output of the step,
// and used to check step's re-validation with their hashes.
// TODO: unify cmd hash and edge hash into one hash.
type stepManifest struct {
	// hash of cmdline and rspfileContent (and normalized env for local steps, and sandbox config).
	cmdHash []byte

	// inputs of the step.
	inputs []path.Path
	// outputs of the step.
	outputs []path.Path
	// output that holds the edge hash, without a directory's trailing slash.
	edgeHashOutput path.Path
	// hash of inputs/outputs/extra
	// extra: sandbox, enforce_depfile_only_promotes
	edgeHash []byte
}

// Read-only edgeHash extra slices for sandboxed steps.
var (
	edgeExtraSandbox               = []string{"sandbox"}
	edgeExtraSandboxEnforceDepfile = []string{"sandbox", "enforce_depfile_only_promotes"}
)

func (b *Builder) newStepManifest(ctx context.Context, stepDef StepDef) *stepManifest {
	inputs := stepDef.TriggerInputs(ctx)
	outputs := stepDef.Outputs(ctx)
	var extra []string
	cmdHash := stepDef.CmdHash()
	if !stepDef.IsPhony() && (len(b.envHash) > 0 || len(b.sandboxHash) > 0) {
		stepDef.EnsureRule(ctx)
		var sandboxHash []byte
		if b.stepSandboxed(stepDef) {
			extra = edgeExtraSandbox
			if b.sandboxEnforceDepfile && hasEnforcedDeps(stepDef.Depfile(ctx), stepDef.Binding("deps")) {
				extra = edgeExtraSandboxEnforceDepfile
			}
			sandboxHash = b.sandboxHash
		}
		cmdHash = combineCmdHash(cmdHash, b.stepEnvHash(stepDef), sandboxHash)
	}
	return &stepManifest{
		cmdHash:        cmdHash,
		inputs:         inputs,
		outputs:        outputs,
		edgeHashOutput: edgeHashOutput(outputs),
		edgeHash:       calculateEdgeHash(inputs, outputs, extra),
	}
}

// stepSandboxed reports whether stepDef uses the build-wide sandbox config.
func (b *Builder) stepSandboxed(stepDef StepDef) bool {
	return len(b.sandboxHash) > 0 && stepDef.Sandbox()["backend"] != ""
}

// stepEnvHash returns b.envHash for steps affected by local environment
// variables, or nil for remote-eligible steps and builds without env tracking.
func (b *Builder) stepEnvHash(stepDef StepDef) []byte {
	if len(b.envHash) == 0 {
		return nil
	}
	isRemote := b.remoteExec != nil && stepDef.Pure() && len(stepDef.Platform()) > 0 && stepDef.Binding("pool") != "console"
	if isRemote {
		return nil
	}
	return b.envHash
}

// combineCmdHash combines raw cmdHash with optional envHash and sandboxHash
// using 4-byte little-endian length prefixes.
func combineCmdHash(cmdHash, envHash, sandboxHash []byte) []byte {
	if len(envHash) == 0 && len(sandboxHash) == 0 {
		return cmdHash
	}
	var nStack [4]byte
	n := nStack[:]
	h := sha256.New()
	for _, part := range [...][]byte{cmdHash, envHash, sandboxHash} {
		binary.LittleEndian.PutUint32(n, uint32(len(part)))
		h.Write(n)
		h.Write(part)
	}
	return h.Sum(nil)
}

// edgeHashOutput returns the output that holds the edge hash of a step:
// its first output, which a Siso rule's outputs never displace.
func edgeHashOutput(outputs []path.Path) path.Path {
	if len(outputs) == 0 {
		return ""
	}
	return path.New(DirTargetPath(string(outputs[0])))
}

// calculateSandboxHash hashes the sandbox fields that affect sandboxed execution.
// It returns nil when no sandbox backend is configured, matching selectSandbox's
// handling of sandbox config. default_* path lists apply to nsjail and landlock;
// nsjail_outdir and nsjailPublicDirs (SISO_NSJAIL_PUBLIC_DIRS) apply only to nsjail.
func calculateSandboxHash(sandbox map[string]string, nsjailPublicDirs string) []byte {
	backend := sandbox["backend"]
	if backend == "" {
		return nil
	}
	var readableDirs, readableFiles, writableDirs, nsjailOutDir, publicDirs string
	switch backend {
	case "nsjail", "landlock":
		readableDirs = sandbox["default_readable_dirs"]
		readableFiles = sandbox["default_readable_files"]
		writableDirs = sandbox["default_writable_dirs"]
		if backend == "nsjail" {
			nsjailOutDir = sandbox["nsjail_outdir"]
			publicDirs = nsjailPublicDirs
		}
	}

	var nStack [4]byte
	n := nStack[:]
	h := sha256.New()
	for _, v := range [...]string{
		backend,
		readableDirs,
		readableFiles,
		writableDirs,
		nsjailOutDir,
		publicDirs,
	} {
		binary.LittleEndian.PutUint32(n, uint32(len(v)))
		h.Write(n)
		h.Write([]byte(v))
	}
	return h.Sum(nil)
}

func calculateEnvHash(env []string, substitutions map[string]string, trimPrefixes []string, omits map[string]bool) []byte {
	if len(env) == 0 {
		return nil
	}
	envMap := execute.NormalizeEnvVars(env, substitutions, trimPrefixes, func(key string) bool {
		return !omits[key]
	})
	if len(envMap) == 0 {
		return nil
	}

	var nStack [4]byte
	n := nStack[:]

	h := sha256.New()

	binary.LittleEndian.PutUint32(n, uint32(len(envMap)))
	h.Write(n)
	for _, k := range slices.Sorted(maps.Keys(envMap)) {
		v := envMap[k]

		binary.LittleEndian.PutUint32(n, uint32(len(k)))
		h.Write(n)
		h.Write([]byte(k))

		binary.LittleEndian.PutUint32(n, uint32(len(v)))
		h.Write(n)
		h.Write([]byte(v))
	}
	return h.Sum(nil)
}

func calculateEdgeHash(inputs, outputs []path.Path, extra []string) []byte {
	var nStack [4]byte
	n := nStack[:]

	h := sha256.New()
	binary.LittleEndian.PutUint32(n, uint32(len(inputs)))
	h.Write(n)
	for _, fname := range inputs {
		binary.LittleEndian.PutUint32(n, uint32(len(fname)))
		h.Write(n)
		h.Write([]byte(fname))
	}

	binary.LittleEndian.PutUint32(n, uint32(len(outputs)))
	h.Write(n)
	for _, fname := range outputs {
		binary.LittleEndian.PutUint32(n, uint32(len(fname)))
		h.Write(n)
		h.Write([]byte(fname))
	}

	binary.LittleEndian.PutUint32(n, uint32(len(extra)))
	h.Write(n)
	for _, name := range extra {
		binary.LittleEndian.PutUint32(n, uint32(len(name)))
		h.Write(n)
		h.Write([]byte(name))
	}
	return h.Sum(nil)
}
