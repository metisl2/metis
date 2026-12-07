package l1sync

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/metisl2/metis/l1source"
)

func (s *Sync) safeHead(ctx context.Context, left, right *ethclient.Client, finalized l1source.Anchor) (*types.Header, error) {
	a, err := s.primary.SettlementHead(ctx, left, s.authority, true)
	if err != nil {
		return nil, err
	}
	b, err := s.independent.SettlementHead(ctx, right, s.authority, true)
	if err != nil {
		return nil, err
	}
	shared, err := commonSafePrefix(ctx, left, right, min(a.Number.Uint64(), b.Number.Uint64()), finalized)
	if err != nil {
		return nil, err
	}
	// The lookups above can span a fork choice change. Recheck the CL-bound
	// endpoints and the chosen prefix before accepting their relationship.
	for _, pair := range []struct {
		el   *ethclient.Client
		head *types.Header
	}{{left, a}, {right, b}} {
		h, err := atNumber(ctx, pair.el, pair.head.Number.Uint64())
		if err != nil {
			return nil, err
		}
		if h.Hash() != pair.head.Hash() {
			return nil, l1source.ErrReferencePending
		}
	}
	ok, err := canonicalOn(ctx, point(shared), left, right)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, l1source.ErrReferencePending
	}
	return shared, nil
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

func (s *Sync) invalidateDA() error {
	if err := s.setDA(l1Point{}, nil, nil); err != nil {
		return err
	}
	return nil
}

func zeroPoint(p l1Point) bool { return p.Hash == (common.Hash{}) }
