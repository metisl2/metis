// metis-l1-fixture captures authenticated source history for development.
package main

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"time"

	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/l1source"
)

type historyOptions struct {
	source, archive, references, export string
	count                               int
	seed                                bool
	interval                            time.Duration
}

func runHistory(ctx context.Context, out io.Writer, o historyOptions) (err error) {
	if o.archive == "" || o.interval <= 0 {
		return errors.New("archive and positive poll interval required")
	}
	if o.count <= 0 {
		return errors.New("test capture requires a positive --count")
	}
	auth, err := jsonfile.Read[l1source.Authority](filepath.Join(o.source, "authority.json"))
	if err != nil {
		return err
	}
	db, err := pebble.New(o.archive, 16, 16, "", false)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	archive := l1source.NewArchive(db, auth)
	if o.seed {
		_, initialized, err := archive.Tip()
		if err != nil {
			return err
		}
		if !initialized {
			if err := l1sync.ImportHistory(ctx, archive, o.source, true, nil); err != nil {
				return err
			}
		}
	}
	if err := collect(ctx, o, archive); err != nil {
		return err
	}
	return l1sync.ExportHistory(ctx, out, archive, auth, o.export, o.count)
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

func captureCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "metis-l1-fixture", Short: "Capture authenticated L1 history for development fixtures", Args: cobra.NoArgs}
	flags := cmd.Flags()
	var o historyOptions
	flags.StringVar(&o.source, "network", "spec/genesis", "directory containing trusted Ethereum authority")
	flags.StringVar(&o.references, "l1-references", "build/l1/sources.json", "independent CL/EL pairs")
	flags.StringVar(&o.archive, "l1-history-dir", "", "Pebble directory (node must be stopped to open its CL store)")
	flags.IntVar(&o.count, "count", 0, "minimum archived intervals to verify or export (required for test capture)")

	flags.BoolVar(&o.seed, "seed-source-anchor", false, "start a test capture or offline import at source/evidence.json")

	flags.StringVar(&o.export, "output", "", "export verified history and its starting evidence to a new directory")

	flags.DurationVar(&o.interval, "interval", 3*time.Second, "poll interval")
	cli.RequireFlags(cmd, "l1-history-dir", "count")

	cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, _ []string) error { return runHistory(cmd.Context(), cmd.OutOrStdout(), o) })
	return cmd
}

func main() { cli.Execute(captureCommand()) }
