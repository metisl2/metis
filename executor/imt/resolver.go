package imt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/ethereum/go-ethereum/common"
)

// StaticProof reconstructs boundary nodes from exact HTTP objects and checks
// the supplied leaves against a root authenticated by the caller.
func StaticProof(ctx context.Context, client *http.Client, origin *url.URL, space TileSpace, root, emptyLeaf common.Hash, count, start uint64, leaves []common.Hash) ([]common.Hash, error) {
	if space.TileFormatVersion != TileFormatV1 {
		return nil, errors.New("unsupported tile format version")
	}
	return ProofFromTiles(root, emptyLeaf, count, start, leaves, func(t Tile) ([]byte, error) {
		path, err := t.Path(space)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin.JoinPath(path).String(), nil) // #nosec G125 -- Tile.Path builds the key from fixed segments, hashes and validated numeric coordinates.
		if err != nil {
			return nil, err
		}
		res, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("read tile %s: HTTP %d", path, res.StatusCode)
		}
		size := int64(t.Width) * common.HashLength
		raw, err := io.ReadAll(io.LimitReader(res.Body, size+1))
		if err == nil && int64(len(raw)) != size {
			return nil, errors.New("invalid exact tile length")
		}
		return raw, err
	})
}

// ProofFromTiles checks a contiguous opening from independently supplied immutable
// objects. A bounded per-proof cache reads each exact coordinate at most once.
func ProofFromTiles(root, emptyLeaf common.Hash, count, start uint64, leaves []common.Hash, read func(Tile) ([]byte, error)) ([]common.Hash, error) {
	width := uint64(len(leaves))
	if count > 1<<Depth || start >= count || width == 0 || width > count-start {
		return nil, errors.New("range outside historical extent")
	}
	resolve := tileResolver(count, emptyLeaf, read)
	aux := make([]common.Hash, 0, 2*Depth)
	row := leaves
	end := start + width
	for level := range uint8(Depth) {
		next := make([]common.Hash, 0, (len(row)+2)/2)
		var left common.Hash
		hasLeft := start%2 != 0
		if hasLeft {
			h, err := resolve(level, start-1)
			if err != nil {
				return nil, err
			}
			aux = append(aux, h)
			left = h
		}
		for _, h := range row {
			if hasLeft {
				next = append(next, pair(left, h))
			} else {
				left = h
			}
			hasLeft = !hasLeft
		}
		if end%2 != 0 {
			h, err := resolve(level, end)
			if err != nil {
				return nil, err
			}
			aux = append(aux, h)
			next = append(next, pair(left, h))
		}
		row = next
		start >>= 1
		end = (end + 1) >> 1
	}
	if row[0] != root {
		return nil, errors.New("range does not open authenticated root")
	}
	return aux, nil
}

func tileResolver(count uint64, emptyLeaf common.Hash, read func(Tile) ([]byte, error)) func(uint8, uint64) (common.Hash, error) {
	empty := [Depth + 1]common.Hash{emptyLeaf}
	for i := range Depth {
		empty[i+1] = pair(empty[i], empty[i])
	}
	cache := make(tileCache)
	var resolve func(uint8, uint64) (common.Hash, error)
	resolve = func(level uint8, index uint64) (common.Hash, error) {
		if index<<level >= count {
			return empty[level], nil
		}
		if level%TileHeight == 0 && (index+1)<<level <= count {
			t := Tile{level, index / TileCapacity, uint16(min(uint64(TileCapacity), (count>>level)-(index/TileCapacity)*TileCapacity))}
			return cache.node(t, index, read)
		}
		left, err := resolve(level-1, index*2)
		if err != nil {
			return common.Hash{}, err
		}
		right, err := resolve(level-1, index*2+1)
		if err != nil {
			return common.Hash{}, err
		}
		return pair(left, right), nil
	}
	return resolve
}

type tileCache map[Tile][]byte

func (cache tileCache) node(t Tile, index uint64, read func(Tile) ([]byte, error)) (common.Hash, error) {
	raw, ok := cache[t]
	if !ok {
		var err error
		raw, err = read(t)
		if err != nil {
			return common.Hash{}, err
		}
		if len(raw) < int(t.Width)*common.HashLength || len(raw) > TileCapacity*common.HashLength || len(raw)%common.HashLength != 0 {
			return common.Hash{}, errors.New("invalid tile length")
		}
		raw = raw[:int(t.Width)*common.HashLength]
		cache[t] = raw
	}
	offset := (index % TileCapacity) * common.HashLength
	return common.Hash(raw[offset : offset+common.HashLength]), nil
}
