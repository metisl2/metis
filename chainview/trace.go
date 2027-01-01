package chainview

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	elstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// TraceTransaction replays the installed prefix through the selected transaction.
func (n *View) TraceTransaction(ctx context.Context, hash common.Hash, hooks *tracing.Hooks) error {
	tx, h, index, err := n.ExecutionChain().PublishedTransaction(hash)
	if err != nil {
		return err
	}
	if tx == nil {
		return errors.New("unknown installed transaction")
	}
	_, err = n.ReplayTransactions(ctx, h, new(index+1), func(i int, tx *types.Transaction) (*tracing.Hooks, func() error, error) {
		if uint64(i) != index { // #nosec G115 -- i is an index in the transaction slice.
			return nil, nil, nil
		}
		if tx.Hash() != hash {
			return nil, nil, errors.New("trace transaction index mismatch")
		}
		return hooks, nil, nil
	})
	return err
}

// ReplayTransactions opens the installed NORMAL prestate and runs either the
// entire user sequence or the first count transactions on disposable state.
func (n *View) ReplayTransactions(ctx context.Context, h *types.Header, count *uint64, trace execution.TransactionTrace) (*elstate.StateDB, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	chain := n.ExecutionChain()
	if h.Number.Uint64() == chain.GenesisHeight() {
		return nil, errors.New("genesis is not traceable")
	}
	if first := n.backend.EarliestExecutionState() + 1; h.Number.Uint64() < first {
		return nil, execution.HistoryUnavailable("trace", "E", first)
	}
	receipts, txs, err := chain.BlockReceipts(h)
	if err != nil {
		return nil, err
	}
	if len(txs) == 0 {
		if chain.GetBlock(h.Hash(), h.Number.Uint64()) == nil {
			return nil, storage.ErrBodyUnavailable
		}
		if count == nil {
			return nil, nil
		}
	}
	if count != nil {
		if *count > uint64(len(txs)) {
			return nil, errors.New("trace transaction prefix out of range")
		}
		txs, receipts = txs[:*count], receipts[:*count]
	}
	db, parent, frozen, err := n.normalReplayState(ctx, chain, h)
	if err != nil {
		return nil, err
	}
	if err := execution.ReplayTransactions(ctx, chain, db, parent, h, frozen, txs, receipts, trace); err != nil {
		return nil, err
	}
	return db, nil
}

// normalReplayState reconstructs the inputs to BeginNormal from the installed
// NORMAL and its installed native and execution parents.
func (n *View) normalReplayState(ctx context.Context, chain execution.Chain, h *types.Header) (*elstate.StateDB, *types.Header, execution.NormalContext, error) {
	var frozen execution.NormalContext
	if h.SlotNumber == nil {
		return nil, nil, frozen, errors.New("trace installed slot unavailable")
	}
	record, err := n.InstalledReplay(*h.SlotNumber)
	if err != nil {
		return nil, nil, frozen, fmt.Errorf("trace installed record unavailable: %w", err)
	}
	if record.Header.ExecutionHash != h.Hash() || record.BuildContext().Parent.ExecutionHash != h.ParentHash {
		return nil, nil, frozen, errors.New("trace history differs from installed block")
	}
	native, err := n.backend.NativeAtHead(record.BuildContext().Parent)
	if err != nil {
		return nil, nil, frozen, err
	}
	parent := n.GetHeader(h.ParentHash, h.Number.Uint64()-1)
	if parent == nil {
		return nil, nil, frozen, errors.New("trace execution parent unavailable")
	}
	db, err := chain.StateAtContext(ctx, parent.Root, parent.Number)
	if err != nil {
		return nil, nil, frozen, err
	}
	source, raw, err := n.OpenExecutionPublication(parent)
	if err != nil {
		return nil, nil, frozen, err
	}
	frozen = n.image.FrozenExecution()
	frozen.PenaltyGwei = native.Custody.PendingPenaltyGwei
	frozen.Price = uint256.NewInt(native.DA.Price(source.BaseFee, source.BlobBaseFee))
	frozen.OriginStorageRoot = db.GetStorageRoot(frozen.Origin)
	frozen.ParentProjection, err = n.ParentProjection(parent, source.AnchorRoot, raw)
	return db, parent, frozen, err
}

func (n *View) TraceProjection(parent *types.Header) ([]byte, error) {
	current, err := n.publicationAt(parent)
	if err != nil {
		return nil, err
	}
	return n.ParentProjection(parent, current, nil)
}

func (n *View) ParentProjection(parent *types.Header, current common.Hash, input []byte) ([]byte, error) {
	if n.base != nil && parent.Hash() == n.base.ExecutionHash {
		source := n.base
		if source.Applied == source.Root {
			return nil, nil
		}
		return n.image.ParentProjection(source.Anchor), nil
	}
	if parent.Number.Uint64() == n.image.Execution.Number {
		return nil, nil
	}
	older := n.GetHeader(parent.ParentHash, parent.Number.Uint64()-1)
	if older == nil {
		return nil, errors.New("trace source parent unavailable")
	}
	applied, err := n.publicationAt(older)
	if err != nil || current == applied {
		return nil, err
	}
	if input == nil {
		input, err = n.image.ReadAnchorInput(n.cl, current)
		if err != nil {
			return nil, err
		}
	}
	return genesis.HistoricalProjection(input, current)
}

// PublicationOrigin returns a pinned root or the slot of the Replay
// that produced the installed EL block. A caller resolving a slot must
// authenticate its Replay and match the block's execution hash.
func (n *View) PublicationOrigin(head protocol.Head) (common.Hash, *uint64, error) {
	h, _, err := n.installedExecutionHeader(head)
	if err != nil {
		return common.Hash{}, nil, err
	}
	return n.publicationOrigin(h)
}

func (n *View) publicationOrigin(h *types.Header) (common.Hash, *uint64, error) {
	if n.base != nil && h.Hash() == n.base.ExecutionHash {
		return n.base.Root, nil, nil
	}
	// The imported block can precede the current state checkpoint. Its
	// producing slot has no local Replay, including for inherited heads.
	if n.base != nil && n.historyBase != nil && h.Hash() == n.historyBase.ExecutionHash {
		return n.base.HistoryRoot, nil, nil
	}
	if h.Number.Uint64() == n.image.Execution.Number {
		return n.anchorRoot, nil, nil
	}
	if h.SlotNumber == nil {
		return common.Hash{}, nil, errors.New("source execution slot unavailable")
	}
	return common.Hash{}, h.SlotNumber, nil
}

func (n *View) publicationAt(h *types.Header) (common.Hash, error) {
	root, slot, err := n.publicationOrigin(h)
	if err != nil || slot == nil {
		return root, err
	}
	r, err := n.InstalledReplay(*slot)
	if err != nil {
		return common.Hash{}, err
	}
	if r.Header.ExecutionHash != h.Hash() {
		return common.Hash{}, errors.New("source execution block mismatch")
	}
	return r.BuildContext().PublicationPlan, nil
}

// SystemCalls traces the installed Metis system calls for one consensus height.
func (n *View) SystemCalls(ctx context.Context, height uint64) (*execution.SystemCalls, error) {
	if height > n.head.H {
		return nil, nil
	}
	result := &execution.SystemCalls{Calls: []execution.SystemCall{}}
	if height == 0 {
		head, err := n.InstalledHeadAt(height)
		if err != nil {
			return nil, err
		}
		result.Head = head
		return result, nil
	}
	r, err := n.InstalledReplay(height)
	if err != nil {
		return nil, err
	}
	result.Head, err = n.HeadAt(r.Header)
	if err != nil {
		return nil, err
	}
	if protocol.CommitResult(r.Header.Kind) != protocol.Normal {
		return result, nil
	}
	result.Calls, err = n.backend.ReplaySystemCalls(ctx, &r)
	return result, err
}
