package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/noderun"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

func repairInputCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "repair BATCH_ID", Args: cobra.ExactArgs(1), Short: "Restore an invalid candidate under its original frozen reference"}
	f := cmd.Flags()
	archive := f.String("archive", "", "exclusive Prepared Archive directory")
	height := f.Uint64("height", 0, "consensus height")
	config := f.String("node-config", "", "node configuration with authorized Archives and their seed addresses")
	dir := f.String("datadir", "", "closed node data directory")
	network := f.String("network", "", "approved Genesis directory")
	source := f.String("archive-peer", "", "one authorized native Archive PeerID")
	cli.RequireFlags(cmd, "archive", "height")
	cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, args []string) error {
		var id common.Hash
		if err := id.UnmarshalText([]byte(args[0])); err != nil {
			return err
		}
		if *archive == "" || *height == 0 {
			return errors.New("archive and positive height required")
		}
		fetch := func(ctx context.Context, public protocol.PublicReplay) (_ *protocol.NativeReplay, err error) {
			if *config == "" || *dir == "" || *network == "" || *source == "" {
				return nil, errors.New("published repair requires --network, --datadir, --node-config and --archive-peer")
			}
			image, err := genesis.BuildApproved(*network, "contracts/out")
			if err != nil {
				return nil, err
			}
			if public.Header().NetworkInstanceID != image.NetworkInstanceID() {
				return nil, errors.New("different frozen network")
			}
			n, err := node.OpenNodeContext(ctx, *dir, image)
			if err != nil {
				return nil, err
			}
			defer func() { err = errors.Join(err, n.Close()) }()
			readers, closePeers, err := noderun.OpenArchivePeers(ctx, n, *dir, *config, *source)
			if err != nil {
				return nil, err
			}
			defer func() { err = errors.Join(err, closePeers()) }()
			for _, read := range readers {
				return read(ctx, public)
			}
			return nil, protocol.ErrMissingCandidate
		}
		if err := da.RepairInvalidCandidate(cmd.Context(), *archive, id, *height, fetch); err != nil {
			return err
		}
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "verified %s H%d invalid-candidate\n", id, *height)
		return err
	})
	return cmd
}
