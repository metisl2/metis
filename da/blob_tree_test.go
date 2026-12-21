package da

import (
	"math"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/internal/jsonfile"
)

func TestBlobGroupVectors(t *testing.T) {
	v, err := jsonfile.Read[struct {
		Hashes []common.Hash
		Cases  []struct {
			Total, GroupIndex, Offset, Count int
			Leaf, Root                       common.Hash
			Proof                            []common.Hash
		}
	}]("../spec/testvectors/da/merkle-group.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range v.Cases {
		hashes := v.Hashes[:tc.Total]
		proof, err := BlobGroupProof(hashes, tc.GroupIndex)
		off, n, boundsErr := GroupBounds(tc.Total, tc.GroupIndex)
		if err != nil || boundsErr != nil || off != tc.Offset || n != tc.Count || BlobHashRoot(hashes) != tc.Root || blobGroupLeaf(hashes, tc.GroupIndex) != tc.Leaf || !slices.Equal(proof, tc.Proof) {
			t.Fatalf("N=%d g=%d", tc.Total, tc.GroupIndex)
		}
	}
	var histogram [7]int
	for total := 1; total <= 256; total++ {
		hashes := v.Hashes[:total]
		root := BlobHashRoot(hashes)
		union := new(big.Int)
		for g := range GroupCount(total) {
			mask, err := GroupMask(total, g)
			if err != nil || new(big.Int).And(union, mask).Sign() != 0 || ValidateBitmap(total, mask) != nil {
				t.Fatal(total, g)
			}
			union.Or(union, mask)
			proof, err := BlobGroupProof(hashes, g)
			if err != nil || len(proof) > 6 {
				t.Fatal(total, g)
			}
			histogram[len(proof)]++
			x := blobGroupLeaf(hashes, g)
			for i, w := g, (total+5)/6; w > 1; i, w = i/2, (w+1)/2 {
				if i^1 >= w {
					continue
				}
				a, b := x, proof[0]
				proof = proof[1:]
				if i%2 != 0 {
					a, b = b, a
				}
				x = crypto.Keccak256Hash(blobNodeDomain[:], a[:], b[:])
			}
			word := common.BigToHash(big.NewInt(int64(total)))
			if len(proof) != 0 || crypto.Keccak256Hash(blobRootDomain[:], word[:], x[:]) != root {
				t.Fatal(total, g)
			}
		}
		if union.Cmp(new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), uint(total)), big.NewInt(1))) != 0 {
			t.Fatal(total)
		}
	}
	if histogram != [7]int{6, 42, 138, 334, 842, 2180, 2048} {
		t.Fatal(histogram)
	}
}

func TestBlobTreeBounds(t *testing.T) {
	for _, n := range []int{0, 257} {
		hashes := make([]common.Hash, n)
		if BlobHashRoot(hashes) != (common.Hash{}) {
			t.Fatal(n)
		}
		if _, err := BlobGroupProof(hashes, 0); err == nil {
			t.Fatal(n)
		}
	}
	for _, g := range []int{-1, 2, math.MaxInt} {
		if _, err := BlobGroupProof(make([]common.Hash, 9), g); err == nil {
			t.Fatal(g)
		}
	}
	for _, mask := range []int64{0x1fe, 0x3ff} {
		if ValidateBitmap(9, big.NewInt(mask)) == nil {
			t.Fatal(mask)
		}
	}
	if word, err := PackTotalAndGroupIndex(9, 1); word != 0x900000001 || err != nil {
		t.Fatal(word, err)
	}
}
