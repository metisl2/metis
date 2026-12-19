package main

import (
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
)

const defaultArtifacts = "contracts/out"

func genesisCommand() *cobra.Command {
	root := &cobra.Command{Use: "genesis", Short: "Build and verify authenticated Genesis data", Args: cobra.NoArgs, RunE: cli.RequireSubcommand}
	var candidate, output, contracts string
	publish := &cobra.Command{Use: "publish-migration", Args: cobra.NoArgs, Short: "Verify a sealed migration candidate and publish its network directory", RunE: func(cmd *cobra.Command, _ []string) error {
		return genesis.PublishMigration(candidate, output, contracts)
	}}
	publish.Flags().StringVar(&candidate, "network", "", "approved offline candidate directory")
	publish.Flags().StringVar(&output, "output", "", "new network directory")
	publish.Flags().StringVar(&contracts, "artifacts", defaultArtifacts, "compiled Foundry artifacts")
	_ = publish.MarkFlagRequired("network")
	_ = publish.MarkFlagRequired("output")
	root.AddCommand(publish)
	for _, op := range []struct{ name, short string }{
		{"generate", "Generate the fresh execution state and candidate commitments"},
		{"build", "Build Genesis commitments"},
		{"authenticate", "Authenticate the Genesis L1 anchor"},
	} {
		root.AddCommand(genesisOperation(op.name, op.short))
	}
	root.AddCommand(cli.Group("inspect", "Inspect approved Genesis data",
		genesisOperation("records", "Export Genesis records"),
		genesisOperation("code-hashes", "Export Genesis runtime code hashes"),
		genesisOperation("protocol-schedule", "Export the approved initial version and time upgrades")))
	return root
}

type genesisInputs struct {
	network, artifacts, dir string
	previous                string
	releasedAt              uint64
}

func genesisOperation(name, short string) *cobra.Command {
	var in genesisInputs
	cmd := &cobra.Command{Use: name, Short: short, Args: cobra.NoArgs, RunE: in.execute}
	flags := cmd.Flags()
	flags.StringVar(&in.network, "network", "", "Genesis network directory")
	_ = cmd.MarkFlagRequired("network")
	if name == "authenticate" {
		cmd.RunE = in.authenticate
	} else {
		flags.StringVar(&in.artifacts, "artifacts", defaultArtifacts, "compiled Foundry artifacts")
	}
	if name == "protocol-schedule" {
		flags.StringVar(&in.previous, "previous-registration", "", "approved upgrades.json for the same target Genesis")
		flags.Uint64Var(&in.releasedAt, "release-time", 0, "release time in Unix seconds for the schedule extension check")
		cmd.MarkFlagsRequiredTogether("previous-registration", "release-time")
	}
	if name == "init" || name == "verify" {
		flags.StringVar(&in.dir, "datadir", "", "parent of genesis databases")
		cli.RequireFlags(cmd, "datadir")
	}
	return cmd
}
func (in *genesisInputs) authenticate(cmd *cobra.Command, _ []string) error {
	if in.network == "" {
		return errors.New("network directory required")
	}
	authority, err := jsonfile.Read[l1source.Authority](filepath.Join(in.network, "authority.json"))
	if err != nil {
		return err
	}
	evidence, err := jsonfile.Read[l1source.Evidence](filepath.Join(in.network, "evidence.json"))
	if err != nil {
		return err
	}
	anchor, err := l1source.Authenticate(authority, evidence)
	if err != nil {
		return err
	}
	return json.NewEncoder(cmd.OutOrStdout()).Encode(anchor)
}

func (in *genesisInputs) execute(cmd *cobra.Command, _ []string) error {
	if in.network == "" {
		return errors.New("nonempty --network is required")
	}
	if (cmd.Name() == "init" || cmd.Name() == "verify") && in.dir == "" {
		return errors.New("nonempty --datadir is required")
	}
	build := genesis.BuildApproved
	switch cmd.Name() {
	case "generate":
		build = genesis.Generate
	case "build":
		build = genesis.BuildNetwork
	}
	image, err := build(in.network, in.artifacts)
	if err != nil {
		return err
	}
	switch cmd.Name() {
	case "protocol-schedule":
		if cmd.Flags().Changed("previous-registration") {
			if in.releasedAt == 0 {
				return errors.New("release time must be positive")
			}
			previous, err := jsonfile.Strict[genesis.NetworkRegistration](in.previous)
			if err != nil {
				return err
			}
			if err := image.CheckRelease(previous, in.releasedAt); err != nil {
				return err
			}
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(image.DeploymentSchedule())
	case "code-hashes":
		hashes := map[string]string{}
		for address, hash := range image.CodeHashes() {
			hashes[address.Hex()] = hash.Hex()
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(hashes)
	case "records":
		return json.NewEncoder(cmd.OutOrStdout()).Encode(image.Records)
	case "build", "generate":
		return json.NewEncoder(cmd.OutOrStdout()).Encode(image.Commitments)
	}
	if cmd.Name() == "init" {
		return image.Install(in.dir)
	}
	return image.Verify(in.dir)
}
