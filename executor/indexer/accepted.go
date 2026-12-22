package indexer

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
)

// MatchAccepted compares every field in the verified postAnchor. Accepted does
// not carry a timestamp; its BlockID commits to the time in the result header.
func (s Snapshot) MatchAccepted(a checkpoint.VerifiedAccepted) error {
	if s.Head.Anchor(s.Checkpoint) != a.StateAnchor {
		return errors.New("indexed history differs from verified Accepted postAnchor")
	}
	return nil
}

// MatchFinalized is only for independently verified native evidence. A
// tentative L1 branch may disagree with the index without freezing archival.
func (s Snapshot) MatchFinalized(final l1sync.FinalizedAccepted) error {
	if final.Image() == nil {
		return errors.New("missing finalized Accepted evidence")
	}
	a := final.Record()
	if err := s.MatchAccepted(a); err != nil {
		return fmt.Errorf("%w at H%d (indexed %s, Accepted %s): %w", l1source.ErrFinalityConflict, a.H, s.Head.BlockID, a.BlockID, err)
	}
	return nil
}

// Accepted headers are traversed backwards before advancing a single cursor.
// Their SSZ commitments authenticate intermediate heads the primary does not yet know.
func acceptedHeaders(ctx context.Context, archive *gethrpc.Client, image *genesis.Image, base protocol.Head, target checkpoint.VerifiedAccepted) ([]protocol.Head, error) {
	var reverse []protocol.Head
	id := target.BlockID
	instance := image.NetworkInstanceID()
	for n := target.H; n > base.H; n-- {
		var hdr *protocol.ResultHeader
		if err := archive.CallContext(ctx, &hdr, "metis_getOutboxHistoryHeader", hexutil.Uint64(n)); err != nil {
			return nil, err
		}
		if hdr == nil || hdr.Height != n || hdr.NetworkInstanceID != instance || hdr.Time < hdr.ExecutionTime {
			return nil, errors.New("incomplete Accepted consensus ancestry")
		}
		if _, err := image.Schedule.RequireVersion(hdr.ExecutionTime); err != nil {
			return nil, err
		}
		r, err := protocol.HashTreeRoot(hdr)
		if err != nil {
			return nil, err
		}
		if common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(r))) != id {
			return nil, errors.New("wrong header in Accepted consensus ancestry")
		}
		h := protocol.Head{H: n, BlockID: id, ConsensusRoot: hdr.ConsensusRoot, ExecutionHash: hdr.ExecutionHash}
		if n == target.H {
			h.E, h.ExecutionRoot = target.E, target.ExecutionRoot
			if target.BlockAnchor != h.BlockAnchor() {
				return nil, errors.New("archive header differs from Accepted postAnchor")
			}
		}
		h.Time = hdr.Time
		reverse = append(reverse, h)
		id = hdr.ParentID
	}
	if id != base.BlockID {
		return nil, fmt.Errorf("%w at H%d: verified Accepted parent %s, installed %s", l1source.ErrFinalityConflict, base.H, id, base.BlockID)
	}
	return reverse, nil
}

// SyncAccepted fills the range above an installed primary cursor using an
// endpoint authenticated from a finalized registration and its history.
func (x *Index) SyncAccepted(ctx context.Context, archive *gethrpc.Client, final l1sync.FinalizedAccepted) (Snapshot, error) {
	image, target := final.Image(), final.Record()
	if image == nil {
		return Snapshot{}, errors.New("missing finalized Accepted evidence")
	}
	x.metisMu.Lock()
	defer x.metisMu.Unlock()
	p, err := x.cursor()
	if err != nil {
		return Snapshot{}, err
	}
	if p.Head.H >= target.H {
		s, err := x.At(target.H)
		if err != nil {
			return s, err
		}
		return s, s.MatchFinalized(final)
	}
	if archive == nil {
		return p.Snapshot, errors.New("verified Archive required above primary CommonHead")
	}
	g, err := x.At(0)
	if err != nil {
		return p.Snapshot, err
	}
	if g.Head.BlockID != image.Commitments.GenesisBlockID {
		return p.Snapshot, errors.New("index Genesis mismatch")
	}
	if err = x.checkMetisCursor(p); err != nil {
		return p.Snapshot, err
	}
	heads, err := acceptedHeaders(ctx, archive, image, p.Head, target)
	if err != nil {
		return p.Snapshot, err
	}
	return x.applyAcceptedRange(ctx, archive, p, heads, final)
}

func (x *Index) applyAcceptedRange(ctx context.Context, archive *gethrpc.Client, p position, heads []protocol.Head, final l1sync.FinalizedAccepted) (Snapshot, error) {
	source := metisSource(final.Image())
	target := final.Record()
	for i, h := range slices.Backward(heads) {
		b, err := readOutboxBlock(ctx, archive, hexutil.Uint64(h.H))
		if err != nil {
			return p.Snapshot, err
		}
		observed := b.Head
		var expected *protocol.OutboxCheckpoint
		if i == 0 {
			expected = &target.Outbox
		} else {
			// Intermediate ResultHeaders commit to ExecutionHash. Compare only
			// their fields here. apply checks the original E and ExecutionRoot
			// against that hash's header or the unchanged CL-only parent.
			observed.E, observed.ExecutionRoot = 0, common.Hash{}
		}
		if observed != h {
			return p.Snapshot, errors.New("archive block differs from authenticated ancestry")
		}
		if err = x.apply(p, b, source, expected); err != nil {
			return p.Snapshot, err
		}
		p, err = x.cursor()
		if err != nil {
			return Snapshot{}, err
		}
	}
	return p.Snapshot, p.MatchFinalized(final)
}
