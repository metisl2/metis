package main

import (
	"errors"
	"time"

	"github.com/spf13/cobra"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/dabuilder"
)

func collectionPolicy(maxCollectDuration time.Duration, blobs int, fill float64, allowOmitted bool) (da.CollectionPolicy, error) {
	if maxCollectDuration < 0 || maxCollectDuration == 0 && !allowOmitted {
		return da.CollectionPolicy{}, errors.New("MaxCollectDuration must be positive")
	}
	target, err := da.NewBatchTarget(blobs, fill)
	if err != nil {
		return da.CollectionPolicy{}, err
	}
	return da.CollectionPolicy{MaxWait: maxCollectDuration, BatchTarget: target}, nil
}

func collectionFlags(cmd *cobra.Command, offline bool) func() (da.CollectionPolicy, error) {
	f := cmd.Flags()
	usage := "required positive limit on the oldest accepted Record's wait for sealing"
	if offline {
		usage = "optional positive wait limit for a closed range (otherwise collect through the requested height)"
	}
	wait := f.Duration("max-collect-duration", 0, usage)
	blobs := f.Int("target-batch-blobs", da.DefaultTargetBatchBlobs, "minimum occupied Blobs for a size-based Batch cut")
	fill := f.Float64("min-last-blob-fill-percent", da.DefaultMinLastBlobFillPercent, "minimum fill of the last Blob for a size-based Batch cut (0–100)")
	return func() (da.CollectionPolicy, error) {
		return collectionPolicy(*wait, *blobs, *fill, offline && !f.Changed("max-collect-duration"))
	}
}

func builderRunCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "run", Args: cobra.NoArgs, Short: "Collect from a running local node and serve Prepared batches concurrently"}
	minimum := cmd.Flags().Uint64("min-free-bytes", 0, "pause new records at this free disk watermark")
	db := cmd.Flags().String("archive", "", "exclusive Prepared Archive directory")
	source := cmd.Flags().String("network", "", "approved Genesis network directory")
	node := cmd.Flags().String("node", "", "source node administrative URL")
	route := cmd.Flags().String("route", "", "approved Ethereum deployment and reference CL/EL endpoints")
	addr := cmd.Flags().String("listen", "127.0.0.1:8080", "Prepared API listener")
	collection := collectionFlags(cmd, false)
	token := cmd.Flags().String("prover-token-file", "", "bearer token file for private prover input reads")
	cli.RequireFlags(cmd, "archive", "network", "node", "route", "max-collect-duration")
	cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, _ []string) error {
		policy, err := collection()
		if err != nil {
			return err
		}
		return dabuilder.RunWorkers(cmd.Context(), *db, *source, *node, *route, *addr, *token, policy, cmd.OutOrStdout(), dabuilder.Capacity{MinFreeBytes: *minimum}, nil)
	})
	return cmd
}
