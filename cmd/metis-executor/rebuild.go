package main

import (
	"github.com/metisl2/metis/internal/executorrun"

	"github.com/spf13/cobra"
)

func rebuildCommand() *cobra.Command {
	var config string
	cmd := &cobra.Command{Use: "rebuild", Args: cobra.NoArgs, Short: "Rebuild object coverage and static discovery from retained completed publications", RunE: func(cmd *cobra.Command, _ []string) error {
		return executorrun.Rebuild(cmd.Context(), config)
	}}
	cmd.Flags().StringVar(&config, "config", "", "Proof service configuration")
	_ = cmd.MarkFlagRequired("config")
	return cmd
}
