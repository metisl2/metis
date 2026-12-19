package imt

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

func TestImmutablePublicationAndStaticReader(t *testing.T) {
	e, err := NewEpoch(600, common.Hash{})
	if err != nil {
		t.Fatal(err)
	}
	var prefix [Depth / TileHeight]uint64
	exact := map[Tile]bool{}
	objects := map[string][]byte{}
	space := TileSpace{TileFormatVersion: TileFormatV1, Epoch: 7}
	var leaves []common.Hash
	for _, step := range []struct {
		n    uint64
		want []Tile
	}{
		{300, []Tile{{0, 0, 256}, {0, 1, 44}, {8, 0, 1}}},
		{350, []Tile{{0, 1, 94}}},
		{512, []Tile{{0, 1, 256}, {8, 0, 2}}},
		{600, []Tile{{0, 2, 88}}},
		{301, []Tile{{0, 1, 45}}},
	} {
		for uint64(len(leaves)) < step.n {
			var leaf common.Hash
			n := len(leaves) + 1
			leaf[30] = byte(n >> 8)
			leaf[31] = byte(n)
			if err = e.Append(leaf); err != nil {
				t.Fatal(err)
			}
			leaves = append(leaves, leaf)
		}
		var got []Tile
		err = WalkDelta(step.n, prefix, func(k Tile) (bool, error) { return exact[k], nil }, func(k Tile) error {
			got = append(got, k)
			key, err := k.Path(space)
			if err != nil {
				return err
			}
			if _, ok := objects[key]; ok {
				return fmt.Errorf("repeated object %s", key)
			}
			data, err := e.Bytes(k)
			if err != nil {
				return err
			}
			objects[key] = data
			exact[k] = true
			if k.Width == TileCapacity {
				prefix[k.Level/TileHeight]++
			}
			return nil
		})
		if err != nil || !reflect.DeepEqual(got, step.want) {
			t.Fatal(step.n, got, err)
		}
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := objects[r.URL.Path[1:]]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	}))
	defer api.Close()
	origin, _ := url.Parse(api.URL)
	for _, c := range []uint64{300, 301, 350, 512, 600} {
		s := uint64(253)
		end := s + 5
		ref, _ := NewEpoch(c, common.Hash{})
		for _, h := range leaves[:c] {
			if err = ref.Append(h); err != nil {
				t.Fatal(err)
			}
		}
		p, err := StaticProof(context.Background(), api.Client(), origin, space, ref.Root(), common.Hash{}, c, s, leaves[s:end])
		want, _ := e.RangeProof(c, s, end-s)
		if err != nil || !reflect.DeepEqual(p, want) {
			t.Fatal(c, err)
		}
	}
	key, _ := (Tile{0, 1, 44}).Path(space)
	expected, _ := e.Bytes(Tile{0, 1, 44})
	if !bytes.Equal(objects[key], expected) {
		t.Fatal("historical partial changed")
	}
	ref300, _ := NewEpoch(300, common.Hash{})
	for _, leaf := range leaves[:300] {
		if err := ref300.Append(leaf); err != nil {
			t.Fatal(err)
		}
	}
	_, err = ProofFromTiles(ref300.Root(), common.Hash{}, 300, 0, leaves[:1], func(ti Tile) ([]byte, error) {
		data, e := e.Bytes(ti)
		if e == nil && ti.Width < TileCapacity {
			// Unauthenticated, wider local tile: its entire suffix may be malicious.
			data = append(data, bytes.Repeat([]byte{0xff}, (TileCapacity-int(ti.Width))*common.HashLength)...)
		}
		return data, e
	})
	if err != nil {
		t.Fatal("valid historical prefix rejected", err)
	}
	objects[key][0] ^= 1
	proof, _ := e.Proof(300, 0)
	root := leaves[0]
	for _, h := range proof {
		root = pair(root, h)
	}
	if _, err = StaticProof(context.Background(), api.Client(), origin, space, root, common.Hash{}, 300, 0, leaves[:1]); err == nil {
		t.Fatal("accepted corrupt tile")
	}
}

// The Solidity FullEpochBoundary vector has 2^32-1 zero leaves and a final 1.
func TestFullDepthStaticBoundary(t *testing.T) {
	count := uint64(1) << Depth
	root := common.HexToHash("0x2b9039372c4045ca0acb192c060723178377cb83a6f07d845c612f6423773cab")
	var one common.Hash
	one[31] = 1
	var f Frontier
	for i := 1; i < Depth; i++ {
		f[i] = pair(f[i-1], f[i-1])
	}
	var coords []Tile
	f.Append(count-1, one, func(uint8, common.Hash) {})
	if f.Root(count, common.Hash{}) != root {
		t.Fatal("full-depth frontier")
	}
	var empty [Depth]common.Hash
	for i := 1; i < Depth; i++ {
		empty[i] = pair(empty[i-1], empty[i-1])
	}
	aux, err := ProofFromTiles(root, common.Hash{}, count, count-1, []common.Hash{one}, func(tile Tile) ([]byte, error) {
		coords = append(coords, tile)
		if tile.Width != TileCapacity || tile.Index != ((count>>tile.Level)/TileCapacity)-1 {
			t.Fatal(tile)
		}
		// The last node in each full tile covers the queried leaf and is
		// never consumed as its own sibling.
		return bytes.Repeat(empty[tile.Level][:], TileCapacity), nil
	})
	if err != nil || len(aux) != Depth || len(coords) != Depth/TileHeight {
		t.Fatal(err, coords)
	}
}
