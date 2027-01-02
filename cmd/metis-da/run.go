package main

import (
	"context"
	"encoding/json"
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
	MaxCollectDuration                     json.RawMessage
	TargetBatchBlobs                       json.RawMessage
	MinLastBlobFillPercent                 json.RawMessage
	MinFreeBytes                           uint64
	MaxPendingBatches                      int
	Publisher                              struct{ Config, Permission string }
}

// Only omission selects a default. Decoding directly into a pointer would
// let an explicit null silently disable the collection deadline.
func readCollectionSetting[T string | int | float64](name string, raw json.RawMessage, dst *T) error {
	if raw == nil {
		return nil
	}
	if string(raw) == "null" {
		return fmt.Errorf("%s cannot be null", name)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func (c runConfig) collectionPolicy() (da.CollectionPolicy, error) {
	var wait time.Duration
	if c.MaxCollectDuration != nil {
		var duration string
		if err := readCollectionSetting("MaxCollectDuration", c.MaxCollectDuration, &duration); err != nil {
			return da.CollectionPolicy{}, err
		}
		var err error
		wait, err = time.ParseDuration(duration)
		if err != nil {
			return da.CollectionPolicy{}, fmt.Errorf("MaxCollectDuration: %w", err)
		}
	}
	blobs, fill := da.DefaultTargetBatchBlobs, da.DefaultMinLastBlobFillPercent
	if err := readCollectionSetting("TargetBatchBlobs", c.TargetBatchBlobs, &blobs); err != nil {
		return da.CollectionPolicy{}, err
	}
	if err := readCollectionSetting("MinLastBlobFillPercent", c.MinLastBlobFillPercent, &fill); err != nil {
		return da.CollectionPolicy{}, err
	}
	return collectionPolicy(wait, c.MaxCollectDuration != nil, blobs, fill)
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
