package da

import (
	"encoding/binary"
	"errors"
	"math/big"
	"math/bits"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

var (
	blobLeafDomain = crypto.Keccak256Hash([]byte("METIS_BLOB_GROUP_V1"))
	blobNodeDomain = crypto.Keccak256Hash([]byte("METIS_BLOB_NODE_V1"))
	blobRootDomain = crypto.Keccak256Hash([]byte("METIS_BLOB_ROOT_V1"))
)

const (
	BlobsPerGroup = 6
	MaxGroups     = (MaxBatchBlobs + BlobsPerGroup - 1) / BlobsPerGroup
)

// GroupCount returns zero for invalid Batch sizes.
func GroupCount(total int) int {
	if total < 1 || total > MaxBatchBlobs {
		return 0
	}
	return (total + BlobsPerGroup - 1) / BlobsPerGroup
}

func GroupBounds(total, g int) (offset, count int, err error) {
	if g < 0 || g >= GroupCount(total) {
		return 0, 0, errors.New("invalid Blob group")
	}
	offset = g * BlobsPerGroup
	return offset, min(BlobsPerGroup, total-offset), nil
}

func GroupMask(total, g int) (*big.Int, error) {
	offset, count, err := GroupBounds(total, g)
	if err != nil {
		return nil, err
	}
	return new(big.Int).Lsh(big.NewInt((1<<count)-1), uint(offset)), nil
}

// ValidateBitmap rejects impossible intermediate states before any group is used.
func ValidateBitmap(total int, bitmap *big.Int) error {
	if GroupCount(total) == 0 || bitmap.Sign() < 0 || bitmap.BitLen() > total {
		return errors.New("bitmap exceeds Blob count")
	}
	for g := range GroupCount(total) {
		mask, _ := GroupMask(total, g)
		bits := new(big.Int).And(mask, bitmap)
		if bits.Sign() != 0 && bits.Cmp(mask) != 0 {
			return errors.New("partial Blob group in bitmap")
		}
	}
	return nil
}

func DecodeGroupIndex(data []byte) (int, error) {
	if len(data) != 32 || [28]byte(data) != [28]byte{} {
		return 0, errors.New("invalid DAPublished word")
	}
	g := binary.BigEndian.Uint32(data[28:])
	if g >= MaxGroups {
		return 0, errors.New("invalid DAPublished group")
	}
	return int(g), nil
}

func blobGroupLeaf(hashes []common.Hash, g int) common.Hash {
	offset, count, _ := GroupBounds(len(hashes), g)
	var buf [32 * (2 + BlobsPerGroup)]byte
	copy(buf[:], blobLeafDomain[:])
	binary.BigEndian.PutUint64(buf[56:64], uint64(g)) // #nosec G115 -- group and extent are bounded by the 256-Blob Batch limit.
	for i, h := range hashes[offset : offset+count] {
		copy(buf[(i+2)*32:], h[:])
	}
	return crypto.Keccak256Hash(buf[:(2+count)*32])
}

// A split at the largest power of two below the width promotes odd tails.
func blobSubtree(hashes []common.Hash, left, right int) common.Hash {
	if right-left == 1 {
		return blobGroupLeaf(hashes, left)
	}
	mid := left + 1<<(bits.Len(uint(right-left-1))-1)
	a, b := blobSubtree(hashes, left, mid), blobSubtree(hashes, mid, right)
	return crypto.Keccak256Hash(blobNodeDomain[:], a[:], b[:])
}

// BlobHashRoot commits to the number, positions and order of the Blob hashes.
// Invalid counts return zero. Manifest validation checks the extent separately.
func BlobHashRoot(hashes []common.Hash) common.Hash {
	if len(hashes) == 0 || len(hashes) > MaxBatchBlobs {
		return common.Hash{}
	}
	tree := blobSubtree(hashes, 0, GroupCount(len(hashes)))
	var count common.Hash
	binary.BigEndian.PutUint64(count[24:], uint64(len(hashes)))
	return crypto.Keccak256Hash(blobRootDomain[:], count[:], tree[:])
}

// BlobGroupProof returns real siblings in ascending level order.
func BlobGroupProof(hashes []common.Hash, g int) ([]common.Hash, error) {
	width := GroupCount(len(hashes))
	if g < 0 || g >= width {
		return nil, errors.New("invalid Blob proof group")
	}
	proof := []common.Hash{}
	for size := 1; size < width; size *= 2 {
		left := ((g / size) ^ 1) * size
		if left < width {
			proof = append(proof, blobSubtree(hashes, left, min(width, left+size)))
		}
	}
	return proof, nil
}
