package main

import (
	"context"
	"errors"
	"time"

	"github.com/spf13/cobra"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/dapublisher"
)

func publisherCommand() *cobra.Command {
	group := cli.Group("publisher", "Publish selected Batches or explicitly requested groups")
	for _, name := range []string{"publish", "enqueue", "run"} {
		cmd := &cobra.Command{Use: name, Args: cobra.NoArgs, Short: name + " DA publication tasks"}
		group.AddCommand(cmd)
		config := cmd.Flags().String("config", "", "publisher configuration")
		cli.RequireFlags(cmd, "config")
		var permit string
		var timeout time.Duration
		var t dapublisher.Task
		if name != "enqueue" {
			cmd.Flags().StringVar(&permit, "permission", "", "current publication authority")
			if name == "publish" {
				cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Minute, "deadline for the requested coverage")
				cmd.Long = "Publish frozen Blob groups using the configured working account and publication permission. The publisher needs S3 write access to the required archives and read access to the Prepared API for new batches."
				cli.RequireFlags(cmd, "permission")
			}
		}
		if name != "run" {
			cmd.Use += " BATCH_ID"
			cmd.Args = cobra.ExactArgs(1)
			cmd.Flags().Uint32Var(&t.GroupIndex, "group", 0, "zero-based Blob group")
			if name == "publish" {
				cmd.Flags().BoolVar(&t.All, "all", false, "cover the entire frozen Batch")
				cmd.MarkFlagsOneRequired("group", "all")
				cmd.MarkFlagsMutuallyExclusive("group", "all")
			} else {
				cli.RequireFlags(cmd, "group")
			}
		}
		cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, args []string) error {
			if name == "run" {
				return cli.WorkerError(dapublisher.Run(cmd.Context(), cmd.OutOrStdout(), *config, permit, nil))
			}
			if t.GroupIndex >= da.MaxGroups || (!t.All && !cmd.Flags().Changed("group")) {
				return errors.New("specify --all or --group 0..42")
			}
			if err := t.BatchID.UnmarshalText([]byte(args[0])); err != nil {
				return err
			}
			if name == "enqueue" {
				return dapublisher.Enqueue(cmd.OutOrStdout(), *config, t)
			}
			if timeout <= 0 {
				return errors.New("timeout must be positive")
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()
			return cli.WorkerError(dapublisher.Run(ctx, cmd.OutOrStdout(), *config, permit, &t))
		})
	}
	return group
}
