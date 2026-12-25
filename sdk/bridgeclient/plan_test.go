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
	parts, err := splitRanges([]Range{{StartNonce: 8, Count: 3}, {StartNonce: 0, Count: 2}}, 3)
	if err != nil || !slices.Equal(parts, []Range{{StartNonce: 8, Count: 1}, {StartNonce: 9, Count: 2}, {StartNonce: 0, Count: 2}}) {
		t.Fatal("lost Epoch or request order", parts, err)
	}
	if wide, err := splitRanges([]Range{{Count: 257}}, 300); err != nil || !slices.Equal(wide, []Range{{Count: 257}}) {
		t.Fatal("single epoch width", wide, err)
	}
	{
		partial, err := splitRanges([]Range{{StartNonce: 0, Count: 33}}, 1)
		var split *SplitRequired
		if len(partial) != 0 || !errors.As(err, &split) || split.RangeIndex != 0 || split.Nonce != 32 {
			t.Fatal("wrong split", err)
		}
		if _, err := splitRanges([]Range{{StartNonce: 0, Count: 32}}, 1); err != nil {
			t.Fatal(err)
		}
	}
	// The first unprocessed position belongs to the caller's input, even
	// after the first input has been subdivided across multiple Epochs.
	partial, err := splitRanges([]Range{{StartNonce: 0, Count: 31}, {StartNonce: 80, Count: 2}}, 1)
	var split *SplitRequired
	if len(partial) != 0 || !errors.As(err, &split) || split.RangeIndex != 1 || split.Nonce != 81 {
		t.Fatal("wrong second-input split", err)
	}
	for _, invalid := range [][]Range{nil, {{Count: 0}}, {{StartNonce: math.MaxUint64, Count: 2}},
		{{Count: 1, Proof: &Proof{}}}, {{StartNonce: 2, Count: 2, RootRef: common.Hash{1}}}} {
		if _, err := splitRanges(invalid, 3); err == nil {
			t.Fatal("accepted an invalid interval", invalid)
		}
	}
}

type planRPC struct {
	head                             *types.Header
	to, payer                        common.Address
	cache, simulations               int
	data                             []byte
	reorg, revert, cold, underfunded bool
}
type planCall struct {
	To, From                                common.Address
	Gas, MaxFeePerGas, MaxPriorityFeePerGas hexutil.Uint64
	Data                                    hexutil.Bytes
}

func (b *planRPC) GetBalance(payer common.Address, at rpc.BlockNumberOrHash) (hexutil.Uint64, error) {
	if payer != b.payer || !at.RequireCanonical || at.BlockHash == nil || *at.BlockHash != b.head.Hash() {
		return 0, errors.New("wrong account or balance view")
	}
	if b.underfunded {
		return 4499999, nil
	}
	return 4500000, nil
}

func (b *planRPC) GetTransactionCount(payer common.Address, at rpc.BlockNumberOrHash) (hexutil.Uint64, error) {
	if payer != b.payer || !at.RequireCanonical || at.BlockHash == nil || *at.BlockHash != b.head.Hash() {
		return 0, errors.New("wrong account or nonce view")
	}
	return 13, nil
}

func (b *planRPC) Call(call planCall, at rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	if !at.RequireCanonical || at.BlockHash == nil || *at.BlockHash != b.head.Hash() || call.To != b.to {
		return nil, errors.New("unbound call")
	}
	if call.From == (common.Address{}) {
		if len(call.Data) != 68 {
			return nil, errors.New("unexpected cache call")
		}
		b.cache++
		out := make([]byte, 32)
		if !b.cold {
			out[31] = 1
		}
		return out, nil
	}
	if call.From != b.payer || call.Gas != 900000 || call.MaxFeePerGas != 5 || call.MaxPriorityFeePerGas != 2 {
		return nil, errors.New("wrong payment terms")
	}
	b.simulations++
	b.data = call.Data
	if b.revert {
		return nil, errors.New("CallFailed")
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
		Source                      bridge.SourceDomain
		First, Next, NextRoot, Tree common.Hash
		MessageIDs                  []common.Hash
		Objects                     map[string]hexutil.Bytes
		Batch                       struct{ Cached hexutil.Bytes }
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
	type mirrorConfig struct{ corrupt, catalogOnly, immutableOnly bool }
	mirror := func(cfg mirrorConfig) *url.URL {
		page := []byte(`{"rootRef":"` + v.Next.Hex() + `"}`)
		digest := crypto.Keccak256Hash(page)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path := strings.TrimPrefix(r.URL.Path, "/")
			if cfg.immutableOnly && strings.HasSuffix(path, ".json") {
				t.Error("exact reference consulted discovery")
				http.NotFound(w, r)
				return
			}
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
	ordinary, protected := ExecutionOptions{}, ExecutionOptions{RequireAll: true}
	plan := func(entry ExecutionOptions, parts ...Range) (DeliveryPlan, error) {
		parts, err := splitRanges(parts, 7)
		if err != nil {
			return DeliveryPlan{}, err
		}
		return c.planAt(t.Context(), view, v.Source, 7, parts, b.payer, Terms{900000, big.NewInt(5), big.NewInt(2)}, entry)
	}
	batch, err := plan(ordinary, Range{StartNonce: 1, Count: 1}, Range{StartNonce: 0, Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(batch.Data, v.Batch.Cached) || !bytes.Equal(b.data, batch.Data) || batch.Payer != b.payer || batch.To != b.to || batch.ChainID.Cmp(v.Source.TargetChainId) != 0 || batch.BlockHash != b.head.Hash() || b.simulations != 1 || b.cache != 1 || len(batch.Ranges) != 2 || batch.Ranges[0].MessageIDs[0] != v.MessageIDs[1] || batch.Ranges[1].RootRef != v.Next {
		t.Fatal("wrong cached batch or simulation")
	}
	if batch.ExecutionBudget.Uint64() != 4500000 || batch.Nonce != 13 {
		t.Fatal("wrong Ethereum execution budget or account nonce")
	}
	b.underfunded = true
	if p, err := plan(ordinary, Range{Count: 1}); err == nil || p.Data != nil || b.simulations != 1 {
		t.Fatal("released underfunded Ethereum plan", err)
	}
	b.underfunded = false
	single, err := plan(ordinary, Range{StartNonce: 0, Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	safe, err := plan(protected, Range{StartNonce: 0, Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	// Independent L1BridgeDispatcher artifact method identifiers.
	if hexutil.Encode(safe.Data[:4]) != "0xcb1b3e65" || hexutil.Encode(single.Data[:4]) != "0xcb1b3e65" || safe.Data[99] != 1 || single.Data[99] != 0 || !bytes.Equal(single.Data[100:], safe.Data[100:]) {
		t.Fatal("wrong Generic call")
	}
	if p, err := plan(ordinary, Range{StartNonce: 0, Count: 1}, Range{StartNonce: 0, Count: 1}); err == nil || len(p.Data) != 0 || b.simulations != 3 {
		t.Fatal("simulated overlap")
	}
	b.revert = true
	if p, err := plan(protected, Range{StartNonce: 0, Count: 1}); err == nil || !strings.Contains(err.Error(), "CallFailed") || p.Data != nil {
		t.Fatal("released reverted plan", err)
	}
	b.revert = false
	b.reorg = true
	if p, err := plan(ordinary, Range{StartNonce: 0, Count: 1}); !errors.Is(err, l1source.ErrReferencePending) || p.Data != nil {
		t.Fatal("released reorged plan", err)
	}
	c.Limits.StaticRequests = 1
	if p, err := plan(ordinary, Range{StartNonce: 0, Count: 1}); !errors.Is(err, errStaticLimit) || len(p.Data) != 0 {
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
		if p, err := plan(ordinary, Range{StartNonce: 0, Count: 1}); err == nil || len(p.Data) != 0 || b.simulations != before {
			t.Fatal("mirror reset shared limits", limits, err)
		}
	}
	c.Limits = Limits{100, 2, 2 * one}
	if p, err := plan(ordinary, Range{StartNonce: 0, Count: 1}); err != nil || !bytes.Equal(p.Data, single.Data) || b.simulations != before+1 || p.Ranges[0].AcceptedID != (common.Hash{}) {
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
	rotated, err := plan(ordinary, Range{StartNonce: 1, Count: 1}, Range{StartNonce: 0, Count: 1})
	if err != nil || !usedAlternate.Load() || b.cache != checks+1 || !bytes.Equal(rotated.Data, v.Batch.Cached) ||
		len(rotated.Ranges) != 2 || rotated.Ranges[0].RootRef != v.Next || rotated.Ranges[1].RootRef != v.Next ||
		rotated.Ranges[0].AcceptedID != (common.Hash{}) || rotated.Ranges[1].AcceptedID != (common.Hash{}) {
		t.Fatalf("changed the original authentication after rediscovery: %+v, %v", rotated.Ranges, err)
	}

	saveProofs := func(t *testing.T, origin *url.URL, parts []Range) {
		t.Helper()
		for i, r := range parts {
			p, err := BuildRange(t.Context(), http.DefaultClient, origin, v.Source, r.RootRef, r.StartNonce, r.Count, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			parts[i].Proof = &p
		}
	}
	t.Run("distinct exact roots", func(t *testing.T) {
		origin := mirror(mirrorConfig{immutableOnly: true})
		c.Mirrors = []*url.URL{origin}
		c.Limits = Limits{StaticRequests: 32, EnvelopeBytes: 1 << 20}
		parts := []Range{{StartNonce: 1, Count: 1, RootRef: v.Next}, {StartNonce: 0, Count: 1, RootRef: v.First}}
		checks, calls := b.cache, b.simulations
		exact, err := plan(ordinary, parts...)
		if err != nil || len(exact.Ranges) != 2 || exact.Ranges[0].RootRef != v.Next || exact.Ranges[1].RootRef != v.First ||
			exact.Ranges[0].Identity == exact.Ranges[1].Identity || b.cache != checks+2 || b.simulations != calls+1 {
			t.Fatalf("expected one transaction with two authenticated roots: %+v, %v", exact.Ranges, err)
		}
		saveProofs(t, origin, parts)
		c.Mirrors = nil
		c.Limits.StaticRequests = 0
		saved, err := plan(ordinary, parts...)
		if err != nil || !bytes.Equal(saved.Data, exact.Data) || b.cache != checks+4 || b.simulations != calls+2 {
			t.Fatal("lost a root or reused authentication across plans", err)
		}
	})

	t.Run("exact references and saved proofs", func(t *testing.T) {
		origin := mirror(mirrorConfig{immutableOnly: true})
		c.Mirrors = []*url.URL{origin}
		c.Limits = Limits{StaticRequests: 32, EnvelopeBytes: 1 << 20}
		parts := []Range{{StartNonce: 1, Count: 1, RootRef: v.Next}, {StartNonce: 0, Count: 1, RootRef: v.Next}}
		exact, err := plan(ordinary, parts...)
		if err != nil || !bytes.Equal(exact.Data, v.Batch.Cached) {
			t.Fatalf("exact batch without discovery: %v", err)
		}
		saveProofs(t, origin, parts)
		c.Mirrors = nil
		c.Limits.StaticRequests = 0
		checks, calls := b.cache, b.simulations
		saved, err := plan(ordinary, parts...)
		if err != nil || !bytes.Equal(saved.Data, v.Batch.Cached) || b.cache != checks+1 || b.simulations != calls+1 || len(saved.Ranges) != 2 || saved.Ranges[0].MessageIDs[0] != v.MessageIDs[1] {
			t.Fatal("cached delivery required a static server or lost caller order", err)
		}
		if p, err := plan(ordinary, parts[1]); err != nil || !bytes.Equal(p.Data, single.Data) {
			t.Fatal("single saved proof", err)
		}
		calls = b.simulations
		reject := func(input ...Range) {
			t.Helper()
			if got, err := plan(ordinary, input...); err == nil || got.Data != nil || b.simulations != calls {
				t.Fatal("invalid proof reached simulation or returned calldata", err)
			}
		}
		reject(parts[0], parts[0])
		other := parts[0]
		other.RootRef = ref
		reject(other)
		other = parts[0]
		other.StartNonce = 0
		reject(other)
		parts[0].Proof.Aux[0][0] ^= 1
		reject(parts...)
		parts[0].Proof.Aux[0][0] ^= 1
		parts[0].Proof.Envelopes[0][0] ^= 1
		reject(parts...)
		parts[0].Proof.Envelopes[0][0] ^= 1
		parts[0].Proof.Identity.EpochCapacity++
		reject(parts...)
		parts[0].Proof.Identity.EpochCapacity--
		c.Limits.EnvelopeBytes = one
		reject(parts...)
		c.Limits.EnvelopeBytes = 1 << 20
		b.cold = true
		reject(parts...)
		b.cold = false
		b.reorg = true
		if p, err := plan(ordinary, parts...); !errors.Is(err, l1source.ErrReferencePending) || p.Data != nil {
			t.Fatal("released saved proofs on a replaced view", err)
		}
	})
}
