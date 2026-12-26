package main

import (
	"encoding/json"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/replay"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
)

func safeReplayCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "safe", Args: cobra.NoArgs, Short: "Verify unsigned DA in a temporary common Ethereum Safe view"}
	cmd.Long = "Verify unsigned DA against a common Safe view from two independent online Ethereum references. Replay uses and discards temporary state and outputs the provisional head."
	f := cmd.Flags()
	network := f.String("network", "", "approved Genesis network directory")
	route := f.String("route", "", "approved L1Settlement route")
	references := f.String("l1-references", "", "two independent L1 CL/EL references")
	history := f.String("history", "", "directory containing any required H.history.json witnesses")
	config := f.String("archive-config", "", "JSON object configuring the S3 DA archive")
	through := f.Uint64("through", 0, "target Accepted consensus height")
	var id common.Hash
	f.TextVar(&id, "accepted-id", common.Hash{}, "target AcceptedID")
	for _, name := range []string{"network", "route", "l1-references", "history", "through", "accepted-id"} {
		_ = cmd.MarkFlagRequired(name)
	}
	cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, _ []string) error {
		if *network == "" || *route == "" || *references == "" || *history == "" {
			return errors.New("nonempty --network, --route, --l1-references and --history are required")
		}
		if *through == 0 {
			return errors.New("--through must be a positive consensus height")
		}
		ctx := cmd.Context()
		image, err := genesis.BuildApproved(*network, "contracts/out")
		if err != nil {
			return err
		}
		primary, independent, err := l1source.ReadReferences(*references)
		if err != nil {
			return err
		}
		sources := replay.BlobSources{Beacon: []l1source.Reference{primary, independent}}
		if *config != "" {
			sources.Archive, err = dastore.Open(ctx, *config)
			if err != nil {
				return err
			}
		}
		var head protocol.Head
		view, err := l1sync.WithSafePublications(ctx, image, *route, *references, *through, id, func(batches []publication.Settlement) error {
			head, err = replay.Safe(ctx, image, *history, batches, sources)
			return err
		})
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
			SafeView         common.Hash
			TargetAcceptedID common.Hash
			ProvisionalHead  protocol.Head
		}{view, id, head})
	})
	return cmd
}
