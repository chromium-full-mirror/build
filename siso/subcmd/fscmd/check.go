// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package fscmd

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	stdpath "path"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/google/subcommands"
	"golang.org/x/sync/errgroup"

	"go.chromium.org/build/hashigo/digest"

	"go.chromium.org/build/siso/auth/cred"
	"go.chromium.org/build/siso/build/ninjabuild"
	"go.chromium.org/build/siso/hashfs"
	pb "go.chromium.org/build/siso/hashfs/proto"
	"go.chromium.org/build/siso/reapi"
	"go.chromium.org/build/siso/signals"
)

const checkUsage = `check digests in .siso_fs_state against RBE CAS.

 $ siso fs check [-C <dir>] [--fs_state .siso_fs_state] [-project <projectID>] [-reapi_instance <instance>]

It loads .siso_fs_state, checks entries that have a digest set but do not exist
locally against RBE CAS using FindMissingBlobs in batches, keeps entries that
exist in RBE CAS, discards missing entries, and saves .siso_fs_state.
`

func (*checkCommand) Name() string {
	return "check"
}

func (*checkCommand) Synopsis() string {
	return "check digests in .siso_fs_state against RBE CAS"
}

func (*checkCommand) Usage() string {
	return checkUsage
}

type checkCommand struct {
	Flags     *flag.FlagSet
	authOpts  cred.Options
	outDir    ninjabuild.DirFlag
	stateFile string
	projectID string
	reopt     *reapi.Option
}

func (c *checkCommand) SetFlags(flagSet *flag.FlagSet) {
	c.outDir.RegisterFlags(flagSet)
	flagSet.StringVar(&c.stateFile, "fs_state", stateFile, "fs_state filename")
	flagSet.StringVar(&c.projectID, "project", os.Getenv("SISO_PROJECT"), "cloud project ID. can be set by $SISO_PROJECT")
	c.reopt = new(reapi.Option)
	c.reopt.RegisterFlags(flagSet, reapi.Envs("REAPI"))
}

func (c *checkCommand) Execute(ctx context.Context, flagSet *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	c.Flags = flagSet
	err := c.run(ctx)
	if err != nil {
		switch {
		case errors.Is(err, flag.ErrHelp):
			fmt.Fprintf(os.Stderr, "%v\n%s\n", err, checkUsage)
			return subcommands.ExitUsageError
		default:
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return subcommands.ExitFailure
		}
	}
	return subcommands.ExitSuccess
}

func (c *checkCommand) run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer signals.HandleInterrupt(ctx, cancel)()

	if c.Flags != nil && c.Flags.NArg() > 0 {
		return fmt.Errorf("unexpected arguments %v: %w", c.Flags.Args(), flag.ErrHelp)
	}

	c.reopt.UpdateProjectID(c.projectID)
	if err := c.reopt.CheckValid(); err != nil {
		return fmt.Errorf("reapi option is invalid: %w", err)
	}
	clientFn, err := reapi.ParseDigestFunction(c.reopt.DigestFunction)
	if err != nil {
		return fmt.Errorf("reapi digest function is invalid: %w", err)
	}

	startDir, _, _, err := ninjabuild.InitDir(ctx, c.outDir)
	if err != nil {
		return fmt.Errorf("failed to init dir %s: %w", c.outDir.Dir, err)
	}
	defer func() { _ = os.Chdir(startDir) }()

	// Refuse to modify state if an unreconciled journal has entries; hashfs.Save
	// would remove it without reconciling those entries.
	journalFile := c.stateFile + ".journal"
	if hasEntries, err := hasJournalEntries(journalFile); err != nil {
		return fmt.Errorf("failed to inspect %s: %w", journalFile, err)
	} else if hasEntries {
		return fmt.Errorf("%s has unreconciled entries; finish or clean up the previous build before checking", journalFile)
	}

	st, err := hashfs.Load(ctx, hashfs.Option{StateFile: c.stateFile})
	if err != nil {
		return fmt.Errorf("failed to load %s: %w", c.stateFile, err)
	}
	if err := checkStateDigestFunction(st, clientFn); err != nil {
		return err
	}

	started := time.Now()
	candidates, err := findLocalMissingEntries(ctx, st.Entries)
	if err != nil {
		return err
	}
	if len(candidates) == 0 {
		fmt.Printf("checked 0 remote entries in %s (%s)\n", c.stateFile, time.Since(started))
		return nil
	}

	var credential cred.Cred
	if c.reopt.NeedCred() {
		credential, err = cred.New(ctx, c.reopt.ServiceURI(), c.authOpts)
		if err != nil {
			return err
		}
	}
	ctx = reapi.NewContext(ctx, nil)
	client, err := reapi.New(ctx, credential, *c.reopt)
	if err == nil {
		err = client.Init(ctx)
	}
	if err != nil {
		return err
	}
	defer client.Close()

	res, err := discardMissingEntries(ctx, st, candidates, client)
	if err != nil {
		return err
	}
	if res.discardedEntries == 0 {
		fmt.Printf("checked %d entries (%d digests) in %s: all exist in RBE CAS (%s)\n",
			res.checkedEntries, res.checkedDigests, c.stateFile, time.Since(started))
		return nil
	}
	if err := hashfs.Save(ctx, st, hashfs.Option{StateFile: c.stateFile}); err != nil {
		return fmt.Errorf("failed to save %s: %w", c.stateFile, err)
	}
	fmt.Printf("checked %d entries (%d digests) in %s: discarded %d entries (%d files, %d dirs) missing from RBE CAS (%s)\n",
		res.checkedEntries, res.checkedDigests, c.stateFile, res.discardedEntries, res.discardedFiles, res.discardedDirs, time.Since(started))
	return nil
}

// findLocalMissingEntries returns indices of entries in entries whose digest
// is set (with non-zero size) and that do not exist locally on disk.
func findLocalMissingEntries(ctx context.Context, entries []*pb.Entry) ([]int, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	nworkers := min(runtime.GOMAXPROCS(0), len(entries))
	chunkSize := max(1, (len(entries)+nworkers-1)/nworkers)
	numChunks := (len(entries) + chunkSize - 1) / chunkSize
	chunks := make([][]int, numChunks)

	eg, egCtx := errgroup.WithContext(ctx)
	for cidx := range numChunks {
		start := cidx * chunkSize
		end := min(start+chunkSize, len(entries))
		eg.Go(func() error {
			var missing []int
			for i := start; i < end; i++ {
				if i%1000 == 0 {
					select {
					case <-egCtx.Done():
						return context.Cause(egCtx)
					default:
					}
				}
				ent := entries[i]
				d := toDigest(ent.Digest)
				if ent.Local || d.IsZero() || d.SizeBytes <= 0 {
					continue
				}
				fi, err := os.Lstat(filepath.FromSlash(cleanStatePath(ent.Name)))
				if errors.Is(err, fs.ErrNotExist) {
					missing = append(missing, i)
				} else if err != nil {
					slog.WarnContext(egCtx, "failed to lstat", "path", ent.Name, "err", err)
					missing = append(missing, i)
				} else if len(ent.CmdHash) > 0 && time.Unix(0, ent.GetId().GetModTime()).After(fi.ModTime()) {
					// Stale local file:
					// handleAfterLocal removes local and
					// falls back to RBE CAS, so verify
					// its digest too.
					missing = append(missing, i)
				}
			}
			chunks[cidx] = missing
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, err
	}
	total := 0
	for _, c := range chunks {
		total += len(c)
	}
	if total == 0 {
		return nil, nil
	}
	ret := make([]int, 0, total)
	for _, c := range chunks {
		ret = append(ret, c...)
	}
	return ret, nil
}

type missingBlobFinder interface {
	Missing(context.Context, []digest.Digest) ([]digest.Digest, error)
}

type checkResult struct {
	checkedEntries   int
	checkedDigests   int
	discardedFiles   int
	discardedDirs    int
	discardedEntries int
}

const findMissingBatchSize = 2000

// discardMissingEntries checks candidate entries (indices into st.Entries)
// against finder using batched FindMissingBlobs requests. Entries whose
// blobs are missing in CAS (and enclosing generated directory entries with
// a matching CmdHash, or enclosing a missing entry with no CmdHash) are
// discarded from st, and st.BuildTargets is cleared when any entry is
// discarded.
func discardMissingEntries(ctx context.Context, st *pb.State, candidates []int, finder missingBlobFinder) (checkResult, error) {
	if len(candidates) == 0 {
		return checkResult{}, nil
	}

	seen := make(map[digest.Digest]struct{}, len(candidates))
	unique := make([]digest.Digest, 0, len(candidates))
	for _, idx := range candidates {
		d := toDigest(st.Entries[idx].Digest)
		if _, ok := seen[d]; ok {
			continue
		}
		seen[d] = struct{}{}
		unique = append(unique, d)
	}

	res := checkResult{
		checkedEntries: len(candidates),
		checkedDigests: len(unique),
	}

	var mu sync.Mutex
	missingSet := make(map[digest.Digest]struct{})
	eg, egCtx := errgroup.WithContext(ctx)
	eg.SetLimit(min(32, runtime.GOMAXPROCS(0)))
	for batch := range slices.Chunk(unique, findMissingBatchSize) {
		eg.Go(func() error {
			missing, err := finder.Missing(egCtx, batch)
			if err != nil {
				return err
			}
			if len(missing) > 0 {
				mu.Lock()
				for _, d := range missing {
					missingSet[d] = struct{}{}
				}
				mu.Unlock()
			}
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return res, err
	}
	if len(missingSet) == 0 {
		return res, nil
	}

	type dirKey struct {
		dir     string
		cmdHash string
	}
	discard := make([]bool, len(st.Entries))
	var missingParentDirs map[dirKey]struct{}
	for _, idx := range candidates {
		ent := st.Entries[idx]
		d := toDigest(ent.Digest)
		if _, miss := missingSet[d]; !miss {
			continue
		}
		discard[idx] = true
		res.discardedFiles++
		slog.WarnContext(ctx, "not exist in RBE CAS", "path", ent.Name, "digest", d)
		if missingParentDirs == nil {
			missingParentDirs = make(map[dirKey]struct{})
		}
		ch := string(ent.CmdHash)
		for dir := stdpath.Dir(cleanStatePath(ent.Name)); dir != "." && dir != "/" && dir != ""; dir = stdpath.Dir(dir) {
			key := dirKey{dir: dir, cmdHash: ch}
			if _, ok := missingParentDirs[key]; ok {
				break
			}
			missingParentDirs[key] = struct{}{}
		}
	}

	if len(missingParentDirs) > 0 {
		for i, ent := range st.Entries {
			if discard[i] || !isDirEnt(ent) || len(ent.CmdHash) == 0 {
				continue
			}
			dir := cleanStatePath(ent.Name)
			_, matchCmd := missingParentDirs[dirKey{dir: dir, cmdHash: string(ent.CmdHash)}]
			_, matchAny := missingParentDirs[dirKey{dir: dir}]
			if matchCmd || matchAny {
				slog.WarnContext(ctx, "invalidate dir output due to missing blob", "path", ent.Name)
				discard[i] = true
				res.discardedDirs++
			}
		}
	}

	res.discardedEntries = res.discardedFiles + res.discardedDirs
	if res.discardedEntries == 0 {
		return res, nil
	}

	kept := make([]*pb.Entry, 0, len(st.Entries)-res.discardedEntries)
	var discardedNames map[string]struct{}
	if len(st.FileBuildLabels) > 0 {
		discardedNames = make(map[string]struct{}, res.discardedEntries)
	}
	for i, ent := range st.Entries {
		if discard[i] {
			if discardedNames != nil {
				discardedNames[ent.Name] = struct{}{}
			}
			continue
		}
		kept = append(kept, ent)
	}
	st.Entries = kept
	// Clear BuildTargets so -fast_nop does not treat the build as clean
	// after discarding missing outputs.
	st.BuildTargets = nil
	// Drop labels for discarded entries fo FileBuildLabels stays in sync
	// with st.Entries.
	if len(discardedNames) > 0 {
		labels := st.FileBuildLabels[:0]
		for _, l := range st.FileBuildLabels {
			if _, ok := discardedNames[l.Path]; !ok {
				labels = append(labels, l)
			}
		}
		st.FileBuildLabels = labels
	}
	return res, nil
}
