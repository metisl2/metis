package txmanager

import (
	"context"
	"errors"
	"math/big"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// ReconcileOperator permits an explicit Ethereum reconciliation to clear
// an orphaned unknown occupation. The ordinary observation loop never does.
func (m *Manager) ReconcileOperator(ctx context.Context, view View, op Operation) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.domain.AllowReorg || op.Action != ActionReconcile || !op.Apply || op.ID == "" || op.ID != m.OperationID {
		return 0, ErrBusy
	}
	n, err := m.reconcile(ctx, view)
	if err != nil {
		return n, err
	}
	f, err := m.Frozen()
	if err != nil || f == nil {
		return n, err
	}
	if f.Reason != reasonUnknownNonce {
		return n, ErrReorg
	}
	// The local winner can advance the cursor in this very operation.
	advanced := op.Nonce == f.Nonce && n > f.Nonce
	if n != op.Nonce && !advanced {
		return n, ErrUnknownNonce
	}
	present, err := m.contains(ctx, view, Inclusion{Height: f.Height, Block: f.Head})
	if err != nil {
		return n, err
	}
	// A refreshed anchor can contain the now-attributed local winner.
	if present && (!f.RequiresOperator || n <= f.Nonce) {
		return n, ErrUnknownNonce
	}
	if err = m.canonical(ctx, view); err != nil {
		return n, err
	}
	return n, m.db.Delete([]byte(freezeKey), pebble.Sync)
}

// ResolveExternal locates the first canonical block that consumed n. This is
// an offline operator action, never a shortcut in the automatic send loop.
func (m *Manager) ResolveExternal(ctx context.Context, v View, n uint64, verify func(Record, common.Hash) error) (*Inclusion, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	next, err := m.nextNonce()
	if err != nil {
		return nil, err
	}
	if next != n || m.OperationID == "" || verify == nil {
		return nil, ErrBusy
	}
	f, err := m.Frozen()
	if err != nil {
		return nil, err
	}
	if f == nil || f.Nonce != n || f.Reason != reasonUnknownNonce {
		return nil, ErrUnknownNonce
	}
	observed, err := m.chainNonce(ctx, v)
	if err != nil {
		return nil, err
	}
	if v.Block.Number.Uint64() < f.Height {
		return nil, ErrNewView
	}
	if observed <= n {
		return nil, ErrUnknownNonce
	}

	block, err := m.consumingBlock(ctx, v, n)
	if err != nil {
		return nil, err
	}
	r, err := m.Record(n)
	if err != nil && !errors.Is(err, pebble.ErrNotFound) {
		return nil, err
	}
	for _, tx := range block.Transactions() {
		if tx.Nonce() != n {
			continue
		}
		sender, e := types.Sender(types.LatestSignerForChainID(m.domain.ChainID), tx)
		if e != nil || sender != m.domain.Sender {
			continue
		}

		i, e := m.externalInclusion(ctx, block, tx, r)
		if e != nil {
			return nil, e
		}
		if e = verify(r, block.Hash()); e != nil {
			return nil, e
		}
		present, e := m.contains(ctx, v, *i)
		if e != nil {
			return nil, e
		}
		if !present {
			return nil, ErrNewView
		}
		if e = m.canonical(ctx, v); e != nil {
			return nil, e
		}
		r.Included = i
		advance := n + 1
		if e = m.save(n, r, &advance); e != nil {
			return nil, e
		}
		return i, nil
	}
	return nil, ErrUnknownNonce
}

func (m *Manager) consumingBlock(ctx context.Context, v View, n uint64) (*types.Block, error) {
	c, ok := m.chain.(interface {
		BlockByNumber(context.Context, *big.Int) (*types.Block, error)
	})
	if !ok {
		return nil, errors.New("canonical block reader unavailable")
	}
	lo, hi := m.domain.GenesisHeight, v.Block.Number.Uint64()
	for lo < hi {
		mid := lo + (hi-lo)/2
		h, e := m.chain.HeaderByNumber(ctx, new(big.Int).SetUint64(mid))
		if e != nil {
			return nil, e
		}
		x, e := m.chain.NonceAtHash(ctx, m.domain.Sender, h.Hash())
		if e != nil {
			return nil, e
		}
		if x > n {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	block, err := c.BlockByNumber(ctx, new(big.Int).SetUint64(lo))
	if err != nil {
		return nil, err
	}
	return block, nil
}

func (m *Manager) externalInclusion(ctx context.Context, block *types.Block, tx *types.Transaction, r Record) (*Inclusion, error) {
	for _, version := range r.Versions {
		if version.Hash == tx.Hash() {
			return nil, errors.New("known version requires ordinary reconciliation")
		}
	}
	receipt, e := m.chain.TransactionReceipt(ctx, tx.Hash())
	if e != nil {
		return nil, e
	}
	if receipt == nil || receipt.TxHash != tx.Hash() || receipt.BlockHash != block.Hash() || receipt.BlockNumber == nil || receipt.BlockNumber.Cmp(block.Number()) != 0 || !validAmount(receipt.EffectiveGasPrice) || receipt.GasUsed > tx.Gas() || receipt.Status > 1 {
		return nil, errors.New("external receipt mismatch")
	}
	i := &Inclusion{External: true, Hash: tx.Hash(), Height: block.NumberU64(), Block: block.Hash(), BlockTime: block.Time(), Status: receipt.Status, GasUsed: receipt.GasUsed, ExecutionFee: new(big.Int).Mul(receipt.EffectiveGasPrice, new(big.Int).SetUint64(receipt.GasUsed))}
	if tx.Type() == types.BlobTxType {
		if receipt.BlobGasUsed != tx.BlobGas() || !validAmount(receipt.BlobGasPrice) {
			return nil, errors.New("missing external blob charge")
		}
		i.ActualBlobWei = new(big.Int).Mul(receipt.BlobGasPrice, new(big.Int).SetUint64(receipt.BlobGasUsed))
	}
	if !m.domain.AllowReorg {
		reader, ok := m.chain.(DAReceiptReader)
		if !ok {
			return nil, errors.New("missing external Metis charge reader")
		}
		i.ActualDAWei, e = reader.DACharge(ctx, i.Hash, i.Block, i.ExecutionFee)
		if e != nil {
			return nil, e
		}
		if i.ActualDAWei == nil || i.ActualDAWei.Sign() < 0 {
			return nil, errors.New("invalid external DA charge")
		}
	}
	return i, nil
}
