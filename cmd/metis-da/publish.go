package main

import (
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/dapublisher"
)

func publisherCommand() *cobra.Command {
	group := cli.Group("publisher", "Submit and observe explicitly requested positions")
	for _, name := range []string{"publish", "enqueue", "run"} {
		cmd := &cobra.Command{Use: name, Args: cobra.NoArgs, Short: name + " DA publication tasks"}
		group.AddCommand(cmd)
		config := cmd.Flags().String("config", "", "publisher configuration")
		cli.RequireFlags(cmd, "config")
		var permit string
		var t dapublisher.Task
		if name != "enqueue" {
			cmd.Flags().StringVar(&permit, "permission", "", "current publication authority")
			if name == "publish" {
				cmd.Long = "Publish one frozen Blob position using the configured working account and publication permission. The publisher needs S3 write access to the required archives and read access to the Prepared API for new batches."
				cli.RequireFlags(cmd, "permission")
			}
		}
		if name != "run" {
			cmd.Use += " BATCH_ID"
			cmd.Args = cobra.ExactArgs(1)
			cmd.Flags().Uint32Var(&t.Index, "index", 0, "frozen position")
			cli.RequireFlags(cmd, "index")
		}
		cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, args []string) error {
			if name == "run" {
				return cli.WorkerError(dapublisher.Run(cmd.Context(), cmd.OutOrStdout(), *config, permit, nil))
			}
			if err := t.BatchID.UnmarshalText([]byte(args[0])); err != nil {
				return err
			}
			if name == "enqueue" {
				return dapublisher.Enqueue(cmd.OutOrStdout(), *config, t)
			}
			return cli.WorkerError(dapublisher.Run(cmd.Context(), cmd.OutOrStdout(), *config, permit, &t))
		})
	}
	return group
}
