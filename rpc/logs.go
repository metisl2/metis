package rpc

import (
	"context"
	"errors"
	"math"
	"math/big"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/filtermaps"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/internal/gethconfig"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// logIndexSyncTimeout bounds the wait for coverage while the indexer is backfilling.
const logIndexSyncTimeout = 50 * time.Millisecond

func validateLogAddresses(criteria filters.FilterCriteria) error {
	if len(criteria.Addresses) > gethconfig.MaxLogFilterAddresses {
		return errors.New("exceed max addresses or topics per search position")
	}
	return nil
}

// GetLogs searches one installed execution view.
func (a *ethAPI) GetLogs(ctx context.Context, criteria filters.FilterCriteria) ([]*types.Log, error) {
	if err := validateLogAddresses(criteria); err != nil {
		return nil, err
	}
	view := a.read()
	chain := view.ExecutionHistory()
	first, last, err := logRange(chain, criteria)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	logs := []*types.Log{}
	selective := len(criteria.Addresses) > 0 || slices.ContainsFunc(criteria.Topics, func(topics []common.Hash) bool {
		return len(topics) > 0
	})
	if first == last || last == math.MaxUint64 || !selective {
		return scanLogs(ctx, chain, first, last, logs, criteria)
	}
	matcher := view.NewLogMatcher()
	if matcher == nil {
		return scanLogs(ctx, chain, first, last, logs, criteria)
	}
	covered, matches := indexedLogs(ctx, chain, matcher, common.NewRange(first, last-first+1), criteria)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if covered.IsEmpty() {
		return scanLogs(ctx, chain, first, last, logs, criteria)
	}
	if first < covered.First() {
		logs, err = scanLogs(ctx, chain, first, covered.First()-1, logs, criteria)
		if err != nil {
			return nil, err
		}
	}
	logs = append(logs, matches...)
	if covered.AfterLast() <= last {
		return scanLogs(ctx, chain, covered.AfterLast(), last, logs, criteria)
	}
	return logs, nil
}

func indexedLogs(ctx context.Context, chain execution.History, matcher filtermaps.MatcherBackend, requested common.Range[uint64], criteria filters.FilterCriteria) (common.Range[uint64], []*types.Log) {
	defer matcher.Close()
	before, err := syncLogIndex(ctx, matcher)
	if err != nil {
		return common.Range[uint64]{}, nil
	}
	covered := requested.Intersection(before.IndexedBlocks)
	if covered.IsEmpty() {
		return covered, nil
	}
	candidates, err := filtermaps.GetPotentialMatches(ctx, matcher, covered.First(), covered.Last(), criteria.Addresses, criteria.Topics)
	if err != nil {
		return common.Range[uint64]{}, nil
	}
	after, err := syncLogIndex(ctx, matcher)
	if err != nil || after.IndexedView == nil || after.IndexedView.HeadNumber() < covered.Last() ||
		covered.Intersection(after.ValidBlocks).Intersection(after.IndexedBlocks) != covered {
		return common.Range[uint64]{}, nil
	}
	// The last block hash commits to the whole covered prefix.
	header := chain.GetHeaderByNumber(covered.Last())
	if header == nil || header.Hash() != after.IndexedView.BlockId(covered.Last()) {
		return common.Range[uint64]{}, nil
	}
	// Geth only opens receipts for candidates. Check for missing rows even
	// when a covered block yields no candidates and let the scan report errors.
	if !chain.HasLogHistory(ctx, covered) {
		return common.Range[uint64]{}, nil
	}
	return covered, slices.DeleteFunc(candidates, func(log *types.Log) bool {
		return !covered.Includes(log.BlockNumber) || !logMatches(log, criteria)
	})
}

func syncLogIndex(ctx context.Context, matcher filtermaps.MatcherBackend) (filtermaps.SyncRange, error) {
	ctx, cancel := context.WithTimeout(ctx, logIndexSyncTimeout)
	defer cancel()
	return matcher.SyncLogIndex(ctx)
}

func scanLogs(ctx context.Context, chain execution.History, first, last uint64, logs []*types.Log, criteria filters.FilterCriteria) ([]*types.Log, error) {
	for height := first; ; height++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h := chain.GetHeaderByNumber(height)
		if h == nil {
			return nil, storage.ErrInstalledHeaderUnavailable
		}
		receipts, _, err := chain.BlockReceipts(h)
		if err != nil {
			return nil, err
		}
		for _, receipt := range receipts {
			for _, log := range receipt.Logs {
				if logMatches(log, criteria) {
					logs = append(logs, log)
				}
			}
		}
		if height == last {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return logs, nil
}

func logRange(chain execution.History, criteria filters.FilterCriteria) (uint64, uint64, error) {
	if criteria.BlockHash != nil {
		h, err := chain.CanonicalHeaderByHash(*criteria.BlockHash)
		if err != nil {
			return 0, 0, err
		}
		if h == nil {
			return 0, 0, errors.New("unknown execution block")
		}
		return h.Number.Uint64(), h.Number.Uint64(), nil
	}
	head, genesis := chain.ExecutionHeight(), chain.GenesisHeight()
	var view protocol.ExecutionAnchors
	for _, n := range []*big.Int{criteria.FromBlock, criteria.ToBlock} {
		if n != nil && (rpc.BlockNumber(n.Int64()) == rpc.SafeBlockNumber || rpc.BlockNumber(n.Int64()) == rpc.FinalizedBlockNumber) {
			var err error
			view, err = chain.ExecutionAnchors()
			if err != nil {
				return 0, 0, err
			}
			break
		}
	}
	first, err := logHeight(criteria.FromBlock, head, genesis, view)
	if err != nil {
		return 0, 0, err
	}
	last, err := logHeight(criteria.ToBlock, head, genesis, view)
	if err != nil {
		return 0, 0, err
	}
	if first > last || first < genesis || last > head {
		return 0, 0, errors.New("block range outside installed execution history")
	}
	return first, last, nil
}

func logHeight(n *big.Int, head, genesis uint64, view protocol.ExecutionAnchors) (uint64, error) {
	if n == nil {
		return head, nil
	}
	tag := rpc.BlockNumber(n.Int64())
	switch tag {
	case rpc.EarliestBlockNumber:
		return genesis, nil
	case rpc.LatestBlockNumber:
		return head, nil
	case rpc.SafeBlockNumber, rpc.FinalizedBlockNumber:
		return settlementHeight(view, tag)
	case rpc.PendingBlockNumber:
		return 0, errors.New("pending logs unsupported")
	default:
		return n.Uint64(), nil
	}
}

func logMatches(log *types.Log, criteria filters.FilterCriteria) bool {
	if len(criteria.Addresses) > 0 && !slices.Contains(criteria.Addresses, log.Address) || len(criteria.Topics) > len(log.Topics) {
		return false
	}
	for i, allowed := range criteria.Topics {
		if len(allowed) > 0 && !slices.Contains(allowed, log.Topics[i]) {
			return false
		}
	}
	return true
}
