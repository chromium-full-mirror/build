// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package execute runs commands.
package execute

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"math/bits"
	"os"
	stdpath "path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"go.chromium.org/build/hashigo/digest"
	rpb "go.chromium.org/build/remote-apis/build/bazel/remote/execution/v2"

	"go.chromium.org/build/siso/blob"
	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/reapi/merkletree"
)

// Executor is an interface to run the cmd.
type Executor interface {
	Run(ctx context.Context, cmd *Cmd) error
}

// Cmd includes all the information required to run a build command.
type Cmd struct {
	// ID is used as a unique identifier for this action in logs and tracing.
	// It does not have to be human-readable, so using a UUID is fine.
	ID string

	// Desc is a short, human-readable identifier that is shown to the user when referencing this action in the UI or a log file.
	// Example: "CXX hello.o"
	Desc string

	// ActionName is the name of the rule that generated this action.
	// Example: "cxx" or "link"
	ActionName string

	// Args holds command line arguments.
	Args []string

	// Env specifies the environment of the process.
	Env []string

	// EnvCacheKeyOmits specifies environment variable names to omit when
	// constructing RBE Command_EnvironmentVariable entries.
	EnvCacheKeyOmits map[string]bool

	// EnvCacheKeySubstitutions maps strings to their replacements when normalizing
	// environment variable values for RBE Command_EnvironmentVariable entries.
	EnvCacheKeySubstitutions map[string]string

	// EnvCacheKeyTrimPrefixes lists prefixes to strip from normalized environment
	// variable values when the value does not contain a path list separator.
	EnvCacheKeyTrimPrefixes []string

	// RSPFile is the filename of the response file for the cmd.
	// If set,  Siso will write the RSPFileContent to the file before executing the action, and delete the file after executing the cmd successfully.
	RSPFile path.Path

	// RSPFileContent is the content of the response file for the cmd.
	// The bindings are already expanded.
	RSPFileContent []byte

	// CmdHash is a hash of the command line, which is used to check for changes in the command line since it was last executed.
	CmdHash []byte

	// EdgeHash is a hash of the inputs/outputs paths, which is used to check for changes in the inputs/outputs since it was last executed.
	EdgeHash []byte

	// EdgeHashOutput is the output that EdgeHash is stored on.
	EdgeHashOutput path.Path

	// WorkspaceRoot is the path to the workspace of this cmd.
	WorkspaceRoot string

	// WorkDir specifies the working directory of the cmd, relative to WorkspaceRoot.
	WorkDir path.Path

	// Inputs are input files of the cmd, relative to WorkspaceRoot.
	// They may be overridden by deps inputs.
	Inputs []path.Path

	// ToolInputs are tool input files of the cmd, relative to WorkspaceRoot.
	// They are specified by the siso config, not overridden by deps.
	// (or inputs would be deps + tool inputs).
	// These are expected to be toolchain input files, not by specified
	// by build deps, nor in deps log.
	// deprecated: use scandeps.step_inputs to filter step inputs.
	ToolInputs []path.Path

	// TreeInputs are precomputed subtree inputs of the cmd.
	TreeInputs []merkletree.TreeEntry

	// If UseSystemInputs is true, inputs may include system includes,
	// but it won't be included in remote exec request and expect such
	// files exist in platform container image.
	UseSystemInput bool

	// Outputs are output files of the cmd, relative to WorkspaceRoot.
	Outputs []path.Path

	// OutputDirs are output directories of the cmd, relative to WorkspaceRoot.
	OutputDirs []path.Path

	// PrimaryOutput is the primary (first) output of the cmd, relative to
	// WorkspaceRoot (with any trailing directory slash stripped).
	PrimaryOutput path.Path

	// ReconcileOutputdirs are output directories where the cmd would
	// modify files/dirs, invisible to build graph.
	// They are relative to ExecRoot.
	ReconcileOutputdirs []path.Path

	// PostProc is post process to capture outputs from jail after sandbox
	// execution.
	PostProc func(context.Context, []path.Path) error

	// Deps specifies deps type of the cmd, "gcc", "msvc".
	Deps string

	// Depfile specifies a filename for dep info, relative to WorkspaceRoot.
	Depfile path.Path

	// AuxiliaryOutputDigests holds digests of auxiliary outputs.
	AuxiliaryOutputDigests map[string]digest.Digest

	// AuxiliaryLogOutputFiles are output files that siso explicitly logs digest of
	// but doesn't download to disk or record in hashfs time.
	// They are relative to WorkspaceRoot.
	AuxiliaryLogOutputFiles []path.Path

	// AuxiliaryLogOutputDirs are output directories that siso explicitly logs digest of
	// but doesn't download to disk or record in hashfs time.
	// They are relative to WorkspaceRoot.
	AuxiliaryLogOutputDirs []path.Path

	// If Restat is true,
	// output files may be used only for inputs. i.e.
	// output files would not be produced if they would be the same
	// as before by local command execution, so mtime would not be
	// updated, but UpdateTime is updated and IsChagned becomes true.
	Restat bool

	// If RestatContent is true, works as if reset=true for content.
	// i.e. if output content is the same as before, don't update mtime
	// but update UpdateTime and IsChagned to be false.
	RestatContent bool

	// CutoffContent enables step-level content-based early cutoff for
	// outputs recorded from remote execution or the cache: if all of
	// them are identical to the outputs before the step ran, keep their
	// old mtime and don't mark them changed. Otherwise outputs are
	// recorded as usual. See contentCutoff.
	CutoffContent bool

	// Pure indicates whether the cmd is pure.
	// This is analogue to pure function.
	// For example, a cmd is pure when the inputs/outputs of the cmd are fully specified,
	// and it doesn't access other files during execution.
	// A pure cmd can execute remotely and the outputs can be safely cacheable.
	Pure bool

	// SkipCacheLookup specifies it won't lookup cache in remote execution.
	SkipCacheLookup bool

	// HashFS is a hash fs that the cmd runs on.
	HashFS *hashfs.HashFS

	// DirDigests caches directory digests shared across steps of a build.
	// When non-nil and ds is nil, inputRootDigest tries it before falling
	// back to building a MerkleTree.
	DirDigests *merkletree.DirDigests

	// REAPI version
	REAPIVersion reapi.Version

	// Platform is a platform properties for remote execution.
	// e.g. OSFamily: {Linux, Windows}
	Platform map[string]string

	// RemoteWrapper is a wrapper command when the cmd runs on remote execution backend.
	// It can be used to specify a wrapper command/script that exist on the worker.
	RemoteWrapper string

	// RemoteCommand is an argv[0] when the cmd runs on remote execution backend, if not empty.
	// e.g. "python3" for python actions sent from Windows host to Linux worker.
	RemoteCommand string

	// RemoteInputs are the substitute files for remote execution.
	// The key is the filename used in remote execution.
	// The value is the filename on local disk.
	// The file names are relative to WorkspaceRoot.
	RemoteInputs map[path.Path]path.Path

	// CanonicalizeDir specifies whether remote execution will canonicalize
	// working directory or not.
	CanonicalizeDir bool

	// DoNotCache specifies whether it won't update cache in remote execution.
	DoNotCache bool

	// Timeout specifies timeout of the cmd, applicable only to the remote execution strategy.
	Timeout time.Duration

	// ExecTimeout specifies exec timeout of the cmd, applicable only to the remote execution strategy.
	ExecTimeout time.Duration

	// ActionSalt is arbitrary bytes used for cache salt.
	ActionSalt []byte

	// Console indicates the command attaches stdin/stdout/stderr when
	// running.  localexec only.
	Console bool

	// ConsoleOut indicates the command outputs to the console.
	ConsoleOut *atomic.Bool

	// OOMScoreAdj is value to set oom_score_adj on local exec (linux only)
	OOMScoreAdj *int

	// Tap indicates the command should be tapped for file access on local exec.
	Tap bool

	// outfiles is outputs of the step in build graph.
	// These outputs will be recorded with cmdhash.
	// Other outputs in c.Outputs will be recorded without cmdhash.
	outfiles map[path.Path]bool

	// outdirs is directory outputs of the step in build graph (a subset of
	// outfiles). Only outdirs match nested paths in isOutputFile.
	outdirs map[path.Path]bool

	// preOutputEntries is update entries of outputs before execution.
	preOutputEntries []hashfs.UpdateEntry

	stdoutBuffer, stderrBuffer *bytes.Buffer

	actionDigest digest.Digest

	actionResult *rpb.ActionResult

	// dirOutputsExpanded guards expandDirOutputs against re-entry: it mutates
	// actionResult in place and a second call would double-append each tree's
	// files. Reset in Clone and SetActionResult.
	dirOutputsExpanded bool

	// actionResult is cached result if cachedResult is true.
	cachedResult bool

	// remoteFallbackResult is rpb.ActionResult from remote execution.
	// This is used to distinguish from actionResult when local fallback happens.
	remoteFallbackResult *rpb.ActionResult

	// remoteFallbackError is an error returned while running remote execution.
	// This is used to distinguish from an error when local fallback happens.
	remoteFallbackError error

	outputResult string
}

// Clone creates a shallow clone of the Cmd suitable for use as
// the local racer in racing mode. All public fields are shared (they are
// read-only during execution), but private mutable state (action result,
// stdout/stderr buffers) is freshly initialized so the
// two racers don't interfere with each other.
func (c *Cmd) Clone() *Cmd {
	clone := *c // shallow copy of all fields
	clone.preOutputEntries = slices.Clone(c.preOutputEntries)
	// Reset mutable state so the clone is independent.
	clone.stdoutBuffer = nil
	clone.stderrBuffer = nil
	clone.actionDigest = digest.Digest{}
	clone.actionResult = nil
	clone.dirOutputsExpanded = false
	clone.cachedResult = false
	clone.remoteFallbackResult = nil
	clone.remoteFallbackError = nil
	clone.outputResult = ""
	clone.AuxiliaryOutputDigests = nil
	// Re-initialize outfiles map from the shared Outputs slice.
	clone.InitOutputs()
	return &clone
}

// String returns an ID of the cmd.
func (c *Cmd) String() string {
	return c.ID
}

// InitOutputs initializes outputs for the cmd.
// c.Outputs will be recorded as outputs of the command in hashfs
// in RecordOutputs or RecordOutputsFromLocal.
func (c *Cmd) InitOutputs() {
	c.outfiles = make(map[path.Path]bool, len(c.Outputs)+len(c.OutputDirs))
	for _, out := range c.Outputs {
		c.outfiles[out] = true
	}
	if len(c.OutputDirs) > 0 {
		c.outdirs = make(map[path.Path]bool, len(c.OutputDirs))
		for _, out := range c.OutputDirs {
			c.outfiles[out] = true
			c.outdirs[out] = true
		}
	} else {
		c.outdirs = nil
	}
}

// AllInputs returns all inputs of the cmd.
func (c *Cmd) AllInputs() []path.Path {
	if c.RSPFile == "" {
		return c.Inputs
	}
	inputs := make([]path.Path, len(c.Inputs)+1)
	copy(inputs, c.Inputs)
	inputs[len(inputs)-1] = c.RSPFile
	return inputs
}

// DeclaredOutputs returns the step's declared output targets: file outputs
// and directory outputs, excluding the depfile (a deps side-channel).
func (c *Cmd) DeclaredOutputs() []path.Path {
	if len(c.OutputDirs) == 0 {
		return c.Outputs
	}
	outputs := make([]path.Path, 0, len(c.Outputs)+len(c.OutputDirs))
	outputs = append(outputs, c.Outputs...)
	outputs = append(outputs, c.OutputDirs...)
	return outputs
}

// AllOutputs returns the declared outputs plus the depfile (the on-disk set
// for the capture/flush/record paths).
func (c *Cmd) AllOutputs() []path.Path {
	decl := c.DeclaredOutputs()
	if c.Depfile == "" {
		return decl
	}
	// Fresh slice: decl may alias c.Outputs, so appending must not write into
	// c.Outputs' backing array.
	outputs := make([]path.Path, 0, len(decl)+1)
	outputs = append(outputs, decl...)
	outputs = append(outputs, c.Depfile)
	return outputs
}

// FlushOutputs returns the on-disk targets to flush after the step: file
// outputs as-is, directory outputs marked with a trailing slash, plus the
// depfile. The trailing slash tells HashFS.Flush to materialize a directory
// target's whole tree; a plain file output that merely resolves to a directory
// (e.g. a legacy directory-valued "copy" output) is flushed as-is so its
// contents stay in hashfs and build-without-the-bytes is preserved.
func (c *Cmd) FlushOutputs() []path.Path {
	outputs := make([]path.Path, 0, len(c.Outputs)+len(c.OutputDirs)+1)
	outputs = append(outputs, c.Outputs...)
	for _, dir := range c.OutputDirs {
		outputs = append(outputs, dir+"/")
	}
	if c.Depfile != "" {
		outputs = append(outputs, c.Depfile)
	}
	return outputs
}

// FileOutputsWithDepfile returns the file outputs plus the depfile, excluding
// directory outputs. With no depfile it aliases c.Outputs; callers must not
// mutate the result.
func (c *Cmd) FileOutputsWithDepfile() []path.Path {
	if c.Depfile == "" {
		return c.Outputs
	}
	return append(slices.Clone(c.Outputs), c.Depfile)
}

// OutermostPaths dedups paths and drops any nested under another path in the
// set (by Path.Dir), preserving input order. Paths must use forward slashes.
// So a directory carries its whole subtree as one unit, which the jail-capture
// rename and cleandead both rely on.
func OutermostPaths(paths []path.Path) []path.Path {
	set := make(map[path.Path]bool, len(paths))
	for _, p := range paths {
		set[p] = true
	}
	var out []path.Path
	seen := make(map[path.Path]bool, len(paths))
	for _, p := range paths {
		if seen[p] {
			continue
		}
		seen[p] = true
		nested := false
		for d := p.Dir(); d != "." && d != "/" && d != ""; d = d.Dir() {
			if set[d] {
				nested = true
				break
			}
		}
		if !nested {
			out = append(out, p)
		}
	}
	return out
}

// remoteArgsWithWrapper returns arguments to the remote command.
// The original args are adjusted with RemoteWrapper, RemoteCommand, Platform.
// TODO: b/379584977 - Merge remoteArgsWithWrapper and RemoteArgs when dropping
// Reproxy integration. We have two similar methods because RemoteWrapper needs
// to be passed to Reproxy as a different field to distinguish between remote
// and local commands.
func (c *Cmd) remoteArgsWithWrapper() ([]string, error) {
	args, err := c.RemoteArgs()
	if err != nil {
		return nil, err
	}
	if c.RemoteWrapper != "" {
		args = append([]string{c.RemoteWrapper}, args...)
	}
	return args, nil
}

// RemoteArgs returns arguments to the remote command.
// The original args are adjusted with RemoteCommand, Platform.
func (c *Cmd) RemoteArgs() ([]string, error) {
	args := c.Args
	if len(args) == 0 {
		return nil, errors.New("0 args")
	}
	// Cross-compile Windows builds on Linux workers.
	if runtime.GOOS == "windows" && c.Platform["OSFamily"] != "Windows" {
		// Clone the args to avoid mutating original args that may cause
		// local exec to fail.
		args = slices.Clone(c.Args)
		args[0] = filepath.ToSlash(args[0])
		args[0] = strings.TrimPrefix(args[0], filepath.VolumeName(args[0]))
		// Platform is not used in local exec, ok to mutate here.
		if rootPath, ok := c.Platform["InputRootAbsolutePath"]; ok {
			rootPath = filepath.ToSlash(rootPath)
			rootPath = strings.TrimPrefix(rootPath, filepath.VolumeName(rootPath))
			c.Platform["InputRootAbsolutePath"] = rootPath
		}
	}
	if c.RemoteCommand != "" {
		// Replace the first args. But don't modify the Cmd.Args for fallback.
		args = append([]string{c.RemoteCommand}, args[1:]...)
	}
	return args, nil
}

// StdoutWriter returns a writer set for stdout.
func (c *Cmd) StdoutWriter() *bytes.Buffer {
	if c.stdoutBuffer == nil {
		c.stdoutBuffer = new(bytes.Buffer)
	}
	c.stdoutBuffer.Reset()
	return c.stdoutBuffer
}

// StderrWriter returns a writer set for stderr.
func (c *Cmd) StderrWriter() *bytes.Buffer {
	if c.stderrBuffer == nil {
		c.stderrBuffer = new(bytes.Buffer)
	}
	c.stderrBuffer.Reset()
	return c.stderrBuffer
}

// Stdout returns stdout output of the cmd.
func (c *Cmd) Stdout() []byte {
	if c.stdoutBuffer == nil {
		return nil
	}
	return c.stdoutBuffer.Bytes()
}

// Stderr returns stderr output of the cmd.
// Since RBE merges stderr into stdout, we won't get stderr for remote actions. b/149501385
// Therefore, we need to be careful how we use stdout/stderr for now.
// For example, if we use /showIncludes to stderr, it will be on stdout from a remote action.
func (c *Cmd) Stderr() []byte {
	if c.stderrBuffer == nil {
		return nil
	}
	return c.stderrBuffer.Bytes()
}

// ActionDigest returns action digest of the cmd.
func (c *Cmd) ActionDigest() digest.Digest {
	return c.actionDigest
}

// SetActionDigest sets action digest.
// This is used to set the digest for two phase caching or in test.
func (c *Cmd) SetActionDigest(d digest.Digest) {
	c.actionDigest = d
}

// RemoteChroot returns whether it is executed under chroot on remote worker.
// e.g. dockerChrootPath=. in platform property.
func (c *Cmd) RemoteChroot() bool {
	_, ok := c.Platform["dockerChrootPath"]
	return ok
}

// Digest computes action digest of the cmd.
// If ds is nil, then it will reuse the previous calculated digest if any.
func (c *Cmd) Digest(ctx context.Context, ds *blob.Store) (actionDigest digest.Digest, err error) {
	if err := c.checkDigest(); err != nil {
		return digest.Digest{}, err
	}
	if ds == nil && !c.actionDigest.IsZero() {
		return c.actionDigest, nil
	}
	var inputRootDigest, commandDigest digest.Digest
	var treeDuration time.Duration
	info := slog.Default().Enabled(ctx, slog.LevelInfo)
	if info {
		defer func() {
			// -2 for command and action message. Omit err on success so the
			// common path stays within slog.Record's 5-attr inline buffer.
			if err != nil {
				slog.LogAttrs(ctx, slog.LevelInfo, "action digest",
					slog.String("action", actionDigest.String()),
					slog.String("command", commandDigest.String()),
					slog.String("input_root", inputRootDigest.String()),
					slog.Int("blobs", ds.Size()-2),
					slog.Duration("tree_elapsed", treeDuration),
					slog.Any("err", err))
			} else {
				slog.LogAttrs(ctx, slog.LevelInfo, "action digest",
					slog.String("action", actionDigest.String()),
					slog.String("command", commandDigest.String()),
					slog.String("input_root", inputRootDigest.String()),
					slog.Int("blobs", ds.Size()-2),
					slog.Duration("tree_elapsed", treeDuration))
			}
		}()
	}
	var started time.Time
	if info {
		started = time.Now()
	}
	inputRootDigest, err = c.inputRootDigest(ctx, ds)
	if err != nil {
		return digest.Digest{}, err
	}
	if info {
		treeDuration = time.Since(started)
	}
	actionDigest, commandDigest, err = c.actionDigestWithInputRoot(ctx, inputRootDigest, ds)
	return actionDigest, err
}

// checkDigest checks that an action digest can be computed for c.
func (c *Cmd) checkDigest() error {
	if !c.Pure {
		return fmt.Errorf("unable to create digest for impure cmd %s", c.ID)
	}
	if c.HashFS == nil {
		return fmt.Errorf("unable to get the input root for %s: missing HashFS", c)
	}
	if chrootPath, ok := c.Platform["dockerChrootPath"]; ok && chrootPath != "." {
		return fmt.Errorf("unsupported dockerChrootPath=%q", chrootPath)
	}
	return nil
}

// actionDigestWithInputRoot computes the action digest of c with the
// input root digest, storing the command and action blobs in ds if ds is
// not nil, and sets it as c's action digest.
func (c *Cmd) actionDigestWithInputRoot(ctx context.Context, inputRootDigest digest.Digest, ds *blob.Store) (actionDigest, commandDigest digest.Digest, err error) {
	commandDigest, err = c.CommandDigest(ctx, ds)
	if err != nil {
		return digest.Digest{}, digest.Digest{}, fmt.Errorf("failed to build command for %s: %w", c, err)
	}

	var timeout *durationpb.Duration
	if c.ExecTimeout > 0 {
		// If ExecTimeout is specified explicitly, use it.
		timeout = durationpb.New(c.ExecTimeout)
	} else if c.Timeout > 0 {
		// Set Timeout*2 to expect cache hit for long command.
		// but prevent from keeping RBE worker busy.
		timeout = durationpb.New(c.Timeout * 2)
	}

	actionMsg := &rpb.Action{
		CommandDigest:   commandDigest.Proto(),
		InputRootDigest: inputRootDigest.Proto(),
		Timeout:         timeout,
		DoNotCache:      c.DoNotCache,
		Salt:            c.ActionSalt,
	}
	if c.REAPIVersion.UseActionForPlatformProperties() {
		actionMsg.Platform = c.remoteExecutionPlatform()
	}
	if ds == nil {
		ad, err := blob.DigestProtoMessage(c.HashFS.DigestFunction(), actionMsg)
		if err != nil {
			return digest.Digest{}, commandDigest, fmt.Errorf("failed to build action for %s: %w", c, err)
		}
		c.actionDigest = ad
		return c.actionDigest, commandDigest, nil
	}
	action, err := blob.FromProtoMessage(c.HashFS.DigestFunction(), actionMsg)
	if err != nil {
		return digest.Digest{}, commandDigest, fmt.Errorf("failed to build action for %s: %w", c, err)
	}
	ds.Set(action)
	c.actionDigest = action.Digest()
	return c.actionDigest, commandDigest, nil
}

// inputRootDigest computes the input root digest of the cmd, storing the
// tree's blobs in ds if ds is not nil.
func (c *Cmd) inputRootDigest(ctx context.Context, ds *blob.Store) (digest.Digest, error) {
	buf, err := c.inputTree(ctx)
	if err != nil {
		return digest.Digest{}, fmt.Errorf("failed to get input tree for %s: %w", c, err)
	}
	defer putEntriesBuf(buf)
	ents := *buf

	treeInputs := c.TreeInputs
	if c.CanonicalizeDir {
		ents, treeInputs = c.canonicalizeDir(ctx, ents, treeInputs)
	}
	if c.RemoteChroot() {
		ents, treeInputs = c.chrootDir(ctx, ents, treeInputs)
	}

	if c.DirDigests != nil && ds == nil && !slog.Default().Enabled(ctx, slog.LevelDebug-1) {
		if d, ok := c.DirDigests.TreeDigest(c.HashFS.DigestFunction(), treeInputs, ents); ok {
			return d, nil
		}
	}

	d, err := treeDigest(ctx, c.HashFS.DigestFunction(), treeInputs, ents, ds)
	if err != nil {
		return digest.Digest{}, fmt.Errorf("failed to get input root for %s: %w", c, err)
	}
	return d, nil
}

// inputTree returns Merkle tree entries for the cmd, in a buffer from
// getEntriesBuf.
func (c *Cmd) inputTree(ctx context.Context) (*[]merkletree.Entry, error) {
	inputs := c.AllInputs()
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	if debug {
		slog.LogAttrs(ctx, slog.LevelDebug, "input tree",
			slog.String("root", c.WorkspaceRoot),
			slog.Any("inputs", inputs))
	}
	var rootEnts []merkletree.Entry
	switch {
	case c.RemoteChroot():
		// allow absolute path for inputs when remote chroot.
		var rootInputs []path.Path
		var newInputs []path.Path
		for _, input := range inputs {
			if !filepath.IsLocal(string(input)) {
				if filepath.IsAbs(string(input)) {
					rootInputs = append(rootInputs, input)
					continue
				}
				rootInputs = append(rootInputs, path.New(filepath.Join(c.WorkspaceRoot, string(input))))
				continue
			}
			newInputs = append(newInputs, input)
		}
		if len(rootInputs) > 0 {
			var err error
			// use "" as root as rootInputs are absolute paths.
			rootEnts, err = c.HashFS.Entries(ctx, "", rootInputs)
			if err != nil {
				return nil, fmt.Errorf("failed to get entries for remote chroot inputs: %w", err)
			}
			slog.InfoContext(ctx, "external inputs", "inputs", len(rootInputs), "entries", len(rootEnts))
		}
		inputs = newInputs

	case c.UseSystemInput:
		var newInputs []path.Path
		for _, input := range inputs {
			if !filepath.IsLocal(string(input)) {
				continue
			}
			newInputs = append(newInputs, input)
		}
		slog.InfoContext(ctx, "drop system inputs", "dropped", len(inputs)-len(newInputs), "kept", len(newInputs))
		inputs = newInputs
	}

	inputs = c.dropSubtreeInputs(inputs)
	// Leave room for the working directory entry and rootEnts.
	buf := getEntriesBuf(1 + len(inputs) + len(rootEnts))
	if len(rootEnts) == 0 && len(c.RemoteInputs) == 0 {
		ents, sorted, err := c.sortedEntries(ctx, *buf, inputs)
		if err != nil {
			return nil, fmt.Errorf("failed to get entries for inputs in %s: %w", c.WorkspaceRoot, err)
		}
		if sorted {
			*buf = ents
			return buf, nil
		}
		clear(ents)
	}
	ents := append(*buf, merkletree.Entry{Name: c.WorkDir})
	ents, err := c.HashFS.AppendEntries(ctx, ents, c.WorkspaceRoot, inputs)
	if err != nil {
		return nil, fmt.Errorf("failed to get entries for inputs in %s: %w", c.WorkspaceRoot, err)
	}
	ents = append(ents, rootEnts...)

	if len(c.RemoteInputs) > 0 {
		if debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "remote tree",
				slog.String("root", c.WorkspaceRoot),
				slog.Any("remote_inputs", c.RemoteInputs))
		}
		err = SubstituteRemoteInputs(ctx, c.HashFS, c.WorkspaceRoot, "", ents, c.RemoteInputs)
		if err != nil {
			return nil, err
		}
	}

	sortEntriesByName(ents)
	*buf = ents
	return buf, nil
}

// sortedEntries appends the entries of the working directory and of
// inputs to dst in name order, looking up the inputs in that order in a
// single AppendEntries call. Equal inputs have the same entry. It returns
// false if the working directory is an input, or if the files of a
// directory input are out of order or have the same name as another
// entry; sortEntriesByName has to decide their order then.
func (c *Cmd) sortedEntries(ctx context.Context, dst []merkletree.Entry, inputs []path.Path) ([]merkletree.Entry, bool, error) {
	buf := getPathsBuf(2 * len(inputs))
	defer putPathsBuf(buf)
	inputs, hasDirInput := sortPaths(*buf, inputs)
	if _, found := slices.BinarySearch(inputs, c.WorkDir); found {
		return dst, false, nil
	}
	ents, err := c.HashFS.AppendEntries(ctx, dst, c.WorkspaceRoot, inputs)
	if err != nil {
		return nil, false, err
	}
	if hasDirInput {
		for i := 1; i < len(ents); i++ {
			if ents[i-1].Name >= ents[i].Name {
				return ents, false, nil
			}
		}
	}
	pos, found := slices.BinarySearchFunc(ents, c.WorkDir, func(e merkletree.Entry, target path.Path) int {
		return cmp.Compare(e.Name, target)
	})
	if found {
		return ents, false, nil
	}
	ents = slices.Insert(ents, pos, merkletree.Entry{Name: c.WorkDir})
	return ents, true, nil
}

// isDirInput reports whether p is a directory input, which HashFS expands
// to the files in the directory.
func isDirInput(p path.Path) bool {
	return strings.HasSuffix(string(p), "/")
}

// sortPaths returns paths sorted: paths itself if it is sorted, or else
// a sorted copy in buf, which must have room for twice as many paths. It
// also reports whether any path is a directory input.
// Input lists are mostly one long sorted run, such as the results of
// include scanning, and a few other paths, so sortPaths sorts the paths
// outside the longest run and merges them into it.
func sortPaths(buf, paths []path.Path) ([]path.Path, bool) {
	start, end := 0, 0
	hasDirInput := false
	for i := 0; i < len(paths); {
		if isDirInput(paths[i]) {
			hasDirInput = true
		}
		j := i + 1
		for j < len(paths) && paths[j-1] <= paths[j] {
			if isDirInput(paths[j]) {
				hasDirInput = true
			}
			j++
		}
		if j-i > end-start {
			start, end = i, j
		}
		i = j
	}
	if end-start == len(paths) {
		return paths, hasDirInput
	}
	run := paths[start:end]
	rest := append(buf[len(paths):len(paths)], paths[:start]...)
	rest = append(rest, paths[end:]...)
	slices.Sort(rest)
	sorted := buf[:0]
	for len(run) > 0 && len(rest) > 0 {
		if rest[0] < run[0] {
			sorted = append(sorted, rest[0])
			rest = rest[1:]
			continue
		}
		sorted = append(sorted, run[0])
		run = run[1:]
	}
	sorted = append(sorted, run...)
	return append(sorted, rest...), hasDirInput
}

// pathsPool holds path buffers for sortedEntries.
var pathsPool sync.Pool

// maxPooledPaths is the capacity above which putPathsBuf drops a path
// buffer rather than keep it in the pool.
const maxPooledPaths = 1 << 17

// getPathsBuf returns a path buffer with room for n paths.
func getPathsBuf(n int) *[]path.Path {
	if buf, ok := pathsPool.Get().(*[]path.Path); ok && cap(*buf) >= n {
		*buf = (*buf)[:n]
		return buf
	}
	paths := make([]path.Path, n)
	return &paths
}

// putPathsBuf clears buf and returns it to the pool. buf must not be
// used after that.
func putPathsBuf(buf *[]path.Path) {
	if cap(*buf) > maxPooledPaths {
		return
	}
	clear(*buf)
	pathsPool.Put(buf)
}

// entriesPools holds entry buffers for inputTree, one pool per power
// of two capacity, from 1<<minEntriesClass to 1<<maxEntriesClass.
var entriesPools [maxEntriesClass + 1]sync.Pool

const (
	minEntriesClass = 6
	maxEntriesClass = 16
)

// getEntriesBuf returns an empty entry buffer with capacity for n entries.
func getEntriesBuf(n int) *[]merkletree.Entry {
	class := minEntriesClass
	if n > 1<<minEntriesClass {
		class = bits.Len(uint(n - 1))
	}
	if class > maxEntriesClass {
		ents := make([]merkletree.Entry, 0, n)
		return &ents
	}
	if buf, ok := entriesPools[class].Get().(*[]merkletree.Entry); ok {
		return buf
	}
	ents := make([]merkletree.Entry, 0, 1<<class)
	return &ents
}

// putEntriesBuf clears buf and returns it to the pool of its capacity.
// buf must not be used after that.
func putEntriesBuf(buf *[]merkletree.Entry) {
	n := cap(*buf)
	if n < 1<<minEntriesClass || n > 1<<maxEntriesClass {
		return
	}
	clear(*buf)
	*buf = (*buf)[:0]
	entriesPools[bits.Len(uint(n))-1].Put(buf)
}

// sortEntriesByName sorts ents by Name. The order of entries with equal
// names, such as a directory and a symlink, decides which of them ends up
// in the input root.
func sortEntriesByName(ents []merkletree.Entry) {
	sort.Sort(entriesByName(ents))
}

type entriesByName []merkletree.Entry

func (e entriesByName) Len() int           { return len(e) }
func (e entriesByName) Less(i, j int) bool { return e[i].Name < e[j].Name }
func (e entriesByName) Swap(i, j int)      { e[i], e[j] = e[j], e[i] }

// dropSubtreeInputs removes inputs at or under a precomputed subtree of
// c.TreeInputs before their entries are looked up. treeDigest ignores
// such entries (Set stops at the subtree with ErrPrecomputedSubTree), so
// the input root digest is unchanged. Like SetTree, it skips a subtree
// that overlaps an earlier one. Nothing is dropped if a subtree name is
// invalid, or for remote chroot or remote inputs, which rename entries
// after the lookup.
func (c *Cmd) dropSubtreeInputs(inputs []path.Path) []path.Path {
	if len(c.TreeInputs) == 0 || c.RemoteChroot() || len(c.RemoteInputs) > 0 {
		return inputs
	}
	var cdir path.Path
	if c.CanonicalizeDir {
		cdir = c.canonicalDir()
	}
	canon := func(p path.Path) path.Path {
		if cdir == "" {
			return p
		}
		return canonicalizePath(p, c.WorkDir, cdir)
	}
	names := make([]path.Path, 0, len(c.TreeInputs))
	for _, t := range c.TreeInputs {
		n := canon(t.Name)
		if t.Digest.IsZero() || n == "." || !filepath.IsLocal(string(n)) || stdpath.Clean(string(n)) != string(n) {
			return inputs
		}
		if slices.ContainsFunc(names, func(a path.Path) bool { return pathsOverlap(n, a) }) {
			continue
		}
		names = append(names, n)
	}
	under := func(p path.Path) bool {
		if cdir != "" {
			// HashFS.Entries expands a directory input "d/" to its
			// files, and those under c.WorkDir are moved out of d.
			d := path.Path(strings.TrimSuffix(string(p), "/"))
			if d != c.WorkDir && c.WorkDir.HasPrefix(d) {
				return false
			}
		}
		return slices.ContainsFunc(names, canon(p).HasPrefix)
	}
	if !slices.ContainsFunc(inputs, under) {
		return inputs
	}
	return slices.DeleteFunc(slices.Clone(inputs), under)
}

// pathsOverlap reports whether a and b are equal or one is under the other.
func pathsOverlap(a, b path.Path) bool {
	return a.HasPrefix(b) || b.HasPrefix(a)
}

// treeDigest returns a digest for the Merkle tree entries.
func treeDigest(ctx context.Context, fn digest.Function, subtrees []merkletree.TreeEntry, entries []merkletree.Entry, ds *blob.Store) (digest.Digest, error) {
	t := merkletree.NewPooled(fn, ds)
	defer t.Release()
	v1 := slog.Default().Enabled(ctx, slog.LevelDebug)
	v2 := v1 && slog.Default().Enabled(ctx, slog.LevelDebug-1)
	for _, subtree := range subtrees {
		if v2 {
			slog.LogAttrs(ctx, slog.LevelDebug-1, "input subtree", slog.Any("subtree", subtree))
		}
		err := t.SetTree(subtree)
		if errors.Is(err, merkletree.ErrPrecomputedSubTree) {
			// probably wrong TreeInputs are set.
			// assume upper subtree covers lower subtree,
			// so ignore ErrPrecomputedSubTree here.
			slog.WarnContext(ctx, "ignore subtree", "subtree", subtree, "err", err)
			continue
		}
		if err != nil {
			return digest.Digest{}, err
		}
	}
	for _, ent := range entries {
		if v2 {
			slog.LogAttrs(ctx, slog.LevelDebug-1, "input entry", slog.Any("entry", ent))
		}
		err := t.Set(ent)
		if errors.Is(err, merkletree.ErrPrecomputedSubTree) {
			// wrong config or deps uses files in subtree.
			// assume subtree contains the file,
			// so ignore ErrPrecomputedSubTree here.
			if v1 {
				slog.LogAttrs(ctx, slog.LevelDebug, "ignore entry in subtree",
					slog.Any("entry", ent),
					slog.Any("err", err))
			}
			continue
		}
		if err != nil {
			return digest.Digest{}, err
		}
	}

	d, err := t.Build(ctx)
	if err != nil {
		return digest.Digest{}, err
	}
	return d, nil
}

// canonicalizeDir canonicalizes working dir in the entries and trees.
func (c *Cmd) canonicalizeDir(ctx context.Context, ents []merkletree.Entry, treeInputs []merkletree.TreeEntry) ([]merkletree.Entry, []merkletree.TreeEntry) {
	cdir := c.canonicalDir()
	if cdir == "" {
		return ents, treeInputs
	}
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.LogAttrs(ctx, slog.LevelDebug, "canonicalize dir",
			slog.String("from", string(c.WorkDir)),
			slog.String("to", string(cdir)))
	}
	ents = c.canonicalizeEntries(cdir, ents)
	treeInputs = slices.Clone(treeInputs)
	treeInputs = c.canonicalizeTrees(cdir, treeInputs)
	return ents, treeInputs
}

// canonicalizeEntries canonicalizes working dir to cdir in the entries.
func (c *Cmd) canonicalizeEntries(cdir path.Path, entries []merkletree.Entry) []merkletree.Entry {
	for i := range entries {
		e := &entries[i]
		e.Name = canonicalizePath(e.Name, c.WorkDir, cdir)
	}
	return entries
}

// canonicalizeTrees canonicalizes working dir to cdir in the trees.
func (c *Cmd) canonicalizeTrees(cdir path.Path, trees []merkletree.TreeEntry) []merkletree.TreeEntry {
	for i := range trees {
		e := &trees[i]
		e.Name = canonicalizePath(e.Name, c.WorkDir, cdir)
	}
	return trees
}

// canonicalDir computes a canonical dir of the working directory.
func (c *Cmd) canonicalDir() path.Path {
	if c.WorkDir == "" || c.WorkDir == "." {
		return ""
	}
	n := strings.Count(string(c.WorkDir), "/") + 1
	p := path.Path("out")
	for i := 1; i < n; i++ {
		p = p.JoinPath("x")
	}
	return p
}

func canonicalizePath(fname, dir, cdir path.Path) path.Path {
	if dir == cdir {
		return fname
	}
	if fname == dir {
		return cdir
	}
	if fname.HasPrefix(dir) {
		return cdir.JoinPath(fname.TrimPrefix(dir))
	}
	return fname
}

// chrootDir converts pathnames in ents and treeInputs from workspace relative to "/" relative.
func (c *Cmd) chrootDir(ctx context.Context, ents []merkletree.Entry, treeInputs []merkletree.TreeEntry) ([]merkletree.Entry, []merkletree.TreeEntry) {
	dir := path.New(c.WorkspaceRoot)
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.LogAttrs(ctx, slog.LevelDebug, "chroot dir", slog.String("dir", string(dir)))
	}
	for i := range ents {
		e := &ents[i]
		if e.Name.IsAbs() {
			e.Name = e.Name[1:]
			continue
		}
		e.Name = dir.JoinPath(e.Name)[1:]
	}
	treeInputs = slices.Clone(treeInputs)
	for i := range treeInputs {
		e := &treeInputs[i]
		if e.Name.IsAbs() {
			e.Name = e.Name[1:]
			continue
		}
		e.Name = dir.JoinPath(e.Name)[1:]
	}
	return ents, treeInputs
}

// remoteExecutionPlatform constructs a Remote Execution Platform properties from the platform properties.
func (c *Cmd) remoteExecutionPlatform() *rpb.Platform {
	platform := &rpb.Platform{}
	for k, v := range c.Platform {
		platform.Properties = append(platform.Properties, &rpb.Platform_Property{
			Name:  k,
			Value: v,
		})
	}
	sort.Slice(platform.Properties, func(i, j int) bool {
		return platform.Properties[i].Name < platform.Properties[j].Name
	})
	return platform
}

// WorkingDirectory returns working_directory for rpb.Command.
func (c *Cmd) WorkingDirectory() string {
	dir := c.WorkDir
	if c.CanonicalizeDir {
		dir = c.canonicalDir()
	}
	if dir == "." {
		dir = ""
	}
	if c.RemoteChroot() {
		dir = path.JoinRoot(c.WorkspaceRoot, dir)[1:]
	}
	return string(dir)
}

// CommandDigest constructs the digest of the command line.
func (c *Cmd) CommandDigest(ctx context.Context, ds *blob.Store) (digest.Digest, error) {
	command, err := c.Command(ctx)
	if err != nil {
		return digest.Digest{}, err
	}
	if ds == nil {
		return blob.DigestProtoMessage(c.HashFS.DigestFunction(), command)
	}
	data, err := blob.FromProtoMessage(c.HashFS.DigestFunction(), command)
	if err != nil {
		return digest.Digest{}, err
	}
	ds.Set(data)
	return data.Digest(), nil
}

// Command returns the REAPI Command that CommandDigest digests.
func (c *Cmd) Command(ctx context.Context) (*rpb.Command, error) {
	var outFiles, outDirs []string
	process := func(res []string, paths ...path.Path) []string {
		for _, out := range paths {
			rout, err := out.Rel(c.WorkDir)
			if err != nil {
				slog.WarnContext(ctx, "failed to get relative output path", "workdir", string(c.WorkDir), "out", string(out), "err", err)
				res = append(res, string(out))
				continue
			}
			res = append(res, string(rout))
		}
		return res
	}

	outFiles = make([]string, 0, len(c.Outputs)+1+len(c.AuxiliaryLogOutputFiles))
	outFiles = process(outFiles, c.FileOutputsWithDepfile()...)
	outFiles = process(outFiles, c.AuxiliaryLogOutputFiles...)
	sort.Strings(outFiles)

	outDirs = process(outDirs, c.OutputDirs...)
	outDirs = process(outDirs, c.AuxiliaryLogOutputDirs...)
	sort.Strings(outDirs)
	args, err := c.remoteArgsWithWrapper()
	if err != nil {
		return nil, err
	}
	// out files are cwd relative.
	command := &rpb.Command{
		Arguments:        args,
		WorkingDirectory: c.WorkingDirectory(),
		// TODO(b/273152496): `Platform` in `Command` is deprecated. should specify it in `Action`.
		// https://github.com/bazelbuild/remote-apis/blob/55153ba61dcf6277849562a30bca9fa3906ad9a0/build/bazel/remote/execution/v2/remote_execution.proto#L661-L664
		// https://github.com/bazelbuild/remote-apis/blob/55153ba61dcf6277849562a30bca9fa3906ad9a0/build/bazel/remote/execution/v2/remote_execution.proto#L519-L521
		// clients SHOULD set these platform properties as well
		// as those in the Command.
		Platform: c.remoteExecutionPlatform(), // deprecated?
	}
	// `OutputFiles` is deprecated. should use `OutputPaths` instead.
	// https://github.com/bazelbuild/remote-apis/blob/main/build/bazel/remote/execution/v2/remote_execution.proto#L592
	if c.REAPIVersion.UseOutputPaths() {
		command.OutputPaths = make([]string, 0, len(outFiles)+len(outDirs))
		command.OutputPaths = append(command.OutputPaths, outFiles...)
		command.OutputPaths = append(command.OutputPaths, outDirs...)
		sort.Strings(command.OutputPaths)
	} else {
		command.OutputFiles = outFiles      //nolint:staticcheck // existing deprecation
		command.OutputDirectories = outDirs //nolint:staticcheck // existing deprecation
	}
	// For remote execution (RBE), c.Env only contains step-level environment variables
	// (such as macOS SDK/Xcode paths), and c.EnvCacheKeyOmits / c.EnvCacheKeySubstitutions
	// are nil. For local execution (Builder.runLocal), c.Env, c.EnvCacheKeyOmits, and
	// c.EnvCacheKeySubstitutions are populated from the "env" config, and rpb.Command is
	// only constructed to compute cache keys (e.g. two-phase caching lookup key and
	// Phase 2 action upload), never for remote execution requests.
	command.EnvironmentVariables = c.EnvVars()
	return command, nil
}

// NormalizeEnvVars returns a map of environment variables that have been normalized
// using the given substitutions (e.g., replacing the workspace root with "CWD").
// Any matching prefix in trimPrefixes is removed from the normalized value when the
// value does not contain a path list separator.
// The keep function is used to filter environment variables. If keep returns true, the
// variable is included in the result.
func NormalizeEnvVars(osVars []string, substitutions map[string]string, trimPrefixes []string, keep func(string) bool) map[string]string {
	result := make(map[string]string, len(osVars))
	var replacer *strings.Replacer
	if len(substitutions) > 0 {
		keys := make([]string, 0, len(substitutions))
		for k := range substitutions {
			if k != "" {
				keys = append(keys, k)
			}
		}
		slices.SortFunc(keys, func(a, b string) int {
			if len(a) != len(b) {
				return len(b) - len(a)
			}
			return strings.Compare(a, b)
		})
		oldnew := make([]string, 0, len(keys)*2)
		for _, k := range keys {
			oldnew = append(oldnew, k, substitutions[k])
		}
		if len(oldnew) > 0 {
			replacer = strings.NewReplacer(oldnew...)
		}
	}
	for _, kv := range osVars {
		ss := strings.SplitN(kv, "=", 2)
		if len(ss) < 2 {
			continue
		}
		key, value := ss[0], ss[1]
		if keep != nil && !keep(key) {
			continue
		}
		if replacer != nil {
			value = replacer.Replace(value)
		}
		// Do not trim path list prefixes (such as $PATH), where entries must remain
		// distinguishable from relative paths.
		if len(trimPrefixes) > 0 && !strings.Contains(value, string(os.PathListSeparator)) {
			for _, p := range trimPrefixes {
				if after, ok := strings.CutPrefix(value, p); ok {
					value = after
					break
				}
			}
		}
		result[key] = value
	}
	return result
}

// EnvVars returns the sorted, deduplicated, normalized RBE Command_EnvironmentVariable list for the cmd.
func (c *Cmd) EnvVars() []*rpb.Command_EnvironmentVariable {
	if len(c.Env) == 0 {
		return nil
	}
	envMap := NormalizeEnvVars(c.Env, c.EnvCacheKeySubstitutions, c.EnvCacheKeyTrimPrefixes, func(key string) bool {
		return !c.EnvCacheKeyOmits[key]
	})
	if len(envMap) == 0 {
		return nil
	}
	vars := make([]*rpb.Command_EnvironmentVariable, 0, len(envMap))
	for k, v := range envMap {
		vars = append(vars, &rpb.Command_EnvironmentVariable{
			Name:  k,
			Value: v,
		})
	}
	sort.Slice(vars, func(i, j int) bool {
		return vars[i].Name < vars[j].Name
	})
	return vars
}

// SetActionResult sets action result to the cmd.
func (c *Cmd) SetActionResult(result *rpb.ActionResult, cached bool) {
	c.actionResult = result
	c.cachedResult = cached
	// A new result must be flattened afresh: without this, a cmd whose cache
	// probe expanded a result then fell back to execution would record the
	// fresh result's directory outputs as empty.
	c.dirOutputsExpanded = false
}

// ActionResult returns the action result of the cmd.
func (c *Cmd) ActionResult() (*rpb.ActionResult, bool) {
	return c.actionResult, c.cachedResult
}

// SetRemoteFallbackResult sets remote action failed result and remote error of the cmd, which ended up with local fallback.
func (c *Cmd) SetRemoteFallbackResult(result *rpb.ActionResult, err error) {
	c.remoteFallbackResult = result
	c.remoteFallbackError = err
}

// RemoteFallbackResult returns the remote action failed result and remote error of the cmd, which ended up with local fallback.
func (c *Cmd) RemoteFallbackResult() (*rpb.ActionResult, error) {
	return c.remoteFallbackResult, c.remoteFallbackError
}

// IsAuxiliary checks if the name is an auxiliary output.
// name and AuxiliaryLogOutputFiles/Dirs are workspace relative paths.
func (c *Cmd) IsAuxiliary(name path.Path) bool {
	if slices.Contains(c.AuxiliaryLogOutputFiles, name) {
		return true
	}
	if slices.Contains(c.AuxiliaryLogOutputDirs, name) {
		return true
	}
	return false
}

type requestedOutputs struct {
	files    map[path.Path]bool // c.Outputs
	depfile  path.Path          // c.Depfile
	dirs     map[path.Path]bool // c.OutputDirs
	auxFiles map[path.Path]bool // c.AuxiliaryLogOutputFiles
	auxDirs  map[path.Path]bool // c.AuxiliaryLogOutputDirs
}

func (c *Cmd) requestedOutputs() requestedOutputs {
	req := requestedOutputs{
		depfile: path.New(string(c.Depfile)),
	}
	if len(c.Outputs) > 0 {
		req.files = make(map[path.Path]bool, len(c.Outputs))
		for _, out := range c.Outputs {
			if out != "" {
				req.files[path.New(string(out))] = true
			}
		}
	}
	if len(c.OutputDirs) > 0 {
		req.dirs = make(map[path.Path]bool, len(c.OutputDirs))
		for _, dir := range c.OutputDirs {
			if dir != "" {
				req.dirs[path.New(string(dir))] = true
			}
		}
	}
	if len(c.AuxiliaryLogOutputFiles) > 0 {
		req.auxFiles = make(map[path.Path]bool, len(c.AuxiliaryLogOutputFiles))
		for _, out := range c.AuxiliaryLogOutputFiles {
			if out != "" {
				req.auxFiles[path.New(string(out))] = true
			}
		}
	}
	if len(c.AuxiliaryLogOutputDirs) > 0 {
		req.auxDirs = make(map[path.Path]bool, len(c.AuxiliaryLogOutputDirs))
		for _, dir := range c.AuxiliaryLogOutputDirs {
			if dir != "" {
				req.auxDirs[path.New(string(dir))] = true
			}
		}
	}
	return req
}

func (r requestedOutputs) isAuxOnly(pname path.Path) bool {
	if !r.auxFiles[pname] && !r.auxDirs[pname] {
		return false
	}
	return !r.files[pname] && (r.depfile == "" || pname != r.depfile) && !r.dirs[pname] && !hasAncestor(pname, r.dirs)
}

func hasAncestor(p path.Path, dirs map[path.Path]bool) bool {
	if len(dirs) == 0 {
		return false
	}
	for dir := p.Dir(); dir != "." && dir != "/" && dir != ""; {
		if dirs[dir] {
			return true
		}
		parent := dir.Dir()
		if parent == dir {
			break
		}
		dir = parent
	}
	return false
}

// isOutputFile reports whether fname is a declared output (exact match in
// c.outfiles) or nested under a declared output directory (ancestor in
// c.outdirs). fname must use forward slashes: Path.Dir (not filepath.Dir)
// keeps the lookup keys slash-formed on Windows.
func (c *Cmd) isOutputFile(fname path.Path) bool {
	if c.outfiles[fname] {
		return true
	}
	return hasAncestor(fname, c.outdirs)
}

type outputKind uint8

const (
	outputKindFile outputKind = iota + 1
	outputKindSymlink
	outputKindDir
)

type outputKindEntry struct {
	kind          outputKind
	pname         path.Path
	file          *rpb.OutputFile
	symlinkTarget string
}

func sameOutputFile(a, b *rpb.OutputFile) bool {
	if a.GetIsExecutable() != b.GetIsExecutable() {
		return false
	}
	da, db := a.GetDigest(), b.GetDigest()
	if da == nil || db == nil {
		return da == nil && db == nil
	}
	return da.GetHash() == db.GetHash() && da.GetSizeBytes() == db.GetSizeBytes()
}

// promotedResultOutDirs returns baseDirs augmented with any declared file
// output (legacy non-slash directory-valued output) returned in dirs.
func promotedResultOutDirs(workDir path.Path, baseDirs, outfiles map[path.Path]bool, dirs []*rpb.OutputDirectory) map[path.Path]bool {
	outdirs := baseDirs
	if len(outfiles) == 0 || len(dirs) == 0 {
		return outdirs
	}
	cloned := false
	for _, dd := range dirs {
		raw := dd.GetPath()
		if raw == "" || strings.ContainsAny(raw, "\\\x00") || strings.HasPrefix(raw, "/") || stdpath.Clean(raw) != raw {
			continue
		}
		pname := workDir.Join(raw)
		if outfiles[pname] && !outdirs[pname] {
			if !cloned {
				outdirs = maps.Clone(baseDirs)
				if outdirs == nil {
					outdirs = make(map[path.Path]bool)
				}
				cloned = true
			}
			outdirs[pname] = true
		}
	}
	return outdirs
}

// auxOnlyMatcher returns a predicate matching paths that are strictly auxiliary
// (not declared outputs, depfiles, or beneath a legacy directory-valued output)
// so reserved-name checks skip them.
func (c *Cmd) auxOnlyMatcher(req requestedOutputs, dirs []*rpb.OutputDirectory) func(path.Path) bool {
	if len(req.auxFiles) == 0 && len(req.auxDirs) == 0 {
		return nil
	}
	outdirs := promotedResultOutDirs(c.WorkDir, c.outdirs, c.outfiles, dirs)
	if len(c.outfiles) == 0 && len(req.files) > 0 {
		outdirs = promotedResultOutDirs(c.WorkDir, req.dirs, req.files, dirs)
	}
	return func(pname path.Path) bool {
		return req.isAuxOnly(pname) && !c.isOutputFile(pname) && !hasAncestor(pname, outdirs)
	}
}

// hasInvalidWindowsSegment reports whether any slash-separated segment of p
// ends with a dot or space, which Win32 strips and can alias sibling entries.
func hasInvalidWindowsSegment(p string) bool {
	for seg := range strings.SplitSeq(p, "/") {
		if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
			return true
		}
	}
	return false
}

// resolveResultOutputPathForOS validates a raw WorkDir-relative REAPI output
// path and resolves it to a clean workspace-relative path strictly inside the
// workspace (rejecting empty paths, separators other than '/', absolute paths,
// unclean paths, ".", and ".." escapes, plus Windows colons and trailing dot
// or space segments). Paths matching allowReserved (auxiliary-only outputs
// that are never stored in HashFS or written to disk) bypass isLocal's
// Windows reserved-device-name check.
func resolveResultOutputPathForOS(workDir path.Path, raw string, isWindows bool, isLocal func(string) bool, allowReserved func(path.Path) bool) (path.Path, error) {
	if raw == "" {
		return "", errors.New("empty output path")
	}
	if strings.ContainsAny(raw, "\\\x00") {
		return "", fmt.Errorf("invalid output path %q", raw)
	}
	if strings.HasPrefix(raw, "/") || path.Path(raw).IsAbs() || filepath.IsAbs(raw) {
		return "", fmt.Errorf("absolute output path %q", raw)
	}
	if stdpath.Clean(raw) != raw {
		return "", fmt.Errorf("unclean output path %q", raw)
	}
	pname := workDir.Join(raw)
	if pname == "" || pname == "." || pname.IsAbs() || pname == ".." || strings.HasPrefix(string(pname), "../") {
		return "", fmt.Errorf("output path %q escapes workspace", raw)
	}
	if isWindows && (strings.ContainsRune(string(pname), ':') || hasInvalidWindowsSegment(string(pname))) {
		return "", fmt.Errorf("invalid Windows output path %q", raw)
	}
	if allowReserved != nil && allowReserved(pname) {
		return pname, nil
	}
	if !isLocal(string(pname)) {
		return "", fmt.Errorf("output path %q escapes workspace", raw)
	}
	return pname, nil
}

// validateActionResultConflicts checks that active ActionResult entries have
// valid workspace-local paths, no cross-kind collisions, no duplicate symlinks
// before expansion (when expanded is false) or with conflicting targets after
// expansion, no duplicate directories before expansion (when expanded is false),
// no conflicting duplicate files, and no entry nested beneath a symlink or file
// output (case-insensitively on Windows and macOS).
func validateActionResultConflicts(workDir path.Path, files []*rpb.OutputFile, symlinks []*rpb.OutputSymlink, dirs []*rpb.OutputDirectory, expanded bool, allowReserved func(path.Path) bool) error {
	return validateActionResultConflictsForOS(workDir, files, symlinks, dirs, expanded, runtime.GOOS == "windows" || runtime.GOOS == "darwin", runtime.GOOS == "windows", filepath.IsLocal, allowReserved)
}

func validateActionResultConflictsWithCase(workDir path.Path, files []*rpb.OutputFile, symlinks []*rpb.OutputSymlink, dirs []*rpb.OutputDirectory, expanded, caseInsensitive bool) error {
	return validateActionResultConflictsForOS(workDir, files, symlinks, dirs, expanded, caseInsensitive, runtime.GOOS == "windows", filepath.IsLocal, nil)
}

func validateActionResultConflictsForOS(workDir path.Path, files []*rpb.OutputFile, symlinks []*rpb.OutputSymlink, dirs []*rpb.OutputDirectory, expanded, caseInsensitive, isWindows bool, isLocal func(string) bool, allowReserved func(path.Path) bool) error {
	keyOf := func(p path.Path) path.Path {
		if caseInsensitive {
			return path.Path(strings.ToLower(string(p)))
		}
		return p
	}
	kinds := make(map[path.Path]outputKindEntry, len(files)+len(symlinks)+len(dirs))
	hasNonDir := false
	record := func(raw string, kind outputKind, f *rpb.OutputFile, symlinkTarget string) error {
		pname, err := resolveResultOutputPathForOS(workDir, raw, isWindows, isLocal, allowReserved)
		if err != nil {
			return err
		}
		key := keyOf(pname)
		if prev, ok := kinds[key]; ok {
			if prev.kind != kind {
				return fmt.Errorf("conflicting output entries for %q (%s) and %q: %w", raw, pname, prev.pname, ErrOutputKindMismatch)
			}
			switch kind {
			case outputKindSymlink:
				if !expanded || prev.pname != pname {
					return fmt.Errorf("output symlink %q collides with %q: %w", pname, prev.pname, ErrOutputKindMismatch)
				}
				if prev.symlinkTarget != symlinkTarget {
					return fmt.Errorf("conflicting duplicate output symlink %q: %w", pname, ErrOutputKindMismatch)
				}
			case outputKindDir:
				if !expanded || prev.pname != pname {
					return fmt.Errorf("output directory %q collides with %q: %w", pname, prev.pname, ErrOutputKindMismatch)
				}
			case outputKindFile:
				if prev.pname != pname {
					return fmt.Errorf("output file %q collides with %q: %w", pname, prev.pname, ErrOutputKindMismatch)
				}
				if !sameOutputFile(prev.file, f) {
					return fmt.Errorf("conflicting duplicate output file %q: %w", pname, ErrOutputKindMismatch)
				}
			}
		}
		kinds[key] = outputKindEntry{kind: kind, pname: pname, file: f, symlinkTarget: symlinkTarget}
		if kind != outputKindDir {
			hasNonDir = true
		}
		return nil
	}
	for _, f := range files {
		if err := record(f.GetPath(), outputKindFile, f, ""); err != nil {
			return err
		}
	}
	for _, s := range symlinks {
		if err := record(s.GetPath(), outputKindSymlink, nil, s.GetTarget()); err != nil {
			return err
		}
	}
	for _, d := range dirs {
		if err := record(d.GetPath(), outputKindDir, nil, ""); err != nil {
			return err
		}
	}
	if !hasNonDir {
		return nil
	}
	for key, ent := range kinds {
		s := string(key)
		for {
			i := strings.LastIndexByte(s, '/')
			if i <= 0 {
				break
			}
			s = s[:i]
			if ancEnt, ok := kinds[path.Path(s)]; ok {
				switch ancEnt.kind {
				case outputKindSymlink:
					return fmt.Errorf("output %q traverses output symlink %q: %w", ent.pname, ancEnt.pname, ErrOutputKindMismatch)
				case outputKindFile:
					return fmt.Errorf("output %q is nested under output file %q: %w", ent.pname, ancEnt.pname, ErrOutputKindMismatch)
				}
			}
		}
	}
	return nil
}

// validateActionResultOutputs checks that every entry in c.actionResult stays
// strictly inside the workspace, is covered by the cmd's requested outputs
// (c.Outputs, c.Depfile for regular files, c.OutputDirs, and
// AuxiliaryLogOutputFiles/Dirs), and has no cross-kind collisions, duplicate
// symlinks before expansion or conflicting duplicate symlinks after expansion,
// duplicate directories before expansion, conflicting duplicate files, or
// entries nested under a symlink or file output.
func (c *Cmd) validateActionResultOutputs() error {
	return c.validateActionResultOutputsForOS(runtime.GOOS == "windows" || runtime.GOOS == "darwin", runtime.GOOS == "windows", filepath.IsLocal)
}

func (c *Cmd) validateActionResultOutputsForOS(caseInsensitive, isWindows bool, isLocal func(string) bool) error {
	res := c.actionResult
	if res == nil {
		return nil
	}
	req := c.requestedOutputs()
	allowReserved := c.auxOnlyMatcher(req, res.GetOutputDirectories())
	if err := validateActionResultConflictsForOS(c.WorkDir, res.GetOutputFiles(), actionResultSymlinks(res), res.GetOutputDirectories(), c.dirOutputsExpanded, caseInsensitive, isWindows, isLocal, allowReserved); err != nil {
		return err
	}
	resolve := func(raw string) (path.Path, error) {
		return resolveResultOutputPathForOS(c.WorkDir, raw, isWindows, isLocal, allowReserved)
	}
	subtreeDirs := req.dirs
	if c.dirOutputsExpanded {
		subtreeDirs = promotedResultOutDirs(c.WorkDir, req.dirs, req.files, res.GetOutputDirectories())
	}
	isFileOrDepfile := func(pname path.Path) bool {
		return req.files[pname] || (req.depfile != "" && pname == req.depfile)
	}
	for _, f := range res.GetOutputFiles() {
		pname, err := resolve(f.GetPath())
		if err != nil {
			return fmt.Errorf("unexpected output file %q: %w", f.GetPath(), err)
		}
		if req.dirs[pname] || (!isFileOrDepfile(pname) && !req.auxFiles[pname] && !hasAncestor(pname, subtreeDirs)) {
			return fmt.Errorf("unexpected output file %q (%s)", f.GetPath(), pname)
		}
	}
	checkSymlinks := func(symlinks []*rpb.OutputSymlink) error {
		for _, s := range symlinks {
			pname, err := resolve(s.GetPath())
			if err != nil {
				return fmt.Errorf("unexpected output symlink %q: %w", s.GetPath(), err)
			}
			// Require isAuxOnly so a depfile also listed as auxiliary stays
			// restricted to regular files.
			if req.dirs[pname] || (!req.files[pname] && !req.isAuxOnly(pname) && !hasAncestor(pname, subtreeDirs)) {
				return fmt.Errorf("unexpected output symlink %q (%s)", s.GetPath(), pname)
			}
		}
		return nil
	}
	if err := checkSymlinks(res.GetOutputSymlinks()); err != nil {
		return err
	}
	if err := checkSymlinks(res.GetOutputFileSymlinks()); err != nil { //nolint:staticcheck // existing deprecation
		return err
	}
	if err := checkSymlinks(res.GetOutputDirectorySymlinks()); err != nil { //nolint:staticcheck // existing deprecation
		return err
	}
	for _, d := range res.GetOutputDirectories() {
		pname, err := resolve(d.GetPath())
		if err != nil {
			return fmt.Errorf("unexpected output directory %q: %w", d.GetPath(), err)
		}
		// Accept exact-match OutputDirectories for c.Outputs (without subtree
		// prefix matching for files/symlinks above) to preserve compatibility
		// with REAPI v2.1+ output_paths and legacy directory-valued outputs.
		isAuxDir := req.auxDirs[pname] && req.isAuxOnly(pname)
		if !req.dirs[pname] && !isAuxDir && !req.files[pname] && !hasAncestor(pname, subtreeDirs) {
			return fmt.Errorf("unexpected output directory %q (%s)", d.GetPath(), pname)
		}
	}
	return nil
}

// entriesFromResult returns output file entries and additional entries for the cmd and result.
// output file entries will be recorded with cmdhash.
// additional output file entries will be recorded without cmdhash.
func (c *Cmd) entriesFromResult(ctx context.Context, ds hashfs.DataSource, updatedTime time.Time) (entries, additionalEntries []hashfs.UpdateEntry) {
	var req requestedOutputs
	if len(c.AuxiliaryLogOutputFiles) > 0 || len(c.AuxiliaryLogOutputDirs) > 0 {
		req = c.requestedOutputs()
	}
	// Treat exact-match OutputDirectories declared in c.outfiles (e.g. non-slash
	// bundles in c.Outputs) as directory roots so their expanded descendants keep
	// CmdHash and survive HashFS state persistence when unflushed.
	outdirs := promotedResultOutDirs(c.WorkDir, c.outdirs, c.outfiles, c.actionResult.GetOutputDirectories())
	isOutput := func(pname path.Path) bool {
		return c.outfiles[pname] || hasAncestor(pname, outdirs)
	}
	for _, f := range c.actionResult.GetOutputFiles() {
		if f.Digest == nil {
			continue
		}
		pname := c.WorkDir.Join(f.Path)
		if req.isAuxOnly(pname) && !isOutput(pname) {
			continue
		}

		d := digest.FromProto(f.Digest)
		mode := fs.FileMode(0644)
		if f.IsExecutable {
			mode |= 0111
		}
		ent := hashfs.UpdateEntry{
			Name: pname,
			Entry: &merkletree.Entry{
				Name:         pname,
				Data:         blob.NewData(ds.Source(ctx, d, string(pname)), d),
				IsExecutable: f.IsExecutable,
			},
			Mode: mode,
			// ModTime must be the record time, never an mtime served by
			// the backend (e.g. REAPI NodeProperties.mtime): up-to-date
			// checks compare it with input mtimes, so a backend mtime in
			// the past would make a fresh output look stale.
			ModTime:     updatedTime,
			Action:      c.actionDigest,
			UpdatedTime: updatedTime,
			IsChanged:   true,
		}
		if !isOutput(pname) {
			// don't set cmdhash
			additionalEntries = append(additionalEntries, ent)
			continue
		}
		ent.CmdHash = c.CmdHash
		entries = append(entries, ent)
	}
	for _, s := range actionResultSymlinks(c.actionResult) {
		if s.Target == "" {
			continue
		}
		pname := c.WorkDir.Join(s.Path)
		if req.isAuxOnly(pname) && !isOutput(pname) {
			continue
		}

		mode := fs.FileMode(0644) | fs.ModeSymlink
		ent := hashfs.UpdateEntry{
			Name: pname,
			Entry: &merkletree.Entry{
				Name:   pname,
				Target: s.Target,
			},
			Mode:        mode,
			ModTime:     updatedTime,
			Action:      c.actionDigest,
			UpdatedTime: updatedTime,
			IsChanged:   true,
		}
		if !isOutput(pname) {
			additionalEntries = append(additionalEntries, ent)
			continue
		}
		ent.CmdHash = c.CmdHash
		entries = append(entries, ent)
	}
	for _, dd := range c.actionResult.GetOutputDirectories() {
		// It just needs to add the directories here because it assumes that they have already been expanded by ninja State.
		pname := c.WorkDir.Join(dd.Path)
		if req.isAuxOnly(pname) && !isOutput(pname) {
			continue
		}

		mode := fs.FileMode(0755) | fs.ModeDir
		ent := hashfs.UpdateEntry{
			Name: pname,
			Entry: &merkletree.Entry{
				Name: pname,
			},
			Mode:        mode,
			ModTime:     updatedTime,
			Action:      c.actionDigest,
			UpdatedTime: updatedTime,
			IsChanged:   true,
		}
		// Keep CmdHash on remote directory entries: HashFS.Stat treats a
		// non-local directory as present only when isBuildWithoutBytes() is
		// true (non-empty CmdHash and Action), and validateActionResultOutputs
		// has already confirmed every non-auxiliary directory is declared.
		ent.CmdHash = c.CmdHash
		entries = append(entries, ent)
	}
	return entries, additionalEntries
}

// RecordPreOutputs records output entries before running command.
// hashfs would lazily compute digest of files, so it would
// cause ERROR_SHARING_VIOLATION when running command on Windows.
// to prevent the error, compute digest before running step.
// TODO: use this to enable restat for remote execution.
func (c *Cmd) RecordPreOutputs(ctx context.Context) {
	c.preOutputEntries = c.HashFS.RetrieveUpdateEntries(ctx, c.WorkspaceRoot, c.AllOutputs())
}

// expandDirOutputs flattens each directory output in the action result in
// place, fetching its RBE Tree and replacing the bare directory node with the
// files, symlinks, and subdir nodes it contains, so entriesFromResult records
// its contents. A fetch/parse failure is returned (not swallowed) so the step
// fails loudly rather than recording an empty directory.
func (c *Cmd) expandDirOutputs(ctx context.Context, ds hashfs.DataSource) error {
	if c.actionResult == nil || len(c.actionResult.GetOutputDirectories()) == 0 {
		return nil
	}
	if c.dirOutputsExpanded {
		return nil
	}
	var req requestedOutputs
	var promotedOutDirs map[path.Path]bool
	if len(c.AuxiliaryLogOutputFiles) > 0 || len(c.AuxiliaryLogOutputDirs) > 0 {
		req = c.requestedOutputs()
		promotedOutDirs = promotedResultOutDirs(c.WorkDir, c.outdirs, c.outfiles, c.actionResult.GetOutputDirectories())
	}
	files := slices.Clip(c.actionResult.GetOutputFiles())
	symlinks := slices.Clip(actionResultSymlinks(c.actionResult))
	var dirs []*rpb.OutputDirectory
	for _, d := range c.actionResult.GetOutputDirectories() {
		dname := c.WorkDir.Join(d.GetPath())
		// Auxiliary-only directories are kept for their Tree digest but are
		// not build graph outputs, so don't expand them. One that is also a
		// declared output (or under a legacy dir-valued output) is a real
		// output: expand it.
		if req.isAuxOnly(dname) && !c.isOutputFile(dname) && !hasAncestor(dname, promotedOutDirs) {
			dirs = append(dirs, d)
			continue
		}
		treeDigest := digest.FromProto(d.GetTreeDigest())
		b, err := blob.DataToBytes(ctx, blob.NewData(ds.Source(ctx, treeDigest, d.GetPath()), treeDigest))
		if err != nil {
			return fmt.Errorf("fetch tree for dir output %s %s: %w", d.GetPath(), treeDigest, err)
		}
		store := blob.NewStore()
		root, err := reapi.ParseTree(ctx, c.HashFS.DigestFunction(), b, store)
		if err != nil {
			return fmt.Errorf("parse tree for dir output %s %s: %w", d.GetPath(), treeDigest, err)
		}
		dfiles, dsymlinks, ddirs, err := merkletree.Traverse(ctx, c.HashFS.DigestFunction(), d.GetPath(), root, store)
		if err != nil {
			return fmt.Errorf("traverse tree for dir output %s %s: %w", d.GetPath(), treeDigest, err)
		}
		// merkletree.Traverse joins with the OS separator; REAPI output paths
		// (and the hashfs keys they feed) are always forward-slash, so
		// normalize for Windows.
		for _, f := range dfiles {
			f.Path = filepath.ToSlash(f.Path)
		}
		for _, s := range dsymlinks {
			s.Path = filepath.ToSlash(s.Path)
		}
		for _, dd := range ddirs {
			dd.Path = filepath.ToSlash(dd.Path)
		}
		files = append(files, dfiles...)
		symlinks = append(symlinks, dsymlinks...)
		// Keep the root node and the subdir nodes so entriesFromResult
		// records a cmdhash entry for the directory and each subdirectory.
		dirs = append(dirs, d)
		dirs = append(dirs, ddirs...)
	}
	if err := c.checkOutputKinds(files, symlinks); err != nil {
		return err
	}
	if err := validateActionResultConflicts(c.WorkDir, files, symlinks, dirs, true, c.auxOnlyMatcher(req, dirs)); err != nil {
		return err
	}
	c.actionResult.OutputFiles = files
	c.actionResult.OutputSymlinks = symlinks
	c.actionResult.OutputDirectories = dirs
	c.dirOutputsExpanded = true
	return nil
}

// ErrOutputKindMismatch reports that an action produced a file or symlink at a
// declared directory output or one of its ancestors.
var ErrOutputKindMismatch = errors.New("output kind mismatch")

// actionResultSymlinks returns the output symlinks from ar, falling back to the
// deprecated OutputFileSymlinks and OutputDirectorySymlinks fields when
// OutputSymlinks is empty.
func actionResultSymlinks(ar *rpb.ActionResult) []*rpb.OutputSymlink {
	symlinks := ar.GetOutputSymlinks()
	if len(symlinks) == 0 && len(ar.GetOutputFileSymlinks())+len(ar.GetOutputDirectorySymlinks()) > 0 { //nolint:staticcheck // existing deprecation
		symlinks = slices.Concat(
			ar.GetOutputFileSymlinks(),      //nolint:staticcheck // existing deprecation
			ar.GetOutputDirectorySymlinks(), //nolint:staticcheck // existing deprecation
		)
	}
	return symlinks
}

// checkResultOutputKinds fails the step if a declared directory output (or any
// of its strict ancestors) came back from the action result as a file or
// symlink rather than a directory. This catches kind flips before
// expandDirOutputs or HashFS.Update even when output_local=false. Only
// trailing-slash outputs are in OutputDirs, so non-slash directory bundles
// (e.g. .framework) are unaffected.
func (c *Cmd) checkResultOutputKinds() error {
	if c.actionResult == nil || len(c.OutputDirs) == 0 {
		return nil
	}
	return c.checkOutputKinds(c.actionResult.GetOutputFiles(), actionResultSymlinks(c.actionResult))
}

func (c *Cmd) checkOutputKinds(files []*rpb.OutputFile, symlinks []*rpb.OutputSymlink) error {
	if len(c.OutputDirs) == 0 {
		return nil
	}
	dirSet := make(map[path.Path]bool, len(c.OutputDirs))
	ancestorSet := make(map[path.Path]bool)
	for _, dir := range c.OutputDirs {
		cleanDir := path.New(strings.TrimRight(string(dir), "/"))
		dirSet[cleanDir] = true
		for anc := cleanDir.Dir(); anc != "" && anc != "." && anc != "/"; {
			ancestorSet[anc] = true
			next := anc.Dir()
			if next == anc {
				break
			}
			anc = next
		}
	}
	for _, f := range files {
		name := c.WorkDir.Join(f.GetPath())
		if dirSet[name] {
			return fmt.Errorf("output %q is declared as a directory but the action produced a file: %w", name, ErrOutputKindMismatch)
		}
		if ancestorSet[name] {
			return fmt.Errorf("ancestor %q of declared directory output was produced as a file: %w", name, ErrOutputKindMismatch)
		}
	}
	for _, s := range symlinks {
		name := c.WorkDir.Join(s.GetPath())
		if dirSet[name] {
			return fmt.Errorf("output %q is declared as a directory but the action produced a symlink: %w", name, ErrOutputKindMismatch)
		}
		if ancestorSet[name] {
			return fmt.Errorf("ancestor %q of declared directory output was produced as a symlink: %w", name, ErrOutputKindMismatch)
		}
	}
	return nil
}

func (c *Cmd) checkResultSymlinkAncestorsWithCase(caseInsensitive bool) error {
	if c.actionResult == nil {
		return nil
	}
	return validateActionResultConflictsWithCase(c.WorkDir, c.actionResult.GetOutputFiles(), actionResultSymlinks(c.actionResult), c.actionResult.GetOutputDirectories(), c.dirOutputsExpanded, caseInsensitive)
}

// RecordOutputs records cmd's outputs from action result in hashfs.
func (c *Cmd) RecordOutputs(ctx context.Context, ds hashfs.DataSource, now time.Time) error {
	if err := c.checkResultOutputKinds(); err != nil {
		return err
	}
	if err := c.validateActionResultOutputs(); err != nil {
		return err
	}
	if err := c.expandDirOutputs(ctx, ds); err != nil {
		return fmt.Errorf("failed to expand directory outputs: %w", err)
	}
	// Replace, not merge: drop any previously recorded subtree for each
	// directory output so a member removed from the new tree does not linger.
	// HashFS.Update only upserts; the local path avoids stale members by
	// reading disk truth, so the remote/cache path needs this explicit prune.
	// ForgetOutputs (not Forget) because a directory output is owned by this
	// step: Forget is child-preserving and never evicts a directory node, so it
	// would leave the old members in place.
	// File outputs are forgotten too: Update would keep a same-digest
	// local-ready entry even when its file was removed from disk, while a
	// fresh CAS-backed entry makes Flush restore a missing file from CAS.
	c.HashFS.ForgetOutputs(ctx, c.WorkspaceRoot, c.AllOutputs())
	entries, additionalEntries := c.entriesFromResult(ctx, ds, now)
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.LogAttrs(ctx, slog.LevelDebug, "output entries",
			slog.Int("entries", len(entries)),
			slog.Int("additional", len(additionalEntries)))
	}
	cutoff := false
	if c.CutoffContent {
		var reason string
		cutoff, reason = c.contentCutoff(slices.Concat(entries, additionalEntries))
		slog.InfoContext(ctx, "cutoff-content", "cutoff", cutoff, "reason", reason)
	}
	entries = c.computeOutputEntries(entries, now, c.CmdHash)
	if len(additionalEntries) > 0 {
		additionalEntries = c.computeOutputEntries(additionalEntries, now, nil)
		entries = append(entries, additionalEntries...)
	}
	if cutoff {
		c.applyContentCutoff(entries)
	}
	err := c.HashFS.Update(ctx, c.WorkspaceRoot, entries)
	if err != nil {
		return fmt.Errorf("failed to update hashfs from remote: %w", err)
	}
	c.logRestatOutputs(ctx, entries, now, nil)
	return nil
}

// RecordAuxiliaryOutputDigests computes and records auxiliary logs.
func (c *Cmd) RecordAuxiliaryOutputDigests(ctx context.Context, result *rpb.ActionResult) {
	if len(c.AuxiliaryLogOutputFiles) == 0 && len(c.AuxiliaryLogOutputDirs) == 0 {
		return
	}
	if result == nil {
		return
	}
	if c.AuxiliaryOutputDigests == nil {
		c.AuxiliaryOutputDigests = make(map[string]digest.Digest)
	}

	for _, file := range result.OutputFiles {
		fname := c.WorkDir.Join(file.Path)
		if c.IsAuxiliary(fname) {
			c.AuxiliaryOutputDigests[string(fname)] = digest.FromProto(file.Digest)
		}
	}
	for _, dir := range result.OutputDirectories {
		dname := c.WorkDir.Join(dir.Path)
		if c.IsAuxiliary(dname) {
			c.AuxiliaryOutputDigests[string(dname)+"/"] = digest.FromProto(dir.TreeDigest)
		}
	}
}

// updateLocalOutputDir records a locally produced directory output's contents
// in hashfs, tagging every entry with the producing step's cmdhash. The tag is
// what makes the subtree survive a state reload as generated output: an
// untagged directory is dropped by initDir, and an untagged file is reconciled
// as a source rather than an output.
func updateLocalOutputDir(ctx context.Context, hfs *hashfs.HashFS, root string, dir path.Path, cmdhash []byte, outputs map[path.Path]hashfs.UpdateEntry) (err error) {
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	var started time.Time
	if debug {
		started = time.Now()
	}
	defer func() {
		if err != nil {
			slog.WarnContext(ctx, "failed to update local output dir", "dir", string(dir), "err", err)
		} else if debug {
			slog.LogAttrs(ctx, slog.LevelDebug, "update local output dir",
				slog.String("dir", string(dir)),
				slog.Duration("elapsed", time.Since(started)))
		}
	}()

	entriesFromLocalDir := func(dir path.Path) ([]hashfs.UpdateEntry, error) {
		dents, err := hfs.ReadDir(ctx, root, dir)
		if err != nil {
			return nil, err
		}
		names := make([]path.Path, 0, len(dents))
		for _, dent := range dents {
			fname := dir.Join(dent.Name())
			if _, ok := outputs[fname]; ok {
				continue
			}
			names = append(names, fname)
		}
		if len(names) == 0 {
			return nil, nil
		}
		return hfs.RetrieveUpdateEntriesFromLocal(ctx, root, names), nil
	}
	ents, err := entriesFromLocalDir(dir)
	if err != nil {
		return err
	}
	for i := 0; i < len(ents); i++ {
		ent := ents[i]
		if !ent.Mode.IsDir() {
			continue
		}
		subdirEnts, err := entriesFromLocalDir(ent.Name)
		if err != nil {
			return err
		}
		ents = append(ents, subdirEnts...)
	}
	if len(ents) == 0 {
		return nil
	}
	for i := range ents {
		ents[i].CmdHash = cmdhash
	}
	return hfs.Update(ctx, root, ents)
}

// computeOutputEntries computes output entries to have updatedTime and cmdhash.
// if c.Restat or c.ResetContent is true, it checks preOutputEntries recorded
// by RecordPreOutputs and don't update mtime/is_changed
// if entry is the same as before.
func (c *Cmd) computeOutputEntries(entries []hashfs.UpdateEntry, updatedTime time.Time, cmdhash []byte) []hashfs.UpdateEntry {
	pre := make(map[path.Path]hashfs.UpdateEntry)
	if c.Restat || c.RestatContent {
		// check with previous content recorded by
		// RecordPreOutputs before execution.
		for _, ent := range c.preOutputEntries {
			pre[ent.Name] = ent
		}
	}

	ret := make([]hashfs.UpdateEntry, 0, len(entries))
	// Set cmdhash, updatedTime.
	// also isChanged=true if entry has been changed.
	for _, ent := range entries {
		ent.CmdHash = cmdhash
		if ent.Name == c.EdgeHashOutput {
			ent.EdgeHash = c.EdgeHash
		}
		ent.UpdatedTime = updatedTime
		pent := pre[ent.Name]
		switch {
		case c.RestatContent:
			if c.Restat && ent.Entry == nil && unchangedLocalMtime(ent, pent) {
				ent.IsChanged = false
				break
			}
			ent.IsChanged = true
			if pent.Entry != nil && !pent.Entry.Data.IsZero() && ent.Entry != nil && !ent.Entry.Data.IsZero() {
				ent.IsChanged = pent.Entry.Data.Digest() != ent.Entry.Data.Digest()
			}
			if ent.IsChanged {
				ent.ModTime = updatedTime
			} else {
				ent.ModTime = pent.ModTime
			}
		case c.Restat && ent.IsLocal:
			ent.IsChanged = !pent.ModTime.Equal(ent.ModTime)
		default:
			ent.ModTime = updatedTime
			ent.IsChanged = true
		}
		ret = append(ret, ent)
	}
	return ret
}

// unchangedLocalMtime reports whether a local regular file output appears
// untouched since RecordPreOutputs based on matching local mtime and byte
// size. Non-regular outputs (such as directories, whose own mtime ignores
// nested edits) return false so RestatContent treats them conservatively as
// changed, matching remote execution.
func unchangedLocalMtime(ent, pent hashfs.UpdateEntry) bool {
	if !ent.IsLocal || !pent.IsLocal || pent.ModTime.IsZero() || !pent.ModTime.Equal(ent.ModTime) {
		return false
	}
	if !ent.Mode.IsRegular() || !pent.Mode.IsRegular() {
		return false
	}
	if pent.Entry != nil && !pent.Entry.Data.IsZero() {
		return ent.Size == pent.Entry.Data.Digest().SizeBytes
	}
	return ent.Size == pent.Size
}

// populateLocalRestatContentEntries computes digests for local outputs that
// may match their pre-execution content under RestatContent. Outputs with no
// pre-output, unchanged local mtime (when Restat is set), non-regular mode,
// or a different byte size are skipped without hashing.
func (c *Cmd) populateLocalRestatContentEntries(ctx context.Context, entries []hashfs.UpdateEntry) {
	if !c.RestatContent || len(c.preOutputEntries) == 0 || ctx.Err() != nil {
		return
	}
	pre := make(map[path.Path]hashfs.UpdateEntry, len(c.preOutputEntries))
	for _, ent := range c.preOutputEntries {
		pre[ent.Name] = ent
	}
	var candidates []path.Path
	idxByName := make(map[path.Path]int)
	for i, ent := range entries {
		if !ent.IsLocal || !ent.Mode.IsRegular() || ent.Entry != nil {
			continue
		}
		pent, ok := pre[ent.Name]
		if !ok || pent.Entry == nil || pent.Entry.Data.IsZero() {
			continue
		}
		if ent.Size != pent.Entry.Data.Digest().SizeBytes {
			continue
		}
		if c.Restat && unchangedLocalMtime(ent, pent) {
			continue
		}
		candidates = append(candidates, ent.Name)
		idxByName[ent.Name] = i
	}
	if len(candidates) == 0 {
		return
	}
	ments, err := c.HashFS.Entries(ctx, c.WorkspaceRoot, candidates)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			slog.WarnContext(ctx, "restat_content: failed to compute local output digests", "err", err)
		}
		return
	}
	for i := range ments {
		if idx, ok := idxByName[ments[i].Name]; ok {
			entries[idx].Entry = &ments[i]
		}
	}
}

// contentCutoff decides for the whole step whether CutoffContent applies to
// the output entries recorded from remote execution or the cache, and returns
// the reason for logging. It applies only if every output except the step's
// own depfile has the same digest as before the step ran (recorded by
// RecordPreOutputs) and not all of them are empty. Empty outputs are typically
// stamps whose mtime is what tells dependents to rerun.
func (c *Cmd) contentCutoff(entries []hashfs.UpdateEntry) (bool, string) {
	pre := make(map[path.Path]hashfs.UpdateEntry, len(c.preOutputEntries))
	for _, ent := range c.preOutputEntries {
		pre[ent.Name] = ent
	}
	n := 0
	allEmpty := true
	for _, ent := range entries {
		// The depfile only feeds this step's own deps, not dependents.
		if c.Depfile != "" && ent.Name == c.Depfile {
			continue
		}
		n++
		pent, ok := pre[ent.Name]
		switch {
		case !ok:
			return false, "no pre entry " + string(ent.Name)
		case ent.IsLocal:
			return false, "local " + string(ent.Name)
		case pent.Entry == nil || ent.Entry == nil || pent.Entry.Data.IsZero() || ent.Entry.Data.IsZero():
			return false, "no digest " + string(ent.Name)
		case pent.Entry.Data.Digest() != ent.Entry.Data.Digest():
			return false, "changed " + string(ent.Name)
		}
		if ent.Entry.Data.Digest().SizeBytes > 0 {
			allEmpty = false
		}
	}
	switch {
	case n == 0:
		return false, "no outputs"
	case allEmpty:
		return false, "all outputs empty"
	}
	return true, "unchanged"
}

// applyContentCutoff marks the entries of a step that contentCutoff cut off as
// unchanged and restores their mtime from before the step ran. UpdatedTime
// stays new so that the step itself is up to date (see mtimecheck).
func (c *Cmd) applyContentCutoff(entries []hashfs.UpdateEntry) {
	pre := make(map[path.Path]hashfs.UpdateEntry, len(c.preOutputEntries))
	for _, ent := range c.preOutputEntries {
		pre[ent.Name] = ent
	}
	for i := range entries {
		if c.Depfile != "" && entries[i].Name == c.Depfile {
			continue
		}
		pent, ok := pre[entries[i].Name]
		if !ok {
			continue
		}
		entries[i].IsChanged = false
		entries[i].ModTime = pent.ModTime
	}
}

// RecordOutputsFromLocal records cmd's outputs from local disk in hashfs.
func (c *Cmd) RecordOutputsFromLocal(ctx context.Context, now time.Time) error {
	if c.PostProc != nil {
		err := c.PostProc(ctx, OutermostPaths(c.AllOutputs()))
		if err != nil {
			return err
		}
	}
	for _, dir := range c.ReconcileOutputdirs {
		c.HashFS.ForgetMissingsInDir(ctx, c.WorkspaceRoot, dir)
	}
	// AllOutputs includes the depfile, which is never in c.outfiles.
	var additionalOutputs []path.Path
	for _, out := range c.AllOutputs() {
		if !c.outfiles[out] {
			additionalOutputs = append(additionalOutputs, out)
		}
	}
	var additionalEntries []hashfs.UpdateEntry
	if len(additionalOutputs) > 0 {
		slices.SortFunc(additionalOutputs, func(a, b path.Path) int {
			if a < b {
				return -1
			}
			if a > b {
				return 1
			}
			return 0
		})
		entries := c.HashFS.RetrieveUpdateEntriesFromLocal(ctx, c.WorkspaceRoot, additionalOutputs)
		c.populateLocalRestatContentEntries(ctx, entries)
		additionalEntries = c.computeOutputEntries(entries, now, nil)
	}
	outs := make([]path.Path, 0, len(c.outfiles))
	for out := range c.outfiles {
		outs = append(outs, out)
	}
	slices.SortFunc(outs, func(a, b path.Path) int {
		if a < b {
			return -1
		}
		if a > b {
			return 1
		}
		return 0
	})
	entries := c.HashFS.RetrieveUpdateEntriesFromLocal(ctx, c.WorkspaceRoot, outs)
	c.populateLocalRestatContentEntries(ctx, entries)
	var diskMtimes map[path.Path]time.Time
	if c.RestatContent && len(c.preOutputEntries) > 0 {
		diskMtimes = make(map[path.Path]time.Time, len(entries))
		for _, ent := range entries {
			diskMtimes[ent.Name] = ent.ModTime
		}
	}
	entries = c.computeOutputEntries(entries, now, c.CmdHash)
	entries = append(entries, additionalEntries...)
	if len(c.OutputDirs) > 0 {
		dirSet := make(map[path.Path]bool, len(c.OutputDirs))
		for _, dir := range c.OutputDirs {
			dirSet[path.New(strings.TrimRight(string(dir), "/"))] = true
		}
		for _, ent := range entries {
			if !dirSet[path.New(strings.TrimRight(string(ent.Name), "/"))] {
				continue
			}
			if ent.Mode&fs.ModeSymlink != 0 {
				return fmt.Errorf("output %q is declared as a directory but the command produced a symlink; a directory output must be a real directory", ent.Name)
			}
			if !ent.Mode.IsDir() {
				return fmt.Errorf("output %q is declared as a directory but the command produced a non-directory", ent.Name)
			}
		}
	}
	err := c.HashFS.Update(ctx, c.WorkspaceRoot, entries)
	if err != nil {
		return fmt.Errorf("failed to update hashfs from local: %w", err)
	}
	c.logRestatOutputs(ctx, entries, now, diskMtimes)
	outputs := make(map[path.Path]hashfs.UpdateEntry)
	for _, ent := range entries {
		outputs[ent.Name] = ent
	}
	for _, ent := range entries {
		if !ent.Mode.IsDir() {
			continue
		}
		// If output is dir, forget non-outputs under dir and retrieve
		// from local disk.
		err := updateLocalOutputDir(ctx, c.HashFS, c.WorkspaceRoot, ent.Name, c.CmdHash, outputs)
		if err != nil {
			return fmt.Errorf("failed to update hashfs from local dir %q: %w", ent.Name, err)
		}
	}
	return nil
}

// logRestatOutputs logs empty-file and local restat_content mtime events after
// HashFS.Update. For local outputs, diskMtimes maps each output to its disk
// mtime before restoration; for remote outputs, diskMtimes is nil and now is
// used as the pre-restoration timestamp.
func (c *Cmd) logRestatOutputs(ctx context.Context, entries []hashfs.UpdateEntry, now time.Time, diskMtimes map[path.Path]time.Time) {
	if len(c.preOutputEntries) == 0 {
		return
	}
	switch {
	case c.RestatContent:
		for _, ent := range entries {
			if ent.IsChanged || !ent.Mode.IsRegular() || ent.Entry == nil || ent.Entry.Data.IsZero() {
				continue
			}
			origMtime := now
			kind := "remote"
			if diskMtimes != nil {
				var ok bool
				origMtime, ok = diskMtimes[ent.Name]
				if !ok {
					continue
				}
				kind = "local"
			}
			if origMtime.Equal(ent.ModTime) {
				continue
			}
			d := ent.Entry.Data.Digest()
			if d.SizeBytes == 0 && (c.Depfile == "" || ent.Name != c.Depfile) {
				slog.WarnContext(ctx, "restat_content: empty output mtime restored",
					"kind", kind,
					"path", string(ent.Name),
					"old_mtime", origMtime,
					"new_mtime", ent.ModTime)
			} else if diskMtimes != nil {
				slog.InfoContext(ctx, "restat_content: local output mtime restored",
					"path", string(ent.Name),
					"digest", d,
					"old_mtime", origMtime,
					"new_mtime", ent.ModTime)
			}
		}
	case c.Restat:
		// Inspect only metadata already collected to avoid extra file hashing.
		pre := make(map[path.Path]hashfs.UpdateEntry, len(c.preOutputEntries))
		for _, ent := range c.preOutputEntries {
			pre[ent.Name] = ent
		}
		for _, ent := range entries {
			if !ent.IsChanged || !ent.Mode.IsRegular() {
				continue
			}
			if c.Depfile != "" && ent.Name == c.Depfile {
				continue
			}
			if entrySize(ent) != 0 {
				continue
			}
			pent, ok := pre[ent.Name]
			if !ok || !pent.Mode.IsRegular() || pent.ModTime.IsZero() || pent.ModTime.Equal(ent.ModTime) {
				continue
			}
			if entrySize(pent) != 0 {
				continue
			}
			slog.InfoContext(ctx, "restat: empty file",
				"path", string(ent.Name),
				"old_mtime", pent.ModTime,
				"new_mtime", ent.ModTime,
				"restat_content", false)
		}
	}
}

func entrySize(ent hashfs.UpdateEntry) int64 {
	if ent.Entry != nil && !ent.Entry.Data.IsZero() {
		return ent.Entry.Data.Digest().SizeBytes
	}
	return ent.Size
}

// ResultFromEntries updates result from entries (collected from workspace).
func ResultFromEntries(ctx context.Context, fn digest.Function, result *rpb.ActionResult, dir string, entries []merkletree.Entry) {
	for _, ent := range entries {
		name, err := filepath.Rel(dir, string(ent.Name))
		if err != nil {
			slog.WarnContext(ctx, "failed to get rel path", "path", string(ent.Name), "err", err)
			continue
		}
		name = filepath.ToSlash(name)
		switch {
		case ent.IsSymlink():
			result.OutputSymlinks = append(result.OutputSymlinks, &rpb.OutputSymlink{
				Path:   name,
				Target: ent.Target,
			})
		case ent.IsDir():
			result.OutputDirectories = append(result.OutputDirectories, &rpb.OutputDirectory{
				Path: name,
				// TODO(b/275448031): calculate tree digest from the entry.
				TreeDigest: fn.Empty().Proto(),
			})
		default:
			result.OutputFiles = append(result.OutputFiles, &rpb.OutputFile{
				Path:         name,
				Digest:       ent.Data.Digest().Proto(),
				IsExecutable: ent.IsExecutable,
			})
		}
	}
}

// ExitError is an error of cmd exit.
type ExitError struct {
	ExitCode int
}

func (e ExitError) Error() string {
	return fmt.Sprintf("exit=%d%s", e.ExitCode, exitCodeExplain(e.ExitCode))
}

// SetOutputResult sets output result.
func (c *Cmd) SetOutputResult(msg string) {
	c.outputResult = msg
}

// OutputResult gets output result.
func (c *Cmd) OutputResult() string {
	return c.outputResult
}

// ExitCode returns cmd exit code, or -1.
func (c *Cmd) ExitCode() int32 {
	if c.actionResult == nil {
		return -1
	}
	return c.actionResult.ExitCode
}
