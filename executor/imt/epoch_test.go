package imt

import (
	"encoding/json"
	"math/big"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestEpoch(t *testing.T) {
	raw, err := os.ReadFile("../../spec/testvectors/imt/epoch.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Count uint64
		Root  common.Hash
	}
	if err = json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	e, err := NewEpoch(300)
	if err != nil {
		t.Fatal(err)
	}
	leaf := func(i uint64) common.Hash { return common.BigToHash(new(big.Int).SetUint64(i + 1)) }
	for _, c := range cases {
		for e.count < c.Count {
			if err = e.Append(leaf(e.count)); err != nil {
				t.Fatal(err)
			}
		}
		if e.Root() != c.Root {
			t.Fatalf("root at %d", c.Count)
		}
	}
	if err = e.Append(leaf(300)); err == nil {
		t.Fatal("append to full epoch")
	}
	for _, c := range cases {
		for i := uint64(0); i < c.Count; i++ {
			p, err := e.Proof(c.Count, i)
			if err != nil || !Verify(c.Root, leaf(i), c.Count, i, p) {
				t.Fatalf("proof %d/%d: %v", i, c.Count, err)
			}
		}
	}
	for _, c := range []struct {
		count, index uint64
		level        uint8
		want         int
	}{{255, 0, 0, 255}, {256, 0, 0, 256}, {257, 1, 0, 1}, {300, 1, 0, 44}, {300, 0, 8, 1}} {
		tile, err := e.Tile(c.count, c.level, c.index)
		if err != nil || len(tile) != c.want {
			t.Fatal(c, err)
		}
	}
}

func TestHistoricalRange(t *testing.T) {
	e, err := NewEpoch(7)
	if err != nil {
		t.Fatal(err)
	}
	for i := int64(1); i <= 7; i++ {
		if err = e.Append(common.BigToHash(big.NewInt(i))); err != nil {
			t.Fatal(err)
		}
	}
	aux, err := e.RangeProof(5, 1, 3)
	if err != nil || len(aux) != 2 {
		t.Fatal(len(aux), err)
	}
	if aux[0] != common.BigToHash(big.NewInt(1)) || aux[1] != common.BigToHash(big.NewInt(5)) {
		t.Fatal("wrong boundary nodes")
	}

	root := e.subtree(5, 0, Depth)
	leaves := []common.Hash{common.BigToHash(big.NewInt(2)), common.BigToHash(big.NewInt(3)), common.BigToHash(big.NewInt(4))}
	if !VerifyRange(root, 5, 1, leaves, aux) || VerifyRange(root, 5, 2, leaves, aux) || VerifyRange(root, 5, 1, leaves, aux[1:]) || VerifyRange(root, 5, 1, leaves, append(aux, common.Hash{})) {
		t.Fatal("incorrect acceptance of historical range boundaries")
	}
	for _, v := range [][3]uint64{{5, 3, 3}, {5, 1, 0}, {8, 0, 1}, {5, 1, ^uint64(0)}} {
		if _, err = e.RangeProof(v[0], v[1], v[2]); err == nil {
			t.Fatalf("accepted %v", v)
		}
	}
}

func referenceRoot(leaves []common.Hash) common.Hash {
	if len(leaves) == 0 {
		return common.Hash{}
	}
	if len(leaves) == 1 {
		return leaves[0]
	}
	split := 1
	for split*2 < len(leaves) {
		split *= 2
	}
	left, right := referenceRoot(leaves[:split]), referenceRoot(leaves[split:])
	return crypto.Keccak256Hash(left[:], right[:])
}

func TestAllIntervals(t *testing.T) {
	e, _ := NewEpoch(65537)
	leaves := make([]common.Hash, 65537)
	for i := range leaves {
		leaves[i] = common.BigToHash(big.NewInt(int64(i + 1)))
		if err := e.Append(leaves[i]); err != nil {
			t.Fatal(err)
		}
		n := uint64(i + 1)
		if n > 32 && n != 255 && n != 256 && n != 257 && n != 300 && n != 1025 && n != 65537 {
			continue
		}
		root := referenceRoot(leaves[:n])
		if root != e.Root() {
			t.Fatal("frontier", n)
		}
		check := func(a, b uint64) {
			aux, err := e.RangeProof(n, a, b-a)
			row := leaves[a:b]
			if err != nil || !VerifyRange(root, n, a, row, aux) || VerifyRange(root, n, a, row, append(aux, common.Hash{})) || len(aux) > 0 && VerifyRange(root, n, a, row, aux[:len(aux)-1]) {
				t.Fatal(n, a, b, err)
			}
			row[0][0] ^= 1
			if VerifyRange(root, n, a, row, aux) {
				t.Fatal("corrupt leaf", n, a, b)
			}
			row[0][0] ^= 1
		}
		if n <= 32 {
			for a := range n {
				for b := a + 1; b <= n; b++ {
					check(a, b)
				}
			}
		} else {
			check(0, n)
			for _, w := range []uint64{1, 3, 16} {
				check(0, w)
				check(n-w, n)
			}
			if n > 256 {
				check(255, 257)
			}
		}
	}
}

func TestLargeRangeVectors(t *testing.T) {
	raw, err := os.ReadFile("../../spec/testvectors/bridge/ranges.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Leaf  common.Hash
		Cases []struct {
			N, Start, Width uint64
			Root            common.Hash
			Aux             []common.Hash
		}
	}
	if err = json.Unmarshal(raw, &v); err != nil || len(v.Cases) == 0 {
		t.Fatal(err)
	}
	for _, c := range v.Cases {
		row := make([]common.Hash, c.Width)
		for i := range row {
			row[i] = v.Leaf
		}
		if !VerifyRange(c.Root, c.N, c.Start, row, c.Aux) || VerifyRange(c.Root, c.N, c.Start, row, append(c.Aux, common.Hash{})) || len(c.Aux) > 0 && VerifyRange(c.Root, c.N, c.Start, row, c.Aux[1:]) {
			t.Fatal(c.N, c.Start, c.Width)
		}
	}
}
