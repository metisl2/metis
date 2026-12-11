package main

import (
	"errors"

	"github.com/metisl2/metis/internal/executorrun"

	"github.com/spf13/cobra"
)

func transactionCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "transactions", Short: "Schedule E→M messages and reconcile working-account receipts", Args: cobra.NoArgs}
	flags := cmd.Flags()
	cfg := flags.String("config", "", "execution domain, approved deployment, RPC and signer configuration")
	permit := flags.String("permission", "", "operator-approved stream or calls and spending limit")
	nonce := flags.Uint64("report", 0, "report a durable nonce and its actual message outcomes")
	replace := flags.Bool("replace", false, "explicitly authorize a fee bump for the same business intent")
	cancel := flags.Bool("cancel", false, "submit an independently approved same-nonce cancellation")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		if *cfg == "" || (*permit == "" && !flags.Changed("report")) {
			return errors.New("provide config and either permission or report")
		}
		if *cancel && (*replace || flags.Changed("report")) {
			return errors.New("cancellation is a single explicit operation")
		}
		if flags.Changed("report") {
			return executorrun.RunTransactions(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), *cfg, *permit, nonce, false, false)
		}
		return executorrun.RunTransactions(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), *cfg, *permit, nil, *replace, *cancel)
	}
	return cmd
}
