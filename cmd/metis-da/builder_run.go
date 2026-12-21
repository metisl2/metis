package main

import (
	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/dabuilder"

	"time"

	"github.com/spf13/cobra"
)

func builderRunCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "run", Args: cobra.NoArgs, Short: "Collect from a running local node and serve Prepared batches concurrently"}
	minimum := cmd.Flags().Uint64("min-free-bytes", 0, "pause new records at this free disk watermark")
	db := cmd.Flags().String("archive", "", "exclusive Prepared Archive directory")
	source := cmd.Flags().String("network", "", "approved Genesis network directory")
	node := cmd.Flags().String("node", "", "source node administrative URL")
	route := cmd.Flags().String("route", "", "approved Ethereum deployment and reference CL/EL endpoints")
	addr := cmd.Flags().String("listen", "127.0.0.1:8080", "Prepared API listener")
	duration := cmd.Flags().Duration("duration", time.Minute, "maximum collecting time")
	token := cmd.Flags().String("prover-token-file", "", "bearer token file for private prover input reads")
	cli.RequireFlags(cmd, "archive", "network", "node", "route")
	cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, _ []string) error {
		return dabuilder.RunWorkers(cmd.Context(), *db, *source, *node, *route, *addr, *token, *duration, cmd.OutOrStdout(), dabuilder.Capacity{MinFreeBytes: *minimum}, nil)
	})
	return cmd
}
