package l1sync

import (
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

type testRPCRequest struct {
	ID     json.RawMessage
	Method string
	Params []json.RawMessage
}

type testL1Pair struct {
	mu               sync.Mutex
	chain            []*types.Header
	fork             *types.Header
	optimistic       bool
	version          string
	beaconHash       common.Hash
	beaconSlot       uint64
	filters          [][2]uint64
	logLimit         uint64
	limitError       string
	logs             []types.Log
	onGenesis        func()
	genesisAuthority *l1source.Authority
	callResult       common.Hash
	rpcReply         func(testRPCRequest) (any, bool)
}

func (p *testL1Pair) endpoints(t *testing.T) (l1source.Reference, *ethclient.Client) {
	t.Helper()
	slot := func() string { return new(big.Int).SetUint64(p.beaconSlot).String() }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		var result any
		switch {
		case r.URL.Path == "/eth/v1/beacon/genesis":
			if p.onGenesis != nil {
				p.onGenesis()
			}
			if p.genesisAuthority != nil {
				result = map[string]any{"data": p.genesisAuthority.BeaconGenesis}
			} else {
				result = map[string]any{"data": map[string]any{"genesis_time": "10", "genesis_validators_root": common.Hash{42}}}
			}
		case r.URL.Path == "/eth/v1/beacon/states/head/finality_checkpoints":
			result = map[string]any{"execution_optimistic": p.optimistic, "data": map[string]any{"current_justified": map[string]any{"root": common.Hash{3}}}}
		case strings.HasPrefix(r.URL.Path, "/eth/v2/beacon/blocks/"):
			body := map[string]any{"signed_execution_payload_bid": map[string]any{"message": map[string]any{"block_hash": common.Hash{99}, "parent_block_hash": p.beaconHash}}}
			message := map[string]any{"slot": slot(), "body": body}
			result = map[string]any{"version": p.version, "execution_optimistic": p.optimistic, "data": map[string]any{"message": message}}
		default:
			var req testRPCRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "malformed test request", http.StatusBadRequest)
				return
			}
			var reply any
			var handled bool
			if p.rpcReply != nil {
				reply, handled = p.rpcReply(req)
			}
			if !handled {
				var arg string
				if len(req.Params) > 0 {
					_ = json.Unmarshal(req.Params[0], &arg)
				}
				switch req.Method {
				case "eth_getBlockByNumber":
					if arg == "safe" {
						reply = p.chain[len(p.chain)-1]
					} else if n, err := hexutil.DecodeUint64(arg); err == nil && n < uint64(len(p.chain)) {
						reply = p.chain[n]
					}
				case "eth_call":
					reply = p.callResult
				case "eth_getCode":
					reply = hexutil.Bytes{}
				case "eth_getLogs":
					var window struct{ FromBlock, ToBlock hexutil.Uint64 }
					if err := json.Unmarshal(req.Params[0], &window); err != nil {
						http.Error(w, "invalid test log range", http.StatusBadRequest)
						return
					}
					p.filters = append(p.filters, [2]uint64{uint64(window.FromBlock), uint64(window.ToBlock)})
					if p.logLimit != 0 && uint64(window.ToBlock-window.FromBlock) >= p.logLimit {
						result = map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32005, "message": p.limitError}}
						break
					}
					events := make([]types.Log, 0)
					for _, log := range p.logs {
						if log.BlockNumber >= uint64(window.FromBlock) && log.BlockNumber <= uint64(window.ToBlock) {
							events = append(events, log)
						}
					}
					reply = events
				case "eth_getBlockByHash":
					for _, candidate := range append(append([]*types.Header(nil), p.chain...), p.fork) {
						if candidate != nil && candidate.Hash().Hex() == arg {
							reply = candidate
							break
						}
					}
				}
			}
			if result == nil {
				result = map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": reply}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	}))
	t.Cleanup(server.Close)
	client, err := ethclient.Dial(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return l1source.Reference{BeaconURL: server.URL, ExecutionURL: server.URL}, client
}

func settlementHeader(number uint64, parent common.Hash, fork byte) *types.Header {
	return &types.Header{Number: new(big.Int).SetUint64(number), Difficulty: new(big.Int), ParentHash: parent, Extra: []byte{fork},
		Time: 10 + 3*number, SlotNumber: &number, BlockAccessListHash: &common.Hash{}}
}

func TestSettlementSafeExecutionFork(t *testing.T) {
	t.Parallel()
	genesis := settlementHeader(0, common.Hash{}, 0)
	older := settlementHeader(1, genesis.Hash(), 0)
	older.SlotNumber, older.BlockAccessListHash = nil, nil
	tip := settlementHeader(2, older.Hash(), 0)
	p := testL1Pair{chain: []*types.Header{genesis, older, tip}, version: "gloas", beaconHash: tip.Hash(), beaconSlot: 3}
	p.rpcReply = func(req testRPCRequest) (any, bool) {
		return older, req.Method == "eth_getBlockByNumber" && string(req.Params[0]) == `"safe"`
	}
	ref, el := p.endpoints(t)
	authority := l1source.Authority{Genesis: genesis.Hash(), Preset: l1source.Minimal, SlotSeconds: 3}
	authority.BeaconGenesis.Time, authority.BeaconGenesis.Validators = 10, common.Hash{42}
	if _, err := ref.SettlementHead(t.Context(), el, authority, true); err == nil || !strings.Contains(err.Error(), "execution fork differs from header") {
		t.Fatalf("expected rejection of pre-Amsterdam EL Safe, got %v", err)
	}
	p.mu.Lock()
	p.beaconSlot = *tip.SlotNumber
	p.mu.Unlock()
	if _, err := ref.SettlementHead(t.Context(), el, authority, false); err == nil || !strings.Contains(err.Error(), "earlier Beacon slot") {
		t.Fatalf("expected rejection of same-slot execution, got %v", err)
	}
}

func TestSettlementCommonSafeView(t *testing.T) {
	t.Parallel()
	genesis := settlementHeader(0, common.Hash{}, 0)
	one := settlementHeader(1, genesis.Hash(), 0)
	two := settlementHeader(2, one.Hash(), 0)
	leftTip, rightTip := settlementHeader(3, two.Hash(), 1), settlementHeader(3, two.Hash(), 2)
	left := testL1Pair{chain: []*types.Header{genesis, one, two, leftTip}, version: "gloas", beaconHash: leftTip.Hash(), beaconSlot: 12}
	right := testL1Pair{chain: []*types.Header{genesis, one, two, rightTip}, fork: leftTip, version: "gloas", beaconHash: rightTip.Hash(), beaconSlot: 17}
	a, el0 := left.endpoints(t)
	b, el1 := right.endpoints(t)
	authority := l1source.Authority{Genesis: genesis.Hash(), Preset: l1source.Minimal, SlotSeconds: 3}
	p, q := settlementReference{a, el0}, settlementReference{b, el1}
	authority.BeaconGenesis.Time, authority.BeaconGenesis.Validators = 10, common.Hash{42}
	finalized := l1source.Anchor{Number: 1, Execution: one.Hash()}
	got, err := commonSafeHead(t.Context(), authority, finalized, p, q)
	if err != nil || got.Hash() != two.Hash() {
		t.Fatalf("shared Safe must stop at the last common execution block: %v, %v", got, err)
	}
	if confirmed, err := continuesView(t.Context(), point(leftTip), point(two), el0, el1); err != nil || confirmed {
		t.Fatalf("orphaned Safe survived a view reduction: %v, %v", confirmed, err)
	}
	if err := confirmSafeView(t.Context(), authority, finalized, p, q, point(two)); err != nil {
		t.Fatalf("shared prefix lost confirmation: %v", err)
	}
	left.mu.Lock()
	left.chain[3], left.beaconHash = rightTip, rightTip.Hash()
	left.mu.Unlock()
	if err := confirmSafeView(t.Context(), authority, finalized, p, q, point(leftTip)); !errors.Is(err, l1source.ErrReferencePending) || !strings.Contains(err.Error(), "Safe view changed") {
		t.Fatalf("replaced Safe at the same height remained confirmed: %v", err)
	}
	right.mu.Lock()
	right.optimistic = true
	right.mu.Unlock()
	if _, err := commonSafeHead(t.Context(), authority, finalized, p, q); !errors.Is(err, l1source.ErrReferencePending) || !strings.Contains(err.Error(), "justified view") {
		t.Fatalf("optimistic Safe: %v", err)
	}
	right.mu.Lock()
	right.optimistic = false
	right.beaconHash = leftTip.Hash()
	right.mu.Unlock()
	if _, err := commonSafeHead(t.Context(), authority, finalized, p, q); !errors.Is(err, l1source.ErrReferencePending) || !strings.Contains(err.Error(), "CL and EL settlement heads differ") {
		t.Fatalf("inconsistent CL/EL pair: %v", err)
	}
	right.mu.Lock()
	right.beaconHash = rightTip.Hash()
	right.mu.Unlock()
	finalized.Execution = common.Hash{77}
	if _, err := commonSafeHead(t.Context(), authority, finalized, p, q); !errors.Is(err, l1source.ErrReferencePending) || !strings.Contains(err.Error(), "authenticated finality") {
		t.Fatalf("Safe outside authenticated finality: %v", err)
	}
	finalized.Execution = one.Hash()
	authority.Genesis = common.Hash{1}
	if _, err := commonSafeHead(t.Context(), authority, finalized, p, q); err == nil || !strings.Contains(err.Error(), "wrong Ethereum CL/EL settlement genesis") {
		t.Fatalf("wrong Ethereum chain: %v", err)
	}
}

func TestSettlementAcceptedDropsOrphanWhenReplacementUnavailable(t *testing.T) {
	t.Parallel()
	base := settlementHeader(0, common.Hash{}, 0)
	old := settlementHeader(1, base.Hash(), 0)
	winner := types.CopyHeader(old)
	winner.Extra = []byte{2}
	tip := settlementHeader(2, winner.Hash(), 0)
	p := testL1Pair{chain: []*types.Header{base, old}, version: "gloas", beaconHash: old.Hash(), beaconSlot: 3}
	p.onGenesis = func() {
		p.chain = []*types.Header{base, winner, tip}
		p.beaconHash = tip.Hash()
		p.onGenesis = nil
	}
	primary, el := p.endpoints(t)
	n := openTestSettlementNode(t)
	s := Sync{primary: primary, node: n,
		authority: l1source.Authority{Genesis: base.Hash(), Preset: l1source.Minimal, SlotSeconds: 3}}
	s.authority.BeaconGenesis.Time, s.authority.BeaconGenesis.Validators = 10, common.Hash{42}
	s.view = protocol.SettlementFacts{Network: n.RouteAuthority().Instance, Genesis: n.Head().BlockID, Instance: common.Hash{5}}
	s.route.FromBlock = 1
	var record checkpoint.VerifiedAccepted
	record.StateAnchor = protocol.StateAnchor{H: 1, BlockID: common.Hash{4}}
	if err := s.setAccepted(point(old), &record, common.Hash{6}); err != nil {
		t.Fatal(err)
	}
	// The new canonical head is readable, but its contract code is missing.
	if err := s.pollAccepted(t.Context(), el, l1source.Anchor{Execution: base.Hash()}); err == nil || !strings.Contains(err.Error(), "settlement route code differs") {
		t.Fatalf("expected replacement route to be unavailable: %v", err)
	}
	view, err := n.History().SettlementView()
	if err != nil || view.Accepted != nil || view.AcceptedID != (common.Hash{}) {
		t.Fatalf("orphaned Accepted remained visible: %+v, %v", view.Accepted, err)
	}
}

func openTestSettlementNode(t *testing.T) *node.Node {
	t.Helper()
	image, err := genesis.BuildApproved("../../spec/genesis", "../../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := image.Install(dir); err != nil {
		t.Fatal(err)
	}
	n, err := node.OpenNode(dir, image)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = n.Close() })
	return n
}
