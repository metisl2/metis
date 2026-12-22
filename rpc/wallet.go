package rpc

import (
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethmath "github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"

	"github.com/ethereum/go-ethereum/rpc"
)

func (a *ethAPI) GetTransactionCount(ctx context.Context, addr common.Address, ref *rpc.BlockNumberOrHash) (hexutil.Uint64, error) {
	block := blockOrLatest(ref)
	if num, ok := block.Number(); ok && num == rpc.PendingBlockNumber {
		nonce, _, _, err := a.pool.PendingAccount(addr)
		return hexutil.Uint64(nonce), err
	}
	view, closeView, err := a.openState(ctx)
	if err != nil {
		return 0, err
	}
	defer closeView()
	_, db, err := rpcState(view.ExecutionChain(), block)
	if err != nil {
		return 0, err
	}
	return hexutil.Uint64(db.GetNonce(addr)), db.Error()
}

func (a *ethAPI) GetCode(ctx context.Context, addr common.Address, ref *rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	view, closeView, err := a.openState(ctx)
	if err != nil {
		return nil, err
	}
	defer closeView()
	_, db, err := rpcState(view.ExecutionChain(), blockOrLatest(ref))
	if err != nil {
		return nil, err
	}
	return db.GetCode(addr), db.Error()
}

// storageSlot accepts both a hexadecimal index and a full 32-byte storage key.
type storageSlot common.Hash

func (s *storageSlot) UnmarshalText(input []byte) error {
	key := string(input)
	if strings.HasPrefix(key, "0x") || strings.HasPrefix(key, "0X") {
		key = key[2:]
	}
	if len(key) > common.HashLength*2 {
		return errors.New("storage key exceeds 32 bytes")
	}
	if len(key)%2 != 0 {
		key = "0" + key
	}
	raw, err := hex.DecodeString(key)
	if err != nil {
		return err
	}
	*s = storageSlot(common.BytesToHash(raw))
	return nil
}

func (a *ethAPI) GetStorageAt(ctx context.Context, addr common.Address, slot storageSlot, ref *rpc.BlockNumberOrHash) (common.Hash, error) {
	view, closeView, err := a.openState(ctx)
	if err != nil {
		return common.Hash{}, err
	}
	defer closeView()
	_, db, err := rpcState(view.ExecutionChain(), blockOrLatest(ref))
	if err != nil {
		return common.Hash{}, err
	}
	return db.GetState(addr, common.Hash(slot)), db.Error()
}

func (a *ethAPI) EstimateGas(ctx context.Context, args callArgs, ref *rpc.BlockNumberOrHash) (hexutil.Uint64, error) {
	view, closeView, err := a.openState(ctx)
	if err != nil {
		return 0, err
	}
	defer closeView()
	n := view.ExecutionChain()
	h, db, err := rpcState(n, blockOrLatest(ref))
	if err != nil {
		return 0, err
	}
	capGas := h.GasLimit
	if ref == nil {
		policy := view.ExecutionParameters()
		capGas, err = policy.AdmissionLimit(h.GasLimit)
		if err != nil {
			return 0, err
		}
		next := types.CopyHeader(h)
		next.GasLimit, err = policy.NextGasLimit(h.GasLimit)
		if err != nil {
			return 0, err
		}
		next.BaseFee = eip1559.CalcBaseFee(n.Config(), h)
		h = next
	}
	msg, err := args.message(h, n.Config().ChainID)
	if err != nil {
		return 0, err
	}
	gas, revert, err := n.EstimateGas(ctx, h, db, msg, capGas)
	if errors.Is(err, vm.ErrExecutionReverted) {
		return 0, callRevert{revert}
	}
	return hexutil.Uint64(gas), err
}

func (a *ethAPI) MaxPriorityFeePerGas(ctx context.Context) (*hexutil.Big, error) {
	tip, err := a.oracle.SuggestTipCap(ctx, a.read().ExecutionHistory())
	return (*hexutil.Big)(tip), err
}

func (a *ethAPI) GasPrice(ctx context.Context) (*hexutil.Big, error) {
	price, err := a.oracle.GasPrice(ctx, a.read().ExecutionHistory())
	return (*hexutil.Big)(price), err
}

type feeHistory struct {
	OldestBlock      *hexutil.Big     `json:"oldestBlock"`
	Reward           [][]*hexutil.Big `json:"reward,omitempty"`
	BaseFee          []*hexutil.Big   `json:"baseFeePerGas,omitempty"`
	GasUsedRatio     []float64        `json:"gasUsedRatio"`
	BlobBaseFee      []*hexutil.Big   `json:"baseFeePerBlobGas,omitempty"`
	BlobGasUsedRatio []float64        `json:"blobGasUsedRatio,omitempty"`
}

func feeQuantities(values []*big.Int) []*hexutil.Big {
	words := make([]*hexutil.Big, len(values))
	for i, n := range values {
		words[i] = (*hexutil.Big)(n)
	}
	return words
}

func (a *ethAPI) FeeHistory(ctx context.Context, blockCount gethmath.HexOrDecimal64, last rpc.BlockNumber, percentiles []float64) (*feeHistory, error) {
	count := uint64(blockCount)
	// Pending has no installed receipts. Match geth's no-pending-block behavior.
	if last == rpc.PendingBlockNumber {
		if count > 0 {
			count--
		}
		last = rpc.LatestBlockNumber
	}
	chain := a.read().ExecutionHistory()
	header, err := rpcHeader(chain, rpc.BlockNumberOrHashWithNumber(last))
	genesis := chain.GenesisHeight()
	if err != nil {
		return nil, err
	}
	if header == nil {
		if last >= 0 && uint64(last) < genesis {
			return &feeHistory{OldestBlock: new(hexutil.Big)}, nil
		}
		return nil, errors.New("unknown execution block")
	}
	if !header.Number.IsInt64() {
		return nil, errors.New("execution height exceeds RPC block number range")
	}
	end := header.Number.Uint64()
	count = min(count, end-genesis+1)
	oldest, rewards, base, ratios, blobFee, blobRatios, err := a.oracle.FeeHistory(ctx, chain, count, rpc.BlockNumber(header.Number.Int64()), percentiles)
	if err != nil {
		return nil, err
	}
	result := &feeHistory{OldestBlock: (*hexutil.Big)(oldest), BaseFee: feeQuantities(base), GasUsedRatio: ratios, BlobBaseFee: feeQuantities(blobFee), BlobGasUsedRatio: blobRatios}
	for _, r := range rewards {
		result.Reward = append(result.Reward, feeQuantities(r))
	}
	return result, nil
}
