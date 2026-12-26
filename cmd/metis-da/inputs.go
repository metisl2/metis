package main

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/dabuilder"
)

// Export verified range inputs for the development verifier fixture.
func rangeCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "export BATCH_ID [BATCH_ID ...]", Short: "Export verified Range Proof inputs from a closed node and Prepared Archive", Args: cobra.RangeArgs(1, da.MaxSettlementBatches)}
	db := cmd.Flags().String("archive", "", "Prepared Archive directory")
	dir := cmd.Flags().String("datadir", "", "closed node data directory")
	source := cmd.Flags().String("network", "", "approved Genesis network directory")
	route := cmd.Flags().String("route", "", "approved Ethereum settlement route")
	var options dabuilder.ExportOptions
	cmd.Flags().StringVar(&options.Blobs, "blobs", "", "write verified blobs in manifest order")
	cmd.Flags().StringVar(&options.Transitions, "transitions", "", "write one unsigned State replay input per height as JSON lines")
	cmd.Flags().StringVar(&options.L1Evidence, "l1-evidence", "", "verify offline using the finalized publication evidence directory")
	cmd.Flags().TextVar(&options.AcceptedID, "accepted-id", common.Hash{}, "independently selected AcceptedID at the final Batch height")
	cmd.MarkFlagsRequiredTogether("l1-evidence", "accepted-id")
	cli.RequireFlags(cmd, "archive", "datadir", "network", "route")
	cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, args []string) error {
		if *db == "" || *dir == "" || *source == "" || *route == "" {
			return errors.New("nonempty --archive, --datadir, --network and --route are required")
		}
		if cmd.Flags().Changed("l1-evidence") && (options.L1Evidence == "" || options.AcceptedID == (common.Hash{})) {
			return errors.New("offline export requires nonempty --l1-evidence and --accepted-id")
		}
		ids := make([]common.Hash, len(args))
		for i, raw := range args {
			if err := ids[i].UnmarshalText([]byte(raw)); err != nil {
				return err
			}
		}
		return dabuilder.ExportInputs(cmd.Context(), cmd.OutOrStdout(), *db, *dir, *source, *route, options, ids)
	})
	return cmd
}
