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
	// extra: sandbox
	edgeHash []byte
}

func (b *Builder) newStepManifest(ctx context.Context, stepDef StepDef) *stepManifest {
	inputs := stepDef.TriggerInputs(ctx)
	outputs := stepDef.Outputs(ctx)
	var extra []string
	sandbox := stepDef.Sandbox()
	if len(sandbox) > 0 {
		extra = append(extra, "sandbox")
	}
	cmdHash := stepDef.CmdHash()
	if !stepDef.IsPhony() {
		if len(b.envHash) > 0 {
			stepDef.EnsureRule(ctx)
			isRemote := b.remoteExec != nil && stepDef.Pure() && len(stepDef.Platform()) > 0 && stepDef.Binding("pool") != "console"
			if !isRemote {
				h := sha256.New()
				h.Write(cmdHash)
				h.Write(b.envHash)
				cmdHash = h.Sum(nil)
			}
		}
		backend := sandbox["backend"]
		defaultReadableDirs := sandbox["default_readable_dirs"]
		defaultReadableFiles := sandbox["default_readable_files"]
		defaultWritableDirs := sandbox["default_writable_dirs"]
		if backend != "" || defaultReadableDirs != "" || defaultReadableFiles != "" || defaultWritableDirs != "" {
			var nStack [4]byte
			n := nStack[:]
			h := sha256.New()
			binary.LittleEndian.PutUint32(n, uint32(len(cmdHash)))
			h.Write(n)
			h.Write(cmdHash)
			binary.LittleEndian.PutUint32(n, uint32(len(backend)))
			h.Write(n)
			h.Write([]byte(backend))
			binary.LittleEndian.PutUint32(n, uint32(len(defaultReadableDirs)))
			h.Write(n)
			h.Write([]byte(defaultReadableDirs))
			binary.LittleEndian.PutUint32(n, uint32(len(defaultReadableFiles)))
			h.Write(n)
			h.Write([]byte(defaultReadableFiles))
			binary.LittleEndian.PutUint32(n, uint32(len(defaultWritableDirs)))
			h.Write(n)
			h.Write([]byte(defaultWritableDirs))
			cmdHash = h.Sum(nil)
		}
	}
	return &stepManifest{
		cmdHash:        cmdHash,
		inputs:         inputs,
		outputs:        outputs,
		edgeHashOutput: edgeHashOutput(outputs),
		edgeHash:       calculateEdgeHash(inputs, outputs, extra),
	}
}

// edgeHashOutput returns the output that holds the edge hash of a step:
// its first output, which a Siso rule's outputs never displace.
func edgeHashOutput(outputs []path.Path) path.Path {
	if len(outputs) == 0 {
		return ""
	}
	return path.New(DirTargetPath(string(outputs[0])))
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
