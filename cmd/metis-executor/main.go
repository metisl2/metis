// metis-executor indexes the verified node's installed M→E Outbox.
package main

import (
	"encoding/json"
	"errors"

	"github.com/metisl2/metis/internal/executorrun"

	"github.com/ethereum/go-ethereum/rpc"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/l1source"
)

func main() { cli.Execute(executorCommand()) }

func executorCommand() *cobra.Command {
	root := cli.Group("metis-executor", "Operate cross-chain message execution",
		serveCommand(), statusCommand(), transactionCommand(), refundCandidateCommand(), reserveCommand(),
		cli.Group("index", "Index verified cross-chain messages", metisIndexCommand(), ethereumIndexCommand()),
		cli.Group("publication", "Publish proofs or rebuild publication indexes", publishCommand(), rebuildCommand()),
		cli.Group("proof", "Inspect historical openings or verify checkpoint registration", proofCommand(), registrationCommand()))
	for _, group := range root.Commands() {
		for _, command := range group.Commands() {
			command.RunE = cli.WithSignals(command.RunE)
		}
		if !group.HasSubCommands() {
			group.RunE = cli.WithSignals(group.RunE)
		}
	}
	return root
}

func metisIndexCommand() *cobra.Command {
	sync := &cobra.Command{Use: "metis", Short: "Index M→E receipts through the current CommonHead", Args: cobra.NoArgs}
	flags := sync.Flags()
	dir := flags.String("db", "", "Executor Pebble directory")
	url := flags.String("rpc", "", "verified Metis node RPC")
	archiveURL := flags.String("archive-rpc", "", "verified Archive RPC for missing block data")
	source := flags.String("network", "", "approved Genesis network directory")
	cli.RequireFlags(sync, "db", "rpc", "network")
	sync.RunE = func(cmd *cobra.Command, _ []string) error {
		if *dir == "" || *url == "" {
			return errors.New("db and rpc required")
		}
		image, err := genesis.BuildApproved(*source, "contracts/out")
		if err != nil {
			return err
		}
		client, err := rpc.DialContext(cmd.Context(), *url)
		if err != nil {
			return err
		}
		defer client.Close()
		var archive *rpc.Client
		if *archiveURL != "" {
			archive, err = rpc.DialContext(cmd.Context(), *archiveURL)
			if err != nil {
				return err
			}
			defer archive.Close()
		}
		x, err := indexer.Open(*dir)
		if err != nil {
			return err
		}
		defer func() { _ = x.Close() }()
		s, err := x.Sync(cmd.Context(), image, client, archive)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(s)
	}
	return sync
}

func ethereumIndexCommand() *cobra.Command {
	eth := &cobra.Command{Use: "ethereum", Short: "Index the Ethereum Outbox through verified Beacon finality", Args: cobra.NoArgs}
	ef := eth.Flags()
	ed := ef.String("db", "", "Executor Pebble directory")
	el := ef.String("execution", "", "archive Ethereum execution RPC")
	bn := ef.String("beacon", "", "Ethereum Beacon API")
	upgrades := ef.StringArray("deployment-upgrade", nil, "reviewed compatible Hub or Dispatcher deployment record, in activation order")
	through := ef.Uint64("l1-through", 0, "wait for the verified index to cover this Ethereum height")
	es := ef.String("network", "", "approved Genesis network directory")
	cli.RequireFlags(eth, "db", "execution", "beacon", "network")
	eth.RunE = func(cmd *cobra.Command, _ []string) error {
		if *ed == "" || *el == "" || *bn == "" {
			return errors.New("datadir, execution and beacon required")
		}
		image, err := genesis.BuildApproved(*es, "contracts/out")
		if err != nil {
			return err
		}
		x, err := indexer.Open(*ed)
		if err != nil {
			return err
		}
		defer func() { _ = x.Close() }()
		if err = executorrun.ApproveUpgrades(x, image, *upgrades); err != nil {
			return err
		}
		ref := l1source.Reference{BeaconURL: *bn, ExecutionURL: *el}
		return executorrun.WaitForEthereum(cmd.Context(), cmd.OutOrStdout(), x, image, ref, *through)
	}
	return eth
}
