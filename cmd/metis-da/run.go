package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/dabuilder"
	"github.com/metisl2/metis/internal/dapublisher"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/prepared"
)

type runConfig struct {
	Node, Archive, Listen, ProverTokenFile string
	MaxCollectDuration                     string
	TargetBatchBlobs                       *int
	MinLastBlobFillPercent                 *float64
	MinFreeBytes                           uint64
	MaxPendingBatches                      int
	Publisher                              struct{ Config, Permission string }
}

func (c runConfig) collectionPolicy() (da.CollectionPolicy, error) {
	if c.MaxCollectDuration == "" {
		return da.CollectionPolicy{}, errors.New("MaxCollectDuration is required")
	}
	wait, err := time.ParseDuration(c.MaxCollectDuration)
	if err != nil {
		return da.CollectionPolicy{}, fmt.Errorf("MaxCollectDuration: %w", err)
	}
	blobs, fill := da.DefaultTargetBatchBlobs, da.DefaultMinLastBlobFillPercent
	if c.TargetBatchBlobs != nil {
		blobs = *c.TargetBatchBlobs
	}
	if c.MinLastBlobFillPercent != nil {
		fill = *c.MinLastBlobFillPercent
	}
	return collectionPolicy(wait, blobs, fill, false)
}

func runCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "run", Short: "Build and publish selected Batches continuously", Args: cobra.NoArgs}
	file := cmd.Flags().String("config", "", "combined Builder and Indexed Publisher configuration")
	cli.RequireFlags(cmd, "config")
	cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, _ []string) error {
		c, e := jsonfile.Strict[runConfig](*file)
		if e != nil {
			return e
		}
		policy, e := c.collectionPolicy()
		if e != nil {
			return e
		}
		if c.MinFreeBytes == 0 || c.MaxPendingBatches <= 0 || c.Listen == "" {
			return errors.New("configure Listen, positive MinFreeBytes and MaxPendingBatches required")
		}
		account, e := jsonfile.Strict[dapublisher.Configuration](c.Publisher.Config)
		if e != nil {
			return e
		}
		if !account.Indexed {
			return errors.New("run requires Indexed account")
		}
		return dabuilder.RunWorkers(cmd.Context(), c.Archive, account.Network, c.Node, account.Route, c.Listen, c.ProverTokenFile, policy, cmd.OutOrStdout(), dabuilder.Capacity{MinFreeBytes: c.MinFreeBytes, MaxPendingBatches: c.MaxPendingBatches}, func(ctx context.Context, live *prepared.Live) error {
			return dapublisher.RunLocal(ctx, account, c.Publisher.Permission, live)
		})
	})
	return cmd
}
