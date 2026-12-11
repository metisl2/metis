// Publication observations are local operational evidence for one sender and frozen position.
package main

import (
	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/dapublisher"

	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"
)

func publicationStatusCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "status BATCH_ID", Args: cobra.ExactArgs(1), Short: "Read last observed publication timings and inclusion history from closed sender journals"}
	f := cmd.Flags()
	dir := f.String("journal", "", "publisher journal root")
	network := f.String("l1-genesis-hash", "", "Ethereum genesis block hash")
	contract := f.String("contract", "", "settlement address")
	cli.RequireFlags(cmd, "journal", "l1-genesis-hash", "contract")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		var genesis, id common.Hash
		if err := id.UnmarshalText([]byte(args[0])); err != nil {
			return err
		}
		if err := genesis.UnmarshalText([]byte(*network)); err != nil {
			return err
		}
		if *dir == "" || !common.IsHexAddress(*contract) {
			return errors.New("contract and journal required")
		}
		return dapublisher.Status(cmd.OutOrStdout(), *dir, genesis, common.HexToAddress(*contract), id)
	}
	return cmd
}
