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
	cmd.RunE = withReplaySignals(func(cmd *cobra.Command, _ []string) error {
		return run(cmd.Context(), *history, *dir, *expected, *source, *count, *resume)
	})
	return cmd
}

func replayCommand() *cobra.Command {
	root := &cobra.Command{Use: "metis-replay", Short: "Verify and replay Metis history", RunE: cli.RequireSubcommand}
	root.AddCommand(filesCommand(), historyCommand(), signatureCommand(), daCommand(), daSafeCommand())
	addImportCommands(root)
	return root
}

// Only commands that use the context should intercept termination signals.
func withReplaySignals(run func(*cobra.Command, []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		parent := cmd.Context()
		ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
		defer stop()
		defer cmd.SetContext(parent)
		cmd.SetContext(ctx)
		return run(cmd, args)
	}
}

func main() {
	cli.Execute(replayCommand())
}
