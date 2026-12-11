package main

import (
	"github.com/metisl2/metis/internal/cli"

	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/recoveryarchive"
	"github.com/metisl2/metis/node"
)

func releaseInputsCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "release BATCH_ID", Args: cobra.ExactArgs(1), Short: "Close this settlement target's completed witness duty against independently recovered finalized history"}
	db := cmd.Flags().String("archive", "", "exclusive Prepared Archive directory")
	dir := cmd.Flags().String("datadir", "", "closed node data directory")
	source := cmd.Flags().String("network", "", "approved Genesis network directory")
	archives := cmd.Flags().String("recovery-archives", "", "JSON array of two independent signature recovery mounts")
	route := cmd.Flags().String("route", "", "approved settlement route for the completed task")
	window := cmd.Flags().Uint64("history.signatures", da.DefaultSignatureHistory, "minimum local signature retention in consensus heights")
	cli.RequireFlags(cmd, "archive", "datadir", "network", "route", "recovery-archives")
	cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, args []string) error {
		var id common.Hash
		if err := id.UnmarshalText([]byte(args[0])); err != nil {
			return err
		}
		if *db == "" || *dir == "" || *source == "" || *archives == "" || *route == "" {
			return errors.New("archive, datadir, network, archives and route required")
		}
		img, err := genesis.BuildApproved(*source, "contracts/out")
		if err != nil {
			return err
		}
		return releaseInputs(cmd.Context(), img, *dir, *db, *route, *archives, id, *window)
	})
	return cmd
}

func releaseInputs(ctx context.Context, img *genesis.Image, dir, db, route, archives string, id common.Hash, window uint64) (err error) {
	n, err := node.OpenNodeContext(ctx, dir, img)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, n.Close()) }()
	a, err := da.OpenArchive(db, false)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, a.Close()) }()
	return recoveryarchive.ReleasePrepared(ctx, img, n, a, route, archives, id, window)
}

func inputPinCommand(name string, pin bool) *cobra.Command {
	cmd := &cobra.Command{Use: name + " BATCH_ID OWNER", Args: cobra.ExactArgs(2), Short: "Update an independent witness duty in the closed Prepared Archive"}
	db := cmd.Flags().String("archive", "", "exclusive Prepared Archive directory")
	cli.RequireFlags(cmd, "archive")
	cmd.RunE = func(_ *cobra.Command, args []string) (err error) {
		var batch, owner common.Hash
		if err := batch.UnmarshalText([]byte(args[0])); err != nil {
			return err
		}
		if err := owner.UnmarshalText([]byte(args[1])); err != nil {
			return err
		}
		a, err := da.OpenArchive(*db, false)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, a.Close()) }()
		return a.SetPreparedWitnessPin(batch, owner, pin)
	}
	return cmd
}
