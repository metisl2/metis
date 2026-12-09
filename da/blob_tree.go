package da

import (
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

var (
	blobLeafDomain = crypto.Keccak256Hash([]byte("METIS_BLOB_LEAF_V1"))
	blobPadDomain  = crypto.Keccak256Hash([]byte("METIS_BLOB_PAD_V1"))
	blobNodeDomain = crypto.Keccak256Hash([]byte("METIS_BLOB_NODE_V1"))
	blobRootDomain = crypto.Keccak256Hash([]byte("METIS_BLOB_ROOT_V1"))
)

func blobTree(hashes []common.Hash) []common.Hash {
	width := 1
	for width < len(hashes) {
		width <<= 1
	}
	tree := make([]common.Hash, width*2)
	for i := range width {
		var word common.Hash
		binary.BigEndian.PutUint64(word[24:], uint64(i))
		if i < len(hashes) {
			tree[width+i] = crypto.Keccak256Hash(blobLeafDomain[:], word[:], hashes[i][:])
		} else {
			tree[width+i] = crypto.Keccak256Hash(blobPadDomain[:], word[:])
		}
	}
	for i := width - 1; i > 0; i-- {
		tree[i] = crypto.Keccak256Hash(blobNodeDomain[:], tree[i*2][:], tree[i*2+1][:])
	}
	return tree
}

// BlobHashRoot commits to the number, positions and order of the Blob hashes.
func BlobHashRoot(hashes []common.Hash) common.Hash {
	tree := blobTree(hashes)
	var count common.Hash
	binary.BigEndian.PutUint64(count[24:], uint64(len(hashes)))
	return crypto.Keccak256Hash(blobRootDomain[:], count[:], tree[1][:])
}

// BlobRangeProof returns the disjoint, all-real subtrees in left-to-right order.
func BlobRangeProof(hashes []common.Hash, offset, count int) ([]common.Hash, error) {
	if offset < 0 || offset >= len(hashes) || count <= 0 || count > len(hashes)-offset {
		return nil, errors.New("invalid Blob proof range")
	}
	tree := blobTree(hashes)
	var proof []common.Hash
	var walk func(node, left, right int)
	walk = func(node, left, right int) {
		if left >= len(hashes) || (offset <= left && right <= offset+count) {
			return
		}
		if right <= len(hashes) && (right <= offset || left >= offset+count) {
			proof = append(proof, tree[node])
			return
		}
		mid := (left + right) / 2
		walk(2*node, left, mid)
		walk(2*node+1, mid, right)
	}
	walk(1, 0, len(tree)/2)
	return proof, nil
}
