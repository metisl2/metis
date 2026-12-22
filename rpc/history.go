package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"strconv"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func (a *ethAPI) ChainId() *hexutil.Big {
	return (*hexutil.Big)(a.read().ExecutionHistory().Config().ChainID)
}
func (a *ethAPI) BlockNumber() hexutil.Uint64 {
	return hexutil.Uint64(a.read().Head().E)
}

func rpcHeader(n execution.History, ref rpc.BlockNumberOrHash) (*types.Header, error) {
	if hash, ok := ref.Hash(); ok {
		return n.CanonicalHeaderByHash(hash)
	}
	num, ok := ref.Number()
	var height uint64
	switch {
	case !ok:
		return nil, errors.New("missing block identifier")
	case num == rpc.LatestBlockNumber:
		h := n.CurrentHeader()
		if h == nil {
			return nil, storage.ErrHeaderUnavailable
		}
		return h, nil
	case num == rpc.EarliestBlockNumber:
		height = n.GenesisHeight()
	case num == rpc.SafeBlockNumber || num == rpc.FinalizedBlockNumber:
		view, err := n.ExecutionAnchors()
		if err != nil {
			return nil, err
		}
		height, err = settlementHeight(view, num)
		if err != nil {
			return nil, err
		}
	case num >= 0:
		height = uint64(num)
	default:
		return nil, errors.New("unsupported block tag")
	}
	return n.InstalledHeader(height)
}

func settlementHeight(view protocol.ExecutionAnchors, tag rpc.BlockNumber) (uint64, error) {
	h := view.Safe
	if tag == rpc.FinalizedBlockNumber {
		h = view.Finalized
	}
	if h == nil {
		return 0, errors.New(tag.String() + " execution anchor not reached")
	}
	return h.E, nil
}

func blockOrLatest(ref *rpc.BlockNumberOrHash) rpc.BlockNumberOrHash {
	if ref == nil {
		return rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber)
	}
	return *ref
}

func rpcState(n execution.Chain, ref rpc.BlockNumberOrHash) (*types.Header, *state.StateDB, error) {
	h, err := rpcHeader(n.History, ref)
	if err != nil {
		return nil, nil, err
	}
	if h == nil {
		return nil, nil, errors.New("unknown execution block")
	}
	db, err := n.StateAt(h.Root, h.Number, h.Time)
	return h, db, err
}

func (a *ethAPI) GetBalance(ctx context.Context, addr common.Address, ref rpc.BlockNumberOrHash) (*hexutil.Big, error) {
	view, closeView, err := a.openState(ctx)
	if err != nil {
		return nil, err
	}
	defer closeView()
	_, db, err := rpcState(view.ExecutionChain(), ref)
	if err != nil {
		return nil, err
	}
	return (*hexutil.Big)(db.GetBalance(addr).ToBig()), db.Error()
}

type callArgs struct {
	From                                         common.Address
	To                                           *common.Address
	Gas, Nonce                                   *hexutil.Uint64
	Value                                        *hexutil.U256
	Data, Input                                  *hexutil.Bytes
	GasPrice, MaxFeePerGas, MaxPriorityFeePerGas *hexutil.U256
	AccessList                                   types.AccessList
	AuthorizationList                            []types.SetCodeAuthorization
	ChainID                                      *hexutil.Big
	MaxFeePerBlobGas                             *hexutil.U256
	BlobVersionedHashes                          []common.Hash
}

func (args callArgs) message(h *types.Header, chainID *big.Int) (*core.Message, error) {
	if args.ChainID != nil && args.ChainID.ToInt().Cmp(chainID) != 0 {
		return nil, errors.New("chainId does not match node")
	}
	if args.MaxFeePerBlobGas != nil || args.BlobVersionedHashes != nil {
		return nil, errors.New("blob transactions are unsupported by the execution rules")
	}
	msg := &core.Message{
		From: args.From, To: args.To, GasLimit: h.GasLimit, Value: new(uint256.Int),
		GasPrice: new(uint256.Int), GasFeeCap: new(uint256.Int), GasTipCap: new(uint256.Int),
		AccessList: args.AccessList, SetCodeAuthorizations: args.AuthorizationList,
	}
	if args.Value != nil {
		msg.Value = (*uint256.Int)(args.Value)
	}
	if args.Gas != nil {
		msg.GasLimit = min(uint64(*args.Gas), h.GasLimit)
	}
	if err := args.setFees(msg, h.BaseFee); err != nil {
		return nil, err
	}
	if args.Input != nil && args.Data != nil && !bytes.Equal(*args.Input, *args.Data) {
		return nil, errors.New("conflicting data and input")
	}
	if args.Input != nil {
		msg.Data = *args.Input
	} else if args.Data != nil {
		msg.Data = *args.Data
	}
	return msg, nil
}

func (args callArgs) setFees(msg *core.Message, baseFee *big.Int) error {
	if args.GasPrice != nil {
		if args.MaxFeePerGas != nil || args.MaxPriorityFeePerGas != nil {
			return errors.New("conflicting gas price fields")
		}
		msg.GasPrice = (*uint256.Int)(args.GasPrice)
		msg.GasFeeCap, msg.GasTipCap = msg.GasPrice, msg.GasPrice
	} else {
		if args.MaxFeePerGas != nil {
			msg.GasFeeCap = (*uint256.Int)(args.MaxFeePerGas)
		}
		if args.MaxPriorityFeePerGas != nil {
			msg.GasTipCap = (*uint256.Int)(args.MaxPriorityFeePerGas)
		}
		msg.GasPrice = uint256.MustFromBig(execution.EffectiveGasPrice(baseFee, msg.GasFeeCap.ToBig(), msg.GasTipCap.ToBig()))
	}
	return nil
}

type callRevert struct{ data hexutil.Bytes }

func (e callRevert) Error() string {
	if reason, err := abi.UnpackRevert(e.data); err == nil {
		return vm.ErrExecutionReverted.Error() + ": " + reason
	}
	return vm.ErrExecutionReverted.Error()
}
func (e callRevert) ErrorCode() int { return 3 }
func (e callRevert) ErrorData() any { return e.data }

func (a *ethAPI) Call(ctx context.Context, args callArgs, ref *rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	view, closeView, err := a.openState(ctx)
	if err != nil {
		return nil, err
	}
	defer closeView()
	n := view.ExecutionChain()
	h, db, err := rpcState(n, blockOrLatest(ref))
	if err != nil {
		return nil, err
	}
	msg, err := args.message(h, n.Config().ChainID)
	if err != nil {
		return nil, err
	}
	res, err := n.Call(ctx, h, db, msg)
	if err != nil {
		return nil, err
	}
	if errors.Is(res.Err, vm.ErrExecutionReverted) {
		return nil, callRevert{res.Revert()}
	}
	return res.Return(), res.Err
}

// Extend geth's canonical JSON without decoding quantities as floating point.
type rpcFields map[string]json.RawMessage

func jsonFields(value json.Marshaler) (rpcFields, error) {
	data, err := value.MarshalJSON()
	if err != nil {
		return nil, err
	}
	var fields rpcFields
	err = json.Unmarshal(data, &fields)
	return fields, err
}

func rpcTx(n execution.History, tx *types.Transaction, h *types.Header, index uint64) (rpcFields, error) {
	fields, err := jsonFields(tx)
	if err != nil {
		return nil, err
	}
	fields["blockHash"], fields["blockNumber"], fields["blockTimestamp"], fields["transactionIndex"] = nil, nil, nil, nil
	price := tx.GasPrice()
	if h != nil {
		fields["blockHash"], _ = json.Marshal(h.Hash())
		fields["blockNumber"], _ = json.Marshal((*hexutil.Big)(h.Number))
		fields["transactionIndex"], _ = json.Marshal(hexutil.Uint64(index))
		fields["blockTimestamp"], _ = json.Marshal(hexutil.Uint64(h.Time))
		price = execution.EffectiveGasPrice(h.BaseFee, tx.GasFeeCap(), tx.GasTipCap())
	}
	from, err := n.TransactionSender(tx, h)
	if err != nil {
		return nil, err
	}
	fields["from"], _ = json.Marshal(from)
	fields["gasPrice"], _ = json.Marshal((*hexutil.Big)(price))
	return fields, nil
}

func (a *ethAPI) GetTransactionByHash(ctx context.Context, hash common.Hash) (rpcFields, error) {
	chain, tx, h, index, err := a.transactionByHash(ctx, hash)
	if err != nil || tx == nil {
		return nil, err
	}
	return rpcTx(chain, tx, h, index)
}

func (a *ethAPI) transactionByHash(ctx context.Context, hash common.Hash) (execution.History, *types.Transaction, *types.Header, uint64, error) {
	for {
		if err := ctx.Err(); err != nil {
			return execution.History{}, nil, nil, 0, err
		}
		view := a.read()
		chain := view.ExecutionHistory()
		tx, h, index, err := chain.PublishedTransaction(hash)
		if err != nil || tx != nil {
			return chain, tx, h, index, err
		}
		tx, sameHead := a.pool.PooledTransactionAt(hash, view.Head())
		if sameHead {
			return chain, tx, nil, 0, nil
		}
	}
}

func (a *ethAPI) GetBlockByNumber(num rpc.BlockNumber, full bool) (rpcFields, error) {
	return a.block(rpc.BlockNumberOrHashWithNumber(num), full)
}
func (a *ethAPI) GetBlockByHash(hash common.Hash, full bool) (rpcFields, error) {
	return a.block(rpc.BlockNumberOrHashWithHash(hash, true), full)
}
func publishedBlock(n execution.History, ref rpc.BlockNumberOrHash) (*types.Block, error) {
	h, err := rpcHeader(n, ref)
	if err != nil || h == nil {
		return nil, err
	}
	b := n.GetBlock(h.Hash(), h.Number.Uint64())
	if b == nil {
		return nil, storage.ErrBodyUnavailable
	}
	return b, nil
}

func (a *ethAPI) block(ref rpc.BlockNumberOrHash, full bool) (rpcFields, error) {
	n := a.read().ExecutionHistory()
	b, err := publishedBlock(n, ref)
	if err != nil || b == nil {
		return nil, err
	}
	h := b.Header()
	fields, err := jsonFields(h)
	if err != nil {
		return nil, err
	}
	txs := make([]json.RawMessage, len(b.Transactions()))
	for i, tx := range b.Transactions() {
		if full {
			item, err := rpcTx(n, tx, h, uint64(i))
			if err != nil {
				return nil, err
			}
			txs[i], err = json.Marshal(item)
			if err != nil {
				return nil, err
			}
		} else {
			txs[i], _ = json.Marshal(tx.Hash())
		}
	}
	fields["transactions"], _ = json.Marshal(txs)
	fields["uncles"] = json.RawMessage("[]")
	fields["size"], _ = json.Marshal(hexutil.Uint64(b.Size()))
	if h.WithdrawalsHash != nil {
		fields["withdrawals"], _ = json.Marshal(b.Withdrawals())
	}
	return fields, nil
}

type poolAPI struct{ eth *ethAPI }

func (a *poolAPI) ContentFrom(addr common.Address) (map[string]map[string]rpcFields, error) {
	p := a.eth.pool
	_, ready, queued, err := p.PendingAccount(addr)
	if err != nil {
		return nil, err
	}
	chain := a.eth.read().ExecutionHistory()
	content := make(map[string]map[string]rpcFields)
	for group, txs := range map[string]types.Transactions{"pending": ready, "queued": queued} {
		rows := make(map[string]rpcFields, len(txs))
		for _, tx := range txs {
			fields, err := rpcTx(chain, tx, nil, 0)
			if err != nil {
				return nil, err
			}
			rows[strconv.FormatUint(tx.Nonce(), 10)] = fields
		}
		content[group] = rows
	}
	return content, nil
}

func (a *ethAPI) GetBlockTransactionCountByNumber(num rpc.BlockNumber) (*hexutil.Uint, error) {
	return a.transactionCount(rpc.BlockNumberOrHashWithNumber(num))
}
func (a *ethAPI) GetBlockTransactionCountByHash(hash common.Hash) (*hexutil.Uint, error) {
	return a.transactionCount(rpc.BlockNumberOrHashWithHash(hash, true))
}
func (a *ethAPI) transactionCount(ref rpc.BlockNumberOrHash) (*hexutil.Uint, error) {
	b, err := publishedBlock(a.read().ExecutionHistory(), ref)
	if err != nil || b == nil {
		return nil, err
	}
	n := hexutil.Uint(len(b.Transactions()))
	return &n, nil
}
func (a *ethAPI) GetTransactionByBlockNumberAndIndex(num rpc.BlockNumber, index hexutil.Uint) (rpcFields, error) {
	return a.transactionAt(rpc.BlockNumberOrHashWithNumber(num), index)
}
func (a *ethAPI) GetTransactionByBlockHashAndIndex(hash common.Hash, index hexutil.Uint) (rpcFields, error) {
	return a.transactionAt(rpc.BlockNumberOrHashWithHash(hash, true), index)
}
func (a *ethAPI) transactionAt(ref rpc.BlockNumberOrHash, index hexutil.Uint) (rpcFields, error) {
	chain := a.read().ExecutionHistory()
	tx, h, err := transactionAt(chain, ref, index)
	if err != nil || tx == nil {
		return nil, err
	}
	return rpcTx(chain, tx, h, uint64(index))
}

func transactionAt(chain execution.History, ref rpc.BlockNumberOrHash, index hexutil.Uint) (*types.Transaction, *types.Header, error) {
	block, err := publishedBlock(chain, ref)
	if err != nil || block == nil {
		return nil, nil, err
	}
	txs := block.Transactions()
	if uint64(index) >= uint64(len(txs)) {
		return nil, nil, nil
	}
	return txs[index], block.Header(), nil
}
