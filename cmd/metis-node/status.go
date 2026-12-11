package main

import (
	"net/http"

	"github.com/metisl2/metis/internal/cli"

	"github.com/spf13/cobra"
)

func statusCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "status", Short: "Query synchronization and CommonHead through the online Admin API", Args: cobra.NoArgs}
	dir := nodeDirFlag(cmd.Flags())
	cmd.PreRunE = requireNodeDir(dir)
	cli.RequireFlags(cmd, "datadir")
	cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, _ []string) error {
		return admin(cmd.Context(), cmd.OutOrStdout(), *dir, http.MethodGet, "/status")
	})
	return cmd
}
