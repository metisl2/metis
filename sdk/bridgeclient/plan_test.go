package bridgeclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/internal/settlementview"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol/bridge"
)

func TestAtomicLimits(t *testing.T) {
	parts, err := splitRanges([]Range{{8, 3}, {0, 2}}, 3)
	if err != nil || !slices.Equal(parts, []Range{{8, 1}, {9, 2}, {0, 2}}) {
		t.Fatal("lost Epoch or request order", parts, err)
	}
	for _, c := range []struct{ capacity, n, safe uint64 }{{1, 33, 32}, {300, 257, 256}} {
		partial, err := splitRanges([]Range{{0, c.n}}, c.capacity)
		var split *SplitRequired
		if len(partial) != 0 || !errors.As(err, &split) || split.RangeIndex != 0 || split.Nonce != c.safe {
			t.Fatal("wrong split", err)
		}
		if _, err := splitRanges([]Range{{0, c.safe}}, c.capacity); err != nil {
			t.Fatal(err)
		}
	}
	// The first unprocessed position belongs to the caller's input, even
	// after the first input has been subdivided across multiple Epochs.
	partial, err := splitRanges([]Range{{0, 31}, {80, 2}}, 1)
	var split *SplitRequired
	if len(partial) != 0 || !errors.As(err, &split) || split.RangeIndex != 1 || split.Nonce != 81 {
		t.Fatal("wrong second-input split", err)
	}
	for _, invalid := range [][]Range{nil, {{0, 0}}, {{math.MaxUint64, 2}}} {
		if _, err := splitRanges(invalid, 3); err == nil {
			t.Fatal("accepted an empty or overflowing interval", invalid)
		}
	}
}

type planRPC struct {
	head               *types.Header
	to, payer          common.Address
	cache, simulations int
	data               []byte
	reorg, revert      bool
}
type planCall struct {
	To, From                                common.Address
	Gas, MaxFeePerGas, MaxPriorityFeePerGas hexutil.Uint64
	Data                                    hexutil.Bytes
}

func (b *planRPC) Call(call planCall, at rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	if !at.RequireCanonical || at.BlockHash == nil || *at.BlockHash != b.head.Hash() || call.To != b.to {
		return nil, errors.New("unbound call")
	}
	if call.From == (common.Address{}) {
		if len(call.Data) != 36 {
			return nil, errors.New("unexpected cache call")
		}
		b.cache++
		out := make([]byte, 64)
		out[31] = 1
		return out, nil
	}
	if call.From != b.payer || call.Gas != 900000 || call.MaxFeePerGas != 5 || call.MaxPriorityFeePerGas != 2 {
		return nil, errors.New("wrong payment terms")
	}
	b.simulations++
	b.data = call.Data
	if b.revert {
		return nil, errors.New("GenericTargetFailed")
	}
	return []byte{}, nil
}
func (b *planRPC) GetBlockByNumber(h string, _ bool) (*types.Header, error) {
	if h != "0x7" {
		return nil, errors.New("unpinned height")
	}
	result := types.CopyHeader(b.head)
	if b.reorg {
		result.Extra = []byte{1}
	}
	return result, nil
}

func TestPinnedDeliveryPlan(t *testing.T) {
	var v struct {
		Source               bridge.SourceDomain
		Next, NextRoot, Tree common.Hash
		MessageIDs           []common.Hash
		Objects              map[string]hexutil.Bytes
		Batch                struct{ Cached hexutil.Bytes }
	}
	raw, err := os.ReadFile("../../spec/testvectors/executor/static-discovery.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	dir := "v1/trees/" + v.Tree.Hex() + "/epochs/0/"
	v.Objects[dir+"latest.json"], err = json.Marshal(map[string]common.Hash{"rootRef": v.Next, "rootIdentity": v.NextRoot})
	if err != nil {
		t.Fatal(err)
	}
	type mirrorConfig struct{ corrupt, catalogOnly bool }
	mirror := func(cfg mirrorConfig) *url.URL {
		page := []byte(`{"rootRef":"` + v.Next.Hex() + `"}`)
		digest := crypto.Keccak256Hash(page)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path := strings.TrimPrefix(r.URL.Path, "/")
			if cfg.catalogOnly {
				switch path {
				case dir + "latest.json":
					http.NotFound(w, r)
					return
				case dir + "roots/index.json":
					_ = json.NewEncoder(w).Encode(map[string]common.Hash{"page": digest})
					return
				case dir + "roots/pages/" + digest.Hex() + ".json":
					_, _ = w.Write(page)
					return
				}
			}
			if (strings.Contains(path, "root-evidence") && (!cfg.corrupt || strings.HasSuffix(path, ".bin"))) || strings.Contains(path, "accepted") {
				t.Error("cache hit required evidence")
			}
			data, ok := v.Objects[path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			if cfg.corrupt && cfg.catalogOnly && path == dir+"messages/0" {
				data = make([]byte, len(data))
			} else if cfg.corrupt && !cfg.catalogOnly && strings.HasPrefix(path, "v1/rootrefs/") {
				data = []byte{42}
			}
			_, _ = w.Write(data)
		}))
		t.Cleanup(srv.Close)
		u, err := url.Parse(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	b := &planRPC{head: &types.Header{Number: big.NewInt(7), Difficulty: big.NewInt(0)}, to: common.Address{7}, payer: common.Address{8}}
	server := rpc.NewServer()
	defer server.Stop()
	if err := server.RegisterName("eth", b); err != nil {
		t.Fatal(err)
	}
	view := &ExecutionView{el: ethclient.NewClient(rpc.DialInProc(server)), dispatcher: b.to, cut: settlementview.View{ExecutionHead: b.head}}
	defer view.Close()
	c := Client{Mirrors: []*url.URL{mirror(mirrorConfig{corrupt: true}), mirror(mirrorConfig{})}, Limits: Limits{StaticRequests: 100, CatalogPages: 4, EnvelopeBytes: 1 << 20}}
	plan := func(entry entryPoint, parts ...Range) (DeliveryPlan, error) {
		return c.planAt(t.Context(), view, v.Source, 3, parts, b.payer, Terms{900000, big.NewInt(5), big.NewInt(2)}, entry)
	}
	batch, err := plan(ordinary, Range{1, 1}, Range{0, 1})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(batch.Data, v.Batch.Cached) || !bytes.Equal(b.data, batch.Data) || batch.Payer != b.payer || batch.To != b.to || batch.ChainID.Cmp(v.Source.TargetChainId) != 0 || batch.BlockHash != b.head.Hash() || b.simulations != 1 || b.cache != 1 || len(batch.Ranges) != 2 || batch.Ranges[0].MessageIDs[0] != v.MessageIDs[1] || batch.Ranges[1].RootRef != v.Next {
		t.Fatal("wrong cached batch or simulation")
	}
	single, err := plan(ordinary, Range{0, 1})
	if err != nil {
		t.Fatal(err)
	}
	safe, err := plan(protected, Range{0, 1})
	if err != nil {
		t.Fatal(err)
	}
	// Independent L1BridgeDispatcher artifact method identifiers.
	if hexutil.Encode(safe.Data[:4]) != "0x5eefba96" || hexutil.Encode(single.Data[:4]) != "0x9d576988" || !bytes.Equal(single.Data[4:], safe.Data[4:]) {
		t.Fatal("wrong Generic call")
	}
	if p, err := plan(ordinary, Range{0, 1}, Range{0, 1}); err == nil || len(p.Data) != 0 || b.simulations != 3 {
		t.Fatal("simulated overlap")
	}
	b.revert = true
	if p, err := plan(protected, Range{0, 1}); err == nil || !strings.Contains(err.Error(), "GenericTargetFailed") || p.Data != nil {
		t.Fatal("released reverted plan", err)
	}
	b.revert = false
	b.reorg = true
	if p, err := plan(ordinary, Range{0, 1}); !errors.Is(err, l1source.ErrReferencePending) || p.Data != nil {
		t.Fatal("released reorged plan", err)
	}
	c.Limits.StaticRequests = 1
	if p, err := plan(ordinary, Range{0, 1}); !errors.Is(err, errStaticLimit) || len(p.Data) != 0 {
		t.Fatal("mirror reset request budget", err)
	}
	// Each mirror needs a catalog page and a full Envelope. The first
	// supplies corrupt bytes, so only a shared budget for both can succeed.
	b.reorg = false
	c.Mirrors = []*url.URL{mirror(mirrorConfig{corrupt: true, catalogOnly: true}), mirror(mirrorConfig{catalogOnly: true})}
	one := int64(len(v.Objects[dir+"messages/0"]))
	before := b.simulations
	for _, limits := range []Limits{{100, 1, 2 * one}, {100, 2, one}} {
		c.Limits = limits
		if p, err := plan(ordinary, Range{0, 1}); err == nil || len(p.Data) != 0 || b.simulations != before {
			t.Fatal("mirror reset shared limits", limits, err)
		}
	}
	c.Limits = Limits{100, 2, 2 * one}
	if p, err := plan(ordinary, Range{0, 1}); err != nil || !bytes.Equal(p.Data, single.Data) || b.simulations != before+1 || p.Ranges[0].AcceptedID != (common.Hash{}) {
		t.Fatal("cache fallback at exact budget", err)
	}

	// The mirror changes evidence for the same root between two ranges.
	// The second membership proof must reuse the first authentication.
	alternate := slices.Clone(v.Objects["v1/rootrefs/"+v.Next.Hex()+".bin"])
	alternate[len(alternate)-1] ^= 1
	ref := crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_ROOT_REF_V1")), crypto.Keccak256(alternate))
	var reads atomic.Int32
	var usedAlternate atomic.Bool
	rotating := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/")
		switch {
		case path == dir+"latest.json" && reads.Add(1) == 2:
			_ = json.NewEncoder(w).Encode(map[string]common.Hash{"rootRef": ref, "rootIdentity": v.NextRoot})
		case path == "v1/rootrefs/"+ref.Hex()+".bin":
			usedAlternate.Store(true)
			_, _ = w.Write(alternate)
		default:
			_, _ = w.Write(v.Objects[path])
		}
	}))
	defer rotating.Close()
	origin, err := url.Parse(rotating.URL)
	if err != nil {
		t.Fatal(err)
	}
	c.Mirrors = []*url.URL{origin}
	c.Limits.EnvelopeBytes = 1 << 20
	checks := b.cache
	rotated, err := plan(ordinary, Range{1, 1}, Range{0, 1})
	if err != nil || !usedAlternate.Load() || b.cache != checks+1 || !bytes.Equal(rotated.Data, v.Batch.Cached) ||
		len(rotated.Ranges) != 2 || rotated.Ranges[0].RootRef != v.Next || rotated.Ranges[1].RootRef != v.Next ||
		rotated.Ranges[0].AcceptedID != (common.Hash{}) || rotated.Ranges[1].AcceptedID != (common.Hash{}) {
		t.Fatalf("changed the original authentication after rediscovery: %+v, %v", rotated.Ranges, err)
	}
}
