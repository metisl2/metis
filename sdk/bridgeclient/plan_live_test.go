package bridgeclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/settlementview"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol/bridge"
)

// The fresh-chain wallet constructs the expectation from the TypeScript
// client and deployed ABI before the first delivery authenticates the root.
func TestPublicDeliveryPlan(t *testing.T) {
	path := os.Getenv("METIS_PLAN_INPUT")
	if path == "" {
		t.Skip("requires the controlled static delivery wallet")
	}
	work := filepath.Dir(path)
	input, err := jsonfile.Read[struct {
		Origin                                           string
		ChainID, Gas, MaxFeePerGas, MaxPriorityFeePerGas uint64
		Payer, To                                        common.Address
		Data, Protected                                  hexutil.Bytes
		Start, Count                                     uint64
		Refs, IDs                                        []common.Hash
	}](path)
	if err != nil {
		t.Fatal(err)
	}
	img, err := genesis.BuildApproved(filepath.Join(work, "source"), "../../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int64
	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer unavailable.Close()
	first, err := url.Parse(unavailable.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	second, err := url.Parse(input.Origin)
	if err != nil {
		t.Fatal(err)
	}
	c := Client{Network: img, Route: filepath.Join(work, "route.json"), Mirrors: []*url.URL{first, second}, Limits: Limits{StaticRequests: 128, CatalogPages: 8, EnvelopeBytes: 1 << 20}}
	// Keep the wallet's original terms separate from the mutable SDK inputs.
	want := planCall{From: input.Payer, To: input.To, Data: input.Data, Gas: hexutil.Uint64(input.Gas),
		MaxFeePerGas: hexutil.Uint64(input.MaxFeePerGas), MaxPriorityFeePerGas: hexutil.Uint64(input.MaxPriorityFeePerGas)}
	ranges := []Range{{StartNonce: input.Start, Count: input.Count}}
	ctx := t.Context()
	check := func(t *testing.T, protect bool, expected planCall) DeliveryPlan {
		t.Helper()
		before := hits.Load()
		var reads staticReadCounter
		c.HTTP = &http.Client{Transport: &reads}
		plan, err := probePublicPlan(t, c, ranges, expected, protect, "")
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("protected=%t static requests=%d first mirror 503s=%d limits=%+v", protect, reads.Load(), hits.Load()-before, c.Limits)
		if hits.Load() == before || plan.ChainID.Cmp(new(big.Int).SetUint64(input.ChainID)) != 0 || plan.To != input.To || plan.Payer != input.Payer || plan.BlockHash == (common.Hash{}) || !bytes.Equal(plan.Data, expected.Data) || len(plan.Ranges) != len(input.Refs) {
			t.Fatalf("delivery differs from wallet, got %d ranges, %d bytes, %d failed mirror reads", len(plan.Ranges), len(plan.Data), hits.Load())
		}
		n := input.Start
		for i, r := range plan.Ranges {
			if r.StartNonce != n || r.Count != uint64(len(r.MessageIDs)) || r.RootRef != input.Refs[i] || r.AcceptedID == (common.Hash{}) {
				t.Fatalf("wrong cold range %d: %+v", i, r)
			}
			for _, id := range r.MessageIDs {
				if id != input.IDs[n-input.Start] {
					t.Fatalf("message mismatch at %d", n)
				}
				n++
			}
		}
		if n != input.Start+input.Count {
			t.Fatal("truncated delivery")
		}
		return plan
	}
	ordinary := check(t, false, want)
	t.Run("exact and saved cold roots", func(t *testing.T) {
		client := c
		client.Mirrors = []*url.URL{second}
		client.Limits.CatalogPages = 0
		domain, _, ok := client.Network.OutboxProfile()
		if !ok {
			t.Fatal("missing approved Outbox")
		}
		exact := make([]Range, len(ordinary.Ranges))
		for i, r := range ordinary.Ranges {
			exact[i] = Range{StartNonce: r.StartNonce, Count: r.Count, RootRef: input.Refs[i]}
		}
		for _, saved := range []bool{false, true} {
			if saved {
				for i, r := range exact {
					p, err := BuildRange(ctx, client.HTTP, second, domain, r.RootRef, r.StartNonce, r.Count, client.Limits.EnvelopeBytes)
					if err != nil {
						t.Fatal(err)
					}
					exact[i].Proof = &p
				}
			}
			plan, err := probePublicPlan(t, client, exact, want, false, "")
			if err != nil || !bytes.Equal(plan.Data, input.Data) || len(plan.Ranges) != len(exact) {
				t.Fatalf("saved=%t: cold plan differs from wallet: %v", saved, err)
			}
			for i, r := range plan.Ranges {
				if r.RootRef != input.Refs[i] || r.AcceptedID != ordinary.Ranges[i].AcceptedID {
					t.Fatalf("saved=%t: wrong authentication for range %d", saved, i)
				}
			}
		}
		if plan, err := probePublicPlan(t, client, exact, want, false, "replaced"); err == nil || len(plan.Data) != 0 {
			t.Fatal("saved proof bypassed a replaced Accepted record")
		}
	})
	if len(input.Protected) > 0 {
		t.Run("protected", func(t *testing.T) {
			guarded := want
			guarded.Data = input.Protected
			check(t, true, guarded)
		})
	}
	for _, fault := range []string{"replaced", "reorg"} {
		t.Run(fault, func(t *testing.T) {
			plan, err := probePublicPlan(t, c, ranges, want, false, fault)
			if err == nil || len(plan.Data) != 0 {
				t.Fatal("released plan after view change", err)
			}
			if fault == "reorg" && !errors.Is(err, l1source.ErrReferencePending) {
				t.Fatalf("wrong reorg result: %v", err)
			}
		})
	}
	limited := c
	limited.Limits.StaticRequests = 1
	if plan, err := limited.PrepareExecution(ctx, ranges, input.Payer, want.terms(), 0, false); !errors.Is(err, errStaticLimit) || len(plan.Data) != 0 {
		t.Fatalf("exhausted static budget: %v", err)
	}
}

type staticReadCounter struct{ atomic.Int64 }

func (n *staticReadCounter) RoundTrip(r *http.Request) (*http.Response, error) {
	n.Add(1)
	return http.DefaultTransport.RoundTrip(r)
}

func (c planCall) terms() Terms {
	return Terms{Gas: uint64(c.Gas), MaxFeePerGas: new(big.Int).SetUint64(uint64(c.MaxFeePerGas)),
		MaxPriorityFeePerGas: new(big.Int).SetUint64(uint64(c.MaxPriorityFeePerGas))}
}

// The same proxy observes successful ordinary and protected calls and changes
// one response in the two view-change cases.
func probePublicPlan(t *testing.T, c Client, ranges []Range, want planCall, protect bool, fault string) (DeliveryPlan, error) {
	t.Helper()
	route, err := jsonfile.Read[struct {
		settlementview.Identity
		Beacon, Execution string
	}](c.Route)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := route.Execution
	var mu sync.Mutex
	var miss, changed bool
	var pinned common.Hash
	var request []json.RawMessage
	var result hexutil.Bytes
	counts := make(map[string]int)
	cache := bridge.RootAuthenticationCall(0, common.Hash{})[:4]
	record := crypto.Keccak256([]byte("readAcceptedRecord(uint64)"))[:4]
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string
			Params []json.RawMessage
		}
		data, err := io.ReadAll(r.Body)
		if err != nil || json.Unmarshal(data, &req) != nil {
			t.Error("invalid RPC request", err)
			return
		}
		switch req.Method {
		case "eth_sendRawTransaction", "eth_sendTransaction", "eth_signTransaction", "eth_sign", "personal_sign":
			t.Error("planner requested signing or broadcast")
			http.Error(w, "read-only RPC", http.StatusForbidden)
			return
		}
		forward, err := http.NewRequestWithContext(r.Context(), http.MethodPost, endpoint, bytes.NewReader(data))
		if err != nil {
			t.Error(err)
			return
		}
		forward.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(forward)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		var reply map[string]json.RawMessage
		if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
			t.Error(err)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		counts[req.Method]++
		switch req.Method {
		case "eth_call", "eth_getCode", "eth_getBalance", "eth_getTransactionCount":
			var at rpc.BlockNumberOrHash
			if len(req.Params) != 2 || json.Unmarshal(req.Params[1], &at) != nil || at.BlockHash == nil || !at.RequireCanonical {
				t.Error(req.Method, "outside canonical snapshot")
				return
			}
			if pinned == (common.Hash{}) {
				pinned = *at.BlockHash
			} else if pinned != *at.BlockHash {
				t.Error("changed execution snapshot within a plan")
			}
			if req.Method == "eth_getBalance" || req.Method == "eth_getTransactionCount" {
				var account common.Address
				if json.Unmarshal(req.Params[0], &account) != nil || account != want.From {
					t.Error("account differs from simulation payer")
				}
				break
			}
			if req.Method == "eth_getCode" {
				break
			}
			var call planCall
			if err := json.Unmarshal(req.Params[0], &call); err != nil {
				t.Error(err)
				return
			}
			switch {
			case bytes.HasPrefix(call.Data, cache):
				miss = true
			case fault == "replaced" && miss && bytes.HasPrefix(call.Data, record):
				var raw hexutil.Bytes
				if json.Unmarshal(reply["result"], &raw) != nil || len(raw) != 13*32 {
					t.Error("invalid Accepted response")
					return
				}
				// Another valid commitment at this height has its own AcceptedID.
				raw[0] ^= 1
				copy(raw[384:], crypto.Keccak256(crypto.Keccak256([]byte("METIS_ACCEPTED_V1")), route.Network[:], route.Instance[:], raw[:384]))
				reply["result"], _ = json.Marshal(raw)
				changed = true
			case call.From == want.From || bytes.Equal(call.Data, want.Data):
				if request != nil || call.From != want.From || call.To != want.To || call.Gas != want.Gas ||
					call.MaxFeePerGas != want.MaxFeePerGas || call.MaxPriorityFeePerGas != want.MaxPriorityFeePerGas || !bytes.Equal(call.Data, want.Data) {
					t.Error("simulation differs from wallet request or ran twice")
				}
				request = req.Params
				if err := json.Unmarshal(reply["result"], &result); err != nil {
					t.Error("invalid simulation result", err)
				}
			}
		case "eth_getBlockByNumber":
			if fault == "reorg" && request != nil {
				var header map[string]json.RawMessage
				if json.Unmarshal(reply["result"], &header) != nil || header == nil {
					t.Error("missing canonical header")
					return
				}
				header["extraData"] = json.RawMessage(`"0x1234"`)
				reply["result"], _ = json.Marshal(header)
				changed = true
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(reply); err != nil {
			t.Error(err)
		}
	}))
	defer proxy.Close()
	route.Execution = proxy.URL
	c.Route = filepath.Join(t.TempDir(), "route.json")
	data, err := json.Marshal(route)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.Route, data, 0600); err != nil {
		t.Fatal(err)
	}
	var plan DeliveryPlan
	if protect {
		plan, err = c.PrepareExecution(t.Context(), ranges, want.From, want.terms(), 0, true)
	} else {
		plan, err = c.PrepareExecution(t.Context(), ranges, want.From, want.terms(), 0, false)
	}
	mu.Lock()
	defer mu.Unlock()
	if fault != "" {
		if !changed || (request != nil) != (fault == "reorg") {
			t.Fatalf("fault not rejected at the expected stage: %v", err)
		}
		if fault == "reorg" {
			// The same client must check the root again on its next view.
			// A replaced Accepted must stop this retry before simulation.
			fault, miss, changed = "replaced", false, false
			pinned, request = common.Hash{}, nil
			mu.Unlock()
			retry, retryErr := c.PrepareExecution(t.Context(), ranges, want.From, want.terms(), 0, false)
			mu.Lock()
			if !miss || !changed || request != nil || retryErr == nil || len(retry.Data) != 0 {
				t.Fatal("reused authentication after reorg", retryErr)
			}
			t.Log("same client rejected a replaced Accepted on retry before simulation")
		}
		return plan, err
	}
	if err != nil {
		return plan, err
	}
	terms := want.terms()
	if counts["eth_getBalance"] != 1 || counts["eth_getTransactionCount"] != 1 || plan.ExecutionBudget.Cmp(new(big.Int).Mul(new(big.Int).SetUint64(terms.Gas), terms.MaxFeePerGas)) != 0 || counts["eth_getCode"] == 0 || request == nil || pinned != plan.BlockHash || !bytes.Equal(result, plan.Simulation) ||
		plan.Terms.Gas != terms.Gas || plan.Terms.MaxFeePerGas.Cmp(terms.MaxFeePerGas) != 0 ||
		plan.Terms.MaxPriorityFeePerGas.Cmp(terms.MaxPriorityFeePerGas) != 0 {
		t.Fatal("returned plan differs from the pinned simulation or original terms")
	}
	evidence, err := json.Marshal(struct {
		Protected bool
		ChainID   *big.Int
		Calls     map[string]int
		Params    []json.RawMessage
		Result    hexutil.Bytes
		Ranges    []SelectedRange
	}{protect, plan.ChainID, counts, request, result, plan.Ranges})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("delivery simulation %s", evidence)
	return plan, nil
}
