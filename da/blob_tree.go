package da

import (
	"encoding/binary"
	"errors"
	"math/bits"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

var (
	blobLeafDomain = crypto.Keccak256Hash([]byte("METIS_BLOB_LEAF_V1"))
	blobNodeDomain = crypto.Keccak256Hash([]byte("METIS_BLOB_NODE_V1"))
	blobRootDomain = crypto.Keccak256Hash([]byte("METIS_BLOB_ROOT_V1"))
)

// Split at the largest power of two strictly below the subtree size (n >= 2).
func blobSplit(n int) int { return 1 << (bits.Len(uint(n-1)) - 1) }

func blobSubtree(hashes []common.Hash, left, right int) common.Hash {
	if right-left == 1 {
		var word common.Hash
		binary.BigEndian.PutUint64(word[24:], uint64(left)) // #nosec G115 -- global index in [0, MaxBatchBlobs).
		return crypto.Keccak256Hash(blobLeafDomain[:], word[:], hashes[left][:])
	}
	mid := left + blobSplit(right-left)
	a, b := blobSubtree(hashes, left, mid), blobSubtree(hashes, mid, right)
	return crypto.Keccak256Hash(blobNodeDomain[:], a[:], b[:])
}

// BlobHashRoot commits to the number, positions and order of the Blob hashes.
// Invalid counts return zero. Manifest validation checks the extent separately.
func BlobHashRoot(hashes []common.Hash) common.Hash {
	if len(hashes) == 0 || len(hashes) > MaxBatchBlobs {
		return common.Hash{}
	}
	tree := blobSubtree(hashes, 0, len(hashes))
	var count common.Hash
	binary.BigEndian.PutUint64(count[24:], uint64(len(hashes)))
	return crypto.Keccak256Hash(blobRootDomain[:], count[:], tree[:])
}

// BlobRangeProof returns maximal disjoint subtrees in left-to-right order.
func BlobRangeProof(hashes []common.Hash, offset, count int) ([]common.Hash, error) {
	if len(hashes) > MaxBatchBlobs || offset < 0 || offset >= len(hashes) || count <= 0 || count > len(hashes)-offset {
		return nil, errors.New("invalid Blob proof range")
	}
	proof := []common.Hash{}
	walkBlobProof(0, len(hashes), offset, offset+count, func(left, right int) {
		proof = append(proof, blobSubtree(hashes, left, right))
	})
	return proof, nil
}

func walkBlobProof(left, right, start, end int, emit func(int, int)) {
	if right <= start || left >= end {
		emit(left, right)
		return
	}
	if start <= left && right <= end {
		return
	}
	mid := left + blobSplit(right-left)
	walkBlobProof(left, mid, start, end, emit)
	walkBlobProof(mid, right, start, end, emit)
}
