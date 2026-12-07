// L1 history commands manage authenticated source archives and capture test fixtures.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/storage"
)

type historyOptions struct {
	source, archive, references, export string
	repairFrom, offer                   string
	imports                             []string
	count                               int
	verify, seed                        bool
	interval                            time.Duration
}

func runHistory(ctx context.Context, o historyOptions) (err error) {
	if o.archive == "" || o.interval <= 0 || o.count < 0 {
		return errors.New("archive, nonnegative count and positive poll interval required")
	}
	offlineWrite := len(o.imports) != 0 || o.repairFrom != "" || o.offer != ""
	if o.verify && (o.seed || offlineWrite) {
		return errors.New("verify opens the archive read-only")
	}
	capture := !o.verify && !offlineWrite
	if capture && o.count == 0 {
		return errors.New("test capture requires a positive --count")
	}
	auth, err := jsonfile.Read[l1source.Authority](filepath.Join(o.source, "authority.json"))
	if err != nil {
		return err
	}
	if !o.verify {
		if err := os.MkdirAll(o.archive, 0700); err != nil {
			return err
		}
	}
	db, err := pebble.New(o.archive, 16, 16, "", o.verify)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	archive := l1source.NewArchive(db, auth)
	if err := applyOffline(o, archive, auth); err != nil {
		return err
	}
	if capture {
		if err := collect(ctx, o, archive); err != nil {
			return err
		}
	}
	if o.offer != "" && o.export == "" && o.count == 0 && len(o.imports) == 0 && o.repairFrom == "" {
		return nil
	}
	return exportArchive(o, archive, auth)
}

func applyOffline(o historyOptions, archive *l1source.Archive, auth l1source.Authority) error {
	if o.seed {
		_, ok, err := archive.Tip()
		if err != nil {
			return err
		}
		if !ok {
			evidence, err := jsonfile.Read[l1source.Evidence](filepath.Join(o.source, "evidence.json"))
			if err != nil {
				return err
			}
			if err = archive.Seed(evidence, time.Now()); err != nil {
				return err
			}
		}
	}
	for _, path := range o.imports {
		history, err := jsonfile.Read[l1source.History](path)
		if err != nil {
			return err
		}
		if err = archive.Import(history, time.Now()); err != nil {
			return err
		}
	}
	if o.repairFrom != "" {
		if err := repairHistory(o.repairFrom, archive); err != nil {
			return err
		}
	}
	if o.offer != "" {
		return offerHistory(o, archive, auth)
	}
	return nil
}

func repairHistory(dir string, archive *l1source.Archive) error {
	base, err := jsonfile.Read[l1source.Evidence](filepath.Join(dir, "evidence.json"))
	if err != nil {
		return err
	}
	paths, err := filepath.Glob(filepath.Join(dir, "*.history.json"))
	if err != nil {
		return err
	}
	histories := make([]l1source.History, 0, len(paths))
	for _, path := range paths {
		history, err := jsonfile.Read[l1source.History](path)
		if err != nil {
			return err
		}
		histories = append(histories, history)
	}
	return archive.RepairCoverage(base, histories)
}

func offerHistory(o historyOptions, archive *l1source.Archive, auth l1source.Authority) error {
	evidence, err := jsonfile.Read[l1source.Evidence](filepath.Join(o.source, "evidence.json"))
	if err != nil {
		return err
	}
	parent, err := l1source.Authenticate(auth, evidence)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(o.offer)
	if err != nil {
		return err
	}
	if len(raw) > storage.ReplaySourceLimit {
		return l1source.ErrHistoryTooLarge
	}
	identify := func(a l1source.Anchor) (common.Hash, error) { return genesis.AnchorRoot(a, auth) }
	return archive.OfferWitness(parent, raw, identify, time.Now())
}

func exportArchive(o historyOptions, archive *l1source.Archive, auth l1source.Authority) error {
	count := 0
	var output string
	var err error
	if o.export != "" {
		if _, err := os.Stat(o.export); err == nil || !errors.Is(err, os.ErrNotExist) {
			return errors.Join(err, errors.New("export destination must not exist"))
		}
		output, err = os.MkdirTemp(filepath.Dir(o.export), ".l1-export-")
		if err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(output) }()
	}
	tip, err := archive.Visit(func(h l1source.History) error {
		count++
		if output == "" {
			return nil
		}
		raw, err := json.Marshal(h)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(output, fmt.Sprintf("%06d.history.json", count)), raw, 0600)
	})
	if err != nil {
		return err
	}
	if o.count != 0 && count < o.count {
		return errors.New("archive shorter than requested count")
	}
	if output != "" {
		if err := publishExport(output, o.export, archive, auth); err != nil {
			return err
		}
	}
	return json.NewEncoder(os.Stdout).Encode(tip)
}

func publishExport(output, target string, archive *l1source.Archive, auth l1source.Authority) error {
	base, err := archive.Checkpoint()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(base)
	if err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(output, "evidence.json"), raw, 0600); err != nil {
		return err
	}
	config, err := json.Marshal(auth)
	if err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(output, "authority.json"), config, 0600); err != nil {
		return err
	}
	return os.Rename(output, target)
}

func collect(ctx context.Context, o historyOptions, archive *l1source.Archive) error {
	primary, reference, err := l1source.ReadReferences(o.references)
	if err != nil {
		return err
	}
	c := l1source.Collector{Archive: archive, Primary: primary, Independent: reference}
	ticker := time.NewTicker(o.interval)
	defer ticker.Stop()
	for {
		count, err := archive.Count()
		if err != nil || count >= o.count {
			return err
		}
		advanced, err := c.Poll(ctx)
		if err != nil && !errors.Is(err, l1source.ErrReferencePending) {
			return err
		}
		if advanced {
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func historyCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "l1-history", Short: "Manage authenticated L1 history or capture test fixtures", Args: cobra.NoArgs}
	flags := cmd.Flags()
	var o historyOptions
	flags.StringVar(&o.source, "source", "spec/genesis", "directory containing trusted Ethereum authority")
	flags.StringVar(&o.references, "references", "build/l1/sources.json", "independent CL/EL pairs")
	flags.StringVar(&o.archive, "archive", "", "Pebble directory (node must be stopped to open its CL store)")
	flags.IntVar(&o.count, "count", 0, "minimum archived intervals to verify or export (required for test capture)")
	flags.BoolVar(&o.verify, "verify", false, "verify retained history offline")
	flags.BoolVar(&o.seed, "seed-source-anchor", false, "start a test capture or offline import at source/evidence.json")
	flags.StringSliceVar(&o.imports, "import", nil, "ordered History JSON files to import offline")
	flags.StringVar(&o.export, "export", "", "export verified history and its starting evidence to a new directory")
	flags.StringVar(&o.repairFrom, "repair-from", "", "verified export directory covering the pending delayed observation")
	flags.StringVar(&o.offer, "offer", "", "add an exact historical candidate from source/evidence.json")
	flags.DurationVar(&o.interval, "interval", 3*time.Second, "poll interval")

	cmd.RunE = withReplaySignals(func(cmd *cobra.Command, _ []string) error { return runHistory(cmd.Context(), o) })
	cmd.AddCommand(publicationsCommand(true), publicationsCommand(false), checkpointCommand())
	return cmd
}
