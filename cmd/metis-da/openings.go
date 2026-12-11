package main

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/dabuilder"
)

// Export verified range inputs for the development verifier fixture.
func rangeCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "export BATCH_ID", Short: "Export verified Range Proof inputs from a closed node and Prepared Archive", Args: cobra.ExactArgs(1)}
	db := cmd.Flags().String("archive", "", "Prepared Archive directory")
	dir := cmd.Flags().String("datadir", "", "closed node data directory")
	source := cmd.Flags().String("network", "", "approved Genesis network directory")
	route := cmd.Flags().String("route", "", "approved Ethereum settlement route")
	blobFile := cmd.Flags().String("blobs", "", "write verified blobs in manifest order")
	cli.RequireFlags(cmd, "archive", "datadir", "network", "route")
	cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, args []string) error {
		if *db == "" || *dir == "" || *source == "" || *route == "" {
			return errors.New("nonempty --archive, --datadir, --network and --route are required")
		}
		var id common.Hash
		if err := id.UnmarshalText([]byte(args[0])); err != nil {
			return err
		}
		return dabuilder.ExportInputs(cmd.Context(), cmd.OutOrStdout(), *db, *dir, *source, *route, *blobFile, id)
	})
	return cmd
}
