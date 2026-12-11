// Principal incidents are shared by all working accounts on a target deployment.
package main

import (
	"github.com/metisl2/metis/internal/executorrun"

	"github.com/spf13/cobra"

	"github.com/metisl2/metis/internal/cli"
)

func reserveCommand() *cobra.Command {
	var file string
	cmd := &cobra.Command{Use: "reserve", Short: "Inspect or recover quarantined asset mappings", RunE: cli.RequireSubcommand, PreRunE: cli.RequireSubcommand}
	cmd.PersistentFlags().StringVar(&file, "config", "", "executor transaction configuration")
	_ = cmd.MarkPersistentFlagRequired("config")
	list := &cobra.Command{Use: "list", Args: cobra.NoArgs}
	recover := &cobra.Command{Use: "recover INCIDENT_KEY", Args: cobra.ExactArgs(1)}
	list.RunE = func(cmd *cobra.Command, _ []string) error {
		return executorrun.ListReserves(cmd.OutOrStdout(), file)
	}
	recover.RunE = func(cmd *cobra.Command, args []string) error {
		return executorrun.RecoverReserve(cmd.Context(), file, args[0])
	}
	cmd.AddCommand(list, recover)
	return cmd
}
