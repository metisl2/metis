package chainview

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/storage"
)

// ExecutionWitness returns the archived EL witness for an installed NORMAL.
func (n *View) ExecutionWitness(ctx context.Context, h *types.Header) (*stateless.ExtWitness, error) {
	if h.SlotNumber == nil || h.Number.Uint64() == n.ExecutionChain().GenesisHeight() {
		return nil, errors.New("genesis has no execution witness")
	}
	if *h.SlotNumber > n.head.H || h.Number.Uint64() > n.head.E {
		return nil, errors.New("unpublished execution block")
	}
	height := *h.SlotNumber
	raw, err := storage.ReadWitness(ctx, n.cl, height)
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return nil, cause
		}
		available, hasErr := n.cl.Has(storage.WitnessKey(height))
		if hasErr == nil && !available {
			through, progressErr := n.backend.WitnessPrunedThrough()
			if progressErr == nil && height <= through {
				return nil, execution.HistoryUnavailable("execution witness", "H", through+1)
			}
			return nil, &execution.MissingHistory{Kind: "execution witness", Unit: "H", Height: height}
		}
		return nil, err
	}
	var w consensus.Witness
	if err := rlp.DecodeBytes(raw, &w); err != nil {
		return nil, err
	}
	if w.EL == nil || len(w.EL.Headers) == 0 || w.EL.Headers[0].Hash() != h.ParentHash {
		return nil, errors.New("archived witness parent differs from installed block")
	}
	return w.EL.ToExtWitness(), nil
}

// TransactionPrefixWitness replays installed user transactions against a private interval state.
func (n *View) TransactionPrefixWitness(ctx context.Context, h *types.Header, count uint64) (*execution.TransactionInterval, error) {
	chain := n.ExecutionChain()
	if h.Number.Uint64() == chain.GenesisHeight() {
		return nil, errors.New("genesis has no transaction prefix")
	}
	if first := n.backend.EarliestExecutionState() + 1; h.Number.Uint64() < first {
		return nil, execution.HistoryUnavailable("transaction prefix", "E", first)
	}
	receipts, txs, err := chain.BlockReceipts(h)
	if err != nil {
		return nil, err
	}
	if count == 0 || count > uint64(len(txs)) {
		return nil, execution.ErrInvalidTransactionPrefix
	}
	db, parent, frozen, err := n.normalReplayState(ctx, chain, h)
	if err != nil {
		return nil, err
	}
	_, profile := n.image.ProfilesAt(*h.SlotNumber)
	return execution.TransactionPrefix(ctx, chain, db, parent, h, frozen, profile, txs[:count], receipts[:count])
}
