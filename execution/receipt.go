package execution

import (
	"context"
	"errors"
	"log/slog"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/misc/eip4844"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/storage"
)

// HasLogHistory checks the stored inputs without decoding receipts or transactions.
// The caller supplies a range inside the installed view.
func (c History) HasLogHistory(ctx context.Context, blocks common.Range[uint64]) bool {
	for height := range blocks.Iter() {
		if ctx.Err() != nil || height > c.ExecutionHeight() || !c.store.HasCanonicalReceiptInputs(height) {
			return false
		}
	}
	return true
}

type TransactionReceipt struct {
	Receipt                *types.Receipt
	From                   common.Address
	To                     *common.Address
	DAGasUsed, DAGasPrice  uint64
	DAFee, TotalNetworkFee *big.Int
}

func (c History) TransactionReceipt(hash common.Hash) (*TransactionReceipt, error) {
	record, err := c.store.Receipt(hash, c.ExecutionHeight())
	if err != nil || record == nil {
		return nil, err
	}
	tx, receipt, h := record.Tx, record.Receipt, record.Header
	price, err := c.receiptPrice(h)
	if err != nil {
		return nil, err
	}
	signer := types.MakeSigner(c.Config(), h.Number, h.Time)
	receipt.DeriveFields(signer, types.DeriveReceiptContext{
		BlockHash: h.Hash(), BlockNumber: h.Number.Uint64(), BlockTime: h.Time, BaseFee: h.BaseFee,
		Tx: tx, TxIndex: uint(record.TxIndex), GasUsed: record.GasUsed, LogIndex: record.FirstLogIndex,
	})
	return pricedReceipt(signer, tx, receipt, price, c.schedule.RulesAt(h.Time).DAEnvelopeUnits)
}

// A well-formed local index is trusted between installation and rebuild.
func (c History) receiptPrice(h *types.Header) (uint64, error) {
	price, err := c.store.BlockDAPrice(h.Hash())
	if !errors.Is(err, storage.ErrDAPriceUnavailable) {
		return price, err
	}
	slog.Warn("Missing or malformed DA price index, checking installed NORMAL", "block", h.Hash(), "number", h.Number)
	return c.RecoverDAPrice(h)
}

func pricedReceipt(signer types.Signer, tx *types.Transaction, receipt *types.Receipt, price uint64, envelopeUnits uint32) (*TransactionReceipt, error) {
	units, err := MeterDA(tx, envelopeUnits)
	if err != nil {
		return nil, err
	}
	from, err := types.Sender(signer, tx)
	if err != nil {
		return nil, err
	}
	fee := DAFee(units, price)
	return &TransactionReceipt{Receipt: receipt, From: from, To: tx.To(), DAGasUsed: units, DAGasPrice: price, DAFee: fee, TotalNetworkFee: networkFee(receipt.GasUsed, receipt.EffectiveGasPrice, fee)}, nil
}

func (c History) deriveReceipts(h *types.Header, receipts types.Receipts, txs types.Transactions) error {
	var blobPrice *big.Int
	if h.ExcessBlobGas != nil {
		blobPrice = eip4844.CalcBlobFee(c.Config(), h)
	}
	return receipts.DeriveFields(c.Config(), h.Hash(), h.Number.Uint64(), h.Time, h.BaseFee, blobPrice, txs)
}

// RawBlockReceipts reads the receipt and transaction inputs for an installed header.
func (c History) RawBlockReceipts(h *types.Header) (types.Receipts, types.Transactions, error) {
	if h.Number.Uint64() > c.ExecutionHeight() {
		return nil, nil, errors.New("unpublished execution block")
	}
	if h.ReceiptHash == types.EmptyReceiptsHash && h.TxHash == types.EmptyTxsHash {
		return types.Receipts{}, nil, nil
	}
	receipts, txs := c.store.RawReceiptsAndTransactions(h)
	if len(receipts) == 0 {
		return nil, nil, storage.ErrReceiptsUnavailable
	}
	return receipts, txs, nil
}

// BlockReceipts derives transaction and log locations for an installed header.
func (c History) BlockReceipts(h *types.Header) (types.Receipts, types.Transactions, error) {
	receipts, txs, err := c.RawBlockReceipts(h)
	if err != nil || len(receipts) == 0 {
		return receipts, txs, err
	}
	return receipts, txs, c.deriveReceipts(h, receipts, txs)
}

func (c History) BlockFeeReceipts(h *types.Header) ([]*TransactionReceipt, error) {
	receipts, txs, err := c.BlockReceipts(h)
	if err != nil {
		return nil, err
	}
	output := make([]*TransactionReceipt, len(receipts))
	if len(receipts) == 0 {
		return output, nil
	}
	price, err := c.receiptPrice(h)
	if err != nil {
		return nil, err
	}
	signer := types.MakeSigner(c.Config(), h.Number, h.Time)
	units := c.schedule.RulesAt(h.Time).DAEnvelopeUnits
	for i, receipt := range receipts {
		output[i], err = pricedReceipt(signer, txs[i], receipt, price, units)
		if err != nil {
			return nil, err
		}
	}
	return output, nil
}
