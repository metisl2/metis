package main

import (
	"encoding/json"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/executor/indexer"
)

func refundCandidateCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "refund-candidate", Short: "Read an indexed terminal receipt and its original source envelope", Args: cobra.NoArgs}
	dir := cmd.Flags().String("db", "", "Executor index covering both chains")
	id := cmd.Flags().String("message-id", "", "bridge MessageID")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		if *dir == "" || !common.IsHexHash(*id) {
			return errors.New("db and a 32-byte message-id required")
		}
		x, err := indexer.OpenReadOnly(*dir)
		if err != nil {
			return err
		}
		defer func() { _ = x.Close() }()
		c, err := x.RefundCandidate(common.HexToHash(*id))
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(c)
	}
	return cmd
}

func statusCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "status", Short: "Read durable progress of both indexers and Pebble disk usage", Args: cobra.NoArgs}
	dir := cmd.Flags().String("db", "", "Executor Pebble directory")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		if *dir == "" {
			return errors.New("db required")
		}
		x, err := indexer.OpenReadOnly(*dir)
		if err != nil {
			return err
		}
		defer func() { _ = x.Close() }()
		status, err := x.Status()
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(status)
	}
	return cmd
}
