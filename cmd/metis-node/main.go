// metis-node operates independent nodes and development networks and manages Genesis data.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/metisl2/metis/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cmd := nodeCommand()
	cmd.SetContext(ctx)
	cli.Execute(cmd)
}

func nodeCommand() *cobra.Command {
	root := &cobra.Command{Use: "metis-node", Short: "Operate nodes and development networks and manage Genesis data"}
	root.AddCommand(nativeKeyCommand(), runCommand(), statusCommand(), pruneCommand(), snapshotCommand(), genesisCommand(), devnetCommand(), versionCommand())
	return root
}
