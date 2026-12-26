package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"

	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/noderun"
	"github.com/metisl2/metis/internal/replay/settled"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	chainsnapshot "github.com/metisl2/metis/snapshot"
)

func snapshotCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "snapshot", Short: "Transfer a finalized state checkpoint offline", Args: cobra.NoArgs, RunE: cli.RequireSubcommand}
	// Cobra checks required persistent flags before RunE. Diagnose a missing
	// operation first, and leave flag validation to the selected operation.
	cmd.PreRunE = cli.RequireSubcommand
	dir := nodeDirFlag(cmd.PersistentFlags())
	var route, registration, evidence, inventory, history string
	var accepted, registered common.Hash
	var version uint32
	cmd.PersistentFlags().StringVar(&route, "route", "", "locally approved settlement route JSON")
	cmd.PersistentFlags().TextVar(&accepted, "accepted-id", common.Hash{}, "selected finalized AcceptedID")
	cmd.PersistentFlags().TextVar(&registered, "checkpoint-id", common.Hash{}, "independently authenticated registry checkpoint ID")
	cmd.PersistentFlags().Uint32Var(&version, "history-version", 0, "authenticated HistoryRegistry.checkpointVersions[id]")
	for _, name := range []string{"route", "accepted-id", "checkpoint-id", "history-version"} {
		_ = cmd.MarkPersistentFlagRequired(name)
	}
	export := &cobra.Command{Use: "export SNAPSHOT.json", Args: cobra.ExactArgs(1), Short: "Export finalized state from an offline node with the required history"}
	export.Long = "Export finalized state to a file. Specify the closed node directory with --datadir and provide the authenticated checkpoint and Accepted evidence."
	export.Flags().StringVar(&registration, "registration", "", "registered checkpoint preimage JSON")
	export.Flags().StringVar(&evidence, "accepted-evidence", "", "accepted finality opening JSON")
	export.Flags().StringVar(&history, "history", "", "directory of native <height>.history.json proofs for missing Published transitions")
	export.Flags().StringVar(&inventory, "legacy-inventory", "", "write the frozen approval domain and each inherited ERC20 supply at this execution block to a new JSON file")
	cli.RequireFlags(export, "registration", "accepted-evidence")
	imp := &cobra.Command{Use: "import SNAPSHOT.json", Args: cobra.ExactArgs(1), Short: "Install a finalized snapshot into a fresh node"}
	readTrust := func() (chainsnapshot.Trust, error) {
		r, err := jsonfile.Read[checkpoint.AcceptedRoute](route)
		return chainsnapshot.Trust{Route: r, RegisteredID: registered, HistoryVersion: protocol.HistoryVersion(version), AcceptedID: accepted}, err
	}
	export.PreRunE = requireNodeDir(dir)
	export.RunE = cli.WithSignals(func(c *cobra.Command, args []string) error {
		if c.Flags().Changed("history") && history == "" {
			return errors.New("nonempty --history directory required when specified")
		}
		cfg, err := noderun.ReadObserverConfig(*dir)
		if err != nil {
			return err
		}
		trust, err := readTrust()
		if err != nil {
			return err
		}
		image, err := genesis.BuildInstalled(cfg.Network, cfg.Artifacts)
		if err != nil {
			return err
		}
		return exportSnapshot(c.Context(), *dir, args[0], image, trust, registration, evidence, inventory, history)
	})
	readConfig := nodeConfigFlags(imp, dir)
	imp.RunE = func(_ *cobra.Command, args []string) error {
		dir, cfg, err := readConfig()
		if err != nil {
			return err
		}
		trust, err := readTrust()
		if err != nil {
			return err
		}
		s, err := jsonfile.Read[chainsnapshot.Snapshot](args[0])
		if err != nil {
			return err
		}
		observer, err := noderun.PrepareObserver(dir, cfg, true)
		if err != nil {
			return err
		}
		defer func() { _ = observer.Close() }()
		return metisnode.InstallSnapshot(dir, observer.Image, &s, trust)
	}
	cmd.AddCommand(export, imp)
	return cmd
}

func exportSnapshot(ctx context.Context, dir, path string, image *genesis.Image, trust chainsnapshot.Trust, registration, evidence, inventory, history string) error {
	reg, err := jsonfile.Read[checkpoint.Registration](registration)
	if err != nil {
		return err
	}
	proof, err := jsonfile.Read[checkpoint.AcceptedEvidence](evidence)
	if err != nil {
		return err
	}
	n, err := metisnode.OpenNodeContext(ctx, dir, image)
	if err != nil {
		return err
	}
	defer func() { _ = n.Close() }()
	var supplement func(uint64) (*l1source.History, error)
	if history != "" {
		supplement = func(h uint64) (*l1source.History, error) { return settled.ReadHistory(history, h) }
	}
	s, err := n.ExportSnapshot(ctx, trust, reg, proof, supplement)
	if err != nil {
		return err
	}
	if inventory != "" {
		chain := n.History().ExecutionChain()
		header := s.Headers[0]
		db, err := chain.StateAtContext(ctx, header.Root, header.Number)
		if err != nil {
			return err
		}
		rows, err := image.LegacyInventory(chain, header, db)
		if err = errors.Join(err, db.Error()); err != nil {
			return err
		}
		if err = writeSnapshotJSON(inventory, struct {
			ExecutionHash common.Hash
			genesis.LegacyInventory
		}{header.Hash(), rows}); err != nil {
			return err
		}
	}
	if err := writeSnapshotJSON(path, s); err != nil {
		if inventory != "" {
			_ = os.Remove(inventory)
		}
		return err
	}
	return nil
}

func writeSnapshotJSON[T any](path string, value T) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600) // #nosec G304 -- explicit operator-selected export path, created exclusively.
	if err != nil {
		return err
	}
	if err = errors.Join(json.NewEncoder(f).Encode(value), f.Close()); err != nil {
		_ = os.Remove(path)
	}
	return err
}
