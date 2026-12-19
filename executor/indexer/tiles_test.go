package indexer

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/protocol/bridge"
)

func TestPrebuiltTilePrefixesAcrossCommits(t *testing.T) {
	f := indexCase(t)
	receipts, _, err := blockContents(f.block(f.root))
	if err != nil {
		t.Fatal(err)
	}
	event := *receipts[0].Logs[0]
	values, err := eventData.Unpack(event.Data)
	if err != nil {
		t.Fatal(err)
	}
	envelope := values[0].([]byte)
	root := bridge.RootIdentity{SourceDomain: f.id, OutboxInstanceId: f.domain.OutboxInstanceId, BridgeVersion: 1, EpochCapacity: 600}
	epoch, err := imt.NewEpoch(root.EpochCapacity, common.Hash{})
	if err != nil {
		t.Fatal(err)
	}
	x, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = x.Close() }()
	var frontier imt.Frontier
	for _, count := range []uint64{300, 350, 512, 600} {
		batch := x.db.NewBatch()
		tree := blockTree{batch: batch, root: &root, frontier: &frontier, domain: f.domain, height: count}
		for n := root.EpochCount; n < count; n++ {
			binary.BigEndian.PutUint64(envelope[88:96], n)
			_, c, err := bridge.DecodeAppended(f.domain, envelope)
			if err != nil {
				t.Fatal(err)
			}
			event.Topics[1] = c.MessageID
			binary.BigEndian.PutUint64(event.Topics[3][24:], n)
			event.Data, err = eventData.Pack(envelope)
			if err != nil {
				t.Fatal(err)
			}
			if err = tree.append(&event); err != nil {
				t.Fatal(err)
			}
			if err = epoch.Append(c.Leaf); err != nil {
				t.Fatal(err)
			}
		}
		if err = tree.recordEpoch(); err != nil {
			t.Fatal(err)
		}
		if err = batch.Commit(pebble.Sync); err != nil {
			t.Fatal(err)
		}
		if err = batch.Close(); err != nil {
			t.Fatal(err)
		}
		if epoch.Root() != root.Root {
			t.Fatal("wrong indexed root")
		}
	}
	if err = x.db.Flush(); err != nil {
		t.Fatal(err)
	}
	for _, count := range []uint64{300, 301, 350, 512, 600} {
		for _, level := range []uint8{0, imt.TileHeight} {
			nodes := count >> level
			for start := uint64(0); start < nodes; start += imt.TileCapacity {
				tile := imt.Tile{Level: level, Index: start / imt.TileCapacity, Width: uint16(min(imt.TileCapacity, nodes-start))}
				want, err := epoch.Bytes(tile)
				if err != nil {
					t.Fatal(err)
				}
				got, err := x.Tile(f.id, 0, count, level, tile.Index)
				if err != nil || !bytes.Equal(got, want) {
					t.Fatal(count, tile, err)
				}
			}
		}
	}
}
