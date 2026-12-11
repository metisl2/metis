package main

import (
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/noderun"
)

func runCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "run", Short: "Start the node", Args: cobra.NoArgs}
	obs := cli.ObservationFlags(cmd)
	dir := nodeDirFlag(cmd.Flags())
	readConfig := nodeConfigFlags(cmd, dir)
	cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, _ []string) error {
		dir, cfg, err := readConfig()
		if err != nil {
			return err
		}
		return noderun.RunObserver(cmd.Context(), dir, cfg, *obs)
	})
	return cmd
}
