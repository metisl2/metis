package main

import (
	"errors"

	"github.com/spf13/cobra"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/l1source"
)

func l1HistoryCommand() *cobra.Command {
	return cli.Group("l1", "Manage authenticated L1 History with exclusive access to the Archive",
		l1HistoryOperation("import FILE...", "Authenticate and append History JSON in the specified order", cobra.MinimumNArgs(1), false),
		l1HistoryOperation("export", "Verify and atomically export History and anchor to a new directory", cobra.NoArgs, true),
		l1HistoryOperation("verify", "Verify the closed Archive and print its authenticated Tip", cobra.NoArgs, true),
		l1HistoryOperation("repair", "Repair delayed Observation coverage from a verified export", cobra.NoArgs, false),
		l1HistoryOperation("offer FILE", "Store a candidate Witness without advancing the authenticated Tip", cobra.ExactArgs(1), false))
}

func l1HistoryOperation(use, short string, args cobra.PositionalArgs, readonly bool) *cobra.Command {
	cmd := &cobra.Command{Use: use, Short: short, Args: args}
	f := cmd.Flags()
	dir := f.String("l1-history-dir", "", "offline Pebble archive or closed node CL Store")
	network := f.String("network", "", "approved Genesis network directory")
	cli.RequireFlags(cmd, "l1-history-dir", "network")
	var count int
	var directory string
	var seed bool
	if readonly {
		f.IntVar(&count, "count", 0, "minimum number of authenticated intervals")
	}
	switch cmd.Name() {
	case "import":
		f.BoolVar(&seed, "seed-source-anchor", false, "initialize an empty Archive at the approved source Anchor")
	case "export":
		f.StringVar(&directory, "output", "", "new directory for verified History and anchor")
		cli.RequireFlags(cmd, "output")
	case "repair":
		f.StringVar(&directory, "input", "", "verified History export directory")
		cli.RequireFlags(cmd, "input")
	}
	cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, args []string) error {
		if *dir == "" || *network == "" || count < 0 {
			return errors.New("nonempty --network and --l1-history-dir and nonnegative --count required")
		}
		if directory == "" && (cmd.Name() == "export" || cmd.Name() == "repair") {
			return errors.New("history input or output directory must be nonempty")
		}
		image, err := genesis.BuildApproved(*network, defaultArtifacts)
		if err != nil {
			return err
		}
		return l1sync.WithHistoryArchive(*dir, image, readonly, seed || cmd.Name() == "offer", func(archive *l1source.Archive, auth l1source.Authority) error {
			output := directory
			switch cmd.Name() {
			case "import":
				err = l1sync.ImportHistory(cmd.Context(), archive, *network, seed, args)
			case "repair":
				err = l1sync.RepairHistory(archive, directory)
				output = ""
			case "offer":
				return l1sync.OfferHistory(archive, auth, *network, args[0])
			}
			if err != nil {
				return err
			}
			return l1sync.ExportHistory(cmd.Context(), cmd.OutOrStdout(), archive, auth, output, count)
		})
	})
	return cmd
}
