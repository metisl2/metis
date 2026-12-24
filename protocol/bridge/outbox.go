package bridge

import (
	"encoding/binary"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

func mappingSlot(key common.Hash, slot uint64) common.Hash {
	var base common.Hash
	binary.BigEndian.PutUint64(base[24:], slot)
	return crypto.Keccak256Hash(key[:], base[:])
}
func OutboxTreeSlot(domain common.Hash) common.Hash { return mappingSlot(domain, 0) }
func OutboxRootSlot(tree common.Hash, epoch uint64) common.Hash {
	for i := len(tree) - 1; i >= 0; i-- {
		tree[i]++
		if tree[i] != 0 {
			break
		}
	}
	var key common.Hash
	binary.BigEndian.PutUint64(key[24:], epoch)
	return crypto.Keccak256Hash(key[:], tree[:])
}
func RouteSlot(domain, commitment common.Hash) common.Hash {
	base := mappingSlot(domain, 1)
	return crypto.Keccak256Hash(commitment[:], base[:])
}
func GenericSlot(domain common.Hash) common.Hash   { return mappingSlot(domain, 2) }
func DebitSlot(id common.Hash) common.Hash         { return mappingSlot(id, 3) }
func MessageStatusSlot(id common.Hash) common.Hash { return mappingSlot(id, 0) }
