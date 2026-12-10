package main

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/spf13/cobra"
)

func pruneCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "prune", Short: "Verify both archives and prune a witness interval", Args: cobra.NoArgs}
	dir := nodeDirFlag(cmd.Flags())
	signatures := cmd.Flags().Bool("signatures", false, "verify independent DA archives and retire the next eligible finalized batch")
	from := cmd.Flags().Uint64("from", 0, "first witness height")
	to := cmd.Flags().Uint64("to", 0, "last witness height")
	cmd.PreRunE = requireNodeDir(dir)
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		if *signatures {
			if cmd.Flags().Changed("from") || cmd.Flags().Changed("to") {
				return errors.New("signature pruning selects complete finalized batches")
			}
			return admin(cmd.Context(), cmd.OutOrStdout(), *dir, http.MethodPost, "/prune-signatures")
		}
		if *from == 0 || *to < *from {
			return errors.New("--from and --to must specify a positive, ordered height interval")
		}
		return admin(cmd.Context(), cmd.OutOrStdout(), *dir, http.MethodPost, fmt.Sprintf("/prune/%d/%d", *from, *to))
	}
	return cmd
}
