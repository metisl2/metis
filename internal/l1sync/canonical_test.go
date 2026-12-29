package l1sync

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/settlementview"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
)

func TestCanonicalSettlement(t *testing.T) {
	vector, err := jsonfile.Read[struct {
		PublicValues hexutil.Bytes
		AcceptedID   common.Hash
	}]("../../spec/testvectors/da/accepted-range.json")
	if err != nil {
		t.Fatal(err)
	}
	// SettlementPublicValues provides the network, route, BatchCommitment and parent/post anchors.
	var facts [28]common.Hash
	if len(vector.PublicValues) != len(facts)*common.HashLength {
		t.Fatalf("unexpected SettlementPublicValues length %d", len(vector.PublicValues))
	}
	for i := range facts {
		facts[i] = common.Hash(vector.PublicValues[i*32 : (i+1)*32])
	}
	parent, post := facts[8:18], facts[18:]
	blockAnchor := func(anchor []common.Hash) protocol.BlockAnchor {
		return protocol.BlockAnchor{H: anchor[0].Big().Uint64(), E: anchor[3].Big().Uint64(),
			BlockID: anchor[1], ConsensusRoot: anchor[2], ExecutionHash: anchor[4], ExecutionRoot: anchor[5]}
	}
	encode := func(words ...common.Hash) hexutil.Bytes {
		raw := make([]byte, 0, len(words)*common.HashLength)
		for _, word := range words {
			raw = append(raw, word[:]...)
		}
		return raw
	}
	r := publication.Route{}
	r.Network, r.Instance = facts[0], facts[1]
	r.Address = common.Address{1}
	proxy := hexutil.Bytes{5}
	r.ProxyCodeHash = crypto.Keccak256Hash(proxy)
	g := settlementHeader(0, common.Hash{}, 0)
	r.GenesisHash = g.Hash()
	const chainID = 754157
	auth := l1source.Authority{Genesis: g.Hash(), Preset: l1source.Minimal, SlotSeconds: 3, Chain: &params.ChainConfig{ChainID: big.NewInt(chainID)}}
	auth.BeaconGenesis.Time, auth.BeaconGenesis.Validators = 10, common.Hash{42}
	for _, c := range []struct {
		name, fork, missingMethod                                       string
		genesis, reorg, wrongChain, wrongCode, wrongRecord, wrongConfig bool
		deploymentPending, wrongGenesis, legacyParent                   bool
		wantError                                                       string
	}{
		{name: "Genesis", fork: "gloas", genesis: true},
		{name: "legacy fork", fork: "fulu", wantError: "unexpected settlement Beacon fork"},
		{name: "pre-Amsterdam parent", fork: "gloas", legacyParent: true, wantError: "execution fork differs from header"},
		{name: "Gloas parent Accepted", fork: "gloas"},
		{name: "reorg after last call", fork: "gloas", reorg: true, wantError: "reorganized"},
		{name: "execution hash temporarily missing", fork: "gloas", missingMethod: "eth_getBlockByHash", wantError: "execution block unavailable"},
		{name: "execution height temporarily missing", fork: "gloas", missingMethod: "eth_getBlockByNumber", wantError: "execution height unavailable"},
		{name: "deployment not yet visible", fork: "gloas", deploymentPending: true, wantError: "settlement deployment is ahead"},
		{name: "wrong chain", fork: "gloas", wrongChain: true, wantError: "chain ID"},
		{name: "wrong Genesis execution root", fork: "gloas", wrongGenesis: true, wantError: "genesisAnchor()"},
		{name: "wrong proxy runtime", fork: "gloas", wrongCode: true, wantError: "route code"},
		{name: "substituted proof configuration", fork: "gloas", wrongConfig: true, wantError: "identity mismatch"},
		{name: "wrong AcceptedID", fork: "gloas", wrongRecord: true, wantError: "identity mismatch"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := r
			if c.deploymentPending {
				r.FromBlock = 2
			}
			h := settlementHeader(1, g.Hash(), 0)
			if c.legacyParent {
				h.SlotNumber, h.BlockAccessListHash = nil, nil
			}
			p := testL1Pair{chain: []*types.Header{g, h}, version: c.fork, beaconSlot: 17}
			genesisAnchor := blockAnchor(parent)
			var image *genesis.Image
			if c.genesis {
				// Exercise the route reader with an execution origin independent
				// of consensus height. The proxy returns only the four commitments.
				img, e := genesis.BuildApproved("../../spec/genesis", "../../contracts/out")
				if e != nil {
					t.Fatal(e)
				}
				image = img
				image.Execution.Number = 41
				evidence, e := jsonfile.Read[struct{ ExecutionGenesis *types.Header }]("../../spec/genesis/evidence.json")
				if e != nil {
					t.Fatal(e)
				}
				authority := image.SourceAuthority()
				p.genesisAuthority = &authority
				p.chain[0] = evidence.ExecutionGenesis
				h.ParentHash = authority.Genesis
				h.Time = authority.BeaconGenesis.Time + authority.SlotSeconds
				r.GenesisHash, r.Network, r.OutboxDomain = authority.Genesis, image.NetworkInstanceID(), image.FrozenExecution().OutboxDomain
				g := image.Commitments
				genesisAnchor = protocol.BlockAnchor{E: 41, BlockID: g.GenesisBlockID, ConsensusRoot: g.ConsensusStateRoot, ExecutionHash: g.ExecutionBlockHash, ExecutionRoot: g.ExecutionStateRoot}
			}
			replacement := types.CopyHeader(h)
			replacement.Extra = []byte{8}
			p.beaconHash = h.Hash()
			required := rpc.BlockNumberOrHashWithHash(h.Hash(), true)
			p.rpcReply = func(req testRPCRequest) (any, bool) {
				if req.Method == c.missingMethod && (req.Method == "eth_getBlockByHash" || string(req.Params[0]) == `"0x1"`) {
					return nil, true
				}
				switch req.Method {
				case "eth_chainId":
					if c.wrongChain {
						return "0x1", true
					}
					return hexutil.EncodeUint64(chainID), true
				case "eth_getCode", "eth_call":
				default:
					return nil, false
				}
				var at rpc.BlockNumberOrHash
				if err := json.Unmarshal(req.Params[1], &at); err != nil || at.BlockHash == nil || *at.BlockHash != *required.BlockHash || !at.RequireCanonical {
					t.Errorf("%s not pinned to the actual canonical execution block: %s (%v)", req.Method, req.Params[1], err)
				}
				switch req.Method {
				case "eth_getCode":
					if c.deploymentPending {
						return hexutil.Bytes{}, true
					}
					var addr common.Address
					_ = json.Unmarshal(req.Params[0], &addr)
					if addr != r.Address {
						t.Errorf("queried unexpected account %s", addr)
					}
					if c.wrongCode {
						return hexutil.Bytes{7}, true
					}
					return proxy, true
				}
				var input struct{ Data hexutil.Bytes }
				_ = json.Unmarshal(req.Params[0], &input)
				matches := func(signature string) bool {
					return bytes.HasPrefix(input.Data, crypto.Keccak256([]byte(signature))[:4])
				}
				switch {
				case matches("network()"):
					return encode(r.Network), true
				case matches("settlementInstance()"):
					return encode(r.Instance), true
				case matches("genesisAnchor()"):
					root := genesisAnchor.ExecutionRoot
					if c.wrongGenesis {
						root[0] ^= 1
					}
					return encode(genesisAnchor.BlockID, genesisAnchor.ConsensusRoot, genesisAnchor.ExecutionHash, root), true
				case matches("latestAcceptedHeight()"):
					if c.genesis {
						return encode(common.Hash{}), true
					}
					return encode(post[0]), true
				case matches("readAcceptedRecord(uint64)"):
					if c.reorg {
						p.chain[1] = replacement
					}
					id := vector.AcceptedID
					if c.wrongRecord {
						id[0] ^= 1
					}
					config := facts[2]
					if c.wrongConfig {
						config[0] ^= 1
					}
					return encode(append(append([]common.Hash{facts[4], config}, post...), id)...), true
				}
				t.Errorf("unexpected settlement call %x", input.Data)
				return nil, true
			}
			ref, _ := p.endpoints(t)
			var got settlementview.View
			var err error
			if c.genesis {
				file := filepath.Join(t.TempDir(), "route.json")
				raw, e := json.Marshal(struct {
					settlementview.Identity
					Beacon, Execution string
				}{r.Identity, ref.BeaconURL, ref.ExecutionURL})
				if e != nil {
					t.Fatal(e)
				}
				if e = os.WriteFile(file, raw, 0600); e != nil {
					t.Fatal(e)
				}
				got, err = settlementview.Read(t.Context(), file, image)
			} else {
				got, err = settlementview.ReadAt(t.Context(), r.Identity, ref, auth, genesisAnchor)
			}
			if c.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantError) ||
					((c.reorg || c.missingMethod != "" || c.deploymentPending) && !errors.Is(err, l1source.ErrReferencePending)) {
					t.Fatalf("expected %q, got %v", c.wantError, err)
				}
				return
			}
			want := blockAnchor(post)
			if c.genesis {
				want = genesisAnchor
			}
			if err == nil && !c.genesis && got.Accepted.ProofConfigHash != facts[2] {
				t.Fatal("lost Accepted proof configuration", got.Accepted.ProofConfigHash)
			}
			if err != nil || got.Anchor.BlockAnchor != want {
				t.Fatalf("canonical anchor = %+v, %v; want %+v", got.Anchor, err, want)
			}
		})
	}
}

func word(n uint64) (w common.Hash) {
	binary.BigEndian.PutUint64(w[24:], n)
	return w
}
