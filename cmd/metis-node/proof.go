package main

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/proofverify"
)

func proofCommand() *cobra.Command {
	return cli.Group("proof", "Verify or install external Signature Proofs",
		proofOperation("verify", "Verify a Signature Proof and optionally compare the journal with closed node history", false),
		proofOperation("import", "Verify and retain a Signature Proof against the installed range in a closed node", true))
}

func proofOperation(name, short string, install bool) *cobra.Command {
	cmd := &cobra.Command{Use: name + " CONFIG JOURNAL ARTIFACT", Short: short, Args: cobra.ExactArgs(3)}
	dir := nodeDirFlag(cmd.Flags())
	network := cmd.Flags().String("network", "", "approved Genesis network directory for the installed range")
	cmd.MarkFlagsRequiredTogether("datadir", "network")
	if install {
		cli.RequireFlags(cmd, "network", "datadir")
	}
	cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, args []string) error {
		if (install || cmd.Flags().Changed("datadir")) && (*dir == "" || *network == "") {
			return errors.New("nonempty --datadir and --network must be provided together")
		}
		id, err := proofverify.SignatureFiles(cmd.Context(), args[0], args[1], args[2], *dir, *network, install)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), id)
		return err
	})
	return cmd
}
