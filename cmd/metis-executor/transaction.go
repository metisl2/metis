package main

import (
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/executorrun"
)

func transactionCommand() *cobra.Command { return cli.Transactions(true, executorrun.Transaction) }
