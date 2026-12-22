package rpc

import (
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"
)

// These fields follow the Execution APIs schema for eth_getBlockAccessList.
type blockAccountAccess struct {
	Address        common.Address                      `json:"address"`
	StorageChanges []blockAccessSlot                   `json:"storageChanges"`
	StorageReads   []common.Hash                       `json:"storageReads"`
	BalanceChanges []blockAccessChange[hexutil.U256]   `json:"balanceChanges"`
	NonceChanges   []blockAccessChange[hexutil.Uint64] `json:"nonceChanges"`
	CodeChanges    []blockAccessCode                   `json:"codeChanges"`
}

type blockAccessChange[T hexutil.U256 | hexutil.Uint64 | common.Hash] struct {
	Index hexutil.Uint64 `json:"index"`
	Value T              `json:"value"`
}

type blockAccessSlot struct {
	Key     common.Hash                      `json:"key"`
	Changes []blockAccessChange[common.Hash] `json:"changes"`
}

type blockAccessCode struct {
	Index hexutil.Uint64 `json:"index"`
	Code  hexutil.Bytes  `json:"code"`
}

func (a *ethAPI) GetBlockAccessList(ref rpc.BlockNumberOrHash) ([]blockAccountAccess, error) {
	raw, err := a.GetBlockAccessListRaw(ref)
	if err != nil || raw == nil {
		return nil, err
	}
	var accesses bal.BlockAccessList
	if err := rlp.DecodeBytes(*raw, &accesses); err != nil {
		return nil, fmt.Errorf("invalid stored block access list: %w", err)
	}
	result := make([]blockAccountAccess, len(accesses))
	for i, account := range accesses {
		out := &result[i]
		out.Address = account.Address
		out.StorageChanges = make([]blockAccessSlot, len(account.StorageChanges))
		out.StorageReads = make([]common.Hash, len(account.StorageReads))
		out.BalanceChanges = make([]blockAccessChange[hexutil.U256], len(account.BalanceChanges))
		out.NonceChanges = make([]blockAccessChange[hexutil.Uint64], len(account.NonceChanges))
		out.CodeChanges = make([]blockAccessCode, len(account.CodeChanges))
		for j, slot := range account.StorageChanges {
			changes := make([]blockAccessChange[common.Hash], len(slot.SlotChanges))
			for k, change := range slot.SlotChanges {
				changes[k] = blockAccessChange[common.Hash]{hexutil.Uint64(change.BlockAccessIndex), change.PostValue.Bytes32()}
			}
			out.StorageChanges[j] = blockAccessSlot{slot.Slot.Bytes32(), changes}
		}
		for j, slot := range account.StorageReads {
			out.StorageReads[j] = slot.Bytes32()
		}
		for j, change := range account.BalanceChanges {
			out.BalanceChanges[j] = blockAccessChange[hexutil.U256]{hexutil.Uint64(change.BlockAccessIndex), hexutil.U256(*change.PostBalance)}
		}
		for j, change := range account.NonceChanges {
			out.NonceChanges[j] = blockAccessChange[hexutil.Uint64]{hexutil.Uint64(change.BlockAccessIndex), hexutil.Uint64(change.PostNonce)}
		}
		for j, change := range account.CodeChanges {
			out.CodeChanges[j] = blockAccessCode{hexutil.Uint64(change.BlockAccessIndex), change.NewCode}
		}
	}
	return result, nil
}

func (a *ethAPI) GetBlockAccessListRaw(ref rpc.BlockNumberOrHash) (*hexutil.Bytes, error) {
	if number, ok := ref.Number(); ok && number == rpc.PendingBlockNumber {
		return nil, nil
	}
	chain := a.read().ExecutionHistory()
	header, err := rpcHeader(chain, ref)
	if err != nil || header == nil || header.BlockAccessListHash == nil {
		return nil, err
	}
	raw := hexutil.Bytes(chain.BlockAccessListRLP(header))
	if len(raw) == 0 {
		return nil, nil
	}
	return &raw, nil
}
