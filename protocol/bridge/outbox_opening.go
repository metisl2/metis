package bridge

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
)

// These bounds match the secure path and maximum node extent in StateProof.sol.
const (
	maxOutboxProofNodes    = 2*common.HashLength + 1
	maxOutboxTrieNodeBytes = 17*33 + 3
)

type orderedTriePath struct {
	nodes [][]byte
}

func (p *orderedTriePath) Has(hash []byte) (bool, error) {
	if len(p.nodes) == 0 {
		return false, nil
	}
	nodeHash := crypto.Keccak256Hash(p.nodes[0])
	return bytes.Equal(hash, nodeHash[:]), nil
}

func (p *orderedTriePath) Get(hash []byte) ([]byte, error) {
	if ok, _ := p.Has(hash); !ok {
		return nil, errors.New("wrong ordered MPT node")
	}
	value := p.nodes[0]
	p.nodes = p.nodes[1:]
	return value, nil
}

func openOrderedTrie(root common.Hash, key []byte, nodes [][]byte) ([]byte, error) {
	if len(nodes) == 0 || len(nodes) > maxOutboxProofNodes {
		return nil, errors.New("invalid Outbox MPT proof extent")
	}
	for i, n := range nodes {
		if len(n) > maxOutboxTrieNodeBytes || (i != 0 && len(n) < common.HashLength) {
			return nil, errors.New("invalid Outbox MPT node extent")
		}
	}
	path := &orderedTriePath{nodes: nodes}
	raw, err := trie.VerifyProof(root, crypto.Keccak256(key), path)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || len(path.nodes) != 0 {
		return nil, errors.New("missing value or superfluous nodes in Outbox MPT proof")
	}
	return raw, nil
}

func openOutboxWord(storage, slot common.Hash, nodes [][]byte) (common.Hash, error) {
	raw, err := openOrderedTrie(storage, slot[:], nodes)
	if err != nil {
		return common.Hash{}, err
	}
	var v []byte
	if err := rlp.DecodeBytes(raw, &v); err != nil {
		return common.Hash{}, err
	}
	if len(v) == 0 || len(v) > common.HashLength || v[0] == 0 {
		return common.Hash{}, errors.New("noncanonical Outbox storage word")
	}
	return common.BytesToHash(v), nil
}

type OutboxOpening struct{ Account, Count, Root [][]byte }

func VerifyOutboxOpening(state common.Hash, outbox common.Address, code common.Hash, id RootIdentity, opening OutboxOpening) (uint64, error) {
	if err := id.Validate(); err != nil {
		return 0, err
	}
	raw, err := openOrderedTrie(state, outbox[:], opening.Account)
	if err != nil {
		return 0, err
	}
	var account types.StateAccount
	if err := rlp.DecodeBytes(raw, &account); err != nil {
		return 0, err
	}
	if !bytes.Equal(account.CodeHash, code[:]) {
		return 0, errors.New("historical Outbox account code differs")
	}
	tree := OutboxTreeSlot(id.SourceDomain)
	packed, err := openOutboxWord(account.Root, tree, opening.Count)
	if err != nil {
		return 0, err
	}
	capacity := binary.BigEndian.Uint64(packed[24:])
	count := binary.BigEndian.Uint64(packed[16:24])
	sealed := count != id.RootGlobalCount
	if packed.Big().BitLen() > 128 || capacity != id.EpochCapacity || count < id.RootGlobalCount || (sealed && id.EpochCount != capacity) {
		return 0, errors.New("historical Outbox count differs")
	}
	root, err := openOutboxWord(account.Root, OutboxRootSlot(tree, id.Epoch), append([][]byte{opening.Count[0]}, opening.Root...))
	if err == nil && root != id.Root {
		err = errors.New("historical Outbox root differs")
	}
	return count, err
}

// StorageTail removes exactly one shared root node from a second full RPC path.
func StorageTail(first, second [][]byte) ([][]byte, error) {
	if len(first) == 0 || len(second) == 0 || !bytes.Equal(first[0], second[0]) {
		return nil, errors.New("missing shared storage root")
	}
	return second[1:], nil
}
