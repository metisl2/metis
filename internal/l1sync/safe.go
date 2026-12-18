package l1sync

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
)

type settlementReference struct {
	l1source.Reference
	el *ethclient.Client
}

func commonSafeHead(ctx context.Context, authority l1source.Authority, finalized l1source.Anchor, left, right settlementReference) (*types.Header, error) {
	a, err := left.SettlementHead(ctx, left.el, authority, true)
	if err != nil {
		return nil, err
	}
	b, err := right.SettlementHead(ctx, right.el, authority, true)
	if err != nil {
		return nil, err
	}
	shared, err := commonSafePrefix(ctx, left.el, right.el, min(a.Number.Uint64(), b.Number.Uint64()), finalized)
	if err != nil {
		return nil, err
	}
	// The lookups above can span a fork choice change. Recheck the CL-bound
	// endpoints and the chosen prefix before accepting their relationship.
	for _, pair := range []struct {
		el   *ethclient.Client
		head *types.Header
	}{{left.el, a}, {right.el, b}} {
		h, err := atNumber(ctx, pair.el, pair.head.Number.Uint64())
		if err != nil {
			return nil, err
		}
		if h.Hash() != pair.head.Hash() {
			return nil, l1source.ErrReferencePending
		}
	}
	ok, err := canonicalOn(ctx, point(shared), left.el, right.el)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, l1source.ErrReferencePending
	}
	return shared, nil
}

func confirmSafeView(ctx context.Context, authority l1source.Authority, finalized l1source.Anchor, left, right settlementReference, at l1Point) error {
	end, err := commonSafeHead(ctx, authority, finalized, left, right)
	if err != nil {
		return err
	}
	confirmed, err := continuesView(ctx, at, point(end), left.el, right.el)
	if err != nil {
		return err
	}
	if !confirmed {
		return fmt.Errorf("%w: common Ethereum Safe view changed", l1source.ErrReferencePending)
	}
	return nil
}

func commonSafePrefix(ctx context.Context, left, right *ethclient.Client, top uint64, finalized l1source.Anchor) (*types.Header, error) {
	base := finalized.Number
	if top < base {
		return nil, fmt.Errorf("%w: Safe view behind authenticated finality", l1source.ErrReferencePending)
	}
	anchor, err := commonHeaderAt(ctx, left, right, base)
	if err != nil {
		return nil, err
	}
	if anchor == nil || anchor.Hash() != finalized.Execution {
		return nil, fmt.Errorf("%w: Safe references disagree with authenticated finality", l1source.ErrReferencePending)
	}
	shared, err := commonHeaderAt(ctx, left, right, top)
	if err != nil || shared != nil {
		return shared, err
	}
	// Both canonical histories are contiguous. Find their last common
	// execution block between the authentic finalized block and Safe.
	shared = anchor
	for top-base > 1 {
		mid := base + (top-base)/2
		h, err := commonHeaderAt(ctx, left, right, mid)
		if err != nil {
			return nil, err
		}
		if h == nil {
			top = mid
		} else {
			base, shared = mid, h
		}
	}
	return shared, nil
}

func commonHeaderAt(ctx context.Context, left, right *ethclient.Client, height uint64) (*types.Header, error) {
	l, err := atNumber(ctx, left, height)
	if err != nil {
		return nil, err
	}
	r, err := atNumber(ctx, right, height)
	if err != nil {
		return nil, err
	}
	if l.Hash() != r.Hash() {
		return nil, nil
	}
	return l, nil
}

func canonicalOn(ctx context.Context, at l1Point, refs ...*ethclient.Client) (bool, error) {
	var fetchErr error
	for _, el := range refs {
		h, err := atNumber(ctx, el, at.Number)
		if err != nil {
			fetchErr = errors.Join(fetchErr, err)
			continue
		}
		if h.Hash() != at.Hash {
			return false, nil
		}
	}
	return fetchErr == nil, fetchErr
}

// Resample the previous view after sampling its replacement. L1 can switch
// branches while the previously published view is canonical at poll start.
func continuesView(ctx context.Context, previous, replacement l1Point, refs ...*ethclient.Client) (bool, error) {
	if zeroPoint(previous) || previous.Number > replacement.Number {
		return false, nil
	}
	if previous.Number == replacement.Number {
		return previous == replacement, nil
	}
	return canonicalOn(ctx, previous, refs...)
}

func zeroPoint(p l1Point) bool { return p.Hash == (common.Hash{}) }

func (s *Sync) PollSafe(ctx context.Context) (err error) {
	// A Safe view is revocable. Clear it if its current confirmation or the
	// authenticated Accepted record cannot be reproduced.
	defer func() {
		if err != nil && !zeroPoint(s.safe) {
			err = errors.Join(err, s.publishSafe(l1Point{}, protocol.Head{}, nil, common.Hash{}))
		}
	}()
	finalized, err := s.finalizedAnchor()
	if err != nil {
		return err
	}
	left, err := openExecution(ctx, s.primary)
	if err != nil {
		return err
	}
	defer left.Close()
	right, err := openExecution(ctx, s.independent)
	if err != nil {
		return err
	}
	defer right.Close()
	a, b := settlementReference{s.primary, left}, settlementReference{s.independent, right}
	header, err := commonSafeHead(ctx, s.authority, finalized, a, b)
	if err != nil {
		return err
	}
	at := point(header)
	local := s.node.History().Head()
	if at == s.safe && local == s.safeLocal {
		return nil
	}
	if at.Number < s.route.FromBlock {
		return s.publishSafe(at, local, nil, common.Hash{})
	}

	chosen, chosenID, err := s.safeAccepted(ctx, left, header)
	if err != nil {
		return err
	}
	if err := confirmSafeView(ctx, s.authority, finalized, a, b, at); err != nil {
		return err
	}
	return s.publishSafe(at, local, chosen, chosenID)
}

func (s *Sync) safeAccepted(ctx context.Context, left *ethclient.Client, header *types.Header) (*checkpoint.VerifiedAccepted, common.Hash, error) {
	at := point(header)
	proxy, implementation, err := s.route.proofs(ctx, left, at.Hash, checkpoint.AcceptedProofSlots(0))
	if err != nil {
		return nil, common.Hash{}, err
	}
	height, err := checkpoint.VerifyLatestAcceptedAt(header.Root, s.route.AcceptedRoute, proxy, implementation)
	if err != nil {
		return nil, common.Hash{}, err
	}
	var chosen *checkpoint.VerifiedAccepted
	var chosenID common.Hash
	// Where to search the logs back from: the block of the settlement before.
	from := at.Number
	for height > 0 {
		proof, impl, err := s.route.proofs(ctx, left, at.Hash, checkpoint.AcceptedProofSlots(height))
		if err != nil {
			return nil, common.Hash{}, err
		}
		record, id, err := checkpoint.VerifyAcceptedAt(header.Root, s.route.AcceptedRoute, height, proof, impl)
		if err != nil {
			return nil, common.Hash{}, err
		}
		match, err := s.matchesInstalledSafe(record)
		if err != nil {
			return nil, common.Hash{}, err
		}
		if match {
			chosen, chosenID = &record, id
			break
		}
		start, block, err := s.route.settlementStart(ctx, left, from, id, record.BatchID, height)
		if err != nil {
			return nil, common.Hash{}, err
		}
		height, from = start-1, block
	}
	return chosen, chosenID, nil
}

func (s *Sync) matchesInstalledSafe(record checkpoint.VerifiedAccepted) (bool, error) {
	view, release := s.openHistory()
	defer release()
	if record.H > view.Head().H {
		return false, nil
	}
	if base, ok := view.SnapshotHead(); ok && record.H < base.H {
		if first := view.Records().FirstRecord(); first == 0 || record.H < first {
			return false, nil
		}
	}
	h, err := view.Records().InstalledHeadAt(record.H)
	if err != nil {
		return false, err
	}
	record.Time = h.Time
	if record.Head != h {
		return false, nil
	}
	outbox, err := view.InstalledOutbox(h)
	return outbox == record.Outbox, err
}

func (s *Sync) publishSafe(at l1Point, local protocol.Head, record *checkpoint.VerifiedAccepted, id common.Hash) error {
	var head *protocol.Head
	var outbox *protocol.OutboxCheckpoint
	if record != nil {
		head, outbox = &record.Head, &record.Outbox
	}
	if err := s.publish(func(v *protocol.SettlementView) {
		v.SafeView, v.Safe, v.SafeID, v.SafeOutbox = at.Hash, head, id, outbox
	}); err != nil {
		return err
	}
	s.safe, s.safeLocal = at, local
	return nil
}
