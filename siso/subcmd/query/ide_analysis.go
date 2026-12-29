// Copyright 2024 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package query

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/subcommands"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/build/ninjabuild"
	"go.chromium.org/build/siso/hashfs"
	fspb "go.chromium.org/build/siso/hashfs/proto"
	sisopath "go.chromium.org/build/siso/path"
	"go.chromium.org/build/siso/scandeps"
	pb "go.chromium.org/build/siso/toolsupport/ciderutil/proto"
	"go.chromium.org/build/siso/toolsupport/gccutil"
	"go.chromium.org/build/siso/toolsupport/makeutil"
	"go.chromium.org/build/siso/toolsupport/ninjautil"
	"go.chromium.org/build/siso/toolsupport/shutil"
	"go.chromium.org/build/siso/ui"
)

// go/reqs-for-peep

type ideAnalysisCommand struct {
	outDir   ninjabuild.DirFlag
	stateDir string
	fname    string
	fsopt    *hashfs.Option
	format   string
	output   string
}

const ideAnalysisUsage = `query ninja build graph for Cider-G.

 $ siso query ideanalysis -C <dir> [--format <format>] [--output <output>] [targets...]

format: proto, prototext or json
output: pathname. "" or "-" is stdout.
`

func (*ideAnalysisCommand) Name() string {
	return "ideanalysis"
}

func (*ideAnalysisCommand) Synopsis() string {
	return "query ninja build graph for Cider-G"
}

func (*ideAnalysisCommand) Usage() string {
	return ideAnalysisUsage
}
func (c *ideAnalysisCommand) SetFlags(flagSet *flag.FlagSet) {
	c.outDir.RegisterFlags(flagSet)
	flagSet.StringVar(&c.stateDir, "state_dir", ".", "state directory (relative to -C)")
	flagSet.StringVar(&c.fname, "f", "build.ninja", "input build filename (relative to -C)")
	c.fsopt = new(hashfs.Option)
	c.fsopt.StateFile = ".siso_fs_state"
	c.fsopt.RegisterFlags(flagSet)
	flagSet.StringVar(&c.format, "format", "proto", `output format. "proto", "prototext" or "json"`)
	flagSet.StringVar(&c.output, "output", "", `output path. "" or "-" is stdout`)
}

func (c *ideAnalysisCommand) Execute(ctx context.Context, flagSet *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	err := c.run(ctx, flagSet.Args())
	if err != nil {
		switch {
		case errors.Is(err, flag.ErrHelp):
			fmt.Fprintf(os.Stderr, "%v\n%s\n", err, ideAnalysisUsage)
			return subcommands.ExitUsageError
		default:
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return subcommands.ExitFailure
		}
	}
	return subcommands.ExitSuccess
}

func (c *ideAnalysisCommand) run(ctx context.Context, args []string) error {
	started := time.Now()
	switch c.format {
	case "proto", "prototext", "json":
	default:
		return fmt.Errorf(`unknown format %q: "proto", "prototext" or "json": %w`, c.format, flag.ErrHelp)
	}

	// TODO: use ninja's initWorkdirs?
	if c.fsopt.StateFile != "" {
		c.fsopt.StateFile = filepath.Join(c.stateDir, c.fsopt.StateFile)
	}
	_, workspaceRoot, dir, err := ninjabuild.InitDir(ctx, c.outDir)
	if err != nil {
		return err
	}
	analysis, err := c.analyze(ctx, build.NewPath(workspaceRoot, dir), args)
	if err != nil {
		analysis.Error = &pb.AnalysisError{
			ErrorMessage: err.Error(),
		}
	}
	var buf []byte
	switch c.format {
	case "proto":
		buf, err = proto.Marshal(analysis)
	case "prototext":
		buf, err = prototext.MarshalOptions{
			Multiline: true,
			Indent:    " ",
		}.Marshal(analysis)
	case "json":
		buf, err = json.MarshalIndent(analysis, "", " ")
	}
	if err != nil {
		return err
	}
	output := c.output
	switch c.output {
	case "", "-":
		output = "/dev/stdout"
		_, err = os.Stdout.Write(buf)
	default:
		err = os.WriteFile(output, buf, 0644)
	}
	fmt.Fprintf(os.Stderr, "siso query ideanalysis to %s in %s: %v\n", output, ui.FormatDuration(time.Since(started)), err)
	return err
}

func (c *ideAnalysisCommand) analyze(ctx context.Context, buildPath *build.Path, args []string) (*pb.IdeAnalysis, error) {
	analysis := &pb.IdeAnalysis{
		BuildOutDir: buildPath.BaseDir,
		WorkingDir:  buildPath.BaseDir,
	}
	if len(args) == 0 {
		return analysis, errors.New("no target given")
	}
	analyzer := &ideAnalyzer{
		path: buildPath,
	}
	defer analyzer.Close(ctx)
	hashFS, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		return analysis, err
	}
	analyzer.hashFS = hashFS

	eg, gctx := errgroup.WithContext(ctx)
	eg.Go(func() (finalErr error) {
		started := time.Now()
		defer func() {
			slog.InfoContext(gctx, "load hashfs", "duration", time.Since(started), "err", finalErr)
		}()
		fsstate, err := hashfs.Load(gctx, hashfs.Option{StateFile: c.fsopt.StateFile})
		if err != nil {
			return err
		}
		// Interpret the state under the digest function it was recorded with,
		// so states from non-sha256 builds are not discarded as mismatched.
		fn, err := hashfs.StateDigestFunction(fsstate)
		if err != nil {
			return err
		}
		// hashFS.SetState ?
		analyzer.fsm = hashfs.StateMap(fn, fsstate)
		fmt.Fprintf(os.Stderr, "load hashfs state in %s\n", ui.FormatDuration(time.Since(started)))
		return nil
	})

	eg.Go(func() error {
		started := time.Now()
		analyzer.state = ninjautil.NewState()
		p := ninjautil.NewManifestParser(analyzer.state)
		err := p.Load(gctx, c.fname)
		slog.InfoContext(gctx, "load ninja build", "duration", time.Since(started), "err", err)
		fmt.Fprintf(os.Stderr, "load ninja build in %s\n", ui.FormatDuration(time.Since(started)))
		return err
	})
	err = eg.Wait()
	if err != nil {
		return analysis, err
	}
	analyzer.scanDeps = scandeps.New(ctx, hashFS, scandeps.Options{})
	buildableUnits := make(map[string]*pb.BuildableUnit)
	for _, arg := range args {
		result, bus := analyzer.analyzeTarget(ctx, arg)
		analysis.Results = append(analysis.Results, result)
		maps.Copy(buildableUnits, bus)
	}
	var buIDs []string
	for k := range buildableUnits {
		buIDs = append(buIDs, k)
	}
	sort.Strings(buIDs)
	for _, id := range buIDs {
		analysis.Units = append(analysis.Units, buildableUnits[id])
	}
	return analysis, nil
}

type ideAnalyzer struct {
	path     *build.Path
	hashFS   *hashfs.HashFS
	fsm      map[string]*fspb.Entry
	state    *ninjautil.State
	scanDeps *scandeps.ScanDeps
}

func (a *ideAnalyzer) Close(ctx context.Context) {
	slog.InfoContext(ctx, "close ideAnalyzer")
	err := a.hashFS.Close(ctx)
	if err != nil {
		slog.WarnContext(ctx, "close hashFS", "err", err)
	}
}

func (a *ideAnalyzer) analyzeTarget(ctx context.Context, target string) (*pb.AnalysisResult, map[string]*pb.BuildableUnit) {
	result := &pb.AnalysisResult{}
	if before, ok := strings.CutSuffix(target, "^"); ok {
		result.SourceFilePath = before
	}
	nodes, err := a.targetForCPP(ctx, target)
	if err != nil {
		result.Status = &pb.AnalysisResult_Status{
			Code:          pb.AnalysisResult_Status_CODE_NOT_FOUND,
			StatusMessage: new(err.Error()),
		}
		return result, nil
	}
	if len(nodes) == 0 {
		result.Status = &pb.AnalysisResult_Status{
			Code:          pb.AnalysisResult_Status_CODE_NOT_FOUND,
			StatusMessage: new(fmt.Sprintf("missing target=%q", target)),
		}
		return result, nil
	}
	node := nodes[0] // first node by default.
	var nodeEnt *fspb.Entry
	switch filepath.Ext(result.SourceFilePath) {
	case ".c", ".cc", ".cxx", ".cpp", ".m", ".mm", ".S", ".h", ".hxx", ".hpp", ".inc":
		// prefer *.o or *.obj
		node = selectNodeByExt(nodes, ".o", ".obj")
	case ".java":
		// prefer *.jar or *.srcjar
		node = selectNodeByExt(nodes, ".jar", ".srcjar")

		// need to check build succeeded for .java
		// for cxx, we don't compile *.o with
		// `SISO_EXPERIMENTS=prepare-header-only`, so *.o may not exist.
		var ok bool
		nodeEnt, ok = a.fsm[filepath.ToSlash(a.path.AbsFromRelative(node.Path()))]
		if !ok {
			result.Status = &pb.AnalysisResult_Status{
				Code:          pb.AnalysisResult_Status_CODE_BUILD_FAILED,
				StatusMessage: new(fmt.Sprintf("file not found: %q", node.Path())),
			}
			return result, nil
		}
	}

	inEdge, ok := node.InEdge()
	if !ok {
		result.Status = &pb.AnalysisResult_Status{
			Code:          pb.AnalysisResult_Status_CODE_NOT_FOUND,
			StatusMessage: new(fmt.Sprintf("no input edge for %s", node.Path())),
		}
		return result, nil
	}
	if len(inEdge.Inputs()) == 0 {
		result.Status = &pb.AnalysisResult_Status{
			Code:          pb.AnalysisResult_Status_CODE_NOT_FOUND,
			StatusMessage: new(fmt.Sprintf("no inputs for %s", node.Path())),
		}
		return result, nil
	}
	for _, input := range inEdge.Inputs() {
		e, ok := input.InEdge()
		if ok && e.IsPhony() {
			// TODO: check phony's inputs?
			continue
		}
		ent, ok := a.fsm[filepath.ToSlash(a.path.AbsFromRelative(input.Path()))]
		if !ok {
			result.Status = &pb.AnalysisResult_Status{
				Code:          pb.AnalysisResult_Status_CODE_BUILD_FAILED,
				StatusMessage: new(fmt.Sprintf("input of %q not found: %q", node.Path(), input.Path())),
			}
			return result, nil
		}
		if nodeEnt != nil && nodeEnt.GetUpdatedTime() < ent.GetId().GetModTime() {
			result.Status = &pb.AnalysisResult_Status{
				Code:          pb.AnalysisResult_Status_CODE_BUILD_FAILED,
				StatusMessage: new(fmt.Sprintf("target is not up-to-date: %q(%d) is older than %q(%d)", node.Path(), nodeEnt.GetUpdatedTime(), input.Path(), ent.GetId().GetModTime())),
			}
			return result, nil
		}
	}
	if result.SourceFilePath == "" {
		result.SourceFilePath = inEdge.Inputs()[0].Path()
	}

	switch filepath.Ext(result.SourceFilePath) {
	case ".c", ".cc", ".cxx", ".cpp", ".m", ".mm", ".S", ".h", ".hxx", ".hpp", ".inc":
		return a.analyzeCPP(ctx, inEdge, result)
	case ".java":
		return a.analyzeJava(ctx, inEdge, result)
	default:
		slog.InfoContext(ctx, "analyze unknown source", "path", result.SourceFilePath)
	}
	// TODO: what should we return?
	return result, nil
}

func (a *ideAnalyzer) targetForCPP(ctx context.Context, target string) ([]*ninjautil.Node, error) {
	nodes, err := a.state.Targets([]string{target})
	if err == nil {
		return nodes, nil
	}

	// err != nil
	switch filepath.Ext(target) {
	case ".h^", ".hxx^", ".hpp^", ".inc^":
		hname := strings.TrimSuffix(target, "^")
		_, serr := os.Stat(hname)
		if serr != nil {
			slog.WarnContext(ctx, "file does not exist", "path", hname, "err", serr)
			return nil, err
		}
		// fallback to any *.cc file in the directory.
		// language service need to know include directories and
		// flags that affects compiler's behavior, but doesn't care
		// *.cc includes given header.
		slog.InfoContext(ctx, "fallback: target not found", "target", target, "err", err)
		dirname := filepath.Dir(target)
		dirents, derr := os.ReadDir(dirname)
		if derr != nil {
			slog.WarnContext(ctx, "readdir failed", "dir", dirname, "err", derr)
			return nil, err
		}
		files := make(map[string]*ninjautil.Node)
		for _, dirent := range dirents {
			fname := dirent.Name()
			switch filepath.Ext(fname) {
			case ".c", ".cc", "cxx", ".cpp", ".m", ".mm", ".S":
				fpath := filepath.ToSlash(filepath.Join(dirname, fname))
				nodes, err := a.state.Targets([]string{fpath + "^"})
				if err != nil {
					continue
				}
				files[fpath] = nodes[0]
				slog.InfoContext(ctx, "fallback candidate", "path", fpath)
			}
		}
		if len(files) == 0 {
			return nil, fmt.Errorf("no candidate in %s: %w", dirname, err)
		}
		var filenames []string
		for fname := range files {
			filenames = append(filenames, fname)
		}
		sort.Strings(filenames)
		fmt.Fprintf(os.Stderr, "target %q not found: fallback to %q\n", target, filenames[0]+"^")
		return []*ninjautil.Node{files[filenames[0]]}, nil
	}
	return nil, err
}

func selectNodeByExt(nodes []*ninjautil.Node, exts ...string) *ninjautil.Node {
	for _, n := range nodes {
		if slices.Contains(exts, filepath.Ext(n.Path())) {
			return n
		}
	}
	return nodes[0]
}

func (a *ideAnalyzer) analyzeCPP(ctx context.Context, edge *ninjautil.Edge, result *pb.AnalysisResult) (*pb.AnalysisResult, map[string]*pb.BuildableUnit) {
	slog.InfoContext(ctx, "analyze cpp", "path", result.SourceFilePath)
	deps := map[string]*pb.BuildableUnit{}

	// get command line from edge
	command := edge.Binding("command")
	cmdArgs, err := shutil.Split(command)
	if err != nil {
		result.Status = &pb.AnalysisResult_Status{
			Code:          pb.AnalysisResult_Status_CODE_BUILD_FAILED,
			StatusMessage: new(fmt.Sprintf("failed to parse command=%q: %v", command, err)),
		}
		return result, nil
	}
	// scandeps
	params, err := gccutil.ExtractScanDepsParams(ctx, cmdArgs, nil, a.hashFS.FileSystem(ctx, a.path.AbsBase()))
	if err != nil {
		result.Status = &pb.AnalysisResult_Status{
			Code:          pb.AnalysisResult_Status_CODE_BUILD_FAILED,
			StatusMessage: new(fmt.Sprintf("failed to extract scandeps params for %q: %v", cmdArgs, err)),
		}
		return result, nil
	}
	canonicalizeAll := func(ss []string) []sisopath.Path {
		ps := make([]sisopath.Path, len(ss))
		for i, s := range ss {
			ps[i] = sisopath.New(a.path.MaybeFromRelative(ctx, s))
		}
		return ps
	}
	for i := range params.Files {
		params.Files[i] = a.path.MaybeFromRelative(ctx, params.Files[i])
	}
	req := scandeps.Request{
		Defines:    params.Defines,
		Sources:    canonicalizeAll(params.Sources),
		Includes:   sisopath.Paths(params.Includes),
		Dirs:       canonicalizeAll(params.Dirs),
		QuoteDirs:  canonicalizeAll(params.QuoteDirs),
		Frameworks: canonicalizeAll(params.Frameworks),
		Sysroots:   canonicalizeAll(params.Sysroots),
	}
	started := time.Now()
	if reqJSON, jerr := json.Marshal(req); jerr == nil {
		slog.InfoContext(ctx, "scandeps", "req", string(reqJSON))
	} else {
		slog.InfoContext(ctx, "scandeps", "req", fmt.Sprintf("%+v", req))
	}
	incs, err := a.scanDeps.Scan(ctx, a.path.WorkspaceRoot, req)
	if err != nil {
		result.Status = &pb.AnalysisResult_Status{
			Code:          pb.AnalysisResult_Status_CODE_BUILD_FAILED,
			StatusMessage: new(fmt.Sprintf("failed to scandeps %#v: %v", req, err)),
		}
		return result, nil
	}
	slog.InfoContext(ctx, "scandeps results", "includes", incs)
	fmt.Fprintf(os.Stderr, "%s scandeps in %s\n", result.SourceFilePath, ui.FormatDuration(time.Since(started)))
	started = time.Now()

	for _, inc := range incs {
		incTarget := a.path.MaybeToRelative(ctx, string(inc))
		node, ok := a.state.LookupNodeByPath(incTarget)
		if !ok {
			slog.InfoContext(ctx, "not in build graph", "path", incTarget)
			continue
		}
		inEdge, ok := node.InEdge()
		if !ok {
			slog.InfoContext(ctx, "not generated file", "path", incTarget)
			continue
		}
		// for each generated files
		var generatedFiles []*pb.GeneratedFile
		for _, out := range inEdge.Outputs() {
			path := out.Path()
			buf, err := a.hashFS.ReadFile(ctx, a.path.WorkspaceRoot, sisopath.New(a.path.MaybeFromRelative(ctx, path)))
			if err != nil {
				slog.InfoContext(ctx, "generated file does not exist", "path", path, "err", err)
				continue
			}
			generatedFiles = append(generatedFiles, &pb.GeneratedFile{
				Path:     path,
				Contents: buf,
			})
		}
		// add buildable unit for the inEdge
		bu := a.buildableUnit(ctx, inEdge, pb.Language_LANGUAGE_UNSPECIFIED, edgeCmdArgs(inEdge), generatedFiles, nil)
		deps[bu.Id] = bu
	}
	depIDs := make([]string, 0, len(deps))
	for k := range deps {
		depIDs = append(depIDs, k)
	}
	sort.Strings(depIDs)
	buildableUnit := a.buildableUnit(ctx, edge, pb.Language_LANGUAGE_CPP, cmdArgs, nil, depIDs)
	result.UnitId = buildableUnit.Id
	result.Invalidation = a.invalidation(ctx)

	deps[buildableUnit.Id] = buildableUnit
	result.Status = &pb.AnalysisResult_Status{
		Code: pb.AnalysisResult_Status_CODE_OK,
	}
	fmt.Fprintf(os.Stderr, "%s analysis result in %s\n", result.SourceFilePath, ui.FormatDuration(time.Since(started)))
	return result, deps
}

func edgeCmdArgs(edge *ninjautil.Edge) []string {
	command := edge.Binding("command")
	cmdArgs, err := shutil.Split(command)
	if err != nil {
		cmdArgs = []string{"/bin/sh", "-c", command}
	}
	return cmdArgs
}

func (a *ideAnalyzer) buildableUnit(ctx context.Context, edge *ninjautil.Edge, language pb.Language, cmdArgs []string, outputs []*pb.GeneratedFile, depIDs []string) *pb.BuildableUnit {
	outPath := edge.Outputs()[0].Path()
	slog.InfoContext(ctx, "buildableUnit", "path", outPath, "lang", language)

	seen := make(map[string]bool)
	var sourceFiles []string
	for _, in := range edge.Inputs() {
		if seen[in.Path()] {
			continue
		}
		seen[in.Path()] = true
		_, ok := in.InEdge()
		if ok {
			slog.InfoContext(ctx, "generated source file", "path", in.Path())
			continue
		}
		switch language {
		case pb.Language_LANGUAGE_JAVA:
			switch filepath.Ext(in.Path()) {
			case ".java", ".class":
			case ".jar":
				// precomputed jar files are represented
				// as a buildable unit to reduce the size
				// of computed index b/392977625
				continue
			default:
				slog.InfoContext(ctx, "ignore non java source", "path", in.Path())
				continue
			}
		}
		sourceFiles = append(sourceFiles, in.Path())
	}

	return &pb.BuildableUnit{
		Id:                outPath,
		Language:          language,
		SourceFilePaths:   sourceFiles,
		CompilerArguments: cmdArgs,
		GeneratedFiles:    outputs,
		DependencyIds:     depIDs,
	}
}

func (a *ideAnalyzer) invalidation(ctx context.Context) *pb.Invalidation {
	inv := &pb.Invalidation{
		Wildcards: []*pb.Invalidation_Wildcard{
			{
				Suffix:         new(".gn"),
				CanCrossFolder: new(true),
			},
			{
				Suffix:         new(".gni"),
				CanCrossFolder: new(true),
			},
		},
	}
	buf, err := a.hashFS.ReadFile(ctx, a.path.WorkspaceRoot, sisopath.New(a.path.MaybeFromRelative(ctx, "build.ninja.d")))
	if err != nil {
		slog.WarnContext(ctx, "failed to read build.ninja.d", "err", err)
		return inv
	}
	bdeps, err := makeutil.ParseDeps(ctx, buf)
	if err != nil {
		slog.WarnContext(ctx, "failed to parse build.ninja.d", "err", err)
		return inv
	}
	for _, d := range bdeps {
		switch filepath.Ext(d) {
		case ".gn", ".gni":
			continue
		}
		// ignore generated files?
		// e.g. *.build_metadata, *.typemap_config etc
		if filepath.IsLocal(d) {
			continue
		}
		inv.FilePaths = append(inv.FilePaths, filepath.ToSlash(a.path.MaybeFromRelative(ctx, d)))
	}
	return inv
}
