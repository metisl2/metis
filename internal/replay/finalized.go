package replay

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

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/l1sync"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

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

// replayCheckpoint is the finalized replay cursor: an Accepted endpoint the
// installed history was compared with. It is saved only at the end of a
// settlement. The end of a Batch inside a settlement has no Accepted record to
// compare with and is never recorded as verified.
type replayCheckpoint struct {
	AcceptedID common.Hash
	Head       protocol.Head
}

func Finalized(ctx context.Context, out io.Writer, image *genesis.Image, dir, history, snapshot string, resume bool, settlements []l1sync.SettlementPublication, sources BlobSources) (err error) {
	if len(settlements) == 0 {
		return errors.New("finalized publication evidence required")
	}
	for _, settlement := range settlements {
		if !settlement.Finalized() {
			return errors.New("unauthenticated finalized publication")
		}
	}
	stage, err := newReplayWorkspace(ctx, dir, image, resume, snapshot)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, stage.close()) }()
	n := stage.node
	last := settlements[len(settlements)-1]
	if n.Head().H > last.Accepted.H {
		return errors.New("destination is ahead of the finalized target")
	}
	result := replayResult{TargetAcceptedID: last.AcceptedID, CommonHead: n.Head(), VerifiedThrough: n.Head().H}
	through := result.VerifiedThrough
	checkpointPath := filepath.Join(stage.dir, "genesis", replayCheckpointFile)
	if resume || snapshot != "" {
		settlements, through, err = resumeReplay(n, checkpointPath, settlements, snapshot != "")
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
	for _, settlement := range settlements {
		head, gap := replayToCheckpoint(ctx, image, n, history, checkpointPath, settlement, sources)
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
		result.Gap = &replayGap{head.H, last.Batches[len(last.Batches)-1].BatchID, nil, fmt.Sprintf("missing registered public key %s", missing[0].KeyID)}
		return result.Gap
	}
	if len(settlements) != 0 || snapshot != "" {
		if err = stage.publish(ctx); err != nil && !stage.published {
			return err
		}
	}
	result.CommonHead, result.VerifiedThrough = head, through
	return err
}

// resumeReplay returns the settlements after the saved cursor. The cursor is
// always an Accepted endpoint, so it matches the end of one settlement and
// never a Batch inside one. Heights installed past it are compared with the
// accepted replay inputs again when the following settlement is replayed.
func resumeReplay(n *metisnode.Node, path string, settlements []l1sync.SettlementPublication, seedSnapshot bool) ([]l1sync.SettlementPublication, uint64, error) {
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
		return settlements, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	for i, settlement := range settlements {
		if settlement.AcceptedID != saved.AcceptedID || settlement.Accepted.H != saved.Head.H {
			continue
		}
		actual, err := installedReplayEndpoint(n, settlement)
		if err != nil || actual != saved.Head {
			return nil, 0, errors.Join(err, errors.New("replay checkpoint differs from installed history"))
		}
		return settlements[i+1:], actual.H, nil
	}
	return nil, 0, errors.New("replay checkpoint does not belong to the requested finalized history")
}

func (g *replayGap) Error() string {
	return fmt.Sprintf("replay stopped at H%d, Batch %s: %s", g.Height, g.BatchID, g.Reason)
}

// replayToCheckpoint replays one settlement and then saves the cursor at its
// Accepted endpoint. The cursor moves only once every Batch is replayed and
// the endpoint matches Accepted, so a run that stops between two Batches of a
// settlement resumes from the previous settlement.
func replayToCheckpoint(ctx context.Context, image *genesis.Image, n *metisnode.Node, history, checkpointPath string, settlement l1sync.SettlementPublication, sources BlobSources) (protocol.Head, *replayGap) {
	head, gap := replaySettlement(ctx, image, n, history, settlement, sources)
	if gap != nil {
		return head, gap
	}
	if err := saveReplayCheckpoint(filepath.Dir(checkpointPath), checkpointPath, replayCheckpoint{settlement.AcceptedID, head}); err != nil {
		return head, &replayGap{head.H, settlement.Batches[len(settlement.Batches)-1].BatchID, nil, err.Error()}
	}
	return head, nil
}

// replaySettlement replays the settlement's Batches in order and then compares
// the installed head and Outbox with its Accepted endpoint. Only the end of
// the last Batch has an Accepted record. The Batches before it are bound by
// their own Manifests in replayBatch, and by the endpoint comparison through
// the chain of parent BlockIDs that leads to it.
func replaySettlement(ctx context.Context, image *genesis.Image, n *metisnode.Node, history string, settlement l1sync.SettlementPublication, sources BlobSources) (protocol.Head, *replayGap) {
	if len(settlement.Batches) == 0 {
		return protocol.Head{}, &replayGap{settlement.Accepted.H, common.Hash{}, nil, "settlement names no Batch"}
	}
	// Nothing is replayed from a settlement whose Batches do not form one
	// range that ends at its Accepted height. An already installed prefix
	// would otherwise let Batches pass in another order.
	for i, batch := range settlement.Batches[1:] {
		m, previous := batch.Manifest, settlement.Batches[i].Manifest
		if previous.EndHeight >= settlement.Accepted.H || m.StartHeight != previous.EndHeight+1 || m.ParentBlockID != previous.LastBlockID {
			return protocol.Head{}, &replayGap{m.StartHeight, batch.BatchID, nil, "settlement Batches are not contiguous"}
		}
	}
	last := settlement.Batches[len(settlement.Batches)-1]
	if last.Manifest.EndHeight != settlement.Accepted.H {
		return protocol.Head{}, &replayGap{last.Manifest.EndHeight, last.BatchID, nil, "last Batch does not end at the Accepted height"}
	}
	manifests := make(da.SettledManifests, 0, len(settlement.Batches))
	for _, batch := range settlement.Batches {
		id, err := batch.Manifest.ID()
		if err != nil || id != batch.BatchID {
			return protocol.Head{}, &replayGap{batch.Manifest.StartHeight, batch.BatchID, nil, "Manifest differs from registered BatchID"}
		}
		manifests = append(manifests, batch.Manifest)
	}
	claims, err := manifests.Claims(image.Schedule)
	if err != nil || claims.BatchCommitment != settlement.Accepted.BatchCommitment {
		return protocol.Head{}, &replayGap{last.Manifest.EndHeight, last.BatchID, nil, "Batch commitment or execution rules differ from Accepted"}
	}
	for _, batch := range settlement.Batches {
		if gap := replayBatch(ctx, image, n, history, batch, sources); gap != nil {
			return protocol.Head{}, gap
		}
	}
	head, err := installedReplayEndpoint(n, settlement)
	if err != nil {
		return protocol.Head{}, &replayGap{last.Manifest.EndHeight, last.BatchID, nil, err.Error()}
	}
	return head, nil
}

// replayBatch replays one Batch of a settlement on the installed parent its
// Manifest names. The recovered records must match the Manifest's replay
// commitment, and the installed head at its last height must be the block the
// Manifest registered. This is everything a Batch inside a settlement can be
// checked against; the caller compares the settlement's endpoint with Accepted.
func replayBatch(ctx context.Context, image *genesis.Image, n *metisnode.Node, history string, batch l1sync.BatchPublication, sources BlobSources) *replayGap {
	m := batch.Manifest
	bad := func(height uint64, blobIndex *int, cause error) *replayGap {
		return &replayGap{height, batch.BatchID, blobIndex, cause.Error()}
	}
	blobs := make([]kzg4844.Blob, len(batch.BlobVersionedHashes))
	for i := range blobs {
		blob, err := sources.read(ctx, image.SourceAuthority(), batch, i)
		if err != nil {
			return bad(m.StartHeight, &i, err)
		}
		blobs[i] = blob
	}
	records, keys, err := da.RecoverBatchWithKeys(m, blobs, nil, image.Schedule)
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
	head, err := n.Records().InstalledHeadAt(m.EndHeight)
	if err != nil || head.H != m.EndHeight || head.BlockID != m.LastBlockID {
		return bad(m.EndHeight, nil, errors.Join(err, errors.New("replayed Batch differs from its registered last block")))
	}
	return nil
}

// Compare any installed signed or unsigned prefix before replaying new heights.
func applyReplayInput(ctx context.Context, n *metisnode.Node, history string, height uint64, input *protocol.ReplayRecord) error {
	if height <= n.Head().H {
		installed, err := n.Records().InstalledReplay(height)
		if err != nil {
			return err
		}
		if !installed.EqualInputs(input) {
			return errors.New("installed record differs from accepted replay inputs")
		}
		return nil
	}
	if err := stageHistory(n, history, &input.Open); err != nil {
		return err
	}
	return n.ApplyAcceptedReplay(ctx, input)
}

// installedReplayEndpoint compares the installed head and Outbox at the
// settlement's last height with its Accepted record.
func installedReplayEndpoint(n *metisnode.Node, settlement l1sync.SettlementPublication) (protocol.Head, error) {
	head, err := n.Records().InstalledHeadAt(settlement.Accepted.H)
	if err != nil {
		return head, err
	}
	outbox, err := n.History().InstalledOutbox(head)
	expected := settlement.Accepted.Head
	expected.Time = head.Time
	if err != nil || head != expected || outbox != settlement.Accepted.Outbox {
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
