package rpc

import (
	"context"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/execution"
)

func (a *ethAPI) GetRawTransactionByHash(ctx context.Context, hash common.Hash) (*hexutil.Bytes, error) {
	_, tx, _, _, err := a.transactionByHash(ctx, hash)
	return rawTransaction(tx, err)
}

func (a *ethAPI) GetRawTransactionByBlockNumberAndIndex(num rpc.BlockNumber, index hexutil.Uint) (*hexutil.Bytes, error) {
	tx, _, err := transactionAt(a.read().ExecutionHistory(), rpc.BlockNumberOrHashWithNumber(num), index)
	return rawTransaction(tx, err)
}

func (a *ethAPI) GetRawTransactionByBlockHashAndIndex(hash common.Hash, index hexutil.Uint) (*hexutil.Bytes, error) {
	tx, _, err := transactionAt(a.read().ExecutionHistory(), rpc.BlockNumberOrHashWithHash(hash, true), index)
	return rawTransaction(tx, err)
}

func rawTransaction(tx *types.Transaction, err error) (*hexutil.Bytes, error) {
	if tx == nil || err != nil {
		return nil, err
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		return nil, err
	}
	return new(hexutil.Bytes(raw)), nil
}

type accessListResult struct {
	AccessList types.AccessList `json:"accessList"`
	GasUsed    hexutil.Uint64   `json:"gasUsed"`
	Error      string           `json:"error,omitempty"`
}

func (a *ethAPI) CreateAccessList(ctx context.Context, args callArgs, ref *rpc.BlockNumberOrHash) (*accessListResult, error) {
	ctx, _, release, err := a.traceSlots.start(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer release()
	view, closeView, err := a.openState(ctx)
	if err != nil {
		return nil, err
	}
	defer closeView()
	chain := view.ExecutionChain()
	h, db, err := rpcState(chain, blockOrLatest(ref))
	if err != nil {
		return nil, err
	}
	if err := a.accessListFees(ctx, chain, h, &args); err != nil {
		return nil, err
	}
	msg, err := args.message(h, chain.Config().ChainID)
	if err != nil {
		return nil, err
	}
	list, res, err := chain.CreateAccessList(ctx, h, db, msg, (*uint64)(args.Nonce))
	if err != nil {
		return nil, err
	}
	result := &accessListResult{AccessList: list, GasUsed: hexutil.Uint64(res.UsedGas)}
	if res.Err != nil {
		result.Error = res.Err.Error()
	}
	return result, context.Cause(ctx)
}

// Access-list creation fills a partial fee pair like geth. With no price
// fields, simulation remains free and needs no fee suggestion.
func (a *ethAPI) accessListFees(ctx context.Context, chain execution.Chain, h *types.Header, args *callArgs) error {
	if args.GasPrice != nil {
		if args.AuthorizationList != nil {
			return invalidParams("both gasPrice and authorizationList specified")
		}
		if (*uint256.Int)(args.GasPrice).IsZero() {
			return invalidParams("gasPrice must be non-zero after london fork")
		}
		return nil // message rejects mixed legacy and dynamic fee fields.
	}
	if args.MaxFeePerGas == nil && args.MaxPriorityFeePerGas == nil {
		return nil
	}
	if args.MaxFeePerGas != nil && args.MaxPriorityFeePerGas != nil && (*uint256.Int)(args.MaxFeePerGas).IsZero() {
		return invalidParams("maxFeePerGas must be non-zero")
	}
	if args.MaxPriorityFeePerGas == nil {
		tip, err := a.oracle.SuggestTipCap(ctx, chain.History)
		if err != nil {
			return err
		}
		args.MaxPriorityFeePerGas = (*hexutil.U256)(uint256.MustFromBig(tip))
	}
	if args.MaxFeePerGas == nil {
		fee := new(big.Int).Lsh(h.BaseFee, 1)
		fee.Add(fee, (*uint256.Int)(args.MaxPriorityFeePerGas).ToBig())
		cap, overflow := uint256.FromBig(fee)
		if overflow {
			return errors.New("default maxFeePerGas exceeds 256 bits")
		}
		args.MaxFeePerGas = (*hexutil.U256)(cap)
	}
	return nil // message execution enforces the relationship between cap and tip.
}
