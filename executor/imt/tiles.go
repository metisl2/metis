// Immutable tiles encode stable nodes in ascending order, without padding.
package imt

import (
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
)

// TileSpace binds coordinates to the historical commitment and data format.
type TileSpace struct {
	TileFormatVersion protocol.TileFormatVersion
	Tree              common.Hash
	Epoch             uint64
}

type Tile struct {
	Level uint8
	Index uint64
	Width uint16
}

func (t Tile) Path(s TileSpace) (string, error) {
	if s.TileFormatVersion != TileFormatV1 {
		return "", errors.New("unsupported tile format version")
	}
	if t.Level >= Depth || t.Level%TileHeight != 0 || t.Width == 0 || t.Width > TileCapacity ||
		t.Index >= (uint64(1)<<(Depth-t.Level))/TileCapacity {
		return "", errors.New("invalid tile coordinate")
	}
	path := fmt.Sprintf("v1/tiles/%d/%s/%d/%d/%d", s.TileFormatVersion, s.Tree.Hex(), s.Epoch, t.Level, t.Index)
	if t.Width != TileCapacity {
		path += fmt.Sprintf(".p/%d", t.Width)
	}
	return path, nil
}

// WalkDelta streams missing full tiles from each verified contiguous prefix.
// An exact lookup is still required for a historical partial below that prefix.
func WalkDelta(count uint64, full [Depth / TileHeight]uint64, verified func(Tile) (bool, error), emit func(Tile) error) error {
	if count > 1<<Depth {
		return errors.New("count exceeds IMT depth")
	}
	for tier, prefix := range full {
		level := uint8(tier * TileHeight)
		nodes := count >> level
		end := nodes / TileCapacity
		for i := prefix; i < end; i++ {
			if err := emit(Tile{level, i, TileCapacity}); err != nil {
				return err
			}
		}
		if width := uint16(nodes % TileCapacity); width != 0 {
			tile := Tile{level, end, width}
			ok, err := verified(tile)
			if err != nil {
				return err
			}
			if !ok {
				if err := emit(tile); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// Bytes returns the exact immutable prefix, including at old published counts.
func (e *Epoch) Bytes(t Tile) ([]byte, error) {
	if t.Level >= Depth || t.Level%TileHeight != 0 || t.Width == 0 || t.Width > TileCapacity {
		return nil, errors.New("invalid tile coordinate")
	}
	nodes := e.nodes[t.Level/TileHeight]
	if t.Index >= uint64(len(nodes)+TileCapacity-1)/TileCapacity {
		return nil, errors.New("tile outside indexed extent")
	}
	start := t.Index * TileCapacity
	if start+uint64(t.Width) > uint64(len(nodes)) {
		return nil, errors.New("tile outside indexed extent")
	}
	out := make([]byte, 0, int(t.Width)*common.HashLength)
	for _, h := range nodes[start : start+uint64(t.Width)] {
		out = append(out, h[:]...)
	}
	return out, nil
}
