package publication

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"golang.org/x/sync/errgroup"

	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/protocol/bridge"
)

func TestIncrementalReplicas(t *testing.T) {
	if os.Getenv("M7_LOAD") != "1" {
		t.Skip("requires two dedicated acceptance stores")
	}
	ctx := t.Context()
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var stores [2]Store
	for i, key := range []string{"M7_ORIGIN", "M7_MIRROR"} {
		endpoint := os.Getenv(key)
		if endpoint == "" {
			t.Fatal(key)
		}
		stores[i] = Store{s3.NewFromConfig(cfg, func(o *s3.Options) { o.BaseEndpoint = aws.String(endpoint); o.UsePathStyle = true }), os.Getenv("M7_BUCKET")}
	}
	var fixture struct {
		Tree    common.Hash
		Source  bridge.SourceDomain
		Objects map[string]hexutil.Bytes
	}
	raw, err := os.ReadFile("../../spec/testvectors/executor/static-discovery.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	envelope := fixture.Objects[fmt.Sprintf("v1/trees/%s/epochs/0/messages/0", fixture.Tree)]
	if _, _, err = bridge.DecodeAppended(fixture.Source, envelope); err != nil {
		t.Fatal(err)
	}
	for _, base := range []uint64{1 << 16, 1 << 20} {
		e, _ := imt.NewEpoch(base+imt.TileCapacity, common.Hash{})
		space := imt.TileSpace{TileFormatVersion: imt.TileFormatV1, Tree: crypto.Keccak256Hash([]byte(fmt.Sprintf("M7 load %d", base)))}
		appendLeaf := func(n uint64) {
			var h common.Hash
			binary.BigEndian.PutUint64(h[24:], n+1)
			if err := e.Append(h); err != nil {
				t.Fatal(err)
			}
		}
		for n := range base {
			appendLeaf(n)
		}
		prefix := [imt.Depth / imt.TileHeight]uint64{}
		partials := map[imt.Tile]bool{}
		publish := func(count uint64) (int64, int64) {
			var writes, size atomic.Int64
			var pending []imt.Tile
			g, gctx := errgroup.WithContext(ctx)
			g.SetLimit(8)
			err := imt.WalkDelta(count, prefix, func(tile imt.Tile) (bool, error) { return partials[tile], nil }, func(tile imt.Tile) error {
				key, err := tile.Path(space)
				if err != nil {
					return err
				}
				raw, err := e.Bytes(tile)
				if err != nil {
					return err
				}
				pending = append(pending, tile)
				g.Go(func() error {
					for _, s := range stores {
						if err := s.Immutable(gctx, key, raw); err != nil {
							return err
						}
						writes.Add(1)
						size.Add(int64(len(raw)))
					}
					return nil
				})
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if err = g.Wait(); err != nil {
				t.Fatal(err)
			}
			for _, tile := range pending {
				if tile.Width == imt.TileCapacity {
					prefix[tile.Level/imt.TileHeight] = tile.Index + 1
				} else {
					partials[tile] = true
				}
			}
			return writes.Load(), size.Load()
		}
		oldObjects, _ := publish(base)
		// Publish one root at each intermediate width, preserving its exact historical tail.
		for i := range uint64(imt.TileCapacity - 1) {
			appendLeaf(base + i)
			publish(base + i + 1)
		}
		count := base + imt.TileCapacity
		// Set the ABI uint64 sourceNonce to this exact last position.
		binary.BigEndian.PutUint64(envelope[88:96], count-1)
		message, commit, err := bridge.DecodeAppended(fixture.Source, envelope)
		if err != nil || message.SourceNonce != count-1 {
			t.Fatal("invalid measured Envelope", err)
		}
		if err = e.Append(commit.Leaf); err != nil {
			t.Fatal(err)
		}
		key := fmt.Sprintf("v1/trees/%s/epochs/0/messages/%d", space.Tree, count-1)
		started := time.Now()
		writes, size := publish(base + imt.TileCapacity)
		for _, replica := range stores {
			if err = replica.Immutable(ctx, key, envelope); err != nil {
				t.Fatal(err)
			}
		}
		lag := time.Since(started)
		if writes != 4 || size != 2*(imt.TileCapacity+1)*common.HashLength {
			t.Fatal("unexpected fixed append delta", writes, size)
		}
		t.Logf("%d historical leaves, %d replicated baseline writes, 255 historical partial widths; final append: %d writes, %d bytes across both replicas", base, oldObjects, writes, size)
		t.Logf("final Envelope: 2 conditional PUTs plus 2 readbacks, %d bytes each", len(envelope))
		var requests, download int
		begin := time.Now()
		downloaded, _, err := stores[1].read(ctx, key, int64(len(envelope)))
		if err != nil {
			t.Fatal(err)
		}
		_, opened, err := bridge.DecodeAppended(fixture.Source, downloaded)
		if err != nil {
			t.Fatal(err)
		}
		_, err = imt.ProofFromTiles(e.Root(), common.Hash{}, count, count-1, []common.Hash{opened.Leaf}, func(tile imt.Tile) ([]byte, error) {
			key, err := tile.Path(space)
			if err != nil {
				return nil, err
			}
			raw, _, err := stores[1].read(ctx, key, int64(tile.Width)*common.HashLength)
			requests++
			download += len(raw)
			return raw, err
		})
		if err != nil || requests > 2*imt.Depth/imt.TileHeight {
			t.Fatal("bounded historical proof", requests, err)
		}
		t.Logf("last-leaf proof including Envelope at %d: %d mirror reads, %d bytes, %v elapsed; last append replication %v", count, requests+1, download+len(downloaded), time.Since(begin), lag)

	}
}
