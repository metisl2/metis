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
	empty           [Depth + 1]common.Hash
	frontier        Frontier
	nodes           [Depth / TileHeight][]common.Hash
}

// NewEpoch takes the immutable capacity and empty leaf of the bridge instance.
func NewEpoch(capacity uint64, empty common.Hash) (*Epoch, error) {
	if capacity == 0 || capacity > 1<<Depth {
		return nil, errors.New("invalid epoch capacity")
	}
	e := &Epoch{capacity: capacity}
	e.empty[0] = empty
	for level := range Depth {
		e.empty[level+1] = pair(e.empty[level], e.empty[level])
	}
	return e, nil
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

func (e *Epoch) Root() common.Hash {
	return e.frontier.root(e.count, &e.empty)
}

// Root returns the padded root from a durable frontier.
func (f *Frontier) Root(count uint64, emptyLeaf common.Hash) common.Hash {
	var empty [Depth + 1]common.Hash
	empty[0] = emptyLeaf
	for level := range Depth {
		empty[level+1] = pair(empty[level], empty[level])
	}
	return f.root(count, &empty)
}

func (f *Frontier) root(count uint64, empty *[Depth + 1]common.Hash) common.Hash {
	if count == 1<<Depth {
		return f[Depth]
	}
	node := empty[0]
	for level := range Depth {
		if (count>>level)&1 != 0 {
			node = pair(f[level], node)
		} else {
			node = pair(node, empty[level])
		}
	}
	return node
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
	if first >= count {
		return e.empty[level]
	}
	if first+(1<<level) <= count && level%TileHeight == 0 {
		return e.nodes[level/TileHeight][index]
	}
	return pair(e.subtree(count, index*2, level-1), e.subtree(count, index*2+1, level-1))
}

// RangeProof opens a contiguous nonempty interval at a historical count.
func (e *Epoch) RangeProof(count, start, width uint64) ([]common.Hash, error) {
	if count > e.count || start >= count || width == 0 || width > count-start {
		return nil, errors.New("range outside historical extent")
	}
	end := start + width
	aux := make([]common.Hash, 0, Depth)
	for level := range Depth {
		if start&1 != 0 {
			aux = append(aux, e.subtree(count, start-1, level))
		}
		if end&1 != 0 {
			aux = append(aux, e.subtree(count, end, level))
		}
		start >>= 1
		end = (end + 1) >> 1
	}
	return aux, nil
}

// Proof returns the 32 ordered siblings for a historical count.
func (e *Epoch) Proof(count, index uint64) ([Depth]common.Hash, error) {
	aux, err := e.RangeProof(count, index, 1)
	if err != nil {
		return [Depth]common.Hash{}, err
	}
	return [Depth]common.Hash(aux), nil
}

// Verify checks both the historical extent and the fixed-depth opening.
func Verify(root, leaf common.Hash, count, index uint64, p [Depth]common.Hash) bool {
	if index >= count || count > 1<<Depth {
		return false
	}
	for level, sibling := range p {
		if index&(1<<level) == 0 {
			leaf = pair(leaf, sibling)
		} else {
			leaf = pair(sibling, leaf)
		}
	}
	return leaf == root
}

// VerifyRange consumes the two possible boundary nodes at each level, in order.
func VerifyRange(root common.Hash, count, start uint64, leaves, aux []common.Hash) bool {
	if count > 1<<Depth || start >= count || len(leaves) == 0 || uint64(len(leaves)) > count-start {
		return false
	}
	row := append([]common.Hash(nil), leaves...)
	for range Depth {
		if start&1 != 0 {
			if len(aux) == 0 {
				return false
			}
			row = append([]common.Hash{aux[0]}, row...)
			aux = aux[1:]
		}
		if len(row)%2 != 0 {
			if len(aux) == 0 {
				return false
			}
			row = append(row, aux[0])
			aux = aux[1:]
		}
		for i := 0; i < len(row)/2; i++ {
			row[i] = pair(row[i*2], row[i*2+1])
		}
		row = row[:len(row)/2]
		start >>= 1
	}
	return len(aux) == 0 && len(row) == 1 && row[0] == root
}
