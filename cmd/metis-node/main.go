// metis-node operates nodes and manages authenticated state.
package main

import (
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/internal/cli"
)

func main() { cli.Execute(nodeCommand()) }

func nodeCommand() *cobra.Command {
	return cli.Group("metis-node", "Operate nodes and manage authenticated state",
		genesisOperation("init", "Install approved Genesis databases into an offline directory"),
		runCommand(), statusCommand(), versionCommand(), genesisCommand(), replayCommand(),
		snapshotCommand(), nodeHistoryCommand(), proofCommand(), keyRevealCommand(),
		cli.Group("db", "Check offline node databases",
			genesisOperation("verify", "Verify an offline Genesis database against the approved network")))
}
