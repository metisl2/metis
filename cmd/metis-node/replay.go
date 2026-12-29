package main

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/replay"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
)

func finalizedReplayCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "finalized", Args: cobra.NoArgs, Short: "Replay official DA through an Accepted-finalized endpoint"}
	cmd.Long = "Recover an Accepted-finalized range into a closed node directory. Replay holds an exclusive workspace lock and publishes the complete verified range atomically. Provide at least one of --archive-config and --l1-references. Use either --resume or --snapshot-datadir when continuing from existing authenticated history."
	f := cmd.Flags()
	network := f.String("network", "", "approved Genesis network directory")
	route := f.String("route", "", "approved L1Settlement route")
	evidence := f.String("l1-evidence", "", "archived finalized L1 publication evidence")
	native := f.String("native-records", "", "directory of H.ssz and H.witness.rlp for penalties without approved State proof")
	history := f.String("history", "", "optional H.history.json directory, required for native UPDATE authentication without approved recovery evidence")
	config := f.String("archive-config", "", "JSON object configuring the S3 DA archive")
	references := f.String("l1-references", "", "optional L1 CL/EL references for Beacon Blob recovery")
	dir := f.String("datadir", "", "independent offline destination directory")
	through := f.Uint64("through", 0, "target Accepted consensus height")
	resume := f.Bool("resume", false, "continue the installed history")
	snapshot := f.String("snapshot-datadir", "", "closed node directory containing an authenticated snapshot anchor")
	var id common.Hash
	f.TextVar(&id, "accepted-id", common.Hash{}, "target AcceptedID")
	for _, name := range []string{"network", "route", "l1-evidence", "datadir", "through", "accepted-id"} {
		_ = cmd.MarkFlagRequired(name)
	}
	cmd.MarkFlagsOneRequired("archive-config", "l1-references")
	cmd.MarkFlagsMutuallyExclusive("resume", "snapshot-datadir")
	cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, _ []string) error {
		if *network == "" || *route == "" || *evidence == "" || *dir == "" {
			return errors.New("nonempty --network, --route, --l1-evidence and --datadir are required")
		}
		if f.Changed("history") && *history == "" {
			return errors.New("nonempty --history directory required when specified")
		}
		if *through == 0 {
			return errors.New("--through must be a positive consensus height")
		}
		if *config == "" && *references == "" {
			return errors.New("provide an archive configuration or independent L1 references")
		}
		image, err := genesis.BuildApproved(*network, defaultArtifacts)
		if err != nil {
			return err
		}
		batches, err := publication.VerifyFinalized(cmd.Context(), image, *route, *evidence, *through, id, publication.ExactEndpoint)
		if err != nil {
			return err
		}
		if f.Changed("native-records") && *native == "" {
			return errors.New("empty --native-records directory")
		}
		var sources replay.BlobSources
		sources.NativeRecords = *native
		if *references != "" {
			primary, independent, err := l1source.ReadReferences(*references)
			if err != nil {
				return err
			}
			sources.Beacon = []l1source.Reference{primary, independent}
		}
		if *config != "" {
			sources.Archive, err = dastore.Open(cmd.Context(), *config)
			if err != nil {
				return err
			}
		}
		return replay.Finalized(cmd.Context(), cmd.OutOrStdout(), image, *dir, *history, *snapshot, *resume, batches, sources)
	})
	return cmd
}

func replayCommand() *cobra.Command {
	return cli.Group("replay", "Authenticate and replay Metis history", signedReplayCommand(), finalizedReplayCommand(), safeReplayCommand())
}

func signedReplayCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "signed", Short: "Verify and install signed history on a closed node", Args: cobra.NoArgs}
	cmd.Long = "Install authenticated signed history in an exclusive offline workspace. Use --through for direct replay, which commits each verified height. Use --batch for atomic Batch replay, where the Manifest selects the target height. Use --resume to continue an installed prefix."
	f := cmd.Flags()
	source := f.String("network", "", "approved Genesis network directory")
	dir := f.String("datadir", "", "exclusive offline destination")
	records := f.String("records", "", "independent signed records and direct Replay Witnesses")
	history := f.String("history", "", "separate directory of L1 History Witnesses")
	batch := f.String("batch", "", "single Batch with manifest.json and numbered Blobs")
	through := f.Uint64("through", 0, "absolute target consensus height (direct replay)")
	expected := f.String("expected-head", "", "independently selected final Head JSON (direct replay)")
	resume := f.Bool("resume", false, "verify and continue the installed prefix")
	cli.RequireFlags(cmd, "network", "datadir", "records")
	cmd.MarkFlagsMutuallyExclusive("batch", "through")
	cmd.MarkFlagsMutuallyExclusive("batch", "expected-head")
	cmd.MarkFlagsOneRequired("through", "batch")
	cmd.RunE = cli.WithSignals(func(cmd *cobra.Command, _ []string) error {
		if *source == "" || *dir == "" || (*records == "" && *batch == "") {
			return errors.New("nonempty --network, --datadir and --records are required")
		}
		if *batch == "" && *through == 0 {
			return errors.New("direct replay requires a positive --through")
		}
		img, err := genesis.BuildApproved(*source, defaultArtifacts)
		if err != nil {
			return err
		}
		if *batch != "" {
			err = replay.SignedBatch(cmd.Context(), cmd.OutOrStdout(), img, *dir, *history, *records, *batch, *resume)
			if pos, ok := errors.AsType[*da.BlobError](err); ok && errors.Is(err, da.ErrBlobMismatch) {
				_, outputErr := fmt.Fprintln(cmd.OutOrStdout(), pos.Index)
				return &cli.ExitError{Code: 3, Cause: errors.Join(err, outputErr)}
			}
			if errors.Is(err, replay.ErrCandidate) {
				return &cli.ExitError{Code: 2, Cause: err}
			}
			return err
		}
		var want *protocol.Head
		if *expected != "" {
			head, err := jsonfile.Read[protocol.Head](*expected)
			if err != nil {
				return err
			}
			want = &head
		}
		head, err := replay.Signed(cmd.Context(), img, *dir, *records, *history, *through, *resume, want)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(head)
	})
	return cmd
}
