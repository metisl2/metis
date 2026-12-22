package rpc

import (
	"context"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie/trienode"
)

type storageProof struct {
	Key   string          `json:"key"`
	Value *hexutil.Big    `json:"value"`
	Proof []hexutil.Bytes `json:"proof"`
}

type accountProof struct {
	Address      common.Address  `json:"address"`
	AccountProof []hexutil.Bytes `json:"accountProof"`
	Balance      *hexutil.Big    `json:"balance"`
	CodeHash     common.Hash     `json:"codeHash"`
	Nonce        hexutil.Uint64  `json:"nonce"`
	StorageHash  common.Hash     `json:"storageHash"`
	StorageProof []storageProof  `json:"storageProof"`
}

func trieProof(t state.Trie, rawKey []byte) ([]hexutil.Bytes, error) {
	var nodes trienode.ProofList
	if err := t.Prove(crypto.Keccak256(rawKey), &nodes); err != nil {
		return nil, err
	}
	out := make([]hexutil.Bytes, len(nodes))
	for i, node := range nodes {
		out[i] = hexutil.Bytes(node)
	}
	return out, nil
}

func (a *ethAPI) GetProof(ctx context.Context, address common.Address, keys []string, ref *rpc.BlockNumberOrHash) (*accountProof, error) {
	// Same request limit as the pinned geth eth_getProof implementation.
	const maxStorageKeys = 1024
	if len(keys) > maxStorageKeys {
		return nil, invalidParams("too many storage keys")
	}
	slots := make([]storageSlot, len(keys))
	for i, key := range keys {
		if err := slots[i].UnmarshalText([]byte(key)); err != nil {
			return nil, invalidParams(err.Error())
		}
	}
	view, closeView, err := a.openState(ctx)
	if err != nil {
		return nil, err
	}
	defer closeView()
	h, db, err := rpcState(view.ExecutionChain(), blockOrLatest(ref))
	if err != nil {
		return nil, err
	}
	accounts, err := db.Database().OpenTrie(h.Root)
	if err != nil {
		return nil, err
	}
	path, err := trieProof(accounts, address[:])
	if err != nil {
		return nil, err
	}
	result := accountProof{
		Address: address, AccountProof: path, Balance: (*hexutil.Big)(db.GetBalance(address).ToBig()),
		CodeHash: db.GetCodeHash(address), Nonce: hexutil.Uint64(db.GetNonce(address)), StorageHash: db.GetStorageRoot(address),
		StorageProof: make([]storageProof, len(keys)),
	}
	var storage state.Trie
	if len(keys) > 0 && result.StorageHash != (common.Hash{}) && result.StorageHash != types.EmptyRootHash {
		storage, err = db.Database().OpenStorageTrie(h.Root, address, result.StorageHash, nil)
		if err != nil {
			return nil, err
		}
	}
	for i, slot := range slots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hash := common.Hash(slot)
		entry := storageProof{Key: proofKey(keys[i], hash), Value: new(hexutil.Big), Proof: []hexutil.Bytes{}}
		if storage != nil {
			entry.Proof, err = trieProof(storage, hash[:])
			if err != nil {
				return nil, err
			}
			entry.Value = (*hexutil.Big)(db.GetState(address, hash).Big())
		}
		result.StorageProof[i] = entry
	}
	return &result, db.Error()
}

// geth preserves a full-width byte key and otherwise emits a quantity.
func proofKey(input string, hash common.Hash) string {
	key := strings.TrimPrefix(strings.TrimPrefix(input, "0x"), "0X")
	if (len(key)+1)/2 == common.HashLength {
		return hash.Hex()
	}
	return hexutil.EncodeBig(hash.Big())
}
