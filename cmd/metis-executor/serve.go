package main

import (
	"time"

	"github.com/metisl2/metis/internal/executorrun"

	"github.com/spf13/cobra"
)

func serveCommand() *cobra.Command {
	var file string
	var interval, workTimeout time.Duration
	var once bool
	cmd := &cobra.Command{Use: "run", Short: "Run proof publication, authorized execution, or both", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return executorrun.Run(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), file, interval, workTimeout, once)
	}}
	cmd.Flags().StringVar(&file, "config", "", "Service configuration JSON")
	_ = cmd.MarkFlagRequired("config")
	cmd.Flags().DurationVar(&interval, "interval", time.Second*5, "Interval between synchronization and due-task scans")
	cmd.Flags().DurationVar(&workTimeout, "work-timeout", 5*time.Minute, "Maximum time for one index sync, evidence notification, root publication or account cycle")
	cmd.Flags().BoolVar(&once, "once", false, "Run one synchronization and dispatch cycle")
	return cmd
}
