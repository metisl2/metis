package main

import (
	"encoding/json"

	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/publication"
)

func publicationsCommand(collect bool) *cobra.Command {
	cmd := &cobra.Command{Use: "verify", Short: "Verify archived Publication Evidence against the selected finalized AcceptedID", Args: cobra.NoArgs}
	if collect {
		cmd.Use = "collect"
		cmd.Short = "Read two independent L1 References and store authenticated Publication Evidence"
	}
	f := cmd.Flags()
	network := f.String("network", "", "approved Genesis network directory")
	route := f.String("route", "", "approved L1Settlement route")
	dir := f.String("l1-evidence", "", "publication evidence directory")
	var id common.Hash
	f.TextVar(&id, "accepted-id", common.Hash{}, "target AcceptedID")
	for _, name := range []string{"network", "route", "l1-evidence", "accepted-id"} {
		_ = cmd.MarkFlagRequired(name)
	}
	var run func(*cobra.Command, *genesis.Image) error
	if collect {
		references := f.String("l1-references", "", "two independent L1 CL/EL references")
		registration := f.String("registration", "", "HistoryRegistry checkpoint preimage")
		accepted := f.String("accepted-evidence", "", "Accepted storage and historical execution proof")
		var checkpointID common.Hash
		f.TextVar(&checkpointID, "checkpoint-id", common.Hash{}, "HistoryRegistry checkpoint ID")
		for _, name := range []string{"l1-references", "registration", "accepted-evidence", "checkpoint-id"} {
			_ = cmd.MarkFlagRequired(name)
		}
		run = func(cmd *cobra.Command, image *genesis.Image) error {
			return publication.Collect(cmd.Context(), image, *route, *references, *registration, *accepted, *dir, checkpointID, id)
		}
	} else {
		through := f.Uint64("through", 0, "target Accepted consensus height")
		_ = cmd.MarkFlagRequired("through")
		run = func(cmd *cobra.Command, image *genesis.Image) error {
			batches, err := publication.VerifyFinalized(cmd.Context(), image, *route, *dir, *through, id, publication.ExactEndpoint)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(batches[len(batches)-1])
		}
	}
	cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, _ []string) error {
		image, err := genesis.BuildApproved(*network, "contracts/out")
		if err != nil {
			return err
		}
		return run(cmd, image)
	})
	return cmd
}
