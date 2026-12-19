package da

import (
	"math/bits"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/jsonfile"
)

func TestBlobMerkleRangeVector(t *testing.T) {
	v, err := jsonfile.Read[struct {
		Hashes, Proof []common.Hash
		Root          common.Hash
		Offset, Count int
		Boundaries    []struct {
			Total, Offset, Count int
			Root                 common.Hash
			Proof                []common.Hash
		}
	}]("../spec/testvectors/da/merkle-range.json")
	if err != nil {
		t.Fatal(err)
	}
	if root := BlobHashRoot(v.Hashes); root != v.Root {
		t.Fatalf("root %s != %s", root, v.Root)
	}
	proof, err := BlobRangeProof(v.Hashes, v.Offset, v.Count)
	if err != nil || !slices.Equal(proof, v.Proof) || len(proof) != 16 {
		t.Fatalf("range proof differs from vector: %v", err)
	}
	for _, tc := range v.Boundaries {
		hashes := make([]common.Hash, tc.Total)
		for i := range hashes {
			hashes[i] = v.Hashes[i%63]
		}
		proof, err := BlobRangeProof(hashes, tc.Offset, tc.Count)
		if err != nil || BlobHashRoot(hashes) != tc.Root || !slices.Equal(proof, tc.Proof) {
			t.Fatalf("N=%d [%d,%d) differs from vector: %v", tc.Total, tc.Offset, tc.Offset+tc.Count, err)
		}
	}
}

func TestBlobRangeShapeBound(t *testing.T) {
	maxNodes := 0
	var intervals int
	for total := 1; total <= MaxBatchBlobs; total++ {
		hashes := make([]common.Hash, total)
		for start := 0; start < total; start++ {
			for end := start + 1; end <= total; end++ {
				// Each disjoint run decomposes into the largest aligned all-real
				// subtrees. Split at both the publication and padding boundaries.
				nodes := 0
				for _, run := range [2][2]int{{0, start}, {end, total}} {
					for cursor := run[0]; cursor < run[1]; {
						exponent := min(bits.TrailingZeros(uint(cursor)), bits.Len(uint(run[1]-cursor))-1)
						cursor += 1 << exponent
						nodes++
					}
				}
				intervals++
				maxNodes = max(maxNodes, nodes)
				if end == total || start == 0 || total == 255 && start == 63 && end == 65 {
					proof, err := BlobRangeProof(hashes, start, end-start)
					if err != nil || len(proof) != nodes {
						t.Fatalf("N=%d [%d,%d): expected %d nodes, got %d: %v", total, start, end, nodes, len(proof), err)
					}
				}
			}
		}
	}
	if maxNodes != 19 || intervals != 2829056 {
		t.Fatalf("enumerated %d intervals with up to %d nodes", intervals, maxNodes)
	}
}
