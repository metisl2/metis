package da

import (
	"math"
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
	if err != nil || !slices.Equal(proof, v.Proof) || len(proof) != 11 {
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
	var intervals, longest, empty, maxDepth int
	for total := 1; total <= MaxBatchBlobs; total++ {
		for start := 0; start < total; start++ {
			for end := start + 1; end <= total; end++ {
				// Count boundary siblings independently while folding adjacent pairs.
				expected, depth := 0, 0
				for w, a, b := total, start, end; w > 1; w, a, b = (w+1)/2, a/2, (b+1)/2 {
					expected += a % 2
					if b < w {
						expected += b % 2
					}
					depth++
				}
				maxDepth = max(maxDepth, depth)
				nodes, cursor := 0, 0
				walkBlobProof(0, total, start, end, func(left, right int) {
					if cursor == start {
						cursor = end
					}
					if left != cursor || right <= left || (left < end && right > start) {
						t.Fatalf("N=%d [%d,%d) unexpected sibling [%d,%d)", total, start, end, left, right)
					}
					nodes++
					cursor = right
				})
				if cursor == start {
					cursor = end
				}
				if cursor != total || nodes != expected || nodes > 14 || (nodes == 0) != (start == 0 && end == total) {
					t.Fatalf("N=%d [%d,%d) got %d nodes, expected %d, cursor %d", total, start, end, nodes, expected, cursor)
				}
				intervals++
				switch nodes {
				case 14:
					longest++
				case 0:
					empty++
				}
			}
		}
	}
	if intervals != 2829056 || longest != 64 || empty != 256 || maxDepth != 8 {
		t.Fatalf("intervals=%d maximum=%d empty=%d depth=%d", intervals, longest, empty, maxDepth)
	}
}

func TestBlobTreeBounds(t *testing.T) {
	for _, n := range []int{0, 257} {
		hashes := make([]common.Hash, n)
		if BlobHashRoot(hashes) != (common.Hash{}) {
			t.Fatal(n)
		}
		if _, err := BlobRangeProof(hashes, 0, 1); err == nil {
			t.Fatal(n)
		}
	}
	for _, span := range [][2]int{{-1, 1}, {2, 1}, {0, 0}, {1, 2}, {1, math.MaxInt}} {
		if _, err := BlobRangeProof(make([]common.Hash, 2), span[0], span[1]); err == nil {
			t.Fatal(span)
		}
	}
}

func TestPackTotalAndOffset(t *testing.T) {
	if PackTotalAndOffset(1, 0) != 0x0000000100000000 || PackTotalAndOffset(12, 6) != 0x0000000c00000006 || PackTotalAndOffset(256, 255) != 0x00000100000000ff {
		t.Fatal("unexpected Compact word")
	}
}
