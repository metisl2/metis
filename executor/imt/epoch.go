// Package imt stores the stable nodes of a single historical Outbox epoch.
package imt

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

const (
	Depth        = 32
	TileHeight   = 8
	TileCapacity = 1 << TileHeight
)

// Frontier retains the complete left subtrees at the set bits of an epoch count.
type Frontier [Depth + 1]common.Hash

type Epoch struct {
	capacity, count uint64
	frontier        Frontier
	nodes           [Depth / TileHeight][]common.Hash
}

// NewEpoch takes the immutable capacity of the bridge instance.
func NewEpoch(capacity uint64) (*Epoch, error) {
	if capacity == 0 || capacity > 1<<Depth {
		return nil, errors.New("invalid epoch capacity")
	}
	return &Epoch{capacity: capacity}, nil
}

func pair(a, b common.Hash) common.Hash { return crypto.Keccak256Hash(a[:], b[:]) }

// Append consumes an already authenticated canonical envelope leaf.
func (e *Epoch) Append(leaf common.Hash) error {
	if e.count == e.capacity {
		return errors.New("epoch is full")
	}
	e.frontier.Append(e.count, leaf, func(level uint8, node common.Hash) {
		tier := level / TileHeight
		e.nodes[tier] = append(e.nodes[tier], node)
	})
	e.count++
	return nil
}

// Append updates the frontier and emits newly completed physical Tile nodes.
// The caller checks the epoch capacity before appending at index count.
func (f *Frontier) Append(count uint64, leaf common.Hash, stable func(uint8, common.Hash)) {
	node := leaf
	for level := uint8(0); ; level++ {
		if level < Depth && level%TileHeight == 0 {
			stable(level, node)
		}
		if (count>>level)&1 == 0 {
			f[level] = node
			return
		}
		node = pair(f[level], node)
	}
}

func (e *Epoch) Root() common.Hash { return e.frontier.Root(e.count) }

// Root folds complete peaks from right to left. A zero hash can be a real leaf.
func (f *Frontier) Root(count uint64) common.Hash {
	var root common.Hash
	first := true
	for level := 0; count != 0; level++ {
		if count&1 != 0 {
			if first {
				root = f[level]
				first = false
			} else {
				root = pair(f[level], root)
			}
		}
		count >>= 1
	}
	return root
}

// Tile returns only the stable prefix at the requested historical count.
func (e *Epoch) Tile(count uint64, level uint8, index uint64) ([]common.Hash, error) {
	if count > e.count || level >= Depth || level%TileHeight != 0 {
		return nil, errors.New("invalid tile coordinate")
	}
	n := count >> level
	if n == 0 || index > (n-1)/TileCapacity {
		return nil, errors.New("tile outside historical extent")
	}
	start := index * TileCapacity
	return append([]common.Hash(nil), e.nodes[level/TileHeight][start:min(start+TileCapacity, n)]...), nil
}
func (e *Epoch) subtree(count, index uint64, level int) common.Hash {
	first := index << level
	if first+(1<<level) <= count && level%TileHeight == 0 {
		return e.nodes[level/TileHeight][index]
	}
	left := e.subtree(count, index*2, level-1)
	if first+(1<<(level-1)) >= count {
		return left
	}
	return pair(left, e.subtree(count, index*2+1, level-1))
}

// RangeProof opens a contiguous nonempty interval at a historical count.
func (e *Epoch) RangeProof(count, start, width uint64) ([]common.Hash, error) {
	if count > e.count || start >= count || width == 0 || width > count-start {
		return nil, errors.New("range outside historical extent")
	}
	end := start + width
	aux := make([]common.Hash, 0, Depth)
	for level, n := 0, count; n > 1; level, n = level+1, (n+1)/2 {
		if start&1 != 0 {
			aux = append(aux, e.subtree(count, start-1, level))
		}
		if end&1 != 0 && end < n {
			aux = append(aux, e.subtree(count, end, level))
		}
		start >>= 1
		end = (end + 1) >> 1
	}
	return aux, nil
}

// Proof returns only the existing siblings at the historical count.
func (e *Epoch) Proof(count, index uint64) ([]common.Hash, error) {
	return e.RangeProof(count, index, 1)
}

func Verify(root, leaf common.Hash, count, index uint64, p []common.Hash) bool {
	return VerifyRange(root, count, index, []common.Hash{leaf}, p)
}

// VerifyRange consumes the two possible boundary nodes at each level, in order.
func VerifyRange(root common.Hash, count, start uint64, leaves, aux []common.Hash) bool {
	h, ok := RangeRoot(count, start, leaves, aux)
	return ok && h == root
}

func RangeRoot(count, start uint64, leaves, aux []common.Hash) (common.Hash, bool) {
	if count > 1<<Depth || start >= count || len(leaves) == 0 || uint64(len(leaves)) > count-start {
		return common.Hash{}, false
	}
	row := append([]common.Hash(nil), leaves...)
	for count > 1 {
		end := start + uint64(len(row))
		if start&1 != 0 {
			if len(aux) == 0 {
				return common.Hash{}, false
			}
			row = append([]common.Hash{aux[0]}, row...)
			aux = aux[1:]
		}
		if end%2 != 0 && end < count {
			if len(aux) == 0 {
				return common.Hash{}, false
			}
			row = append(row, aux[0])
			aux = aux[1:]
		}
		for i := 0; i < len(row)/2; i++ {
			row[i] = pair(row[i*2], row[i*2+1])
		}
		if len(row)%2 != 0 {
			row[len(row)/2] = row[len(row)-1]
		}
		row = row[:(len(row)+1)/2]
		count = (count + 1) / 2
		start >>= 1
	}
	return row[0], len(aux) == 0 && len(row) == 1
}
