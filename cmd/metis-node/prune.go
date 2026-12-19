package main

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/spf13/cobra"

	"github.com/metisl2/metis/internal/cli"
)

func nodeHistoryCommand() *cobra.Command {
	return cli.Group("history", "Manage retained node history", pruneWitnessesCommand(), pruneSignaturesCommand(), l1HistoryCommand())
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
