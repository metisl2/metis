// Package settled restores a caller-authenticated settlement in an isolated
// node. Source fallback, workspace publication and checkpointing stay outside.
package settled

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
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
	Height           uint64
	InstalledBlockID common.Hash
	PublishedBlockID common.Hash
	PublishedHeader  *protocol.ResultHeader     `json:",omitempty"`
	InstalledHead    *protocol.Head             `json:",omitempty"`
	InstalledOutbox  *protocol.OutboxCheckpoint `json:",omitempty"`
	Reason           string
}

func (c *Conflict) Error() string { return c.Reason }

// BlobReader fetches one position in a caller-authenticated publication.
type BlobReader func(publication.Batch, int) (da.MatchedBlob, error)

// Restore replays the settlement's Batches in order and then compares
// the installed head and Outbox with its Accepted endpoint. Only the end of
// the last Batch has an Accepted record. The Batches before it are bound by
// their own Manifests in replayBatch, and by the endpoint comparison through
// the chain of parent BlockIDs that leads to it.
func Restore(ctx context.Context, image *genesis.Image, n *metisnode.Node, history string, settlement publication.Settlement, read BlobReader) (protocol.Head, *Gap) {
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
	unsigned := settlement.AllowsUnsigned()
	for _, batch := range settlement.Batches {
		if gap := replayBatch(ctx, image, n, history, batch, read, unsigned); gap != nil {
			return protocol.Head{}, gap
		}
	}
	head, err := Endpoint(ctx, n, settlement)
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
func replayBatch(ctx context.Context, image *genesis.Image, n *metisnode.Node, history string, batch publication.Batch, read BlobReader, unsigned bool) *Gap {
	m := batch.Manifest
	bad := func(height uint64, blobIndex *int, cause error) *Gap {
		return &Gap{height, batch.BatchID, blobIndex, cause}
	}
	records, keys, err := da.RecoverLocatedBatch(m, batch.BlobVersionedHashes, image.Schedule, func(i int) (da.MatchedBlob, error) {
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
	parent, err := n.Records().WithContext(ctx).BlockIDAt(m.StartHeight - 1)
	if err != nil {
		return bad(m.StartHeight, nil, err)
	}
	if parent != m.ParentBlockID {
		return bad(m.StartHeight, nil, &Conflict{Height: m.StartHeight - 1, InstalledBlockID: parent,
			PublishedBlockID: m.ParentBlockID, Reason: "accepted publication differs from the installed parent"})
	}
	for id, key := range keys {
		if err := n.History().RetainPublicKey(protocol.KeyRecord{Algorithm: key.Algorithm, KeyID: id}, key.PublicKey); err != nil {
			return bad(m.StartHeight, nil, err)
		}
	}
	for i := range records {
		h := m.StartHeight + uint64(i)
		if !unsigned && h > n.Head().H {
			if err := ImportSigned(ctx, n, history, history, h, &records[i]); err != nil {
				return bad(h, nil, err)
			}
		} else if err := Apply(ctx, n, history, h, &records[i]); err != nil {
			return bad(h, nil, err)
		}
	}
	head, err := n.Records().WithContext(ctx).InstalledHeadAt(m.EndHeight)
	if err != nil || head.H != m.EndHeight || head.BlockID != m.LastBlockID {
		return bad(m.EndHeight, nil, errors.Join(err, errors.New("replayed Batch differs from its registered last block")))
	}
	return nil
}

// Compare any installed signed or unsigned prefix before replaying new heights.
func Apply(ctx context.Context, n *metisnode.Node, history string, height uint64, input *protocol.ReplayRecord) error {
	if height <= n.Head().H {
		installed, err := n.Records().WithContext(ctx).InstalledReplay(height)
		if err != nil {
			return err
		}
		if !installed.EqualInputs(input) {
			// A damaged local opening or two encodings of the same block
			// do not establish a pair of conflicting authenticated blocks.
			id, err := n.Records().WithContext(ctx).BlockIDAt(height)
			if err != nil {
				return err
			}
			local, err := protocol.HashTreeRoot(&installed.Header)
			if err != nil || common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(local))) != id {
				return errors.Join(err, errors.New("installed replay header differs from its commit"))
			}
			root, err := protocol.HashTreeRoot(&input.Header)
			if err != nil {
				return err
			}
			incoming := common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(root)))
			const reason = "installed record differs from accepted replay inputs"
			if incoming == id {
				return errors.New(reason)
			}
			return &Conflict{Height: height, InstalledBlockID: id, PublishedBlockID: incoming, PublishedHeader: &input.Header, Reason: reason}
		}
		return CheckHistory(ctx, n, history, input)
	}
	if err := StageHistory(n, history, input); err != nil {
		return err
	}
	return n.ApplyAcceptedReplay(ctx, input)
}

// Endpoint compares the installed head and Outbox at the
// settlement's last height with its Accepted record.
func Endpoint(ctx context.Context, n *metisnode.Node, settlement publication.Settlement) (protocol.Head, error) {
	head, match, err := n.History().WithContext(ctx).MatchAnchor(settlement.Accepted.StateAnchor)
	const reason = "replayed endpoint differs from Accepted"
	if err == nil && match == metisnode.AnchorMismatch {
		a := settlement.Accepted
		local, err := n.Records().WithContext(ctx).InstalledHeadAt(a.H)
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

func CheckHistory(ctx context.Context, n *metisnode.Node, dir string, r *protocol.ReplayRecord) error {
	h, err := readHistory(historyFiles(dir), r.Header.Height)
	if err != nil || h == nil {
		return err
	}
	return n.CheckReplayHistory(ctx, h, r)
}

func StageHistory(n *metisnode.Node, dir string, r *protocol.ReplayRecord) error {
	h, err := readHistory(historyFiles(dir), r.Header.Height)
	if err != nil || h == nil {
		return err
	}
	return n.StageReplayHistory(h, r)
}

func historyFiles(dir string) fs.FS {
	if dir == "" {
		return nil
	}
	return os.DirFS(dir)
}

func readHistory(dir fs.FS, height uint64) (*l1source.History, error) {
	raw, err := storage.ReadReplayHistory(dir, height)
	if err != nil || raw == nil {
		return nil, err
	}
	var src l1source.History
	if err := json.Unmarshal(raw, &src); err != nil {
		return nil, err
	}
	return &src, nil
}

// ImportSigned binds the original signature to the recovered inputs before
// staging a new UPDATE or checking the locally installed plan on overlap.
func ImportSigned(ctx context.Context, n *metisnode.Node, signed, history string, height uint64, input *protocol.ReplayRecord) error {
	raw, err := readSignedReplay(signed, height, input)
	if err != nil {
		return err
	}
	if height > n.Head().H {
		err = StageHistory(n, history, input)
	} else {
		err = CheckInstalledHistory(ctx, n, historyFiles(history), height)
	}
	if err != nil {
		return err
	}
	return n.Import(ctx, raw)
}

func readSignedReplay(dir string, height uint64, expected *protocol.ReplayRecord) ([]byte, error) {
	if dir == "" {
		return nil, fmt.Errorf("%w: require signed Archive record at H%d", publication.ErrSignatureAuthPending, height)
	}
	file, err := os.Open(filepath.Join(dir, fmt.Sprintf("%d.ssz", height))) // #nosec G304 -- independent archive selected by operator.
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: missing signed height %d", publication.ErrSignatureAuthPending, height)
	}
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(file, protocol.MaxRecordBytes+1))
	if err := errors.Join(err, file.Close()); err != nil {
		return nil, err
	}
	record, err := protocol.DecodeRecord(raw)
	if err != nil {
		return nil, err
	}
	inputs, err := record.ReplayInputs()
	if err != nil {
		return nil, err
	}
	if !inputs.EqualInputs(expected) {
		return nil, errors.New("signed record differs from published replay inputs")
	}
	return raw, nil
}

// CheckInstalledHistory obtains the plan from the installed record, never
// from the incoming signed carrier. Missing optional openings cost no CL read.
func CheckInstalledHistory(ctx context.Context, n *metisnode.Node, dir fs.FS, height uint64) error {
	src, err := readHistory(dir, height)
	if err != nil || src == nil {
		return err
	}
	record, err := n.Records().WithContext(ctx).InstalledReplay(height)
	if err != nil {
		return err
	}
	return n.CheckReplayHistory(ctx, src, &record)
}

// CheckOverlap still checks explicitly supplied material when a durable
// checkpoint lets us skip downloading the range again.
func CheckOverlap(ctx context.Context, n *metisnode.Node, dir string, b publication.Batch) *Gap {
	for h := b.Manifest.StartHeight; ; h++ {
		if err := CheckInstalledHistory(ctx, n, historyFiles(dir), h); err != nil {
			return &Gap{Height: h, BatchID: b.BatchID, Cause: err}
		}
		if h == b.Manifest.EndHeight {
			return nil
		}
	}
}
