package main

import (
	"time"

	"github.com/metisl2/metis/internal/executorrun"

	"github.com/spf13/cobra"
)

const registrationWait = 2 * time.Minute

// Verify the approved registry's registered[id] (mapping at slot zero) in an
// authenticated execution state. A newly mined registration may still be pending.
func registrationCommand() *cobra.Command {
	var work, requested string
	var wait time.Duration
	cmd := &cobra.Command{Use: "verify-registration", Args: cobra.NoArgs, Short: "Verify registered checkpoint storage at Beacon finality", RunE: func(cmd *cobra.Command, _ []string) error {
		return executorrun.VerifyRegistration(cmd.Context(), cmd.OutOrStdout(), work, requested, wait)
	}}
	f := cmd.Flags()
	f.StringVar(&work, "work", "", "Deployment route and approved L1 authority directory")
	f.StringVar(&requested, "checkpoint-id", "", "CheckpointID")
	f.DurationVar(&wait, "wait", registrationWait, "Maximum wait for the registration to finalize")
	_ = cmd.MarkFlagRequired("work")
	_ = cmd.MarkFlagRequired("checkpoint-id")
	return cmd
}
