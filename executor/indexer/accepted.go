package indexer

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
)

// MatchAccepted compares every field in the verified postAnchor. Accepted does
// not carry a timestamp; its BlockID commits to the time in the result header.
func (s Snapshot) MatchAccepted(a checkpoint.VerifiedAccepted) error {
	h := s.Head
	h.Time = 0
	if h != a.Head || s.Checkpoint != a.Outbox {
		return errors.New("indexed history differs from verified Accepted postAnchor")
	}
	return nil
}

// MatchFinalized is only for independently verified native evidence. A
// tentative L1 branch may disagree with the index without freezing archival.
func (s Snapshot) MatchFinalized(a checkpoint.VerifiedAccepted) error {
	if err := s.MatchAccepted(a); err != nil {
		return fmt.Errorf("%w at H%d (indexed %s, Accepted %s): %w", l1source.ErrFinalityConflict, a.H, s.Head.BlockID, a.BlockID, err)
	}
	return nil
}

// Accepted headers are traversed backwards before advancing a single cursor.
// Their SSZ commitments authenticate intermediate heads the primary does not yet know.
func acceptedHeaders(ctx context.Context, archive *gethrpc.Client, image *genesis.Image, base protocol.Head, target checkpoint.VerifiedAccepted) ([]protocol.Head, error) {
	var reverse []protocol.Head
	blockDomain := protocol.BlockIDDomain(image.ConsensusProfile().BlockDomain)
	id := target.BlockID
	for n := target.H; n > base.H; n-- {
		var hdr *protocol.ResultHeader
		if err := archive.CallContext(ctx, &hdr, "metis_getOutboxHistoryHeader", hexutil.Uint64(n)); err != nil {
			return nil, err
		}
		if hdr == nil || hdr.Height != n || (n == target.H && hdr.ConsensusRoot != target.ConsensusRoot) {
			return nil, errors.New("incomplete Accepted consensus ancestry")
		}
		r, err := protocol.HashTreeRoot(hdr)
		if err != nil {
			return nil, err
		}
		if common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(r), blockDomain)) != id {
			return nil, errors.New("wrong header in Accepted consensus ancestry")
		}
		h := protocol.Head{H: n, BlockID: id, ConsensusRoot: hdr.ConsensusRoot, ExecutionHash: hdr.ExecutionHash}
		if n == target.H {
			h.E, h.ExecutionRoot = target.E, target.ExecutionRoot
		}
		if n == target.H && h != target.Head {
			return nil, errors.New("archive header differs from Accepted postAnchor")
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
// independently authenticated concrete Accepted. The caller verifies finality.
func (x *Index) SyncAccepted(ctx context.Context, image *genesis.Image, archive *gethrpc.Client, target checkpoint.VerifiedAccepted) (Snapshot, error) {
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
		return s, s.MatchFinalized(target)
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
	return x.applyAcceptedRange(ctx, image, archive, p, heads, target)
}

func (x *Index) applyAcceptedRange(ctx context.Context, image *genesis.Image, archive *gethrpc.Client, p position, heads []protocol.Head, target checkpoint.VerifiedAccepted) (Snapshot, error) {
	_, dispatcher := image.RefundDispatchers()
	frozen := image.FrozenExecution()
	for i, h := range slices.Backward(heads) {
		b, err := readOutboxBlock(ctx, archive, hexutil.Uint64(h.H))
		if err != nil {
			return p.Snapshot, err
		}
		if i != 0 {
			h, err = resolveHistoricalExecution(h, p.Head, b.Header)
			if err != nil {
				return p.Snapshot, err
			}
		}
		if b.Head != h {
			return p.Snapshot, errors.New("archive block differs from authenticated ancestry")
		}
		domain, capacity, _ := image.OutboxProfile(h.E)
		if i == 0 {
			if err = checkAcceptedOutbox(frozen.OutboxDomainAt(h.E), p.Checkpoint, b, target.Outbox); err != nil {
				return p.Snapshot, err
			}
		}
		if err = x.apply(p, b, domain, capacity, frozen.Outbox, dispatcher); err != nil {
			return p.Snapshot, err
		}
		p, err = x.cursor()
		if err != nil {
			return Snapshot{}, err
		}
	}
	return p.Snapshot, p.MatchFinalized(target)
}

// Intermediate ResultHeaders commit to the execution hash. Recover the rest
// of the execution anchor from the matching header or inherit it from the parent.
func resolveHistoricalExecution(head, parent protocol.Head, header *types.Header) (protocol.Head, error) {
	if header == nil {
		head.E, head.ExecutionRoot = parent.E, parent.ExecutionRoot
		return head, nil
	}
	if header.Number == nil || !header.Number.IsUint64() || header.Hash() != head.ExecutionHash {
		return protocol.Head{}, errors.New("invalid historical execution header")
	}
	head.E, head.ExecutionRoot = header.Number.Uint64(), header.Root
	return head, nil
}

func checkAcceptedOutbox(domain common.Hash, parent protocol.OutboxCheckpoint, b *metisrpc.OutboxBlock, expected protocol.OutboxCheckpoint) error {
	outbox := parent
	if b.Header != nil {
		var err error
		outbox, err = protocol.OutboxFromRequests(b.Requests, domain)
		if err != nil {
			return err
		}
	}
	if outbox != expected {
		return errors.New("archive checkpoint differs from Accepted")
	}
	return nil
}
