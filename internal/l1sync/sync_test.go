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

func TestSettlementPublicationPartition(t *testing.T) {
	t.Parallel()
	part := func(count int, source byte) publication {
		return publication{count: count, log: types.Log{BlockHash: common.Hash{source}}}
	}
	for _, tc := range []struct {
		name   string
		starts [][]publication
		blocks []l1Point
	}{
		{"complete with retry", [][]publication{{part(1, 1), part(2, 2)}, nil, {part(1, 3)}}, []l1Point{{Hash: common.Hash{2}}, {Hash: common.Hash{3}}}},
		{"hole", [][]publication{{part(1, 1)}, nil, {part(1, 3)}}, nil},
		{"overlap covers positions without a partition", [][]publication{{part(2, 1)}, {part(2, 2)}, nil}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := coverBatch(tc.starts)
			if len(got) != len(tc.blocks) {
				t.Fatalf("coverage points %v, want %v", got, tc.blocks)
			}
			for i := range got {
				if got[i].l1Point != tc.blocks[i] {
					t.Fatalf("coverage point %d: %v, want %v", i, got[i], tc.blocks[i])
				}
			}
		})
	}
}

type testL1Pair struct {
	mu         sync.Mutex
	chain      []*types.Header
	fork       *types.Header
	optimistic bool
	version    string
	beaconHash common.Hash
	beaconSlot uint64
	filters    [][2]uint64
	logs       []types.Log
	onGenesis  func()
	callResult common.Hash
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
			result = map[string]any{"data": map[string]any{"genesis_time": "10", "genesis_validators_root": common.Hash{42}}}
		case r.URL.Path == "/eth/v1/beacon/states/head/finality_checkpoints":
			result = map[string]any{"execution_optimistic": p.optimistic, "data": map[string]any{"current_justified": map[string]any{"root": common.Hash{3}}}}
		case strings.HasPrefix(r.URL.Path, "/eth/v2/beacon/blocks/"):
			body := map[string]any{"execution_payload": map[string]any{"block_hash": p.beaconHash}}
			if p.version == "gloas" {
				body = map[string]any{"signed_execution_payload_bid": map[string]any{"message": map[string]any{"block_hash": common.Hash{99}, "parent_block_hash": p.beaconHash}}}
			}
			message := map[string]any{"slot": slot(), "body": body}
			result = map[string]any{"version": p.version, "execution_optimistic": p.optimistic, "data": map[string]any{"message": message}}
		default:
			var req struct {
				ID     json.RawMessage
				Method string
				Params []json.RawMessage
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Params) == 0 {
				http.Error(w, "malformed test request", http.StatusBadRequest)
				return
			}
			var arg string
			_ = json.Unmarshal(req.Params[0], &arg)
			var reply any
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
			result = map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": reply}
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

func TestSettlementCommonSafeView(t *testing.T) {
	t.Parallel()
	newHeader := func(number uint64, parent common.Hash, fork byte) *types.Header {
		return &types.Header{Number: new(big.Int).SetUint64(number), Difficulty: new(big.Int), ParentHash: parent, Extra: []byte{fork}}
	}
	genesis := newHeader(0, common.Hash{}, 0)
	one := newHeader(1, genesis.Hash(), 0)
	two := newHeader(2, one.Hash(), 0)
	leftTip, rightTip := newHeader(3, two.Hash(), 1), newHeader(3, two.Hash(), 2)
	left := testL1Pair{chain: []*types.Header{genesis, one, two, leftTip}, version: "fulu", beaconHash: leftTip.Hash(), beaconSlot: 12}
	right := testL1Pair{chain: []*types.Header{genesis, one, two, rightTip}, fork: leftTip, version: "gloas", beaconHash: rightTip.Hash(), beaconSlot: 17}
	a, el0 := left.endpoints(t)
	b, el1 := right.endpoints(t)
	s := Sync{primary: a, independent: b, authority: l1source.Authority{Genesis: genesis.Hash(), GloasEpoch: 2, Preset: l1source.Minimal}}
	s.authority.BeaconGenesis.Time, s.authority.BeaconGenesis.Validators = 10, common.Hash{42}
	finalized := l1source.Anchor{Number: 1, Execution: one.Hash()}
	got, err := s.safeHead(t.Context(), el0, el1, finalized)
	if err != nil || got.Hash() != two.Hash() {
		t.Fatalf("shared Safe must stop at the last common execution block: %v, %v", got, err)
	}
	if confirmed, err := continuesView(t.Context(), point(leftTip), point(two), el0, el1); err != nil || confirmed {
		t.Fatalf("orphaned Safe survived a view reduction: %v, %v", confirmed, err)
	}
	right.mu.Lock()
	right.optimistic = true
	right.mu.Unlock()
	if _, err := s.safeHead(t.Context(), el0, el1, finalized); !errors.Is(err, l1source.ErrReferencePending) || !strings.Contains(err.Error(), "justified view") {
		t.Fatalf("optimistic Safe: %v", err)
	}
	right.mu.Lock()
	right.optimistic = false
	right.beaconHash = leftTip.Hash()
	right.mu.Unlock()
	if _, err := s.safeHead(t.Context(), el0, el1, finalized); !errors.Is(err, l1source.ErrReferencePending) || !strings.Contains(err.Error(), "CL and EL settlement heads differ") {
		t.Fatalf("inconsistent CL/EL pair: %v", err)
	}
	right.mu.Lock()
	right.beaconHash = rightTip.Hash()
	right.mu.Unlock()
	finalized.Execution = common.Hash{77}
	if _, err := s.safeHead(t.Context(), el0, el1, finalized); !errors.Is(err, l1source.ErrReferencePending) || !strings.Contains(err.Error(), "authenticated finality") {
		t.Fatalf("Safe outside authenticated finality: %v", err)
	}
	finalized.Execution = one.Hash()
	s.authority.Genesis = common.Hash{1}
	if _, err := s.safeHead(t.Context(), el0, el1, finalized); err == nil || !strings.Contains(err.Error(), "wrong Ethereum CL/EL settlement genesis") {
		t.Fatalf("wrong Ethereum chain: %v", err)
	}
}

func TestSettlementAcceptedDropsOrphanWhenReplacementUnavailable(t *testing.T) {
	t.Parallel()
	base := &types.Header{Number: big.NewInt(0), Difficulty: new(big.Int)}
	old := &types.Header{Number: big.NewInt(1), Difficulty: new(big.Int), ParentHash: base.Hash()}
	winner := types.CopyHeader(old)
	winner.Extra = []byte{2}
	tip := &types.Header{Number: big.NewInt(2), Difficulty: new(big.Int), ParentHash: winner.Hash()}
	p := testL1Pair{chain: []*types.Header{base, old}, version: "fulu", beaconHash: old.Hash(), beaconSlot: 1}
	p.onGenesis = func() {
		p.chain = []*types.Header{base, winner, tip}
		p.beaconHash = tip.Hash()
		p.onGenesis = nil
	}
	primary, el := p.endpoints(t)
	n := openTestSettlementNode(t)
	s := Sync{primary: primary, node: n,
		authority: l1source.Authority{Genesis: base.Hash(), GloasEpoch: 2, Preset: l1source.Minimal}}
	s.authority.BeaconGenesis.Time, s.authority.BeaconGenesis.Validators = 10, common.Hash{42}
	s.view = protocol.SettlementView{Network: n.RouteAuthority().Instance, Genesis: n.Head().BlockID, Instance: common.Hash{5}}
	s.route.FromBlock = 1
	var record checkpoint.VerifiedAccepted
	record.Head = protocol.Head{H: 1, BlockID: common.Hash{4}}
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
