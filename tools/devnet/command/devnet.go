package main

import (
	"errors"
	"path/filepath"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/devnet"
)

func devnetCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "metis-devnet", Short: "Initialize a development network or start a member", Args: cobra.NoArgs, RunE: cli.RequireSubcommand}

	initCmd := &cobra.Command{Use: "init", Short: "Initialize the development network identities", Args: cobra.NoArgs}
	initDir, initPublic := devnetModeFlags(initCmd, "network root", "initialize the public development network")
	gatewayCount := initCmd.Flags().Int("gateways", 2, "distinct Gateway nodes (one or two private, two public)")
	basePort := initCmd.Flags().String("base-port", "", "first loopback port (core 24700, public 24900)")
	initCmd.RunE = func(*cobra.Command, []string) error {
		base := 24700
		if *initPublic {
			base = 24900
		}
		if *basePort != "" {
			var err error
			base, err = strconv.Atoi(*basePort)
			if err != nil {
				return err
			}
		}
		return devnet.InitNetwork(devnetDir(*initDir, *initPublic), base, *initPublic, *gatewayCount)
	}

	run := &cobra.Command{Use: "run", Short: "Start a development network member", Args: cobra.NoArgs}
	obs := cli.ObservationFlags(run)
	runDir, runPublic := devnetModeFlags(run, "member directory", "use the public default directory when --dir is omitted")
	source := run.Flags().String("network", "", "approved Genesis network directory")
	_ = run.MarkFlagRequired("network")
	bootstrap := run.Flags().Uint64("bootstrap", 0, "validator imports this archive prefix before live production")
	run.RunE = cli.WithSignals(func(cmd *cobra.Command, _ []string) error {
		return devnet.Run(cmd.Context(), devnetDir(*runDir, *runPublic), *source, "contracts/out", *bootstrap, *obs)
	})

	manifest := &cobra.Command{Use: "manifest", Short: "Assign a Genesis manifest to a development network", Args: cobra.NoArgs}
	network := manifest.Flags().String("network", "", "development network directory")
	template := manifest.Flags().String("template", filepath.Join(devnet.DevelopmentNetwork, "manifest.json"), "development manifest recipe")
	chainID := manifest.Flags().Uint64("chain-id", 0, "override the recipe's EVM chain ID")
	_ = manifest.MarkFlagRequired("network")
	manifest.RunE = func(cmd *cobra.Command, _ []string) error {
		if *network == "" || (cmd.Flags().Changed("chain-id") && *chainID == 0) {
			return errors.New("network directory and positive chain ID required")
		}
		return devnet.PrepareManifest(*network, *template, *chainID)
	}
	cmd.AddCommand(initCmd, run, manifest)
	return cmd
}

func devnetModeFlags(cmd *cobra.Command, dirUsage, publicUsage string) (dir *string, public *bool) {
	dir = cmd.Flags().String("dir", "", dirUsage+" (defaults to build/core-devnet or build/public-devnet)")
	public = cmd.Flags().Bool("public", false, publicUsage)
	return dir, public
}

func devnetDir(dir string, public bool) string {
	if dir != "" {
		return dir
	}
	if public {
		return "build/public-devnet"
	}
	return "build/core-devnet"
}

func main() { cli.Execute(devnetCommand()) }
