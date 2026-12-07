// metis-replay verifies a fixed-member history against an approved Genesis and
// independently checks every exported witness on a fresh pair of databases.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/jsonfile"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

func run(ctx context.Context, history, dir, expectedHead, sourceDir string, count uint64, resume bool) error {
	if count == 0 || history == "" || dir == "" {
		return errors.New("history, datadir and positive count required")
	}
	img, err := genesis.BuildApproved(sourceDir, "contracts/out")
	if err != nil {
		return err
	}
	if _, err = os.Stat(filepath.Join(dir, "genesis")); !resume || errors.Is(err, os.ErrNotExist) {
		if err = img.Install(dir); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	n, err := metisnode.OpenNode(dir, img)
	if err != nil {
		return err
	}
	defer func() { _ = n.Close() }()
	if count < n.Head().H {
		return errors.New("selected height precedes installed head")
	}
	if err = n.ReplayDirectory(ctx, history, count, nil); err != nil {
		return err
	}
	if expectedHead != "" {
		expected, err := jsonfile.Read[protocol.Head](expectedHead)
		if err != nil {
			return err
		}
		if expected != n.Head() {
			return errors.New("replay differs from selected final head")
		}
	}
	return json.NewEncoder(os.Stdout).Encode(n.Head())
}
func filesCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "files", Short: "Replay signed history against approved Genesis commitments", Args: cobra.NoArgs}
	flags := cmd.Flags()
	resume := flags.Bool("resume", false, "continue installed verified history")
	history := flags.String("history", "", "directory of numbered .ssz records and .witness.rlp files")
	dir := flags.String("datadir", "", "database directory for the independently installed history")
	count := flags.Uint64("count", 100, "number of consecutive heights to verify")
	expected := flags.String("expected-head", "", "independently selected final head")
	source := flags.String("network", "", "approved Genesis network directory")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		return run(cmd.Context(), *history, *dir, *expected, *source, *count, *resume)
	}
	return cmd
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	root := &cobra.Command{Use: "metis-replay", Short: "Verify and replay Metis history", RunE: cli.RequireSubcommand}
	root.SetContext(ctx)
	root.AddCommand(filesCommand(), historyCommand(), daCommand())
	addImportCommands(root)
	cli.Execute(root)
}
