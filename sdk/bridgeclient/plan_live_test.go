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
		Origin          string
		Payer, To       common.Address
		Data, Protected hexutil.Bytes
		Start, Count    uint64
		Refs, IDs       []common.Hash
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
	terms := Terms{Gas: 5_000_000, MaxFeePerGas: big.NewInt(10_000_000_000), MaxPriorityFeePerGas: big.NewInt(1_000_000_000)}
	ranges := []Range{{StartNonce: input.Start, Count: input.Count}}
	ctx := t.Context()
	check := func(plan DeliveryPlan, err error, want hexutil.Bytes) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if hits.Load() == 0 || plan.To != input.To || plan.Payer != input.Payer || plan.BlockHash == (common.Hash{}) || !bytes.Equal(plan.Data, want) || len(plan.Ranges) != len(input.Refs) {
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
	}
	plan, err := c.PlanDelivery(ctx, ranges, input.Payer, terms)
	check(plan, err, input.Data)
	if len(input.Protected) > 0 {
		protected, err := c.PlanProtectedGeneric(ctx, input.Start, input.Payer, terms)
		check(protected, err, input.Protected)
	}
	for _, fault := range []string{"replaced", "reorg"} {
		t.Run(fault, func(t *testing.T) {
			checkPlanRejection(t, c, ranges, plan, fault)
		})
	}
	limited := c
	limited.Limits.StaticRequests = 1
	if plan, err := limited.PlanDelivery(ctx, ranges, input.Payer, terms); !errors.Is(err, errStaticLimit) || len(plan.Data) != 0 {
		t.Fatalf("exhausted static budget: %v", err)
	}
}

// Relay the deployment checks and the actual payer simulation to the two-node
// fixture. Alter one reply after the cache miss or after the simulation.
func checkPlanRejection(t *testing.T, c Client, ranges []Range, expected DeliveryPlan, fault string) {
	t.Helper()
	route, err := jsonfile.Read[struct {
		settlementview.Identity
		Beacon, Execution string
	}](c.Route)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := route.Execution
	var simulated, miss, changed atomic.Bool
	var pinned atomic.Pointer[common.Hash]
	cache := bridge.RootAuthenticationCall(common.Hash{})[:4]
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
		switch req.Method {
		case "eth_call":
			var call planCall
			var at rpc.BlockNumberOrHash
			if len(req.Params) != 2 || json.Unmarshal(req.Params[0], &call) != nil || json.Unmarshal(req.Params[1], &at) != nil || at.BlockHash == nil || !at.RequireCanonical {
				t.Error("call outside canonical snapshot")
				return
			}
			if !pinned.CompareAndSwap(nil, at.BlockHash) && *pinned.Load() != *at.BlockHash {
				t.Error("changed execution snapshot within a plan")
			}
			switch {
			case bytes.HasPrefix(call.Data, cache):
				miss.Store(true)
			case fault == "replaced" && miss.Load() && bytes.HasPrefix(call.Data, record):
				var raw hexutil.Bytes
				if json.Unmarshal(reply["result"], &raw) != nil || len(raw) != 13*32 {
					t.Error("invalid Accepted response")
					return
				}
				// Another valid commitment at this height has its own AcceptedID.
				raw[0] ^= 1
				copy(raw[384:], crypto.Keccak256(crypto.Keccak256([]byte("METIS_ACCEPTED_V1")), route.Network[:], route.Instance[:], raw[:384]))
				reply["result"], _ = json.Marshal(raw)
				changed.Store(true)
			case call.From == expected.Payer:
				terms := expected.Terms
				if uint64(call.Gas) != terms.Gas || uint64(call.MaxFeePerGas) != terms.MaxFeePerGas.Uint64() || uint64(call.MaxPriorityFeePerGas) != terms.MaxPriorityFeePerGas.Uint64() || call.To != expected.To || !bytes.Equal(call.Data, expected.Data) {
					t.Error("simulation changed calldata, destination or payer terms")
				}
				simulated.Store(true)
			}
		case "eth_getBlockByNumber":
			if fault == "reorg" && simulated.Load() {
				var header map[string]json.RawMessage
				if json.Unmarshal(reply["result"], &header) != nil || header == nil {
					t.Error("missing canonical header")
					return
				}
				header["extraData"] = json.RawMessage(`"0x1234"`)
				reply["result"], _ = json.Marshal(header)
				changed.Store(true)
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
	plan, err := c.PlanDelivery(t.Context(), ranges, expected.Payer, expected.Terms)
	if err == nil || len(plan.Data) != 0 || !changed.Load() || simulated.Load() != (fault == "reorg") {
		t.Fatalf("fault not rejected at the expected stage: %v", err)
	}
	if fault == "reorg" && !errors.Is(err, l1source.ErrReferencePending) {
		t.Fatalf("wrong reorg result: %v", err)
	}
}
