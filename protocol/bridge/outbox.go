package bridge

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

var outboxTreeTag = crypto.Keccak256Hash([]byte("METIS_OUTBOX_TREE_V1"))

const (
	outboxActiveRootOffset  = 2
	outboxSealedRootsOffset = 35
)

// OutboxTreeSlot holds the packed capacity and count for a source domain.
func OutboxTreeSlot(domain common.Hash) common.Hash {
	return crypto.Keccak256Hash(outboxTreeTag[:], domain[:])
}

// OutboxRootSlot returns the active root slot or the sealed epoch mapping entry.
func OutboxRootSlot(tree common.Hash, epoch uint64, sealed bool) common.Hash {
	if sealed {
		base := common.BigToHash(new(big.Int).Add(tree.Big(), big.NewInt(outboxSealedRootsOffset)))
		key := common.BigToHash(new(big.Int).SetUint64(epoch))
		return crypto.Keccak256Hash(key[:], base[:])
	}
	return common.BigToHash(new(big.Int).Add(tree.Big(), big.NewInt(outboxActiveRootOffset)))
}
