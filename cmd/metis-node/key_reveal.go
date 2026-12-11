package main

import (
	"encoding/json"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/internal/cli"
)

func keyRevealCommand() *cobra.Command {
	var endpoint, applicant string
	var height, sequence uint64
	query := func(name, short, method string, params func(*cobra.Command) ([]any, error)) *cobra.Command {
		return &cobra.Command{Use: name, Short: short, Args: cobra.NoArgs, RunE: cli.WithSignals(func(cmd *cobra.Command, _ []string) error {
			if endpoint == "" {
				return errors.New("nonempty --rpc required")
			}
			args, err := params(cmd)
			if err != nil {
				return err
			}
			client, err := rpc.DialContext(cmd.Context(), endpoint)
			if err != nil {
				return err
			}
			defer client.Close()
			var result json.RawMessage
			if err = client.CallContext(cmd.Context(), &result, method, args...); err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		})}
	}
	at := func(cmd *cobra.Command, id any) []any {
		args := []any{id}
		if cmd.Flags().Changed("height") {
			args = append(args, hexutil.Uint64(height))
		}
		return args
	}
	quote := query("quote", "Quote the KeyReveal fee for the next NORMAL", "metis_getKeyRevealQuote", func(*cobra.Command) ([]any, error) {
		return nil, nil
	})
	fee := query("fee", "Read the escrow status for a Hub sequence", "metis_getKeyRevealFee", func(cmd *cobra.Command) ([]any, error) {
		if sequence == 0 {
			return nil, errors.New("positive Hub sequence required")
		}
		return at(cmd, hexutil.Uint64(sequence)), nil
	})
	fee.Flags().Uint64Var(&sequence, "sequence", 0, "Hub request sequence")
	fee.Flags().Uint64Var(&height, "height", 0, "installed consensus height (default: CommonHead)")
	cli.RequireFlags(fee, "sequence")
	admission := query("admission", "Read creation authorization and the pending indexes", "metis_getKeyRevealAdmission", func(cmd *cobra.Command) ([]any, error) {
		if !common.IsHexAddress(applicant) {
			return nil, errors.New("invalid applicant address")
		}
		return at(cmd, common.HexToAddress(applicant)), nil
	})
	admission.Flags().StringVar(&applicant, "applicant", "", "creation applicant address")
	admission.Flags().Uint64Var(&height, "height", 0, "installed consensus height (default: CommonHead)")
	cli.RequireFlags(admission, "applicant")
	cmd := cli.Group("key-reveal", "Inspect KeyReveal fees and pending requests through RPC", quote, fee, admission)
	cmd.PersistentFlags().StringVar(&endpoint, "rpc", "", "Metis RPC endpoint")
	_ = cmd.MarkPersistentFlagRequired("rpc")
	return cmd
}
