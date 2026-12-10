package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/l1source"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

func publicationsCommand(collect bool) *cobra.Command {
	cmd := &cobra.Command{Use: "verify-publications", Args: cobra.NoArgs}
	if collect {
		cmd.Use = "collect-publications"
	}
	f := cmd.Flags()
	network := f.String("network", "", "approved Genesis network directory")
	route := f.String("route", "", "approved L1Settlement route")
	dir := f.String("l1-evidence", "", "publication evidence directory")
	var id common.Hash
	f.TextVar(&id, "accepted-id", common.Hash{}, "target AcceptedID")
	for _, name := range []string{"network", "route", "l1-evidence", "accepted-id"} {
		_ = cmd.MarkFlagRequired(name)
	}
	var run func(*cobra.Command, *genesis.Image) error
	if collect {
		references := f.String("references", "", "two independent L1 CL/EL references")
		registration := f.String("registration", "", "HistoryRegistry checkpoint preimage")
		accepted := f.String("accepted-evidence", "", "Accepted storage and historical execution proof")
		var checkpointID common.Hash
		f.TextVar(&checkpointID, "checkpoint-id", common.Hash{}, "HistoryRegistry checkpoint ID")
		for _, name := range []string{"references", "registration", "accepted-evidence", "checkpoint-id"} {
			_ = cmd.MarkFlagRequired(name)
		}
		run = func(cmd *cobra.Command, image *genesis.Image) error {
			return l1sync.CollectPublications(cmd.Context(), image, *route, *references, *registration, *accepted, *dir, checkpointID, id)
		}
	} else {
		through := f.Uint64("through", 0, "target Accepted consensus height")
		_ = cmd.MarkFlagRequired("through")
		run = func(cmd *cobra.Command, image *genesis.Image) error {
			batches, err := l1sync.VerifyPublications(cmd.Context(), image, *route, *dir, *through, id)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(batches[len(batches)-1])
		}
	}
	cmd.RunE = withReplaySignals(func(cmd *cobra.Command, _ []string) error {
		image, err := genesis.BuildApproved(*network, "contracts/out")
		if err != nil {
			return err
		}
		return run(cmd, image)
	})
	return cmd
}

func daCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "da", Args: cobra.NoArgs, Short: "Replay official DA through an Accepted-finalized endpoint"}
	f := cmd.Flags()
	network := f.String("network", "", "approved Genesis network directory")
	route := f.String("route", "", "approved L1Settlement route")
	evidence := f.String("l1-evidence", "", "archived finalized L1 publication evidence")
	history := f.String("history", "", "directory containing any required H.history.json witnesses")
	config := f.String("archive-config", "", "JSON array of S3 DA archives")
	references := f.String("references", "", "optional L1 CL/EL references for Beacon Blob recovery")
	dir := f.String("datadir", "", "independent offline destination directory")
	through := f.Uint64("through", 0, "target Accepted consensus height")
	resume := f.Bool("resume", false, "continue the installed history")
	snapshot := f.String("snapshot-datadir", "", "closed node directory containing an authenticated snapshot anchor")
	var id common.Hash
	f.TextVar(&id, "accepted-id", common.Hash{}, "target AcceptedID")
	for _, name := range []string{"network", "route", "l1-evidence", "history", "datadir", "through", "accepted-id"} {
		_ = cmd.MarkFlagRequired(name)
	}
	cmd.RunE = withReplaySignals(func(cmd *cobra.Command, _ []string) error {
		image, err := genesis.BuildApproved(*network, "contracts/out")
		if err != nil {
			return err
		}
		batches, err := l1sync.VerifyPublications(cmd.Context(), image, *route, *evidence, *through, id)
		if err != nil {
			return err
		}
		var sources replayBlobSources
		if *references != "" {
			primary, independent, err := l1source.ReadReferences(*references)
			if err != nil {
				return err
			}
			sources.beacon = []l1source.Reference{primary, independent}
		}
		if *config != "" {
			sources.archives, err = dastore.Open(cmd.Context(), *config)
			if err != nil {
				return err
			}
		} else if len(sources.beacon) == 0 {
			return errors.New("archive configuration or Beacon references required")
		}
		return replayDA(cmd.Context(), cmd.OutOrStdout(), image, *dir, *history, *snapshot, *resume, batches, sources)
	})
	return cmd
}

type replayResult struct {
	VerifiedThrough  uint64
	TargetAcceptedID common.Hash
	CommonHead       protocol.Head
	Gap              *replayGap `json:",omitempty"`
}

type replayGap struct {
	Height    uint64
	BatchID   common.Hash
	BlobIndex *int `json:",omitempty"`
	Reason    string
}

const replayCheckpointFile = "da-replay-checkpoint.json"

type replayCheckpoint struct {
	AcceptedID common.Hash
	Head       protocol.Head
}

func replayDA(ctx context.Context, out io.Writer, image *genesis.Image, dir, history, snapshot string, resume bool, batches []l1sync.BatchPublication, sources replayBlobSources) (err error) {
	if len(batches) == 0 {
		return errors.New("finalized publication evidence required")
	}
	for _, batch := range batches {
		if !batch.Finalized() {
			return errors.New("unauthenticated finalized publication")
		}
	}
	stage, err := newReplayWorkspace(ctx, dir, image, resume, snapshot)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, stage.close()) }()
	n := stage.node
	last := batches[len(batches)-1]
	if n.Head().H > last.Accepted.H {
		return errors.New("destination is ahead of the finalized target")
	}
	result := replayResult{TargetAcceptedID: last.ID, CommonHead: n.Head(), VerifiedThrough: n.Head().H}
	through := result.VerifiedThrough
	checkpointPath := filepath.Join(stage.dir, "genesis", replayCheckpointFile)
	if resume || snapshot != "" {
		batches, through, err = resumeReplay(n, checkpointPath, batches, snapshot != "")
		if err != nil {
			return err
		}
		result.VerifiedThrough = through
		if snapshot != "" {
			// The snapshot exists only in the disposable workspace until publish.
			result.CommonHead, result.VerifiedThrough = n.Records().GenesisHead(), 0
		}
	}
	defer func() { err = errors.Join(err, json.NewEncoder(out).Encode(result)) }()
	for _, batch := range batches {
		head, gap := replayBatch(ctx, image, n, history, batch, sources)
		if gap == nil {
			if err := saveReplayCheckpoint(filepath.Dir(checkpointPath), checkpointPath, replayCheckpoint{batch.ID, head}); err != nil {
				gap = &replayGap{head.H, batch.Accepted.BatchID, nil, err.Error()}
			}
		}
		if gap != nil {
			result.Gap = gap
			return gap
		}
		through = head.H
	}
	head := n.Head()
	missing, err := n.History().MissingReplayPublicKeys()
	if err != nil {
		return err
	}
	if len(missing) != 0 {
		result.Gap = &replayGap{head.H, last.Accepted.BatchID, nil, fmt.Sprintf("missing registered public key %s", missing[0].KeyID)}
		return result.Gap
	}
	if len(batches) != 0 || snapshot != "" {
		if err = stage.publish(); err != nil && !stage.published {
			return err
		}
	}
	result.CommonHead, result.VerifiedThrough = head, through
	return err
}

func resumeReplay(n *metisnode.Node, path string, batches []l1sync.BatchPublication, seedSnapshot bool) ([]l1sync.BatchPublication, uint64, error) {
	if seedSnapshot {
		base, ok := n.SnapshotHead()
		trust, trusted := n.StateCheckpointTrust()
		if !ok || !trusted || n.Head() != base {
			return nil, 0, errors.New("snapshot seed must end at its authenticated snapshot anchor")
		}
		if err := saveReplayCheckpoint(filepath.Dir(path), path, replayCheckpoint{trust.AcceptedID, base}); err != nil {
			return nil, 0, err
		}
	}
	saved, err := jsonfile.Read[replayCheckpoint](path)
	if errors.Is(err, os.ErrNotExist) {
		// An offline signed import has no DA cursor. Compare its retained
		// prefix against the finalized carriers before recording one.
		if _, ok := n.SnapshotHead(); ok {
			return nil, 0, errors.New("snapshot has no authenticated replay checkpoint")
		}
		return batches, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	for i, batch := range batches {
		if batch.ID != saved.AcceptedID || batch.Accepted.H != saved.Head.H {
			continue
		}
		actual, err := installedReplayEndpoint(n, batch)
		if err != nil || actual != saved.Head {
			return nil, 0, errors.Join(err, errors.New("replay checkpoint differs from installed history"))
		}
		return batches[i+1:], actual.H, nil
	}
	return nil, 0, errors.New("replay checkpoint does not belong to the requested finalized history")
}

func (g *replayGap) Error() string {
	return fmt.Sprintf("replay stopped at H%d, Batch %s: %s", g.Height, g.BatchID, g.Reason)
}

func replayBatch(ctx context.Context, image *genesis.Image, n *metisnode.Node, history string, batch l1sync.BatchPublication, sources replayBlobSources) (protocol.Head, *replayGap) {
	m, batchID := batch.Manifest, batch.Accepted.BatchID
	bad := func(height uint64, blobIndex *int, cause error) (protocol.Head, *replayGap) {
		return protocol.Head{}, &replayGap{height, batchID, blobIndex, cause.Error()}
	}
	blobs := make([]kzg4844.Blob, len(batch.BlobVersionedHashes))
	for i := range blobs {
		blob, err := sources.read(ctx, image.SourceAuthority(), batch, i)
		if err != nil {
			return bad(m.StartHeight, &i, err)
		}
		blobs[i] = blob
	}
	records, keys, err := da.RecoverBatchWithKeys(m, blobs, nil, protocol.BlockIDDomain(image.ConsensusProfile().BlockDomain), image.ProfilesAt)
	if err != nil {
		return bad(m.StartHeight, nil, err)
	}
	parent, err := n.Records().BlockIDAt(m.StartHeight - 1)
	if err != nil || parent != m.ParentBlockID {
		return bad(m.StartHeight, nil, errors.Join(err, errors.New("accepted publication differs from the installed parent")))
	}
	for id, key := range keys {
		if err := n.History().RetainPublicKey(protocol.KeyRecord{Algorithm: key.Algorithm, KeyID: id}, key.PublicKey); err != nil {
			return bad(m.StartHeight, nil, err)
		}
	}
	for i := range records {
		h := m.StartHeight + uint64(i)
		if err := applyReplayInput(ctx, n, history, h, &records[i]); err != nil {
			return bad(h, nil, err)
		}
	}
	head, err := installedReplayEndpoint(n, batch)
	if err != nil {
		return bad(m.EndHeight, nil, err)
	}
	return head, nil
}

// Compare any installed signed or unsigned prefix before replaying new heights.
func applyReplayInput(ctx context.Context, n *metisnode.Node, history string, height uint64, input *protocol.ReplayRecord) error {
	if height <= n.Head().H {
		installed, err := n.Records().InstalledReplay(height)
		if err != nil {
			return err
		}
		equal, err := installed.EqualInputs(input)
		if err != nil {
			return err
		}
		if !equal {
			return errors.New("installed record differs from accepted replay inputs")
		}
		return nil
	}
	if err := stageHistory(n, history, height); err != nil {
		return err
	}
	return n.ApplyAcceptedReplay(ctx, input)
}

func installedReplayEndpoint(n *metisnode.Node, batch l1sync.BatchPublication) (protocol.Head, error) {
	head, err := n.Records().InstalledHeadAt(batch.Accepted.H)
	if err != nil {
		return head, err
	}
	outbox, err := n.History().InstalledOutbox(head)
	expected := batch.Accepted.Head
	expected.Time = head.Time
	if err != nil || head != expected || outbox != batch.Accepted.Outbox {
		return head, errors.Join(err, errors.New("replayed endpoint differs from Accepted"))
	}
	return head, nil
}

func saveReplayCheckpoint(dir, target string, checkpoint replayCheckpoint) error {
	file, err := os.CreateTemp(dir, ".da-replay-checkpoint-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	if err := errors.Join(json.NewEncoder(file).Encode(checkpoint), file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), target); err != nil {
		return err
	}
	parent, err := os.Open(dir) // #nosec G304 -- the operator selects the offline destination.
	if err != nil {
		return err
	}
	return errors.Join(parent.Sync(), parent.Close())
}
