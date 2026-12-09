package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"

	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
)

func daSafeCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "da-safe", Args: cobra.NoArgs, Short: "Verify unsigned DA in a temporary common Ethereum Safe view"}
	f := cmd.Flags()
	network := f.String("network", "", "approved Genesis network directory")
	route := f.String("route", "", "approved L1Settlement route")
	references := f.String("references", "", "two independent L1 CL/EL references")
	history := f.String("history", "", "directory containing any required H.history.json witnesses")
	config := f.String("archive-config", "", "JSON array of S3 DA archives")
	through := f.Uint64("through", 0, "target Accepted consensus height")
	var id common.Hash
	f.TextVar(&id, "accepted-id", common.Hash{}, "target AcceptedID")
	for _, name := range []string{"network", "route", "references", "history", "through", "accepted-id"} {
		_ = cmd.MarkFlagRequired(name)
	}
	cmd.RunE = withReplaySignals(func(cmd *cobra.Command, _ []string) error {
		ctx := cmd.Context()
		image, err := genesis.BuildApproved(*network, "contracts/out")
		if err != nil {
			return err
		}
		primary, independent, err := l1source.ReadReferences(*references)
		if err != nil {
			return err
		}
		sources := replayBlobSources{beacon: []l1source.Reference{primary, independent}}
		if *config != "" {
			sources.archives, err = dastore.Open(ctx, *config)
			if err != nil {
				return err
			}
		}
		var head protocol.Head
		view, err := l1sync.WithSafePublications(ctx, image, *route, *references, *through, id, func(batches []l1sync.BatchPublication) error {
			head, err = replaySafe(ctx, image, *history, batches, sources)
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

func replaySafe(ctx context.Context, image *genesis.Image, history string, batches []l1sync.BatchPublication, sources replayBlobSources) (_ protocol.Head, err error) {
	// There is no destination, replay cursor or node to publish from this view.
	dir, err := os.MkdirTemp("", "metis-safe-replay-*")
	if err != nil {
		return protocol.Head{}, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	stage, err := newReplayWorkspace(ctx, dir, image, false, "")
	if err != nil {
		return protocol.Head{}, err
	}
	defer func() { err = errors.Join(err, stage.close()) }()
	for _, batch := range batches {
		if _, gap := replayBatch(ctx, image, stage.node, history, batch, sources); gap != nil {
			return protocol.Head{}, gap
		}
	}
	return stage.node.Head(), nil
}
