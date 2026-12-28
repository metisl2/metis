// Package settled restores a caller-authenticated settlement in an isolated
// node. Source fallback, workspace publication and checkpointing stay outside.
package settled

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/l1source"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// Gap preserves the original cause and the exact position for recovery.
type Gap struct {
	Height    uint64
	BatchID   common.Hash
	BlobIndex *int `json:",omitempty"`
	Cause     error
}

func (g *Gap) Unwrap() error { return g.Cause }

func (g *Gap) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Height    uint64
		BatchID   common.Hash
		BlobIndex *int `json:",omitempty"`
		Reason    string
	}{g.Height, g.BatchID, g.BlobIndex, g.Cause.Error()})
}

func (g *Gap) Error() string {
	return fmt.Sprintf("replay stopped at H%d, Batch %s: %s", g.Height, g.BatchID, g.Cause)
}

// Conflict identifies incompatible history at an installed height. Only the
// caller knows whether the publication has Ethereum finality.
type Conflict struct {
	Height              uint64
	InstalledAcceptedID *common.Hash `json:",omitempty"`
	InstalledBlockID    common.Hash
	PublishedBlockID    common.Hash
	PublishedHeader     *protocol.ResultHeader     `json:",omitempty"`
	InstalledHead       *protocol.Head             `json:",omitempty"`
	InstalledOutbox     *protocol.OutboxCheckpoint `json:",omitempty"`
	Reason              string
}

func (c *Conflict) Error() string { return c.Reason }

// HaltOnFinalizedConflict retains both sides of a replay conflict through
// the workspace's owner. Call only after authenticating the full finalized
// prefix, with the settlement that failed, which may precede the target.
func HaltOnFinalizedConflict(n *metisnode.Node, settlement publication.Settlement, cause error) error {
	conflict, ok := errors.AsType[*Conflict](cause)
	if !ok {
		return cause
	}
	raw, err := json.Marshal(struct {
		Conflict    *Conflict
		Publication publication.Settlement
	}{conflict, settlement})
	if err != nil {
		return errors.Join(cause, err)
	}
	return errors.Join(cause, n.HaltSettlement(raw))
}

// BlobReader fetches one position in a caller-authenticated publication.
type BlobReader func(publication.Batch, int) (da.MatchedBlob, error)

// Restore replays the settlement's Batches in order and then compares
// the installed head and Outbox with its Accepted endpoint. Only the end of
// the last Batch has an Accepted record. The Batches before it are bound by
// their own Manifests in replayBatch, and by the endpoint comparison through
// the chain of parent BlockIDs that leads to it.
func Restore(ctx context.Context, image *genesis.Image, n *metisnode.Node, history, native string, settlement publication.Settlement, recovery *publication.Evidence, read BlobReader) (protocol.Head, *Gap) {
	if len(settlement.Batches) == 0 {
		return protocol.Head{}, &Gap{settlement.Accepted.H, common.Hash{}, nil, errors.New("settlement names no Batch")}
	}
	// Nothing is replayed from a settlement whose Batches do not form one
	// range that ends at its Accepted height. An already installed prefix
	// would otherwise let Batches pass in another order.
	for i, batch := range settlement.Batches[1:] {
		m, previous := batch.Manifest, settlement.Batches[i].Manifest
		if previous.EndHeight >= settlement.Accepted.H || m.StartHeight != previous.EndHeight+1 || m.ParentBlockID != previous.LastBlockID {
			return protocol.Head{}, &Gap{m.StartHeight, batch.BatchID, nil, errors.New("settlement Batches are not contiguous")}
		}
	}
	last := settlement.Batches[len(settlement.Batches)-1]
	if last.Manifest.EndHeight != settlement.Accepted.H {
		return protocol.Head{}, &Gap{last.Manifest.EndHeight, last.BatchID, nil, errors.New("last Batch does not end at the Accepted height")}
	}
	manifests := make(da.SettledManifests, 0, len(settlement.Batches))
	for _, batch := range settlement.Batches {
		id, err := batch.Manifest.ID()
		if err != nil || id != batch.BatchID {
			return protocol.Head{}, &Gap{batch.Manifest.StartHeight, batch.BatchID, nil, errors.Join(err, errors.New("settlement Manifest differs from registered BatchID"))}
		}
		manifests = append(manifests, batch.Manifest)
	}
	claims, err := manifests.Claims(image.Schedule)
	if err != nil || claims.BatchCommitment != settlement.Accepted.BatchCommitment {
		return protocol.Head{}, &Gap{last.Manifest.EndHeight, last.BatchID, nil, errors.Join(err, errors.New("settlement Batch commitment or execution rules differ from Accepted"))}
	}
	// Even native UPDATEs leave offline signatures dependent on finality.
	evidence, err := settlement.FinalizedEvidence()
	if err == nil && recovery != nil && !recovery.SameProof(evidence) {
		err = errors.New("history recovery differs from finalized publication")
	}
	if err == nil && evidence != nil {
		evidence, err = evidence.ForImage(ctx, image)
		if recovery != nil {
			recovery = evidence
		}
	}
	if err != nil {
		return protocol.Head{}, &Gap{last.Manifest.EndHeight, last.BatchID, nil, err}
	}
	penalties := settlement.Penalties(image)
	if evidence != nil {
		interval, err := evidence.Interval(image, settlement.AcceptedID)
		if err != nil {
			return protocol.Head{}, &Gap{last.Manifest.EndHeight, last.BatchID, nil, err}
		}
		penalties = interval.Penalty
	} else if native != "" {
		return protocol.Head{}, &Gap{last.Manifest.EndHeight, last.BatchID, nil, errors.New("native supplement requires finalized publication")}
	}
	for _, batch := range settlement.Batches {
		if gap := replayBatch(ctx, image, n, history, batch, recovery, settlement.AcceptedID, read, penalties, native); gap != nil {
			return protocol.Head{}, gap
		}
	}
	head, err := Endpoint(n, settlement)
	if err == nil && evidence != nil {
		err = n.BindRecoveredRange(ctx, evidence, settlement.AcceptedID)
	}
	if err != nil {
		return protocol.Head{}, &Gap{last.Manifest.EndHeight, last.BatchID, nil, err}
	}
	return head, nil
}

// replayBatch replays one Batch of a settlement on the installed parent its
// Manifest names. The recovered records must match the Manifest's replay
// commitment, and the installed head at its last height must be the block the
// Manifest registered. This is everything a Batch inside a settlement can be
// checked against; the caller compares the settlement's endpoint with Accepted.
func replayBatch(ctx context.Context, image *genesis.Image, n *metisnode.Node, history string, batch publication.Batch, recovery *publication.Evidence, acceptedID common.Hash, read BlobReader, penalties publication.PenaltyRange, native string) *Gap {
	m := batch.Manifest
	bad := func(height uint64, blobIndex *int, cause error) *Gap {
		return &Gap{height, batch.BatchID, blobIndex, cause}
	}
	source, err := n.History().InstalledPublication(m.StartHeight - 1)
	if err != nil || source == nil {
		return bad(m.StartHeight, nil, errors.Join(err, errors.New("unavailable Batch parent publication")))
	}
	if source.Head.BlockID != m.ParentBlockID {
		return bad(m.StartHeight, nil, &Conflict{Height: m.StartHeight - 1, InstalledBlockID: source.Head.BlockID,
			PublishedBlockID: m.ParentBlockID, Reason: "accepted publication differs from the installed parent"})
	}
	records, keys, err := da.RecoverLocatedBatch(m, batch.BlobVersionedHashes, image.Schedule, source.AnchorRoot, func(i int) (da.MatchedBlob, error) {
		if err := ctx.Err(); err != nil {
			return da.MatchedBlob{}, err
		}
		return read(batch, i)
	})
	if err != nil {
		if pos, ok := errors.AsType[*da.BlobError](err); ok {
			return bad(m.StartHeight, new(pos.Index), err)
		}
		return bad(m.StartHeight, nil, err)
	}
	for id, key := range keys {
		if err := n.History().RetainPublicKey(protocol.KeyRecord{Algorithm: key.Algorithm, KeyID: id}, key.PublicKey); err != nil {
			return bad(m.StartHeight, nil, err)
		}
	}
	for i := range records {
		h := m.StartHeight + uint64(i)
		if err := apply(ctx, n, history, &records[i], recovery, acceptedID, penalties, native); err != nil {
			return bad(h, nil, err)
		}
	}
	head, err := n.Records().InstalledHeadAt(m.EndHeight)
	if err != nil || head.H != m.EndHeight || head.BlockID != m.LastBlockID {
		return bad(m.EndHeight, nil, errors.Join(err, errors.New("replayed Batch differs from its registered last block")))
	}
	return nil
}

// Apply compares any installed signed or unsigned prefix before replaying new
// heights. An explicit supplement is authoritative even on an overlap.
func Apply(ctx context.Context, n *metisnode.Node, history string, entry *da.ReplayEntry, recovery *publication.Evidence, acceptedID common.Hash) error {
	return apply(ctx, n, history, entry, recovery, acceptedID, publication.PenaltyRange{}, "")
}

func apply(ctx context.Context, n *metisnode.Node, history string, entry *da.ReplayEntry, recovery *publication.Evidence, acceptedID common.Hash, penalties publication.PenaltyRange, native string) error {
	input := &entry.PublicReplay
	height := input.Header().Height
	overlap := height <= n.Head().H
	if overlap {
		if err := matchInstalled(n, input); err != nil {
			return err
		}
	}
	src, err := ReadHistory(history, height)
	if err != nil {
		return err
	}
	if overlap {
		// Preserve existing native material. Only fill a genuine gap in
		// the finalized workspace, never in a transient Safe verification.
		if src != nil && recovery != nil {
			has, err := n.History().HasNativeSource(height)
			if err != nil {
				return err
			}
			if !has {
				return n.RestoreHistoryCoverage(height, src)
			}
		}
		if src != nil || recovery == nil {
			return n.ObserveReplayHistory(input, src)
		}
		return nil
	}
	viaDA := src == nil && recovery != nil
	if !viaDA {
		if err := n.StageReplayHistory(src, input); err != nil {
			return err
		}
	}
	read := func(h uint64) (storage.ReplayBundle, error) { return ReadNativePenalty(native, h) }
	if viaDA {
		return n.ApplyRecoveredReplay(ctx, input, entry.Anchor, recovery, acceptedID, read)
	}
	return n.ApplyPublishedReplay(ctx, input, penalties, read)
}

// ReadNativePenalty deliberately reads only the signed record and native
// witness. An adjacent history file cannot substitute for the selected Source.
func ReadNativePenalty(dir string, height uint64) (b storage.ReplayBundle, err error) {
	if dir == "" {
		return b, protocol.ErrMissingCandidate
	}
	disk, err := os.OpenRoot(dir)
	if errors.Is(err, os.ErrNotExist) {
		return b, errors.Join(protocol.ErrMissingCandidate, err)
	}
	if err != nil {
		return b, err
	}
	defer func() { err = errors.Join(err, disk.Close()) }()
	b.Record, err = disk.ReadFile(fmt.Sprintf("%d.ssz", height))
	if err != nil {
		return b, errors.Join(protocol.ErrMissingCandidate, err)
	}
	b.Witness, err = disk.ReadFile(fmt.Sprintf("%d.witness.rlp", height))
	if err != nil {
		return b, fmt.Errorf("native penalty witness: %w", err)
	}
	return b, nil
}

func matchInstalled(n *metisnode.Node, input *protocol.PublicReplay) error {
	height := input.Header().Height
	installed, err := n.Records().InstalledReplay(height)
	if err != nil {
		return err
	}
	if !installed.Public().Equal(*input) {
		// A damaged local opening or two encodings of the same block
		// do not establish a pair of conflicting authenticated blocks.
		id, err := n.Records().BlockIDAt(height)
		if err != nil {
			return err
		}
		local, err := protocol.HashTreeRoot(new(installed.Public().Header()))
		if err != nil || common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(local))) != id {
			return errors.Join(err, errors.New("installed replay header differs from its commit"))
		}
		root, err := protocol.HashTreeRoot(new(input.Header()))
		if err != nil {
			return err
		}
		incoming := common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(root)))
		const reason = "installed record differs from accepted replay inputs"
		if incoming == id {
			return errors.New(reason)
		}
		return &Conflict{Height: height, InstalledBlockID: id, PublishedBlockID: incoming, PublishedHeader: new(input.Header()), Reason: reason}
	}
	return nil
}

// Endpoint compares the installed head and Outbox at the
// settlement's last height with its Accepted record.
func Endpoint(n *metisnode.Node, settlement publication.Settlement) (protocol.Head, error) {
	head, match, err := n.History().MatchAnchor(settlement.Accepted.StateAnchor)
	const reason = "replayed endpoint differs from Accepted"
	if err == nil && match == metisnode.AnchorMismatch {
		a := settlement.Accepted
		local, err := n.Records().InstalledHeadAt(a.H)
		if err != nil {
			return protocol.Head{}, err
		}
		conflict := &Conflict{Height: a.H, InstalledBlockID: local.BlockID, PublishedBlockID: a.BlockID, InstalledHead: &local, Reason: reason}
		if local.BlockAnchor() == a.BlockAnchor {
			box, err := n.InstalledOutbox(local)
			if err != nil {
				return protocol.Head{}, err
			}
			conflict.InstalledOutbox = &box
		}
		return protocol.Head{}, conflict
	}
	if err != nil || match != metisnode.AnchorMatched {
		return head, errors.Join(err, errors.New(reason))
	}
	return head, nil
}

// ReadHistory distinguishes an omitted supplement from a damaged one. Only
// the former can leave authentication to another source.
func ReadHistory(dir string, height uint64) (*l1source.History, error) {
	if dir == "" {
		return nil, nil
	}
	src, err := jsonfile.Read[l1source.History](filepath.Join(dir, fmt.Sprintf("%d.history.json", height)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &src, nil
}
