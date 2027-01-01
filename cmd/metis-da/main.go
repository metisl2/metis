// metis-da builds, publishes and verifies Metis data availability and settlement artifacts.
package main

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/dabuilder"
	"github.com/metisl2/metis/internal/dapublisher"
	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/prepared"
)

func main() { cli.Execute(daCommand()) }

func daCommand() *cobra.Command {
	return cli.Group("metis-da", "Manage data availability and settlement",
		runCommand(), cli.Group("builder", "Build Prepared Batches", builderRunCommand(), builderBuildCommand()),
		publisherCommand(), cli.Transactions(false, dapublisher.Transaction),
		cli.Group("archive", "Serve or fetch verified data", serveCommand(), fetchBlobCommand()),
		cli.Group("inputs", "Manage Range Proof inputs and retention duties", rangeCommand(), inputPinCommand("pin", true), inputPinCommand("unpin", false), releaseInputsCommand()),
		cli.Group("settlement", "Collect and verify settlement evidence",
			cli.Group("publications", "Manage authenticated publication evidence", publicationsCommand(true), publicationsCommand(false)),
			checkpointCommand(), registrationCommand()))
}

func builderBuildCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "build", Short: "Build from a closed node into an exclusive Prepared Archive", Args: cobra.NoArgs}
	f := cmd.Flags()
	db := f.String("archive", "", "exclusive Prepared Archive directory")
	network := f.String("network", "", "approved Genesis network directory")
	dir := f.String("datadir", "", "closed node data directory")
	through := f.Uint64("through", 0, "absolute consensus height through which to build")
	route := f.String("route", "", "approved Ethereum settlement route")
	next := f.Bool("next", false, "build only the first Batch after the current Accepted anchor")
	plain := f.Bool("none", false, "encode uncompressed NONE segments")
	collection := collectionFlags(cmd, true)
	cli.RequireFlags(cmd, "archive", "network", "datadir", "through", "route")
	cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, _ []string) error {
		policy, err := collection()
		if err != nil {
			return err
		}
		policy.Through, policy.Compress = *through, !*plain
		return dabuilder.Build(cmd.Context(), cmd.OutOrStdout(), *db, *dir, *network, *route, policy, *next)
	})
	return cmd
}

func serveCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "serve", Args: cobra.NoArgs, Short: "Serve an existing Prepared Archive read-only with no active writer"}
	f := cmd.Flags()
	db := f.String("archive", "", "closed Prepared Archive directory")
	token := f.String("prover-token-file", "", "bearer token file for private prover input reads")
	addr := f.String("listen", "127.0.0.1:8080", "Prepared read API address")
	cli.RequireFlags(cmd, "archive")
	cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, _ []string) (err error) {
		a, err := da.OpenArchive(*db, true)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, a.Close()) }()
		return prepared.Serve(cmd.Context(), a, *addr, *token, cmd.OutOrStdout())
	})
	return cmd
}

func fetchBlobCommand() *cobra.Command {
	return &cobra.Command{Use: "fetch-blob VERSIONED_HASH URL...", Args: cobra.MinimumNArgs(2), Short: "Fetch and authenticate one Blob and write its original bytes to stdout",
		RunE: cli.WithSignals(func(cmd *cobra.Command, args []string) error {
			var hash common.Hash
			if err := hash.UnmarshalText([]byte(args[0])); err != nil {
				return err
			}
			err := dastore.FetchBlob(cmd.Context(), hash, args[1:], cmd.OutOrStdout())
			if errors.Is(err, dastore.ErrInvalidMirrorBlob) {
				return &cli.ExitError{Code: 2, Cause: err}
			}
			return err
		})}
}
