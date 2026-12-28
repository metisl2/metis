package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/spf13/cobra"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/replay"
)

func nodeHistoryCommand() *cobra.Command {
	source := &cobra.Command{Use: "restore-source", Short: "Verify and retain a native UPDATE proof on a closed node"}
	candidate := &cobra.Command{Use: "restore-candidate", Short: "Verify and restore an invalid candidate and witness on a closed node"}
	restoreHistoryFlags(source, "history", "directory containing <height>.history.json", "installed UPDATE consensus height", replay.RestoreSource)
	restoreHistoryFlags(candidate, "records", "directory with <height>.ssz and <height>.witness.rlp", "installed INVALID_PAYLOAD height", replay.RestoreCandidate)
	return cli.Group("history", "Manage retained node history", pruneWitnessesCommand(), pruneSignaturesCommand(), source, candidate, l1HistoryCommand())
}

func restoreHistoryFlags(cmd *cobra.Command, input, directoryHelp, heightHelp string, restore func(context.Context, *genesis.Image, string, string, uint64) error) {
	cmd.Args = cobra.NoArgs
	f := cmd.Flags()
	dir := nodeDirFlag(f)
	network := f.String("network", "", "approved Genesis network directory")
	files := f.String(input, "", directoryHelp)
	height := f.Uint64("height", 0, heightHelp)
	cli.RequireFlags(cmd, "datadir", "network", input, "height")
	cmd.PreRunE = requireNodeDir(dir)
	cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, _ []string) error {
		if *height == 0 || *network == "" || *files == "" {
			return fmt.Errorf("a positive height and nonempty network and %s directories are required", input)
		}
		image, err := genesis.BuildApproved(*network, defaultArtifacts)
		if err != nil {
			return err
		}
		return restore(cmd.Context(), image, *dir, *files, *height)
	})
}

func pruneWitnessesCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "prune-witnesses", Short: "Verify both recovery archives and prune a witness interval through the online Admin API", Args: cobra.NoArgs}
	dir := nodeDirFlag(cmd.Flags())
	from := cmd.Flags().Uint64("from", 0, "first witness height (inclusive)")
	to := cmd.Flags().Uint64("to", 0, "last witness height (inclusive)")
	cmd.PreRunE = requireNodeDir(dir)
	cli.RequireFlags(cmd, "datadir", "from", "to")
	cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, _ []string) error {
		if *from == 0 || *to < *from {
			return errors.New("--from and --to must specify a positive, ordered height interval")
		}
		return admin(cmd.Context(), cmd.OutOrStdout(), *dir, http.MethodPost, fmt.Sprintf("/prune/%d/%d", *from, *to))
	})
	return cmd
}

func pruneSignaturesCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "prune-signatures", Short: "Prune signatures for the next eligible finalized settlement range through the online Admin API", Args: cobra.NoArgs}
	dir := nodeDirFlag(cmd.Flags())
	cmd.PreRunE = requireNodeDir(dir)
	cli.RequireFlags(cmd, "datadir")
	cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, _ []string) error {
		return admin(cmd.Context(), cmd.OutOrStdout(), *dir, http.MethodPost, "/prune-signatures")
	})
	return cmd
}
