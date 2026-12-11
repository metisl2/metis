package main

import (
	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/dapublisher"

	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/dastore"
)

func publishCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "publish BATCH_ID", Args: cobra.ExactArgs(1), Short: "Publish one frozen Blob position using an authorized Fulu account"}
	cmd.Long = "Publish one frozen Blob position online using an authorized sender, S3 write access for the required archives, and an exclusive sender journal. A new Batch also requires read access to the Prepared API."
	f := cmd.Flags()
	source := f.String("network", "", "approved Genesis network directory")
	url := f.String("prepared", "", "Prepared API URL (required to fetch a new Batch)")
	endpoint := f.String("el", "", "Ethereum execution RPC")
	route := f.String("route", "", "approved Ethereum settlement route")

	keyfile := f.String("key-file", "", "publisher private key file")
	journal := f.String("journal", "", "publisher transaction journal")
	archiveConfig := f.String("archive-config", "", "JSON array of required S3 DA archives")
	cli.RequireFlags(cmd, "route", "archive-config", "network", "key-file", "journal")
	index := f.Uint32("index", 0, "Manifest blob offset")
	cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, args []string) error {
		var id common.Hash
		if err := id.UnmarshalText([]byte(args[0])); err != nil {
			return err
		}
		archives, err := dastore.Open(cmd.Context(), *archiveConfig)
		if err != nil {
			return err
		}
		// The publisher reads the approved network commitments without rebuilding the migrated execution state.
		img, err := genesis.BuildInstalled(*source, "contracts/out")
		if err != nil {
			return err
		}
		return dapublisher.Publish(cmd.Context(), cmd.OutOrStdout(), img, *route, id, *url, *endpoint, *keyfile, *journal, *index, archives)
	})

	return cmd
}
