package main

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/spf13/cobra"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/replay"
)

func nodeHistoryCommand() *cobra.Command {
	return cli.Group("history", "Manage retained node history", pruneWitnessesCommand(), pruneSignaturesCommand(), restoreSourceCommand(), l1HistoryCommand())
}

func restoreSourceCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "restore-source", Short: "Verify and retain a native UPDATE proof on a closed node", Args: cobra.NoArgs}
	f := cmd.Flags()
	dir := nodeDirFlag(f)
	network := f.String("network", "", "approved Genesis network directory")
	history := f.String("history", "", "directory containing <height>.history.json")
	height := f.Uint64("height", 0, "installed UPDATE consensus height")
	cli.RequireFlags(cmd, "datadir", "network", "history", "height")
	cmd.PreRunE = requireNodeDir(dir)
	cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, _ []string) error {
		if *height == 0 || *network == "" || *history == "" {
			return errors.New("a positive height and nonempty network and history directories are required")
		}
		image, err := genesis.BuildApproved(*network, defaultArtifacts)
		if err != nil {
			return err
		}
		return replay.RestoreSource(cmd.Context(), image, *dir, *history, *height)
	})
	return cmd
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
